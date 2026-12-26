package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func seedImportJob(t *testing.T, st *store.Store, userID uint32, totalRows uint32) model.ImportJob {
	t.Helper()
	return check(st.PutImportJob(userID, model.ImportJob{
		UserID:    userID,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportRunning,
		TotalRows: totalRows,
		CreatedAt: testNow.Unix(),
	}))(t)
}

func TestCommitImportedChunkSoftLimitsAndSingleton(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	t.Run("op soft target splits chunks cleanly", func(t *testing.T) {
		const count = 30
		works := make([]model.Work, count)
		for i := range count {
			works[i] = check(f.st.PutWork(model.Work{
				Key:     fmt.Sprintf("chunk-op-%d", i),
				Title:   fmt.Sprintf("Chunk Book %d", i),
				Authors: []string{"Author"},
			}))(t)
		}
		job := seedImportJob(t, f.st, uid, count)
		items := make([]service.ImportedRowCommit, count)
		for i, w := range works {
			// Each item produces 3 ops: 1 Book + 1 ReadThrough + 1 ImportRow.
			// 21 items = 63 ops <= 64; 22nd item = 66 ops > 64 -> split at 21.
			items[i] = service.ImportedRowCommit{
				Row: model.ImportRow{
					JobID:          job.ID,
					RowIndex:       uint32(i + 1),
					Status:         model.ImportRowMatched,
					ResolvedWorkID: w.ID,
				},
				HasMerge: true,
				Merge: service.ImportedBook{
					Book:  model.UserBook{WorkID: w.ID, Status: model.StatusFinished, Rating: 16},
					Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250101}},
				},
			}
		}

		lsn0 := f.st.LSN()
		syncs0 := f.st.Stats().WALSyncsTotal
		n1, err := f.s.CommitImportedChunk(ctx, uid, items)
		wantErr(t, err, nil)
		if n1 != 21 {
			t.Fatalf("chunk 1 committed = %d, want 21 (63 ops <= 64)", n1)
		}
		if f.st.LSN() != lsn0+1 {
			t.Fatalf("chunk 1 LSN delta = %d, want 1", f.st.LSN()-lsn0)
		}
		if f.st.Stats().WALSyncsTotal != syncs0+1 {
			t.Fatalf("chunk 1 WALSyncsTotal delta = %d, want 1", f.st.Stats().WALSyncsTotal-syncs0)
		}

		n2, err := f.s.CommitImportedChunk(ctx, uid, items[n1:])
		wantErr(t, err, nil)
		if n2 != count-n1 {
			t.Fatalf("chunk 2 committed = %d, want %d", n2, count-n1)
		}
		if f.st.LSN() != lsn0+2 {
			t.Fatalf("total LSN delta = %d, want 2", f.st.LSN()-lsn0)
		}
	})

	t.Run("byte soft target splits chunks cleanly", func(t *testing.T) {
		const count = 4
		works := make([]model.Work, count)
		for i := range count {
			works[i] = check(f.st.PutWork(model.Work{
				Key:     fmt.Sprintf("chunk-bytes-%d", i),
				Title:   fmt.Sprintf("Long Review Book %d", i),
				Authors: []string{"Author"},
			}))(t)
		}
		job := seedImportJob(t, f.st, uid, count)
		bigReview := strings.Repeat("r", 100<<10) // 100 KiB per item -> 2 fit in 256 KiB, 3rd exceeds
		items := make([]service.ImportedRowCommit, count)
		for i, w := range works {
			items[i] = service.ImportedRowCommit{
				Row: model.ImportRow{
					JobID:          job.ID,
					RowIndex:       uint32(i + 1),
					Status:         model.ImportRowMatched,
					ResolvedWorkID: w.ID,
				},
				HasMerge: true,
				Merge: service.ImportedBook{
					Book: model.UserBook{WorkID: w.ID, Status: model.StatusFinished},
					Text: model.UserBookText{ReviewText: bigReview},
				},
			}
		}

		n1, err := f.s.CommitImportedChunk(ctx, uid, items)
		wantErr(t, err, nil)
		if n1 != 2 {
			t.Fatalf("byte-capped chunk 1 committed = %d, want 2", n1)
		}
		n2, err := f.s.CommitImportedChunk(ctx, uid, items[n1:])
		wantErr(t, err, nil)
		if n2 != 2 {
			t.Fatalf("byte-capped chunk 2 committed = %d, want 2", n2)
		}
	})

	t.Run("oversized singleton (100 finishes + 64 shelves = 167 ops) commits atomically", func(t *testing.T) {
		// Use bob so all 64 shelf slots are free.
		bobID := f.bob.ID
		wBig := check(f.st.PutWork(model.Work{Key: "singleton-big", Title: "Epic", Authors: []string{"Author"}}))(t)
		wNext := check(f.st.PutWork(model.Work{Key: "singleton-next", Title: "Next", Authors: []string{"Author"}}))(t)
		job := seedImportJob(t, f.st, bobID, 2)

		allShelves := make([]string, 64)
		for i := range 64 {
			allShelves[i] = fmt.Sprintf("shelf-%02d", i)
		}
		items := []service.ImportedRowCommit{
			{
				Row: model.ImportRow{
					JobID:          job.ID,
					RowIndex:       1,
					Status:         model.ImportRowMatched,
					ResolvedWorkID: wBig.ID,
				},
				HasMerge: true,
				Merge: service.ImportedBook{
					Book:            model.UserBook{WorkID: wBig.ID, Status: model.StatusFinished},
					Text:            model.UserBookText{ReviewText: "Read 100 times"},
					Shelves:         allShelves,
					UndatedFinishes: 100, // 64 shelves + 1 book + 1 text + 100 reads + 1 row = 167 ops!
				},
			},
			{
				Row: model.ImportRow{
					JobID:          job.ID,
					RowIndex:       2,
					Status:         model.ImportRowMatched,
					ResolvedWorkID: wNext.ID,
				},
				HasMerge: true,
				Merge: service.ImportedBook{
					Book: model.UserBook{WorkID: wNext.ID, Status: model.StatusTBR},
				},
			},
		}

		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, bobID, items)
		wantErr(t, err, nil)
		if n != 1 {
			t.Fatalf("oversized singleton committed = %d, want 1", n)
		}
		if f.st.LSN() != lsn0+1 {
			t.Fatalf("oversized singleton LSN delta = %d, want 1", f.st.LSN()-lsn0)
		}
		detail := check(f.s.GetBookDetail(bobID, wBig.ID))(t)
		if len(detail.ReadThroughs) != 100 || len(detail.Shelves) != 64 || detail.UserBookText.ReviewText != "Read 100 times" {
			t.Fatalf("singleton detail = reads:%d shelves:%d review:%q",
				len(detail.ReadThroughs), len(detail.Shelves), detail.UserBookText.ReviewText)
		}
		// Second item wasn't committed yet.
		nextDetail := check(f.s.GetBookDetail(bobID, wNext.ID))(t)
		if nextDetail.HasUserBook {
			t.Fatalf("item 1 should not have been committed with oversized singleton")
		}
	})

	t.Run("singleton exceeding hard payload limit fails cleanly with row index and zero mutation", func(t *testing.T) {
		wHuge := check(f.st.PutWork(model.Work{Key: "too-huge", Title: "Huge", Authors: []string{"Author"}}))(t)
		job := seedImportJob(t, f.st, uid, 1)
		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       42,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: wHuge.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: wHuge.ID, Status: model.StatusFinished},
				Text: model.UserBookText{ReviewText: strings.Repeat("x", int(store.ImportBatchMaxPayload)+1)},
			},
		}})
		if n != 0 {
			t.Fatalf("committed = %d, want 0", n)
		}
		if !errors.Is(err, service.ErrInvalid) || !strings.Contains(err.Error(), "42") {
			t.Fatalf("expected ErrInvalid mentioning row 42, got %v", err)
		}
		if f.st.LSN() != lsn0 {
			t.Fatalf("hard-limit failure mutated store: LSN %d -> %d", lsn0, f.st.LSN())
		}
	})
}

func TestCommitImportedChunkDuplicateWorkAndUnmatchedCoexist(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	wDup := check(f.st.PutWork(model.Work{Key: "dup-work", Title: "Duplicate Work", Authors: []string{"Author"}}))(t)
	job := seedImportJob(t, f.st, uid, 4)

	items := []service.ImportedRowCommit{
		{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       1,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: wDup.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:  model.UserBook{WorkID: wDup.ID, Status: model.StatusFinished, Rating: 8, AddedAt: 1700000000},
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240510}},
			},
		},
		{
			Row: model.ImportRow{
				JobID:    job.ID,
				RowIndex: 2,
				Status:   model.ImportRowUnmatched,
				RawTitle: "Missing 1",
			},
		},
		{
			Row: model.ImportRow{
				JobID:    job.ID,
				RowIndex: 3,
				Status:   model.ImportRowAmbiguous,
				RawTitle: "Ambiguous 2",
			},
		},
		{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       4,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: wDup.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:  model.UserBook{WorkID: wDup.ID, Status: model.StatusTBR, Rating: 20, AddedAt: 1600000000},
				Text:  model.UserBookText{ReviewText: "Second row review"},
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, StartedDate: 20240501, EndedDate: 20240510}},
			},
		},
	}

	// First call must include row 1 + both WorkID==0 rows (2 & 3) and stop right before duplicate wDup at row 4.
	n1, err := f.s.CommitImportedChunk(ctx, uid, items)
	wantErr(t, err, nil)
	if n1 != 3 {
		t.Fatalf("chunk 1 committed = %d, want 3 (row 1 + 2 non-merge rows before duplicate WorkID)", n1)
	}

	// Second call replans row 4 against fresh committed state from row 1.
	n2, err := f.s.CommitImportedChunk(ctx, uid, items[n1:])
	wantErr(t, err, nil)
	if n2 != 1 {
		t.Fatalf("chunk 2 committed = %d, want 1", n2)
	}

	detail := check(f.s.GetBookDetail(uid, wDup.ID))(t)
	if detail.UserBook.Rating != 8 || detail.UserBook.Status != model.StatusFinished || detail.UserBook.AddedAt != 1600000000 {
		t.Fatalf("duplicate work merge book = %+v", detail.UserBook)
	}
	if detail.UserBookText.ReviewText != "Second row review" {
		t.Fatalf("duplicate work merge text = %+v", detail.UserBookText)
	}
	if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].StartedDate != 20240501 || detail.ReadThroughs[0].EndedDate != 20240510 {
		t.Fatalf("duplicate work merge did not enrich read in place: %+v", detail.ReadThroughs)
	}
}

func TestCommitImportedChunkShelfDedupRollbackAnd64Cap(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	// Seed an existing shelf at slot 0.
	_ = check(f.s.CreateShelf(uid, "Favorites"))(t)

	// Dedup normalized shelf names across rows and within each row.
	w1 := check(f.st.PutWork(model.Work{Key: "sh-1", Title: "Book 1", Authors: []string{"A"}}))(t)
	w2 := check(f.st.PutWork(model.Work{Key: "sh-2", Title: "Book 2", Authors: []string{"A"}}))(t)
	job := seedImportJob(t, f.st, uid, 2)

	n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{
		{
			Row:      model.ImportRow{JobID: job.ID, RowIndex: 1, Status: model.ImportRowMatched, ResolvedWorkID: w1.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:    model.UserBook{WorkID: w1.ID, Status: model.StatusTBR},
				Shelves: []string{"  favorites  ", "  Sci   Fi ", "SCI FI"},
			},
		},
		{
			Row:      model.ImportRow{JobID: job.ID, RowIndex: 2, Status: model.ImportRowMatched, ResolvedWorkID: w2.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:    model.UserBook{WorkID: w2.ID, Status: model.StatusTBR},
				Shelves: []string{"sci fi", "Classics"},
			},
		},
	})
	wantErr(t, err, nil)
	if n != 2 {
		t.Fatalf("committed = %d, want 2", n)
	}
	shelves := check(f.s.ListShelves(uid))(t)
	if len(shelves) != 3 {
		t.Fatalf("shelves = %+v, want 3 (Favorites, Sci Fi, Classics)", shelves)
	}

	// Rejected-candidate shelf rollback: fill chunk to 62 ops, then add a candidate with
	// a new shelf + 3 ops (pushing total to 66 > 64) and verify no phantom shelf is persisted!
	var rollbackItems []service.ImportedRowCommit
	job2 := seedImportJob(t, f.st, uid, 65)
	for i := range 62 {
		rollbackItems = append(rollbackItems, service.ImportedRowCommit{
			Row: model.ImportRow{JobID: job2.ID, RowIndex: uint32(i + 1), Status: model.ImportRowUnmatched, RawTitle: "U"},
		})
	}
	wRej := check(f.st.PutWork(model.Work{Key: "sh-rej", Title: "Rejected Candidate", Authors: []string{"A"}}))(t)
	rollbackItems = append(rollbackItems, service.ImportedRowCommit{
		Row:      model.ImportRow{JobID: job2.ID, RowIndex: 63, Status: model.ImportRowMatched, ResolvedWorkID: wRej.ID},
		HasMerge: true,
		Merge: service.ImportedBook{
			Book:    model.UserBook{WorkID: wRej.ID, Status: model.StatusFinished},
			Reads:   []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250101}},
			Shelves: []string{"Phantom Shelf"},
		},
	})
	// 62 unmatched (62 ops) + candidate (1 shelf + 1 book + 1 read + 1 row = 4 ops) = 66 > 64!
	n1, err := f.s.CommitImportedChunk(ctx, uid, rollbackItems)
	wantErr(t, err, nil)
	if n1 != 62 {
		t.Fatalf("rollback test chunk 1 = %d, want 62", n1)
	}
	for _, sh := range check(f.s.ListShelves(uid))(t) {
		if strings.EqualFold(sh.Name, "Phantom Shelf") {
			t.Fatalf("rejected candidate leaked phantom shelf %+v into committed prefix", sh)
		}
	}
	// Committing the rejected candidate on the next call creates the shelf cleanly.
	n2, err := f.s.CommitImportedChunk(ctx, uid, rollbackItems[n1:])
	wantErr(t, err, nil)
	if n2 != 1 {
		t.Fatalf("rollback test chunk 2 = %d, want 1", n2)
	}
	foundPhantom := false
	for _, sh := range check(f.s.ListShelves(uid))(t) {
		if sh.Name == "Phantom Shelf" {
			foundPhantom = true
		}
	}
	if !foundPhantom {
		t.Fatal("expected Phantom Shelf to be created when candidate actually commits")
	}

	// 64-slot full behavior: fill bob's shelves to 63, then request 3 new shelves across a chunk.
	bobID := f.bob.ID
	for i := range 63 {
		_ = check(f.s.CreateShelf(bobID, fmt.Sprintf("pre-%02d", i)))(t)
	}
	wCap1 := check(f.st.PutWork(model.Work{Key: "cap-1", Title: "Cap 1", Authors: []string{"A"}}))(t)
	wCap2 := check(f.st.PutWork(model.Work{Key: "cap-2", Title: "Cap 2", Authors: []string{"A"}}))(t)
	jobBob := seedImportJob(t, f.st, bobID, 2)
	nBob, err := f.s.CommitImportedChunk(ctx, bobID, []service.ImportedRowCommit{
		{
			Row:      model.ImportRow{JobID: jobBob.ID, RowIndex: 1, Status: model.ImportRowMatched, ResolvedWorkID: wCap1.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:    model.UserBook{WorkID: wCap1.ID, Status: model.StatusTBR},
				Shelves: []string{"slot-63", "overflow-a"},
			},
		},
		{
			Row:      model.ImportRow{JobID: jobBob.ID, RowIndex: 2, Status: model.ImportRowMatched, ResolvedWorkID: wCap2.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:    model.UserBook{WorkID: wCap2.ID, Status: model.StatusTBR},
				Shelves: []string{"slot-63", "overflow-b"},
			},
		},
	})
	wantErr(t, err, nil)
	if nBob != 2 {
		t.Fatalf("bob 64-cap committed = %d, want 2", nBob)
	}
	bobShelves := check(f.s.ListShelves(bobID))(t)
	if len(bobShelves) != 64 {
		t.Fatalf("bob shelves count = %d, want 64", len(bobShelves))
	}
	dCap1 := check(f.s.GetBookDetail(bobID, wCap1.ID))(t)
	dCap2 := check(f.s.GetBookDetail(bobID, wCap2.ID))(t)
	if dCap1.UserBook.Shelves&(uint64(1)<<63) == 0 || dCap2.UserBook.Shelves&(uint64(1)<<63) == 0 {
		t.Fatalf("expected both books to receive slot 63: %x / %x", dCap1.UserBook.Shelves, dCap2.UserBook.Shelves)
	}
}

func TestCommitImportedChunkMixedNewAndExistingTextOnlyH2(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	wNewA := check(f.st.PutWork(model.Work{Key: "h2-new-a", Title: "New A", Authors: []string{"A"}}))(t)
	wExistB := check(f.st.PutWork(model.Work{Key: "h2-exist-b", Title: "Existing B", Authors: []string{"A"}}))(t)
	wNewC := check(f.st.PutWork(model.Work{Key: "h2-new-c", Title: "New C", Authors: []string{"A"}}))(t)

	// Pre-seed existing book B with status Finished, rating 16, addedAt 1700000000, NO text yet.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wExistB.ID, Status: model.StatusFinished, Rating: 16, AddedAt: 1700000000},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240110}},
	}), nil)

	job := seedImportJob(t, f.st, uid, 3)
	lsn0 := f.st.LSN()
	// Row 1: brand-new book A (Book.ID == 0)
	// Row 2: existing book B with identical Book fields (so Book == nil in batch!) + new review text + 2nd read
	// Row 3: brand-new book C (Book.ID == 0)
	n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{
		{
			Row:      model.ImportRow{JobID: job.ID, RowIndex: 1, Status: model.ImportRowMatched, ResolvedWorkID: wNewA.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:  model.UserBook{WorkID: wNewA.ID, Status: model.StatusFinished},
				Text:  model.UserBookText{ReviewText: "Review A"},
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240201}},
			},
		},
		{
			Row:      model.ImportRow{JobID: job.ID, RowIndex: 2, Status: model.ImportRowMatched, ResolvedWorkID: wExistB.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:  model.UserBook{WorkID: wExistB.ID, Status: model.StatusFinished, Rating: 16, AddedAt: 1700000000},
				Text:  model.UserBookText{ReviewText: "Review B (Book == nil)"},
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250301}},
			},
		},
		{
			Row:      model.ImportRow{JobID: job.ID, RowIndex: 3, Status: model.ImportRowMatched, ResolvedWorkID: wNewC.ID},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:  model.UserBook{WorkID: wNewC.ID, Status: model.StatusFinished},
				Text:  model.UserBookText{ReviewText: "Review C"},
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240401}},
			},
		},
	})
	wantErr(t, err, nil)
	if n != 3 || f.st.LSN() != lsn0+1 {
		t.Fatalf("committed=%d LSN delta=%d, want 3 and 1", n, f.st.LSN()-lsn0)
	}

	dA := check(f.s.GetBookDetail(uid, wNewA.ID))(t)
	dB := check(f.s.GetBookDetail(uid, wExistB.ID))(t)
	dC := check(f.s.GetBookDetail(uid, wNewC.ID))(t)
	if dA.UserBookText.ReviewText != "Review A" || len(dA.ReadThroughs) != 1 || dA.ReadThroughs[0].EndedDate != 20240201 {
		t.Fatalf("Book A corrupted: text=%+v reads=%+v", dA.UserBookText, dA.ReadThroughs)
	}
	if dB.UserBookText.ReviewText != "Review B (Book == nil)" || len(dB.ReadThroughs) != 2 {
		t.Fatalf("Book B corrupted: text=%+v reads=%+v", dB.UserBookText, dB.ReadThroughs)
	}
	if dC.UserBookText.ReviewText != "Review C" || len(dC.ReadThroughs) != 1 || dC.ReadThroughs[0].EndedDate != 20240401 {
		t.Fatalf("Book C corrupted: text=%+v reads=%+v", dC.UserBookText, dC.ReadThroughs)
	}
	wantErr(t, f.st.VerifyInvariants(), nil)
}

func TestMergeImportedBookNoOpAndCanceledChunk(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	// Initial merge creates book + text + read in 1 atomic WAL frame.
	in := service.ImportedBook{
		Book:  model.UserBook{WorkID: f.work.ID, EditionID: f.print.ID, Status: model.StatusFinished, Rating: 16, AddedAt: 1700000000},
		Text:  model.UserBookText{ReviewText: "Solid"},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250101}},
	}
	lsn0 := f.st.LSN()
	wantErr(t, f.s.MergeImportedBook(ctx, uid, in), nil)
	if f.st.LSN() != lsn0+1 {
		t.Fatalf("single MergeImportedBook LSN delta = %d, want 1", f.st.LSN()-lsn0)
	}

	// Replaying the exact same import is a complete no-op -> zero WAL writes!
	lsn1 := f.st.LSN()
	syncs1 := f.st.Stats().WALSyncsTotal
	wantErr(t, f.s.MergeImportedBook(ctx, uid, in), nil)
	if f.st.LSN() != lsn1 || f.st.Stats().WALSyncsTotal != syncs1 {
		t.Fatalf("no-op MergeImportedBook wrote to WAL: LSN %d->%d syncs %d->%d",
			lsn1, f.st.LSN(), syncs1, f.st.Stats().WALSyncsTotal)
	}

	// Canceled context before dispatch returns committed == 0 with zero WAL mutation.
	job := seedImportJob(t, f.st, uid, 1)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	lsn2 := f.st.LSN()
	n, err := f.s.CommitImportedChunk(canceledCtx, uid, []service.ImportedRowCommit{{
		Row: model.ImportRow{JobID: job.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Canceled"},
	}})
	if n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled CommitImportedChunk = (%d, %v), want (0, context.Canceled)", n, err)
	}
	if f.st.LSN() != lsn2 {
		t.Fatalf("canceled CommitImportedChunk mutated store: LSN %d -> %d", lsn2, f.st.LSN())
	}
}

func TestCommitImportedChunkValidationAndShelfWhitespace(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	w1 := check(f.st.PutWork(model.Work{Key: "m1-w1", Title: "Work 1", Authors: []string{"A"}}))(t)
	w2 := check(f.st.PutWork(model.Work{Key: "m1-w2", Title: "Work 2", Authors: []string{"A"}}))(t)
	ed1 := check(f.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Ed 1", Format: model.FormatPaperback}))(t)
	ed2 := check(f.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Ed 2", Format: model.FormatHardcover}))(t)
	job := seedImportJob(t, f.st, uid, 10)

	t.Run("mismatched ResolvedWorkID vs Merge.Book.WorkID rejected with zero mutation", func(t *testing.T) {
		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       1,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: w1.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: w2.ID, Status: model.StatusTBR},
			},
		}})
		if n != 0 || !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("got (%d, %v), want (0, ErrInvalid)", n, err)
		}
		if f.st.LSN() != lsn0 {
			t.Fatalf("mutated store on mismatch: LSN %d -> %d", lsn0, f.st.LSN())
		}
	})

	t.Run("zero Merge.Book.WorkID rejected with ErrInvalid", func(t *testing.T) {
		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       2,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: w1.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: 0, Status: model.StatusTBR},
			},
		}})
		if n != 0 || !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("got (%d, %v), want (0, ErrInvalid)", n, err)
		}
		if f.st.LSN() != lsn0 {
			t.Fatalf("mutated store on zero WorkID: LSN %d -> %d", lsn0, f.st.LSN())
		}
	})

	t.Run("mismatched ResolvedEditionID vs Merge.Book.EditionID rejected", func(t *testing.T) {
		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:             job.ID,
				RowIndex:          3,
				Status:            model.ImportRowMatched,
				ResolvedWorkID:    w1.ID,
				ResolvedEditionID: ed1.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: w1.ID, EditionID: ed2.ID, Status: model.StatusTBR},
			},
		}})
		if n != 0 || !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("got (%d, %v), want (0, ErrInvalid)", n, err)
		}
		if f.st.LSN() != lsn0 {
			t.Fatalf("mutated store on edition mismatch: LSN %d -> %d", lsn0, f.st.LSN())
		}
	})

	t.Run("contradictory child ReadThrough UserBookID and WorkID rejected", func(t *testing.T) {
		lsn0 := f.st.LSN()
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       4,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: w1.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: w1.ID, Status: model.StatusFinished},
				Reads: []model.ReadThrough{{
					UserBookID: 999,
					Outcome:    model.OutcomeFinished,
					EndedDate:  20250101,
				}},
			},
		}})
		if n != 0 || !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("bad UserBookID got (%d, %v), want (0, ErrInvalid)", n, err)
		}
		n, err = f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          job.ID,
				RowIndex:       5,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: w1.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: w1.ID, Status: model.StatusFinished},
				Reads: []model.ReadThrough{{
					WorkID:    w2.ID,
					Outcome:   model.OutcomeFinished,
					EndedDate: 20250101,
				}},
			},
		}})
		if n != 0 || !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("bad WorkID got (%d, %v), want (0, ErrInvalid)", n, err)
		}
		if f.st.LSN() != lsn0 {
			t.Fatalf("mutated store on contradictory read IDs: LSN %d -> %d", lsn0, f.st.LSN())
		}
	})

	t.Run("near-16-MiB singleton commits when actual encoded size fits", func(t *testing.T) {
		wNear := check(f.st.PutWork(model.Work{Key: "near-16m", Title: "Near 16M", Authors: []string{"A"}}))(t)
		review := strings.Repeat("a", int(store.ImportBatchMaxPayload)-200)
		row := model.ImportRow{
			JobID:          job.ID,
			RowIndex:       6,
			Status:         model.ImportRowMatched,
			ResolvedWorkID: wNear.ID,
		}
		est := store.EstimateImportBatchWALBytes(store.ImportBatchCommit{
			Books: []store.ImportBookCommit{{
				Book: &model.UserBook{WorkID: wNear.ID, Status: model.StatusFinished},
				Text: &model.UserBookText{ReviewText: review},
			}},
			Rows: []model.ImportRow{row},
		})
		if est <= store.ImportBatchMaxPayload {
			t.Fatalf("test setup expected conservative estimate > %d, got %d", store.ImportBatchMaxPayload, est)
		}
		n, err := f.s.CommitImportedChunk(ctx, uid, []service.ImportedRowCommit{{
			Row:      row,
			HasMerge: true,
			Merge: service.ImportedBook{
				Book: model.UserBook{WorkID: wNear.ID, Status: model.StatusFinished},
				Text: model.UserBookText{ReviewText: review},
			},
		}})
		wantErr(t, err, nil)
		if n != 1 {
			t.Fatalf("near-16-MiB singleton committed = %d, want 1", n)
		}
	})

	t.Run("existing shelf with extra internal whitespace matches normalized incoming name", func(t *testing.T) {
		bobID := f.bob.ID
		wantErr(t, f.st.PutUserShelf(bobID, model.UserShelf{Slot: 0, Name: "Sci   Fi"}), nil)
		wShelf := check(f.st.PutWork(model.Work{Key: "l2-shelf", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
		bobJob := seedImportJob(t, f.st, bobID, 1)
		n, err := f.s.CommitImportedChunk(ctx, bobID, []service.ImportedRowCommit{{
			Row: model.ImportRow{
				JobID:          bobJob.ID,
				RowIndex:       1,
				Status:         model.ImportRowMatched,
				ResolvedWorkID: wShelf.ID,
			},
			HasMerge: true,
			Merge: service.ImportedBook{
				Book:    model.UserBook{WorkID: wShelf.ID, Status: model.StatusTBR},
				Shelves: []string{"Sci Fi"},
			},
		}})
		wantErr(t, err, nil)
		if n != 1 {
			t.Fatalf("committed = %d, want 1", n)
		}
		shelves := check(f.s.ListShelves(bobID))(t)
		if len(shelves) != 1 || shelves[0].Slot != 0 {
			t.Fatalf("shelves = %+v, want single existing shelf at slot 0", shelves)
		}
		detail := check(f.s.GetBookDetail(bobID, wShelf.ID))(t)
		if detail.UserBook.Shelves&(uint64(1)<<0) == 0 {
			t.Fatalf("book shelves mask = %x, want bit 0 set", detail.UserBook.Shelves)
		}
	})
}
