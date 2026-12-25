package olarchive

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func makeValidISBN10(rng *rand.Rand) (isbn10 string, isbn13 uint64) {
	var digits [9]int
	sum := 0
	var body uint64 = 978
	var b strings.Builder
	for i := range 9 {
		d := rng.IntN(10)
		digits[i] = d
		sum += d * (10 - i)
		body = body*10 + uint64(d)
		b.WriteByte(byte('0' + d))
	}
	check := (11 - sum%11) % 11
	if check == 10 {
		b.WriteByte('X')
	} else {
		b.WriteByte(byte('0' + check))
	}
	isbn10 = b.String()
	isbn13 = body*10 + uint64(isbn13CheckDigit(body))
	return isbn10, isbn13
}

func makeValidISBN13(prefix12 uint64) uint64 {
	return prefix12*10 + uint64(isbn13CheckDigit(prefix12))
}

func TestOLArchiveShadowOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xC0FFEE42, 0xBAD5EED1))

	const (
		numWorks        = 2000
		maxTermPostings = 128
		sortChunk       = 64
	)

	popTiers := []uint16{0, 1, 10, 50, 250, 1000, 5000, 65535}
	unicodeTitles := []string{
		"Shōgun",
		"Café de Flore",
		"Crème Brûlée Chronicles",
		"三体",
		"ノルウェイの森",
		"أولاد حارتنا",
		"Übermensch Study",
		"Niño Perdido",
	}
	unicodeAuthors := []string{
		"村上春樹",
		"劉慈欣",
		"نجيب محفوظ",
		"François Villon",
		"Zofia Nałkowska",
		"José Saramago",
	}

	// Shared pools to force duplicate ISBN-13s and duplicate OLEditionNums across tiers.
	dupISBNs := make([]uint64, 40)
	for i := range dupISBNs {
		dupISBNs[i] = makeValidISBN13(978900000000 + uint64(i*13+5))
	}
	dupEdNums := make([]uint32, 40)
	for i := range dupEdNums {
		dupEdNums[i] = uint32(9000000 + i*7)
	}

	works := make([]WorkRecord, 0, numWorks)
	var curWorkNum uint32
	nextUniqueEd := uint32(100000)
	nextUniqueISBN := uint64(978100000000)

	// Track an ISBN-10-only caller record to verify writer does not mutate caller slice.
	var callerISBN10CheckWorkIdx = -1
	var callerISBN10CheckEdIdx = -1

	totalEditions := 0
	oversizedCount := 0
	for i := range numWorks {
		curWorkNum += uint32(1 + rng.IntN(7))
		if i%250 == 125 {
			curWorkNum += 5000 // large gap exercises multi-byte delta varints
		}
		pop := popTiers[rng.IntN(len(popTiers))]

		var titleParts []string
		titleParts = append(titleParts, fmt.Sprintf("oraclew%04d", i))
		if i%3 == 0 {
			titleParts = append(titleParts, "commonalpha") // guaranteed high-DF > maxTermPostings
		}
		if i%4 == 0 {
			titleParts = append(titleParts, "commonbeta") // guaranteed high-DF > maxTermPostings
		}
		if i%11 == 0 {
			titleParts = append(titleParts, fmt.Sprintf("group%02d", i%17))
		}
		if i%5 == 0 {
			titleParts = append(titleParts, unicodeTitles[rng.IntN(len(unicodeTitles))])
		}

		author := unicodeAuthors[rng.IntN(len(unicodeAuthors))]
		if i%2 == 0 {
			author = fmt.Sprintf("Writer%04d", i%300)
		}

		desc := fmt.Sprintf("Short description for work %d.", i)
		if i%97 == 0 {
			// Oversized (> 20 KiB) work record forces block cache slab bypass.
			desc = fmt.Sprintf("OVERSIZED-%d ", i) + strings.Repeat("abcdefghij0123456789 ", 1100)
			oversizedCount++
		}

		edCount := 3 // ~6,000 editions total
		switch i % 10 {
		case 0:
			edCount = 2
		case 1:
			edCount = 4
		}
		eds := make([]EditionRecord, edCount)
		for j := range edCount {
			var edNum uint32
			if rng.IntN(100) < 6 {
				edNum = dupEdNums[rng.IntN(len(dupEdNums))]
			} else {
				edNum = nextUniqueEd
				nextUniqueEd += uint32(1 + rng.IntN(3))
			}

			var isbn13 uint64
			var isbn10 string
			switch roll := rng.IntN(100); {
			case roll < 6:
				isbn13 = dupISBNs[rng.IntN(len(dupISBNs))]
			case roll < 20:
				isbn10, _ = makeValidISBN10(rng) // ISBN-10-only; writer must derive canonical ISBN-13
				if callerISBN10CheckWorkIdx == -1 {
					callerISBN10CheckWorkIdx = i
					callerISBN10CheckEdIdx = j
				}
			default:
				isbn13 = makeValidISBN13(nextUniqueISBN)
				nextUniqueISBN += uint64(1 + rng.IntN(5))
			}

			var contribs []Contributor
			if (i+j)%7 == 0 {
				contribs = []Contributor{{Name: fmt.Sprintf("Contrib %d", j), Role: "translator"}}
			}
			eds[j] = EditionRecord{
				OLEditionNum: edNum,
				Title:        fmt.Sprintf("Ed %d of %d", j, i),
				ISBN13:       isbn13,
				ISBN10:       isbn10,
				Format:       uint8(1 + (i+j)%3),
				Pages:        uint32(50 + rng.IntN(900)),
				PublishYear:  int16(1900 + rng.IntN(125)),
				Publisher:    fmt.Sprintf("Pub%d", (i+j)%20),
				Language:     "eng",
				CoverID:      uint32(i*10 + j),
				Contributors: contribs,
				Abridged:     (i+j)%13 == 0,
			}
			totalEditions++
		}

		pubYear := int16(1850 + rng.IntN(175))
		if i%40 == 0 {
			pubYear = -int16(100 + rng.IntN(700)) // BCE year
		}
		works = append(works, WorkRecord{
			OLWorkNum:        curWorkNum,
			Title:            strings.Join(titleParts, " "),
			Subtitle:         fmt.Sprintf("Sub %d", i%50),
			Authors:          []string{author},
			FirstPublishYear: pubYear,
			SeedPopularity:   pop,
			CoverID:          uint32(curWorkNum + 7),
			SeriesName:       fmt.Sprintf("Series%d", i%25),
			SeriesPosition:   fmt.Sprintf("%d", i%10+1),
			Description:      desc,
			Subjects:         []string{"Oracle", fmt.Sprintf("Topic%d", i%15)},
			Editions:         eds,
		})
	}
	if oversizedCount < 10 {
		t.Fatalf("expected >= 10 oversized works, got %d", oversizedCount)
	}
	if totalEditions < 5500 {
		t.Fatalf("expected ~6000 editions, got %d", totalEditions)
	}
	if callerISBN10CheckWorkIdx == -1 {
		t.Fatal("expected at least one ISBN-10-only edition")
	}

	// Build ground-truth shadow model before writing.
	type isbnWinner struct {
		seedPop      uint16
		olWorkNum    uint32
		olEditionNum uint32
	}
	type edWinner struct {
		seedPop   uint16
		olWorkNum uint32
	}
	shadowWorks := make(map[uint32]WorkRecord, len(works))
	shadowISBN := make(map[uint64]isbnWinner, totalEditions)
	shadowEd := make(map[uint32]edWinner, totalEditions)
	rawTermPostings := make(map[string][]compactPosting)

	for _, w := range works {
		wc := w
		wc.Editions = slices.Clone(w.Editions)
		for i, ed := range wc.Editions {
			if ed.ISBN13 == 0 && ed.ISBN10 != "" {
				if derived, ok := ParseISBN13(ed.ISBN10); ok {
					wc.Editions[i].ISBN13 = derived
					ed.ISBN13 = derived
				}
			}
			if ed.OLEditionNum != 0 {
				cur, exists := shadowEd[ed.OLEditionNum]
				if !exists || w.SeedPopularity > cur.seedPop || (w.SeedPopularity == cur.seedPop && w.OLWorkNum < cur.olWorkNum) {
					shadowEd[ed.OLEditionNum] = edWinner{seedPop: w.SeedPopularity, olWorkNum: w.OLWorkNum}
				}
			}
			if ed.ISBN13 != 0 {
				cur, exists := shadowISBN[ed.ISBN13]
				if !exists ||
					w.SeedPopularity > cur.seedPop ||
					(w.SeedPopularity == cur.seedPop && w.OLWorkNum < cur.olWorkNum) ||
					(w.SeedPopularity == cur.seedPop && w.OLWorkNum == cur.olWorkNum && ed.OLEditionNum < cur.olEditionNum) {
					shadowISBN[ed.ISBN13] = isbnWinner{
						seedPop:      w.SeedPopularity,
						olWorkNum:    w.OLWorkNum,
						olEditionNum: ed.OLEditionNum,
					}
				}
			}
		}
		shadowWorks[w.OLWorkNum] = wc

		seen := make(map[string]struct{}, 16)
		addText := func(s string) {
			norm := normalizeText(nil, s)
			eachToken(norm, func(tok []byte) {
				if len(tok) > 0 && len(tok) <= MaxTermLen {
					seen[string(tok)] = struct{}{}
				}
			})
		}
		addText(w.Title)
		addText(w.Subtitle)
		for _, a := range w.Authors {
			addText(a)
		}
		for term := range seen {
			rawTermPostings[term] = append(rawTermPostings[term], compactPosting{
				olWorkNum: w.OLWorkNum,
				seedPop:   w.SeedPopularity,
			})
		}
	}

	type shadowList struct {
		truncated bool
		items     []compactPosting // sorted ascending by olWorkNum
	}
	shadowPostings := make(map[string]shadowList, len(rawTermPostings))
	for term, ps := range rawTermPostings {
		slices.SortFunc(ps, func(a, b compactPosting) int {
			if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
				return c
			}
			return cmp.Compare(a.olWorkNum, b.olWorkNum)
		})
		trunc := len(ps) > maxTermPostings
		if trunc {
			ps = ps[:maxTermPostings]
		}
		slices.SortFunc(ps, func(a, b compactPosting) int {
			return cmp.Compare(a.olWorkNum, b.olWorkNum)
		})
		shadowPostings[term] = shadowList{truncated: trunc, items: ps}
	}

	// Independent map-based intersection so the oracle does not share production intersectPostings.
	intersectShadow := func(a, b []compactPosting) []compactPosting {
		bSet := make(map[uint32]struct{}, len(b))
		for _, p := range b {
			bSet[p.olWorkNum] = struct{}{}
		}
		var out []compactPosting
		for _, p := range a {
			if _, ok := bSet[p.olWorkNum]; ok {
				out = append(out, p)
			}
		}
		return out
	}

	shadowSearch := func(query string, limit int) []ColdHit {
		norm := normalizeText(nil, query)
		var toks []string
		seen := make(map[string]struct{})
		eachToken(norm, func(tok []byte) {
			s := string(tok)
			if _, ok := seen[s]; ok || len(toks) >= maxQueryTokens {
				return
			}
			seen[s] = struct{}{}
			toks = append(toks, s)
		})
		if len(toks) == 0 || limit <= 0 {
			return nil
		}
		var exact, truncated []shadowList
		for _, tok := range toks {
			pl, ok := shadowPostings[tok]
			if !ok {
				return nil
			}
			if pl.truncated {
				truncated = append(truncated, pl)
			} else {
				exact = append(exact, pl)
			}
		}
		var base []compactPosting
		var baseScore uint32
		if len(exact) > 0 {
			base = exact[0].items
			baseScore = 1
			for _, pl := range exact[1:] {
				base = intersectShadow(base, pl.items)
				baseScore++
				if len(base) == 0 {
					return nil
				}
			}
		} else {
			base = truncated[0].items
			baseScore = 1
			for _, pl := range truncated[1:] {
				base = intersectShadow(base, pl.items)
				baseScore++
				if len(base) == 0 {
					return nil
				}
			}
			truncated = nil
		}
		hits := make([]ColdHit, len(base))
		for i, p := range base {
			hits[i] = ColdHit{OLWorkNum: p.olWorkNum, SeedPopularity: p.seedPop, Score: baseScore}
		}
		for _, pl := range truncated {
			i, j := 0, 0
			for i < len(hits) && j < len(pl.items) {
				switch {
				case hits[i].OLWorkNum < pl.items[j].olWorkNum:
					i++
				case hits[i].OLWorkNum > pl.items[j].olWorkNum:
					j++
				default:
					hits[i].Score++
					i++
					j++
				}
			}
		}
		slices.SortFunc(hits, func(a, b ColdHit) int {
			if c := cmp.Compare(b.Score, a.Score); c != 0 {
				return c
			}
			if c := cmp.Compare(b.SeedPopularity, a.SeedPopularity); c != 0 {
				return c
			}
			return cmp.Compare(a.OLWorkNum, b.OLWorkNum)
		})
		if len(hits) > limit {
			hits = hits[:limit]
		}
		return hits
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "oracle.bin")
	stats, err := Build(path, works, WriterOptions{
		SortChunkEntries: sortChunk,
		MaxTermPostings:  maxTermPostings,
		BlockTargetBytes: 4096,
		TempDir:          dir,
		BuildUnix:        1700000000,
	})
	if err != nil {
		t.Fatalf("Build(oracle): %v", err)
	}

	// Verify caller slice was NOT mutated for ISBN-10-only editions.
	if works[callerISBN10CheckWorkIdx].Editions[callerISBN10CheckEdIdx].ISBN13 != 0 {
		t.Fatal("writer mutated caller's EditionRecord.ISBN13 slice")
	}

	// Verify no leftover temp run files.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "oracle.bin" {
		t.Fatalf("unexpected leftover temp files: %v", entries)
	}

	vstats, err := Verify(path)
	if err != nil {
		t.Fatalf("Verify(oracle): %v", err)
	}
	if stats.WorkCount != uint64(len(shadowWorks)) || vstats.WorkCount != uint64(len(shadowWorks)) {
		t.Fatalf("WorkCount mismatch: build=%d verify=%d shadow=%d", stats.WorkCount, vstats.WorkCount, len(shadowWorks))
	}
	if stats.ISBNCount != uint64(len(shadowISBN)) {
		t.Fatalf("ISBNCount = %d, shadow = %d", stats.ISBNCount, len(shadowISBN))
	}
	if stats.EditionCount != uint64(len(shadowEd)) {
		t.Fatalf("EditionCount = %d, shadow = %d", stats.EditionCount, len(shadowEd))
	}
	if stats.TermCount != uint64(len(shadowPostings)) {
		t.Fatalf("TermCount = %d, shadow = %d", stats.TermCount, len(shadowPostings))
	}
	if !shadowPostings["commonalpha"].truncated || !shadowPostings["commonbeta"].truncated {
		t.Fatal("expected commonalpha and commonbeta to be truncated high-DF terms")
	}

	queries := []string{
		"commonalpha",
		"commonbeta",
		"commonalpha commonbeta",
		"oraclew0003 commonalpha",
		"oraclew0000 commonalpha commonbeta",
		"group05",
		"group05 commonalpha",
		"shogun",
		"Shōgun",
		"cafe de flore",
		"creme brulee",
		"三体",
		"ノルウェイの森",
		"اولاد حارتنا",
		"francois villon",
		"zofia nalkowska",
		"jose saramago",
		"writer0010 group05",
		"doesnotexistxyz",
		"commonalpha doesnotexistxyz",
	}

	// Verify 100% agreement across BOTH mmap mode and ReadAt fallback mode.
	for _, tc := range []struct {
		name        string
		disableMmap bool
	}{
		{"mmap", false},
		{"readat", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := openInternal(path, tc.disableMmap)
			if err != nil {
				t.Fatalf("openInternal: %v", err)
			}
			defer func() { _ = r.Close() }()

			// Pass 1 (cold reads) & Pass 2 (slab-cache hits for <=20KiB, bypass for >20KiB).
			for pass := range 2 {
				for _, w := range works {
					if pass == 1 && w.OLWorkNum%5 != 0 && len(w.Description) < cacheSlotBytes {
						continue
					}
					want := shadowWorks[w.OLWorkNum]
					got, ok, err := r.LookupWork(w.OLWorkNum)
					if err != nil || !ok {
						t.Fatalf("pass=%d LookupWork(%d): ok=%v err=%v", pass, w.OLWorkNum, ok, err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("pass=%d LookupWork(%d) mismatch:\ngot title=%q descLen=%d eds=%d\nwant title=%q descLen=%d eds=%d",
							pass, w.OLWorkNum, got.Title, len(got.Description), len(got.Editions), want.Title, len(want.Description), len(want.Editions))
					}
				}
			}

			// Verify ALL canonical ISBN-13 winners (including ISBN-10-derived and duplicates).
			for isbn, want := range shadowISBN {
				gw, ge, ok, err := r.ResolveISBN13(isbn)
				if err != nil || !ok {
					t.Fatalf("ResolveISBN13(%d): ok=%v err=%v", isbn, ok, err)
				}
				if gw != want.olWorkNum || ge != want.olEditionNum {
					t.Fatalf("ResolveISBN13(%d) = (%d, %d), want (%d, %d)", isbn, gw, ge, want.olWorkNum, want.olEditionNum)
				}
			}
			// Sample misses.
			for i := range 200 {
				miss := makeValidISBN13(978888800000 + uint64(i))
				if _, exists := shadowISBN[miss]; exists {
					continue
				}
				if _, _, ok, err := r.ResolveISBN13(miss); err != nil || ok {
					t.Fatalf("ResolveISBN13(miss=%d) = (%v, %v)", miss, ok, err)
				}
			}

			// Verify ALL canonical OLEditionNum winners (including duplicates).
			for edNum, want := range shadowEd {
				gw, ok, err := r.ResolveEdition(edNum)
				if err != nil || !ok {
					t.Fatalf("ResolveEdition(%d): ok=%v err=%v", edNum, ok, err)
				}
				if gw != want.olWorkNum {
					t.Fatalf("ResolveEdition(%d) = %d, want %d", edNum, gw, want.olWorkNum)
				}
			}

			// Verify cold search hits and scores match shadow model exactly.
			for _, q := range queries {
				want := shadowSearch(q, 25)
				got, err := r.SearchColdHits(q, 25)
				if err != nil {
					t.Fatalf("SearchColdHits(%q): %v", q, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("SearchColdHits(%q) mismatch:\ngot  (%d): %+v\nwant (%d): %+v", q, len(got), got[:min(len(got), 5)], len(want), want[:min(len(want), 5)])
				}
			}
		})
	}
}

func TestOLArchiveExhaustiveCorruptionSweep(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.bin")

	// Multi-page archive with every section populated and multiple pages per index.
	const n = 600
	works := make([]WorkRecord, n)
	for i := range n {
		p12a := uint64(978200000000) + uint64(i*11+3)
		p12b := uint64(978300000000) + uint64(i*11+7)
		works[i] = WorkRecord{
			OLWorkNum:        uint32((i + 1) * 5),
			Title:            fmt.Sprintf("SweepToken%04d CommonSweepTitle", i),
			Authors:          []string{fmt.Sprintf("SweepAuthor%04d", i)},
			FirstPublishYear: int16(1900 + i%120),
			SeedPopularity:   uint16(10 + i%500),
			Description:      fmt.Sprintf("Sweep description payload for record %d ensuring multiple blocks.", i),
			Editions: []EditionRecord{
				{OLEditionNum: uint32(10000 + i*2), ISBN13: makeValidISBN13(p12a), Format: FormatPrint, Pages: 200},
				{OLEditionNum: uint32(10001 + i*2), ISBN13: makeValidISBN13(p12b), Format: FormatEbook, Pages: 210},
			},
		}
	}

	stats, err := Build(basePath, works, WriterOptions{
		BlockTargetBytes: 1024,
		SortChunkEntries: 64,
		MaxTermPostings:  64,
		TempDir:          dir,
		BuildUnix:        1700000000,
	})
	if err != nil {
		t.Fatalf("Build(base): %v", err)
	}
	if stats.WorksIndexPages < 2 || stats.ISBNIndexPages < 2 || stats.EditionIndexPages < 2 || stats.ColdVocabPages < 2 {
		t.Fatalf("expected multi-page sections, got w=%d i=%d e=%d v=%d",
			stats.WorksIndexPages, stats.ISBNIndexPages, stats.EditionIndexPages, stats.ColdVocabPages)
	}

	orig, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}

	isExpectedErr := func(err error) bool {
		return errors.Is(err, ErrCorrupt) || errors.Is(err, ErrInvalidMagic) || errors.Is(err, ErrUnsupportedVersion)
	}

	type sectionSpec struct {
		name string
		off  uint64
		len  uint64
	}
	sections := []sectionSpec{
		{"Header", 0, HeaderBytes},
		{"WorksData", stats.WorksData.Offset, stats.WorksData.Length},
		{"WorksIndex", stats.WorksIndex.Offset, stats.WorksIndex.Length},
		{"ISBNIndex", stats.ISBNIndex.Offset, stats.ISBNIndex.Length},
		{"EditionIndex", stats.EditionIndex.Offset, stats.EditionIndex.Length},
		{"ColdPostings", stats.ColdPostings.Offset, stats.ColdPostings.Length},
		{"ColdVocab", stats.ColdVocab.Offset, stats.ColdVocab.Length},
		{"ISBNFilter", stats.ISBNFilter.Offset, stats.ISBNFilter.Length},
	}

	corruptPath := filepath.Join(dir, "mutated.bin")

	// 1. Systematic bit flips at beginning, middle, and end of EVERY section.
	for _, sc := range sections {
		if sc.len == 0 {
			t.Fatalf("section %s unexpectedly empty", sc.name)
		}
		offsets := []uint64{sc.off, sc.off + sc.len/2, sc.off + sc.len - 1}
		for _, off := range offsets {
			t.Run(fmt.Sprintf("flip/%s/@%d", sc.name, off), func(t *testing.T) {
				mut := slices.Clone(orig)
				mut[off] ^= 0x01
				if err := os.WriteFile(corruptPath, mut, 0o600); err != nil {
					t.Fatal(err)
				}

				_, verr := Verify(corruptPath)
				if verr == nil || !isExpectedErr(verr) {
					t.Fatalf("Verify did not detect corruption in %s at %d: %v", sc.name, off, verr)
				}

				r, oerr := Open(corruptPath)
				if oerr != nil {
					if !isExpectedErr(oerr) {
						t.Fatalf("Open returned unexpected error in %s at %d: %v", sc.name, off, oerr)
					}
					return
				}
				defer func() { _ = r.Close() }()

				// Sections verified lazily (WorksData, ColdPostings) must detect corruption on targeted read.
				var lookupErr error
				switch sc.name {
				case "WorksData":
					for _, w := range works {
						if _, _, err := r.LookupWork(w.OLWorkNum); err != nil {
							lookupErr = err
							break
						}
					}
				case "ColdPostings":
					for _, w := range works {
						idx := w.OLWorkNum/5 - 1
						for _, tok := range []string{
							fmt.Sprintf("sweeptoken%04d", idx),
							fmt.Sprintf("sweepauthor%04d", idx),
						} {
							if _, err := r.SearchColdHits(tok, 5); err != nil {
								lookupErr = err
								break
							}
						}
						if lookupErr != nil {
							break
						}
					}
					if lookupErr == nil {
						_, lookupErr = r.SearchColdHits("commonsweeptitle", 64)
					}
				default:
					// Index/Vocab/Filter/Header are all verified eagerly in Open.
					t.Fatalf("Open unexpectedly succeeded for corrupted %s at %d", sc.name, off)
				}
				if lookupErr == nil || !errors.Is(lookupErr, ErrCorrupt) {
					t.Fatalf("targeted lookup did not return ErrCorrupt for %s at %d: %v", sc.name, off, lookupErr)
				}
			})
		}
	}

	// 2. Truncation at every section boundary (plus sub-boundary edges).
	seenTrunc := make(map[uint64]bool)
	var truncSizes []uint64
	addTrunc := func(sz uint64) {
		if sz < uint64(len(orig)) && !seenTrunc[sz] {
			seenTrunc[sz] = true
			truncSizes = append(truncSizes, sz)
		}
	}
	addTrunc(0)
	addTrunc(HeaderBytes - 1)
	addTrunc(HeaderBytes)
	addTrunc(PageBytes - 1)
	for _, sc := range sections {
		addTrunc(sc.off)
		if sc.len > 1 {
			addTrunc(sc.off + sc.len - 1)
		}
		addTrunc(sc.off + sc.len)
	}
	addTrunc(uint64(len(orig)) - 1)

	for _, sz := range truncSizes {
		t.Run(fmt.Sprintf("truncate/@%d", sz), func(t *testing.T) {
			if err := os.WriteFile(corruptPath, orig[:sz], 0o600); err != nil {
				t.Fatal(err)
			}
			_, verr := Verify(corruptPath)
			if verr == nil || !isExpectedErr(verr) {
				t.Fatalf("Verify did not reject truncation at %d: %v", sz, verr)
			}
			r, oerr := Open(corruptPath)
			if oerr == nil {
				_ = r.Close()
				t.Fatalf("Open did not reject truncation at %d", sz)
			}
			if !isExpectedErr(oerr) {
				t.Fatalf("Open truncation at %d returned unexpected error: %v", sz, oerr)
			}
		})
	}
}
