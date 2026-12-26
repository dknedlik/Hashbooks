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

func TestPathologicalDumpTorture(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	ratingsPath := filepath.Join(dir, "ratings.txt.gz")
	logsPath := filepath.Join(dir, "reading-log.txt.gz")

	// Authors with valid, malformed, null, and invalid UTF-8 entries.
	authorLines := make([]string, 0, 220)
	for i := 1; i <= 200; i++ {
		authorLines = append(authorLines, fmt.Sprintf(`/type/author	/authors/OL%dA	1	2024-01-01	{"name":"Author %d"}`, i, i))
	}
	authorLines = append(authorLines,
		"/type/author\t/authors/OL999A\t1\t2024-01-01\t{\"name\":\"Bad\xff\xfeName\"}",
		"/type/author\t/authors/BAD\t1\t2024-01-01\t{\"name\":\"Ignored\"}",
		"/type/author\t/authors/OL998A\t1\t2024-01-01\t{truncated",
		"not a tsv line at all",
		"/type/author\t/authors/OL997A\t1\t2024-01-01\t{\"name\":null}",
	)
	writeGzipLines(t, authorsPath, authorLines)

	weirdDates := []string{"c1845", "430 B.C.", "199?", "May 12, 2024", "-500", "0000", "c. 750 BCE", "99999999", ""}
	hugeDesc := strings.Repeat("Long description paragraph with unicode café 日本語. ", 5200) // ~260 KiB > 256 KiB

	var workLines []string
	// Hot work OL10W with out-of-order duplicate revisions; rev 5 must win.
	workLines = append(workLines,
		`/type/work	/works/OL10W	2	2024-01-01	{"title":"Hot Work Rev 2","authors":[{"key":"/authors/OL1A"}]}`,
		`/type/work	/works/OL10W	5	2024-05-01	{"title":"Hot Work Winner","authors":[null,{"key":"/authors/OL1A"},{"author":{"key":"/authors/OL2A"}}],"first_publish_date":"c1845","covers":[null,-1,10010],"description":{"type":"/type/text","value":"`+hugeDesc+`"},"subjects":[null,"Fiction","Classics",""],"series":[null,"Torture Series"]}`,
		`/type/work	/works/OL10W	3	2024-03-01	{"title":"Hot Work Rev 3","authors":[{"key":"/authors/OL1A"}]}`,
		`/type/work	/works/OL10W	1	2024-01-01	{"title":"Hot Work Rev 1","authors":[{"key":"/authors/OL1A"}]}`,
	)

	// 1,200 diverse works mixing edge cases, nulls, weird dates, bad UTF-8, huge descriptions, duplicates.
	for i := 11; i <= 1210; i++ {
		date := weirdDates[i%len(weirdDates)]
		authID := (i % 200) + 1
		switch i % 10 {
		case 0:
			// Truncated JSON.
			workLines = append(workLines, fmt.Sprintf("/type/work\t/works/OL%dW\t1\t2024-01-01\t{\"title\":\"Trunc %d", i, i))
		case 1:
			// Malformed TSV (missing tabs).
			workLines = append(workLines, fmt.Sprintf("/type/work\t/works/OL%dW\tmissing-tabs", i))
		case 2:
			// Invalid UTF-8 bytes in title, description, subjects.
			workLines = append(workLines, fmt.Sprintf("/type/work\t/works/OL%dW\t1\t2024-01-01\t{\"title\":\"UTF8\xff\xfe %d\",\"authors\":[null,{\"key\":\"/authors/OL%dA\"}],\"first_publish_date\":%q,\"description\":\"bad\x80\xc0\xaf\",\"subjects\":[null,\"subj\xff\"]}", i, i, authID, date))
		case 3:
			// Out-of-order duplicate revision pair.
			workLines = append(workLines,
				fmt.Sprintf(`/type/work	/works/OL%dW	4	2024-04-01	{"title":"DupWin %d","authors":[{"key":"/authors/OL%dA"}],"first_publish_date":%q,"covers":[%d],"description":"Winner"}`, i, i, authID, date, i*10),
				fmt.Sprintf(`/type/work	/works/OL%dW	2	2024-02-01	{"title":"DupLose %d","authors":[{"key":"/authors/OL%dA"}],"description":"Loser"}`, i, i, authID),
			)
		case 4:
			// 256 KiB plain string description.
			if i%50 == 4 {
				workLines = append(workLines, fmt.Sprintf(`/type/work	/works/OL%dW	1	2024-01-01	{"title":"HugeDesc %d","authors":[{"key":"/authors/OL%dA"}],"first_publish_date":%q,"description":"%s","subjects":[null,"Big"]}`, i, i, authID, date, hugeDesc))
			} else {
				workLines = append(workLines, fmt.Sprintf(`/type/work	/works/OL%dW	1	2024-01-01	{"title":"Norm %d","authors":[null,{"key":"/authors/OL%dA"}],"first_publish_date":%q,"description":{"value":"Obj desc %d"},"subjects":[null,"Sci-Fi",null]}`, i, i, authID, date, i))
			}
		case 5:
			// Nulls inside every array field + empty strings.
			workLines = append(workLines, fmt.Sprintf(`/type/work	/works/OL%dW	1	2024-01-01	{"title":"NullArrays %d","authors":[null,{"key":"/authors/OL%dA"},null],"covers":[null,-10,0,%d],"subjects":[null,"","History",null],"series":[null,"","Ser %d"]}`, i, i, authID, i*3, i))
		default:
			workLines = append(workLines, fmt.Sprintf(`/type/work	/works/OL%dW	1	2024-01-01	{"title":"Work %d","authors":[{"key":"/authors/OL%dA"}],"first_publish_date":%q,"covers":[%d],"description":"Desc %d","subjects":["Tag %d"]}`, i, i, authID, date, i*5, i, i%15))
		}
	}
	writeGzipLines(t, worksPath, workLines)

	// Build 50-ISBN spam JSON fragments (49 junk + 1 valid on even rows).
	spamISBNs := make([]string, 0, 50)
	for j := range 49 {
		spamISBNs = append(spamISBNs, fmt.Sprintf(`"978000000%04d"`, j))
	}
	spamISBNs = append(spamISBNs, `"9780441172719"`)
	spamISBN13JSON := "[" + strings.Join(spamISBNs, ",") + "]"
	spamISBN10JSON := "[" + strings.Repeat(`"000000000X",`, 49) + `"0441172717"]`

	var edLines []string
	// Hot work OL10W: 2,500 distinct editions (must deterministically cap at 2,000!).
	for e := 1; e <= 2500; e++ {
		pages := (e % 600) + 1
		cover := e * 100
		switch e % 5 {
		case 0:
			pages = -10
		case 1:
			pages = 0
		case 2:
			pages = 999999999
		}
		date := weirdDates[e%len(weirdDates)]
		edLines = append(edLines, fmt.Sprintf(`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Hot Ed %d","works":[null,{"key":"/works/OL10W"}],"physical_format":"Paperback","number_of_pages":%d,"publish_date":%q,"covers":[null,%d],"languages":[null,{"key":"/languages/eng"}],"publishers":[null,"Pub %d"],"contributors":[null,{"name":"Contrib %d","role":"editor"}]}`, e, e, pages, date, cover, e%10, e%5))
	}
	// Duplicate edition OL1M with richer metadata (valid ISBN-13 + cover) to exercise deterministic dedup.
	edLines = append(edLines,
		`/type/edition	/books/OL1M	2	2024-02-01	{"title":"Hot Ed 1 Rich","works":[{"key":"/works/OL10W"}],"isbn_13":["9780306406157"],"physical_format":"Hardcover","number_of_pages":320,"covers":[999999],"languages":[{"key":"/languages/eng"}]}`,
		// 50-ISBN spam edition.
		fmt.Sprintf(`/type/edition	/books/OL90001M	1	2024-01-01	{"title":"Spam ISBNs","works":[{"key":"/works/OL14W"}],"isbn_13":%s,"isbn_10":%s,"number_of_pages":200,"covers":[111]}`, spamISBN13JSON, spamISBN10JSON),
		// Unlinked editions.
		`/type/edition	/books/OL90002M	1	2024-01-01	{"title":"Unlinked 1","isbn_13":["9780140268867"]}`,
		`/type/edition	/books/OL90003M	1	2024-01-01	{"title":"Unlinked 2","works":[null,{"key":"bad-key"}]}`,
		// Malformed TSV & truncated JSON & bad UTF-8.
		"broken edition line without tabs",
		"/type/edition\t/books/OL90004M\t1\t2024-01-01\t{\"title\":\"Truncated",
		"/type/edition\t/books/OL90005M\t1\t2024-01-01\t{\"title\":\"Bad\xffUTF8\",\"works\":[{\"key\":\"/works/OL15W\"}],\"number_of_pages\":-10,\"publish_date\":\"430 B.C.\",\"covers\":[null,-5,222]}",
		// Edition with mismatched ISBN-10/13.
		`/type/edition	/books/OL90006M	1	2024-01-01	{"title":"Mismatch ISBN","works":[{"key":"/works/OL16W"}],"isbn_13":["9780140268867"],"isbn_10":["054792822X"],"number_of_pages":250,"covers":[333]}`,
	)
	// Attach editions to works across buckets.
	for i := 17; i <= 1210; i++ {
		if i%10 == 0 || i%10 == 1 {
			continue
		}
		pages := []int{-10, 0, 999999999, 250, 412}[i%5]
		edLines = append(edLines, fmt.Sprintf(`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Ed %d","works":[{"key":"/works/OL%dW"}],"physical_format":"Paperback","number_of_pages":%d,"publish_date":%q,"covers":[%d],"languages":[{"key":"/languages/eng"}]}`, 10000+i, i, i, pages, weirdDates[i%len(weirdDates)], i*7))
	}
	writeGzipLines(t, editionsPath, edLines)

	writeGzipLines(t, ratingsPath, []string{
		"/works/OL10W\t/books/OL1M\t5\t2024-01-01",
		"/works/OL10W\t/books/OL2M\t4\t2024-01-01",
		"/works/OL14W\t/books/OL90001M\t5\t2024-01-01",
		"bad rating line",
	})
	writeGzipLines(t, logsPath, []string{
		"/works/OL10W\t/books/OL1M\tAlready Read\t2024-01-01",
		"/works/OL10W\t/books/OL2M\tWant to Read\t2024-01-01",
		"/works/OL15W\t/books/OL90005M\tCurrently Reading\t2024-01-01",
		"bad log line",
	})

	runWithWorkers := func(workers int) (Manifest, string, string) {
		outDir := filepath.Join(dir, fmt.Sprintf("out-w%d", workers))
		archPath := filepath.Join(outDir, "ol-archive.bin")
		l1Dir := filepath.Join(outDir, "l1")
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
			bucketWorkSpan: 1500,
		})
		if err != nil {
			t.Fatalf("run(workers=%d): %v", workers, err)
		}
		if _, err := olarchive.Verify(archPath); err != nil {
			t.Fatalf("olarchive.Verify(workers=%d): %v", workers, err)
		}
		if _, err := store.VerifyBackup(l1Dir); err != nil {
			t.Fatalf("store.VerifyBackup(workers=%d): %v", workers, err)
		}
		return m, archPath, l1Dir
	}

	m1, arch1, l1Dir1 := runWithWorkers(1)
	m4, arch4, l1Dir4 := runWithWorkers(4)

	if m1.ParseStats != m4.ParseStats {
		t.Fatalf("ParseStats mismatch between workers=1 and workers=4:\n  w1=%+v\n  w4=%+v", m1.ParseStats, m4.ParseStats)
	}
	if m1.ParseStats.CappedEditions != 500 {
		t.Fatalf("expected exactly 500 capped editions (2500 - 2000), got %d", m1.ParseStats.CappedEditions)
	}
	if m1.ParseStats.DuplicateEditions < 1 {
		t.Fatalf("expected duplicate edition OL1M to be deduplicated, got %d", m1.ParseStats.DuplicateEditions)
	}
	if m1.ParseStats.UnlinkedEditions < 2 {
		t.Fatalf("expected unlinked editions to be counted, got %d", m1.ParseStats.UnlinkedEditions)
	}
	if m1.ParseStats.InvalidISBNs < 49 {
		t.Fatalf("expected invalid ISBNs from 50-ISBN spam & mismatch, got %d", m1.ParseStats.InvalidISBNs)
	}

	// Verify deterministic identical L2 stats and every work record across workers=1 vs workers=4
	// (BuildUnix in the archive header reflects wall-clock start second).
	st1, err := olarchive.Verify(arch1)
	if err != nil {
		t.Fatalf("Verify(w1): %v", err)
	}
	st4, err := olarchive.Verify(arch4)
	if err != nil {
		t.Fatalf("Verify(w4): %v", err)
	}
	normStats := func(s olarchive.Stats) olarchive.Stats {
		s.BuildUnix = 0
		s.HeaderCRC32 = 0
		return s
	}
	if normStats(st1) != normStats(st4) {
		t.Fatalf("olarchive.Stats mismatch between workers=1 and workers=4:\n  w1=%+v\n  w4=%+v", st1, st4)
	}

	snapBytes1, err := os.ReadFile(filepath.Join(l1Dir1, "snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}
	snapBytes4, err := os.ReadFile(filepath.Join(l1Dir4, "snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(snapBytes1, snapBytes4) {
		t.Fatalf("L1 snapshot.bin differs between workers=1 (%d bytes) and workers=4 (%d bytes)", len(snapBytes1), len(snapBytes4))
	}

	// Verify every work (and its embedded editions) matches identically across L2 archives.
	reader, err := olarchive.Open(arch1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	reader4, err := olarchive.Open(arch4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader4.Close() }()

	for wn := uint32(10); wn <= 1210; wn++ {
		w1, ok1, err1 := reader.LookupWork(wn)
		w4, ok4, err4 := reader4.LookupWork(wn)
		if err1 != nil || err4 != nil || ok1 != ok4 || !reflect.DeepEqual(w1, w4) {
			t.Fatalf("LookupWork(%d) mismatch between workers=1 and workers=4: ok=(%v,%v) err=(%v,%v)", wn, ok1, ok4, err1, err4)
		}
	}

	// Spot-check the hot work in the verified L2 archive.
	hot, found, err := reader.LookupWork(10)
	if err != nil || !found {
		t.Fatalf("LookupWork(10): found=%v err=%v", found, err)
	}
	if hot.Title != "Hot Work Winner" {
		t.Fatalf("expected rev 5 winner for OL10W, got %q", hot.Title)
	}
	if len(hot.Editions) != maxEditionsPerWork {
		t.Fatalf("expected OL10W capped at %d editions, got %d", maxEditionsPerWork, len(hot.Editions))
	}
	if len(hot.Description) > maxDescriptionBytes {
		t.Fatalf("expected description truncated to <=%d bytes, got %d", maxDescriptionBytes, len(hot.Description))
	}
	if y := parseYear("c1845"); y != 0 {
		t.Fatalf("expected parseYear('c1845')=0 (non-word-boundary prefix), got %d", y)
	}
	if hot.FirstPublishYear != -750 {
		t.Fatalf("expected FirstPublishYear=-750 derived from earliest edition ('c. 750 BCE'), got %d", hot.FirstPublishYear)
	}
	if y := parseYear("430 B.C."); y != -430 {
		t.Fatalf("expected -430 for '430 B.C.', got %d", y)
	}
	if y := parseYear("-500"); y != -500 {
		t.Fatalf("expected -500 for '-500', got %d", y)
	}
	if y := parseYear("0000"); y != 0 {
		t.Fatalf("expected 0 for '0000', got %d", y)
	}
	if y := parseYear("May 12, 2024"); y != 2024 {
		t.Fatalf("expected 2024 for 'May 12, 2024', got %d", y)
	}
	if y := parseYear("199?"); y != 0 {
		t.Fatalf("expected 0 for '199?', got %d", y)
	}
	if y := parseYear("1995?"); y != 0 {
		t.Fatalf("expected 0 for '1995?', got %d", y)
	}
	if hot.Editions[0].OLEditionNum != 1 || hot.Editions[0].Title != "Hot Ed 1 Rich" {
		t.Fatalf("expected richer duplicate OL1M to win deterministically, got OL%dM %q", hot.Editions[0].OLEditionNum, hot.Editions[0].Title)
	}
}

func TestDeriveFirstPublishYear(t *testing.T) {
	eds := func(years ...int16) []olarchive.EditionRecord {
		out := make([]olarchive.EditionRecord, len(years))
		for i, y := range years {
			out[i].PublishYear = y
		}
		return out
	}

	tests := []struct {
		name string
		eds  []olarchive.EditionRecord
		want int16
	}{
		{name: "no dated editions", eds: eds(0, 0), want: 0},
		{name: "ignores implausible future", eds: eds(2029, 2099, 1965), want: 1965},
		{name: "only implausible future", eds: eds(2029, 2099), want: 0},
		{name: "ancient BCE single edition", eds: eds(-750), want: -750},
		{name: "ancient BCE multiple editions", eds: eds(-750, -700, -500), want: -750},
		{name: "19th century work", eds: eds(1813, 1850, 1920), want: 1813},
		{name: "19th century work ignores <1400 typo", eds: eds(100, 1813, 1850, 1890), want: 1813},
		{name: "modern book ignores typo 100", eds: eds(1965, 1977, 1990, 100), want: 1965},
		{name: "modern book ignores typo 965", eds: eds(965, 1965, 1977), want: 1965},
		{name: "corroborated historical editions preserved", eds: eds(1605, 1605, 1950, 1975, 2005), want: 1605},
		{name: "two editions take minimum without outlier guard", eds: eds(100, 1965), want: 100},
		{name: "all outliers below cutoff fall back to min", eds: eds(100, 200, 1950), want: 100},
	}

	var scratch []int16
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got int16
			got, scratch = deriveFirstPublishYear(tc.eds, scratch)
			if got != tc.want {
				t.Fatalf("deriveFirstPublishYear() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFirstPublishYearFallbackEndToEnd(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	outArchive := filepath.Join(dir, "ol-archive.bin")
	outL1 := filepath.Join(dir, "l1")

	writeGzipLines(t, authorsPath, []string{
		`/type/author	/authors/OL1A	1	2024-01-01	{"name":"Frank Herbert"}`,
		`/type/author	/authors/OL2A	1	2024-01-01	{"name":"Homer"}`,
		`/type/author	/authors/OL3A	1	2024-01-01	{"name":"Jane Austen"}`,
		`/type/author	/authors/OL4A	1	2024-01-01	{"name":"George Orwell"}`,
	})

	writeGzipLines(t, worksPath, []string{
		// Blank year -> derives 1965 from editions, ignoring typo 100 and future 2050.
		`/type/work	/works/OL10W	1	2024-01-01	{"title":"Dune","authors":[{"author":{"key":"/authors/OL1A"}}]}`,
		// Non-zero work year must remain untouched even with earlier editions.
		`/type/work	/works/OL20W	1	2024-01-01	{"title":"1984","authors":[{"author":{"key":"/authors/OL4A"}}],"first_publish_date":"1949"}`,
		// Ancient BCE work with blank work year.
		`/type/work	/works/OL30W	1	2024-01-01	{"title":"Iliad","authors":[{"author":{"key":"/authors/OL2A"}}]}`,
		// 19th-century work with blank work year.
		`/type/work	/works/OL40W	1	2024-01-01	{"title":"Pride and Prejudice","authors":[{"author":{"key":"/authors/OL3A"}}]}`,
	})

	writeGzipLines(t, editionsPath, []string{
		`/type/edition	/books/OL101M	1	2024-01-01	{"title":"Dune","works":[{"key":"/works/OL10W"}],"isbn_13":["9780441172719"],"publish_date":"1965","number_of_pages":412}`,
		`/type/edition	/books/OL102M	1	2024-01-01	{"title":"Dune","works":[{"key":"/works/OL10W"}],"publish_date":"1977"}`,
		`/type/edition	/books/OL103M	1	2024-01-01	{"title":"Dune","works":[{"key":"/works/OL10W"}],"publish_date":"1990"}`,
		`/type/edition	/books/OL104M	1	2024-01-01	{"title":"Dune typo","works":[{"key":"/works/OL10W"}],"publish_date":"100"}`,
		`/type/edition	/books/OL105M	1	2024-01-01	{"title":"Dune future","works":[{"key":"/works/OL10W"}],"publish_date":"2050"}`,
		`/type/edition	/books/OL201M	1	2024-01-01	{"title":"1984","works":[{"key":"/works/OL20W"}],"isbn_13":["9780451524935"],"publish_date":"1948","number_of_pages":328}`,
		`/type/edition	/books/OL301M	1	2024-01-01	{"title":"Iliad","works":[{"key":"/works/OL30W"}],"isbn_13":["9780140275360"],"publish_date":"750 BCE","number_of_pages":683}`,
		`/type/edition	/books/OL401M	1	2024-01-01	{"title":"Pride and Prejudice","works":[{"key":"/works/OL40W"}],"isbn_13":["9780141439518"],"publish_date":"1813","number_of_pages":432}`,
	})

	if _, err := run(Config{
		AuthorsPath:    authorsPath,
		WorksPath:      worksPath,
		EditionsPath:   editionsPath,
		OutArchive:     outArchive,
		OutL1Dir:       outL1,
		L1MaxWorks:     10,
		Buckets:        2,
		Workers:        2,
		bucketWorkSpan: 100,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	wantYears := map[uint32]int16{
		10: 1965,
		20: 1949,
		30: -750,
		40: 1813,
	}

	reader, err := olarchive.Open(outArchive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	for wn, want := range wantYears {
		rec, found, err := reader.LookupWork(wn)
		if err != nil || !found {
			t.Fatalf("archive LookupWork(%d): found=%v err=%v", wn, found, err)
		}
		if rec.FirstPublishYear != want {
			t.Fatalf("archive OL%dW FirstPublishYear = %d, want %d", wn, rec.FirstPublishYear, want)
		}
	}

	st, err := store.Open(outL1, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	foundYears := make(map[string]int16, len(wantYears))
	for id := uint32(1); id <= uint32(len(wantYears)); id++ {
		w, ok := st.GetWork(id)
		if !ok {
			t.Fatalf("L1 work ID %d not found", id)
		}
		foundYears[w.Key] = w.Year
	}
	for wn, want := range wantYears {
		key := fmt.Sprintf("/works/OL%dW", wn)
		got, ok := foundYears[key]
		if !ok {
			t.Fatalf("L1 work %s not found", key)
		}
		if got != want {
			t.Fatalf("L1 %s Year = %d, want %d", key, got, want)
		}
	}
}

func TestCoverMetaTableAndSelection(t *testing.T) {
	if got := classifyCoverDimensions(0, 500); got != coverTierDead {
		t.Fatalf("0x500 tier = %d, want 0", got)
	}
	if got := classifyCoverDimensions(-1, 500); got != coverTierDead {
		t.Fatalf("-1x500 tier = %d, want 0", got)
	}
	if got := classifyCoverDimensions(1, 1); got != coverTierLow {
		t.Fatalf("1x1 tier = %d, want 1", got)
	}
	if got := classifyCoverDimensions(80, 120); got != coverTierLow {
		t.Fatalf("80x120 tier = %d, want 1", got)
	}
	if got := classifyCoverDimensions(800, 200); got != coverTierLow {
		t.Fatalf("800x200 banner tier = %d, want 1", got)
	}
	if got := classifyCoverDimensions(150, 500); got != coverTierLow {
		t.Fatalf("150x500 skinny tier = %d, want 1", got)
	}
	if got := classifyCoverDimensions(150, 200); got != coverTierGood {
		t.Fatalf("150x200 tier = %d, want 2", got)
	}
	if got := classifyCoverDimensions(400, 600); got != coverTierHighRes {
		t.Fatalf("400x600 tier = %d, want 3", got)
	}

	// Parse validation.
	if _, _, _, ok := parseCoverMetaLine([]byte("id\twidth\theight\tcreated")); ok {
		t.Fatal("expected header line to be rejected")
	}
	if id, w, h, ok := parseCoverMetaLine([]byte("12345\t400\t600\t2024-01-01")); !ok || id != 12345 || w != 400 || h != 600 {
		t.Fatalf("unexpected parseCoverMetaLine: id=%d w=%d h=%d ok=%v", id, w, h, ok)
	}
	if id, w, h, ok := parseCoverMetaLine([]byte("32000042\t0\t0\t2024-01-01")); !ok || id != 32000042 || w != 0 || h != 0 {
		t.Fatalf("unexpected zero-dim parseCoverMetaLine: id=%d w=%d h=%d ok=%v", id, w, h, ok)
	}

	meta := newCoverMetaTable()
	const (
		deadID       uint32 = 100
		placeholder  uint32 = 101
		tinyID       uint32 = 102
		bannerID     uint32 = 103
		goodID       uint32 = 104
		goodID2      uint32 = 105
		highResID    uint32 = 106
		overflowHigh uint32 = maxDenseCoverID + 77
		overflowDead uint32 = maxDenseCoverID + 88
	)
	meta.set(placeholder, classifyCoverDimensions(1, 1))
	meta.set(tinyID, classifyCoverDimensions(80, 120))
	meta.set(bannerID, classifyCoverDimensions(800, 200))
	meta.set(goodID, classifyCoverDimensions(200, 300))
	meta.set(goodID2, classifyCoverDimensions(220, 330))
	meta.set(highResID, classifyCoverDimensions(400, 600))
	meta.set(overflowHigh, classifyCoverDimensions(400, 600))
	meta.set(overflowDead, classifyCoverDimensions(0, 0))
	// Overwriting a live overflow ID with dead must clear it.
	meta.set(maxDenseCoverID+99, coverTierHighRes)
	meta.set(maxDenseCoverID+99, coverTierDead)
	if got := meta.tier(maxDenseCoverID + 99); got != coverTierDead {
		t.Fatalf("cleared overflow tier = %d, want 0", got)
	}

	authors := newAuthorArena()
	authors.add(1, "Author One")

	ws := workParseScratch{covers: meta}
	// All dead -> dropped.
	twDead, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL1W	1	2024-01-01	{"title":"Dead","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[100,32000088]}`), authors)
	if !ok || twDead.rec.CoverID != 0 || !ws.droppedDeadCover {
		t.Fatalf("expected dead cover dropped on work: ok=%v cover=%d dropped=%v", ok, twDead.rec.CoverID, ws.droppedDeadCover)
	}
	// Placeholder, tiny, banner lose to high-res portrait.
	twBest, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL2W	1	2024-01-01	{"title":"Best","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[101,102,103,104,106]}`), authors)
	if !ok || twBest.rec.CoverID != highResID || ws.droppedDeadCover {
		t.Fatalf("expected high-res cover %d on work, got %d dropped=%v", highResID, twBest.rec.CoverID, ws.droppedDeadCover)
	}
	// Tier tie keeps first encountered.
	twTie, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL3W	1	2024-01-01	{"title":"Tie","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[105,104]}`), authors)
	if !ok || twTie.rec.CoverID != goodID2 {
		t.Fatalf("expected first good cover %d on tie, got %d", goodID2, twTie.rec.CoverID)
	}
	// Overflow high-res ID beats dense low/good IDs.
	twOvf, ok := ws.parseWorkLine([]byte(`/type/work	/works/OL4W	1	2024-01-01	{"title":"Overflow","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[101,104,32000077]}`), authors)
	if !ok || twOvf.rec.CoverID != overflowHigh {
		t.Fatalf("expected overflow high-res cover %d, got %d", overflowHigh, twOvf.rec.CoverID)
	}
	// droppedDeadCover must reset on subsequent malformed line.
	if _, ok := ws.parseWorkLine([]byte("malformed"), authors); ok || ws.droppedDeadCover {
		t.Fatalf("expected droppedDeadCover reset on malformed work line")
	}

	es := editionParseScratch{covers: meta}
	teDead, out, _ := es.parseEditionLine([]byte(`/type/edition	/books/OL1M	1	2024-01-01	{"title":"Dead Ed","works":[{"key":"/works/OL1W"}],"covers":[100,999999]}`))
	if out != editionParsed || teDead.rec.CoverID != 0 || !es.droppedDeadCover {
		t.Fatalf("expected dead cover dropped on edition: out=%d cover=%d dropped=%v", out, teDead.rec.CoverID, es.droppedDeadCover)
	}
	teBest, out, _ := es.parseEditionLine([]byte(`/type/edition	/books/OL2M	1	2024-01-01	{"title":"Best Ed","works":[{"key":"/works/OL1W"}],"covers":[101,103,102,106]}`))
	if out != editionParsed || teBest.rec.CoverID != highResID || es.droppedDeadCover {
		t.Fatalf("expected high-res cover %d on edition, got %d dropped=%v", highResID, teBest.rec.CoverID, es.droppedDeadCover)
	}
	if _, _, _ = es.parseEditionLine([]byte("malformed")); es.droppedDeadCover {
		t.Fatalf("expected droppedDeadCover reset on malformed edition line")
	}

	// Verify same-revision work dedup prefers live cover & non-zero year over 0.
	dups := []tempWork{
		{rev: 5, rec: olarchive.WorkRecord{OLWorkNum: 42, Title: "Same", FirstPublishYear: 0, CoverID: 0}},
		{rev: 5, rec: olarchive.WorkRecord{OLWorkNum: 42, Title: "Same", FirstPublishYear: 1965, CoverID: 10}},
	}
	deduped, dupCnt := sortAndDedupeWorks(dups)
	if dupCnt != 1 || len(deduped) != 1 || deduped[0].rec.CoverID != 10 || deduped[0].rec.FirstPublishYear != 1965 {
		t.Fatalf("expected live cover 10 and year 1965 to win same-rev dedup, got %+v (dups=%d)", deduped, dupCnt)
	}
	coverOnlyDups := []tempWork{
		{rev: 5, rec: olarchive.WorkRecord{OLWorkNum: 43, Title: "Same", CoverID: 0}},
		{rev: 5, rec: olarchive.WorkRecord{OLWorkNum: 43, Title: "Same", CoverID: 10}},
	}
	deduped, dupCnt = sortAndDedupeWorks(coverOnlyDups)
	if dupCnt != 1 || len(deduped) != 1 || deduped[0].rec.CoverID != 10 {
		t.Fatalf("expected live cover 10 to beat stripped cover 0 on same-rev dedup, got %+v (dups=%d)", deduped, dupCnt)
	}

	// Verify rankCanonicalEditions prefers high-res portrait over tiny/banner/good.
	eds := []olarchive.EditionRecord{
		{OLEditionNum: 1, ISBN13: 9780441172719, CoverID: tinyID, Pages: 300, Language: "eng", Format: olarchive.FormatPrint, PublishYear: 1990},
		{OLEditionNum: 2, ISBN13: 9780441172719, CoverID: goodID, Pages: 300, Language: "eng", Format: olarchive.FormatPrint, PublishYear: 1990},
		{OLEditionNum: 3, ISBN13: 9780441172719, CoverID: overflowHigh, Pages: 300, Language: "eng", Format: olarchive.FormatPrint, PublishYear: 1990},
	}
	ranked := rankCanonicalEditions(eds, nil, meta)
	if len(ranked) != 3 || eds[ranked[0].idx].OLEditionNum != 3 || eds[ranked[1].idx].OLEditionNum != 2 || eds[ranked[2].idx].OLEditionNum != 1 {
		t.Fatalf("unexpected ranked order with covers-meta: %+v", ranked)
	}
	// With nil meta, smallest OLEditionNum wins tie as before.
	rankedNoMeta := rankCanonicalEditions(eds, nil, nil)
	if len(rankedNoMeta) != 3 || eds[rankedNoMeta[0].idx].OLEditionNum != 1 {
		t.Fatalf("unexpected ranked order without covers-meta: %+v", rankedNoMeta)
	}
	_ = deadID
	_ = overflowDead
}

func TestCoversMetaEndToEndDeterminism(t *testing.T) {
	dir := t.TempDir()
	authorsPath := filepath.Join(dir, "authors.txt.gz")
	worksPath := filepath.Join(dir, "works.txt.gz")
	editionsPath := filepath.Join(dir, "editions.txt.gz")
	coversPlainPath := filepath.Join(dir, "covers.txt")
	coversGzPath := filepath.Join(dir, "covers.txt.gz")

	writeGzipLines(t, authorsPath, []string{
		`/type/author	/authors/OL1A	1	2024-01-01	{"name":"Ursula K. Le Guin"}`,
	})
	workLines := []string{
		// Work 10: dead cover stripped; editions provide covers.
		`/type/work	/works/OL10W	1	2024-01-01	{"title":"The Left Hand of Darkness","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[500]}`,
		// Work 20: placeholder loses to overflow high-res portrait.
		`/type/work	/works/OL20W	1	2024-01-01	{"title":"The Dispossessed","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[501,32000123]}`,
		// Same-revision duplicate for work 30: dead cover 500 (becomes 0) must lose to live cover 503.
		`/type/work	/works/OL30W	2	2024-01-01	{"title":"Earthsea","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[500]}`,
		`/type/work	/works/OL30W	2	2024-01-01	{"title":"Earthsea","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[503]}`,
	}
	edLines := []string{
		// Edition 1: smaller OLEditionNum, tiny cover.
		`/type/edition	/books/OL101M	1	2024-01-01	{"title":"Left Hand Tiny","works":[{"key":"/works/OL10W"}],"isbn_13":["9780441478125"],"number_of_pages":304,"languages":[{"key":"/languages/eng"}],"physical_format":"Paperback","publish_date":"1969","covers":[502]}`,
		// Edition 2: larger OLEditionNum, crisp high-res cover -> must win L1 canonical pick!
		`/type/edition	/books/OL102M	1	2024-01-01	{"title":"Left Hand HighRes","works":[{"key":"/works/OL10W"}],"isbn_13":["9780441007318"],"number_of_pages":304,"languages":[{"key":"/languages/eng"}],"physical_format":"Paperback","publish_date":"1987","covers":[503]}`,
		// Edition 3: only dead cover -> stripped to 0.
		`/type/edition	/books/OL103M	1	2024-01-01	{"title":"Left Hand Dead","works":[{"key":"/works/OL10W"}],"isbn_13":["9780441478132"],"number_of_pages":304,"covers":[500]}`,
		// Work 20 edition with banner + overflow high-res.
		`/type/edition	/books/OL201M	1	2024-01-01	{"title":"The Dispossessed","works":[{"key":"/works/OL20W"}],"isbn_13":["9780061054884"],"number_of_pages":387,"languages":[{"key":"/languages/eng"}],"physical_format":"Paperback","publish_date":"1974","covers":[504,32000123]}`,
	}
	// Populate >2,200 additional works and editions so -workers 4 genuinely
	// executes multiple lineBatchMaxLines (1,024-line) batches concurrently.
	const extraWorks = 2250
	expectedDeadDropped := uint64(3) // OL10W + OL30W(dup) + OL103M
	coverChoices := []string{"500", "501,503", "502", "504,32000123", "500,502"}
	for i := 0; i < extraWorks; i++ {
		wn := 100 + i
		wCover := coverChoices[i%len(coverChoices)]
		if wCover == "500" {
			expectedDeadDropped++
		}
		workLines = append(workLines, fmt.Sprintf(`/type/work	/works/OL%dW	1	2024-01-01	{"title":"Batch Work %d","authors":[{"author":{"key":"/authors/OL1A"}}],"covers":[%s]}`, wn, wn, wCover))

		en := 1000 + i
		eCover := coverChoices[(i+2)%len(coverChoices)]
		if eCover == "500" {
			expectedDeadDropped++
		}
		edLines = append(edLines, fmt.Sprintf(`/type/edition	/books/OL%dM	1	2024-01-01	{"title":"Batch Ed %d","works":[{"key":"/works/OL%dW"}],"number_of_pages":200,"publish_date":"2001","covers":[%s]}`, en, en, wn, eCover))
	}
	writeGzipLines(t, worksPath, workLines)
	writeGzipLines(t, editionsPath, edLines)

	coverLines := []string{
		"id\twidth\theight\tcreated",
		"500\t0\t0\t2024-01-01",
		"501\t1\t1\t2024-01-01",
		"502\t80\t120\t2024-01-01",
		"503\t400\t600\t2024-01-01",
		"504\t800\t200\t2024-01-01",
		"32000123\t450\t700\t2024-01-01",
	}
	if err := os.WriteFile(coversPlainPath, []byte(strings.Join(coverLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeGzipLines(t, coversGzPath, coverLines)

	// Header-only or malformed covers-meta must fail fast before Pass 3.
	emptyCoversPath := filepath.Join(dir, "covers-empty.txt")
	if err := os.WriteFile(emptyCoversPath, []byte("id\twidth\theight\tcreated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(Config{
		AuthorsPath:    authorsPath,
		WorksPath:      worksPath,
		EditionsPath:   editionsPath,
		CoversMetaPath: emptyCoversPath,
		OutArchive:     filepath.Join(dir, "should-not-exist.bin"),
		Buckets:        2,
		Workers:        2,
	}); err == nil || !strings.Contains(err.Error(), "0 live covers") {
		t.Fatalf("expected error rejecting header-only covers-meta, got %v", err)
	}

	runOnce := func(name, coversPath string, workers int) (Manifest, string, string) {
		outDir := filepath.Join(dir, name)
		archPath := filepath.Join(outDir, "ol-archive.bin")
		l1Dir := filepath.Join(outDir, "l1")
		m, err := run(Config{
			AuthorsPath:    authorsPath,
			WorksPath:      worksPath,
			EditionsPath:   editionsPath,
			CoversMetaPath: coversPath,
			OutArchive:     archPath,
			OutL1Dir:       l1Dir,
			L1MaxWorks:     50,
			Buckets:        4,
			Workers:        workers,
			bucketWorkSpan: 2500,
		})
		if err != nil {
			t.Fatalf("run(%s): %v", name, err)
		}
		return m, archPath, l1Dir
	}

	m1, arch1, l1Dir1 := runOnce("plain-w1", coversPlainPath, 1)
	m4, arch4, l1Dir4 := runOnce("gz-w4", coversGzPath, 4)

	if m1.ParseStats != m4.ParseStats {
		t.Fatalf("ParseStats mismatch:\n  w1=%+v\n  w4=%+v", m1.ParseStats, m4.ParseStats)
	}
	if m1.ParseStats.CoversMetaRead != 7 || m1.ParseStats.CoversMetaAccepted != 5 || m1.ParseStats.DeadCoversDropped != expectedDeadDropped {
		t.Fatalf("unexpected cover stats: %+v (want dead=%d)", m1.ParseStats, expectedDeadDropped)
	}

	// Verify seed-manifest.json contains covers_meta input & parse counts.
	rawManifest, err := os.ReadFile(filepath.Join(l1Dir1, "seed-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskManifest Manifest
	if err := json.Unmarshal(rawManifest, &diskManifest); err != nil {
		t.Fatal(err)
	}
	if diskManifest.Inputs["covers_meta"].Path != coversPlainPath || diskManifest.Inputs["covers_meta"].Bytes == 0 {
		t.Fatalf("unexpected manifest covers_meta input: %+v", diskManifest.Inputs["covers_meta"])
	}
	if diskManifest.ParseStats.DeadCoversDropped != expectedDeadDropped || diskManifest.ParseStats.CoversMetaAccepted != 5 {
		t.Fatalf("unexpected manifest cover stats: %+v", diskManifest.ParseStats)
	}

	snap1, err := os.ReadFile(filepath.Join(l1Dir1, "snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}
	snap4, err := os.ReadFile(filepath.Join(l1Dir4, "snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(snap1, snap4) {
		t.Fatalf("L1 snapshot.bin mismatch between plain/w1 and gz/w4")
	}

	r1, err := olarchive.Open(arch1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r1.Close() }()
	r4, err := olarchive.Open(arch4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r4.Close() }()
	for _, wn := range []uint32{10, 20, 30, 100, 1500, 2349} {
		w1, ok1, err1 := r1.LookupWork(wn)
		w4, ok4, err4 := r4.LookupWork(wn)
		if err1 != nil || err4 != nil || ok1 != ok4 || !reflect.DeepEqual(w1, w4) {
			t.Fatalf("archive work %d mismatch between w1 and w4", wn)
		}
	}

	// Verify L2 archive stripped dead covers, kept live same-rev cover, and chose high-res portrait covers.
	w10, _, _ := r1.LookupWork(10)
	if w10.CoverID != 0 {
		t.Fatalf("expected dead work cover stripped to 0, got %d", w10.CoverID)
	}
	if w10.FirstPublishYear != 1969 {
		t.Fatalf("expected derived FirstPublishYear=1969, got %d", w10.FirstPublishYear)
	}
	w20, _, _ := r1.LookupWork(20)
	if w20.CoverID != 32000123 {
		t.Fatalf("expected overflow high-res cover 32000123, got %d", w20.CoverID)
	}
	w30, _, _ := r1.LookupWork(30)
	if w30.CoverID != 503 {
		t.Fatalf("expected live cover 503 to win same-rev dedup on OL30W, got %d", w30.CoverID)
	}

	// Verify L1 canonical edition chose high-res portrait cover 503 and overflow cover 32000123.
	st, err := store.Open(l1Dir1, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	worksByKey := make(map[string]model.Work, 50)
	for id := uint32(1); id <= 50; id++ {
		w, ok := st.GetWork(id)
		if !ok {
			break
		}
		worksByKey[w.Key] = w
	}
	lw10, found := worksByKey["/works/OL10W"]
	if !found {
		t.Fatal("OL10W missing from L1")
	}
	eds := st.ListEditions(lw10.ID)
	if len(eds) != 1 || eds[0].OpenLibraryCoverID != 503 {
		t.Fatalf("expected canonical L1 edition with high-res cover 503, got %+v", eds)
	}
	lw20, found := worksByKey["/works/OL20W"]
	if !found {
		t.Fatal("OL20W missing from L1")
	}
	eds20 := st.ListEditions(lw20.ID)
	if len(eds20) != 1 || eds20[0].OpenLibraryCoverID != 32000123 {
		t.Fatalf("expected canonical L1 edition with overflow cover 32000123, got %+v", eds20)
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

func TestCheckBootstrapTargetRejectsUsersDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "users"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkBootstrapTarget(dir); err == nil || !strings.Contains(err.Error(), "users") {
		t.Fatalf("expected users/ rejection, got %v", err)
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

func TestOLArchiveAbridgedToModel(t *testing.T) {
	if got := olArchiveAbridgedToModel(true); got != model.AbridgedYes {
		t.Fatalf("olArchiveAbridgedToModel(true) = %v, want AbridgedYes", got)
	}
	if got := olArchiveAbridgedToModel(false); got != model.AbridgedUnknown {
		t.Fatalf("olArchiveAbridgedToModel(false) = %v, want AbridgedUnknown", got)
	}
}

func TestBuildL1SnapshotPersistsAbridged(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "ol-archive.bin")
	outL1 := filepath.Join(dir, "l1")

	works := []olarchive.WorkRecord{
		{
			OLWorkNum:        10,
			Title:            "Abridged Audio Work",
			Authors:          []string{"Author One"},
			FirstPublishYear: 2020,
			SeedPopularity:   500,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 101,
					Title:        "Abridged Audio Work (Abridged)",
					ISBN13:       9780441172719,
					Format:       olarchive.FormatAudiobook,
					PublishYear:  2020,
					Abridged:     true,
				},
			},
		},
		{
			OLWorkNum:        20,
			Title:            "Unverified Flag Work",
			Authors:          []string{"Author Two"},
			FirstPublishYear: 2021,
			SeedPopularity:   400,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 201,
					Title:        "Unverified Flag Work (Unabridged)",
					ISBN13:       9780547928227,
					Format:       olarchive.FormatAudiobook,
					PublishYear:  2021,
					Abridged:     false,
				},
			},
		},
	}
	if _, err := olarchive.Build(archivePath, works, olarchive.WriterOptions{}); err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}

	candidates := []l1Candidate{
		{olWorkNum: 10, seedPop: 500},
		{olWorkNum: 20, seedPop: 400},
	}
	if _, _, err := buildL1Snapshot(archivePath, outL1, candidates, nil); err != nil {
		t.Fatalf("buildL1Snapshot: %v", err)
	}

	st, err := store.Open(outL1, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ed101, ok := st.FindEditionByOpenLibraryKey("/books/OL101M")
	if !ok || ed101.Abridged != model.AbridgedYes {
		t.Fatalf("OL101M = %+v (ok=%v), want AbridgedYes", ed101, ok)
	}
	ed201, ok := st.FindEditionByOpenLibraryKey("/books/OL201M")
	if !ok || ed201.Abridged != model.AbridgedUnknown {
		t.Fatalf("OL201M = %+v (ok=%v), want AbridgedUnknown", ed201, ok)
	}
}
