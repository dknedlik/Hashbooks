package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"hashbooks/internal/model"
)

func TestSeedBuilderRoundTripAndSearch(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilder(dir)
	if err != nil {
		t.Fatalf("NewSeedBuilder: %v", err)
	}

	w1ID, err := b.AddWork(model.Work{
		Key:            "/works/OL893415W",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		Year:           1965,
		MedianPages:    688,
		SeedPopularity: 42000,
	})
	if err != nil {
		t.Fatalf("AddWork 1: %v", err)
	}
	w2ID, err := b.AddWork(model.Work{
		Key:            "/works/OL27448W",
		Title:          "The Hobbit",
		Authors:        []string{"J.R.R. Tolkien"},
		Year:           1937,
		MedianPages:    310,
		SeedPopularity: 38000,
	})
	if err != nil {
		t.Fatalf("AddWork 2: %v", err)
	}
	w3ID, err := b.AddWork(model.Work{
		Key:            "/works/OL99999W",
		Title:          "Obscure Pamphlet",
		Authors:        []string{"Anonymous"},
		Year:           1999,
		SeedPopularity: 1200,
	})
	if err != nil {
		t.Fatalf("AddWork 3: %v", err)
	}
	if w1ID != 1 || w2ID != 2 || w3ID != 3 {
		t.Fatalf("expected dense IDs 1,2,3; got %d,%d,%d", w1ID, w2ID, w3ID)
	}

	e1ID, err := b.AddEdition(model.Edition{
		WorkID:             w1ID,
		Title:              "Dune",
		Format:             model.FormatPrint,
		ISBN13:             "978-0-441-17271-9",
		ISBN10:             "0-441-17271-7",
		OpenLibraryKey:     "/books/OL7353617M",
		PageCount:          688,
		Publisher:          "Ace",
		PublishYear:        1990,
		Language:           "eng",
		OpenLibraryCoverID: 12345,
		Contributors:       []model.Contributor{{Name: "John Schoenherr", Role: "illustrator"}},
	})
	if err != nil {
		t.Fatalf("AddEdition 1: %v", err)
	}
	e2ID, err := b.AddEdition(model.Edition{
		WorkID:         w2ID,
		Title:          "The Hobbit",
		Format:         model.FormatPrint,
		ISBN13:         "9780547928227",
		OpenLibraryKey: "/books/OL26331930M",
		PageCount:      300,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("AddEdition 2: %v", err)
	}
	if e1ID != 1 || e2ID != 2 {
		t.Fatalf("expected dense edition IDs 1,2; got %d,%d", e1ID, e2ID)
	}

	if err := b.AddWorkMeta(model.WorkMeta{
		WorkID:      w1ID,
		Subtitle:    "Book One of the Dune Chronicles",
		Description: "Set on the desert planet Arrakis.",
		SeriesName:  "Dune",
		Subjects:    []string{"Science fiction", "Arrakis"},
	}); err != nil {
		t.Fatalf("AddWorkMeta 1: %v", err)
	}
	// Empty WorkMeta should be ignored gracefully.
	if err := b.AddWorkMeta(model.WorkMeta{WorkID: w2ID}); err != nil {
		t.Fatalf("AddWorkMeta empty: %v", err)
	}

	stats, err := b.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stats.Works != 3 || stats.Editions != 2 || stats.WorkMetas != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if stats.SnapshotBytes <= 0 || stats.LSN != 6 {
		t.Fatalf("unexpected snapshot size/lsn: %+v", stats)
	}

	// Verify directory inspection and full semantic backup verification.
	report, err := InspectDir(dir)
	if err != nil {
		t.Fatalf("InspectDir: %v", err)
	}
	if !report.SnapshotExists || !report.SnapshotValid || report.WALBytes != 0 || report.WALCorruptOffset != -1 {
		t.Fatalf("unexpected InspectDir report: %+v", report)
	}
	lsn, err := VerifyBackup(dir)
	if err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if lsn != stats.LSN {
		t.Fatalf("VerifyBackup LSN %d != stats LSN %d", lsn, stats.LSN)
	}

	// Reopen with store.Open and validate records, invariants, and search.
	s, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	gotW1, ok := s.GetWork(w1ID)
	if !ok || gotW1.Title != "Dune" || gotW1.SeedPopularity != 42000 || gotW1.Year != 1965 || !slices.Equal(gotW1.Authors, []string{"Frank Herbert"}) {
		t.Fatalf("unexpected work 1: ok=%v %+v", ok, gotW1)
	}
	byKey, ok := s.FindWorkByKey("/works/OL27448W")
	if !ok || byKey.ID != w2ID || byKey.SeedPopularity != 38000 {
		t.Fatalf("unexpected FindWorkByKey: ok=%v %+v", ok, byKey)
	}
	gotMeta, ok := s.GetWorkMeta(w1ID)
	if !ok || gotMeta.SeriesName != "Dune" || gotMeta.Description != "Set on the desert planet Arrakis." {
		t.Fatalf("unexpected work meta 1: ok=%v %+v", ok, gotMeta)
	}
	if _, ok := s.GetWorkMeta(w2ID); ok {
		t.Fatalf("expected sparse WorkMeta (no entry for work 2)")
	}
	if eds := s.ListEditions(w3ID); len(eds) != 0 {
		t.Fatalf("expected 0 editions for work 3, got %d", len(eds))
	}

	// Full-text and ISBN lookups must work immediately after Open.
	hits := s.SearchWorks("dune herbert", 10)
	if len(hits) == 0 || hits[0].ID != w1ID {
		t.Fatalf("SearchWorks(dune herbert) = %+v, want work 1 first", hits)
	}
	edByISBN13, ok := s.FindEditionByISBN("9780441172719")
	if !ok || edByISBN13.ID != e1ID || edByISBN13.WorkID != w1ID {
		t.Fatalf("FindEditionByISBN(13): ok=%v %+v", ok, edByISBN13)
	}
	edByISBN10, ok := s.FindEditionByISBN("0441172717")
	if !ok || edByISBN10.ID != e1ID {
		t.Fatalf("FindEditionByISBN(10): ok=%v %+v", ok, edByISBN10)
	}
	edByOL, ok := s.FindEditionByOpenLibraryKey("/books/OL7353617M")
	if !ok || edByOL.ID != e1ID {
		t.Fatalf("FindEditionByOpenLibraryKey: ok=%v %+v", ok, edByOL)
	}

	// Incremental writes on top of the seeded snapshot must continue LSN cleanly.
	w4, err := s.PutWork(model.Work{Key: "/works/OL11111W", Title: "Post-Seed Book", Authors: []string{"Writer"}})
	if err != nil {
		t.Fatalf("PutWork after Open: %v", err)
	}
	if w4.ID != 4 || s.LSN() != stats.LSN+1 {
		t.Fatalf("expected ID 4 and LSN %d, got ID %d LSN %d", stats.LSN+1, w4.ID, s.LSN())
	}
}

func TestSeedBuilderRefusesPopulatedDirectory(t *testing.T) {
	t.Run("existing snapshot.bin", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "snapshot.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	})

	t.Run("existing snapshot.prev.bin", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "snapshot.prev.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	})

	t.Run("non-empty wal.log", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wal.log"), []byte{1, 2, 3}, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	})

	t.Run("empty wal.log allowed", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		b, err := NewSeedBuilder(dir)
		if err != nil {
			t.Fatalf("expected empty wal.log to be allowed, got %v", err)
		}
		_ = b.Abort()
	})

	t.Run("populated store after PutWork", func(t *testing.T) {
		dir := t.TempDir()
		s, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutWork(model.Work{Title: "Existing"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict for store with WAL, got %v", err)
		}
	})

	t.Run("locked empty store refused until closed", func(t *testing.T) {
		dir := t.TempDir()
		s, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
			_ = s.Close()
			t.Fatalf("expected ErrConflict when empty store holds LOCK, got %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		b, err := NewSeedBuilder(dir)
		if err != nil {
			t.Fatalf("expected NewSeedBuilder to succeed after store Close, got %v", err)
		}
		_ = b.Abort()
	})
}

func TestSeedBuilderPhaseAndValidationRules(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Abort() }()

	// Edition referencing missing work.
	if _, err := b.AddEdition(model.Edition{WorkID: 1, Title: "Orphan"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for orphan edition, got %v", err)
	}

	// Add valid work.
	w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "First"})
	if err != nil || w1 != 1 {
		t.Fatalf("AddWork 1: id=%d err=%v", w1, err)
	}
	// Duplicate work key rejected.
	if _, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Dup"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate work key, got %v", err)
	}
	// Invalid work title rejected.
	if _, err := b.AddWork(model.Work{Title: "   "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for blank title, got %v", err)
	}
	// Non-matching explicit ID rejected.
	if _, err := b.AddWork(model.Work{ID: 99, Title: "Wrong ID"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for wrong work ID, got %v", err)
	}

	// Add valid edition.
	e1, err := b.AddEdition(model.Edition{WorkID: w1, ISBN13: "9780441172719", OpenLibraryKey: "/books/OL1M"})
	if err != nil || e1 != 1 {
		t.Fatalf("AddEdition 1: id=%d err=%v", e1, err)
	}
	// Duplicate ISBN rejected.
	if _, err := b.AddEdition(model.Edition{WorkID: w1, ISBN13: "978-0-441-17271-9"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate ISBN13, got %v", err)
	}
	// Duplicate OpenLibraryKey rejected.
	if _, err := b.AddEdition(model.Edition{WorkID: w1, OpenLibraryKey: "/books/OL1M"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate OL key, got %v", err)
	}
	// Invalid WorkID rejected.
	if _, err := b.AddEdition(model.Edition{WorkID: 2, Title: "Bad parent"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for bad WorkID, got %v", err)
	}

	// Adding a work after an edition must be rejected.
	if _, err := b.AddWork(model.Work{Key: "/works/OL2W", Title: "Late Work"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for work after edition, got %v", err)
	}

	// Classification inside AddWorkMeta rejected.
	if err := b.AddWorkMeta(model.WorkMeta{
		WorkID:         w1,
		Description:    "Desc",
		Classification: model.Classification{Source: model.ClassificationCurated},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for classification in WorkMeta, got %v", err)
	}

	// Valid WorkMeta followed by duplicate WorkID rejected.
	if err := b.AddWorkMeta(model.WorkMeta{WorkID: w1, Description: "Desc"}); err != nil {
		t.Fatalf("AddWorkMeta: %v", err)
	}
	if err := b.AddWorkMeta(model.WorkMeta{WorkID: w1, Description: "Dup"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for non-ascending WorkMeta ID, got %v", err)
	}
	// Adding an edition after WorkMeta must be rejected.
	if _, err := b.AddEdition(model.Edition{WorkID: w1, Title: "Late Ed"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for edition after WorkMeta, got %v", err)
	}
}

func TestSeedBuilderRejectsUsersDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "users"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for empty users/ dir, got %v", err)
	}
	shard := filepath.Join(dir, "users", "1")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard, "1.0000000000000001.bin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSeedBuilder(dir); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for populated users/ dir, got %v", err)
	}
}
