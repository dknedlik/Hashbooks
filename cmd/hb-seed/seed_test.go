package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func writeGzipLines(t *testing.T, path string, lines []string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	for _, line := range lines {
		if _, err := gw.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEndPipeline(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	ratingsPath := filepath.Join(dir, "ratings.txt.gz")
	readingLogPath := filepath.Join(dir, "reading-log.txt.gz")
	outArchive := filepath.Join(dir, "ol-archive.bin")
	outL1 := filepath.Join(dir, "l1")

	writeGzipLines(t, authorsPath, []string{
		"/type/author\t/authors/OL10A\t1\t2024-01-01\t{\"name\": \"Frank Herbert\"}",
		"/type/author\t/authors/OL20A\t1\t2024-01-01\t{\"name\": \"Homer\"}",
		"/type/author\t/authors/OL30A\t1\t2024-01-01\t{\"name\": \"J.R.R. Tolkien\"}",
		"/type/author\t/authors/OL40A\t1\t2024-01-01\t{\"name\": \"Obscure Writer\"}",
	})

	// Use work IDs spanning all 4 buckets when bucketWorkSpan = 1000.
	writeGzipLines(t, worksPath, []string{
		// Work 100: Dune — highest demand, string description, series array.
		`/type/work	/works/OL100W	2	2024-01-01	{"title":"Dune","subtitle":"Desert Planet","authors":[{"author":{"key":"/authors/OL10A"}}],"first_publish_date":"August 1965","covers":[-1,12345],"description":"Set on Arrakis.","subjects":["Science fiction","Arrakis"],"series":["Dune Chronicles"]}`,
		// Duplicate older revision of OL100W — must be ignored in favor of rev 2.
		`/type/work	/works/OL100W	1	2023-01-01	{"title":"Dune Old Rev","authors":[{"author":{"key":"/authors/OL10A"}}]}`,
		// Work 400: The Odyssey — BCE date, object description.
		`/type/work	/works/OL400W	1	2024-01-01	{"title":"The Odyssey","authors":[{"key":"/authors/OL20A"}],"first_publish_date":"c. 750 BCE","covers":[22222],"description":{"type":"/type/text","value":"Epic poem of Odysseus."},"subjects":["Classics","Epic poetry"]}`,
		// Work 750: The Hobbit — valid edition with ISBN-10 only.
		`/type/work	/works/OL750W	1	2024-01-01	{"title":"The Hobbit","authors":[{"author":{"key":"/authors/OL30A"}}],"first_publish_date":"1937","description":"There and back again.","subjects":["Fantasy"]}`,
		// Work 1200: No reliable edition (only bad ISBN checksum and no cover/pages) -> L1 work has 0 editions.
		`/type/work	/works/OL1200W	1	2024-01-01	{"title":"Rare Monograph","authors":[{"author":{"key":"/authors/OL40A"}}],"first_publish_date":"1988"}`,
		// Work 1300: No author -> excluded from L1, still present in L2 archive!
		`/type/work	/works/OL1300W	1	2024-01-01	{"title":"Anonymous Broadside","first_publish_date":"1812"}`,
		// Invalid empty title -> skipped everywhere.
		`/type/work	/works/OL1400W	1	2024-01-01	{"title":"   ","authors":[{"key":"/authors/OL40A"}]}`,
	})

	writeGzipLines(t, editionsPath, []string{
		// Best edition for Dune: valid ISBN-13 + cover + pages + eng + print.
		`/type/edition	/books/OL1001M	1	2024-01-01	{"title":"Dune","works":[{"key":"/works/OL100W"}],"isbn_13":["978-0-441-17271-9"],"isbn_10":["0-441-17271-7"],"physical_format":"Paperback","number_of_pages":688,"publish_date":"1990","publishers":["Ace"],"languages":[{"key":"/languages/eng"}],"covers":[99901],"contributors":[{"name":"John Schoenherr","role":"illustrator"}]}`,
		// Audio edition for Dune: abridged detection & pages suppressed.
		`/type/edition	/books/OL1002M	1	2024-01-01	{"title":"Dune (Abridged) [sound recording]","works":[{"key":"/works/OL100W"}],"physical_format":"Audiobook, abridged","number_of_pages":500,"publish_date":"2007","languages":[{"key":"/languages/eng"}]}`,
		// Odyssey ebook edition.
		`/type/edition	/books/OL2001M	1	2024-01-01	{"title":"The Odyssey","works":[{"key":"/works/OL400W"}],"isbn_13":["9780140268867"],"physical_format":"Ebook","number_of_pages":541,"publish_date":"1997","publishers":["Penguin"],"languages":[{"key":"/languages/eng"}],"covers":[88801]}`,
		// The Hobbit: ISBN-10 only (must derive canonical ISBN-13 9780547928227).
		`/type/edition	/books/OL3001M	1	2024-01-01	{"title":"The Hobbit","works":[{"key":"/works/OL750W"}],"isbn_10":["054792822X"],"physical_format":"Hardcover","number_of_pages":300,"publish_date":"2012","languages":[{"key":"/languages/eng"}],"covers":[77701]}`,
		// Rare Monograph: invalid ISBN checksum & absurd page count -> unreliable for L1.
		`/type/edition	/books/OL4001M	1	2024-01-01	{"title":"Rare Monograph","works":[{"key":"/works/OL1200W"}],"isbn_13":["9780441172710"],"isbn_10":["0441172710"],"number_of_pages":999999}`,
		// Unlinked edition (no works field) -> skipped.
		`/type/edition	/books/OL5001M	1	2024-01-01	{"title":"Orphan Book","isbn_13":["9780306406157"]}`,
	})

	// Give Dune the most demand, Hobbit second, Odyssey third, Rare Monograph fourth.
	var ratingLines []string
	var logLines []string
	for range 10 {
		logLines = append(logLines, "/works/OL100W\t/books/OL1001M\tAlready Read\t2024-01-01")
	}
	for range 5 {
		ratingLines = append(ratingLines, "/works/OL100W\t/books/OL1001M\t5\t2024-01-01")
	}
	for range 4 {
		logLines = append(logLines, "/works/OL750W\t/books/OL3001M\tCurrently Reading\t2024-01-01")
	}
	for range 2 {
		ratingLines = append(ratingLines, "/works/OL400W\t/books/OL2001M\t4\t2024-01-01")
	}
	writeGzipLines(t, ratingsPath, ratingLines)
	writeGzipLines(t, readingLogPath, logLines)

	cfg := Config{
		AuthorsPath:    authorsPath,
		WorksPath:      worksPath,
		EditionsPath:   editionsPath,
		RatingsPath:    ratingsPath,
		ReadingLogPath: readingLogPath,
		OutArchive:     outArchive,
		OutL1Dir:       outL1,
		L1MaxWorks:     10,
		Buckets:        4,
		Progress:       0,
		bucketWorkSpan: 1000,
	}

	manifest, err := run(cfg)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if manifest.ParseStats.DuplicateWorks != 1 {
		t.Fatalf("expected 1 duplicate work, got %d", manifest.ParseStats.DuplicateWorks)
	}
	if manifest.ParseStats.UnlinkedEditions != 1 {
		t.Fatalf("expected 1 unlinked edition, got %d", manifest.ParseStats.UnlinkedEditions)
	}
	if manifest.ParseStats.InvalidISBNs < 2 {
		t.Fatalf("expected >= 2 invalid ISBNs, got %d", manifest.ParseStats.InvalidISBNs)
	}

	// Verify L2 archive integrity and lookups.
	if _, err := olarchive.Verify(outArchive); err != nil {
		t.Fatalf("olarchive.Verify: %v", err)
	}
	ar, err := olarchive.Open(outArchive)
	if err != nil {
		t.Fatalf("olarchive.Open: %v", err)
	}
	defer func() { _ = ar.Close() }()

	if ar.Header().WorkCount != 5 {
		t.Fatalf("archive WorkCount = %d, want 5", ar.Header().WorkCount)
	}
	dune, ok, err := ar.LookupWork(100)
	if err != nil || !ok {
		t.Fatalf("LookupWork(100): ok=%v err=%v", ok, err)
	}
	if dune.Title != "Dune" || dune.FirstPublishYear != 1965 || dune.CoverID != 12345 || dune.Description != "Set on Arrakis." || dune.SeriesName != "Dune Chronicles" {
		t.Fatalf("unexpected Dune record: %+v", dune)
	}
	if len(dune.Authors) != 1 || dune.Authors[0] != "Frank Herbert" {
		t.Fatalf("unexpected Dune authors: %+v", dune.Authors)
	}
	if len(dune.Editions) != 2 {
		t.Fatalf("expected 2 Dune editions, got %d", len(dune.Editions))
	}
	if !dune.Editions[1].Abridged || dune.Editions[1].Format != olarchive.FormatAudiobook || dune.Editions[1].Pages != 0 {
		t.Fatalf("unexpected Dune audio edition: %+v", dune.Editions[1])
	}

	odyssey, ok, err := ar.LookupWork(400)
	if err != nil || !ok || odyssey.FirstPublishYear != -750 || odyssey.Description != "Epic poem of Odysseus." {
		t.Fatalf("unexpected Odyssey record: ok=%v err=%v %+v", ok, err, odyssey)
	}

	// ISBN-13 and ISBN-10-derived-to-ISBN-13 lookups.
	duneISBN, ok := olarchive.ParseISBN13("9780441172719")
	if !ok {
		t.Fatal("ParseISBN13 failed")
	}
	wByISBN, edNum, ok, err := ar.LookupISBN13(duneISBN)
	if err != nil || !ok || wByISBN.OLWorkNum != 100 || edNum != 1001 {
		t.Fatalf("LookupISBN13(Dune): ok=%v err=%v work=%d ed=%d", ok, err, wByISBN.OLWorkNum, edNum)
	}
	hobbitISBN, ok := olarchive.ParseISBN13("054792822X")
	if !ok {
		t.Fatal("ParseISBN13(Hobbit ISBN-10) failed")
	}
	wByISBN10, edNum10, ok, err := ar.LookupISBN13(hobbitISBN)
	if err != nil || !ok || wByISBN10.OLWorkNum != 750 || edNum10 != 3001 {
		t.Fatalf("LookupISBN13(Hobbit): ok=%v err=%v work=%d ed=%d", ok, err, wByISBN10.OLWorkNum, edNum10)
	}
	// Edition ID lookup.
	wByEd, ok, err := ar.LookupEdition(2001)
	if err != nil || !ok || wByEd.OLWorkNum != 400 {
		t.Fatalf("LookupEdition(2001): ok=%v err=%v %+v", ok, err, wByEd)
	}
	// Cold search finds authorless work excluded from L1.
	coldHits, err := ar.SearchColdHits("anonymous broadside", 5)
	if err != nil || len(coldHits) == 0 || coldHits[0].OLWorkNum != 1300 {
		t.Fatalf("SearchColdHits(anonymous broadside) = %+v, err=%v", coldHits, err)
	}

	// Verify L1 snapshot via VerifyBackup + Open.
	if _, err := store.VerifyBackup(outL1); err != nil {
		t.Fatalf("store.VerifyBackup(L1): %v", err)
	}
	s, err := store.Open(outL1, store.Options{})
	if err != nil {
		t.Fatalf("store.Open(L1): %v", err)
	}
	defer func() { _ = s.Close() }()

	// Must have 4 eligible works (anonymous broadside excluded from L1).
	// WorkIDs must be assigned in strictly descending SeedPopularity order.
	w1, ok := s.GetWork(1)
	if !ok || w1.Key != "/works/OL100W" || w1.Title != "Dune" {
		t.Fatalf("expected work 1 = Dune, got ok=%v %+v", ok, w1)
	}
	if w1.GenreThemes&model.GenreSciFi == 0 {
		t.Fatalf("expected Dune GenreThemes to include GenreSciFi, got %v", w1.GenreThemes)
	}
	w2, ok := s.GetWork(2)
	if !ok || w2.Key != "/works/OL750W" || w2.Title != "The Hobbit" {
		t.Fatalf("expected work 2 = The Hobbit, got ok=%v %+v", ok, w2)
	}
	w3, ok := s.GetWork(3)
	if !ok || w3.Key != "/works/OL400W" || w3.Title != "The Odyssey" {
		t.Fatalf("expected work 3 = The Odyssey, got ok=%v %+v", ok, w3)
	}
	w4, ok := s.GetWork(4)
	if !ok || w4.Key != "/works/OL1200W" || w4.Title != "Rare Monograph" {
		t.Fatalf("expected work 4 = Rare Monograph, got ok=%v %+v", ok, w4)
	}
	if _, ok := s.GetWork(5); ok {
		t.Fatalf("expected only 4 L1 works")
	}
	if w1.SeedPopularity < w2.SeedPopularity || w2.SeedPopularity < w3.SeedPopularity || w3.SeedPopularity < w4.SeedPopularity {
		t.Fatalf("WorkIDs not ordered by descending SeedPopularity: %d, %d, %d, %d",
			w1.SeedPopularity, w2.SeedPopularity, w3.SeedPopularity, w4.SeedPopularity)
	}

	// Sparse WorkMeta: descriptions/subjects must NOT be bulk-loaded into L1.
	for id := uint32(1); id <= 4; id++ {
		if _, hasMeta := s.GetWorkMeta(id); hasMeta {
			t.Fatalf("expected no bulk WorkMeta for L1 work %d", id)
		}
	}

	// Canonical editions: 1 for Dune/Hobbit/Odyssey, 0 for Rare Monograph.
	if eds := s.ListEditions(1); len(eds) != 1 || eds[0].OpenLibraryKey != "/books/OL1001M" || eds[0].ISBN13 != "9780441172719" {
		t.Fatalf("unexpected L1 Dune editions: %+v", eds)
	}
	if eds := s.ListEditions(2); len(eds) != 1 || eds[0].OpenLibraryKey != "/books/OL3001M" || eds[0].ISBN13 != "9780547928227" || eds[0].ISBN10 != "054792822X" {
		t.Fatalf("unexpected L1 Hobbit editions: %+v", eds)
	}
	if eds := s.ListEditions(3); len(eds) != 1 || eds[0].OpenLibraryKey != "/books/OL2001M" {
		t.Fatalf("unexpected L1 Odyssey editions: %+v", eds)
	}
	if eds := s.ListEditions(4); len(eds) != 0 {
		t.Fatalf("expected 0 editions for Rare Monograph, got %+v", eds)
	}

	// Verify seed-manifest.json exists and decodes cleanly.
	manifestBytes, err := os.ReadFile(filepath.Join(outL1, "seed-manifest.json"))
	if err != nil {
		t.Fatalf("read seed-manifest.json: %v", err)
	}
	var decoded Manifest
	if err := json.Unmarshal(manifestBytes, &decoded); err != nil {
		t.Fatalf("decode seed-manifest.json: %v", err)
	}
	if decoded.L1 == nil || decoded.L1.Works != 4 || decoded.L1.Editions != 3 || decoded.L1.WorksWithoutEdition != 1 {
		t.Fatalf("unexpected manifest L1 stats: %+v", decoded.L1)
	}
	if decoded.Archive == nil || !decoded.Archive.Verified || decoded.Archive.Works != 5 {
		t.Fatalf("unexpected manifest Archive stats: %+v", decoded.Archive)
	}

	// Running again into the populated L1 directory must fail immediately.
	if _, err := run(cfg); err == nil || !strings.Contains(err.Error(), "populated L1 directory") {
		t.Fatalf("expected error refusing populated L1 directory, got %v", err)
	}
}

func TestTempDirIsolation(t *testing.T) {
	dir := t.TempDir()
	sharedTemp := filepath.Join(dir, "shared-tmp")
	keepPath := filepath.Join(sharedTemp, "buckets", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(keepPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepPath, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	writeGzipLines(t, authorsPath, []string{
		"/type/author\t/authors/OL1A\t1\t2024-01-01\t{\"name\":\"Author One\"}",
	})
	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL1W	1	2024-01-01	{"title":"Isolated Book","authors":[{"author":{"key":"/authors/OL1A"}}]}`,
	})
	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL1M	1	2024-01-01	{"title":"Isolated Book","works":[{"key":"/works/OL1W"}],"isbn_13":["9780441172719"]}`,
	})

	if _, err := run(Config{
		AuthorsPath:  authorsPath,
		WorksPath:    worksPath,
		EditionsPath: editionsPath,
		OutArchive:   filepath.Join(dir, "ol-archive.bin"),
		TempDir:      sharedTemp,
		Buckets:      2,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	got, err := os.ReadFile(keepPath)
	if err != nil {
		t.Fatalf("expected pre-existing keep.txt to remain intact: %v", err)
	}
	if string(got) != "precious" {
		t.Fatalf("keep.txt content changed: %q", string(got))
	}
}

func TestEmptyOrSwappedBuildPreservesExistingArchive(t *testing.T) {
	dir := t.TempDir()
	outArchive := filepath.Join(dir, "ol-archive.bin")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL1W	1	2024-01-01	{"title":"Valid Work","authors":[{"name":"Author"}]}`,
	})
	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL1M	1	2024-01-01	{"title":"Valid Ed","works":[{"key":"/works/OL1W"}],"isbn_13":["9780441172719"]}`,
	})

	if _, err := run(Config{
		WorksPath:    worksPath,
		EditionsPath: editionsPath,
		OutArchive:   outArchive,
		Buckets:      2,
	}); err != nil {
		t.Fatalf("initial run: %v", err)
	}
	originalBytes, err := os.ReadFile(outArchive)
	if err != nil {
		t.Fatal(err)
	}

	// Swapped works/editions flags yield 0 works and must fail without overwriting outArchive.
	if _, err := run(Config{
		WorksPath:    editionsPath,
		EditionsPath: worksPath,
		OutArchive:   outArchive,
		Buckets:      2,
	}); err == nil {
		t.Fatal("expected error when archive would have 0 works")
	}

	afterBytes, err := os.ReadFile(outArchive)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalBytes, afterBytes) {
		t.Fatal("existing ol-archive.bin was modified after failed 0-work build")
	}
}

func TestISBN10AndISBN13Equivalence(t *testing.T) {
	// Mismatched ISBN-10 must be rejected when a valid ISBN-13 is present.
	ed, ok, bad := parseOLEditionJSON("/books/OL1M", []byte(`{
		"title":"Mismatch Test",
		"works":[{"key":"/works/OL1W"}],
		"isbn_13":["9780441172719"],
		"isbn_10":["054792822X"]
	}`))
	if !ok {
		t.Fatal("expected edition to parse")
	}
	if ed.rec.ISBN13 != 9780441172719 {
		t.Fatalf("unexpected ISBN13: %d", ed.rec.ISBN13)
	}
	if ed.rec.ISBN10 != "" {
		t.Fatalf("expected mismatched ISBN10 to be dropped, got %q", ed.rec.ISBN10)
	}
	if bad != 1 {
		t.Fatalf("expected 1 invalid/mismatched ISBN count, got %d", bad)
	}

	// Matching ISBN-10 alongside a mismatched one should keep only the matching one.
	ed2, ok, _ := parseOLEditionJSON("/books/OL2M", []byte(`{
		"title":"Match Test",
		"works":[{"key":"/works/OL1W"}],
		"isbn_13":["9780441172719"],
		"isbn_10":["054792822X", "0441172717"]
	}`))
	if !ok || ed2.rec.ISBN10 != "0441172717" {
		t.Fatalf("expected matching ISBN10 0441172717, got ok=%v isbn10=%q", ok, ed2.rec.ISBN10)
	}
}

func TestAuthorlessBuildRefusesEmptyL1(t *testing.T) {
	dir := t.TempDir()
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	outL1 := filepath.Join(dir, "l1")

	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL1W	1	2024-01-01	{"title":"Ref Author Book","authors":[{"author":{"key":"/authors/OL99A"}}]}`,
	})
	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL1M	1	2024-01-01	{"title":"Ref Author Book","works":[{"key":"/works/OL1W"}],"isbn_13":["9780441172719"]}`,
	})

	_, err := run(Config{
		WorksPath:    worksPath,
		EditionsPath: editionsPath,
		OutL1Dir:     outL1,
		L1MaxWorks:   10,
		Buckets:      2,
	})
	if err == nil || !strings.Contains(err.Error(), "-authors") {
		t.Fatalf("expected error mentioning -authors for 0 eligible L1 works, got %v", err)
	}
	for _, name := range []string{"snapshot.bin", "wal.log"} {
		if _, statErr := os.Stat(filepath.Join(outL1, name)); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s not to be created on failed L1 build, statErr=%v", name, statErr)
		}
	}
}

func TestMedianPages(t *testing.T) {
	if got := medianPages([]olarchive.EditionRecord{
		{Pages: 200, Format: olarchive.FormatPrint},
		{Pages: 600, Format: olarchive.FormatPrint},
		{Pages: 999, Format: olarchive.FormatAudiobook},
	}); got != 400 {
		t.Fatalf("medianPages([200,600,audio:999]) = %d, want 400", got)
	}
	if got := medianPages([]olarchive.EditionRecord{
		{Pages: 100},
		{Pages: 300},
		{Pages: 900},
	}); got != 300 {
		t.Fatalf("medianPages([100,300,900]) = %d, want 300", got)
	}
	if got := medianPages(nil); got != 0 {
		t.Fatalf("medianPages(nil) = %d, want 0", got)
	}
}

func TestDuplicateISBNOwnershipMatchesArchive(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	logsPath := filepath.Join(dir, "reading-log.txt.gz")
	outArchive := filepath.Join(dir, "ol-archive.bin")
	outL1 := filepath.Join(dir, "l1")

	writeGzipLines(t, authorsPath, []string{
		"/type/author\t/authors/OL1A\t1\t2024-01-01\t{\"name\":\"Popular Author\"}",
		"/type/author\t/authors/OL2A\t1\t2024-01-01\t{\"name\":\"Minor Author\"}",
	})
	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL100W	1	2024-01-01	{"title":"Popular Book","authors":[{"author":{"key":"/authors/OL1A"}}]}`,
		`/type/work	/works/OL200W	1	2024-01-01	{"title":"Minor Book","authors":[{"author":{"key":"/authors/OL2A"}}]}`,
	})
	// Popular Book has canonical edition OL1001M (ISBN 9780547928227 + cover + pages)
	// AND a secondary edition OL1002M carrying shared ISBN 9780441172719.
	// Minor Book's only edition OL2001M also carries shared ISBN 9780441172719.
	// The archive assigns 9780441172719 to Popular Book (higher SeedPopularity),
	// so L1 must NOT attach 9780441172719 to Minor Book.
	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL1001M	1	2024-01-01	{"title":"Popular Book","works":[{"key":"/works/OL100W"}],"isbn_13":["9780547928227"],"physical_format":"Hardcover","number_of_pages":400,"languages":[{"key":"/languages/eng"}],"covers":[101]}`,
		`/type/edition	/books/OL1002M	1	2024-01-01	{"title":"Popular Book","works":[{"key":"/works/OL100W"}],"isbn_13":["9780441172719"]}`,
		`/type/edition	/books/OL2001M	1	2024-01-01	{"title":"Minor Book","works":[{"key":"/works/OL200W"}],"isbn_13":["9780441172719"],"physical_format":"Paperback","number_of_pages":200,"languages":[{"key":"/languages/eng"}],"covers":[202]}`,
	})
	var logs []string
	for range 20 {
		logs = append(logs, "/works/OL100W\t/books/OL1001M\tAlready Read\t2024-01-01")
	}
	writeGzipLines(t, logsPath, logs)

	manifest, err := run(Config{
		AuthorsPath:    authorsPath,
		WorksPath:      worksPath,
		EditionsPath:   editionsPath,
		ReadingLogPath: logsPath,
		OutArchive:     outArchive,
		OutL1Dir:       outL1,
		L1MaxWorks:     10,
		Buckets:        2,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if manifest.ParseStats.L1SkippedDupEdition != 1 {
		t.Fatalf("expected 1 skipped conflicting L1 edition, got %d", manifest.ParseStats.L1SkippedDupEdition)
	}

	ar, err := olarchive.Open(outArchive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ar.Close() }()
	owner, _, ok, err := ar.ResolveISBN13(9780441172719)
	if err != nil || !ok || owner != 100 {
		t.Fatalf("expected archive to assign shared ISBN to OL100W, got owner=%d ok=%v err=%v", owner, ok, err)
	}

	s, err := store.Open(outL1, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	minor, ok := s.FindWorkByKey("/works/OL200W")
	if !ok {
		t.Fatal("expected Minor Book in L1")
	}
	if eds := s.ListEditions(minor.ID); len(eds) != 0 {
		t.Fatalf("expected Minor Book to have 0 editions due to archive ISBN conflict, got %+v", eds)
	}
	if ed, found := s.FindEditionByISBN("9780441172719"); found {
		t.Fatalf("shared ISBN must not be seeded onto Minor Book, got %+v", ed)
	}
}

func TestParallelWorkersDeterminism(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	ratingsPath := filepath.Join(dir, "ratings.txt.gz")
	logsPath := filepath.Join(dir, "reading-log.txt.gz")

	const numAuthors = 40
	var authorLines []string
	for i := 1; i <= numAuthors; i++ {
		authorLines = append(authorLines, fmt.Sprintf(`/type/author	/authors/OL%dA	1	2024-01-01	{"name":"Author %02d"}`, i, i))
	}
	writeGzipLines(t, authorsPath, authorLines)

	// 2,400 works (plus duplicate older revisions) spanning 8 buckets to trigger
	// multiple pooled line batches and concurrent per-bucket flushes.
	const numWorks = 2400
	var workLines []string
	for i := 1; i <= numWorks; i++ {
		a1 := (i % numAuthors) + 1
		a2 := ((i + 7) % numAuthors) + 1
		desc := fmt.Sprintf(`"Description for work %d."`, i)
		if i%2 == 0 {
			desc = fmt.Sprintf(`{"type":"/type/text","value":"Object description for work %d."}`, i)
		}
		series := fmt.Sprintf(`"Series %d"`, i%20)
		if i%3 == 0 {
			series = fmt.Sprintf(`["Series %d"]`, i%20)
		}
		subj := `["Science fiction","Adventure"]`
		switch i % 4 {
		case 0:
			subj = `["History","Biography"]`
		case 1:
			subj = `["Fantasy","Magic"]`
		}
		year := fmt.Sprintf(`"August %d"`, 1900+(i%125))
		if i%10 == 0 {
			year = `"c. 450 BCE"`
		}
		workLines = append(workLines, fmt.Sprintf(
			`/type/work	/works/OL%dW	2	2024-01-01	{"title":"Work Title %04d","subtitle":"Sub %d","authors":[{"author":{"key":"/authors/OL%dA"}},{"key":"/authors/OL%dA"}],"first_publish_date":%s,"covers":[%d],"description":%s,"subjects":%s,"series":%s}`,
			i, i, i, a1, a2, year, 10000+i, desc, subj, series,
		))
		// Every 15th work gets a stale rev 1 duplicate.
		if i%15 == 0 {
			workLines = append(workLines, fmt.Sprintf(
				`/type/work	/works/OL%dW	1	2023-01-01	{"title":"Stale Work %04d","authors":[{"key":"/authors/OL%dA"}]}`,
				i, i, a1,
			))
		}
		// Every 50th work gets a same-rev duplicate with different title to test tie-breaking.
		if i%50 == 0 {
			workLines = append(workLines, fmt.Sprintf(
				`/type/work	/works/OL%dW	2	2024-01-01	{"title":"Work Title %04d Alt","authors":[{"key":"/authors/OL%dA"}]}`,
				i, i, a1,
			))
		}
	}
	writeGzipLines(t, worksPath, workLines)

	// Generate ~4,800 editions in scrambled order (reverse per work + duplicates + unlinked).
	validISBN13 := []string{
		"9780441172719", "9780140268867", "9780547928227", "9780306406157",
	}
	var edLines []string
	var edNums []uint32
	for i := numWorks; i >= 1; i-- {
		for j := 2; j >= 1; j-- {
			edNum := uint32(i*10 + j)
			edNums = append(edNums, edNum)
			isbnField := ""
			if i%5 == 0 && j == 1 {
				isbnField = fmt.Sprintf(`"isbn_13":["%s"],`, validISBN13[i%len(validISBN13)])
			}
			format := "Paperback"
			if j == 2 {
				format = "Audiobook, abridged"
			}
			edLines = append(edLines, fmt.Sprintf(
				`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Edition %d","works":[{"key":"/works/OL%dW"}],%s"physical_format":"%s","number_of_pages":%d,"publish_date":"%d","publishers":["Pub %d"],"languages":[{"key":"/languages/eng"}],"covers":[%d],"contributors":[{"name":"Contrib %d","role":"illustrator"}]}`,
				edNum, edNum, i, isbnField, format, 150+(i%400), 1950+(i%75), i%12, 50000+edNum, i%10,
			))
			// Duplicate edition to exercise deterministic dedup across workers.
			if i%40 == 0 && j == 1 {
				edLines = append(edLines, fmt.Sprintf(
					`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Edition %d Dup","works":[{"key":"/works/OL%dW"}],"physical_format":"Hardcover","number_of_pages":200,"languages":[{"key":"/languages/eng"}]}`,
					edNum, edNum, i,
				))
			}
		}
		if i%100 == 0 {
			edLines = append(edLines, fmt.Sprintf(
				`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Orphan %d"}`,
				900000+i, i,
			))
		}
	}
	writeGzipLines(t, editionsPath, edLines)

	var ratingLines, logLines []string
	for i := 1; i <= numWorks; i += 3 {
		for range (i % 5) + 1 {
			logLines = append(logLines, fmt.Sprintf("/works/OL%dW\t/books/OL%dM\tAlready Read\t2024-01-01", i, i*10+1))
		}
		if i%2 == 0 {
			ratingLines = append(ratingLines, fmt.Sprintf("/works/OL%dW\t/books/OL%dM\t5\t2024-01-01", i, i*10+1))
		}
	}
	writeGzipLines(t, ratingsPath, ratingLines)
	writeGzipLines(t, logsPath, logLines)

	runWithWorkers := func(workers int) (Manifest, string, string) {
		sub := filepath.Join(dir, fmt.Sprintf("w%d", workers))
		archPath := filepath.Join(sub, "ol-archive.bin")
		l1Dir := filepath.Join(sub, "l1")
		m, err := run(Config{
			AuthorsPath:    authorsPath,
			WorksPath:      worksPath,
			EditionsPath:   editionsPath,
			RatingsPath:    ratingsPath,
			ReadingLogPath: logsPath,
			OutArchive:     archPath,
			OutL1Dir:       l1Dir,
			L1MaxWorks:     500,
			Buckets:        8,
			Workers:        workers,
			Progress:       0,
			bucketWorkSpan: numWorks,
		})
		if err != nil {
			t.Fatalf("run(workers=%d): %v", workers, err)
		}
		return m, archPath, l1Dir
	}

	m1, arch1Path, l1Dir1 := runWithWorkers(1)
	m4, arch4Path, l1Dir4 := runWithWorkers(4)

	// 1. ParseStats must match identically.
	if m1.ParseStats != m4.ParseStats {
		t.Fatalf("ParseStats mismatch:\n w1=%+v\n w4=%+v", m1.ParseStats, m4.ParseStats)
	}

	// 2. Archive Stats must match identically (ignore BuildUnix wall-clock second).
	st1, err := olarchive.Verify(arch1Path)
	if err != nil {
		t.Fatalf("Verify(w1): %v", err)
	}
	st4, err := olarchive.Verify(arch4Path)
	if err != nil {
		t.Fatalf("Verify(w4): %v", err)
	}
	normStats := func(s olarchive.Stats) olarchive.Stats {
		s.BuildUnix = 0
		s.HeaderCRC32 = 0
		return s
	}
	if normStats(st1) != normStats(st4) {
		t.Fatalf("olarchive.Stats mismatch:\n w1=%+v\n w4=%+v", st1, st4)
	}

	// 3. Work, edition, and ISBN lookups must match identically.
	ar1, err := olarchive.Open(arch1Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ar1.Close() }()
	ar4, err := olarchive.Open(arch4Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ar4.Close() }()

	for wn := uint32(1); wn <= numWorks; wn++ {
		w1, ok1, err1 := ar1.LookupWork(wn)
		w4, ok4, err4 := ar4.LookupWork(wn)
		if err1 != nil || err4 != nil || ok1 != ok4 || !reflect.DeepEqual(w1, w4) {
			t.Fatalf("LookupWork(%d) mismatch: w1=(%v,%v,%+v) w4=(%v,%v,%+v)", wn, ok1, err1, w1, ok4, err4, w4)
		}
		if len(w1.Editions) != 2 || w1.Editions[0].OLEditionNum >= w1.Editions[1].OLEditionNum {
			t.Fatalf("expected 2 deterministically sorted editions for OL%dW, got %+v", wn, w1.Editions)
		}
	}
	for _, edNum := range edNums {
		o1, ok1, err1 := ar1.ResolveEdition(edNum)
		o4, ok4, err4 := ar4.ResolveEdition(edNum)
		if err1 != nil || err4 != nil || ok1 != ok4 || o1 != o4 {
			t.Fatalf("ResolveEdition(%d) mismatch: w1=(%d,%v,%v) w4=(%d,%v,%v)", edNum, o1, ok1, err1, o4, ok4, err4)
		}
	}
	for _, rawISBN := range validISBN13 {
		isbn, ok := olarchive.ParseISBN13(rawISBN)
		if !ok {
			t.Fatalf("ParseISBN13(%q) failed", rawISBN)
		}
		o1, e1, ok1, err1 := ar1.ResolveISBN13(isbn)
		o4, e4, ok4, err4 := ar4.ResolveISBN13(isbn)
		if err1 != nil || err4 != nil || ok1 != ok4 || o1 != o4 || e1 != e4 {
			t.Fatalf("ResolveISBN13(%s) mismatch: w1=(%d,%d,%v,%v) w4=(%d,%d,%v,%v)", rawISBN, o1, e1, ok1, err1, o4, e4, ok4, err4)
		}
	}

	// 4. L1 SeedStats (via Manifest.L1 + VerifyBackup LSN) and WorkID / SeedPopularity / GenreThemes ordering must match identically.
	if m1.L1 == nil || m4.L1 == nil {
		t.Fatalf("expected non-nil L1 stats: w1=%+v w4=%+v", m1.L1, m4.L1)
	}
	l1Norm1 := *m1.L1
	l1Norm1.Dir = ""
	l1Norm4 := *m4.L1
	l1Norm4.Dir = ""
	if l1Norm1 != l1Norm4 {
		t.Fatalf("L1 SeedStats mismatch:\n w1=%+v\n w4=%+v", l1Norm1, l1Norm4)
	}
	lsn1, err := store.VerifyBackup(l1Dir1)
	if err != nil {
		t.Fatalf("VerifyBackup(w1): %v", err)
	}
	lsn4, err := store.VerifyBackup(l1Dir4)
	if err != nil {
		t.Fatalf("VerifyBackup(w4): %v", err)
	}
	if lsn1 != lsn4 {
		t.Fatalf("L1 VerifyBackup LSN mismatch: w1=%d w4=%d", lsn1, lsn4)
	}

	s1, err := store.Open(l1Dir1, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s1.Close() }()
	s4, err := store.Open(l1Dir4, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s4.Close() }()

	if _, ok := s1.GetWork(m1.L1.Works + 1); ok {
		t.Fatalf("unexpected extra work in w1 L1 beyond %d", m1.L1.Works)
	}
	if _, ok := s4.GetWork(m4.L1.Works + 1); ok {
		t.Fatalf("unexpected extra work in w4 L1 beyond %d", m4.L1.Works)
	}
	for id := uint32(1); id <= m1.L1.Works; id++ {
		w1, ok1 := s1.GetWork(id)
		w4, ok4 := s4.GetWork(id)
		if ok1 != ok4 || !ok1 {
			t.Fatalf("L1 GetWork(%d) existence mismatch: w1=%v w4=%v", id, ok1, ok4)
		}
		if w1.ID != w4.ID || w1.Key != w4.Key || w1.SeedPopularity != w4.SeedPopularity ||
			w1.GenreThemes != w4.GenreThemes || w1.Title != w4.Title || w1.Year != w4.Year ||
			w1.MedianPages != w4.MedianPages || !reflect.DeepEqual(w1.Authors, w4.Authors) {
			t.Fatalf("L1 work %d mismatch:\n w1=%+v\n w4=%+v", id, w1, w4)
		}
		e1 := s1.ListEditions(id)
		e4 := s4.ListEditions(id)
		if !reflect.DeepEqual(e1, e4) {
			t.Fatalf("L1 editions mismatch for work %d:\n w1=%+v\n w4=%+v", id, e1, e4)
		}
	}
}

func TestScratchNullElementNoLeak(t *testing.T) {
	authors := newAuthorArena()
	authors.add(10, "Author Ten")

	var ws workParseScratch
	tw1, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL1W	1	2024-01-01	{"title":"First","authors":[{"author":{"key":"/authors/OL10A"}}],"covers":[42],"subjects":["Sci-Fi"]}`), authors)
	if !ok || tw1.rec.CoverID != 42 {
		t.Fatalf("expected first work cover 42, got ok=%v cover=%d", ok, tw1.rec.CoverID)
	}
	tw2, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL2W	1	2024-01-01	{"title":"Second","authors":[null],"covers":[null,88],"subjects":[null,"Poetry"]}`), authors)
	if !ok {
		t.Fatal("expected second work to parse")
	}
	if tw2.rec.CoverID != 88 {
		t.Fatalf("work scratch leaked prior cover ID: got %d, want 88", tw2.rec.CoverID)
	}
	if len(tw2.rec.Authors) != 0 {
		t.Fatalf("work scratch leaked prior authors: got %+v", tw2.rec.Authors)
	}
	if len(tw2.rec.Subjects) != 1 || tw2.rec.Subjects[0] != "Poetry" {
		t.Fatalf("work scratch leaked prior subjects: got %+v", tw2.rec.Subjects)
	}

	var es editionParseScratch
	te1, out1, _ := es.parseEditionLine([]byte(`/type/edition	/books/OL1M	1	2024-01-01	{"title":"First","works":[{"key":"/works/OL1W"}],"isbn_13":["9780441172719"],"isbn_10":["0441172717"],"covers":[42],"publishers":["Old Pub"],"languages":[{"key":"/languages/eng"}],"contributors":[{"name":"Old Contrib","role":"editor"}]}`))
	if out1 != editionParsed || te1.rec.CoverID != 42 {
		t.Fatalf("expected first edition cover 42, got out=%d cover=%d", out1, te1.rec.CoverID)
	}
	te2, out2, _ := es.parseEditionLine([]byte(`/type/edition	/books/OL2M	1	2024-01-01	{"title":"Second","works":[{"key":"/works/OL2W"}],"isbn_13":[null],"isbn_10":[null],"covers":[null,88],"publishers":[null],"languages":[null],"contributors":[null]}`))
	if out2 != editionParsed {
		t.Fatalf("expected second edition to parse, got out=%d", out2)
	}
	if te2.rec.CoverID != 88 {
		t.Fatalf("edition scratch leaked prior cover ID: got %d, want 88", te2.rec.CoverID)
	}
	if te2.rec.ISBN13 != 0 || te2.rec.ISBN10 != "" {
		t.Fatalf("edition scratch leaked prior ISBNs: isbn13=%d isbn10=%q", te2.rec.ISBN13, te2.rec.ISBN10)
	}
	if te2.rec.Publisher != "" || te2.rec.Language != "" || len(te2.rec.Contributors) != 0 {
		t.Fatalf("edition scratch leaked prior metadata: pub=%q lang=%q contribs=%+v", te2.rec.Publisher, te2.rec.Language, te2.rec.Contributors)
	}
}

func TestDuplicateEditionPrefersRicherRecord(t *testing.T) {
	dir := t.TempDir()
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	outArchive := filepath.Join(dir, "ol-archive.bin")

	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL10W	1	2024-01-01	{"title":"Dune","authors":[{"name":"Frank Herbert"}]}`,
	})
	// ISBN-less duplicate comes first; richer edition with valid ISBN-13/ISBN-10/cover/pages must win.
	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL100M	1	2024-01-01	{"title":"Dune Bare","works":[{"key":"/works/OL10W"}]}`,
		`/type/edition	/books/OL100M	1	2024-01-01	{"title":"Dune Rich","works":[{"key":"/works/OL10W"}],"isbn_13":["9780441172719"],"isbn_10":["0441172717"],"number_of_pages":688,"covers":[55555]}`,
	})

	m, err := run(Config{
		WorksPath:      worksPath,
		EditionsPath:   editionsPath,
		OutArchive:     outArchive,
		Buckets:        2,
		Workers:        2,
		bucketWorkSpan: 100,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if m.ParseStats.DuplicateEditions != 1 {
		t.Fatalf("expected 1 duplicate edition, got %d", m.ParseStats.DuplicateEditions)
	}

	ar, err := olarchive.Open(outArchive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ar.Close() }()

	w, ok, err := ar.LookupWork(10)
	if err != nil || !ok || len(w.Editions) != 1 {
		t.Fatalf("expected 1 edition for OL10W, got ok=%v err=%v eds=%+v", ok, err, w.Editions)
	}
	ed := w.Editions[0]
	if ed.Title != "Dune Rich" || ed.ISBN13 != 9780441172719 || ed.ISBN10 != "0441172717" || ed.CoverID != 55555 || ed.Pages != 688 {
		t.Fatalf("expected richer duplicate edition to win, got %+v", ed)
	}
	owner, edNum, found, err := ar.LookupISBN13(9780441172719)
	if err != nil || !found || owner.OLWorkNum != 10 || edNum != 100 {
		t.Fatalf("expected ISBN13 lookup to find OL10W/OL100M, got found=%v err=%v work=%d ed=%d", found, err, owner.OLWorkNum, edNum)
	}
}

func TestMalformedEditionTSVNotCountedAsUnlinked(t *testing.T) {
	dir := t.TempDir()
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	outArchive := filepath.Join(dir, "ol-archive.bin")

	writeGzipLines(t, worksPath, []string{
		`/type/work	/works/OL1W	1	2024-01-01	{"title":"Valid Work","authors":[{"name":"Author"}]}`,
	})
	writeGzipLines(t, editionsPath, []string{
		`malformed-tsv-without-tabs`,
		`/type/edition	/books/OL1M	1	2024-01-01	{"title":"Valid","works":[{"key":"/works/OL1W"}]}`,
		`/type/edition	/books/OL2M	1	2024-01-01	{"title":"Orphan Without Works"}`,
	})

	m, err := run(Config{
		WorksPath:    worksPath,
		EditionsPath: editionsPath,
		OutArchive:   outArchive,
		Buckets:      2,
		Workers:      2,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if m.ParseStats.EditionsRead != 3 || m.ParseStats.EditionsAccepted != 1 {
		t.Fatalf("unexpected edition counts: %+v", m.ParseStats)
	}
	if m.ParseStats.EditionsSkipped != 2 {
		t.Fatalf("expected EditionsSkipped=2 (1 malformed + 1 unlinked), got %d", m.ParseStats.EditionsSkipped)
	}
	if m.ParseStats.UnlinkedEditions != 1 {
		t.Fatalf("expected UnlinkedEditions=1 (malformed TSV must not increment UnlinkedEditions), got %d", m.ParseStats.UnlinkedEditions)
	}
}

func BenchmarkParseWorkLine(b *testing.B) {
	authors := newAuthorArena()
	authors.add(10, "Frank Herbert")
	authors.add(20, "Brian Herbert")
	line := []byte(`/type/work	/works/OL100W	2	2024-01-01	{"title":"Dune","subtitle":"Desert Planet","authors":[{"author":{"key":"/authors/OL10A"}},{"key":"/authors/OL20A"}],"first_publish_date":"August 1965","covers":[-1,12345],"description":{"type":"/type/text","value":"Set on the desert planet Arrakis, Dune tells the story of Paul Atreides."},"subjects":["Science fiction","Arrakis","Ecology","Politics"],"series":["Dune Chronicles"]}`)

	var scratch workParseScratch
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tw, ok := scratch.parseWorkLine(line, authors)
		if !ok || tw.rec.OLWorkNum != 100 {
			b.Fatalf("unexpected parse result: ok=%v work=%+v", ok, tw)
		}
	}
}

func BenchmarkParseEditionLine(b *testing.B) {
	line := []byte(`/type/edition	/books/OL1001M	1	2024-01-01	{"title":"Dune","works":[{"key":"/works/OL100W"}],"isbn_13":["978-0-441-17271-9"],"isbn_10":["0-441-17271-7"],"physical_format":"Paperback","number_of_pages":688,"publish_date":"1990","publishers":["Ace Books"],"languages":[{"key":"/languages/eng"}],"covers":[99901],"contributors":[{"name":"John Schoenherr","role":"illustrator"}]}`)

	var scratch editionParseScratch
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		te, outcome, _ := scratch.parseEditionLine(line)
		if outcome != editionParsed || te.olWorkNum != 100 {
			b.Fatalf("unexpected parse result: outcome=%d ed=%+v", outcome, te)
		}
	}
}
