package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func archiveWorkKey(olWorkNum uint32) string {
	if olWorkNum == 0 {
		return ""
	}
	return fmt.Sprintf("/works/OL%dW", olWorkNum)
}

func archiveEditionKey(olEditionNum uint32) string {
	if olEditionNum == 0 {
		return ""
	}
	return fmt.Sprintf("/books/OL%dM", olEditionNum)
}

func archiveFormat(f uint8) model.Format {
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

// archiveAbridged maps OLA1's lossy boolean (only written when true) into
// the tri-state domain enum without ever fabricating AbridgedUnabridged.
func archiveAbridged(abridged bool) model.AbridgedState {
	if abridged {
		return model.AbridgedYes
	}
	return model.AbridgedUnknown
}

func archiveEditionToModel(ed olarchive.EditionRecord, workCoverID uint32) model.Edition {
	format := archiveFormat(ed.Format)
	out := model.Edition{
		Title:              model.NormalizeWhitespace(ed.Title),
		Format:             format,
		Abridged:           archiveAbridged(ed.Abridged),
		OpenLibraryKey:     archiveEditionKey(ed.OLEditionNum),
		OpenLibraryCoverID: ed.CoverID,
		PublishYear:        ed.PublishYear,
		PageCount:          ed.Pages,
		Publisher:          strings.TrimSpace(ed.Publisher),
		Language:           strings.TrimPrefix(strings.TrimSpace(ed.Language), "/languages/"),
	}
	if out.Format == model.FormatAudiobook {
		out.PageCount = 0
	}
	if out.OpenLibraryCoverID == 0 {
		out.OpenLibraryCoverID = workCoverID
	}
	if ed.ISBN13 != 0 {
		if s := model.ValidISBN(strconv.FormatUint(ed.ISBN13, 10)); len(s) == 13 {
			out.ISBN13 = s
		}
	}
	if s := model.ValidISBN(ed.ISBN10); len(s) == 10 {
		out.ISBN10 = s
	}
	if out.ISBN13 == "" && out.ISBN10 != "" {
		out.ISBN13, _ = model.ISBN10To13(out.ISBN10)
	}
	for _, c := range ed.Contributors {
		person := model.Contributor{
			Name: model.NormalizeWhitespace(c.Name),
			Role: model.NormalizeWhitespace(c.Role),
		}
		if person.Validate() == nil {
			out.Contributors = append(out.Contributors, person)
		}
	}
	return out
}

func archiveMedianPages(editions []olarchive.EditionRecord) uint32 {
	var pages []uint32
	for _, ed := range editions {
		if ed.Format != olarchive.FormatAudiobook && ed.Pages > 0 {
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

func archiveEditionScore(ed olarchive.EditionRecord) int {
	score := 0
	if ed.CoverID != 0 {
		score += 4
	}
	if ed.ISBN13 != 0 {
		score += 2
	}
	if ed.Pages > 0 {
		score += 1
	}
	if ed.OLEditionNum != 0 {
		score += 1
	}
	return score
}

func archiveEditionMatchesISBN(ed olarchive.EditionRecord, isbn string) bool {
	if isbn == "" {
		return true
	}
	isbnNum, hasNum := olarchive.ParseISBN13(isbn)
	if hasNum && ed.ISBN13 != 0 && ed.ISBN13 == isbnNum {
		return true
	}
	if ed.ISBN10 != "" {
		ed10 := model.ValidISBN(ed.ISBN10)
		if ed10 == isbn {
			return true
		}
		if hasNum {
			if derived, ok := olarchive.ParseISBN13(ed10); ok && derived == isbnNum {
				return true
			}
		}
	}
	return false
}

func pickArchiveEdition(rec olarchive.WorkRecord, edNum uint32, isbn string) (olarchive.EditionRecord, bool) {
	if len(rec.Editions) == 0 {
		return olarchive.EditionRecord{}, false
	}
	if edNum != 0 {
		for _, ed := range rec.Editions {
			if ed.OLEditionNum == edNum {
				return ed, true
			}
		}
		return olarchive.EditionRecord{}, false
	}
	if isbn != "" {
		for _, ed := range rec.Editions {
			if archiveEditionMatchesISBN(ed, isbn) {
				return ed, true
			}
		}
		return olarchive.EditionRecord{}, false
	}
	best := rec.Editions[0]
	bestScore := archiveEditionScore(best)
	for _, ed := range rec.Editions[1:] {
		if s := archiveEditionScore(ed); s > bestScore {
			best = ed
			bestScore = s
		}
	}
	return best, true
}

func archiveMetaFromWork(rec olarchive.WorkRecord) model.WorkMeta {
	return model.WorkMeta{
		Subtitle:       model.NormalizeWhitespace(rec.Subtitle),
		Description:    strings.TrimSpace(rec.Description),
		SeriesName:     model.NormalizeWhitespace(rec.SeriesName),
		SeriesPosition: model.NormalizeWhitespace(rec.SeriesPosition),
		Subjects:       cleanStrings(rec.Subjects),
	}
}

func (c *Catalog) archiveWorkToHit(rec olarchive.WorkRecord, edNum uint32, isbn string) (SearchHit, model.WorkMeta) {
	workKey := archiveWorkKey(rec.OLWorkNum)
	meta := archiveMetaFromWork(rec)
	var edition model.Edition
	if edRec, ok := pickArchiveEdition(rec, edNum, isbn); ok {
		edition = archiveEditionToModel(edRec, rec.CoverID)
	} else {
		edition = model.Edition{
			Title:              model.NormalizeWhitespace(rec.Title),
			Format:             model.FormatUnknown,
			OpenLibraryCoverID: rec.CoverID,
		}
	}
	if workKey != "" {
		if local, ok := c.lookupWorkByKeyOrAlias(workKey); ok {
			if len(local.Authors) == 0 && len(rec.Authors) > 0 {
				local.Authors = cleanStrings(rec.Authors)
			}
			return SearchHit{Work: local, Edition: edition, EditionCount: len(rec.Editions), FromArchive: edition.ID == 0}, meta
		}
	}
	w := model.Work{
		Key:            workKey,
		Title:          model.NormalizeWhitespace(rec.Title),
		Authors:        cleanStrings(rec.Authors),
		Year:           rec.FirstPublishYear,
		MedianPages:    archiveMedianPages(rec.Editions),
		GenreThemes:    MapSubjectsToGenres(meta.Subjects),
		SeedPopularity: rec.SeedPopularity,
	}
	if w.Year == 0 {
		w.Year = edition.PublishYear
	}
	return SearchHit{Work: w, Edition: edition, EditionCount: len(rec.Editions), FromArchive: true}, meta
}

// LookupL2Work performs a strictly read-only lookup in the local L2 Open Library
// archive (ol-archive.bin) by workKey, editionKey, or isbn without mutating
// global L1 store state and without issuing any network requests. Explicit
// workKey/editionKey/isbn arguments must be valid and mutually consistent; a
// default archive edition is chosen only when no explicit editionKey or isbn
// was supplied.
func (c *Catalog) LookupL2Work(workKey, editionKey, isbn string) (model.Work, model.Edition, model.WorkMeta, bool, error) {
	if c == nil || c.opts.OLArchive == nil {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, false, nil
	}
	if strings.TrimSpace(workKey) != "" {
		workKey = model.NormalizeOLWorkKey(workKey)
		if workKey == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
	} else {
		workKey = ""
	}
	if strings.TrimSpace(editionKey) != "" {
		editionKey = model.NormalizeOLEditionKey(editionKey)
		if editionKey == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
	} else {
		editionKey = ""
	}
	if strings.TrimSpace(isbn) != "" {
		isbn = model.ValidISBN(isbn)
		if isbn == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
	} else {
		isbn = ""
	}

	var (
		rec   olarchive.WorkRecord
		edNum uint32
		found bool
		err   error
	)
	switch {
	case editionKey != "":
		parsed, ok := olarchive.ParseOLEditionNum(editionKey)
		if !ok {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
		edNum = parsed
		rec, found, err = c.opts.OLArchive.LookupEdition(edNum)
	case isbn != "":
		isbnNum, ok := olarchive.ParseISBN13(isbn)
		if !ok {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
		rec, edNum, found, err = c.opts.OLArchive.LookupISBN13(isbnNum)
	case workKey != "":
		workNum, ok := olarchive.ParseOLWorkNum(workKey)
		if !ok {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrInvalid
		}
		rec, found, err = c.opts.OLArchive.LookupWork(workNum)
	default:
		return model.Work{}, model.Edition{}, model.WorkMeta{}, false, nil
	}
	if err != nil || !found {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, false, err
	}

	resolvedWorkKey := archiveWorkKey(rec.OLWorkNum)
	if workKey != "" && resolvedWorkKey != "" && workKey != resolvedWorkKey {
		id1, ok1 := c.resolveWorkIDByKeyOrAlias(workKey)
		id2, ok2 := c.resolveWorkIDByKeyOrAlias(resolvedWorkKey)
		if !ok1 || !ok2 || id1 != id2 {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrConflict
		}
	}

	meta := archiveMetaFromWork(rec)
	var ed model.Edition
	switch {
	case edNum != 0:
		edRec, ok := pickArchiveEdition(rec, edNum, "")
		if !ok {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, nil
		}
		if isbn != "" && !archiveEditionMatchesISBN(edRec, isbn) {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, store.ErrConflict
		}
		ed = archiveEditionToModel(edRec, 0)
	case isbn != "":
		edRec, ok := pickArchiveEdition(rec, 0, isbn)
		if !ok {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, false, nil
		}
		ed = archiveEditionToModel(edRec, 0)
	default:
		if edRec, ok := pickArchiveEdition(rec, 0, ""); ok {
			ed = archiveEditionToModel(edRec, 0)
		} else {
			ed = model.Edition{
				Title:  model.NormalizeWhitespace(rec.Title),
				Format: model.FormatUnknown,
			}
		}
	}
	ed.OpenLibraryCoverID = 0
	ed.CoverSHA256 = [32]byte{}
	if ed.ISBN13 != "" && ed.ISBN10 == "" {
		ed.ISBN10, _ = model.ISBN13To10(ed.ISBN13)
	}

	w := model.Work{
		Key:            resolvedWorkKey,
		Title:          model.NormalizeWhitespace(rec.Title),
		Authors:        cleanStrings(rec.Authors),
		Year:           rec.FirstPublishYear,
		MedianPages:    archiveMedianPages(rec.Editions),
		GenreThemes:    MapSubjectsToGenres(meta.Subjects),
		SeedPopularity: rec.SeedPopularity,
	}
	if w.Year == 0 {
		w.Year = ed.PublishYear
	}
	if err := w.Validate(); err != nil {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, false, nil
	}
	return w, ed, meta, true, nil
}

// LookupRemoteBookReadOnly resolves Open Library metadata for a work/edition/ISBN
// from the local L2 archive first (zero network) and falls back to read-only L3
// Open Library HTTP when enabled. It never writes to or mutates global L1 state.
func (c *Catalog) LookupRemoteBookReadOnly(ctx context.Context, workKey, editionKey, isbn string) (model.Work, model.Edition, model.WorkMeta, error) {
	if c == nil {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, store.ErrNotFound
	}
	if strings.TrimSpace(workKey) != "" {
		workKey = model.NormalizeOLWorkKey(workKey)
		if workKey == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, store.ErrInvalid
		}
	} else {
		workKey = ""
	}
	if strings.TrimSpace(editionKey) != "" {
		editionKey = model.NormalizeOLEditionKey(editionKey)
		if editionKey == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, store.ErrInvalid
		}
	} else {
		editionKey = ""
	}
	if strings.TrimSpace(isbn) != "" {
		isbn = model.ValidISBN(isbn)
		if isbn == "" {
			return model.Work{}, model.Edition{}, model.WorkMeta{}, store.ErrInvalid
		}
	} else {
		isbn = ""
	}
	if w, ed, meta, found, err := c.LookupL2Work(workKey, editionKey, isbn); err != nil {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, err
	} else if found {
		return w, ed, meta, nil
	}
	hit, meta, err := c.remoteBookWith(context.WithValue(ctx, longLookup{}, true), workKey, editionKey, isbn, nil, nil)
	if err != nil {
		return model.Work{}, model.Edition{}, model.WorkMeta{}, remoteBookError{err}
	}
	hit.Edition.OpenLibraryCoverID = 0
	hit.Edition.CoverSHA256 = [32]byte{}
	return hit.Work, hit.Edition, meta, nil
}

func (c *Catalog) archiveLookupISBN(isbn string) (SearchHit, model.WorkMeta, bool, error) {
	if c.opts.OLArchive == nil || isbn == "" {
		return SearchHit{}, model.WorkMeta{}, false, nil
	}
	isbnNum, ok := olarchive.ParseISBN13(isbn)
	if !ok {
		return SearchHit{}, model.WorkMeta{}, false, nil
	}
	rec, edNum, found, err := c.opts.OLArchive.LookupISBN13(isbnNum)
	if err != nil || !found {
		return SearchHit{}, model.WorkMeta{}, false, err
	}
	hit, meta := c.archiveWorkToHit(rec, edNum, isbn)
	if hit.Work.ID == 0 {
		if err := hit.Work.Validate(); err != nil {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
	}
	return hit, meta, true, nil
}

// archiveLookupISBNRaw performs a raw L2 archive ISBN-13 lookup and returns the
// unmodified WorkRecord and matched edition number without rewriting keys or
// consulting/mutating L1 state.
func (c *Catalog) archiveLookupISBNRaw(isbn string) (olarchive.WorkRecord, uint32, bool, error) {
	if c.opts.OLArchive == nil || isbn == "" {
		return olarchive.WorkRecord{}, 0, false, nil
	}
	isbnNum, ok := olarchive.ParseISBN13(isbn)
	if !ok {
		return olarchive.WorkRecord{}, 0, false, nil
	}
	return c.opts.OLArchive.LookupISBN13(isbnNum)
}

// archiveSearchColdRaw executes a raw L2 cold-index search without rewriting
// keys or consulting/mutating L1 state.
func (c *Catalog) archiveSearchColdRaw(query string, limit int) ([]olarchive.WorkRecord, error) {
	if c.opts.OLArchive == nil || query == "" || !c.opts.OLArchive.Header().HasColdIndex() {
		return nil, nil
	}
	return c.opts.OLArchive.SearchCold(query, limit)
}

func pickArchiveReferenceEdition(rec olarchive.WorkRecord, matchedEdNum uint32) (olarchive.EditionRecord, bool) {
	if len(rec.Editions) == 0 {
		return olarchive.EditionRecord{}, false
	}
	if matchedEdNum != 0 {
		for _, ed := range rec.Editions {
			if ed.OLEditionNum == matchedEdNum {
				return ed, true
			}
		}
	}
	var chosen olarchive.EditionRecord
	bestScore := -1
	found := false
	for _, ed := range rec.Editions {
		s := 0
		if ed.ISBN13 != 0 {
			s += 2
		}
		if ed.Pages > 0 {
			s++
		}
		if ed.PublishYear > 0 {
			s++
		}
		if strings.TrimSpace(ed.Publisher) != "" {
			s++
		}
		if strings.TrimSpace(ed.Language) != "" {
			s++
		}
		if !found || s > bestScore || (s == bestScore && ed.OLEditionNum < chosen.OLEditionNum) {
			chosen = ed
			bestScore = s
			found = true
		}
	}
	return chosen, found
}

// archiveWorkToUserLocal builds a private user-local Work and single user-local
// ReferenceEdition (empty CoverSHA256 and zero OpenLibraryCoverID, zero sibling
// promotions) from a raw L2 archive WorkRecord.
func archiveWorkToUserLocal(userID uint32, rec olarchive.WorkRecord, matchedEdNum uint32, fallbackData importData) (model.Work, model.Edition, model.WorkMeta) {
	workKey := archiveWorkKey(rec.OLWorkNum)
	meta := archiveMetaFromWork(rec)
	var ed model.Edition
	if chosen, ok := pickArchiveReferenceEdition(rec, matchedEdNum); ok {
		ed = archiveEditionToModel(chosen, 0)
	} else {
		ed = model.Edition{
			Title:       model.NormalizeWhitespace(rec.Title),
			Format:      fallbackData.Edition.Format,
			Abridged:    fallbackData.Edition.Abridged,
			PublishYear: fallbackData.Edition.PublishYear,
			Publisher:   fallbackData.Edition.Publisher,
			PageCount:   fallbackData.Edition.PageCount,
		}
		if ed.Format == model.FormatAudiobook {
			ed.PageCount = 0
		}
	}
	// Strictly user-local reference edition with zero remote artwork scraping.
	ed.OwnerUserID = userID
	ed.Flags = model.EditionFlagReference
	ed.CoverSHA256 = [32]byte{}
	ed.OpenLibraryCoverID = 0
	if ed.ISBN13 != "" && ed.ISBN10 == "" {
		ed.ISBN10, _ = model.ISBN13To10(ed.ISBN13)
	}

	w := model.Work{
		OwnerUserID:    userID,
		Key:            workKey,
		Title:          model.NormalizeWhitespace(rec.Title),
		Authors:        cleanStrings(rec.Authors),
		Year:           rec.FirstPublishYear,
		MedianPages:    archiveMedianPages(rec.Editions),
		GenreThemes:    MapSubjectsToGenres(meta.Subjects),
		SeedPopularity: rec.SeedPopularity,
	}
	if w.Year == 0 {
		w.Year = ed.PublishYear
	}
	if len(w.Authors) == 0 && len(fallbackData.Work.Authors) > 0 {
		w.Authors = cleanStrings(fallbackData.Work.Authors)
	}
	return w, ed, meta
}

func (c *Catalog) archiveLookupBook(workKey, editionKey, isbn string) (SearchHit, model.WorkMeta, bool, error) {
	if c.opts.OLArchive == nil {
		return SearchHit{}, model.WorkMeta{}, false, nil
	}
	var rec olarchive.WorkRecord
	var edNum uint32
	var found bool
	var err error
	switch {
	case editionKey != "":
		var ok bool
		edNum, ok = olarchive.ParseOLEditionNum(editionKey)
		if !ok {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
		rec, found, err = c.opts.OLArchive.LookupEdition(edNum)
	case isbn != "":
		isbnNum, ok := olarchive.ParseISBN13(isbn)
		if !ok {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
		rec, edNum, found, err = c.opts.OLArchive.LookupISBN13(isbnNum)
	case workKey != "":
		workNum, ok := olarchive.ParseOLWorkNum(workKey)
		if !ok {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
		rec, found, err = c.opts.OLArchive.LookupWork(workNum)
	default:
		return SearchHit{}, model.WorkMeta{}, false, nil
	}
	if err != nil || !found {
		return SearchHit{}, model.WorkMeta{}, false, err
	}
	resolvedWorkKey := archiveWorkKey(rec.OLWorkNum)
	if workKey != "" && resolvedWorkKey != "" && workKey != resolvedWorkKey {
		id1, ok1 := c.resolveWorkIDByKeyOrAlias(workKey)
		id2, ok2 := c.resolveWorkIDByKeyOrAlias(resolvedWorkKey)
		if !ok1 || !ok2 || id1 != id2 {
			return SearchHit{}, model.WorkMeta{}, false, store.ErrConflict
		}
	}
	if edNum != 0 {
		edRec, ok := pickArchiveEdition(rec, edNum, "")
		if !ok {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
		// Never attach an unverified or conflicting caller-supplied ISBN to an archive edition.
		if isbn != "" && !archiveEditionMatchesISBN(edRec, isbn) {
			return SearchHit{}, model.WorkMeta{}, false, store.ErrConflict
		}
	}
	hit, meta := c.archiveWorkToHit(rec, edNum, isbn)
	if hit.Work.ID == 0 {
		if err := hit.Work.Validate(); err != nil {
			return SearchHit{}, model.WorkMeta{}, false, nil
		}
	}
	return hit, meta, true, nil
}

func (c *Catalog) archiveColdSearch(query string, limit int) ([]SearchHit, error) {
	if c.opts.OLArchive == nil || query == "" || !c.opts.OLArchive.Header().HasColdIndex() {
		return nil, nil
	}
	recs, err := c.opts.OLArchive.SearchCold(query, limit)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	hits := make([]SearchHit, 0, len(recs))
	for _, rec := range recs {
		hit, _ := c.archiveWorkToHit(rec, 0, "")
		if hit.Work.ID == 0 && hit.Work.Validate() != nil {
			continue
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

func (c *Catalog) mergeWorkMeta(workID uint32, meta model.WorkMeta) (model.WorkMeta, error) {
	old, ok := c.st.GetWorkMeta(workID)
	needsUpdate := !ok ||
		(old.Subtitle == "" && meta.Subtitle != "") ||
		(old.Description == "" && meta.Description != "") ||
		(len(old.Subjects) == 0 && len(meta.Subjects) > 0) ||
		(old.SeriesName == "" && meta.SeriesName != "") ||
		(old.SeriesPosition == "" && meta.SeriesPosition != "")
	if !needsUpdate {
		return old, nil
	}
	merged := old
	merged.WorkID = workID
	if merged.Subtitle == "" {
		merged.Subtitle = meta.Subtitle
	}
	if merged.Description == "" {
		merged.Description = meta.Description
	}
	if len(merged.Subjects) == 0 && len(meta.Subjects) > 0 {
		merged.Subjects = meta.Subjects
	}
	if merged.SeriesName == "" {
		merged.SeriesName = meta.SeriesName
	}
	if merged.SeriesPosition == "" {
		merged.SeriesPosition = meta.SeriesPosition
	}
	if err := c.st.PutWorkMeta(merged); err != nil {
		return old, err
	}
	return merged, nil
}

func primaryOLWorkKey(work model.Work) string {
	if key := model.NormalizeOLWorkKey(work.Key); key != "" {
		return key
	}
	for _, alias := range work.MergedOLKeys {
		if key := model.NormalizeOLWorkKey(alias); key != "" {
			return key
		}
	}
	return ""
}

func archiveRecordHasUsableEdition(rec olarchive.WorkRecord) bool {
	for _, raw := range rec.Editions {
		if raw.OLEditionNum != 0 {
			return true
		}
	}
	return false
}

func archiveRecordCoverID(rec olarchive.WorkRecord) uint32 {
	if rec.CoverID != 0 {
		return rec.CoverID
	}
	for _, ed := range rec.Editions {
		if ed.CoverID != 0 {
			return ed.CoverID
		}
	}
	return 0
}

func archiveRecordHasCover(rec olarchive.WorkRecord) bool {
	return archiveRecordCoverID(rec) != 0
}

func (c *Catalog) archiveLookupWorkForModel(work model.Work) (olarchive.WorkRecord, bool, error) {
	return c.archiveLookupWorkMatch(work, nil)
}

func (c *Catalog) archiveLookupWorkMatch(work model.Work, usable func(olarchive.WorkRecord) bool) (olarchive.WorkRecord, bool, error) {
	if c.opts.OLArchive == nil {
		return olarchive.WorkRecord{}, false, nil
	}
	seen := make(map[uint32]bool, 1+len(work.MergedOLKeys))
	var (
		fallback    olarchive.WorkRecord
		hasFallback bool
	)
	check := func(raw string) (olarchive.WorkRecord, bool, error) {
		workKey := model.NormalizeOLWorkKey(raw)
		if workKey == "" {
			return olarchive.WorkRecord{}, false, nil
		}
		workNum, ok := olarchive.ParseOLWorkNum(workKey)
		if !ok || seen[workNum] {
			return olarchive.WorkRecord{}, false, nil
		}
		seen[workNum] = true
		rec, found, err := c.opts.OLArchive.LookupWork(workNum)
		if err != nil || !found {
			return olarchive.WorkRecord{}, false, err
		}
		if usable == nil || usable(rec) {
			return rec, true, nil
		}
		if !hasFallback {
			fallback, hasFallback = rec, true
		}
		return olarchive.WorkRecord{}, false, nil
	}
	if rec, found, err := check(work.Key); err != nil || found {
		return rec, found, err
	}
	for _, alias := range work.MergedOLKeys {
		if rec, found, err := check(alias); err != nil || found {
			return rec, found, err
		}
	}
	if hasFallback {
		return fallback, true, nil
	}
	return olarchive.WorkRecord{}, false, nil
}

// OverlayWorkMeta returns existing filled with any missing display metadata
// (subtitle, description, subjects, series) read from the local L2 archive
// without mutating L1 store state or writing to the WAL.
func (c *Catalog) OverlayWorkMeta(work model.Work, existing model.WorkMeta) model.WorkMeta {
	if c == nil || c.opts.OLArchive == nil {
		return existing
	}
	if existing.Subtitle != "" && existing.Description != "" &&
		len(existing.Subjects) > 0 && existing.SeriesName != "" && existing.SeriesPosition != "" {
		return existing
	}
	rec, found, err := c.archiveLookupWorkForModel(work)
	if err != nil || !found {
		return existing
	}
	out := existing
	if out.WorkID == 0 {
		out.WorkID = work.ID
	}
	if out.Subtitle == "" {
		out.Subtitle = model.NormalizeWhitespace(rec.Subtitle)
	}
	if out.Description == "" {
		out.Description = strings.TrimSpace(rec.Description)
	}
	if len(out.Subjects) == 0 && len(rec.Subjects) > 0 {
		out.Subjects = cleanStrings(rec.Subjects)
	}
	if out.SeriesName == "" {
		out.SeriesName = model.NormalizeWhitespace(rec.SeriesName)
	}
	if out.SeriesPosition == "" {
		out.SeriesPosition = model.NormalizeWhitespace(rec.SeriesPosition)
	}
	return out
}

// EnsureWorkMeta lazily hydrates missing description/subjects/series metadata
// (and missing work authors) for a work from L2 olarchive first, falling back
// to L3 Open Library HTTP only on L2 miss.
func (c *Catalog) EnsureWorkMeta(ctx context.Context, workID uint32) (model.WorkMeta, error) {
	work, ok := c.st.GetWork(workID)
	if !ok {
		return model.WorkMeta{}, store.ErrNotFound
	}
	meta, haveMeta := c.st.GetWorkMeta(workID)
	if haveMeta && meta.Description != "" && len(meta.Subjects) > 0 && len(work.Authors) > 0 {
		return meta, nil
	}
	if c.opts.OLArchive != nil {
		rec, found, err := c.archiveLookupWorkForModel(work)
		if err != nil {
			return meta, err
		}
		if found {
			l2Meta := archiveMetaFromWork(rec)
			l2Authors := cleanStrings(rec.Authors)
			c.writeMu.Lock()
			defer c.writeMu.Unlock()
			if len(l2Authors) > 0 {
				if _, err := c.backfillWorkAuthorsLocked(workID, l2Authors); err != nil {
					return meta, err
				}
			}
			return c.mergeWorkMeta(workID, l2Meta)
		}
	}
	workKey := model.NormalizeOLWorkKey(work.Key)
	if workKey == "" {
		return meta, nil
	}
	if c.opts.DisableRemote {
		return meta, nil
	}
	ol, err := c.getWorkJSON(ctx, workKey)
	if err != nil {
		if errors.Is(err, remoteStatus(http.StatusNotFound)) {
			return meta, nil
		}
		return meta, err
	}
	var l3Authors []string
	if len(work.Authors) == 0 && len(ol.Authors) > 0 {
		names, err := c.fetchAuthorNames(ctx, ol.Authors)
		if err != nil {
			return meta, err
		}
		l3Authors = cleanStrings(names)
	}
	l3Meta := model.WorkMeta{
		Subtitle:    model.NormalizeWhitespace(ol.Subtitle),
		Description: description(ol.Description),
		Subjects:    cleanStrings(ol.Subjects),
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(l3Authors) > 0 {
		if _, err := c.backfillWorkAuthorsLocked(workID, l3Authors); err != nil {
			return meta, err
		}
	}
	return c.mergeWorkMeta(workID, l3Meta)
}

const (
	workMetaQueueSize          = 64
	workMetaWorkers            = 2
	workMetaBGTimeout          = 10 * time.Second
	workMetaCooldownMissing    = 24 * time.Hour
	workMetaCooldownError      = 15 * time.Minute
	workMetaCooldownMaxEntries = 4096
)

type workMetaBG struct {
	mu       sync.Mutex
	closed   bool
	started  bool
	queue    chan uint32
	inFlight map[uint32]struct{}
	cooldown ttlCache[uint32]
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func newWorkMetaBG() workMetaBG {
	return workMetaBG{
		inFlight: make(map[uint32]struct{}),
		cooldown: newTTLCache[uint32](workMetaCooldownMaxEntries),
	}
}

// ScheduleEnsureWorkMeta enqueues a non-blocking, deduplicated background
// EnsureWorkMeta hydration for workID. It obeys the global Open Library rate
// limiter, enforces per-work attempt cooldowns, and never acquires store locks
// or blocks the caller (safe to invoke from HTML render paths or ViewCatalog
// callbacks). It returns true if the work was enqueued.
func (c *Catalog) ScheduleEnsureWorkMeta(workID uint32) bool {
	if c == nil || workID == 0 {
		return false
	}
	now := c.opts.Now()
	c.metaBG.mu.Lock()
	if c.metaBG.closed {
		c.metaBG.mu.Unlock()
		return false
	}
	if _, active := c.metaBG.inFlight[workID]; active {
		c.metaBG.mu.Unlock()
		return false
	}
	if c.metaBG.cooldown.contains(workID, now) {
		c.metaBG.mu.Unlock()
		return false
	}
	if c.metaBG.queue == nil {
		c.metaBG.queue = make(chan uint32, workMetaQueueSize)
	}
	if c.metaBG.inFlight == nil {
		c.metaBG.inFlight = make(map[uint32]struct{})
	}
	select {
	case c.metaBG.queue <- workID:
		c.metaBG.inFlight[workID] = struct{}{}
		c.startWorkMetaWorkersLocked()
		c.metaBG.mu.Unlock()
		return true
	default:
		c.metaBG.mu.Unlock()
		return false
	}
}

func (c *Catalog) startWorkMetaWorkersLocked() {
	if c.metaBG.started || c.metaBG.closed {
		return
	}
	c.metaBG.ctx, c.metaBG.cancel = context.WithCancel(context.Background())
	c.metaBG.started = true
	queue := c.metaBG.queue
	ctx := c.metaBG.ctx
	c.metaBG.wg.Add(workMetaWorkers)
	for range workMetaWorkers {
		go c.workMetaWorker(ctx, queue)
	}
}

func (c *Catalog) workMetaWorker(ctx context.Context, queue <-chan uint32) {
	defer c.metaBG.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case workID := <-queue:
			if ctx.Err() != nil {
				c.finishWorkMetaJob(workID, false, 0)
				return
			}
			jobCtx, cancel := context.WithTimeout(ctx, workMetaBGTimeout)
			_, err := c.EnsureWorkMeta(jobCtx, workID)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					c.finishWorkMetaJob(workID, false, 0)
					return
				}
				if errors.Is(err, store.ErrNotFound) {
					c.finishWorkMetaJob(workID, true, workMetaCooldownMissing)
				} else {
					c.finishWorkMetaJob(workID, true, workMetaCooldownError)
				}
			} else {
				c.finishWorkMetaJob(workID, true, workMetaCooldownMissing)
			}
		}
	}
}

func (c *Catalog) finishWorkMetaJob(workID uint32, recordCooldown bool, ttl time.Duration) {
	now := c.opts.Now()
	c.metaBG.mu.Lock()
	if recordCooldown && ttl > 0 {
		c.metaBG.cooldown.add(workID, now, ttl)
	}
	delete(c.metaBG.inFlight, workID)
	c.metaBG.mu.Unlock()
}
