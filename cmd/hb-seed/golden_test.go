package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

func makeTinyJPEG(t *testing.T, c color.RGBA) ([]byte, [32]byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 12))
	for y := range 12 {
		for x := range 8 {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	data := buf.Bytes()
	return data, sha256.Sum256(data)
}

func writeFileMust(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func marshalJSONL(t *testing.T, recs []map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func TestGoldenImportEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	coversRoot := filepath.Join(tmp, "covers-root")
	outDir := filepath.Join(tmp, "out-l1")
	jsonlPath := filepath.Join(tmp, "golden_catalog_v1.jsonl")

	// Three distinct JPEGs plus one byte-identical duplicate under a different relative path.
	jpgDune, shaDune := makeTinyJPEG(t, color.RGBA{R: 210, G: 140, B: 60, A: 255})
	jpgSE, shaSE := makeTinyJPEG(t, color.RGBA{R: 30, G: 90, B: 160, A: 255})
	jpgIDFree, shaIDFree := makeTinyJPEG(t, color.RGBA{R: 40, G: 150, B: 80, A: 255})

	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "dune.jpg"), jpgDune)
	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "dune-dup.jpg"), jpgDune)
	writeFileMust(t, filepath.Join(coversRoot, "covers-se-style-b", "se-book.jpg"), jpgSE)
	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "idfree.jpg"), jpgIDFree)

	// Sanity-check test ISBNs.
	const (
		isbnDuneBest  = "9780441172719"
		isbnDune10Dup = "0441172717"    // ISBN-10 for Dune -> dedups against isbnDuneBest
		isbn979No10   = "9798212000000" // 979 prefix -> must NOT derive ISBN-10
		isbnContended = "9780553293357" // rank 1 owns, rank 2 loses & falls back
		isbnFallback  = "9780134685991"
		isbnOdyssey   = "9780140268867"
		isbnInvalid   = "9780000000000" // bad check digit
	)
	for _, s := range []string{isbnDuneBest, isbn979No10, isbnContended, isbnFallback, isbnOdyssey} {
		if _, ok := model.NormalizeISBN13(s); !ok {
			t.Fatalf("test ISBN %s is invalid", s)
		}
	}
	if n13, ok := model.ISBN10To13(isbnDune10Dup); !ok || n13 != isbnDuneBest {
		t.Fatalf("expected ISBN-10 %s -> %s, got %q (%v)", isbnDune10Dup, isbnDuneBest, n13, ok)
	}
	if _, ok := model.NormalizeISBN13(isbnInvalid); ok {
		t.Fatalf("expected %s to be invalid", isbnInvalid)
	}

	profileDune := model.DemandDemanding | model.PacePropulsive | model.ContinuityCumulative | model.EmotionalWeightHeavy
	toneDune := model.ToneAtmospheric | model.ToneTense
	gsfDune := model.GenreSciFi | model.GenreAdventure | model.GenreShortStories | model.GenreNatureTravel | model.GenreArtsCulture | model.GenreSocietyPolitics
	genreDune := model.GenreFiction | gsfDune

	// Intentionally put rank 2 BEFORE rank 1 to prove ascending-rank ISBN ownership works out of file order.
	recs := []map[string]any{
		{
			"rank":                 2,
			"canon_key":            "/works/OL2W",
			"title":                "Contender Loses Preferred",
			"authors":              []string{"Isaac Asimov"},
			"year":                 1951,
			"best_print_isbn13":    isbnContended,
			"isbns":                []string{isbnContended, isbnFallback, isbnInvalid},
			"median_pages":         255,
			"kind":                 "Fiction",
			"gsf_labels":           []string{"SciFi"},
			"demand":               "",
			"pace":                 "Propulsive",
			"continuity":           "",
			"emotional_weight":     "",
			"tones":                []string{"Witty"},
			"reading_profile_u8":   int(model.PacePropulsive),
			"tone_mask_u8":         int(model.ToneWitty),
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenreSciFi),
			"gsf_mask_u32":         int(model.GenreSciFi),
			"cover_file":           "covers-l/dune-dup.jpg", // distinct path, duplicate bytes
		},
		{
			"rank":                 1,
			"canon_key":            "/works/OL1W",
			"merged_ol_keys":       []string{"/works/OL1W", "/works/OL101W", "/works/OL101W", "OL102W"},
			"title":                "Dune",
			"authors":              []string{"Frank Herbert"},
			"year":                 1965,
			"best_print_isbn13":    isbnDuneBest,
			"isbns":                []string{isbnDune10Dup, isbnContended, isbn979No10},
			"median_pages":         412,
			"cover_id":             99901,
			"cover_file":           "covers-l/dune.jpg",
			"description":          "Desert planet politics.",
			"subjects":             []string{"Science fiction", "Ecology"},
			"series":               []string{"Dune #1"},
			"kind":                 "Fiction",
			"gsf_labels":           []string{"SciFi", "Adventure", "ShortStories", "Nature/Travel", "Arts/Culture", "Society/Politics"},
			"demand":               "Demanding",
			"pace":                 "Propulsive",
			"continuity":           "Cumulative",
			"emotional_weight":     "Heavy",
			"tones":                []string{"Atmospheric", "Tense"},
			"reading_profile_u8":   int(profileDune),
			"tone_mask_u8":         int(toneDune),
			"genre_theme_mask_u32": int(genreDune),
			"gsf_mask_u32":         int(gsfDune),
		},
		{
			"rank":                 3,
			"canon_key":            "loc:2024001234",
			"title":                "Local History Monograph",
			"authors":              []string{"Pat Historian"},
			"year":                 0,
			"isbns":                []string{},
			"median_pages":         180,
			"cover_id":             12345,
			"cover_file":           "covers-l/idfree.jpg", // identifier-free WITH verified cover!
			"description":          "Archival monograph.",
			"subjects":             []string{"History"},
			"kind":                 "Nonfiction",
			"gsf_labels":           []string{"History"},
			"demand":               "Accessible",
			"pace":                 "Unhurried",
			"continuity":           "DipIn",
			"emotional_weight":     "Gentle",
			"tones":                []string{"Reflective"},
			"reading_profile_u8":   int(model.DemandAccessible | model.PaceUnhurried | model.ContinuityDipIn | model.EmotionalWeightGentle),
			"tone_mask_u8":         int(model.ToneReflective),
			"genre_theme_mask_u32": int(model.GenreNonfiction | model.GenreHistory),
			"gsf_mask_u32":         int(model.GenreHistory),
		},
		{
			"rank":                 4,
			"canon_key":            "se:jane-austen/persuasion",
			"title":                "Persuasion",
			"authors":              []string{"Jane Austen"},
			"year":                 1817,
			"median_pages":         249,
			"cover_file":           "covers-se-style-b/se-book.jpg",
			"series":               []string{"Regency Collection, Book 2"},
			"kind":                 "Fiction",
			"gsf_labels":           []string{"Romance"},
			"reading_profile_u8":   0,
			"tone_mask_u8":         0,
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenreRomance),
			"gsf_mask_u32":         int(model.GenreRomance),
		},
		{
			"rank":                 5,
			"canon_key":            "/works/OL36084206W",
			"title":                "Blank Profile Row",
			"authors":              []string{"Unknown Author"},
			"year":                 2020,
			"kind":                 "",
			"gsf_labels":           []string{"Essays"},
			"demand":               "",
			"pace":                 "",
			"continuity":           "",
			"emotional_weight":     "",
			"tones":                []string{},
			"reading_profile_u8":   0,
			"tone_mask_u8":         0,
			"genre_theme_mask_u32": int(model.GenreEssays),
			"gsf_mask_u32":         int(model.GenreEssays),
		},
		{
			"rank":                 6,
			"canon_key":            "/works/OL600W",
			"title":                "The Odyssey",
			"authors":              []string{"Homer"},
			"year":                 -700,
			"best_print_isbn13":    isbnOdyssey,
			"cover_file":           "covers-l/dune.jpg", // cached path dedup
			"kind":                 "Fiction",
			"gsf_labels":           []string{"Poetry"},
			"reading_profile_u8":   0,
			"tone_mask_u8":         0,
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenrePoetry),
			"gsf_mask_u32":         int(model.GenrePoetry),
		},
	}

	rawJSONL := marshalJSONL(t, recs)
	writeFileMust(t, jsonlPath, rawJSONL)
	wantFileSHA := sha256.Sum256(rawJSONL)

	m, err := run(Config{
		GoldenPath:       jsonlPath,
		GoldenCoversRoot: coversRoot,
		OutL1Dir:         outDir,
		Progress:         0,
	})
	if err != nil {
		t.Fatalf("run golden import: %v", err)
	}

	// Verify manifest counts & SHA-256.
	if m.Golden == nil || m.L1 == nil {
		t.Fatalf("expected Golden and L1 manifest sections, got %+v", m)
	}
	g := m.Golden
	if g.SourceSHA256 != hex.EncodeToString(wantFileSHA[:]) {
		t.Fatalf("source sha256 mismatch: got %s want %s", g.SourceSHA256, hex.EncodeToString(wantFileSHA[:]))
	}
	if g.Works != 6 {
		t.Fatalf("works=%d, want 6", g.Works)
	}
	if g.Aliases != 2 { // OL101W (deduped) + OL102W (normalized); self-dup OL1W skipped
		t.Fatalf("aliases=%d, want 2", g.Aliases)
	}
	if g.OLWorks != 4 || g.SPLLOCWorks != 1 || g.SENetNewWorks != 1 {
		t.Fatalf("key breakdown mismatch: ol=%d loc=%d se=%d", g.OLWorks, g.SPLLOCWorks, g.SENetNewWorks)
	}
	if g.BCWorks != 1 || g.ZeroYearWorks != 1 || g.BlankProfileWorks != 3 || g.AllBlankTaxonomyWorks != 0 {
		t.Fatalf("work stats mismatch: bc=%d zero=%d blank_profile=%d all_blank=%d",
			g.BCWorks, g.ZeroYearWorks, g.BlankProfileWorks, g.AllBlankTaxonomyWorks)
	}
	if g.ContendedISBNsSkipped != 1 {
		t.Fatalf("contended_isbns_skipped=%d, want 1", g.ContendedISBNsSkipped)
	}
	if g.InvalidISBNsSkipped != 1 {
		t.Fatalf("invalid_isbns_skipped=%d, want 1", g.InvalidISBNsSkipped)
	}
	if g.IdentifierFreeEditions != 3 { // loc, se, blank-profile
		t.Fatalf("identifier_free_editions=%d, want 3", g.IdentifierFreeEditions)
	}
	if g.IdentifierFreeCoveredEds != 2 { // loc + se
		t.Fatalf("identifier_free_covered_editions=%d, want 2", g.IdentifierFreeCoveredEds)
	}
	if g.UniqueISBN13s != 5 { // duneBest, contended, 979, fallback, odyssey
		t.Fatalf("unique_isbn13s=%d, want 5", g.UniqueISBN13s)
	}
	if g.UniqueISBN10s != 4 { // 979 must NOT produce ISBN-10
		t.Fatalf("unique_isbn10s=%d, want 4", g.UniqueISBN10s)
	}
	if g.DuplicateISBN10sSkipped != 0 {
		t.Fatalf("duplicate_isbn10s_skipped=%d, want 0", g.DuplicateISBN10sSkipped)
	}
	if g.UniqueCoverSHA256s != 3 {
		t.Fatalf("unique_cover_sha256s=%d, want 3", g.UniqueCoverSHA256s)
	}
	if g.CoversDeduped != 2 { // dune-dup.jpg (same SHA) + cached dune.jpg on Odyssey
		t.Fatalf("covers_deduped=%d, want 2", g.CoversDeduped)
	}
	if g.CoversLinked+g.CoversCopied != 3 {
		t.Fatalf("expected 3 published covers, got linked=%d copied=%d", g.CoversLinked, g.CoversCopied)
	}

	// Verify seed-manifest.json on disk.
	diskBytes, err := os.ReadFile(filepath.Join(outDir, "seed-manifest.json"))
	if err != nil {
		t.Fatalf("read seed-manifest.json: %v", err)
	}
	var diskManifest Manifest
	if err := json.Unmarshal(diskBytes, &diskManifest); err != nil {
		t.Fatalf("unmarshal seed-manifest.json: %v", err)
	}
	if diskManifest.Golden == nil || diskManifest.Golden.Works != 6 {
		t.Fatalf("unexpected disk manifest: %+v", diskManifest)
	}

	// Verify published cover files exist as non-empty regular files.
	for _, sum := range [][32]byte{shaDune, shaSE, shaIDFree} {
		h := hex.EncodeToString(sum[:])
		p := filepath.Join(outDir, "covers", h[:2], h+".jpg")
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("missing cover %s: %v", p, err)
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			t.Fatalf("invalid cover file %s: mode=%v size=%d", p, fi.Mode(), fi.Size())
		}
	}

	// Round-trip via store.Open and VerifyInvariants.
	s, err := store.Open(outDir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}
	}()
	if err := s.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}

	// Check LookupWorkByKeyOrAlias and Classified == false on every work.
	s.ViewCatalog(func(cv store.CatalogView) {
		duneID, ok := cv.LookupWorkByKeyOrAlias("/works/OL1W")
		if !ok {
			t.Fatalf("OL1W missing")
		}
		for _, alias := range []string{"/works/OL101W", "/works/OL102W"} {
			gotID, ok := cv.LookupWorkByKeyOrAlias(alias)
			if !ok || gotID != duneID {
				t.Fatalf("alias %s -> (%d, %v), want (%d, true)", alias, gotID, ok, duneID)
			}
		}
		num, ok := cv.WorkNumeric(duneID)
		if !ok || num.Classified {
			t.Fatalf("expected Dune unclassified, got %+v (%v)", num, ok)
		}
		if num.GenreThemes != genreDune || num.ReadingProfile != profileDune || num.ToneMask != toneDune {
			t.Fatalf("Dune taxonomy mismatch: %+v", num)
		}

		odyID, ok := cv.LookupWorkByKeyOrAlias("/works/OL600W")
		if !ok {
			t.Fatalf("OL600W missing")
		}
		odyNum, ok := cv.WorkNumeric(odyID)
		if !ok || odyNum.Year != -700 || odyNum.Classified {
			t.Fatalf("Odyssey mismatch: %+v (%v)", odyNum, ok)
		}

		blankID, ok := cv.LookupWorkByKeyOrAlias("/works/OL36084206W")
		if !ok {
			t.Fatalf("OL36084206W missing")
		}
		blankNum, ok := cv.WorkNumeric(blankID)
		if !ok || blankNum.ReadingProfile != 0 || blankNum.ToneMask != 0 || blankNum.GenreThemes != model.GenreEssays {
			t.Fatalf("blank profile row mismatch: %+v", blankNum)
		}
	})

	// Check Dune WorkMeta + merged aliases + 979 edition has no ISBN-10 + SeedPopularity monotonic.
	duneWork, ok := s.FindWorkByKeyOrAlias("/works/OL1W")
	if !ok {
		t.Fatalf("FindWorkByKeyOrAlias OL1W failed")
	}
	if !slices.Equal(duneWork.MergedOLKeys, []string{"/works/OL101W", "/works/OL102W"}) {
		t.Fatalf("MergedOLKeys=%v", duneWork.MergedOLKeys)
	}
	if duneWork.SeedPopularity != math.MaxUint16 {
		t.Fatalf("rank 1 pop=%d, want %d", duneWork.SeedPopularity, math.MaxUint16)
	}
	duneMeta, ok := s.GetWorkMeta(duneWork.ID)
	if !ok || duneMeta.SeriesName != "Dune" || duneMeta.SeriesPosition != "1" || duneMeta.Description != "Desert planet politics." {
		t.Fatalf("unexpected Dune WorkMeta: %+v (%v)", duneMeta, ok)
	}
	ed979, ok := s.FindEditionByISBN(isbn979No10)
	if !ok || ed979.WorkID != duneWork.ID || ed979.ISBN10 != "" || ed979.CoverSHA256 != shaDune {
		t.Fatalf("unexpected 979 edition: %+v (%v)", ed979, ok)
	}

	// Rank 1 owns contended ISBN; rank 2 fell back to isbnFallback.
	contEd, ok := s.FindEditionByISBN(isbnContended)
	if !ok || contEd.WorkID != duneWork.ID {
		t.Fatalf("expected rank 1 (Dune %d) to own %s, got %+v (%v)", duneWork.ID, isbnContended, contEd, ok)
	}
	rank2Work, ok := s.FindWorkByKeyOrAlias("/works/OL2W")
	if !ok {
		t.Fatalf("OL2W missing")
	}
	rank2Eds := s.ListEditions(rank2Work.ID)
	if len(rank2Eds) != 1 || rank2Eds[0].ISBN13 != isbnFallback || rank2Eds[0].CoverSHA256 != shaDune {
		t.Fatalf("unexpected rank 2 editions: %+v", rank2Eds)
	}

	// Identifier-free loc: work kept its verified cover & CoverID!
	locWork, ok := s.FindWorkByKeyOrAlias("loc:2024001234")
	if !ok {
		t.Fatalf("loc work missing")
	}
	locEds := s.ListEditions(locWork.ID)
	if len(locEds) != 1 || locEds[0].ISBN13 != "" || locEds[0].CoverSHA256 != shaIDFree || locEds[0].OpenLibraryCoverID != 12345 {
		t.Fatalf("unexpected loc identifier-free edition: %+v", locEds)
	}

	// Standard Ebooks se: work kept its cover & parsed series.
	seWork, ok := s.FindWorkByKeyOrAlias("se:jane-austen/persuasion")
	if !ok {
		t.Fatalf("se work missing")
	}
	seEds := s.ListEditions(seWork.ID)
	if len(seEds) != 1 || seEds[0].CoverSHA256 != shaSE {
		t.Fatalf("unexpected se edition: %+v", seEds)
	}
	seMeta, ok := s.GetWorkMeta(seWork.ID)
	if !ok || seMeta.SeriesName != "Regency Collection" || seMeta.SeriesPosition != "2" {
		t.Fatalf("unexpected se WorkMeta: %+v (%v)", seMeta, ok)
	}

	// Rank 6 (Odyssey) has lowest SeedPopularity (1).
	odyWork, ok := s.FindWorkByKeyOrAlias("/works/OL600W")
	if !ok || odyWork.SeedPopularity != 1 || odyWork.Year != -700 {
		t.Fatalf("unexpected Odyssey work: %+v (%v)", odyWork, ok)
	}
}

func TestGoldenRejectsHostileInputs(t *testing.T) {
	jpg, _ := makeTinyJPEG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})

	t.Run("missing_reading_profile_u8", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Missing Profile",
			"tone_mask_u8": 0, "genre_theme_mask_u32": 0, "gsf_mask_u32": 0,
		}}, nil, "missing required reading_profile_u8")
	})

	t.Run("null_reading_profile_u8", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Null Profile",
			"reading_profile_u8": nil, "tone_mask_u8": 0, "genre_theme_mask_u32": 0, "gsf_mask_u32": 0,
		}}, nil, "missing required reading_profile_u8")
	})

	t.Run("missing_tone_mask_u8", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Missing Tone",
			"reading_profile_u8": 0, "genre_theme_mask_u32": 0, "gsf_mask_u32": 0,
		}}, nil, "missing required tone_mask_u8")
	})

	t.Run("missing_genre_theme_mask_u32", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Missing Genre",
			"reading_profile_u8": 0, "tone_mask_u8": 0, "gsf_mask_u32": 0,
		}}, nil, "missing required genre_theme_mask_u32")
	})

	t.Run("missing_gsf_mask_u32", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Missing GSF",
			"reading_profile_u8": 0, "tone_mask_u8": 0, "genre_theme_mask_u32": 0,
		}}, nil, "missing required gsf_mask_u32")
	})

	t.Run("bitmask_mismatch_profile", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Bad Profile",
			"demand": "Accessible", "reading_profile_u8": 2,
		}}), nil, "reading_profile_u8 mismatch")
	})

	t.Run("bitmask_mismatch_tone", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Bad Tone",
			"tones": []string{"Witty"}, "tone_mask_u8": 1,
		}}), nil, "tone_mask_u8 mismatch")
	})

	t.Run("tone_too_many_bits", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Three Tones",
			"tones": []string{"Atmospheric", "Hopeful", "Witty"}, "tone_mask_u8": 0x13,
		}}), nil, "2-tone limit")
	})

	t.Run("tone_out_of_range", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Tone OOR",
			"tone_mask_u8": 0x20,
		}}), nil, "out of range")
	})

	t.Run("genre_mask_out_of_range", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Genre OOR",
			"genre_theme_mask_u32": 0x08000000,
		}}), nil, "out of range")
	})

	t.Run("gsf_mask_mismatch", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "GSF Mismatch",
			"kind": "Fiction", "gsf_labels": []string{"SciFi"},
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenreSciFi),
			"gsf_mask_u32":         int(model.GenreFantasy),
		}}), nil, "gsf_mask_u32 mismatch")
	})

	t.Run("gsf_mask_has_kind_bit", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "GSF Kind Bit",
			"kind": "Fiction", "gsf_labels": []string{"SciFi"},
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenreSciFi),
			"gsf_mask_u32":         int(model.GenreFiction | model.GenreSciFi),
		}}), nil, "kind bits")
	})

	t.Run("cover_path_traversal", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Traversal",
			"cover_file": "../escape.jpg",
		}}), func(root string) {
			writeFileMust(t, filepath.Join(filepath.Dir(root), "escape.jpg"), jpg)
		}, "invalid cover path")
	})

	t.Run("cover_symlink_rejected", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Symlink",
			"cover_file": "covers-l/link.jpg",
		}}), func(root string) {
			target := filepath.Join(root, "covers-l", "real.jpg")
			writeFileMust(t, target, jpg)
			if err := os.Symlink(target, filepath.Join(root, "covers-l", "link.jpg")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		}, "symlink")
	})

	t.Run("cover_symlink_dir_rejected", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Symlink Dir",
			"cover_file": "linkdir/real.jpg",
		}}), func(root string) {
			realDir := filepath.Join(root, "covers-l")
			writeFileMust(t, filepath.Join(realDir, "real.jpg"), jpg)
			if err := os.Symlink(realDir, filepath.Join(root, "linkdir")); err != nil {
				t.Fatalf("symlink dir: %v", err)
			}
		}, "symlink")
	})

	t.Run("cover_non_jpeg_rejected", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Not JPEG",
			"cover_file": "covers-l/fake.jpg",
		}}), func(root string) {
			writeFileMust(t, filepath.Join(root, "covers-l", "fake.jpg"), []byte("not a jpeg at all"))
		}, "not a JPEG")
	})

	t.Run("cover_corrupt_jpeg_header_rejected", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Corrupt JPEG",
			"cover_file": "covers-l/corrupt.jpg",
		}}), func(root string) {
			writeFileMust(t, filepath.Join(root, "covers-l", "corrupt.jpg"), []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00})
		}, "invalid JPEG header")
	})

	t.Run("cover_truncated_jpeg_payload_rejected", func(t *testing.T) {
		truncated := slices.Clone(jpg[:len(jpg)-4])
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Truncated JPEG",
			"cover_file": "covers-l/trunc.jpg",
		}}), func(root string) {
			writeFileMust(t, filepath.Join(root, "covers-l", "trunc.jpg"), truncated)
		}, "invalid JPEG payload")
	})

	t.Run("cover_jpeg_dimension_bomb_rejected", func(t *testing.T) {
		bomb := slices.Clone(jpg)
		sofIdx := bytes.Index(bomb, []byte{0xFF, 0xC0})
		if sofIdx < 0 || sofIdx+9 >= len(bomb) {
			t.Fatalf("could not locate SOF0 marker in test JPEG")
		}
		// Overwrite height and width (big-endian uint16) to 10000x10000.
		bomb[sofIdx+5] = 0x27
		bomb[sofIdx+6] = 0x10
		bomb[sofIdx+7] = 0x27
		bomb[sofIdx+8] = 0x10
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{{
			"rank": 1, "canon_key": "/works/OL1W", "title": "Bomb JPEG",
			"cover_file": "covers-l/bomb.jpg",
		}}), func(root string) {
			writeFileMust(t, filepath.Join(root, "covers-l", "bomb.jpg"), bomb)
		}, "invalid JPEG dimensions")
	})

	t.Run("oversized_line_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		jsonlPath := filepath.Join(tmp, "huge.jsonl")
		f, err := os.Create(jsonlPath)
		if err != nil {
			t.Fatalf("create huge jsonl: %v", err)
		}
		prefix := []byte(`{"rank":1,"canon_key":"/works/OL1W","title":"`)
		if _, err := f.Write(prefix); err != nil {
			_ = f.Close()
			t.Fatalf("write prefix: %v", err)
		}
		pad := bytes.Repeat([]byte{'a'}, 1<<20)
		for written := len(prefix); written <= maxGoldenLineBytes+1; written += len(pad) {
			if _, err := f.Write(pad); err != nil {
				_ = f.Close()
				t.Fatalf("write pad: %v", err)
			}
		}
		if _, err := f.Write([]byte("\"}\n")); err != nil {
			_ = f.Close()
			t.Fatalf("write suffix: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close huge jsonl: %v", err)
		}
		_, err = run(Config{GoldenPath: jsonlPath, OutL1Dir: filepath.Join(tmp, "out"), Progress: 0})
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized line error, got %v", err)
		}
	})

	t.Run("duplicate_alias_canonical_collision", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{
			{"rank": 1, "canon_key": "/works/OL1W", "merged_ol_keys": []string{"/works/OL2W"}, "title": "First"},
			{"rank": 2, "canon_key": "/works/OL2W", "title": "Second"},
		}), nil, "duplicate")
	})

	t.Run("duplicate_alias_across_works", func(t *testing.T) {
		runGoldenExpectErr(t, withZeroMasks([]map[string]any{
			{"rank": 1, "canon_key": "/works/OL1W", "merged_ol_keys": []string{"/works/OL99W"}, "title": "First"},
			{"rank": 2, "canon_key": "/works/OL2W", "merged_ol_keys": []string{"/works/OL99W"}, "title": "Second"},
		}), nil, "duplicate")
	})

	t.Run("populated_out_l1_refused", func(t *testing.T) {
		tmp := t.TempDir()
		outDir := filepath.Join(tmp, "out")
		writeFileMust(t, filepath.Join(outDir, "snapshot.bin"), []byte("existing"))
		jsonlPath := filepath.Join(tmp, "g.jsonl")
		writeFileMust(t, jsonlPath, marshalJSONL(t, []map[string]any{
			{"rank": 1, "canon_key": "/works/OL1W", "title": "One"},
		}))
		_, err := run(Config{GoldenPath: jsonlPath, OutL1Dir: outDir, Progress: 0})
		if err == nil || !strings.Contains(err.Error(), "populated L1 directory") {
			t.Fatalf("expected populated target refusal, got %v", err)
		}
	})

	t.Run("invalid_non_ol_key", func(t *testing.T) {
		runGoldenExpectErr(t, []map[string]any{
			{"rank": 1, "canon_key": "se:bad key", "title": "Bad SE"},
		}, nil, "invalid non-OL canon_key")
	})

	t.Run("malformed_json", func(t *testing.T) {
		tmp := t.TempDir()
		jsonlPath := filepath.Join(tmp, "bad.jsonl")
		writeFileMust(t, jsonlPath, []byte("{not json\n"))
		_, err := run(Config{GoldenPath: jsonlPath, OutL1Dir: filepath.Join(tmp, "out"), Progress: 0})
		if err == nil || !strings.Contains(err.Error(), "malformed JSON") {
			t.Fatalf("expected malformed JSON error, got %v", err)
		}
	})

	t.Run("missing_title", func(t *testing.T) {
		tmp := t.TempDir()
		jsonlPath := filepath.Join(tmp, "notitle.jsonl")
		writeFileMust(t, jsonlPath, marshalJSONL(t, []map[string]any{
			{"rank": 1, "canon_key": "/works/OL1W", "title": "  "},
		}))
		_, err := run(Config{GoldenPath: jsonlPath, OutL1Dir: filepath.Join(tmp, "out"), Progress: 0})
		if err == nil || !strings.Contains(err.Error(), "missing title") {
			t.Fatalf("expected missing title error, got %v", err)
		}
	})

	t.Run("empty_jsonl_refused", func(t *testing.T) {
		tmp := t.TempDir()
		jsonlPath := filepath.Join(tmp, "empty.jsonl")
		writeFileMust(t, jsonlPath, []byte("\n  \n"))
		_, err := run(Config{GoldenPath: jsonlPath, OutL1Dir: filepath.Join(tmp, "out"), Progress: 0})
		if err == nil || !strings.Contains(err.Error(), "empty 0-work JSONL") {
			t.Fatalf("expected empty JSONL refusal, got %v", err)
		}
	})

	t.Run("flag_validation", func(t *testing.T) {
		cases := []Config{
			{GoldenPath: "g.jsonl"},
			{GoldenPath: "g.jsonl", OutL1Dir: "out", WorksPath: "w.gz"},
			{GoldenCoversRoot: "covers", WorksPath: "w.gz", EditionsPath: "e.gz", OutL1Dir: "out"},
		}
		for i, c := range cases {
			if err := validateConfig(&c); err == nil {
				t.Fatalf("case %d expected validation error for %+v", i, c)
			}
		}
	})

	t.Run("duplicate_canon_collision", func(t *testing.T) {
		_, err := runGoldenWith(t, withZeroMasks([]map[string]any{
			{"rank": 1, "canon_key": "/works/OL1W", "title": "First"},
			{"rank": 2, "canon_key": "/works/OL1W", "title": "Dup"},
		}), nil)
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	})
}

func withZeroMasks(recs []map[string]any) []map[string]any {
	out := make([]map[string]any, len(recs))
	for i, r := range recs {
		cp := make(map[string]any, len(r)+4)
		for k, v := range r {
			cp[k] = v
		}
		for _, k := range []string{"reading_profile_u8", "tone_mask_u8", "genre_theme_mask_u32", "gsf_mask_u32"} {
			if _, ok := cp[k]; !ok {
				cp[k] = 0
			}
		}
		out[i] = cp
	}
	return out
}

func runGoldenWith(t *testing.T, recs []map[string]any, setupCovers func(root string)) (Manifest, error) {
	t.Helper()
	tmp := t.TempDir()
	coversRoot := ""
	if setupCovers != nil {
		coversRoot = filepath.Join(tmp, "covers-root")
		if err := os.MkdirAll(coversRoot, 0o755); err != nil {
			t.Fatalf("mkdir covers root: %v", err)
		}
		setupCovers(coversRoot)
	}
	jsonlPath := filepath.Join(tmp, "golden.jsonl")
	writeFileMust(t, jsonlPath, marshalJSONL(t, recs))
	return run(Config{
		GoldenPath:       jsonlPath,
		GoldenCoversRoot: coversRoot,
		OutL1Dir:         filepath.Join(tmp, "out"),
		Progress:         0,
	})
}

func runGoldenExpectErr(t *testing.T, recs []map[string]any, setupCovers func(root string), wantSubstr string) {
	t.Helper()
	_, err := runGoldenWith(t, recs, setupCovers)
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantSubstr)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("expected error containing %q, got %v", wantSubstr, err)
	}
}

func TestGoldenHelpers(t *testing.T) {
	if got := seedPopularityFromRank(1, 1); got != math.MaxUint16 {
		t.Fatalf("total=1: got %d", got)
	}
	if got := seedPopularityFromRank(0, 209971); got != math.MaxUint16 {
		t.Fatalf("rank=0 clamp: got %d", got)
	}
	if got := seedPopularityFromRank(1, 209971); got != math.MaxUint16 {
		t.Fatalf("rank=1: got %d", got)
	}
	if got := seedPopularityFromRank(209971, 209971); got != 1 {
		t.Fatalf("rank=total: got %d", got)
	}
	if got := seedPopularityFromRank(999999, 209971); got != 1 {
		t.Fatalf("rank>total clamp: got %d", got)
	}
	prev := uint16(math.MaxUint16)
	for r := uint64(1); r <= 209971; r += 1000 {
		cur := seedPopularityFromRank(r, 209971)
		if cur > prev {
			t.Fatalf("non-monotonic at rank %d: %d > %d", r, cur, prev)
		}
		prev = cur
	}

	seriesCases := []struct {
		in, wantName, wantPos string
	}{
		{"Dune #1", "Dune", "1"},
		{"Foundation, #3", "Foundation", "3"},
		{"Wheel of Time #0.5", "Wheel of Time", "0.5"},
		{"Harry Potter (Book 2)", "Harry Potter", "2"},
		{"The Expanse, Book 4", "The Expanse", "4"},
		{"Discworld", "Discworld", ""},
		{"Catch-22", "Catch-22", ""},
		{"Fahrenheit 451", "Fahrenheit 451", ""},
		// Width-changing Unicode lowercase mappings (İ expands 2->3 bytes, K shrinks 3->1 bytes).
		{"İstan Book 2", "İstan", "2"},
		{"İİ Vol. 4", "İİ", "4"},
		{"İ Book 1", "İ", "1"},
		{"Kelvin Volume 3", "Kelvin", "3"},
		{"İstan (BOOK 7)", "İstan", "7"},
		{"My Book Club Book 2", "My Book Club", "2"},
		{"Kelvin (İBook 2)", "Kelvin (İBook 2)", ""},
		{"", "", ""},
	}
	for _, tc := range seriesCases {
		name, pos := parseSeriesEntry(tc.in)
		if name != tc.wantName || pos != tc.wantPos {
			t.Fatalf("parseSeriesEntry(%q) = (%q, %q), want (%q, %q)", tc.in, name, pos, tc.wantName, tc.wantPos)
		}
	}
}

func TestGoldenCoverPublicationHardening(t *testing.T) {
	tmp := t.TempDir()
	coversRoot := filepath.Join(tmp, "covers-root")
	coversOut := filepath.Join(tmp, "out-covers")
	jpg, sha := makeTinyJPEG(t, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	otherJPG, _ := makeTinyJPEG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	hexStr := hex.EncodeToString(sha[:])
	shardDir := filepath.Join(coversOut, hexStr[:2])
	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		t.Fatalf("mkdir shard: %v", err)
	}
	dstPath := filepath.Join(shardDir, hexStr+".jpg")

	t.Run("link_rejects_swapped_source_inode", func(t *testing.T) {
		srcPath := filepath.Join(coversRoot, "swap.jpg")
		writeFileMust(t, srcPath, jpg)
		f, err := os.Open(srcPath)
		if err != nil {
			t.Fatalf("open src: %v", err)
		}
		origFI, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatalf("stat src: %v", err)
		}
		_ = f.Close()

		// Simulate pathname swap to a different inode with identical bytes before os.Link.
		swapped := filepath.Join(coversRoot, "swap-new.jpg")
		writeFileMust(t, swapped, jpg)
		if err := os.Rename(swapped, srcPath); err != nil {
			t.Fatalf("rename swap: %v", err)
		}

		localDst := filepath.Join(shardDir, "swap-dst.jpg")
		linked, copied, err := linkImmutableFile(srcPath, shardDir, localDst, origFI, sha, jpg)
		if err == nil || !strings.Contains(err.Error(), "changed during link") {
			t.Fatalf("expected inode-swap error, got linked=%v copied=%v err=%v", linked, copied, err)
		}
		if _, statErr := os.Lstat(localDst); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dst should not exist after failed swap check: %v", statErr)
		}
		assertNoTempCoverFiles(t, shardDir)
	})

	t.Run("link_rejects_same_inode_same_size_mutation", func(t *testing.T) {
		srcPath := filepath.Join(coversRoot, "inplace-mut.jpg")
		writeFileMust(t, srcPath, jpg)
		origFI, err := os.Stat(srcPath)
		if err != nil {
			t.Fatalf("stat orig: %v", err)
		}

		// Overwrite bytes in place with identical length to preserve both inode and size.
		mutated := slices.Clone(jpg)
		mutated[len(mutated)-1] ^= 0xFF
		if sha256.Sum256(mutated) == sha {
			t.Fatalf("mutated bytes unexpectedly matched original sha")
		}
		wf, err := os.OpenFile(srcPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open for in-place write: %v", err)
		}
		if _, err := wf.WriteAt(mutated, 0); err != nil {
			_ = wf.Close()
			t.Fatalf("write mutated bytes: %v", err)
		}
		if err := wf.Close(); err != nil {
			t.Fatalf("close mutated file: %v", err)
		}
		afterFI, err := os.Stat(srcPath)
		if err != nil {
			t.Fatalf("stat mutated: %v", err)
		}
		if !os.SameFile(origFI, afterFI) || afterFI.Size() != origFI.Size() {
			t.Fatalf("expected same inode and same size after in-place write")
		}

		localDst := filepath.Join(shardDir, "inplace-mut-dst.jpg")
		linked, copied, err := linkImmutableFile(srcPath, shardDir, localDst, origFI, sha, jpg)
		if err == nil || !strings.Contains(err.Error(), "sha256 changed during link") {
			t.Fatalf("expected sha256 mismatch error, got linked=%v copied=%v err=%v", linked, copied, err)
		}
		if linked || copied {
			t.Fatalf("expected linked=false copied=false, got linked=%v copied=%v", linked, copied)
		}
		if _, statErr := os.Lstat(localDst); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dst should not exist after failed digest check: %v", statErr)
		}
		assertNoTempCoverFiles(t, shardDir)
	})

	t.Run("link_rejects_symlink_swap", func(t *testing.T) {
		srcPath := filepath.Join(coversRoot, "sym-orig.jpg")
		target := filepath.Join(coversRoot, "sym-target.jpg")
		writeFileMust(t, srcPath, jpg)
		writeFileMust(t, target, jpg)
		origFI, err := os.Stat(srcPath)
		if err != nil {
			t.Fatalf("stat orig: %v", err)
		}
		if err := os.Remove(srcPath); err != nil {
			t.Fatalf("remove orig: %v", err)
		}
		if err := os.Symlink(target, srcPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		localDst := filepath.Join(shardDir, "sym-dst.jpg")
		_, _, err = linkImmutableFile(srcPath, shardDir, localDst, origFI, sha, jpg)
		if err == nil || !strings.Contains(err.Error(), "changed during link") {
			t.Fatalf("expected symlink-swap error, got %v", err)
		}
		assertNoTempCoverFiles(t, shardDir)
	})

	t.Run("existing_target_wrong_sha256_rejected", func(t *testing.T) {
		writeFileMust(t, filepath.Join(coversRoot, "real.jpg"), jpg)
		// Seed destination with wrong bytes of non-zero size (matching or differing).
		corrupt := slices.Clone(jpg)
		corrupt[len(corrupt)-1] ^= 0xFF
		if sha256.Sum256(corrupt) == sha {
			t.Fatalf("corrupt bytes unexpectedly matched sha")
		}
		writeFileMust(t, dstPath, corrupt)

		root, err := os.OpenRoot(coversRoot)
		if err != nil {
			t.Fatalf("open root: %v", err)
		}
		defer func() { _ = root.Close() }()

		cp := newCoverPublisher(coversRoot, root, coversOut)
		_, err = cp.publish("real.jpg")
		if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch error, got %v", err)
		}
		// Ensure existing file was not overwritten with valid bytes.
		gotBytes, err := os.ReadFile(dstPath)
		if err != nil || !bytes.Equal(gotBytes, corrupt) {
			t.Fatalf("existing target was modified: err=%v", err)
		}
		_ = otherJPG
	})

	t.Run("existing_target_matching_sha256_deduped", func(t *testing.T) {
		writeFileMust(t, filepath.Join(coversRoot, "real.jpg"), jpg)
		writeFileMust(t, dstPath, jpg)

		root, err := os.OpenRoot(coversRoot)
		if err != nil {
			t.Fatalf("open root: %v", err)
		}
		defer func() { _ = root.Close() }()

		cp := newCoverPublisher(coversRoot, root, coversOut)
		gotSHA, err := cp.publish("real.jpg")
		if err != nil {
			t.Fatalf("publish dedup: %v", err)
		}
		if gotSHA != sha || cp.deduped != 1 || cp.linksCreated != 0 || cp.copiesCreated != 0 {
			t.Fatalf("unexpected dedup result: sha=%x deduped=%d linked=%d copied=%d",
				gotSHA, cp.deduped, cp.linksCreated, cp.copiesCreated)
		}
		assertNoTempCoverFiles(t, shardDir)
	})

	t.Run("link_happy_path_leaves_no_temp", func(t *testing.T) {
		srcPath := filepath.Join(coversRoot, "happy.jpg")
		writeFileMust(t, srcPath, otherJPG)
		origFI, err := os.Stat(srcPath)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		localDst := filepath.Join(shardDir, "happy-dst.jpg")
		otherSHA := sha256.Sum256(otherJPG)
		linked, copied, err := linkImmutableFile(srcPath, shardDir, localDst, origFI, otherSHA, otherJPG)
		if err != nil {
			t.Fatalf("linkImmutableFile: %v", err)
		}
		if !linked && !copied {
			t.Fatalf("expected linked or copied")
		}
		assertNoTempCoverFiles(t, shardDir)
	})
}

func assertNoTempCoverFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cover-") {
			t.Fatalf("leftover temp cover file %q in %s", e.Name(), dir)
		}
	}
}

func TestGoldenAllBlankTaxonomyCount(t *testing.T) {
	recs := []map[string]any{
		{
			"rank": 1, "canon_key": "/works/OL1W", "title": "All Blank",
			"reading_profile_u8": 0, "tone_mask_u8": 0, "genre_theme_mask_u32": 0, "gsf_mask_u32": 0,
		},
		{
			"rank": 2, "canon_key": "/works/OL2W", "title": "Blank Profile Only (Has Genre)",
			"gsf_labels":         []string{"Essays"},
			"reading_profile_u8": 0, "tone_mask_u8": 0,
			"genre_theme_mask_u32": int(model.GenreEssays), "gsf_mask_u32": int(model.GenreEssays),
		},
		{
			"rank": 3, "canon_key": "/works/OL3W", "title": "Blank Profile Only (Has Tone)",
			"tones":              []string{"Witty"},
			"reading_profile_u8": 0, "tone_mask_u8": int(model.ToneWitty),
			"genre_theme_mask_u32": 0, "gsf_mask_u32": 0,
		},
	}
	m, err := runGoldenWith(t, recs, nil)
	if err != nil {
		t.Fatalf("runGoldenWith: %v", err)
	}
	if m.Golden.BlankProfileWorks != 3 {
		t.Fatalf("blank_profile_works=%d, want 3", m.Golden.BlankProfileWorks)
	}
	if m.Golden.AllBlankTaxonomyWorks != 1 {
		t.Fatalf("all_blank_taxonomy_works=%d, want 1", m.Golden.AllBlankTaxonomyWorks)
	}
}

func TestGoldenScanByOrderReadAt(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "order.jsonl")
	line1 := "{\"rank\":3,\"canon_key\":\"/works/OL3W\",\"title\":\"Third\"}\r\n"
	line2 := "   {\"rank\":1,\"canon_key\":\"/works/OL1W\",\"title\":\"First\"}   \n"
	line3 := "{\"rank\":2,\"canon_key\":\"/works/OL2W\",\"title\":\"Second\"}" // no trailing newline
	writeFileMust(t, path, []byte(line1+line2+line3))

	order := []goldenLineOrder{
		{offset: int64(len(line1)), length: int64(len(line2)), lineNum: 2, workIdx: 1, rank: 1},
		{offset: int64(len(line1) + len(line2)), length: int64(len(line3)), lineNum: 3, workIdx: 2, rank: 2},
		{offset: 0, length: int64(len(line1)), lineNum: 1, workIdx: 0, rank: 3},
	}
	var got []string
	if err := scanGoldenJSONLByOrder(path, order, func(item goldenLineOrder, rec *goldenRecord) error {
		got = append(got, rec.CanonKey)
		return nil
	}); err != nil {
		t.Fatalf("scanGoldenJSONLByOrder: %v", err)
	}
	want := []string{"/works/OL1W", "/works/OL2W", "/works/OL3W"}
	if !slices.Equal(got, want) {
		t.Fatalf("got order %v, want %v", got, want)
	}

	// Reject out-of-bounds lengths cleanly.
	for _, badLen := range []int64{0, -1, maxGoldenLineBytes + 1} {
		err := scanGoldenJSONLByOrder(path, []goldenLineOrder{{offset: 0, length: badLen, lineNum: 1}}, func(goldenLineOrder, *goldenRecord) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "out of bounds") {
			t.Fatalf("badLen=%d: expected out of bounds error, got %v", badLen, err)
		}
	}
}

func TestGoldenUnknownKindAccepted(t *testing.T) {
	if uint32(model.GenreThriller) != 32 {
		t.Fatalf("expected GenreThriller == 32, got %d", model.GenreThriller)
	}
	recs := []map[string]any{
		{
			"rank":                 1,
			"canon_key":            "/works/OL28090634W",
			"title":                "Unknown Kind Thriller",
			"authors":              []string{"Test Author"},
			"year":                 2022,
			"kind":                 "unknown",
			"gsf_labels":           []string{"Thriller"},
			"reading_profile_u8":   0,
			"tone_mask_u8":         0,
			"genre_theme_mask_u32": 32,
			"gsf_mask_u32":         32,
		},
		{
			"rank":                 2,
			"canon_key":            "/works/OL2W",
			"title":                "Unknown Kind Trimmed Upper",
			"authors":              []string{"Test Author"},
			"year":                 2023,
			"kind":                 " UNKNOWN ",
			"gsf_labels":           []string{"Thriller"},
			"reading_profile_u8":   0,
			"tone_mask_u8":         0,
			"genre_theme_mask_u32": 32,
			"gsf_mask_u32":         32,
		},
	}
	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "out")
	jsonlPath := filepath.Join(tmp, "golden.jsonl")
	writeFileMust(t, jsonlPath, marshalJSONL(t, recs))
	m, err := run(Config{GoldenPath: jsonlPath, OutL1Dir: outDir, Progress: 0})
	if err != nil {
		t.Fatalf("run golden import: %v", err)
	}
	if m.Golden == nil || m.Golden.Works != 2 {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	s, err := store.Open(outDir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}
	}()
	s.ViewCatalog(func(cv store.CatalogView) {
		for _, key := range []string{"/works/OL28090634W", "/works/OL2W"} {
			id, ok := cv.LookupWorkByKeyOrAlias(key)
			if !ok {
				t.Fatalf("%s missing", key)
			}
			num, ok := cv.WorkNumeric(id)
			if !ok || num.GenreThemes != model.GenreThriller || num.GenreThemes&model.KindMask != 0 {
				t.Fatalf("%s unexpected numeric: %+v (ok=%v)", key, num, ok)
			}
		}
	})
}
