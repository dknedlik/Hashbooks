package catalog

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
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

func TestStrictISBNIsolationUnresolvedNeverAutoMatchesByTitleAuthor(t *testing.T) {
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
	w := checked(st.PutWork(model.Work{
		Key:            "/works/OL801W",
		Title:          "War and Peace",
		Authors:        []string{"Leo Tolstoy"},
		SeedPopularity: 950,
	}))(t)
	_ = checked(st.PutEdition(model.Edition{
		WorkID: w.ID,
		Title:  "War and Peace",
		ISBN13: "9780140447934",
		Format: model.FormatPaperback,
	}))(t)

	// Unresolved valid ISBN-13 and ASIN must NEVER silently auto-match by title/author in L1 or L2.
	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"War and Peace", "Leo Tolstoy", "9780306406157", "hardcover", "read", ""},
		[]string{"David Copperfield", "Charles Dickens", "9780306406157", "paperback", "read", ""},
		[]string{"War and Peace", "Leo Tolstoy", "B08G9PRS1K", "audio", "read", ""},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if job.MatchedRows != 0 || job.NeedsReviewRows != 3 {
		t.Fatalf("unresolved ISBN/ASIN job = %+v, want 0 matched / 3 needs review", job)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	for i, r := range rows {
		if r.Status != model.ImportRowUnmatched || r.ResolvedWorkID != 0 || r.ResolvedEditionID != 0 || r.RawJSON == "" {
			t.Fatalf("row %d violated strict ISBN isolation: %+v", i, r)
		}
		if !strings.Contains(r.RawJSON, r.RawISBN) {
			t.Fatalf("row %d lost RawISBN evidence in RawJSON: %s", i, fmt.Sprintf("%+v", r))
		}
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
