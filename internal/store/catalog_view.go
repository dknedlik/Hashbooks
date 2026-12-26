package store

import (
	"cmp"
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

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// containsFoldBytes matches strings.Contains(strings.ToLower(string(haystack)), lowerNeedle)
// identically for all ASCII, Unicode, and invalid UTF-8 inputs.
func containsFoldBytes(haystack []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	for i := 0; i < n; i++ {
		c := lowerNeedle[i]
		if c >= utf8.RuneSelf {
			return strings.Contains(strings.ToLower(string(haystack)), lowerNeedle)
		}
		if c >= 'A' && c <= 'Z' {
			// strings.ToLower never emits ASCII uppercase bytes 'A'..'Z'.
			return false
		}
	}
	// Check haystack for any non-ASCII byte (e.g. 'İ' -> "i\u0307" can break
	// naive byte-by-byte matching even when lowerNeedle is pure ASCII).
	for _, b := range haystack {
		if b >= utf8.RuneSelf {
			return strings.Contains(strings.ToLower(string(haystack)), lowerNeedle)
		}
	}
	if len(haystack) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		if asciiLowerByte(haystack[i]) != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if asciiLowerByte(haystack[i+j]) != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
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
