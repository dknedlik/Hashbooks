package catalog

import (
	"net/http"
	"strings"
	"sync"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func countL1Works(st *store.Store) int {
	return len(st.SearchWorks("", 0))
}

func TestImportL2StrongDedupeGoldenCases(t *testing.T) {
	// L2 archive with the three real unmerged Open Library duplicate works
	// confirmed from live wal.log (strictly ascending OLWorkNum).
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:      17274264,
			Title:          "The Mill on the Floss",
			Authors:        []string{"George Eliot"},
			SeedPopularity: 40,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 26200001,
					Title:        "The Mill on the Floss",
					ISBN13:       9780198707530,
					Format:       olarchive.FormatPrint,
					CoverID:      8810001,
				},
			},
		},
		{
			OLWorkNum:      25652767,
			Title:          "Far from the Madding Crowd (Barnes and Noble Classics Series)",
			Authors:        []string{"Thomas Hardy"},
			SeedPopularity: 25,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 26200002,
					Title:        "Far from the Madding Crowd (Barnes and Noble Classics Series)",
					ISBN13:       9781593082239,
					Format:       olarchive.FormatPrint,
					CoverID:      8810002,
				},
			},
		},
		{
			OLWorkNum:      42504916,
			Title:          "The Oresteia",
			Authors:        []string{"Aeschylus", "Robert Fagles", "William Bedell Stanford"},
			SeedPopularity: 15,
			// 0 editions in L2 (matches live wal.log SVG placeholder case).
		},
	}, olarchive.WriterOptions{})

	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

	// Seed the three golden L1 works (each with existing editions that do NOT
	// carry the incoming duplicate ISBNs, matching the 200-ISBN L1 cap).
	mill := checked(st.PutWork(model.Work{
		Key:            "/works/OL20938W",
		Title:          "The Mill on the Floss",
		Authors:        []string{"George Eliot"},
		SeedPopularity: 900,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: mill.ID,
		Title:  "The Mill on the Floss",
		ISBN13: "9780141439624",
		Format: model.FormatPaperback,
	}))(t)

	crowd := checked(st.PutWork(model.Work{
		Key:            "/works/OL44995W",
		Title:          "Far from the Madding Crowd",
		Authors:        []string{"Thomas Hardy"},
		SeedPopularity: 850,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: crowd.ID,
		Title:  "Far from the Madding Crowd",
		ISBN13: "9780141439655",
		Format: model.FormatPaperback,
	}))(t)

	oresteia := checked(st.PutWork(model.Work{
		Key:            "/works/OL10328829W",
		Title:          "Oresteia",
		Authors:        []string{"Aeschylus"},
		SeedPopularity: 800,
	}))(t)

	initialWorks := countL1Works(st)

	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"The Mill on the Floss", "George Eliot", "9780198707530", "paperback", "read", "2024/03/10"},
		[]string{"Far from the Madding Crowd", "Thomas Hardy", "9781593082239", "paperback", "read", "2024/04/12"},
		[]string{"The Oresteia", "Aeschylus", "", "paperback", "read", "2024/05/15"},
	)

	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if job.Status != model.ImportCompleted || job.MatchedRows != 3 || job.NeedsReviewRows != 0 {
		t.Fatalf("golden L2 dedupe job = %+v, want Completed 3/0", job)
	}

	_, rows := jobRows(t, st, alice, job.ID)
	if len(rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(rows))
	}

	// Row 1: The Mill on the Floss -> OL20938W, EditionID=0, RawJSON preserved.
	if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != mill.ID || rows[0].ResolvedEditionID != 0 {
		t.Fatalf("Mill row = %+v, want Matched work=%d ed=0", rows[0], mill.ID)
	}
	if !strings.Contains(rows[0].RawJSON, "9780198707530") {
		t.Fatalf("Mill row RawJSON = %q, want raw ISBN 9780198707530 preserved", rows[0].RawJSON)
	}

	// Row 2: Far from the Madding Crowd -> OL44995W, EditionID=0, RawJSON preserved.
	if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != crowd.ID || rows[1].ResolvedEditionID != 0 {
		t.Fatalf("Crowd row = %+v, want Matched work=%d ed=0", rows[1], crowd.ID)
	}
	if !strings.Contains(rows[1].RawJSON, "9781593082239") {
		t.Fatalf("Crowd row RawJSON = %q, want raw ISBN 9781593082239 preserved", rows[1].RawJSON)
	}

	// Row 3: The Oresteia -> OL10328829W.
	if rows[2].Status != model.ImportRowMatched || rows[2].ResolvedWorkID != oresteia.ID || rows[2].ResolvedEditionID != 0 {
		t.Fatalf("Oresteia row = %+v, want Matched work=%d ed=0", rows[2], oresteia.ID)
	}

	// Zero new L2 duplicate works may be materialized in L1.
	if got := countL1Works(st); got != initialWorks {
		t.Fatalf("L1 work count = %d, want %d (0 new duplicate works created)", got, initialWorks)
	}
	for _, dupKey := range []string{"/works/OL17274264W", "/works/OL25652767W", "/works/OL42504916W"} {
		if w, exists := st.FindWorkByKey(dupKey); exists {
			t.Fatalf("duplicate L2 work %s was materialized as %+v", dupKey, w)
		}
	}

	// Verify UserBooks keep EditionID=0 so the golden SE Style B covers display automatically.
	for _, tc := range []struct {
		name   string
		workID uint32
	}{
		{"Mill on the Floss", mill.ID},
		{"Far from the Madding Crowd", crowd.ID},
		{"Oresteia", oresteia.ID},
	} {
		detail := checked(svc.GetBookDetail(alice, tc.workID))(t)
		if detail.UserBook.EditionID != 0 {
			t.Errorf("%s UserBook.EditionID = %d, want 0", tc.name, detail.UserBook.EditionID)
		}
		if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].EditionID != 0 {
			t.Errorf("%s ReadThroughs = %+v, want 1 read with EditionID=0", tc.name, detail.ReadThroughs)
		}
	}
}

func TestImportL2L3StrongDedupeClassicalLeadingTheAndTranslatorNoise(t *testing.T) {
	t.Run("L2_ISBN_and_cold_index_Oresteia_with_translators_dedupes_to_golden_L1", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      42504916,
				Title:          "The Oresteia",
				Authors:        []string{"Aeschylus", "Robert Fagles", "William Bedell Stanford"},
				SeedPopularity: 15,
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 42504917,
						Title:        "The Oresteia",
						ISBN13:       9780140443332,
						Format:       olarchive.FormatPrint,
					},
				},
			},
			{
				OLWorkNum:      50000001,
				Title:          "The Iliad",
				Authors:        []string{"Homer", "Robert Fagles"},
				SeedPopularity: 10,
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 50000011,
						Title:        "The Iliad",
						ISBN13:       9780140275360,
						Format:       olarchive.FormatPrint,
					},
				},
			},
			{
				OLWorkNum:      50000002,
				Title:          "Odyssey",
				Authors:        []string{"Homer", "Emily Wilson"},
				SeedPopularity: 10,
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 50000021,
						Title:        "Odyssey",
						ISBN13:       9780393356250,
						Format:       olarchive.FormatPrint,
					},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		oresteia := checked(st.PutWork(model.Work{Key: "/works/OL10328829W", Title: "Oresteia", Authors: []string{"Aeschylus"}, SeedPopularity: 800}))(t)
		iliad := checked(st.PutWork(model.Work{Key: "/works/OL23919W", Title: "Iliad", Authors: []string{"Homer"}, SeedPopularity: 900}))(t)
		odyssey := checked(st.PutWork(model.Work{Key: "/works/OL23920W", Title: "The Odyssey", Authors: []string{"Homer"}, SeedPopularity: 900}))(t)
		initialWorks := countL1Works(st)

		// Direct unit check on the 0-edition L2 cold-index Oresteia record too.
		if canon, ok := c.dedupeResolvedWorkToL1(
			importData{
				Work:     model.Work{Title: "The Oresteia", Authors: []string{"Aeschylus"}},
				RawTitle: "The Oresteia",
			},
			model.Work{
				Key:     "/works/OL42504916W",
				Title:   "The Oresteia",
				Authors: []string{"Aeschylus", "Robert Fagles", "William Bedell Stanford"},
			},
			model.Edition{},
			model.WorkMeta{},
		); !ok || canon.ID != oresteia.ID {
			t.Fatalf("dedupeResolvedWorkToL1(The Oresteia) = (%+v, %v), want oresteia (%d)", canon, ok, oresteia.ID)
		}

		// End-to-end RunImport with ISBNs hitting L2 duplicates (bypassing Step A).
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Oresteia", "Aeschylus, Robert Fagles", "9780140443332", "paperback", "read", ""},
			[]string{"The Iliad", "Homer", "9780140275360", "paperback", "read", ""},
			[]string{"Odyssey", "Homer", "9780393356250", "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || job.MatchedRows != 3 {
			t.Fatalf("classical leading-The L2 job = %+v rows=%+v, want 3 matched", job, rows)
		}
		wantIDs := []uint32{oresteia.ID, iliad.ID, odyssey.ID}
		for i, wantID := range wantIDs {
			if rows[i].Status != model.ImportRowMatched || rows[i].ResolvedWorkID != wantID || rows[i].ResolvedEditionID != 0 {
				t.Fatalf("row[%d] = %+v, want Matched work=%d ed=0", i, rows[i], wantID)
			}
		}
		if got := countL1Works(st); got != initialWorks {
			t.Fatalf("L1 work count = %d, want %d (0 new works created)", got, initialWorks)
		}

		// Also verify Step A no-ISBN matching in both directions ("The X" <-> "X").
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Oresteia", "Aeschylus", "", "", "read"},
			[]string{"2", "The Iliad", "Homer", "", "", "read"},
			[]string{"3", "Odyssey", "Homer", "", "", "read"},
		)
		job2 := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows2 := jobRows(t, st, alice, job2.ID)
		for i, wantID := range wantIDs {
			if rows2[i].Status != model.ImportRowMatched || rows2[i].ResolvedWorkID != wantID {
				t.Fatalf("Step A row[%d] = %+v, want Matched work=%d", i, rows2[i], wantID)
			}
		}
		if got := countL1Works(st); got != initialWorks {
			t.Fatalf("after Step A L1 work count = %d, want %d", got, initialWorks)
		}
	})

	t.Run("L3_remote_ISBN_and_search_paths_dedupe_before_persisting_duplicate_work", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					return mockJSON(http.StatusOK, `{
						"ISBN:9780198707530":{"bib_key":"ISBN:9780198707530","details":{
							"key":"/books/OL26200001M","title":"The Mill on the Floss",
							"works":[{"key":"/works/OL17274264W"}],
							"authors":[{"key":"/authors/OL20001A","name":"George Eliot"}],
							"isbn_13":["9780198707530"]
						}},
						"ISBN:9781593082239":{"bib_key":"ISBN:9781593082239","details":{
							"key":"/books/OL26200002M","title":"Far from the Madding Crowd (Barnes and Noble Classics Series)",
							"works":[{"key":"/works/OL25652767W"}],
							"authors":[{"key":"/authors/OL20002A","name":"Thomas Hardy"}],
							"isbn_13":["9781593082239"]
						}}
					}`), nil
				case "/works/OL17274264W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL17274264W","title":"The Mill on the Floss","authors":[{"author":{"key":"/authors/OL20001A"}}]}`), nil
				case "/works/OL25652767W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL25652767W","title":"Far from the Madding Crowd (Barnes and Noble Classics Series)","authors":[{"author":{"key":"/authors/OL20002A"}}]}`), nil
				case "/isbn/9780140443332.json":
					return mockJSON(http.StatusOK, `{"key":"/books/OL42504917M","title":"The Oresteia","works":[{"key":"/works/OL42504916W"}],"isbn_13":["9780140443332"]}`), nil
				case "/works/OL42504916W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL42504916W","title":"The Oresteia","authors":[{"author":{"key":"/authors/OL20003A"}},{"author":{"key":"/authors/OL20004A"}},{"author":{"key":"/authors/OL20005A"}}]}`), nil
				case "/authors/OL20001A.json":
					return mockJSON(http.StatusOK, `{"name":"George Eliot"}`), nil
				case "/authors/OL20002A.json":
					return mockJSON(http.StatusOK, `{"name":"Thomas Hardy"}`), nil
				case "/authors/OL20003A.json":
					return mockJSON(http.StatusOK, `{"name":"Aeschylus"}`), nil
				case "/authors/OL20004A.json":
					return mockJSON(http.StatusOK, `{"name":"Robert Fagles"}`), nil
				case "/authors/OL20005A.json":
					return mockJSON(http.StatusOK, `{"name":"William Bedell Stanford"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		mill := checked(st.PutWork(model.Work{Key: "/works/OL20938W", Title: "The Mill on the Floss", Authors: []string{"George Eliot"}, SeedPopularity: 900}))(t)
		crowd := checked(st.PutWork(model.Work{Key: "/works/OL44995W", Title: "Far from the Madding Crowd", Authors: []string{"Thomas Hardy"}, SeedPopularity: 850}))(t)
		oresteia := checked(st.PutWork(model.Work{Key: "/works/OL10328829W", Title: "Oresteia", Authors: []string{"Aeschylus"}, SeedPopularity: 800}))(t)
		initialWorks := countL1Works(st)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss", "George Eliot", "9780198707530", "paperback", "read", ""},
			[]string{"Far from the Madding Crowd", "Thomas Hardy", "9781593082239", "paperback", "read", ""},
			[]string{"The Oresteia", "Aeschylus", "9780140443332", "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || job.MatchedRows != 3 {
			t.Fatalf("L3 remote dedupe job = %+v rows=%+v, want 3 matched", job, rows)
		}
		wantIDs := []uint32{mill.ID, crowd.ID, oresteia.ID}
		for i, wantID := range wantIDs {
			if rows[i].Status != model.ImportRowMatched || rows[i].ResolvedWorkID != wantID || rows[i].ResolvedEditionID != 0 {
				t.Fatalf("L3 row[%d] = %+v, want Matched work=%d ed=0", i, rows[i], wantID)
			}
		}
		if got := countL1Works(st); got != initialWorks {
			t.Fatalf("L3 L1 work count = %d, want %d (0 new duplicate works created)", got, initialWorks)
		}
	})

	t.Run("existing_L1_OL_key_or_MergedOLKeys_alias_still_attaches_edition_normally", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      17274264,
				Title:          "The Mill on the Floss",
				Authors:        []string{"George Eliot"},
				SeedPopularity: 40,
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 26200001,
						Title:        "The Mill on the Floss",
						ISBN13:       9780198707530,
						Format:       olarchive.FormatPrint,
					},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		mill := checked(st.PutWork(model.Work{
			Key:            "/works/OL20938W",
			MergedOLKeys:   []string{"/works/OL17274264W"},
			Title:          "The Mill on the Floss",
			Authors:        []string{"George Eliot"},
			SeedPopularity: 900,
		}))(t)
		initialWorks := countL1Works(st)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss", "George Eliot", "9780198707530", "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].ResolvedWorkID != mill.ID || rows[0].ResolvedEditionID == 0 {
			t.Fatalf("merged alias row = %+v, want Matched work=%d with attached edition", rows[0], mill.ID)
		}
		if got := countL1Works(st); got != initialWorks {
			t.Fatalf("L1 work count = %d, want %d", got, initialWorks)
		}
	})
}

func TestImportL2L3StrongDedupeNegativeGuards(t *testing.T) {
	t.Run("1_different_real_author_never_hijacks_L1", func(t *testing.T) {
		isbn := makeTestISBN13(701)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70001,
				Title:          "The Mill on the Floss",
				Authors:        []string{"Jane Austen"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700011, Title: "The Mill on the Floss", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		eliot := checked(st.PutWork(model.Work{Key: "/works/OL20938W", Title: "The Mill on the Floss", Authors: []string{"George Eliot"}, SeedPopularity: 900}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss", "Jane Austen", isbn, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == eliot.ID {
			t.Fatalf("different author hijacked Eliot L1 work (%d): row=%+v", eliot.ID, rows[0])
		}
	})

	t.Run("2_generational_suffix_mismatch_never_hijacks_L1", func(t *testing.T) {
		isbnFils := makeTestISBN13(702)
		isbnJr := makeTestISBN13(703)
		isbnFilsRow := makeTestISBN13(704)
		isbnFilsNum, _ := olarchive.ParseISBN13(isbnFils)
		isbnJrNum, _ := olarchive.ParseISBN13(isbnJr)
		isbnFilsRowNum, _ := olarchive.ParseISBN13(isbnFilsRow)

		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70002,
				Title:          "The Three Musketeers",
				Authors:        []string{"Alexandre Dumas, fils"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700021, Title: "The Three Musketeers", ISBN13: isbnFilsNum, Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum:      70003,
				Title:          "Family Legacy",
				Authors:        []string{"John Smith Jr."},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700031, Title: "Family Legacy", ISBN13: isbnJrNum, Format: olarchive.FormatPrint}},
			},
			{
				// Even if L2 dropped ", fils", CSV row explicitly says "Alexandre Dumas, fils".
				OLWorkNum:      70004,
				Title:          "La Dame aux Camelias",
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700041, Title: "La Dame aux Camelias", ISBN13: isbnFilsRowNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		dumasPere := checked(st.PutWork(model.Work{Key: "/works/OL36861W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)
		smithSr := checked(st.PutWork(model.Work{Key: "/works/OL70090W", Title: "Family Legacy", Authors: []string{"John Smith"}, SeedPopularity: 900}))(t)
		dameL1 := checked(st.PutWork(model.Work{Key: "/works/OL70091W", Title: "La Dame aux Camelias", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Three Musketeers", "Alexandre Dumas, fils", "", isbnFils, "read"},
			[]string{"2", "Family Legacy", "John Smith Jr.", "", isbnJr, "read"},
			[]string{"3", "La Dame aux Camelias", "Alexandre Dumas, fils", "", isbnFilsRow, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == dumasPere.ID {
			t.Fatalf("Dumas fils hijacked Dumas pere (%d): row=%+v", dumasPere.ID, rows[0])
		}
		if rows[1].ResolvedWorkID == smithSr.ID {
			t.Fatalf("John Smith Jr. hijacked John Smith (%d): row=%+v", smithSr.ID, rows[1])
		}
		if rows[2].ResolvedWorkID == dameL1.ID {
			t.Fatalf("CSV Dumas fils hijacked Dumas pere (%d): row=%+v", dameL1.ID, rows[2])
		}
	})

	t.Run("3_conflicting_series_pairs_never_hijacks_L1", func(t *testing.T) {
		isbn := makeTestISBN13(705)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70005,
				Title:          "Chronicle (Saga #2)",
				Authors:        []string{"Jane Writer"},
				SeriesName:     "Saga",
				SeriesPosition: "2",
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700051, Title: "Chronicle (Saga #2)", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		vol1 := checked(st.PutWork(model.Work{Key: "/works/OL70092W", Title: "Chronicle", Authors: []string{"Jane Writer"}, SeedPopularity: 900}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: vol1.ID, SeriesName: "Saga", SeriesPosition: "1"}))

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Chronicle (Saga #2)", "Jane Writer", "", isbn, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == vol1.ID {
			t.Fatalf("Series #2 hijacked Series #1 (%d): row=%+v", vol1.ID, rows[0])
		}
	})

	t.Run("4_derivatives_manga_retelling_graphic_novel_study_guide_never_hijack_L1", func(t *testing.T) {
		isbnManga := makeTestISBN13(706)
		isbnRetell := makeTestISBN13(707)
		isbnGraphic := makeTestISBN13(708)
		isbnGuide := makeTestISBN13(709)
		isbnFmtGraphic := makeTestISBN13(710)
		n1, _ := olarchive.ParseISBN13(isbnManga)
		n2, _ := olarchive.ParseISBN13(isbnRetell)
		n3, _ := olarchive.ParseISBN13(isbnGraphic)
		n4, _ := olarchive.ParseISBN13(isbnGuide)
		n5, _ := olarchive.ParseISBN13(isbnFmtGraphic)

		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 70006, Title: "The Mill on the Floss", Authors: []string{"George Eliot"},
				Editions: []olarchive.EditionRecord{{OLEditionNum: 700061, Title: "The Mill on the Floss (Manga #1)", ISBN13: n1, Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum: 70007, Title: "The Mill on the Floss (A Retelling)", Authors: []string{"George Eliot"},
				Editions: []olarchive.EditionRecord{{OLEditionNum: 700071, Title: "The Mill on the Floss (A Retelling)", ISBN13: n2, Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum: 70008, Title: "The Mill on the Floss: Graphic Novel", Authors: []string{"George Eliot"},
				Editions: []olarchive.EditionRecord{{OLEditionNum: 700081, Title: "The Mill on the Floss: Graphic Novel", ISBN13: n3, Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum: 70009, Title: "The Mill on the Floss Study Guide", Authors: []string{"George Eliot"},
				Editions: []olarchive.EditionRecord{{OLEditionNum: 700091, Title: "The Mill on the Floss Study Guide", ISBN13: n4, Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum: 70010, Title: "The Mill on the Floss", Authors: []string{"George Eliot"},
				Editions: []olarchive.EditionRecord{{OLEditionNum: 700101, Title: "The Mill on the Floss", ISBN13: n5, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		mill := checked(st.PutWork(model.Work{Key: "/works/OL20938W", Title: "The Mill on the Floss", Authors: []string{"George Eliot"}, SeedPopularity: 900}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss (Manga #1)", "George Eliot", isbnManga, "paperback", "read", ""},
			[]string{"The Mill on the Floss (A Retelling)", "George Eliot", isbnRetell, "paperback", "read", ""},
			[]string{"The Mill on the Floss: Graphic Novel", "George Eliot", isbnGraphic, "paperback", "read", ""},
			[]string{"The Mill on the Floss Study Guide", "George Eliot", isbnGuide, "paperback", "read", ""},
			[]string{"The Mill on the Floss", "George Eliot", isbnFmtGraphic, "Graphic Novel", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.ResolvedWorkID == mill.ID {
				t.Fatalf("derivative row[%d] (%q / fmt=%q) hijacked canonical Mill (%d): row=%+v",
					i, r.RawTitle, r.RawFormat, mill.ID, r)
			}
		}
	})

	t.Run("5_unrecognized_DArtagnan_sequel_never_hijacks_L1", func(t *testing.T) {
		isbn := makeTestISBN13(711)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70011,
				Title:          "Twenty Years After",
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700111, Title: "Twenty Years After", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		vol2 := checked(st.PutWork(model.Work{Key: "/works/OL36462W", Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Twenty Years After: The Sequel", "Alexandre Dumas", "", isbn, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == vol2.ID {
			t.Fatalf("unrecognized sequel hijacked canonical OL36462W (%d): row=%+v", vol2.ID, rows[0])
		}
	})

	t.Run("6_close_tie_between_two_L1_works_never_hijacked", func(t *testing.T) {
		isbn := makeTestISBN13(712)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70012,
				Title:          "The Secret",
				Authors:        []string{"Jane Doe"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700121, Title: "The Secret", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		w1 := checked(st.PutWork(model.Work{Key: "/works/OL70093W", Title: "The Secret", Authors: []string{"Jane Doe"}, SeedPopularity: 100}))(t)
		w2 := checked(st.PutWork(model.Work{Key: "/works/OL70094W", Title: "The Secret", Authors: []string{"Jane Doe"}, SeedPopularity: 95}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Secret", "Jane Doe", isbn, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == w1.ID || rows[0].ResolvedWorkID == w2.ID {
			t.Fatalf("close tie hijacked tied L1 work (%d or %d): row=%+v", w1.ID, w2.ID, rows[0])
		}
	})

	t.Run("7_conflicting_L1_edition_identifier_never_hijacked", func(t *testing.T) {
		isbn := makeTestISBN13(713)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70013,
				Title:          "The Mill on the Floss",
				Authors:        []string{"George Eliot"},
				SeedPopularity: 50,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700131, Title: "The Mill on the Floss", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		mill := checked(st.PutWork(model.Work{Key: "/works/OL20938W", Title: "The Mill on the Floss", Authors: []string{"George Eliot"}, SeedPopularity: 900}))(t)
		other := checked(st.PutWork(model.Work{Key: "/works/OL70095W", Title: "Other Work", Authors: []string{"Other Author"}, SeedPopularity: 100}))(t)
		// Attach the L2 edition's OL key to a different L1 work so the gate detects a conflicting L1 edition identifier.
		_ = checked(st.PutEdition(model.Edition{
			WorkID:         other.ID,
			Title:          "Other Work",
			OpenLibraryKey: "/books/OL700131M",
			Format:         model.FormatPaperback,
		}))(t)

		// Direct gate verification: must refuse to hijack mill when resolvedEd.OpenLibraryKey belongs to other.
		if canon, ok := c.dedupeResolvedWorkToL1(
			importData{
				Work:     model.Work{Title: "The Mill on the Floss", Authors: []string{"George Eliot"}},
				Edition:  model.Edition{ISBN13: isbn},
				RawTitle: "The Mill on the Floss",
			},
			model.Work{Key: "/works/OL70013W", Title: "The Mill on the Floss", Authors: []string{"George Eliot"}},
			model.Edition{OpenLibraryKey: "/books/OL700131M", ISBN13: isbn},
			model.WorkMeta{},
		); ok {
			t.Fatalf("dedupeResolvedWorkToL1 hijacked %+v despite conflicting L1 edition OL key", canon)
		}

		// End-to-end RunImport must flag Ambiguous (ErrConflict on persist) and never hijack mill.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss", "George Eliot", isbn, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID == mill.ID {
			t.Fatalf("conflicting L1 edition key = %+v, want Ambiguous and not mill(%d)", rows[0], mill.ID)
		}
	})

	t.Run("8_secondary_coauthor_adaptation_never_hijacks_primary_author_L1", func(t *testing.T) {
		isbn := makeTestISBN13(714)
		isbnNum, _ := olarchive.ParseISBN13(isbn)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      70014,
				Title:          "David Copperfield",
				Authors:        []string{"Malvina G. Vogel", "Charles Dickens"},
				SeedPopularity: 20,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 700141, Title: "David Copperfield", ISBN13: isbnNum, Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		dickens := checked(st.PutWork(model.Work{Key: "/works/OL201W", Title: "David Copperfield", Authors: []string{"Charles Dickens"}, SeedPopularity: 900}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"David Copperfield", "Malvina G. Vogel, Charles Dickens", isbn, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID == dickens.ID {
			t.Fatalf("secondary co-author adaptation hijacked Dickens (%d): row=%+v", dickens.ID, rows[0])
		}
	})
}

func TestLeadingTheNegativeGuards(t *testing.T) {
	t.Run("authorless_and_permissive_initial_and_secondary_author_never_match_via_leading_The", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81001W", Title: "Trial", Authors: []string{"Jane Smith"}, SeedPopularity: 500}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81002W", Title: "Iliad", Authors: []string{"Editor Name", "Homer"}, SeedPopularity: 500}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			// 1. Authorless row must never match "Trial" via stripping "The ".
			[]string{"1", "The Trial", "", "", "", "read"},
			// 2. Permissive same-initial distinct primary author (John Smith vs Jane Smith) must never match via leading "The ".
			[]string{"2", "The Trial", "John Smith", "", "", "read"},
			// 3. Initial-only author (J. Smith vs Jane Smith) must never match via leading "The ".
			[]string{"3", "The Trial", "J. Smith", "", "", "read"},
			// 4. Secondary co-author only (candidate primary is Editor Name, not Homer) must never match via leading "The ".
			[]string{"4", "The Iliad", "Homer", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status == model.ImportRowMatched || r.ResolvedWorkID != 0 {
				t.Fatalf("row[%d] (%q / %q) falsely matched via leading-The: %+v", i, r.RawTitle, r.RawAuthor, r)
			}
		}
	})

	t.Run("short_residual_titles_after_stripping_The_are_rejected", func(t *testing.T) {
		if _, ok := stripLeadingTheFolded("the x"); ok {
			t.Fatal("stripLeadingTheFolded(\"the x\") = true, want false")
		}
		if _, ok := stripLeadingTheFolded("the it"); ok {
			t.Fatal("stripLeadingTheFolded(\"the it\") = true, want false")
		}
		if _, ok := stripLeadingTheRaw("The X"); ok {
			t.Fatal("stripLeadingTheRaw(\"The X\") = true, want false")
		}
		if _, ok := stripLeadingTheRaw("The It"); ok {
			t.Fatal("stripLeadingTheRaw(\"The It\") = true, want false")
		}
		if foldedEqualIgnoringLeadingThe("the x", "x") {
			t.Fatal("foldedEqualIgnoringLeadingThe(\"the x\", \"x\") = true, want false")
		}
		if foldedEqualIgnoringLeadingThe("the it", "it") {
			t.Fatal("foldedEqualIgnoringLeadingThe(\"the it\", \"it\") = true, want false")
		}
		if !foldedEqualIgnoringLeadingThe("the art", "art") {
			t.Fatal("foldedEqualIgnoringLeadingThe(\"the art\", \"art\") = false, want true")
		}

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81010W", Title: "X", Authors: []string{"Jane Author"}, SeedPopularity: 500}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81011W", Title: "It", Authors: []string{"Stephen King"}, SeedPopularity: 500}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The X", "Jane Author", "", "", "read"},
			[]string{"2", "The It", "Stephen King", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status == model.ImportRowMatched || r.ResolvedWorkID != 0 {
				t.Fatalf("short residual row[%d] (%q) falsely matched: %+v", i, r.RawTitle, r)
			}
		}
	})

	t.Run("conflicting_subtitles_preserve_ambiguity_with_leading_The", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		// Case A: Single L1 work with conflicting inline subtitle.
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81020W", Title: "History: Part Two", Authors: []string{"Alice Writer"}, SeedPopularity: 500}))(t)
		// Case B: Single L1 work with conflicting WorkMeta.Subtitle.
		metaWork := checked(st.PutWork(model.Work{Key: "/works/OL81021W", Title: "Chronicle", Authors: []string{"Bob Writer"}, SeedPopularity: 500}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: metaWork.ID, Subtitle: "Part Two"}))
		// Case C: Two L1 works with distinct subtitles (even with 50x popularity spread) vs subtitle-less leading-The query.
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81022W", Title: "Saga: Book One", Authors: []string{"Carol Writer"}, SeedPopularity: 5000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81023W", Title: "Saga: Book Two", Authors: []string{"Carol Writer"}, SeedPopularity: 100}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The History: Part One", "Alice Writer", "", "", "read"},
			[]string{"2", "The Chronicle: Part One", "Bob Writer", "", "", "read"},
			[]string{"3", "The Saga", "Carol Writer", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status != model.ImportRowAmbiguous || r.ResolvedWorkID != 0 {
				t.Fatalf("conflicting subtitle row[%d] (%q) = %+v, want ImportRowAmbiguous", i, r.RawTitle, r)
			}
		}
	})
}

func TestDedupeResolvedWorkConflictingWorkMetaSubtitle(t *testing.T) {
	c, st, _, _, _ := setup(t, Options{DisableRemote: true})
	l1Work := checked(st.PutWork(model.Work{
		Key:            "/works/OL82001W",
		Title:          "Chronicle",
		Authors:        []string{"Jane Writer"},
		SeedPopularity: 900,
	}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: l1Work.ID, Subtitle: "Part One"}))

	l1Inline := checked(st.PutWork(model.Work{
		Key:            "/works/OL82002W",
		Title:          "Annals: Volume One",
		Authors:        []string{"Jane Writer"},
		SeedPopularity: 900,
	}))(t)

	// 1. Conflicting WorkMeta.Subtitle on incoming resolved work vs L1 WorkMeta.Subtitle -> reject dedupe.
	if canon, deduped := c.dedupeResolvedWorkToL1(
		importData{
			Work:     model.Work{Title: "Chronicle", Authors: []string{"Jane Writer"}},
			RawTitle: "Chronicle",
		},
		model.Work{Key: "/works/OL82091W", Title: "Chronicle", Authors: []string{"Jane Writer"}},
		model.Edition{},
		model.WorkMeta{Subtitle: "Part Two"},
	); deduped {
		t.Fatalf("dedupeResolvedWorkToL1 matched %+v despite conflicting WorkMeta.Subtitle (Part Two vs Part One)", canon)
	}

	// 2. Conflicting WorkMeta.Subtitle on incoming work vs L1 inline title subtitle -> reject dedupe.
	if canon, deduped := c.dedupeResolvedWorkToL1(
		importData{
			Work:     model.Work{Title: "Annals", Authors: []string{"Jane Writer"}},
			RawTitle: "Annals",
		},
		model.Work{Key: "/works/OL82092W", Title: "Annals", Authors: []string{"Jane Writer"}},
		model.Edition{},
		model.WorkMeta{Subtitle: "Volume Two"},
	); deduped {
		t.Fatalf("dedupeResolvedWorkToL1 matched %+v despite conflicting WorkMeta.Subtitle vs inline subtitle", canon)
	}

	// 3. Matching WorkMeta.Subtitle (ignoring punctuation/case) -> allow dedupe.
	if canon, deduped := c.dedupeResolvedWorkToL1(
		importData{
			Work:     model.Work{Title: "Chronicle", Authors: []string{"Jane Writer"}},
			RawTitle: "Chronicle",
		},
		model.Work{Key: "/works/OL82093W", Title: "Chronicle", Authors: []string{"Jane Writer"}},
		model.Edition{},
		model.WorkMeta{Subtitle: "  part one! "},
	); !deduped || canon.ID != l1Work.ID {
		t.Fatalf("dedupeResolvedWorkToL1 matching WorkMeta.Subtitle = (%+v, %v), want l1Work(%d)", canon, deduped, l1Work.ID)
	}

	// 4. Empty incoming WorkMeta.Subtitle -> still allows dedupe when non-conflicting.
	if canon, deduped := c.dedupeResolvedWorkToL1(
		importData{
			Work:     model.Work{Title: "Annals", Authors: []string{"Jane Writer"}},
			RawTitle: "Annals",
		},
		model.Work{Key: "/works/OL82094W", Title: "Annals", Authors: []string{"Jane Writer"}},
		model.Edition{},
		model.WorkMeta{},
	); !deduped || canon.ID != l1Inline.ID {
		t.Fatalf("dedupeResolvedWorkToL1 empty incoming subtitle = (%+v, %v), want l1Inline(%d)", canon, deduped, l1Inline.ID)
	}
}

func TestConcurrentL3DedupeRaceSingleWorkInserted(t *testing.T) {
	isbn1 := makeTestISBN13(851)
	isbn2 := makeTestISBN13(852)

	// Barrier synchronizes both concurrent L3 workers so both complete their
	// remote /works/OL91000{1,2}W.json fetches while L1 is still empty, forcing
	// both to enter persistResolvedBookWithDedupe concurrently.
	var barrierMu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	waitBarrier := func() {
		barrierMu.Lock()
		arrived++
		if arrived == 2 {
			close(release)
		}
		barrierMu.Unlock()
		<-release
	}

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/books":
				// Force fallback to /isbn/<isbn>.json so both workers fetch independently.
				return mockJSON(http.StatusOK, `{}`), nil
			case "/isbn/" + isbn1 + ".json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL910001M","title":"The Mill on the Floss","works":[{"key":"/works/OL910001W"}],"isbn_13":["`+isbn1+`"]}`), nil
			case "/isbn/" + isbn2 + ".json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL910002M","title":"The Mill on the Floss","works":[{"key":"/works/OL910002W"}],"isbn_13":["`+isbn2+`"]}`), nil
			case "/works/OL910001W.json":
				waitBarrier()
				return mockJSON(http.StatusOK, `{"key":"/works/OL910001W","title":"The Mill on the Floss","authors":[{"author":{"key":"/authors/OL91001A"}}]}`), nil
			case "/works/OL910002W.json":
				waitBarrier()
				return mockJSON(http.StatusOK, `{"key":"/works/OL910002W","title":"The Mill on the Floss","authors":[{"author":{"key":"/authors/OL91001A"}}]}`), nil
			case "/authors/OL91001A.json":
				return mockJSON(http.StatusOK, `{"name":"George Eliot"}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	if got := countL1Works(st); got != 0 {
		t.Fatalf("initial L1 works = %d, want 0", got)
	}

	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"The Mill on the Floss", "George Eliot", isbn1, "paperback", "read", ""},
		[]string{"The Mill on the Floss", "George Eliot", isbn2, "paperback", "read", ""},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if job.Status != model.ImportCompleted || job.MatchedRows != 2 || len(rows) != 2 {
		t.Fatalf("concurrent L3 dedupe job = %+v rows=%+v, want Completed 2 matched", job, rows)
	}
	if rows[0].ResolvedWorkID == 0 || rows[0].ResolvedWorkID != rows[1].ResolvedWorkID {
		t.Fatalf("concurrent workers created divergent works: row0=%+v row1=%+v", rows[0], rows[1])
	}
	if got := countL1Works(st); got != 1 {
		t.Fatalf("L1 work count after concurrent L3 race = %d, want 1 (no duplicate work inserted)", got)
	}
	// One row persisted the winning edition; the concurrent second row redirected work-only (EditionID=0).
	if (rows[0].ResolvedEditionID == 0) == (rows[1].ResolvedEditionID == 0) {
		t.Fatalf("expected exactly one row with edition and one redirected work-only: row0.Ed=%d row1.Ed=%d",
			rows[0].ResolvedEditionID, rows[1].ResolvedEditionID)
	}
}

func TestStrictMatchingSubtitleConflictAndRemoteDominance(t *testing.T) {
	t.Run("singleton_local_workmeta_subtitle_conflict_blocked_in_strict_fallback", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		metaWork := checked(st.PutWork(model.Work{
			Key:            "/works/OL92001W",
			Title:          "Chronicle",
			Authors:        []string{"Bob Writer"},
			SeedPopularity: 500,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: metaWork.ID, Subtitle: "Part Two"}))

		isbn := makeTestISBN13(921)
		data := importData{
			Work:     model.Work{Title: "The Chronicle: Part One", Authors: []string{"Bob Writer"}},
			Edition:  model.Edition{ISBN13: isbn},
			RawTitle: "The Chronicle: Part One",
		}
		if w, status, ok := c.matchLocalStrongWorkOnly(data); !ok || status != model.ImportRowAmbiguous || w.ID != 0 {
			t.Fatalf("matchLocalStrongWorkOnly singleton subtitle conflict = (%+v, %v, %v), want Ambiguous", w, status, ok)
		}
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL92001W", Title: "Chronicle", Authors: []string{"Bob Writer"}}, EditionCount: 50},
		}, data); hit.Work.Key != "" || !amb {
			t.Fatalf("pickStrictRemoteHit singleton subtitle conflict = (%+v, %v), want ambiguous empty hit", hit, amb)
		}

		// End-to-end offline CSV import with unresolved ISBN must stay Ambiguous.
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Chronicle: Part One", "Bob Writer", "", isbn, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if len(rows) != 1 || rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("strict offline ISBN row = %+v, want ImportRowAmbiguous with WorkID=0", rows)
		}
	})

	t.Run("strict_remote_dominance_blocked_by_subtitle_conflict", func(t *testing.T) {
		c, st, _, _, _ := setup(t, Options{DisableRemote: true})
		partOne := checked(st.PutWork(model.Work{
			Key:            "/works/OL92011W",
			Title:          "Chronicle",
			Authors:        []string{"Bob Writer"},
			SeedPopularity: 5000,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: partOne.ID, Subtitle: "Part One"}))
		partTwo := checked(st.PutWork(model.Work{
			Key:            "/works/OL92012W",
			Title:          "Chronicle",
			Authors:        []string{"Bob Writer"},
			SeedPopularity: 100,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: partTwo.ID, Subtitle: "Part Two"}))

		// Case 1: Subtitle-less query with 10x edition-count dominance across conflicting WorkMeta.Subtitle works.
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL92011W", Title: "Chronicle", Authors: []string{"Bob Writer"}}, EditionCount: 50},
			{Work: model.Work{Key: "/works/OL92012W", Title: "Chronicle", Authors: []string{"Bob Writer"}}, EditionCount: 5},
		}, importData{
			Work:     model.Work{Title: "The Chronicle", Authors: []string{"Bob Writer"}},
			Edition:  model.Edition{ISBN13: makeTestISBN13(922)},
			RawTitle: "The Chronicle",
		}); hit.Work.Key != "" || !amb {
			t.Fatalf("pickStrictRemoteHit dominant conflicting WorkMeta.Subtitle = (%+v, %v), want ambiguous empty hit", hit, amb)
		}

		// Case 2: Subtitled query against dominant conflicting WorkMeta.Subtitle hit + subtitle-less hit.
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL92012W", Title: "Chronicle", Authors: []string{"Bob Writer"}}, EditionCount: 50},
			{Work: model.Work{Key: "/works/OL92013W", Title: "Chronicle", Authors: []string{"Bob Writer"}}, EditionCount: 5},
		}, importData{
			Work:     model.Work{Title: "The Chronicle: Part One", Authors: []string{"Bob Writer"}},
			Edition:  model.Edition{ISBN13: makeTestISBN13(923)},
			RawTitle: "The Chronicle: Part One",
		}); hit.Work.Key != "" || !amb {
			t.Fatalf("pickStrictRemoteHit subtitled query vs dominant conflicting hit = (%+v, %v), want ambiguous empty hit", hit, amb)
		}

		// Case 3: Remote work with conflicting inline subtitle masked by subtitle-less Edition.Title.
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{
				Work:         model.Work{Key: "/works/OL92014W", Title: "Chronicle: Part Two", Authors: []string{"Bob Writer"}},
				Edition:      model.Edition{Title: "Chronicle"},
				EditionCount: 50,
			},
		}, importData{
			Work:     model.Work{Title: "The Chronicle: Part One", Authors: []string{"Bob Writer"}},
			Edition:  model.Edition{ISBN13: makeTestISBN13(924)},
			RawTitle: "The Chronicle: Part One",
		}); hit.Work.Key != "" || !amb {
			t.Fatalf("pickStrictRemoteHit edition title masking conflicting work subtitle = (%+v, %v), want ambiguous empty hit", hit, amb)
		}
	})

	t.Run("strict_remote_end_to_end_rejects_resolved_workmeta_subtitle_conflict", func(t *testing.T) {
		isbn := makeTestISBN13(925)
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					return mockJSON(http.StatusOK, `{}`), nil
				case "/isbn/" + isbn + ".json":
					return mockJSON(http.StatusNotFound, `{}`), nil
				case "/search.json":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL92021W","title":"Chronicle","author_name":["Bob Writer"],"edition_count":20}
					]}`), nil
				case "/works/OL92021W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL92021W","title":"Chronicle","subtitle":"Part Two","authors":[{"author":{"key":"/authors/OL92021A"}}]}`), nil
				case "/authors/OL92021A.json":
					return mockJSON(http.StatusOK, `{"name":"Bob Writer"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Chronicle: Part One", "Bob Writer", "", isbn, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if len(rows) != 1 || rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("remote WorkMeta.Subtitle conflict row = %+v, want ImportRowAmbiguous", rows)
		}
		if got := countL1Works(st); got != 0 {
			t.Fatalf("L1 works materialized = %d, want 0", got)
		}
	})
}

func TestConcurrentL3DedupeSerializedWithWorkMetaSubtitle(t *testing.T) {
	t.Run("dedupe_callback_runs_under_writeMu", func(t *testing.T) {
		c, _, _, _, _ := setup(t, Options{DisableRemote: true})
		var bookLocked, workOnlyLocked bool
		_, _, _, err := c.persistResolvedBookWithDedupe(
			t.Context(),
			SearchHit{Work: model.Work{Key: "/works/OL93001W", Title: "Chronicle", Authors: []string{"Bob Writer"}}},
			model.WorkMeta{Subtitle: "Part One"},
			SearchHit{},
			func(model.Work, model.Edition, model.WorkMeta) (model.Work, bool) {
				if c.writeMu.TryLock() {
					c.writeMu.Unlock()
					bookLocked = false
				} else {
					bookLocked = true
				}
				return model.Work{}, false
			},
		)
		ok(t, err)
		if !bookLocked {
			t.Fatalf("persistResolvedBookWithDedupe ran dedupe without holding writeMu")
		}

		_, _, err = c.persistResolvedWorkOnlyWithDedupe(
			t.Context(),
			SearchHit{Work: model.Work{Key: "/works/OL93002W", Title: "Chronicle", Authors: []string{"Bob Writer"}}},
			model.WorkMeta{Subtitle: "Part Two"},
			func(model.Work, model.Edition, model.WorkMeta) (model.Work, bool) {
				if c.writeMu.TryLock() {
					c.writeMu.Unlock()
					workOnlyLocked = false
				} else {
					workOnlyLocked = true
				}
				return model.Work{}, false
			},
		)
		ok(t, err)
		if !workOnlyLocked {
			t.Fatalf("persistResolvedWorkOnlyWithDedupe ran dedupe without holding writeMu")
		}
	})

	t.Run("concurrent_works_with_conflicting_subtitles_do_not_cross_dedupe", func(t *testing.T) {
		isbn1 := makeTestISBN13(931)
		isbn2 := makeTestISBN13(932)

		var barrierMu sync.Mutex
		arrived := 0
		release := make(chan struct{})
		waitBarrier := func() {
			barrierMu.Lock()
			arrived++
			if arrived == 2 {
				close(release)
			}
			barrierMu.Unlock()
			<-release
		}

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					return mockJSON(http.StatusOK, `{}`), nil
				case "/isbn/" + isbn1 + ".json":
					return mockJSON(http.StatusOK, `{"key":"/books/OL930101M","title":"Chronicle","works":[{"key":"/works/OL930101W"}],"isbn_13":["`+isbn1+`"]}`), nil
				case "/isbn/" + isbn2 + ".json":
					return mockJSON(http.StatusOK, `{"key":"/books/OL930102M","title":"Chronicle","works":[{"key":"/works/OL930102W"}],"isbn_13":["`+isbn2+`"]}`), nil
				case "/works/OL930101W.json":
					waitBarrier()
					return mockJSON(http.StatusOK, `{"key":"/works/OL930101W","title":"Chronicle","subtitle":"Part One","authors":[{"author":{"key":"/authors/OL93010A"}}]}`), nil
				case "/works/OL930102W.json":
					waitBarrier()
					return mockJSON(http.StatusOK, `{"key":"/works/OL930102W","title":"Chronicle","subtitle":"Part Two","authors":[{"author":{"key":"/authors/OL93010A"}}]}`), nil
				case "/authors/OL93010A.json":
					return mockJSON(http.StatusOK, `{"name":"Bob Writer"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Chronicle", "Bob Writer", isbn1, "paperback", "read", ""},
			[]string{"Chronicle", "Bob Writer", isbn2, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || job.MatchedRows != 2 || len(rows) != 2 {
			t.Fatalf("concurrent subtitle race job = %+v rows=%+v, want Completed 2 matched", job, rows)
		}
		if rows[0].ResolvedWorkID == 0 || rows[1].ResolvedWorkID == 0 || rows[0].ResolvedWorkID == rows[1].ResolvedWorkID {
			t.Fatalf("concurrent workers falsely deduped conflicting subtitles: row0=%+v row1=%+v", rows[0], rows[1])
		}
		if got := countL1Works(st); got != 2 {
			t.Fatalf("L1 work count = %d, want 2", got)
		}
		m0, ok0 := st.GetWorkMeta(rows[0].ResolvedWorkID)
		m1, ok1 := st.GetWorkMeta(rows[1].ResolvedWorkID)
		if !ok0 || !ok1 || m0.Subtitle != "Part One" || m1.Subtitle != "Part Two" {
			t.Fatalf("persisted subtitles = (%+v,%v) (%+v,%v), want Part One / Part Two", m0, ok0, m1, ok1)
		}
	})
}
