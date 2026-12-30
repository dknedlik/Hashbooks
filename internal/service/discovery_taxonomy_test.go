package service_test

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestTitleNormalizationAndSeriesPreservation(t *testing.T) {
	t.Run("StripEditionNoise and HasEditionNoise", func(t *testing.T) {
		tests := []struct {
			name      string
			in        string
			want      string
			wantNoise bool
		}{
			{
				name:      "barnes and noble classics paren",
				in:        "Pride and Prejudice (Barnes & Noble Classics Edition)",
				want:      "Pride and Prejudice",
				wantNoise: true,
			},
			{
				name:      "barnes and noble classics unpunctuated",
				in:        "Pride and Prejudice Barnes & Noble Classics Edition",
				want:      "Pride and Prejudice",
				wantNoise: true,
			},
			{
				name:      "penguin classics paren",
				in:        "Crime and Punishment (Penguin Classics)",
				want:      "Crime and Punishment",
				wantNoise: true,
			},
			{
				name:      "oxford worlds classics",
				in:        "The Brothers Karamazov (Oxford World's Classics)",
				want:      "The Brothers Karamazov",
				wantNoise: true,
			},
			{
				name:      "bantam classics",
				in:        "Frankenstein (Bantam Classics)",
				want:      "Frankenstein",
				wantNoise: true,
			},
			{
				name:      "modern library",
				in:        "Ulysses (Modern Library)",
				want:      "Ulysses",
				wantNoise: true,
			},
			{
				name:      "signet classics",
				in:        "1984 (Signet Classics)",
				want:      "1984",
				wantNoise: true,
			},
			{
				name:      "wordsworth classics",
				in:        "Moby-Dick (Wordsworth Classics)",
				want:      "Moby-Dick",
				wantNoise: true,
			},
			{
				name:      "everymans library",
				in:        "Middlemarch (Everyman's Library)",
				want:      "Middlemarch",
				wantNoise: true,
			},
			{
				name:      "vintage classics",
				in:        "The Trial (Vintage Classics)",
				want:      "The Trial",
				wantNoise: true,
			},
			{
				name:      "harper perennial",
				in:        "Brave New World (Harper Perennial)",
				want:      "Brave New World",
				wantNoise: true,
			},
			{
				name:      "anniversary edition colon",
				in:        "Dune: 50th Anniversary Edition",
				want:      "Dune",
				wantNoise: true,
			},
			{
				name:      "revised edition dash",
				in:        "The Elements of Style - Revised Edition",
				want:      "The Elements of Style",
				wantNoise: true,
			},
			{
				name:      "unabridged edition brackets",
				in:        "The Count of Monte Cristo [Unabridged Edition]",
				want:      "The Count of Monte Cristo",
				wantNoise: true,
			},
			{
				name:      "collectors edition comma",
				in:        "The Hobbit, Collector's Edition",
				want:      "The Hobbit",
				wantNoise: true,
			},
			{
				name:      "deluxe illustrated stacked",
				in:        "The Lord of the Rings (Deluxe Edition) [Illustrated Edition]",
				want:      "The Lord of the Rings",
				wantNoise: true,
			},
			{
				name:      "compound imprint and unabridged",
				in:        "War and Peace (Penguin Classics, Unabridged, 2005)",
				want:      "War and Peace",
				wantNoise: true,
			},
			{
				name:      "series tag preserved never stripped as noise",
				in:        "Dune (Dune Chronicles #1)",
				want:      "Dune (Dune Chronicles #1)",
				wantNoise: false,
			},
			{
				name:      "series book N preserved",
				in:        "The Final Empire (Mistborn, Book 1)",
				want:      "The Final Empire (Mistborn, Book 1)",
				wantNoise: false,
			},
			{
				name:      "edition noise stripped while trailing series preserved",
				in:        "Dune (Dune Chronicles #1) (50th Anniversary Edition)",
				want:      "Dune (Dune Chronicles #1)",
				wantNoise: true,
			},
			{
				name:      "conservative guard standalone illustrated edition",
				in:        "The Illustrated Edition",
				want:      "The Illustrated Edition",
				wantNoise: false,
			},
			{
				name:      "conservative guard standalone collectors edition",
				in:        "Collector's Edition",
				want:      "Collector's Edition",
				wantNoise: false,
			},
			{
				name:      "conservative guard late edition real title",
				in:        "The Late Edition",
				want:      "The Late Edition",
				wantNoise: false,
			},
			{
				name:      "conservative guard leading imprint name in real title",
				in:        "Penguin Classics: A History",
				want:      "Penguin Classics: A History",
				wantNoise: false,
			},
			{
				name:      "conservative guard real sequel",
				in:        "Dune Messiah",
				want:      "Dune Messiah",
				wantNoise: false,
			},
			{
				name:      "unicode byte-length changing rune turkish I",
				in:        "İSTANBUL: Penguin Classics",
				want:      "İSTANBUL",
				wantNoise: true,
			},
			{
				name:      "unicode byte-length changing rune U+023A",
				in:        "Ⱥlpha — Revised Edition",
				want:      "Ⱥlpha",
				wantNoise: true,
			},
			{
				name:      "top-level delimiter guard inside parens",
				in:        "Dune (Saga #1, Revised Edition)",
				want:      "Dune (Saga #1, Revised Edition)",
				wantNoise: false,
			},
			{
				name:      "unmatched open paren preserved intact",
				in:        "Dune (Saga #1, Revised Edition",
				want:      "Dune (Saga #1, Revised Edition",
				wantNoise: false,
			},
			{
				name:      "unmatched open paren after colon preserved intact",
				in:        "Dune: (Revised Edition",
				want:      "Dune: (Revised Edition",
				wantNoise: false,
			},
			{
				name:      "unmatched open bracket after colon preserved intact",
				in:        "Dune: [Revised Edition",
				want:      "Dune: [Revised Edition",
				wantNoise: false,
			},
			{
				name:      "unmatched open paren after colon no space preserved intact",
				in:        "Dune:(Revised Edition",
				want:      "Dune:(Revised Edition",
				wantNoise: false,
			},
			{
				name:      "trailing noise stripped while mixed paren preserved",
				in:        "Dune (Saga #1, Revised Edition) (Penguin Classics)",
				want:      "Dune (Saga #1, Revised Edition)",
				wantNoise: true,
			},
			{
				name:      "ambiguous unpunctuated modern library preserved",
				in:        "A History of the Modern Library",
				want:      "A History of the Modern Library",
				wantNoise: false,
			},
			{
				name:      "ambiguous unpunctuated vintage books preserved",
				in:        "Collecting Vintage Books",
				want:      "Collecting Vintage Books",
				wantNoise: false,
			},
			{
				name:      "box set preserved as identity evidence",
				in:        "Dune (Box Set)",
				want:      "Dune (Box Set)",
				wantNoise: false,
			},
			{
				name:      "boxed set preserved as identity evidence",
				in:        "The Lord of the Rings (Boxed Set)",
				want:      "The Lord of the Rings (Boxed Set)",
				wantNoise: false,
			},
			{
				name:      "omnibus edition colon preserved as identity evidence",
				in:        "Dune: Omnibus Edition",
				want:      "Dune: Omnibus Edition",
				wantNoise: false,
			},
			{
				name:      "omnibus edition unpunctuated preserved as identity evidence",
				in:        "Foundation Omnibus Edition",
				want:      "Foundation Omnibus Edition",
				wantNoise: false,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := service.StripEditionNoise(tc.in)
				if !utf8.ValidString(got) {
					t.Fatalf("StripEditionNoise(%q) produced invalid UTF-8: %q", tc.in, got)
				}
				if got != tc.want {
					t.Fatalf("StripEditionNoise(%q) = %q, want %q", tc.in, got, tc.want)
				}
				if gotNoise := service.HasEditionNoise(tc.in); gotNoise != tc.wantNoise {
					t.Fatalf("HasEditionNoise(%q) = %v, want %v", tc.in, gotNoise, tc.wantNoise)
				}
			})
		}
	})

	t.Run("StripEditionNoise linear-time stress on repeated suffixes", func(t *testing.T) {
		inputs := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "unpunctuated_5000_repeats",
				in:   "Dune" + strings.Repeat(" Revised Edition", 5000),
				want: "Dune",
			},
			{
				name: "colon_plus_5000_repeats",
				in:   "Dune: " + strings.Repeat(" Revised Edition", 5000),
				want: "Dune",
			},
		}
		for _, tc := range inputs {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Now()
				got := service.StripEditionNoise(tc.in)
				elapsed := time.Since(start)
				if got != tc.want {
					t.Fatalf("StripEditionNoise(%s) = %q, want %q", tc.name, got, tc.want)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("StripEditionNoise(%s) took %v, expected fast linear-time completion", tc.name, elapsed)
				}
			})
		}
	})

	t.Run("SplitTitleSeries preserves conflicting volumes", func(t *testing.T) {
		base1, refs1 := service.SplitTitleSeries("Dune (Dune Chronicles #1)")
		base2, refs2 := service.SplitTitleSeries("Dune (Dune Chronicles #2)")
		if base1 != "Dune" || len(refs1) != 1 || refs1[0] != (service.TitleSeriesRef{Name: "Dune Chronicles", Number: "1"}) {
			t.Fatalf("SplitTitleSeries #1 = %q, %+v", base1, refs1)
		}
		if base2 != "Dune" || len(refs2) != 1 || refs2[0] != (service.TitleSeriesRef{Name: "Dune Chronicles", Number: "2"}) {
			t.Fatalf("SplitTitleSeries #2 = %q, %+v", base2, refs2)
		}

		baseMulti, refsMulti := service.SplitTitleSeries("Book Title (Series A, #1, Series B, #2.5)")
		if baseMulti != "Book Title" || len(refsMulti) != 2 ||
			refsMulti[0] != (service.TitleSeriesRef{Name: "Series A", Number: "1"}) ||
			refsMulti[1] != (service.TitleSeriesRef{Name: "Series B", Number: "2.5"}) {
			t.Fatalf("SplitTitleSeries multi = %q, %+v", baseMulti, refsMulti)
		}

		baseVol, refsVol := service.SplitTitleSeries("Foundation (Foundation, Book 3)")
		if baseVol != "Foundation" || len(refsVol) != 1 || refsVol[0] != (service.TitleSeriesRef{Name: "Foundation", Number: "3"}) {
			t.Fatalf("SplitTitleSeries Book 3 = %q, %+v", baseVol, refsVol)
		}

		baseBare, refsBare := service.SplitTitleSeries("Dune #4")
		if baseBare != "Dune" || len(refsBare) != 1 || refsBare[0] != (service.TitleSeriesRef{Name: "", Number: "4"}) {
			t.Fatalf("SplitTitleSeries bare #4 = %q, %+v", baseBare, refsBare)
		}

		// Non-series parens untouched.
		baseNo, refsNo := service.SplitTitleSeries("Pride and Prejudice (Penguin Classics)")
		if baseNo != "Pride and Prejudice (Penguin Classics)" || len(refsNo) != 0 {
			t.Fatalf("SplitTitleSeries non-series = %q, %+v", baseNo, refsNo)
		}
	})

	t.Run("DisplayTitle blocks noisy L2 English editions while translating non-Latin", func(t *testing.T) {
		tests := []struct {
			name      string
			workTitle string
			ed        model.Edition
			want      string
		}{
			{
				name:      "noisy B&N classics does not override golden title",
				workTitle: "Pride and Prejudice",
				ed:        model.Edition{Title: "Pride and Prejudice (Barnes & Noble Classics Edition)", Language: "eng"},
				want:      "Pride and Prejudice",
			},
			{
				name:      "noisy subtitle clutter does not override golden title",
				workTitle: "Pride and Prejudice",
				ed:        model.Edition{Title: "Pride and Prejudice: A Novel", Language: "eng"},
				want:      "Pride and Prejudice",
			},
			{
				name:      "series tag clutter does not override golden title",
				workTitle: "Dune",
				ed:        model.Edition{Title: "Dune (Dune Chronicles #1)", Language: "eng"},
				want:      "Dune",
			},
			{
				name:      "ampersand equivalent does not override golden title",
				workTitle: "Pride and Prejudice",
				ed:        model.Edition{Title: "Pride & Prejudice", Language: "eng"},
				want:      "Pride and Prejudice",
			},
			{
				name:      "article drop does not override golden title",
				workTitle: "The Great Gatsby",
				ed:        model.Edition{Title: "Great Gatsby", Language: "eng"},
				want:      "The Great Gatsby",
			},
			{
				name:      "clean English translation of French Latin title still wins",
				workTitle: "Les trois Mousquetaires",
				ed:        model.Edition{Title: "The Three Musketeers", Language: "eng"},
				want:      "The Three Musketeers",
			},
			{
				name:      "clean English translation of German Latin title still wins",
				workTitle: "Die Verwandlung",
				ed:        model.Edition{Title: "The Metamorphosis", Language: "eng"},
				want:      "The Metamorphosis",
			},
			{
				name:      "clean English translation of French elision title still wins",
				workTitle: "L'Étranger",
				ed:        model.Edition{Title: "The Stranger", Language: "eng"},
				want:      "The Stranger",
			},
			{
				name:      "clean English cognate translation with foreign article still wins",
				workTitle: "El Aleph",
				ed:        model.Edition{Title: "The Aleph", Language: "eng"},
				want:      "The Aleph",
			},
			{
				name:      "exact German foreign article cognate still wins",
				workTitle: "Der Hobbit",
				ed:        model.Edition{Title: "The Hobbit", Language: "eng"},
				want:      "The Hobbit",
			},
			{
				name:      "foreign article cognate must not match extended title",
				workTitle: "Der Hobbit",
				ed:        model.Edition{Title: "The Hobbit Returns", Language: "eng"},
				want:      "Der Hobbit",
			},
			{
				name:      "foreign article cognate must not match derivative title",
				workTitle: "Der Hobbit",
				ed:        model.Edition{Title: "The Return of the Hobbit", Language: "eng"},
				want:      "Der Hobbit",
			},
			{
				name:      "foreign article cognate must not allow subtitle extension",
				workTitle: "El Aleph",
				ed:        model.Edition{Title: "The Aleph and Other Stories", Language: "eng"},
				want:      "El Aleph",
			},
			{
				name:      "sequel edition title must not replace English canonical work title",
				workTitle: "Dune",
				ed:        model.Edition{Title: "Dune Messiah", Language: "eng"},
				want:      "Dune",
			},
			{
				name:      "unrelated English edition title must not replace English canonical work title",
				workTitle: "The Hobbit",
				ed:        model.Edition{Title: "The Lord of the Rings", Language: "eng"},
				want:      "The Hobbit",
			},
			{
				name:      "conflicting volume edition must not replace canonical work title",
				workTitle: "Dune (Dune Chronicles #1)",
				ed:        model.Edition{Title: "Dune (Dune Chronicles #2)", Language: "eng"},
				want:      "Dune (Dune Chronicles #1)",
			},
			{
				name:      "conflicting volume book number must not replace foreign work title",
				workTitle: "Les trois Mousquetaires",
				ed:        model.Edition{Title: "The Three Musketeers, Book 2", Language: "eng"},
				want:      "Les trois Mousquetaires",
			},
			{
				name:      "derivative encyclopedia title must not replace canonical work title",
				workTitle: "Dune",
				ed:        model.Edition{Title: "The Dune Encyclopedia", Language: "eng"},
				want:      "Dune",
			},
			{
				name:      "derivative prequel or sequel subtitle must not replace canonical work title",
				workTitle: "Dune",
				ed:        model.Edition{Title: "Children of Dune", Language: "eng"},
				want:      "Dune",
			},
			{
				name:      "box set compilation edition must not replace foreign work title",
				workTitle: "Les trois Mousquetaires",
				ed:        model.Edition{Title: "The Three Musketeers Box Set", Language: "eng"},
				want:      "Les trois Mousquetaires",
			},
			{
				name:      "noisy English translation of non-Latin title is stripped cleanly",
				workTitle: "Преступление и наказание",
				ed:        model.Edition{Title: "Crime and Punishment (Penguin Classics)", Language: "eng"},
				want:      "Crime and Punishment",
			},
			{
				name:      "non-Latin CJK work with Latin edition",
				workTitle: "三体",
				ed:        model.Edition{Title: "The Three-Body Problem"},
				want:      "The Three-Body Problem",
			},
			{
				name:      "latin workTitle strips Barnes and Noble Classics Series noise",
				workTitle: "Far from the Madding Crowd (Barnes and Noble Classics Series)",
				ed:        model.Edition{},
				want:      "Far from the Madding Crowd",
			},
			{
				name:      "latin workTitle strips Penguin Classics noise",
				workTitle: "Pride and Prejudice (Penguin Classics)",
				ed:        model.Edition{},
				want:      "Pride and Prejudice",
			},
			{
				name:      "latin workTitle strips noise when edition title matches",
				workTitle: "Pride and Prejudice (Penguin Classics)",
				ed:        model.Edition{Title: "Pride and Prejudice (Penguin Classics)", Language: "eng"},
				want:      "Pride and Prejudice",
			},
			{
				name:      "latin workTitle strips noise with clean English edition title",
				workTitle: "Far from the Madding Crowd (Barnes and Noble Classics Series)",
				ed:        model.Edition{Title: "Far from the Madding Crowd", Language: "eng"},
				want:      "Far from the Madding Crowd",
			},
			{
				name:      "latin workTitle strips noise with non-English edition",
				workTitle: "Pride and Prejudice (Penguin Classics)",
				ed:        model.Edition{Title: "Orgueil et Préjugés", Language: "fre"},
				want:      "Pride and Prejudice",
			},
			{
				name:      "latin workTitle guard A History of the Modern Library intact",
				workTitle: "A History of the Modern Library",
				ed:        model.Edition{},
				want:      "A History of the Modern Library",
			},
			{
				name:      "latin workTitle guard The Illustrated Edition intact",
				workTitle: "The Illustrated Edition",
				ed:        model.Edition{},
				want:      "The Illustrated Edition",
			},
			{
				name:      "latin workTitle guard Dune Saga Revised Edition intact",
				workTitle: "Dune (Saga #1, Revised Edition)",
				ed:        model.Edition{},
				want:      "Dune (Saga #1, Revised Edition)",
			},
			{
				name:      "latin workTitle guard unmatched open paren after colon intact",
				workTitle: "Dune: (Revised Edition",
				ed:        model.Edition{},
				want:      "Dune: (Revised Edition",
			},
			{
				name:      "latin workTitle guard Box Set intact",
				workTitle: "Dune (Box Set)",
				ed:        model.Edition{},
				want:      "Dune (Box Set)",
			},
			{
				name:      "latin workTitle guard Omnibus Edition intact",
				workTitle: "Foundation Omnibus Edition",
				ed:        model.Edition{},
				want:      "Foundation Omnibus Edition",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if got := service.DisplayTitle(tc.workTitle, tc.ed); got != tc.want {
					t.Fatalf("DisplayTitle(%q, %+v) = %q, want %q", tc.workTitle, tc.ed, got, tc.want)
				}
			})
		}

		// DisplayTitleForWork prefers clean English sibling over noisy English sibling for non-Latin works,
		// and never lets noisy or unrelated English siblings override a clean golden English work title.
		gotNonLatin := service.DisplayTitleForWork(
			"Мастер и Маргарита",
			model.Edition{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
			[]model.Edition{
				{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
				{ID: 2, Title: "The Master and Margarita (Vintage Classics)", Language: "eng"},
				{ID: 3, Title: "The Master and Margarita", Language: "eng"},
			},
		)
		if gotNonLatin != "The Master and Margarita" {
			t.Fatalf("DisplayTitleForWork non-Latin = %q, want The Master and Margarita", gotNonLatin)
		}

		gotGolden := service.DisplayTitleForWork(
			"Pride and Prejudice",
			model.Edition{},
			[]model.Edition{
				{ID: 1, Title: "Pride and Prejudice (Barnes & Noble Classics Edition)", Language: "eng"},
				{ID: 2, Title: "Pride and Prejudice: Deluxe Edition", Language: "eng"},
				{ID: 3, Title: "Pride and Prejudice and Zombies", Language: "eng"},
			},
		)
		if gotGolden != "Pride and Prejudice" {
			t.Fatalf("DisplayTitleForWork golden English = %q, want Pride and Prejudice", gotGolden)
		}

		gotDune := service.DisplayTitleForWork(
			"Dune",
			model.Edition{},
			[]model.Edition{
				{ID: 1, Title: "Dune Messiah", Language: "eng"},
				{ID: 2, Title: "Dune (Dune Chronicles #2)", Language: "eng"},
			},
		)
		if gotDune != "Dune" {
			t.Fatalf("DisplayTitleForWork Dune sequel/volume = %q, want Dune", gotDune)
		}

		// Foreign single-word Latin title with non-English sibling metadata evidence still translates.
		gotForeignMeta := service.DisplayTitleForWork(
			"Ficciones",
			model.Edition{},
			[]model.Edition{
				{ID: 1, Title: "Ficciones", Language: "spa"},
				{ID: 2, Title: "Fictions", Language: "eng"},
			},
		)
		if gotForeignMeta != "Fictions" {
			t.Fatalf("DisplayTitleForWork Ficciones with spa sibling = %q, want Fictions", gotForeignMeta)
		}

		// Noisy foreign-Latin workTitle still finds clean English translation via sibling metadata.
		gotNoisyForeignMeta := service.DisplayTitleForWork(
			"Ficciones (Penguin Classics)",
			model.Edition{},
			[]model.Edition{
				{ID: 1, Title: "Ficciones", Language: "spa"},
				{ID: 2, Title: "Fictions", Language: "eng"},
			},
		)
		if gotNoisyForeignMeta != "Fictions" {
			t.Fatalf("DisplayTitleForWork noisy Ficciones with spa sibling = %q, want Fictions", gotNoisyForeignMeta)
		}

		// Noisy Latin-script English workTitle is stripped by DisplayTitleForWork.
		gotNoisyWork := service.DisplayTitleForWork(
			"Far from the Madding Crowd (Barnes and Noble Classics Series)",
			model.Edition{},
			[]model.Edition{
				{ID: 1, Title: "Far from the Madding Crowd (Barnes and Noble Classics Series)", Language: "eng"},
			},
		)
		if gotNoisyWork != "Far from the Madding Crowd" {
			t.Fatalf("DisplayTitleForWork noisy English workTitle = %q, want Far from the Madding Crowd", gotNoisyWork)
		}
	})

	t.Run("DisplayTitle linear-time stress on repeated phrases", func(t *testing.T) {
		tests := []struct {
			name      string
			workTitle string
			edTitle   string
			want      string
		}{
			{
				name:      "single_word_non_boundary_repeats",
				workTitle: "der " + strings.Repeat("a", 5000),
				edTitle:   "z" + strings.Repeat("a", 25000) + "z",
				want:      "z" + strings.Repeat("a", 25000) + "z",
			},
			{
				name:      "multi_word_repeated_prefix_mismatch",
				workTitle: "der " + strings.Repeat("ab ", 5000) + "ac",
				edTitle:   strings.Repeat("ab ", 10000) + "ad",
				want:      strings.Repeat("ab ", 10000) + "ad",
			},
			{
				name:      "multi_word_non_boundary_then_whole_phrase_match",
				workTitle: "der a b a",
				edTitle:   "xa b a b a",
				want:      "der a b a",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Now()
				got := service.DisplayTitle(tc.workTitle, model.Edition{Title: tc.edTitle, Language: "eng"})
				elapsed := time.Since(start)
				if got != tc.want {
					t.Fatalf("DisplayTitle(%s) mismatch: got len=%d, want len=%d", tc.name, len(got), len(tc.want))
				}
				if elapsed > 2*time.Second {
					t.Fatalf("DisplayTitle(%s) took %v, expected fast linear-time completion", tc.name, elapsed)
				}
			})
		}
	})
}

func TestDiscoveryFilterAlgebraEraPresetsSameEditionAndPickThree(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// Seed rich discovery corpus exercising every Contract C8 invariant.
	// w1: Monte Cristo — Fiction, Adventure|Historical, Accessible|Propulsive|Cumulative, Tense|Atmospheric, 1844, English Unabridged Hardcover
	w1 := check(f.st.PutWork(model.Work{
		Key:            "/works/OL1001W",
		Title:          "The Count of Monte Cristo",
		Authors:        []string{"Alexandre Dumas"},
		Year:           1844,
		ReadingProfile: model.DemandAccessible | model.PacePropulsive | model.ContinuityCumulative,
		ToneMask:       model.ToneTense | model.ToneAtmospheric,
		GenreThemes:    model.GenreFiction | model.GenreAdventure | model.GenreHistorical,
		MedianPages:    1200,
	}))(t)
	ed1 := check(f.st.PutEdition(model.Edition{
		WorkID: w1.ID, Format: model.FormatHardcover, Language: "eng", Abridged: model.AbridgedUnabridged, PageCount: 1276,
	}))(t)

	// w2: Brothers Karamazov — Fiction, Literary, Demanding|Cumulative|Heavy, Reflective, 1880, English Abridged Audiobook 10h
	w2 := check(f.st.PutWork(model.Work{
		Key:            "/works/OL1002W",
		Title:          "The Brothers Karamazov",
		Authors:        []string{"Fyodor Dostoevsky"},
		Year:           1880,
		ReadingProfile: model.DemandDemanding | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneReflective,
		GenreThemes:    model.GenreFiction | model.GenreLiterary,
		MedianPages:    800,
	}))(t)
	ed2 := check(f.st.PutEdition(model.Edition{
		WorkID: w2.ID, Format: model.FormatAudiobook, Language: "eng", Abridged: model.AbridgedYes, AudioSeconds: 36000,
	}))(t)

	// w3: Meditations — Nonfiction, Philosophy, Demanding|DipIn, Reflective, 180 AD (Ancient!), French Print Unknown abridgement
	w3 := check(f.st.PutWork(model.Work{
		Key:            "/works/OL1003W",
		Title:          "Meditations",
		Authors:        []string{"Marcus Aurelius"},
		Year:           180,
		ReadingProfile: model.DemandDemanding | model.ContinuityDipIn,
		ToneMask:       model.ToneReflective,
		GenreThemes:    model.GenreNonfiction | model.GenrePhilosophy,
		MedianPages:    220,
	}))(t)
	ed3 := check(f.st.PutEdition(model.Edition{
		WorkID: w3.ID, Format: model.FormatPrint, Language: "fre", Abridged: model.AbridgedUnknown,
	}))(t)

	// w4: Iliad — BC (-750), Poetry + Fiction, Neither on Demand (0b11 internal-only!), no edition (EditionID == 0)
	w4 := check(f.st.PutWork(model.Work{
		Key:            "/works/OL1004W",
		Title:          "The Iliad",
		Authors:        []string{"Homer"},
		Year:           -750,
		ReadingProfile: model.DemandNeither | model.PaceUnhurried,
		ToneMask:       0, // Unknown tone
		GenreThemes:    model.GenreFiction | model.GenrePoetry,
	}))(t)

	// w5: Unclassified work WITH Classified=true metadata (Contract C2/C8: UnclassifiedOnly MUST ignore Classified flag!)
	// Also Year=0 with Edition.PublishYear=1995 (MUST NOT fall back to edition publish year!).
	w5 := check(f.st.PutWork(model.Work{
		Key:     "/works/OL1005W",
		Title:   "Unclassified Modern Mystery",
		Authors: []string{"Anon"},
		Year:    0,
	}))(t)
	wantErr(t, f.st.PutClassification(w5.ID, model.Classification{
		Source: model.ClassificationAIInferred,
	}), nil)
	f.st.ViewCatalog(func(cv store.CatalogView) {
		wn, ok := cv.WorkNumeric(w5.ID)
		if !ok || !wn.Classified {
			t.Fatalf("precondition failed: WorkNumeric(%d) = (%+v, %v), want Classified=true", w5.ID, wn, ok)
		}
	})
	ed5 := check(f.st.PutEdition(model.Edition{
		WorkID: w5.ID, Format: model.FormatAudiobook, Language: "eng", Abridged: model.AbridgedUnabridged, PublishYear: 1995, AudioSeconds: 14400,
	}))(t)

	// w6: Nonfiction Memoir (for Subject/Form AND across groups + PickThree TBR pool)
	w6 := check(f.st.PutWork(model.Work{
		Key:            "/works/OL1006W",
		Title:          "Endurance",
		Authors:        []string{"Alfred Lansing"},
		Year:           1959,
		ReadingProfile: model.PacePropulsive | model.EmotionalWeightGentle,
		ToneMask:       model.ToneHopeful | model.ToneWitty,
		GenreThemes:    model.GenreNonfiction | model.GenreHistory | model.GenreMemoir,
	}))(t)

	// Add w1..w6: w1..w5 as TBR, w6 as Finished (to verify PickThree only samples TBR).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1.ID, EditionID: ed1.ID, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2.ID, EditionID: ed2.ID, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w3.ID, EditionID: ed3.ID, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w4.ID, EditionID: 0, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w5.ID, EditionID: ed5.ID, Status: model.StatusTBR}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w6.ID, EditionID: 0, Status: model.StatusFinished}))(t)

	ids := func(bf service.BooksFilter) []uint32 {
		t.Helper()
		bf.ShelfSlot = -1
		if bf.Sort == "" {
			bf.Sort = "title_asc"
		}
		page := check(f.s.ListBooks(uid, bf))(t)
		out := make([]uint32, len(page.Books))
		for i, b := range page.Books {
			out[i] = b.Work.ID
		}
		slices.Sort(out)
		return out
	}

	// 1. GenreTheme: OR within facet, AND across Kind/Genre/Subject/Form, Exclude retains 0 Unknown.
	if got := ids(service.BooksFilter{GenreThemeInclude: model.GenreAdventure | model.GenreLiterary}); !slices.Equal(got, []uint32{w1.ID, w2.ID}) {
		t.Fatalf("OR within Genre = %v, want [%d %d]", got, w1.ID, w2.ID)
	}
	if got := ids(service.BooksFilter{GenreThemeInclude: model.GenreNonfiction | model.GenreHistory | model.GenreMemoir}); !slices.Equal(got, []uint32{w6.ID}) {
		t.Fatalf("AND across Kind+Subject+Form = %v, want [%d]", got, w6.ID)
	}
	if got := ids(service.BooksFilter{GenreThemeExclude: model.GenreFiction}); !slices.Equal(got, []uint32{w3.ID, w5.ID, w6.ID}) {
		t.Fatalf("Exclude Fiction (retaining Unknown w5) = %v, want [%d %d %d]", got, w3.ID, w5.ID, w6.ID)
	}

	// 2. Profile filter: Exclude rejects 0x0249; Exclude retains Unknown; 11 Neither is internal-only.
	for _, badExcl := range []uint16{
		model.ProfileFilterDemandUnknown,
		model.ProfileFilterPaceUnknown,
		model.ProfileFilterContinuityUnknown,
		model.ProfileFilterEmotionalWeightUnknown,
		model.ProfileExcludeUnknownBits,
		1 << 12,
	} {
		if _, err := f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, ProfileExclude: badExcl}); err != service.ErrInvalid {
			t.Fatalf("ProfileExclude=0x%04x err=%v, want ErrInvalid", badExcl, err)
		}
	}
	// Demand=Unknown include MUST NOT match w4 (which has DemandNeither = 0b11).
	if got := ids(service.BooksFilter{ProfileInclude: model.ProfileFilterDemandUnknown}); !slices.Equal(got, []uint32{w5.ID, w6.ID}) {
		t.Fatalf("DemandUnknown include = %v, want [%d %d] (excluding Neither w4)", got, w5.ID, w6.ID)
	}
	// Demand=Accessible OR Demanding include MUST NOT match w4 (DemandNeither) or w5/w6 (Unknown).
	if got := ids(service.BooksFilter{ProfileInclude: model.ProfileFilterDemandAccessible | model.ProfileFilterDemandDemanding}); !slices.Equal(got, []uint32{w1.ID, w2.ID, w3.ID}) {
		t.Fatalf("Demand Accessible|Demanding = %v, want [%d %d %d]", got, w1.ID, w2.ID, w3.ID)
	}
	// Exclude EmotionalWeightHeavy retains Unknown (w1, w3, w4, w5) and Gentle (w6), rejects only w2!
	if got := ids(service.BooksFilter{ProfileExclude: model.ProfileFilterEmotionalWeightHeavy}); !slices.Equal(got, []uint32{w1.ID, w3.ID, w4.ID, w5.ID, w6.ID}) {
		t.Fatalf("Exclude Heavy = %v, want all except w2(%d)", got, w2.ID)
	}

	// 3. Tone filter: OR within include, Exclude retains Unknown (w4, w5).
	if got := ids(service.BooksFilter{ToneInclude: model.ToneWitty | model.ToneTense}); !slices.Equal(got, []uint32{w1.ID, w6.ID}) {
		t.Fatalf("ToneInclude Witty|Tense = %v, want [%d %d]", got, w1.ID, w6.ID)
	}
	if got := ids(service.BooksFilter{ToneExclude: model.ToneReflective}); !slices.Equal(got, []uint32{w1.ID, w4.ID, w5.ID, w6.ID}) {
		t.Fatalf("ToneExclude Reflective = %v, want [%d %d %d %d]", got, w1.ID, w4.ID, w5.ID, w6.ID)
	}

	// 4. TaxonomyFlags: UnclassifiedOnly strictly independent of Classified=true!
	if got := ids(service.BooksFilter{TaxonomyFlags: model.TaxonomyFlagUnclassifiedOnly}); !slices.Equal(got, []uint32{w5.ID}) {
		t.Fatalf("UnclassifiedOnly = %v, want [%d] (even though Classified=true)", got, w5.ID)
	}
	if got := ids(service.BooksFilter{TaxonomyFlags: model.TaxonomyFlagUnknownTone}); !slices.Equal(got, []uint32{w4.ID, w5.ID}) {
		t.Fatalf("UnknownTone = %v, want [%d %d]", got, w4.ID, w5.ID)
	}
	if got := ids(service.BooksFilter{TaxonomyFlags: model.TaxonomyFlagUnknownGenre}); !slices.Equal(got, []uint32{w5.ID}) {
		t.Fatalf("UnknownGenre = %v, want [%d]", got, w5.ID)
	}
	if got := ids(service.BooksFilter{TaxonomyFlags: model.TaxonomyFlagUnknownKind}); !slices.Equal(got, []uint32{w5.ID}) {
		t.Fatalf("UnknownKind = %v, want [%d]", got, w5.ID)
	}

	// 5. EraPresets & NO edition-year fallback:
	ancient, ok := model.FindEraPreset("ancient")
	if !ok {
		t.Fatal("ancient era preset missing")
	}
	if got := ids(service.BooksFilter{MinPubYear: ancient.MinYear, MaxPubYear: ancient.MaxYear}); !slices.Equal(got, []uint32{w3.ID, w4.ID}) {
		t.Fatalf("Ancient era (%d..%d) = %v, want [%d %d]", ancient.MinYear, ancient.MaxYear, got, w3.ID, w4.ID)
	}
	// 1960-1999 MUST NOT match w5 even though ed5.PublishYear == 1995 (w5.Year == 0).
	era1960, _ := model.FindEraPreset("1960-1999")
	if got := ids(service.BooksFilter{MinPubYear: era1960.MinYear, MaxPubYear: era1960.MaxYear}); len(got) != 0 {
		t.Fatalf("1960-1999 matched %v, want [] (no edition-year fallback)", got)
	}
	// pub_year_asc puts w5 (Work.Year == 0, Edition.PublishYear == 1995) LAST, not sorted as 1995!
	pubAsc := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Sort: "pub_year_asc"}))(t)
	if pubAsc.Books[len(pubAsc.Books)-1].Work.ID != w5.ID {
		t.Fatalf("pub_year_asc last book = %d, want w5(%d) with Year==0", pubAsc.Books[len(pubAsc.Books)-1].Work.ID, w5.ID)
	}

	// 6. Same-edition fidelity + EditionID==0 semantics:
	// AbridgedFilterUnknown matches ed3 (AbridgedUnknown), w4 (EditionID==0), and w6 (EditionID==0).
	if got := ids(service.BooksFilter{AbridgedFilter: model.AbridgedFilterUnknown}); !slices.Equal(got, []uint32{w3.ID, w4.ID, w6.ID}) {
		t.Fatalf("AbridgedFilterUnknown = %v, want [%d %d %d]", got, w3.ID, w4.ID, w6.ID)
	}
	// Language="ENG" (case-insensitive) excludes EditionID==0 (w4, w6) and French ed3.
	if got := ids(service.BooksFilter{Language: "ENG"}); !slices.Equal(got, []uint32{w1.ID, w2.ID, w5.ID}) {
		t.Fatalf("Language=ENG = %v, want [%d %d %d]", got, w1.ID, w2.ID, w5.ID)
	}
	// AudioSeconds <= 5h (18000s) matches ed5 (14400s), excludes ed2 (36000s), excludes 0-duration & EditionID==0!
	if got := ids(service.BooksFilter{MaxAudioSeconds: 18000}); !slices.Equal(got, []uint32{w5.ID}) {
		t.Fatalf("MaxAudioSeconds=18000 = %v, want [%d]", got, w5.ID)
	}
	// Combined same-edition check: Audiobook + English + Unabridged + MinAudioSeconds 10000 -> only w5!
	if got := ids(service.BooksFilter{
		Format:          model.FormatAudiobook,
		Language:        "eng",
		AbridgedFilter:  model.AbridgedFilterUnabridged,
		MinAudioSeconds: 10000,
	}); !slices.Equal(got, []uint32{w5.ID}) {
		t.Fatalf("same-edition combined = %v, want [%d]", got, w5.ID)
	}

	// 7. PickThree: samples up to 3 TBR books without replacement BEFORE pagination.
	p3 := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, PickThree: true}))(t)
	if p3.Total != 3 || len(p3.Books) != 3 {
		t.Fatalf("PickThree total=%d len=%d, want 3/3", p3.Total, len(p3.Books))
	}
	seen := make(map[uint32]bool)
	for _, b := range p3.Books {
		if b.UserBook.Status != model.StatusTBR {
			t.Fatalf("PickThree returned non-TBR book %d status=%v", b.Work.ID, b.UserBook.Status)
		}
		if seen[b.Work.ID] {
			t.Fatalf("PickThree returned duplicate work %d", b.Work.ID)
		}
		seen[b.Work.ID] = true
	}
	// Pagination applied AFTER PickThree: Limit=2, Offset=0 => Total=3, len=2; Offset=2 => Total=3, len=1.
	p3Page1 := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, PickThree: true, Limit: 2, Offset: 0}))(t)
	if p3Page1.Total != 3 || len(p3Page1.Books) != 2 {
		t.Fatalf("PickThree page 1: total=%d len=%d, want 3/2", p3Page1.Total, len(p3Page1.Books))
	}
	p3Page2 := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, PickThree: true, Limit: 2, Offset: 2}))(t)
	if p3Page2.Total != 3 || len(p3Page2.Books) != 1 {
		t.Fatalf("PickThree page 2: total=%d len=%d, want 3/1", p3Page2.Total, len(p3Page2.Books))
	}
	// When <= 3 TBR books match, PickThree returns all matches.
	p3Small := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, PickThree: true, GenreThemeInclude: model.GenreAdventure | model.GenreLiterary}))(t)
	if p3Small.Total != 2 || len(p3Small.Books) != 2 {
		t.Fatalf("PickThree small pool: total=%d len=%d, want 2/2", p3Small.Total, len(p3Small.Books))
	}

	// 8. SmartShelf round-trip with new discovery fields.
	saved := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
		Name:              "Propulsive English Unabridged",
		ShelfSlot:         -1,
		GenreThemeInclude: uint32(model.GenreFiction | model.GenreAdventure),
		GenreThemeExclude: uint32(model.GenreHorror),
		ProfileInclude:    model.ProfileFilterPacePropulsive,
		ProfileExclude:    model.ProfileFilterEmotionalWeightHeavy,
		ToneInclude:       model.ToneTense,
		AbridgedFilter:    model.AbridgedFilterUnabridged,
		Language:          "  eng ",
	}))(t)
	if saved.Language != "eng" {
		t.Fatalf("saved.Language = %q, want eng", saved.Language)
	}
	if got := ids(service.SmartShelfFilter(saved)); !slices.Equal(got, []uint32{w1.ID}) {
		t.Fatalf("SmartShelfFilter(saved) = %v, want [%d]", got, w1.ID)
	}
}

func TestTranslatorPatchWipeExportAndBundlePersistence(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)

	// Reject control characters and oversized translator strings across every write path.
	for _, bad := range []string{
		"Robin\nBuss",
		"Robin\rBuss",
		"Robin\tBuss",
		"Robin\x00Buss",
		"Robin\x7fBuss",
		strings.Repeat("x", model.MaxTranslatorBytes+1),
	} {
		b := bad
		if err := f.s.SetUserBookTranslator(uid, wid, b); err != service.ErrInvalid {
			t.Fatalf("SetUserBookTranslator(%q) = %v, want ErrInvalid", b, err)
		}
		if _, err := f.s.RateAndReview(uid, wid, service.RateReviewInput{Translator: &b}); err != service.ErrInvalid {
			t.Fatalf("RateAndReview(%q) = %v, want ErrInvalid", b, err)
		}
		if _, err := f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{Translator: &b}); err != service.ErrInvalid {
			t.Fatalf("PatchRateReviewAndOverrides(%q) = %v, want ErrInvalid", b, err)
		}
		if _, err := f.s.UpdateBook(uid, wid, service.UpdateBookInput{Translator: &b}); err != service.ErrInvalid {
			t.Fatalf("UpdateBook(%q) = %v, want ErrInvalid", b, err)
		}
	}

	// Set book-level translator (trimmed) and verify RateAndReview omitting Translator preserves it (H6!).
	wantErr(t, f.s.SetUserBookTranslator(uid, wid, "  Robin Buss  "), nil)
	_ = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{
		Rating:       18,
		ReviewText:   "Brilliant translation",
		PrivateNotes: "Keep edition",
	}))(t)
	d := check(f.s.GetBookDetail(uid, wid))(t)
	if d.Translator != "Robin Buss" || d.UserBookText.Translator != "Robin Buss" || d.UserBookText.ReviewText != "Brilliant translation" {
		t.Fatalf("RateAndReview wiped translator: detail=%+v", d)
	}

	// Set per-read translator via UpdateReadThrough and SetReadThroughTranslator.
	rtID := d.ReadThroughs[0].ID
	readTr := "  Richard Pevear  "
	_ = check(f.s.UpdateReadThrough(uid, wid, rtID, service.ReadThroughPatch{Translator: &readTr}))(t)
	d = check(f.s.GetBookDetail(uid, wid))(t)
	if d.ReadThroughs[0].Translator != "Richard Pevear" {
		t.Fatalf("ReadThrough translator = %q, want Richard Pevear", d.ReadThroughs[0].Translator)
	}
	wantErr(t, f.s.SetReadThroughTranslator(uid, wid, rtID, "=Formula Translator"), nil)
	d = check(f.s.GetBookDetail(uid, wid))(t)
	if d.ReadThroughs[0].Translator != "=Formula Translator" {
		t.Fatalf("SetReadThroughTranslator = %q, want =Formula Translator", d.ReadThroughs[0].Translator)
	}

	// Verify ExportJSON, ExportCSV, ExportReadsCSV expose Translator + neutralize formulas.
	var jBuf bytes.Buffer
	wantErr(t, f.s.ExportJSON(uid, &jBuf), nil)
	var jOut struct {
		Books []struct {
			Text         model.UserBookText          `json:"text"`
			ReadThroughs []service.ReadThroughDetail `json:"read_throughs"`
		} `json:"books"`
	}
	wantErr(t, json.Unmarshal(jBuf.Bytes(), &jOut), nil)
	if len(jOut.Books) != 1 || jOut.Books[0].Text.Translator != "Robin Buss" || jOut.Books[0].ReadThroughs[0].Translator != "=Formula Translator" {
		t.Fatalf("ExportJSON translators = %+v", jOut.Books)
	}

	var rBuf bytes.Buffer
	wantErr(t, f.s.ExportReadsCSV(uid, &rBuf), nil)
	rRows := check(csv.NewReader(&rBuf).ReadAll())(t)
	if rRows[0][13] != "translator" || rRows[1][13] != "'=Formula Translator" {
		t.Fatalf("ExportReadsCSV translator col = header:%q val:%q", rRows[0][13], rRows[1][13])
	}

	// Passing empty Translator via PatchRateReviewAndOverrides clears it.
	empty := "   "
	_ = check(f.s.PatchRateReviewAndOverrides(uid, wid, service.PatchBookInput{Translator: &empty}))(t)
	d = check(f.s.GetBookDetail(uid, wid))(t)
	if d.Translator != "" || d.UserBookText.Translator != "" || d.UserBookText.ReviewText != "Brilliant translation" {
		t.Fatalf("clearing translator corrupted text: %+v", d.UserBookText)
	}

	// Re-set book translator, finish + add another read with translator, then RemoveBook(..., wipeText=true)
	// must scrub BOTH UserBookText.Translator and EVERY ReadThrough's ReadTranslator!
	wantErr(t, f.s.SetUserBookTranslator(uid, wid, "Constance Garnett"), nil)
	wantErr(t, f.s.RemoveBook(uid, wid, true), nil)
	wantErr(t, f.s.RestoreBook(uid, wid), nil)
	dAfterWipe := check(f.s.GetBookDetail(uid, wid))(t)
	if dAfterWipe.Translator != "" || dAfterWipe.UserBookText != (model.UserBookText{}) || dAfterWipe.ReadThroughs[0].Translator != "" {
		t.Fatalf("RemoveBook(wipeText=true) left translator data: text=%+v readTr=%q",
			dAfterWipe.UserBookText, dAfterWipe.ReadThroughs[0].Translator)
	}
}

func TestRemoveBookChunkedWipeIncludesReadTranslators(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260101}))(t)
	wantErr(t, f.s.SetUserBookTranslator(uid, wid, "Book Translator"), nil)
	d := check(f.s.GetBookDetail(uid, wid))(t)
	rtID := d.ReadThroughs[0].ID
	wantErr(t, f.s.SetReadThroughTranslator(uid, wid, rtID, "Read Translator"), nil)

	// Attach > 256 ProgressNotes so RemoveBook(wipeText=true) takes the chunked (> ImportBatchMaxOps) path.
	for i := range store.ImportBatchMaxOps + 5 {
		_ = check(f.s.AddNote(uid, service.AddNoteInput{
			WorkID:        wid,
			ReadThroughID: rtID,
			Kind:          model.NoteThought,
			Text:          fmt.Sprintf("Note %d", i),
		}))(t)
	}

	wantErr(t, f.s.RemoveBook(uid, wid, true), nil)
	wantErr(t, f.s.RestoreBook(uid, wid), nil)

	after := check(f.s.GetBookDetail(uid, wid))(t)
	if after.Translator != "" || after.UserBookText != (model.UserBookText{}) || after.ReadThroughs[0].Translator != "" {
		t.Fatalf("chunked wipe left translator: text=%+v readTr=%q", after.UserBookText, after.ReadThroughs[0].Translator)
	}
	notes := check(f.s.ListNotes(uid, service.NotesFilter{WorkID: wid}))(t)
	if notes.Total != 0 {
		t.Fatalf("chunked wipe left %d notes", notes.Total)
	}
}

func TestResolveWorkByKeyAndAlias(t *testing.T) {
	f := newFixture(t)

	w := check(f.st.PutWork(model.Work{
		Key:          "/works/OL555W",
		Title:        "Canonical Work",
		Authors:      []string{"Author"},
		MergedOLKeys: []string{"/works/OL556W", "/works/OL557W"},
	}))(t)
	wSE := check(f.st.PutWork(model.Work{
		Key:     "se:alexandre-dumas/the-count-of-monte-cristo",
		Title:   "Monte Cristo SE",
		Authors: []string{"Alexandre Dumas"},
	}))(t)

	for _, key := range []string{"/works/OL555W", "OL555W", "/works/OL556W", "OL557W"} {
		id, ok := f.s.ResolveWorkByKey(key)
		if !ok || id != w.ID {
			t.Fatalf("ResolveWorkByKey(%q) = (%d, %v), want (%d, true)", key, id, ok, w.ID)
		}
		got, ok := f.s.GetWorkByKey(key)
		if !ok || got.ID != w.ID {
			t.Fatalf("GetWorkByKey(%q) = (%d, %v), want (%d, true)", key, got.ID, ok, w.ID)
		}
	}
	if id, ok := f.s.ResolveWorkByKey("se:alexandre-dumas/the-count-of-monte-cristo"); !ok || id != wSE.ID {
		t.Fatalf("ResolveWorkByKey(se:) = (%d, %v), want (%d, true)", id, ok, wSE.ID)
	}
	if _, ok := f.s.ResolveWorkByKey("/works/OL999999W"); ok {
		t.Fatal("expected unknown work key to return false")
	}
}

func TestAnalyticsNewTaxonomyDistributions(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	w1 := check(f.st.PutWork(model.Work{
		Key:            "an-1",
		Title:          "Book One",
		Authors:        []string{"A"},
		ReadingProfile: model.DemandAccessible | model.PacePropulsive | model.ContinuityNeither,
		ToneMask:       model.ToneWitty | model.ToneHopeful,
		GenreThemes:    model.GenreFiction | model.GenreSciFi,
	}))(t)
	w2 := check(f.st.PutWork(model.Work{
		Key:            "an-2",
		Title:          "Book Two",
		Authors:        []string{"B"},
		ReadingProfile: model.DemandDemanding | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneReflective,
		GenreThemes:    model.GenreNonfiction | model.GenreHistory | model.GenreEssays,
	}))(t)

	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w1.ID, Status: model.StatusFinished}))(t)
	_ = check(f.s.UpdateStatus(uid, w1.ID, model.StatusFinished, 0, 20260201))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w2.ID, Status: model.StatusFinished}))(t)
	_ = check(f.s.UpdateStatus(uid, w2.ID, model.StatusFinished, 0, 20260215))(t)

	stats := check(f.s.GetStats(uid, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	if stats.KindCounts[0] != 1 || stats.KindCounts[1] != 1 {
		t.Fatalf("KindCounts = %v, want [1 1]", stats.KindCounts)
	}
	if stats.ToneCounts[1] != 1 || stats.ToneCounts[2] != 1 || stats.ToneCounts[4] != 1 {
		t.Fatalf("ToneCounts = %v, want Hopeful=1 Reflective=1 Witty=1", stats.ToneCounts)
	}
	if stats.ProfileCounts[model.AxisDemand].ExtremeA != 1 || stats.ProfileCounts[model.AxisDemand].ExtremeB != 1 {
		t.Fatalf("Demand ProfileCounts = %+v", stats.ProfileCounts[model.AxisDemand])
	}
	if stats.ProfileCounts[model.AxisContinuity].Neither != 1 || stats.ProfileCounts[model.AxisContinuity].Unknown != 1 {
		t.Fatalf("Continuity ProfileCounts = %+v", stats.ProfileCounts[model.AxisContinuity])
	}
	if stats.ProfileCounts[model.AxisEmotionalWeight].ExtremeB != 1 || stats.ProfileCounts[model.AxisEmotionalWeight].Unknown != 1 {
		t.Fatalf("EmotionalWeight ProfileCounts = %+v", stats.ProfileCounts[model.AxisEmotionalWeight])
	}
	// Filter Stats by ProfileExclude (retaining Unknown).
	gentleOrUnknown := check(f.s.GetStats(uid, service.StatsFilter{
		Year:           2026,
		ShelfSlot:      -1,
		ProfileExclude: model.ProfileFilterEmotionalWeightHeavy,
	}))(t)
	if gentleOrUnknown.BooksFinished != 1 || gentleOrUnknown.KindCounts[0] != 1 || gentleOrUnknown.KindCounts[1] != 0 {
		t.Fatalf("filtered stats = %+v", gentleOrUnknown)
	}
}

func BenchmarkListBooksDiscoveryFilter(b *testing.B) {
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	st, err := store.Open(b.TempDir(), store.Options{})
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1,
		SessionTTL:       time.Hour,
	})
	u, err := svc.RegisterLocal(service.RegisterInput{
		Handle: "discbench", Email: "discbench@example.com", Password: password,
	})
	if err != nil {
		b.Fatalf("RegisterLocal: %v", err)
	}

	langs := [...]string{"eng", "fre", "ger", "jpn"}
	for i := range 500 {
		w, err := st.PutWork(model.Work{
			Key:            fmt.Sprintf("/works/OL%dW", 10000+i),
			Title:          fmt.Sprintf("Discovery Book %04d", i),
			Authors:        []string{fmt.Sprintf("Author %d", i%25)},
			Year:           int16(1800 + (i % 225)),
			ReadingProfile: model.ReadingProfile(i % 256),
			ToneMask:       model.ToneMask(1 << uint(i%5)),
			GenreThemes:    model.GenreFiction | model.GenreThemeMask(1<<uint(2+(i%11))),
			MedianPages:    uint32(180 + (i*17)%400),
		})
		if err != nil {
			b.Fatalf("PutWork: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:       w.ID,
			Format:       model.FormatAudiobook,
			Language:     langs[i%len(langs)],
			Abridged:     model.AbridgedState(i % 3),
			AudioSeconds: uint32(10000 + (i%20)*1800),
		})
		if err != nil {
			b.Fatalf("PutEdition: %v", err)
		}
		if _, err := svc.AddBook(u.ID, service.AddBookInput{
			WorkID:    w.ID,
			EditionID: ed.ID,
			Status:    model.StatusTBR,
		}); err != nil {
			b.Fatalf("AddBook: %v", err)
		}
	}

	// Zero-match hot filter scan isolates pure filter evaluation overhead (0 materialized summaries).
	zeroMatchFilter := service.BooksFilter{
		ShelfSlot:         -1,
		GenreThemeInclude: model.GenreNonfiction | model.GenrePhilosophy,
		GenreThemeExclude: model.GenreHorror,
		ProfileInclude:    model.ProfileFilterDemandAccessible | model.ProfileFilterPacePropulsive,
		ProfileExclude:    model.ProfileFilterEmotionalWeightHeavy,
		ToneInclude:       model.ToneWitty,
		AbridgedFilter:    model.AbridgedFilterUnabridged,
		Language:          "eng",
		MinAudioSeconds:   12000,
		MaxAudioSeconds:   30000,
		MinPubYear:        1800,
		MaxPubYear:        1899,
		Limit:             50,
	}

	b.Run("ZeroMatchHotScan", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			p, err := svc.ListBooks(u.ID, zeroMatchFilter)
			if err != nil || p.Total != 0 {
				b.Fatalf("ListBooks: err=%v total=%d", err, p.Total)
			}
		}
	})

	matchFilter := service.BooksFilter{
		ShelfSlot:         -1,
		GenreThemeInclude: model.GenreFiction | model.GenreFantasy | model.GenreSciFi,
		GenreThemeExclude: model.GenreHorror,
		ProfileExclude:    model.ProfileFilterEmotionalWeightHeavy,
		AbridgedFilter:    model.AbridgedFilterUnabridged,
		Language:          "eng",
		MinAudioSeconds:   10000,
		MaxAudioSeconds:   40000,
		MinPubYear:        1800,
		MaxPubYear:        1999,
		Limit:             50,
	}
	b.Run("MatchedDiscoveryPage", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			p, err := svc.ListBooks(u.ID, matchFilter)
			if err != nil || p.Total == 0 {
				b.Fatalf("ListBooks: err=%v total=%d", err, p.Total)
			}
		}
	})
}
