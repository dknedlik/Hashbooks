package service_test

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestStage4Slice3bCatalogViewForUserHelpersAndIsolation(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID
	bob := f.bob.ID

	// Global L1 work + ReferenceEdition.
	wGlobal := check(f.st.PutWork(model.Work{
		Key:         "/works/OL990001W",
		Title:       "Dune",
		Authors:     []string{"Frank Herbert"},
		Year:        1965,
		MedianPages: 412,
	}))(t)
	wantErr(t, f.st.PutWorkMeta(model.WorkMeta{
		WorkID:         wGlobal.ID,
		SeriesName:     "Dune Chronicles",
		SeriesPosition: "1",
	}), nil)
	edGlobal := check(f.st.PutEdition(model.Edition{
		WorkID:       wGlobal.ID,
		Title:        "Dune Hardcover",
		Format:       model.FormatHardcover,
		PageCount:    412,
		Language:     "eng",
		Flags:        model.EditionFlagReference,
		Contributors: []model.Contributor{{Role: "narrator", Name: "Scott Brick"}},
	}))(t)

	// Alice's private user-local work + private ReferenceEdition.
	wAlice := check(f.st.PutWork(model.Work{
		Key:         "local:alice-earthsea",
		Title:       "Earthsea Private",
		Authors:     []string{"Ursula K. Le Guin", "Private Coauthor"},
		Year:        1968,
		MedianPages: 256,
		OwnerUserID: alice,
	}))(t)
	wantErr(t, f.st.PutWorkMeta(model.WorkMeta{
		WorkID:         wAlice.ID,
		SeriesName:     "Earthsea Private Cycle",
		SeriesPosition: "1",
	}), nil)
	edAlice := check(f.st.PutEdition(model.Edition{
		WorkID:       wAlice.ID,
		Title:        "Earthsea French Edition",
		Format:       model.FormatPaperback,
		PageCount:    256,
		Language:     "fre",
		Flags:        model.EditionFlagReference,
		OwnerUserID:  alice,
		Contributors: []model.Contributor{{Role: "narrator", Name: "Narrator Alice"}},
	}))(t)

	// Alice's private EditionDelta on global work.
	edDelta := check(f.st.PutEdition(model.Edition{
		WorkID:       wGlobal.ID,
		Title:        "Dune Spanish Delta",
		Format:       model.FormatEbook,
		Language:     "spa",
		Flags:        model.EditionFlagDelta,
		OwnerUserID:  alice,
		Contributors: []model.Contributor{{Role: "translator", Name: "Delta Translator"}},
	}))(t)

	f.st.ViewCatalog(func(cv store.CatalogView) {
		// WorkNumericForUser + unscoped fail-closed WorkNumeric.
		if _, ok := cv.WorkNumeric(wAlice.ID); ok {
			t.Errorf("unscoped WorkNumeric leaked private work %d", wAlice.ID)
		}
		if _, ok := cv.WorkNumericForUser(wAlice.ID, 0); ok {
			t.Errorf("WorkNumericForUser(viewer=0) leaked private work %d", wAlice.ID)
		}
		if _, ok := cv.WorkNumericForUser(wAlice.ID, bob); ok {
			t.Errorf("WorkNumericForUser(bob) leaked Alice's private work %d", wAlice.ID)
		}
		if wn, ok := cv.WorkNumericForUser(wAlice.ID, alice); !ok || wn.Year != 1968 || wn.MedianPages != 256 {
			t.Errorf("WorkNumericForUser(alice) = (%+v, %v), want year=1968 pages=256", wn, ok)
		}
		if wn, ok := cv.WorkNumericForUser(wGlobal.ID, bob); !ok || wn.Year != 1965 {
			t.Errorf("WorkNumericForUser(global, bob) = (%+v, %v)", wn, ok)
		}

		// EditionNumericForUser + unscoped fail-closed EditionNumeric.
		if _, ok := cv.EditionNumeric(edAlice.ID); ok {
			t.Errorf("unscoped EditionNumeric leaked private edition %d", edAlice.ID)
		}
		if _, ok := cv.EditionNumeric(edDelta.ID); ok {
			t.Errorf("unscoped EditionNumeric leaked private delta edition %d", edDelta.ID)
		}
		if _, ok := cv.EditionNumericForUser(edDelta.ID, bob); ok {
			t.Errorf("EditionNumericForUser(bob) leaked Alice's delta edition %d", edDelta.ID)
		}
		if en, ok := cv.EditionNumericForUser(edDelta.ID, alice); !ok || en.Format != model.FormatEbook {
			t.Errorf("EditionNumericForUser(alice, delta) = (%+v, %v)", en, ok)
		}
		if en, ok := cv.EditionNumericForUser(edGlobal.ID, 0); !ok || en.Format != model.FormatHardcover {
			t.Errorf("EditionNumericForUser(0, global) = (%+v, %v)", en, ok)
		}

		// WorkTitleBytesForUser & WorkKeyForUser.
		if got := cv.WorkTitleBytesForUser(wAlice.ID, bob); got != nil {
			t.Errorf("WorkTitleBytesForUser(bob) = %q, want nil", got)
		}
		if got := string(cv.WorkTitleBytesForUser(wAlice.ID, alice)); got != "Earthsea Private" {
			t.Errorf("WorkTitleBytesForUser(alice) = %q, want Earthsea Private", got)
		}
		if _, ok := cv.WorkKeyForUser(wAlice.ID, bob); ok {
			t.Errorf("WorkKeyForUser(bob) leaked Alice's private work key")
		}
		if k, ok := cv.WorkKeyForUser(wAlice.ID, alice); !ok || k != "local:alice-earthsea" {
			t.Errorf("WorkKeyForUser(alice) = (%q, %v)", k, ok)
		}

		// WorkAuthorsForUser (handles both global interned authors and privateWorkAuthors).
		if got := cv.WorkAuthorsForUser(wAlice.ID, bob); got != nil {
			t.Errorf("WorkAuthorsForUser(bob) = %v, want nil", got)
		}
		aliceAuthors := cv.WorkAuthorsForUser(wAlice.ID, alice)
		if len(aliceAuthors) != 2 || aliceAuthors[0] != "Ursula K. Le Guin" || aliceAuthors[1] != "Private Coauthor" {
			t.Fatalf("WorkAuthorsForUser(alice) = %v", aliceAuthors)
		}
		// Mutating returned slice must not mutate store's privateWorkAuthors.
		aliceAuthors[0] = "MUTATED"
		if again := cv.WorkAuthorsForUser(wAlice.ID, alice); again[0] != "Ursula K. Le Guin" {
			t.Fatalf("WorkAuthorsForUser returned uncloned slice: %v", again)
		}
		if gAuth := cv.WorkAuthorsForUser(wGlobal.ID, 0); len(gAuth) != 1 || gAuth[0] != "Frank Herbert" {
			t.Errorf("WorkAuthorsForUser(global, 0) = %v", gAuth)
		}

		// WorkHasAuthorForUser (mixed case & lowercase, private & global).
		if cv.WorkHasAuthorForUser(wAlice.ID, bob, "Guin") || cv.WorkAnyAuthorContainsFold(wAlice.ID, "guin") {
			t.Errorf("private author leaked to bob/unscoped")
		}
		if !cv.WorkHasAuthorForUser(wAlice.ID, alice, "Guin") || !cv.WorkHasAuthorForUser(wAlice.ID, alice, "private coauthor") {
			t.Errorf("WorkHasAuthorForUser(alice) failed to match private authors")
		}
		if !cv.WorkHasAuthorForUser(wGlobal.ID, alice, "Herbert") {
			t.Errorf("WorkHasAuthorForUser(alice, global) failed to match global author")
		}

		// CompareWorkTitlePreloweredForUser must check visibility before trusting non-empty lowerA/lowerB.
		// For Alice (owner), wAlice ("earthsea private") > wGlobal ("dune") -> > 0.
		if cmp := cv.CompareWorkTitlePreloweredForUser(wAlice.ID, "earthsea private", wGlobal.ID, "dune", alice); cmp <= 0 {
			t.Errorf("CompareWorkTitlePreloweredForUser(alice) = %d, want > 0", cmp)
		}
		// For Bob and viewer=0, wAlice is invisible -> treated as "" even with non-empty lowerA="zzz" -> "" < "dune" -> < 0!
		if cmp := cv.CompareWorkTitlePreloweredForUser(wAlice.ID, "zzz", wGlobal.ID, "dune", bob); cmp >= 0 {
			t.Errorf("CompareWorkTitlePreloweredForUser(bob, invisible lowerA=zzz) = %d, want < 0 (empty title)", cmp)
		}
		if cmp := cv.CompareWorkTitlePreloweredForUser(wGlobal.ID, "aaa", wAlice.ID, "zzz", 0); cmp <= 0 {
			t.Errorf("CompareWorkTitlePreloweredForUser(0, invisible lowerB=zzz) = %d, want > 0 (empty title)", cmp)
		}
		if cmp := cv.CompareWorkTitlePreloweredForUser(wAlice.ID, "zzz", wAlice.ID, "aaa", bob); cmp != 0 {
			t.Errorf("CompareWorkTitlePreloweredForUser(bob, both invisible) = %d, want 0", cmp)
		}
		// "Dune" < "Earthsea Private" -> < 0 for Alice.
		if cmp := cv.CompareWorkTitleForUser(wGlobal.ID, wAlice.ID, alice); cmp >= 0 {
			t.Errorf("CompareWorkTitleForUser(Dune, Earthsea Private, alice) = %d, want < 0", cmp)
		}
		// For Bob, wAlice is invisible (treated as empty title ""), so "Dune" > "" -> > 0.
		if cmp := cv.CompareWorkTitleForUser(wGlobal.ID, wAlice.ID, bob); cmp <= 0 {
			t.Errorf("CompareWorkTitleForUser(Dune, Earthsea Private, bob) = %d, want > 0 (invisible)", cmp)
		}
		// "Frank Herbert" (surname "Herbert") < "Ursula K. Le Guin" (surname "Guin")? Wait: "Guin" < "Herbert"!
		if cmp := cv.CompareWorkPrimaryAuthorForUser(wAlice.ID, wGlobal.ID, alice); cmp >= 0 {
			t.Errorf("CompareWorkPrimaryAuthorForUser(Guin, Herbert, alice) = %d, want < 0", cmp)
		}
		// For Bob, wAlice is invisible (authorless, sorts after authored), so wAlice > wGlobal -> > 0.
		if cmp := cv.CompareWorkPrimaryAuthorForUser(wAlice.ID, wGlobal.ID, bob); cmp <= 0 {
			t.Errorf("CompareWorkPrimaryAuthorForUser(invisible, Herbert, bob) = %d, want > 0", cmp)
		}
		if cv.WorkHasAuthor(wAlice.ID) {
			t.Errorf("unscoped WorkHasAuthor leaked private work")
		}

		// EditionLanguageBytesForUser & EditionHasContributorForUser.
		if got := cv.EditionLanguageBytesForUser(edAlice.ID, bob); got != nil {
			t.Errorf("EditionLanguageBytesForUser(bob) leaked private edition: %q", got)
		}
		if got := cv.EditionLanguageBytes(edDelta.ID); got != nil {
			t.Errorf("unscoped EditionLanguageBytes leaked private delta: %q", got)
		}
		if got := string(cv.EditionLanguageBytesForUser(edDelta.ID, alice)); got != "spa" {
			t.Errorf("EditionLanguageBytesForUser(alice, delta) = %q, want spa", got)
		}
		if cv.EditionHasContributorForUser(edDelta.ID, bob, "Delta") || cv.EditionAnyContributorContainsFold(edDelta.ID, "delta") {
			t.Errorf("private delta contributor leaked to bob/unscoped")
		}
		if !cv.EditionHasContributorForUser(edDelta.ID, alice, "Delta") || !cv.EditionHasContributorForUser(edAlice.ID, alice, "narrator alice") {
			t.Errorf("EditionHasContributorForUser(alice) failed to match private contributors")
		}
	})
}

func TestStage4Slice3bPrivateWorkAndEditionDeltaAcrossAllServiceAPIs(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID
	refCoverSHA := [32]byte{1, 2, 3, 4}
	privCoverSHA := [32]byte{9, 8, 7, 6}

	// Global L1 work with locked ReferenceEdition + a second global work by same author for SimilarWorks.
	wGlobal := check(f.st.PutWork(model.Work{
		Key:            "/works/OL991001W",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		Year:           1965,
		MedianPages:    400,
		Flags:          model.WorkFlagCoverLocked,
		GenreThemes:    model.GenreSciFi,
		ToneMask:       model.ToneAtmospheric,
		ReadingProfile: model.DemandDemanding,
	}))(t)
	edGlobalRef := check(f.st.PutEdition(model.Edition{
		WorkID:      wGlobal.ID,
		Title:       "Dune Reference",
		Format:      model.FormatHardcover,
		PageCount:   400,
		Language:    "eng",
		CoverSHA256: refCoverSHA,
		Flags:       model.EditionFlagReference,
	}))(t)
	wSimilar := check(f.st.PutWork(model.Work{
		Key:         "/works/OL991002W",
		Title:       "Dune Messiah",
		Authors:     []string{"Frank Herbert"},
		Year:        1969,
		GenreThemes: model.GenreSciFi,
		ToneMask:    model.ToneAtmospheric,
	}))(t)

	// Alice's private EditionDelta on global work (0 pages & empty cover -> inherits 400 pages & refCoverSHA).
	edDelta := check(f.st.PutEdition(model.Edition{
		WorkID:       wGlobal.ID,
		Title:        "Dune Spanish Kindle",
		Format:       model.FormatEbook,
		ISBN13:       "9780000000123",
		Language:     "spa",
		Flags:        model.EditionFlagDelta,
		OwnerUserID:  alice,
		Contributors: []model.Contributor{{Role: "translator", Name: "Mateo Trad"}},
	}))(t)

	// Alice's private user-local work (shares author "Frank Herbert" to verify SimilarWorksForUser).
	wPriv := check(f.st.PutWork(model.Work{
		Key:         "local:alice-private-chronicle",
		Title:       "Aardvark Private Chronicle",
		Authors:     []string{"Zora Private", "Frank Herbert"},
		Year:        2024,
		MedianPages: 320,
		GenreThemes: model.GenreSciFi,
		OwnerUserID: alice,
	}))(t)
	wantErr(t, f.st.PutWorkMeta(model.WorkMeta{
		WorkID:         wPriv.ID,
		SeriesName:     "Private Saga",
		SeriesPosition: "1",
		Subjects:       []string{"Science Fiction"},
	}), nil)
	edPrivRef := check(f.st.PutEdition(model.Edition{
		WorkID:       wPriv.ID,
		Title:        "Aardvark Paperback",
		Format:       model.FormatPaperback,
		PageCount:    320,
		Language:     "deu",
		CoverSHA256:  privCoverSHA,
		Flags:        model.EditionFlagReference,
		OwnerUserID:  alice,
		Contributors: []model.Contributor{{Role: "narrator", Name: "Clara Voice"}},
	}))(t)

	// Second private work in TBR for PickThree testing.
	wPrivTBR := check(f.st.PutWork(model.Work{
		Key:         "local:alice-tbr",
		Title:       "Zephyr Private TBR",
		Authors:     []string{"Aaron Priv"},
		Year:        2025,
		OwnerUserID: alice,
	}))(t)
	check(f.s.AddBook(alice, service.AddBookInput{WorkID: wPrivTBR.ID, Status: model.StatusTBR}))(t)

	// Start reading both wPriv (with edPrivRef) and wGlobal (with private edDelta).
	check(f.s.AddBook(alice, service.AddBookInput{
		WorkID:      wPriv.ID,
		EditionID:   edPrivRef.ID,
		Status:      model.StatusReading,
		StartedDate: 20260101,
	}))(t)
	check(f.s.AddBook(alice, service.AddBookInput{
		WorkID:      wGlobal.ID,
		EditionID:   edDelta.ID,
		Status:      model.StatusReading,
		StartedDate: 20260105,
	}))(t)

	// LogProgress on both private work AND private delta (inherits 400 pages from edGlobalRef!).
	pPriv := check(f.s.LogProgress(alice, wPriv.ID, service.LogProgressInput{
		Unit:     model.UnitPages,
		Value:    160,
		LoggedAt: f.now.Unix(),
	}))(t)
	if pPriv.EstimatedPercent != 50 {
		t.Errorf("LogProgress(private work) percent = %v, want 50", pPriv.EstimatedPercent)
	}
	pDelta := check(f.s.LogProgress(alice, wGlobal.ID, service.LogProgressInput{
		Unit:     model.UnitPages,
		Value:    200,
		LoggedAt: f.now.Unix(),
	}))(t)
	if pDelta.EstimatedPercent != 50 {
		t.Errorf("LogProgress(private delta) percent = %v, want 50 (inherited 400 pages)", pDelta.EstimatedPercent)
	}

	// AddNote + ListNotes searching private work title & author.
	note := check(f.s.AddNote(alice, service.AddNoteInput{
		WorkID: wPriv.ID,
		Kind:   model.NoteQuote,
		Text:   "Private unforgettable quote",
	}))(t)
	if note.WorkTitle != "Aardvark Private Chronicle" {
		t.Errorf("AddNote WorkTitle = %q, want Aardvark Private Chronicle", note.WorkTitle)
	}
	notesByAuthor := check(f.s.ListNotes(alice, service.NotesFilter{Query: "Zora"}))(t)
	if notesByAuthor.Total != 1 || notesByAuthor.Notes[0].WorkID != wPriv.ID {
		t.Errorf("ListNotes(Query=Zora) = %+v, want 1 match for wPriv", notesByAuthor)
	}

	// Finish both books (overlapping read dates 2026-01-01..2026-01-10 and 2026-01-05..2026-01-12).
	r16 := model.Rating(16)
	r20 := model.Rating(20)
	_, _, err := f.s.FinishBook(alice, wPriv.ID, service.FinishBookInput{EndedDate: 20260110, Rating: &r16})
	wantErr(t, err, nil)
	_, _, err = f.s.FinishBook(alice, wGlobal.ID, service.FinishBookInput{EndedDate: 20260112, Rating: &r20})
	wantErr(t, err, nil)

	// SetOverrides & UpdateBook on private work / private delta.
	check(f.s.SetOverrides(alice, wPriv.ID, service.OverridesInput{
		ToneOverridden: true,
		ToneOverride:   model.ToneHopeful,
	}))(t)
	check(f.s.UpdateBook(alice, wGlobal.ID, service.UpdateBookInput{
		EditionID: &edDelta.ID,
	}))(t)
	// ChangeEdition round-trip: global ref -> private delta.
	check(f.s.ChangeEdition(alice, wGlobal.ID, edGlobalRef.ID))(t)
	check(f.s.ChangeEdition(alice, wGlobal.ID, edDelta.ID))(t)

	// ListBooks: sort by title_asc ("Aardvark Private Chronicle" < "Dune" < "Zephyr Private TBR").
	byTitle := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Sort: "title_asc"}))(t)
	if byTitle.Total != 3 ||
		byTitle.Books[0].Work.ID != wPriv.ID ||
		byTitle.Books[1].Work.ID != wGlobal.ID ||
		byTitle.Books[2].Work.ID != wPrivTBR.ID {
		t.Fatalf("ListBooks(title_asc) order unexpected: total=%d ids=[%d,%d,%d]",
			byTitle.Total, byTitle.Books[0].Work.ID, byTitle.Books[1].Work.ID, byTitle.Books[2].Work.ID)
	}
	// Verify private EditionDelta inherited refCoverSHA in BookSummary!
	if byTitle.Books[1].CoverSHA256 != refCoverSHA {
		t.Errorf("BookSummary for private EditionDelta CoverSHA256 = %x, want inherited %x", byTitle.Books[1].CoverSHA256, refCoverSHA)
	}

	// ListBooks: sort by author_asc ("Frank Herbert" < "Aaron Priv" < "Zora Private").
	byAuthor := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Sort: "author_asc"}))(t)
	if byAuthor.Total != 3 ||
		byAuthor.Books[0].Work.ID != wGlobal.ID ||
		byAuthor.Books[1].Work.ID != wPrivTBR.ID ||
		byAuthor.Books[2].Work.ID != wPriv.ID {
		t.Fatalf("ListBooks(author_asc) order unexpected: [%d,%d,%d], want [%d,%d,%d]",
			byAuthor.Books[0].Work.ID, byAuthor.Books[1].Work.ID, byAuthor.Books[2].Work.ID,
			wGlobal.ID, wPrivTBR.ID, wPriv.ID)
	}

	// ListBooks filters: Format, Author, Language, Contributor, Series, Query, PickThree.
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Format: model.FormatEbook}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wGlobal.ID {
		t.Errorf("ListBooks(Format=Ebook) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Author: "Zora"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPriv.ID {
		t.Errorf("ListBooks(Author=Zora) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Language: "deu"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPriv.ID {
		t.Errorf("ListBooks(Language=deu) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Language: "spa"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wGlobal.ID {
		t.Errorf("ListBooks(Language=spa) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Contributor: "Clara Voice"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPriv.ID {
		t.Errorf("ListBooks(Contributor=Clara Voice) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Contributor: "Mateo Trad"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wGlobal.ID {
		t.Errorf("ListBooks(Contributor=Mateo Trad) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Series: "Private Saga"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPriv.ID {
		t.Errorf("ListBooks(Series=Private Saga) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Query: "aardvark zora"}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPriv.ID {
		t.Errorf("ListBooks(Query=aardvark zora) = %+v", pg)
	}
	if pg := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, PickThree: true}))(t); pg.Total != 1 || pg.Books[0].Work.ID != wPrivTBR.ID {
		t.Errorf("ListBooks(PickThree) = %+v", pg)
	}

	// GetBookDetail on wPriv & wGlobal.
	dPriv := check(f.s.GetBookDetail(alice, wPriv.ID))(t)
	if dPriv.Work.Title != "Aardvark Private Chronicle" || dPriv.CurrentEdition.ID != edPrivRef.ID ||
		len(dPriv.ReadThroughs) != 1 || dPriv.ReadThroughs[0].Edition.ID != edPrivRef.ID ||
		len(dPriv.OverlappingReads) != 1 || dPriv.OverlappingReads[0].WorkID != wGlobal.ID {
		t.Fatalf("GetBookDetail(wPriv) unexpected: work=%q curEd=%d reads=%d overlaps=%+v",
			dPriv.Work.Title, dPriv.CurrentEdition.ID, len(dPriv.ReadThroughs), dPriv.OverlappingReads)
	}
	// SimilarWorksForUser on wPriv should discover global wGlobal/wSimilar via shared author "Frank Herbert".
	foundSimilar := false
	for _, sw := range dPriv.SimilarWorks {
		if sw.Work.ID == wGlobal.ID || sw.Work.ID == wSimilar.ID {
			foundSimilar = true
		}
	}
	if !foundSimilar {
		t.Errorf("GetBookDetail(wPriv).SimilarWorks = %+v, expected global Herbert works", dPriv.SimilarWorks)
	}

	dGlobal := check(f.s.GetBookDetail(alice, wGlobal.ID))(t)
	if dGlobal.CurrentEdition.ID != edDelta.ID || dGlobal.CurrentEdition.CoverSHA256 != refCoverSHA ||
		dGlobal.CurrentEdition.PageCount != 400 ||
		len(dGlobal.ReadThroughs) != 1 || dGlobal.ReadThroughs[0].Edition.ID != edDelta.ID ||
		len(dGlobal.OverlappingReads) != 1 || dGlobal.OverlappingReads[0].WorkID != wPriv.ID ||
		dGlobal.OverlappingReads[0].Title != "Aardvark Private Chronicle" {
		t.Fatalf("GetBookDetail(wGlobal with edDelta) unexpected: curEd=%+v overlaps=%+v", dGlobal.CurrentEdition, dGlobal.OverlappingReads)
	}

	// GetJournal (index + 2026 annual wrap).
	jIdx := check(f.s.GetJournal(alice, 0, 0))(t)
	if len(jIdx.Years) != 1 || jIdx.Years[0].BooksFinished != 2 {
		t.Errorf("GetJournal(index) = %+v, want 2 finished books in 2026", jIdx.Years)
	}
	j2026 := check(f.s.GetJournal(alice, 2026, 0))(t)
	if j2026.BooksFinished != 2 || len(j2026.FinishedBooks) != 2 ||
		j2026.FinishedBooks[0].Title != "Aardvark Private Chronicle" ||
		j2026.FinishedBooks[1].Title != "Dune" ||
		j2026.FinishedBooks[1].CoverSHA256 != refCoverSHA {
		t.Errorf("GetJournal(2026) = %+v", j2026.FinishedBooks)
	}

	// GetStats.
	stats := check(f.s.GetStats(alice, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	if stats.BooksFinished != 2 ||
		stats.FormatCounts[model.FormatPaperback] != 1 ||
		stats.FormatCounts[model.FormatEbook] != 1 {
		t.Errorf("GetStats(2026) = finished=%d formats=%v", stats.BooksFinished, stats.FormatCounts)
	}

	// ExportJSON, ExportCSV, ExportReadsCSV, ExportNotesCSV.
	var jBuf, csvBuf, readsBuf, notesBuf bytes.Buffer
	wantErr(t, f.s.ExportJSON(alice, &jBuf), nil)
	if !strings.Contains(jBuf.String(), "Aardvark Private Chronicle") || !strings.Contains(jBuf.String(), "9780000000123") {
		t.Errorf("ExportJSON missing private work or private delta: %s", jBuf.String())
	}
	wantErr(t, f.s.ExportCSV(alice, &csvBuf), nil)
	if !strings.Contains(csvBuf.String(), "Aardvark Private Chronicle") || !strings.Contains(csvBuf.String(), "9780000000123") {
		t.Errorf("ExportCSV missing private work or private delta: %s", csvBuf.String())
	}
	wantErr(t, f.s.ExportReadsCSV(alice, &readsBuf), nil)
	if !strings.Contains(readsBuf.String(), "Aardvark Private Chronicle") || !strings.Contains(readsBuf.String(), "9780000000123") {
		t.Errorf("ExportReadsCSV missing private work or private delta: %s", readsBuf.String())
	}
	wantErr(t, f.s.ExportNotesCSV(alice, &notesBuf), nil)
	if !strings.Contains(notesBuf.String(), "Aardvark Private Chronicle") || !strings.Contains(notesBuf.String(), "Private unforgettable quote") {
		t.Errorf("ExportNotesCSV missing private work note: %s", notesBuf.String())
	}
}

func TestStage4Slice3bStrictCrossTenantIsolationAndGlobalOnlySharePaths(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID
	bob := f.bob.ID
	refCoverSHA := [32]byte{11, 22, 33, 44}
	deltaCoverSHA := [32]byte{55, 66, 77, 88}
	privCoverSHA := [32]byte{99, 100, 101, 102}

	// Global work + global ReferenceEdition.
	wGlobal := check(f.st.PutWork(model.Work{
		Key:         "/works/OL992001W",
		Title:       "Foundation",
		Authors:     []string{"Isaac Asimov"},
		Year:        1951,
		MedianPages: 255,
	}))(t)
	edGlobalRef := check(f.st.PutEdition(model.Edition{
		WorkID:      wGlobal.ID,
		Title:       "Foundation Global Reference",
		Format:      model.FormatHardcover,
		PageCount:   255,
		CoverSHA256: refCoverSHA,
		Flags:       model.EditionFlagReference,
	}))(t)

	// Alice's private EditionDelta on global work with its own distinct cover.
	edDelta := check(f.st.PutEdition(model.Edition{
		WorkID:      wGlobal.ID,
		Title:       "Alice Private Delta Cover",
		Format:      model.FormatPaperback,
		ISBN13:      "9780000000999",
		CoverSHA256: deltaCoverSHA,
		Flags:       model.EditionFlagDelta,
		OwnerUserID: alice,
	}))(t)

	// Alice's private user-local work + private ReferenceEdition.
	wPriv := check(f.st.PutWork(model.Work{
		Key:         "local:alice-secret-diary",
		Title:       "Alice Top Secret Manuscript",
		Authors:     []string{"Isaac Asimov"},
		Year:        2026,
		MedianPages: 200,
		OwnerUserID: alice,
	}))(t)
	edPriv := check(f.st.PutEdition(model.Edition{
		WorkID:      wPriv.ID,
		Title:       "Secret Edition",
		Format:      model.FormatPaperback,
		PageCount:   200,
		CoverSHA256: privCoverSHA,
		Flags:       model.EditionFlagReference,
		OwnerUserID: alice,
	}))(t)

	// Alice finishes and favorites both wGlobal (via edDelta) and wPriv.
	r20 := model.Rating(20)
	check(f.s.AddBook(alice, service.AddBookInput{WorkID: wGlobal.ID, EditionID: edDelta.ID, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_, aliceRead, err := f.s.FinishBook(alice, wGlobal.ID, service.FinishBookInput{EndedDate: 20260210, Rating: &r20})
	wantErr(t, err, nil)
	check(f.s.SetFavorite(alice, wGlobal.ID, true, 1))(t)

	check(f.s.AddBook(alice, service.AddBookInput{WorkID: wPriv.ID, EditionID: edPriv.ID, Status: model.StatusReading, StartedDate: 20260211}))(t)
	_, _, err = f.s.FinishBook(alice, wPriv.ID, service.FinishBookInput{EndedDate: 20260220, Rating: &r20})
	wantErr(t, err, nil)
	check(f.s.SetFavorite(alice, wPriv.ID, true, 2))(t)

	// --- Bob cross-tenant isolation ---
	if _, err := f.s.GetBookDetail(bob, wPriv.ID); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("GetBookDetail(bob, alicePrivateWork) = %v, want ErrNotFound", err)
	}
	bobGlobalDetail := check(f.s.GetBookDetail(bob, wGlobal.ID))(t)
	for _, ed := range bobGlobalDetail.Editions {
		if ed.ID == edDelta.ID {
			t.Fatalf("Bob saw Alice's private EditionDelta %d in GetBookDetail.Editions", edDelta.ID)
		}
	}
	if _, err := f.s.AddBook(bob, service.AddBookInput{WorkID: wPriv.ID, Status: model.StatusTBR}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("AddBook(bob, alicePrivateWork) = %v, want ErrNotFound", err)
	}
	if _, err := f.s.AddBook(bob, service.AddBookInput{WorkID: wGlobal.ID, EditionID: edDelta.ID, Status: model.StatusTBR}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("AddBook(bob, alicePrivateDelta) = %v, want ErrNotFound", err)
	}
	check(f.s.AddBook(bob, service.AddBookInput{WorkID: wGlobal.ID, EditionID: edGlobalRef.ID, Status: model.StatusReading}))(t)
	if _, err := f.s.ChangeEdition(bob, wGlobal.ID, edDelta.ID); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("ChangeEdition(bob, alicePrivateDelta) = %v, want ErrNotFound", err)
	}
	if _, err := f.s.UpdateBook(bob, wGlobal.ID, service.UpdateBookInput{EditionID: &edDelta.ID}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("UpdateBook(bob, alicePrivateDelta) = %v, want ErrNotFound", err)
	}
	if _, err := f.s.LogProgress(bob, wGlobal.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 10, EditionID: edDelta.ID}); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("LogProgress(bob, alicePrivateDelta) = %v, want ErrNotFound", err)
	}
	if err := f.s.SetReadThroughFormatOverride(bob, aliceRead.ID, model.FormatAudiobook); !errors.Is(err, service.ErrNotFound) {
		t.Errorf("SetReadThroughFormatOverride(bob, aliceRead) = %v, want ErrNotFound", err)
	}
	if sim := f.s.SimilarWorks(wPriv.ID, 6); len(sim) != 0 {
		t.Errorf("unscoped SimilarWorks(wPriv) = %+v, want empty", sim)
	}
	if sim := f.s.SimilarWorksForUser(bob, wPriv.ID, 6); len(sim) != 0 {
		t.Errorf("SimilarWorksForUser(bob, wPriv) = %+v, want empty", sim)
	}
	for _, sw := range f.s.SimilarWorksForUser(bob, wGlobal.ID, 6) {
		if sw.Work.ID == wPriv.ID {
			t.Fatalf("SimilarWorksForUser(bob, wGlobal) leaked Alice's private work")
		}
	}

	// --- Public Share Paths: strictly global-only ---
	_, wrapToken, err := f.s.CreateShareLink(alice, service.CreateShareLinkInput{
		Kind: model.ShareKindWrapYear,
		Year: 2026,
	})
	wantErr(t, err, nil)
	wrapTarget, ok := f.s.ResolveShareLink(wrapToken)
	if !ok {
		t.Fatalf("ResolveShareLink(wrap) failed")
	}
	wrapProj, _, err := f.s.BuildShareProjection(wrapTarget)
	wantErr(t, err, nil)
	if wrapProj.TotalBooks != 1 || wrapProj.BooksFinished != 1 || len(wrapProj.Books) != 1 || len(wrapProj.CardBooks) != 1 {
		t.Fatalf("wrap ShareProjection leaked private work: total=%d finished=%d books=%+v",
			wrapProj.TotalBooks, wrapProj.BooksFinished, wrapProj.Books)
	}
	sb := wrapProj.Books[0]
	if sb.WorkID != wGlobal.ID || sb.EditionID != edGlobalRef.ID || sb.CoverSHA256 != refCoverSHA {
		t.Fatalf("wrap ShareBook leaked private edition or failed ReferenceEdition fallback: %+v (want work=%d ed=%d cover=%x)",
			sb, wGlobal.ID, edGlobalRef.ID, refCoverSHA)
	}
	if sb.CoverSHA256 == deltaCoverSHA || sb.FallbackCoverSHA256 == deltaCoverSHA || sb.EditionID == edDelta.ID {
		t.Fatalf("wrap ShareBook exposed private delta cover/ID: %+v", sb)
	}

	_, favToken, err := f.s.CreateShareLink(alice, service.CreateShareLinkInput{
		Kind: model.ShareKindFavorites,
	})
	wantErr(t, err, nil)
	favTarget, ok := f.s.ResolveShareLink(favToken)
	if !ok {
		t.Fatalf("ResolveShareLink(favorites) failed")
	}
	favProj, _, err := f.s.BuildShareProjection(favTarget)
	wantErr(t, err, nil)
	if favProj.TotalBooks != 1 || len(favProj.Books) != 1 || len(favProj.CardBooks) != 1 {
		t.Fatalf("favorites ShareProjection leaked private work: total=%d books=%+v", favProj.TotalBooks, favProj.Books)
	}
	fb := favProj.Books[0]
	if fb.WorkID != wGlobal.ID || fb.EditionID != edGlobalRef.ID || fb.CoverSHA256 != refCoverSHA {
		t.Fatalf("favorites ShareBook leaked private edition or failed ReferenceEdition fallback: %+v", fb)
	}
}

func TestStage4Slice3bFormatOverridePlumbingAndChangeEdition(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID

	w := check(f.st.PutWork(model.Work{
		Key:         "/works/OL993001W",
		Title:       "The Left Hand of Darkness",
		Authors:     []string{"Ursula K. Le Guin"},
		Year:        1969,
		MedianPages: 304,
	}))(t)
	edRef := check(f.st.PutEdition(model.Edition{
		WorkID:    w.ID,
		Title:     "Left Hand Reference Hardcover",
		Format:    model.FormatHardcover,
		PageCount: 304,
		Flags:     model.EditionFlagReference,
	}))(t)
	edEbook := check(f.st.PutEdition(model.Edition{
		WorkID:    w.ID,
		Title:     "Left Hand Ebook",
		Format:    model.FormatEbook,
		PageCount: 304,
	}))(t)
	edDeltaUnknown := check(f.st.PutEdition(model.Edition{
		WorkID:      w.ID,
		Title:       "Left Hand Formatless Delta",
		Format:      model.FormatUnknown,
		Flags:       model.EditionFlagDelta,
		OwnerUserID: alice,
	}))(t)

	// Read 1 in 2025 on ReferenceEdition (Hardcover), overridden to Paperback.
	check(f.s.AddBook(alice, service.AddBookInput{
		WorkID:      w.ID,
		EditionID:   edRef.ID,
		Status:      model.StatusReading,
		StartedDate: 20250101,
	}))(t)
	_, rt1, err := f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250110})
	wantErr(t, err, nil)
	wantErr(t, f.s.SetUserBookFormatOverride(alice, w.ID, model.FormatPaperback), nil)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, rt1.ID, model.FormatPaperback), nil)

	// Read 2 (reread) in 2025 on the SAME ReferenceEdition, overridden to Audiobook!
	check(f.s.StartReRead(alice, w.ID, edRef.ID, 20250601))(t)
	_, rt2, err := f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250615})
	wantErr(t, err, nil)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, rt2.ID, model.FormatAudiobook), nil)

	// Validation checks.
	wantErr(t, f.s.SetUserBookFormatOverride(alice, w.ID, model.FormatPaperback+1), service.ErrInvalid)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, rt1.ID, model.FormatPaperback+1), service.ErrInvalid)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, 0, model.FormatEbook), service.ErrNotFound)

	// 1. GetBookDetail exposes effective Format + FormatOverride on book and each read.
	det := check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.Format != model.FormatPaperback || det.FormatOverride != model.FormatPaperback || det.CurrentEdition.Format != model.FormatHardcover {
		t.Fatalf("GetBookDetail formats = (eff=%v, ov=%v, ed=%v), want (paperback, paperback, hardcover)",
			det.Format, det.FormatOverride, det.CurrentEdition.Format)
	}
	if len(det.ReadThroughs) != 2 ||
		det.ReadThroughs[0].Format != model.FormatPaperback || det.ReadThroughs[0].FormatOverride != model.FormatPaperback ||
		det.ReadThroughs[1].Format != model.FormatAudiobook || det.ReadThroughs[1].FormatOverride != model.FormatAudiobook {
		t.Fatalf("GetBookDetail ReadThroughs formats = %+v", det.ReadThroughs)
	}

	// 2. GetJournal reflects paperback first read + audiobook reread.
	jv := check(f.s.GetJournal(alice, 2025, 0))(t)
	if len(jv.FinishedBooks) != 2 ||
		jv.FinishedBooks[0].Format != model.FormatPaperback ||
		jv.FinishedBooks[1].Format != model.FormatAudiobook {
		t.Fatalf("GetJournal(2025) formats = [%v, %v], want [paperback, audiobook]",
			jv.FinishedBooks[0].Format, jv.FinishedBooks[1].Format)
	}

	// 3. GetStats counts BOTH paperback and audiobook (and 0 hardcover!) for 2025.
	stAll := check(f.s.GetStats(alice, service.StatsFilter{Year: 2025, ShelfSlot: -1}))(t)
	if stAll.BooksFinished != 2 ||
		stAll.FormatCounts[model.FormatPaperback] != 1 ||
		stAll.FormatCounts[model.FormatAudiobook] != 1 ||
		stAll.FormatCounts[model.FormatHardcover] != 0 {
		t.Fatalf("GetStats(2025) = finished=%d formats=%v, want paperback=1 audiobook=1 hardcover=0",
			stAll.BooksFinished, stAll.FormatCounts)
	}
	stAudio := check(f.s.GetStats(alice, service.StatsFilter{Year: 2025, ShelfSlot: -1, Format: model.FormatAudiobook}))(t)
	if stAudio.BooksFinished != 1 || stAudio.FormatCounts[model.FormatAudiobook] != 1 || stAudio.FormatCounts[model.FormatPaperback] != 0 {
		t.Fatalf("GetStats(2025, Audiobook) = finished=%d formats=%v", stAudio.BooksFinished, stAudio.FormatCounts)
	}
	stPaper := check(f.s.GetStats(alice, service.StatsFilter{Year: 2025, ShelfSlot: -1, Format: model.FormatPaperback}))(t)
	if stPaper.BooksFinished != 1 || stPaper.FormatCounts[model.FormatPaperback] != 1 || stPaper.FormatCounts[model.FormatAudiobook] != 0 {
		t.Fatalf("GetStats(2025, Paperback) = finished=%d formats=%v", stPaper.BooksFinished, stPaper.FormatCounts)
	}

	// 4. ListBooks format filter & SmartShelf format filter honor UserBook.FormatOverride.
	pgPaper := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Format: model.FormatPaperback}))(t)
	if pgPaper.Total != 1 || pgPaper.Books[0].Format != model.FormatPaperback || pgPaper.Books[0].FormatOverride != model.FormatPaperback {
		t.Fatalf("ListBooks(Format=Paperback) = %+v", pgPaper)
	}
	if pgHard := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Format: model.FormatHardcover}))(t); pgHard.Total != 0 {
		t.Fatalf("ListBooks(Format=Hardcover) = %d, want 0 (overridden to paperback)", pgHard.Total)
	}
	ss := check(f.s.SaveSmartShelf(alice, model.SmartShelf{Name: "Paperbacks", ShelfSlot: -1, Format: model.FormatPaperback}))(t)
	if pgSS := check(f.s.ListBooks(alice, service.SmartShelfFilter(ss)))(t); pgSS.Total != 1 || pgSS.Books[0].Work.ID != w.ID {
		t.Fatalf("SmartShelf(Format=Paperback) = %+v", pgSS)
	}

	// 5. ExportCSV, ExportReadsCSV, ExportJSON reflect effective formats.
	var csvBuf, readsBuf, jsonBuf bytes.Buffer
	wantErr(t, f.s.ExportCSV(alice, &csvBuf), nil)
	csvRows := check(csv.NewReader(&csvBuf).ReadAll())(t)
	if len(csvRows) != 2 || csvRows[1][5] != "paperback" {
		t.Fatalf("ExportCSV format = %q, want paperback", csvRows[1][5])
	}
	wantErr(t, f.s.ExportReadsCSV(alice, &readsBuf), nil)
	readRows := check(csv.NewReader(&readsBuf).ReadAll())(t)
	if len(readRows) != 3 || readRows[1][5] != "paperback" || readRows[2][5] != "audiobook" {
		t.Fatalf("ExportReadsCSV formats = [%q, %q], want [paperback, audiobook]", readRows[1][5], readRows[2][5])
	}
	wantErr(t, f.s.ExportJSON(alice, &jsonBuf), nil)
	var parsed struct {
		Books []struct {
			EffectiveFormat model.Format `json:"effective_format"`
			ReadThroughs    []struct {
				EffectiveFormat model.Format `json:"effective_format"`
			} `json:"read_throughs"`
		} `json:"books"`
	}
	wantErr(t, json.Unmarshal(jsonBuf.Bytes(), &parsed), nil)
	if len(parsed.Books) != 1 || parsed.Books[0].EffectiveFormat != model.FormatPaperback ||
		len(parsed.Books[0].ReadThroughs) != 2 ||
		parsed.Books[0].ReadThroughs[0].EffectiveFormat != model.FormatPaperback ||
		parsed.Books[0].ReadThroughs[1].EffectiveFormat != model.FormatAudiobook {
		t.Fatalf("ExportJSON effective formats unexpected: %+v", parsed.Books)
	}

	// 6. ReadThrough inheritance rule:
	//    - Read 3 on same edRef with rt.FormatOverride == FormatUnknown inherits ub.FormatOverride (Paperback).
	//    - Read 4 on distinct concrete edition edEbook with rt.FormatOverride == FormatUnknown uses edEbook.Format (Ebook).
	check(f.s.StartReRead(alice, w.ID, edRef.ID, 20250701))(t)
	_, _, err = f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250710})
	wantErr(t, err, nil)
	// Note: StartReRead with edEbook updates ub.EditionID to edEbook, so test explicit differing read edition
	// by keeping ub.EditionID = edRef and setting Read 4's edition via UpdateReadThrough.
	check(f.s.StartReRead(alice, w.ID, edRef.ID, 20250801))(t)
	_, rt4, err := f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250810})
	wantErr(t, err, nil)
	check(f.s.UpdateReadThrough(alice, w.ID, rt4.ID, service.ReadThroughPatch{EditionID: &edEbook.ID}))(t)

	det2 := check(f.s.GetBookDetail(alice, w.ID))(t)
	if len(det2.ReadThroughs) != 4 ||
		det2.ReadThroughs[2].Format != model.FormatPaperback ||
		det2.ReadThroughs[3].Format != model.FormatEbook {
		t.Fatalf("ReadThrough inheritance failed: rt3=%v (want paperback) rt4=%v (want ebook)",
			det2.ReadThroughs[2].Format, det2.ReadThroughs[3].Format)
	}

	// 7. ChangeEdition clears stale FormatOverride when switching to a DIFFERENT concrete edition,
	//    and preserves FormatOverride on same-edition resubmission or FormatUnknown edition.
	// Same-edition resubmission preserves FormatOverride.
	ubSame := check(f.s.ChangeEdition(alice, w.ID, edRef.ID))(t)
	if ubSame.FormatOverride != model.FormatPaperback {
		t.Fatalf("ChangeEdition same-edition resubmission cleared FormatOverride: got %v, want paperback", ubSame.FormatOverride)
	}
	// Switching to a formatless edition preserves FormatOverride.
	ubDelta := check(f.s.ChangeEdition(alice, w.ID, edDeltaUnknown.ID))(t)
	if ubDelta.FormatOverride != model.FormatPaperback {
		t.Fatalf("ChangeEdition to FormatUnknown edition cleared FormatOverride: got %v, want paperback", ubDelta.FormatOverride)
	}
	// Switching to a DIFFERENT concrete edition clears ub.FormatOverride while preserving historical reads' FormatOverride.
	ubEbook := check(f.s.ChangeEdition(alice, w.ID, edEbook.ID))(t)
	if ubEbook.FormatOverride != model.FormatUnknown {
		t.Fatalf("ChangeEdition to concrete Ebook edition left stale FormatOverride: got %v, want unknown", ubEbook.FormatOverride)
	}
	detAfter := check(f.s.GetBookDetail(alice, w.ID))(t)
	if detAfter.Format != model.FormatEbook || detAfter.FormatOverride != model.FormatUnknown {
		t.Fatalf("GetBookDetail after ChangeEdition(edEbook) = (eff=%v, ov=%v), want (ebook, unknown)",
			detAfter.Format, detAfter.FormatOverride)
	}
	if detAfter.ReadThroughs[0].FormatOverride != model.FormatPaperback || detAfter.ReadThroughs[1].FormatOverride != model.FormatAudiobook {
		t.Fatalf("ChangeEdition clobbered historical read FormatOverrides: rt1=%v rt2=%v",
			detAfter.ReadThroughs[0].FormatOverride, detAfter.ReadThroughs[1].FormatOverride)
	}
}

func TestStage4Slice3bEditionSwitchOverrideRulesAcrossMutations(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID

	w := check(f.st.PutWork(model.Work{
		Key:         "/works/OL994001W",
		Title:       "Hyperion",
		Authors:     []string{"Dan Simmons"},
		MedianPages: 482,
	}))(t)
	edHard := check(f.st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatHardcover, PageCount: 482, Flags: model.EditionFlagReference}))(t)
	edAudio := check(f.st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatAudiobook, AudioSeconds: 36000}))(t)
	edEbook := check(f.st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatEbook, PageCount: 482}))(t)

	// Start active read on edHard and set both book + active read FormatOverrides to Paperback.
	check(f.s.AddBook(alice, service.AddBookInput{WorkID: w.ID, EditionID: edHard.ID, Status: model.StatusReading, StartedDate: 20250101}))(t)
	det := check(f.s.GetBookDetail(alice, w.ID))(t)
	activeID := det.ReadThroughs[0].ID
	wantErr(t, f.s.SetUserBookFormatOverride(alice, w.ID, model.FormatPaperback), nil)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, activeID, model.FormatPaperback), nil)

	// 1. Same-edition UpdateBook, LogProgress, and ChangeEdition MUST preserve both overrides.
	check(f.s.UpdateBook(alice, w.ID, service.UpdateBookInput{EditionID: &edHard.ID}))(t)
	check(f.s.LogProgress(alice, w.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 50, EditionID: edHard.ID}))(t)
	check(f.s.ChangeEdition(alice, w.ID, edHard.ID))(t)
	det = check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.UserBook.FormatOverride != model.FormatPaperback || det.ReadThroughs[0].FormatOverride != model.FormatPaperback {
		t.Fatalf("same-edition resubmissions cleared overrides: ub=%v rt=%v", det.UserBook.FormatOverride, det.ReadThroughs[0].FormatOverride)
	}

	// 2. UpdateBook switching to DIFFERENT concrete edition edAudio clears BOTH book & active read overrides.
	check(f.s.UpdateBook(alice, w.ID, service.UpdateBookInput{EditionID: &edAudio.ID}))(t)
	det = check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.UserBook.FormatOverride != model.FormatUnknown || det.ReadThroughs[0].FormatOverride != model.FormatUnknown {
		t.Fatalf("UpdateBook edition switch left stale overrides: ub=%v rt=%v", det.UserBook.FormatOverride, det.ReadThroughs[0].FormatOverride)
	}

	// 3. LogProgress switching to DIFFERENT concrete edition edEbook clears BOTH book & active read overrides.
	wantErr(t, f.s.SetUserBookFormatOverride(alice, w.ID, model.FormatPaperback), nil)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, activeID, model.FormatPaperback), nil)
	check(f.s.LogProgress(alice, w.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 100, EditionID: edEbook.ID}))(t)
	det = check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.UserBook.FormatOverride != model.FormatUnknown || det.ReadThroughs[0].FormatOverride != model.FormatUnknown {
		t.Fatalf("LogProgress edition switch left stale overrides: ub=%v rt=%v", det.UserBook.FormatOverride, det.ReadThroughs[0].FormatOverride)
	}

	// Finish Read 1 with explicit FormatOverride = Print (historical read).
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, activeID, model.FormatPrint), nil)
	_, _, err := f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250120})
	wantErr(t, err, nil)

	// 4. StartReRead on SAME edition preserves ub.FormatOverride; StartReRead on DIFFERENT concrete edition clears ub.FormatOverride
	//    while leaving historical Read 1's FormatOverride untouched.
	wantErr(t, f.s.SetUserBookFormatOverride(alice, w.ID, model.FormatPaperback), nil)
	check(f.s.StartReRead(alice, w.ID, edEbook.ID, 20250201))(t)
	det = check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.UserBook.FormatOverride != model.FormatPaperback {
		t.Fatalf("same-edition StartReRead cleared ub.FormatOverride: got %v", det.UserBook.FormatOverride)
	}
	_, _, err = f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250210})
	wantErr(t, err, nil)

	check(f.s.StartReRead(alice, w.ID, edHard.ID, 20250301))(t)
	det = check(f.s.GetBookDetail(alice, w.ID))(t)
	if det.UserBook.FormatOverride != model.FormatUnknown {
		t.Fatalf("different-edition StartReRead left stale ub.FormatOverride: got %v", det.UserBook.FormatOverride)
	}
	if det.ReadThroughs[0].FormatOverride != model.FormatPrint {
		t.Fatalf("StartReRead clobbered historical Read 1 FormatOverride: got %v", det.ReadThroughs[0].FormatOverride)
	}

	// 5. SetReadThroughFormatOverride rejects soft-deleted book's read with ErrNotFound.
	wantErr(t, f.s.RemoveBook(alice, w.ID, false), nil)
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, activeID, model.FormatEbook), service.ErrNotFound)
}

func TestStage4Slice3bExportJSONPreservesUnresolvedHistoricalReadAndDetailParity(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID

	w := check(f.st.PutWork(model.Work{
		Key:         "/works/OL995001W",
		Title:       "Unresolved Read Work",
		Authors:     []string{"Author Parity"},
		MedianPages: 200,
	}))(t)
	// Ordinary edition (NO EditionFlagReference!).
	edConcrete := check(f.st.PutEdition(model.Edition{
		WorkID:    w.ID,
		Title:     "Hardcover 400p",
		ISBN13:    "9780123456701",
		Format:    model.FormatHardcover,
		PageCount: 400,
	}))(t)

	// Start & log progress & finish with NO edition selected (EditionID == 0).
	check(f.s.AddBook(alice, service.AddBookInput{WorkID: w.ID, Status: model.StatusReading, StartedDate: 20250101}))(t)
	check(f.s.LogProgress(alice, w.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 50, LoggedAt: f.now.Unix()}))(t)
	_, rNoEd, err := f.s.FinishBook(alice, w.ID, service.FinishBookInput{EndedDate: 20250110})
	wantErr(t, err, nil)

	// P2 #4: Before selecting an edition, work has an ordinary edition (no ReferenceEdition):
	// BookDetail.Format MUST be FormatUnknown (matching ListBooks / GetStats / exports), while CurrentEdition displays edConcrete.
	detBefore := check(f.s.GetBookDetail(alice, w.ID))(t)
	if detBefore.Format != model.FormatUnknown {
		t.Fatalf("GetBookDetail.Format with unselected ordinary edition = %v, want FormatUnknown", detBefore.Format)
	}
	if detBefore.CurrentEdition.ID != edConcrete.ID {
		t.Fatalf("GetBookDetail.CurrentEdition.ID = %d, want display fallback %d", detBefore.CurrentEdition.ID, edConcrete.ID)
	}
	listBefore := check(f.s.ListBooks(alice, service.BooksFilter{ShelfSlot: -1}))(t)
	if listBefore.Books[0].Format != detBefore.Format {
		t.Fatalf("GetBookDetail.Format (%v) != ListBooks.Format (%v)", detBefore.Format, listBefore.Books[0].Format)
	}

	// Now assign edConcrete to the UserBook (without touching historical rNoEd).
	check(f.s.ChangeEdition(alice, w.ID, edConcrete.ID))(t)

	// P1 #2: ExportJSON MUST NOT substitute edConcrete for historical unresolved rNoEd (neither format nor 400-page progress calc!).
	var jBuf bytes.Buffer
	wantErr(t, f.s.ExportJSON(alice, &jBuf), nil)
	var parsed struct {
		Books []struct {
			EffectiveFormat model.Format `json:"effective_format"`
			ReadThroughs    []struct {
				Edition         model.Edition `json:"edition"`
				EffectiveFormat model.Format  `json:"effective_format"`
				ProgressLogs    []struct {
					EstimatedPercent float64 `json:"estimated_percent"`
				} `json:"progress_logs"`
			} `json:"read_throughs"`
		} `json:"books"`
	}
	wantErr(t, json.Unmarshal(jBuf.Bytes(), &parsed), nil)
	if len(parsed.Books) != 1 || parsed.Books[0].EffectiveFormat != model.FormatHardcover || len(parsed.Books[0].ReadThroughs) != 1 {
		t.Fatalf("ExportJSON structure unexpected: %+v", parsed.Books)
	}
	rtOut := parsed.Books[0].ReadThroughs[0]
	if rtOut.Edition.ID != 0 || rtOut.EffectiveFormat != model.FormatUnknown {
		t.Fatalf("ExportJSON substituted book edition for unresolved historical read: edID=%d effFormat=%v", rtOut.Edition.ID, rtOut.EffectiveFormat)
	}
	// 50 / 200 median pages = 25% (NOT 50 / 400 = 12.5% from substituted edConcrete!).
	if len(rtOut.ProgressLogs) != 1 || rtOut.ProgressLogs[0].EstimatedPercent != 25 {
		t.Fatalf("ExportJSON progress estimated_percent = %+v, want 25 (median pages, not substituted edition)", rtOut.ProgressLogs)
	}

	// Explicit ReadThrough.FormatOverride IS honored in both ExportJSON and ExportReadsCSV even when EditionID == 0.
	wantErr(t, f.s.SetReadThroughFormatOverride(alice, rNoEd.ID, model.FormatAudiobook), nil)
	jBuf.Reset()
	wantErr(t, f.s.ExportJSON(alice, &jBuf), nil)
	wantErr(t, json.Unmarshal(jBuf.Bytes(), &parsed), nil)
	if parsed.Books[0].ReadThroughs[0].EffectiveFormat != model.FormatAudiobook {
		t.Fatalf("ExportJSON did not honor explicit FormatOverride on unresolved read: got %v", parsed.Books[0].ReadThroughs[0].EffectiveFormat)
	}
	var readsBuf bytes.Buffer
	wantErr(t, f.s.ExportReadsCSV(alice, &readsBuf), nil)
	rows := check(csv.NewReader(&readsBuf).ReadAll())(t)
	if len(rows) != 2 || rows[1][3] != "" || rows[1][5] != "audiobook" {
		t.Fatalf("ExportReadsCSV with explicit FormatOverride on unresolved read = %+v", rows)
	}
}

func TestStage4Slice3bShareFavoritesInterleavedPastLimit(t *testing.T) {
	f := newFixture(t)
	alice := f.alice.ID

	// Create 28 global favorites and 5 private favorites interleaved throughout.
	const globalCount = service.MaxShareFavoriteBooks + 4 // 28
	privIDs := make(map[uint32]bool)
	for i := range globalCount {
		gw := check(f.st.PutWork(model.Work{
			Key:     "/works/OL996" + string(rune('a'+i/26)) + string(rune('a'+i%26)) + "W",
			Title:   "Global Fav",
			Authors: []string{"Public Author"},
		}))(t)
		check(f.s.AddBook(alice, service.AddBookInput{WorkID: gw.ID, Status: model.StatusFinished}))(t)
		check(f.s.SetFavorite(alice, gw.ID, true, 0))(t)

		if i%6 == 0 {
			pw := check(f.st.PutWork(model.Work{
				Key:         "local:alice-priv-fav-" + string(rune('0'+i/6)),
				Title:       "Private Secret Fav",
				Authors:     []string{"Secret Author"},
				OwnerUserID: alice,
			}))(t)
			privIDs[pw.ID] = true
			check(f.s.AddBook(alice, service.AddBookInput{WorkID: pw.ID, Status: model.StatusFinished}))(t)
			var rank uint8
			if i == 0 {
				rank = 1 // Even pinned rank 1 private favorite MUST be excluded from public share!
			}
			check(f.s.SetFavorite(alice, pw.ID, true, rank))(t)
		}
	}

	_, tok, err := f.s.CreateShareLink(alice, service.CreateShareLinkInput{Kind: model.ShareKindFavorites})
	wantErr(t, err, nil)
	target, ok := f.s.ResolveShareLink(tok)
	if !ok {
		t.Fatalf("ResolveShareLink failed")
	}
	proj, _, err := f.s.BuildShareProjection(target)
	wantErr(t, err, nil)
	if proj.TotalBooks != globalCount {
		t.Fatalf("ShareProjection(Favorites).TotalBooks = %d, want %d (excluding all %d private favorites)", proj.TotalBooks, globalCount, len(privIDs))
	}
	if len(proj.Books) != service.MaxShareFavoriteBooks || len(proj.CardBooks) != service.MaxShareCardCoverBooks {
		t.Fatalf("ShareProjection(Favorites) len(Books)=%d len(CardBooks)=%d, want %d/%d",
			len(proj.Books), len(proj.CardBooks), service.MaxShareFavoriteBooks, service.MaxShareCardCoverBooks)
	}
	for _, b := range proj.Books {
		if privIDs[b.WorkID] {
			t.Fatalf("ShareProjection(Favorites) leaked private work %d", b.WorkID)
		}
	}
}
