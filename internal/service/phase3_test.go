package service_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func ownedPtr(v model.OwnedFormats) *model.OwnedFormats { return &v }

func TestPhase3BulkEditAllNineActionsAndAtomicLSN(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	w1, w2 := f.work.ID, f.sibling.ID
	w3 := check(f.st.PutWork(model.Work{
		Key: "bulk-w3", Title: "Third Book", Authors: []string{"Author Three"},
	}))(t).ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1, EditionID: f.print.ID, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w3, Status: model.StatusTBR}))(t)

	sh0 := check(f.s.CreateShelf(uid, "Favorites Queue"))(t)
	sh1 := check(f.s.CreateShelf(uid, "Summer"))(t)
	ids := []uint32{w1, w2, w3}

	// Input validation errors (zero mutations).
	lsn0 := f.st.LSN()
	invalidInputs := []service.BulkEditInput{
		{WorkIDs: nil, Action: service.BulkActionRemoveBook},
		{WorkIDs: ids, Action: service.BulkEditAction("bogus")},
		{WorkIDs: ids, Action: service.BulkActionSetStatus},
		{WorkIDs: ids, Action: service.BulkActionSetStatus, Status: statusPtr(model.Status(99))},
		{WorkIDs: ids, Action: service.BulkActionSetStatus, Status: statusPtr(model.StatusFinished), DNFKind: model.DNFSoft},
		{WorkIDs: ids, Action: service.BulkActionSetStatus, Status: statusPtr(model.StatusDNF), DNFKind: model.DNFKind(99)},
		{WorkIDs: ids, Action: service.BulkActionAddShelf, ShelfSlot: -1},
		{WorkIDs: ids, Action: service.BulkActionAddShelf, ShelfSlot: 64},
		{WorkIDs: ids, Action: service.BulkActionAddShelf, ShelfSlot: 9}, // nonexistent shelf slot
		{WorkIDs: ids, Action: service.BulkActionRemoveShelf, ShelfSlot: -1},
		{WorkIDs: ids, Action: service.BulkActionRemoveShelf, ShelfSlot: 64},
		{WorkIDs: ids, Action: service.BulkActionSetFavorite},
		{WorkIDs: ids, Action: service.BulkActionAddOwnedFormat},
		{WorkIDs: ids, Action: service.BulkActionAddOwnedFormat, OwnedFormats: ownedPtr(0)},
		{WorkIDs: ids, Action: service.BulkActionAddOwnedFormat, OwnedFormats: ownedPtr(model.OwnedFormats(0x80))},
		{WorkIDs: ids, Action: service.BulkActionRemoveOwnedFormat},
		{WorkIDs: ids, Action: service.BulkActionRemoveOwnedFormat, OwnedFormats: ownedPtr(0)},
		{WorkIDs: ids, Action: service.BulkActionSetOwnedFormats},
		{WorkIDs: ids, Action: service.BulkActionSetOwnedFormats, OwnedFormats: ownedPtr(model.OwnedFormats(0x80))},
	}
	for i, in := range invalidInputs {
		_, err := f.s.BulkEditBooks(uid, in)
		if !errors.Is(err, service.ErrInvalid) {
			t.Fatalf("invalid case %d (%+v): err = %v, want ErrInvalid", i, in, err)
		}
	}
	if _, err := f.s.BulkEditBooks(99999, service.BulkEditInput{WorkIDs: ids, Action: service.BulkActionRemoveBook}); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("unknown user err = %v, want ErrNotFound", err)
	}
	if f.st.LSN() != lsn0 {
		t.Fatalf("invalid inputs mutated store: LSN %d != %d", f.st.LSN(), lsn0)
	}

	// 1. set_status: TBR -> Reading (atomic single batch, LSN delta == 1).
	lsn := f.st.LSN()
	res := check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: ids,
		Action:  service.BulkActionSetStatus,
		Status:  statusPtr(model.StatusReading),
	}))(t)
	if res.Batches != 1 || !slices.Equal(res.CommittedIDs, ids) || len(res.Rejected) != 0 {
		t.Fatalf("set_status Reading = %+v", res)
	}
	if got := f.st.LSN() - lsn; got != 1 {
		t.Fatalf("set_status Reading LSN delta = %d, want 1", got)
	}
	for _, wid := range ids {
		d := check(f.s.GetBookDetail(uid, wid))(t)
		if d.UserBook.Status != model.StatusReading || len(d.ReadThroughs) != 1 || d.ReadThroughs[0].Outcome != model.OutcomeInProgress {
			t.Fatalf("work %d after Reading = status %v reads %+v", wid, d.UserBook.Status, d.ReadThroughs)
		}
	}

	// set_status: Reading -> Paused -> Reading reuses active ReadThrough without duplicates.
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1}, Action: service.BulkActionSetStatus, Status: statusPtr(model.StatusPaused),
	}))(t)
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1}, Action: service.BulkActionSetStatus, Status: statusPtr(model.StatusReading),
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.Status != model.StatusReading || len(d.ReadThroughs) != 1 {
		t.Fatalf("w1 after Paused->Reading = status %v reads=%d, want 1 read", d.UserBook.Status, len(d.ReadThroughs))
	}

	// set_status: Reading -> DNF with DNFKind=DNFSoft.
	lsn = f.st.LSN()
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w2, w3},
		Action:  service.BulkActionSetStatus,
		Status:  statusPtr(model.StatusDNF),
		DNFKind: model.DNFSoft,
	}))(t)
	if got := f.st.LSN() - lsn; got != 1 {
		t.Fatalf("set_status DNF LSN delta = %d, want 1", got)
	}
	for _, wid := range []uint32{w2, w3} {
		d := check(f.s.GetBookDetail(uid, wid))(t)
		if d.UserBook.Status != model.StatusDNF || len(d.ReadThroughs) != 1 ||
			d.ReadThroughs[0].Outcome != model.OutcomeDNF || d.ReadThroughs[0].DNFKind != model.DNFSoft {
			t.Fatalf("work %d after DNF = status %v reads %+v", wid, d.UserBook.Status, d.ReadThroughs)
		}
	}

	// set_status: Reading -> Finished (closes active read).
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1}, Action: service.BulkActionSetStatus, Status: statusPtr(model.StatusFinished),
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.Status != model.StatusFinished ||
		len(d.ReadThroughs) != 1 || d.ReadThroughs[0].Outcome != model.OutcomeFinished {
		t.Fatalf("w1 after Finished = status %v reads %+v", d.UserBook.Status, d.ReadThroughs)
	}

	// 2. add_shelf & 3. remove_shelf.
	lsn = f.st.LSN()
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: ids, Action: service.BulkActionAddShelf, ShelfSlot: int(sh0.Slot),
	}))(t)
	if res.Batches != 1 || f.st.LSN()-lsn != 1 {
		t.Fatalf("add_shelf batches=%d lsnDelta=%d, want 1/1", res.Batches, f.st.LSN()-lsn)
	}
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionAddShelf, ShelfSlot: int(sh1.Slot),
	}))(t)
	lsn = f.st.LSN()
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: ids, Action: service.BulkActionRemoveShelf, ShelfSlot: int(sh0.Slot),
	}))(t)
	if res.Batches != 1 || f.st.LSN()-lsn != 1 {
		t.Fatalf("remove_shelf batches=%d lsnDelta=%d, want 1/1", res.Batches, f.st.LSN()-lsn)
	}
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.Shelves != uint64(1)<<sh1.Slot {
		t.Fatalf("w1 shelves = %b, want bit %d only", d.UserBook.Shelves, sh1.Slot)
	}
	if d := check(f.s.GetBookDetail(uid, w3))(t); d.UserBook.Shelves != 0 {
		t.Fatalf("w3 shelves = %b, want 0", d.UserBook.Shelves)
	}

	// 4. set_favorite: true sets Favorite; false clears FavoriteRank = 0.
	_ = check(f.s.SetFavorite(uid, w1, true, 1))(t)
	lsn = f.st.LSN()
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w2, w3}, Action: service.BulkActionSetFavorite, Favorite: boolPtr(true),
	}))(t)
	if res.Batches != 1 || f.st.LSN()-lsn != 1 {
		t.Fatalf("set_favorite true batches=%d lsnDelta=%d, want 1/1", res.Batches, f.st.LSN()-lsn)
	}
	if d := check(f.s.GetBookDetail(uid, w2))(t); !d.UserBook.Favorite {
		t.Fatalf("w2 expected Favorite=true")
	}
	lsn = f.st.LSN()
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionSetFavorite, Favorite: boolPtr(false),
	}))(t)
	if f.st.LSN()-lsn != 1 {
		t.Fatalf("set_favorite false lsnDelta=%d, want 1", f.st.LSN()-lsn)
	}
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.Favorite || d.UserBook.FavoriteRank != 0 {
		t.Fatalf("w1 after set_favorite false = (%v, rank=%d), want (false, 0)", d.UserBook.Favorite, d.UserBook.FavoriteRank)
	}

	// 5. add_owned_format, 6. remove_owned_format, 7. set_owned_formats.
	lsn = f.st.LSN()
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: ids, Action: service.BulkActionAddOwnedFormat, OwnedFormats: ownedPtr(model.OwnHardcover | model.OwnEbook),
	}))(t)
	if f.st.LSN()-lsn != 1 {
		t.Fatalf("add_owned_format lsnDelta=%d, want 1", f.st.LSN()-lsn)
	}
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionRemoveOwnedFormat, OwnedFormats: ownedPtr(model.OwnEbook),
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.OwnedFormats != model.OwnHardcover {
		t.Fatalf("w1 owned = %v, want OwnHardcover", d.UserBook.OwnedFormats)
	}
	if d := check(f.s.GetBookDetail(uid, w3))(t); d.UserBook.OwnedFormats != (model.OwnHardcover | model.OwnEbook) {
		t.Fatalf("w3 owned = %v, want Hardcover|Ebook", d.UserBook.OwnedFormats)
	}
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w3}, Action: service.BulkActionSetOwnedFormats, OwnedFormats: ownedPtr(model.OwnAudiobook),
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.OwnedFormats != model.OwnAudiobook {
		t.Fatalf("w1 owned after set = %v, want OwnAudiobook", d.UserBook.OwnedFormats)
	}
	_ = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1}, Action: service.BulkActionSetOwnedFormats, OwnedFormats: ownedPtr(0),
	}))(t)
	if d := check(f.s.GetBookDetail(uid, w1))(t); d.UserBook.OwnedFormats != 0 {
		t.Fatalf("w1 owned after clear = %v, want 0", d.UserBook.OwnedFormats)
	}

	// 8. remove_book & 9. restore_book.
	_ = check(f.s.SetFavorite(uid, w1, true, 2))(t)
	lsn = f.st.LSN()
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionRemoveBook,
	}))(t)
	if res.Batches != 1 || !slices.Equal(res.CommittedIDs, []uint32{w1, w2}) || f.st.LSN()-lsn != 1 {
		t.Fatalf("remove_book = %+v lsnDelta=%d", res, f.st.LSN()-lsn)
	}
	removed := check(f.s.ListRemovedBooks(uid, 10, 0))(t)
	if removed.Total != 2 {
		t.Fatalf("removed total = %d, want 2", removed.Total)
	}
	for _, b := range removed.Books {
		if b.UserBook.DeletedAt == 0 || b.UserBook.FavoriteRank != 0 {
			t.Fatalf("removed book %d invalid state: %+v", b.Work.ID, b.UserBook)
		}
		if b.Work.ID == w1 && !b.UserBook.Favorite {
			t.Fatalf("w1 lost Favorite flag on remove_book")
		}
	}

	// Repeating remove_book on already-removed w1 alongside live w3 rejects w1 and removes w3.
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w3}, Action: service.BulkActionRemoveBook,
	}))(t)
	if !slices.Equal(res.CommittedIDs, []uint32{w3}) || len(res.Rejected) != 1 ||
		res.Rejected[0].WorkID != w1 || !errors.Is(res.Rejected[0].Err, service.ErrNotFound) {
		t.Fatalf("mixed remove_book = %+v", res)
	}

	// Non-restore actions reject soft-deleted books with ErrNotFound.
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionSetFavorite, Favorite: boolPtr(true),
	}))(t)
	if res.Batches != 0 || len(res.CommittedIDs) != 0 || len(res.Rejected) != 2 ||
		!errors.Is(res.Rejected[0].Err, service.ErrNotFound) || !errors.Is(res.Rejected[1].Err, service.ErrNotFound) {
		t.Fatalf("set_favorite on deleted = %+v", res)
	}

	// restore_book restores w1 and w2 atomically in 1 batch.
	lsn = f.st.LSN()
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w2}, Action: service.BulkActionRestoreBook,
	}))(t)
	if res.Batches != 1 || !slices.Equal(res.CommittedIDs, []uint32{w1, w2}) || f.st.LSN()-lsn != 1 {
		t.Fatalf("restore_book = %+v lsnDelta=%d", res, f.st.LSN()-lsn)
	}
	if d := check(f.s.GetBookDetail(uid, w1))(t); !d.HasUserBook || d.UserBook.DeletedAt != 0 || d.UserBook.FavoriteRank != 0 || !d.UserBook.Favorite {
		t.Fatalf("restored w1 = %+v", d.UserBook)
	}

	// restore_book on mix of live (w1), deleted (w3), and missing (9999) rejects live + missing.
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{w1, w3, 9999}, Action: service.BulkActionRestoreBook,
	}))(t)
	if res.Batches != 1 || !slices.Equal(res.CommittedIDs, []uint32{w3}) || len(res.Rejected) != 2 ||
		res.Rejected[0].WorkID != w1 || !errors.Is(res.Rejected[0].Err, service.ErrNotFound) ||
		res.Rejected[1].WorkID != 9999 || !errors.Is(res.Rejected[1].Err, service.ErrNotFound) {
		t.Fatalf("mixed restore_book = %+v", res)
	}
}

func TestPhase3BulkEditIdempotentTerminalStatusAndDedupe(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	wFin := f.work.ID
	wDNF := f.sibling.ID
	wTBR := check(f.st.PutWork(model.Work{Key: "idem-tbr", Title: "Fresh TBR", Authors: []string{"A"}}))(t).ID
	wRead := check(f.st.PutWork(model.Work{Key: "idem-read", Title: "In Progress", Authors: []string{"A"}}))(t).ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wFin, Status: model.StatusTBR}))(t)
	_, _, err := f.s.FinishBook(uid, wFin, service.FinishBookInput{EndedDate: 20260110})
	wantErr(t, err, nil)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wDNF, Status: model.StatusTBR}))(t)
	_, _, err = f.s.MarkDNF(uid, wDNF, service.MarkDNFInput{EndedDate: 20260112, DNFKind: model.DNFHard})
	wantErr(t, err, nil)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wTBR, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wRead, Status: model.StatusReading, StartedDate: 20260201}))(t)

	// Dedupe preserving order + partial invalid rejection + idempotent Finished on wFin.
	lsn := f.st.LSN()
	res := check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{wFin, 99999, wTBR, wFin, 0, wRead, wTBR},
		Action:  service.BulkActionSetStatus,
		Status:  statusPtr(model.StatusFinished),
	}))(t)
	if res.Batches != 1 || f.st.LSN()-lsn != 1 {
		t.Fatalf("batches=%d lsnDelta=%d, want 1/1", res.Batches, f.st.LSN()-lsn)
	}
	if !slices.Equal(res.CommittedIDs, []uint32{wFin, wTBR, wRead}) {
		t.Fatalf("CommittedIDs = %v, want [%d %d %d]", res.CommittedIDs, wFin, wTBR, wRead)
	}
	if len(res.Rejected) != 2 || res.Rejected[0].WorkID != 99999 || res.Rejected[1].WorkID != 0 {
		t.Fatalf("Rejected = %+v, want [99999, 0]", res.Rejected)
	}

	// wFin must still have exactly 1 ReadThrough (no duplicate created!).
	if d := check(f.s.GetBookDetail(uid, wFin))(t); len(d.ReadThroughs) != 1 || d.ReadThroughs[0].EndedDate != 20260110 {
		t.Fatalf("wFin reads after idempotent Finished = %+v, want single original read", d.ReadThroughs)
	}
	if d := check(f.s.GetBookDetail(uid, wTBR))(t); d.UserBook.Status != model.StatusFinished || len(d.ReadThroughs) != 1 {
		t.Fatalf("wTBR reads = %+v", d.ReadThroughs)
	}
	if d := check(f.s.GetBookDetail(uid, wRead))(t); d.UserBook.Status != model.StatusFinished ||
		len(d.ReadThroughs) != 1 || d.ReadThroughs[0].StartedDate != 20260201 {
		t.Fatalf("wRead reads = %+v", d.ReadThroughs)
	}

	// Repeating DNF on already-DNF wDNF does not create a duplicate ReadThrough.
	res = check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: []uint32{wDNF},
		Action:  service.BulkActionSetStatus,
		Status:  statusPtr(model.StatusDNF),
		DNFKind: model.DNFSoft,
	}))(t)
	if res.Batches != 1 || !slices.Equal(res.CommittedIDs, []uint32{wDNF}) {
		t.Fatalf("idempotent DNF res = %+v", res)
	}
	if d := check(f.s.GetBookDetail(uid, wDNF))(t); len(d.ReadThroughs) != 1 || d.ReadThroughs[0].DNFKind != model.DNFHard {
		t.Fatalf("wDNF reads after idempotent DNF = %+v, want original single DNFHard read", d.ReadThroughs)
	}
}

func TestPhase3BulkEditChunkingAndSingleBatchOnly(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// Create 140 TBR books -> transitioning all 140 to Finished produces 280 sub-ops (2 per book).
	const totalBooks = 140
	workIDs := make([]uint32, totalBooks)
	for i := range totalBooks {
		w := check(f.st.PutWork(model.Work{
			Key:     fmt.Sprintf("chunk-w-%03d", i),
			Title:   fmt.Sprintf("Chunk Book %03d", i),
			Authors: []string{"Bulk Author"},
		}))(t)
		_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w.ID, Status: model.StatusTBR}))(t)
		workIDs[i] = w.ID
	}

	// 1. SingleBatchOnly: true with 140 books (280 sub-ops > 256) fails fast with ErrInvalid and ZERO mutations.
	lsnBefore := f.st.LSN()
	resFail, err := f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs:         workIDs,
		Action:          service.BulkActionSetStatus,
		Status:          statusPtr(model.StatusFinished),
		SingleBatchOnly: true,
	})
	wantErr(t, err, service.ErrInvalid)
	if resFail.Batches != 0 || len(resFail.CommittedIDs) != 0 || len(resFail.UnattemptedIDs) != totalBooks {
		t.Fatalf("SingleBatchOnly fail result = %+v, want Batches=0 Committed=0 Unattempted=%d", resFail, totalBooks)
	}
	if f.st.LSN() != lsnBefore {
		t.Fatalf("SingleBatchOnly mutated store: LSN %d != %d", f.st.LSN(), lsnBefore)
	}
	if d := check(f.s.GetBookDetail(uid, workIDs[0]))(t); d.UserBook.Status != model.StatusTBR || len(d.ReadThroughs) != 0 {
		t.Fatalf("book 0 mutated after SingleBatchOnly failure: status=%v reads=%d", d.UserBook.Status, len(d.ReadThroughs))
	}

	// 2. SingleBatchOnly: false chunks 140 books (280 sub-ops) into 2 atomic batches (128 + 12 = 256 + 24 sub-ops).
	lsnBefore = f.st.LSN()
	resChunked := check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs: workIDs,
		Action:  service.BulkActionSetStatus,
		Status:  statusPtr(model.StatusFinished),
	}))(t)
	if resChunked.Batches != 2 {
		t.Fatalf("Batches = %d, want 2", resChunked.Batches)
	}
	if !slices.Equal(resChunked.CommittedIDs, workIDs) || len(resChunked.Rejected) != 0 || len(resChunked.UnattemptedIDs) != 0 {
		t.Fatalf("chunked result mismatch: committed=%d rejected=%d unattempted=%d",
			len(resChunked.CommittedIDs), len(resChunked.Rejected), len(resChunked.UnattemptedIDs))
	}
	if got := f.st.LSN() - lsnBefore; got != 2 {
		t.Fatalf("LSN delta = %d, want 2 (2 opBatch frames)", got)
	}
	// Verify every book across the chunk boundary (0, 127, 128, 139) has both UserBook and ReadThrough intact.
	for _, idx := range []int{0, 127, 128, 139} {
		d := check(f.s.GetBookDetail(uid, workIDs[idx]))(t)
		if d.UserBook.Status != model.StatusFinished || len(d.ReadThroughs) != 1 || d.ReadThroughs[0].Outcome != model.OutcomeFinished {
			t.Fatalf("book %d after chunked commit: status=%v reads=%+v", idx, d.UserBook.Status, d.ReadThroughs)
		}
	}

	// 3. Exact boundary: 128 books * 2 sub-ops = 256 == store.ImportBatchMaxOps succeeds with SingleBatchOnly: true!
	boundaryIDs := make([]uint32, store.ImportBatchMaxOps/2)
	for i := range boundaryIDs {
		w := check(f.st.PutWork(model.Work{
			Key:     fmt.Sprintf("bound-w-%03d", i),
			Title:   fmt.Sprintf("Boundary Book %03d", i),
			Authors: []string{"Bulk Author"},
		}))(t)
		_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w.ID, Status: model.StatusTBR}))(t)
		boundaryIDs[i] = w.ID
	}
	lsnBefore = f.st.LSN()
	resExact := check(f.s.BulkEditBooks(uid, service.BulkEditInput{
		WorkIDs:         boundaryIDs,
		Action:          service.BulkActionSetStatus,
		Status:          statusPtr(model.StatusReading),
		SingleBatchOnly: true,
	}))(t)
	if resExact.Batches != 1 || len(resExact.CommittedIDs) != len(boundaryIDs) || f.st.LSN()-lsnBefore != 1 {
		t.Fatalf("exact 256-op boundary = batches:%d committed:%d lsnDelta:%d",
			resExact.Batches, len(resExact.CommittedIDs), f.st.LSN()-lsnBefore)
	}
}

func TestPhase3ListBooksAndSmartShelfNewFilters(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// Create works and editions exercising Contributor, Abridged, DNFKind, FavoriteOnly, HasNotes, HasQuote.
	wTrans := check(f.st.PutWork(model.Work{Key: "f-trans", Title: "Translated Work", Authors: []string{"Olga Tokarczuk"}}))(t).ID
	edTrans := check(f.st.PutEdition(model.Edition{
		WorkID:   wTrans,
		Title:    "Translated Edition",
		Format:   model.FormatHardcover,
		Abridged: model.AbridgedUnabridged,
		Contributors: []model.Contributor{
			{Name: "Antonia Lloyd-Jones", Role: "translator"},
			{Name: "Łukasz Nowak", Role: "illustrator"},
		},
	}))(t).ID

	wAudio := check(f.st.PutWork(model.Work{Key: "f-audio", Title: "Abridged Audio", Authors: []string{"Narrated Author"}}))(t).ID
	edAudio := check(f.st.PutEdition(model.Edition{
		WorkID:   wAudio,
		Title:    "Abridged Audio Edition",
		Format:   model.FormatAudiobook,
		Abridged: model.AbridgedYes,
		Contributors: []model.Contributor{
			{Name: "Stephen Fry", Role: "narrator"},
		},
	}))(t).ID

	wSoftDNF := check(f.st.PutWork(model.Work{Key: "f-soft", Title: "Soft DNF Book", Authors: []string{"DNF Author"}}))(t).ID
	wHardDNF := check(f.st.PutWork(model.Work{Key: "f-hard", Title: "Hard DNF Book", Authors: []string{"DNF Author"}}))(t).ID
	wPickedUp := check(f.st.PutWork(model.Work{Key: "f-picked", Title: "DNF Then Finished", Authors: []string{"DNF Author"}}))(t).ID
	wPlain := check(f.st.PutWork(model.Work{Key: "f-plain", Title: "Plain Review Only", Authors: []string{"Plain Author"}}))(t).ID

	// wTrans: Finished, Favorite, Unabridged, Translator + Unicode contributor, has NoteQuote.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wTrans, EditionID: edTrans, Status: model.StatusTBR}))(t)
	_, _, err := f.s.FinishBook(uid, wTrans, service.FinishBookInput{EndedDate: 20260115})
	wantErr(t, err, nil)
	_ = check(f.s.SetFavorite(uid, wTrans, true, 1))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID: wTrans, Kind: model.NoteQuote, Location: "p. 42", Text: "A memorable passage.",
	}))(t)

	// wAudio: Reading, AbridgedYes, Narrator Stephen Fry, has NoteThought only (no Quote).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wAudio, EditionID: edAudio, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.AddNote(uid, service.AddNoteInput{
		WorkID: wAudio, Kind: model.NoteThought, Location: "ch. 3", Text: "Great pacing so far.",
	}))(t)

	// wSoftDNF: first Hard DNF (2025), then re-read and Soft DNF (2026) -> latest DNF is DNFSoft.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wSoftDNF, Status: model.StatusTBR}))(t)
	_, _, err = f.s.MarkDNF(uid, wSoftDNF, service.MarkDNFInput{EndedDate: 20250110, DNFKind: model.DNFHard})
	wantErr(t, err, nil)
	_ = check(f.s.StartReRead(uid, wSoftDNF, 0, 20260101))(t)
	_, _, err = f.s.MarkDNF(uid, wSoftDNF, service.MarkDNFInput{EndedDate: 20260210, DNFKind: model.DNFSoft})
	wantErr(t, err, nil)

	// wHardDNF: single Hard DNF.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wHardDNF, Status: model.StatusTBR}))(t)
	_, _, err = f.s.MarkDNF(uid, wHardDNF, service.MarkDNFInput{EndedDate: 20260211, DNFKind: model.DNFHard})
	wantErr(t, err, nil)

	// wPickedUp: Soft DNF in 2025, then finished in 2026 (StatusFinished) -> must NOT match DNFKind=DNFSoft!
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wPickedUp, Status: model.StatusTBR}))(t)
	_, _, err = f.s.MarkDNF(uid, wPickedUp, service.MarkDNFInput{EndedDate: 20250501, DNFKind: model.DNFSoft})
	wantErr(t, err, nil)
	_ = check(f.s.StartReRead(uid, wPickedUp, 0, 20260105))(t)
	_, _, err = f.s.FinishBook(uid, wPickedUp, service.FinishBookInput{EndedDate: 20260220})
	wantErr(t, err, nil)

	// wPlain: Finished with PrivateNotes/ReviewText and a note-less ProgressLog, but NO ProgressNote.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wPlain, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_ = check(f.s.LogProgress(uid, wPlain, service.LogProgressInput{Unit: model.UnitPercent, Value: 50}))(t)
	_, _, err = f.s.FinishBook(uid, wPlain, service.FinishBookInput{EndedDate: 20260120, ReviewText: strPtr("Nice book")})
	wantErr(t, err, nil)
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wPlain, service.PatchBookInput{PrivateNotes: strPtr("Secret note")}))(t)

	workIDsOf := func(p service.BooksPage) []uint32 {
		out := make([]uint32, len(p.Books))
		for i, b := range p.Books {
			out[i] = b.Work.ID
		}
		return out
	}

	// 1. FavoriteOnly (direct + SmartShelf round-trip).
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, FavoriteOnly: true}))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("FavoriteOnly = %v, want [%d]", got, wTrans)
	}

	// 2. Contributor (ASCII + Unicode case-insensitive substring on book's EditionID).
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Contributor: "LLOYD-JONES"}))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("Contributor ASCII = %v, want [%d]", got, wTrans)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Contributor: "ŁUKASZ"}))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("Contributor Unicode = %v, want [%d]", got, wTrans)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Contributor: "fry"}))(t)); !slices.Equal(got, []uint32{wAudio}) {
		t.Fatalf("Contributor narrator = %v, want [%d]", got, wAudio)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Contributor: "nobody"}))(t)); len(got) != 0 {
		t.Fatalf("Contributor miss = %v, want []", got)
	}

	// 3. DNFKind.
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, DNFKind: model.DNFSoft}))(t)); !slices.Equal(got, []uint32{wSoftDNF}) {
		t.Fatalf("DNFSoft = %v, want [%d]", got, wSoftDNF)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, DNFKind: model.DNFHard}))(t)); !slices.Equal(got, []uint32{wHardDNF}) {
		t.Fatalf("DNFHard = %v, want [%d]", got, wHardDNF)
	}

	// 4. AbridgedFilter.
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, AbridgedFilter: model.AbridgedFilterUnabridged}))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("AbridgedFilterUnabridged = %v, want [%d]", got, wTrans)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, AbridgedFilter: model.AbridgedFilterAbridged}))(t)); !slices.Equal(got, []uint32{wAudio}) {
		t.Fatalf("AbridgedFilterAbridged = %v, want [%d]", got, wAudio)
	}

	// 5. HasNotes (Thought or Quote ProgressNotes; excludes wPlain which has only ReviewText/PrivateNotes).
	gotNotes := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, HasNotes: true, Sort: "title_asc"}))(t))
	if !slices.Equal(gotNotes, []uint32{wAudio, wTrans}) {
		t.Fatalf("HasNotes = %v, want [%d %d]", gotNotes, wAudio, wTrans)
	}

	// 6. HasQuote (Quote ProgressNotes only; excludes wAudio which only has NoteThought).
	if got := workIDsOf(check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, HasQuote: true}))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("HasQuote = %v, want [%d]", got, wTrans)
	}

	// Validation rejections on ListBooks for invalid new filters.
	_, err = f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, DNFKind: model.DNFKind(9)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, AbridgedFilter: model.AbridgedFilter(9)})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Contributor: strings.Repeat("a", 129)})
	wantErr(t, err, service.ErrInvalid)

	// SaveSmartShelf with all 6 new fields + SmartShelfFilter + ExportJSON verification.
	saved := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
		Name:           "Translated Favorite Quotes",
		ShelfSlot:      -1,
		FavoriteOnly:   true,
		Contributor:    "  Antonia   Lloyd-Jones ",
		AbridgedFilter: model.AbridgedFilterUnabridged,
		HasNotes:       true,
		HasQuote:       true,
		Sort:           "title_desc",
	}))(t)
	if saved.Contributor != "Antonia Lloyd-Jones" || !saved.FavoriteOnly || !saved.HasNotes || !saved.HasQuote ||
		saved.AbridgedFilter != model.AbridgedFilterUnabridged || saved.Sort != "title_desc" {
		t.Fatalf("saved SmartShelf = %+v", saved)
	}
	if got := workIDsOf(check(f.s.ListBooks(uid, service.SmartShelfFilter(saved)))(t)); !slices.Equal(got, []uint32{wTrans}) {
		t.Fatalf("SmartShelfFilter(saved) = %v, want [%d]", got, wTrans)
	}

	savedDNF := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
		Name:      "Soft DNFs",
		ShelfSlot: -1,
		DNFKind:   model.DNFSoft,
		Sort:      "pages_asc",
	}))(t)
	if got := workIDsOf(check(f.s.ListBooks(uid, service.SmartShelfFilter(savedDNF)))(t)); !slices.Equal(got, []uint32{wSoftDNF}) {
		t.Fatalf("SmartShelfFilter(savedDNF) = %v, want [%d]", got, wSoftDNF)
	}

	// Confirm ExportJSON serializes the new SmartShelf fields automatically.
	var buf bytes.Buffer
	wantErr(t, f.s.ExportJSON(uid, &buf), nil)
	var exported struct {
		SmartShelves []model.SmartShelf `json:"smart_shelves"`
	}
	wantErr(t, json.Unmarshal(buf.Bytes(), &exported), nil)
	if len(exported.SmartShelves) != 2 {
		t.Fatalf("exported smart_shelves len = %d, want 2", len(exported.SmartShelves))
	}
	if !exported.SmartShelves[0].FavoriteOnly || exported.SmartShelves[0].Contributor != "Antonia Lloyd-Jones" ||
		exported.SmartShelves[0].AbridgedFilter != model.AbridgedFilterUnabridged || !exported.SmartShelves[0].HasNotes ||
		!exported.SmartShelves[0].HasQuote || exported.SmartShelves[1].DNFKind != model.DNFSoft {
		t.Fatalf("exported smart_shelves missing Phase 3 fields: %+v", exported.SmartShelves)
	}
}

func TestPhase3ListBooksAndSmartShelfNewSorts(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// Build 5 works with diverse titles (incl. non-ASCII), ratings (incl. unrated 0),
	// pages (edition override, median fallback, unknown 0), and pub years (BC, MinInt16, AD, unknown 0).
	wAncient := check(f.st.PutWork(model.Work{
		Key: "s-ancient", Title: "Alpha Iliad", Authors: []string{"Homer"},
		Year: -800, MedianPages: 500,
	}))(t).ID
	edAncient := check(f.st.PutEdition(model.Edition{
		WorkID: wAncient, Title: "Iliad Pocket", Format: model.FormatPaperback, PageCount: 150,
	}))(t).ID // Edition.PageCount (150) overrides Work.MedianPages (500)!

	wBC := check(f.st.PutWork(model.Work{
		Key: "s-bc", Title: "Éclair History", Authors: []string{"Plutarch"},
		Year: -44, MedianPages: 320,
	}))(t).ID // No edition -> uses Work.MedianPages (320).

	wModern := check(f.st.PutWork(model.Work{
		Key: "s-modern", Title: "Dune", Authors: []string{"Frank Herbert"},
		Year: 1965, MedianPages: 688,
	}))(t).ID

	wExtremeBC := check(f.st.PutWork(model.Work{
		Key: "s-extreme", Title: "Zeta Prehistory", Authors: []string{"Unknown"},
		Year: math.MinInt16, MedianPages: 0,
	}))(t).ID // Pages = 0 (unknown), Year = -32768 (MinInt16 edge case!).

	wUnknown := check(f.st.PutWork(model.Work{
		Key: "s-unknown", Title: "Middle Mystery", Authors: []string{"Anon"},
		Year: 0, MedianPages: 0,
	}))(t).ID // Pages = 0 (unknown), Year = 0 (unknown), Rating = 0 (unrated).

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wAncient, EditionID: edAncient, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wBC, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wModern, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wExtremeBC, Status: model.StatusFinished}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wUnknown, Status: model.StatusFinished}))(t)

	// Ratings: wAncient=12 (3.0), wBC=4 (1.0), wModern=20 (5.0), wExtremeBC=0 (unrated), wUnknown=0 (unrated).
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wAncient, service.PatchBookInput{Rating: ratingPtr(12)}))(t)
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wBC, service.PatchBookInput{Rating: ratingPtr(4)}))(t)
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wModern, service.PatchBookInput{Rating: ratingPtr(20)}))(t)

	idsForSort := func(sort string) []uint32 {
		t.Helper()
		page := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Sort: sort}))(t)
		out := make([]uint32, len(page.Books))
		for i, b := range page.Books {
			out[i] = b.Work.ID
		}
		return out
	}

	// 1. title_desc (reverse alphabetical: "éclair..." > "zeta..." > "middle..." > "dune" > "alpha...").
	// Note: UTF-8 byte order places 'é' (0xC3 0xA9) > 'z' (0x7A).
	wantTitleDesc := []uint32{wBC, wExtremeBC, wUnknown, wModern, wAncient}
	if got := idsForSort("title_desc"); !slices.Equal(got, wantTitleDesc) {
		t.Fatalf("title_desc = %v, want %v", got, wantTitleDesc)
	}

	// 2. rating_asc: 1.0 (wBC) < 3.0 (wAncient) < 5.0 (wModern), then unrated 0 LAST (wExtremeBC, wUnknown by bookID).
	wantRatingAsc := []uint32{wBC, wAncient, wModern, wExtremeBC, wUnknown}
	if got := idsForSort("rating_asc"); !slices.Equal(got, wantRatingAsc) {
		t.Fatalf("rating_asc = %v, want %v", got, wantRatingAsc)
	}

	// 3. pages_asc: 150 (wAncient edition override) < 320 (wBC median) < 688 (wModern), then unknown 0 LAST!
	wantPagesAsc := []uint32{wAncient, wBC, wModern, wExtremeBC, wUnknown}
	if got := idsForSort("pages_asc"); !slices.Equal(got, wantPagesAsc) {
		t.Fatalf("pages_asc = %v, want %v", got, wantPagesAsc)
	}

	// 4. pages_desc: 688 > 320 > 150, then unknown 0 LAST!
	wantPagesDesc := []uint32{wModern, wBC, wAncient, wExtremeBC, wUnknown}
	if got := idsForSort("pages_desc"); !slices.Equal(got, wantPagesDesc) {
		t.Fatalf("pages_desc = %v, want %v", got, wantPagesDesc)
	}

	// 5. pub_year_asc: -32768 (wExtremeBC) < -800 (wAncient) < -44 (wBC) < 1965 (wModern), then unknown 0 LAST!
	wantPubAsc := []uint32{wExtremeBC, wAncient, wBC, wModern, wUnknown}
	if got := idsForSort("pub_year_asc"); !slices.Equal(got, wantPubAsc) {
		t.Fatalf("pub_year_asc = %v, want %v", got, wantPubAsc)
	}

	// 6. pub_year_desc: 1965 > -44 > -800 > -32768, then unknown 0 LAST!
	wantPubDesc := []uint32{wModern, wBC, wAncient, wExtremeBC, wUnknown}
	if got := idsForSort("pub_year_desc"); !slices.Equal(got, wantPubDesc) {
		t.Fatalf("pub_year_desc = %v, want %v", got, wantPubDesc)
	}

	// SaveSmartShelf accepts all 15 valid SmartShelf sort keys and rejects "deleted_desc" + unknown keys.
	validSmartSorts := []string{
		"", "added_desc", "updated_desc", "finished_desc",
		"rating_desc", "rating_asc",
		"title_asc", "title_desc",
		"author_asc", "author_desc",
		"pages_asc", "pages_desc",
		"pub_year_asc", "pub_year_desc",
		"favorite_rank_asc",
	}
	for i, sk := range validSmartSorts {
		sh := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
			Name:      fmt.Sprintf("Sort %d", i),
			ShelfSlot: -1,
			Sort:      sk,
		}))(t)
		if sh.Sort != sk {
			t.Fatalf("saved sort = %q, want %q", sh.Sort, sk)
		}
	}
	_, err := f.s.SaveSmartShelf(uid, model.SmartShelf{Name: "Bad Trash Sort", ShelfSlot: -1, Sort: "deleted_desc"})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.SaveSmartShelf(uid, model.SmartShelf{Name: "Bogus Sort", ShelfSlot: -1, Sort: "bogus"})
	wantErr(t, err, service.ErrInvalid)

	// ListBooks allows "deleted_desc" and rejects unknown sort keys.
	_ = check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, RemovedOnly: true, Sort: "deleted_desc"}))(t)
	_, err = f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Sort: "bogus"})
	wantErr(t, err, service.ErrInvalid)
}

func TestListBooksAuthorSort(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	wAusten := check(f.st.PutWork(model.Work{Key: "as-austen", Title: "Emma", Authors: []string{"Jane Austen"}}))(t).ID
	wBronteC := check(f.st.PutWork(model.Work{Key: "as-bronte-c", Title: "Jane Eyre", Authors: []string{"Brontë, Charlotte"}}))(t).ID
	wBronteE := check(f.st.PutWork(model.Work{Key: "as-bronte-e", Title: "Wuthering Heights", Authors: []string{"Brontë, Emily"}}))(t).ID
	wDumasZ := check(f.st.PutWork(model.Work{Key: "as-dumas-z", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas, père"}}))(t).ID
	wDumasA := check(f.st.PutWork(model.Work{Key: "as-dumas-a", Title: "The Count of Monte Cristo", Authors: []string{"Dumas, Alexandre"}}))(t).ID
	wHomer1 := check(f.st.PutWork(model.Work{Key: "as-homer-1", Title: "The Iliad", Authors: []string{"Homer"}}))(t).ID
	wHomer2 := check(f.st.PutWork(model.Work{Key: "as-homer-2", Title: "The Iliad", Authors: []string{"Homer"}}))(t).ID
	wKing := check(f.st.PutWork(model.Work{Key: "as-king", Title: "Stride Toward Freedom", Authors: []string{"Martin Luther King, Jr."}}))(t).ID
	wAnonZ := check(f.st.PutWork(model.Work{Key: "as-anon-z", Title: "Zeta Anonymous"}))(t).ID
	wAnonA := check(f.st.PutWork(model.Work{Key: "as-anon-a", Title: "Alpha Anonymous", Authors: []string{"   "}}))(t).ID

	// Add in deliberately scrambled order; add wHomer1 before wHomer2 so bookID(wHomer1) < bookID(wHomer2).
	for _, wid := range []uint32{wAnonZ, wDumasZ, wKing, wBronteE, wHomer1, wAusten, wAnonA, wDumasA, wHomer2, wBronteC} {
		_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, Status: model.StatusTBR}))(t)
	}

	idsFor := func(sort string) []uint32 {
		t.Helper()
		page := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Sort: sort}))(t)
		out := make([]uint32, len(page.Books))
		for i, b := range page.Books {
			out[i] = b.Work.ID
		}
		return out
	}

	// author_asc: surname-first A-Z -> Title A-Z -> ascending bookID; authorless LAST (ordered by Title A-Z).
	wantAsc := []uint32{
		wAusten,
		wBronteC,
		wBronteE,
		wDumasA, // "The Count of Monte Cristo" before "The Three Musketeers"
		wDumasZ,
		wHomer1, // identical author & title -> ascending bookID
		wHomer2,
		wKing,
		wAnonA, // authorless last, ordered by Title A-Z
		wAnonZ,
	}
	if got := idsFor("author_asc"); !slices.Equal(got, wantAsc) {
		t.Fatalf("author_asc = %v, want %v", got, wantAsc)
	}

	// author_desc: surname-first Z-A -> Title A-Z (NOT reversed!) -> ascending bookID; authorless STILL LAST (Title A-Z).
	wantDesc := []uint32{
		wKing,
		wHomer1, // identical author & title -> ascending bookID
		wHomer2,
		wDumasA, // Title A-Z preserved within author
		wDumasZ,
		wBronteE,
		wBronteC,
		wAusten,
		wAnonA, // authorless STILL last, ordered by Title A-Z
		wAnonZ,
	}
	if got := idsFor("author_desc"); !slices.Equal(got, wantDesc) {
		t.Fatalf("author_desc = %v, want %v", got, wantDesc)
	}

	// SmartShelf round-trip with author_asc and author_desc.
	for _, sort := range []string{"author_asc", "author_desc"} {
		sh := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
			Name:      "By " + sort,
			ShelfSlot: -1,
			Sort:      sort,
		}))(t)
		if sh.Sort != sort {
			t.Fatalf("SaveSmartShelf(%s) got sort %q", sort, sh.Sort)
		}
	}
	shelves := check(f.s.ListSmartShelves(uid))(t)
	if len(shelves) != 2 || shelves[0].Sort != "author_asc" || shelves[1].Sort != "author_desc" {
		t.Fatalf("ListSmartShelves round-trip = %+v", shelves)
	}
}
