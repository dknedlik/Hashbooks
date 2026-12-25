package olarchive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestParseHelpers(t *testing.T) {
	workCases := []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"/works/OL12345W", 12345, true},
		{"OL99W", 99, true},
		{"  /works/ol1w  ", 1, true},
		{"/works/OL4294967295W", 4294967295, true},
		{"/works/OL4294967296W", 0, false},
		{"/works/OL0W", 0, false},
		{"/books/OL123W", 0, false},
		{"/works/OL123M", 0, false},
		{"OLW", 0, false},
		{"", 0, false},
	}
	for _, tc := range workCases {
		got, ok := ParseOLWorkNum(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseOLWorkNum(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	edCases := []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"/books/OL54321M", 54321, true},
		{"OL7M", 7, true},
		{"/books/ol42m", 42, true},
		{"/works/OL42M", 0, false},
		{"OL42W", 0, false},
		{"OL0M", 0, false},
	}
	for _, tc := range edCases {
		got, ok := ParseOLEditionNum(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseOLEditionNum(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	isbnCases := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"978-0-441-17271-9", 9780441172719, true},
		{"9780441172719", 9780441172719, true},
		{"0-441-17271-7", 9780441172719, true}, // ISBN-10 -> ISBN-13
		{"0-201-61622-X", 9780201616224, true}, // ISBN-10 with X check digit
		{"020161622x", 9780201616224, true},
		{"979-10-90636-07-1", 9791090636071, true},
		{"9780441172710", 0, false}, // bad checksum
		{"0441172718", 0, false},    // bad ISBN-10 checksum
		{"1234567890123", 0, false}, // invalid prefix
		{"abc", 0, false},
	}
	for _, tc := range isbnCases {
		got, ok := ParseISBN13(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseISBN13(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func sampleWorks() []WorkRecord {
	isbnDune, _ := ParseISBN13("0-441-17271-7")
	isbnDune2, _ := ParseISBN13("978-0-593-09932-2")
	isbnOdyssey, _ := ParseISBN13("978-0-14-044913-6")
	isbnShogun, _ := ParseISBN13("978-0-440-17800-2")
	isbnThreeBody, _ := ParseISBN13("978-0-765-37706-7")
	isbnNorwegian, _ := ParseISBN13("978-0-375-70402-4")
	isbnArabic, _ := ParseISBN13("978-0-385-47292-0")

	return []WorkRecord{
		{
			OLWorkNum:        10,
			Title:            "The Odyssey",
			Subtitle:         "An Epic Poem",
			Authors:          []string{"Homer"},
			FirstPublishYear: -750, // BCE-safe signed year
			SeedPopularity:   900,
			CoverID:          111,
			Description:      "The epic journey of Odysseus returning home to Ithaca.",
			Subjects:         []string{"Epic poetry", "Ancient Greece", "Mythology"},
			Editions: []EditionRecord{
				{
					OLEditionNum: 1001,
					ISBN13:       isbnOdyssey,
					ISBN10:       "0140449132",
					Format:       FormatPrint,
					Pages:        541,
					PublishYear:  1996,
					Publisher:    "Penguin Classics",
					Language:     "eng",
					CoverID:      1110,
					Contributors: []Contributor{
						{Name: "Robert Fagles", Role: "translator"},
					},
				},
			},
		},
		{
			OLWorkNum:        25,
			Title:            "Dune",
			Subtitle:         "Book One",
			Authors:          []string{"Frank Herbert"},
			FirstPublishYear: 1965,
			SeedPopularity:   1200,
			CoverID:          222,
			SeriesName:       "Dune",
			SeriesPosition:   "1",
			Description:      "Set on the desert planet Arrakis, Dune is the story of Paul Atreides.",
			Subjects:         []string{"Science fiction", "Desert", "Politics"},
			Editions: []EditionRecord{
				{
					OLEditionNum: 2001,
					Title:        "Dune (Mass Market)",
					ISBN13:       isbnDune,
					ISBN10:       "0441172717",
					Format:       FormatPrint,
					Pages:        896,
					PublishYear:  1990,
					Publisher:    "Ace",
					Language:     "eng",
					CoverID:      2221,
				},
				{
					OLEditionNum: 2002,
					Title:        "Dune (Audiobook)",
					ISBN13:       isbnDune2,
					Format:       FormatAudiobook,
					Pages:        0,
					PublishYear:  2019,
					Publisher:    "Macmillan Audio",
					Language:     "eng",
					CoverID:      2222,
					Contributors: []Contributor{
						{Name: "Scott Brick", Role: "narrator"},
						{Name: "Orlagh Cassidy", Role: "narrator"},
					},
					Abridged: true,
				},
			},
		},
		{
			OLWorkNum:        40,
			Title:            "Dune Fan Study Guide",
			Authors:          []string{"Anonymous Guide"},
			FirstPublishYear: 2020,
			SeedPopularity:   5,
			Description:      "A study guide for Dune.",
			Editions: []EditionRecord{
				{
					OLEditionNum: 4001,
					ISBN13:       isbnDune, // duplicate ISBN13; lower popularity than OL25W
					Format:       FormatEbook,
					PublishYear:  2020,
					Language:     "eng",
				},
			},
		},
		{
			OLWorkNum:        100,
			Title:            "Shōgun",
			Authors:          []string{"James Clavell"},
			FirstPublishYear: 1975,
			SeedPopularity:   800,
			Editions: []EditionRecord{
				{OLEditionNum: 10001, ISBN13: isbnShogun, Format: FormatPrint, Pages: 1152, PublishYear: 1975, Language: "eng"},
			},
		},
		{
			OLWorkNum:        200,
			Title:            "三体",
			Authors:          []string{"劉慈欣"},
			FirstPublishYear: 2008,
			SeedPopularity:   950,
			Editions: []EditionRecord{
				{OLEditionNum: 20001, ISBN13: isbnThreeBody, Format: FormatPrint, Pages: 302, PublishYear: 2008, Language: "chi"},
			},
		},
		{
			OLWorkNum:        300,
			Title:            "ノルウェイの森",
			Authors:          []string{"村上春樹"},
			FirstPublishYear: 1987,
			SeedPopularity:   850,
			Editions: []EditionRecord{
				{OLEditionNum: 30001, ISBN13: isbnNorwegian, Format: FormatPrint, Pages: 386, PublishYear: 1987, Language: "jpn"},
			},
		},
		{
			OLWorkNum:        400,
			Title:            "أولاد حارتنا",
			Authors:          []string{"نجيب محفوظ"},
			FirstPublishYear: 1959,
			SeedPopularity:   700,
			Editions: []EditionRecord{
				{OLEditionNum: 40001, ISBN13: isbnArabic, Format: FormatPrint, Pages: 500, PublishYear: 1959, Language: "ara"},
			},
		},
	}
}

func TestRoundTripAndLookups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ol-archive.bin")
	works := sampleWorks()

	stats, err := Build(path, works, WriterOptions{BlockTargetBytes: 512, BuildUnix: 1700000000})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.WorkCount != uint64(len(works)) {
		t.Fatalf("WorkCount = %d, want %d", stats.WorkCount, len(works))
	}
	if stats.EditionCount != 8 {
		t.Fatalf("EditionCount = %d, want 8", stats.EditionCount)
	}
	if stats.ISBNCount != 7 { // duplicate isbnDune deduplicated
		t.Fatalf("ISBNCount = %d, want 7", stats.ISBNCount)
	}
	if !stats.HasColdIndex() || stats.TermCount == 0 {
		t.Fatalf("expected populated cold index, got flags=%d terms=%d", stats.Flags, stats.TermCount)
	}
	if stats.BuildUnix != 1700000000 {
		t.Fatalf("BuildUnix = %d, want 1700000000", stats.BuildUnix)
	}

	vstats, err := Verify(path)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if vstats.HeaderCRC32 != stats.HeaderCRC32 {
		t.Fatalf("Verify CRC mismatch: got %08x, want %08x", vstats.HeaderCRC32, stats.HeaderCRC32)
	}
	if stats.WorkBlockCount == 0 || vstats.WorkBlockCount != stats.WorkBlockCount {
		t.Fatalf("WorkBlockCount mismatch: build=%d verify=%d", stats.WorkBlockCount, vstats.WorkBlockCount)
	}

	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()
	if r.Stats().WorkBlockCount != stats.WorkBlockCount {
		t.Fatalf("Open WorkBlockCount = %d, want %d", r.Stats().WorkBlockCount, stats.WorkBlockCount)
	}

	// Exact work round-trip including BCE year, Unicode, series, contributors, abridged.
	for _, want := range works {
		got, ok, err := r.LookupWork(want.OLWorkNum)
		if err != nil || !ok {
			t.Fatalf("LookupWork(%d): ok=%v err=%v", want.OLWorkNum, ok, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("LookupWork(%d) mismatch:\ngot:  %+v\nwant: %+v", want.OLWorkNum, got, want)
		}
	}

	// Missing keys.
	for _, missing := range []uint32{0, 1, 11, 999999} {
		if _, ok, err := r.LookupWork(missing); err != nil || ok {
			t.Errorf("LookupWork(%d) = (%v, %v), want (false, nil)", missing, ok, err)
		}
	}

	// ISBN-13 lookup (converted from ISBN-10) should select higher-popularity canonical winner (OL25W, not OL40W).
	isbnDune, _ := ParseISBN13("0-441-17271-7")
	rec, edNum, ok, err := r.LookupISBN13(isbnDune)
	if err != nil || !ok {
		t.Fatalf("LookupISBN13(dune): ok=%v err=%v", ok, err)
	}
	if rec.OLWorkNum != 25 || edNum != 2001 {
		t.Fatalf("LookupISBN13(dune) = (work=%d, ed=%d), want (25, 2001)", rec.OLWorkNum, edNum)
	}

	// Edition lookup.
	rec, ok, err = r.LookupEdition(2002)
	if err != nil || !ok || rec.OLWorkNum != 25 {
		t.Fatalf("LookupEdition(2002) = (work=%d, ok=%v, err=%v), want (25, true, nil)", rec.OLWorkNum, ok, err)
	}
	if _, ok, err := r.ResolveEdition(999999); err != nil || ok {
		t.Fatalf("ResolveEdition(999999) = (%v, %v), want (false, nil)", ok, err)
	}

	// Cold search: popularity tie-breaking, multi-token, Unicode/diacritics, CJK, Arabic, missing terms.
	hits, err := r.SearchColdHits("dune", 10)
	if err != nil {
		t.Fatalf("SearchColdHits(dune): %v", err)
	}
	if len(hits) != 2 || hits[0].OLWorkNum != 25 || hits[1].OLWorkNum != 40 {
		t.Fatalf("SearchColdHits(dune) = %+v, want [25, 40]", hits)
	}

	results, err := r.SearchCold("frank herbert dune", 10)
	if err != nil {
		t.Fatalf("SearchCold(frank herbert dune): %v", err)
	}
	if len(results) != 1 || results[0].OLWorkNum != 25 {
		t.Fatalf("SearchCold(frank herbert dune) got %+v, want [OL25W]", results)
	}

	for _, q := range []string{"shogun", "Shōgun", "三体", "ノルウェイの森", "اولاد حارتنا"} {
		res, err := r.SearchCold(q, 5)
		if err != nil {
			t.Fatalf("SearchCold(%q): %v", q, err)
		}
		if len(res) != 1 {
			t.Errorf("SearchCold(%q) returned %d results, want 1", q, len(res))
		}
	}

	if res, err := r.SearchCold("xyzzynotpresent", 5); err != nil || len(res) != 0 {
		t.Errorf("SearchCold(missing) = (%d, %v), want (0, nil)", len(res), err)
	}
	if res, err := r.SearchCold("dune xyzzynotpresent", 5); err != nil || len(res) != 0 {
		t.Errorf("SearchCold(partial missing) = (%d, %v), want (0, nil)", len(res), err)
	}
}

func TestDisableColdIndexAndEmptyArchive(t *testing.T) {
	dir := t.TempDir()

	// DisableColdIndex mode.
	noCold := filepath.Join(dir, "nocold.bin")
	stats, err := Build(noCold, sampleWorks(), WriterOptions{DisableColdIndex: true})
	if err != nil {
		t.Fatalf("Build(noCold): %v", err)
	}
	if stats.HasColdIndex() || stats.ColdVocab.Length != 0 || stats.ColdPostings.Length != 0 {
		t.Fatalf("expected no cold index, got %+v", stats)
	}
	if _, err := Verify(noCold); err != nil {
		t.Fatalf("Verify(noCold): %v", err)
	}
	r, err := Open(noCold)
	if err != nil {
		t.Fatalf("Open(noCold): %v", err)
	}
	if hits, err := r.SearchColdHits("dune", 5); err != nil || hits != nil {
		t.Fatalf("SearchColdHits on noCold = (%v, %v), want (nil, nil)", hits, err)
	}
	_ = r.Close()

	// Empty archive.
	empty := filepath.Join(dir, "empty.bin")
	estats, err := Build(empty, nil, WriterOptions{})
	if err != nil {
		t.Fatalf("Build(empty): %v", err)
	}
	if estats.WorkCount != 0 {
		t.Fatalf("empty WorkCount = %d, want 0", estats.WorkCount)
	}
	if _, err := Verify(empty); err != nil {
		t.Fatalf("Verify(empty): %v", err)
	}
	er, err := Open(empty)
	if err != nil {
		t.Fatalf("Open(empty): %v", err)
	}
	if _, ok, err := er.LookupWork(1); err != nil || ok {
		t.Fatalf("empty LookupWork(1) = (%v, %v)", ok, err)
	}
	_ = er.Close()
}

func TestWriterRejectsInvalidOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.bin")
	w, err := NewWriter(path, WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Abort() }()

	if err := w.AddWork(WorkRecord{OLWorkNum: 0, Title: "Zero"}); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("AddWork(0) err = %v, want ErrInvalidRecord", err)
	}
	if err := w.AddWork(WorkRecord{OLWorkNum: 50, Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := w.AddWork(WorkRecord{OLWorkNum: 50, Title: "Dup"}); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("AddWork(dup) err = %v, want ErrOutOfOrder", err)
	}
	if err := w.AddWork(WorkRecord{OLWorkNum: 49, Title: "Back"}); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("AddWork(back) err = %v, want ErrOutOfOrder", err)
	}
}

func TestMultiPageFencesAndExternalSortSpill(t *testing.T) {
	dir := t.TempDir()
	const n = 1200 // crosses multiple pages for works (204/p), ISBNs (255/p), editions (510/p), vocab
	works := make([]WorkRecord, n)
	for i := range n {
		wNum := uint32((i + 1) * 10)
		edNum := uint32(100000 + i*3)
		prefix12 := uint64(978000000000) + uint64(i*7+13)
		isbn13 := prefix12*10 + uint64(isbn13CheckDigit(prefix12))
		works[i] = WorkRecord{
			OLWorkNum:        wNum,
			Title:            fmt.Sprintf("Chronicle %04d volume", i),
			Authors:          []string{fmt.Sprintf("Author%04d Writer", i)},
			FirstPublishYear: int16(1900 + i%120),
			SeedPopularity:   uint16(i % 500),
			Description:      fmt.Sprintf("Detailed description for work %d with searchable metadata.", i),
			Editions: []EditionRecord{
				{
					OLEditionNum: edNum,
					ISBN13:       isbn13,
					Format:       FormatPrint,
					Pages:        uint32(100 + i),
					PublishYear:  int16(1950 + i%75),
					Language:     "eng",
				},
			},
		}
	}

	// Force tiny external-sort chunks (32 entries) so every index spills dozens of runs.
	spillPath := filepath.Join(dir, "spill.bin")
	stats, err := Build(spillPath, works, WriterOptions{
		SortChunkEntries: 32,
		MaxTermPostings:  64,
		BlockTargetBytes: 2048,
		TempDir:          dir,
	})
	if err != nil {
		t.Fatalf("Build(spill): %v", err)
	}
	if stats.WorksIndexPages < 5 || stats.ISBNIndexPages < 4 || stats.EditionIndexPages < 2 || stats.ColdVocabPages < 2 {
		t.Fatalf("expected multi-page indexes, got w=%d i=%d e=%d v=%d",
			stats.WorksIndexPages, stats.ISBNIndexPages, stats.EditionIndexPages, stats.ColdVocabPages)
	}

	// Ensure no leftover temp run files exist.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "spill.bin" {
		t.Fatalf("unexpected leftover temp files: %v", entries)
	}

	if _, err := Verify(spillPath); err != nil {
		t.Fatalf("Verify(spill): %v", err)
	}

	r, err := Open(spillPath)
	if err != nil {
		t.Fatalf("Open(spill): %v", err)
	}
	defer func() { _ = r.Close() }()

	// Verify every single work, ISBN, and edition (hits first, last, and exact page boundaries).
	for i, w := range works {
		got, ok, err := r.LookupWork(w.OLWorkNum)
		if err != nil || !ok || got.Title != w.Title {
			t.Fatalf("LookupWork(%d) failed at i=%d: ok=%v err=%v", w.OLWorkNum, i, ok, err)
		}
		gw, ge, ok, err := r.ResolveISBN13(w.Editions[0].ISBN13)
		if err != nil || !ok || gw != w.OLWorkNum || ge != w.Editions[0].OLEditionNum {
			t.Fatalf("ResolveISBN13(%d) at i=%d = (%d,%d,%v,%v)", w.Editions[0].ISBN13, i, gw, ge, ok, err)
		}
		ew, ok, err := r.ResolveEdition(w.Editions[0].OLEditionNum)
		if err != nil || !ok || ew != w.OLWorkNum {
			t.Fatalf("ResolveEdition(%d) at i=%d = (%d,%v,%v)", w.Editions[0].OLEditionNum, i, ew, ok, err)
		}
	}

	// Verify keys strictly between pages, below min, and above max return not found.
	for _, miss := range []uint32{5, uint32(worksPerPage*10 + 1), uint32((n + 5) * 10)} {
		if _, ok, err := r.LookupWork(miss); err != nil || ok {
			t.Errorf("LookupWork(miss=%d) = (%v, %v)", miss, ok, err)
		}
	}

	// Verify truncated high-DF term ("volume") still lets exact rare token ("author0001") win cleanly.
	hits, err := r.SearchColdHits("author0001 volume", 5)
	if err != nil {
		t.Fatalf("SearchColdHits(truncated+exact): %v", err)
	}
	if len(hits) != 1 || hits[0].OLWorkNum != works[1].OLWorkNum {
		t.Fatalf("SearchColdHits(author0001 volume) = %+v, want [OL%dW]", hits, works[1].OLWorkNum)
	}
}

func TestCorruptionDetection(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "clean.bin")
	stats, err := Build(base, sampleWorks(), WriterOptions{BlockTargetBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		mutate    func(b []byte) []byte
		verifyErr bool
		openErr   bool
	}{
		{
			name:      "header magic flip",
			mutate:    func(b []byte) []byte { b[0] ^= 0xFF; return b },
			verifyErr: true,
			openErr:   true,
		},
		{
			name:      "header crc flip",
			mutate:    func(b []byte) []byte { b[HeaderBytes-1] ^= 0x01; return b },
			verifyErr: true,
			openErr:   true,
		},
		{
			name:      "works block flip",
			mutate:    func(b []byte) []byte { b[stats.WorksData.Offset+16] ^= 0x04; return b },
			verifyErr: true,
			openErr:   false, // caught on LookupWork
		},
		{
			name:      "works index page flip",
			mutate:    func(b []byte) []byte { b[stats.WorksIndex.Offset+10] ^= 0x08; return b },
			verifyErr: true,
			openErr:   true, // caught immediately during loadFences CRC check
		},
		{
			name:      "truncated file",
			mutate:    func(b []byte) []byte { return b[:len(b)-100] },
			verifyErr: true,
			openErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := make([]byte, len(orig))
			copy(data, orig)
			data = tc.mutate(data)
			p := filepath.Join(dir, "corrupt.bin")
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(p); (err != nil) != tc.verifyErr {
				t.Errorf("Verify err = %v, wantErr=%v", err, tc.verifyErr)
			}
			r, err := Open(p)
			if (err != nil) != tc.openErr {
				t.Errorf("Open err = %v, wantErr=%v", err, tc.openErr)
			}
			if err == nil {
				_, _, lerr := r.LookupWork(25)
				if lerr == nil {
					t.Errorf("expected LookupWork to detect corruption")
				}
				_ = r.Close()
			}
		})
	}
}

func TestConcurrentReadsRace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.bin")
	works := sampleWorks()
	if _, err := Build(path, works, WriterOptions{BlockTargetBytes: 512}); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := range 32 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				w := works[(id+i)%len(works)]
				got, ok, err := r.LookupWork(w.OLWorkNum)
				if err != nil || !ok || got.Title != w.Title {
					errs <- fmt.Errorf("LookupWork(%d): ok=%v err=%v", w.OLWorkNum, ok, err)
					return
				}
				if w.Editions[0].ISBN13 != 0 {
					if _, _, ok, err := r.LookupISBN13(w.Editions[0].ISBN13); err != nil || !ok {
						errs <- fmt.Errorf("LookupISBN13: ok=%v err=%v", ok, err)
						return
					}
				}
				if _, ok, err := r.LookupEdition(w.Editions[0].OLEditionNum); err != nil || !ok {
					errs <- fmt.Errorf("LookupEdition: ok=%v err=%v", ok, err)
					return
				}
				if i%10 == 0 {
					if hits, err := r.SearchColdHits("dune", 5); err != nil || len(hits) == 0 {
						errs <- fmt.Errorf("SearchColdHits: len=%d err=%v", len(hits), err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestDuplicateEditionAndISBNConsistentWinner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dup.bin")
	isbn, ok := ParseISBN13("978-0-441-17271-9")
	if !ok {
		t.Fatal("failed to parse test ISBN")
	}
	works := []WorkRecord{
		{
			OLWorkNum:      10,
			Title:          "Less Popular Work",
			SeedPopularity: 50,
			Editions: []EditionRecord{
				{OLEditionNum: 555, ISBN13: isbn, Format: FormatPrint},
			},
		},
		{
			OLWorkNum:      20,
			Title:          "More Popular Work",
			SeedPopularity: 900,
			Editions: []EditionRecord{
				{OLEditionNum: 555, ISBN13: isbn, Format: FormatPrint},
			},
		},
	}
	if _, err := Build(path, works, WriterOptions{}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if _, err := Verify(path); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()

	edWork, ok, err := r.ResolveEdition(555)
	if err != nil || !ok {
		t.Fatalf("ResolveEdition(555): ok=%v err=%v", ok, err)
	}
	isbnWork, edNum, ok, err := r.ResolveISBN13(isbn)
	if err != nil || !ok {
		t.Fatalf("ResolveISBN13(%d): ok=%v err=%v", isbn, ok, err)
	}
	if edWork != 20 || isbnWork != 20 || edNum != 555 {
		t.Fatalf("ownership mismatch: ResolveEdition=%d ResolveISBN13=(%d, ed=%d), want work=20 ed=555", edWork, isbnWork, edNum)
	}
}

func TestOpenRejectsCorruptedFenceKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fence.bin")
	stats, err := Build(path, sampleWorks(), WriterOptions{BlockTargetBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a single byte in the first OLWorkNum on page 0 of WorksIndex.
	data[stats.WorksIndex.Offset+pageHeaderBytes] ^= 0x01
	corrupt := filepath.Join(dir, "fence-corrupt.bin")
	if err := os.WriteFile(corrupt, data, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Open(corrupt)
	if !errors.Is(err, ErrCorrupt) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("Open(corrupted fence key) err = %v, want ErrCorrupt", err)
	}
}

func TestOverlappingWritersUniqueTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shared.bin")

	w1, err := NewWriter(path, WriterOptions{})
	if err != nil {
		t.Fatalf("NewWriter w1: %v", err)
	}
	w2, err := NewWriter(path, WriterOptions{})
	if err != nil {
		_ = w1.Abort()
		t.Fatalf("NewWriter w2: %v", err)
	}
	if w1.tmpPath == w2.tmpPath {
		_ = w1.Abort()
		_ = w2.Abort()
		t.Fatalf("expected distinct temp paths, both got %q", w1.tmpPath)
	}

	if err := w1.AddWork(WorkRecord{OLWorkNum: 1, Title: "Build One"}); err != nil {
		_ = w1.Abort()
		_ = w2.Abort()
		t.Fatal(err)
	}
	if err := w2.AddWork(WorkRecord{OLWorkNum: 2, Title: "Build Two"}); err != nil {
		_ = w1.Abort()
		_ = w2.Abort()
		t.Fatal(err)
	}

	// w1 finishes and renames while w2 is still open and writes more data.
	if _, err := w1.Close(); err != nil {
		_ = w2.Abort()
		t.Fatalf("w1.Close: %v", err)
	}
	if err := w2.AddWork(WorkRecord{OLWorkNum: 3, Title: "Build Two Continued"}); err != nil {
		_ = w2.Abort()
		t.Fatal(err)
	}
	if _, err := w2.Close(); err != nil {
		t.Fatalf("w2.Close: %v", err)
	}

	if _, err := Verify(path); err != nil {
		t.Fatalf("Verify after overlapping writes: %v", err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open after overlapping writes: %v", err)
	}
	defer func() { _ = r.Close() }()
	if r.Stats().WorkCount != 2 {
		t.Fatalf("WorkCount = %d, want 2 (from w2)", r.Stats().WorkCount)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "shared.bin" {
		t.Fatalf("leftover temp files: %v", entries)
	}
}

func TestISBN10OnlyEditionIndexed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "isbn10.bin")
	works := []WorkRecord{
		{
			OLWorkNum:      77,
			Title:          "Dune ISBN10 Only",
			SeedPopularity: 100,
			Editions: []EditionRecord{
				{
					OLEditionNum: 7701,
					ISBN10:       "0441172717",
					ISBN13:       0,
					Format:       FormatPrint,
				},
			},
		},
	}
	stats, err := Build(path, works, WriterOptions{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	// Caller slice must not be mutated.
	if works[0].Editions[0].ISBN13 != 0 {
		t.Fatalf("Build mutated caller EditionRecord.ISBN13 to %d", works[0].Editions[0].ISBN13)
	}
	if stats.ISBNCount != 1 {
		t.Fatalf("ISBNCount = %d, want 1", stats.ISBNCount)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()

	const wantISBN13 uint64 = 9780441172719
	wn, en, ok, err := r.ResolveISBN13(wantISBN13)
	if err != nil || !ok || wn != 77 || en != 7701 {
		t.Fatalf("ResolveISBN13(%d) = (%d, %d, %v, %v), want (77, 7701, true, nil)", wantISBN13, wn, en, ok, err)
	}
	rec, foundEd, ok, err := r.LookupISBN13(wantISBN13)
	if err != nil || !ok || rec.OLWorkNum != 77 || foundEd != 7701 || rec.Editions[0].ISBN13 != wantISBN13 {
		t.Fatalf("LookupISBN13(%d) unexpected result: work=%+v ed=%d ok=%v err=%v", wantISBN13, rec, foundEd, ok, err)
	}
}

func TestWorkBlockCountPersistedOnOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "blocks.bin")
	built, err := Build(path, sampleWorks(), WriterOptions{BlockTargetBytes: 256})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if built.WorkBlockCount < 2 {
		t.Fatalf("expected multiple work blocks, got %d", built.WorkBlockCount)
	}
	verified, err := Verify(path)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.WorkBlockCount != built.WorkBlockCount {
		t.Fatalf("Verify WorkBlockCount = %d, want %d", verified.WorkBlockCount, built.WorkBlockCount)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()
	if r.Stats().WorkBlockCount != built.WorkBlockCount {
		t.Fatalf("Reader.Stats().WorkBlockCount = %d, want %d", r.Stats().WorkBlockCount, built.WorkBlockCount)
	}
}

func buildBenchArchive(b *testing.B, n int) (*Reader, []WorkRecord) {
	b.Helper()
	dir := b.TempDir()
	path := filepath.Join(dir, "bench.bin")
	works := make([]WorkRecord, n)
	for i := range n {
		prefix12 := uint64(978000000000) + uint64(i*7+1)
		isbn13 := prefix12*10 + uint64(isbn13CheckDigit(prefix12))
		works[i] = WorkRecord{
			OLWorkNum:        uint32((i + 1) * 3),
			Title:            fmt.Sprintf("Benchmark Novel %d Edition", i),
			Authors:          []string{fmt.Sprintf("BenchAuthor%d", i%1000)},
			FirstPublishYear: int16(1950 + i%75),
			SeedPopularity:   uint16(i % 1000),
			Description:      "A synthetic benchmark work record representing an Open Library entry with modest metadata.",
			Subjects:         []string{"Fiction", "Benchmark"},
			Editions: []EditionRecord{
				{
					OLEditionNum: uint32(10000 + i),
					ISBN13:       isbn13,
					Format:       FormatPrint,
					Pages:        320,
					PublishYear:  2020,
					Language:     "eng",
				},
			},
		}
	}
	if _, err := Build(path, works, WriterOptions{}); err != nil {
		b.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = r.Close() })
	return r, works
}

func BenchmarkLookupWork(b *testing.B) {
	r, works := buildBenchArchive(b, 5000)
	b.ResetTimer()
	for i := range b.N {
		if _, ok, err := r.LookupWork(works[i%len(works)].OLWorkNum); err != nil || !ok {
			b.Fatalf("LookupWork failed: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkLookupISBN13(b *testing.B) {
	r, works := buildBenchArchive(b, 5000)
	b.ResetTimer()
	for i := range b.N {
		if _, _, ok, err := r.LookupISBN13(works[i%len(works)].Editions[0].ISBN13); err != nil || !ok {
			b.Fatalf("LookupISBN13 failed: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkSearchCold(b *testing.B) {
	r, _ := buildBenchArchive(b, 5000)
	b.ResetTimer()
	for i := range b.N {
		q := fmt.Sprintf("benchauthor%d novel", i%1000)
		if _, err := r.SearchCold(q, 10); err != nil {
			b.Fatalf("SearchCold failed: %v", err)
		}
	}
}
