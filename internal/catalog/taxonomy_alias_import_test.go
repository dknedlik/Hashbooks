package catalog

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func TestMapSubjectsToGenres27BitTaxonomy(t *testing.T) {
	// Retired classics tags must never set any bit.
	if got := MapSubjectsToGenres([]string{"Classics", "Classic literature", "Classic", "classic_literature"}); got != 0 {
		t.Fatalf("retired classics subjects mapped to 0x%x, want 0", uint32(got))
	}

	cases := []struct {
		subject string
		want    model.GenreThemeMask
	}{
		// Kind (2)
		{"Fiction", model.GenreFiction},
		{"American fiction", model.GenreFiction},
		{"Novels", model.GenreFiction},
		{"Non-fiction", model.GenreNonfiction},
		{"Nonfiction", model.GenreNonfiction},

		// Genre (11)
		{"Fantasy fiction", model.GenreFantasy},
		{"Science fiction", model.GenreSciFi},
		{"Detective and mystery stories", model.GenreMystery},
		{"Thrillers", model.GenreThriller},
		{"Horror tales", model.GenreHorror},
		{"Historical fiction", model.GenreHistorical},
		{"Love stories", model.GenreRomance},
		{"Adventure stories", model.GenreAdventure},
		{"Literary fiction", model.GenreLiterary},
		{"Dystopias", model.GenreDystopian},
		{"Crime and criminals", model.GenreCrime},

		// Subject (9)
		{"Biography & Autobiography", model.GenreBiography},
		{"World history", model.GenreHistory},
		{"Philosophy", model.GenrePhilosophy},
		{"Theology", model.GenreReligion},
		{"Popular science", model.GenreScience},
		{"Military history", model.GenreWar},
		{"Nature", model.GenreNatureTravel},
		{"Voyages and travels", model.GenreNatureTravel},
		{"Nature/Travel", model.GenreNatureTravel},
		{"Arts", model.GenreArtsCulture},
		{"Architecture", model.GenreArtsCulture},
		{"Arts/Culture", model.GenreArtsCulture},
		{"Politics and government", model.GenreSocietyPolitics},
		{"Economics", model.GenreSocietyPolitics},
		{"Society/Politics", model.GenreSocietyPolitics},

		// Form (5)
		{"Poetry", model.GenrePoetry},
		{"Poems", model.GenrePoetry},
		{"Drama", model.GenreDrama},
		{"Plays", model.GenreDrama},
		{"Essays", model.GenreEssays},
		{"Memoirs", model.GenreMemoir},
		{"Short stories", model.GenreShortStories},
	}

	var combined model.GenreThemeMask
	for _, tc := range cases {
		got := MapSubjectsToGenres([]string{tc.subject})
		if got != tc.want {
			t.Errorf("MapSubjectsToGenres(%q) = %v (0x%x), want %v (0x%x)",
				tc.subject, got.Strings(), uint32(got), tc.want.Strings(), uint32(tc.want))
		}
		combined |= got
	}
	if combined != model.AllGenreThemesMask {
		t.Fatalf("combined 27-bit mask = 0x%08x, want AllGenreThemesMask 0x%08x (missing=%v)",
			uint32(combined), uint32(model.AllGenreThemesMask), (model.AllGenreThemesMask &^ combined).Strings())
	}
}

func TestL2MergedOLKeyResolvesToCanonicalGoldenWork(t *testing.T) {
	patriotISBN, _ := olarchive.ParseISBN13("9780399132414")
	barchesterISBN, _ := olarchive.ParseISBN13("9780140432039")

	// L2 ol-archive stores editions under merged duplicate OL work keys (ascending OLWorkNum):
	//   OL109724W -> canonical L1 golden work OL39629416W (Barchester Towers)
	//   OL449013W -> canonical L1 golden work OL25645883W (Patriot Games)
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:        109724,
			Title:            "Barchester Towers",
			Authors:          []string{"Anthony Trollope"},
			FirstPublishYear: 1857,
			Description:      "Clerical politics in Barsetshire.",
			Subjects:         []string{"Fiction"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 10972401,
					Title:        "Barchester Towers",
					ISBN13:       barchesterISBN,
					Format:       olarchive.FormatPrint,
					Pages:        576,
					PublishYear:  1983,
				},
			},
		},
		{
			OLWorkNum:        449013,
			Title:            "Patriot Games",
			Authors:          []string{"Tom Clancy"},
			FirstPublishYear: 1987,
			CoverID:          774490,
			Description:      "Jack Ryan foils a royal kidnapping.",
			Subjects:         []string{"Thrillers"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 44901301,
					Title:        "Patriot Games",
					ISBN13:       patriotISBN,
					Format:       olarchive.FormatPrint,
					Pages:        540,
					PublishYear:  1987,
				},
			},
		},
	}, olarchive.WriterOptions{})

	c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

	patriotGolden := checked(st.PutWork(model.Work{
		Key:            "/works/OL25645883W",
		Title:          "Patriot Games",
		Authors:        []string{"Tom Clancy"},
		Year:           1987,
		GenreThemes:    model.GenreFiction | model.GenreThriller,
		SeedPopularity: 50000,
		MergedOLKeys:   []string{"/works/OL449013W"},
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID:             patriotGolden.ID,
		Title:              "Patriot Games",
		OpenLibraryCoverID: 991001,
		Format:             model.FormatHardcover,
		Flags:              model.EditionFlagReference,
	}))(t)

	barchesterGolden := checked(st.PutWork(model.Work{
		Key:            "/works/OL39629416W",
		Title:          "Barchester Towers",
		Authors:        []string{"Anthony Trollope"},
		Year:           1857,
		GenreThemes:    model.GenreFiction | model.GenreLiterary,
		SeedPopularity: 48000,
		MergedOLKeys:   []string{"/works/OL109724W"},
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID:             barchesterGolden.ID,
		Title:              "Barchester Towers",
		OpenLibraryCoverID: 991002,
		Format:             model.FormatPaperback,
		Flags:              model.EditionFlagReference,
	}))(t)

	// Import CSV rows carrying L2 ISBNs under the merged duplicate work keys.
	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf", "My Rating"},
		[]string{"501", "Patriot Games", "Tom Clancy", "", "9780399132414", "read", "5"},
		[]string{"502", "Barchester Towers", "Anthony Trollope", "", "9780140432039", "read", "4"},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	if job.Status != model.ImportCompleted || job.MatchedRows != 2 || job.NeedsReviewRows != 0 {
		t.Fatalf("alias import job = %+v, want 2 matched / 0 needs review", job)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	if rows[0].ResolvedWorkID != patriotGolden.ID || rows[0].ResolvedEditionID == 0 {
		t.Fatalf("Patriot Games resolved = %+v, want canonical work %d with edition", rows[0], patriotGolden.ID)
	}
	if rows[1].ResolvedWorkID != barchesterGolden.ID || rows[1].ResolvedEditionID == 0 {
		t.Fatalf("Barchester Towers resolved = %+v, want canonical work %d with edition", rows[1], barchesterGolden.ID)
	}

	// Verify zero duplicate works were created in L1.
	if got := st.SearchWorks("Patriot Games", 10); len(got) != 1 || got[0].ID != patriotGolden.ID {
		t.Fatalf("Patriot Games L1 works = %+v, want single canonical work %d", got, patriotGolden.ID)
	}
	if got := st.SearchWorks("Barchester Towers", 10); len(got) != 1 || got[0].ID != barchesterGolden.ID {
		t.Fatalf("Barchester Towers L1 works = %+v, want single canonical work %d", got, barchesterGolden.ID)
	}

	// Verify SearchCombined deduplicates merged L2 hit against canonical L1 work.
	res := checked(c.SearchCombined(t.Context(), alice, "Patriot Games", SearchOptions{LocalOnly: true}))(t)
	if len(res.Hits) != 1 || res.Hits[0].Work.ID != patriotGolden.ID || !res.Hits[0].InLibrary {
		t.Fatalf("SearchCombined(Patriot Games) = %+v, want single canonical hit in library", res.Hits)
	}

	// Verify MaterializeOpenLibrary with merged alias key resolves to canonical L1 work without creating duplicate.
	matWork, _, err := c.MaterializeOpenLibrary(t.Context(), "/works/OL449013W", "", "")
	ok(t, err)
	if matWork.ID != patriotGolden.ID || matWork.Key != "/works/OL25645883W" {
		t.Fatalf("MaterializeOpenLibrary(alias) = %+v, want canonical %d", matWork, patriotGolden.ID)
	}

	// Verify OverlayWorkMeta resolves L2 metadata through MergedOLKeys without mutating L1.
	overlaid := c.OverlayWorkMeta(patriotGolden, model.WorkMeta{WorkID: patriotGolden.ID})
	if overlaid.Description != "Jack Ryan foils a royal kidnapping." {
		t.Fatalf("OverlayWorkMeta via MergedOLKeys = %+v", overlaid)
	}

	// Verify ListRemoteEditions resolves alias-only L2 editions for canonical key offline.
	remEds, err := c.ListRemoteEditions(t.Context(), patriotGolden.Key, 10)
	ok(t, err)
	if len(remEds) != 1 || remEds[0].OpenLibraryKey != "/books/OL44901301M" || remEds[0].WorkKey != patriotGolden.Key {
		t.Fatalf("ListRemoteEditions(alias-only canonical key) = %+v, want OL44901301M", remEds)
	}

	// Verify lazyWorkCoverID resolves alias-only L2 CoverID offline (both with full Work and bare Work.Key).
	coverID, err := c.lazyWorkCoverID(t.Context(), patriotGolden)
	ok(t, err)
	if coverID != 774490 {
		t.Fatalf("lazyWorkCoverID(patriotGolden) = %d, want 774490", coverID)
	}
	coverIDBare, err := c.lazyWorkCoverID(t.Context(), model.Work{ID: patriotGolden.ID, Key: patriotGolden.Key})
	ok(t, err)
	if coverIDBare != 774490 {
		t.Fatalf("lazyWorkCoverID(bare work) = %d, want 774490", coverIDBare)
	}
}

func TestArchiveAliasWalkAndNonOLLazyCover(t *testing.T) {
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum: 2001,
			Title:     "Canonical Empty",
			Authors:   []string{"Test Author"},
			Editions:  []olarchive.EditionRecord{{OLEditionNum: 0, Title: "Unkeyed"}},
		},
		{
			OLWorkNum: 2002,
			Title:     "Alias Empty",
			Authors:   []string{"Test Author"},
		},
		{
			OLWorkNum: 2003,
			Title:     "Alias Populated",
			Authors:   []string{"Test Author"},
			CoverID:   778899,
			Editions:  []olarchive.EditionRecord{{OLEditionNum: 200301, Title: "Usable Print", Format: olarchive.FormatPrint}},
		},
	}, olarchive.WriterOptions{})

	var coverHits int
	var workJSONPath string
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Path == "/b/id/778899-M.jpg":
				coverHits++
				return mockResp(http.StatusOK, "image/jpeg", []byte("fake-not-used")), nil
			case strings.HasPrefix(r.URL.Path, "/works/OL") && strings.HasSuffix(r.URL.Path, ".json"):
				workJSONPath = r.URL.Path
				return mockJSON(http.StatusOK, `{"covers":[321654]}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}
	// OL canonical work with empty canonical archive record + empty alias + populated alias.
	c, st, _, _, _ := setup(t, Options{DisableRemote: true, OLArchive: arch, HTTPClient: client})
	olCanonical := checked(st.PutWork(model.Work{
		Key:          "/works/OL2001W",
		Title:        "Canonical Empty",
		Authors:      []string{"Test Author"},
		MergedOLKeys: []string{"/works/OL2002W", "/works/OL2003W"},
	}))(t)
	locNoAlias := checked(st.PutWork(model.Work{
		Key:     "loc:no-alias",
		Title:   "LOC Bare",
		Authors: []string{"Test Author"},
	}))(t)

	// ListRemoteEditions walks past canonical (no usable editions) and empty alias to OL2003W.
	remEds, err := c.ListRemoteEditions(t.Context(), olCanonical.Key, 10)
	ok(t, err)
	if len(remEds) != 1 || remEds[0].OpenLibraryKey != "/books/OL200301M" {
		t.Fatalf("ListRemoteEditions(OL2001W) = %+v, want OL200301M from alias OL2003W", remEds)
	}
	// lazyWorkCoverID walks canonical + aliases when canonical lacks a cover ID.
	if got, err := c.lazyWorkCoverID(t.Context(), olCanonical); err != nil || got != 778899 {
		t.Fatalf("lazyWorkCoverID(olCanonical) = (%d, %v), want (778899, nil)", got, err)
	}
	if got, err := c.lazyWorkCoverID(t.Context(), locNoAlias); err != nil || got != 0 {
		t.Fatalf("lazyWorkCoverID(locNoAlias) = (%d, %v), want (0, nil)", got, err)
	}

	// loc: canonical work carrying valid MergedOLKeys must NOT be skipped.
	cLoc, stLoc, _, _, _ := setup(t, Options{DisableRemote: true, OLArchive: arch, HTTPClient: client})
	locWork := checked(stLoc.PutWork(model.Work{
		Key:          "loc:12345",
		Title:        "LOC Canonical",
		Authors:      []string{"Test Author"},
		MergedOLKeys: []string{"/works/OL2002W", "/works/OL2003W"},
	}))(t)
	if got, err := cLoc.lazyWorkCoverID(t.Context(), locWork); err != nil || got != 778899 {
		t.Fatalf("lazyWorkCoverID(locWork) = (%d, %v), want (778899, nil)", got, err)
	}
	if got, err := cLoc.lazyWorkCoverID(t.Context(), model.Work{ID: locWork.ID, Key: locWork.Key}); err != nil || got != 778899 {
		t.Fatalf("lazyWorkCoverID(bare locWork) = (%d, %v), want (778899, nil)", got, err)
	}
	locEds, err := cLoc.ListRemoteEditions(t.Context(), locWork.Key, 10)
	ok(t, err)
	if len(locEds) != 1 || locEds[0].OpenLibraryKey != "/books/OL200301M" {
		t.Fatalf("ListRemoteEditions(loc:12345) = %+v, want OL200301M from alias OL2003W", locEds)
	}
	if _, err := c.ListRemoteEditions(t.Context(), locNoAlias.Key, 10); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("ListRemoteEditions(loc:no-alias) err = %v, want ErrInvalid", err)
	}

	// se: canonical work carrying valid MergedOLKeys must NOT be skipped (both lazyWorkCoverID, ListRemoteEditions, and ResolveCover).
	cRem, stRem, _, _, _ := setup(t, Options{OLArchive: arch, HTTPClient: client})
	seRem := checked(stRem.PutWork(model.Work{
		Key:          "se:resolve-cover",
		Title:        "SE Resolve Cover",
		Authors:      []string{"Test Author"},
		MergedOLKeys: []string{"/works/OL2002W", "/works/OL2003W"},
	}))(t)
	if got, err := cRem.lazyWorkCoverID(t.Context(), seRem); err != nil || got != 778899 {
		t.Fatalf("lazyWorkCoverID(seRem) = (%d, %v), want (778899, nil)", got, err)
	}
	seEds, err := cRem.ListRemoteEditions(t.Context(), seRem.Key, 10)
	ok(t, err)
	if len(seEds) != 1 || seEds[0].OpenLibraryKey != "/books/OL200301M" {
		t.Fatalf("ListRemoteEditions(se:resolve-cover) = %+v, want OL200301M from alias OL2003W", seEds)
	}
	seEd := checked(stRem.PutEdition(model.Edition{
		WorkID: seRem.ID,
		Title:  "SE Resolve Cover",
		Format: model.FormatEbook,
	}))(t)
	_, _ = cRem.ResolveCover(t.Context(), seEd.ID)
	if coverHits == 0 {
		t.Fatal("ResolveCover skipped se: canonical work with valid MergedOLKeys OL alias")
	}

	// Without L2 archive, lazyWorkCoverID falls back to L3 using the first valid MergedOLKeys alias.
	cL3, stL3, _, _, _ := setup(t, Options{HTTPClient: client})
	seL3 := checked(stL3.PutWork(model.Work{
		Key:          "se:l3-alias",
		Title:        "SE L3 Alias",
		Authors:      []string{"Test Author"},
		MergedOLKeys: []string{"/works/OL9988W"},
	}))(t)
	if got, err := cL3.lazyWorkCoverID(t.Context(), seL3); err != nil || got != 321654 || workJSONPath != "/works/OL9988W.json" {
		t.Fatalf("lazyWorkCoverID(seL3) = (%d, %v) path=%q, want (321654, nil) path=/works/OL9988W.json", got, err, workJSONPath)
	}
}

func TestAudiobookASINFallbackNoiseUnicodeSecondaryAndConflicts(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})

	// Canonical L1 golden works.
	pride := checked(st.PutWork(model.Work{
		Key:            "/works/OL1001W",
		Title:          "Pride and Prejudice",
		Authors:        []string{"Jane Austen"},
		SeedPopularity: 55000,
	}))(t)
	monteCristo := checked(st.PutWork(model.Work{
		Key:            "/works/OL1002W",
		Title:          "The Count of Monte Cristo",
		Authors:        []string{"Alexandre Dumas"},
		SeedPopularity: 54000,
	}))(t)
	frankenstein := checked(st.PutWork(model.Work{
		Key:            "/works/OL1003W",
		Title:          "Frankenstein, or, The Modern Prometheus",
		Authors:        []string{"Mary Shelley"},
		SeedPopularity: 53000,
	}))(t)
	miserables := checked(st.PutWork(model.Work{
		Key:            "/works/OL1004W",
		Title:          "Les Misérables",
		Authors:        []string{"Victor Hugo"},
		SeedPopularity: 52000,
	}))(t)
	// Ambiguous close tie in L1.
	_ = checked(st.PutWork(model.Work{
		Key:            "/works/OL1005W",
		Title:          "The Secret",
		Authors:        []string{"Jane Doe"},
		SeedPopularity: 4000,
	}))(t)
	_ = checked(st.PutWork(model.Work{
		Key:            "/works/OL1006W",
		Title:          "The Secret",
		Authors:        []string{"Jane Doe"},
		SeedPopularity: 4000,
	}))(t)
	// Primary exact vs secondary de<->of precedence check: both exist, primary must win!
	primaryDe := checked(st.PutWork(model.Work{
		Key:            "/works/OL1007W",
		Title:          "Memoirs de Paris",
		Authors:        []string{"Henri Blanc"},
		SeedPopularity: 2000,
	}))(t)
	_ = checked(st.PutWork(model.Work{
		Key:            "/works/OL1008W",
		Title:          "Memoirs of Paris",
		Authors:        []string{"Henri Blanc"},
		SeedPopularity: 50000,
	}))(t)
	// GoodreadsID vs ISBN conflict setup.
	_ = checked(st.PutEdition(model.Edition{
		WorkID:      pride.ID,
		Title:       "Pride and Prejudice",
		ISBN13:      "9780141439518",
		GoodreadsID: "777",
		Format:      model.FormatPaperback,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID:      miserables.ID,
		Title:       "Les Misérables",
		ISBN13:      "9780451419439",
		GoodreadsID: "888",
		Format:      model.FormatPaperback,
	}))(t)

	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		// 1. Edition-noise stripping (imprint + unabridged) + audiobook ASIN -> matches pride (EditionID=0).
		[]string{"Pride and Prejudice Barnes & Noble Classics Edition [Unabridged]", "Jane Austen", "B08PRIDE01", "audio", "read", "2024/01/10"},
		// 2. de<->of secondary evidence + audiobook ASIN -> matches monteCristo (EditionID=0).
		[]string{"The Count de Monte Cristo", "Alexandre Dumas", "B08MONTE01", "audio", "read", "2024/01/11"},
		// 3. ", or," alternate title secondary evidence + audiobook ASIN -> matches frankenstein (EditionID=0).
		[]string{"The Modern Prometheus", "Mary Shelley", "B08FRANK01", "audio", "read", "2024/01/12"},
		// 4. Unicode-safe diacritic title + edition noise + ASIN -> matches miserables (EditionID=0).
		[]string{"Les Miserables (Penguin Classics)", "Victor Hugo", "B08MISER01", "audio", "read", "2024/01/13"},
		// 5. Primary exact match ("Memoirs de Paris") beats higher-popularity secondary ("Memoirs of Paris").
		[]string{"Memoirs de Paris", "Henri Blanc", "B08PARIS01", "audio", "read", "2024/01/14"},
		// 6. Ambiguous equal tie in L1 -> blocked as ImportRowAmbiguous.
		[]string{"The Secret", "Jane Doe", "B08SECRT01", "audio", "read", "2024/01/15"},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if job.MatchedRows != 5 || job.NeedsReviewRows != 1 {
		t.Fatalf("SG fallback job = %+v, want 5 matched / 1 needs review", job)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	wantWorks := []uint32{pride.ID, monteCristo.ID, frankenstein.ID, miserables.ID, primaryDe.ID}
	for i, wantID := range wantWorks {
		r := rows[i]
		if r.Status != model.ImportRowMatched || r.ResolvedWorkID != wantID || r.ResolvedEditionID != 0 ||
			r.RawJSON == "" || !strings.Contains(r.RawJSON, r.RawISBN) {
			t.Fatalf("row %d = %+v, want matched work %d with EditionID=0 and RawISBN preserved", i, r, wantID)
		}
	}
	if rows[5].Status != model.ImportRowAmbiguous || rows[5].ResolvedWorkID != 0 {
		t.Fatalf("ambiguous tie row 5 = %+v, want ImportRowAmbiguous", rows[5])
	}

	// Verify UserBook / ReadThrough kept EditionID=0 for work-only audiobook fallback.
	detail := checked(svc.GetBookDetail(alice, pride.ID))(t)
	if detail.UserBook.EditionID != 0 || len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].EditionID != 0 {
		t.Fatalf("work-only Pride detail = %+v, reads=%+v, want EditionID=0", detail.UserBook, detail.ReadThroughs)
	}

	// Conflicting GoodreadsID (777 -> Pride) vs ISBN-13 (9780451419439 -> Les Misérables) must stay Ambiguous!
	grConflictCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"777", "Les Misérables", "Victor Hugo", "", "9780451419439", "read"},
	)
	conflictJob := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grConflictCSV), nil))(t)
	_, conflictRows := jobRows(t, st, alice, conflictJob.ID)
	if conflictJob.Status != model.ImportNeedsReview || conflictRows[0].Status != model.ImportRowAmbiguous || conflictRows[0].ResolvedWorkID != 0 {
		t.Fatalf("conflicting GoodreadsID vs ISBN13 = job:%+v row:%+v, want ImportRowAmbiguous", conflictJob, conflictRows[0])
	}
}

func TestStoryGraphLegacyColumnsSkippedAndPreservedAcrossReRun(t *testing.T) {
	var remoteHit bool
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			remoteHit = true
			return mockJSON(http.StatusNotFound, `{}`), nil
		}),
	}
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true, HTTPClient: client})

	dune := checked(st.PutWork(model.Work{
		Key:            "/works/OL1W",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		ReadingProfile: model.DemandDemanding | model.PacePropulsive,
		ToneMask:       model.ToneAtmospheric,
	}))(t)
	duneEd := checked(st.PutEdition(model.Edition{
		WorkID: dune.ID,
		Title:  "Dune",
		ISBN13: "9780441172719",
		Format: model.FormatPaperback,
	}))(t)

	// Row 1 matches Dune by ISBN and populates moods + pace + strong-dev;
	// Row 2 is initially unmatched and populates flawed + owned=Yes + dates + review + content warnings + contributors + pages + pub year.
	sgCSV := csvFixture(t,
		[]string{
			"Title", "Authors", "Contributors", "ISBN/UID", "Format", "Read Status",
			"Date Added", "Dates Read", "Star Rating", "Review", "Moods", "Pace",
			"Character- or Plot-Driven?", "Strong Character Development?",
			"Loveable Characters?", "Diverse Characters?", "Flaws of Characters a Main Focus?",
			"Content Warning Description", "Tags", "Owned?", "Number of Pages", "Publication Year",
		},
		[]string{
			"Dune", "Frank Herbert", "", "9780441172719", "paperback", "read",
			"2024/01/05", "2024/01/10-2024/01/20", "4.5", "<p>Masterpiece</p>", "adventurous, tense", "medium",
			"", "Yes", "", "", "", "sandworms", "sci-fi-classics", "Yes", "658", "1965",
		},
		[]string{
			"Later Added Book", "New Author", "Jane Voice (Translator)", "", "hardcover", "read",
			"2024/02/01", "2024/02/02-2024/02/15", "4.25", "<div>Great read</div>", "", "",
			"", "", "", "", "Yes", "spoilers & peril", "favorites, translated", "Yes", "384", "2021",
		},
	)
	wantSkip := model.SkipColMoods | model.SkipColPace | model.SkipColStrongDev | model.SkipColFlawed

	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if job.Status != model.ImportNeedsReview || job.MatchedRows != 1 || job.NeedsReviewRows != 1 {
		t.Fatalf("initial StoryGraph job = %+v, want 1 matched / 1 needs review", job)
	}
	if job.SkippedLegacyCols != wantSkip {
		t.Fatalf("initial SkippedLegacyCols = 0x%02x, want 0x%02x", job.SkippedLegacyCols, wantSkip)
	}

	// Verify Dune preserved all non-legacy fields and did NOT populate any profile/tone overrides.
	d1 := checked(svc.GetBookDetail(alice, dune.ID))(t)
	if d1.UserBook.EditionID != duneEd.ID || d1.UserBook.Status != model.StatusFinished ||
		d1.UserBook.Rating != 18 || d1.UserBook.OwnedFormats != model.OwnPaperback ||
		d1.UserBook.AddedAt != time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC).Unix() ||
		d1.UserBook.ProfileOverrideMask != 0 || d1.UserBook.ProfileOverride != 0 ||
		d1.UserBook.ToneOverridden || d1.UserBook.ToneOverride != 0 ||
		d1.UserBookText.ReviewText != "Masterpiece" || d1.UserBookText.ContentWarningNote != "sandworms" ||
		len(d1.Shelves) != 1 || len(d1.ReadThroughs) != 1 ||
		d1.ReadThroughs[0].StartedDate != 20240110 || d1.ReadThroughs[0].EndedDate != 20240120 {
		t.Fatalf("Dune detail = %+v", d1)
	}

	// Now add "Later Added Book" to L1 and re-run review: row 2 matches AND SkippedLegacyCols must be preserved!
	later := checked(st.PutWork(model.Work{
		Key:     "/works/OL999W",
		Title:   "Later Added Book",
		Authors: []string{"New Author"},
	}))(t)
	rerunJob := checked(c.ReRunImportReview(t.Context(), alice, job.ID, nil))(t)
	if rerunJob.Status != model.ImportCompleted || rerunJob.MatchedRows != 2 || rerunJob.NeedsReviewRows != 0 {
		t.Fatalf("ReRunImportReview job = %+v, want completed 2/0", rerunJob)
	}
	if rerunJob.SkippedLegacyCols != wantSkip {
		t.Fatalf("ReRunImportReview lost SkippedLegacyCols: got 0x%02x, want 0x%02x", rerunJob.SkippedLegacyCols, wantSkip)
	}
	persistedJob, _ := jobRows(t, st, alice, job.ID)
	if persistedJob.SkippedLegacyCols != wantSkip {
		t.Fatalf("persisted SkippedLegacyCols after ReRunImportReview = 0x%02x, want 0x%02x", persistedJob.SkippedLegacyCols, wantSkip)
	}

	d2 := checked(svc.GetBookDetail(alice, later.ID))(t)
	if d2.UserBook.Status != model.StatusFinished || d2.UserBook.Rating != 17 ||
		d2.UserBook.OwnedFormats != model.OwnHardcover ||
		d2.UserBook.ProfileOverrideMask != 0 || d2.UserBook.ToneOverridden ||
		d2.UserBookText.ReviewText != "Great read" || d2.UserBookText.ContentWarningNote != "spoilers & peril" ||
		len(d2.Shelves) != 2 || len(d2.ReadThroughs) != 1 ||
		d2.ReadThroughs[0].StartedDate != 20240202 || d2.ReadThroughs[0].EndedDate != 20240215 {
		t.Fatalf("Later Added Book detail = %+v", d2)
	}

	// CSV with empty legacy columns must record SkippedLegacyCols == 0.
	emptyLegacyCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read", "Moods", "Pace", "Character- or Plot-Driven?", "Owned?"},
		[]string{"Dune", "Frank Herbert", "9780441172719", "paperback", "read", "2024/03/01", "", "   ", "", "Yes"},
	)
	cleanJob := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(emptyLegacyCSV), nil))(t)
	if cleanJob.SkippedLegacyCols != 0 {
		t.Fatalf("empty legacy cols recorded SkippedLegacyCols = 0x%02x, want 0", cleanJob.SkippedLegacyCols)
	}
	if remoteHit {
		t.Fatal("unexpected remote call with DisableRemote=true")
	}
}
