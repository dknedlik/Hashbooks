package service_test

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func boolPtr(v bool) *bool                         { return &v }
func uint8Ptr(v uint8) *uint8                      { return &v }
func ratingPtr(v model.Rating) *model.Rating       { return &v }
func statusPtr(v model.Status) *model.Status       { return &v }
func dnfKindPtr(v model.DNFKind) *model.DNFKind    { return &v }
func noteKindPtr(v model.NoteKind) *model.NoteKind { return &v }
func datePtr(v model.Date) *model.Date             { return &v }
func strPtr(v string) *string                      { return &v }

func TestPhase2FavoriteAndAtomicRankDisplacement(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID
	w3 := check(f.st.PutWork(model.Work{
		Key: "w3", Title: "Third Star", Authors: []string{"Author Three"},
		ToneMask: model.ToneHopeful,
	}))(t).ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w3, Status: model.StatusTBR}))(t)

	// Invalid favorite rank (> MaxPinnedFavorites) and contradictory Favorite=false + rank>0.
	_, err := f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{FavoriteRank: uint8Ptr(model.MaxPinnedFavorites + 1)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{Favorite: boolPtr(false), FavoriteRank: uint8Ptr(1)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateBook(uid, w1, service.UpdateBookInput{FavoriteRank: uint8Ptr(6)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.SetFavorite(uid, w1, false, 2)
	wantErr(t, err, service.ErrInvalid)

	// Pinning rank > 0 automatically sets Favorite = true.
	b1 := check(f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{FavoriteRank: uint8Ptr(1)}))(t)
	if !b1.Favorite || b1.FavoriteRank != 1 {
		t.Fatalf("b1 = %+v, want Favorite=true FavoriteRank=1", b1)
	}
	b3 := check(f.s.SetFavorite(uid, w3, true, 2))(t)
	if !b3.Favorite || b3.FavoriteRank != 2 {
		t.Fatalf("b3 = %+v, want Favorite=true FavoriteRank=2", b3)
	}

	// Atomic displacement via PutUserBooks: pinning w2 to rank 1 clears w1's rank in ONE WAL frame.
	lsnBefore := f.st.LSN()
	b2 := check(f.s.PatchRateReviewAndOverrides(uid, w2, service.PatchBookInput{FavoriteRank: uint8Ptr(1)}))(t)
	if !b2.Favorite || b2.FavoriteRank != 1 {
		t.Fatalf("b2 = %+v, want Favorite=true FavoriteRank=1", b2)
	}
	if got := f.st.LSN(); got != lsnBefore+1 {
		t.Fatalf("LSN delta = %d, want 1 (atomic PutUserBooks opBatch)", got-lsnBefore)
	}
	d1 := check(f.s.GetBookDetail(uid, w1))(t)
	if !d1.UserBook.Favorite || d1.UserBook.FavoriteRank != 0 {
		t.Fatalf("displaced w1 = %+v, want Favorite=true FavoriteRank=0", d1.UserBook)
	}

	// Combined ReviewText + displaced FavoriteRank via UpdateBook keeps zero duplicate ranks.
	b1Updated := check(f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		FavoriteRank: uint8Ptr(1),
		ReviewText:   strPtr("Back on top"),
	}))(t)
	if !b1Updated.Favorite || b1Updated.FavoriteRank != 1 {
		t.Fatalf("b1Updated = %+v, want rank 1", b1Updated)
	}
	d1 = check(f.s.GetBookDetail(uid, w1))(t)
	d2 := check(f.s.GetBookDetail(uid, w2))(t)
	if d1.UserBookText.ReviewText != "Back on top" || d1.UserBook.FavoriteRank != 1 || d2.UserBook.FavoriteRank != 0 {
		t.Fatalf("after combined update: d1=(%q, rank=%d) d2=(rank=%d)", d1.UserBookText.ReviewText, d1.UserBook.FavoriteRank, d2.UserBook.FavoriteRank)
	}

	// ListBooks with FavoriteOnly and favorite_rank_asc orders rank 1, rank 2, then unranked favorite.
	favPage := check(f.s.ListBooks(uid, service.BooksFilter{
		ShelfSlot:    -1,
		FavoriteOnly: true,
		Sort:         "favorite_rank_asc",
	}))(t)
	if favPage.Total != 3 || favPage.Books[0].Work.ID != w1 || favPage.Books[1].Work.ID != w3 || favPage.Books[2].Work.ID != w2 {
		t.Fatalf("favorite_rank_asc order = %+v, want [%d, %d, %d]", favPage.Books, w1, w3, w2)
	}

	// Explicit Favorite=false clears FavoriteRank=0.
	b1Cleared := check(f.s.UpdateBook(uid, w1, service.UpdateBookInput{Favorite: boolPtr(false)}))(t)
	if b1Cleared.Favorite || b1Cleared.FavoriteRank != 0 {
		t.Fatalf("unfavorited b1 = %+v, want Favorite=false FavoriteRank=0", b1Cleared)
	}

	// ClearToneOverride resets ToneOverridden=false and reverts EffectiveTone to Work.ToneMask.
	overrideTone := model.ToneWitty
	_ = check(f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{
		ToneOverridden: boolPtr(true),
		ToneOverride:   &overrideTone,
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.EffectiveTone != model.ToneWitty || !d.UserBook.ToneOverridden {
		t.Fatalf("overridden tone = %v (overridden=%v), want ToneWitty", d.EffectiveTone, d.UserBook.ToneOverridden)
	}
	// Contradictory ClearToneOverride=true with ToneOverridden=true returns ErrInvalid.
	_, err = f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{
		ClearToneOverride: boolPtr(true),
		ToneOverridden:    boolPtr(true),
	})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		ClearToneOverride: boolPtr(true),
		ToneOverride:      &overrideTone,
	})
	wantErr(t, err, service.ErrInvalid)
	// Valid ClearToneOverride reverts to Work.ToneMask (ToneAtmospheric|ToneTense).
	_ = check(f.s.UpdateBook(uid, w1, service.UpdateBookInput{ClearToneOverride: boolPtr(true)}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.ToneOverridden || d.UserBook.ToneOverride != 0 || d.EffectiveTone != f.work.ToneMask {
		t.Fatalf("after ClearToneOverride: overridden=%v overrides=%v effective=%v, want %v",
			d.UserBook.ToneOverridden, d.UserBook.ToneOverride, d.EffectiveTone, f.work.ToneMask)
	}
}

func TestPhase2SoftDeleteTrashRestoreAndReAddReImport(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260205}))(t)
	_ = check(f.s.SetFavorite(uid, w1, true, 1))(t)
	_ = check(f.s.RateAndReview(uid, w1, service.RateReviewInput{
		Rating:             18,
		ReviewText:         "Great atmospheric mystery",
		PrivateNotes:       "secret note",
		ContentWarningNote: "spoilers",
	}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:   w1,
		Kind:     model.NoteQuote,
		Location: "p. 12",
		Text:     "Into the dark",
	}))(t)
	_, readDNF, err := f.s.MarkDNF(uid, w1, service.MarkDNFInput{
		DNFKind:    model.DNFSoft,
		EndedDate:  20260220,
		DNFReason:  "Need a break",
		Reflection: strPtr("Will come back later"),
	})
	wantErr(t, err, nil)

	// Confirm overlap exists before removal.
	d2Before := check(f.s.GetBookDetail(uid, w2))(t)
	if len(d2Before.OverlappingReads) != 1 || d2Before.OverlappingReads[0].WorkID != w1 {
		t.Fatalf("expected overlap with w1 before removal, got %+v", d2Before.OverlappingReads)
	}

	// Soft-delete w1 without wiping text.
	wantErr(t, f.s.RemoveBook(uid, w1, false), nil)
	// Second RemoveBook returns ErrNotFound.
	wantErr(t, f.s.RemoveBook(uid, w1, false), service.ErrNotFound)

	// 1. ListBooks excludes w1; ListRemovedBooks / RemovedOnly returns w1; IncludeRemoved returns both.
	live := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1}))(t)
	if live.Total != 1 || live.Books[0].Work.ID != w2 {
		t.Fatalf("live books = %+v, want only w2", live.Books)
	}
	trash := check(f.s.ListRemovedBooks(uid, 10, 0))(t)
	if trash.Total != 1 || trash.Books[0].Work.ID != w1 || trash.Books[0].UserBook.DeletedAt == 0 || trash.Books[0].UserBook.FavoriteRank != 0 {
		t.Fatalf("trash = %+v, want w1 with DeletedAt>0 FavoriteRank=0", trash.Books)
	}
	all := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, IncludeRemoved: true}))(t)
	if all.Total != 2 {
		t.Fatalf("IncludeRemoved total = %d, want 2", all.Total)
	}
	_, err = f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, IncludeRemoved: true, RemovedOnly: true})
	wantErr(t, err, service.ErrInvalid)

	// 2. GetBookDetail returns HasUserBook=false without leaking private data; overlaps exclude w1.
	d1Removed := check(f.s.GetBookDetail(uid, w1))(t)
	if d1Removed.HasUserBook || d1Removed.UserBook.ID != 0 || d1Removed.UserBookText.ReviewText != "" || len(d1Removed.ReadThroughs) != 0 {
		t.Fatalf("GetBookDetail leaked removed book data: %+v", d1Removed)
	}
	if d1Removed.Work.ID != w1 || len(d1Removed.Editions) == 0 {
		t.Fatalf("GetBookDetail failed to load catalog work for removed book: %+v", d1Removed)
	}
	d2After := check(f.s.GetBookDetail(uid, w2))(t)
	if len(d2After.OverlappingReads) != 0 {
		t.Fatalf("OverlappingReads leaked removed book: %+v", d2After.OverlappingReads)
	}

	// 3. Stats, Journal, Notes, and default Exports all exclude w1.
	stats := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if stats.DNFCount != 0 || stats.FavoriteCount != 0 || stats.ReadingCount != 1 {
		t.Fatalf("stats included removed book: %+v", stats)
	}
	jv := check(f.s.GetJournal(uid, 2026, 0))(t)
	if jv.DNFCount != 0 || jv.FavoriteCount != 0 {
		t.Fatalf("journal included removed book: %+v", jv)
	}
	notes := check(f.s.ListNotes(uid, service.NotesFilter{}))(t)
	if notes.Total != 0 {
		t.Fatalf("ListNotes included removed book: %+v", notes)
	}

	// 4. Every mutation path rejects soft-deleted book with ErrNotFound.
	wantErr(t, func() error {
		_, e := f.s.UpdateBook(uid, w1, service.UpdateBookInput{Rating: ratingPtr(12)})
		return e
	}(), service.ErrNotFound)
	wantErr(t, func() error {
		_, e := f.s.PatchRateReviewAndOverrides(uid, w1, service.PatchBookInput{Rating: ratingPtr(12)})
		return e
	}(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.ChangeEdition(uid, w1, f.audio.ID); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.StartReRead(uid, w1, 0, 20260301); return e }(), service.ErrNotFound)
	wantErr(t, func() error {
		_, e := f.s.LogProgress(uid, w1, service.LogProgressInput{Unit: model.UnitPages, Value: 10})
		return e
	}(), service.ErrNotFound)
	wantErr(t, func() error { _, _, e := f.s.FinishBook(uid, w1, service.FinishBookInput{}); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, _, e := f.s.MarkDNF(uid, w1, service.MarkDNFInput{}); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, Text: "nope"}); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.SetBookShelves(uid, w1, 0); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.UpdateStatus(uid, w1, model.StatusTBR, 0, 0); return e }(), service.ErrNotFound)
	wantErr(t, func() error { _, e := f.s.SetFavorite(uid, w1, true, 1); return e }(), service.ErrNotFound)
	wantErr(t, func() error {
		_, e := f.s.UpdateReadThrough(uid, w1, readDNF.ID, service.ReadThroughPatch{Rating: ratingPtr(10)})
		return e
	}(), service.ErrNotFound)

	// 5. MergeImportedBook & CommitImportedChunk keep soft-deleted book removed by default.
	wantErr(t, f.s.MergeImportedBook(t.Context(), uid, service.ImportedBook{
		Book: model.UserBook{WorkID: w1, Status: model.StatusFinished, Rating: 20},
	}), nil)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.HasUserBook {
		t.Fatalf("MergeImportedBook resurrected soft-deleted book")
	}
	job := check(f.st.PutImportJob(uid, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportRunning, TotalRows: 1}))(t)
	committed, err := f.s.CommitImportedChunk(t.Context(), uid, []service.ImportedRowCommit{{
		Row:      model.ImportRow{JobID: job.ID, RowIndex: 1, Status: model.ImportRowMatched, ResolvedWorkID: w1, RawTitle: f.work.Title},
		HasMerge: true,
		Merge:    service.ImportedBook{Book: model.UserBook{WorkID: w1, Status: model.StatusFinished}},
	}})
	wantErr(t, err, nil)
	if committed != 1 {
		t.Fatalf("CommitImportedChunk committed = %d, want 1", committed)
	}
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.HasUserBook {
		t.Fatalf("CommitImportedChunk resurrected soft-deleted book")
	}

	// 6. RestoreBook brings w1 back with text intact and Favorite preserved, FavoriteRank == 0.
	wantErr(t, f.s.RestoreBook(uid, w1), nil)
	wantErr(t, f.s.RestoreBook(uid, w1), service.ErrNotFound) // already live
	d1Restored := check(f.s.GetBookDetail(uid, w1))(t)
	if !d1Restored.HasUserBook || !d1Restored.UserBook.Favorite || d1Restored.UserBook.FavoriteRank != 0 ||
		d1Restored.UserBookText.ReviewText != "Great atmospheric mystery" ||
		d1Restored.ReadThroughs[0].DNFReason != "Need a break" ||
		d1Restored.ReadThroughs[0].Reflection != "Will come back later" {
		t.Fatalf("restored detail unexpected: %+v", d1Restored)
	}

	// 7. RemoveBook with wipeText=true scrubs UserBookText, Reflection, DNFReason, and ProgressNotes.
	wantErr(t, f.s.RemoveBook(uid, w1, true), nil)
	wantErr(t, f.s.RestoreBook(uid, w1), nil)
	d1Wiped := check(f.s.GetBookDetail(uid, w1))(t)
	if d1Wiped.UserBookText.ReviewText != "" || d1Wiped.UserBookText.PrivateNotes != "" || d1Wiped.UserBookText.ContentWarningNote != "" ||
		d1Wiped.ReadThroughs[0].DNFReason != "" || d1Wiped.ReadThroughs[0].Reflection != "" ||
		d1Wiped.ReadThroughs[0].ProgressLogs[0].Note != "" || d1Wiped.ReadThroughs[0].ProgressLogs[0].Location != "" {
		t.Fatalf("wipeText did not scrub all free text: %+v", d1Wiped)
	}

	// 8. Re-adding a soft-deleted work via AddBook clears DeletedAt, Favorite, FavoriteRank.
	_ = check(f.s.SetFavorite(uid, w1, true, 2))(t)
	wantErr(t, f.s.RemoveBook(uid, w1, false), nil)
	readded := check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.audio.ID, Status: model.StatusTBR}))(t)
	if readded.DeletedAt != 0 || readded.Favorite || readded.FavoriteRank != 0 || readded.Status != model.StatusTBR || readded.EditionID != f.audio.ID {
		t.Fatalf("readded = %+v, want live TBR without stale favorite", readded)
	}

	// 9. MergeImportedBook with ResurrectRemoved=true explicitly resurrects a soft-deleted book.
	wantErr(t, f.s.RemoveBook(uid, w1, false), nil)
	wantErr(t, f.s.MergeImportedBook(t.Context(), uid, service.ImportedBook{
		Book:             model.UserBook{WorkID: w1, Status: model.StatusFinished},
		ResurrectRemoved: true,
	}), nil)
	if d := check(f.s.GetBookDetail(uid, w1))(t); !d.HasUserBook || d.UserBook.DeletedAt != 0 || d.UserBook.FavoriteRank != 0 {
		t.Fatalf("ResurrectRemoved failed: %+v", d)
	}
}

func TestPhase2DNFKindPerReadRatingReflectionAndStatsJournal(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	wFin := f.work.ID                                                                                                 // Classified
	wSoft := f.sibling.ID                                                                                             // Classified
	wHard := check(f.st.PutWork(model.Work{Key: "hard", Title: "Hard DNF Book", Authors: []string{"A"}}))(t).ID       // Unclassified (0)
	wLegacy := check(f.st.PutWork(model.Work{Key: "legacy", Title: "Legacy DNF Book", Authors: []string{"B"}}))(t).ID // Unclassified (0)

	// 1. FinishBook: UserBook.Rating=18, ReadThrough.Rating stays 0 unless ReadRating is set.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wFin, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_, r1, err := f.s.FinishBook(uid, wFin, service.FinishBookInput{
		EndedDate:  20260110,
		Rating:     ratingPtr(18),
		Reflection: strPtr("First read reflection"),
	})
	wantErr(t, err, nil)
	if r1.Rating != 0 || r1.Reflection != "First read reflection" {
		t.Fatalf("r1 = %+v, want Rating=0 (never inherit UserBook.Rating) and reflection set", r1)
	}

	// Start re-read and finish with explicit ReadRating=20 distinct from UserBook.Rating=18.
	_ = check(f.s.StartReRead(uid, wFin, f.print.ID, 20260201))(t)
	_, r2, err := f.s.FinishBook(uid, wFin, service.FinishBookInput{
		EndedDate:  20260210,
		ReadRating: ratingPtr(20),
		Reflection: strPtr("Even better on reread"),
	})
	wantErr(t, err, nil)
	if r2.Rating != 20 || r2.Reflection != "Even better on reread" {
		t.Fatalf("r2 = %+v, want Rating=20", r2)
	}
	dFin := check(f.s.GetBookDetail(uid, wFin))(t)
	if dFin.UserBook.Rating != 18 || dFin.ReadThroughs[0].Rating != 0 || dFin.ReadThroughs[1].Rating != 20 {
		t.Fatalf("per-read ratings mutated unexpectedly: book=%d r1=%d r2=%d",
			dFin.UserBook.Rating, dFin.ReadThroughs[0].Rating, dFin.ReadThroughs[1].Rating)
	}

	// 2. MarkDNF with Soft, Hard, and legacy Unspecified.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wSoft, Status: model.StatusReading, StartedDate: 20260115}))(t)
	_, rSoft, err := f.s.MarkDNF(uid, wSoft, service.MarkDNFInput{
		EndedDate:  20260120,
		DNFKind:    model.DNFSoft,
		DNFPercent: 30,
		DNFReason:  "Wrong mood right now",
		ReadRating: ratingPtr(12),
		Reflection: strPtr("Promising opening"),
	})
	wantErr(t, err, nil)
	if rSoft.DNFKind != model.DNFSoft || rSoft.Rating != 12 || rSoft.Reflection != "Promising opening" {
		t.Fatalf("rSoft = %+v", rSoft)
	}

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wHard, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_, rHard, err := f.s.MarkDNF(uid, wHard, service.MarkDNFInput{
		EndedDate: 20260205,
		DNFKind:   model.DNFHard,
		DNFReason: "Not for me",
	})
	wantErr(t, err, nil)
	if rHard.DNFKind != model.DNFHard {
		t.Fatalf("rHard = %+v", rHard)
	}

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wLegacy, Status: model.StatusReading, StartedDate: 20260210}))(t)
	_, _, err = f.s.MarkDNF(uid, wLegacy, service.MarkDNFInput{EndedDate: 20260212})
	wantErr(t, err, nil)

	// Mark wFin as Favorite.
	_ = check(f.s.SetFavorite(uid, wFin, true, 1))(t)

	// 3. Validate UpdateReadThrough: ownership, limits, non-DNF DNFKind rejection, valid edit.
	_, err = f.s.UpdateReadThrough(f.bob.ID, wFin, r1.ID, service.ReadThroughPatch{Rating: ratingPtr(14)})
	wantErr(t, err, service.ErrNotFound)
	_, err = f.s.UpdateReadThrough(uid, wSoft, r1.ID, service.ReadThroughPatch{Rating: ratingPtr(14)})
	wantErr(t, err, service.ErrNotFound)
	_, err = f.s.UpdateReadThrough(uid, wFin, r1.ID, service.ReadThroughPatch{DNFKind: dnfKindPtr(model.DNFHard)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateReadThrough(uid, wFin, r1.ID, service.ReadThroughPatch{Reflection: strPtr(strings.Repeat("a", service.MaxReflectionBytes+1))})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateReadThrough(uid, wSoft, rSoft.ID, service.ReadThroughPatch{DNFReason: strPtr(strings.Repeat("b", service.MaxDNFReasonBytes+1))})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateReadThrough(uid, wFin, r1.ID, service.ReadThroughPatch{StartedDate: datePtr(20260120), EndedDate: datePtr(20260110)})
	wantErr(t, err, service.ErrInvalid)

	r1Updated := check(f.s.UpdateReadThrough(uid, wFin, r1.ID, service.ReadThroughPatch{
		Rating:     ratingPtr(16),
		Reflection: strPtr("Updated first read reflection"),
	}))(t)
	if r1Updated.Rating != 16 || r1Updated.Reflection != "Updated first read reflection" {
		t.Fatalf("r1Updated = %+v", r1Updated)
	}
	rSoftUpdated := check(f.s.UpdateReadThrough(uid, wSoft, rSoft.ID, service.ReadThroughPatch{
		DNFReason: strPtr("Updated reason"),
	}))(t)
	if rSoftUpdated.ID != rSoft.ID {
		t.Fatalf("rSoftUpdated = %+v", rSoftUpdated)
	}

	// Also verify UpdateBook with Status=StatusDNF + DNFKind + ReadRating + Reflection + displaced FavoriteRank.
	wUpdate := check(f.st.PutWork(model.Work{Key: "upd-dnf", Title: "UpdateBook DNF", Authors: []string{"U"}, ToneMask: model.ToneAtmospheric}))(t).ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wUpdate, Status: model.StatusReading, StartedDate: 20260201}))(t)
	bUpd := check(f.s.UpdateBook(uid, wUpdate, service.UpdateBookInput{
		Status:       statusPtr(model.StatusDNF),
		EndedDate:    datePtr(20260215),
		DNFKind:      dnfKindPtr(model.DNFSoft),
		ReadRating:   ratingPtr(10),
		Reflection:   strPtr("Paused via UpdateBook"),
		FavoriteRank: uint8Ptr(1),
	}))(t)
	if bUpd.Status != model.StatusDNF || !bUpd.Favorite || bUpd.FavoriteRank != 1 {
		t.Fatalf("bUpd = %+v", bUpd)
	}
	dUpd := check(f.s.GetBookDetail(uid, wUpdate))(t)
	dFinNow := check(f.s.GetBookDetail(uid, wFin))(t)
	if dFinNow.UserBook.FavoriteRank != 0 || dUpd.ReadThroughs[0].DNFKind != model.DNFSoft ||
		dUpd.ReadThroughs[0].Rating != 10 || dUpd.ReadThroughs[0].Reflection != "Paused via UpdateBook" {
		t.Fatalf("after UpdateBook DNF+pin: dFinNow.Rank=%d dUpd.Read=%+v", dFinNow.UserBook.FavoriteRank, dUpd.ReadThroughs[0])
	}
	// Remove wUpdate so stats assertions below stay focused on the 4 core books.
	wantErr(t, f.s.RemoveBook(uid, wUpdate, false), nil)

	// 4. StatsView & JournalView verify DNF breakdown, BooksFinished exclusion, FavoriteCount, UnclassifiedCount.
	stats := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if stats.BooksFinished != 2 || stats.DNFCount != 3 || stats.SoftDNFCount != 1 || stats.HardDNFCount != 1 ||
		stats.FavoriteCount != 1 || stats.UnclassifiedCount != 2 {
		t.Fatalf("stats = {Finished:%d DNF:%d Soft:%d Hard:%d Fav:%d Unclassified:%d}, want {2, 3, 1, 1, 1, 2}",
			stats.BooksFinished, stats.DNFCount, stats.SoftDNFCount, stats.HardDNFCount, stats.FavoriteCount, stats.UnclassifiedCount)
	}

	jIdx := check(f.s.GetJournal(uid, 0, 0))(t)
	if jIdx.FavoriteCount != 1 || jIdx.UnclassifiedCount != 2 ||
		jIdx.SoftDNFCount != 1 || jIdx.HardDNFCount != 1 ||
		len(jIdx.Years) != 1 ||
		jIdx.Years[0].BooksFinished != 2 || jIdx.Years[0].DNFCount != 3 ||
		jIdx.Years[0].SoftDNFCount != 1 || jIdx.Years[0].HardDNFCount != 1 {
		t.Fatalf("journal index = %+v", jIdx)
	}

	j2026 := check(f.s.GetJournal(uid, 2026, 0))(t)
	if j2026.BooksFinished != 2 || j2026.DNFCount != 3 || j2026.SoftDNFCount != 1 || j2026.HardDNFCount != 1 ||
		j2026.FavoriteCount != 1 || j2026.UnclassifiedCount != 2 {
		t.Fatalf("journal 2026 = %+v", j2026)
	}

	// Overriding wHard's tone updates ToneCounts without changing work-level UnclassifiedCount.
	tone := model.ToneTense
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wHard, service.PatchBookInput{ToneOverridden: boolPtr(true), ToneOverride: &tone}))(t)
	if st2 := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t); st2.UnclassifiedCount != 2 || st2.ToneCounts[3] != 2 {
		t.Fatalf("after override: UnclassifiedCount=%d ToneTense=%d, want 2/2", st2.UnclassifiedCount, st2.ToneCounts[3])
	}
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wHard, service.PatchBookInput{ClearToneOverride: boolPtr(true)}))(t)
	if st3 := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t); st3.UnclassifiedCount != 2 || st3.ToneCounts[3] != 1 {
		t.Fatalf("after ClearToneOverride: UnclassifiedCount=%d ToneTense=%d, want 2/1", st3.UnclassifiedCount, st3.ToneCounts[3])
	}
}

func TestPhase2NotesQuotesAndAnalyticsRegression(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1 := f.work.ID // MedianPages = 200

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301}))(t)

	// CRITICAL REGRESSION: page 100 -> quote on page 47 -> page 110 must yield 110 pages (NOT 163 or 210)!
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC).Unix()
	t2 := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC).Unix()
	t3 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Unix()
	tFakeYear := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC).Unix()

	_ = check(f.s.LogProgress(uid, w1, service.LogProgressInput{Unit: model.UnitPages, Value: 100, LoggedAt: t1}))(t)
	q1 := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteQuote,
		Location:    "p. 47",
		AnchorUnit:  model.UnitPages,
		AnchorValue: 47,
		Text:        "Fear is the mind-killer.",
		LoggedAt:    t2,
	}))(t)
	if q1.Kind != model.NoteQuote || q1.Location != "p. 47" || q1.AnchorValue != 47 || q1.Unit != model.UnitAnnotation {
		t.Fatalf("q1 = %+v", q1)
	}
	_ = check(f.s.LogProgress(uid, w1, service.LogProgressInput{Unit: model.UnitPages, Value: 110, LoggedAt: t3}))(t)
	// Also add an annotation dated in a different year (2024) — must NOT create a 2024 year or active day!
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:   w1,
		Kind:     model.NoteThought,
		Location: "ch. 2",
		Text:     "Foreshadowing here",
		LoggedAt: tFakeYear,
	}))(t)

	stats := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if stats.Pages != 110 {
		t.Fatalf("stats.Pages = %d, want 110 (quote on p.47 must not corrupt delta)", stats.Pages)
	}
	for _, y := range stats.AvailableYears {
		if y == 2024 {
			t.Fatalf("annotation polluted stats.AvailableYears: %v", stats.AvailableYears)
		}
	}

	j2026 := check(f.s.GetJournal(uid, 2026, 0))(t)
	if j2026.Pages != 110 {
		t.Fatalf("journal.Pages = %d, want 110", j2026.Pages)
	}
	for _, y := range j2026.AvailableYears {
		if y == 2024 {
			t.Fatalf("annotation polluted journal.AvailableYears: %v", j2026.AvailableYears)
		}
	}

	// Completion fallback regression: book with ONLY an annotation log (no progress logs) still credits completion pages!
	w2 := check(f.st.PutWork(model.Work{Key: "annot-only", Title: "Annotation Only Finish", Authors: []string{"C"}, MedianPages: 250}))(t).ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w2,
		Kind:        model.NoteQuote,
		Location:    "p. 10",
		AnchorUnit:  model.UnitPages,
		AnchorValue: 10,
		Text:        "Opening line quote",
		LoggedAt:    t2,
	}))(t)
	_, _, err := f.s.FinishBook(uid, w2, service.FinishBookInput{EndedDate: 20260302})
	wantErr(t, err, nil)

	statsAfter := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if statsAfter.Pages != 110+250 || statsAfter.BooksFinished != 1 {
		t.Fatalf("statsAfter = {Pages:%d Finished:%d}, want {360, 1}", statsAfter.Pages, statsAfter.BooksFinished)
	}
	j2026After := check(f.s.GetJournal(uid, 2026, 0))(t)
	if j2026After.Pages != 110+250 || j2026After.BooksFinished != 1 {
		t.Fatalf("j2026After = {Pages:%d Finished:%d}, want {360, 1}", j2026After.Pages, j2026After.BooksFinished)
	}

	// CRITICAL INVARIANT: AddNote on a Finished book MUST NOT mutate Status, EditionID, or auto_finished!
	d2Before := check(f.s.GetBookDetail(uid, w2))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w2,
		Kind:        model.NoteQuote,
		Location:    "p. 250",
		AnchorUnit:  model.UnitPages,
		AnchorValue: 250,
		Text:        "Final line quote",
		LoggedAt:    t3 + 60,
	}))(t)
	d2After := check(f.s.GetBookDetail(uid, w2))(t)
	if d2After.UserBook.Status != model.StatusFinished || d2After.UserBook.EditionID != d2Before.UserBook.EditionID ||
		len(d2After.ReadThroughs) != 1 || d2After.ReadThroughs[0].Outcome != model.OutcomeFinished {
		t.Fatalf("AddNote mutated book/read state: %+v", d2After.UserBook)
	}
	// Verify GetBookDetail populates NoteKind & Location and leaves EstimatedPercent/Pages == 0 for UnitAnnotation.
	d1 := check(f.s.GetBookDetail(uid, w1))(t)
	foundQuote := false
	for _, pl := range d1.ReadThroughs[0].ProgressLogs {
		if pl.ID == q1.LogID {
			foundQuote = true
			if pl.Note != "Fear is the mind-killer." || pl.NoteKind != model.NoteQuote || pl.Location != "p. 47" ||
				pl.EstimatedPercent != 0 || pl.EstimatedPages != 0 || pl.AutoFinished {
				t.Fatalf("GetBookDetail annotation progress log = %+v", pl)
			}
		}
	}
	if !foundQuote {
		t.Fatalf("quote log %d missing from GetBookDetail", q1.LogID)
	}

	// LogProgress rejects UnitAnnotation.
	_, err = f.s.LogProgress(uid, w1, service.LogProgressInput{Unit: model.UnitAnnotation, Value: 100})
	wantErr(t, err, service.ErrInvalid)

	// AddNote validation: blank text, > 4 KiB text, > 128 B location, invalid kind, percent > 100, book with no read-through, wrong owner.
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, Text: "   "})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, Text: strings.Repeat("x", service.MaxNoteTextBytes+1)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, Location: strings.Repeat("y", service.MaxNoteLocationBytes+1), Text: "ok"})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, Kind: model.NoteKind(9), Text: "ok"})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: w1, AnchorUnit: model.UnitPercent, AnchorValue: 101, Text: "ok"})
	wantErr(t, err, service.ErrInvalid)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.sibling.ID, Status: model.StatusTBR}))(t)
	_, err = f.s.AddNote(uid, service.AddNoteInput{WorkID: f.sibling.ID, Text: "no read yet"})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.AddNote(f.bob.ID, service.AddNoteInput{WorkID: w1, ReadThroughID: q1.ReadThroughID, Text: "cross tenant"})
	wantErr(t, err, service.ErrNotFound)

	// ListNotes: filter by WorkID, Kind, Query, pagination, tenant isolation.
	allNotes := check(f.s.ListNotes(uid, service.NotesFilter{}))(t)
	if allNotes.Total != 4 || len(allNotes.Notes) != 4 || allNotes.Limit != service.DefaultNotesLimit {
		t.Fatalf("allNotes = %+v, want total 4", allNotes)
	}
	quotesOnly := check(f.s.ListNotes(uid, service.NotesFilter{Kind: noteKindPtr(model.NoteQuote)}))(t)
	if quotesOnly.Total != 3 {
		t.Fatalf("quotesOnly.Total = %d, want 3", quotesOnly.Total)
	}
	byWork := check(f.s.ListNotes(uid, service.NotesFilter{WorkID: w1, Kind: noteKindPtr(model.NoteThought)}))(t)
	if byWork.Total != 1 || byWork.Notes[0].Text != "Foreshadowing here" {
		t.Fatalf("byWork thoughts = %+v", byWork)
	}
	byQuery := check(f.s.ListNotes(uid, service.NotesFilter{Query: "mind-killer p. 47"}))(t)
	if byQuery.Total != 1 || byQuery.Notes[0].LogID != q1.LogID {
		t.Fatalf("byQuery = %+v", byQuery)
	}
	paged := check(f.s.ListNotes(uid, service.NotesFilter{Limit: 2, Offset: 1}))(t)
	if paged.Total != 4 || len(paged.Notes) != 2 || paged.Limit != 2 || paged.Offset != 1 {
		t.Fatalf("paged = %+v", paged)
	}
	capped := check(f.s.ListNotes(uid, service.NotesFilter{Limit: 9999}))(t)
	if capped.Limit != service.MaxNotesLimit {
		t.Fatalf("capped.Limit = %d, want %d", capped.Limit, service.MaxNotesLimit)
	}
	bobNotes := check(f.s.ListNotes(f.bob.ID, service.NotesFilter{}))(t)
	if bobNotes.Total != 0 {
		t.Fatalf("tenant leak in ListNotes: bob saw %+v", bobNotes)
	}
}

func TestPhase2ExportsJSONAndNormalizedCSVs(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	edAbridged := check(f.st.PutEdition(model.Edition{
		WorkID:       f.work.ID,
		Title:        "Night Abridged Audio",
		Format:       model.FormatAudiobook,
		Abridged:     model.AbridgedYes,
		AudioSeconds: 1800,
	}))(t)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.work.ID, EditionID: edAbridged.ID, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.SetFavorite(uid, f.work.ID, true, 1))(t)
	_ = check(f.s.PatchRateReviewAndOverrides(uid, f.work.ID, service.PatchBookInput{Rating: ratingPtr(18)}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      f.work.ID,
		Kind:        model.NoteQuote,
		Location:    "=p. 47",
		AnchorUnit:  model.UnitPages,
		AnchorValue: 47,
		Text:        "+Fear is the mind-killer.",
		LoggedAt:    time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Unix(),
	}))(t)
	_, _, err := f.s.MarkDNF(uid, f.work.ID, service.MarkDNFInput{
		EndedDate:  20260302,
		DNFKind:    model.DNFSoft,
		DNFPercent: 40,
		DNFPages:   80,
		DNFReason:  "=Too slow",
		Reflection: strPtr("@Come back in autumn"),
	})
	wantErr(t, err, nil)

	// Second book that we soft-delete so we verify default exports exclude it.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.sibling.ID, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{WorkID: f.sibling.ID, Text: "Hidden deleted note"}))(t)
	wantErr(t, f.s.RemoveBook(uid, f.sibling.ID, false), nil)

	// 1. Default ExportJSON excludes soft-deleted book, keeps progress_logs[].note as string, emits sibling note_kind & location, and all Phase 2 fields.
	var jsonBuf bytes.Buffer
	wantErr(t, f.s.ExportJSON(uid, &jsonBuf), nil)
	var parsed struct {
		Books []struct {
			Work         model.Work     `json:"work"`
			Edition      model.Edition  `json:"edition"`
			UserBook     model.UserBook `json:"user_book"`
			ReadThroughs []struct {
				model.ReadThrough
				Edition      model.Edition                `json:"edition"`
				DNFReason    string                       `json:"dnf_reason"`
				ProgressLogs []map[string]json.RawMessage `json:"progress_logs"`
			} `json:"read_throughs"`
		} `json:"books"`
	}
	wantErr(t, json.Unmarshal(jsonBuf.Bytes(), &parsed), nil)
	if len(parsed.Books) != 1 || parsed.Books[0].Work.ID != f.work.ID {
		t.Fatalf("ExportJSON default books = %d, want 1 live book", len(parsed.Books))
	}
	bk := parsed.Books[0]
	if !bk.UserBook.Favorite || bk.UserBook.FavoriteRank != 1 || bk.Edition.Abridged != model.AbridgedYes {
		t.Fatalf("ExportJSON book fields unexpected: ub=%+v ed=%+v", bk.UserBook, bk.Edition)
	}
	rt := bk.ReadThroughs[0]
	if rt.DNFKind != model.DNFSoft || rt.Rating != 0 || rt.Reflection != "@Come back in autumn" || rt.Edition.Abridged != model.AbridgedYes {
		t.Fatalf("ExportJSON read fields unexpected: %+v", rt)
	}
	if len(rt.ProgressLogs) != 1 {
		t.Fatalf("expected 1 progress log, got %d", len(rt.ProgressLogs))
	}
	pl := rt.ProgressLogs[0]
	var noteStr string
	if err := json.Unmarshal(pl["note"], &noteStr); err != nil || noteStr != "+Fear is the mind-killer." {
		t.Fatalf("progress_logs[0].note must be a string, got %s (err=%v)", string(pl["note"]), err)
	}
	var noteKind model.NoteKind
	if err := json.Unmarshal(pl["note_kind"], &noteKind); err != nil || noteKind != model.NoteQuote {
		t.Fatalf("progress_logs[0].note_kind = %s (err=%v), want %d", string(pl["note_kind"]), err, model.NoteQuote)
	}
	var locStr string
	if err := json.Unmarshal(pl["location"], &locStr); err != nil || locStr != "=p. 47" {
		t.Fatalf("progress_logs[0].location = %s (err=%v), want =p. 47", string(pl["location"]), err)
	}

	// ExportJSONWithOptions{IncludeRemoved: true} includes both live and removed books.
	jsonBuf.Reset()
	wantErr(t, f.s.ExportJSONWithOptions(uid, &jsonBuf, service.ExportJSONOptions{IncludeRemoved: true}), nil)
	parsed.Books = nil
	wantErr(t, json.Unmarshal(jsonBuf.Bytes(), &parsed), nil)
	if len(parsed.Books) != 2 {
		t.Fatalf("ExportJSONWithOptions(IncludeRemoved=true) books = %d, want 2", len(parsed.Books))
	}

	// 2. ExportCSV excludes soft-deleted book.
	var csvBuf bytes.Buffer
	wantErr(t, f.s.ExportCSV(uid, &csvBuf), nil)
	csvRows := check(csv.NewReader(&csvBuf).ReadAll())(t)
	if len(csvRows) != 2 {
		t.Fatalf("ExportCSV rows = %d, want 2 (header + 1 live book)", len(csvRows))
	}

	// 3. ExportReadsCSV: live books only, per-read rating empty (not UserBook.Rating), formula cells escaped via safeCSVCell.
	var readsBuf bytes.Buffer
	wantErr(t, f.s.ExportReadsCSV(uid, &readsBuf), nil)
	readRows := check(csv.NewReader(&readsBuf).ReadAll())(t)
	if len(readRows) != 2 || len(readRows[0]) != 18 {
		t.Fatalf("ExportReadsCSV rows=%d cols=%d: %q", len(readRows), len(readRows[0]), readRows)
	}
	// Columns: work_id(0), title(1), authors(2), edition_id(3), isbn13(4), format(5), abridged(6),
	// read_through_id(7), outcome(8), dnf_kind(9), dnf_percent(10), dnf_pages(11), dnf_reason(12),
	// translator(13), started_date(14), ended_date(15), rating(16), reflection(17)
	row := readRows[1]
	if row[5] != "audiobook" || row[6] != "abridged" || row[8] != "dnf" || row[9] != "soft" ||
		row[10] != "40" || row[11] != "80" || row[12] != "'=Too slow" ||
		row[16] != "" || row[17] != "'@Come back in autumn" {
		t.Fatalf("ExportReadsCSV row = %q", row)
	}

	// 4. ExportNotesCSV: live books only, anchor_unit exported (NOT "annotation"), formula cells escaped via safeCSVCell.
	var notesBuf bytes.Buffer
	wantErr(t, f.s.ExportNotesCSV(uid, &notesBuf), nil)
	noteRows := check(csv.NewReader(&notesBuf).ReadAll())(t)
	if len(noteRows) != 2 || len(noteRows[0]) != 11 {
		t.Fatalf("ExportNotesCSV rows=%d cols=%d: %q", len(noteRows), len(noteRows[0]), noteRows)
	}
	// Columns: work_id(0), title(1), authors(2), read_through_id(3), log_id(4),
	// logged_at(5), anchor_unit(6), anchor_value(7), kind(8), location(9), text(10)
	if noteRows[0][6] != "anchor_unit" {
		t.Fatalf("ExportNotesCSV header col 6 = %q, want anchor_unit", noteRows[0][6])
	}
	nrow := noteRows[1]
	if nrow[6] != "pages" || nrow[7] != "47" || nrow[8] != "quote" ||
		nrow[9] != "'=p. 47" || nrow[10] != "'+Fear is the mind-killer." {
		t.Fatalf("ExportNotesCSV row = %q", nrow)
	}

	// Error and reentrant writer checks for new CSV exports.
	wantErr(t, f.s.ExportReadsCSV(0, io.Discard), service.ErrNotFound)
	wantErr(t, f.s.ExportNotesCSV(0, io.Discard), service.ErrNotFound)
	wantErr(t, f.s.ExportReadsCSV(uid, brokenWriter{}), io.ErrClosedPipe)
	wantErr(t, f.s.ExportNotesCSV(uid, brokenWriter{}), io.ErrClosedPipe)
	for _, exp := range []func(uint32, io.Writer) error{f.s.ExportReadsCSV, f.s.ExportNotesCSV} {
		var once sync.Once
		wantErr(t, exp(uid, writerFunc(func(p []byte) (int, error) {
			once.Do(func() { _ = check(f.s.SetOwnedFormats(uid, f.work.ID, model.OwnAudiobook))(t) })
			return len(p), nil
		})), nil)
	}
}

func TestPhase2AstraP1AtomicFavoriteDisplacementAndRollback(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.SetFavorite(uid, w1, true, 1))(t)

	// 1. PatchRateReviewAndOverrides: displacing w1's rank 1 + writing ReviewText must commit in ONE WAL frame.
	lsnBefore := f.st.LSN()
	_ = check(f.s.PatchRateReviewAndOverrides(uid, w2, service.PatchBookInput{
		FavoriteRank: uint8Ptr(1),
		ReviewText:   strPtr("Atomic patch review"),
	}))(t)
	if got := f.st.LSN(); got != lsnBefore+1 {
		t.Fatalf("PatchRateReviewAndOverrides LSN delta = %d, want 1 (single CommitUserBookBundle)", got-lsnBefore)
	}
	d1 := check(f.s.GetBookDetail(uid, w1))(t)
	d2 := check(f.s.GetBookDetail(uid, w2))(t)
	if d1.UserBook.FavoriteRank != 0 || d2.UserBook.FavoriteRank != 1 || d2.UserBookText.ReviewText != "Atomic patch review" {
		t.Fatalf("after atomic patch: d1.Rank=%d d2=(Rank=%d, Review=%q)", d1.UserBook.FavoriteRank, d2.UserBook.FavoriteRank, d2.UserBookText.ReviewText)
	}

	// 2. UpdateBook: displacing w2's rank 1 + ReviewText + DNF read + DNFReason + Reflection in ONE WAL frame.
	lsnBefore = f.st.LSN()
	_ = check(f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		FavoriteRank: uint8Ptr(1),
		ReviewText:   strPtr("Atomic update review"),
		Status:       statusPtr(model.StatusDNF),
		EndedDate:    datePtr(20260215),
		DNFKind:      dnfKindPtr(model.DNFSoft),
		DNFReason:    strPtr("Too dense right now"),
		Reflection:   strPtr("Will revisit next winter"),
	}))(t)
	if got := f.st.LSN(); got != lsnBefore+1 {
		t.Fatalf("UpdateBook read+text+displacement LSN delta = %d, want 1 (single CommitUserBookBundle)", got-lsnBefore)
	}
	d1 = check(f.s.GetBookDetail(uid, w1))(t)
	d2 = check(f.s.GetBookDetail(uid, w2))(t)
	if d1.UserBook.FavoriteRank != 1 || d2.UserBook.FavoriteRank != 0 ||
		d1.UserBookText.ReviewText != "Atomic update review" ||
		d1.ReadThroughs[0].DNFKind != model.DNFSoft ||
		d1.ReadThroughs[0].DNFReason != "Too dense right now" ||
		d1.ReadThroughs[0].Reflection != "Will revisit next winter" {
		t.Fatalf("after atomic UpdateBook: d1=(rank=%d rev=%q read=%+v) d2.rank=%d",
			d1.UserBook.FavoriteRank, d1.UserBookText.ReviewText, d1.ReadThroughs[0], d2.UserBook.FavoriteRank)
	}

	// 3. Atomic rollback on validation failures (service-level and store-level):
	// w1 currently holds rank 1; attempting to displace w1 with invalid inputs must leave LSN unchanged and w1 at rank 1.
	lsnBefore = f.st.LSN()
	// Invalid read dates (EndedDate < StartedDate) with rank displacement.
	_, err := f.s.UpdateBook(uid, w2, service.UpdateBookInput{
		FavoriteRank: uint8Ptr(1),
		ReviewText:   strPtr("Must not commit"),
		Status:       statusPtr(model.StatusDNF),
		EndedDate:    datePtr(20260101), // < StartedDate 20260201
		DNFKind:      dnfKindPtr(model.DNFHard),
		DNFReason:    strPtr("Must not commit"),
	})
	wantErr(t, err, service.ErrInvalid)

	// Invalid DNFReason length with rank displacement.
	_, err = f.s.UpdateBook(uid, w2, service.UpdateBookInput{
		FavoriteRank: uint8Ptr(1),
		Status:       statusPtr(model.StatusDNF),
		EndedDate:    datePtr(20260220),
		DNFReason:    strPtr(strings.Repeat("r", service.MaxDNFReasonBytes+1)),
	})
	wantErr(t, err, service.ErrInvalid)

	// Invalid rank (> MaxPinnedFavorites) with ReviewText.
	_, err = f.s.PatchRateReviewAndOverrides(uid, w2, service.PatchBookInput{
		FavoriteRank: uint8Ptr(model.MaxPinnedFavorites + 1),
		ReviewText:   strPtr("Must not commit"),
	})
	wantErr(t, err, service.ErrInvalid)

	// Store-level bundle rollback: payload exceeding ImportBatchMaxPayload (16 MiB) during PatchRateReviewAndOverrides.
	oversized := strings.Repeat("x", store.ImportBatchMaxPayload+1)
	_, err = f.s.PatchRateReviewAndOverrides(uid, w2, service.PatchBookInput{
		FavoriteRank: uint8Ptr(1),
		ReviewText:   &oversized,
	})
	if err == nil {
		t.Fatalf("expected error for oversized review payload exceeding ImportBatchMaxPayload")
	}
	if got := f.st.LSN(); got != lsnBefore {
		t.Fatalf("failed updates advanced LSN from %d to %d", lsnBefore, got)
	}
	d1After := check(f.s.GetBookDetail(uid, w1))(t)
	d2After := check(f.s.GetBookDetail(uid, w2))(t)
	if d1After.UserBook.FavoriteRank != 1 || d2After.UserBook.FavoriteRank != 0 || d2After.UserBookText.ReviewText != "Atomic patch review" {
		t.Fatalf("rollback failed: d1.Rank=%d d2=(Rank=%d, Review=%q)",
			d1After.UserBook.FavoriteRank, d2After.UserBook.FavoriteRank, d2After.UserBookText.ReviewText)
	}
}

func TestPhase2AstraP1NoteAnchorUnitRoundTripAndAnalyticsExclusion(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1 := f.work.ID // MedianPages=200, print edition has PageCount=200

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301}))(t)

	t0 := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC).Unix()
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC).Unix()
	t2 := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC).Unix()
	t3 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Unix()
	t4 := time.Date(2026, 3, 1, 13, 0, 0, 0, time.UTC).Unix()

	// Real reading progress: 100 pages.
	_ = check(f.s.LogProgress(uid, w1, service.LogProgressInput{Unit: model.UnitPages, Value: 100, LoggedAt: t0}))(t)

	// Reject UnitAnnotation paired with non-zero AnchorValue; allow UnitAnnotation with AnchorValue == 0 (unanchored).
	_, err := f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		AnchorUnit:  model.UnitAnnotation,
		AnchorValue: 25,
		Text:        "Invalid anchor unit",
	})
	wantErr(t, err, service.ErrInvalid)

	// Add 3 notes all with AnchorValue = 25 but distinct AnchorUnits: pages, percent, audio_seconds.
	nPages := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteQuote,
		Location:    "p. 25",
		AnchorUnit:  model.UnitPages,
		AnchorValue: 25,
		Text:        "Page twenty-five quote",
		LoggedAt:    t1,
	}))(t)
	nPct := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteThought,
		Location:    "25%",
		AnchorUnit:  model.UnitPercent,
		AnchorValue: 25,
		Text:        "Quarter mark thought",
		LoggedAt:    t2,
	}))(t)
	nAudio := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteQuote,
		Location:    "00:00:25",
		AnchorUnit:  model.UnitAudioSeconds,
		AnchorValue: 25,
		Text:        "Opening narration quote",
		LoggedAt:    t3,
	}))(t)
	// Also verify unanchored note passed as UnitAnnotation + 0 normalizes cleanly.
	nUnanchored := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteThought,
		AnchorUnit:  model.UnitAnnotation,
		AnchorValue: 0,
		Text:        "General unanchored thought",
		LoggedAt:    t4,
	}))(t)

	if nPages.Unit != model.UnitAnnotation || nPages.AnchorUnit != model.UnitPages || nPages.AnchorValue != 25 ||
		nPct.Unit != model.UnitAnnotation || nPct.AnchorUnit != model.UnitPercent || nPct.AnchorValue != 25 ||
		nAudio.Unit != model.UnitAnnotation || nAudio.AnchorUnit != model.UnitAudioSeconds || nAudio.AnchorValue != 25 ||
		nUnanchored.Unit != model.UnitAnnotation || nUnanchored.AnchorUnit != model.UnitPages || nUnanchored.AnchorValue != 0 {
		t.Fatalf("AddNote entries mismatch: pages=%+v pct=%+v audio=%+v unanchored=%+v", nPages, nPct, nAudio, nUnanchored)
	}

	// 1. ListNotes preserves distinct AnchorUnit for each note.
	listed := check(f.s.ListNotes(uid, service.NotesFilter{WorkID: w1}))(t)
	if listed.Total != 4 {
		t.Fatalf("ListNotes total = %d, want 4", listed.Total)
	}
	byLog := make(map[uint32]service.NoteEntry, len(listed.Notes))
	for _, n := range listed.Notes {
		byLog[n.LogID] = n
	}
	if byLog[nPages.LogID].AnchorUnit != model.UnitPages || byLog[nPages.LogID].AnchorValue != 25 ||
		byLog[nPct.LogID].AnchorUnit != model.UnitPercent || byLog[nPct.LogID].AnchorValue != 25 ||
		byLog[nAudio.LogID].AnchorUnit != model.UnitAudioSeconds || byLog[nAudio.LogID].AnchorValue != 25 {
		t.Fatalf("ListNotes lost AnchorUnit distinction: %+v", byLog)
	}

	// 2. GetBookDetail preserves AnchorUnit on ProgressResult.
	det := check(f.s.GetBookDetail(uid, w1))(t)
	detailUnits := map[uint32]model.ProgressUnit{}
	for _, pl := range det.ReadThroughs[0].ProgressLogs {
		detailUnits[pl.ID] = pl.AnchorUnit
	}
	if detailUnits[nPages.LogID] != model.UnitPages ||
		detailUnits[nPct.LogID] != model.UnitPercent ||
		detailUnits[nAudio.LogID] != model.UnitAudioSeconds {
		t.Fatalf("GetBookDetail ProgressLogs AnchorUnits = %+v", detailUnits)
	}

	// 3. ExportJSON keeps progress_logs[].note as string, emits sibling anchor_unit ONLY for UnitAnnotation logs.
	var jsonBuf bytes.Buffer
	wantErr(t, f.s.ExportJSON(uid, &jsonBuf), nil)
	var parsed struct {
		Books []struct {
			ReadThroughs []struct {
				ProgressLogs []map[string]json.RawMessage `json:"progress_logs"`
			} `json:"read_throughs"`
		} `json:"books"`
	}
	wantErr(t, json.Unmarshal(jsonBuf.Bytes(), &parsed), nil)
	logs := parsed.Books[0].ReadThroughs[0].ProgressLogs
	if len(logs) != 5 {
		t.Fatalf("ExportJSON progress_logs len = %d, want 5", len(logs))
	}
	// First log is regular progress (pages=100): must NOT emit anchor_unit.
	if _, hasAnchor := logs[0]["anchor_unit"]; hasAnchor {
		t.Fatalf("non-annotation progress log unexpectedly emitted anchor_unit: %s", string(logs[0]["anchor_unit"]))
	}
	wantJSONAnchor := []model.ProgressUnit{model.UnitPages, model.UnitPercent, model.UnitAudioSeconds, model.UnitPages}
	for i, wantAU := range wantJSONAnchor {
		pl := logs[i+1]
		var noteStr string
		if err := json.Unmarshal(pl["note"], &noteStr); err != nil || noteStr == "" {
			t.Fatalf("logs[%d].note must be non-empty string, got %s (err=%v)", i+1, string(pl["note"]), err)
		}
		rawAU, ok := pl["anchor_unit"]
		if !ok {
			t.Fatalf("logs[%d] missing anchor_unit", i+1)
		}
		var gotAU model.ProgressUnit
		if err := json.Unmarshal(rawAU, &gotAU); err != nil || gotAU != wantAU {
			t.Fatalf("logs[%d].anchor_unit = %s (err=%v), want %d", i+1, string(rawAU), err, wantAU)
		}
	}

	// 4. ExportNotesCSV exports anchor_unit ("pages", "percent", "audio_seconds", NOT "annotation") alongside anchor_value.
	var csvBuf bytes.Buffer
	wantErr(t, f.s.ExportNotesCSV(uid, &csvBuf), nil)
	rows := check(csv.NewReader(&csvBuf).ReadAll())(t)
	if len(rows) != 5 {
		t.Fatalf("ExportNotesCSV rows = %d, want 5 (header + 4 notes)", len(rows))
	}
	if rows[0][6] != "anchor_unit" || rows[0][7] != "anchor_value" {
		t.Fatalf("ExportNotesCSV headers[6:8] = %q, want [anchor_unit anchor_value]", rows[0][6:8])
	}
	wantCSV := [][2]string{
		{"pages", "25"},
		{"percent", "25"},
		{"audio_seconds", "25"},
		{"", ""},
	}
	for i, w := range wantCSV {
		if rows[i+1][6] != w[0] || rows[i+1][7] != w[1] {
			t.Fatalf("ExportNotesCSV row %d anchor = (%q, %q), want (%q, %q)", i+1, rows[i+1][6], rows[i+1][7], w[0], w[1])
		}
	}

	// 5. Analytics & Journal still skip all 3 anchor-unit annotations!
	stats := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if stats.Pages != 100 || stats.AudioMinutes != 0 {
		t.Fatalf("analytics counted annotations: Pages=%d AudioMinutes=%d, want (100, 0)", stats.Pages, stats.AudioMinutes)
	}
	jv := check(f.s.GetJournal(uid, 2026, 0))(t)
	if jv.Pages != 100 || jv.AudioMinutes != 0 {
		t.Fatalf("journal counted annotations: Pages=%d AudioMinutes=%d, want (100, 0)", jv.Pages, jv.AudioMinutes)
	}
}

func TestPhase2AstraP2RemoveBookAtomicResumableAndMultiChunkWipe(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID

	// 1. Single-batch atomic wipe: book + text + reflection + DNFReason + ProgressNote in ONE WAL frame.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.SetFavorite(uid, w1, true, 1))(t)
	_ = check(f.s.RateAndReview(uid, w1, service.RateReviewInput{
		Rating:             16,
		ReviewText:         "Public review",
		PrivateNotes:       "Very private note",
		ContentWarningNote: "CW text",
	}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID:      w1,
		Kind:        model.NoteQuote,
		Location:    "p. 10",
		AnchorUnit:  model.UnitPercent,
		AnchorValue: 15,
		Text:        "Private quote",
	}))(t)
	_, _, err := f.s.MarkDNF(uid, w1, service.MarkDNFInput{
		EndedDate:  20260305,
		DNFKind:    model.DNFSoft,
		DNFReason:  "Private DNF reason",
		Reflection: strPtr("Private reflection"),
	})
	wantErr(t, err, nil)

	lsnBefore := f.st.LSN()
	wantErr(t, f.s.RemoveBook(uid, w1, true), nil)
	if got := f.st.LSN(); got != lsnBefore+1 {
		t.Fatalf("single-batch wipe LSN delta = %d, want 1", got-lsnBefore)
	}

	// Idempotent retry on already-trashed & already-scrubbed book returns nil with 0 WAL writes.
	lsnAfterWipe := f.st.LSN()
	wantErr(t, f.s.RemoveBook(uid, w1, true), nil)
	if got := f.st.LSN(); got != lsnAfterWipe {
		t.Fatalf("idempotent retry wipe advanced LSN from %d to %d", lsnAfterWipe, got)
	}
	// wipeText=false on already-trashed book still returns ErrNotFound.
	wantErr(t, f.s.RemoveBook(uid, w1, false), service.ErrNotFound)
	// Missing work still returns ErrNotFound even with wipeText=true.
	wantErr(t, f.s.RemoveBook(uid, 999999, true), service.ErrNotFound)

	// Restore and verify all private text + AnchorUnit were scrubbed.
	wantErr(t, f.s.RestoreBook(uid, w1), nil)
	det := check(f.s.GetBookDetail(uid, w1))(t)
	if det.UserBookText.ReviewText != "" || det.UserBookText.PrivateNotes != "" || det.UserBookText.ContentWarningNote != "" ||
		det.ReadThroughs[0].Reflection != "" || det.ReadThroughs[0].DNFReason != "" ||
		det.ReadThroughs[0].ProgressLogs[0].Note != "" || det.ReadThroughs[0].ProgressLogs[0].Location != "" ||
		det.ReadThroughs[0].ProgressLogs[0].AnchorUnit != model.UnitPages {
		t.Fatalf("single-batch wipe left lingering data: %+v", det)
	}

	// 2. Resumable wipe on an already-trashed book with lingering private text/reasons/notes.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.RateAndReview(uid, w2, service.RateReviewInput{PrivateNotes: "lingering secret"}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{WorkID: w2, Kind: model.NoteQuote, AnchorUnit: model.UnitAudioSeconds, AnchorValue: 90, Text: "lingering quote"}))(t)
	_, _, err = f.s.MarkDNF(uid, w2, service.MarkDNFInput{
		EndedDate:  20260302,
		DNFKind:    model.DNFHard,
		DNFReason:  "lingering reason",
		Reflection: strPtr("lingering reflection"),
	})
	wantErr(t, err, nil)

	// First soft-delete WITHOUT wiping text (simulates trash-only or interrupted wipe).
	wantErr(t, f.s.RemoveBook(uid, w2, false), nil)
	trashBefore := check(f.s.ListRemovedBooks(uid, 10, 0))(t)
	origDeletedAt := trashBefore.Books[0].UserBook.DeletedAt

	// Now retry with wipeText=true on the already-trashed book: succeeds and scrubs all lingering text.
	wantErr(t, f.s.RemoveBook(uid, w2, true), nil)
	trashAfter := check(f.s.ListRemovedBooks(uid, 10, 0))(t)
	if trashAfter.Total != 1 || trashAfter.Books[0].UserBook.DeletedAt != origDeletedAt {
		t.Fatalf("resumable wipe mutated DeletedAt: before=%d after=%+v", origDeletedAt, trashAfter.Books)
	}
	wantErr(t, f.s.RestoreBook(uid, w2), nil)
	det2 := check(f.s.GetBookDetail(uid, w2))(t)
	if det2.UserBookText.PrivateNotes != "" || det2.ReadThroughs[0].DNFReason != "" ||
		det2.ReadThroughs[0].Reflection != "" || det2.ReadThroughs[0].ProgressLogs[0].Note != "" {
		t.Fatalf("resumable wipe left lingering data on w2: %+v", det2)
	}

	// 3. Multi-chunk wipe (> store.ImportBatchMaxOps = 256): 260 notes + text + reflection + book.
	w3 := check(f.st.PutWork(model.Work{Key: "w-many-notes", Title: "Many Notes", Authors: []string{"M"}}))(t).ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w3, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_ = check(f.s.RateAndReview(uid, w3, service.RateReviewInput{ReviewText: "Review on big book"}))(t)
	for i := range store.ImportBatchMaxOps + 4 {
		_ = check(f.s.AddNote(uid, service.AddNoteInput{
			WorkID:   w3,
			Text:     "note",
			LoggedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Unix() + int64(i),
		}))(t)
	}
	wantErr(t, f.s.RemoveBook(uid, w3, true), nil)
	wantErr(t, f.s.RestoreBook(uid, w3), nil)
	det3 := check(f.s.GetBookDetail(uid, w3))(t)
	if det3.UserBookText.ReviewText != "" {
		t.Fatalf("multi-chunk wipe did not clear ReviewText: %q", det3.UserBookText.ReviewText)
	}
	for _, pl := range det3.ReadThroughs[0].ProgressLogs {
		if pl.Note != "" {
			t.Fatalf("multi-chunk wipe left note on log %d: %q", pl.ID, pl.Note)
		}
	}
}

func TestPhase2AstraP2UpdateBookRejectsDNFKindOnNonDNF(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID

	// Active Reading book: omitting Status while passing non-unspecified DNFKind must return ErrInvalid.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_, err := f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		DNFKind: dnfKindPtr(model.DNFHard),
	})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		DNFKind: dnfKindPtr(model.DNFSoft),
	})
	wantErr(t, err, service.ErrInvalid)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.ReadThroughs[0].DNFKind != model.DNFUnspecified {
		t.Fatalf("active reading read mutated with DNFKind=%v", d.ReadThroughs[0].DNFKind)
	}

	// Paused book with active in-progress read: omitting Status while passing DNFKind must also return ErrInvalid.
	_ = check(f.s.UpdateStatus(uid, w1, model.StatusPaused, 0, 0))(t)
	_, err = f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		DNFKind: dnfKindPtr(model.DNFSoft),
	})
	wantErr(t, err, service.ErrInvalid)

	// Finished book: omitting Status while passing DNFKind must return ErrInvalid.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_, _, err = f.s.FinishBook(uid, w2, service.FinishBookInput{EndedDate: 20260305})
	wantErr(t, err, nil)
	_, err = f.s.UpdateBook(uid, w2, service.UpdateBookInput{
		DNFKind: dnfKindPtr(model.DNFHard),
	})
	wantErr(t, err, service.ErrInvalid)

	// Explicitly transitioning to StatusDNF with DNFKind succeeds.
	b := check(f.s.UpdateBook(uid, w1, service.UpdateBookInput{
		Status:    statusPtr(model.StatusDNF),
		EndedDate: datePtr(20260310),
		DNFKind:   dnfKindPtr(model.DNFHard),
	}))(t)
	if b.Status != model.StatusDNF {
		t.Fatalf("status = %v, want DNF", b.Status)
	}
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.ReadThroughs[0].DNFKind != model.DNFHard {
		t.Fatalf("DNFKind = %v, want Hard", d.ReadThroughs[0].DNFKind)
	}
}

func TestPhase2AstraP2JournalIndexAggregatesDNFKindsAcrossYears(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID
	w3 := check(f.st.PutWork(model.Work{Key: "w-dnf-2025", Title: "Past DNF", Authors: []string{"P"}}))(t).ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, Status: model.StatusReading, StartedDate: 20250101}))(t)
	_, _, err := f.s.MarkDNF(uid, w1, service.MarkDNFInput{EndedDate: 20250201, DNFKind: model.DNFSoft})
	wantErr(t, err, nil)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_, _, err = f.s.MarkDNF(uid, w2, service.MarkDNFInput{EndedDate: 20260201, DNFKind: model.DNFSoft})
	wantErr(t, err, nil)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w3, Status: model.StatusReading, StartedDate: 20260301}))(t)
	_, _, err = f.s.MarkDNF(uid, w3, service.MarkDNFInput{EndedDate: 20260315, DNFKind: model.DNFHard})
	wantErr(t, err, nil)

	idx := check(f.s.GetJournal(uid, 0, 0))(t)
	if idx.SoftDNFCount != 2 || idx.HardDNFCount != 1 {
		t.Fatalf("journal index top-level DNF counts = (soft=%d, hard=%d), want (2, 1)", idx.SoftDNFCount, idx.HardDNFCount)
	}
}

func TestPhase2AstraP2ExportReadsCSVPreservesUnresolvedEdition(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	edISBN := check(f.st.PutEdition(model.Edition{
		WorkID:   f.work.ID,
		Title:    "Hardcover Edition",
		ISBN13:   "9780123456789",
		Format:   model.FormatHardcover,
		Abridged: model.AbridgedUnabridged,
	}))(t)

	// Start and finish a read with NO edition resolved (EditionID == 0).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.work.ID, Status: model.StatusReading, StartedDate: 20250101}))(t)
	_, rNoEd, err := f.s.FinishBook(uid, f.work.ID, service.FinishBookInput{EndedDate: 20250110})
	wantErr(t, err, nil)
	if rNoEd.EditionID != 0 {
		t.Fatalf("expected unresolved read EditionID == 0, got %d", rNoEd.EditionID)
	}

	// Now assign a concrete edition to the UserBook (without touching the old historical ReadThrough).
	_ = check(f.s.ChangeEdition(uid, f.work.ID, edISBN.ID))(t)

	var readsBuf bytes.Buffer
	wantErr(t, f.s.ExportReadsCSV(uid, &readsBuf), nil)
	rows := check(csv.NewReader(&readsBuf).ReadAll())(t)
	if len(rows) != 2 {
		t.Fatalf("ExportReadsCSV rows = %d, want 2", len(rows))
	}
	// Columns: work_id(0), title(1), authors(2), edition_id(3), isbn13(4), format(5), abridged(6)
	row := rows[1]
	if row[3] != "" || row[4] != "" || row[5] != "unknown" || row[6] != "unknown" {
		t.Fatalf("ExportReadsCSV substituted book edition for unresolved read: edition_id=%q isbn13=%q format=%q abridged=%q",
			row[3], row[4], row[5], row[6])
	}
}

func TestPhase2AstraP2AddNoteSelectsMostRecentReadByDate(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1 := f.work.ID

	// 1. First persist a 2025 read (lower ID).
	ub := check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20250501}))(t)
	_, read2025, err := f.s.FinishBook(uid, w1, service.FinishBookInput{EndedDate: 20250515})
	wantErr(t, err, nil)

	// 2. Import/persist an OLDER 2022 read later (strictly higher ID!).
	read2022 := check(f.st.PutReadThrough(uid, model.ReadThrough{
		UserBookID:  ub.ID,
		UserID:      uid,
		WorkID:      w1,
		EditionID:   f.print.ID,
		Outcome:     model.OutcomeFinished,
		StartedDate: 20220101,
		EndedDate:   20220110,
	}))(t)
	if read2022.ID <= read2025.ID {
		t.Fatalf("expected older read to have higher ID: 2022=%d 2025=%d", read2022.ID, read2025.ID)
	}

	// AddNote without explicit ReadThroughID must pick read2025 (most recent EndedDate), NOT read2022 (higher ID).
	note1 := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID: w1,
		Text:   "Should attach to 2025 read",
	}))(t)
	if note1.ReadThroughID != read2025.ID {
		t.Fatalf("AddNote attached to read %d (2022=%d), want %d (2025)", note1.ReadThroughID, read2022.ID, read2025.ID)
	}

	// 3. Same EndedDate tie-breaker: later StartedDate wins even with lower ID.
	w2 := f.sibling.ID
	ub2 := check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusFinished}))(t)
	rLaterStart := check(f.st.PutReadThrough(uid, model.ReadThrough{
		UserBookID:  ub2.ID,
		UserID:      uid,
		WorkID:      w2,
		Outcome:     model.OutcomeFinished,
		StartedDate: 20260410,
		EndedDate:   20260420,
	}))(t)
	rEarlierStart := check(f.st.PutReadThrough(uid, model.ReadThrough{
		UserBookID:  ub2.ID,
		UserID:      uid,
		WorkID:      w2,
		Outcome:     model.OutcomeFinished,
		StartedDate: 20260401,
		EndedDate:   20260420,
	}))(t)
	note2 := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID: w2,
		Text:   "Should attach to later StartedDate",
	}))(t)
	if note2.ReadThroughID != rLaterStart.ID {
		t.Fatalf("AddNote tie-break attached to %d (earlier=%d), want %d (later start)",
			note2.ReadThroughID, rEarlierStart.ID, rLaterStart.ID)
	}

	// 4. Same EndedDate and StartedDate: higher ID wins deterministically.
	rSameDatesHigherID := check(f.st.PutReadThrough(uid, model.ReadThrough{
		UserBookID:  ub2.ID,
		UserID:      uid,
		WorkID:      w2,
		Outcome:     model.OutcomeFinished,
		StartedDate: 20260410,
		EndedDate:   20260420,
	}))(t)
	note3 := check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID: w2,
		Text:   "Should tie-break to higher ID",
	}))(t)
	if note3.ReadThroughID != rSameDatesHigherID.ID {
		t.Fatalf("AddNote ID tie-break attached to %d, want %d", note3.ReadThroughID, rSameDatesHigherID.ID)
	}
}
