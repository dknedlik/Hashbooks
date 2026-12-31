package store

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
)

// WorkNumericInfo holds the pointer-free numeric fields of a work.
type WorkNumericInfo struct {
	GenreThemes    model.GenreThemeMask
	MedianPages    uint32
	Year           int16
	ReadingProfile model.ReadingProfile
	ToneMask       model.ToneMask
	Classified     bool
}

// EditionNumericInfo holds the pointer-free numeric fields of an edition.
type EditionNumericInfo struct {
	Format       model.Format
	Abridged     model.AbridgedState
	PageCount    uint32
	AudioSeconds uint32
	PublishYear  int16
}

// EffectiveEditionNumericInfo holds the pointer-free numeric and cover fields
// of a read-only effective edition projection (resolving editionID == 0 to the
// work's reference edition and applying delta inheritance rules).
type EffectiveEditionNumericInfo struct {
	CoverSHA256        [32]byte
	EditionID          uint32
	PageCount          uint32
	AudioSeconds       uint32
	OpenLibraryCoverID uint32
	PublishYear        int16
	Format             model.Format
	Abridged           model.AbridgedState
	Flags              uint8
	HasCover           bool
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

// WorkNumeric returns the numeric fields of global L1 work id with zero heap allocations.
func (cv CatalogView) WorkNumeric(id uint32) (WorkNumericInfo, bool) {
	return cv.WorkNumericForUser(id, 0)
}

// WorkNumericForUser returns the numeric fields of workID if visible to viewerID
// (viewerID == 0 sees global L1 only). Zero heap allocations.
func (cv CatalogView) WorkNumericForUser(workID, viewerID uint32) (WorkNumericInfo, bool) {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return WorkNumericInfo{}, false
	}
	slot := cv.s.works[workID]
	return WorkNumericInfo{
		GenreThemes:    slot.genreThemes,
		MedianPages:    slot.medianPages,
		Year:           slot.year,
		ReadingProfile: slot.readingProfile,
		ToneMask:       slot.toneMask,
		Classified:     slot.classified(),
	}, true
}

// EditionNumeric returns the numeric fields of global L1 edition id with zero heap allocations.
func (cv CatalogView) EditionNumeric(id uint32) (EditionNumericInfo, bool) {
	return cv.EditionNumericForUser(id, 0)
}

// EditionNumericForUser returns the numeric fields of editionID if visible to
// viewerID (viewerID == 0 sees global L1 only). Zero heap allocations.
func (cv CatalogView) EditionNumericForUser(editionID, viewerID uint32) (EditionNumericInfo, bool) {
	if !cv.EditionVisibleTo(editionID, viewerID) {
		return EditionNumericInfo{}, false
	}
	e := cv.s.editions[editionID]
	return EditionNumericInfo{
		Format:       e.format,
		Abridged:     e.abridged,
		PageCount:    e.pageCount,
		AudioSeconds: e.audioSeconds,
		PublishYear:  e.publishYear,
	}, true
}

// WorkTitleBytesForUser returns the borrowed arena slice for workID's Title if
// visible to viewerID (viewerID == 0 sees global L1 only).
// Valid ONLY for the duration of the ViewCatalog callback; callers must never
// retain or mutate the returned slice.
func (cv CatalogView) WorkTitleBytesForUser(workID, viewerID uint32) []byte {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return nil
	}
	b := cv.s.workTitleBytes(workID)
	return b[:len(b):len(b)]
}

// WorkKeyForUser returns workID's canonical Key if visible to viewerID
// (viewerID == 0 sees global L1 only).
func (cv CatalogView) WorkKeyForUser(workID, viewerID uint32) (string, bool) {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return "", false
	}
	return string(cv.s.workKeyBytes(workID)), true
}

// WorkAuthorsForUser returns a cloned slice of authors for workID if visible
// to viewerID (viewerID == 0 sees global L1 only), handling both global
// interned authors and user-local privateWorkAuthors.
func (cv CatalogView) WorkAuthorsForUser(workID, viewerID uint32) []string {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return nil
	}
	slot := cv.s.works[workID]
	if !slot.hasAuthors() {
		return nil
	}
	if cv.s.workOwners[workID] != 0 {
		if priv := cv.s.privateWorkAuthors[workID]; len(priv) > 0 {
			return slices.Clone(priv)
		}
		return []string{}
	}
	ids := cv.s.authorIDs(slot)
	out := make([]string, len(ids))
	for i, aid := range ids {
		out[i] = string(cv.s.workAuthorBytes(aid))
	}
	return out
}

// WorkVisibleTo reports whether workID exists, is not scrubbed, and is visible
// to userID (global L1 work or owned by userID). Zero heap allocations.
func (cv CatalogView) WorkVisibleTo(workID, userID uint32) bool {
	if !exists(workID, len(cv.s.works)) || cv.s.works[workID].isScrubbed() {
		return false
	}
	owner := cv.s.workOwners[workID]
	return owner == 0 || (userID != 0 && owner == userID)
}

// EditionVisibleTo reports whether editionID exists, is not scrubbed, and both
// the edition and its parent work are visible to userID. Zero heap allocations.
func (cv CatalogView) EditionVisibleTo(editionID, userID uint32) bool {
	if !exists(editionID, len(cv.s.editions)) || cv.s.editions[editionID].isScrubbed() {
		return false
	}
	e := cv.s.editions[editionID]
	if !cv.WorkVisibleTo(e.workID, userID) {
		return false
	}
	owner := cv.s.editionOwners[editionID]
	return owner == 0 || (userID != 0 && owner == userID)
}

// IsWorkCoverLocked reports whether global L1 workID exists and has WorkFlagCoverLocked set.
// Zero heap allocations.
func (cv CatalogView) IsWorkCoverLocked(workID uint32) bool {
	if !cv.WorkVisibleTo(workID, 0) {
		return false
	}
	return cv.s.works[workID].coverLocked()
}

// ReferenceEditionID returns the reference edition ID for global L1 workID, or 0 if none.
// Zero heap allocations.
func (cv CatalogView) ReferenceEditionID(workID uint32) uint32 {
	return cv.ReferenceEditionIDForUser(workID, 0)
}

// ReferenceEditionIDForUser returns the reference edition ID for workID if
// workID is visible to viewerID (viewerID == 0 sees global L1 only).
// Zero heap allocations.
func (cv CatalogView) ReferenceEditionIDForUser(workID, viewerID uint32) uint32 {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return 0
	}
	return cv.s.referenceEditionID[workID]
}

// EditionFlags returns the persisted model.Edition.Flags bitmask for global L1
// editionID, or 0 if editionID does not exist or is private. Zero heap allocations.
func (cv CatalogView) EditionFlags(editionID uint32) uint8 {
	if !cv.EditionVisibleTo(editionID, 0) {
		return 0
	}
	return cv.s.editions[editionID].flags
}

func (cv CatalogView) resolveEffectiveEditionForUser(workID, editionID, viewerID uint32) (resolvedID, refID uint32, ed editionSlot, inheritDelta bool, ok bool) {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return 0, 0, editionSlot{}, false, false
	}
	refID = cv.s.referenceEditionID[workID]
	resolvedID = editionID
	if resolvedID == 0 {
		resolvedID = refID
	}
	if !cv.EditionVisibleTo(resolvedID, viewerID) {
		return 0, 0, editionSlot{}, false, false
	}
	ed = cv.s.editions[resolvedID]
	if ed.workID != workID {
		return 0, 0, editionSlot{}, false, false
	}
	// A user-local EditionFlagDelta on a global work still inherits missing fields
	// from the global work's ReferenceEdition (visible to viewerID).
	inheritDelta = ed.flags&model.EditionFlagDelta != 0 &&
		ed.flags&model.EditionFlagReference == 0 &&
		refID != 0 && refID != resolvedID &&
		cv.EditionVisibleTo(refID, viewerID)
	return resolvedID, refID, ed, inheritDelta, true
}

func (cv CatalogView) effectiveNumericFromResolved(resolvedID, refID uint32, ed editionSlot, inheritDelta bool) EffectiveEditionNumericInfo {
	pageCount := ed.pageCount
	coverSHA := cv.s.editionCovers[resolvedID]
	olCoverID := ed.openLibraryCoverID
	if inheritDelta {
		ref := cv.s.editions[refID]
		if coverSHA == [32]byte{} && olCoverID == 0 {
			coverSHA = cv.s.editionCovers[refID]
			olCoverID = ref.openLibraryCoverID
		}
		if pageCount == 0 && ed.format != model.FormatAudiobook {
			pageCount = ref.pageCount
		}
	}
	return EffectiveEditionNumericInfo{
		CoverSHA256:        coverSHA,
		EditionID:          resolvedID,
		PageCount:          pageCount,
		AudioSeconds:       ed.audioSeconds,
		OpenLibraryCoverID: olCoverID,
		PublishYear:        ed.publishYear,
		Format:             ed.format,
		Abridged:           ed.abridged,
		Flags:              ed.flags,
		HasCover:           coverSHA != [32]byte{} || olCoverID != 0,
	}
}

// EffectiveEditionNumeric returns an allocation-free read-only projection of
// the effective numeric and cover fields for global L1 (workID, editionID).
//
// Resolution and inheritance rules (shared with EffectiveEdition):
//   - If editionID == 0, resolves to ReferenceEditionID(workID) if nonzero.
//   - If the resolved edition has EditionFlagDelta (non-reference) and workID has
//     a reference edition:
//   - Cover (CoverSHA256 / OpenLibraryCoverID) is inherited ONLY when both are zero.
//   - PageCount is inherited ONLY when PageCount == 0 and Format != FormatAudiobook.
//   - AudioSeconds, PublishYear, Abridged, Format, and Flags are NEVER inherited.
func (cv CatalogView) EffectiveEditionNumeric(workID, editionID uint32) (EffectiveEditionNumericInfo, bool) {
	return cv.EffectiveEditionNumericForUser(workID, editionID, 0)
}

// EffectiveEditionNumericForUser returns an allocation-free read-only
// projection of the effective numeric and cover fields for (workID, editionID)
// visible to viewerID (viewerID == 0 sees global L1 only).
func (cv CatalogView) EffectiveEditionNumericForUser(workID, editionID, viewerID uint32) (EffectiveEditionNumericInfo, bool) {
	resolvedID, refID, ed, inheritDelta, ok := cv.resolveEffectiveEditionForUser(workID, editionID, viewerID)
	if !ok {
		return EffectiveEditionNumericInfo{}, false
	}
	return cv.effectiveNumericFromResolved(resolvedID, refID, ed, inheritDelta), true
}

// EffectiveEdition returns a full read-only projected model.Edition for global
// L1 (workID, editionID) using the same resolution and delta-inheritance rules
// as EffectiveEditionNumeric, plus Title inheritance when the delta edition's
// Title is empty.
//
// Identifiers (ISBN13, ISBN10, ASIN, OpenLibraryKey, GoodreadsID), AudioSeconds,
// Publisher, PublishYear, Abridged, Language, and Contributors are NEVER inherited.
//
// IMPORTANT: The returned model.Edition is a read-only projection and MUST NEVER
// be written back via Store.PutEdition.
func (cv CatalogView) EffectiveEdition(workID, editionID uint32) (model.Edition, bool) {
	return cv.EffectiveEditionForUser(workID, editionID, 0)
}

// EffectiveEditionForUser returns a full read-only projected model.Edition for
// (workID, editionID) visible to viewerID (viewerID == 0 sees global L1 only).
func (cv CatalogView) EffectiveEditionForUser(workID, editionID, viewerID uint32) (model.Edition, bool) {
	resolvedID, refID, ed, inheritDelta, ok := cv.resolveEffectiveEditionForUser(workID, editionID, viewerID)
	if !ok {
		return model.Edition{}, false
	}
	num := cv.effectiveNumericFromResolved(resolvedID, refID, ed, inheritDelta)
	out, ok := cv.s.getEditionLocked(resolvedID)
	if !ok {
		return model.Edition{}, false
	}
	out.PageCount = num.PageCount
	out.CoverSHA256 = num.CoverSHA256
	out.OpenLibraryCoverID = num.OpenLibraryCoverID
	if inheritDelta && out.Title == "" {
		out.Title = string(cv.s.editionBytes(refID, edTitle))
	}
	return out, true
}

// LookupWorkByKeyOrAlias resolves either a canonical Work.Key or a merged alias
// key to its work ID under the already-held catalogMu.RLock(). Zero allocations
// for already-canonical keys.
func (cv CatalogView) LookupWorkByKeyOrAlias(key string) (uint32, bool) {
	if key == "" {
		return 0, false
	}
	key = model.CanonicalWorkKey(key)
	if id := cv.s.workKeyHash.find(key, cv.s.workKeyBytes); id != 0 {
		return id, true
	}
	if aid := cv.s.mergedAliasHash.find(key, cv.s.mergedAliasKeyBytes); aid != 0 {
		return cv.s.mergedAliases[aid].targetWorkID, true
	}
	return 0, false
}

// LookupISBNAlias resolves a canonical uint64 ISBN-13 in the immutable seed-time
// isbn_aliases table under catalogMu.RLock(). Zero heap allocations.
func (cv CatalogView) LookupISBNAlias(isbn13 uint64) (workID uint32, ok bool) {
	return cv.s.lookupISBNAliasLocked(isbn13)
}

// LookupTitleAliases invokes fn for every immutable seed-time title alias whose
// normalized title equals normTitle byte-for-byte (hash collisions are filtered
// by full byte equality). Stops early when fn returns false.
//
// Zero heap allocations.
//
// IMPORTANT: normAuthor is a borrowed slice backed by Store.titleAliasArena and
// is valid ONLY for the duration of the fn callback. Callers MUST NOT retain,
// expose, or mutate normAuthor beyond fn.
func (cv CatalogView) LookupTitleAliases(normTitle string, fn func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool) {
	if fn == nil || normTitle == "" || len(cv.s.titleAliasBuckets) == 0 {
		return
	}
	mask := uint64(len(cv.s.titleAliasBuckets) - 1)
	b := fnv64a(normTitle) & mask
	arena := cv.s.titleAliasArena
	entries := cv.s.titleAliases
	for idx := cv.s.titleAliasBuckets[b]; idx != 0; idx = entries[idx].next {
		e := entries[idx]
		if int(e.titleLen) != len(normTitle) {
			continue
		}
		if string(arena[e.titleOff:e.titleOff+uint32(e.titleLen)]) != normTitle {
			continue
		}
		var auth []byte
		if e.authLen > 0 {
			auth = arena[e.authOff : e.authOff+uint32(e.authLen) : e.authOff+uint32(e.authLen)]
		}
		if !fn(auth, e.workID, e.kind) {
			return
		}
	}
}

// LookupKeyOverride resolves an immutable seed-time KeyOverride by FromKey
// under catalogMu.RLock(). Zero heap allocations for canonical keys and bare
// "OL<digits>W" keys.
func (cv CatalogView) LookupKeyOverride(fromKey string) (model.KeyOverride, bool) {
	if fromKey == "" || len(cv.s.keyOverrideByFrom) == 0 {
		return model.KeyOverride{}, false
	}
	if idx, ok := cv.s.keyOverrideByFrom[fromKey]; ok {
		return cv.s.keyOverrides[idx], true
	}
	trimmed := strings.TrimSpace(fromKey)
	if trimmed != fromKey {
		if idx, ok := cv.s.keyOverrideByFrom[trimmed]; ok {
			return cv.s.keyOverrides[idx], true
		}
	}
	const olPrefix = "/works/"
	if len(trimmed) >= 4 && len(trimmed) <= model.MaxKeyOverrideKeyBytes-len(olPrefix) &&
		trimmed[0] == 'O' && trimmed[1] == 'L' && trimmed[len(trimmed)-1] == 'W' {
		for i := 2; i < len(trimmed)-1; i++ {
			if trimmed[i] < '0' || trimmed[i] > '9' {
				return model.KeyOverride{}, false
			}
		}
		var buf [model.MaxKeyOverrideKeyBytes]byte
		copy(buf[:], olPrefix)
		n := len(olPrefix) + copy(buf[len(olPrefix):], trimmed)
		if idx, ok := cv.s.keyOverrideByFrom[string(buf[:n])]; ok {
			return cv.s.keyOverrides[idx], true
		}
	}
	return model.KeyOverride{}, false
}

// ISBNAliasCount returns the number of entries in the immutable isbn_aliases table.
func (cv CatalogView) ISBNAliasCount() int {
	return len(cv.s.isbnAliases)
}

// TitleAliasCount returns the number of entries in the immutable title_aliases table.
func (cv CatalogView) TitleAliasCount() int {
	if len(cv.s.titleAliases) <= 1 {
		return 0
	}
	return len(cv.s.titleAliases) - 1
}

// KeyOverrideCount returns the number of entries in the immutable key_overrides table.
func (cv CatalogView) KeyOverrideCount() int {
	return len(cv.s.keyOverrides)
}

// EditionLanguageEqualsFold reports whether global L1 editionID's Language matches lang
// under strings.EqualFold. Zero heap allocations.
func (cv CatalogView) EditionLanguageEqualsFold(editionID uint32, lang string) bool {
	return cv.EditionLanguageEqualsFoldForUser(editionID, 0, lang)
}

// EditionLanguageEqualsFoldForUser reports whether editionID's Language matches
// lang under strings.EqualFold if visible to viewerID (viewerID == 0 sees global L1 only).
// Zero heap allocations.
func (cv CatalogView) EditionLanguageEqualsFoldForUser(editionID, viewerID uint32, lang string) bool {
	if !cv.EditionVisibleTo(editionID, viewerID) {
		return false
	}
	return equalFoldBytesToString(cv.s.editionBytes(editionID, edLanguage), lang)
}

// EditionLanguageBytes returns the borrowed arena slice for global L1 editionID's Language.
// Valid ONLY for the duration of the ViewCatalog callback; callers must never
// retain or mutate the returned slice.
func (cv CatalogView) EditionLanguageBytes(editionID uint32) []byte {
	return cv.EditionLanguageBytesForUser(editionID, 0)
}

// EditionLanguageBytesForUser returns the borrowed arena slice for editionID's
// Language if visible to viewerID (viewerID == 0 sees global L1 only).
// Valid ONLY for the duration of the ViewCatalog callback; callers must never
// retain or mutate the returned slice.
func (cv CatalogView) EditionLanguageBytesForUser(editionID, viewerID uint32) []byte {
	if !cv.EditionVisibleTo(editionID, viewerID) {
		return nil
	}
	b := cv.s.editionBytes(editionID, edLanguage)
	return b[:len(b):len(b)]
}

// WorkMetaSeries returns SeriesName and SeriesPosition for global L1 work id without
// cloning Subjects, Themes, or ContentWarnings (zero heap allocations).
func (cv CatalogView) WorkMetaSeries(id uint32) (seriesName, seriesPos string, ok bool) {
	return cv.WorkMetaSeriesForUser(id, 0)
}

// WorkMetaSeriesForUser returns SeriesName and SeriesPosition for work id if
// visible to viewerID (viewerID == 0 sees global L1 only). Zero heap allocations.
func (cv CatalogView) WorkMetaSeriesForUser(id, viewerID uint32) (seriesName, seriesPos string, ok bool) {
	if !cv.WorkVisibleTo(id, viewerID) {
		return "", "", false
	}
	meta, ok := cv.s.workMeta[id]
	if !ok {
		return "", "", false
	}
	return meta.SeriesName, meta.SeriesPosition, true
}

// WorkTitleContainsFold reports whether strings.Contains(strings.ToLower(work.Title), lowerNeedle)
// is true for global L1 work id, without allocating when both title and needle are pure ASCII.
func (cv CatalogView) WorkTitleContainsFold(id uint32, lowerNeedle string) bool {
	return cv.WorkTitleContainsFoldForUser(id, 0, lowerNeedle)
}

// WorkTitleContainsFoldForUser reports whether strings.Contains(strings.ToLower(work.Title), lowerNeedle)
// is true for work id visible to viewerID (viewerID == 0 sees global L1 only),
// without allocating when both title and needle are pure ASCII.
func (cv CatalogView) WorkTitleContainsFoldForUser(id, viewerID uint32, lowerNeedle string) bool {
	if !cv.WorkVisibleTo(id, viewerID) {
		return false
	}
	return containsFoldBytes(cv.s.workTitleBytes(id), lowerNeedle)
}

// WorkAnyAuthorContainsFold reports whether any author of global L1 work id satisfies
// strings.Contains(strings.ToLower(author), lowerNeedle), without allocating
// when author bytes and needle are pure ASCII.
func (cv CatalogView) WorkAnyAuthorContainsFold(id uint32, lowerNeedle string) bool {
	return cv.WorkAnyAuthorContainsFoldForUser(id, 0, lowerNeedle)
}

// WorkAnyAuthorContainsFoldForUser reports whether any author of workID
// (global interned authors or user-local privateWorkAuthors) visible to
// viewerID satisfies strings.Contains(strings.ToLower(author), lowerNeedle).
// Callers must pass an already-lowercased lowerNeedle to avoid redundant
// per-row Unicode lowercasing in hot loops.
func (cv CatalogView) WorkAnyAuthorContainsFoldForUser(workID, viewerID uint32, lowerNeedle string) bool {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return false
	}
	if cv.s.workOwners[workID] != 0 {
		for _, name := range cv.s.privateWorkAuthors[workID] {
			if containsFoldString(name, lowerNeedle) {
				return true
			}
		}
		return false
	}
	for _, aid := range cv.s.authorIDs(cv.s.works[workID]) {
		if containsFoldBytes(cv.s.workAuthorBytes(aid), lowerNeedle) {
			return true
		}
	}
	return false
}

func lowercaseASCIIFast(q string) string {
	for i := 0; i < len(q); i++ {
		c := q[i]
		if c >= utf8.RuneSelf || (c >= 'A' && c <= 'Z') {
			return strings.ToLower(q)
		}
	}
	return q
}

// WorkHasAuthorForUser reports whether any author of workID (global interned
// authors or user-local privateWorkAuthors) visible to viewerID contains query
// case-insensitively. Zero heap allocations when query is already lowercase
// pure ASCII and author bytes are pure ASCII (<= 256 bytes for private authors).
func (cv CatalogView) WorkHasAuthorForUser(workID, viewerID uint32, query string) bool {
	return cv.WorkAnyAuthorContainsFoldForUser(workID, viewerID, lowercaseASCIIFast(query))
}

// EditionTitleContainsFold reports whether strings.Contains(strings.ToLower(edition.Title), lowerNeedle)
// is true for global L1 edition id, without allocating when both title and needle are pure ASCII.
func (cv CatalogView) EditionTitleContainsFold(id uint32, lowerNeedle string) bool {
	return cv.EditionTitleContainsFoldForUser(id, 0, lowerNeedle)
}

// EditionTitleContainsFoldForUser reports whether strings.Contains(strings.ToLower(edition.Title), lowerNeedle)
// is true for edition id visible to viewerID (viewerID == 0 sees global L1 only).
func (cv CatalogView) EditionTitleContainsFoldForUser(id, viewerID uint32, lowerNeedle string) bool {
	if !cv.EditionVisibleTo(id, viewerID) {
		return false
	}
	return containsFoldBytes(cv.s.editionBytes(id, edTitle), lowerNeedle)
}

// CompareWorkTitleFold returns cmp.Compare(strings.ToLower(titleA), strings.ToLower(titleB)),
// treating non-existent or private IDs as empty titles. Zero heap allocations on pure-ASCII titles.
func (cv CatalogView) CompareWorkTitleFold(idA, idB uint32) int {
	return cv.CompareWorkTitleForUser(idA, idB, 0)
}

// CompareWorkTitleForUser returns cmp.Compare(strings.ToLower(titleA), strings.ToLower(titleB))
// for works visible to viewerID (viewerID == 0 sees global L1 only), treating
// invisible or non-existent IDs as empty titles. Zero heap allocations on pure-ASCII titles.
func (cv CatalogView) CompareWorkTitleForUser(a, b, viewerID uint32) int {
	var ta, tb []byte
	if cv.WorkVisibleTo(a, viewerID) {
		ta = cv.s.workTitleBytes(a)
	}
	if cv.WorkVisibleTo(b, viewerID) {
		tb = cv.s.workTitleBytes(b)
	}
	return compareFoldBytes(ta, tb)
}

// WorkTitleLowerIfNonASCII returns "" (zero allocations) when global L1 work's title
// is pure ASCII (or missing/private), and strings.ToLower(title) when it contains any
// non-ASCII byte. Pair with CompareWorkTitlePrelowered to avoid O(N log N)
// Unicode lowercasing inside sort comparators.
func (cv CatalogView) WorkTitleLowerIfNonASCII(id uint32) string {
	return cv.WorkTitleLowerIfNonASCIIForUser(id, 0)
}

// WorkTitleLowerIfNonASCIIForUser returns "" (zero allocations) when work id's
// title (visible to viewerID) is pure ASCII (or missing/invisible), and
// strings.ToLower(title) when it contains any non-ASCII byte.
func (cv CatalogView) WorkTitleLowerIfNonASCIIForUser(id, viewerID uint32) string {
	if !cv.WorkVisibleTo(id, viewerID) {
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

// CompareWorkTitlePrelowered compares two global L1 works identically to CompareWorkTitleFold
// with zero allocations during sort comparisons, using pre-lowered keys for any
// non-ASCII title returned by WorkTitleLowerIfNonASCII.
func (cv CatalogView) CompareWorkTitlePrelowered(idA uint32, lowerA string, idB uint32, lowerB string) int {
	return cv.CompareWorkTitlePreloweredForUser(idA, lowerA, idB, lowerB, 0)
}

// CompareWorkTitlePreloweredForUser compares two works visible to viewerID
// identically to CompareWorkTitleForUser with zero allocations during sort
// comparisons, using pre-lowered keys from WorkTitleLowerIfNonASCIIForUser.
// Invisible or non-existent IDs are always treated as empty titles even if the
// caller passes non-empty pre-lowered strings.
func (cv CatalogView) CompareWorkTitlePreloweredForUser(idA uint32, lowerA string, idB uint32, lowerB string, viewerID uint32) int {
	visA := cv.WorkVisibleTo(idA, viewerID)
	visB := cv.WorkVisibleTo(idB, viewerID)
	if !visA {
		lowerA = ""
	}
	if !visB {
		lowerB = ""
	}
	if lowerA != "" && lowerB != "" {
		return cmp.Compare(lowerA, lowerB)
	}
	if lowerA == "" && lowerB == "" {
		var a, b []byte
		if visA {
			a = cv.s.workTitleBytes(idA)
		}
		if visB {
			b = cv.s.workTitleBytes(idB)
		}
		return compareASCIILowerBytes(a, b)
	}
	if lowerA == "" {
		var a []byte
		if visA {
			a = cv.s.workTitleBytes(idA)
		}
		return compareASCIILowerToString(a, lowerB)
	}
	var b []byte
	if visB {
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

func (cv CatalogView) primaryAuthorForUser(workID, viewerID uint32, scratch *[256]byte) (aid uint32, raw []byte, hasGlobalID bool) {
	if !cv.WorkVisibleTo(workID, viewerID) {
		return 0, nil, false
	}
	slot := cv.s.works[workID]
	if !slot.hasAuthors() {
		return 0, nil, false
	}
	if cv.s.workOwners[workID] != 0 {
		priv := cv.s.privateWorkAuthors[workID]
		if len(priv) == 0 {
			return 0, nil, false
		}
		s := priv[0]
		if len(s) <= len(scratch) {
			n := copy(scratch[:], s)
			return 0, scratch[:n], false
		}
		return 0, []byte(s), false
	}
	ids := cv.s.authorIDs(slot)
	if len(ids) == 0 {
		return 0, nil, false
	}
	return ids[0], cv.s.workAuthorBytes(ids[0]), true
}

// WorkHasAuthor reports whether global L1 workID exists and has a primary
// author with a non-empty sort key. Zero heap allocations.
func (cv CatalogView) WorkHasAuthor(workID uint32) bool {
	return cv.WorkHasPrimaryAuthorForUser(workID, 0)
}

// WorkHasPrimaryAuthorForUser reports whether workID visible to viewerID
// (viewerID == 0 sees global L1 only) exists and has a primary author
// (global interned or privateWorkAuthors) with a non-empty sort key.
func (cv CatalogView) WorkHasPrimaryAuthorForUser(workID, viewerID uint32) bool {
	var buf [256]byte
	_, raw, _ := cv.primaryAuthorForUser(workID, viewerID, &buf)
	p, s := splitAuthorSortKey(raw)
	return len(p) > 0 || len(s) > 0
}

// CompareWorkPrimaryAuthor compares two global L1 works by their primary author
// (authors[0]) using a bookshelf surname-first sort key with case-insensitive
// Unicode folding and zero heap allocations:
//   - Comma-inverted names ("Dumas, Alexandre", "Brontë, Charlotte") use the
//     prefix before the comma as the primary (surname) key and the remainder
//     as the secondary (given-name) key, ignoring trailing comma-separated
//     generational/title suffixes ("Alexandre Dumas, père", "King, Martin Luther, Jr.").
//   - Space-separated names ("Alexandre Dumas", "Martin Luther King Jr.") skip
//     trailing generational/title suffixes to locate the surname token, with
//     the leading given-name prefix as the secondary key.
//   - Single-token names ("Homer", "Sophocles", "Plato") compare by that token.
//   - Authorless works compare equal (0) to each other and sort after authored
//     works (+1 when a is authorless, -1 when b is authorless).
func (cv CatalogView) CompareWorkPrimaryAuthor(idA, idB uint32) int {
	return cv.CompareWorkPrimaryAuthorForUser(idA, idB, 0)
}

// CompareWorkPrimaryAuthorForUser compares two works visible to viewerID
// (viewerID == 0 sees global L1 only) by their primary author using the same
// bookshelf surname-first sort key as CompareWorkPrimaryAuthor, handling both
// global interned authors and user-local privateWorkAuthors.
func (cv CatalogView) CompareWorkPrimaryAuthorForUser(a, b, viewerID uint32) int {
	if a == b {
		return 0
	}
	var bufA, bufB [256]byte
	aidA, rawA, globalA := cv.primaryAuthorForUser(a, viewerID, &bufA)
	aidB, rawB, globalB := cv.primaryAuthorForUser(b, viewerID, &bufB)
	if globalA && globalB && aidA == aidB {
		return 0
	}
	pA, sA := splitAuthorSortKey(rawA)
	pB, sB := splitAuthorSortKey(rawB)
	emptyA := len(pA) == 0 && len(sA) == 0
	emptyB := len(pB) == 0 && len(sB) == 0
	if emptyA && emptyB {
		return 0
	}
	if emptyA {
		return 1
	}
	if emptyB {
		return -1
	}
	if order := compareFoldBytes(pA, pB); order != 0 {
		return order
	}
	return compareFoldBytes(sA, sB)
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func trimSpace(b []byte) []byte {
	start := 0
	for start < len(b) {
		if b[start] < utf8.RuneSelf {
			if !isASCIISpace(b[start]) {
				break
			}
			start++
			continue
		}
		r, size := utf8.DecodeRune(b[start:])
		if !unicode.IsSpace(r) {
			break
		}
		start += size
	}
	end := len(b)
	for end > start {
		if b[end-1] < utf8.RuneSelf {
			if !isASCIISpace(b[end-1]) {
				break
			}
			end--
			continue
		}
		r, size := utf8.DecodeLastRune(b[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return b[start:end]
}

// indexSpace returns the byte index of the first Unicode whitespace rune in b,
// or len(b) if none is found.
func indexSpace(b []byte) int {
	for i := 0; i < len(b); {
		if b[i] < utf8.RuneSelf {
			if isASCIISpace(b[i]) {
				return i
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if unicode.IsSpace(r) {
			return i
		}
		i += size
	}
	return len(b)
}

// lastSpaceEnd returns the byte offset immediately after the last Unicode
// whitespace rune in b, or 0 if none is found.
func lastSpaceEnd(b []byte) int {
	for i := len(b); i > 0; {
		if b[i-1] < utf8.RuneSelf {
			if isASCIISpace(b[i-1]) {
				return i
			}
			i--
			continue
		}
		r, size := utf8.DecodeLastRune(b[:i])
		if unicode.IsSpace(r) {
			return i
		}
		i -= size
	}
	return 0
}

func isAuthorSuffix(tok []byte) bool {
	switch len(tok) {
	case 1:
		return tok[0] == 'v' || tok[0] == 'V'
	case 2:
		c0, c1 := asciiLowerByte(tok[0]), asciiLowerByte(tok[1])
		return (c0 == 'j' && c1 == 'r') ||
			(c0 == 's' && c1 == 'r') ||
			(c0 == 'i' && c1 == 'i') ||
			(c0 == 'i' && c1 == 'v') ||
			(c0 == 'm' && c1 == 'd')
	case 3:
		c0, c1, c2 := asciiLowerByte(tok[0]), asciiLowerByte(tok[1]), asciiLowerByte(tok[2])
		return (c0 == 'j' && c1 == 'r' && c2 == '.') ||
			(c0 == 's' && c1 == 'r' && c2 == '.') ||
			(c0 == 'i' && c1 == 'i' && c2 == 'i') ||
			(c0 == 'p' && c1 == 'h' && c2 == 'd') ||
			(c0 == 'm' && c1 == '.' && c2 == 'd') ||
			(c0 == 'm' && c1 == 'd' && c2 == '.')
	case 4:
		c0, c1, c2, c3 := asciiLowerByte(tok[0]), asciiLowerByte(tok[1]), asciiLowerByte(tok[2]), asciiLowerByte(tok[3])
		return (c0 == 'f' && c1 == 'i' && c2 == 'l' && c3 == 's') ||
			(c0 == 'p' && c1 == 'e' && c2 == 'r' && c3 == 'e') ||
			(c0 == 'p' && c1 == 'h' && c2 == '.' && c3 == 'd') ||
			(c0 == 'p' && c1 == 'h' && c2 == 'd' && c3 == '.') ||
			(c0 == 'm' && c1 == '.' && c2 == 'd' && c3 == '.')
	case 5:
		// "ph.d." (5 ASCII bytes) or "père" / "Père" / "PÈRE" (5 UTF-8 bytes: p + 0xC3 0xA8/0x88 + r + e).
		if asciiLowerByte(tok[0]) != 'p' {
			return false
		}
		if asciiLowerByte(tok[1]) == 'h' && tok[2] == '.' && asciiLowerByte(tok[3]) == 'd' && tok[4] == '.' {
			return true
		}
		return tok[1] == 0xc3 && (tok[2] == 0xa8 || tok[2] == 0x88) &&
			asciiLowerByte(tok[3]) == 'r' && asciiLowerByte(tok[4]) == 'e'
	default:
		return false
	}
}

func allAuthorSuffixes(b []byte) bool {
	b = trimSpace(b)
	if len(b) == 0 {
		return false
	}
	for len(b) > 0 {
		i := indexSpace(b)
		if !isAuthorSuffix(b[:i]) {
			return false
		}
		b = trimSpace(b[i:])
	}
	return true
}

// stripTrailingAuthorSuffixes removes trailing whitespace-separated generational
// or title suffix tokens from s, always preserving at least one leading token.
func stripTrailingAuthorSuffixes(s []byte) []byte {
	for {
		end := len(s)
		i := lastSpaceEnd(s)
		if i == 0 {
			return s
		}
		prefix := trimSpace(s[:i])
		if len(prefix) == 0 {
			return s
		}
		if !isAuthorSuffix(s[i:end]) {
			return s
		}
		s = prefix
	}
}

func splitAuthorSortKey(raw []byte) (primary, secondary []byte) {
	s := trimSpace(raw)
	if len(s) == 0 {
		return nil, nil
	}
	if comma := bytes.LastIndexByte(s, ','); comma >= 0 {
		// Strip trailing comma-separated empty or generational/title suffix segments
		// (e.g., "Alexandre Dumas, père", "Martin Luther King, Jr.", "King, Martin Luther, Jr.").
		for comma >= 0 {
			before := trimSpace(s[:comma])
			after := trimSpace(s[comma+1:])
			if len(before) > 0 && (len(after) == 0 || allAuthorSuffixes(after)) {
				s = before
				comma = bytes.LastIndexByte(s, ',')
				continue
			}
			break
		}
		// Comma-inverted format: "Surname, Given Names".
		if comma >= 0 {
			firstComma := bytes.IndexByte(s, ',')
			before := trimSpace(s[:firstComma])
			after := trimSpace(s[firstComma+1:])
			if len(before) > 0 {
				return before, stripTrailingAuthorSuffixes(after)
			}
			s = after
			if len(s) == 0 {
				return nil, nil
			}
		}
	}
	// Space-separated format: skip trailing generational/title suffixes to find the surname token.
	s = stripTrailingAuthorSuffixes(s)
	i := lastSpaceEnd(s)
	if i == 0 {
		return s, nil
	}
	return s[i:], trimSpace(s[:i])
}

// WorksShareAuthorFold reports whether global L1 works idA and idB share at
// least one author under strings.EqualFold. Zero heap allocations.
func (cv CatalogView) WorksShareAuthorFold(idA, idB uint32) bool {
	return cv.WorksShareAuthorFoldForUser(idA, idB, 0)
}

// WorksShareAuthorFoldForUser reports whether works idA and idB visible to
// viewerID (viewerID == 0 sees global L1 only) share at least one author under
// strings.EqualFold, handling both global interned authors and privateWorkAuthors.
func (cv CatalogView) WorksShareAuthorFoldForUser(idA, idB, viewerID uint32) bool {
	if !cv.WorkVisibleTo(idA, viewerID) || !cv.WorkVisibleTo(idB, viewerID) {
		return false
	}
	privA := cv.s.workOwners[idA] != 0
	privB := cv.s.workOwners[idB] != 0
	if !privA && !privB {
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
	if privA && privB {
		for _, a := range cv.s.privateWorkAuthors[idA] {
			for _, b := range cv.s.privateWorkAuthors[idB] {
				if strings.EqualFold(a, b) {
					return true
				}
			}
		}
		return false
	}
	if privA {
		idsB := cv.s.authorIDs(cv.s.works[idB])
		for _, a := range cv.s.privateWorkAuthors[idA] {
			for _, bid := range idsB {
				if equalFoldBytesToString(cv.s.workAuthorBytes(bid), a) {
					return true
				}
			}
		}
		return false
	}
	idsA := cv.s.authorIDs(cv.s.works[idA])
	for _, b := range cv.s.privateWorkAuthors[idB] {
		for _, aid := range idsA {
			if equalFoldBytesToString(cv.s.workAuthorBytes(aid), b) {
				return true
			}
		}
	}
	return false
}

// GetWork returns the materialized global L1 work for id under catalogMu.RLock()
// (fail-closed: returns false for private user-local works and scrubbed slots).
func (cv CatalogView) GetWork(id uint32) (model.Work, bool) {
	return cv.s.getWorkForUserLocked(id, 0)
}

// GetWorkForUser returns the materialized work for id visible to viewerID under
// catalogMu.RLock() (viewerID == 0 sees global L1 only).
func (cv CatalogView) GetWorkForUser(id, viewerID uint32) (model.Work, bool) {
	return cv.s.getWorkForUserLocked(id, viewerID)
}

// GetEdition returns the materialized global L1 edition for id under catalogMu.RLock()
// (fail-closed: returns false for private user-local editions and scrubbed slots).
func (cv CatalogView) GetEdition(id uint32) (model.Edition, bool) {
	return cv.s.getEditionForUserLocked(id, 0)
}

// GetEditionForUser returns the materialized edition for id visible to viewerID
// under catalogMu.RLock() (viewerID == 0 sees global L1 only).
func (cv CatalogView) GetEditionForUser(id, viewerID uint32) (model.Edition, bool) {
	return cv.s.getEditionForUserLocked(id, viewerID)
}

// ListEditions returns materialized global L1 editions for global L1 workID
// under catalogMu.RLock(), in the same order as Store.ListEditions.
func (cv CatalogView) ListEditions(workID uint32) []model.Edition {
	return cv.s.listEditionsForUserLocked(workID, 0)
}

// ListEditionsForUser returns materialized editions for workID visible to
// viewerID under catalogMu.RLock() (viewerID == 0 sees global L1 only).
func (cv CatalogView) ListEditionsForUser(workID, viewerID uint32) []model.Edition {
	return cv.s.listEditionsForUserLocked(workID, viewerID)
}

// EditionHasContributorFold reports whether global L1 editionID has a contributor whose
// Role and Name match role and name under strings.EqualFold. Zero heap allocations.
func (cv CatalogView) EditionHasContributorFold(editionID uint32, role, name string) bool {
	if !cv.EditionVisibleTo(editionID, 0) {
		return false
	}
	for _, c := range cv.s.editionContribs[editionID] {
		if strings.EqualFold(c.Role, role) && strings.EqualFold(c.Name, name) {
			return true
		}
	}
	return false
}

// EditionAnyContributorContainsFold reports whether global L1 editionID has any
// contributor whose Name satisfies strings.Contains(strings.ToLower(name), needleLower),
// without allocating when contributor names are pure ASCII and <= 256 bytes.
func (cv CatalogView) EditionAnyContributorContainsFold(editionID uint32, needleLower string) bool {
	return cv.EditionAnyContributorContainsFoldForUser(editionID, 0, needleLower)
}

// EditionAnyContributorContainsFoldForUser reports whether editionID visible to
// viewerID (viewerID == 0 sees global L1 only) has any contributor whose Name
// contains already-lowercased needleLower case-insensitively.
func (cv CatalogView) EditionAnyContributorContainsFoldForUser(editionID, viewerID uint32, needleLower string) bool {
	if !cv.EditionVisibleTo(editionID, viewerID) {
		return false
	}
	for _, c := range cv.s.editionContribs[editionID] {
		if containsFoldString(c.Name, needleLower) {
			return true
		}
	}
	return false
}

// EditionHasContributorForUser reports whether editionID visible to viewerID
// (viewerID == 0 sees global L1 only) has any contributor whose Name contains
// query case-insensitively. Zero heap allocations when query is already
// lowercase pure ASCII and contributor names are pure ASCII (<= 256 bytes).
func (cv CatalogView) EditionHasContributorForUser(editionID, viewerID uint32, query string) bool {
	return cv.EditionAnyContributorContainsFoldForUser(editionID, viewerID, lowercaseASCIIFast(query))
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
// identically for all ASCII, Unicode, and invalid UTF-8 inputs with zero heap allocations.
func compareFoldBytes(a, b []byte) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return compareFoldUTF8(a[i:], b[i:])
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

func compareFoldUTF8(a, b []byte) int {
	for len(a) > 0 && len(b) > 0 {
		var ra, rb rune
		var sa, sb int
		if a[0] < utf8.RuneSelf {
			ra, sa = rune(asciiLowerByte(a[0])), 1
		} else {
			ra, sa = utf8.DecodeRune(a)
			ra = unicode.ToLower(ra)
		}
		if b[0] < utf8.RuneSelf {
			rb, sb = rune(asciiLowerByte(b[0])), 1
		} else {
			rb, sb = utf8.DecodeRune(b)
			rb = unicode.ToLower(rb)
		}
		if ra != rb {
			return cmp.Compare(ra, rb)
		}
		a = a[sa:]
		b = b[sb:]
	}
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

// equalFoldBytesToString matches strings.EqualFold(string(s), t) identically
// for all ASCII, Unicode, and invalid UTF-8 inputs with zero heap allocations.
func equalFoldBytesToString(s []byte, t string) bool {
	i := 0
	for ; i < len(s) && i < len(t); i++ {
		sr, tr := s[i], t[i]
		if sr|tr >= utf8.RuneSelf {
			return equalFoldUTF8ToString(s[i:], t[i:])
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

func equalFoldUTF8ToString(s []byte, t string) bool {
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
			tr, size = utf8.DecodeRuneInString(t)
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
