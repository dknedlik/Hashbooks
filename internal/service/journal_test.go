package service_test

import (
	"slices"
	"sync"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestGetJournalIndexAnnualMonthlyAndBCE(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// Validation errors.
	for _, tc := range [][2]int{{-1, 0}, {10000, 0}, {0, 1}, {2026, -1}, {2026, 13}} {
		_, err := f.s.GetJournal(uid, tc[0], tc[1])
		wantErr(t, err, service.ErrInvalid)
	}
	_, err := f.s.GetJournal(99999, 0, 0)
	wantErr(t, err, service.ErrNotFound)

	// Goals add an available year even with no reads.
	wantErr(t, f.s.UpdateGoals(uid, []model.YearlyGoal{{Year: 2026, Books: 5, Pages: 1000}, {Year: 2024, Books: 2}}), nil)

	addWork := func(key, title string, authors []string, year int16, pages, audioSecs uint32) (model.Work, model.Edition) {
		w := check(f.st.PutWork(model.Work{Key: key, Title: title, Authors: authors, Year: year, MedianPages: pages}))(t)
		ed := check(f.st.PutEdition(model.Edition{WorkID: w.ID, Title: title, Format: model.FormatHardcover, PageCount: pages, AudioSeconds: audioSecs, OpenLibraryCoverID: 12345}))(t)
		return w, ed
	}

	wOld, edOld := addWork("j-old", "Ancient Epic", []string{"Homer"}, -800, 400, 0)
	wMin, edMin := addWork("j-min", "Prehistoric Record", []string{"Anon"}, -32768, 100, 0)
	wUnk, edUnk := addWork("j-unk", "Undated Work", []string{"Jane Doe"}, 0, 250, 0)
	wMod, edMod := addWork("j-mod", "Modern Novel", []string{"Homer", "Jane Doe"}, 2020, 600, 3600)
	w2025, ed2025 := addWork("j-25", "Prior Year Book", []string{"Prior Author"}, 1999, 300, 0)
	wDNF, edDNF := addWork("j-dnf", "DNF Audio", []string{"Audio Author"}, 2021, 0, 7200)
	wPaused, edPaused := addWork("j-paused", "Paused Book", []string{"Wait Author"}, 2022, 200, 0)
	wBob, edBob := addWork("j-bob", "Bob Secret", []string{"Bob Author"}, 2025, 999, 0)

	// 2025 read.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2025.ID, EditionID: ed2025.ID, Status: model.StatusReading, StartedDate: 20251220}))(t)
	_ = check(f.s.UpdateStatus(uid, w2025.ID, model.StatusFinished, ed2025.ID, 20251231))(t)
	_ = check(f.s.RateAndReview(uid, w2025.ID, service.RateReviewInput{Rating: 16}))(t)

	// 2026 reads: Jan (wOld), Feb (wMin, wUnk), Mar (wMod), plus DNF in Feb.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wOld.ID, EditionID: edOld.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_ = check(f.s.UpdateStatus(uid, wOld.ID, model.StatusFinished, edOld.ID, 20260110))(t) // 10 days inclusive
	_ = check(f.s.RateAndReview(uid, wOld.ID, service.RateReviewInput{Rating: 20}))(t)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wMin.ID, EditionID: edMin.ID, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.UpdateStatus(uid, wMin.ID, model.StatusFinished, edMin.ID, 20260201))(t) // 1 day inclusive

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wUnk.ID, EditionID: edUnk.ID, Status: model.StatusReading, StartedDate: 20260210}))(t)
	_ = check(f.s.UpdateStatus(uid, wUnk.ID, model.StatusFinished, edUnk.ID, 20260215))(t) // 6 days inclusive
	_ = check(f.s.RateAndReview(uid, wUnk.ID, service.RateReviewInput{Rating: 12}))(t)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wMod.ID, EditionID: edMod.ID, Status: model.StatusReading, StartedDate: 20260220}))(t)
	_ = check(f.s.UpdateStatus(uid, wMod.ID, model.StatusFinished, edMod.ID, 20260302))(t) // 11 days inclusive
	_ = check(f.s.RateAndReview(uid, wMod.ID, service.RateReviewInput{Rating: 20}))(t)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wDNF.ID, EditionID: edDNF.ID, Status: model.StatusReading, StartedDate: 20260205}))(t)
	_, _, err = f.s.MarkDNF(uid, wDNF.ID, service.MarkDNFInput{EditionID: edDNF.ID, EndedDate: 20260212, DNFPercent: 25})
	wantErr(t, err, nil)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wPaused.ID, EditionID: edPaused.ID, Status: model.StatusPaused}))(t)

	// Bob's book must never appear in Alice's journal.
	_ = check(f.s.AddBook(f.bob.ID, service.AddBookInput{WorkID: wBob.ID, EditionID: edBob.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_ = check(f.s.UpdateStatus(f.bob.ID, wBob.ID, model.StatusFinished, edBob.ID, 20260105))(t)

	// Index mode (year == 0).
	idx := check(f.s.GetJournal(uid, 0, 0))(t)
	if !slices.Equal(idx.AvailableYears, []int{2026, 2025, 2024}) {
		t.Fatalf("AvailableYears = %v, want [2026 2025 2024]", idx.AvailableYears)
	}
	if idx.PausedCount != 1 || len(idx.Years) != 3 {
		t.Fatalf("idx = %+v", idx)
	}
	y2026 := idx.Years[0]
	if y2026.Year != 2026 || y2026.BooksFinished != 4 || y2026.DNFCount != 1 || y2026.Pages != 1350 || y2026.AudioMinutes != 90 || y2026.RatedCount != 3 {
		t.Fatalf("index 2026 = %+v", y2026)
	}
	if idx.Years[1].Year != 2025 || idx.Years[1].BooksFinished != 1 || idx.Years[1].Pages != 300 || idx.Years[1].AverageRating != 4.0 {
		t.Fatalf("index 2025 = %+v", idx.Years[1])
	}
	if idx.Years[2].Year != 2024 || idx.Years[2].BooksFinished != 0 {
		t.Fatalf("index 2024 = %+v", idx.Years[2])
	}

	// Annual wrap (2026).
	ann := check(f.s.GetJournal(uid, 2026, 0))(t)
	if ann.Year != 2026 || ann.Month != 0 || ann.BooksFinished != 4 || ann.DNFCount != 1 || ann.PausedCount != 1 {
		t.Fatalf("annual counts = %+v", ann)
	}
	if ann.Pages != 1350 || ann.AudioMinutes != 90 || len(ann.Days) != 365 {
		t.Fatalf("annual totals pages=%d audio=%d days=%d", ann.Pages, ann.AudioMinutes, len(ann.Days))
	}
	if ann.FinishedBooks[0].WorkID != wOld.ID || ann.FinishedBooks[1].WorkID != wMin.ID ||
		ann.FinishedBooks[2].WorkID != wUnk.ID || ann.FinishedBooks[3].WorkID != wMod.ID {
		t.Fatalf("FinishedBooks order = %+v", ann.FinishedBooks)
	}
	if ann.FinishedBooks[0].OpenLibraryCoverID != 12345 {
		t.Fatalf("expected cover ID copied, got %+v", ann.FinishedBooks[0])
	}
	if ann.LongestBook == nil || ann.LongestBook.WorkID != wMod.ID {
		t.Fatalf("LongestBook = %+v, want %d", ann.LongestBook, wMod.ID)
	}
	if ann.HighestRated == nil || ann.HighestRated.WorkID != wMod.ID || ann.HighestRated.Rating != 20 {
		t.Fatalf("HighestRated = %+v, want %d", ann.HighestRated, wMod.ID)
	}
	wantAvgDays := float64(10+1+6+11) / 4
	if ann.AvgDaysToFinish != wantAvgDays {
		t.Fatalf("AvgDaysToFinish = %v, want %v", ann.AvgDaysToFinish, wantAvgDays)
	}
	if len(ann.MostReadAuthors) < 2 || ann.MostReadAuthors[0].Name != "Homer" || ann.MostReadAuthors[0].Count != 2 ||
		ann.MostReadAuthors[1].Name != "Jane Doe" || ann.MostReadAuthors[1].Count != 2 {
		t.Fatalf("MostReadAuthors = %+v", ann.MostReadAuthors)
	}
	wantCenturies := []service.JournalCenturyStat{
		{Century: -328, Label: "328th century BCE", Count: 1},
		{Century: -8, Label: "8th century BCE", Count: 1},
		{Century: 21, Label: "21st century", Count: 1},
	}
	if !slices.Equal(ann.PubCenturies, wantCenturies) {
		t.Fatalf("PubCenturies = %+v, want %+v", ann.PubCenturies, wantCenturies)
	}
	if ann.GoalProgress == nil || ann.GoalProgress.Target.Books != 5 || ann.GoalProgress.BooksFinished != 4 {
		t.Fatalf("GoalProgress = %+v", ann.GoalProgress)
	}

	// Monthly wrap (Feb 2026: 28 days, 2 finished: wMin + wUnk, 1 DNF: wDNF at 25% of 120m = 30m).
	feb := check(f.s.GetJournal(uid, 2026, 2))(t)
	if feb.Year != 2026 || feb.Month != 2 || len(feb.Days) != 28 || feb.GoalProgress != nil {
		t.Fatalf("feb meta = year=%d month=%d days=%d goal=%+v", feb.Year, feb.Month, len(feb.Days), feb.GoalProgress)
	}
	if feb.BooksFinished != 2 || feb.DNFCount != 1 || feb.Pages != 350 || feb.AudioMinutes != 30 {
		t.Fatalf("feb totals = %+v", feb)
	}

	// Leap year Feb 2024 has 29 days.
	feb24 := check(f.s.GetJournal(uid, 2024, 2))(t)
	if len(feb24.Days) != 29 || feb24.BooksFinished != 0 {
		t.Fatalf("feb24 days = %d, finished = %d", len(feb24.Days), feb24.BooksFinished)
	}
}

func TestStatsDNFAudioScalingAndCounts(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	wAudio := check(f.st.PutWork(model.Work{Key: "dnf-a", Title: "Audio Only"}))(t)
	edAudio := check(f.st.PutEdition(model.Edition{WorkID: wAudio.ID, Format: model.FormatAudiobook, AudioSeconds: 7200}))(t) // 120 min

	wDual := check(f.st.PutWork(model.Work{Key: "dnf-d", Title: "Dual Edition", MedianPages: 400}))(t)
	edDual := check(f.st.PutEdition(model.Edition{WorkID: wDual.ID, Format: model.FormatHardcover, PageCount: 400, AudioSeconds: 7200}))(t)

	wZero := check(f.st.PutWork(model.Work{Key: "dnf-z", Title: "Zero Pct Audio"}))(t)
	edZero := check(f.st.PutEdition(model.Edition{WorkID: wZero.ID, Format: model.FormatAudiobook, AudioSeconds: 3600}))(t)

	wTBR := check(f.st.PutWork(model.Work{Key: "cnt-tbr", Title: "TBR"}))(t)
	wRead := check(f.st.PutWork(model.Work{Key: "cnt-read", Title: "Reading"}))(t)
	wPause := check(f.st.PutWork(model.Work{Key: "cnt-pause", Title: "Paused"}))(t)
	wFin := check(f.st.PutWork(model.Work{Key: "cnt-fin", Title: "Finished", MedianPages: 200}))(t)
	edFin := check(f.st.PutEdition(model.Edition{WorkID: wFin.ID, Format: model.FormatPaperback, PageCount: 200}))(t)

	// DNF audiobook at 25% (no progress logs) -> 30 min (NOT 120 min).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wAudio.ID, EditionID: edAudio.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_, _, err := f.s.MarkDNF(uid, wAudio.ID, service.MarkDNFInput{EditionID: edAudio.ID, EndedDate: 20260105, DNFPercent: 25})
	wantErr(t, err, nil)

	// DNF dual edition by DNFPages (100/400 = 25%) -> 100 pages and 30 min (NOT 120 min).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wDual.ID, EditionID: edDual.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_, _, err = f.s.MarkDNF(uid, wDual.ID, service.MarkDNFInput{EditionID: edDual.ID, EndedDate: 20260106, DNFPages: 100})
	wantErr(t, err, nil)

	// DNF audiobook at 0% -> 0 min.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wZero.ID, EditionID: edZero.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_, _, err = f.s.MarkDNF(uid, wZero.ID, service.MarkDNFInput{EditionID: edZero.ID, EndedDate: 20260107, DNFPercent: 0})
	wantErr(t, err, nil)

	// Status & ownership snapshot counts + AvgDaysToFinish.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wTBR.ID, Status: model.StatusTBR, OwnedFormats: model.OwnEbook}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wRead.ID, Status: model.StatusReading, StartedDate: 20260201}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wPause.ID, Status: model.StatusPaused, OwnedFormats: model.OwnPaperback}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wFin.ID, EditionID: edFin.ID, Status: model.StatusReading, StartedDate: 20260210}))(t)
	_ = check(f.s.UpdateStatus(uid, wFin.ID, model.StatusFinished, edFin.ID, 20260214))(t) // 5 days inclusive

	stats := check(f.s.GetStats(uid, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	if stats.AudioMinutes != 60 {
		t.Fatalf("AudioMinutes = %d, want 60 (30 + 30 + 0)", stats.AudioMinutes)
	}
	if stats.Pages != 300 {
		t.Fatalf("Pages = %d, want 300 (100 DNF + 200 finished)", stats.Pages)
	}
	// Year: 2026 excludes TBR/Paused books with no 2026 read-through activity.
	if stats.TBRCount != 0 || stats.ReadingCount != 1 || stats.PausedCount != 0 || stats.DNFCount != 3 || stats.OwnedCount != 0 {
		t.Fatalf("2026 status counts = TBR:%d Reading:%d Paused:%d DNF:%d Owned:%d", stats.TBRCount, stats.ReadingCount, stats.PausedCount, stats.DNFCount, stats.OwnedCount)
	}
	if stats.AvgDaysToFinish != 5 {
		t.Fatalf("AvgDaysToFinish = %v, want 5", stats.AvgDaysToFinish)
	}

	// Year: 0 includes all matching books regardless of read-through year.
	allStats := check(f.s.GetStats(uid, service.StatsFilter{Year: 0, ShelfSlot: -1}))(t)
	if allStats.TBRCount != 1 || allStats.ReadingCount != 1 || allStats.PausedCount != 1 || allStats.DNFCount != 3 || allStats.OwnedCount != 2 {
		t.Fatalf("all-years status counts = TBR:%d Reading:%d Paused:%d DNF:%d Owned:%d", allStats.TBRCount, allStats.ReadingCount, allStats.PausedCount, allStats.DNFCount, allStats.OwnedCount)
	}

	// Year: 2020 excludes 2026-only books from status and ownership counts.
	stats2020 := check(f.s.GetStats(uid, service.StatsFilter{Year: 2020, ShelfSlot: -1}))(t)
	if stats2020.TBRCount != 0 || stats2020.ReadingCount != 0 || stats2020.PausedCount != 0 || stats2020.DNFCount != 0 || stats2020.OwnedCount != 0 {
		t.Fatalf("2020 status counts = TBR:%d Reading:%d Paused:%d DNF:%d Owned:%d, want all 0", stats2020.TBRCount, stats2020.ReadingCount, stats2020.PausedCount, stats2020.DNFCount, stats2020.OwnedCount)
	}
}

func TestGetBookDetailOverlapsAndCurrentEdition(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	// f.now is 2026-03-02.
	edWithContrib := check(f.st.PutEdition(model.Edition{
		WorkID: f.work.ID, Title: "Annotated", Format: model.FormatHardcover,
		Contributors: []model.Contributor{{Name: "Jane Translator", Role: "Translator"}},
	}))(t)

	wOverlapClosed := check(f.st.PutWork(model.Work{Key: "ov-closed", Title: "Closed Overlap"}))(t)
	edClosed := check(f.st.PutEdition(model.Edition{WorkID: wOverlapClosed.ID, Format: model.FormatPaperback}))(t)
	wOverlapOpen := check(f.st.PutWork(model.Work{Key: "ov-open", Title: "Open Overlap"}))(t)
	wNoOverlap := check(f.st.PutWork(model.Work{Key: "ov-none", Title: "No Overlap"}))(t)
	wUndated := check(f.st.PutWork(model.Work{Key: "ov-undated", Title: "Undated Finish"}))(t)

	// Main book: finished read 2026-01-10..2026-01-20, plus ongoing read 2026-02-20..open (today 2026-03-02).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.work.ID, EditionID: edWithContrib.ID, Status: model.StatusReading, StartedDate: 20260110}))(t)
	_ = check(f.s.UpdateStatus(uid, f.work.ID, model.StatusFinished, edWithContrib.ID, 20260120))(t)
	_ = check(f.s.StartReRead(uid, f.work.ID, edWithContrib.ID, 20260220))(t)

	// Closed overlap with first read AND re-read (should be deduplicated to 1 entry).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wOverlapClosed.ID, EditionID: edClosed.ID, Status: model.StatusReading, StartedDate: 20260115}))(t)
	_ = check(f.s.UpdateStatus(uid, wOverlapClosed.ID, model.StatusFinished, edClosed.ID, 20260125))(t)
	_ = check(f.s.StartReRead(uid, wOverlapClosed.ID, edClosed.ID, 20260225))(t)
	_ = check(f.s.UpdateStatus(uid, wOverlapClosed.ID, model.StatusFinished, edClosed.ID, 20260228))(t)

	// Open/ongoing overlap with ongoing re-read.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wOverlapOpen.ID, Status: model.StatusReading, StartedDate: 20260222}))(t)

	// Non-overlapping read in early Jan.
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wNoOverlap.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	_ = check(f.s.UpdateStatus(uid, wNoOverlap.ID, model.StatusFinished, 0, 20260105))(t)

	// Undated finish (should be ignored).
	bUndated := check(f.s.AddBook(uid, service.AddBookInput{WorkID: wUndated.ID, Status: model.StatusFinished}))(t)
	_ = check(f.st.PutReadThrough(uid, model.ReadThrough{UserBookID: bUndated.ID, WorkID: wUndated.ID, Outcome: model.OutcomeFinished}))(t)

	// Bob's concurrent read must NOT leak.
	_ = check(f.s.AddBook(f.bob.ID, service.AddBookInput{WorkID: wNoOverlap.ID, Status: model.StatusReading, StartedDate: 20260220}))(t)

	detail := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if detail.CurrentEdition.ID != edWithContrib.ID || len(detail.CurrentEdition.Contributors) != 1 ||
		detail.CurrentEdition.Contributors[0].Name != "Jane Translator" {
		t.Fatalf("CurrentEdition = %+v", detail.CurrentEdition)
	}
	if len(detail.OverlappingReads) != 2 {
		t.Fatalf("OverlappingReads = %+v, want 2 deduplicated entries", detail.OverlappingReads)
	}
	// Sorted by OverlapStart descending: 20260225 (wOverlapClosed) then 20260222 (wOverlapOpen, Ongoing=true).
	if detail.OverlappingReads[0].WorkID != wOverlapClosed.ID || detail.OverlappingReads[0].OverlapStart != 20260225 ||
		detail.OverlappingReads[0].OverlapEnd != 20260228 || detail.OverlappingReads[0].Ongoing {
		t.Fatalf("OverlappingReads[0] = %+v", detail.OverlappingReads[0])
	}
	if detail.OverlappingReads[1].WorkID != wOverlapOpen.ID || detail.OverlappingReads[1].OverlapStart != 20260222 ||
		detail.OverlappingReads[1].OverlapEnd != 20260302 || !detail.OverlappingReads[1].Ongoing {
		t.Fatalf("OverlappingReads[1] = %+v", detail.OverlappingReads[1])
	}
}

func TestUpdateBookPatchCharTraitsAndUpdateGoals(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID

	// UpdateGoals preserves Handle, DisplayName, Email.
	origUser := check(f.s.UpdateProfile(uid, service.UpdateProfileInput{
		Handle: "alice", DisplayName: "Alice Reader", Email: "alice@example.com",
	}))(t)
	wantErr(t, f.s.UpdateGoals(uid, []model.YearlyGoal{{Year: 2026, Books: 12}, {Year: 2026, Books: 10}}), service.ErrInvalid)
	wantErr(t, f.s.UpdateGoals(99999, []model.YearlyGoal{{Year: 2026, Books: 12}}), service.ErrNotFound)
	wantErr(t, f.s.UpdateGoals(uid, []model.YearlyGoal{{Year: 2026, Books: 24, Pages: 5000}}), nil)
	gotUser, ok := f.st.GetUser(uid)
	if !ok || gotUser.Handle != origUser.Handle || gotUser.DisplayName != "Alice Reader" ||
		gotUser.Email != origUser.Email || len(gotUser.YearlyGoals) != 1 || gotUser.YearlyGoals[0].Books != 24 {
		t.Fatalf("UpdateGoals corrupted profile: %+v", gotUser)
	}

	// UpdateBook returns ErrNotFound if not in library.
	stReading := model.StatusReading
	_, err := f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stReading})
	wantErr(t, err, service.ErrNotFound)

	// Setup book with shelf, owned format, rating, review.
	_ = check(f.s.CreateShelf(uid, "Favs"))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusTBR, Shelves: 1, OwnedFormats: model.OwnHardcover}))(t)
	traits := model.CharTraits(0).Set(model.TraitDiverse, model.TriYes)
	rating := model.Rating(18)
	review := "great"
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{
		Rating: &rating, ReviewText: &review, CharTraits: &traits,
	}))(t)

	// Non-destructive UpdateBook: change status to Reading + switch edition + start date; preserve shelf, owned, rating, review, char_traits.
	newEd := f.audio.ID
	start := model.Date(20260201)
	updated := check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{
		Status: &stReading, EditionID: &newEd, StartedDate: &start,
	}))(t)
	if updated.Status != model.StatusReading || updated.EditionID != newEd ||
		updated.Shelves != 1 || updated.OwnedFormats != model.OwnHardcover ||
		updated.Rating != 18 || updated.CharTraits != traits {
		t.Fatalf("UpdateBook overwrote fields: %+v", updated)
	}
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBookText.ReviewText != "great" || len(detail.ReadThroughs) != 1 ||
		detail.ReadThroughs[0].StartedDate != start || detail.ReadThroughs[0].EditionID != newEd {
		t.Fatalf("detail after UpdateBook = %+v", detail)
	}

	// Atomic DNF transition via UpdateBook with reason, percent, private note.
	stDNF := model.StatusDNF
	pct := uint8(40)
	reason := "slow middle"
	priv := "retry later"
	ended := model.Date(20260215)
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{
		Status: &stDNF, EndedDate: &ended, DNFPercent: &pct, DNFReason: &reason, PrivateNotes: &priv,
	}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.Status != model.StatusDNF || detail.UserBookText.PrivateNotes != priv ||
		detail.UserBookText.ReviewText != "great" || detail.ReadThroughs[0].DNFReason != reason ||
		detail.ReadThroughs[0].DNFPercent != 40 || detail.ReadThroughs[0].EndedDate != ended {
		t.Fatalf("detail after atomic DNF UpdateBook = %+v", detail)
	}
}

func TestUpdateBookRepeatedTerminalStatusNoDuplicateReads(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusTBR}))(t)

	stFinished := model.StatusFinished
	stDNF := model.StatusDNF
	rating := model.Rating(16)
	reason := "still slow"
	pct := uint8(50)

	// TBR -> Finished creates one read-through.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stFinished}))(t)
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].Outcome != model.OutcomeFinished {
		t.Fatalf("after TBR->Finished read-throughs = %+v", detail.ReadThroughs)
	}
	firstRead := detail.ReadThroughs[0]

	// Repeated Finished with no dates does not duplicate read-throughs or inflate stats/journal.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stFinished}))(t)
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stFinished, Rating: &rating}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].ID != firstRead.ID ||
		detail.ReadThroughs[0].EndedDate != firstRead.EndedDate || detail.UserBook.Rating != rating {
		t.Fatalf("after repeated Finished detail = %+v", detail)
	}
	stats := check(f.s.GetStats(uid, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	journal := check(f.s.GetJournal(uid, 2026, 0))(t)
	if stats.BooksFinished != 1 || journal.BooksFinished != 1 {
		t.Fatalf("finished counts after repeated Finished: stats=%d journal=%d, want 1/1", stats.BooksFinished, journal.BooksFinished)
	}

	// Explicit dates on Finished->Finished record a new read-through.
	s2, e2 := model.Date(20260110), model.Date(20260120)
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stFinished, StartedDate: &s2, EndedDate: &e2}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 2 {
		t.Fatalf("after explicit-date Finished->Finished len = %d, want 2", len(detail.ReadThroughs))
	}

	// Finished -> DNF transitions into DNF with a new read-through.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stDNF}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 3 || detail.UserBook.Status != model.StatusDNF {
		t.Fatalf("after Finished->DNF detail = %+v", detail)
	}

	// Repeated DNF with no dates does not duplicate read-throughs or inflate journal DNF count.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stDNF}))(t)
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stDNF, Rating: &rating}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 3 {
		t.Fatalf("after repeated DNF len = %d, want 3", len(detail.ReadThroughs))
	}
	journal = check(f.s.GetJournal(uid, 2026, 0))(t)
	if journal.DNFCount != 1 {
		t.Fatalf("journal DNFCount after repeated DNF = %d, want 1", journal.DNFCount)
	}

	// DNF-only fields on repeated DNF without dates reject with ErrInvalid instead of fabricating a read-through.
	_, err := f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stDNF, DNFReason: &reason})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stDNF, DNFPercent: &pct})
	wantErr(t, err, service.ErrInvalid)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 3 {
		t.Fatalf("after rejected repeated DNF fields len = %d, want 3", len(detail.ReadThroughs))
	}

	// DNF -> Finished transitions back to Finished with a new read-through.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{Status: &stFinished}))(t)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if len(detail.ReadThroughs) != 4 || detail.UserBook.Status != model.StatusFinished {
		t.Fatalf("after DNF->Finished detail = %+v", detail)
	}
}

func TestCharTraitPatchLockedMergeAndValidation(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusTBR}))(t)

	yes, no, comp, unset, invalid := model.TriYes, model.TriNo, model.TriComplicated, model.TriUnset, model.TriState(4)

	// Invalid TriState rejects with ErrInvalid without mutating state.
	_, err := f.s.UpdateBook(uid, wid, service.UpdateBookInput{CharTraitPatch: &service.CharTraitPatch{StrongDev: &invalid}})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{CharTraitPatch: &service.CharTraitPatch{Flawed: &invalid}})
	wantErr(t, err, service.ErrInvalid)

	// Empty patch is a no-op.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{CharTraitPatch: &service.CharTraitPatch{}}))(t)

	// Partial updates preserve untouched traits and explicitly clear via TriUnset.
	b := check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{
		CharTraitPatch: &service.CharTraitPatch{StrongDev: &yes, Diverse: &comp},
	}))(t)
	if b.CharTraits.Get(model.TraitStrongDev) != yes || b.CharTraits.Get(model.TraitDiverse) != comp ||
		b.CharTraits.Get(model.TraitLoveable) != unset || b.CharTraits.Get(model.TraitFlawed) != unset {
		t.Fatalf("after first patch traits = %v", b.CharTraits)
	}

	b = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{
		CharTraitPatch: &service.CharTraitPatch{StrongDev: &unset, Loveable: &no, Flawed: &yes},
	}))(t)
	if b.CharTraits.Get(model.TraitStrongDev) != unset || b.CharTraits.Get(model.TraitDiverse) != comp ||
		b.CharTraits.Get(model.TraitLoveable) != no || b.CharTraits.Get(model.TraitFlawed) != yes {
		t.Fatalf("after second patch traits = %v", b.CharTraits)
	}

	// Concurrent partial patches under per-user lock must not clobber each other.
	_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{
		CharTraitPatch: &service.CharTraitPatch{StrongDev: &unset, Loveable: &unset, Diverse: &unset, Flawed: &unset},
	}))(t)
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{CharTraitPatch: &service.CharTraitPatch{StrongDev: &yes}}))(t)
	}()
	go func() {
		defer wg.Done()
		_ = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{CharTraitPatch: &service.CharTraitPatch{Loveable: &no}}))(t)
	}()
	go func() {
		defer wg.Done()
		_ = check(f.s.UpdateBook(uid, wid, service.UpdateBookInput{CharTraitPatch: &service.CharTraitPatch{Diverse: &comp}}))(t)
	}()
	go func() {
		defer wg.Done()
		_ = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{CharTraitPatch: &service.CharTraitPatch{Flawed: &yes}}))(t)
	}()
	wg.Wait()
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.CharTraits.Get(model.TraitStrongDev) != yes ||
		detail.UserBook.CharTraits.Get(model.TraitLoveable) != no ||
		detail.UserBook.CharTraits.Get(model.TraitDiverse) != comp ||
		detail.UserBook.CharTraits.Get(model.TraitFlawed) != yes {
		t.Fatalf("after concurrent patches traits = %v", detail.UserBook.CharTraits)
	}
}
