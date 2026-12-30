package service_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestLogProgressBatchCommitVariants(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	pagedEd := check(f.st.PutEdition(model.Edition{
		WorkID: f.work.ID, Title: "Paged 250", Format: model.FormatPaperback, PageCount: 250,
	}))(t)

	// 1. TBR -> Reading with Note (single atomic opBatch: book + read + log + note).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.work.ID, EditionID: f.print.ID, Status: model.StatusTBR}))(t)
	lsn := f.st.Stats().LSN
	p1 := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 40, Note: "great opener",
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("TBR->Reading+note LSN delta = %d, want 1", delta)
	}
	if p1.AutoFinished || p1.ReadThroughID == 0 || p1.ID == 0 || p1.Note != "great opener" || p1.EstimatedPages != 40 {
		t.Fatalf("unexpected p1 = %+v", p1)
	}
	d1 := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if d1.UserBook.Status != model.StatusReading || len(d1.ReadThroughs) != 1 ||
		d1.ReadThroughs[0].ID != p1.ReadThroughID ||
		d1.ReadThroughs[0].StartedDate != 20260302 ||
		len(d1.ReadThroughs[0].ProgressLogs) != 1 ||
		d1.ReadThroughs[0].ProgressLogs[0].Note != "great opener" {
		t.Fatalf("unexpected detail after TBR->Reading+note: %+v", d1)
	}

	// 2. Existing active read, same timestamp, no edition change, no note (log only = 1 frame).
	lsn = f.st.Stats().LSN
	p2 := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 80,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("active read same-ts no-note LSN delta = %d, want 1", delta)
	}
	if p2.ReadThroughID != p1.ReadThroughID || p2.AutoFinished || p2.Note != "" {
		t.Fatalf("unexpected p2 = %+v", p2)
	}

	// 3. Existing active read, same timestamp, with note (single atomic opBatch: log + note).
	lsn = f.st.Stats().LSN
	p3 := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 100, Note: "halfway",
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("active read same-ts with-note LSN delta = %d, want 1", delta)
	}
	if p3.ReadThroughID != p1.ReadThroughID || p3.EstimatedPercent != 50 {
		t.Fatalf("unexpected p3 = %+v", p3)
	}

	// 4. Existing active read, advancing timestamp, no note (single atomic opBatch: book + log).
	*f.now = f.now.Add(10 * time.Second)
	lsn = f.st.Stats().LSN
	p4 := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 120,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("active read advanced-ts no-note LSN delta = %d, want 1", delta)
	}
	d4 := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if d4.UserBook.UpdatedAt != f.now.Unix() || p4.ReadThroughID != p1.ReadThroughID {
		t.Fatalf("updated_at mismatch: got %d want %d", d4.UserBook.UpdatedAt, f.now.Unix())
	}

	// 5. Edition change + progress log on active read (single atomic opBatch: book + read + log).
	lsn = f.st.Stats().LSN
	p5 := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 200, EditionID: pagedEd.ID,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("active read edition-change LSN delta = %d, want 1", delta)
	}
	if p5.AutoFinished {
		t.Fatalf("expected AutoFinished=false at 200/250 pages")
	}

	// 6. print edition has PageCount==0 (only work.MedianPages==200): must NOT auto-finish by pages.
	wMedian := check(f.st.PutWork(model.Work{Key: "median-only", Title: "Median Only", Authors: []string{"A"}, MedianPages: 200}))(t)
	edNoPages := check(f.st.PutEdition(model.Edition{WorkID: wMedian.ID, Format: model.FormatHardcover}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wMedian.ID, EditionID: edNoPages.ID, Status: model.StatusReading}))(t)
	pMed := check(f.s.LogProgress(uid, wMedian.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 250}))(t)
	if pMed.AutoFinished {
		t.Fatalf("edition without PageCount should not auto-finish on UnitPages")
	}

	// 7. Auto-finish by pages >= PageCount with Note on existing active read (single atomic opBatch: book + read + log + note).
	lsn = f.st.Stats().LSN
	pDonePages := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 260, Note: "finished it",
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("auto-finish pages+note LSN delta = %d, want 1", delta)
	}
	if !pDonePages.AutoFinished || pDonePages.Note != "finished it" {
		t.Fatalf("unexpected auto-finish result: %+v", pDonePages)
	}
	dDone := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dDone.UserBook.Status != model.StatusFinished || dDone.ReadThroughs[0].Outcome != model.OutcomeFinished {
		t.Fatalf("expected finished state, got %+v", dDone)
	}

	// 8. TBR -> AutoFinished by 100% with Note on brand new read (single atomic opBatch: book + read + log + note).
	wPct := check(f.st.PutWork(model.Work{Key: "pct-100", Title: "Pct 100", Authors: []string{"B"}}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wPct.ID, Status: model.StatusTBR}))(t)
	lsn = f.st.Stats().LSN
	pPct := check(f.s.LogProgress(uid, wPct.ID, service.LogProgressInput{
		Unit: model.UnitPercent, Value: 100, Note: "one sitting",
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("TBR->AutoFinished percent+note LSN delta = %d, want 1", delta)
	}
	if !pPct.AutoFinished || pPct.Note != "one sitting" {
		t.Fatalf("unexpected pPct = %+v", pPct)
	}

	// 9. Auto-finish by audio seconds >= AudioSeconds, clamping EndedDate when StartedDate > LoggedAt (single atomic opBatch: book + read + log).
	_ = check(f.s.StartReRead(uid, f.work.ID, f.audio.ID, 20260320))(t)
	earlyLog := time.Date(2026, time.March, 5, 10, 0, 0, 0, time.UTC)
	lsn = f.st.Stats().LSN
	pAudio := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
		Unit: model.UnitAudioSeconds, Value: 4000, LoggedAt: earlyLog.Unix(),
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("auto-finish audio LSN delta = %d, want 1", delta)
	}
	if !pAudio.AutoFinished {
		t.Fatalf("expected AutoFinished=true for audio seconds >= AudioSeconds")
	}
	dAudio := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dAudio.ReadThroughs[1].EndedDate != 20260320 {
		t.Fatalf("ended date = %d, want clamped 20260320", dAudio.ReadThroughs[1].EndedDate)
	}

	// 10. Validation failures write zero frames.
	otherEd := check(f.st.PutEdition(model.Edition{WorkID: f.sibling.ID}))(t)
	lsn = f.st.Stats().LSN
	_, err := f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPercent, Value: 101})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPercent, Value: 50, EditionID: otherEd.ID})
	wantErr(t, err, service.ErrInvalid)
	// Year 10000 exceeds model.Date validity.
	farFuture := time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
	_, err = f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPercent, Value: 100, LoggedAt: farFuture.Unix()})
	wantErr(t, err, service.ErrInvalid)
	if delta := f.st.Stats().LSN - lsn; delta != 0 {
		t.Fatalf("invalid LogProgress calls wrote %d WAL frames, want 0", delta)
	}
}

func TestRateAndReviewBatchCommit(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusFinished}))(t)

	// Create rating + review text in one atomic opBatch frame.
	translator := "Robin Buss"
	lsn := f.st.Stats().LSN
	b := check(f.s.RateAndReview(uid, wid, service.RateReviewInput{
		Rating:             18,
		ReviewHasSpoilers:  true,
		ReviewText:         "Sharp pacing",
		PrivateNotes:       "Re-read next winter",
		ContentWarningNote: "Mild peril",
		Translator:         &translator,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("RateAndReview LSN delta = %d, want 1", delta)
	}
	if b.Rating != 18 || !b.ReviewHasSpoilers {
		t.Fatalf("unexpected book after RateAndReview: %+v", b)
	}
	d := check(f.s.GetBookDetail(uid, wid))(t)
	if d.UserBookText.ReviewText != "Sharp pacing" ||
		d.UserBookText.PrivateNotes != "Re-read next winter" ||
		d.UserBookText.ContentWarningNote != "Mild peril" ||
		d.UserBookText.Translator != "Robin Buss" ||
		d.Translator != "Robin Buss" {
		t.Fatalf("unexpected text after RateAndReview: %+v", d.UserBookText)
	}

	// Invalid rating leaves both book and text unchanged (0 frames).
	lsn = f.st.Stats().LSN
	_, err := f.s.RateAndReview(uid, wid, service.RateReviewInput{
		Rating:     25,
		ReviewText: "Should not persist",
	})
	wantErr(t, err, service.ErrInvalid)
	if delta := f.st.Stats().LSN - lsn; delta != 0 {
		t.Fatalf("invalid RateAndReview wrote %d frames, want 0", delta)
	}
	dAfterErr := check(f.s.GetBookDetail(uid, wid))(t)
	if dAfterErr.UserBook.Rating != 18 || dAfterErr.UserBookText.ReviewText != "Sharp pacing" {
		t.Fatalf("invalid RateAndReview mutated state: book=%+v text=%+v", dAfterErr.UserBook, dAfterErr.UserBookText)
	}

	// Clear review text & notes atomically (1 opBatch frame) while preserving Translator (H6).
	lsn = f.st.Stats().LSN
	b = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{
		Rating: 16,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("RateAndReview clear LSN delta = %d, want 1", delta)
	}
	dCleared := check(f.s.GetBookDetail(uid, wid))(t)
	if dCleared.UserBook.Rating != 16 || dCleared.UserBook.ReviewHasSpoilers ||
		dCleared.UserBookText.ReviewText != "" || dCleared.UserBookText.PrivateNotes != "" ||
		dCleared.UserBookText.ContentWarningNote != "" || dCleared.UserBookText.Translator != "Robin Buss" {
		t.Fatalf("expected cleared review text with preserved translator, got book=%+v text=%+v", dCleared.UserBook, dCleared.UserBookText)
	}
	// Explicitly passing empty Translator clears the remaining text record.
	empty := ""
	_ = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{
		Rating:     16,
		Translator: &empty,
	}))(t)
	dFullyCleared := check(f.s.GetBookDetail(uid, wid))(t)
	if dFullyCleared.UserBookText != (model.UserBookText{}) {
		t.Fatalf("expected fully cleared UserBookText, got %+v", dFullyCleared.UserBookText)
	}

	// PatchRateReviewAndOverrides touching both book and text (1 opBatch frame).
	rating := model.Rating(19)
	review := "Patched review"
	lsn = f.st.Stats().LSN
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{
		Rating:     &rating,
		ReviewText: &review,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("PatchRateReviewAndOverrides LSN delta = %d, want 1", delta)
	}
	dPatched := check(f.s.GetBookDetail(uid, wid))(t)
	if dPatched.UserBook.Rating != 19 || dPatched.UserBookText.ReviewText != "Patched review" {
		t.Fatalf("unexpected patched state: book=%+v text=%+v", dPatched.UserBook, dPatched.UserBookText)
	}
}

func TestBookAndReadBatchCommitParity(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID

	// Brand new book with StatusReading: atomic book + read (1 opBatch frame).
	lsn := f.st.Stats().LSN
	book := check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("AddBook(Reading) LSN delta = %d, want 1", delta)
	}

	// Idempotent AddBook(Reading) skips unchanged read (1 frame for book).
	lsn = f.st.Stats().LSN
	_ = check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading,
	}))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("idempotent AddBook(Reading) LSN delta = %d, want 1", delta)
	}

	// ChangeEdition with active read commits book + read (1 opBatch frame).
	lsn = f.st.Stats().LSN
	_ = check(f.s.ChangeEdition(uid, wid, f.audio.ID))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("ChangeEdition(active read) LSN delta = %d, want 1", delta)
	}

	// FinishBook without review commits book + read (1 opBatch frame).
	lsn = f.st.Stats().LSN
	b, r, err := f.s.FinishBook(uid, wid, service.FinishBookInput{EndedDate: 20260302})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("FinishBook(no review) LSN delta = %d, want 1", delta)
	}
	if b.ID != book.ID || b.Status != model.StatusFinished || r.Outcome != model.OutcomeFinished {
		t.Fatalf("unexpected finish: %+v %+v", b, r)
	}

	// ChangeEdition without active read writes book only (1 frame).
	lsn = f.st.Stats().LSN
	_ = check(f.s.ChangeEdition(uid, wid, f.print.ID))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("ChangeEdition(no active read) LSN delta = %d, want 1", delta)
	}

	// StartReRead commits book + read (1 opBatch frame).
	lsn = f.st.Stats().LSN
	rr := check(f.s.StartReRead(uid, wid, f.audio.ID, 20260310))(t)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("StartReRead LSN delta = %d, want 1", delta)
	}

	// Invalid FinishBook leaves state unchanged (0 frames).
	lsn = f.st.Stats().LSN
	review := "Nope"
	_, _, err = f.s.FinishBook(uid, wid, service.FinishBookInput{EndedDate: 20260309, ReviewText: &review})
	wantErr(t, err, service.ErrInvalid)
	if delta := f.st.Stats().LSN - lsn; delta != 0 {
		t.Fatalf("invalid FinishBook wrote %d frames, want 0", delta)
	}

	// FinishBook with review text commits book + read + text in 1 atomic opBatch frame (M3).
	lsn = f.st.Stats().LSN
	_, r2, err := f.s.FinishBook(uid, wid, service.FinishBookInput{EndedDate: 20260312, ReviewText: &review})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("FinishBook(with review) LSN delta = %d, want 1", delta)
	}
	if r2.ID != rr.ID || r2.EndedDate != 20260312 {
		t.Fatalf("unexpected reread finish: %+v", r2)
	}
	d := check(f.s.GetBookDetail(uid, wid))(t)
	if d.UserBookText.ReviewText != review {
		t.Fatalf("review text = %q, want %q", d.UserBookText.ReviewText, review)
	}
}

func TestFinishBookAndMarkDNFAtomicM3(t *testing.T) {
	// Exceeds internal/store WAL maxPayload (16 MiB).
	const oversizedPayloadLen = (16 << 20) + 1
	oversized := strings.Repeat("x", oversizedPayloadLen)

	f := newFixture(t)
	uid := f.alice.ID

	// 1. FinishBook with oversized ReviewText fails with 0 WAL writes and zero partial commit.
	_ = check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: f.work.ID, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301,
	}))(t)
	lsn := f.st.Stats().LSN
	_, _, err := f.s.FinishBook(uid, f.work.ID, service.FinishBookInput{
		EndedDate: 20260305, ReviewText: &oversized,
	})
	wantErr(t, err, service.ErrInvalid)
	if delta := f.st.Stats().LSN - lsn; delta != 0 {
		t.Fatalf("oversized FinishBook LSN delta = %d, want 0", delta)
	}
	d := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if d.UserBook.Status != model.StatusReading || len(d.ReadThroughs) != 1 ||
		d.ReadThroughs[0].Outcome != model.OutcomeInProgress || d.ReadThroughs[0].EndedDate != 0 ||
		d.UserBookText.ReviewText != "" {
		t.Fatalf("oversized FinishBook leaked partial state: book=%+v reads=%+v text=%+v",
			d.UserBook, d.ReadThroughs, d.UserBookText)
	}

	// 2. FinishBook with ReviewText happy path commits book + read + text in 1 atomic opBatch frame.
	review := "Worth every page"
	rating := model.Rating(19)
	lsn = f.st.Stats().LSN
	b, r, err := f.s.FinishBook(uid, f.work.ID, service.FinishBookInput{
		EndedDate: 20260306, Rating: &rating, ReviewText: &review,
	})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("FinishBook(with review) LSN delta = %d, want 1", delta)
	}
	if b.Status != model.StatusFinished || b.Rating != rating || r.Outcome != model.OutcomeFinished || r.EndedDate != 20260306 {
		t.Fatalf("unexpected FinishBook result: book=%+v read=%+v", b, r)
	}
	d = check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if d.UserBook.Status != model.StatusFinished || len(d.ReadThroughs) != 1 ||
		d.ReadThroughs[0].Outcome != model.OutcomeFinished || d.ReadThroughs[0].EndedDate != 20260306 ||
		d.UserBookText.ReviewText != review {
		t.Fatalf("unexpected detail after FinishBook: book=%+v reads=%+v text=%+v",
			d.UserBook, d.ReadThroughs, d.UserBookText)
	}

	// 3. FinishBook with ReviewText without prior active read (TBR -> Finished) commits in 1 opBatch frame.
	wTBRFinish := check(f.st.PutWork(model.Work{Key: "tbr-finish", Title: "TBR Finish", Authors: []string{"F"}}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wTBRFinish.ID, Status: model.StatusTBR}))(t)
	tbrReview := "Read in one evening"
	lsn = f.st.Stats().LSN
	bf, rf, err := f.s.FinishBook(uid, wTBRFinish.ID, service.FinishBookInput{
		EndedDate: 20260307, ReviewText: &tbrReview,
	})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("FinishBook(TBR+review) LSN delta = %d, want 1", delta)
	}
	if bf.Status != model.StatusFinished || rf.ID == 0 || rf.Outcome != model.OutcomeFinished {
		t.Fatalf("unexpected FinishBook(TBR+review): book=%+v read=%+v", bf, rf)
	}
	df := check(f.s.GetBookDetail(uid, wTBRFinish.ID))(t)
	if df.UserBook.Status != model.StatusFinished || len(df.ReadThroughs) != 1 ||
		df.ReadThroughs[0].ID != rf.ID || df.UserBookText.ReviewText != tbrReview {
		t.Fatalf("unexpected detail after FinishBook(TBR+review): book=%+v reads=%+v text=%+v",
			df.UserBook, df.ReadThroughs, df.UserBookText)
	}

	// 4. MarkDNF with oversized DNFReason fails with 0 WAL writes and zero partial commit.
	_ = check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: f.sibling.ID, Status: model.StatusReading, StartedDate: 20260301,
	}))(t)
	lsn = f.st.Stats().LSN
	_, _, err = f.s.MarkDNF(uid, f.sibling.ID, service.MarkDNFInput{
		EndedDate: 20260305, DNFPercent: 35, DNFPages: 100, DNFReason: oversized,
	})
	wantErr(t, err, service.ErrInvalid)
	if delta := f.st.Stats().LSN - lsn; delta != 0 {
		t.Fatalf("oversized MarkDNF LSN delta = %d, want 0", delta)
	}
	d = check(f.s.GetBookDetail(uid, f.sibling.ID))(t)
	if d.UserBook.Status != model.StatusReading || len(d.ReadThroughs) != 1 ||
		d.ReadThroughs[0].Outcome != model.OutcomeInProgress || d.ReadThroughs[0].EndedDate != 0 ||
		d.ReadThroughs[0].DNFPercent != 0 || d.ReadThroughs[0].DNFPages != 0 ||
		d.ReadThroughs[0].DNFReason != "" {
		t.Fatalf("oversized MarkDNF leaked partial state: book=%+v reads=%+v", d.UserBook, d.ReadThroughs)
	}

	// 5. MarkDNF with DNFReason happy path (existing active read) commits in 1 atomic opBatch frame.
	lsn = f.st.Stats().LSN
	bd, rd, err := f.s.MarkDNF(uid, f.sibling.ID, service.MarkDNFInput{
		EndedDate: 20260308, DNFPercent: 35, DNFPages: 100, DNFReason: "Lost momentum",
	})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("MarkDNF(active read+reason) LSN delta = %d, want 1", delta)
	}
	if bd.Status != model.StatusDNF || rd.Outcome != model.OutcomeDNF ||
		rd.DNFPercent != 35 || rd.DNFPages != 100 || rd.EndedDate != 20260308 {
		t.Fatalf("unexpected MarkDNF result: book=%+v read=%+v", bd, rd)
	}
	d = check(f.s.GetBookDetail(uid, f.sibling.ID))(t)
	if d.UserBook.Status != model.StatusDNF || len(d.ReadThroughs) != 1 ||
		d.ReadThroughs[0].Outcome != model.OutcomeDNF || d.ReadThroughs[0].DNFPercent != 35 ||
		d.ReadThroughs[0].DNFPages != 100 || d.ReadThroughs[0].DNFReason != "Lost momentum" {
		t.Fatalf("unexpected detail after MarkDNF(active read): book=%+v reads=%+v", d.UserBook, d.ReadThroughs)
	}

	// 6. MarkDNF with DNFReason happy path (no prior active read) creates read + links reason in 1 opBatch frame.
	wTBRDNF := check(f.st.PutWork(model.Work{Key: "tbr-dnf", Title: "TBR DNF", Authors: []string{"D"}}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wTBRDNF.ID, Status: model.StatusTBR}))(t)
	lsn = f.st.Stats().LSN
	bd2, rd2, err := f.s.MarkDNF(uid, wTBRDNF.ID, service.MarkDNFInput{
		EndedDate: 20260309, DNFPercent: 12, DNFPages: 30, DNFReason: "Not for me",
	})
	wantErr(t, err, nil)
	if delta := f.st.Stats().LSN - lsn; delta != 1 {
		t.Fatalf("MarkDNF(no prior read+reason) LSN delta = %d, want 1", delta)
	}
	if bd2.Status != model.StatusDNF || rd2.ID == 0 || rd2.Outcome != model.OutcomeDNF ||
		rd2.DNFPercent != 12 || rd2.DNFPages != 30 || rd2.EndedDate != 20260309 {
		t.Fatalf("unexpected MarkDNF(no prior read) result: book=%+v read=%+v", bd2, rd2)
	}
	d2 := check(f.s.GetBookDetail(uid, wTBRDNF.ID))(t)
	if d2.UserBook.Status != model.StatusDNF || len(d2.ReadThroughs) != 1 ||
		d2.ReadThroughs[0].ID != rd2.ID || d2.ReadThroughs[0].Outcome != model.OutcomeDNF ||
		d2.ReadThroughs[0].DNFPercent != 12 || d2.ReadThroughs[0].DNFPages != 30 ||
		d2.ReadThroughs[0].DNFReason != "Not for me" {
		t.Fatalf("unexpected detail after MarkDNF(no prior read): book=%+v reads=%+v", d2.UserBook, d2.ReadThroughs)
	}
}

func TestBatchCommitDurabilityAndReopen(t *testing.T) {
	dir := t.TempDir()
	now := testNow
	st := check(store.Open(dir, store.Options{}))(t)
	s := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2, SessionTTL: time.Hour})
	u := check(s.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.com", Password: password}))(t)
	w := check(st.PutWork(model.Work{Key: "durability", Title: "Durable Book", Authors: []string{"Auth"}, MedianPages: 100}))(t)
	ed := check(st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatPaperback, PageCount: 100}))(t)

	_ = check(s.AddBook(u.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusTBR}))(t)
	_ = check(s.LogProgress(u.ID, w.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 100, Note: "all done"}))(t)
	_ = check(s.RateAndReview(u.ID, w.ID, service.RateReviewInput{Rating: 20, ReviewText: "Five stars", PrivateNotes: "Fav"}))(t)
	wantErr(t, st.Close(), nil)

	st2 := check(store.Open(dir, store.Options{}))(t)
	t.Cleanup(func() { wantErr(t, st2.Close(), nil) })
	s2 := service.New(st2, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2, SessionTTL: time.Hour})
	d := check(s2.GetBookDetail(u.ID, w.ID))(t)
	if !d.HasUserBook || d.UserBook.Status != model.StatusFinished || d.UserBook.Rating != 20 ||
		d.UserBookText.ReviewText != "Five stars" || d.UserBookText.PrivateNotes != "Fav" ||
		len(d.ReadThroughs) != 1 || d.ReadThroughs[0].Outcome != model.OutcomeFinished ||
		len(d.ReadThroughs[0].ProgressLogs) != 1 || d.ReadThroughs[0].ProgressLogs[0].Note != "all done" {
		t.Fatalf("reopened state mismatch: %+v", d)
	}
}

func TestConcurrentUsers512LockStripes(t *testing.T) {
	f := newFixture(t)
	pagedEd := check(f.st.PutEdition(model.Edition{
		WorkID: f.work.ID, Title: "Paged 100", Format: model.FormatPaperback, PageCount: 100,
	}))(t)

	const numUsers = 128
	userIDs := make([]uint32, numUsers)
	for i := range numUsers {
		u := check(f.st.CreateUser(model.User{
			Key:    fmt.Sprintf("user_%d", i),
			Handle: fmt.Sprintf("user_%d", i),
			Email:  fmt.Sprintf("u%d@example.com", i),
		}))(t)
		userIDs[i] = u.ID
	}

	var wg sync.WaitGroup
	errs := make(chan error, numUsers*2)
	for _, uid := range userIDs {
		wg.Add(1)
		go func(uid uint32) {
			defer wg.Done()
			if _, err := f.s.AddBook(uid, service.AddBookInput{
				WorkID: f.work.ID, EditionID: pagedEd.ID, Status: model.StatusTBR,
			}); err != nil {
				errs <- err
				return
			}
			if _, err := f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
				Unit: model.UnitPages, Value: 50, Note: "mid",
			}); err != nil {
				errs <- err
				return
			}
			if _, err := f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{
				Unit: model.UnitPages, Value: 100, Note: "done",
			}); err != nil {
				errs <- err
				return
			}
			if _, err := f.s.RateAndReview(uid, f.work.ID, service.RateReviewInput{
				Rating: 15, ReviewText: "Solid",
			}); err != nil {
				errs <- err
				return
			}
			if _, err := f.s.StartReRead(uid, f.work.ID, f.audio.ID, 20260303); err != nil {
				errs <- err
				return
			}
			if _, err := f.s.ChangeEdition(uid, f.work.ID, pagedEd.ID); err != nil {
				errs <- err
				return
			}
			if _, _, err := f.s.FinishBook(uid, f.work.ID, service.FinishBookInput{EndedDate: 20260304}); err != nil {
				errs <- err
				return
			}
		}(uid)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for _, uid := range userIDs {
		d := check(f.s.GetBookDetail(uid, f.work.ID))(t)
		if !d.HasUserBook || d.UserBook.Status != model.StatusFinished || d.UserBook.Rating != 15 ||
			d.UserBookText.ReviewText != "Solid" || len(d.ReadThroughs) != 2 ||
			d.ReadThroughs[0].Outcome != model.OutcomeFinished || len(d.ReadThroughs[0].ProgressLogs) != 2 ||
			d.ReadThroughs[0].ProgressLogs[0].Note != "mid" || d.ReadThroughs[0].ProgressLogs[1].Note != "done" ||
			d.ReadThroughs[1].Outcome != model.OutcomeFinished || d.ReadThroughs[1].EditionID != pagedEd.ID {
			t.Fatalf("user %d inconsistent state: %+v", uid, d)
		}
	}
}
