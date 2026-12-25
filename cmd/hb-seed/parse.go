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
)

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
func splitDumpTSV(line []byte) (typ, key []byte, rev uint32, jsonPayload []byte, ok bool) {
	parts := bytes.SplitN(line, []byte{'\t'}, 5)
	if len(parts) != 5 {
		return nil, nil, 0, nil, false
	}
	if r, err := strconv.ParseUint(string(parts[2]), 10, 32); err == nil {
		rev = uint32(r)
	}
	return parts[0], parts[1], rev, parts[4], true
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

func parseDescription(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return truncateUTF8(strings.TrimSpace(s), maxDescriptionBytes)
	}
	var obj struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return truncateUTF8(strings.TrimSpace(obj.Value), maxDescriptionBytes)
	}
	return ""
}

func parseSeries(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return truncateUTF8(model.NormalizeWhitespace(s), maxPublisherBytes)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, item := range list {
			if norm := model.NormalizeWhitespace(item); norm != "" {
				return truncateUTF8(norm, maxPublisherBytes)
			}
		}
	}
	return ""
}

var (
	bcePattern   = regexp.MustCompile(`(?i)(?:^|[\s(\[,c.])([0-9]{1,4})\s*(?:b\.?\s*c\.?\s*e?\.?|before\s+common\s+era)`)
	negYearRe    = regexp.MustCompile(`^\s*-[0-9]{1,4}\b`)
	yearPattern  = regexp.MustCompile(`\b([0-9]{3,4})\b`)
	formatSuffix = regexp.MustCompile(`(?i)\s*\[(sound recording|electronic resource)\]\s*$`)
	audioHoursRe = regexp.MustCompile(`(?i)\b([0-9]+)\s*h(?:ours?|rs?)?\b`)
	audioMinsRe  = regexp.MustCompile(`(?i)\b([0-9]+)\s*m(?:in(?:ute)?s?)?\b`)
)

// parseYear extracts a signed publication year (handling BCE/negative dates) into int16.
func parseYear(s string) int16 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if m := bcePattern.FindStringSubmatch(s); m != nil {
		if y, err := strconv.Atoi(m[1]); err == nil && y > 0 && y <= -minPlausibleYear {
			return int16(-y)
		}
	}
	if negYearRe.MatchString(s) {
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
	if m := yearPattern.FindStringSubmatch(s); m != nil {
		if y, err := strconv.Atoi(m[1]); err == nil && y > 0 && y <= maxPlausibleYear {
			return int16(y)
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

func cleanSubjects(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, min(len(raw), maxSubjectsPerWork))
	for _, s := range raw {
		norm := truncateUTF8(model.NormalizeWhitespace(s), maxSubjectBytes)
		if norm == "" {
			continue
		}
		key := strings.ToLower(norm)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, norm)
		if len(out) >= maxSubjectsPerWork {
			break
		}
	}
	return out
}

func mapOLFormat(physicalFormat, title, pagination string) uint8 {
	classify := func(s string) uint8 {
		s = strings.ToLower(model.NormalizeWhitespace(s))
		switch {
		case strings.Contains(s, "audio"), strings.Contains(s, "audible"),
			strings.Contains(s, "sound recording"), s == "mp3 cd",
			strings.Contains(s, "cassette"), strings.Contains(s, "compact disc"):
			return olarchive.FormatAudiobook
		case strings.Contains(s, "ebook"), strings.Contains(s, "e-book"),
			strings.Contains(s, "kindle"), strings.Contains(s, "electronic resource"),
			s == "digital", strings.Contains(s, "epub"), strings.Contains(s, "pdf"):
			return olarchive.FormatEbook
		case strings.Contains(s, "paperback"), strings.Contains(s, "softcover"),
			strings.Contains(s, "hardcover"), strings.Contains(s, "hardback"),
			strings.Contains(s, "hardbound"), strings.Contains(s, "mass market"),
			strings.Contains(s, "board book"), strings.Contains(s, "library binding"),
			s == "print", s == "physical":
			return olarchive.FormatPrint
		default:
			return olarchive.FormatUnknown
		}
	}
	if f := classify(physicalFormat); f != olarchive.FormatUnknown {
		return f
	}
	if suf := formatSuffix.FindString(title); suf != "" {
		if f := classify(suf); f != olarchive.FormatUnknown {
			return f
		}
	}
	if pagination != "" {
		p := strings.ToLower(pagination)
		if audioHoursRe.MatchString(p) || (audioMinsRe.MatchString(p) && strings.Contains(p, "audio")) {
			return olarchive.FormatAudiobook
		}
	}
	return olarchive.FormatUnknown
}

func detectAbridged(physicalFormat, title string) bool {
	for _, s := range []string{physicalFormat, title} {
		if s == "" {
			continue
		}
		lower := strings.ToLower(s)
		if strings.Contains(lower, "abridged") && !strings.Contains(lower, "unabridged") {
			return true
		}
	}
	return false
}

// parseOLAuthorJSON extracts numeric ID and normalized name from an author dump JSON blob.
func parseOLAuthorJSON(key string, payload []byte) (uint32, string, bool) {
	num, ok := parseOLAuthorNum(key)
	if !ok {
		return 0, "", false
	}
	var doc struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		return 0, "", false
	}
	name := model.NormalizeWhitespace(doc.Name)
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
	Description  json.RawMessage   `json:"description"`
	Subjects     []string          `json:"subjects"`
	Series       json.RawMessage   `json:"series"`
}

type tempWork struct {
	rev uint32
	rec olarchive.WorkRecord
}

func parseOLWorkJSON(key string, rev uint32, payload []byte, authors *authorArena) (tempWork, bool) {
	workNum, ok := olarchive.ParseOLWorkNum(key)
	if !ok {
		return tempWork{}, false
	}
	var doc olWorkDoc
	if err := json.Unmarshal(payload, &doc); err != nil {
		return tempWork{}, false
	}
	title := truncateUTF8(model.NormalizeWhitespace(doc.Title), maxTitleBytes)
	if title == "" {
		return tempWork{}, false
	}

	var resolvedAuthors []string
	seenAuth := make(map[string]struct{}, min(len(doc.Authors), maxAuthorsPerWork))
	addAuthor := func(name string) {
		name = truncateUTF8(model.NormalizeWhitespace(name), maxAuthorNameBytes)
		if name == "" {
			return
		}
		k := strings.ToLower(name)
		if _, dup := seenAuth[k]; dup {
			return
		}
		seenAuth[k] = struct{}{}
		resolvedAuthors = append(resolvedAuthors, name)
	}
	for _, a := range doc.Authors {
		if len(resolvedAuthors) >= maxAuthorsPerWork {
			break
		}
		if inline := model.NormalizeWhitespace(a.Name); inline != "" {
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

	return tempWork{
		rev: rev,
		rec: olarchive.WorkRecord{
			OLWorkNum:        workNum,
			Title:            title,
			Subtitle:         truncateUTF8(model.NormalizeWhitespace(doc.Subtitle), maxTitleBytes),
			Authors:          resolvedAuthors,
			FirstPublishYear: parseYear(doc.FirstPublish),
			CoverID:          firstPositiveCover(doc.Covers),
			SeriesName:       parseSeries(doc.Series),
			Description:      parseDescription(doc.Description),
			Subjects:         cleanSubjects(doc.Subjects),
		},
	}, true
}

type olEditionDoc struct {
	Title          string     `json:"title"`
	Works          []olKeyRef `json:"works"`
	ISBN13         []string   `json:"isbn_13"`
	ISBN10         []string   `json:"isbn_10"`
	PhysicalFormat string     `json:"physical_format"`
	Pagination     string     `json:"pagination"`
	Pages          int64      `json:"number_of_pages"`
	PublishDate    string     `json:"publish_date"`
	Publishers     []string   `json:"publishers"`
	Languages      []olKeyRef `json:"languages"`
	Covers         []int64    `json:"covers"`
	Contributors   []struct {
		Name string `json:"name"`
		Role string `json:"role"`
	} `json:"contributors"`
}

type tempEdition struct {
	olWorkNum uint32
	rec       olarchive.EditionRecord
}

func parseOLEditionJSON(key string, payload []byte) (ed tempEdition, ok bool, invalidISBNs int) {
	edNum, validEd := olarchive.ParseOLEditionNum(key)
	if !validEd {
		return tempEdition{}, false, 0
	}
	var doc olEditionDoc
	if err := json.Unmarshal(payload, &doc); err != nil {
		return tempEdition{}, false, 0
	}
	var parentWorkNum uint32
	for _, w := range doc.Works {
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
	for _, raw := range doc.ISBN13 {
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
	for _, raw := range doc.ISBN10 {
		if norm, valid := model.NormalizeISBN10(raw); valid {
			if isbn13 != 0 {
				if derived, ok := model.ISBN10To13(norm); ok && derived == isbn13Str {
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

	title := truncateUTF8(model.NormalizeWhitespace(formatSuffix.ReplaceAllString(doc.Title, "")), maxTitleBytes)
	format := mapOLFormat(doc.PhysicalFormat, doc.Title, doc.Pagination)
	var pages uint32
	if format != olarchive.FormatAudiobook && doc.Pages >= 1 && doc.Pages <= maxPlausiblePages {
		pages = uint32(doc.Pages)
	}
	var publisher string
	for _, p := range doc.Publishers {
		if norm := truncateUTF8(model.NormalizeWhitespace(p), maxPublisherBytes); norm != "" {
			publisher = norm
			break
		}
	}
	var lang string
	for _, l := range doc.Languages {
		trimmed := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(l.Key, "/languages/")))
		if trimmed != "" {
			lang = truncateUTF8(trimmed, 32)
			break
		}
	}
	var contribs []olarchive.Contributor
	for _, c := range doc.Contributors {
		if len(contribs) >= maxContribsPerEd {
			break
		}
		name := truncateUTF8(model.NormalizeWhitespace(c.Name), maxAuthorNameBytes)
		role := truncateUTF8(model.NormalizeWhitespace(c.Role), 64)
		if name != "" && role != "" {
			contribs = append(contribs, olarchive.Contributor{Name: name, Role: role})
		}
	}

	return tempEdition{
		olWorkNum: parentWorkNum,
		rec: olarchive.EditionRecord{
			OLEditionNum: edNum,
			Title:        title,
			ISBN13:       isbn13,
			ISBN10:       isbn10,
			Format:       format,
			Pages:        pages,
			PublishYear:  parseYear(doc.PublishDate),
			Publisher:    publisher,
			Language:     lang,
			CoverID:      firstPositiveCover(doc.Covers),
			Contributors: contribs,
			Abridged:     detectAbridged(doc.PhysicalFormat, doc.Title),
		},
	}, true, invalidISBNs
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
// ID + plausible page count, breaking ties by smaller OLEditionNum).
func rankCanonicalEditions(eds []olarchive.EditionRecord, dst []scoredEdition) []scoredEdition {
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
