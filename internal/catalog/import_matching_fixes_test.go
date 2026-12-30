package catalog

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestTitleCleaningAlternateAndDerivativeHelpers(t *testing.T) {
	cleanCases := [][2]string{
		{"Blood Royal: Or, The Son of Milady (The Musketeers Cycle)", "Blood Royal: Or, The Son of Milady"},
		{"David Copperfield [adaptation]", "David Copperfield"},
		{"The Three Musketeers (The Musketeers Cycle, #1) [Unabridged]", "The Three Musketeers"},
		{"Book Title (Outer (Inner))", "Book Title"},
		{"(Parenthetical Only)", "(Parenthetical Only)"},
		{"[Bracketed Only]", "[Bracketed Only]"},
		{"Title (Middle) Continued", "Title (Middle) Continued"},
		{"Title (unclosed", "Title (unclosed"},
		{"  Spaces   (Trailing)  ", "Spaces"},
	}
	for _, tc := range cleanCases {
		if got := cleanSearchTitle(tc[0]); got != tc[1] {
			t.Errorf("cleanSearchTitle(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	altCases := []struct {
		in   string
		want []string
	}{
		{"Blood Royal: Or, The Son of Milady (The Musketeers Cycle)", []string{"The Son of Milady"}},
		{"Frankenstein; or, The Modern Prometheus", []string{"The Modern Prometheus"}},
		{"Frankenstein; or The Modern Prometheus", []string{"The Modern Prometheus"}},
		{"Blood Meridian, or, the Evening Redness in the West", []string{"the Evening Redness in the West"}},
		{"Moby-Dick or, The Whale", []string{"The Whale"}},
		{"Title: Or Another Name", []string{"Another Name"}},
		{"Title: Original Sin", nil},
		{"Do or Die", nil},
		{"War and Peace", nil},
	}
	for _, tc := range altCases {
		if got := alternateTitles(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("alternateTitles(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	derivTrue := []string{
		"David Copperfield [adaptation]",
		"David Copperfield (Adaptation)",
		"The Three Musketeers, adapted by Malvina G. Vogel",
		"David Copperfield: An Abridged Adaptation",
		"The Three Musketeers retold by Jane Doe",
		"Dune: The Graphic Novel Adaptation",
		"SparkNotes: Bleak House",
		"CliffsNotes on Dickens's Bleak House",
		"Bleak House Study Guide",
		"War and Peace: Summary and Analysis",
		"War and Peace: Summary & Analysis",
	}
	for _, s := range derivTrue {
		if !isDerivativeTitle(s) {
			t.Errorf("isDerivativeTitle(%q) = false, want true", s)
		}
	}

	derivFalse := []string{
		"Adaptation",
		"The Adaptation",
		"David Copperfield",
		"Bleak House",
		"The Three Musketeers",
		"Les trois Mousquetaires",
		"War and Peace",
		"Blood Royal: Or, The Son of Milady (The Musketeers Cycle)",
	}
	for _, s := range derivFalse {
		if isDerivativeTitle(s) {
			t.Errorf("isDerivativeTitle(%q) = true, want false", s)
		}
	}
}

func TestImportRow20DavidCopperfieldAutoMatchesDickens(t *testing.T) {
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
	dickens := checked(st.PutWork(model.Work{
		Key:            "/works/OL201W",
		Title:          "David Copperfield",
		Authors:        []string{"Charles Dickens"},
		SeedPopularity: 400,
	}))(t)
	adapt := checked(st.PutWork(model.Work{
		Key:            "/works/OL202W",
		Title:          "David Copperfield [adaptation]",
		Authors:        []string{"Malvina G. Vogel", "Charles Dickens"},
		SeedPopularity: 10,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: adapt.ID,
		Title:  "David Copperfield",
		Format: model.FormatPaperback,
	}))(t)
	ochojski := checked(st.PutWork(model.Work{
		Key:            "/works/OL203W",
		Title:          "David Copperfield",
		Authors:        []string{"Paul M. Ochojski"},
		SeedPopularity: 5,
	}))(t)
	magician := checked(st.PutWork(model.Work{
		Key:            "/works/OL204W",
		Title:          "David Copperfield",
		Authors:        []string{"David Copperfield"},
		SeedPopularity: 20,
	}))(t)

	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"20", "David Copperfield", "Charles Dickens", "", "", "read"},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != dickens.ID {
		t.Fatalf("Row 20 David Copperfield = job:%+v row:%+v, want matched to Dickens (%d)", job, rows[0], dickens.ID)
	}

	cands := c.FindLocalReviewCandidates("David Copperfield", "Charles Dickens", 5)
	if len(cands) != 2 || cands[0].ID != dickens.ID || cands[1].ID != adapt.ID {
		t.Fatalf("FindLocalReviewCandidates(David Copperfield) = %+v, want [Dickens(%d), adapt(%d)] without Ochojski(%d)/magician(%d)",
			cands, dickens.ID, adapt.ID, ochojski.ID, magician.ID)
	}
}

func TestImportRow26BleakHouseAutoMatchesDickens(t *testing.T) {
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
	dickens := checked(st.PutWork(model.Work{
		Key:            "/works/OL261W",
		Title:          "Bleak House",
		Authors:        []string{"Charles Dickens"},
		SeedPopularity: 350,
	}))(t)
	hawthorn := checked(st.PutWork(model.Work{
		Key:            "/works/OL262W",
		Title:          "Bleak House",
		Authors:        []string{"Jeremy Hawthorn"},
		SeedPopularity: 15,
	}))(t)
	studyGuide := checked(st.PutWork(model.Work{
		Key:            "/works/OL263W",
		Title:          "Bleak House: Study Guide",
		Authors:        []string{"Jeremy Hawthorn", "Charles Dickens"},
		SeedPopularity: 5,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: studyGuide.ID,
		Title:  "Bleak House",
		Format: model.FormatPaperback,
	}))(t)

	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"26", "Bleak House", "Charles Dickens", "", "", "read"},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != dickens.ID {
		t.Fatalf("Row 26 Bleak House = job:%+v row:%+v, want matched to Dickens (%d)", job, rows[0], dickens.ID)
	}

	cands := c.FindLocalReviewCandidates("Bleak House", "Charles Dickens", 5)
	for _, w := range cands {
		if w.ID == hawthorn.ID {
			t.Fatalf("FindLocalReviewCandidates(Bleak House) leaked non-author work Jeremy Hawthorn: %+v", cands)
		}
	}
	if len(cands) == 0 || cands[0].ID != dickens.ID {
		t.Fatalf("FindLocalReviewCandidates(Bleak House) = %+v, want Dickens (%d) first", cands, dickens.ID)
	}
}

func TestImportRow19ThreeMusketeersCanonicalAndReviewCandidates(t *testing.T) {
	t.Run("L1 auto-matches canonical Les trois Mousquetaires and review drops Disney", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		canonical := checked(st.PutWork(model.Work{
			Key:            "/works/OL191W",
			Title:          "Les trois Mousquetaires",
			Authors:        []string{"Alexandre Dumas"},
			SeedPopularity: 800,
		}))(t)
		_ = checked(st.PutEdition(model.Edition{
			WorkID: canonical.ID,
			Title:  "The Three Musketeers",
			Format: model.FormatPaperback,
		}))(t)
		// Tiny English-titled duplicate stub must NOT beat canonical via Work.Title vs Edition.Title.
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL192W",
			Title:          "The Three Musketeers",
			Authors:        []string{"Alexandre Dumas"},
			SeedPopularity: 5,
		}))(t)
		// Three adaptations + Walt Disney non-author work.
		adapt1 := checked(st.PutWork(model.Work{
			Key:            "/works/OL193W",
			Title:          "The Three Musketeers [adaptation]",
			Authors:        []string{"Alexandre Dumas"},
			SeedPopularity: 12,
		}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: adapt1.ID, Title: "The Three Musketeers", Format: model.FormatPaperback}))(t)
		adapt2 := checked(st.PutWork(model.Work{
			Key:            "/works/OL194W",
			Title:          "The Three Musketeers: Graphic Novel Adaptation",
			Authors:        []string{"Alexandre Dumas"},
			SeedPopularity: 8,
		}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: adapt2.ID, Title: "The Three Musketeers", Format: model.FormatPaperback}))(t)
		adapt3 := checked(st.PutWork(model.Work{
			Key:            "/works/OL195W",
			Title:          "The Three Musketeers, adapted by Malvina G. Vogel",
			Authors:        []string{"Malvina G. Vogel", "Alexandre Dumas"},
			SeedPopularity: 6,
		}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: adapt3.ID, Title: "The Three Musketeers", Format: model.FormatPaperback}))(t)
		disney := checked(st.PutWork(model.Work{
			Key:            "/works/OL196W",
			Title:          "The Three Musketeers",
			Authors:        []string{"Walt Disney"},
			SeedPopularity: 300,
		}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"19", "The Three Musketeers", "Alexandre Dumas", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != canonical.ID {
			t.Fatalf("Row 19 Three Musketeers = job:%+v row:%+v, want matched to Les trois Mousquetaires (%d)", job, rows[0], canonical.ID)
		}

		cands := c.FindLocalReviewCandidates("The Three Musketeers", "Alexandre Dumas", 5)
		if len(cands) == 0 || cands[0].ID != canonical.ID {
			t.Fatalf("FindLocalReviewCandidates(Three Musketeers) = %+v, want canonical (%d) first", cands, canonical.ID)
		}
		seenAdapt := false
		for _, w := range cands {
			if w.ID == disney.ID {
				t.Fatalf("FindLocalReviewCandidates(Three Musketeers) included Disney: %+v", cands)
			}
			if isDerivativeTitle(w.Title) {
				seenAdapt = true
			} else if seenAdapt {
				t.Fatalf("non-derivative work %q appeared after derivative work: %+v", w.Title, cands)
			}
		}
	})

	t.Run("L3 pickCanonicalHit drops adaptations, requires title corroboration, and preserves exact matches", func(t *testing.T) {
		hits := []SearchHit{
			{Work: model.Work{Key: "/works/OL1W", Title: "The Three Musketeers", Authors: []string{"Walt Disney"}}, EditionCount: 30},
			{Work: model.Work{Key: "/works/OL2W", Title: "The Three Musketeers [adaptation]", Authors: []string{"Alexandre Dumas"}}, EditionCount: 4},
			{Work: model.Work{Key: "/works/OL3W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}, EditionCount: 1},
			{
				Work:         model.Work{Key: "/works/OL4W", Title: "Les trois Mousquetaires", Authors: []string{"Alexandre Dumas"}},
				Edition:      model.Edition{Title: "The Three Musketeers"},
				EditionCount: 520,
			},
		}
		got, amb := pickCanonicalHit(hits, "The Three Musketeers", []string{"Alexandre Dumas"})
		if amb || got.Work.Key != "/works/OL4W" {
			t.Fatalf("pickCanonicalHit with corroborating edition title = %+v amb=%v, want /works/OL4W amb=false", got, amb)
		}

		// Regression: an exact title match with 1-2 editions (e.g. "Dune Messiah" with 2 editions)
		// must NEVER be replaced by an unrelated popular work by the same author ("Dune" with 50 editions).
		for _, edCount := range []int{1, 2, 10} {
			sequelHits := []SearchHit{
				{Work: model.Work{Key: "/works/OL10W", Title: "Dune", Authors: []string{"Frank Herbert"}}, EditionCount: 50},
				{Work: model.Work{Key: "/works/OL11W", Title: "Dune Messiah", Authors: []string{"Frank Herbert"}}, EditionCount: edCount},
			}
			seqGot, seqAmb := pickCanonicalHit(sequelHits, "Dune Messiah", []string{"Frank Herbert"})
			if seqAmb || seqGot.Work.Key != "/works/OL11W" {
				t.Fatalf("pickCanonicalHit(Dune Messiah, edCount=%d) = %+v amb=%v, want /works/OL11W amb=false", edCount, seqGot, seqAmb)
			}
		}

		// Without a corroborating translated/edition title on the popular work,
		// the exact title match is preserved rather than blindly overridden.
		uncorroborated := []SearchHit{
			{Work: model.Work{Key: "/works/OL3W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}, EditionCount: 1},
			{Work: model.Work{Key: "/works/OL4W", Title: "Les trois Mousquetaires", Authors: []string{"Alexandre Dumas"}}, EditionCount: 520},
		}
		uncorrGot, uncorrAmb := pickCanonicalHit(uncorroborated, "The Three Musketeers", []string{"Alexandre Dumas"})
		if uncorrAmb || uncorrGot.Work.Key != "/works/OL3W" {
			t.Fatalf("pickCanonicalHit(uncorroborated) = %+v amb=%v, want /works/OL3W amb=false", uncorrGot, uncorrAmb)
		}
	})
}

func TestImportRow32WarAndPeaceDuplicatesAndReviewCandidates(t *testing.T) {
	t.Run("three Tolstoy duplicates resolved by SeedPopularity and review drops non-Tolstoy", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL321W",
			Title:          "War and Peace",
			Authors:        []string{"Leo Tolstoy"},
			SeedPopularity: 12,
		}))(t)
		canonical := checked(st.PutWork(model.Work{
			Key:            "/works/OL322W",
			Title:          "War and Peace",
			Authors:        []string{"Leo Tolstoy"},
			SeedPopularity: 900,
		}))(t)
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL323W",
			Title:          "War and Peace",
			Authors:        []string{"Leo Tolstoy"},
			SeedPopularity: 4,
		}))(t)
		schmidt := checked(st.PutWork(model.Work{
			Key:            "/works/OL324W",
			Title:          "War and peace",
			Authors:        []string{"Stanley Schmidt"},
			SeedPopularity: 50,
		}))(t)
		montefiore := checked(st.PutWork(model.Work{
			Key:            "/works/OL325W",
			Title:          "War and Peace",
			Authors:        []string{"Mary Sebag-Montefiore"},
			SeedPopularity: 30,
		}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Binding", "Exclusive Shelf"},
			[]string{"32", "War and Peace", "Leo Tolstoy", "", "", "Audible Audio", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != canonical.ID {
			t.Fatalf("Row 32 War and Peace = job:%+v row:%+v, want matched to canonical (%d)", job, rows[0], canonical.ID)
		}

		cands := c.FindLocalReviewCandidates("War and Peace", "Leo Tolstoy", 5)
		if len(cands) != 3 || cands[0].ID != canonical.ID {
			t.Fatalf("FindLocalReviewCandidates(War and Peace) = %+v, want 3 Tolstoy works with canonical (%d) first", cands, canonical.ID)
		}
		for _, w := range cands {
			if w.ID == schmidt.ID || w.ID == montefiore.ID {
				t.Fatalf("FindLocalReviewCandidates(War and Peace) leaked non-Tolstoy author: %+v", cands)
			}
		}
	})

	t.Run("three Tolstoy duplicates resolved by L2 OLArchive edition count dominance", func(t *testing.T) {
		var canonicalEds []olarchive.EditionRecord
		for i := range 12 {
			canonicalEds = append(canonicalEds, olarchive.EditionRecord{
				OLEditionNum: uint32(9000 + i),
				Title:        "War and Peace",
				Format:       olarchive.FormatPrint,
			})
		}
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 401,
				Title:     "War and Peace",
				Authors:   []string{"Leo Tolstoy"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 9101, Title: "War and Peace"},
					{OLEditionNum: 9102, Title: "War and Peace"},
				},
			},
			{
				OLWorkNum: 402,
				Title:     "War and Peace",
				Authors:   []string{"Leo Tolstoy"},
				Editions:  canonicalEds,
			},
			{
				OLWorkNum: 403,
				Title:     "War and Peace",
				Authors:   []string{"Leo Tolstoy"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 9201, Title: "War and Peace"},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL401W", Title: "War and Peace", Authors: []string{"Leo Tolstoy"}}))(t)
		canonical := checked(st.PutWork(model.Work{Key: "/works/OL402W", Title: "War and Peace", Authors: []string{"Leo Tolstoy"}}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL403W", Title: "War and Peace", Authors: []string{"Leo Tolstoy"}}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Binding", "Exclusive Shelf"},
			[]string{"32", "War and Peace", "Leo Tolstoy", "", "", "Audible Audio", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != canonical.ID {
			t.Fatalf("Row 32 L2 dominance = job:%+v row:%+v, want matched to /works/OL402W (%d)", job, rows[0], canonical.ID)
		}
	})

	t.Run("close ties and zero-popularity ties stay ambiguous", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL501W", Title: "Zero Tie", Authors: []string{"Leo Tolstoy"}, SeedPopularity: 0}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL502W", Title: "Zero Tie", Authors: []string{"Leo Tolstoy"}, SeedPopularity: 0}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL503W", Title: "Close Tie", Authors: []string{"Leo Tolstoy"}, SeedPopularity: 120}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL504W", Title: "Close Tie", Authors: []string{"Leo Tolstoy"}, SeedPopularity: 100}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Zero Tie", "Leo Tolstoy", "", "", "read"},
			[]string{"2", "Close Tie", "Leo Tolstoy", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[1].Status != model.ImportRowAmbiguous {
			t.Fatalf("ties must remain ambiguous: %+v", rows)
		}
	})
}

func TestImportRow17BloodRoyalRemoteFallbackNoNegCacheAndL2(t *testing.T) {
	const rawTitle = "Blood Royal: Or, The Son of Milady (The Musketeers Cycle)"
	const rawAuthor = "Alexandre Dumas"

	t.Run("alternate title fallback ranking overrideQuery and 6s longLookup timeout", func(t *testing.T) {
		var sawAltQuery atomic.Bool
		var sawOverrideQuery atomic.Bool
		var minDeadlineRemaining atomic.Int64
		minDeadlineRemaining.Store(int64(time.Hour))

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if dl, ok := r.Context().Deadline(); ok {
					rem := int64(time.Until(dl))
					for {
						cur := minDeadlineRemaining.Load()
						if rem >= cur || minDeadlineRemaining.CompareAndSwap(cur, rem) {
							break
						}
					}
				}
				if r.URL.Path != "/search.json" {
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
				title := r.URL.Query().Get("title")
				author := r.URL.Query().Get("author")
				q := r.URL.Query().Get("q")
				if title == "The Son of Milady" && author == rawAuthor {
					sawAltQuery.Store(true)
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL901W","title":"The Son of Milady [adaptation]","author_name":["Other Author"],"edition_count":20},
						{"key":"/works/OL902W","title":"The Son of Milady","author_name":["Other Author"],"edition_count":15},
						{"key":"/works/OL903W","title":"The Son of Milady [adaptation]","author_name":["Alexandre Dumas"],"edition_count":12},
						{"key":"/works/OL904W","title":"The Son of Milady","author_name":["Alexandre Dumas"],"edition_key":["OL904M"],"edition_count":8},
						{"key":"/works/OL904W","title":"The Son of Milady","author_name":["Alexandre Dumas"],"edition_key":["OL904M"],"edition_count":3}
					]}`), nil
				}
				if strings.Contains(q, "Son of Milady custom") {
					sawOverrideQuery.Store(true)
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL905W","title":"Son of Milady Custom","author_name":["Alexandre Dumas"],"edition_count":5}
					]}`), nil
				}
				return mockJSON(http.StatusOK, `{"docs":[]}`), nil
			}),
		}

		c, _, _, _, _ := setup(t, Options{
			HTTPClient:       client,
			SearchTimeout:    2 * time.Second,
			RemoteRatePerSec: 1000,
		})
		hits, err := c.FindRemoteCandidates(t.Context(), rawTitle, rawAuthor, "", 5)
		ok(t, err)
		if !sawAltQuery.Load() {
			t.Fatal("expected FindRemoteCandidates to try alternate title 'The Son of Milady'")
		}
		if gotRem := time.Duration(minDeadlineRemaining.Load()); gotRem < 4*time.Second {
			t.Fatalf("expected longLookup 6s timeout in FindRemoteCandidates, got remaining deadline %v", gotRem)
		}
		if len(hits) != 4 {
			t.Fatalf("expected 4 deduplicated hits, got %d: %+v", len(hits), hits)
		}
		wantOrder := []string{"/works/OL904W", "/works/OL903W", "/works/OL902W", "/works/OL901W"}
		for i, wantKey := range wantOrder {
			if hits[i].Work.Key != wantKey {
				t.Fatalf("rank[%d] = %s (%q by %v), want %s (full: %+v)",
					i, hits[i].Work.Key, hits[i].Work.Title, hits[i].Work.Authors, wantKey, hits)
			}
		}

		overrideHits, err := c.FindRemoteCandidatesWithQuery(t.Context(), rawTitle, rawAuthor, "", "Son of Milady custom", 5)
		ok(t, err)
		if !sawOverrideQuery.Load() || len(overrideHits) != 1 || overrideHits[0].Work.Key != "/works/OL905W" {
			t.Fatalf("overrideQuery hits = %+v (saw=%v)", overrideHits, sawOverrideQuery.Load())
		}
	})

	t.Run("does NOT negative-cache empty search results", func(t *testing.T) {
		now := time.Unix(1000, 0)
		var phase atomic.Int32
		var calls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if phase.Load() == 0 {
					return mockJSON(http.StatusOK, `{"docs":[]}`), nil
				}
				if r.URL.Query().Get("title") == "The Son of Milady" {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL910W","title":"The Son of Milady","author_name":["Alexandre Dumas"],"edition_count":9}
					]}`), nil
				}
				return mockJSON(http.StatusOK, `{"docs":[]}`), nil
			}),
		}

		c, _, _, _, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
			Now:              func() time.Time { return now },
		})
		firstHits, err := c.FindRemoteCandidates(t.Context(), rawTitle, rawAuthor, "", 5)
		ok(t, err)
		if len(firstHits) != 0 {
			t.Fatalf("expected 0 hits in phase 0, got %+v", firstHits)
		}
		callsAfterFirst := calls.Load()

		// Flip server to return a hit WITHOUT advancing clock — must not be pinned by empty negative cache!
		phase.Store(1)
		secondHits, err := c.FindRemoteCandidates(t.Context(), rawTitle, rawAuthor, "", 5)
		ok(t, err)
		if calls.Load() <= callsAfterFirst {
			t.Fatalf("empty search result was negatively cached (calls=%d)", calls.Load())
		}
		if len(secondHits) != 1 || secondHits[0].Work.Key != "/works/OL910W" {
			t.Fatalf("second lookup hits = %+v, want /works/OL910W", secondHits)
		}
	})

	t.Run("checks L2 ol-archive cold index for alternate title even when remote fails or is disabled", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      920,
				Title:          "The Son of Milady",
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 120,
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 9201, Title: "The Son of Milady", Format: olarchive.FormatPrint},
				},
			},
		}, olarchive.WriterOptions{})

		failingClient := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				return mockJSON(http.StatusServiceUnavailable, `{}`), nil
			}),
		}
		cOnline, _, _, _, _ := setup(t, Options{
			HTTPClient:       failingClient,
			OLArchive:        arch,
			RemoteRatePerSec: 1000,
		})
		hits, err := cOnline.FindRemoteCandidates(t.Context(), rawTitle, rawAuthor, "", 5)
		ok(t, err)
		if len(hits) != 1 || hits[0].Work.Key != "/works/OL920W" {
			t.Fatalf("L2 fallback with failing remote = %+v, want /works/OL920W", hits)
		}

		cOffline, _, _, _, _ := setup(t, Options{
			DisableRemote: true,
			OLArchive:     arch,
		})
		offlineHits, err := cOffline.FindRemoteCandidates(t.Context(), rawTitle, rawAuthor, "", 5)
		ok(t, err)
		if len(offlineHits) != 1 || offlineHits[0].Work.Key != "/works/OL920W" {
			t.Fatalf("L2 lookup with DisableRemote = %+v, want /works/OL920W", offlineHits)
		}
	})
}

func TestStrictISBNIsolationAndCorroboratedWorkOnlyFallback(t *testing.T) {
	var warEds []olarchive.EditionRecord
	warISBN, _ := olarchive.ParseISBN13("9780140447934")
	for i := range 10 {
		ed := olarchive.EditionRecord{
			OLEditionNum: uint32(8000 + i),
			Title:        "War and Peace",
			Format:       olarchive.FormatPrint,
		}
		if i == 0 {
			ed.ISBN13 = warISBN
		}
		warEds = append(warEds, ed)
	}
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:      801,
			Title:          "War and Peace",
			Authors:        []string{"Leo Tolstoy"},
			SeedPopularity: 950,
			Editions:       warEds,
		},
		{
			OLWorkNum:      802,
			Title:          "David Copperfield",
			Authors:        []string{"Charles Dickens"},
			SeedPopularity: 900,
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 8100, Title: "David Copperfield", Format: olarchive.FormatPrint},
			},
		},
	}, olarchive.WriterOptions{})

	c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
	warWork := checked(st.PutWork(model.Work{
		Key:            "/works/OL801W",
		Title:          "War and Peace",
		Authors:        []string{"Leo Tolstoy"},
		SeedPopularity: 950,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: warWork.ID,
		Title:  "War and Peace",
		ISBN13: "9780140447934",
		Format: model.FormatPaperback,
	}))(t)
	duneWork := checked(st.PutWork(model.Work{
		Key:            "/works/OL803W",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		SeedPopularity: 980,
	}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{
		WorkID:         duneWork.ID,
		SeriesName:     "Dune Chronicles",
		SeriesPosition: "1",
	}))
	_ = checked(st.PutWork(model.Work{
		Key:            "/works/OL804W",
		Title:          "Mistborn (Mistborn #1)",
		Authors:        []string{"Brandon Sanderson"},
		SeedPopularity: 960,
	}))(t)

	// Reconciled strict precedence + strong work-only fallback:
	// - Row 1: Strongly corroborated audiobook ASIN -> L1 golden work (EditionID=0, RawJSON preserved).
	// - Row 2: Strongly corroborated unresolved ISBN-13 -> L1 golden work (EditionID=0, RawJSON preserved).
	// - Row 3: Unresolved ISBN-13 for L2-only work (NOT in L1) -> stays Unmatched (never falls through to L2 cold index).
	// - Row 4: Missing author on unresolved ASIN -> blocked (Unmatched).
	// - Row 5: Surname + first-initial-only author ("L. Tolstoy") -> blocked (Unmatched).
	// - Row 6: Conflicting series #2 vs L1 WorkMeta SeriesPosition #1 -> blocked (Unmatched).
	// - Row 7: Conflicting title series #2 vs L1 title series #1 -> blocked (Unmatched).
	// - Row 8: Derivative study-guide title on unresolved ASIN -> blocked (Unmatched).
	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"War and Peace", "Leo Tolstoy", "B08G9PRS1K", "audio", "read", ""},
		[]string{"War and Peace", "Leo Tolstoy", "9780306406157", "hardcover", "read", ""},
		[]string{"David Copperfield", "Charles Dickens", "9780306406157", "paperback", "read", ""},
		[]string{"War and Peace", "", "B08G9PRS1K", "audio", "read", ""},
		[]string{"War and Peace", "L. Tolstoy", "B08G9PRS1K", "audio", "read", ""},
		[]string{"Dune (Dune Chronicles #2)", "Frank Herbert", "B09DUNE002", "audio", "read", ""},
		[]string{"Mistborn (Mistborn #2)", "Brandon Sanderson", "B09MIST002", "audio", "read", ""},
		[]string{"War and Peace: Study Guide", "Leo Tolstoy", "B09GUIDE01", "audio", "read", ""},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if job.MatchedRows != 2 || job.NeedsReviewRows != 6 {
		t.Fatalf("unresolved ISBN/ASIN job = %+v, want 2 matched / 6 needs review", job)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	for i := range 2 {
		r := rows[i]
		if r.Status != model.ImportRowMatched || r.ResolvedWorkID != warWork.ID || r.ResolvedEditionID != 0 ||
			r.RawJSON == "" || !strings.Contains(r.RawJSON, r.RawISBN) {
			t.Fatalf("corroborated row %d = %+v, want matched warWork(%d) EditionID=0 with RawISBN preserved", i, r, warWork.ID)
		}
	}
	for i := 2; i < len(rows); i++ {
		r := rows[i]
		if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 || r.ResolvedEditionID != 0 || r.RawJSON == "" {
			t.Fatalf("blocked row %d violated strict fallback guardrails: %+v", i, r)
		}
		if !strings.Contains(r.RawJSON, r.RawISBN) {
			t.Fatalf("row %d lost RawISBN evidence in RawJSON: %+v", i, r)
		}
	}

	// Conflicting ISBN-13 vs ISBN-10 on the same Goodreads row must stay Ambiguous for manual review.
	conflictCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"999", "War and Peace", "Leo Tolstoy", "0140449132", "9780140447934", "read"},
	)
	conflictJob := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(conflictCSV), nil))(t)
	_, conflictRows := jobRows(t, st, alice, conflictJob.ID)
	if conflictJob.Status != model.ImportNeedsReview || conflictRows[0].Status != model.ImportRowAmbiguous || conflictRows[0].ResolvedWorkID != 0 {
		t.Fatalf("conflicting ISBN-10/ISBN-13 row = job:%+v row:%+v, want ImportRowAmbiguous", conflictJob, conflictRows[0])
	}
}

func TestMatchLocalAuthorlessCollisionStaysAmbiguous(t *testing.T) {
	t.Run("SeedPopularity dominance does not auto-pick without author", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL601W",
			Title:          "Twilight",
			Authors:        []string{"Stephenie Meyer"},
			SeedPopularity: 950,
		}))(t)
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL602W",
			Title:          "Twilight",
			Authors:        []string{"Elie Wiesel"},
			SeedPopularity: 15,
		}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"101", "Twilight", "", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportNeedsReview || rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("authorless SeedPopularity collision = job:%+v row:%+v, want ImportRowAmbiguous", job, rows[0])
		}
	})

	t.Run("OLArchive edition-count dominance does not auto-pick without author", func(t *testing.T) {
		var manyEds []olarchive.EditionRecord
		for i := range 15 {
			manyEds = append(manyEds, olarchive.EditionRecord{
				OLEditionNum: uint32(6100 + i),
				Title:        "Twilight",
				Format:       olarchive.FormatPrint,
			})
		}
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 611,
				Title:     "Twilight",
				Authors:   []string{"Stephenie Meyer"},
				Editions:  manyEds,
			},
			{
				OLWorkNum: 612,
				Title:     "Twilight",
				Authors:   []string{"Elie Wiesel"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 6201, Title: "Twilight", Format: olarchive.FormatPrint},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL611W", Title: "Twilight", Authors: []string{"Stephenie Meyer"}}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL612W", Title: "Twilight", Authors: []string{"Elie Wiesel"}}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"102", "Twilight", "", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportNeedsReview || rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("authorless OLArchive collision = job:%+v row:%+v, want ImportRowAmbiguous", job, rows[0])
		}
	})
}

func TestFindRemoteCandidatesPreservesISBNMatchedEditionOnMerge(t *testing.T) {
	duneISBN, okISBN := olarchive.ParseISBN13("9780441172719")
	if !okISBN {
		t.Fatal("failed to parse test ISBN13")
	}
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum: 700,
			Title:     "Dune",
			Authors:   []string{"Frank Herbert"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 7001,
					Title:        "Dune: Ace Collector's Paperback",
					ISBN13:       duneISBN,
					CoverID:      7001,
					Format:       olarchive.FormatPrint,
				},
				{
					OLEditionNum: 7002,
					Title:        "Dune",
					Format:       olarchive.FormatPrint,
				},
			},
		},
	}, olarchive.WriterOptions{})

	var remoteCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/search.json" {
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
			remoteCalls.Add(1)
			return mockJSON(http.StatusOK, `{"docs":[
				{
					"key":"/works/OL700W",
					"title":"Dune",
					"author_name":["Frank Herbert"],
					"cover_edition_key":"OL9999M",
					"edition_key":["OL9999M"],
					"cover_i":9999,
					"edition_count":250,
					"first_publish_year":1965
				}
			]}`), nil
		}),
	}

	c, _, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		OLArchive:        arch,
		RemoteRatePerSec: 1000,
	})
	hits, err := c.FindRemoteCandidates(t.Context(), "Dune", "Frank Herbert", "9780441172719", 5)
	ok(t, err)
	if remoteCalls.Load() == 0 {
		t.Fatal("expected remote OL search to run and merge with L2 ISBN hit")
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 merged candidate, got %d: %+v", len(hits), hits)
	}
	got := hits[0]
	if got.Work.Key != "/works/OL700W" {
		t.Fatalf("Work.Key = %q, want /works/OL700W", got.Work.Key)
	}
	if got.Edition.OpenLibraryKey != "/books/OL7001M" {
		t.Fatalf("Edition.OpenLibraryKey = %q, want /books/OL7001M (ISBN edition overwritten by OL title hit)", got.Edition.OpenLibraryKey)
	}
	if got.Edition.ISBN13 != "9780441172719" {
		t.Fatalf("Edition.ISBN13 = %q, want 9780441172719", got.Edition.ISBN13)
	}
	if got.Edition.Title != "Dune: Ace Collector's Paperback" {
		t.Fatalf("Edition.Title = %q, want Dune: Ace Collector's Paperback", got.Edition.Title)
	}
	if got.Edition.OpenLibraryCoverID != 7001 {
		t.Fatalf("Edition.OpenLibraryCoverID = %d, want 7001", got.Edition.OpenLibraryCoverID)
	}
	if got.EditionCount != 250 {
		t.Fatalf("EditionCount = %d, want 250 (merged from OL hit)", got.EditionCount)
	}
	if got.Work.Year != 1965 {
		t.Fatalf("Work.Year = %d, want 1965 (filled missing work metadata)", got.Work.Year)
	}
}

func makeArchiveEditions(base uint32, title string, count int) []olarchive.EditionRecord {
	eds := make([]olarchive.EditionRecord, count)
	for i := range count {
		eds[i] = olarchive.EditionRecord{
			OLEditionNum: base + uint32(i),
			Title:        title,
			Format:       olarchive.FormatPrint,
		}
	}
	return eds
}

func TestImportRow34MusashiDuplicatesTranslatorAndReview(t *testing.T) {
	t.Run("3 sole-author duplicates + translator work + WAY OF THE SAMURAI with unresolved audiobook ISBN", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      3401,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 45000,
				Editions:       makeArchiveEditions(34100, "Musashi", 32),
			},
			{
				OLWorkNum:      3402,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 36500,
				Editions:       makeArchiveEditions(34200, "Musashi", 22),
			},
			{
				OLWorkNum:      3403,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 24000,
				Editions:       makeArchiveEditions(34300, "Musashi", 7),
			},
			{
				OLWorkNum:      3404,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa", "Charles S. Terry"},
				SeedPopularity: 39000,
				Editions:       makeArchiveEditions(34400, "Musashi", 25),
			},
			{
				OLWorkNum:      3405,
				Title:          "WAY OF THE SAMURAI (MUSASHI 1)",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 46000,
				Editions:       makeArchiveEditions(34500, "WAY OF THE SAMURAI (MUSASHI 1)", 12),
			},
		}, olarchive.WriterOptions{})

		notFoundClient := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}

		c, st, _, alice, _ := setup(t, Options{
			HTTPClient:       notFoundClient,
			OLArchive:        arch,
			RemoteRatePerSec: 1000,
		})
		canonical := checked(st.PutWork(model.Work{Key: "/works/OL3401W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 45000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL3402W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 36500}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL3403W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 24000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL3404W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa", "Charles S. Terry"}, SeedPopularity: 39000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL3405W", Title: "WAY OF THE SAMURAI (MUSASHI 1)", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 46000}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Musashi", "Eiji Yoshikawa", "9781538589922", "audio", "read", "2024/05/01"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched ||
			rows[0].ResolvedWorkID != canonical.ID || rows[0].ResolvedEditionID != 0 || rows[0].RawJSON == "" {
			t.Fatalf("Musashi online = job:%+v row:%+v, want matched to canonical(%d) with EditionID=0 and RawJSON preserved", job, rows[0], canonical.ID)
		}

		// Offline (DisableRemote: true) with strongly corroborated exact title + full-name author
		// matches the canonical L1 golden work as work-only (EditionID=0, RawJSON preserved).
		cOff, stOff, _, bob, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		offCanonical := checked(stOff.PutWork(model.Work{Key: "/works/OL3401W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 42000}))(t)
		jobOff := checked(cOff.RunImport(t.Context(), bob, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rowsOff := jobRows(t, stOff, bob, jobOff.ID)
		if jobOff.Status != model.ImportCompleted || rowsOff[0].Status != model.ImportRowMatched ||
			rowsOff[0].ResolvedWorkID != offCanonical.ID || rowsOff[0].ResolvedEditionID != 0 ||
			rowsOff[0].RawJSON == "" || !strings.Contains(rowsOff[0].RawJSON, "9781538589922") {
			t.Fatalf("Musashi offline = job:%+v row:%+v, want matched canonical(%d) EditionID=0 with RawJSON", jobOff, rowsOff[0], offCanonical.ID)
		}
	})

	t.Run("[Author, Translator] top work wins over sole-author duplicates in L1, L1+L2, L2 cold, and L3", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      3411,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 38000,
				Editions:       makeArchiveEditions(34600, "Musashi", 18),
			},
			{
				OLWorkNum:      3412,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 31000,
				Editions:       makeArchiveEditions(34700, "Musashi", 9),
			},
			{
				OLWorkNum:      3413,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 22000,
				Editions:       makeArchiveEditions(34800, "Musashi", 4),
			},
			{
				OLWorkNum:      3414,
				Title:          "Musashi",
				Authors:        []string{"Eiji Yoshikawa", "Charles S. Terry"},
				SeedPopularity: 51000,
				Editions:       makeArchiveEditions(34900, "Musashi", 44),
			},
			{
				OLWorkNum:      3415,
				Title:          "WAY OF THE SAMURAI (MUSASHI 1)",
				Authors:        []string{"Eiji Yoshikawa"},
				SeedPopularity: 47000,
				Editions:       makeArchiveEditions(34980, "WAY OF THE SAMURAI (MUSASHI 1)", 10),
			},
		}, olarchive.WriterOptions{})

		notFoundClient := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}

		// L1 + L2: translator work has highest L2 editions (44 vs 18) and SeedPopularity (51000 vs 38000).
		c1, st1, _, alice1, _ := setup(t, Options{HTTPClient: notFoundClient, OLArchive: arch, RemoteRatePerSec: 1000})
		_ = checked(st1.PutWork(model.Work{Key: "/works/OL3411W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 38000}))(t)
		_ = checked(st1.PutWork(model.Work{Key: "/works/OL3412W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 31000}))(t)
		_ = checked(st1.PutWork(model.Work{Key: "/works/OL3413W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 22000}))(t)
		translatorTop := checked(st1.PutWork(model.Work{Key: "/works/OL3414W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa", "Charles S. Terry"}, SeedPopularity: 51000}))(t)
		_ = checked(st1.PutWork(model.Work{Key: "/works/OL3415W", Title: "WAY OF THE SAMURAI (MUSASHI 1)", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 47000}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Musashi", "Eiji Yoshikawa", "9781538589922", "audio", "read", ""},
		)
		job1 := checked(c1.RunImport(t.Context(), alice1, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows1 := jobRows(t, st1, alice1, job1.ID)
		if job1.Status != model.ImportCompleted || rows1[0].Status != model.ImportRowMatched || rows1[0].ResolvedWorkID != translatorTop.ID || rows1[0].ResolvedEditionID != 0 {
			t.Fatalf("L1+L2 translator-top Musashi = job:%+v row:%+v, want translator work (%d) with EditionID=0", job1, rows1[0], translatorTop.ID)
		}

		// L1-only (no OLArchive): realistic logarithmic SeedPopularity (51000 vs 38000) resolves to translator work.
		c2, st2, _, alice2, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st2.PutWork(model.Work{Key: "/works/OL3411W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 38000}))(t)
		_ = checked(st2.PutWork(model.Work{Key: "/works/OL3412W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}, SeedPopularity: 31000}))(t)
		translatorTop2 := checked(st2.PutWork(model.Work{Key: "/works/OL3414W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa", "Charles S. Terry"}, SeedPopularity: 51000}))(t)
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"34", "Musashi", "Eiji Yoshikawa", "", "", "read"},
		)
		job2 := checked(c2.RunImport(t.Context(), alice2, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows2 := jobRows(t, st2, alice2, job2.ID)
		if job2.Status != model.ImportCompleted || rows2[0].Status != model.ImportRowMatched || rows2[0].ResolvedWorkID != translatorTop2.ID {
			t.Fatalf("L1-only translator-top Musashi = job:%+v row:%+v, want translator work (%d)", job2, rows2[0], translatorTop2.ID)
		}

		// L2 cold-index (empty L1, archive-only) must also pick translator work OL3414W.
		c3, st3, _, alice3, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		job3 := checked(c3.RunImport(t.Context(), alice3, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows3 := jobRows(t, st3, alice3, job3.ID)
		if job3.Status != model.ImportCompleted || rows3[0].Status != model.ImportRowMatched {
			t.Fatalf("L2 cold translator-top Musashi = job:%+v row:%+v, want matched", job3, rows3[0])
		}
		gotWork3, ok3 := st3.GetWork(rows3[0].ResolvedWorkID)
		if !ok3 || gotWork3.Key != "/works/OL3414W" {
			t.Fatalf("L2 cold resolved work = %+v, want /works/OL3414W", gotWork3)
		}

		// L3 pickCanonicalHit must keep [Author, Translator] work when it has more editions.
		l3Hits := []SearchHit{
			{Work: model.Work{Key: "/works/OL3411W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa"}}, EditionCount: 18},
			{Work: model.Work{Key: "/works/OL3414W", Title: "Musashi", Authors: []string{"Eiji Yoshikawa", "Charles S. Terry"}}, EditionCount: 44},
		}
		l3Got, l3Amb := pickCanonicalHit(l3Hits, "Musashi", []string{"Eiji Yoshikawa"})
		if l3Amb || l3Got.Work.Key != "/works/OL3414W" {
			t.Fatalf("L3 pickCanonicalHit(Musashi) = %+v amb=%v, want /works/OL3414W amb=false", l3Got, l3Amb)
		}
	})

	t.Run("FindLocalReviewCandidates ranks exact Musashi [Author, Translator] above WAY OF THE SAMURAI", func(t *testing.T) {
		c, st, _, _, _ := setup(t, Options{DisableRemote: true})
		exactTranslator := checked(st.PutWork(model.Work{
			Key:            "/works/OL3451W",
			Title:          "Musashi",
			Authors:        []string{"Eiji Yoshikawa", "Charles S. Terry"},
			SeedPopularity: 30000,
		}))(t)
		wayOfSamurai := checked(st.PutWork(model.Work{
			Key:            "/works/OL3452W",
			Title:          "WAY OF THE SAMURAI (MUSASHI 1)",
			Authors:        []string{"Eiji Yoshikawa"},
			SeedPopularity: 55000,
		}))(t)

		cands := c.FindLocalReviewCandidates("Musashi", "Eiji Yoshikawa", 5)
		if len(cands) < 2 || cands[0].ID != exactTranslator.ID || cands[1].ID != wayOfSamurai.ID {
			t.Fatalf("FindLocalReviewCandidates(Musashi) = %+v, want [exactTranslator(%d), wayOfSamurai(%d)]",
				cands, exactTranslator.ID, wayOfSamurai.ID)
		}
	})
}

func TestImportRow66ShogunMacronDuplicatesAndASIN(t *testing.T) {
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:      6601,
			Title:          "Shōgun",
			Authors:        []string{"James Clavell"},
			SeedPopularity: 54000,
			Editions:       makeArchiveEditions(66100, "Shōgun", 38),
		},
		{
			OLWorkNum:      6602,
			Title:          "Shogun",
			Authors:        []string{"James Clavell"},
			SeedPopularity: 47000,
			Editions:       makeArchiveEditions(66200, "Shogun", 24),
		},
		{
			OLWorkNum:      6603,
			Title:          "Shogun, Volume Two",
			Authors:        []string{"James Clavell"},
			SeedPopularity: 31000,
			Editions:       makeArchiveEditions(66300, "Shogun, Volume Two", 8),
		},
	}, olarchive.WriterOptions{})

	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"Shōgun", "James Clavell", "B00SNM5552", "audio", "read", "2024/06/10"},
	)

	t.Run("online ASIN audio row auto-matches canonical macron-folded Shōgun with EditionID=0", func(t *testing.T) {
		var remoteCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				remoteCalls.Add(1)
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, OLArchive: arch, RemoteRatePerSec: 1000})
		canonical := checked(st.PutWork(model.Work{Key: "/works/OL6601W", Title: "Shōgun", Authors: []string{"James Clavell"}, SeedPopularity: 54000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL6602W", Title: "Shogun", Authors: []string{"James Clavell"}, SeedPopularity: 47000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL6603W", Title: "Shogun, Volume Two", Authors: []string{"James Clavell"}, SeedPopularity: 31000}))(t)

		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched ||
			rows[0].ResolvedWorkID != canonical.ID || rows[0].ResolvedEditionID != 0 ||
			rows[0].RawJSON == "" || !strings.Contains(rows[0].RawJSON, "B00SNM5552") {
			t.Fatalf("Shōgun online = job:%+v row:%+v, want matched canonical(%d) EditionID=0 with RawJSON preserving ASIN", job, rows[0], canonical.ID)
		}
		if remoteCalls.Load() != 0 {
			t.Fatalf("expected 0 remote HTTP calls (resolved via local title/author fallback after ASIN miss), got %d", remoteCalls.Load())
		}
	})

	t.Run("offline DisableRemote matches corroborated ASIN row to canonical L1 work-only", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		canonical := checked(st.PutWork(model.Work{Key: "/works/OL6601W", Title: "Shōgun", Authors: []string{"James Clavell"}, SeedPopularity: 54000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL6602W", Title: "Shogun", Authors: []string{"James Clavell"}, SeedPopularity: 47000}))(t)

		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched ||
			rows[0].ResolvedWorkID != canonical.ID || rows[0].ResolvedEditionID != 0 ||
			rows[0].RawJSON == "" || !strings.Contains(rows[0].RawJSON, "B00SNM5552") {
			t.Fatalf("Shōgun offline = job:%+v row:%+v, want matched canonical(%d) EditionID=0 with RawJSON", job, rows[0], canonical.ID)
		}
	})
}

func TestImportMatchingGuardrailsAndDominanceFallthrough(t *testing.T) {
	t.Run("equal-signal exact duplicates and subtitled sibling collisions stay ambiguous", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{OLWorkNum: 7701, Title: "Equal Signal", Authors: []string{"Jane Doe"}, SeedPopularity: 50000, Editions: makeArchiveEditions(77100, "Equal Signal", 20)},
			{OLWorkNum: 7702, Title: "Equal Signal", Authors: []string{"Jane Doe"}, SeedPopularity: 50000, Editions: makeArchiveEditions(77200, "Equal Signal", 20)},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL7701W", Title: "Equal Signal", Authors: []string{"Jane Doe"}, SeedPopularity: 50000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL7702W", Title: "Equal Signal", Authors: []string{"Jane Doe"}, SeedPopularity: 50000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL7703W", Title: "Dune: Book One", Authors: []string{"Frank Herbert"}, SeedPopularity: 45000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL7704W", Title: "Dune: Collector Edition", Authors: []string{"Frank Herbert"}, SeedPopularity: 43000}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Equal Signal", "Jane Doe", "", "", "read"},
			[]string{"2", "Dune", "Frank Herbert", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[1].Status != model.ImportRowAmbiguous {
			t.Fatalf("equal-signal / subtitled sibling collisions must remain Ambiguous: %+v", rows)
		}
	})

	t.Run("secondary-author adaptation excluded even with high popularity", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		primary := checked(st.PutWork(model.Work{
			Key:            "/works/OL7801W",
			Title:          "Oliver Twist",
			Authors:        []string{"Charles Dickens"},
			SeedPopularity: 40000,
		}))(t)
		secondary := checked(st.PutWork(model.Work{
			Key:            "/works/OL7802W",
			Title:          "Oliver Twist",
			Authors:        []string{"Malvina G. Vogel", "Charles Dickens"},
			SeedPopularity: 48000,
		}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Oliver Twist", "Charles Dickens", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != primary.ID || rows[0].ResolvedWorkID == secondary.ID {
			t.Fatalf("secondary-author work leaked past primary-author filter: row=%+v primary=%d secondary=%d", rows[0], primary.ID, secondary.ID)
		}
	})

	t.Run("non-exact duplicates fall through from L2 edition count to SeedPopularity dominance", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      7901,
				Title:          "Les Miserables",
				Authors:        []string{"Victor Hugo"},
				SeedPopularity: 58000,
				Editions:       makeArchiveEditions(79100, "The Miserables", 12),
			},
			{
				OLWorkNum:      7902,
				Title:          "The Miserables",
				Authors:        []string{"Victor Hugo"},
				SeedPopularity: 40000,
				Editions:       makeArchiveEditions(79200, "The Miserables", 7),
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		canonical := checked(st.PutWork(model.Work{
			Key:            "/works/OL7901W",
			Title:          "Les Miserables",
			Authors:        []string{"Victor Hugo"},
			SeedPopularity: 58000,
		}))(t)
		_ = checked(st.PutEdition(model.Edition{
			WorkID: canonical.ID,
			Title:  "The Miserables",
			Format: model.FormatPaperback,
		}))(t)
		_ = checked(st.PutWork(model.Work{
			Key:            "/works/OL7902W",
			Title:          "The Miserables",
			Authors:        []string{"Victor Hugo"},
			SeedPopularity: 40000,
		}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Miserables", "Victor Hugo", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.Status != model.ImportCompleted || rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != canonical.ID {
			t.Fatalf("L2-to-SeedPopularity fallthrough = job:%+v row:%+v, want matched canonical(%d)", job, rows[0], canonical.ID)
		}
	})

	t.Run("pickArchiveColdHit guardrails: equal tie and subtitled siblings stay ambiguous", func(t *testing.T) {
		equalRecs := []olarchive.WorkRecord{
			{OLWorkNum: 8801, Title: "Zero Tie", Authors: []string{"Author A"}, SeedPopularity: 0},
			{OLWorkNum: 8802, Title: "Zero Tie", Authors: []string{"Author A"}, SeedPopularity: 0},
		}
		if rec, amb := pickArchiveColdHit(equalRecs, "Zero Tie", []string{"Author A"}); !amb || rec.OLWorkNum != 0 {
			t.Fatalf("pickArchiveColdHit zero tie = (%+v, %v), want ambiguous", rec, amb)
		}

		subtitledRecs := []olarchive.WorkRecord{
			{OLWorkNum: 8803, Title: "Foundation: Part One", Authors: []string{"Isaac Asimov"}, SeedPopularity: 45000, Editions: makeArchiveEditions(88100, "Foundation: Part One", 10)},
			{OLWorkNum: 8804, Title: "Foundation: Deluxe", Authors: []string{"Isaac Asimov"}, SeedPopularity: 43000, Editions: makeArchiveEditions(88200, "Foundation: Deluxe", 8)},
		}
		if rec, amb := pickArchiveColdHit(subtitledRecs, "Foundation", []string{"Isaac Asimov"}); !amb || rec.OLWorkNum != 0 {
			t.Fatalf("pickArchiveColdHit subtitled siblings = (%+v, %v), want ambiguous", rec, amb)
		}
	})

	t.Run("same-initial distinct primary authors John Smith vs Jane Smith never collapse via allExactDuplicates", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      8901,
				Title:          "The Same Title",
				Authors:        []string{"John Smith"},
				SeedPopularity: 2000,
				Editions:       makeArchiveEditions(89100, "The Same Title", 12),
			},
			{
				OLWorkNum:      8902,
				Title:          "The Same Title",
				Authors:        []string{"Jane Smith"},
				SeedPopularity: 1500,
				Editions:       makeArchiveEditions(89200, "The Same Title", 10),
			},
		}, olarchive.WriterOptions{})

		// L1 + L2 matchLocalTitleAuthor must stay Ambiguous.
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL8901W", Title: "The Same Title", Authors: []string{"John Smith"}, SeedPopularity: 2000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL8902W", Title: "The Same Title", Authors: []string{"Jane Smith"}, SeedPopularity: 1500}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Same Title", "John Smith", "", "", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("John Smith vs Jane Smith L1+L2 = row:%+v, want ImportRowAmbiguous", rows[0])
		}

		// L2 cold-index pickArchiveColdHit must also stay ambiguous.
		coldRecs := []olarchive.WorkRecord{
			{OLWorkNum: 8901, Title: "The Same Title", Authors: []string{"John Smith"}, SeedPopularity: 2000, Editions: makeArchiveEditions(89100, "The Same Title", 12)},
			{OLWorkNum: 8902, Title: "The Same Title", Authors: []string{"Jane Smith"}, SeedPopularity: 1500, Editions: makeArchiveEditions(89200, "The Same Title", 10)},
		}
		if rec, amb := pickArchiveColdHit(coldRecs, "The Same Title", []string{"John Smith"}); !amb || rec.OLWorkNum != 0 {
			t.Fatalf("pickArchiveColdHit(John Smith vs Jane Smith) = (%+v, %v), want ambiguous", rec, amb)
		}
	})
}

func TestImportOnlineStrictFallbackCloseTiesSeriesPairsAndCreateLocalConflict(t *testing.T) {
	t.Run("online fallback for unresolved ISBN/ASIN rejects author-only popular hit and checks L1 WorkMetaSeries", func(t *testing.T) {
		var materialized atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/isbn/") || strings.HasPrefix(r.URL.Path, "/api/books"):
					return mockJSON(http.StatusNotFound, `{}`), nil
				case strings.HasPrefix(r.URL.Path, "/search.json"):
					q := strings.ToLower(r.URL.RawQuery)
					if strings.Contains(q, "dosadi") {
						// Return an unrelated popular work by the same author ("Dune", 500 editions).
						return mockJSON(http.StatusOK, `{"docs":[{"key":"/works/OL9100W","title":"Dune","author_name":["Frank Herbert"],"edition_count":500}]}`), nil
					}
					if strings.Contains(q, "dune") {
						// Return canonical L1 work /works/OL9101W without series in title;
						// canonical L1 WorkMetaSeries carries Dune Chronicles #1.
						return mockJSON(http.StatusOK, `{"docs":[{"key":"/works/OL9101W","title":"Dune","author_name":["Frank Herbert"],"edition_count":400}]}`), nil
					}
					return mockJSON(http.StatusOK, `{"docs":[]}`), nil
				default:
					materialized.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
		})
		duneL1 := checked(st.PutWork(model.Work{
			Key:            "/works/OL9101W",
			Title:          "Dune",
			Authors:        []string{"Frank Herbert"},
			SeedPopularity: 50000,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{
			WorkID:         duneL1.ID,
			SeriesName:     "Dune Chronicles",
			SeriesPosition: "1",
		}))

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			// 1. Unresolved ISBN for "The Dosadi Experiment" must NOT match unrelated popular "Dune".
			[]string{"The Dosadi Experiment", "Frank Herbert", "9780441160259", "paperback", "read", ""},
			// 2. Unresolved ASIN for "Dune (Dune Chronicles #2)" must NOT match L1 work OL9101W (#1 in WorkMetaSeries).
			[]string{"Dune (Dune Chronicles #2)", "Frank Herbert", "B09DUNE002", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowUnmatched || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("unrelated popular work matched unresolved ISBN row: %+v", rows[0])
		}
		if rows[1].Status != model.ImportRowUnmatched || rows[1].ResolvedWorkID != 0 {
			t.Fatalf("L1 WorkMetaSeries conflict bypassed on online fallback: %+v", rows[1])
		}
		if materialized.Load() != 0 {
			t.Fatalf("expected 0 materialization fetches for rejected online fallback rows, got %d", materialized.Load())
		}
	})

	t.Run("close ties 4001 vs 4000 popularity and 11 vs 10 archive editions return Ambiguous", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      9201,
				Title:          "Close Editions",
				Authors:        []string{"Alice Writer"},
				SeedPopularity: 4001,
				Editions:       makeArchiveEditions(92100, "Close Editions", 11),
			},
			{
				OLWorkNum:      9202,
				Title:          "Close Editions",
				Authors:        []string{"Alice Writer"},
				SeedPopularity: 4000,
				Editions:       makeArchiveEditions(92200, "Close Editions", 10),
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL9201W", Title: "Close Editions", Authors: []string{"Alice Writer"}, SeedPopularity: 4001}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL9202W", Title: "Close Editions", Authors: []string{"Alice Writer"}, SeedPopularity: 4000}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL9203W", Title: "Close Pop", Authors: []string{"Bob Author"}, SeedPopularity: 4001}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL9204W", Title: "Close Pop", Authors: []string{"Bob Author"}, SeedPopularity: 4000}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Close Editions", "Alice Writer", "B09CLOSE01", "audio", "read", ""},
			[]string{"Close Pop", "Bob Author", "B09CLOSE02", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("11 vs 10 archive editions tie = %+v, want ImportRowAmbiguous", rows[0])
		}
		if rows[1].Status != model.ImportRowAmbiguous || rows[1].ResolvedWorkID != 0 {
			t.Fatalf("4001 vs 4000 popularity tie = %+v, want ImportRowAmbiguous", rows[1])
		}
	})

	t.Run("secondary series number cannot mask primary named series conflict", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		dune := checked(st.PutWork(model.Work{
			Key:            "/works/OL9301W",
			Title:          "Dune",
			Authors:        []string{"Frank Herbert"},
			SeedPopularity: 50000,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{
			WorkID:         dune.ID,
			SeriesName:     "Dune Chronicles; Hugo Winners",
			SeriesPosition: "1; 2",
		}))

		// Query is Dune Chronicles #2; candidate has Dune Chronicles #1 AND Hugo Winners #2.
		// Bare position matching previously saw overlap on "2" and falsely matched!
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune (Dune Chronicles #2)", "Frank Herbert", "B09SERIES2", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowUnmatched || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("secondary series masked primary conflict: row=%+v, want ImportRowUnmatched", rows[0])
		}

		// Unit check: shared secondary series (#5) still conflicts on primary series (#2 vs #1).
		qPairs := []normalizedSeriesPair{
			{name: "dune chronicles", pos: "2"},
			{name: "hugo winners", pos: "5"},
		}
		cPairs := []normalizedSeriesPair{
			{name: "dune chronicles", pos: "1"},
			{name: "hugo winners", pos: "5"},
		}
		if !seriesPairsConflict(qPairs, cPairs) {
			t.Fatal("expected seriesPairsConflict=true when primary series disagrees despite matching secondary series")
		}
	})

	t.Run("ResolveCreateLocal returns ErrConflict before inserting any work on identifier conflict", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		wA := checked(st.PutWork(model.Work{Key: "/works/OL9401W", Title: "Work A", Authors: []string{"Author A"}}))(t)
		_ = checked(st.PutEdition(model.Edition{
			WorkID:      wA.ID,
			Title:       "Work A",
			ISBN13:      "9780141439518",
			GoodreadsID: "9401",
			Format:      model.FormatPaperback,
		}))(t)
		wB := checked(st.PutWork(model.Work{Key: "/works/OL9402W", Title: "Work B", Authors: []string{"Author B"}}))(t)
		_ = checked(st.PutEdition(model.Edition{
			WorkID:      wB.ID,
			Title:       "Work B",
			ISBN13:      "9780451419439",
			GoodreadsID: "9402",
			Format:      model.FormatPaperback,
		}))(t)

		// Row carries GoodreadsID of Work A + ISBN-13 of Work B -> ambiguous conflict.
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"9401", "Conflicting Local Work", "Author C", "", "9780451419439", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous {
			t.Fatalf("expected ambiguous row, got %+v", rows[0])
		}

		err := c.ResolveImportRow(t.Context(), alice, job.ID, rows[0].RowIndex, ResolveAction{Kind: ResolveCreateLocal})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("ResolveCreateLocal on conflicting identifiers = %v, want store.ErrConflict", err)
		}
		if got := st.SearchWorks("Conflicting Local Work", 10); len(got) != 0 {
			t.Fatalf("ResolveCreateLocal leaked orphan work on conflict: %+v", got)
		}
	})
}

func TestStrictRemoteRevalidatesCanonicalL1AndIndependentSeries(t *testing.T) {
	t.Run("rejects remote hit resolving to conflicting canonical L1 work by key or alias", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasPrefix(r.URL.Path, "/search.json") {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL9502W","title":"Dune","author_name":["Frank Herbert"],"edition_count":10},
						{"key":"/works/OL9504W","title":"Hyperion","author_name":["Dan Simmons"],"edition_count":10}
					]}`), nil
				}
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client})

		// Alias resolves OL9502W -> canonical L1 work with conflicting title.
		_ = checked(st.PutWork(model.Work{
			Key:          "/works/OL9501W",
			Title:        "Dune Messiah",
			Authors:      []string{"Frank Herbert"},
			MergedOLKeys: []string{"/works/OL9502W"},
		}))(t)
		// Same key OL9504W -> canonical L1 work with conflicting author.
		_ = checked(st.PutWork(model.Work{
			Key:     "/works/OL9504W",
			Title:   "Hyperion",
			Authors: []string{"Different Author"},
		}))(t)

		// Direct pickStrictRemoteHit checks.
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL9502W", Title: "Dune", Authors: []string{"Frank Herbert"}}, EditionCount: 10},
		}, importData{Work: model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}}); hit.Work.Key != "" || amb {
			t.Fatalf("pickStrictRemoteHit matched conflicting alias L1 work: hit=%+v amb=%v", hit, amb)
		}
		if hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL9504W", Title: "Hyperion", Authors: []string{"Dan Simmons"}}, EditionCount: 10},
		}, importData{Work: model.Work{Title: "Hyperion", Authors: []string{"Dan Simmons"}}}); hit.Work.Key != "" || amb {
			t.Fatalf("pickStrictRemoteHit matched conflicting key L1 work: hit=%+v amb=%v", hit, amb)
		}

		// End-to-end import with unresolved ASINs must not auto-match either conflicting L1 work.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune", "Frank Herbert", "B09CONFL01", "audio", "read", ""},
			[]string{"Hyperion", "Dan Simmons", "B09CONFL02", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status == model.ImportRowMatched || r.ResolvedWorkID != 0 {
				t.Fatalf("row %d falsely auto-matched conflicting L1 work: %+v", i, r)
			}
		}
	})

	t.Run("post-materialize revalidation blocks conflicting remote work record", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/search.json":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL9520W","title":"Dune","author_name":["Frank Herbert"],"edition_count":10}
					]}`), nil
				case "/works/OL9520W.json":
					// Work record disagrees with search hit title.
					return mockJSON(http.StatusOK, `{
						"key":"/works/OL9520W",
						"title":"Completely Different Book",
						"authors":[{"author":{"key":"/authors/OL1A"}}]
					}`), nil
				case "/authors/OL1A.json":
					return mockJSON(http.StatusOK, `{"key":"/authors/OL1A","name":"Frank Herbert"}`), nil
				case "/works/OL9520W/editions.json":
					return mockJSON(http.StatusOK, `{"entries":[{"key":"/books/OL9520M","title":"Completely Different Book"}]}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune", "Frank Herbert", "B09CONFL03", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("post-materialize conflicting work = %+v, want ImportRowAmbiguous", rows[0])
		}
	})

	t.Run("post-materialize revalidation prefers fetched work author over matching preview author", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/search.json":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL9521W","title":"Dune","author_name":["Frank Herbert"],"edition_count":10}
					]}`), nil
				case "/works/OL9521W.json":
					// Same title, different real author behind /authors/OL999A.json.
					return mockJSON(http.StatusOK, `{
						"key":"/works/OL9521W",
						"title":"Dune",
						"authors":[{"author":{"key":"/authors/OL999A"}}]
					}`), nil
				case "/authors/OL999A.json":
					return mockJSON(http.StatusOK, `{"key":"/authors/OL999A","name":"Completely Different Author"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client})

		// Direct remoteWorkOnly must also prefer fetched work author over previewAuthors.
		hit, _, err := c.remoteWorkOnly(t.Context(), "/works/OL9521W", []string{"Frank Herbert"})
		ok(t, err)
		if len(hit.Work.Authors) != 1 || hit.Work.Authors[0] != "Completely Different Author" {
			t.Fatalf("remoteWorkOnly authors = %v, want [Completely Different Author]", hit.Work.Authors)
		}

		// End-to-end strict remote import must NOT auto-match using the preview author.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune", "Frank Herbert", "B09CONFL04", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("post-materialize conflicting fetched author = %+v, want ImportRowAmbiguous", rows[0])
		}
	})

	t.Run("matching remote series position cannot conceal conflicting canonical position", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasPrefix(r.URL.Path, "/search.json") {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL9511W","title":"Dune (Dune Chronicles #1)","author_name":["Frank Herbert"],"edition_count":10}
					]}`), nil
				}
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client})
		dune := checked(st.PutWork(model.Work{
			Key:            "/works/OL9511W",
			Title:          "Dune",
			Authors:        []string{"Frank Herbert"},
			SeedPopularity: 50000,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{
			WorkID:         dune.ID,
			SeriesName:     "Dune Chronicles",
			SeriesPosition: "2",
		}))

		hit, amb := c.pickStrictRemoteHit([]SearchHit{
			{Work: model.Work{Key: "/works/OL9511W", Title: "Dune (Dune Chronicles #1)", Authors: []string{"Frank Herbert"}}, EditionCount: 10},
		}, importData{Work: model.Work{Title: "Dune (Dune Chronicles #1)", Authors: []string{"Frank Herbert"}}})
		if hit.Work.Key != "" || amb {
			t.Fatalf("matching remote series masked canonical conflict: hit=%+v amb=%v", hit, amb)
		}

		// End-to-end import with unresolved ASIN must stay unmatched/review.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune (Dune Chronicles #1)", "Frank Herbert", "B09SERCON1", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status == model.ImportRowMatched || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("remote series concealed canonical series conflict: row=%+v", rows[0])
		}

		// Local strong work-only path must also check WorkMetaSeries and Work.Title series independently.
		localTitleSeries := checked(st.PutWork(model.Work{
			Key:            "/works/OL9512W",
			Title:          "Foundation (Foundation #1)",
			Authors:        []string{"Isaac Asimov"},
			SeedPopularity: 50000,
		}))(t)
		ok(t, st.PutWorkMeta(model.WorkMeta{
			WorkID:         localTitleSeries.ID,
			SeriesName:     "Foundation",
			SeriesPosition: "2",
		}))
		if w, _, matched := c.matchLocalStrongWorkOnly(importData{
			Work: model.Work{Title: "Foundation (Foundation #1)", Authors: []string{"Isaac Asimov"}},
		}); matched {
			t.Fatalf("matchLocalStrongWorkOnly allowed title series to conceal canonical WorkMetaSeries conflict: %+v", w)
		}
	})
}

func TestASINPrefixNormalization(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ASINB00LB7D1XE", "B00LB7D1XE"},
		{"asin b00lb7d1xe", "B00LB7D1XE"},
		{"ASIN: B00LB7D1XE", "B00LB7D1XE"},
		{"ASIN:B00LB7D1XE", "B00LB7D1XE"},
		{"ASIN-B00LB7D1XE", "B00LB7D1XE"},
		{"B00LB7D1XE", "B00LB7D1XE"},
		{"  b00lb7d1xe  ", "B00LB7D1XE"},
		{"ASIN", ""},
		{"ASINB00LB7D1X", ""},
		{"ASINB00LB7D1XEE", ""},
		{"B00LB7D1X", ""},
		{"B00LB7D1XEE", ""},
		{"ASIN1234567890", ""},
		{"B00LB7D1X!", ""},
		{"ASIN_B00LB7D1XE", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := asin(tc.in); got != tc.want {
			t.Errorf("asin(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Verify StoryGraph normalizeImport extracts ASIN from prefixed ISBN/UID.
	row := map[string]string{
		"title":    "Test Audiobook",
		"authors":  "Test Author",
		"isbn/uid": "ASINB00LB7D1XE",
		"format":   "audio",
	}
	data := normalizeImport(model.ImportStoryGraphCSV, func(k string) string { return row[k] })
	if data.Edition.ASIN != "B00LB7D1XE" {
		t.Fatalf("normalizeImport ASIN = %q, want B00LB7D1XE", data.Edition.ASIN)
	}
}

func TestDArtagnanCanonicalThreeVolumeMapping(t *testing.T) {
	t.Run("maps_all_splits_and_guards_non_canonical", func(t *testing.T) {
		var remoteCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				remoteCalls.Add(1)
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}),
		}
		c, st, _, _, alice := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})

		vol1 := checked(st.PutWork(model.Work{Key: "/works/OL36861W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}))(t)
		vol2 := checked(st.PutWork(model.Work{Key: "/works/OL36462W", Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}}))(t)
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}}))(t)
		// Golden editions exist on canonical works, but split matches must emit EditionID=0.
		_ = checked(st.PutEdition(model.Edition{WorkID: vol1.ID, Title: "The Three Musketeers"}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: vol2.ID, Title: "Twenty Years After"}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: vol3.ID, Title: "The Vicomte of Bragelonne"}))(t)

		// Pre-existing split work OL36371W with ISBN 9780199537259 must be overridden to OL36738W.
		splitMask := checked(st.PutWork(model.Work{Key: "/works/OL36371W", Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: splitMask.ID, Title: "The Man in the Iron Mask", ISBN13: "9780199537259"}))(t)

		mapped := []struct {
			name string
			data importData
			want uint32
		}{
			{"vol1_en", importData{Work: model.Work{Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}}, vol1.ID},
			{"vol1_fr", importData{Work: model.Work{Title: "Les Trois Mousquetaires", Authors: []string{"Alexandre Dumas"}}}, vol1.ID},
			{"vol2_en", importData{Work: model.Work{Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}}}, vol2.ID},
			{"vol2_fr", importData{Work: model.Work{Title: "Vingt Ans Après", Authors: []string{"Alexandre Dumas"}}}, vol2.ID},
			{"vol2_blood_royal", importData{Work: model.Work{Title: "Blood Royal: Or, The Son of Milady", Authors: []string{"Alexandre Dumas"}}}, vol2.ID},
			{"vol3_de", importData{Work: model.Work{Title: "The Vicomte de Bragelonne", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_of", importData{Work: model.Work{Title: "The Vicomte of Bragelonne", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_ten_years", importData{Work: model.Work{Title: "Ten Years Later", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_fr", importData{Work: model.Work{Title: "Le Vicomte de Bragelonne", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_louise_accent", importData{Work: model.Work{Title: "Louise de la Vallière", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_louise_plain", importData{Work: model.Work{Title: "Louise de la Valliere", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_louise_key", importData{Work: model.Work{Key: "/works/OL36787W", Title: "Louise de la Vallière", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_mask_isbn_override", importData{Work: model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}, Edition: model.Edition{ISBN13: "9780199537259"}}, vol3.ID},
			{"vol3_mask_key_override", importData{Work: model.Work{Key: "/works/OL36371W", Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol3_mask_fr", importData{Work: model.Work{Title: "Le Masque de Fer", Authors: []string{"Alexandre Dumas"}}}, vol3.ID},
			{"vol2_pere", importData{Work: model.Work{Title: "Blood Royal", Authors: []string{"Alexandre Dumas père"}}}, vol2.ID},
		}
		for _, tc := range mapped {
			w, ed, status, ok := c.matchLocalImport(tc.data)
			if !ok || status != model.ImportRowMatched || w.ID != tc.want || ed.ID != 0 {
				t.Errorf("%s: matchLocalImport = (work=%d, ed=%d, status=%v, ok=%v), want (work=%d, ed=0, Matched, true)",
					tc.name, w.ID, ed.ID, status, ok, tc.want)
			}
		}

		// Verify CSV import preserves RawJSON and KeepUnresolvedEdition when EditionID=0 with ISBN.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Man in the Iron Mask", "Alexandre Dumas", "9780199537259", "paperback", "read", ""},
			[]string{"Blood Royal: Or, The Son of Milady", "Alexandre Dumas", "ASINB00LB7D1XE", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if len(rows) != 2 {
			t.Fatalf("got %d rows, want 2", len(rows))
		}
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != vol3.ID || rows[0].ResolvedEditionID != 0 || rows[0].RawJSON == "" {
			t.Errorf("row[0] = %+v, want Matched work=%d ed=0 with RawJSON preserved", rows[0], vol3.ID)
		}
		if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != vol2.ID || rows[1].ResolvedEditionID != 0 || rows[1].RawJSON == "" {
			t.Errorf("row[1] = %+v, want Matched work=%d ed=0 with RawJSON preserved", rows[1], vol2.ID)
		}
		if calls := remoteCalls.Load(); calls != 0 {
			t.Errorf("D'Artagnan CSV import made %d remote HTTP calls, want 0", calls)
		}

		// Guards: graphic novels, comics, adaptations, SparkNotes, non-Dumas, Dumas fils, empty author.
		rejected := []struct {
			name string
			data importData
		}{
			{"graphic_novel_title", importData{Work: model.Work{Title: "Man in the Iron Mask Graphic Novel", Authors: []string{"Alexandre Dumas"}}}},
			{"graphic_novel_format", importData{Work: model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}, RawFormat: "Graphic Novel"}},
			{"comic_format", importData{Work: model.Work{Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}, RawFormat: "Comic"}},
			{"sparknotes", importData{Work: model.Work{Title: "The Man in the Iron Mask: SparkNotes", Authors: []string{"Alexandre Dumas"}}}},
			{"adaptation", importData{Work: model.Work{Title: "The Three Musketeers (Adaptation)", Authors: []string{"Alexandre Dumas"}}}},
			{"non_dumas_blood_royal", importData{Work: model.Work{Title: "Blood Royal", Authors: []string{"E. J. Rath"}}}},
			{"non_dumas_iron_mask", importData{Work: model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Jane Doe"}}}},
			{"dumas_fils", importData{Work: model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas fils"}}}},
			{"empty_author_key", importData{Work: model.Work{Key: "/works/OL36371W", Title: "The Man in the Iron Mask"}}},
		}
		for _, tc := range rejected {
			if key := dArtagnanCanonicalKey(tc.data); key != "" {
				t.Errorf("%s: dArtagnanCanonicalKey = %q, want empty", tc.name, key)
			}
		}
	})

	t.Run("no_op_when_canonical_works_absent_from_l1", func(t *testing.T) {
		c, st, _, _, _ := setup(t, Options{DisableRemote: true})
		other := checked(st.PutWork(model.Work{Key: "/works/OL99999W", Title: "Blood Royal", Authors: []string{"Alexandre Dumas"}}))(t)

		// Canonical OL36462W is absent, so matchDArtagnanCanonical returns false and normal L1 matching wins.
		if w, ok := c.matchDArtagnanCanonical(importData{Work: model.Work{Title: "Blood Royal", Authors: []string{"Alexandre Dumas"}}}); ok {
			t.Fatalf("expected matchDArtagnanCanonical false when OL36462W absent, got %+v", w)
		}
		w, ed, status, ok := c.matchLocalImport(importData{Work: model.Work{Title: "Blood Royal", Authors: []string{"Alexandre Dumas"}}})
		if !ok || status != model.ImportRowMatched || w.ID != other.ID || ed.ID != 0 {
			t.Fatalf("normal L1 matching altered when canonical works absent: (work=%d, ed=%d, status=%v, ok=%v)", w.ID, ed.ID, status, ok)
		}
	})
}

func TestDArtagnanReviewFixes(t *testing.T) {
	t.Run("1_preserves_identifier_conflicts_and_non_dartagnan_id_matches", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}}))(t)
		edVol3 := checked(st.PutEdition(model.Edition{WorkID: vol3.ID, Title: "The Vicomte of Bragelonne", ISBN13: "9780140449266"}))(t)
		splitMask := checked(st.PutWork(model.Work{Key: "/works/OL36371W", Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: splitMask.ID, Title: "The Man in the Iron Mask", ISBN13: "9780199537259"}))(t)
		war := checked(st.PutWork(model.Work{Key: "/works/OL801W", Title: "War and Peace", Authors: []string{"Leo Tolstoy"}}))(t)
		edWar := checked(st.PutEdition(model.Edition{WorkID: war.ID, Title: "War and Peace", ISBN13: "9780140447934", GoodreadsID: "801"}))(t)

		// Conflicting ISBN-10 vs ISBN-13 on a D'Artagnan row must stay Ambiguous.
		conflictCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1001", "The Man in the Iron Mask", "Alexandre Dumas", "0140449132", "9780199537259", "read"},
			// Cross-work conflict: GoodreadsID of War and Peace + ISBN13 of OL36371W.
			[]string{"801", "The Man in the Iron Mask", "Alexandre Dumas", "", "9780199537259", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(conflictCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		for i, r := range rows {
			if r.Status != model.ImportRowAmbiguous || r.ResolvedWorkID != 0 {
				t.Fatalf("row[%d] = %+v, want ImportRowAmbiguous with WorkID=0", i, r)
			}
		}

		// Valid ISBN of non-D'Artagnan work must NOT be overridden to OL36738W.
		w, ed, status, matched := c.matchLocalImport(importData{
			Work:    model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}},
			Edition: model.Edition{ISBN13: "9780140447934"},
		})
		if !matched || status != model.ImportRowMatched || w.ID != war.ID || ed.ID != edWar.ID {
			t.Fatalf("non-D'Artagnan ISBN match = (work=%d ed=%d status=%v ok=%v), want War and Peace (%d/%d)",
				w.ID, ed.ID, status, matched, war.ID, edWar.ID)
		}

		// Exact ISBN belonging to canonical OL36738W itself preserves its matched edition.
		w, ed, status, matched = c.matchLocalImport(importData{
			Work:    model.Work{Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}},
			Edition: model.Edition{ISBN13: "9780140449266"},
		})
		if !matched || status != model.ImportRowMatched || w.ID != vol3.ID || ed.ID != edVol3.ID {
			t.Fatalf("canonical OL36738W ISBN match = (work=%d ed=%d status=%v ok=%v), want (%d/%d)",
				w.ID, ed.ID, status, matched, vol3.ID, edVol3.ID)
		}
	})

	t.Run("2_exact_titles_and_listed_subtitles_only", func(t *testing.T) {
		accepted := []struct {
			title string
			want  string
		}{
			{"Twenty Years After: A Sequel to the Three Musketeers", "/works/OL36462W"},
			{"Blood Royal: Or, The Son of Milady", "/works/OL36462W"},
			{"Blood Royal: The Son of Milady", "/works/OL36462W"},
			{"The Vicomte of Bragelonne: Ten Years Later", "/works/OL36738W"},
			{"The Vicomte de Bragelonne: Ten Years Later", "/works/OL36738W"},
			{"The Vicomte de Bragelonne: Louise de la Vallière", "/works/OL36738W"},
			{"The Three Musketeers (The Musketeers Cycle, #1)", "/works/OL36861W"},
			{"The Three Musketeers (Unabridged)", "/works/OL36861W"},
		}
		for _, tc := range accepted {
			got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: tc.title, Authors: []string{"Alexandre Dumas"}}})
			if got != tc.want {
				t.Errorf("dArtagnanCanonicalKey(%q) = %q, want %q", tc.title, got, tc.want)
			}
		}

		rejected := []string{
			"The Three Musketeers Returns",
			"Twenty Years After: The Sequel",
			"The Man in the Iron Mask: The Return",
			"Blood Royal: Unrelated Subtitle",
			"The Vicomte de Bragelonne: Volume Two",
		}
		for _, title := range rejected {
			if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: title, Authors: []string{"Alexandre Dumas"}}}); got != "" {
				t.Errorf("dArtagnanCanonicalKey(%q) = %q, want empty", title, got)
			}
		}
	})

	t.Run("3_derivative_markers_checked_on_raw_unstripped_title_and_format", func(t *testing.T) {
		rejectedTitles := []string{
			"The Three Musketeers (Manga)",
			"The Three Musketeers (A Retelling)",
			"The Three Musketeers (Abridged)",
			"The Three Musketeers: Summary",
			"The Three Musketeers: Analysis",
			"The Three Musketeers: CliffsNotes",
			"The Three Musketeers Study Guide",
			"The Three Musketeers (Graphic Novel)",
			"The Three Musketeers (Comic)",
			"The Three Musketeers (Comics)",
		}
		for _, title := range rejectedTitles {
			if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: title, Authors: []string{"Alexandre Dumas"}}}); got != "" {
				t.Errorf("dArtagnanCanonicalKey(%q) = %q, want empty", title, got)
			}
		}

		// Goodreads titleSeries strips trailing "(Manga #1)" from Work.Title; RawTitle must still reject it.
		grData := normalizeImport(model.ImportGoodreadsCSV, func(k string) string {
			return map[string]string{
				"title":  "The Three Musketeers (Manga #1)",
				"author": "Alexandre Dumas",
			}[k]
		})
		if got := dArtagnanCanonicalKey(grData); got != "" {
			t.Errorf("Goodreads Manga #1 dArtagnanCanonicalKey = %q, want empty (rawTitle=%q title=%q)", got, grData.RawTitle, grData.Work.Title)
		}

		// Unabridged format remains accepted; abridged format is rejected.
		if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}, RawFormat: "Audiobook (Unabridged)"}); got != "/works/OL36861W" {
			t.Errorf("unabridged format rejected: got %q, want /works/OL36861W", got)
		}
		if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}}, RawFormat: "Audiobook (Abridged)"}); got != "" {
			t.Errorf("abridged format accepted: got %q, want empty", got)
		}
	})

	t.Run("4_storygraph_author_suffix_and_surname_first_normalization", func(t *testing.T) {
		cases := []struct {
			rawAuthors string
			wantKey    string
		}{
			{"Alexandre Dumas, fils", ""},
			{"Dumas, Alexandre, fils", ""},
			{"Alexandre Dumas, Jr.", ""},
			{"Dumas, Alexandre, Jr.", ""},
			{"Alexandre Dumas, fils, Auguste Maquet", ""},
			{"Dumas, Alexandre", "/works/OL36861W"},
			{"Alexandre Dumas, père", "/works/OL36861W"},
			{"Dumas, Alexandre, pere", "/works/OL36861W"},
			{"Alexandre Dumas, Sr.", "/works/OL36861W"},
			{"Dumas, Alexandre, Sr.", "/works/OL36861W"},
			{"Alexandre Dumas, Auguste Maquet", "/works/OL36861W"},
		}
		for _, tc := range cases {
			data := normalizeImport(model.ImportStoryGraphCSV, func(k string) string {
				return map[string]string{
					"title":   "The Three Musketeers",
					"authors": tc.rawAuthors,
				}[k]
			})
			if got := dArtagnanCanonicalKey(data); got != tc.wantKey {
				t.Errorf("StoryGraph authors %q (parsed=%q): dArtagnanCanonicalKey = %q, want %q",
					tc.rawAuthors, data.Work.Authors, got, tc.wantKey)
			}
		}

		// Pre-split slice without RawAuthors must also reject "fils".
		if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas", "fils"}}}); got != "" {
			t.Errorf("pre-split [Alexandre Dumas, fils] accepted: %q", got)
		}
	})

	t.Run("5_identifier_resolved_split_keys_override_in_L1_L2_L3", func(t *testing.T) {
		maskISBNStr := "9780199537259"
		louiseISBNStr := "9780140449259"
		louiseISBN, okISBN := olarchive.ParseISBN13(louiseISBNStr)
		if !okISBN {
			t.Fatal("failed to parse louise ISBN")
		}
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 36787,
				Title:     "Louise de la Vallière",
				Authors:   []string{"Alexandre Dumas"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 367871, Title: "Louise de la Vallière", ISBN13: louiseISBN, Format: olarchive.FormatPrint},
				},
			},
		}, olarchive.WriterOptions{DisableColdIndex: true})

		remoteISBNStr := "9780140449242"
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/isbn/" + remoteISBNStr + ".json":
					return mockJSON(http.StatusOK, `{"key":"/books/OL36371M","title":"The Man in the Iron Mask","works":[{"key":"/works/OL36371W"}],"isbn_13":["`+remoteISBNStr+`"]}`), nil
				case "/works/OL36371W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL36371W","title":"The Man in the Iron Mask","authors":[{"author":{"key":"/authors/OL1A"}}]}`), nil
				case "/authors/OL1A.json":
					return mockJSON(http.StatusOK, `{"key":"/authors/OL1A","name":"Alexandre Dumas"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{OLArchive: arch, HTTPClient: client, RemoteRatePerSec: 1000})
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}}))(t)
		splitL1 := checked(st.PutWork(model.Work{Key: "/works/OL36371W", Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: splitL1.ID, Title: "The Man in the Iron Mask", ISBN13: maskISBNStr}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			// L1 split work matched by ISBN with non-exact edition title.
			[]string{"Iron Mask Collector Edition", "Alexandre Dumas", maskISBNStr, "paperback", "read", ""},
			// L2 split work OL36787W matched by ISBN.
			[]string{"Louise Collector Edition", "Alexandre Dumas", louiseISBNStr, "paperback", "read", ""},
			// L3 split work OL36371W matched by ISBN.
			[]string{"Iron Mask Remote Edition", "Alexandre Dumas", remoteISBNStr, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if len(rows) != 3 {
			t.Fatalf("got %d rows, want 3", len(rows))
		}
		for i, r := range rows {
			if r.Status != model.ImportRowMatched || r.ResolvedWorkID != vol3.ID || r.ResolvedEditionID != 0 {
				t.Errorf("row[%d] = %+v, want Matched work=%d ed=0", i, r, vol3.ID)
			}
		}
		if _, found := c.lookupWorkByKeyOrAlias("/works/OL36787W"); found {
			t.Errorf("L2 split work /works/OL36787W should not have been persisted when overridden to OL36738W")
		}
	})

	t.Run("6_keep_unresolved_edition_on_dartagnan_work_only_match", func(t *testing.T) {
		c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}}))(t)
		edVicomte := checked(st.PutEdition(model.Edition{WorkID: vol3.ID, Title: "The Vicomte of Bragelonne"}))(t)

		// Existing book & finished read tied to edVicomte.ID.
		existingData := importData{
			Work: model.Work{Title: "The Vicomte of Bragelonne", Authors: []string{"Alexandre Dumas"}},
			Reading: service.ImportedBook{
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: importDate("2024/01/15")}},
			},
		}
		ok(t, svc.MergeImportedBook(t.Context(), alice, buildImportedBook(vol3, edVicomte, existingData)))

		// Unit check: KeepUnresolvedEdition is true even with NO ISBN/ASIN.
		maskData := normalizeImport(model.ImportGoodreadsCSV, func(k string) string {
			return map[string]string{
				"title":           "The Man in the Iron Mask",
				"author":          "Alexandre Dumas",
				"exclusive shelf": "read",
				"date read":       "2025/05/01",
			}[k]
		})
		in := buildImportedBook(vol3, model.Edition{}, maskData)
		if !in.KeepUnresolvedEdition {
			t.Fatalf("buildImportedBook KeepUnresolvedEdition = false for D'Artagnan work-only match, want true")
		}

		// End-to-end: new read-through for Iron Mask must keep EditionID=0 while Vicomte read keeps edVicomte.ID.
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf", "Date Read"},
			[]string{"2001", "The Man in the Iron Mask", "Alexandre Dumas", "", "", "read", "2025/05/01"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != vol3.ID || rows[0].ResolvedEditionID != 0 {
			t.Fatalf("row[0] = %+v, want Matched work=%d ed=0", rows[0], vol3.ID)
		}

		var vicomteEdID, maskEdID uint32
		var foundVicomte, foundMask bool
		ok(t, st.ViewLibrary(alice, func(v store.LibraryView) error {
			book, exists := v.GetBook(vol3.ID)
			if !exists {
				t.Fatalf("expected user book for vol3 (%d)", vol3.ID)
			}
			v.ReadThroughs(book.ID, func(r model.ReadThrough) bool {
				if r.EndedDate == importDate("2024/01/15") {
					vicomteEdID, foundVicomte = r.EditionID, true
				}
				if r.EndedDate == importDate("2025/05/01") {
					maskEdID, foundMask = r.EditionID, true
				}
				return true
			})
			return nil
		}))
		if !foundVicomte || vicomteEdID != edVicomte.ID {
			t.Fatalf("Vicomte read = (found=%v ed=%d), want (true, %d)", foundVicomte, vicomteEdID, edVicomte.ID)
		}
		if !foundMask || maskEdID != 0 {
			t.Fatalf("Iron Mask read = (found=%v ed=%d), want (true, 0)", foundMask, maskEdID)
		}
	})

	t.Run("7_asin_parsed_from_raw_csv_before_clean_isbn", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{"ASIN:B00-LB7D1XE", ""},
			{"ASIN:B00 LB7D1XE", ""},
			{"ASINB00LB7D1XE", "B00LB7D1XE"},
			{"ASIN:B00LB7D1XE", "B00LB7D1XE"},
			{"ASIN B00LB7D1XE", "B00LB7D1XE"},
			{"B00LB7D1XE", "B00LB7D1XE"},
		}
		for _, tc := range cases {
			data := normalizeImport(model.ImportStoryGraphCSV, func(k string) string {
				return map[string]string{
					"title":    "Test Audiobook",
					"authors":  "Test Author",
					"isbn/uid": tc.raw,
					"format":   "audio",
				}[k]
			})
			if data.Edition.ASIN != tc.want {
				t.Errorf("normalizeImport isbn/uid=%q -> ASIN=%q, want %q", tc.raw, data.Edition.ASIN, tc.want)
			}
		}
	})
}

func TestDArtagnanAstraR2Fixes(t *testing.T) {
	t.Run("1_unrecognized_sequel_subtitle_never_auto_matches_canonical_in_L1_L2_L3", func(t *testing.T) {
		// L1-only offline check.
		cL1, stL1, _, aliceL1, _ := setup(t, Options{DisableRemote: true})
		_ = checked(stL1.PutWork(model.Work{Key: "/works/OL36861W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)
		_ = checked(stL1.PutWork(model.Work{Key: "/works/OL36462W", Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 800}))(t)
		_ = checked(stL1.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 700}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Twenty Years After: The Sequel", "Alexandre Dumas", "", "", "read"},
			[]string{"2", "Blood Royal: Unrelated Subtitle", "Alexandre Dumas", "", "", "read"},
			[]string{"3", "The Man in the Iron Mask: The Return", "Alexandre Dumas", "", "", "read"},
		)
		jobL1 := checked(cL1.RunImport(t.Context(), aliceL1, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL1 := jobRows(t, stL1, aliceL1, jobL1.ID)
		for i, r := range rowsL1 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L1 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}

		// L2 cold-index archive check (canonical works absent from L1).
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      36462,
				Title:          "Twenty Years After",
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 800,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 364621, Title: "Twenty Years After", Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})
		cL2, stL2, _, aliceL2, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		jobL2 := checked(cL2.RunImport(t.Context(), aliceL2, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL2 := jobRows(t, stL2, aliceL2, jobL2.ID)
		for i, r := range rowsL2 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L2 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}

		// L3 remote search check (canonical works absent from L1 & L2).
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/search.json" {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL36462W","title":"Twenty Years After","author_name":["Alexandre Dumas"],"edition_count":500},
						{"key":"/works/OL36861W","title":"The Three Musketeers","author_name":["Alexandre Dumas"],"edition_count":800},
						{"key":"/works/OL36738W","title":"The Vicomte of Bragelonne","author_name":["Alexandre Dumas"],"edition_count":300}
					]}`), nil
				}
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		cL3, stL3, _, aliceL3, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		jobL3 := checked(cL3.RunImport(t.Context(), aliceL3, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL3 := jobRows(t, stL3, aliceL3, jobL3.ID)
		for i, r := range rowsL3 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L3 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}
	})

	t.Run("2_stripped_manga_series_tag_blocked_across_ordinary_L1_L2_L3_fallbacks", func(t *testing.T) {
		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Three Musketeers (Manga #1)", "Alexandre Dumas", "", "", "read"},
			[]string{"2", "Dune (Manga #1)", "Frank Herbert", "", "", "read"},
		)

		// L1: both canonical OL36861W and ordinary non-canonical work present.
		cL1, stL1, _, aliceL1, _ := setup(t, Options{DisableRemote: true})
		_ = checked(stL1.PutWork(model.Work{Key: "/works/OL99991W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 500}))(t)
		_ = checked(stL1.PutWork(model.Work{Key: "/works/OL1001W", Title: "Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 900}))(t)
		jobL1 := checked(cL1.RunImport(t.Context(), aliceL1, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL1 := jobRows(t, stL1, aliceL1, jobL1.ID)
		for i, r := range rowsL1 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L1 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}

		// L2 cold-index archive (strictly ascending OLWorkNum).
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      1001,
				Title:          "Dune",
				Authors:        []string{"Frank Herbert"},
				SeedPopularity: 900,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 10011, Title: "Dune", Format: olarchive.FormatPrint}},
			},
			{
				OLWorkNum:      99991,
				Title:          "The Three Musketeers",
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 500,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 999911, Title: "The Three Musketeers", Format: olarchive.FormatPrint}},
			},
		}, olarchive.WriterOptions{})
		cL2, stL2, _, aliceL2, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		jobL2 := checked(cL2.RunImport(t.Context(), aliceL2, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL2 := jobRows(t, stL2, aliceL2, jobL2.ID)
		for i, r := range rowsL2 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L2 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}

		// L3 remote search.
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/search.json" {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"/works/OL99991W","title":"The Three Musketeers","author_name":["Alexandre Dumas"],"edition_count":500},
						{"key":"/works/OL1001W","title":"Dune","author_name":["Frank Herbert"],"edition_count":900}
					]}`), nil
				}
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		cL3, stL3, _, aliceL3, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		jobL3 := checked(cL3.RunImport(t.Context(), aliceL3, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsL3 := jobRows(t, stL3, aliceL3, jobL3.ID)
		for i, r := range rowsL3 {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("L3 row[%d] (%q) = %+v, want Unmatched with WorkID=0", i, r.RawTitle, r)
			}
		}
	})

	t.Run("3_generational_suffix_conflicts_rejected_in_authorPairMatch_and_RunImport", func(t *testing.T) {
		rejectPairs := [][2]string{
			{"Alexandre Dumas, fils", "Alexandre Dumas"},
			{"Alexandre Dumas fils", "Alexandre Dumas"},
			{"Alexandre Dumas, Jr.", "Alexandre Dumas"},
			{"Alexandre Dumas, Sr.", "Alexandre Dumas"},
			{"Alexandre Dumas, Jr.", "Alexandre Dumas, Sr."},
			{"John Smith II", "John Smith"},
			{"John Smith III", "John Smith"},
			{"John Smith III", "John Smith II"},
		}
		for _, p := range rejectPairs {
			if authorPairMatch(p[0], p[1]) || authorPairMatch(p[1], p[0]) {
				t.Errorf("authorPairMatch(%q, %q) = true, want false", p[0], p[1])
			}
		}
		acceptPairs := [][2]string{
			{"J. Smith Jr.", "John Smith Jr."},
			{"John Smith III", "J. Smith III"},
			{"Alexandre Dumas fils", "Alexandre Dumas, fils"},
		}
		for _, p := range acceptPairs {
			if !authorPairMatch(p[0], p[1]) || !authorPairMatch(p[1], p[0]) {
				t.Errorf("authorPairMatch(%q, %q) = false, want true", p[0], p[1])
			}
		}

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL99992W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 500}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL99993W", Title: "Family Legacy", Authors: []string{"John Smith"}, SeedPopularity: 500}))(t)

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "The Three Musketeers", "Alexandre Dumas, fils", "", "", "read"},
			[]string{"2", "Family Legacy", "John Smith Jr.", "", "", "read"},
			[]string{"3", "Family Legacy", "John Smith III", "", "", "read"},
		)
		jobGR := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rowsGR := jobRows(t, st, alice, jobGR.ID)
		for i, r := range rowsGR {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("Goodreads row[%d] (%q by %q) = %+v, want Unmatched", i, r.RawTitle, r.RawAuthor, r)
			}
		}

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Three Musketeers", "Alexandre Dumas, fils", "", "paperback", "read", ""},
			[]string{"The Three Musketeers", "Dumas, Alexandre, fils", "", "paperback", "read", ""},
		)
		jobSG := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rowsSG := jobRows(t, st, alice, jobSG.ID)
		for i, r := range rowsSG {
			if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
				t.Fatalf("StoryGraph row[%d] (%q by %q) = %+v, want Unmatched", i, r.RawTitle, r.RawAuthor, r)
			}
		}
	})

	t.Run("4_forceWorkOnly_preserves_KeepUnresolvedEdition_on_identifier_free_translated_archive_override", func(t *testing.T) {
		const translatedTitle = "Der Mann in der eisernen Maske"
		if got := dArtagnanCanonicalKey(importData{Work: model.Work{Title: translatedTitle, Authors: []string{"Alexandre Dumas"}}}); got != "" {
			t.Fatalf("expected unrecognized translated title %q to have empty canonical key, got %q", translatedTitle, got)
		}

		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      36371,
				Title:          translatedTitle,
				Authors:        []string{"Alexandre Dumas"},
				SeedPopularity: 400,
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 363711, Title: translatedTitle, Format: olarchive.FormatPrint},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, svc, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}}))(t)
		edVicomte := checked(st.PutEdition(model.Edition{WorkID: vol3.ID, Title: "The Vicomte of Bragelonne"}))(t)

		existingData := importData{
			Work: model.Work{Title: "The Vicomte of Bragelonne", Authors: []string{"Alexandre Dumas"}},
			Reading: service.ImportedBook{
				Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: importDate("2024/01/15")}},
			},
		}
		ok(t, svc.MergeImportedBook(t.Context(), alice, buildImportedBook(vol3, edVicomte, existingData)))

		grCSV := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf", "Date Read"},
			[]string{"4001", translatedTitle, "Alexandre Dumas", "", "", "read", "2025/05/01"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != vol3.ID || rows[0].ResolvedEditionID != 0 {
			t.Fatalf("row[0] = %+v, want Matched vol3(%d) ed=0", rows[0], vol3.ID)
		}

		var vicomteEdID, translatedEdID uint32
		var foundVicomte, foundTranslated bool
		ok(t, st.ViewLibrary(alice, func(v store.LibraryView) error {
			book, exists := v.GetBook(vol3.ID)
			if !exists {
				t.Fatalf("expected user book for vol3 (%d)", vol3.ID)
			}
			v.ReadThroughs(book.ID, func(r model.ReadThrough) bool {
				if r.EndedDate == importDate("2024/01/15") {
					vicomteEdID, foundVicomte = r.EditionID, true
				}
				if r.EndedDate == importDate("2025/05/01") {
					translatedEdID, foundTranslated = r.EditionID, true
				}
				return true
			})
			return nil
		}))
		if !foundVicomte || vicomteEdID != edVicomte.ID {
			t.Fatalf("Vicomte read = (found=%v ed=%d), want (true, %d)", foundVicomte, vicomteEdID, edVicomte.ID)
		}
		if !foundTranslated || translatedEdID != 0 {
			t.Fatalf("translated Iron Mask read = (found=%v ed=%d), want (true, 0)", foundTranslated, translatedEdID)
		}
	})

	t.Run("5_offline_disableRemote_batch_driver_runs_matchDArtagnanCanonical_for_unresolved_ids", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		vol2 := checked(st.PutWork(model.Work{Key: "/works/OL36462W", Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 800}))(t)
		vol3 := checked(st.PutWork(model.Work{Key: "/works/OL36738W", Title: "The Vicomte of Bragelonne: Ten Years Later", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 700}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: vol2.ID, Title: "Twenty Years After"}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: vol3.ID, Title: "The Vicomte of Bragelonne"}))(t)
		// Distracting non-canonical duplicate must not beat canonical OL36738W.
		_ = checked(st.PutWork(model.Work{Key: "/works/OL99993W", Title: "The Man in the Iron Mask", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 950}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"The Man in the Iron Mask", "Alexandre Dumas", "9780306406157", "paperback", "read", ""},
			[]string{"Blood Royal: Or, The Son of Milady", "Alexandre Dumas", "ASINB00LB7D1XE", "audio", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		if job.MatchedRows != 2 || job.NeedsReviewRows != 0 {
			t.Fatalf("offline D'Artagnan job = %+v, want 2 matched / 0 needs review", job)
		}
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != vol3.ID || rows[0].ResolvedEditionID != 0 || rows[0].RawJSON == "" {
			t.Fatalf("row[0] = %+v, want Matched vol3(%d) ed=0 with RawJSON preserved", rows[0], vol3.ID)
		}
		if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != vol2.ID || rows[1].ResolvedEditionID != 0 || rows[1].RawJSON == "" {
			t.Fatalf("row[1] = %+v, want Matched vol2(%d) ed=0 with RawJSON preserved", rows[1], vol2.ID)
		}
	})
}

func TestDArtagnanAstraR3GenerationalSuffixUnresolvedIDFallback(t *testing.T) {
	rejectPairs := [][2]string{
		{"Alexandre Dumas, fils", "Alexandre Dumas"},
		{"Alexandre Dumas fils", "Alexandre Dumas"},
		{"Alexandre Dumas, Jr.", "Alexandre Dumas"},
		{"Alexandre Dumas, Sr.", "Alexandre Dumas"},
		{"Alexandre Dumas, Jr.", "Alexandre Dumas, Sr."},
		{"John Smith II", "John Smith"},
		{"John Smith III", "John Smith"},
		{"John Smith III", "John Smith II"},
	}
	for _, p := range rejectPairs {
		if authorPairFullNameMatch(p[0], p[1]) || authorPairFullNameMatch(p[1], p[0]) {
			t.Errorf("authorPairFullNameMatch(%q, %q) = true, want false", p[0], p[1])
		}
		if appleStrongAuthorPair(p[0], p[1]) || appleStrongAuthorPair(p[1], p[0]) {
			t.Errorf("appleStrongAuthorPair(%q, %q) = true, want false", p[0], p[1])
		}
	}
	acceptPairs := [][2]string{
		{"Alexandre Dumas fils", "Alexandre Dumas, fils"},
		{"John Smith Jr.", "John Smith, Jr."},
		{"John Smith III", "John Smith III"},
	}
	for _, p := range acceptPairs {
		if !authorPairFullNameMatch(p[0], p[1]) || !authorPairFullNameMatch(p[1], p[0]) {
			t.Errorf("authorPairFullNameMatch(%q, %q) = false, want true", p[0], p[1])
		}
		if !appleStrongAuthorPair(p[0], p[1]) || !appleStrongAuthorPair(p[1], p[0]) {
			t.Errorf("appleStrongAuthorPair(%q, %q) = false, want true", p[0], p[1])
		}
	}

	cOff, stOff, _, aliceOff, _ := setup(t, Options{DisableRemote: true})
	_ = checked(stOff.PutWork(model.Work{Key: "/works/OL36861W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)
	_ = checked(stOff.PutWork(model.Work{Key: "/works/OL99994W", Title: "Family Legacy", Authors: []string{"John Smith"}, SeedPopularity: 500}))(t)

	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"1", "The Three Musketeers", "Alexandre Dumas, fils", "", "9780306406157", "read"},
		[]string{"2", "Family Legacy", "John Smith Jr.", "", "9780140449136", "read"},
	)
	jobOffGR := checked(cOff.RunImport(t.Context(), aliceOff, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	_, rowsOffGR := jobRows(t, stOff, aliceOff, jobOffGR.ID)
	for i, r := range rowsOffGR {
		if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
			t.Fatalf("offline Goodreads unresolved-ISBN row[%d] (%q by %q) = %+v, want Unmatched", i, r.RawTitle, r.RawAuthor, r)
		}
	}

	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"The Three Musketeers", "Alexandre Dumas, fils", "ASINB00LB7D1XE", "audio", "read", ""},
		[]string{"The Three Musketeers", "Alexandre Dumas, fils", "9780306406157", "paperback", "read", ""},
	)
	jobOffSG := checked(cOff.RunImport(t.Context(), aliceOff, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	_, rowsOffSG := jobRows(t, stOff, aliceOff, jobOffSG.ID)
	for i, r := range rowsOffSG {
		if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
			t.Fatalf("offline StoryGraph unresolved-ID row[%d] (%q by %q) = %+v, want Unmatched", i, r.RawTitle, r.RawAuthor, r)
		}
	}

	// Online strict unresolved-ISBN/ASIN fallback must also reject generational suffix mismatches.
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/search.json" {
				return mockJSON(http.StatusOK, `{"docs":[
					{"key":"/works/OL36861W","title":"The Three Musketeers","author_name":["Alexandre Dumas"],"edition_count":800}
				]}`), nil
			}
			return mockJSON(http.StatusNotFound, `{}`), nil
		}),
	}
	cOnline, stOnline, _, aliceOnline, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	_ = checked(stOnline.PutWork(model.Work{Key: "/works/OL36861W", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, SeedPopularity: 900}))(t)
	jobOnlineSG := checked(cOnline.RunImport(t.Context(), aliceOnline, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	_, rowsOnlineSG := jobRows(t, stOnline, aliceOnline, jobOnlineSG.ID)
	for i, r := range rowsOnlineSG {
		if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 {
			t.Fatalf("online StoryGraph unresolved-ID row[%d] (%q by %q) = %+v, want Unmatched", i, r.RawTitle, r.RawAuthor, r)
		}
	}
}
