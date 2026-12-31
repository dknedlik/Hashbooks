package catalog

import (
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func countL1Works(st *store.Store) int {
	return len(st.SearchWorks("", 0))
}

func TestImportL2StrongDedupeGoldenCases(t *testing.T) {
	// L2 archive with three unmerged Open Library duplicate works (ascending OLWorkNum).
	// Under Stage 4.3a, Step 3 resolves these directly to the canonical L1 works without
	// consulting L2 or mutating global L1.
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
		},
	}, olarchive.WriterOptions{})

	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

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

	if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != mill.ID || rows[0].ResolvedEditionID != 0 {
		t.Fatalf("Mill row = %+v, want Matched work=%d ed=0", rows[0], mill.ID)
	}
	if !strings.Contains(rows[0].RawJSON, "9780198707530") {
		t.Fatalf("Mill row RawJSON = %q, want raw ISBN 9780198707530 preserved", rows[0].RawJSON)
	}

	if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != crowd.ID || rows[1].ResolvedEditionID != 0 {
		t.Fatalf("Crowd row = %+v, want Matched work=%d ed=0", rows[1], crowd.ID)
	}
	if !strings.Contains(rows[1].RawJSON, "9781593082239") {
		t.Fatalf("Crowd row RawJSON = %q, want raw ISBN 9781593082239 preserved", rows[1].RawJSON)
	}

	if rows[2].Status != model.ImportRowMatched || rows[2].ResolvedWorkID != oresteia.ID || rows[2].ResolvedEditionID != 0 {
		t.Fatalf("Oresteia row = %+v, want Matched work=%d ed=0", rows[2], oresteia.ID)
	}

	if got := countL1Works(st); got != initialWorks {
		t.Fatalf("L1 work count = %d, want %d (0 new duplicate works created)", got, initialWorks)
	}
	for _, dupKey := range []string{"/works/OL17274264W", "/works/OL25652767W", "/works/OL42504916W"} {
		if w, exists := st.FindWorkByKey(dupKey); exists {
			t.Fatalf("duplicate L2 work %s was materialized as %+v", dupKey, w)
		}
	}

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
	t.Run("L2_ISBN_and_cold_index_Oresteia_with_translators_resolves_to_golden_L1", func(t *testing.T) {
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

		// Also verify no-ISBN matching in both directions ("The X" <-> "X").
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
				t.Fatalf("no-ISBN row[%d] = %+v, want Matched work=%d", i, rows2[i], wantID)
			}
		}
		if got := countL1Works(st); got != initialWorks {
			t.Fatalf("after no-ISBN L1 work count = %d, want %d", got, initialWorks)
		}
	})

	t.Run("existing_L1_MergedOLKeys_alias_resolves_without_global_mutation", func(t *testing.T) {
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
		_ = checked(st.PutEdition(model.Edition{
			WorkID: mill.ID,
			Title:  "The Mill on the Floss",
			Format: model.FormatPaperback,
			Flags:  model.EditionFlagReference,
		}))(t)
		initialWorks := countL1Works(st)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Mill on the Floss", "George Eliot", "9780198707530", "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].ResolvedWorkID != mill.ID || rows[0].ResolvedEditionID == 0 {
			t.Fatalf("merged alias row = %+v, want Matched work=%d with user-local delta edition", rows[0], mill.ID)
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

	t.Run("6_close_tie_between_two_L1_works_stays_ambiguous_never_consults_L2", func(t *testing.T) {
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
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID == w1.ID || rows[0].ResolvedWorkID == w2.ID {
			t.Fatalf("close tie = %+v, want ImportRowAmbiguous and never hijacking (%d or %d)", rows[0], w1.ID, w2.ID)
		}
	})
}

func TestLeadingTheNegativeGuards(t *testing.T) {
	t.Run("authorless_and_permissive_initial_never_match_via_leading_The", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81001W", Title: "Trial", Authors: []string{"Jane Smith"}, SeedPopularity: 500}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Trial", "", "", "", "read"},
			[]string{"2", "The Trial", "John Smith", "", "", "read"},
			[]string{"3", "The Trial", "J. Smith", "", "", "read"},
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
		if _, ok := StripLeadingTheFolded("the x"); ok {
			t.Fatal("StripLeadingTheFolded(\"the x\") = true, want false")
		}
		if _, ok := StripLeadingTheFolded("the it"); ok {
			t.Fatal("StripLeadingTheFolded(\"the it\") = true, want false")
		}
		if got, ok := StripLeadingTheFolded("the art"); !ok || got != "art" {
			t.Fatalf("StripLeadingTheFolded(\"the art\") = (%q, %v), want (\"art\", true)", got, ok)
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

	t.Run("conflicting_subtitles_rejected_in_main_title_fallback", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL81020W", Title: "History: Part Two", Authors: []string{"Alice Writer"}, SeedPopularity: 500}))(t)
		metaWork := checked(st.PutWork(model.Work{Key: "/works/OL81021W", Title: "Chronicle", Authors: []string{"Bob Writer"}, SeedPopularity: 500}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: metaWork.ID, Subtitle: "Part Two"}))

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The History: Part One", "Alice Writer", "", "", "read"},
			[]string{"2", "The Chronicle: Part One", "Bob Writer", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status == model.ImportRowMatched || r.ResolvedWorkID != 0 {
				t.Fatalf("conflicting subtitle row[%d] (%q) falsely matched: %+v", i, r.RawTitle, r)
			}
		}
	})
}
