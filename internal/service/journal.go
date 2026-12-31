package service

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// JournalYearSummary is a compact per-year entry returned in the journal index (year == 0).
type JournalYearSummary struct {
	Year          int
	BooksFinished uint32
	DNFCount      uint32
	SoftDNFCount  uint32
	HardDNFCount  uint32
	Pages         uint64
	AudioMinutes  uint64
	AverageRating float64
	RatedCount    uint32
}

// JournalBook represents one finished read-through in an annual or monthly wrap.
type JournalBook struct {
	WorkID             uint32
	EditionID          uint32
	ReadThroughID      uint32
	Title              string
	Authors            []string
	WorkYear           int16
	CoverSHA256        [32]byte
	OpenLibraryCoverID uint32
	Format             model.Format
	Rating             model.Rating
	Pages              uint64
	AudioMinutes       uint64
	StartedDate        model.Date
	EndedDate          model.Date
	DaysToFinish       int
}

// JournalAuthorStat tracks how many finished reads in the period belong to an author.
type JournalAuthorStat struct {
	Name  string
	Count uint32
}

// JournalCenturyStat counts unique finished books in the period by original publication century.
type JournalCenturyStat struct {
	Century int    // Negative for BC (e.g. -5 = 5th century BC), positive for AD.
	Label   string // e.g. "20th century", "5th century BC"
	Count   uint32
}

// JournalView holds either the index of available reading years (Year == 0)
// or a deterministic annual (Month == 0) / monthly (1 <= Month <= 12) wrap.
//
// PausedCount is always the user's current snapshot of books with Status == StatusPaused
// because no historical pause/resume event log is persisted.
type JournalView struct {
	Year              int
	Month             int
	AvailableYears    []int
	Years             []JournalYearSummary // Populated when Year == 0.
	FinishedBooks     []JournalBook        // Ordered by EndedDate ascending, ReadThroughID ascending.
	DNFCount          uint32
	SoftDNFCount      uint32
	HardDNFCount      uint32
	PausedCount       uint32 // Current snapshot; no historical pause/resume log exists.
	FavoriteCount     uint32 // Current live-library snapshot of favorited books.
	UnclassifiedCount uint32 // Current live-library snapshot of works with zero ReadingProfile/ToneMask/GenreThemes.
	BooksFinished     uint32
	Pages             uint64
	AudioMinutes      uint64
	RatingHistogram   [21]uint32
	AverageRating     float64
	RatedCount        uint32
	LongestBook       *JournalBook
	HighestRated      *JournalBook
	MostReadAuthors   []JournalAuthorStat
	AvgDaysToFinish   float64
	PubCenturies      []JournalCenturyStat
	Days              []DayStat
	GoalProgress      *GoalProgress // Populated on annual wraps when a YearlyGoal exists for Year.
}

type journalReadSnap struct {
	read model.ReadThrough
	logs []model.ProgressLog
}

type journalBookSnap struct {
	book  model.UserBook
	reads []journalReadSnap
}

func (s *Service) GetJournal(userID uint32, year, month int) (JournalView, error) {
	if year < 0 || year > 9999 || month < 0 || month > 12 || (year == 0 && month != 0) {
		return JournalView{}, ErrInvalid
	}
	u, err := s.user(userID)
	if err != nil {
		return JournalView{}, err
	}

	// Strict lock discipline: ViewLibrary -> exit -> ViewCatalog -> exit.
	var books []journalBookSnap
	var pausedCount, favoriteCount uint32
	var years [10000]bool
	addYear := func(y int) {
		if y > 0 && y < len(years) {
			years[y] = true
		}
	}
	err = s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.Books(func(b model.UserBook) bool {
			if !isLiveBook(b) {
				return true
			}
			if b.Status == model.StatusPaused {
				pausedCount++
			}
			if b.Favorite {
				favoriteCount++
			}
			snap := journalBookSnap{book: b}
			v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
				rs := journalReadSnap{read: r}
				if r.StartedDate != 0 {
					addYear(int(r.StartedDate) / 10000)
				}
				if r.EndedDate != 0 {
					addYear(int(r.EndedDate) / 10000)
				}
				v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
					if p.Unit == model.UnitAnnotation {
						return true
					}
					rs.logs = append(rs.logs, p)
					addYear(time.Unix(p.LoggedAt, 0).UTC().Year())
					return true
				})
				snap.reads = append(snap.reads, rs)
				return true
			})
			books = append(books, snap)
			return true
		})
		return nil
	})
	if err != nil {
		return JournalView{}, err
	}

	for _, goal := range u.YearlyGoals {
		addYear(int(goal.Year))
	}

	var availableYears []int
	for y := len(years) - 1; y > 0; y-- {
		if years[y] {
			availableYears = append(availableYears, y)
		}
	}

	if year == 0 {
		return s.buildJournalIndex(userID, books, availableYears, pausedCount, favoriteCount), nil
	}
	return s.buildJournalPeriod(userID, books, availableYears, pausedCount, favoriteCount, u.YearlyGoals, year, month), nil
}

func sortModelLogs(logs []model.ProgressLog) {
	slices.SortFunc(logs, func(a, b model.ProgressLog) int {
		if c := cmp.Compare(a.LoggedAt, b.LoggedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func (s *Service) buildJournalIndex(userID uint32, books []journalBookSnap, availableYears []int, pausedCount, favoriteCount uint32) JournalView {
	type yearAcc struct {
		activity  readingActivity
		dnf       uint32
		softDNF   uint32
		hardDNF   uint32
		ratingSum uint64
		rated     uint32
		seenRated map[uint32]bool
	}
	byYear := make(map[int]*yearAcc, len(availableYears))
	getAcc := func(y int) *yearAcc {
		acc := byYear[y]
		if acc == nil {
			acc = &yearAcc{seenRated: make(map[uint32]bool)}
			byYear[y] = acc
		}
		return acc
	}
	for _, y := range availableYears {
		getAcc(y)
	}

	var unclassifiedCount uint32
	s.st.ViewCatalog(func(cv store.CatalogView) {
		for _, entry := range books {
			work, _ := cv.GetWorkForUser(entry.book.WorkID, userID)
			if isWorkUnclassified(work.ReadingProfile, work.ToneMask, work.GenreThemes) {
				unclassifiedCount++
			}
			defaultEd, _ := cv.EffectiveEditionForUser(entry.book.WorkID, entry.book.EditionID, userID)
			for i := range entry.reads {
				rs := &entry.reads[i]
				ed := defaultEd
				if rs.read.EditionID != 0 {
					ed, _ = cv.EffectiveEditionForUser(entry.book.WorkID, rs.read.EditionID, userID)
				}
				pages, seconds := readingSize(work, ed)
				sortModelLogs(rs.logs)
				var prevPages, prevSeconds float64
				hasProgress := false
				for _, p := range rs.logs {
					if p.Unit == model.UnitAnnotation {
						continue
					}
					hasProgress = true
					at := time.Unix(p.LoggedAt, 0).UTC()
					_, pageAmount, audioAmount := progressAmounts(p, pages, seconds)
					if y := at.Year(); y > 0 && y < 10000 {
						getAcc(y).activity.add(false, max(0, pageAmount-prevPages), max(0, audioAmount-prevSeconds))
					}
					prevPages, prevSeconds = pageAmount, audioAmount
				}
				if rs.read.EndedDate == 0 {
					continue
				}
				y := int(rs.read.EndedDate) / 10000
				if y <= 0 || y >= 10000 {
					continue
				}
				acc := getAcc(y)
				finished := rs.read.Outcome == model.OutcomeFinished
				var pageAmount, audioAmount float64
				if !hasProgress && rs.read.Outcome != model.OutcomeInProgress {
					pageAmount, audioAmount = readCompletionAmounts(rs.read, pages, seconds)
				}
				acc.activity.add(finished, pageAmount, audioAmount)
				if rs.read.Outcome == model.OutcomeDNF {
					acc.dnf++
					switch rs.read.DNFKind {
					case model.DNFSoft:
						acc.softDNF++
					case model.DNFHard:
						acc.hardDNF++
					}
				}
				if finished && entry.book.Rating != 0 && !acc.seenRated[entry.book.ID] {
					acc.seenRated[entry.book.ID] = true
					acc.rated++
					acc.ratingSum += uint64(entry.book.Rating)
				}
			}
		}
	})

	summaries := make([]JournalYearSummary, 0, len(availableYears))
	var totalSoftDNF, totalHardDNF uint32
	for _, y := range availableYears {
		acc := byYear[y]
		var avg float64
		if acc.rated != 0 {
			avg = float64(acc.ratingSum) / (4 * float64(acc.rated))
		}
		totalSoftDNF += acc.softDNF
		totalHardDNF += acc.hardDNF
		summaries = append(summaries, JournalYearSummary{
			Year:          y,
			BooksFinished: acc.activity.finished,
			DNFCount:      acc.dnf,
			SoftDNFCount:  acc.softDNF,
			HardDNFCount:  acc.hardDNF,
			Pages:         whole(acc.activity.pages),
			AudioMinutes:  whole(acc.activity.seconds / 60),
			AverageRating: avg,
			RatedCount:    acc.rated,
		})
	}
	return JournalView{
		AvailableYears:    availableYears,
		Years:             summaries,
		SoftDNFCount:      totalSoftDNF,
		HardDNFCount:      totalHardDNF,
		PausedCount:       pausedCount,
		FavoriteCount:     favoriteCount,
		UnclassifiedCount: unclassifiedCount,
	}
}

func (s *Service) buildJournalPeriod(userID uint32, books []journalBookSnap, availableYears []int, pausedCount, favoriteCount uint32, goals []model.YearlyGoal, year, month int) JournalView {
	var start, end time.Time
	if month == 0 {
		start = time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(1, 0, 0)
	} else {
		start = time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(0, 1, 0)
	}
	inPeriod := func(at time.Time) bool {
		return !at.Before(start) && at.Before(end)
	}

	out := JournalView{
		Year:           year,
		Month:          month,
		AvailableYears: availableYears,
		PausedCount:    pausedCount,
		FavoriteCount:  favoriteCount,
	}
	var totals readingActivity
	days := make(map[int64]readingActivity)
	credit := func(at time.Time, finished bool, pages, seconds float64) {
		totals.add(finished, pages, seconds)
		d := dayNumber(at)
		a := days[d]
		a.add(finished, pages, seconds)
		days[d] = a
	}

	seenBook := make(map[uint32]bool)
	authorCounts := make(map[string]uint32)
	centuryCounts := make(map[int]JournalCenturyStat)
	var ratingSum uint64
	var finishDaysSum, finishDaysCount uint64

	s.st.ViewCatalog(func(cv store.CatalogView) {
		for _, entry := range books {
			work, _ := cv.GetWorkForUser(entry.book.WorkID, userID)
			if isWorkUnclassified(work.ReadingProfile, work.ToneMask, work.GenreThemes) {
				out.UnclassifiedCount++
			}
			defaultEd, _ := cv.EffectiveEditionForUser(entry.book.WorkID, entry.book.EditionID, userID)
			for i := range entry.reads {
				rs := &entry.reads[i]
				ed := defaultEd
				var rtEdFormat model.Format
				if rs.read.EditionID != 0 {
					ed, _ = cv.EffectiveEditionForUser(entry.book.WorkID, rs.read.EditionID, userID)
					rtEdFormat = ed.Format
				}
				readFormat := EffectiveReadFormat(entry.book, defaultEd.Format, rs.read, rtEdFormat)
				pages, seconds := readingSize(work, ed)
				sortModelLogs(rs.logs)
				var prevPages, prevSeconds float64
				hasProgress := false
				for _, p := range rs.logs {
					if p.Unit == model.UnitAnnotation {
						continue
					}
					hasProgress = true
					at := time.Unix(p.LoggedAt, 0).UTC()
					_, pageAmount, audioAmount := progressAmounts(p, pages, seconds)
					if inPeriod(at) {
						credit(at, false, max(0, pageAmount-prevPages), max(0, audioAmount-prevSeconds))
					}
					prevPages, prevSeconds = pageAmount, audioAmount
				}
				if rs.read.EndedDate == 0 {
					continue
				}
				ended := dateTime(rs.read.EndedDate)
				if !inPeriod(ended) {
					continue
				}
				finished := rs.read.Outcome == model.OutcomeFinished
				var pageAmount, audioAmount float64
				if !hasProgress && rs.read.Outcome != model.OutcomeInProgress {
					pageAmount, audioAmount = readCompletionAmounts(rs.read, pages, seconds)
				}
				credit(ended, finished, pageAmount, audioAmount)
				if rs.read.Outcome == model.OutcomeDNF {
					out.DNFCount++
					switch rs.read.DNFKind {
					case model.DNFSoft:
						out.SoftDNFCount++
					case model.DNFHard:
						out.HardDNFCount++
					}
					continue
				}
				if !finished {
					continue
				}
				dtf, hasDTF := daysToFinish(rs.read.StartedDate, rs.read.EndedDate)
				if hasDTF {
					finishDaysSum += uint64(dtf)
					finishDaysCount++
				}
				out.FinishedBooks = append(out.FinishedBooks, JournalBook{
					WorkID:             entry.book.WorkID,
					EditionID:          firstID(rs.read.EditionID, entry.book.EditionID),
					ReadThroughID:      rs.read.ID,
					Title:              displayTitleFromCatalogForUser(cv, userID, work, ed),
					Authors:            slices.Clone(work.Authors),
					WorkYear:           work.Year,
					CoverSHA256:        effectiveCoverSHAForUser(cv, userID, work.ID, ed),
					OpenLibraryCoverID: ed.OpenLibraryCoverID,
					Format:             readFormat,
					Rating:             entry.book.Rating,
					Pages:              uint64(pages),
					AudioMinutes:       whole(float64(seconds) / 60),
					StartedDate:        rs.read.StartedDate,
					EndedDate:          rs.read.EndedDate,
					DaysToFinish:       dtf,
				})
				for _, author := range work.Authors {
					if author != "" {
						authorCounts[author]++
					}
				}
				if !seenBook[entry.book.ID] {
					seenBook[entry.book.ID] = true
					if rating := entry.book.Rating; rating != 0 {
						out.RatingHistogram[rating]++
						out.RatedCount++
						ratingSum += uint64(rating)
					}
					if c, label, ok := pubCentury(work.Year); ok {
						cs := centuryCounts[c]
						cs.Century, cs.Label = c, label
						cs.Count++
						centuryCounts[c] = cs
					}
				}
			}
		}
	})

	slices.SortFunc(out.FinishedBooks, func(a, b JournalBook) int {
		if c := cmp.Compare(a.EndedDate, b.EndedDate); c != 0 {
			return c
		}
		return cmp.Compare(a.ReadThroughID, b.ReadThroughID)
	})

	out.BooksFinished = totals.finished
	out.Pages = whole(totals.pages)
	out.AudioMinutes = whole(totals.seconds / 60)
	if out.RatedCount != 0 {
		out.AverageRating = float64(ratingSum) / (4 * float64(out.RatedCount))
	}
	if finishDaysCount != 0 {
		out.AvgDaysToFinish = float64(finishDaysSum) / float64(finishDaysCount)
	}

	if len(out.FinishedBooks) > 0 {
		longestIdx := 0
		highestIdx := -1
		for i := range out.FinishedBooks {
			cur := &out.FinishedBooks[i]
			best := &out.FinishedBooks[longestIdx]
			if cur.Pages > best.Pages ||
				(cur.Pages == best.Pages && cur.AudioMinutes > best.AudioMinutes) ||
				(cur.Pages == best.Pages && cur.AudioMinutes == best.AudioMinutes && cur.EndedDate > best.EndedDate) ||
				(cur.Pages == best.Pages && cur.AudioMinutes == best.AudioMinutes && cur.EndedDate == best.EndedDate && cur.WorkID < best.WorkID) {
				longestIdx = i
			}
			if cur.Rating > 0 {
				if highestIdx == -1 {
					highestIdx = i
				} else {
					hi := &out.FinishedBooks[highestIdx]
					if cur.Rating > hi.Rating ||
						(cur.Rating == hi.Rating && cur.Pages > hi.Pages) ||
						(cur.Rating == hi.Rating && cur.Pages == hi.Pages && cur.AudioMinutes > hi.AudioMinutes) ||
						(cur.Rating == hi.Rating && cur.Pages == hi.Pages && cur.AudioMinutes == hi.AudioMinutes && cur.EndedDate > hi.EndedDate) ||
						(cur.Rating == hi.Rating && cur.Pages == hi.Pages && cur.AudioMinutes == hi.AudioMinutes && cur.EndedDate == hi.EndedDate && cur.WorkID < hi.WorkID) {
						highestIdx = i
					}
				}
			}
		}
		longest := out.FinishedBooks[longestIdx]
		out.LongestBook = &longest
		if highestIdx != -1 {
			highest := out.FinishedBooks[highestIdx]
			out.HighestRated = &highest
		}
	}

	if len(authorCounts) > 0 {
		authors := make([]JournalAuthorStat, 0, len(authorCounts))
		for name, count := range authorCounts {
			authors = append(authors, JournalAuthorStat{Name: name, Count: count})
		}
		slices.SortFunc(authors, func(a, b JournalAuthorStat) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Name, b.Name)
		})
		out.MostReadAuthors = authors[:min(10, len(authors))]
	}

	if len(centuryCounts) > 0 {
		out.PubCenturies = make([]JournalCenturyStat, 0, len(centuryCounts))
		for _, cs := range centuryCounts {
			out.PubCenturies = append(out.PubCenturies, cs)
		}
		slices.SortFunc(out.PubCenturies, func(a, b JournalCenturyStat) int {
			return cmp.Compare(a.Century, b.Century)
		})
	}

	out.Days = make([]DayStat, 0, dayNumber(end)-dayNumber(start))
	for at := start; at.Before(end); at = at.AddDate(0, 0, 1) {
		a := days[dayNumber(at)]
		out.Days = append(out.Days, DayStat{dateOf(at), a.events, a.finished, whole(a.pages), whole(a.seconds / 60)})
	}

	if month == 0 {
		for _, g := range goals {
			if int(g.Year) == year {
				out.GoalProgress = &GoalProgress{
					Target:        g,
					BooksFinished: out.BooksFinished,
					Pages:         out.Pages,
					AudioMinutes:  out.AudioMinutes,
				}
				break
			}
		}
	}

	return out
}

// pubCentury maps a signed int16 publication year to its century index and label.
// Widens int16 to int before negating so -32768 never overflows.
func pubCentury(year int16) (int, string, bool) {
	if year == 0 {
		return 0, "", false
	}
	y := int(year)
	var c int
	var bc bool
	if y < 0 {
		bc = true
		c = ((-y)-1)/100 + 1
	} else {
		c = (y-1)/100 + 1
	}
	label := ordinal(c) + " century"
	if bc {
		label += " BC"
		c = -c
	}
	return c, label, true
}

func ordinal(n int) string {
	rem100 := n % 100
	if rem100 >= 11 && rem100 <= 13 {
		return strconv.Itoa(n) + "th"
	}
	switch n % 10 {
	case 1:
		return strconv.Itoa(n) + "st"
	case 2:
		return strconv.Itoa(n) + "nd"
	case 3:
		return strconv.Itoa(n) + "rd"
	default:
		return strconv.Itoa(n) + "th"
	}
}
