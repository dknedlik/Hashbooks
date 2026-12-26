package store

import (
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"hashbooks/internal/model"
)

func TestTokenize(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  []string
	}{
		{"ÁÀÂÄÃÅ ÉÈÊË ÍÌÎÏ ÓÒÔÖÕØ ÚÙÛÜ ÑÇÝŸ", []string{"aaaaaa", "eeee", "iiii", "oooooo", "uuuu", "ncyy"}},
		{"ẞÆŒ ŁĐÐÞ ŠŽČĆŘŇŤĎĞŞı", []string{"ssaeoe", "lddth", "szccrntdgsi"}},
		{"أإآٱـــىةؤئ أَوْلَاد", []string{"اااايهوي", "اولاد"}},
		{"Cafe\u0301 Ender's O’Brien OʼNeill", []string{"cafe", "enders", "obrien", "oneill"}},
		{"村上春樹 甲 アイの森 ไทย 1Q84村上", []string{"村上", "上春", "春樹", "甲", "アイ", "イの", "の森", "ไท", "ทย", "1q84", "村上"}},
		{"甲'乙 กิ ＋", []string{"甲", "乙", "ก"}},
		{"the / OF / It / 1984", []string{"the", "of", "it", "1984"}},
		{"... ـ \u0301", nil},
		{"Ā ē Ī ō Ū", []string{"a", "e", "i", "o", "u"}},
		{"'Salem's Lot", []string{"salems", "lot"}},
		{"’Salem’s Lot", []string{"salems", "lot"}},
		{"‘Salem‘s Lot `Ender`s", []string{"salems", "lot", "enders"}},
		{"ąęśźżńőűăěůșț ĄĘŚŹŻŃŐŰĂĚŮȘȚ", []string{"aeszznouaeust", "aeszznouaeust"}},
		{"ǎĉċĕėĝġģĥħĩĭįĵķĺļľŀņŏŕŗŝţŧũŭųǔŵŷ", []string{"acceeggghhiiijkllllnorrsttuuuuwy"}},
		{"ǍĈĊĔĖĜĠĢĤĦĨĬĮĴĶĹĻĽĿŅŎŔŖŜŢŦŨŬŲǓŴŶ", []string{"acceeggghhiiijkllllnorrsttuuuuwy"}},
		{"Sïlver-Arrow Monte-Cristo", []string{"silver", "arrow", "monte", "cristo"}},
	} {
		equal(t, tokenize(tt.input), tt.want)
	}
}

func searchIDs(s *Store, query string, limit int) []uint32 {
	var ids []uint32
	for _, w := range s.SearchWorks(query, limit) {
		ids = append(ids, w.ID)
	}
	return ids
}

func TestSearchWorksMultilingual(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	for _, tt := range []struct {
		title, author string
		queries       []string
	}{
		{"The Way of Kings", "Brandon Sanderson", []string{"way kings sand", "sanderson way", "way of kings"}},
		{"Mistborn", "Brandon Sanderson", []string{"mistb sand", "sand mistb"}},
		{"Ender's Game", "Orson Scott Card", []string{"Ender's Game", "enders card"}},
		{"The Third Policeman", "Flann O’Brien", []string{"O’Brien", "obrien"}},
		{"Cien años de soledad", "Gabriel García Márquez", []string{"garcia marquez", "anos soledad"}},
		{"Jane Eyre", "Charlotte Brontë", []string{"bronte"}},
		{"أَوْلَاد حَارَتِنَا", "نجيب محفوظ", []string{"نجيب محفوظ", "اولاد حارتنا"}},
		{"שָׁלוֹם עוֹלָם", "דָּוִד", []string{"שלום עולם", "דוד"}},
		{"Преступление и наказание", "Фёдор Достоевский", []string{"достоевский", "наказание"}},
		{"Οδύσσεια", "Όμηρος", []string{"οδύσσεια"}},
		{"채식주의자", "한강", []string{"한강"}},
		{"गोदान", "प्रेमचंद", []string{"गोदान", "प्रेमचंद"}},
		{"ノルウェイの森", "村上春樹", []string{"村上春樹", "ウェイの森"}},
		{"三体", "刘慈欣", []string{"三体", "刘慈欣", "三体 刘慈"}},
		{"1Q84", "村上春樹", []string{"1q84 村上", "村上 1q84"}},
		{"ภาษาไทย", "สมชาย", []string{"ไทย", "สมชาย"}},
		{"The Who", "Pete Townshend", []string{"the who", "who the"}},
		{"It", "Stephen King", []string{"it"}},
		{"1984", "George Orwell", []string{"1984"}},
	} {
		w := capture(s.PutWork(model.Work{Title: tt.title, Authors: []string{tt.author}})).must(t)
		for _, query := range tt.queries {
			if ids := searchIDs(s, query, 0); !slices.Contains(ids, w.ID) {
				t.Errorf("%q: IDs %v missing %q", query, ids, w.Title)
			}
		}
	}
	check(t, s.Compact())
	equal(t, searchIDs(s, "村上春樹", 0), []uint32{15, 13})
	equal(t, searchIDs(s, "the who", 0), []uint32{17})
	equal(t, searchIDs(s, "it", 0), []uint32{18})
	equal(t, searchIDs(s, "1984", 0), []uint32{19})
	equal(t, searchIDs(s, "三", 0), []uint32(nil))
	equal(t, searchIDs(s, "it king 1984", 0), []uint32(nil))
	for _, query := range []string{"", "\u0301 … '"} {
		equal(t, searchIDs(s, query, 2), []uint32{1, 2})
		equal(t, len(searchIDs(s, query, 0)), 19)
		equal(t, searchIDs(s, query, -1), searchIDs(s, query, 0))
	}
}

func TestSearchRankingAndPrefix(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	put := func(title string, authors ...string) {
		capture(s.PutWork(model.Work{Title: title, Authors: authors})).must(t)
	}
	put("The Silver Arrow")             // Contains phrase.
	put("Silver Arrow Returns")         // Starts with phrase.
	put("Sïlver-Arrow")                 // Exact normalized title.
	put("Silver", "Arrow")              // Exact across fields.
	put("Arrow Silver")                 // Both exact in title.
	put("Arrow", "Silver Arrow")        // Cross-field with one title match.
	put("Arrow Silver", "Silver Arrow") // Cross-field with two title matches.
	put("Silver Arrowsmith")            // Phrase prefix with a prefix-only token.
	put("Novel", "Silver Arrow")        // Author only.
	put("Silvery", "Arrow")             // Earlier exact token suppresses prefix.
	put("Arrows")
	put("Arrows", "Arrow", "Arrow") // Duplicate tokens across fields.

	want := []uint32{3, 2, 8, 1, 7, 6, 4, 5, 9}
	equal(t, searchIDs(s, "silver arrow", 0), want)
	equal(t, searchIDs(s, "silver arrow", -1), want)
	for k := 1; k <= len(want)+1; k++ {
		equal(t, searchIDs(s, "silver arrow", k), want[:min(k, len(want))])
	}
	equal(t, searchIDs(s, "si arrow", 20), []uint32(nil))
	equal(t, searchIDs(s, "silver ar", 20), []uint32(nil))
	equal(t, searchIDs(s, "arrows", 0), []uint32{11, 12, 8})
	equal(t, len(searchIDs(s, "silv arrow", 0)), 10)
	check(t, s.Compact())
	check(t, s.rebuildSearch())
	equal(t, searchIDs(s, "silver arrow", 20), want)
	at, _ := s.search.findVocab("arrows")
	equal(t, s.search.posting(at), []byte{11, 1})
	equal(t, s.search.baseVocab[at].docCount, uint32(2))

	// Equal normalized matches use original title rune length, then ID.
	put("Été!")
	put("ETE")
	put("été")
	equal(t, searchIDs(s, "ete", 0), []uint32{14, 15, 13})
}

func TestSearchPrefixCapAndOverriddenExact(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	exact := capture(s.PutWork(model.Work{Title: "Sample book"})).must(t)
	for i := 1; i < 140; i += 2 {
		capture(s.PutWork(model.Work{Title: fmt.Sprintf("Sample%03d book", i)})).must(t)
	}
	check(t, s.Compact())
	for i := 0; i < 140; i += 2 {
		capture(s.PutWork(model.Work{Title: fmt.Sprintf("Sample%03d book", i)})).must(t)
	}
	equal(t, searchIDs(s, "sample book", 0), []uint32{exact.ID})
	exact.Title = "Replacement"
	capture(s.PutWork(exact)).must(t)
	for range 3 {
		hits := s.SearchWorks("sample book", 0)
		equal(t, len(hits), searchPrefixLimit)
		slices.SortFunc(hits, func(a, b model.Work) int { return strings.Compare(a.Title, b.Title) })
		for i, w := range hits {
			equal(t, w.Title, fmt.Sprintf("Sample%03d book", i))
		}
	}
}

func TestSearchStopwordKeepsExactTitle(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	for range 10_000 {
		capture(s.PutWork(model.Work{Title: "The Long Road"})).must(t)
	}
	exact := capture(s.PutWork(model.Work{Title: "The"})).must(t)
	assertFirst := func() {
		t.Helper()
		hits := s.SearchWorks("the", 10)
		equal(t, len(hits), 10)
		equal(t, hits[0].ID, exact.ID)
		equal(t, hits[0].Title, "The")
	}
	assertFirst()
	check(t, s.Compact())
	assertFirst()
	equal(t, len(s.SearchWorks("the", 0)), 10_001)

	exact.Title = "The Short Road"
	capture(s.PutWork(exact)).must(t)
	hits := s.SearchWorks("the", 10)
	equal(t, len(hits), 10)
	equal(t, hits[0].ID, uint32(1))
}

func TestHighDFExactEquivalence(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	put := func(w model.Work) uint32 { return capture(s.PutWork(w)).must(t).ID }
	prefix := put(model.Work{Title: "Theater"})
	put(model.Work{Title: "Their"})
	for i := range searchPrefixLimit + 1 {
		put(model.Work{Title: fmt.Sprintf("Thez%03d", i)})
	}
	authorOnly := put(model.Work{Title: "Unrelated", Authors: []string{"The Writer"}})
	for i := range 5100 {
		title := fmt.Sprintf("The %s %d", strings.Repeat("é", 1+i%9), i)
		authors := []string{"Ada Writer"}
		if i%3 == 0 {
			authors = []string{"The Writer"}
		}
		put(model.Work{Title: title, Authors: authors})
	}
	late := put(model.Work{Title: "The X", Authors: []string{"The Writer"}})
	exact := put(model.Work{Title: "The"})
	check(t, s.Compact())
	check(t, s.rebuildSearch())
	at, found := s.search.findVocab("the")
	equal(t, found, true)
	top := slices.Clone(s.search.highDFPosting(at))
	equal(t, len(top), highDFTopK)
	equal(t, top[0], exact)
	equal(t, top[1], late)

	verify := func(limit int) []uint32 {
		t.Helper()
		var hits []searchHit
		var title, author [256]byte
		var matched [1]byte
		terms := []queryTerm{{term: "the", prefixEnd: "thez128"}}
		for i := 1; i < len(s.works); i++ {
			if hit, ok := s.scoreWork(uint32(i), []byte("the"), terms, false, title[:], author[:], matched[:]); ok {
				hits = append(hits, hit)
			}
		}
		slices.SortFunc(hits, func(a, b searchHit) int { return compareHits(b, a) })
		if limit > 0 {
			hits = hits[:min(len(hits), limit)]
		}
		want := make([]uint32, len(hits))
		for i, hit := range hits {
			want[i] = hit.id
		}
		got := searchIDs(s, "the", limit)
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("limit %d rank %d: got work %d, want %d (counts %d and %d)", limit, i, got[i], want[i], len(got), len(want))
			}
		}
		equal(t, len(got), len(want))
		return want
	}
	equal(t, verify(20)[0], exact)
	var mediocre []uint32
	var better uint32
	for i := range 15 {
		if i < 5 {
			better = put(model.Work{Title: "The!"})
		} else {
			mediocre = append(mediocre, put(model.Work{Title: "Unrelated story", Authors: []string{"The Writer"}}))
		}
	}
	equal(t, slices.Contains(verify(20), better), true)
	for _, id := range top[:50] {
		put(model.Work{ID: id, Title: "Replacement"})
	}
	// Fourteen cached base survivors cannot cover the query limit even
	// though the exact-token delta makes the combined candidate set larger.
	got := verify(20)
	for _, id := range mediocre {
		equal(t, slices.Contains(got, id), false)
	}
	if !slices.ContainsFunc(got, func(id uint32) bool { return id < exact && !slices.Contains(top, id) }) {
		t.Fatal("fallback did not recover any omitted base hits")
	}
	verify(80)
	all := verify(0)
	equal(t, slices.Index(all, prefix) > slices.Index(all, authorOnly), true)

	check(t, s.repackSearch())
	verify(20)
	newTop := put(model.Work{Title: "The"})
	check(t, s.repackSearch())
	equal(t, verify(20)[0], newTop)
}

func TestEytzingerVocabLookup(t *testing.T) {
	for _, n := range []int{0, 1, 63, 64, 65, 127, 128, 129, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			x := newSearchIndex(0, n, 0, 0)
			terms := make([]string, n)
			for i := range terms {
				terms[i] = fmt.Sprintf("term%04d界", 2*i)
				check(t, x.addVocab([]byte(terms[i]), 0, 0))
			}
			x.buildVocabRouting()
			verify := func(q string) {
				t.Helper()
				want := sort.SearchStrings(terms, q)
				i, found := x.findVocab(q)
				equal(t, i, want)
				equal(t, found, want < n && terms[want] == q)
			}
			verify("")
			verify("zzz")
			for i, term := range terms {
				for j := 1; j <= len(term); j++ {
					verify(term[:j])
				}
				verify(term + "z")
				verify(fmt.Sprintf("term%04d界", 2*i+1))
			}
		})
	}
}

func TestSearchUpdatesAndReopen(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Original", Authors: []string{"First Writer"}})).must(t)
	check(t, s.Compact())
	other := capture(s.PutWork(model.Work{Title: "Second", Authors: []string{"New Writer"}})).must(t)
	w.Title, w.Authors = "Interim", []string{"New Writer"}
	capture(s.PutWork(w)).must(t)
	equal(t, searchIDs(s, "new writer", 0), []uint32{other.ID, w.ID})
	equal(t, searchIDs(s, "original", 0), []uint32(nil))
	equal(t, searchIDs(s, "first", 0), []uint32(nil))
	w.Title, w.Authors = "Final", []string{"Last Writer"}
	capture(s.PutWork(w)).must(t)
	other.Title, other.Authors = "Changed", nil
	capture(s.PutWork(other)).must(t)
	for range 2 {
		for _, ghost := range []string{"original", "first", "interim", "new", "second"} {
			equal(t, searchIDs(s, ghost, 0), []uint32(nil))
		}
		equal(t, searchIDs(s, "last final", 0), []uint32{w.ID})
		equal(t, searchIDs(s, "changed", 0), []uint32{other.ID})
		check(t, s.Close())
		s = capture(Open(dir, opts)).must(t)
	}
	equal(t, s.search.deltaDocs, 0)
	equal(t, s.search.baseDocs, other.ID)
}

func TestSearchAutomaticRepack(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Original"})).must(t)
	check(t, s.Compact())
	w.Title = "Replacement"
	capture(s.PutWork(w)).must(t)
	for range searchDeltaLimit - 2 {
		capture(s.PutWork(model.Work{Title: "Common book"})).must(t)
	}
	equal(t, s.search.deltaDocs, searchDeltaLimit-1)
	capture(s.PutWork(w)).must(t)
	equal(t, s.search.deltaDocs, searchDeltaLimit-1)
	capture(s.PutWork(model.Work{Title: "Common book"})).must(t)
	s.sidecarWG.Wait()
	equal(t, s.search.deltaDocs, 0)
	equal(t, s.search.baseDocs, uint32(searchDeltaLimit))
	equal(t, searchIDs(s, "original", 0), []uint32(nil))
	equal(t, searchIDs(s, "replacement", 0), []uint32{w.ID})
	equal(t, len(searchIDs(s, "common", 0)), searchDeltaLimit-1)
}

func TestConcurrentSearchUpdatesAndCompact(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Shared Alpha", Authors: []string{"Writer A"}})).must(t)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			next := w
			if i%2 == 0 {
				next.Title, next.Authors = "Shared Beta", []string{"Writer B"}
			}
			if _, err := s.PutWork(next); err != nil {
				t.Error(err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 20 {
			if err := s.Compact(); err != nil {
				t.Error(err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 400 {
			hits := s.SearchWorks("shared", 1)
			if len(hits) != 1 || hits[0].ID != w.ID {
				t.Errorf("shared search returned %v", hits)
				return
			}
			for _, hit := range s.SearchWorks("alpha", 1) {
				if hit.Title != w.Title {
					t.Errorf("stale alpha result: %v", hit)
					return
				}
			}
		}
	})
	wg.Wait()
	equal(t, searchIDs(s, "alpha writer", 0), []uint32{w.ID})
	equal(t, searchIDs(s, "beta", 0), []uint32(nil))
}

func TestSearchRebuildDeterministic(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	seedScale(t, s, scale{works: searchDeltaLimit + 31, editions: 31})
	capture(s.PutEdition(model.Edition{WorkID: 1, Title: "Alternate search title"})).must(t)
	capture(s.PutEdition(model.Edition{WorkID: 1, Title: "Alternate Search Title"})).must(t)
	check(t, s.Compact())
	check(t, s.rebuildSearch())
	want := s.search

	procs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(procs)
	for _, workers := range []int{1, 3, 16} {
		runtime.GOMAXPROCS(workers)
		check(t, s.rebuildSearch())
		equal(t, s.search.baseVocab, want.baseVocab)
		equal(t, s.search.baseVocabBytes, want.baseVocabBytes)
		equal(t, s.search.baseEytz, want.baseEytz)
		equal(t, s.search.baseHighDFIdx, want.baseHighDFIdx)
		equal(t, s.search.baseHighDF, want.baseHighDF)
		equal(t, s.search.basePostings, want.basePostings)
		equal(t, s.search.baseSkips, want.baseSkips)
		equal(t, s.search.baseExactTitle, want.baseExactTitle)
		equal(t, s.search.baseTitleHeads, want.baseTitleHeads)
		equal(t, s.search.exactTitles(titleHash("alternate search title")), []uint32{1})
	}
	// The rare final token drives an intersection with several long
	// postings, forcing checkpoint seeks past multi-byte deltas.
	w, _ := s.GetWork(searchDeltaLimit + 31)
	equal(t, searchIDs(s, w.Title, 0), []uint32{w.ID})
}

func TestSearchEditionTitles(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	monte := capture(s.PutWork(model.Work{Title: "Le Comte de Monte-Cristo", Authors: []string{"Alexandre Dumas"}})).must(t)
	english := capture(s.PutEdition(model.Edition{WorkID: monte.ID, Title: "The Count of Monte Cristo"})).must(t)
	duplicate := capture(s.PutEdition(model.Edition{WorkID: monte.ID, Title: english.Title})).must(t)
	capture(s.PutEdition(model.Edition{WorkID: monte.ID, Title: "The Prisoner of If"})).must(t)
	shogun := capture(s.PutWork(model.Work{Title: "Shōgun"})).must(t)
	salem := capture(s.PutWork(model.Work{Title: "'Salem's Lot"})).must(t)
	curly := capture(s.PutWork(model.Work{Title: "’Salem’s Lot"})).must(t)
	verify := func() {
		equal(t, searchIDs(s, "the count of monte cristo", 1), []uint32{monte.ID})
		equal(t, searchIDs(s, "prisoner dumas", 1), []uint32{monte.ID})
		equal(t, searchIDs(s, "le comte de monte cristo", 1), []uint32{monte.ID})
		equal(t, searchIDs(s, "count prisoner", 10), []uint32(nil))
		equal(t, searchIDs(s, "shogun", 1), []uint32{shogun.ID})
		equal(t, searchIDs(s, "salems lot", 0), []uint32{salem.ID, curly.ID})
	}
	verify()
	english.Title = "Count of Monte Cristo"
	capture(s.PutEdition(english)).must(t)
	verify()
	check(t, s.Compact())
	verify()
	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	verify()

	duplicate.Title = ""
	capture(s.PutEdition(duplicate)).must(t)
	equal(t, searchIDs(s, "the count of monte cristo", 1), []uint32(nil))
	equal(t, searchIDs(s, english.Title, 1), []uint32{monte.ID})
	monte.Title, monte.Authors = "French classic", []string{"New Author"}
	capture(s.PutWork(monte)).must(t)
	equal(t, searchIDs(s, english.Title, 1), []uint32{monte.ID})
	equal(t, searchIDs(s, "prisoner dumas", 1), []uint32(nil))
	equal(t, searchIDs(s, "prisoner author", 1), []uint32{monte.ID})
	english.Title = ""
	capture(s.PutEdition(english)).must(t)
	equal(t, searchIDs(s, "count of monte cristo", 1), []uint32(nil))
}

func TestSeedPopularityRankingAndHighDFEquivalence(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	put := func(w model.Work) uint32 { return capture(s.PutWork(w)).must(t).ID }

	// SeedPopularity breaks ties inside the same rank tier, never promoting
	// a prefix-only match above an exact-token match.
	prefixPop := put(model.Work{Title: "Dunesday", SeedPopularity: 65000})
	exactLow := put(model.Work{Title: "Dune", SeedPopularity: 10})
	exactHigh := put(model.Work{Title: "Dune", SeedPopularity: 500})
	containsHigh := put(model.Work{Title: "About Dune", SeedPopularity: 60000})
	containsLow := put(model.Work{Title: "On Dune", SeedPopularity: 5})
	equal(t, searchIDs(s, "dune", 0), []uint32{exactHigh, exactLow, containsHigh, containsLow, prefixPop})

	// High-DF equivalence with varying SeedPopularity values across thresholds,
	// limits, in-place popularity updates, and repacks.
	for i := range highDFThreshold + 400 {
		put(model.Work{
			Title:          fmt.Sprintf("The Book %04d", i),
			Authors:        []string{"Ada Writer"},
			SeedPopularity: uint16((i * 137) % 1000),
		})
	}
	popExact := put(model.Work{Title: "The", SeedPopularity: 1200})
	lowExact := put(model.Work{Title: "The", SeedPopularity: 10})
	midPhrase := put(model.Work{Title: "The Long Story", SeedPopularity: 50000})
	check(t, s.Compact())

	verify := func(limit int) []uint32 {
		t.Helper()
		var hits []searchHit
		var title, author [256]byte
		var matched [1]byte
		terms := []queryTerm{{term: "the"}}
		for i := 1; i < len(s.works); i++ {
			if hit, ok := s.scoreWork(uint32(i), []byte("the"), terms, true, title[:], author[:], matched[:]); ok {
				hits = append(hits, hit)
			}
		}
		slices.SortFunc(hits, func(a, b searchHit) int { return compareHits(b, a) })
		if limit > 0 {
			hits = hits[:min(len(hits), limit)]
		}
		want := make([]uint32, len(hits))
		for i, hit := range hits {
			want[i] = hit.id
		}
		got := searchIDs(s, "the", limit)
		equal(t, got, want)
		return want
	}
	for _, lim := range []int{1, 10, 32, highDFTopK, highDFTopK + 1, 0} {
		got := verify(lim)
		equal(t, got[0], popExact)
		if lim != 1 {
			equal(t, got[1], lowExact)
			equal(t, got[2], midPhrase)
		}
	}

	// Promote an omitted base work's SeedPopularity in place and verify exactness
	// before repack, after repack, and after reopen (TLV tag 11 persistence).
	promoted := model.Work{ID: 10, Title: "The Book 0004", Authors: []string{"Ada Writer"}, SeedPopularity: 65535}
	capture(s.PutWork(promoted)).must(t)
	equal(t, verify(20)[2], promoted.ID)
	check(t, s.repackSearch())
	equal(t, verify(20)[2], promoted.ID)
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	gotWork, ok := s.GetWork(promoted.ID)
	equal(t, ok, true)
	equal(t, gotWork.SeedPopularity, uint16(65535))
	equal(t, verify(20)[2], promoted.ID)
	equal(t, verify(highDFTopK)[0], popExact)
	equal(t, verify(0)[2], promoted.ID)
}

func TestFindWorksByIdentity(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	put := func(w model.Work) uint32 { return capture(s.PutWork(w)).must(t).ID }

	w1 := put(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 10})
	w2 := put(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 5000})
	w3 := put(model.Work{Title: "The Orthodox Church: An Introduction", Authors: []string{"Timothy Ware"}})
	w4 := put(model.Work{Title: "Le Comte de Monte-Cristo", Authors: []string{"Alexandre Dumas"}})
	capture(s.PutEdition(model.Edition{WorkID: w4, Title: "The Count of Monte Cristo"})).must(t)
	w5 := put(model.Work{Title: "The", Authors: []string{"Unique Author"}})

	// Deterministic ID order independent of SeedPopularity.
	ids := func(ws []model.Work) []uint32 {
		out := make([]uint32, len(ws))
		for i, w := range ws {
			out[i] = w.ID
		}
		return out
	}
	equal(t, ids(s.FindWorksByIdentity("dune", []string{"Frank Herbert"}, 0)), []uint32{w1, w2})
	equal(t, ids(s.FindWorksByIdentity("dune", []string{"Frank Herbert"}, 1)), []uint32{w1})
	equal(t, ids(s.FindWorksByIdentity("The Orthodox Church", []string{"Timothy Ware"}, 0)), []uint32{w3})
	equal(t, ids(s.FindWorksByIdentity("The Count of Monte Cristo", []string{"Alexandre Dumas"}, 0)), []uint32{w4})
	equal(t, ids(s.FindWorksByIdentity("The", []string{"Unique Author"}, 0)), []uint32{w5})
	equal(t, len(s.FindWorksByIdentity("Dune", []string{"Totally Different"}, 0)), 0)

	// Main-title candidates must all be returned alongside exact-title hits.
	c1 := put(model.Work{Title: "Chronicle", Authors: []string{"Ada Author"}})
	c2 := put(model.Work{Title: "Chronicle: Part One", Authors: []string{"Ada Author"}})
	equal(t, ids(s.FindWorksByIdentity("Chronicle: Part Two", []string{"Ada Author"}, 0)), []uint32{c1, c2})

	// Extra trailing author surname must still match stored shorter author.
	dq := put(model.Work{Title: "Don Quixote", Authors: []string{"Miguel de Cervantes"}})
	equal(t, ids(s.FindWorksByIdentity("Don Quixote", []string{"Miguel de Cervantes Saavedra"}, 0)), []uint32{dq})
}
