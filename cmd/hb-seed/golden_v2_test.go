package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

type goldenV2Fixture struct {
	works        []map[string]any
	refEditions  []map[string]any
	isbnAliases  []map[string]any
	titleAliases []map[string]any
	keyOverrides []map[string]any
	schemaVer    string
}

func writeGoldenV2Fixture(t *testing.T, dir string, fx goldenV2Fixture) (manifestSHA string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	schemaVer := fx.schemaVer
	if schemaVer == "" {
		schemaVer = goldenV2InputSchemaVersion
	}

	files := map[string][]map[string]any{
		"works.jsonl":              fx.works,
		"reference_editions.jsonl": fx.refEditions,
		"isbn_aliases.jsonl":       fx.isbnAliases,
		"title_aliases.jsonl":      fx.titleAliases,
		"key_overrides.jsonl":      fx.keyOverrides,
	}
	manifestFiles := make(map[string]goldenV2ManifestFile, len(files))
	for name, recs := range files {
		raw := marshalJSONL(t, recs)
		writeFileMust(t, filepath.Join(dir, name), raw)
		sum := sha256.Sum256(raw)
		manifestFiles[name] = goldenV2ManifestFile{
			Rows:   int64(len(recs)),
			Bytes:  int64(len(raw)),
			SHA256: hex.EncodeToString(sum[:]),
		}
	}

	manifestObj := map[string]any{
		"schema_version": schemaVer,
		"stage":          "test_stage35",
		"sealed_at":      "2026-12-30T03:16:47Z",
		"files":          manifestFiles,
		"extra_section":  map[string]any{"ignored": true},
	}
	mBytes, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	mBytes = append(mBytes, '\n')
	writeFileMust(t, filepath.Join(dir, "manifest.json"), mBytes)
	mSum := sha256.Sum256(mBytes)
	return hex.EncodeToString(mSum[:])
}

func makeValidV2Work(key string, rank int, title string) map[string]any {
	return map[string]any{
		"canon_key":    key,
		"rank":         rank,
		"source":       "ol",
		"title":        title,
		"authors":      []string{"Author Name"},
		"year":         2001,
		"kind":         "fiction",
		"cover_file":   nil,
		"cover_source": nil,
		"description":  nil,
		"gsf_mask_u32": int(model.GenreSciFi),
		"gsf_labels":   []string{"sci-fi"},
		"subjects":     []string{},
		"taxonomy": map[string]any{
			"reading_profile_u8":   int(model.DemandAccessible),
			"tone_mask_u8":         int(model.ToneHopeful),
			"genre_theme_mask_u32": int(model.GenreFiction | model.GenreSciFi),
			"demand":               "accessible",
			"pace":                 nil,
			"continuity":           nil,
			"emotional_weight":     nil,
			"tones":                []string{"hopeful"},
			"gsf_source":           "curated",
			"taxonomy_provenance":  "test",
		},
		"se_slug":     nil,
		"merged_keys": []string{},
	}
}

func makeValidV2RefEdition(key string, rank int, isbn any, pages uint32, suspect bool) map[string]any {
	return map[string]any{
		"canon_key":         key,
		"rank":              rank,
		"best_print_isbn13": isbn,
		"median_pages":      pages,
		"pages_suspect":     suspect,
		"isbn_count":        1,
		"lccns":             []string{},
		"is_electronic":     nil,
	}
}

func TestGoldenV2ImportEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	v2Dir := filepath.Join(tmp, "golden_catalog_v2")
	coversRoot := filepath.Join(tmp, "covers-root")
	outDir := filepath.Join(tmp, "out-l1")

	jpgDune, shaDune := makeTinyJPEG(t, color.RGBA{R: 210, G: 140, B: 60, A: 255})
	jpgSE, shaSE := makeTinyJPEG(t, color.RGBA{R: 30, G: 90, B: 160, A: 255})
	jpgCurated, shaCurated := makeTinyJPEG(t, color.RGBA{R: 120, G: 40, B: 140, A: 255})
	jpgCustom, shaCustom := makeTinyJPEG(t, color.RGBA{R: 40, G: 150, B: 80, A: 255})

	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "dune.jpg"), jpgDune)
	writeFileMust(t, filepath.Join(coversRoot, "covers-se-style-b", "OL66554W.jpg"), jpgSE)
	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "curated.jpg"), jpgCurated)
	writeFileMust(t, filepath.Join(coversRoot, "covers-l", "custom.jpg"), jpgCustom)

	const (
		isbnDuneRef    = "9780441172719"
		isbnDuneAlt979 = "9798212000000"
		isbnSuppressed = "9780671723651" // absent from isbn_aliases.jsonl -> MUST be suppressed
		isbnSE         = "9780140268867"
		isbnCurated    = "9780134685991"
	)
	for _, s := range []string{isbnDuneRef, isbnDuneAlt979, isbnSuppressed, isbnSE, isbnCurated} {
		if _, ok := model.CanonicalISBN13Uint64(s); !ok {
			t.Fatalf("test ISBN %s invalid", s)
		}
	}

	profileDune := model.DemandDemanding | model.PacePropulsive | model.ContinuityCumulative | model.EmotionalWeightHeavy
	toneDune := model.ToneAtmospheric | model.ToneTense
	gsfDune := model.GenreSciFi | model.GenreAdventure
	genreDune := model.GenreFiction | gsfDune

	fx := goldenV2Fixture{
		works: []map[string]any{
			{
				"canon_key":    "/works/OL1W",
				"rank":         1,
				"source":       "ol",
				"title":        "Dune",
				"authors":      []string{"Frank Herbert"},
				"year":         1965,
				"kind":         "fiction",
				"cover_file":   "covers-l/dune.jpg",
				"cover_source": "openlibrary",
				"description":  "Desert planet politics.",
				"gsf_mask_u32": int(gsfDune),
				"gsf_labels":   []string{"sci-fi", "adventure"},
				"subjects":     []string{"Science fiction", "Ecology"},
				"taxonomy": map[string]any{
					"reading_profile_u8":   int(profileDune),
					"tone_mask_u8":         int(toneDune),
					"genre_theme_mask_u32": int(genreDune),
					"demand":               "demanding",
					"pace":                 "propulsive",
					"continuity":           "cumulative",
					"emotional_weight":     "heavy",
					"tones":                []string{"atmospheric", "tense"},
					"gsf_source":           "curated",
					"taxonomy_provenance":  "stage2",
				},
				"se_slug":     nil,
				"merged_keys": []string{"/works/OL1W", "/works/OL101W", "/works/OL101W", "loc:990001"},
			},
			{
				"canon_key":    "loc:2024001234",
				"rank":         2,
				"source":       "netnew_spl_loc",
				"title":        "Suspect Pages Monograph",
				"authors":      []string{"Pat Historian"},
				"year":         2024,
				"kind":         "nonfiction",
				"cover_file":   nil,
				"cover_source": nil,
				"description":  nil,
				"gsf_mask_u32": int(model.GenreHistory),
				"gsf_labels":   []string{"history"},
				"subjects":     []string{"History"},
				"taxonomy": map[string]any{
					"reading_profile_u8": 0,
					"tone_mask_u8":       0,
					// Simulate Stage 3 loc: twin-merge stale genre_theme_mask_u32 (Fiction|Art instead of Nonfiction|History);
					// reconciled cleanly because merged_keys is non-empty!
					"genre_theme_mask_u32": int(model.GenreFiction | model.GenreArtsCulture),
					"demand":               "unknown",
					"pace":                 nil,
					"continuity":           nil,
					"emotional_weight":     nil,
					"tones":                []string{},
					"gsf_source":           "subjects",
					"taxonomy_provenance":  "rule",
				},
				"se_slug":     nil,
				"merged_keys": []string{"loc:2024009999"},
			},
			{
				"canon_key":    "/works/OL66554W",
				"rank":         3,
				"source":       "se",
				"title":        "Oedipus Rex",
				"authors":      []string{"Sophocles"},
				"year":         -429,
				"kind":         "fiction",
				"cover_file":   "covers-se-style-b/OL66554W.jpg",
				"cover_source": "standard_ebooks_style_b",
				"description":  "Classic Greek tragedy.",
				"gsf_mask_u32": int(model.GenreDrama),
				"gsf_labels":   []string{"drama"},
				"subjects":     []string{},
				"taxonomy": map[string]any{
					"reading_profile_u8":   0,
					"tone_mask_u8":         0,
					"genre_theme_mask_u32": int(model.GenreFiction | model.GenreDrama),
					"demand":               nil,
					"pace":                 nil,
					"continuity":           nil,
					"emotional_weight":     nil,
					"tones":                []string{},
					"gsf_source":           "curated",
					"taxonomy_provenance":  "stage2",
				},
				"se_slug":     "sophocles/oedipus-rex",
				"merged_keys": []string{"/works/OL15998921W"},
			},
			{
				"canon_key":    "/works/OL77777W",
				"rank":         4,
				"source":       "ol",
				"title":        "Curated House Classic",
				"authors":      []string{"Jane Austen"},
				"year":         nil,
				"kind":         "",
				"cover_file":   "covers-l/curated.jpg",
				"cover_source": "curated_style_b",
				"description":  nil,
				"gsf_mask_u32": 0,
				"gsf_labels":   []string{},
				"subjects":     []string{},
				"taxonomy": map[string]any{
					"reading_profile_u8":   0,
					"tone_mask_u8":         0,
					"genre_theme_mask_u32": 0,
					"demand":               nil,
					"pace":                 nil,
					"continuity":           nil,
					"emotional_weight":     nil,
					"tones":                []string{},
					"gsf_source":           nil,
					"taxonomy_provenance":  nil,
				},
				"se_slug":     nil,
				"merged_keys": []string{},
			},
			{
				"canon_key":    "se:custom/locked",
				"rank":         5,
				"source":       "se",
				"title":        "Explicitly Locked Custom Classic",
				"authors":      []string{"Custom Author"},
				"year":         1899,
				"kind":         "fiction",
				"cover_file":   "covers-l/custom.jpg",
				"cover_source": "openlibrary",
				"cover_locked": true,
				"description":  nil,
				"gsf_mask_u32": int(model.GenrePoetry),
				"gsf_labels":   []string{"poetry"},
				"subjects":     []string{},
				"taxonomy": map[string]any{
					"reading_profile_u8":   0,
					"tone_mask_u8":         0,
					"genre_theme_mask_u32": int(model.GenreFiction | model.GenrePoetry),
					"demand":               nil,
					"pace":                 nil,
					"continuity":           nil,
					"emotional_weight":     nil,
					"tones":                []string{},
					"gsf_source":           "curated",
					"taxonomy_provenance":  "manual",
				},
				"se_slug":     "custom/locked",
				"merged_keys": []string{},
			},
		},
		refEditions: []map[string]any{
			makeValidV2RefEdition("/works/OL1W", 1, isbnDuneRef, 412, false),
			// pages_suspect=true with nonzero median_pages AND best_print_isbn13 absent from isbn_aliases.jsonl!
			makeValidV2RefEdition("loc:2024001234", 2, isbnSuppressed, 9999, true),
			makeValidV2RefEdition("/works/OL66554W", 3, isbnSE, 128, false),
			makeValidV2RefEdition("/works/OL77777W", 4, isbnCurated, 310, false),
			// best_print_isbn13 owned by a DIFFERENT work (/works/OL1W) in isbn_aliases.jsonl -> MUST be suppressed!
			makeValidV2RefEdition("se:custom/locked", 5, isbnDuneAlt979, 200, false),
		},
		isbnAliases: []map[string]any{
			{"isbn13": isbnDuneRef, "canon_key": "/works/OL1W", "provenance": "direct"},
			{"isbn13": isbnDuneAlt979, "canon_key": "/works/OL1W", "provenance": "merged"},
			{"isbn13": isbnSE, "canon_key": "/works/OL66554W", "provenance": "direct"},
			{"isbn13": isbnCurated, "canon_key": "/works/OL77777W", "provenance": "direct"},
		},
		titleAliases: []map[string]any{
			{"norm_author": "frank herbert", "norm_title": "dune", "alias_kind": "canonical", "canon_key": "/works/OL1W"},
			{"norm_author": "o'brien", "norm_title": "8½ weeks", "alias_kind": "merged_title_alias", "canon_key": "/works/OL1W"},
			// Collapses to identical folded (title="8 weeks", author="obrien") -> deduped!
			{"norm_author": "o’brien", "norm_title": "8 weeks", "alias_kind": "merged_title_alias", "canon_key": "/works/OL1W"},
			{"norm_author": "sophocles", "norm_title": "oedipus¹ rex", "alias_kind": "ol_archive_edition_title", "canon_key": "/works/OL66554W"},
		},
		keyOverrides: []map[string]any{
			{
				"from_key":            "/works/OL36371W",
				"to_key":              "/works/OL1W",
				"rule":                "dartagnan_split_key",
				"requires_author":     "alexandre dumas",
				"excludes_derivative": true,
			},
			{
				"from_key":            "/works/OL99999W",
				"to_key":              "loc:2024009999", // targets a merged loc: key
				"rule":                "merged_target_test",
				"requires_author":     "",
				"excludes_derivative": false,
			},
		},
	}

	manifestSHA := writeGoldenV2Fixture(t, v2Dir, fx)

	m, err := run(Config{
		GoldenV2Dir:            v2Dir,
		GoldenV2ManifestSHA256: strings.ToUpper(manifestSHA), // verify case-insensitive hex pinning
		GoldenCoversRoot:       coversRoot,
		OutL1Dir:               outDir,
		Progress:               0,
	})
	if err != nil {
		t.Fatalf("run golden-v2 import: %v", err)
	}

	if m.SchemaVersion != goldenV2OutputSchemaVersion {
		t.Fatalf("SchemaVersion=%q, want %q", m.SchemaVersion, goldenV2OutputSchemaVersion)
	}
	if m.GoldenV2 == nil || m.L1 == nil {
		t.Fatalf("expected GoldenV2 and L1 stats, got %+v", m)
	}
	gv := m.GoldenV2
	if gv.InputManifestSHA256 != manifestSHA {
		t.Fatalf("InputManifestSHA256=%s, want %s", gv.InputManifestSHA256, manifestSHA)
	}
	if gv.Works != 5 || gv.ReferenceEditions != 5 {
		t.Fatalf("works=%d ref_editions=%d, want 5/5", gv.Works, gv.ReferenceEditions)
	}
	if gv.LockedCovers != 3 {
		t.Fatalf("locked_covers=%d, want 3", gv.LockedCovers)
	}
	if gv.SuppressedRefISBNs != 2 {
		t.Fatalf("suppressed_ref_isbns=%d, want 2", gv.SuppressedRefISBNs)
	}
	if gv.PagesSuspectWorks != 1 || gv.PagesSuspectCleared != 1 {
		t.Fatalf("pages_suspect works=%d cleared=%d, want 1/1", gv.PagesSuspectWorks, gv.PagesSuspectCleared)
	}
	if gv.TaxonomyMaskReconciled != 1 {
		t.Fatalf("taxonomy_mask_reconciled=%d, want 1", gv.TaxonomyMaskReconciled)
	}
	if gv.ISBNAliases != 4 {
		t.Fatalf("isbn_aliases=%d, want 4", gv.ISBNAliases)
	}
	if gv.TitleAliases != 3 || gv.TitleAliasesDeduped != 1 {
		t.Fatalf("title_aliases=%d deduped=%d, want 3/1", gv.TitleAliases, gv.TitleAliasesDeduped)
	}
	if gv.KeyOverrides != 2 {
		t.Fatalf("key_overrides=%d, want 2", gv.KeyOverrides)
	}
	if gv.Aliases != 4 { // OL101W + loc:990001 + loc:2024009999 + OL15998921W
		t.Fatalf("aliases=%d, want 4", gv.Aliases)
	}
	if gv.OLWorks != 3 || gv.SPLLOCWorks != 1 || gv.SENetNewWorks != 1 {
		t.Fatalf("key breakdown ol=%d loc=%d se=%d, want 3/1/1", gv.OLWorks, gv.SPLLOCWorks, gv.SENetNewWorks)
	}
	if gv.BCWorks != 1 || gv.ZeroYearWorks != 1 || gv.AllBlankTaxonomyWorks != 1 {
		t.Fatalf("work stats bc=%d zero=%d all_blank=%d, want 1/1/1", gv.BCWorks, gv.ZeroYearWorks, gv.AllBlankTaxonomyWorks)
	}
	if gv.UniqueRefISBN13s != 3 || gv.UniqueRefISBN10s != 3 || gv.IdentifierFreeRefEditions != 2 {
		t.Fatalf("ref isbn stats 13=%d 10=%d idfree=%d, want 3/3/2", gv.UniqueRefISBN13s, gv.UniqueRefISBN10s, gv.IdentifierFreeRefEditions)
	}
	if gv.CoversLinked != 0 || gv.CoversCopied != 4 || gv.UniqueCoverSHA256s != 4 {
		t.Fatalf("cover publish stats linked=%d copied=%d unique=%d, want 0/4/4", gv.CoversLinked, gv.CoversCopied, gv.UniqueCoverSHA256s)
	}

	// Verify seed-manifest.json on disk.
	diskManifestBytes, err := os.ReadFile(filepath.Join(outDir, "seed-manifest.json"))
	if err != nil {
		t.Fatalf("read seed-manifest.json: %v", err)
	}
	var diskManifest Manifest
	if err := json.Unmarshal(diskManifestBytes, &diskManifest); err != nil {
		t.Fatalf("unmarshal seed-manifest.json: %v", err)
	}
	if diskManifest.SchemaVersion != goldenV2OutputSchemaVersion || diskManifest.GoldenV2 == nil || diskManifest.GoldenV2.LockedCovers != 3 {
		t.Fatalf("unexpected disk seed-manifest.json: %+v", diskManifest)
	}

	// Verify via store.Open, VerifyInvariants, VerifyBackup, VerifyBackupStructural, InspectDir, and Compact!
	checkStore := func(phase string) {
		t.Helper()
		s, err := store.Open(outDir, store.Options{DisableSync: true})
		if err != nil {
			t.Fatalf("[%s] store.Open: %v", phase, err)
		}
		defer func() { _ = s.Close() }()

		if err := s.VerifyInvariants(); err != nil {
			t.Fatalf("[%s] VerifyInvariants: %v", phase, err)
		}

		// Work 1: Dune
		w1, ok := s.GetWork(1)
		if !ok {
			t.Fatalf("[%s] missing work 1", phase)
		}
		if w1.Key != "/works/OL1W" || w1.MedianPages != 412 || w1.Flags != 0 || w1.ReadingProfile != profileDune || w1.ToneMask != toneDune || w1.GenreThemes != genreDune {
			t.Fatalf("[%s] unexpected work 1: %+v", phase, w1)
		}
		if !slices.Equal(w1.MergedOLKeys, []string{"/works/OL101W", "loc:990001"}) {
			t.Fatalf("[%s] work 1 merged keys=%v", phase, w1.MergedOLKeys)
		}
		ed1, ok := s.GetEdition(1)
		if !ok {
			t.Fatalf("[%s] missing edition 1", phase)
		}
		wantDune10, _ := model.ISBN13To10(isbnDuneRef)
		if ed1.Flags != model.EditionFlagReference || ed1.PageCount != 412 || ed1.ISBN13 != isbnDuneRef || ed1.ISBN10 != wantDune10 || ed1.CoverSHA256 != shaDune {
			t.Fatalf("[%s] unexpected edition 1: %+v", phase, ed1)
		}
		meta1, ok := s.GetWorkMeta(1)
		if !ok || meta1.Description != "Desert planet politics." || !slices.Equal(meta1.Subjects, []string{"Science fiction", "Ecology"}) {
			t.Fatalf("[%s] unexpected work 1 meta: %+v (ok=%v)", phase, meta1, ok)
		}

		// Work 2: pages_suspect cleared on BOTH Work and ReferenceEdition; absent best_print_isbn13 suppressed;
		// merged-key stale taxonomy.genre_theme_mask_u32 reconciled to authoritative Nonfiction|History!
		w2, ok := s.GetWork(2)
		if !ok || w2.Key != "loc:2024001234" || w2.MedianPages != 0 || w2.Flags != 0 || w2.GenreThemes != (model.GenreNonfiction|model.GenreHistory) {
			t.Fatalf("[%s] unexpected work 2: %+v", phase, w2)
		}
		ed2, ok := s.GetEdition(2)
		if !ok || ed2.Flags != model.EditionFlagReference || ed2.PageCount != 0 || ed2.ISBN13 != "" || ed2.ISBN10 != "" || ed2.CoverSHA256 != ([32]byte{}) {
			t.Fatalf("[%s] unexpected edition 2 (pages_suspect + suppressed ISBN): %+v", phase, ed2)
		}

		// Work 3: SE Style B classic locked, BC year -429
		w3, ok := s.GetWork(3)
		if !ok || w3.Year != -429 || w3.Flags&model.WorkFlagCoverLocked == 0 {
			t.Fatalf("[%s] unexpected work 3: %+v", phase, w3)
		}
		ed3, ok := s.GetEdition(3)
		if !ok || ed3.CoverSHA256 != shaSE || ed3.Flags != model.EditionFlagReference || ed3.ISBN13 != isbnSE {
			t.Fatalf("[%s] unexpected edition 3: %+v", phase, ed3)
		}

		// Work 4: curated_style_b locked, null year -> 0
		w4, ok := s.GetWork(4)
		if !ok || w4.Year != 0 || w4.Flags&model.WorkFlagCoverLocked == 0 {
			t.Fatalf("[%s] unexpected work 4: %+v", phase, w4)
		}
		ed4, ok := s.GetEdition(4)
		if !ok || ed4.CoverSHA256 != shaCurated {
			t.Fatalf("[%s] unexpected edition 4: %+v", phase, ed4)
		}

		// Work 5: cover_locked:true locked, wrong-owner best_print_isbn13 suppressed!
		w5, ok := s.GetWork(5)
		if !ok || w5.Flags&model.WorkFlagCoverLocked == 0 {
			t.Fatalf("[%s] unexpected work 5: %+v", phase, w5)
		}
		ed5, ok := s.GetEdition(5)
		if !ok || ed5.CoverSHA256 != shaCustom || ed5.ISBN13 != "" || ed5.ISBN10 != "" {
			t.Fatalf("[%s] unexpected edition 5: %+v", phase, ed5)
		}

		// Verify CatalogView lookups: ISBN aliases, folded title aliases (½ / ¹ / apostrophes), key overrides!
		s.ViewCatalog(func(cv store.CatalogView) {
			u979, _ := model.CanonicalISBN13Uint64(isbnDuneAlt979)
			if wid, found := cv.LookupISBNAlias(u979); !found || wid != 1 {
				t.Fatalf("[%s] LookupISBNAlias(%s) = (%d, %v), want (1, true)", phase, isbnDuneAlt979, wid, found)
			}
			uSup, _ := model.CanonicalISBN13Uint64(isbnSuppressed)
			if wid, found := cv.LookupISBNAlias(uSup); found {
				t.Fatalf("[%s] LookupISBNAlias(%s) unexpectedly found work %d", phase, isbnSuppressed, wid)
			}

			// Query 8½ weeks via catalog.FoldMatch -> "8 weeks"
			var matchedEight []uint32
			cv.LookupTitleAliases(catalog.FoldMatch("8½ weeks"), func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				if string(normAuthor) == catalog.FoldMatch("O'Brien") && kind == model.TitleAliasMerged {
					matchedEight = append(matchedEight, workID)
				}
				return true
			})
			if !slices.Equal(matchedEight, []uint32{1}) {
				t.Fatalf("[%s] LookupTitleAliases('8½ weeks') matched=%v, want [1]", phase, matchedEight)
			}

			// Query oedipus¹ rex via catalog.FoldMatch -> "oedipus rex"
			var matchedOedipus []uint32
			cv.LookupTitleAliases(catalog.FoldMatch("Oedipus¹ Rex"), func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				if string(normAuthor) == "sophocles" && kind == model.TitleAliasOLArchiveEdition {
					matchedOedipus = append(matchedOedipus, workID)
				}
				return true
			})
			if !slices.Equal(matchedOedipus, []uint32{3}) {
				t.Fatalf("[%s] LookupTitleAliases('Oedipus¹ Rex') matched=%v, want [3]", phase, matchedOedipus)
			}

			ov, found := cv.LookupKeyOverride("/works/OL36371W")
			if !found || ov.ToKey != "/works/OL1W" || ov.Rule != "dartagnan_split_key" || ov.RequiresAuthor != "alexandre dumas" || !ov.ExcludesDerivative {
				t.Fatalf("[%s] LookupKeyOverride OL36371W = (%+v, %v)", phase, ov, found)
			}
			ov2, found := cv.LookupKeyOverride("/works/OL99999W")
			if !found || ov2.ToKey != "loc:2024009999" {
				t.Fatalf("[%s] LookupKeyOverride OL99999W = (%+v, %v)", phase, ov2, found)
			}
		})
	}

	checkStore("initial")

	if _, err := store.VerifyBackup(outDir); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if _, err := store.VerifyBackupStructural(outDir); err != nil {
		t.Fatalf("VerifyBackupStructural: %v", err)
	}
	rep, err := store.InspectDir(outDir)
	if err != nil {
		t.Fatalf("InspectDir: %v", err)
	}
	if !rep.SnapshotExists || !rep.SnapshotValid || rep.SnapshotVersion != 2 || rep.WALCorruptOffset != -1 || rep.IncompleteBackup {
		t.Fatalf("InspectDir report mismatch: %+v", rep)
	}

	// Compact and re-verify everything persists cleanly across PZS1 v2 compaction!
	s, err := store.Open(outDir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("reopen for compact: %v", err)
	}
	if err := s.Compact(); err != nil {
		_ = s.Close()
		t.Fatalf("Compact: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close after compact: %v", err)
	}

	checkStore("post-compact")
	if _, err := store.VerifyBackup(outDir); err != nil {
		t.Fatalf("VerifyBackup post-compact: %v", err)
	}
}

func TestGoldenV2ConfigValidation(t *testing.T) {
	validHex := strings.Repeat("a", 64)
	badConfigs := []struct {
		name string
		cfg  Config
	}{
		{"mutually_exclusive", Config{GoldenPath: "g.jsonl", GoldenV2Dir: "v2", OutL1Dir: "out"}},
		{"missing_out_l1", Config{GoldenV2Dir: "v2"}},
		{"with_works", Config{GoldenV2Dir: "v2", OutL1Dir: "out", WorksPath: "w.gz"}},
		{"with_editions", Config{GoldenV2Dir: "v2", OutL1Dir: "out", EditionsPath: "e.gz"}},
		{"with_authors", Config{GoldenV2Dir: "v2", OutL1Dir: "out", AuthorsPath: "a.gz"}},
		{"with_ratings", Config{GoldenV2Dir: "v2", OutL1Dir: "out", RatingsPath: "r.gz"}},
		{"with_reading_log", Config{GoldenV2Dir: "v2", OutL1Dir: "out", ReadingLogPath: "rl.gz"}},
		{"with_covers_meta", Config{GoldenV2Dir: "v2", OutL1Dir: "out", CoversMetaPath: "cm.gz"}},
		{"with_out_archive", Config{GoldenV2Dir: "v2", OutL1Dir: "out", OutArchive: "arch.bin"}},
		{"sha_without_v2", Config{GoldenPath: "g.jsonl", OutL1Dir: "out", GoldenV2ManifestSHA256: validHex}},
		{"sha_bad_len", Config{GoldenV2Dir: "v2", OutL1Dir: "out", GoldenV2ManifestSHA256: "deadbeef"}},
		{"sha_bad_hex", Config{GoldenV2Dir: "v2", OutL1Dir: "out", GoldenV2ManifestSHA256: strings.Repeat("z", 64)}},
		{"covers_root_alone", Config{GoldenCoversRoot: "covers", WorksPath: "w.gz", EditionsPath: "e.gz", OutL1Dir: "out"}},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.cfg
			if err := validateConfig(&c); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	okCfg := Config{
		GoldenV2Dir:            "v2",
		GoldenV2ManifestSHA256: validHex,
		GoldenCoversRoot:       "covers",
		OutL1Dir:               "out",
	}
	if err := validateConfig(&okCfg); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
}

func TestGoldenV2HostileInputs(t *testing.T) {
	baseFixture := func() goldenV2Fixture {
		return goldenV2Fixture{
			works:       []map[string]any{makeValidV2Work("/works/OL1W", 1, "Book One")},
			refEditions: []map[string]any{makeValidV2RefEdition("/works/OL1W", 1, "9780441172719", 250, false)},
			isbnAliases: []map[string]any{{"isbn13": "9780441172719", "canon_key": "/works/OL1W", "provenance": "direct"}},
			titleAliases: []map[string]any{
				{"norm_author": "author name", "norm_title": "book one", "alias_kind": "canonical", "canon_key": "/works/OL1W"},
			},
			keyOverrides: []map[string]any{},
		}
	}

	t.Run("pinned_manifest_sha_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		writeGoldenV2Fixture(t, v2Dir, baseFixture())
		_, err := run(Config{
			GoldenV2Dir:            v2Dir,
			GoldenV2ManifestSHA256: strings.Repeat("0", 64),
			OutL1Dir:               filepath.Join(tmp, "out"),
		})
		if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected manifest sha256 mismatch error, got %v", err)
		}
	})

	t.Run("file_sha_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		writeGoldenV2Fixture(t, v2Dir, baseFixture())
		// Flip 1 byte in title_aliases.jsonl keeping byte length and line count identical.
		p := filepath.Join(v2Dir, "title_aliases.jsonl")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.Replace(raw, []byte("book one"), []byte("book two"), 1)
		writeFileMust(t, p, raw)
		_, err = run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected file sha256 mismatch, got %v", err)
		}
	})

	t.Run("wrong_schema_version", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.schemaVer = "golden_catalog_v1"
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "schema_version") {
			t.Fatalf("expected schema_version error, got %v", err)
		}
	})

	t.Run("symlink_jsonl_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		writeGoldenV2Fixture(t, v2Dir, baseFixture())
		outside := filepath.Join(tmp, "outside.jsonl")
		orig, _ := os.ReadFile(filepath.Join(v2Dir, "key_overrides.jsonl"))
		writeFileMust(t, outside, orig)
		_ = os.Remove(filepath.Join(v2Dir, "key_overrides.jsonl"))
		if err := os.Symlink(outside, filepath.Join(v2Dir, "key_overrides.jsonl")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	})

	t.Run("unknown_json_field_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.works[0]["rogue_field"] = 123
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("expected unknown field rejection, got %v", err)
		}
	})

	t.Run("trailing_garbage_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		writeGoldenV2Fixture(t, v2Dir, baseFixture())
		// Append trailing JSON object on same line and update manifest so SHA passes and parser catches it.
		p := filepath.Join(v2Dir, "key_overrides.jsonl")
		line := []byte(`{"from_key":"/works/OL9W","to_key":"/works/OL1W","rule":"r","requires_author":"","excludes_derivative":false} {"extra":1}` + "\n")
		writeFileMust(t, p, line)
		mPath := filepath.Join(v2Dir, "manifest.json")
		mRaw, _ := os.ReadFile(mPath)
		var mObj map[string]any
		_ = json.Unmarshal(mRaw, &mObj)
		sum := sha256.Sum256(line)
		mObj["files"].(map[string]any)["key_overrides.jsonl"] = map[string]any{
			"rows":   1,
			"bytes":  len(line),
			"sha256": hex.EncodeToString(sum[:]),
		}
		newM, _ := json.Marshal(mObj)
		writeFileMust(t, mPath, newM)

		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "trailing") {
			t.Fatalf("expected trailing garbage rejection, got %v", err)
		}
	})

	t.Run("missing_and_mismatched_reference_edition", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.refEditions[0]["canon_key"] = "/works/OL2W"
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "missing from reference_editions.jsonl") {
			t.Fatalf("expected missing reference_edition error, got %v", err)
		}
	})

	t.Run("extra_reference_edition_row_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.refEditions = append(fx.refEditions, makeValidV2RefEdition("/works/OL2W", 2, nil, 100, false))
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "row count mismatch") {
			t.Fatalf("expected row count mismatch error, got %v", err)
		}
	})

	t.Run("dangling_isbn_alias", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.isbnAliases[0]["canon_key"] = "/works/OL999999W"
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "dangling isbn_alias") {
			t.Fatalf("expected dangling isbn_alias error, got %v", err)
		}
	})

	t.Run("dangling_title_alias", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.titleAliases[0]["canon_key"] = "/works/OL999999W"
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "dangling title_alias") {
			t.Fatalf("expected dangling title_alias error, got %v", err)
		}
	})

	t.Run("empty_folded_title_alias", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.titleAliases[0]["norm_title"] = "½¹!!!"
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "empty folded norm_title") {
			t.Fatalf("expected empty folded norm_title error, got %v", err)
		}
	})

	t.Run("dangling_key_override", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.keyOverrides = []map[string]any{
			{"from_key": "/works/OL2W", "to_key": "/works/OL999999W", "rule": "r", "requires_author": "", "excludes_derivative": false},
		}
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "does not match any added work") {
			t.Fatalf("expected dangling key_override error, got %v", err)
		}
	})

	t.Run("locked_work_missing_cover_file", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(w map[string]any)
		}{
			{"se_style_b", func(w map[string]any) { w["cover_source"] = "standard_ebooks_style_b" }},
			{"curated_style_b", func(w map[string]any) { w["cover_source"] = "curated_style_b" }},
			{"cover_locked_true", func(w map[string]any) { w["cover_locked"] = true }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				v2Dir := filepath.Join(tmp, "v2")
				fx := baseFixture()
				tc.mutate(fx.works[0])
				writeGoldenV2Fixture(t, v2Dir, fx)
				_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
				if err == nil || !strings.Contains(err.Error(), "missing required cover_file") {
					t.Fatalf("expected locked cover_file error, got %v", err)
				}
			})
		}
	})

	t.Run("taxonomy_gsf_mask_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.works[0]["gsf_mask_u32"] = int(model.GenreFiction | model.GenreSciFi) // illegally includes Kind bit
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "gsf_mask_u32") {
			t.Fatalf("expected gsf_mask_u32 error, got %v", err)
		}
	})

	t.Run("taxonomy_unmerged_genre_mask_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		tax := fx.works[0]["taxonomy"].(map[string]any)
		tax["genre_theme_mask_u32"] = int(model.GenreFiction | model.GenreFantasy) // mismatch on unmerged work MUST fail closed
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "taxonomy.genre_theme_mask_u32 mismatch") {
			t.Fatalf("expected unmerged taxonomy.genre_theme_mask_u32 mismatch error, got %v", err)
		}
	})

	t.Run("taxonomy_ol_merged_genre_mask_mismatch_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		fx.works[0]["source"] = "ol"
		fx.works[0]["merged_keys"] = []string{"/works/OL2W"}
		tax := fx.works[0]["taxonomy"].(map[string]any)
		tax["genre_theme_mask_u32"] = int(model.GenreFiction | model.GenreFantasy) // OL merged work MUST NOT reconcile
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "taxonomy.genre_theme_mask_u32 mismatch") {
			t.Fatalf("expected OL merged taxonomy.genre_theme_mask_u32 mismatch rejection, got %v", err)
		}
	})

	t.Run("taxonomy_too_many_tones", func(t *testing.T) {
		tmp := t.TempDir()
		v2Dir := filepath.Join(tmp, "v2")
		fx := baseFixture()
		tax := fx.works[0]["taxonomy"].(map[string]any)
		tax["tones"] = []string{"hopeful", "tense", "witty"}
		tax["tone_mask_u8"] = int(model.ToneHopeful | model.ToneTense | model.ToneWitty)
		writeGoldenV2Fixture(t, v2Dir, fx)
		_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: filepath.Join(tmp, "out")})
		if err == nil || !strings.Contains(err.Error(), "2-tone limit") {
			t.Fatalf("expected 2-tone limit error, got %v", err)
		}
	})

	t.Run("cover_path_traversal_and_symlink_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		coversRoot := filepath.Join(tmp, "covers-root")
		jpg, _ := makeTinyJPEG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		outside := filepath.Join(tmp, "escape.jpg")
		writeFileMust(t, outside, jpg)
		writeFileMust(t, filepath.Join(coversRoot, "covers-l", "real.jpg"), jpg)

		// Traversal ../
		v2Trav := filepath.Join(tmp, "v2-trav")
		fxTrav := baseFixture()
		fxTrav.works[0]["cover_file"] = "../escape.jpg"
		writeGoldenV2Fixture(t, v2Trav, fxTrav)
		_, err := run(Config{GoldenV2Dir: v2Trav, GoldenCoversRoot: coversRoot, OutL1Dir: filepath.Join(tmp, "out1")})
		if err == nil || !strings.Contains(err.Error(), "invalid cover path") {
			t.Fatalf("expected path traversal rejection, got %v", err)
		}

		// Symlink cover
		if err := os.Symlink(outside, filepath.Join(coversRoot, "covers-l", "sym.jpg")); err == nil {
			v2Sym := filepath.Join(tmp, "v2-sym")
			fxSym := baseFixture()
			fxSym.works[0]["cover_file"] = "covers-l/sym.jpg"
			writeGoldenV2Fixture(t, v2Sym, fxSym)
			_, err := run(Config{GoldenV2Dir: v2Sym, GoldenCoversRoot: coversRoot, OutL1Dir: filepath.Join(tmp, "out2")})
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected symlink cover rejection, got %v", err)
			}
		}
	})

	t.Run("non_empty_and_symlinked_out_l1_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setup   func(t *testing.T, tmp string) string
			wantSub string
		}{
			{
				name: "existing_snapshot",
				setup: func(t *testing.T, tmp string) string {
					out := filepath.Join(tmp, "out")
					writeFileMust(t, filepath.Join(out, "snapshot.bin"), []byte("existing"))
					return out
				},
				wantSub: "non-empty",
			},
			{
				name: "unrelated_file",
				setup: func(t *testing.T, tmp string) string {
					out := filepath.Join(tmp, "out")
					writeFileMust(t, filepath.Join(out, "notes.txt"), []byte("hi"))
					return out
				},
				wantSub: "non-empty",
			},
			{
				name: "existing_seed_manifest",
				setup: func(t *testing.T, tmp string) string {
					out := filepath.Join(tmp, "out")
					writeFileMust(t, filepath.Join(out, "seed-manifest.json"), []byte("{}"))
					return out
				},
				wantSub: "non-empty",
			},
			{
				name: "empty_wal_log",
				setup: func(t *testing.T, tmp string) string {
					out := filepath.Join(tmp, "out")
					writeFileMust(t, filepath.Join(out, "wal.log"), nil)
					return out
				},
				wantSub: "non-empty",
			},
			{
				name: "symlinked_covers_dir",
				setup: func(t *testing.T, tmp string) string {
					out := filepath.Join(tmp, "out")
					outside := filepath.Join(tmp, "outside-covers")
					if err := os.MkdirAll(out, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(outside, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, filepath.Join(out, "covers")); err != nil {
						t.Skipf("symlink unsupported: %v", err)
					}
					return out
				},
				wantSub: "non-empty",
			},
			{
				name: "symlinked_out_l1_dir",
				setup: func(t *testing.T, tmp string) string {
					realDir := filepath.Join(tmp, "real-empty")
					if err := os.MkdirAll(realDir, 0o755); err != nil {
						t.Fatal(err)
					}
					linkDir := filepath.Join(tmp, "out-link")
					if err := os.Symlink(realDir, linkDir); err != nil {
						t.Skipf("symlink unsupported: %v", err)
					}
					return linkDir
				},
				wantSub: "symlinked -out-l1",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				v2Dir := filepath.Join(tmp, "v2")
				writeGoldenV2Fixture(t, v2Dir, baseFixture())
				outDir := tc.setup(t, tmp)
				_, err := run(Config{GoldenV2Dir: v2Dir, OutL1Dir: outDir})
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
				}
			})
		}
	})

	t.Run("no_leaked_covers_on_late_semantic_errors", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(fx *goldenV2Fixture)
		}{
			{
				name: "bad_title_alias",
				mutate: func(fx *goldenV2Fixture) {
					fx.titleAliases[0]["canon_key"] = "/works/OL999999W"
				},
			},
			{
				name: "bad_key_override",
				mutate: func(fx *goldenV2Fixture) {
					fx.keyOverrides = []map[string]any{
						{"from_key": "/works/OL2W", "to_key": "/works/OL999999W", "rule": "r", "requires_author": "", "excludes_derivative": false},
					}
				},
			},
			{
				name: "second_work_missing_cover_cleans_up_first",
				mutate: func(fx *goldenV2Fixture) {
					w2 := makeValidV2Work("/works/OL2W", 2, "Book Two")
					w2["cover_file"] = "covers-l/does-not-exist.jpg"
					fx.works = append(fx.works, w2)
					fx.refEditions = append(fx.refEditions, makeValidV2RefEdition("/works/OL2W", 2, nil, 150, false))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				v2Dir := filepath.Join(tmp, "v2")
				coversRoot := filepath.Join(tmp, "covers-root")
				outDir := filepath.Join(tmp, "out")
				jpg, _ := makeTinyJPEG(t, color.RGBA{R: 50, G: 100, B: 150, A: 255})
				writeFileMust(t, filepath.Join(coversRoot, "covers-l", "book1.jpg"), jpg)

				fx := baseFixture()
				fx.works[0]["cover_file"] = "covers-l/book1.jpg"
				tc.mutate(&fx)
				writeGoldenV2Fixture(t, v2Dir, fx)

				if _, err := run(Config{GoldenV2Dir: v2Dir, GoldenCoversRoot: coversRoot, OutL1Dir: outDir}); err == nil {
					t.Fatalf("expected failure for %s", tc.name)
				}
				if _, err := os.Lstat(filepath.Join(outDir, "covers")); !os.IsNotExist(err) {
					t.Fatalf("expected no covers directory leaked in %s, stat err=%v", outDir, err)
				}
			})
		}
	})
}

func TestGoldenV2PublishedCoverIsolatedFromMutableSource(t *testing.T) {
	tmp := t.TempDir()
	v2Dir := filepath.Join(tmp, "v2")
	coversRoot := filepath.Join(tmp, "covers-root")
	outDir := filepath.Join(tmp, "out")

	jpgOrig, shaOrig := makeTinyJPEG(t, color.RGBA{R: 180, G: 60, B: 90, A: 255})
	srcPath := filepath.Join(coversRoot, "covers-l", "mutable.jpg")
	writeFileMust(t, srcPath, jpgOrig)

	w := makeValidV2Work("/works/OL1W", 1, "Immutable Cover Book")
	w["cover_file"] = "covers-l/mutable.jpg"
	fx := goldenV2Fixture{
		works:        []map[string]any{w},
		refEditions:  []map[string]any{makeValidV2RefEdition("/works/OL1W", 1, "9780441172719", 250, false)},
		isbnAliases:  []map[string]any{{"isbn13": "9780441172719", "canon_key": "/works/OL1W", "provenance": "direct"}},
		titleAliases: []map[string]any{{"norm_author": "author name", "norm_title": "immutable cover book", "alias_kind": "canonical", "canon_key": "/works/OL1W"}},
		keyOverrides: []map[string]any{},
	}
	writeGoldenV2Fixture(t, v2Dir, fx)

	m, err := run(Config{GoldenV2Dir: v2Dir, GoldenCoversRoot: coversRoot, OutL1Dir: outDir})
	if err != nil {
		t.Fatalf("run golden-v2: %v", err)
	}
	if m.GoldenV2.CoversLinked != 0 || m.GoldenV2.CoversCopied != 1 {
		t.Fatalf("expected 0 linked / 1 copied, got linked=%d copied=%d", m.GoldenV2.CoversLinked, m.GoldenV2.CoversCopied)
	}

	// Mutate the source JPEG in-place after seeding.
	jpgTampered, _ := makeTinyJPEG(t, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	f, err := os.OpenFile(srcPath, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("open source cover for in-place mutation: %v", err)
	}
	if _, err := f.Write(jpgTampered); err != nil {
		_ = f.Close()
		t.Fatalf("write tampered source cover: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close tampered source cover: %v", err)
	}

	hexStr := hex.EncodeToString(shaOrig[:])
	dstPath := filepath.Join(outDir, "covers", hexStr[:2], hexStr+".jpg")
	fi, err := os.Lstat(dstPath)
	if err != nil {
		t.Fatalf("stat published cover: %v", err)
	}
	if fi.Mode().Perm() != 0o444 {
		t.Fatalf("published cover perm=%04o, want 0444", fi.Mode().Perm())
	}
	gotBytes, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read published cover: %v", err)
	}
	if !bytes.Equal(gotBytes, jpgOrig) {
		t.Fatalf("published cover bytes mutated when source file was modified in-place")
	}
	if gotSHA := sha256.Sum256(gotBytes); gotSHA != shaOrig {
		t.Fatalf("published cover sha256=%x, want %x", gotSHA, shaOrig)
	}
}
