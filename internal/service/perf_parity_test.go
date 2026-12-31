package service_test

import (
	"cmp"
	"fmt"
	"math/bits"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func refParseSeriesNumber(pos string) (float64, bool) {
	pos = strings.TrimSpace(pos)
	if pos == "" {
		return 0, false
	}
	pos = strings.TrimPrefix(pos, "#")
	end := 0
	seenDot := false
	for end < len(pos) {
		c := pos[end]
		if c >= '0' && c <= '9' {
			end++
		} else if c == '.' && !seenDot && end > 0 {
			seenDot = true
			end++
		} else {
			break
		}
	}
	if end == 0 {
		return 0, false
	}
	var val float64
	frac := 0.1
	inFrac := false
	for i := range end {
		c := pos[i]
		if c == '.' {
			inFrac = true
			continue
		}
		d := float64(c - '0')
		if inFrac {
			val += d * frac
			frac *= 0.1
		} else {
			val = val*10 + d
		}
	}
	return val, true
}

func refMatchesGenreTheme(mask, include, exclude model.GenreThemeMask) bool {
	if exclude != 0 && mask&exclude != 0 {
		return false
	}
	if include != 0 {
		for _, grp := range [...]model.GenreThemeMask{model.KindMask, model.GenreMask, model.SubjectMask, model.FormMask} {
			if inc := include & grp; inc != 0 && mask&inc == 0 {
				return false
			}
		}
	}
	return true
}

func refListBooks(t *testing.T, st *store.Store, userID uint32, f service.BooksFilter) (service.BooksPage, error) {
	t.Helper()
	if f.ShelfSlot < -1 || f.ShelfSlot >= 64 || !f.Format.Valid() ||
		!f.GenreThemeInclude.Valid() || !f.GenreThemeExclude.Valid() ||
		!model.ValidProfileInclude(f.ProfileInclude) || !model.ValidProfileExclude(f.ProfileExclude) ||
		!f.ToneInclude.ValidFilter() || !f.ToneExclude.ValidFilter() ||
		!model.ValidTaxonomyFlags(f.TaxonomyFlags) || !f.AbridgedFilter.Valid() ||
		f.Offset < 0 || f.Limit < 0 || f.YearFinished < 0 || f.YearFinished > 9999 ||
		!f.MinRating.Valid() || !f.MaxRating.Valid() || (f.MaxRating != 0 && f.MinRating > f.MaxRating) ||
		(f.MinPages > 0 && f.MaxPages > 0 && f.MinPages > f.MaxPages) ||
		(f.MinAudioSeconds > 0 && f.MaxAudioSeconds > 0 && f.MinAudioSeconds > f.MaxAudioSeconds) ||
		(f.MinPubYear != 0 && f.MaxPubYear != 0 && f.MinPubYear > f.MaxPubYear) ||
		len(f.Language) > 32 ||
		(f.Status != nil && !f.Status.Valid()) {
		return service.BooksPage{}, service.ErrInvalid
	}
	switch f.Sort {
	case "", "added_desc", "updated_desc", "finished_desc", "rating_desc", "title_asc":
	default:
		return service.BooksPage{}, service.ErrInvalid
	}
	type refEntry struct {
		book  model.UserBook
		reads []model.ReadThrough
	}
	var books []refEntry
	needReads := f.YearFinished != 0 || f.Sort == "finished_desc"
	if err := st.ViewLibrary(userID, func(v store.LibraryView) error {
		_ = v.Shelves()
		v.Books(func(b model.UserBook) bool {
			e := refEntry{book: b}
			if needReads {
				v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
					e.reads = append(e.reads, r)
					return true
				})
			}
			books = append(books, e)
			return true
		})
		return nil
	}); err != nil {
		return service.BooksPage{}, err
	}
	rows := make([]service.BookSummary, 0)
	tokens := strings.Fields(strings.ToLower(f.Query))
	authorFilter := strings.ToLower(strings.TrimSpace(f.Author))
	seriesFilter := strings.ToLower(strings.TrimSpace(f.Series))
	var seriesPos map[uint32]string
	if seriesFilter != "" && f.Sort == "" {
		seriesPos = make(map[uint32]string)
	}
	for _, entry := range books {
		b := entry.book
		if (f.Status != nil && b.Status != *f.Status) || b.Rating < f.MinRating || (f.MaxRating != 0 && b.Rating > f.MaxRating) {
			continue
		}
		if f.OwnedOnly && b.OwnedFormats == 0 {
			continue
		}
		work, _ := st.GetWork(b.WorkID)
		edition, _ := st.GetEdition(b.EditionID)
		coverEdID := edition.ID
		coverSHA := edition.CoverSHA256
		var eds []model.Edition
		edsFetched := false
		if coverEdID == 0 {
			eds = st.ListEditions(b.WorkID)
			edsFetched = true
			if len(eds) > 0 {
				best := eds[0]
				for _, ed := range eds {
					if ed.CoverSHA256 != [32]byte{} {
						best = ed
						break
					}
					if best.OpenLibraryCoverID == 0 && ed.OpenLibraryCoverID != 0 {
						best = ed
					}
				}
				coverEdID = best.ID
				coverSHA = best.CoverSHA256
			}
		}
		dispTitle := service.DisplayTitle(work.Title, edition)
		if dispTitle == work.Title {
			if !edsFetched {
				eds = st.ListEditions(b.WorkID)
			}
			dispTitle = service.DisplayTitleForWork(work.Title, edition, eds)
		}
		row := service.BookSummary{
			Work:             work,
			Edition:          edition,
			DisplayTitle:     dispTitle,
			CoverEditionID:   coverEdID,
			CoverSHA256:      coverSHA,
			UserBook:         b,
			EffectiveProfile: model.EffectiveProfile(work.ReadingProfile, b),
			EffectiveTone:    model.EffectiveTone(work.ToneMask, b),
			Format:           service.EffectiveBookFormat(b, edition.Format),
			FormatOverride:   b.FormatOverride,
		}
		if (f.Format != 0 && row.Format != f.Format) ||
			(f.AbridgedFilter != model.AbridgedFilterAny && !f.AbridgedFilter.Matches(row.Edition.Abridged)) ||
			(strings.TrimSpace(f.Language) != "" && (row.Edition.ID == 0 || !strings.EqualFold(row.Edition.Language, strings.TrimSpace(f.Language)))) ||
			(f.MinAudioSeconds > 0 && row.Edition.AudioSeconds < f.MinAudioSeconds) ||
			(f.MaxAudioSeconds > 0 && (row.Edition.AudioSeconds == 0 || row.Edition.AudioSeconds > f.MaxAudioSeconds)) ||
			(f.ShelfSlot != -1 && row.UserBook.Shelves&(uint64(1)<<f.ShelfSlot) == 0) ||
			!refMatchesGenreTheme(row.Work.GenreThemes, f.GenreThemeInclude, f.GenreThemeExclude) ||
			!model.MatchesProfileFilter(row.EffectiveProfile, f.ProfileInclude, f.ProfileExclude) ||
			(f.ToneExclude != 0 && row.EffectiveTone&f.ToneExclude != 0) ||
			(f.ToneInclude != 0 && row.EffectiveTone&f.ToneInclude == 0) ||
			(f.TaxonomyFlags&model.TaxonomyFlagUnclassifiedOnly != 0 && (row.Work.ReadingProfile != 0 || row.Work.ToneMask != 0 || row.Work.GenreThemes != 0)) ||
			(f.TaxonomyFlags&model.TaxonomyFlagUnknownTone != 0 && row.EffectiveTone != 0) ||
			(f.TaxonomyFlags&model.TaxonomyFlagUnknownGenre != 0 && row.Work.GenreThemes&(model.GenreMask|model.SubjectMask|model.FormMask) != 0) ||
			(f.TaxonomyFlags&model.TaxonomyFlagUnknownKind != 0 && row.Work.GenreThemes&model.KindMask != 0) {
			continue
		}
		if f.MinPages > 0 || f.MaxPages > 0 {
			pages := row.Edition.PageCount
			if pages == 0 {
				pages = row.Work.MedianPages
			}
			if f.MinPages > 0 && pages < f.MinPages {
				continue
			}
			if f.MaxPages > 0 && (pages == 0 || pages > f.MaxPages) {
				continue
			}
		}
		if (f.MinPubYear != 0 || f.MaxPubYear != 0) && !model.MatchesYearRange(row.Work.Year, f.MinPubYear, f.MaxPubYear) {
			continue
		}
		if authorFilter != "" && !slices.ContainsFunc(row.Work.Authors, func(a string) bool {
			return strings.Contains(strings.ToLower(a), authorFilter)
		}) {
			continue
		}
		if seriesFilter != "" {
			meta, ok := st.GetWorkMeta(b.WorkID)
			if !ok || !strings.Contains(strings.ToLower(meta.SeriesName), seriesFilter) {
				continue
			}
			if seriesPos != nil {
				seriesPos[b.WorkID] = meta.SeriesPosition
			}
		}
		if len(tokens) != 0 {
			title := strings.ToLower(row.Work.Title)
			edTitle := strings.ToLower(row.Edition.Title)
			ok := true
			for _, token := range tokens {
				if strings.Contains(title, token) || strings.Contains(edTitle, token) {
					continue
				}
				if !slices.ContainsFunc(row.Work.Authors, func(author string) bool {
					return strings.Contains(strings.ToLower(author), token)
				}) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		yearMatch := f.YearFinished == 0
		for _, r := range entry.reads {
			if r.Outcome == model.OutcomeFinished {
				row.LastFinished = max(row.LastFinished, r.EndedDate)
				yearMatch = yearMatch || int(r.EndedDate)/10000 == f.YearFinished
			}
		}
		if yearMatch {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b service.BookSummary) int {
		var order int
		if seriesPos != nil {
			ap, aok := refParseSeriesNumber(seriesPos[a.Work.ID])
			bp, bok := refParseSeriesNumber(seriesPos[b.Work.ID])
			switch {
			case aok && bok:
				order = cmp.Compare(ap, bp)
			case aok:
				order = -1
			case bok:
				order = 1
			}
			if order == 0 {
				order = cmp.Compare(a.Work.Year, b.Work.Year)
			}
			if order == 0 {
				order = cmp.Compare(strings.ToLower(a.Work.Title), strings.ToLower(b.Work.Title))
			}
		} else {
			switch f.Sort {
			case "updated_desc":
				order = cmp.Compare(b.UserBook.UpdatedAt, a.UserBook.UpdatedAt)
			case "finished_desc":
				order = cmp.Compare(b.LastFinished, a.LastFinished)
			case "rating_desc":
				order = cmp.Compare(b.UserBook.Rating, a.UserBook.Rating)
			case "title_asc":
				order = cmp.Compare(strings.ToLower(a.Work.Title), strings.ToLower(b.Work.Title))
			default:
				order = cmp.Compare(b.UserBook.AddedAt, a.UserBook.AddedAt)
			}
		}
		if order == 0 {
			order = cmp.Compare(a.UserBook.ID, b.UserBook.ID)
		}
		return order
	})
	start := min(f.Offset, len(rows))
	end := len(rows)
	if f.Limit != 0 {
		end = start + min(f.Limit, end-start)
	}
	return service.BooksPage{Books: rows[start:end:end], Total: len(rows), Limit: f.Limit, Offset: f.Offset}, nil
}

func refSimilarWorks(st *store.Store, workID uint32, limit int) []service.SimilarWork {
	work, ok := st.GetWork(workID)
	if !ok || limit <= 0 {
		return nil
	}
	meta, _ := st.GetWorkMeta(workID)
	const perQuery = 32
	queries := make([]string, 0, 12)
	add := func(q string) {
		q = strings.ToLower(strings.TrimSpace(q))
		if q != "" && strings.ContainsFunc(q, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) &&
			!slices.Contains(queries, q) {
			queries = append(queries, q)
		}
	}
	for _, author := range work.Authors[:min(4, len(work.Authors))] {
		add(author)
	}
	tokens := func(value string, cap int) {
		for _, token := range strings.FieldsFunc(value, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
			if len(queries) >= cap {
				break
			}
			switch strings.ToLower(token) {
			case "the", "and", "for", "with", "from":
				continue
			}
			if len(token) >= 3 {
				add(token)
			}
		}
	}
	tokens(work.Title, len(queries)+4)
	for _, subject := range meta.Subjects {
		if len(queries) >= 12 {
			break
		}
		tokens(subject, 12)
	}
	seen := map[uint32]bool{workID: true}
	var found []service.SimilarWork
	for _, q := range queries {
		for _, candidate := range st.SearchWorks(q, perQuery) {
			if seen[candidate.ID] {
				continue
			}
			seen[candidate.ID] = true
			score := 4*bits.OnesCount8(uint8(work.ToneMask&candidate.ToneMask)) +
				3*bits.OnesCount32(uint32(work.GenreThemes&candidate.GenreThemes))
			for a := range model.ProfileAxis(4) {
				bv := work.ReadingProfile.Axis(a)
				if (bv == model.AxisExtremeA || bv == model.AxisExtremeB) && bv == candidate.ReadingProfile.Axis(a) {
					score += 2
				}
			}
			if slices.ContainsFunc(candidate.Authors, func(author string) bool {
				return slices.ContainsFunc(work.Authors, func(original string) bool { return strings.EqualFold(author, original) })
			}) {
				score += 2
			}
			found = append(found, service.SimilarWork{Work: candidate, Score: score})
		}
	}
	slices.SortFunc(found, func(a, b service.SimilarWork) int {
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		return cmp.Compare(a.Work.ID, b.Work.ID)
	})
	return found[:min(limit, len(found))]
}

type paritySeed struct {
	s       *service.Service
	st      *store.Store
	userID  uint32
	emptyID uint32
	workIDs []uint32
	shelf0  uint8
	shelf1  uint8
}

func seedParityStore(t *testing.T) paritySeed {
	t.Helper()
	now := testNow
	st := check(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { wantErr(t, st.Close(), nil) })
	s := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2, SessionTTL: time.Hour})
	user := check(s.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.com", Password: password}))(t)
	emptyUser := check(s.RegisterLocal(service.RegisterInput{Handle: "empty", Email: "empty@example.com", Password: password}))(t)
	sh0 := check(s.CreateShelf(user.ID, "Favorites"))(t)
	sh1 := check(s.CreateShelf(user.ID, "Re-reads"))(t)

	type spec struct {
		key, title   string
		authors      []string
		year         int16
		medianPages  uint32
		profile      model.ReadingProfile
		tones        model.ToneMask
		genres       model.GenreThemeMask
		hasEdition   bool
		edTitle      string
		edFormat     model.Format
		edPages      uint32
		edYear       int16
		edLang       string
		edAudio      uint32
		edAbridged   model.AbridgedState
		seriesName   string
		seriesPos    string
		subjects     []string
		status       model.Status
		rating       model.Rating
		shelves      uint64
		owned        model.OwnedFormats
		addedAt      int64
		updatedAt    int64
		profMask     uint8
		profOverride model.ReadingProfile
		toneOver     bool
		toneOverride model.ToneMask
		reads        []model.ReadThrough
	}

	specs := []spec{
		{
			key: "w1", title: "Alpha Odyssey", authors: []string{"Ada Lovelace", "J. R. R. Tolkien"},
			year: 1954, medianPages: 320,
			profile:    model.DemandAccessible | model.PacePropulsive | model.ContinuityCumulative,
			tones:      model.ToneAtmospheric | model.ToneTense,
			genres:     model.GenreFiction | model.GenreFantasy,
			hasEdition: true, edTitle: "Alpha Deluxe Edition", edFormat: model.FormatHardcover, edPages: 410, edYear: 2020, edLang: "eng", edAbridged: model.AbridgedUnabridged,
			seriesName: "Chronicles of Alpha", seriesPos: "#1",
			subjects: []string{"adventure", "magic rings", "quest"},
			status:   model.StatusFinished, rating: 18, shelves: uint64(1) << sh0.Slot, owned: model.OwnHardcover,
			addedAt: 1000, updatedAt: 5000,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeFinished, StartedDate: 20220101, EndedDate: 20220115},
				{Outcome: model.OutcomeFinished, StartedDate: 20240301, EndedDate: 20240320},
			},
		},
		{
			key: "w2", title: "alpha odyssey", authors: []string{"ada lovelace"},
			year: 1955, medianPages: 250,
			profile:    model.DemandAccessible | model.PacePropulsive,
			tones:      model.ToneHopeful,
			genres:     model.GenreFiction | model.GenreFantasy,
			hasEdition: true, edTitle: "Pocket Alpha", edFormat: model.FormatPaperback, edPages: 0, edYear: 1980, edLang: "eng",
			seriesName: "Chronicles of Alpha", seriesPos: "#1.5",
			subjects: []string{"adventure", "magic", "journey"},
			status:   model.StatusFinished, rating: 18, shelves: uint64(1)<<sh0.Slot | uint64(1)<<sh1.Slot, owned: model.OwnPaperback,
			addedAt: 1000, updatedAt: 4000,
			// Override profile & tone away from work defaults.
			profMask:     model.ProfileOverridePace | model.ProfileOverrideEmotionalWeight,
			profOverride: model.PaceUnhurried | model.EmotionalWeightHeavy,
			toneOver:     true, toneOverride: model.ToneReflective | model.ToneAtmospheric,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeFinished, StartedDate: 20230501, EndedDate: 20230510},
				{Outcome: model.OutcomeDNF, StartedDate: 20240601, EndedDate: 20240605},
			},
		},
		{
			key: "w3", title: "Beta İnterlude", authors: []string{"İstanbul Writer", "Émile Zola"},
			year: 1901, medianPages: 0,
			profile:    model.DemandDemanding | model.PaceUnhurried,
			tones:      model.ToneAtmospheric | model.ToneReflective,
			genres:     model.GenreFiction | model.GenreLiterary,
			hasEdition: true, edTitle: "Édition Spéciale", edFormat: model.FormatEbook, edPages: 180, edYear: 2015, edLang: "fre",
			seriesName: "Chronicles of Alpha", seriesPos: "1a",
			subjects: []string{"paris", "society", "dramatic"},
			status:   model.StatusReading, rating: 16, shelves: uint64(1) << sh1.Slot, owned: model.OwnEbook,
			addedAt: 2000, updatedAt: 5000,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeInProgress, StartedDate: 20250101},
			},
		},
		{
			key: "w4", title: "الإمبراطورية القديمة", authors: []string{"نجيب محفوظ"},
			year: -450, medianPages: 500,
			profile:    model.DemandDemanding | model.ContinuityDipIn,
			tones:      model.ToneReflective,
			genres:     model.GenreNonfiction | model.GenreHistory,
			hasEdition: true, edTitle: "Cairo Edition", edFormat: model.FormatAudiobook, edPages: 520, edYear: 2010, edLang: "ara", edAudio: 18000, edAbridged: model.AbridgedYes,
			seriesName: "Chronicles of Alpha", seriesPos: "2",
			subjects: []string{"ancient empire", "history", "cairo"},
			status:   model.StatusFinished, rating: 20, shelves: uint64(1) << sh0.Slot, owned: model.OwnAudiobook,
			addedAt: 3000, updatedAt: 3000,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeFinished, StartedDate: 20240101, EndedDate: 20240110},
			},
		},
		{
			key: "w5", title: "銀河鉄道の夜", authors: []string{"宮沢賢治"},
			year: 0, medianPages: 0,
			profile:    0,
			tones:      model.ToneAtmospheric,
			genres:     model.GenreFiction | model.GenreSciFi | model.GenreLiterary,
			hasEdition: true, edTitle: "Night Train", edFormat: model.FormatPrint, edPages: 120, edYear: 1934, edLang: "jpn",
			seriesName: "Chronicles of Alpha", seriesPos: "",
			subjects: []string{"stars", "railway", "adventure"},
			status:   model.StatusPaused, rating: 0, shelves: 0, owned: 0,
			addedAt: 3000, updatedAt: 2000,
		},
		{
			key: "w6", title: "Gamma Without Edition", authors: []string{"Ada Lovelace"},
			year: 2005, medianPages: 300,
			profile:    model.PacePropulsive,
			tones:      model.ToneTense,
			genres:     model.GenreFiction | model.GenreMystery | model.GenreThriller,
			hasEdition: false,
			seriesName: "Chronicles of Alpha", seriesPos: "unnumbered",
			subjects: []string{"mystery", "detective", "alpha"},
			status:   model.StatusTBR, rating: 12, shelves: 0, owned: 0,
			addedAt: 4000, updatedAt: 6000,
		},
		{
			key: "w7", title: "Delta Chronicle", authors: []string{"ADA LOVELACE", "José Saramago"},
			year: 2005, medianPages: 450,
			profile:    model.ContinuityNeither,
			tones:      model.ToneAtmospheric,
			genres:     model.GenreFiction | model.GenreFantasy | model.GenreMystery,
			hasEdition: true, edTitle: "Delta Omnibus", edFormat: model.FormatHardcover, edPages: 460, edYear: 2006, edLang: "eng",
			seriesName: "Chronicles of Alpha", seriesPos: "",
			subjects: []string{"mystery", "magic", "chronicle"},
			status:   model.StatusFinished, rating: 14, shelves: uint64(1) << sh0.Slot, owned: model.OwnPrint,
			addedAt: 1500, updatedAt: 4000,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeFinished, StartedDate: 20240301, EndedDate: 20240320}, // tie LastFinished with w1
			},
		},
		{
			key: "w8", title: "Zero Page Mystery", authors: []string{"Unknown Scribe"},
			year: 0, medianPages: 0,
			profile:    0,
			tones:      0,
			genres:     0,
			hasEdition: true, edTitle: "Special Mystery", edFormat: model.FormatEbook, edPages: 0, edYear: 0,
			seriesName: "Other Series", seriesPos: "#3",
			subjects: []string{"comedy", "satire"},
			status:   model.StatusDNF, rating: 4, shelves: 0, owned: 0,
			addedAt: 500, updatedAt: 500,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeDNF, StartedDate: 20220201, EndedDate: 20220205},
			},
		},
		{
			key: "w9", title: "Zeta Starlight", authors: []string{"R. K. Starr"},
			year: -100, medianPages: 210,
			profile:    model.PaceUnhurried | model.EmotionalWeightGentle,
			tones:      model.ToneReflective | model.ToneHopeful,
			genres:     model.GenrePoetry,
			hasEdition: true, edTitle: "Zeta Hardcover", edFormat: model.FormatHardcover, edPages: 210, edYear: 1999, edLang: "eng",
			seriesName: "Chronicles of Alpha", seriesPos: "1; 3",
			subjects: []string{"stars", "night", "poetry"},
			status:   model.StatusFinished, rating: 16, shelves: uint64(1) << sh1.Slot, owned: model.OwnHardcover,
			addedAt: 1000, updatedAt: 1000,
			reads: []model.ReadThrough{
				{Outcome: model.OutcomeFinished, StartedDate: 20210101, EndedDate: 20210110},
			},
		},
		{
			key: "w10", title: "Résumé of Shadows", authors: []string{"ÉMILE ZOLA"},
			year: 1885, medianPages: 600,
			profile:    model.DemandDemanding | model.EmotionalWeightHeavy,
			tones:      model.ToneWitty,
			genres:     model.GenreFiction | model.GenreDrama,
			hasEdition: true, edTitle: "Shadows Pocket", edFormat: model.FormatPaperback, edPages: 612, edYear: 1975, edLang: "fre",
			subjects: []string{"paris", "shadows", "dramatic"},
			status:   model.StatusTBR, rating: 0, shelves: uint64(1) << sh0.Slot, owned: model.OwnPaperback,
			addedAt: 2500, updatedAt: 2500,
		},
	}

	var workIDs []uint32
	for _, sp := range specs {
		w := check(st.PutWork(model.Work{
			Key: sp.key, Title: sp.title, Authors: sp.authors,
			Year: sp.year, MedianPages: sp.medianPages,
			ReadingProfile: sp.profile, ToneMask: sp.tones, GenreThemes: sp.genres,
		}))(t)
		workIDs = append(workIDs, w.ID)
		if sp.seriesName != "" || len(sp.subjects) > 0 {
			wantErr(t, st.PutWorkMeta(model.WorkMeta{
				WorkID: w.ID, SeriesName: sp.seriesName, SeriesPosition: sp.seriesPos, Subjects: sp.subjects,
			}), nil)
		}
		var edID uint32
		if sp.hasEdition {
			ed := check(st.PutEdition(model.Edition{
				WorkID: w.ID, Title: sp.edTitle, Format: sp.edFormat,
				PageCount: sp.edPages, PublishYear: sp.edYear,
				Language: sp.edLang, AudioSeconds: sp.edAudio, Abridged: sp.edAbridged,
			}))(t)
			edID = ed.ID
		}
		ub := check(st.PutUserBook(user.ID, model.UserBook{
			UserID: user.ID, WorkID: w.ID, EditionID: edID,
			Status: sp.status, Rating: sp.rating, Shelves: sp.shelves, OwnedFormats: sp.owned,
			AddedAt: sp.addedAt, UpdatedAt: sp.updatedAt,
			ProfileOverrideMask: sp.profMask, ProfileOverride: sp.profOverride,
			ToneOverridden: sp.toneOver, ToneOverride: sp.toneOverride,
		}))(t)
		for _, r := range sp.reads {
			r.UserID = user.ID
			r.UserBookID = ub.ID
			r.WorkID = w.ID
			r.EditionID = edID
			check(st.PutReadThrough(user.ID, r))(t)
		}
	}

	// Extra catalog works for SimilarWorks density (> 32 matches on shared tokens).
	for i := range 45 {
		w := check(st.PutWork(model.Work{
			Key:            fmt.Sprintf("extra-%d", i),
			Title:          fmt.Sprintf("Alpha Adventure %d", i),
			Authors:        []string{"Ada Lovelace", fmt.Sprintf("Coauthor %d", i)},
			ReadingProfile: model.ReadingProfile(i % 16),
			ToneMask:       model.ToneMask(1 << uint(i%5)),
			GenreThemes: func() model.GenreThemeMask {
				var g model.GenreThemeMask
				if i%2 == 0 {
					g |= model.GenreFantasy
				}
				if i%3 == 0 {
					g |= model.GenreMystery
				}
				return g
			}(),
		}))(t)
		workIDs = append(workIDs, w.ID)
	}

	return paritySeed{s: s, st: st, userID: user.ID, emptyID: emptyUser.ID, workIDs: workIDs, shelf0: sh0.Slot, shelf1: sh1.Slot}
}

func assertBooksPageEqual(t *testing.T, label string, got, want service.BooksPage) {
	t.Helper()
	if got.Total != want.Total || got.Limit != want.Limit || got.Offset != want.Offset {
		t.Fatalf("%s: meta got={Total:%d Limit:%d Offset:%d} want={Total:%d Limit:%d Offset:%d}",
			label, got.Total, got.Limit, got.Offset, want.Total, want.Limit, want.Offset)
	}
	if (got.Books == nil) != (want.Books == nil) {
		t.Fatalf("%s: nilness mismatch gotNil=%v wantNil=%v", label, got.Books == nil, want.Books == nil)
	}
	if !reflect.DeepEqual(got.Books, want.Books) {
		t.Fatalf("%s: books mismatch\ngot:  %+v\nwant: %+v", label, got.Books, want.Books)
	}
}

func TestListBooksParityExhaustive(t *testing.T) {
	seed := seedParityStore(t)

	sorts := []string{"", "added_desc", "updated_desc", "finished_desc", "rating_desc", "title_asc"}
	statusFinished := model.StatusFinished
	statusTBR := model.StatusTBR
	statuses := []*model.Status{nil, &statusFinished, &statusTBR}
	shelves := []int{-1, int(seed.shelf0), int(seed.shelf1)}
	pages := [][2]int{{0, 0}, {3, 0}, {3, 2}, {4, 5}, {100, 10}}

	baseFilters := []service.BooksFilter{
		{ShelfSlot: -1},
		{ShelfSlot: -1, OwnedOnly: true},
		{ShelfSlot: -1, MinRating: 12, MaxRating: 18},
		{ShelfSlot: -1, Format: model.FormatHardcover},
		{ShelfSlot: -1, Format: model.FormatEbook},
		{ShelfSlot: -1, ToneInclude: model.ToneAtmospheric},
		{ShelfSlot: -1, ToneExclude: model.ToneTense},
		{ShelfSlot: -1, ProfileInclude: model.ProfileFilterPaceUnhurried},
		{ShelfSlot: -1, ProfileExclude: model.ProfileFilterEmotionalWeightHeavy},
		{ShelfSlot: -1, GenreThemeInclude: model.GenreFiction | model.GenreFantasy | model.GenreMystery},
		{ShelfSlot: -1, GenreThemeExclude: model.GenreHistory},
		{ShelfSlot: -1, TaxonomyFlags: model.TaxonomyFlagUnclassifiedOnly},
		{ShelfSlot: -1, TaxonomyFlags: model.TaxonomyFlagUnknownKind},
		{ShelfSlot: -1, Language: "ENG"},
		{ShelfSlot: -1, AbridgedFilter: model.AbridgedFilterUnknown},
		{ShelfSlot: -1, MinAudioSeconds: 3600, MaxAudioSeconds: 36000},
		{ShelfSlot: -1, MinPages: 200, MaxPages: 460},
		{ShelfSlot: -1, MaxPages: 250},
		{ShelfSlot: -1, MinPubYear: -500, MaxPubYear: 1955},
		{ShelfSlot: -1, MinPubYear: 1930, MaxPubYear: 2010},
		{ShelfSlot: -1, Author: "ada"},
		{ShelfSlot: -1, Author: "émile"},
		{ShelfSlot: -1, Author: "i̇stanbul"},
		{ShelfSlot: -1, Series: "chronicles of alpha"},
		{ShelfSlot: -1, Series: "  alpha  "},
		{ShelfSlot: -1, Series: "no-such-series"},
		{ShelfSlot: -1, Query: "alpha"},
		{ShelfSlot: -1, Query: "ALPHA pocket"},
		{ShelfSlot: -1, Query: "special"},
		{ShelfSlot: -1, Query: "émile résumé"},
		{ShelfSlot: -1, Query: "銀河"},
		{ShelfSlot: -1, Query: "محفوظ"},
		{ShelfSlot: -1, Query: "   "},
		{ShelfSlot: -1, Query: "nomatchtoken"},
		{ShelfSlot: -1, YearFinished: 2024},
		{ShelfSlot: -1, YearFinished: 2022},
		{ShelfSlot: -1, YearFinished: 1999},
		{ShelfSlot: -1, ToneInclude: model.ToneAtmospheric, Series: "alpha", Author: "ada"},
		{ShelfSlot: -1, MinPages: 100, MaxPages: 500, MinPubYear: -200, MaxPubYear: 2020, Query: "alpha"},
	}

	// Exhaustive matrix over sorts x base filters x paging.
	for fi, bf := range baseFilters {
		for _, sort := range sorts {
			for _, pg := range pages {
				f := bf
				f.Sort = sort
				f.Limit = pg[0]
				f.Offset = pg[1]
				label := fmt.Sprintf("base[%d]/sort=%q/lim=%d/off=%d", fi, sort, f.Limit, f.Offset)
				got, gerr := seed.s.ListBooks(seed.userID, f)
				want, werr := refListBooks(t, seed.st, seed.userID, f)
				if gerr != werr {
					t.Fatalf("%s: err got=%v want=%v", label, gerr, werr)
				}
				assertBooksPageEqual(t, label, got, want)
			}
		}
	}

	// Status x Shelf x Sort matrix.
	for _, st := range statuses {
		for _, sh := range shelves {
			for _, sort := range sorts {
				f := service.BooksFilter{Status: st, ShelfSlot: sh, Sort: sort, Limit: 4, Offset: 1}
				label := fmt.Sprintf("st=%v/sh=%d/sort=%q", st, sh, sort)
				got, gerr := seed.s.ListBooks(seed.userID, f)
				want, werr := refListBooks(t, seed.st, seed.userID, f)
				if gerr != werr {
					t.Fatalf("%s: err got=%v want=%v", label, gerr, werr)
				}
				assertBooksPageEqual(t, label, got, want)
			}
		}
	}

	// Empty library parity (must return non-nil empty slice).
	for _, sort := range sorts {
		f := service.BooksFilter{ShelfSlot: -1, Sort: sort}
		got, err := seed.s.ListBooks(seed.emptyID, f)
		want, werr := refListBooks(t, seed.st, seed.emptyID, f)
		if err != nil || werr != nil {
			t.Fatalf("empty sort=%q: got=%v want=%v", sort, err, werr)
		}
		assertBooksPageEqual(t, "empty/"+sort, got, want)
	}

	// Invalid input parity.
	badStatus := model.Status(99)
	invalid := []service.BooksFilter{
		{ShelfSlot: -2},
		{ShelfSlot: 64},
		{ShelfSlot: -1, Format: 99},
		{ShelfSlot: -1, ToneInclude: 1 << 6},
		{ShelfSlot: -1, ToneExclude: 1 << 6},
		{ShelfSlot: -1, ProfileInclude: 1 << 12},
		{ShelfSlot: -1, ProfileExclude: model.ProfileFilterDemandUnknown},
		{ShelfSlot: -1, GenreThemeInclude: 1 << 28},
		{ShelfSlot: -1, GenreThemeExclude: 1 << 28},
		{ShelfSlot: -1, TaxonomyFlags: 0x10},
		{ShelfSlot: -1, AbridgedFilter: 9},
		{ShelfSlot: -1, MinAudioSeconds: 500, MaxAudioSeconds: 100},
		{ShelfSlot: -1, Language: strings.Repeat("e", 33)},
		{ShelfSlot: -1, Offset: -1},
		{ShelfSlot: -1, Limit: -1},
		{ShelfSlot: -1, YearFinished: -1},
		{ShelfSlot: -1, YearFinished: 10000},
		{ShelfSlot: -1, MinRating: 21},
		{ShelfSlot: -1, MaxRating: 21},
		{ShelfSlot: -1, MinRating: 10, MaxRating: 5},
		{ShelfSlot: -1, MinPages: 200, MaxPages: 100},
		{ShelfSlot: -1, MinPubYear: 2020, MaxPubYear: 2000},
		{ShelfSlot: -1, Status: &badStatus},
		{ShelfSlot: -1, Sort: "bogus"},
	}
	for i, f := range invalid {
		_, gerr := seed.s.ListBooks(seed.userID, f)
		_, werr := refListBooks(t, seed.st, seed.userID, f)
		if gerr != service.ErrInvalid || werr != service.ErrInvalid {
			t.Fatalf("invalid[%d]: got=%v want=%v", i, gerr, werr)
		}
	}
}

func TestSimilarWorksParityExhaustive(t *testing.T) {
	seed := seedParityStore(t)

	limits := []int{-1, 0, 1, 6, 15, 32, 33, 64, 200}
	for _, wid := range seed.workIDs[:12] {
		for _, lim := range limits {
			got := seed.s.SimilarWorks(wid, lim)
			want := refSimilarWorks(seed.st, wid, lim)
			if len(got) != len(want) {
				t.Fatalf("work=%d lim=%d: len got=%d want=%d\ngot=%+v\nwant=%+v", wid, lim, len(got), len(want), got, want)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("work=%d lim=%d: mismatch\ngot=%+v\nwant=%+v", wid, lim, got, want)
			}
		}
	}

	// Missing work ID.
	if got := seed.s.SimilarWorks(999999, 6); got != nil {
		t.Fatalf("missing work: got=%+v, want nil", got)
	}
	// Work with no matching queries (ensure nil return parity).
	isolated := check(seed.st.PutWork(model.Work{Key: "iso", Title: "?!", Authors: []string{"..."}}))(t)
	got := seed.s.SimilarWorks(isolated.ID, 6)
	want := refSimilarWorks(seed.st, isolated.ID, 6)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("isolated work: got=%+v want=%+v", got, want)
	}
}
