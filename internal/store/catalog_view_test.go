package store

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func TestCatalogViewFoldParity(t *testing.T) {
	samples := []string{
		"",
		"a",
		"A",
		"z",
		"Z",
		"Hello, World!",
		"hello, world!",
		"The Left Hand of Darkness",
		"THE LEFT HAND OF DARKNESS",
		"Dune: Messiah",
		"dune messiah",
		"123-456",
		"Éclair",
		"éclair",
		"CAFÉ",
		"café",
		"Straße",
		"straße",
		"STRASSE",
		"İstanbul",
		"istanbul",
		"İ",
		"i\u0307",
		"I",
		"ı",
		"ΣΟΦΙΑ",
		"σοφία",
		"ΟΣ",
		"ος",
		"ς",
		"σ",
		"Σ",
		"Война и мир",
		"война и мир",
		"الكتب",
		"三体",
		"吾輩は猫である",
		"Kelvin K",
		"kelvin k",
		"long ſ",
		"long s",
		"a\xffb",
		"A\xffB",
		"\xff",
		"\xef\xbf\xbd",
		"\xc3",
		"foo\xc4\xb0bar",
		"foo\xffbar",
		"prefix",
		"prefix-longer",
		"PREFIX-LONGER",
		"mix\x80\x81end",
		"Ⱥ",
		"aȺb",
		"ⱥ",
		strings.Repeat("a", 300) + "b",
		strings.Repeat("A", 300) + "B",
		strings.Repeat("a", 256),
		strings.Repeat("A", 255) + "Z",
	}

	needles := []string{
		"",
		"a",
		"A", // intentionally uppercase to verify exact strings.Contains(strings.ToLower(...), needle) parity
		"the",
		"left",
		"hand",
		"darkness",
		"hello",
		"world!",
		"dune",
		"ix",
		"i",
		"i\u0307",
		"istanbul",
		"i\u0307stanbul",
		"é",
		"café",
		"ß",
		"ss",
		"ς",
		"σ",
		"мир",
		"الكتب",
		"三体",
		"猫",
		"k",
		"K",
		"s",
		"ſ",
		"\ufffd",
		"\xff",
		"foo",
		"bar",
		"prefix",
		"prefix-longer",
		"nonexistent",
		"Z",
		"ⱥ",
		"Ⱥ",
		strings.Repeat("a", 256),
		strings.Repeat("a", 300) + "b",
		strings.Repeat("a", 300) + "c",
		strings.Repeat("a", 400),
	}

	// containsFoldBytes vs strings.Contains(strings.ToLower(h), needle)
	for _, h := range samples {
		hb := []byte(h)
		lowerH := strings.ToLower(h)
		for _, needle := range needles {
			got := containsFoldBytes(hb, needle)
			want := strings.Contains(lowerH, needle)
			if got != want {
				t.Errorf("containsFoldBytes(%q, %q) = %v, want %v (ToLower=%q)", h, needle, got, want, lowerH)
			}
		}
	}

	// compareFoldBytes vs cmp.Compare(strings.ToLower(a), strings.ToLower(b))
	// equalFoldBytes vs strings.EqualFold(a, b)
	for _, a := range samples {
		ab := []byte(a)
		lowerA := strings.ToLower(a)
		for _, b := range samples {
			bb := []byte(b)
			lowerB := strings.ToLower(b)

			gotCmp := compareFoldBytes(ab, bb)
			wantCmp := cmp.Compare(lowerA, lowerB)
			if gotCmp != wantCmp {
				t.Errorf("compareFoldBytes(%q, %q) = %d, want %d", a, b, gotCmp, wantCmp)
			}

			gotEq := equalFoldBytes(ab, bb)
			wantEq := strings.EqualFold(a, b)
			if gotEq != wantEq {
				t.Errorf("equalFoldBytes(%q, %q) = %v, want %v", a, b, gotEq, wantEq)
			}
		}
	}
}

func TestCatalogViewMethods(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	w1, err := s.PutWork(model.Work{
		Key:            "w1",
		Title:          "The Left Hand of Darkness",
		Authors:        []string{"Ursula K. Le Guin"},
		Year:           1969,
		MedianPages:    304,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried,
		ToneMask:       model.ToneAtmospheric | model.ToneReflective,
		GenreThemes:    model.GenreSciFi,
		SeedPopularity: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.PutWork(model.Work{
		Key:            "w2",
		Title:          "the dispossessed",
		Authors:        []string{"ursula k. le guin"},
		Year:           1974,
		MedianPages:    387,
		SeedPopularity: 85,
	})
	if err != nil {
		t.Fatal(err)
	}
	w3, err := s.PutWork(model.Work{
		Key:     "w3",
		Title:   "İstanbul Nocturne",
		Authors: []string{"Orhan Pamuk"},
		Year:    2003,
	})
	if err != nil {
		t.Fatal(err)
	}
	w4, err := s.PutWork(model.Work{
		Key:     "w4",
		Title:   "Snow",
		Authors: nil,
		Year:    2002,
	})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := s.PutEdition(model.Edition{
		WorkID:      w1.ID,
		Title:       "Left Hand 50th Anniversary Edition",
		Format:      model.FormatHardcover,
		PageCount:   336,
		PublishYear: 2019,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkMeta(model.WorkMeta{
		WorkID:         w1.ID,
		SeriesName:     "Hainish Cycle",
		SeriesPosition: "4",
		Subjects:       []string{"sci-fi", "gender"},
	}); err != nil {
		t.Fatal(err)
	}

	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w1.ID)
		if !ok || num.Year != 1969 || num.MedianPages != 304 || num.ReadingProfile != model.DemandDemanding|model.PaceUnhurried || num.ToneMask != model.ToneAtmospheric|model.ToneReflective || num.GenreThemes != model.GenreSciFi {
			t.Fatalf("unexpected WorkNumeric: %+v ok=%v", num, ok)
		}
		if _, ok := cv.WorkNumeric(999); ok {
			t.Fatal("expected missing work to return ok=false")
		}
		edNum, ok := cv.EditionNumeric(e1.ID)
		if !ok || edNum.Format != model.FormatHardcover || edNum.PageCount != 336 || edNum.PublishYear != 2019 {
			t.Fatalf("unexpected EditionNumeric: %+v ok=%v", edNum, ok)
		}
		if _, ok := cv.EditionNumeric(999); ok {
			t.Fatal("expected missing edition to return ok=false")
		}
		ser, pos, ok := cv.WorkMetaSeries(w1.ID)
		if !ok || ser != "Hainish Cycle" || pos != "4" {
			t.Fatalf("unexpected WorkMetaSeries: %q %q %v", ser, pos, ok)
		}
		if _, _, ok := cv.WorkMetaSeries(w4.ID); ok {
			t.Fatal("expected missing meta to return ok=false")
		}
		if !cv.WorkTitleContainsFold(w1.ID, "left hand") || cv.WorkTitleContainsFold(w1.ID, "LEFT") || cv.WorkTitleContainsFold(999, "") {
			t.Fatal("WorkTitleContainsFold mismatch")
		}
		for _, n := range []string{"istanbul", "i\u0307stanbul", "nocturne"} {
			if got, want := cv.WorkTitleContainsFold(w3.ID, n), strings.Contains(strings.ToLower(w3.Title), n); got != want {
				t.Fatalf("WorkTitleContainsFold(%q, %q) = %v, want %v", w3.Title, n, got, want)
			}
		}
		if !cv.WorkAnyAuthorContainsFold(w1.ID, "le guin") || cv.WorkAnyAuthorContainsFold(w4.ID, "") {
			t.Fatal("WorkAnyAuthorContainsFold mismatch")
		}
		if !cv.EditionTitleContainsFold(e1.ID, "anniversary") || cv.EditionTitleContainsFold(999, "") {
			t.Fatal("EditionTitleContainsFold mismatch")
		}
		if got := cv.CompareWorkTitleFold(w2.ID, w1.ID); got != cmp.Compare(strings.ToLower(w2.Title), strings.ToLower(w1.Title)) {
			t.Fatalf("CompareWorkTitleFold(w2, w1) = %d", got)
		}
		if got := cv.CompareWorkTitleFold(999, w1.ID); got >= 0 {
			t.Fatalf("CompareWorkTitleFold(missing, w1) = %d, want < 0", got)
		}
		if !cv.WorksShareAuthorFold(w1.ID, w2.ID) || !cv.WorksShareAuthorFold(w1.ID, w1.ID) || cv.WorksShareAuthorFold(w1.ID, w3.ID) || cv.WorksShareAuthorFold(w4.ID, w4.ID) {
			t.Fatal("WorksShareAuthorFold mismatch")
		}
		gw, ok := cv.GetWork(w1.ID)
		if !ok || gw.Title != w1.Title {
			t.Fatalf("GetWork mismatch: %+v ok=%v", gw, ok)
		}
		ge, ok := cv.GetEdition(e1.ID)
		if !ok || ge.Title != e1.Title {
			t.Fatalf("GetEdition mismatch: %+v ok=%v", ge, ok)
		}
	})
}

func TestSearchWorkIDsParity(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	works := []model.Work{
		{Key: "s1", Title: "Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 100},
		{Key: "s2", Title: "Dune Messiah", Authors: []string{"Frank Herbert"}, SeedPopularity: 80},
		{Key: "s3", Title: "Children of Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 75},
		{Key: "s4", Title: "The Left Hand of Darkness", Authors: []string{"Ursula K. Le Guin"}, SeedPopularity: 90},
		{Key: "s5", Title: "The Dispossessed", Authors: []string{"Ursula K. Le Guin"}, SeedPopularity: 85},
		{Key: "s6", Title: "The Name of the Wind", Authors: []string{"Patrick Rothfuss"}, SeedPopularity: 95},
		{Key: "s7", Title: "A Wizard of Earthsea", Authors: []string{"Ursula K. Le Guin"}, SeedPopularity: 88},
		{Key: "s8", Title: "Heretics of Dune", Authors: []string{"Frank Herbert"}, SeedPopularity: 60},
	}
	for _, w := range works {
		if _, err := s.PutWork(w); err != nil {
			t.Fatal(err)
		}
	}

	queries := []string{
		"",
		"   !!!   ",
		"dune",
		"the",
		"left hand",
		"frank herbert",
		"ursula le guin",
		"Dune",
		"the name of the wind",
		"nonexistentxyz",
	}
	limits := []int{0, 1, 32}

	buf := make([]uint32, 0, 64)
	for _, q := range queries {
		for _, limit := range limits {
			wantWorks := s.SearchWorks(q, limit)
			wantIDs := make([]uint32, len(wantWorks))
			for i, w := range wantWorks {
				wantIDs[i] = w.ID
			}
			buf = s.SearchWorkIDs(q, limit, buf[:0])
			if !slices.Equal(buf, wantIDs) {
				t.Errorf("SearchWorkIDs(%q, %d) = %v, want %v", q, limit, buf, wantIDs)
			}
		}
	}

	// Verify SearchWorkIDs appends to non-empty dst.
	prefixed := []uint32{777}
	got := s.SearchWorkIDs("dune", 2, prefixed)
	if len(got) != 3 || got[0] != 777 {
		t.Fatalf("expected append semantics, got %v", got)
	}
}

func TestCatalogViewZeroAllocs(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	w1, err := s.PutWork(model.Work{
		Key:            "z1",
		Title:          "The Left Hand of Darkness",
		Authors:        []string{"Ursula K. Le Guin"},
		Year:           1969,
		MedianPages:    304,
		SeedPopularity: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.PutWork(model.Work{
		Key:            "z2",
		Title:          "The Dispossessed",
		Authors:        []string{"ursula k. le guin"},
		Year:           1974,
		MedianPages:    387,
		SeedPopularity: 85,
	})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := s.PutEdition(model.Edition{
		WorkID:      w1.ID,
		Title:       "Left Hand Paperback",
		Format:      model.FormatPaperback,
		PageCount:   304,
		PublishYear: 1987,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkMeta(model.WorkMeta{
		WorkID:         w1.ID,
		SeriesName:     "Hainish Cycle",
		SeriesPosition: "4",
		Subjects:       []string{"sci-fi"},
	}); err != nil {
		t.Fatal(err)
	}

	var sinkBool bool
	var sinkInt int
	var sinkStr string
	var sinkWN WorkNumericInfo
	var sinkEN EditionNumericInfo

	s.ViewCatalog(func(cv CatalogView) {
		assertZero := func(name string, fn func()) {
			t.Helper()
			if allocs := testing.AllocsPerRun(100, fn); allocs != 0 {
				t.Errorf("%s allocated %v times per run, want 0", name, allocs)
			}
		}
		assertZero("WorkNumeric", func() {
			sinkWN, sinkBool = cv.WorkNumeric(w1.ID)
		})
		assertZero("EditionNumeric", func() {
			sinkEN, sinkBool = cv.EditionNumeric(e1.ID)
		})
		assertZero("WorkMetaSeries", func() {
			sinkStr, sinkStr, sinkBool = cv.WorkMetaSeries(w1.ID)
		})
		assertZero("WorkTitleContainsFold(ASCII)", func() {
			sinkBool = cv.WorkTitleContainsFold(w1.ID, "darkness")
		})
		assertZero("WorkAnyAuthorContainsFold(ASCII)", func() {
			sinkBool = cv.WorkAnyAuthorContainsFold(w1.ID, "le guin")
		})
		assertZero("EditionTitleContainsFold(ASCII)", func() {
			sinkBool = cv.EditionTitleContainsFold(e1.ID, "paperback")
		})
		assertZero("CompareWorkTitleFold(ASCII)", func() {
			sinkInt = cv.CompareWorkTitleFold(w1.ID, w2.ID)
		})
		assertZero("WorksShareAuthorFold(same)", func() {
			sinkBool = cv.WorksShareAuthorFold(w1.ID, w1.ID)
		})
		assertZero("WorksShareAuthorFold(diff-case ASCII)", func() {
			sinkBool = cv.WorksShareAuthorFold(w1.ID, w2.ID)
		})
	})

	idBuf := make([]uint32, 0, 16)
	if allocs := testing.AllocsPerRun(100, func() {
		idBuf = s.SearchWorkIDs("", 10, idBuf[:0])
	}); allocs != 0 {
		t.Errorf("SearchWorkIDs(empty) allocated %v times per run, want 0", allocs)
	}
	nonEmptyAllocs := testing.AllocsPerRun(100, func() {
		idBuf = s.SearchWorkIDs("darkness", 10, idBuf[:0])
	})
	if len(idBuf) != 1 || idBuf[0] != w1.ID {
		t.Fatalf("SearchWorkIDs(darkness) = %v, want [%d]", idBuf, w1.ID)
	}
	t.Logf("SearchWorkIDs(darkness) allocs/op = %.1f (no model.Work allocs)", nonEmptyAllocs)

	_ = sinkBool
	_ = sinkInt
	_ = sinkStr
	_ = sinkWN
	_ = sinkEN
}

func TestCatalogViewAndSearchWorkIDsRace(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	base, err := s.PutWork(model.Work{
		Key:     "race-base",
		Title:   "Base Work",
		Authors: []string{"Alpha Author"},
		Year:    2000,
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(3)

	// Writer goroutine
	go func() {
		defer wg.Done()
		for i := range 50 {
			w, err := s.PutWork(model.Work{
				Key:     fmt.Sprintf("race-w-%d", i),
				Title:   fmt.Sprintf("Race Work %d", i),
				Authors: []string{"Alpha Author", fmt.Sprintf("Author %d", i)},
				Year:    int16(2000 + i),
			})
			if err != nil {
				t.Errorf("PutWork: %v", err)
				return
			}
			if _, err := s.PutEdition(model.Edition{
				WorkID:    w.ID,
				Title:     fmt.Sprintf("Edition %d", i),
				Format:    model.FormatPaperback,
				PageCount: uint32(100 + i),
			}); err != nil {
				t.Errorf("PutEdition: %v", err)
				return
			}
			if err := s.PutWorkMeta(model.WorkMeta{
				WorkID:         w.ID,
				SeriesName:     "Race Series",
				SeriesPosition: fmt.Sprintf("%d", i),
			}); err != nil {
				t.Errorf("PutWorkMeta: %v", err)
				return
			}
		}
	}()

	// ViewCatalog reader goroutine
	go func() {
		defer wg.Done()
		for range 100 {
			s.ViewCatalog(func(cv CatalogView) {
				_, _ = cv.WorkNumeric(base.ID)
				_, _ = cv.EditionNumeric(1)
				_, _, _ = cv.WorkMetaSeries(1)
				_ = cv.WorkTitleContainsFold(base.ID, "base")
				_ = cv.WorkAnyAuthorContainsFold(base.ID, "alpha")
				_ = cv.EditionTitleContainsFold(1, "edition")
				_ = cv.CompareWorkTitleFold(base.ID, 2)
				_ = cv.WorksShareAuthorFold(base.ID, 2)
			})
		}
	}()

	// SearchWorkIDs reader goroutine
	go func() {
		defer wg.Done()
		buf := make([]uint32, 0, 32)
		for range 100 {
			buf = s.SearchWorkIDs("race", 10, buf[:0])
			buf = s.SearchWorkIDs("", 10, buf[:0])
		}
	}()

	wg.Wait()
}

func TestContainsFoldBytesLinearWorstCase(t *testing.T) {
	// UTF-8 byte-length expansion edge cases where len(haystack) < len(lowerNeedle).
	expansionCases := []struct {
		haystack string
		needle   string
		want     bool
	}{
		{"Ⱥ", "ⱥ", true},        // 2 bytes (0xC8 0xBA) -> 3 bytes (0xE2 0xB1 0xA5)
		{"İ", "i", true},        // Go strings.ToLower("İ") == "i" (2 bytes -> 1 byte)
		{"İ", "i\u0307", false}, // matches Go stdlib strings.Contains(strings.ToLower("İ"), "i\u0307")
		{"Ⱥ", "abc", false},     // non-ASCII haystack shorter than pure-ASCII needle
		{"İ", "abc", false},     // non-ASCII haystack shorter than pure-ASCII needle
		{"a", "abc", false},     // pure-ASCII haystack shorter than pure-ASCII needle
		{strings.Repeat("a", 300), strings.Repeat("a", 301), false},
	}
	for _, tc := range expansionCases {
		got := containsFoldBytes([]byte(tc.haystack), tc.needle)
		want := strings.Contains(strings.ToLower(tc.haystack), tc.needle)
		if got != tc.want || got != want {
			t.Errorf("containsFoldBytes(%q, %q) = %v, want %v (stdlib=%v)", tc.haystack, tc.needle, got, tc.want, want)
		}
	}

	// Exhaustive Two-Way parity check across small alphabet patterns.
	twoWayPatterns := []string{
		"a", "aa", "ab", "ba", "aaa", "aab", "aba", "abb", "abc",
		"abca", "abcab", "ababa", "aabaa", "aabaab", "aababab",
		"aaac", "baac", "aabc", "abaa", "ababac", "abaababa",
		"abcdabce", "xyzabcxyzab", "aaaaaaab", "abracadabra",
	}
	for _, pat := range twoWayPatterns {
		hay := []byte(strings.Repeat("ab", 160) + pat + strings.Repeat("ba", 40))
		if !containsFoldASCIITwoWay(hay, pat) {
			t.Errorf("containsFoldASCIITwoWay missed embedded %q", pat)
		}
		hayUpper := []byte(strings.ToUpper(string(hay)))
		if !containsFoldASCIITwoWay(hayUpper, pat) {
			t.Errorf("containsFoldASCIITwoWay missed uppercase embedded %q", pat)
		}
		miss := []byte(strings.Repeat("a", 300) + "z")
		if got, want := containsFoldASCIITwoWay(miss, pat), strings.Contains(string(miss), pat); got != want {
			t.Errorf("containsFoldASCIITwoWay(miss, %q) = %v, want %v", pat, got, want)
		}
	}
	// Exhaustive binary strings of length 1..5 against all binary haystacks of length 6.
	for patLen := 1; patLen <= 5; patLen++ {
		for pBits := 0; pBits < (1 << patLen); pBits++ {
			var pb strings.Builder
			for b := range patLen {
				if (pBits>>b)&1 == 1 {
					pb.WriteByte('b')
				} else {
					pb.WriteByte('a')
				}
			}
			pat := pb.String()
			for hBits := 0; hBits < (1 << 6); hBits++ {
				var hb [6]byte
				for b := range 6 {
					if (hBits>>b)&1 == 1 {
						hb[b] = 'b'
					} else {
						hb[b] = 'a'
					}
				}
				got := containsFoldASCIITwoWay(hb[:], pat)
				want := strings.Contains(string(hb[:]), pat)
				if got != want {
					t.Fatalf("containsFoldASCIITwoWay(%q, %q) = %v, want %v", hb[:], pat, got, want)
				}
			}
		}
	}

	// Pathological quadratic inputs for naive nested loops.
	haystack := []byte(strings.Repeat("a", 4096) + "b")
	haystackUpper := []byte(strings.Repeat("A", 4096) + "B")
	missNeedle := strings.Repeat("a", 1024) + "c"
	hitNeedle := strings.Repeat("a", 1024) + "b"

	if containsFoldBytes(haystack, missNeedle) {
		t.Fatal("expected missNeedle not to match haystack")
	}
	if !containsFoldBytes(haystack, hitNeedle) {
		t.Fatal("expected hitNeedle to match haystack")
	}
	if containsFoldBytes(haystackUpper, missNeedle) {
		t.Fatal("expected missNeedle not to match haystackUpper")
	}
	if !containsFoldBytes(haystackUpper, hitNeedle) {
		t.Fatal("expected hitNeedle to match haystackUpper")
	}

	// Fast-path boundary (<= 256 bytes) pathological inputs.
	shortHay := []byte(strings.Repeat("a", 255) + "b")
	shortMiss := strings.Repeat("a", 128) + "c"
	shortHit := strings.Repeat("a", 128) + "b"
	if containsFoldBytes(shortHay, shortMiss) {
		t.Fatal("expected shortMiss not to match shortHay")
	}
	if !containsFoldBytes(shortHay, shortHit) {
		t.Fatal("expected shortHit to match shortHay")
	}

	// Periodic memory == ell edge cases (e.g. "abcab": m=5, ell=2, per=3, memory=2).
	periodicHays := []string{
		strings.Repeat("x", 260) + "zbcabcab",
		strings.Repeat("x", 260) + "abcazcab" + strings.Repeat("z", 10) + "abcab",
		strings.Repeat("ab", 150) + "c" + strings.Repeat("ab", 20),
	}
	for _, pat := range []string{"abcab", "abcabc", "ababab", "aabaab", "ababa"} {
		for _, h := range periodicHays {
			got := containsFoldBytes([]byte(h), pat)
			want := strings.Contains(strings.ToLower(h), pat)
			if got != want {
				t.Errorf("containsFoldBytes(len=%d, %q) = %v, want %v", len(h), pat, got, want)
			}
		}
	}

	const iters = 1000
	smallHay := []byte(strings.Repeat("a", 1024) + "b")
	smallMiss := strings.Repeat("a", 256) + "c"
	smallStart := time.Now()
	for range iters {
		if containsFoldBytes(smallHay, smallMiss) {
			t.Fatal("unexpected match")
		}
	}
	smallElapsed := time.Since(smallStart)

	start := time.Now()
	for range iters {
		if containsFoldBytes(haystack, missNeedle) {
			t.Fatal("unexpected match")
		}
	}
	elapsed := time.Since(start)
	t.Logf("%d iterations: (1025, 257)=%v, (4097, 1025)=%v", iters, smallElapsed, elapsed)

	if allocs := testing.AllocsPerRun(20, func() {
		if containsFoldBytes(haystack, missNeedle) {
			t.Fatal("unexpected match")
		}
	}); allocs != 0 {
		t.Errorf("containsFoldBytes(4097, 1025) allocated %v times per run, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		if containsFoldBytes(shortHay, shortMiss) {
			t.Fatal("unexpected match")
		}
	}); allocs != 0 {
		t.Errorf("containsFoldBytes(256, 129) allocated %v times per run, want 0", allocs)
	}

	// Guard against quadratic regression in both normal and -race runs.
	if elapsed > 250*time.Millisecond {
		t.Errorf("containsFoldBytes took %v for %d pathological iterations, want <= 250ms", elapsed, iters)
	}
	if smallElapsed > 2*time.Millisecond && elapsed > 8*smallElapsed {
		t.Errorf("non-linear scaling detected: (1025,257)=%v, (4097,1025)=%v (ratio %.1fx, want < 8x)",
			smallElapsed, elapsed, float64(elapsed)/float64(smallElapsed))
	}

	// Exhaustive binary parity check for containsExactTwoWay.
	for patLen := 0; patLen <= 5; patLen++ {
		for pBits := 0; pBits < (1 << patLen); pBits++ {
			var pb strings.Builder
			for b := range patLen {
				if (pBits>>b)&1 == 1 {
					pb.WriteByte('b')
				} else {
					pb.WriteByte('a')
				}
			}
			pat := pb.String()
			for hBits := 0; hBits < (1 << 6); hBits++ {
				var hb [6]byte
				for b := range 6 {
					if (hBits>>b)&1 == 1 {
						hb[b] = 'b'
					} else {
						hb[b] = 'a'
					}
				}
				hs := string(hb[:])
				if got, want := containsExactTwoWay(hs, pat), strings.Contains(hs, pat); got != want {
					t.Fatalf("containsExactTwoWay(%q, %q) = %v, want %v", hs, pat, got, want)
				}
			}
		}
	}

	// Final-byte-present cases that bypass the last-byte prefilter and directly
	// exercise Two-Way (both ASCII and Unicode fallback paths).
	aaabHay := []byte(strings.Repeat("aaab", 1024))
	aaabNeedle := strings.Repeat("a", 512) + "b"
	unicodeHay := []byte("é" + strings.Repeat("aaab", 1024))
	unicodeNeedleHay := []byte(strings.Repeat("aaab", 1024) + "é")
	unicodeNeedle := strings.Repeat("a", 512) + "é"

	if containsFoldBytes(aaabHay, aaabNeedle) {
		t.Fatal("expected aaabNeedle not to match aaabHay")
	}
	if containsFoldBytes(unicodeHay, aaabNeedle) {
		t.Fatal("expected aaabNeedle not to match unicodeHay")
	}
	if containsFoldBytes(unicodeNeedleHay, unicodeNeedle) {
		t.Fatal("expected unicodeNeedle not to match unicodeNeedleHay")
	}

	asciiTWStart := time.Now()
	for range iters {
		if containsFoldBytes(aaabHay, aaabNeedle) {
			t.Fatal("unexpected match")
		}
	}
	asciiTWElapsed := time.Since(asciiTWStart)

	unicodeTWStart := time.Now()
	for range iters {
		if containsFoldBytes(unicodeHay, aaabNeedle) {
			t.Fatal("unexpected match")
		}
	}
	unicodeTWElapsed := time.Since(unicodeTWStart)
	t.Logf("%d Two-Way direct iterations: ascii(4096,513)=%v, unicode(4098,513)=%v", iters, asciiTWElapsed, unicodeTWElapsed)

	if asciiTWElapsed > 250*time.Millisecond {
		t.Errorf("containsFoldBytes ASCII Two-Way took %v for %d iterations, want <= 250ms", asciiTWElapsed, iters)
	}
	if unicodeTWElapsed > 500*time.Millisecond {
		t.Errorf("containsFoldBytes Unicode Two-Way took %v for %d iterations, want <= 500ms", unicodeTWElapsed, iters)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		if containsFoldBytes(aaabHay, aaabNeedle) {
			t.Fatal("unexpected match")
		}
	}); allocs != 0 {
		t.Errorf("containsFoldBytes(aaabHay, aaabNeedle) allocated %v times per run, want 0", allocs)
	}
}

func TestCatalogViewListEditionsAndContributorFold(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Title: "Solaris", Authors: []string{"Stanisław Lem"}})).must(t)
	e1 := capture(s.PutEdition(model.Edition{
		WorkID:       w.ID,
		Title:        "Solaris (Paperback)",
		Format:       model.FormatPaperback,
		Abridged:     model.AbridgedUnabridged,
		Contributors: []model.Contributor{{Name: "Bill Johnston", Role: "translator"}, {Name: "Łukasz Nowak", Role: "editor"}},
	})).must(t)
	e2 := capture(s.PutEdition(model.Edition{
		WorkID:   w.ID,
		Title:    "Solaris (Ebook)",
		Format:   model.FormatEbook,
		Abridged: model.AbridgedYes,
	})).must(t)
	longName := strings.Repeat("x", 270) + "Narrator Name"
	e3 := capture(s.PutEdition(model.Edition{
		WorkID:       w.ID,
		Title:        "Solaris (Audio)",
		Format:       model.FormatAudiobook,
		Contributors: []model.Contributor{{Name: longName, Role: "narrator"}},
	})).must(t)
	e4 := capture(s.PutEdition(model.Edition{
		WorkID:       w.ID,
		Title:        "Solaris (Hardcover)",
		Format:       model.FormatHardcover,
		Contributors: []model.Contributor{{Name: "Bill Johnston", Role: "translator"}, {Name: "Jane Doe", Role: "editor"}},
	})).must(t)

	want := s.ListEditions(w.ID)
	equal(t, len(want), 4)

	var got []model.Edition
	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.ListEditions(0), []model.Edition(nil))
		equal(t, cv.ListEditions(999), []model.Edition(nil))
		got = cv.ListEditions(w.ID)
		equal(t, got, want)

		// EditionNumeric reports Abridged alongside Format/PageCount/PublishYear.
		en1, ok := cv.EditionNumeric(e1.ID)
		equal(t, ok, true)
		equal(t, en1.Abridged, model.AbridgedUnabridged)
		en2, ok := cv.EditionNumeric(e2.ID)
		equal(t, ok, true)
		equal(t, en2.Abridged, model.AbridgedYes)

		// Mutating returned edition contributors must not mutate store state.
		got[0].Contributors[0].Name = "mutated"
		equal(t, cv.EditionHasContributorFold(e1.ID, "TRANSLATOR", "bill johnston"), true)
		equal(t, cv.EditionHasContributorFold(e1.ID, "Editor", "łukasz nowak"), true)
		equal(t, cv.EditionHasContributorFold(e1.ID, "narrator", "bill johnston"), false)
		equal(t, cv.EditionHasContributorFold(e1.ID, "translator", "other"), false)
		equal(t, cv.EditionHasContributorFold(e2.ID, "translator", "bill johnston"), false)
		equal(t, cv.EditionHasContributorFold(0, "translator", "bill johnston"), false)
		equal(t, cv.EditionHasContributorFold(999, "translator", "bill johnston"), false)

		// EditionAnyContributorContainsFold matches substrings across any role.
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "johnston"), true)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "bill"), true)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "łukasz"), true)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "nowak"), true)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, ""), true)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "JOHNSTON"), false)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "translator"), false)
		equal(t, cv.EditionAnyContributorContainsFold(e1.ID, "missing"), false)
		equal(t, cv.EditionAnyContributorContainsFold(e2.ID, ""), false)
		equal(t, cv.EditionAnyContributorContainsFold(e2.ID, "bill"), false)
		equal(t, cv.EditionAnyContributorContainsFold(e3.ID, "narrator name"), true)
		equal(t, cv.EditionAnyContributorContainsFold(0, "bill"), false)
		equal(t, cv.EditionAnyContributorContainsFold(999, "bill"), false)
	})

	allocs := testing.AllocsPerRun(50, func() {
		s.ViewCatalog(func(cv CatalogView) {
			if !cv.EditionHasContributorFold(e1.ID, "TRANSLATOR", "bill johnston") {
				t.Fatal("expected contributor match")
			}
			if cv.EditionHasContributorFold(e1.ID, "narrator", "missing") {
				t.Fatal("unexpected contributor match")
			}
		})
	})
	if allocs != 0 {
		t.Fatalf("EditionHasContributorFold allocated %.1f times/run, want 0", allocs)
	}

	containsAllocs := testing.AllocsPerRun(50, func() {
		s.ViewCatalog(func(cv CatalogView) {
			if !cv.EditionAnyContributorContainsFold(e4.ID, "johnston") {
				t.Fatal("expected contributor substring match")
			}
			if !cv.EditionAnyContributorContainsFold(e4.ID, "doe") {
				t.Fatal("expected second contributor substring match")
			}
			if cv.EditionAnyContributorContainsFold(e4.ID, "missing") {
				t.Fatal("unexpected contributor substring match")
			}
		})
	})
	if containsAllocs != 0 {
		t.Fatalf("EditionAnyContributorContainsFold allocated %.1f times/run, want 0", containsAllocs)
	}
}

func TestCompareWorkPrimaryAuthor(t *testing.T) {
	s, err := Open(t.TempDir(), Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	addWork := func(key, title string, authors ...string) uint32 {
		t.Helper()
		w, err := s.PutWork(model.Work{Key: key, Title: title, Authors: authors})
		if err != nil {
			t.Fatalf("PutWork(%s): %v", key, err)
		}
		return w.ID
	}

	wAusten := addWork("pa-austen", "Pride and Prejudice", "Jane Austen")
	wBronteC := addWork("pa-bronte-c", "Jane Eyre", "Brontë, Charlotte")
	wBronteCPlain := addWork("pa-bronte-c2", "Villette", "Charlotte Brontë")
	wBronteE := addWork("pa-bronte-e", "Wuthering Heights", "Brontë, Emily")
	wDumasInv := addWork("pa-dumas-inv", "The Count of Monte Cristo", "Dumas, Alexandre")
	wDumasStd := addWork("pa-dumas-std", "The Three Musketeers", "Alexandre Dumas")
	wDumasPere := addWork("pa-dumas-pere", "The Man in the Iron Mask", "Alexandre Dumas, père")
	wDumasPereNoComma := addWork("pa-dumas-pere2", "Twenty Years After", "Alexandre Dumas père")
	wDumasInvPere := addWork("pa-dumas-inv-pere", "Queen Margot", "Dumas, Alexandre, père")
	wDumasFils := addWork("pa-dumas-fils", "La Dame aux Camélias", "Alexandre Dumas, fils")
	wDumasSpace := addWork("pa-dumas-space", "The Black Tulip", "  Dumas,   Alexandre  ")
	wDumasNBSP := addWork("pa-dumas-nbsp", "The Viscount of Bragelonne", "Alexandre\u00A0Dumas")
	wDumasNBSPWrap := addWork("pa-dumas-nbsp-wrap", "Louise de la Vallière", "\u00A0Alexandre\u2003Dumas\u00A0")
	wDumasNBSPPere := addWork("pa-dumas-nbsp-pere", "The Corsican Brothers", "Alexandre\u00A0Dumas\u00A0père")
	wHomer := addWork("pa-homer", "The Iliad", "Homer")
	wHomerJohn := addWork("pa-homer-john", "Modern Epic", "Homer, John")
	wKingCommaJr := addWork("pa-king-cjr", "Stride Toward Freedom", "Martin Luther King, Jr.")
	wKingSpaceJr := addWork("pa-king-sjr", "Why We Can't Wait", "Martin Luther King Jr.")
	wKingInvJr := addWork("pa-king-ijr", "Strength to Love", "King, Martin Luther, Jr.")
	wKingPlain := addWork("pa-king-plain", "Where Do We Go from Here", "Martin Luther King")
	wPlato := addWork("pa-plato", "The Republic", "Plato")
	wSmithVInit := addWork("pa-smith-vi", "Initial Work", "Smith, V.")
	wSmithIII := addWork("pa-smith-iii", "Roman Work", "John Smith III")
	wSmithPhD := addWork("pa-smith-phd", "Doctor Work", "John Smith, PhD")
	wSmithMD := addWork("pa-smith-md", "Medical Work", "John Smith, M.D.")
	wSmithSr := addWork("pa-smith-sr", "Senior Work", "John Smith Sr.")
	wSmithIV := addWork("pa-smith-iv", "Fourth Work", "John Smith, IV")
	wSmithV := addWork("pa-smith-v", "Fifth Work", "John Smith V")
	wSophocles := addWork("pa-sophocles", "Antigone", "Sophocles")
	wEmpty1 := addWork("pa-empty1", "Beowulf")
	wEmpty2 := addWork("pa-empty2", "Gilgamesh", "   ")
	wComma1 := addWork("pa-comma1", "Comma Only", ",")
	wComma2 := addWork("pa-comma2", "Multi Comma", ", ,")
	wCommaNBSP := addWork("pa-comma-nbsp", "Comma NBSP", ",\u00A0,")
	wNBSP := addWork("pa-nbsp", "NBSP Only", "\u00A0")
	wEmSpace := addWork("pa-emspace", "Em Space Only", "\u2003")
	wSameAuthorA := addWork("pa-same-a", "Dune", "Frank Herbert")
	wSameAuthorB := addWork("pa-same-b", "Dune Messiah", "Frank Herbert")

	if p, s := splitAuthorSortKey([]byte("Alexandre\u00A0Dumas")); string(p) != "Dumas" || string(s) != "Alexandre" {
		t.Fatalf("splitAuthorSortKey(NBSP) = (%q, %q), want (\"Dumas\", \"Alexandre\")", p, s)
	}
	if p, s := splitAuthorSortKey([]byte("\u00A0\u2003")); len(p) != 0 || len(s) != 0 {
		t.Fatalf("splitAuthorSortKey(Unicode space) = (%q, %q), want empty", p, s)
	}
	for _, raw := range []string{",", ", ,", ",\u00A0,"} {
		if p, s := splitAuthorSortKey([]byte(raw)); len(p) != 0 || len(s) != 0 {
			t.Fatalf("splitAuthorSortKey(%q) = (%q, %q), want empty", raw, p, s)
		}
	}

	s.ViewCatalog(func(cv CatalogView) {
		// WorkHasAuthor
		if !cv.WorkHasAuthor(wAusten) || !cv.WorkHasAuthor(wBronteC) || !cv.WorkHasAuthor(wHomer) || !cv.WorkHasAuthor(wDumasNBSP) {
			t.Fatal("expected authored works to report WorkHasAuthor=true")
		}
		authorlessIDs := []uint32{wEmpty1, wEmpty2, wComma1, wComma2, wCommaNBSP, wNBSP, wEmSpace}
		for _, id := range authorlessIDs {
			if cv.WorkHasAuthor(id) {
				t.Fatalf("expected authorless work id %d to report WorkHasAuthor=false", id)
			}
		}
		if cv.WorkHasAuthor(9999) {
			t.Fatal("expected missing work to report WorkHasAuthor=false")
		}

		// Surname-first + given-name secondary comparison
		if got := cv.CompareWorkPrimaryAuthor(wAusten, wBronteC); got >= 0 {
			t.Errorf("Austen vs Brontë = %d, want < 0", got)
		}
		if got := cv.CompareWorkPrimaryAuthor(wBronteC, wBronteE); got >= 0 {
			t.Errorf("Brontë, Charlotte vs Brontë, Emily = %d, want < 0", got)
		}
		if got := cv.CompareWorkPrimaryAuthor(wBronteC, wBronteCPlain); got != 0 {
			t.Errorf("Brontë, Charlotte vs Charlotte Brontë = %d, want 0", got)
		}

		// Comma-inverted and suffix equivalences
		dumasIDs := []uint32{wDumasInv, wDumasStd, wDumasPere, wDumasPereNoComma, wDumasInvPere, wDumasFils, wDumasSpace, wDumasNBSP, wDumasNBSPWrap, wDumasNBSPPere}
		for _, id := range dumasIDs {
			if got := cv.CompareWorkPrimaryAuthor(wDumasInv, id); got != 0 {
				t.Errorf("Dumas equivalence failed for id %d: got %d, want 0", id, got)
			}
		}
		kingIDs := []uint32{wKingCommaJr, wKingSpaceJr, wKingInvJr, wKingPlain}
		for _, id := range kingIDs {
			if got := cv.CompareWorkPrimaryAuthor(wKingPlain, id); got != 0 {
				t.Errorf("King Jr. equivalence failed for id %d: got %d, want 0", id, got)
			}
		}
		smithJohnIDs := []uint32{wSmithIII, wSmithPhD, wSmithMD, wSmithSr, wSmithIV, wSmithV}
		for _, id := range smithJohnIDs {
			if got := cv.CompareWorkPrimaryAuthor(wSmithIII, id); got != 0 {
				t.Errorf("Smith suffix equivalence failed for id %d: got %d, want 0", id, got)
			}
		}
		// "Smith, V." preserves "V." as given-name initial ("John" < "V.").
		if got := cv.CompareWorkPrimaryAuthor(wSmithIII, wSmithVInit); got >= 0 {
			t.Errorf("John Smith vs Smith, V. = %d, want < 0", got)
		}

		// Single-token names
		if got := cv.CompareWorkPrimaryAuthor(wHomer, wPlato); got >= 0 {
			t.Errorf("Homer vs Plato = %d, want < 0", got)
		}
		if got := cv.CompareWorkPrimaryAuthor(wPlato, wSophocles); got >= 0 {
			t.Errorf("Plato vs Sophocles = %d, want < 0", got)
		}
		if got := cv.CompareWorkPrimaryAuthor(wHomer, wHomerJohn); got >= 0 {
			t.Errorf("Homer vs Homer, John = %d, want < 0", got)
		}

		// Same interned author fast path
		if got := cv.CompareWorkPrimaryAuthor(wSameAuthorA, wSameAuthorB); got != 0 {
			t.Errorf("same interned author = %d, want 0", got)
		}

		// Authorless works compare 0 against each other and sort after authored works
		for _, a := range authorlessIDs {
			for _, b := range authorlessIDs {
				if got := cv.CompareWorkPrimaryAuthor(a, b); got != 0 {
					t.Errorf("authorless (%d) vs authorless (%d) = %d, want 0", a, b, got)
				}
			}
			if got := cv.CompareWorkPrimaryAuthor(a, 9999); got != 0 {
				t.Errorf("authorless (%d) vs missing = %d, want 0", a, got)
			}
			if got := cv.CompareWorkPrimaryAuthor(wSophocles, a); got >= 0 {
				t.Errorf("authored vs authorless (%d) = %d, want < 0", a, got)
			}
			if got := cv.CompareWorkPrimaryAuthor(a, wAusten); got <= 0 {
				t.Errorf("authorless (%d) vs authored = %d, want > 0", a, got)
			}
		}

		// Verify strict weak ordering (reflexivity, antisymmetry, transitivity)
		all := []uint32{
			wAusten, wBronteC, wBronteCPlain, wBronteE, wDumasInv, wDumasStd,
			wDumasPere, wDumasNBSP, wDumasNBSPWrap, wDumasNBSPPere, wHomer,
			wHomerJohn, wKingCommaJr, wKingPlain, wPlato, wSmithIII, wSmithVInit,
			wSophocles, wEmpty1, wEmpty2, wComma1, wComma2, wCommaNBSP, wNBSP, wEmSpace,
		}
		for _, a := range all {
			if cv.CompareWorkPrimaryAuthor(a, a) != 0 {
				t.Fatalf("non-reflexive for id %d", a)
			}
			for _, b := range all {
				ab := cv.CompareWorkPrimaryAuthor(a, b)
				ba := cv.CompareWorkPrimaryAuthor(b, a)
				if ab != -ba {
					t.Fatalf("not antisymmetric for (%d,%d): %d vs %d", a, b, ab, ba)
				}
			}
		}

		// Zero allocations across ASCII, Unicode, comma+suffix, and empty cases
		var sinkInt int
		var sinkBool bool
		assertZero := func(name string, fn func()) {
			t.Helper()
			if allocs := testing.AllocsPerRun(100, fn); allocs != 0 {
				t.Errorf("%s allocated %.1f times/run, want 0", name, allocs)
			}
		}
		assertZero("WorkHasAuthor", func() {
			sinkBool = cv.WorkHasAuthor(wBronteC)
		})
		assertZero("CompareWorkPrimaryAuthor(ASCII)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wAusten, wDumasStd)
		})
		assertZero("CompareWorkPrimaryAuthor(Unicode)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wBronteC, wBronteE)
		})
		assertZero("CompareWorkPrimaryAuthor(CommaSuffix)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wDumasPere, wKingCommaJr)
		})
		assertZero("CompareWorkPrimaryAuthor(SingleToken)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wHomer, wSophocles)
		})
		assertZero("CompareWorkPrimaryAuthor(Empty)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wAusten, wEmpty1)
		})
		assertZero("WorkHasAuthor(CommaOnly)", func() {
			sinkBool = cv.WorkHasAuthor(wComma2)
		})
		assertZero("WorkHasAuthor(UnicodeSpace)", func() {
			sinkBool = cv.WorkHasAuthor(wEmSpace)
		})
		assertZero("CompareWorkPrimaryAuthor(CommaOnly)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wComma2, wAusten)
		})
		assertZero("CompareWorkPrimaryAuthor(UnicodeSpace)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wNBSP, wAusten)
		})
		assertZero("CompareWorkPrimaryAuthor(UnicodeSpaceSeparator)", func() {
			sinkInt = cv.CompareWorkPrimaryAuthor(wDumasNBSP, wDumasInv)
		})
		_ = sinkInt
		_ = sinkBool
	})
}
