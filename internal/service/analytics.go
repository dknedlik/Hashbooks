package service

import (
	"math"
	"math/bits"
	"time"

	"hashbooks/internal/model"
)

type StatsFilter struct {
	Year              int // Zero includes all years.
	Format            model.Format
	GenreThemeInclude model.GenreThemeMask
	GenreThemeExclude model.GenreThemeMask
	ProfileInclude    uint16
	ProfileExclude    uint16
	ToneInclude       model.ToneMask
	ToneExclude       model.ToneMask
	TaxonomyFlags     uint8
	ShelfSlot         int // -1 disables shelf filtering.
}

type ProfileAxisCounts struct {
	Unknown  uint32
	ExtremeA uint32
	ExtremeB uint32
	Neither  uint32
}

type MonthStat struct {
	Month               time.Month
	BooksFinished       uint32
	Pages, AudioMinutes uint64
}

type DayStat struct {
	Date                    model.Date
	Activity, BooksFinished uint32
	Pages, AudioMinutes     uint64
}

type GoalProgress struct {
	Target              model.YearlyGoal
	BooksFinished       uint32
	Pages, AudioMinutes uint64
}

type StatsView struct {
	Monthly             [12]MonthStat
	Heatmap             []DayStat
	BooksFinished       uint32
	Pages, AudioMinutes uint64
	RatingHistogram     [21]uint32
	AverageRating       float64
	RatedCount          uint32
	KindCounts          [2]uint32
	GenreThemeCounts    [27]uint32
	ToneCounts          [5]uint32
	ProfileCounts       [4]ProfileAxisCounts
	FormatCounts        [model.FormatPaperback + 1]uint32
	TBRCount            uint32
	ReadingCount        uint32
	PausedCount         uint32
	DNFCount            uint32
	SoftDNFCount        uint32
	HardDNFCount        uint32
	OwnedCount          uint32
	FavoriteCount       uint32
	UnclassifiedCount   uint32
	AvgDaysToFinish     float64
	GoalProgress        *GoalProgress
	AvailableYears      []int
}

// Keep fractional pages and seconds until the final projection so small log
// deltas can accumulate without losing precision.
type readingActivity struct {
	events, finished uint32
	pages, seconds   float64
}

func (a *readingActivity) add(finished bool, pages, seconds float64) {
	a.events++
	a.pages += pages
	a.seconds += seconds
	if finished {
		a.finished++
	}
}

func (s *Service) GetStats(userID uint32, f StatsFilter) (StatsView, error) {
	if f.Year < 0 || f.Year > 9999 || !validDiscoveryFacets(
		f.ShelfSlot, f.Format,
		f.GenreThemeInclude, f.GenreThemeExclude,
		f.ProfileInclude, f.ProfileExclude,
		f.ToneInclude, f.ToneExclude,
		f.TaxonomyFlags,
	) {
		return StatsView{}, ErrInvalid
	}
	u, err := s.user(userID)
	if err != nil {
		return StatsView{}, err
	}
	books, _, err := s.librarySnapshot(userID, true, true, false)
	if err != nil {
		return StatsView{}, err
	}
	var out StatsView
	var years [10000]bool
	var months [12]readingActivity
	var totals readingActivity
	var ratingSum uint64
	var finishDaysSum, finishDaysCount uint64
	days := make(map[int64]readingActivity)
	today := dateTime(dateOf(s.now()))
	addYear := func(year int) {
		if year > 0 && year < len(years) {
			years[year] = true
		}
	}
	inYear := func(at time.Time) bool {
		return f.Year == 0 || at.Year() == f.Year
	}
	credit := func(at time.Time, finished bool, pages, seconds float64) {
		totals.add(finished, pages, seconds)
		months[at.Month()-1].add(finished, pages, seconds)
		day := dayNumber(at)
		daily := days[day]
		daily.add(finished, pages, seconds)
		days[day] = daily
	}
	for _, entry := range books {
		b := s.summary(entry.book)
		facets := b.matchesDiscoveryFacets(
			f.ShelfSlot,
			f.GenreThemeInclude, f.GenreThemeExclude,
			f.ProfileInclude, f.ProfileExclude,
			f.ToneInclude, f.ToneExclude,
			f.TaxonomyFlags,
		)
		var formats uint64
		if len(entry.reads) == 0 && f.Year == 0 && facets && (f.Format == 0 || b.Format == f.Format) {
			formats = 1 << b.Format
		}
		var latestDNF, latestAnyDNF model.ReadThrough
		var hasMatchingDNF, hasAnyDNF bool
		for _, r := range entry.reads {
			startYear, endYear := int(r.StartedDate)/10000, int(r.EndedDate)/10000
			addYear(startYear)
			addYear(endYear)
			edition := b.Edition
			var rtEdFormat model.Format
			if r.EditionID != 0 {
				edition, _ = s.effectiveEditionForUser(b.Work.ID, r.EditionID, userID)
				rtEdFormat = edition.Format
			}
			readFormat := EffectiveReadFormat(b.UserBook, b.Edition.Format, r.ReadThrough, rtEdFormat)
			matches := facets && (f.Format == 0 || readFormat == f.Format)
			readInYear := f.Year == 0 || startYear == f.Year || endYear == f.Year
			ended := dateTime(r.EndedDate)
			pages, seconds := readingSize(b.Work, edition)
			if matches {
				sortLogs(r.ProgressLogs)
			}
			var prevPages, prevSeconds float64
			hasProgress := false
			for _, p := range r.ProgressLogs {
				if p.Unit == model.UnitAnnotation {
					continue
				}
				hasProgress = true
				at := time.Unix(p.LoggedAt, 0).UTC()
				addYear(at.Year())
				if !matches {
					continue
				}
				_, pageAmount, audioAmount := progressAmounts(p.ProgressLog, pages, seconds)
				if inYear(at) {
					readInYear = true
					credit(at, false, max(0, pageAmount-prevPages), max(0, audioAmount-prevSeconds))
				}
				prevPages, prevSeconds = pageAmount, audioAmount
			}
			if r.Outcome == model.OutcomeDNF {
				if !hasAnyDNF || r.EndedDate > latestAnyDNF.EndedDate || (r.EndedDate == latestAnyDNF.EndedDate && r.ID > latestAnyDNF.ID) {
					latestAnyDNF = r.ReadThrough
					hasAnyDNF = true
				}
				if matches && (f.Year == 0 || (r.EndedDate != 0 && inYear(ended)) || (r.EndedDate == 0 && readInYear)) {
					if !hasMatchingDNF || r.EndedDate > latestDNF.EndedDate || (r.EndedDate == latestDNF.EndedDate && r.ID > latestDNF.ID) {
						latestDNF = r.ReadThrough
						hasMatchingDNF = true
					}
				}
			}
			if !matches {
				continue
			}
			if readInYear {
				formats |= 1 << readFormat
			}
			finished := r.Outcome == model.OutcomeFinished
			if r.EndedDate == 0 {
				if finished && f.Year == 0 {
					totals.finished++
				}
				continue
			}
			if !inYear(ended) {
				continue
			}
			if finished {
				if d, ok := daysToFinish(r.StartedDate, r.EndedDate); ok {
					finishDaysSum += uint64(d)
					finishDaysCount++
				}
			}
			var pageAmount, audioAmount float64
			if !hasProgress && r.Outcome != model.OutcomeInProgress {
				pageAmount, audioAmount = readCompletionAmounts(r.ReadThrough, pages, seconds)
			}
			credit(ended, finished, pageAmount, audioAmount)
		}
		countProfile := formats != 0
		if f.Year == 0 {
			countProfile = facets && (f.Format == 0 || b.Format == f.Format || formats != 0)
		}
		if countProfile {
			switch b.UserBook.Status {
			case model.StatusTBR:
				out.TBRCount++
			case model.StatusReading:
				out.ReadingCount++
			case model.StatusPaused:
				out.PausedCount++
			case model.StatusDNF:
				out.DNFCount++
				dnfRead := latestDNF
				if !hasMatchingDNF {
					dnfRead = latestAnyDNF
				}
				switch dnfRead.DNFKind {
				case model.DNFSoft:
					out.SoftDNFCount++
				case model.DNFHard:
					out.HardDNFCount++
				}
			}
			if b.UserBook.OwnedFormats != 0 {
				out.OwnedCount++
			}
			if b.UserBook.Favorite {
				out.FavoriteCount++
			}
			if isWorkUnclassified(b.Work.ReadingProfile, b.Work.ToneMask, b.Work.GenreThemes) {
				out.UnclassifiedCount++
			}
		}
		if formats == 0 {
			continue
		}
		if rating := b.UserBook.Rating; rating != 0 {
			out.RatingHistogram[rating]++
			out.RatedCount++
			ratingSum += uint64(rating)
		}
		countBits(out.KindCounts[:], uint64(b.Work.GenreThemes&model.KindMask))
		countBits(out.GenreThemeCounts[:], uint64(b.Work.GenreThemes))
		countBits(out.ToneCounts[:], uint64(b.EffectiveTone))
		countBits(out.FormatCounts[:], formats)
		for a := range model.ProfileAxis(4) {
			switch b.EffectiveProfile.Axis(a) {
			case model.AxisUnknown:
				out.ProfileCounts[a].Unknown++
			case model.AxisExtremeA:
				out.ProfileCounts[a].ExtremeA++
			case model.AxisExtremeB:
				out.ProfileCounts[a].ExtremeB++
			case model.AxisNeither:
				out.ProfileCounts[a].Neither++
			}
		}
	}
	for i, m := range months {
		out.Monthly[i] = MonthStat{time.Month(i + 1), m.finished, whole(m.pages), whole(m.seconds / 60)}
	}
	out.BooksFinished, out.Pages, out.AudioMinutes = totals.finished, whole(totals.pages), whole(totals.seconds/60)
	if out.RatedCount != 0 {
		out.AverageRating = float64(ratingSum) / (4 * float64(out.RatedCount))
	}
	if finishDaysCount != 0 {
		out.AvgDaysToFinish = float64(finishDaysSum) / float64(finishDaysCount)
	}
	start, end := today.AddDate(0, 0, -364), today.AddDate(0, 0, 1)
	if f.Year != 0 {
		start = time.Date(f.Year, 1, 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(1, 0, 0)
	}
	out.Heatmap = make([]DayStat, 0, dayNumber(end)-dayNumber(start))
	for at := start; at.Before(end); at = at.AddDate(0, 0, 1) {
		a := days[dayNumber(at)]
		out.Heatmap = append(out.Heatmap, DayStat{dateOf(at), a.events, a.finished, whole(a.pages), whole(a.seconds / 60)})
	}
	for _, goal := range u.YearlyGoals {
		addYear(int(goal.Year))
		if int(goal.Year) == f.Year {
			out.GoalProgress = &GoalProgress{goal, out.BooksFinished, out.Pages, out.AudioMinutes}
		}
	}
	for year := len(years) - 1; year > 0; year-- {
		if years[year] {
			out.AvailableYears = append(out.AvailableYears, year)
		}
	}
	return out, nil
}

func countBits(counts []uint32, mask uint64) {
	for mask != 0 {
		counts[bits.TrailingZeros64(mask)]++
		mask &= mask - 1
	}
}

func dayNumber(at time.Time) int64 {
	return at.Truncate(24*time.Hour).Unix() / 86400
}

func whole(value float64) uint64 {
	return uint64(math.Floor(value + 1e-9))
}

func daysToFinish(started, ended model.Date) (int, bool) {
	if started == 0 || ended == 0 || ended < started {
		return 0, false
	}
	return int(dayNumber(dateTime(ended))-dayNumber(dateTime(started))) + 1, true
}

func readCompletionAmounts(r model.ReadThrough, pages, seconds uint32) (pageAmount, audioAmount float64) {
	pageAmount, audioAmount = float64(pages), float64(seconds)
	if r.Outcome == model.OutcomeDNF {
		if r.DNFPages != 0 {
			pageAmount = float64(r.DNFPages)
			if pages != 0 {
				audioAmount *= min(1, float64(r.DNFPages)/float64(pages))
			} else {
				audioAmount *= float64(r.DNFPercent) / 100
			}
		} else {
			pct := float64(r.DNFPercent) / 100
			pageAmount *= pct
			audioAmount *= pct
		}
	}
	return pageAmount, audioAmount
}
