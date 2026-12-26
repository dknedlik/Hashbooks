package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
)

const (
	tsvIOBufBytes = 1024 * 1024

	maxAuthorsPerWork   = 16
	maxSubjectsPerWork  = 24
	maxSubjectBytes     = 128
	maxDescriptionBytes = 8192
	maxTitleBytes       = 1024
	maxPublisherBytes   = 256
	maxContribsPerEd    = 16
	maxPlausiblePages   = 50000
	minPlausibleYear    = -5000
	maxPlausibleYear    = 2100

	maxDenseCoverID = 32_000_000

	coverTierDead    uint8 = 0
	coverTierLow     uint8 = 1
	coverTierGood    uint8 = 2
	coverTierHighRes uint8 = 3
)

// coverMetaTable stores 2-bit cover quality tiers indexed by Open Library cover ID.
// IDs below maxDenseCoverID use a flat 2-bit-packed byte slice (~7.6 MiB, O(1),
// lock-free, noscan); higher IDs spill into a pointer-free map[uint32]uint8.
type coverMetaTable struct {
	dense    []uint8
	overflow map[uint32]uint8
}

func newCoverMetaTable() *coverMetaTable {
	return &coverMetaTable{
		dense: make([]uint8, maxDenseCoverID/4),
	}
}

func (t *coverMetaTable) set(id uint32, tier uint8) {
	if id == 0 {
		return
	}
	if id < maxDenseCoverID {
		idx := id >> 2
		shift := (id & 3) << 1
		mask := uint8(0x03) << shift
		t.dense[idx] = (t.dense[idx] &^ mask) | ((tier & 0x03) << shift)
		return
	}
	if tier == coverTierDead {
		if t.overflow != nil {
			delete(t.overflow, id)
		}
		return
	}
	if t.overflow == nil {
		t.overflow = make(map[uint32]uint8)
	}
	t.overflow[id] = tier
}

func (t *coverMetaTable) tier(id uint32) uint8 {
	if t == nil || id == 0 {
		return coverTierDead
	}
	if id < maxDenseCoverID {
		return (t.dense[id>>2] >> ((id & 3) << 1)) & 0x03
	}
	if t.overflow == nil {
		return coverTierDead
	}
	return t.overflow[id]
}

func (t *coverMetaTable) bytes() int {
	if t == nil {
		return 0
	}
	return len(t.dense)
}

func classifyCoverDimensions(width, height int) uint8 {
	if width <= 0 || height <= 0 {
		return coverTierDead
	}
	w := int64(width)
	h := int64(height)
	if w < 150 || h < 200 || w*100 < h*40 || w*100 > h*98 {
		return coverTierLow
	}
	if w >= 300 && h >= 450 {
		return coverTierHighRes
	}
	return coverTierGood
}

func parseNonNegIntBytes(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v int64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
		if v > math.MaxInt32 {
			return 0, false
		}
	}
	return int(v), true
}

// parseCoverMetaLine parses one row of Open Library's covers metadata dump
// (cover_id \t width \t height \t created) with zero heap allocations.
func parseCoverMetaLine(line []byte) (id uint32, width, height int, ok bool) {
	i1 := bytes.IndexByte(line, '\t')
	if i1 <= 0 {
		return 0, 0, 0, false
	}
	id = parseUint32Bytes(line[:i1])
	if id == 0 {
		return 0, 0, 0, false
	}
	rest := line[i1+1:]
	i2 := bytes.IndexByte(rest, '\t')
	if i2 <= 0 {
		return 0, 0, 0, false
	}
	w, wOK := parseNonNegIntBytes(rest[:i2])
	if !wOK {
		return 0, 0, 0, false
	}
	rest = rest[i2+1:]
	i3 := bytes.IndexByte(rest, '\t')
	hBytes := rest
	if i3 >= 0 {
		hBytes = rest[:i3]
	}
	h, hOK := parseNonNegIntBytes(hBytes)
	if !hOK {
		return 0, 0, 0, false
	}
	return id, w, h, true
}

func pickBestCover(covers []int64, meta *coverMetaTable) (coverID uint32, droppedDead bool) {
	if meta == nil {
		return firstPositiveCover(covers), false
	}
	var bestID uint32
	var bestTier uint8
	sawPositive := false
	for _, raw := range covers {
		if raw <= 0 || raw > math.MaxUint32 {
			continue
		}
		sawPositive = true
		id := uint32(raw)
		tier := meta.tier(id)
		if tier > bestTier {
			bestTier = tier
			bestID = id
			if bestTier == coverTierHighRes {
				break
			}
		}
	}
	if sawPositive && bestID == 0 {
		return 0, true
	}
	return bestID, false
}

// deriveFirstPublishYear computes a fallback FirstPublishYear from dated
// editions using scratch to avoid per-work heap allocations. It applies a
// typo-outlier guard so a single corrupted year cannot skew modern works while
// preserving genuine BCE and early-modern works.
func deriveFirstPublishYear(eds []olarchive.EditionRecord, scratch []int16) (int16, []int16) {
	years := scratch[:0]
	for i := range eds {
		y := eds[i].PublishYear
		if y != 0 && y <= maxPlausiblePublishYear {
			years = append(years, y)
		}
	}
	if len(years) == 0 {
		return 0, years
	}
	slices.Sort(years)
	if len(years) >= 3 {
		median := years[len(years)/2]
		var minAllowed int16 = math.MinInt16
		switch {
		case median >= 1900:
			minAllowed = 1800
		case median >= 1800:
			minAllowed = 1400
		}
		if minAllowed != math.MinInt16 {
			belowCount := 0
			for _, y := range years {
				if y < minAllowed {
					belowCount++
				} else {
					break
				}
			}
			// Only drop an isolated single-edition typo; corroborated historical
			// dates (belowCount >= 2) are preserved.
			if belowCount == 1 && belowCount < len(years) {
				return years[1], years
			}
		}
	}
	return years[0], years
}

// openTSV opens a plain or gzip-compressed TSV dump file and streams lines
// without bufio.Scanner's 64 KiB token cap.
func openTSV(path string) (br *bufio.Reader, closeFn func() error, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, 0, err
	}
	raw := bufio.NewReaderSize(f, tsvIOBufBytes)
	magic, err := raw.Peek(2)
	if err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(raw)
		if err != nil {
			_ = f.Close()
			return nil, nil, 0, fmt.Errorf("open gzip %q: %w", path, err)
		}
		gz.Multistream(true)
		return bufio.NewReaderSize(gz, tsvIOBufBytes), func() error {
			err1 := gz.Close()
			err2 := f.Close()
			if err1 != nil {
				return err1
			}
			return err2
		}, fi.Size(), nil
	}
	return raw, f.Close, fi.Size(), nil
}

// forEachTSVLine streams every non-empty line from br, stripping trailing CR/LF.
// Safe for arbitrarily long Open Library JSON lines.
func forEachTSVLine(path string, fn func(line []byte) error) (int64, error) {
	br, closeFn, fileSize, err := openTSV(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = closeFn() }()

	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			buf = append(buf[:0], chunk...)
			for err == bufio.ErrBufferFull {
				chunk, err = br.ReadSlice('\n')
				buf = append(buf, chunk...)
			}
			chunk = buf
		}
		if len(chunk) > 0 {
			line := bytes.TrimRight(chunk, "\r\n")
			if len(line) > 0 {
				if callErr := fn(line); callErr != nil {
					return fileSize, callErr
				}
			}
		}
		if err == io.EOF {
			return fileSize, nil
		}
		if err != nil {
			return fileSize, err
		}
	}
}

// splitDumpTSV splits a standard 5-column OL dump row: type \t key \t rev \t lastmod \t json.
// Scans the 4 tab delimiters directly on line with zero heap allocations.
func splitDumpTSV(line []byte) (typ, key []byte, rev uint32, jsonPayload []byte, ok bool) {
	i1 := bytes.IndexByte(line, '\t')
	if i1 < 0 {
		return nil, nil, 0, nil, false
	}
	rest := line[i1+1:]
	i2 := bytes.IndexByte(rest, '\t')
	if i2 < 0 {
		return nil, nil, 0, nil, false
	}
	key = rest[:i2]
	rest = rest[i2+1:]
	i3 := bytes.IndexByte(rest, '\t')
	if i3 < 0 {
		return nil, nil, 0, nil, false
	}
	revBytes := rest[:i3]
	rest = rest[i3+1:]
	i4 := bytes.IndexByte(rest, '\t')
	if i4 < 0 {
		return nil, nil, 0, nil, false
	}
	rev = parseUint32Bytes(revBytes)
	return line[:i1], key, rev, rest[i4+1:], true
}

func parseUint32Bytes(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + uint64(c-'0')
		if v > math.MaxUint32 {
			return 0
		}
	}
	return uint32(v)
}

func parseOLKeyNumBytes(key []byte, prefix string, suffix byte) (uint32, bool) {
	start := 0
	end := len(key)
	for start < end && key[start] <= ' ' {
		start++
	}
	for end > start && key[end-1] <= ' ' {
		end--
	}
	s := key[start:end]
	if len(s) >= len(prefix) && asciiEqualFoldPrefix(s, prefix) {
		s = s[len(prefix):]
	}
	if len(s) < 4 {
		return 0, false
	}
	if (s[0] != 'O' && s[0] != 'o') || (s[1] != 'L' && s[1] != 'l') {
		return 0, false
	}
	last := s[len(s)-1]
	if last != suffix && last != suffix+('a'-'A') {
		return 0, false
	}
	var v uint64
	for i := 2; i < len(s)-1; i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > math.MaxUint32 {
			return 0, false
		}
	}
	if v == 0 {
		return 0, false
	}
	return uint32(v), true
}

func asciiEqualFoldPrefix(b []byte, prefix string) bool {
	for i := 0; i < len(prefix); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		p := prefix[i]
		if p >= 'A' && p <= 'Z' {
			p += 'a' - 'A'
		}
		if c != p {
			return false
		}
	}
	return true
}

func parseOLWorkNumBytes(key []byte) (uint32, bool) {
	return parseOLKeyNumBytes(key, "/works/", 'W')
}

func parseOLEditionNumBytes(key []byte) (uint32, bool) {
	return parseOLKeyNumBytes(key, "/books/", 'M')
}

func parseOLAuthorNumBytes(key []byte) (uint32, bool) {
	return parseOLKeyNumBytes(key, "/authors/", 'A')
}

func parseOLAuthorNum(key string) (uint32, bool) {
	s := strings.TrimSpace(key)
	const prefix = "/authors/"
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		s = s[len(prefix):]
	}
	if len(s) < 4 {
		return 0, false
	}
	if (s[0] != 'O' && s[0] != 'o') || (s[1] != 'L' && s[1] != 'l') {
		return 0, false
	}
	last := s[len(s)-1]
	if last != 'A' && last != 'a' {
		return 0, false
	}
	var v uint64
	for i := 2; i < len(s)-1; i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > math.MaxUint32 {
			return 0, false
		}
	}
	if v == 0 {
		return 0, false
	}
	return uint32(v), true
}

// normalizeWhitespace matches model.NormalizeWhitespace but returns s directly
// with zero allocations when it is already normalized (single ASCII spaces, no
// leading/trailing/non-space whitespace).
func normalizeWhitespace(s string) string {
	n := len(s)
	if n == 0 {
		return ""
	}
	prevSpace := true // rejects leading space
	for i := 0; i < n; i++ {
		c := s[i]
		if c == ' ' {
			if prevSpace {
				return model.NormalizeWhitespace(s)
			}
			prevSpace = true
			continue
		}
		if c < ' ' || c >= 0x80 {
			// Control whitespace (\t,\n,\r,\v,\f) or possible Unicode space.
			if c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' || c >= 0x80 {
				return model.NormalizeWhitespace(s)
			}
		}
		prevSpace = false
	}
	if prevSpace {
		// Trailing space.
		return model.NormalizeWhitespace(s)
	}
	return s
}

func equalLower(a, b string) bool {
	if len(a) == len(b) {
		nonASCII := false
		for i := 0; i < len(a); i++ {
			ca, cb := a[i], b[i]
			if ca >= 0x80 || cb >= 0x80 {
				nonASCII = true
				break
			}
			if ca >= 'A' && ca <= 'Z' {
				ca += 'a' - 'A'
			}
			if cb >= 'A' && cb <= 'Z' {
				cb += 'a' - 'A'
			}
			if ca != cb {
				return false
			}
		}
		if !nonASCII {
			return true
		}
	}
	return strings.EqualFold(a, b)
}

func containsFoldASCII(s, substrLower string) bool {
	m := len(substrLower)
	if m == 0 {
		return true
	}
	if len(s) < m {
		return false
	}
	limit := len(s) - m
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < m; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != substrLower[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n])
}

func skipJSONSpace(data []byte) int {
	i := 0
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// olDescription decodes Open Library's polymorphic description field
// (either a JSON string or {"type": ..., "value": "..."}) in a single pass.
type olDescription struct {
	Value string
}

func (d *olDescription) UnmarshalJSON(data []byte) error {
	d.Value = ""
	i := skipJSONSpace(data)
	if i >= len(data) {
		return nil
	}
	switch data[i] {
	case '"':
		var s string
		if err := json.Unmarshal(data[i:], &s); err == nil {
			d.Value = truncateUTF8(strings.TrimSpace(s), maxDescriptionBytes)
		}
	case '{':
		var obj struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(data[i:], &obj); err == nil {
			d.Value = truncateUTF8(strings.TrimSpace(obj.Value), maxDescriptionBytes)
		}
	}
	return nil
}

// olSeries decodes Open Library's polymorphic series field
// (either a JSON string or []string) in a single pass.
type olSeries struct {
	Value string
}

func (s *olSeries) UnmarshalJSON(data []byte) error {
	s.Value = ""
	i := skipJSONSpace(data)
	if i >= len(data) {
		return nil
	}
	switch data[i] {
	case '"':
		var str string
		if err := json.Unmarshal(data[i:], &str); err == nil {
			s.Value = truncateUTF8(normalizeWhitespace(str), maxPublisherBytes)
		}
	case '[':
		var list []string
		if err := json.Unmarshal(data[i:], &list); err == nil {
			for _, item := range list {
				if norm := normalizeWhitespace(item); norm != "" {
					s.Value = truncateUTF8(norm, maxPublisherBytes)
					break
				}
			}
		}
	}
	return nil
}

var (
	bcePattern   = regexp.MustCompile(`(?i)(?:^|[\s(\[,c.])([0-9]{1,4})\s*(?:b\.?\s*c\.?\s*e?\.?|before\s+common\s+era)`)
	negYearRe    = regexp.MustCompile(`^\s*-[0-9]{1,4}\b`)
	yearPattern  = regexp.MustCompile(`\b([0-9]{3,4})\b`)
	formatSuffix = regexp.MustCompile(`(?i)\s*\[(sound recording|electronic resource)\]\s*$`)
	audioHoursRe = regexp.MustCompile(`(?i)\b([0-9]+)\s*h(?:ours?|rs?)?\b`)
	audioMinsRe  = regexp.MustCompile(`(?i)\b([0-9]+)\s*m(?:in(?:ute)?s?)?\b`)
)

func isWordByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

// parseYear extracts a signed publication year (handling BCE/negative dates) into int16.
func parseYear(s string) int16 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Fast path for exact 3-4 digit positive years (e.g. "1965").
	if len(s) <= 4 && len(s) >= 1 {
		val := 0
		allDigits := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
			val = val*10 + int(c-'0')
		}
		if allDigits {
			if val >= minPlausibleYear && val <= maxPlausibleYear && val != 0 {
				return int16(val)
			}
			return 0
		}
	}
	hasMinus := false
	hasB := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '-':
			hasMinus = true
		case 'b', 'B':
			hasB = true
		}
	}
	if hasB {
		if m := bcePattern.FindStringSubmatch(s); m != nil {
			if y, err := strconv.Atoi(m[1]); err == nil && y > 0 && y <= -minPlausibleYear {
				return int16(-y)
			}
		}
	}
	if hasMinus && negYearRe.MatchString(s) {
		fields := strings.Fields(s)
		if y, err := strconv.Atoi(strings.Trim(fields[0], ",.;:()[]")); err == nil && y >= minPlausibleYear && y < 0 {
			return int16(y)
		}
	}
	if y, err := strconv.Atoi(s); err == nil {
		if y >= minPlausibleYear && y <= maxPlausibleYear && y != 0 {
			return int16(y)
		}
		return 0
	}
	// Zero-alloc scan matching \b([0-9]{3,4})\b for common dates like "August 1965".
	for i := 0; i < len(s); {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		end := i
		n := end - start
		if (n == 3 || n == 4) &&
			(start == 0 || !isWordByte(s[start-1])) &&
			(end == len(s) || !isWordByte(s[end])) {
			if end < len(s) && s[end] == '?' {
				// Skip uncertain year/decade tokens like "199?" or "1995?".
				continue
			}
			val := 0
			for j := start; j < end; j++ {
				val = val*10 + int(s[j]-'0')
			}
			if val > 0 && val <= maxPlausibleYear {
				return int16(val)
			}
			return 0
		}
		// If a digit run is followed by non-word or was longer than 4, continue
		// scanning only if non-ASCII might affect \b semantics.
		if n > 4 {
			if idx := yearPattern.FindStringSubmatchIndex(s); idx != nil {
				if idx[3] < len(s) && s[idx[3]] == '?' {
					return 0
				}
				if y, err := strconv.Atoi(s[idx[2]:idx[3]]); err == nil && y > 0 && y <= maxPlausibleYear {
					return int16(y)
				}
			}
			return 0
		}
	}
	return 0
}

func firstPositiveCover(covers []int64) uint32 {
	for _, id := range covers {
		if id > 0 && id <= math.MaxUint32 {
			return uint32(id)
		}
	}
	return 0
}

func cleanSubjectsInto(raw []string, dst []string) []string {
	dst = dst[:0]
	if len(raw) == 0 {
		return dst
	}
	for _, s := range raw {
		norm := truncateUTF8(normalizeWhitespace(s), maxSubjectBytes)
		if norm == "" {
			continue
		}
		dup := false
		for _, prev := range dst {
			if equalLower(prev, norm) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		dst = append(dst, norm)
		if len(dst) >= maxSubjectsPerWork {
			break
		}
	}
	return dst
}

func classifyFormat(s string) uint8 {
	if s == "" {
		return olarchive.FormatUnknown
	}
	norm := normalizeWhitespace(s)
	switch {
	case containsFoldASCII(norm, "audio"),
		containsFoldASCII(norm, "audible"),
		containsFoldASCII(norm, "sound recording"),
		equalLower(norm, "mp3 cd"),
		containsFoldASCII(norm, "cassette"),
		containsFoldASCII(norm, "compact disc"):
		return olarchive.FormatAudiobook
	case containsFoldASCII(norm, "ebook"),
		containsFoldASCII(norm, "e-book"),
		containsFoldASCII(norm, "kindle"),
		containsFoldASCII(norm, "electronic resource"),
		equalLower(norm, "digital"),
		containsFoldASCII(norm, "epub"),
		containsFoldASCII(norm, "pdf"):
		return olarchive.FormatEbook
	case containsFoldASCII(norm, "paperback"),
		containsFoldASCII(norm, "softcover"),
		containsFoldASCII(norm, "hardcover"),
		containsFoldASCII(norm, "hardback"),
		containsFoldASCII(norm, "hardbound"),
		containsFoldASCII(norm, "mass market"),
		containsFoldASCII(norm, "board book"),
		containsFoldASCII(norm, "library binding"),
		equalLower(norm, "print"),
		equalLower(norm, "physical"):
		return olarchive.FormatPrint
	default:
		return olarchive.FormatUnknown
	}
}

func mapOLFormat(physicalFormat, title, pagination string) uint8 {
	if f := classifyFormat(physicalFormat); f != olarchive.FormatUnknown {
		return f
	}
	if strings.ContainsRune(title, '[') {
		if suf := formatSuffix.FindString(title); suf != "" {
			if f := classifyFormat(suf); f != olarchive.FormatUnknown {
				return f
			}
		}
	}
	if pagination != "" {
		if audioHoursRe.MatchString(pagination) ||
			(audioMinsRe.MatchString(pagination) && containsFoldASCII(pagination, "audio")) {
			return olarchive.FormatAudiobook
		}
	}
	return olarchive.FormatUnknown
}

func detectAbridged(physicalFormat, title string) bool {
	for _, s := range [2]string{physicalFormat, title} {
		if s == "" {
			continue
		}
		if containsFoldASCII(s, "abridged") && !containsFoldASCII(s, "unabridged") {
			return true
		}
	}
	return false
}

// parseOLAuthorJSON extracts numeric ID and normalized name from an author dump JSON blob.
func parseOLAuthorJSON(key []byte, payload []byte) (uint32, string, bool) {
	num, ok := parseOLAuthorNumBytes(key)
	if !ok {
		return 0, "", false
	}
	var doc struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		return 0, "", false
	}
	name := normalizeWhitespace(doc.Name)
	if name == "" {
		return 0, "", false
	}
	return num, name, true
}

type olKeyRef struct {
	Key string `json:"key"`
}

type olWorkAuthorRef struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Author olKeyRef `json:"author"`
}

type olWorkDoc struct {
	Title        string            `json:"title"`
	Subtitle     string            `json:"subtitle"`
	Authors      []olWorkAuthorRef `json:"authors"`
	FirstPublish string            `json:"first_publish_date"`
	Covers       []int64           `json:"covers"`
	Description  olDescription     `json:"description"`
	Subjects     []string          `json:"subjects"`
	Series       olSeries          `json:"series"`
}

func (d *olWorkDoc) reset() {
	d.Title = ""
	d.Subtitle = ""
	clear(d.Authors[:cap(d.Authors)])
	d.Authors = d.Authors[:0]
	d.FirstPublish = ""
	clear(d.Covers[:cap(d.Covers)])
	d.Covers = d.Covers[:0]
	d.Description.Value = ""
	clear(d.Subjects[:cap(d.Subjects)])
	d.Subjects = d.Subjects[:0]
	d.Series.Value = ""
}

type workParseScratch struct {
	doc              olWorkDoc
	authors          []string
	subjects         []string
	covers           *coverMetaTable
	droppedDeadCover bool
}

type tempWork struct {
	rev uint32
	rec olarchive.WorkRecord
}

func (s *workParseScratch) parseWorkLine(line []byte, authors *authorArena) (tempWork, bool) {
	s.droppedDeadCover = false
	_, key, rev, payload, ok := splitDumpTSV(line)
	if !ok {
		return tempWork{}, false
	}
	workNum, ok := parseOLWorkNumBytes(key)
	if !ok {
		return tempWork{}, false
	}
	return s.parseWorkPayload(workNum, rev, payload, authors)
}

func (s *workParseScratch) parseWorkPayload(workNum, rev uint32, payload []byte, authors *authorArena) (tempWork, bool) {
	s.droppedDeadCover = false
	s.doc.reset()
	if err := json.Unmarshal(payload, &s.doc); err != nil {
		return tempWork{}, false
	}
	title := truncateUTF8(normalizeWhitespace(s.doc.Title), maxTitleBytes)
	if title == "" {
		return tempWork{}, false
	}

	resolved := s.authors[:0]
	addAuthor := func(name string) {
		name = truncateUTF8(normalizeWhitespace(name), maxAuthorNameBytes)
		if name == "" {
			return
		}
		for _, prev := range resolved {
			if equalLower(prev, name) {
				return
			}
		}
		resolved = append(resolved, name)
	}
	for _, a := range s.doc.Authors {
		if len(resolved) >= maxAuthorsPerWork {
			break
		}
		if inline := normalizeWhitespace(a.Name); inline != "" {
			addAuthor(inline)
			continue
		}
		ref := a.Author.Key
		if ref == "" {
			ref = a.Key
		}
		if authNum, ok := parseOLAuthorNum(ref); ok {
			if name := authors.get(authNum); name != "" {
				addAuthor(name)
			}
		}
	}
	s.authors = resolved
	s.subjects = cleanSubjectsInto(s.doc.Subjects, s.subjects)

	coverID, droppedDead := pickBestCover(s.doc.Covers, s.covers)
	s.droppedDeadCover = droppedDead

	return tempWork{
		rev: rev,
		rec: olarchive.WorkRecord{
			OLWorkNum:        workNum,
			Title:            title,
			Subtitle:         truncateUTF8(normalizeWhitespace(s.doc.Subtitle), maxTitleBytes),
			Authors:          s.authors,
			FirstPublishYear: parseYear(s.doc.FirstPublish),
			CoverID:          coverID,
			SeriesName:       s.doc.Series.Value,
			Description:      s.doc.Description.Value,
			Subjects:         s.subjects,
		},
	}, true
}

type olContributorJSON struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type olEditionDoc struct {
	Title          string              `json:"title"`
	Works          []olKeyRef          `json:"works"`
	ISBN13         []string            `json:"isbn_13"`
	ISBN10         []string            `json:"isbn_10"`
	PhysicalFormat string              `json:"physical_format"`
	Pagination     string              `json:"pagination"`
	Pages          int64               `json:"number_of_pages"`
	PublishDate    string              `json:"publish_date"`
	Publishers     []string            `json:"publishers"`
	Languages      []olKeyRef          `json:"languages"`
	Covers         []int64             `json:"covers"`
	Contributors   []olContributorJSON `json:"contributors"`
}

func (d *olEditionDoc) reset() {
	d.Title = ""
	clear(d.Works[:cap(d.Works)])
	d.Works = d.Works[:0]
	clear(d.ISBN13[:cap(d.ISBN13)])
	d.ISBN13 = d.ISBN13[:0]
	clear(d.ISBN10[:cap(d.ISBN10)])
	d.ISBN10 = d.ISBN10[:0]
	d.PhysicalFormat = ""
	d.Pagination = ""
	d.Pages = 0
	d.PublishDate = ""
	clear(d.Publishers[:cap(d.Publishers)])
	d.Publishers = d.Publishers[:0]
	clear(d.Languages[:cap(d.Languages)])
	d.Languages = d.Languages[:0]
	clear(d.Covers[:cap(d.Covers)])
	d.Covers = d.Covers[:0]
	clear(d.Contributors[:cap(d.Contributors)])
	d.Contributors = d.Contributors[:0]
}

type editionParseScratch struct {
	doc              olEditionDoc
	contribs         []olarchive.Contributor
	covers           *coverMetaTable
	droppedDeadCover bool
}

type editionParseOutcome uint8

const (
	editionParsed editionParseOutcome = iota
	editionMalformed
	editionUnlinked
)

type tempEdition struct {
	olWorkNum uint32
	rec       olarchive.EditionRecord
}

func (s *editionParseScratch) parseEditionLine(line []byte) (ed tempEdition, outcome editionParseOutcome, invalidISBNs int) {
	s.droppedDeadCover = false
	_, key, _, payload, splitOK := splitDumpTSV(line)
	if !splitOK {
		return tempEdition{}, editionMalformed, 0
	}
	edNum, validEd := parseOLEditionNumBytes(key)
	if !validEd {
		return tempEdition{}, editionUnlinked, 0
	}
	te, ok, bad := s.parseEditionPayload(edNum, payload)
	if !ok {
		return tempEdition{}, editionUnlinked, bad
	}
	return te, editionParsed, bad
}

func (s *editionParseScratch) parseEditionPayload(edNum uint32, payload []byte) (ed tempEdition, ok bool, invalidISBNs int) {
	s.droppedDeadCover = false
	s.doc.reset()
	if err := json.Unmarshal(payload, &s.doc); err != nil {
		return tempEdition{}, false, 0
	}
	var parentWorkNum uint32
	for _, w := range s.doc.Works {
		if wn, valid := olarchive.ParseOLWorkNum(w.Key); valid {
			parentWorkNum = wn
			break
		}
	}
	if parentWorkNum == 0 {
		return tempEdition{}, false, 0
	}

	var isbn13 uint64
	var isbn13Str string
	for _, raw := range s.doc.ISBN13 {
		if norm, valid := model.NormalizeISBN13(raw); valid {
			if parsed, pOK := olarchive.ParseISBN13(norm); pOK {
				isbn13 = parsed
				isbn13Str = norm
				break
			}
		}
		if strings.TrimSpace(raw) != "" {
			invalidISBNs++
		}
	}
	var isbn10 string
	for _, raw := range s.doc.ISBN10 {
		if norm, valid := model.NormalizeISBN10(raw); valid {
			if isbn13 != 0 {
				if derived, dOK := model.ISBN10To13(norm); dOK && derived == isbn13Str {
					isbn10 = norm
					break
				}
				invalidISBNs++
				continue
			}
			isbn10 = norm
			if derived, dOK := olarchive.ParseISBN13(norm); dOK {
				isbn13 = derived
			}
			break
		}
		if strings.TrimSpace(raw) != "" {
			invalidISBNs++
		}
	}

	rawTitle := s.doc.Title
	cleanTitle := rawTitle
	if strings.ContainsRune(rawTitle, '[') {
		cleanTitle = formatSuffix.ReplaceAllString(rawTitle, "")
	}
	title := truncateUTF8(normalizeWhitespace(cleanTitle), maxTitleBytes)
	format := mapOLFormat(s.doc.PhysicalFormat, rawTitle, s.doc.Pagination)
	var pages uint32
	if format != olarchive.FormatAudiobook && s.doc.Pages >= 1 && s.doc.Pages <= maxPlausiblePages {
		pages = uint32(s.doc.Pages)
	}
	var publisher string
	for _, p := range s.doc.Publishers {
		if norm := truncateUTF8(normalizeWhitespace(p), maxPublisherBytes); norm != "" {
			publisher = norm
			break
		}
	}
	var lang string
	for _, l := range s.doc.Languages {
		trimmed := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(l.Key, "/languages/")))
		if trimmed != "" {
			lang = truncateUTF8(trimmed, 32)
			break
		}
	}
	contribs := s.contribs[:0]
	for _, c := range s.doc.Contributors {
		if len(contribs) >= maxContribsPerEd {
			break
		}
		name := truncateUTF8(normalizeWhitespace(c.Name), maxAuthorNameBytes)
		role := truncateUTF8(normalizeWhitespace(c.Role), 64)
		if name != "" && role != "" {
			contribs = append(contribs, olarchive.Contributor{Name: name, Role: role})
		}
	}
	s.contribs = contribs

	coverID, droppedDead := pickBestCover(s.doc.Covers, s.covers)
	s.droppedDeadCover = droppedDead

	return tempEdition{
		olWorkNum: parentWorkNum,
		rec: olarchive.EditionRecord{
			OLEditionNum: edNum,
			Title:        title,
			ISBN13:       isbn13,
			ISBN10:       isbn10,
			Format:       format,
			Pages:        pages,
			PublishYear:  parseYear(s.doc.PublishDate),
			Publisher:    publisher,
			Language:     lang,
			CoverID:      coverID,
			Contributors: s.contribs,
			Abridged:     detectAbridged(s.doc.PhysicalFormat, rawTitle),
		},
	}, true, invalidISBNs
}

func parseOLEditionJSON(key string, payload []byte) (ed tempEdition, ok bool, invalidISBNs int) {
	edNum, validEd := olarchive.ParseOLEditionNum(key)
	if !validEd {
		return tempEdition{}, false, 0
	}
	var scratch editionParseScratch
	return scratch.parseEditionPayload(edNum, payload)
}

// computeSeedPopularity maps reading logs, ratings, edition count, and metadata
// completeness into a monotonic saturating uint16 score in [1..65535].
func computeSeedPopularity(
	readingLogs, ratings, editions uint32,
	hasCover, hasISBN, hasDesc, hasAuthor bool,
) uint16 {
	score := 0.0
	if readingLogs > 0 {
		score += 2600.0 * math.Log1p(float64(readingLogs))
	}
	if ratings > 0 {
		score += 2200.0 * math.Log1p(float64(ratings))
	}
	if editions > 0 {
		score += 1200.0 * math.Log1p(float64(editions))
	}
	if hasCover {
		score += 1200.0
	}
	if hasISBN {
		score += 900.0
	}
	if hasDesc {
		score += 500.0
	}
	if hasAuthor {
		score += 400.0
	}
	v := math.Round(score)
	if v < 1 {
		return 1
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func isL1Eligible(w olarchive.WorkRecord, logs, ratings uint32) bool {
	title := strings.TrimSpace(w.Title)
	if title == "" {
		return false
	}
	if len(w.Authors) == 0 {
		return false
	}
	if len([]rune(title)) < 2 && logs == 0 && ratings == 0 {
		return false
	}
	return true
}

type scoredEdition struct {
	idx   int
	score int
}

// rankCanonicalEditions returns reliable edition indices ordered from best to
// worst candidate for L1 hot RAM (preferring valid checksummed ISBN-13 + cover
// ID + plausible page count, breaking ties by smaller OLEditionNum). When
// covers is non-nil, higher-tier portrait covers receive a quality bonus.
func rankCanonicalEditions(eds []olarchive.EditionRecord, dst []scoredEdition, covers *coverMetaTable) []scoredEdition {
	dst = dst[:0]
	for i, ed := range eds {
		if ed.OLEditionNum == 0 {
			continue
		}
		hasISBN13 := ed.ISBN13 != 0
		hasCover := ed.CoverID != 0
		hasPages := ed.Pages >= 1 && ed.Pages <= maxPlausiblePages
		// Require either a valid checksummed ISBN-13 or both cover ID and plausible page count.
		if !hasISBN13 && (!hasCover || !hasPages) {
			continue
		}
		score := 0
		if hasISBN13 {
			score += 100
		}
		if hasCover {
			score += 40
			if covers != nil {
				switch covers.tier(ed.CoverID) {
				case coverTierHighRes:
					score += 25
				case coverTierGood:
					score += 15
				case coverTierLow:
					score += 3
				}
			}
		}
		if hasPages {
			score += 20
		}
		if ed.Language == "eng" || ed.Language == "en" {
			score += 10
		}
		if ed.Format == olarchive.FormatPrint {
			score += 5
		}
		if ed.PublishYear > 0 {
			score += 3
		}
		dst = append(dst, scoredEdition{idx: i, score: score})
	}
	slices.SortFunc(dst, func(a, b scoredEdition) int {
		if a.score != b.score {
			return b.score - a.score
		}
		if eds[a.idx].OLEditionNum < eds[b.idx].OLEditionNum {
			return -1
		}
		if eds[a.idx].OLEditionNum > eds[b.idx].OLEditionNum {
			return 1
		}
		return 0
	})
	return dst
}

func medianPages(eds []olarchive.EditionRecord) uint32 {
	var pages []uint32
	for _, ed := range eds {
		if ed.Format != olarchive.FormatAudiobook && ed.Pages >= 1 && ed.Pages <= maxPlausiblePages {
			pages = append(pages, ed.Pages)
		}
	}
	if len(pages) == 0 {
		return 0
	}
	slices.Sort(pages)
	mid := len(pages) / 2
	if len(pages)%2 == 1 {
		return pages[mid]
	}
	return pages[mid-1] + (pages[mid]-pages[mid-1])/2
}

func olArchiveFormatToModel(f uint8) model.Format {
	switch f {
	case olarchive.FormatPrint:
		return model.FormatPrint
	case olarchive.FormatEbook:
		return model.FormatEbook
	case olarchive.FormatAudiobook:
		return model.FormatAudiobook
	default:
		return model.FormatUnknown
	}
}

// olArchiveAbridgedToModel maps OLA1's lossy boolean (only written when true)
// into the tri-state domain enum without ever fabricating AbridgedUnabridged.
func olArchiveAbridgedToModel(abridged bool) model.AbridgedState {
	if abridged {
		return model.AbridgedYes
	}
	return model.AbridgedUnknown
}
