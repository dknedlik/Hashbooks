package store

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
)

// WorkNumericInfo holds the pointer-free numeric fields of a work.
type WorkNumericInfo struct {
	Moods       model.MoodMask
	GenreThemes model.GenreThemeMask
	Pace        model.Pace
	Focus       model.Focus
	Year        int16
	MedianPages uint32
}

// EditionNumericInfo holds the pointer-free numeric fields of an edition.
type EditionNumericInfo struct {
	Format      model.Format
	Abridged    model.AbridgedState
	PageCount   uint32
	PublishYear int16
}

// CatalogView provides read-only, lock-held access to catalog arenas and maps.
// It is only valid for the duration of the ViewCatalog callback; callers must
// never retain or expose slices backed by store arenas.
type CatalogView struct {
	s *Store
}

// ViewCatalog executes fn while holding s.catalogMu.RLock().
// Callbacks must never acquire slot.mu or searchMu.
func (s *Store) ViewCatalog(fn func(CatalogView)) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	fn(CatalogView{s: s})
}

// WorkNumeric returns the numeric fields of work id with zero heap allocations.
func (cv CatalogView) WorkNumeric(id uint32) (WorkNumericInfo, bool) {
	if !exists(id, len(cv.s.works)) {
		return WorkNumericInfo{}, false
	}
	slot := cv.s.works[id]
	return WorkNumericInfo{
		Moods:       slot.moods,
		GenreThemes: slot.genreThemes,
		Pace:        slot.pace(),
		Focus:       slot.focus(),
		Year:        slot.year,
		MedianPages: slot.medianPages,
	}, true
}

// EditionNumeric returns the numeric fields of edition id with zero heap allocations.
func (cv CatalogView) EditionNumeric(id uint32) (EditionNumericInfo, bool) {
	if !exists(id, len(cv.s.editions)) {
		return EditionNumericInfo{}, false
	}
	e := cv.s.editions[id]
	return EditionNumericInfo{
		Format:      e.format,
		Abridged:    e.abridged,
		PageCount:   e.pageCount,
		PublishYear: e.publishYear,
	}, true
}

// WorkMetaSeries returns SeriesName and SeriesPosition for work id without
// cloning Subjects, Themes, or ContentWarnings (zero heap allocations).
func (cv CatalogView) WorkMetaSeries(id uint32) (seriesName, seriesPos string, ok bool) {
	meta, ok := cv.s.workMeta[id]
	if !ok {
		return "", "", false
	}
	return meta.SeriesName, meta.SeriesPosition, true
}

// WorkTitleContainsFold reports whether strings.Contains(strings.ToLower(work.Title), lowerNeedle)
// is true, without allocating when both title and needle are pure ASCII.
func (cv CatalogView) WorkTitleContainsFold(id uint32, lowerNeedle string) bool {
	if !exists(id, len(cv.s.works)) {
		return false
	}
	return containsFoldBytes(cv.s.workTitleBytes(id), lowerNeedle)
}

// WorkAnyAuthorContainsFold reports whether any author of work id satisfies
// strings.Contains(strings.ToLower(author), lowerNeedle), without allocating
// when author bytes and needle are pure ASCII.
func (cv CatalogView) WorkAnyAuthorContainsFold(id uint32, lowerNeedle string) bool {
	if !exists(id, len(cv.s.works)) {
		return false
	}
	for _, aid := range cv.s.authorIDs(cv.s.works[id]) {
		if containsFoldBytes(cv.s.workAuthorBytes(aid), lowerNeedle) {
			return true
		}
	}
	return false
}

// EditionTitleContainsFold reports whether strings.Contains(strings.ToLower(edition.Title), lowerNeedle)
// is true, without allocating when both title and needle are pure ASCII.
func (cv CatalogView) EditionTitleContainsFold(id uint32, lowerNeedle string) bool {
	if !exists(id, len(cv.s.editions)) {
		return false
	}
	return containsFoldBytes(cv.s.editionBytes(id, edTitle), lowerNeedle)
}

// CompareWorkTitleFold returns cmp.Compare(strings.ToLower(titleA), strings.ToLower(titleB)),
// treating non-existent IDs as empty titles. Zero heap allocations on pure-ASCII titles.
func (cv CatalogView) CompareWorkTitleFold(idA, idB uint32) int {
	var a, b []byte
	if exists(idA, len(cv.s.works)) {
		a = cv.s.workTitleBytes(idA)
	}
	if exists(idB, len(cv.s.works)) {
		b = cv.s.workTitleBytes(idB)
	}
	return compareFoldBytes(a, b)
}

// WorkTitleLowerIfNonASCII returns "" (zero allocations) when the work's title
// is pure ASCII (or missing), and strings.ToLower(title) when it contains any
// non-ASCII byte. Pair with CompareWorkTitlePrelowered to avoid O(N log N)
// Unicode lowercasing inside sort comparators.
func (cv CatalogView) WorkTitleLowerIfNonASCII(id uint32) string {
	if !exists(id, len(cv.s.works)) {
		return ""
	}
	raw := cv.s.workTitleBytes(id)
	for _, b := range raw {
		if b >= utf8.RuneSelf {
			return strings.ToLower(string(raw))
		}
	}
	return ""
}

// CompareWorkTitlePrelowered compares two works identically to CompareWorkTitleFold
// with zero allocations during sort comparisons, using pre-lowered keys for any
// non-ASCII title returned by WorkTitleLowerIfNonASCII.
func (cv CatalogView) CompareWorkTitlePrelowered(idA uint32, lowerA string, idB uint32, lowerB string) int {
	if lowerA != "" && lowerB != "" {
		return cmp.Compare(lowerA, lowerB)
	}
	if lowerA == "" && lowerB == "" {
		var a, b []byte
		if exists(idA, len(cv.s.works)) {
			a = cv.s.workTitleBytes(idA)
		}
		if exists(idB, len(cv.s.works)) {
			b = cv.s.workTitleBytes(idB)
		}
		return compareASCIILowerBytes(a, b)
	}
	if lowerA == "" {
		var a []byte
		if exists(idA, len(cv.s.works)) {
			a = cv.s.workTitleBytes(idA)
		}
		return compareASCIILowerToString(a, lowerB)
	}
	var b []byte
	if exists(idB, len(cv.s.works)) {
		b = cv.s.workTitleBytes(idB)
	}
	return -compareASCIILowerToString(b, lowerA)
}

func compareASCIILowerBytes(a, b []byte) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := asciiLowerByte(a[i]), asciiLowerByte(b[i])
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(a), len(b))
}

func compareASCIILowerToString(a []byte, lowerB string) int {
	n := min(len(a), len(lowerB))
	for i := 0; i < n; i++ {
		ca, cb := asciiLowerByte(a[i]), lowerB[i]
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(a), len(lowerB))
}

// WorksShareAuthorFold reports whether works idA and idB share at least one
// author under strings.EqualFold. Zero heap allocations.
func (cv CatalogView) WorksShareAuthorFold(idA, idB uint32) bool {
	if !exists(idA, len(cv.s.works)) || !exists(idB, len(cv.s.works)) {
		return false
	}
	idsA := cv.s.authorIDs(cv.s.works[idA])
	idsB := cv.s.authorIDs(cv.s.works[idB])
	for _, aid := range idsA {
		for _, bid := range idsB {
			if aid == bid {
				return true
			}
		}
	}
	for _, aid := range idsA {
		ab := cv.s.workAuthorBytes(aid)
		for _, bid := range idsB {
			if equalFoldBytes(ab, cv.s.workAuthorBytes(bid)) {
				return true
			}
		}
	}
	return false
}

// GetWork returns the materialized work for id under the already-held catalogMu.RLock().
func (cv CatalogView) GetWork(id uint32) (model.Work, bool) {
	return cv.s.getWork(id)
}

// GetEdition returns the materialized edition for id under the already-held catalogMu.RLock().
func (cv CatalogView) GetEdition(id uint32) (model.Edition, bool) {
	return cv.s.getEdition(id)
}

// ListEditions returns materialized editions for workID under the already-held
// catalogMu.RLock(), in the same order as Store.ListEditions. It never acquires
// slot.mu or searchMu and returns copies with no arena-backed slices.
func (cv CatalogView) ListEditions(workID uint32) []model.Edition {
	return cv.s.listEditions(workID)
}

// EditionHasContributorFold reports whether editionID has a contributor whose
// Role and Name match role and name under strings.EqualFold. Zero heap allocations.
func (cv CatalogView) EditionHasContributorFold(editionID uint32, role, name string) bool {
	if !exists(editionID, len(cv.s.editions)) {
		return false
	}
	for _, c := range cv.s.editionContribs[editionID] {
		if strings.EqualFold(c.Role, role) && strings.EqualFold(c.Name, name) {
			return true
		}
	}
	return false
}

// EditionAnyContributorContainsFold reports whether editionID has any
// contributor whose Name satisfies strings.Contains(strings.ToLower(name), needleLower),
// without allocating when contributor names are pure ASCII and <= 256 bytes.
func (cv CatalogView) EditionAnyContributorContainsFold(editionID uint32, needleLower string) bool {
	if !exists(editionID, len(cv.s.editions)) {
		return false
	}
	for _, c := range cv.s.editionContribs[editionID] {
		if containsFoldString(c.Name, needleLower) {
			return true
		}
	}
	return false
}

func containsFoldString(haystack, lowerNeedle string) bool {
	if len(haystack) <= 256 {
		var buf [256]byte
		copy(buf[:], haystack)
		return containsFoldBytes(buf[:len(haystack)], lowerNeedle)
	}
	return containsFoldBytes([]byte(haystack), lowerNeedle)
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// containsFoldBytes matches strings.Contains(strings.ToLower(string(haystack)), lowerNeedle)
// identically for all ASCII, Unicode, and invalid UTF-8 inputs in O(n + m) time.
func containsFoldBytes(haystack []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	for i := 0; i < n; i++ {
		c := lowerNeedle[i]
		if c >= utf8.RuneSelf {
			return containsExactTwoWay(strings.ToLower(string(haystack)), lowerNeedle)
		}
		if c >= 'A' && c <= 'Z' {
			// strings.ToLower never emits ASCII uppercase bytes 'A'..'Z'.
			return false
		}
	}
	if len(haystack) < n {
		// Check haystack for non-ASCII bytes before rejecting by byte length,
		// because Unicode lowercasing can expand UTF-8 byte length (e.g. 'Ⱥ' -> 'ⱥ').
		if hasNonASCII(haystack) {
			return containsExactTwoWay(strings.ToLower(string(haystack)), lowerNeedle)
		}
		return false
	}
	if len(haystack) <= 256 {
		var hBuf [256]byte
		for i, b := range haystack {
			if b >= utf8.RuneSelf {
				return containsExactTwoWay(strings.ToLower(string(haystack)), lowerNeedle)
			}
			hBuf[i] = asciiLowerByte(b)
		}
		var nBuf [256]byte
		copy(nBuf[:], lowerNeedle)
		return bytes.Contains(hBuf[:len(haystack)], nBuf[:n])
	}
	// Fast SIMD prefilter on the last needle byte before running Two-Way.
	last := lowerNeedle[n-1]
	tail := haystack[n-1:]
	if bytes.IndexByte(tail, last) < 0 && (last < 'a' || last > 'z' || bytes.IndexByte(tail, last-('a'-'A')) < 0) {
		if hasNonASCII(haystack) {
			return containsExactTwoWay(strings.ToLower(string(haystack)), lowerNeedle)
		}
		return false
	}
	if containsFoldASCIITwoWay(haystack, lowerNeedle) {
		return true
	}
	if hasNonASCII(haystack) {
		return containsExactTwoWay(strings.ToLower(string(haystack)), lowerNeedle)
	}
	return false
}

// containsExactTwoWay reports whether needle occurs in haystack using
// Crochemore-Perrin Two-Way matching with SIMD strings.IndexByte anchor skips:
// strictly O(n + m) worst-case time, O(1) extra space, zero allocations.
func containsExactTwoWay(haystack, needle string) bool {
	m := len(needle)
	if m == 0 {
		return true
	}
	if len(haystack) < m {
		return false
	}
	if m == 1 {
		return strings.IndexByte(haystack, needle[0]) >= 0
	}
	limit := len(haystack) - m

	i1, p1 := maximalSuffix(needle, false)
	i2, p2 := maximalSuffix(needle, true)
	var ell, per int
	if i1 > i2 {
		ell, per = i1, p1
	} else {
		ell, per = i2, p2
	}

	anchor := needle[ell]
	anchorEnd := limit + ell + 1
	if per > ell && per+ell <= m && needle[:ell] == needle[per:per+ell] {
		pos := 0
		memory := 0
		for pos <= limit {
			i := max(ell, memory)
			if i == ell {
				idx := strings.IndexByte(haystack[pos+ell:anchorEnd], anchor)
				if idx < 0 {
					return false
				}
				if idx > 0 {
					pos += idx
					memory = 0
				}
				i++
			}
			for i < m && needle[i] == haystack[pos+i] {
				i++
			}
			if i < m {
				pos += i - ell + 1
				memory = 0
				continue
			}
			j := ell - 1
			for j >= memory && needle[j] == haystack[pos+j] {
				j--
			}
			if j < memory {
				return true
			}
			pos += per
			memory = m - per
		}
		return false
	}

	per = max(ell, m-ell) + 1
	pos := 0
	for pos <= limit {
		idx := strings.IndexByte(haystack[pos+ell:anchorEnd], anchor)
		if idx < 0 {
			return false
		}
		pos += idx
		i := ell + 1
		for i < m && needle[i] == haystack[pos+i] {
			i++
		}
		if i < m {
			pos += i - ell + 1
			continue
		}
		j := ell - 1
		for j >= 0 && needle[j] == haystack[pos+j] {
			j--
		}
		if j < 0 {
			return true
		}
		pos += per
	}
	return false
}

// hasNonASCII reports whether b contains any byte >= utf8.RuneSelf using
// 8-byte SWAR word checks without unsafe.
func hasNonASCII(b []byte) bool {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		if binary.LittleEndian.Uint64(b[i:])&0x8080808080808080 != 0 {
			return true
		}
	}
	for ; i < len(b); i++ {
		if b[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// containsFoldASCIITwoWay reports whether lowerNeedle (non-empty pure-ASCII
// lowercase) occurs in haystack (len >= len(lowerNeedle)) matching ASCII bytes
// case-insensitively and never matching bytes >= utf8.RuneSelf.
// Uses Crochemore-Perrin Two-Way matching with a monotonic SIMD IndexByte
// anchor skip: strictly O(n + m) worst-case time, O(1) extra space, zero allocs.
func containsFoldASCIITwoWay(haystack []byte, lowerNeedle string) bool {
	m := len(lowerNeedle)
	limit := len(haystack) - m

	i1, p1 := maximalSuffix(lowerNeedle, false)
	i2, p2 := maximalSuffix(lowerNeedle, true)
	var ell, per int
	if i1 > i2 {
		ell, per = i1, p1
	} else {
		ell, per = i2, p2
	}

	anchor := lowerNeedle[ell]
	isAlpha := anchor >= 'a' && anchor <= 'z'
	anchorUpper := anchor
	if isAlpha {
		anchorUpper = anchor - ('a' - 'A')
	}
	anchorEnd := limit + ell + 1
	nextL, nextU := -1, len(haystack)
	if isAlpha {
		nextU = -1
	}
	advanceToAnchor := func(pos int) (int, bool) {
		target := pos + ell
		if nextL < target {
			if idx := bytes.IndexByte(haystack[target:anchorEnd], anchor); idx >= 0 {
				nextL = target + idx
			} else {
				nextL = len(haystack)
			}
		}
		if isAlpha && nextU < target {
			if idx := bytes.IndexByte(haystack[target:anchorEnd], anchorUpper); idx >= 0 {
				nextU = target + idx
			} else {
				nextU = len(haystack)
			}
		}
		next := min(nextL, nextU)
		if next >= len(haystack) {
			return 0, false
		}
		return next - ell, true
	}

	if per > ell && per+ell <= m && lowerNeedle[:ell] == lowerNeedle[per:per+ell] {
		pos := 0
		memory := 0
		for pos <= limit {
			i := max(ell, memory)
			if i == ell {
				newPos, ok := advanceToAnchor(pos)
				if !ok {
					return false
				}
				if newPos != pos {
					pos = newPos
					memory = 0
				}
				i++
			}
			for i < m && lowerNeedle[i] == asciiLowerByte(haystack[pos+i]) {
				i++
			}
			if i < m {
				pos += i - ell + 1
				memory = 0
				continue
			}
			j := ell - 1
			for j >= memory && lowerNeedle[j] == asciiLowerByte(haystack[pos+j]) {
				j--
			}
			if j < memory {
				return true
			}
			pos += per
			memory = m - per
		}
		return false
	}

	per = max(ell, m-ell) + 1
	pos := 0
	for pos <= limit {
		var ok bool
		pos, ok = advanceToAnchor(pos)
		if !ok {
			return false
		}
		i := ell + 1
		for i < m && lowerNeedle[i] == asciiLowerByte(haystack[pos+i]) {
			i++
		}
		if i < m {
			pos += i - ell + 1
			continue
		}
		j := ell - 1
		for j >= 0 && lowerNeedle[j] == asciiLowerByte(haystack[pos+j]) {
			j--
		}
		if j < 0 {
			return true
		}
		pos += per
	}
	return false
}

// maximalSuffix returns the 0-based start index and period of the maximal
// suffix of pat under '<' (ge=false) or '>' (ge=true).
func maximalSuffix(pat string, ge bool) (int, int) {
	n := len(pat)
	ms := -1
	j := 0
	k := 1
	p := 1
	for j+k < n {
		a := pat[j+k]
		b := pat[ms+k]
		if a == b {
			if k == p {
				j += p
				k = 1
			} else {
				k++
			}
		} else if (a < b) != ge {
			j += k
			k = 1
			p = j - ms
		} else {
			ms = j
			j = ms + 1
			k = 1
			p = 1
		}
	}
	return ms + 1, p
}

// compareFoldBytes matches cmp.Compare(strings.ToLower(string(a)), strings.ToLower(string(b)))
// identically for all ASCII, Unicode, and invalid UTF-8 inputs.
func compareFoldBytes(a, b []byte) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return cmp.Compare(strings.ToLower(string(a)), strings.ToLower(string(b)))
		}
		la, lb := asciiLowerByte(ca), asciiLowerByte(cb)
		if la != lb {
			return cmp.Compare(la, lb)
		}
	}
	// All bytes in [:n] are pure ASCII and equal after lowercasing.
	// strings.ToLower of any non-empty byte slice is always non-empty,
	// so length comparison matches lexicographical order on the remaining tail.
	return cmp.Compare(len(a), len(b))
}

// equalFoldBytes matches strings.EqualFold(string(s), string(t)) identically
// for all ASCII, Unicode, and invalid UTF-8 inputs with zero heap allocations.
func equalFoldBytes(s, t []byte) bool {
	i := 0
	for ; i < len(s) && i < len(t); i++ {
		sr, tr := s[i], t[i]
		if sr|tr >= utf8.RuneSelf {
			return equalFoldUTF8(s[i:], t[i:])
		}
		if tr == sr {
			continue
		}
		if tr < sr {
			tr, sr = sr, tr
		}
		if 'A' <= sr && sr <= 'Z' && tr == sr+'a'-'A' {
			continue
		}
		return false
	}
	return len(s) == len(t)
}

func equalFoldUTF8(s, t []byte) bool {
	for len(s) > 0 && len(t) > 0 {
		var sr, tr rune
		var size int
		if s[0] < utf8.RuneSelf {
			sr, s = rune(s[0]), s[1:]
		} else {
			sr, size = utf8.DecodeRune(s)
			s = s[size:]
		}
		if t[0] < utf8.RuneSelf {
			tr, t = rune(t[0]), t[1:]
		} else {
			tr, size = utf8.DecodeRune(t)
			t = t[size:]
		}
		if tr == sr {
			continue
		}
		if tr < sr {
			tr, sr = sr, tr
		}
		if tr < utf8.RuneSelf {
			if 'A' <= sr && sr <= 'Z' && tr == sr+'a'-'A' {
				continue
			}
			return false
		}
		r := unicode.SimpleFold(sr)
		for r != sr && r < tr {
			r = unicode.SimpleFold(r)
		}
		if r == tr {
			continue
		}
		return false
	}
	return len(s) == len(t)
}
