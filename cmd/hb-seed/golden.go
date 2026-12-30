package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	goldenReadBufBytes   = 1 << 20       // 1 MiB buffered reader
	maxGoldenLineBytes   = 16 << 20      // 16 MiB per-record line-size ceiling
	maxGoldenCoverBytes  = 64 << 20      // 64 MiB safety ceiling per cover image
	maxGoldenCoverDim    = 8192          // max decoded JPEG width or height in pixels
	maxGoldenCoverPixels = 32_000_000    // max decoded JPEG area in pixels (anti-bomb cap)
	goldenManifestVer    = "golden-v1.1" // schema/importer tag recorded in manifest
)

// GoldenManifestStats records exact counts and provenance for a -golden import run.
type GoldenManifestStats struct {
	Importer                 string `json:"importer"`
	SourcePath               string `json:"source_path"`
	SourceBytes              int64  `json:"source_bytes"`
	SourceSHA256             string `json:"source_sha256"`
	CoversRoot               string `json:"covers_root,omitempty"`
	Works                    uint32 `json:"works"`
	Aliases                  uint64 `json:"aliases"`
	Editions                 uint32 `json:"editions"`
	IdentifierFreeEditions   uint64 `json:"identifier_free_editions"`
	IdentifierFreeCoveredEds uint64 `json:"identifier_free_covered_editions"`
	UniqueISBN13s            uint64 `json:"unique_isbn13s"`
	UniqueISBN10s            uint64 `json:"unique_isbn10s"`
	InvalidISBNsSkipped      uint64 `json:"invalid_isbns_skipped"`
	ContendedISBNsSkipped    uint64 `json:"contended_isbns_skipped"`
	DuplicateISBN10sSkipped  uint64 `json:"duplicate_isbn10s_skipped"`
	CoversLinked             uint64 `json:"covers_linked"`
	CoversCopied             uint64 `json:"covers_copied"`
	CoversDeduped            uint64 `json:"covers_deduped"`
	UniqueCoverSHA256s       uint64 `json:"unique_cover_sha256s"`
	BCWorks                  uint64 `json:"bce_works"`
	ZeroYearWorks            uint64 `json:"zero_year_works"`
	YearClampedWorks         uint64 `json:"year_clamped_works"`
	BlankProfileWorks        uint64 `json:"blank_profile_works"`
	AllBlankTaxonomyWorks    uint64 `json:"all_blank_taxonomy_works"`
	OLWorks                  uint64 `json:"ol_works"`
	SPLLOCWorks              uint64 `json:"spl_loc_works"`
	SENetNewWorks            uint64 `json:"se_netnew_works"`
	WorkMetas                uint32 `json:"work_metas"`
	InvalidLines             uint64 `json:"invalid_lines"`
}

type goldenRecord struct {
	Rank              int      `json:"rank"`
	CanonKey          string   `json:"canon_key"`
	MergedOLKeys      []string `json:"merged_ol_keys"`
	Title             string   `json:"title"`
	Authors           []string `json:"authors"`
	Year              int64    `json:"year"`
	BestPrintISBN13   string   `json:"best_print_isbn13"`
	ISBNs             []string `json:"isbns"`
	MedianPages       uint32   `json:"median_pages"`
	SPLCheckouts      int      `json:"spl_checkouts"`
	CoverID           uint32   `json:"cover_id"`
	CoverFile         string   `json:"cover_file"`
	Description       string   `json:"description"`
	Subjects          []string `json:"subjects"`
	Series            []string `json:"series"`
	Kind              string   `json:"kind"`
	GSFLabels         []string `json:"gsf_labels"`
	Demand            string   `json:"demand"`
	Pace              string   `json:"pace"`
	Continuity        string   `json:"continuity"`
	EmotionalWeight   string   `json:"emotional_weight"`
	Tones             []string `json:"tones"`
	ReadingProfileU8  *uint8   `json:"reading_profile_u8"`
	ToneMaskU8        *uint8   `json:"tone_mask_u8"`
	GenreThemeMaskU32 *uint32  `json:"genre_theme_mask_u32"`
	GSFMaskU32        *uint32  `json:"gsf_mask_u32"`
}

type goldenWorkRef struct {
	id      uint32
	pages   uint32
	coverID uint32
}

type goldenLineOrder struct {
	offset  int64
	length  int64
	lineNum int
	workIdx int
	rank    int
}

func runGolden(cfg Config, start time.Time) (Manifest, error) {
	if err := checkBootstrapTarget(cfg.OutL1Dir); err != nil {
		return Manifest{}, err
	}

	var coversRoot *os.Root
	if cfg.GoldenCoversRoot != "" {
		fi, err := os.Stat(cfg.GoldenCoversRoot)
		if err != nil {
			return Manifest{}, fmt.Errorf("golden-covers-root %q: %w", cfg.GoldenCoversRoot, err)
		}
		if !fi.IsDir() {
			return Manifest{}, fmt.Errorf("golden-covers-root %q is not a directory", cfg.GoldenCoversRoot)
		}
		coversRoot, err = os.OpenRoot(cfg.GoldenCoversRoot)
		if err != nil {
			return Manifest{}, fmt.Errorf("open golden-covers-root %q: %w", cfg.GoldenCoversRoot, err)
		}
		defer func() { _ = coversRoot.Close() }()
	}

	gs := GoldenManifestStats{
		Importer:   goldenManifestVer,
		SourcePath: cfg.GoldenPath,
		CoversRoot: cfg.GoldenCoversRoot,
	}

	// Pass 0: Validate JSONL syntax, required fields, rank ordering, line count, and compute SHA-256.
	totalWorks, sourceBytes, sourceSHA, ranksSorted, err := prepassGoldenJSONL(cfg.GoldenPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden pass 0: %w", err)
	}
	if totalWorks == 0 {
		return Manifest{}, errors.New("golden pass 0: refused to import empty 0-work JSONL")
	}
	gs.SourceBytes = sourceBytes
	gs.SourceSHA256 = sourceSHA
	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden pass 0 done (%d works, %d bytes, ranks_sorted=%v)", totalWorks, sourceBytes, ranksSorted)
	}

	b, err := store.NewSeedBuilder(cfg.OutL1Dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden seed builder: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = b.Abort()
		}
	}()

	// Pass 1: AddWork (taxonomy, year, merged aliases, SeedPopularity).
	refs := make([]goldenWorkRef, 0, totalWorks)
	var rankOrder []goldenLineOrder
	if !ranksSorted {
		rankOrder = make([]goldenLineOrder, 0, totalWorks)
	}
	err = scanGoldenJSONL(cfg.GoldenPath, func(lineNum int, offset, length int64, rec *goldenRecord) error {
		canonKey, aliases, kerr := validateCanonAndAliases(rec.CanonKey, rec.MergedOLKeys)
		if kerr != nil {
			return kerr
		}
		title := strings.TrimSpace(rec.Title)
		if title == "" {
			return errors.New("missing title")
		}
		profile, toneMask, genreMask, terr := validateAndBuildTaxonomy(rec)
		if terr != nil {
			return terr
		}

		var authors []string
		for _, a := range rec.Authors {
			if t := strings.TrimSpace(a); t != "" {
				authors = append(authors, t)
			}
		}

		var yr int16
		if rec.Year < math.MinInt16 || rec.Year > math.MaxInt16 {
			gs.YearClampedWorks++
			yr = 0
		} else {
			yr = int16(rec.Year)
		}
		switch {
		case yr < 0:
			gs.BCWorks++
		case yr == 0:
			gs.ZeroYearWorks++
		}
		if profile == 0 {
			gs.BlankProfileWorks++
			if toneMask == 0 && genreMask == 0 {
				gs.AllBlankTaxonomyWorks++
			}
		}
		switch {
		case strings.HasPrefix(canonKey, "loc:"):
			gs.SPLLOCWorks++
		case strings.HasPrefix(canonKey, "se:"):
			gs.SENetNewWorks++
		default:
			gs.OLWorks++
		}

		rank := rec.Rank
		if rank <= 0 {
			rank = lineNum
		}
		pop := seedPopularityFromRank(uint64(rank), uint64(totalWorks))

		w := model.Work{
			Key:            canonKey,
			Title:          title,
			Authors:        authors,
			Year:           yr,
			ReadingProfile: profile,
			ToneMask:       toneMask,
			GenreThemes:    genreMask,
			MedianPages:    rec.MedianPages,
			SeedPopularity: pop,
			MergedOLKeys:   aliases,
		}
		workID, aerr := b.AddWork(w)
		if aerr != nil {
			return fmt.Errorf("AddWork: %w", aerr)
		}
		gs.Aliases += uint64(len(aliases))
		workIdx := len(refs)
		refs = append(refs, goldenWorkRef{
			id:      workID,
			pages:   rec.MedianPages,
			coverID: rec.CoverID,
		})
		if !ranksSorted {
			rankOrder = append(rankOrder, goldenLineOrder{
				offset:  offset,
				length:  length,
				lineNum: lineNum,
				workIdx: workIdx,
				rank:    rank,
			})
		}
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden pass 1 (works): %w", err)
	}
	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden pass 1 works done (%d works, %d aliases, %d BC, %d blank profile)",
			len(refs), gs.Aliases, gs.BCWorks, gs.BlankProfileWorks)
	}

	// Pass 2: AddEdition + hardened cover publication in ascending rank order.
	// Normalized 978 ISBN-13s map 1:1 to derived ISBN-10s, so a single global
	// ISBN-13 dedup set suffices without holding a redundant ISBN-10 string map.
	cp := newCoverPublisher(cfg.GoldenCoversRoot, coversRoot, filepath.Join(cfg.OutL1Dir, "covers"))
	seenISBN13 := make(map[string]struct{}, totalWorks*2)
	localSeen := make(map[string]struct{}, 8)
	var uniqueISBN10s uint64

	processEditions := func(workIdx int, rec *goldenRecord) error {
		ref := refs[workIdx]
		coverSHA, cerr := cp.publish(rec.CoverFile)
		if cerr != nil {
			return fmt.Errorf("cover %q: %w", rec.CoverFile, cerr)
		}

		clear(localSeen)
		primaryISBN13 := ""
		if cand := strings.TrimSpace(rec.BestPrintISBN13); cand != "" {
			if norm, valid := normalizeToISBN13(cand); valid {
				localSeen[norm] = struct{}{}
				if _, dup := seenISBN13[norm]; dup {
					gs.ContendedISBNsSkipped++
				} else {
					primaryISBN13 = norm
				}
			} else {
				gs.InvalidISBNsSkipped++
			}
		}

		var extraISBN13s []string
		for _, raw := range rec.ISBNs {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			norm, valid := normalizeToISBN13(raw)
			if !valid {
				gs.InvalidISBNsSkipped++
				continue
			}
			if _, seen := localSeen[norm]; seen {
				continue
			}
			localSeen[norm] = struct{}{}
			if _, dup := seenISBN13[norm]; dup {
				gs.ContendedISBNsSkipped++
				continue
			}
			if primaryISBN13 == "" {
				primaryISBN13 = norm
			} else {
				extraISBN13s = append(extraISBN13s, norm)
			}
		}

		title := strings.TrimSpace(rec.Title)
		primaryISBN10 := ""
		if primaryISBN13 != "" {
			seenISBN13[primaryISBN13] = struct{}{}
			if i10, has10 := model.ISBN13To10(primaryISBN13); has10 {
				primaryISBN10 = i10
				uniqueISBN10s++
			}
		} else {
			gs.IdentifierFreeEditions++
			if coverSHA != [32]byte{} {
				gs.IdentifierFreeCoveredEds++
			}
		}

		primaryEd := model.Edition{
			WorkID:             ref.id,
			Title:              title,
			ISBN13:             primaryISBN13,
			ISBN10:             primaryISBN10,
			PageCount:          ref.pages,
			CoverSHA256:        coverSHA,
			OpenLibraryCoverID: ref.coverID,
		}
		if _, aerr := b.AddEdition(primaryEd); aerr != nil {
			return fmt.Errorf("AddEdition primary: %w", aerr)
		}

		for _, norm := range extraISBN13s {
			seenISBN13[norm] = struct{}{}
			i10 := ""
			if cand10, has10 := model.ISBN13To10(norm); has10 {
				i10 = cand10
				uniqueISBN10s++
			}
			ed := model.Edition{
				WorkID:             ref.id,
				Title:              title,
				ISBN13:             norm,
				ISBN10:             i10,
				CoverSHA256:        coverSHA,
				OpenLibraryCoverID: ref.coverID,
			}
			if _, aerr := b.AddEdition(ed); aerr != nil {
				return fmt.Errorf("AddEdition secondary %s: %w", norm, aerr)
			}
		}
		return nil
	}

	if ranksSorted {
		workIdx := 0
		err = scanGoldenJSONL(cfg.GoldenPath, func(_ int, _, _ int64, rec *goldenRecord) error {
			e := processEditions(workIdx, rec)
			workIdx++
			return e
		})
	} else {
		slices.SortFunc(rankOrder, func(a, b goldenLineOrder) int {
			if a.rank != b.rank {
				if a.rank < b.rank {
					return -1
				}
				return 1
			}
			if a.lineNum < b.lineNum {
				return -1
			}
			if a.lineNum > b.lineNum {
				return 1
			}
			return 0
		})
		err = scanGoldenJSONLByOrder(cfg.GoldenPath, rankOrder, func(item goldenLineOrder, rec *goldenRecord) error {
			return processEditions(item.workIdx, rec)
		})
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("golden pass 2 (editions): %w", err)
	}

	gs.UniqueISBN13s = uint64(len(seenISBN13))
	gs.UniqueISBN10s = uniqueISBN10s
	gs.CoversLinked = cp.linksCreated
	gs.CoversCopied = cp.copiesCreated
	gs.CoversDeduped = cp.deduped
	gs.UniqueCoverSHA256s = uint64(len(cp.uniqueSHAs))

	seenISBN13 = nil
	localSeen = nil
	rankOrder = nil
	cp = nil

	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden pass 2 editions done (isbn13=%d id_free=%d id_free_covered=%d invalid=%d contended=%d covers_linked=%d covers_deduped=%d)",
			gs.UniqueISBN13s, gs.IdentifierFreeEditions, gs.IdentifierFreeCoveredEds,
			gs.InvalidISBNsSkipped, gs.ContendedISBNsSkipped, gs.CoversLinked, gs.CoversDeduped)
	}

	// Pass 3: AddWorkMeta in strictly ascending WorkID order (file order).
	workIdx := 0
	err = scanGoldenJSONL(cfg.GoldenPath, func(_ int, _, _ int64, rec *goldenRecord) error {
		ref := refs[workIdx]
		workIdx++

		desc := strings.TrimSpace(rec.Description)
		var subjs []string
		for _, s := range rec.Subjects {
			if t := strings.TrimSpace(s); t != "" {
				subjs = append(subjs, t)
			}
		}
		var seriesName, seriesPos string
		for _, s := range rec.Series {
			if n, p := parseSeriesEntry(s); n != "" {
				seriesName, seriesPos = n, p
				break
			}
		}
		if desc == "" && len(subjs) == 0 && seriesName == "" {
			return nil
		}
		meta := model.WorkMeta{
			WorkID:         ref.id,
			Description:    desc,
			Subjects:       subjs,
			SeriesName:     seriesName,
			SeriesPosition: seriesPos,
		}
		if aerr := b.AddWorkMeta(meta); aerr != nil {
			return fmt.Errorf("AddWorkMeta: %w", aerr)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden pass 3 (work meta): %w", err)
	}

	stats, err := b.Close()
	if err != nil {
		return Manifest{}, fmt.Errorf("golden finalize snapshot: %w", err)
	}
	ok = true

	gs.Works = stats.Works
	gs.Editions = stats.Editions
	gs.WorkMetas = stats.WorkMetas

	var m Manifest
	m.BuildTimestamp = start.Format(time.RFC3339)
	m.DurationMS = time.Since(start).Milliseconds()
	m.Inputs = map[string]InputFileInfo{
		"golden": {
			Path:  cfg.GoldenPath,
			Bytes: sourceBytes,
		},
	}
	m.L1 = &L1ManifestStats{
		Dir:           cfg.OutL1Dir,
		Works:         stats.Works,
		Editions:      stats.Editions,
		WorkMetas:     stats.WorkMetas,
		SnapshotBytes: stats.SnapshotBytes,
		LSN:           stats.LSN,
	}
	m.Golden = &gs

	if err := writeManifestAtomic(filepath.Join(cfg.OutL1Dir, "seed-manifest.json"), m); err != nil {
		return Manifest{}, fmt.Errorf("write seed-manifest.json: %w", err)
	}
	return m, nil
}

func readBoundedTrimmedLine(br *bufio.Reader, scratch []byte, maxBytes int64) (line, nextScratch []byte, rawLen int64, eof bool, err error) {
	scratch = scratch[:0]
	for {
		frag, rerr := br.ReadSlice('\n')
		rawLen += int64(len(frag))
		if rawLen > maxBytes {
			return nil, scratch[:0], rawLen, false, fmt.Errorf("line exceeds maximum size of %d bytes", maxBytes)
		}
		switch {
		case rerr == nil:
			if len(scratch) == 0 {
				return bytes.TrimSpace(frag), scratch, rawLen, false, nil
			}
			scratch = append(scratch, frag...)
			return bytes.TrimSpace(scratch), scratch, rawLen, false, nil
		case errors.Is(rerr, bufio.ErrBufferFull):
			scratch = append(scratch, frag...)
		case errors.Is(rerr, io.EOF):
			if len(scratch) == 0 {
				return bytes.TrimSpace(frag), scratch, rawLen, true, nil
			}
			scratch = append(scratch, frag...)
			return bytes.TrimSpace(scratch), scratch, rawLen, true, nil
		default:
			return nil, scratch[:0], rawLen, false, rerr
		}
	}
}

func prepassGoldenJSONL(path string) (totalWorks int, fileBytes int64, shaHex string, ranksSorted bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, "", false, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	tr := io.TeeReader(f, h)
	br := bufio.NewReaderSize(tr, goldenReadBufBytes)

	var scratch []byte
	ranksSorted = true
	prevRank := 0
	lineNum := 0
	for {
		var line []byte
		var rawLen int64
		var eof bool
		var rerr error
		line, scratch, rawLen, eof, rerr = readBoundedTrimmedLine(br, scratch, maxGoldenLineBytes)
		fileBytes += rawLen
		if rerr != nil {
			return 0, 0, "", false, fmt.Errorf("line %d: %w", lineNum+1, rerr)
		}
		if len(line) > 0 {
			lineNum++
			var rec goldenRecord
			if uerr := json.Unmarshal(line, &rec); uerr != nil {
				return 0, 0, "", false, fmt.Errorf("line %d: malformed JSON: %w", lineNum, uerr)
			}
			if strings.TrimSpace(rec.CanonKey) == "" {
				return 0, 0, "", false, fmt.Errorf("line %d: missing canon_key", lineNum)
			}
			if strings.TrimSpace(rec.Title) == "" {
				return 0, 0, "", false, fmt.Errorf("line %d (%s): missing title", lineNum, rec.CanonKey)
			}
			rank := rec.Rank
			if rank <= 0 {
				rank = lineNum
			}
			if totalWorks > 0 && rank < prevRank {
				ranksSorted = false
			}
			prevRank = rank
			totalWorks++
		}
		if eof {
			break
		}
	}
	return totalWorks, fileBytes, hex.EncodeToString(h.Sum(nil)), ranksSorted, nil
}

func scanGoldenJSONL(path string, fn func(lineNum int, offset, length int64, rec *goldenRecord) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReaderSize(f, goldenReadBufBytes)
	var scratch []byte
	var offset int64
	lineNum := 0
	for {
		lineOff := offset
		var line []byte
		var rawLen int64
		var eof bool
		var rerr error
		line, scratch, rawLen, eof, rerr = readBoundedTrimmedLine(br, scratch, maxGoldenLineBytes)
		offset += rawLen
		if rerr != nil {
			return fmt.Errorf("line %d: %w", lineNum+1, rerr)
		}
		if len(line) > 0 {
			lineNum++
			var rec goldenRecord
			if uerr := json.Unmarshal(line, &rec); uerr != nil {
				return fmt.Errorf("line %d: malformed JSON: %w", lineNum, uerr)
			}
			if ferr := fn(lineNum, lineOff, rawLen, &rec); ferr != nil {
				return fmt.Errorf("line %d (%s): %w", lineNum, rec.CanonKey, ferr)
			}
		}
		if eof {
			break
		}
	}
	return nil
}

func scanGoldenJSONLByOrder(path string, order []goldenLineOrder, fn func(item goldenLineOrder, rec *goldenRecord) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	var buf []byte
	for _, item := range order {
		if item.length <= 0 || item.length > maxGoldenLineBytes {
			return fmt.Errorf("line %d: length %d out of bounds (1..%d)", item.lineNum, item.length, maxGoldenLineBytes)
		}
		if int64(cap(buf)) < item.length {
			buf = make([]byte, item.length)
		}
		chunk := buf[:item.length]
		if _, err := f.ReadAt(chunk, item.offset); err != nil {
			return fmt.Errorf("line %d: read offset %d len %d: %w", item.lineNum, item.offset, item.length, err)
		}
		line := bytes.TrimSpace(chunk)
		var rec goldenRecord
		if uerr := json.Unmarshal(line, &rec); uerr != nil {
			return fmt.Errorf("line %d: malformed JSON: %w", item.lineNum, uerr)
		}
		if ferr := fn(item, &rec); ferr != nil {
			return fmt.Errorf("line %d (%s): %w", item.lineNum, rec.CanonKey, ferr)
		}
	}
	return nil
}

func seedPopularityFromRank(rank, total uint64) uint16 {
	if total <= 1 {
		return math.MaxUint16
	}
	if rank < 1 {
		rank = 1
	}
	if rank > total {
		rank = total
	}
	num := (total - rank) * uint64(math.MaxUint16-1)
	den := total - 1
	val := uint64(1) + (num+den/2)/den
	if val < 1 {
		return 1
	}
	if val > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(val)
}

func validateCanonAndAliases(canonRaw string, mergedRaw []string) (canonKey string, aliases []string, err error) {
	trimmed := strings.TrimSpace(canonRaw)
	if trimmed == "" {
		return "", nil, errors.New("missing canon_key")
	}
	if strings.HasPrefix(trimmed, "loc:") || strings.HasPrefix(trimmed, "se:") {
		if !model.IsValidNonOLWorkKey(trimmed) {
			return "", nil, fmt.Errorf("invalid non-OL canon_key %q", trimmed)
		}
		canonKey = trimmed
	} else {
		norm := model.NormalizeOLWorkKey(trimmed)
		if norm == "" {
			return "", nil, fmt.Errorf("invalid OL canon_key %q", trimmed)
		}
		canonKey = norm
	}

	if len(mergedRaw) > 0 {
		var seen map[string]struct{}
		if len(mergedRaw) > 16 {
			seen = make(map[string]struct{}, len(mergedRaw))
		}
		aliases = make([]string, 0, len(mergedRaw))
		for _, raw := range mergedRaw {
			norm := model.NormalizeOLWorkKey(raw)
			if norm == "" {
				return "", nil, fmt.Errorf("invalid merged_ol_keys entry %q", raw)
			}
			if norm == canonKey {
				continue
			}
			dup := false
			if seen != nil {
				if _, ok := seen[norm]; ok {
					dup = true
				} else {
					seen[norm] = struct{}{}
				}
			} else {
				for _, prev := range aliases {
					if prev == norm {
						dup = true
						break
					}
				}
			}
			if dup {
				continue
			}
			aliases = append(aliases, norm)
		}
		if len(aliases) == 0 {
			aliases = nil
		}
	}
	return canonKey, aliases, nil
}

func validateAndBuildTaxonomy(rec *goldenRecord) (model.ReadingProfile, model.ToneMask, model.GenreThemeMask, error) {
	var profile model.ReadingProfile
	axes := [...]struct {
		axis model.ProfileAxis
		raw  string
	}{
		{model.AxisDemand, rec.Demand},
		{model.AxisPace, rec.Pace},
		{model.AxisContinuity, rec.Continuity},
		{model.AxisEmotionalWeight, rec.EmotionalWeight},
	}
	for _, item := range axes {
		s := strings.TrimSpace(item.raw)
		if s == "" {
			continue
		}
		val, ok := model.ParseAxisValue(item.axis, s)
		if !ok {
			return 0, 0, 0, fmt.Errorf("invalid %s label %q", item.axis.String(), item.raw)
		}
		profile = profile.WithAxis(item.axis, val)
	}
	if rec.ReadingProfileU8 == nil {
		return 0, 0, 0, errors.New("missing required reading_profile_u8")
	}
	if model.ReadingProfile(*rec.ReadingProfileU8) != profile {
		return 0, 0, 0, fmt.Errorf("reading_profile_u8 mismatch: got 0x%02x (%d), labels encode 0x%02x (%d)",
			*rec.ReadingProfileU8, *rec.ReadingProfileU8, uint8(profile), uint8(profile))
	}

	var toneMask model.ToneMask
	for _, raw := range rec.Tones {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		bit, ok := model.ParseTone(s)
		if !ok {
			return 0, 0, 0, fmt.Errorf("invalid tone label %q", raw)
		}
		toneMask |= bit
	}
	if !toneMask.Valid() {
		return 0, 0, 0, fmt.Errorf("tone labels exceed 5-bit mask or 2-tone limit: 0x%02x", uint8(toneMask))
	}
	if rec.ToneMaskU8 == nil {
		return 0, 0, 0, errors.New("missing required tone_mask_u8")
	}
	if model.ToneMask(*rec.ToneMaskU8) > model.AllTonesMask {
		return 0, 0, 0, fmt.Errorf("tone_mask_u8 out of range: %d", *rec.ToneMaskU8)
	}
	rawTone := model.ToneMask(*rec.ToneMaskU8)
	if !rawTone.Valid() {
		return 0, 0, 0, fmt.Errorf("tone_mask_u8 exceeds 2-tone limit: 0x%02x", uint8(rawTone))
	}
	if rawTone != toneMask {
		return 0, 0, 0, fmt.Errorf("tone_mask_u8 mismatch: got 0x%02x, labels encode 0x%02x", uint8(rawTone), uint8(toneMask))
	}

	var kindMask model.GenreThemeMask
	if k := strings.TrimSpace(rec.Kind); k != "" && !strings.EqualFold(k, "unknown") {
		bit, ok := model.ParseGenreTheme(k)
		if !ok || bit&model.KindMask == 0 || bit&^model.KindMask != 0 {
			return 0, 0, 0, fmt.Errorf("invalid kind label %q", rec.Kind)
		}
		kindMask = bit
	}

	var gsfMask model.GenreThemeMask
	for _, raw := range rec.GSFLabels {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		bit, ok := model.ParseGenreTheme(s)
		if !ok || bit&model.KindMask != 0 {
			return 0, 0, 0, fmt.Errorf("invalid gsf_label %q", raw)
		}
		gsfMask |= bit
	}

	genreMask := kindMask | gsfMask
	if !genreMask.Valid() {
		return 0, 0, 0, fmt.Errorf("genre_theme_mask exceeds 27-bit mask: 0x%08x", uint32(genreMask))
	}
	if rec.GenreThemeMaskU32 == nil {
		return 0, 0, 0, errors.New("missing required genre_theme_mask_u32")
	}
	if model.GenreThemeMask(*rec.GenreThemeMaskU32) > model.AllGenreThemesMask {
		return 0, 0, 0, fmt.Errorf("genre_theme_mask_u32 out of range: %d", *rec.GenreThemeMaskU32)
	}
	rawGenre := model.GenreThemeMask(*rec.GenreThemeMaskU32)
	if rawGenre != genreMask {
		return 0, 0, 0, fmt.Errorf("genre_theme_mask_u32 mismatch: got 0x%08x, labels encode 0x%08x", uint32(rawGenre), uint32(genreMask))
	}

	if rec.GSFMaskU32 == nil {
		return 0, 0, 0, errors.New("missing required gsf_mask_u32")
	}
	if model.GenreThemeMask(*rec.GSFMaskU32) > model.AllGenreThemesMask {
		return 0, 0, 0, fmt.Errorf("gsf_mask_u32 out of range: %d", *rec.GSFMaskU32)
	}
	rawGSF := model.GenreThemeMask(*rec.GSFMaskU32)
	if rawGSF&model.KindMask != 0 {
		return 0, 0, 0, fmt.Errorf("gsf_mask_u32 must not set kind bits 0..1: 0x%08x", uint32(rawGSF))
	}
	if rawGSF != gsfMask {
		return 0, 0, 0, fmt.Errorf("gsf_mask_u32 mismatch: got 0x%08x, gsf_labels encode 0x%08x", uint32(rawGSF), uint32(gsfMask))
	}
	if rawGSF != (genreMask &^ model.KindMask) {
		return 0, 0, 0, fmt.Errorf("gsf_mask_u32 mismatch with bits 2..26 of genre_theme_mask_u32: got 0x%08x, want 0x%08x",
			uint32(rawGSF), uint32(genreMask&^model.KindMask))
	}

	return profile, toneMask, genreMask, nil
}

func normalizeToISBN13(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if n13, ok := model.NormalizeISBN13(s); ok {
		return n13, true
	}
	if n13, ok := model.ISBN10To13(s); ok {
		return n13, true
	}
	return "", false
}

func parseSeriesEntry(raw string) (name, pos string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if strings.HasSuffix(s, ")") {
		if open := strings.LastIndex(s, "("); open > 0 {
			inner := strings.TrimSpace(s[open+1 : len(s)-1])
			if p, ok := parseSeriesPositionToken(inner); ok {
				if base := strings.TrimSpace(strings.TrimRight(s[:open], ",;:- ")); base != "" {
					return base, p
				}
			}
		}
	}
	if hash := strings.LastIndex(s, "#"); hash > 0 {
		cand := strings.TrimSpace(s[hash+1:])
		if isSeriesPosValue(cand) {
			if base := strings.TrimSpace(strings.TrimRight(s[:hash], ",;:- ")); base != "" {
				return base, cand
			}
		}
	}
	for _, sep := range []string{",", ";"} {
		if idx := strings.LastIndex(s, sep); idx > 0 {
			tail := strings.TrimSpace(s[idx+1:])
			if p, ok := parseSeriesPositionToken(tail); ok {
				if base := strings.TrimSpace(s[:idx]); base != "" {
					return base, p
				}
			}
		}
	}
	for _, kw := range []string{" book ", " volume ", " vol. ", " vol "} {
		if idx, end, ok := lastIndexFold(s, kw); ok && idx > 0 {
			cand := strings.TrimSpace(s[end:])
			if isSeriesPosValue(cand) {
				if base := strings.TrimSpace(s[:idx]); base != "" {
					return base, cand
				}
			}
		}
	}
	return s, ""
}

func matchFoldPrefix(s, prefix string) (int, bool) {
	si := 0
	for _, pr := range prefix {
		if si >= len(s) {
			return 0, false
		}
		sr, size := utf8.DecodeRuneInString(s[si:])
		if unicode.ToLower(sr) != unicode.ToLower(pr) {
			return 0, false
		}
		si += size
	}
	return si, true
}

func lastIndexFold(s, kw string) (start, end int, ok bool) {
	for i := range s {
		if e, matched := matchFoldPrefix(s[i:], kw); matched {
			start, end, ok = i, i+e, true
		}
	}
	return start, end, ok
}

func parseSeriesPositionToken(s string) (string, bool) {
	t := strings.TrimSpace(s)
	for _, prefix := range []string{"book ", "volume ", "vol. ", "vol ", "#"} {
		if end, ok := matchFoldPrefix(t, prefix); ok {
			cand := strings.TrimSpace(t[end:])
			if isSeriesPosValue(cand) {
				return cand, true
			}
			return "", false
		}
	}
	if isSeriesPosValue(t) {
		return t, true
	}
	return "", false
}

func isSeriesPosValue(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return true
}

type coverPublisher struct {
	rootDir       string
	root          *os.Root
	coversOutDir  string
	byRel         map[string][32]byte
	uniqueSHAs    map[[32]byte]struct{}
	createdShards map[string]struct{}
	linksCreated  uint64
	copiesCreated uint64
	deduped       uint64
}

func newCoverPublisher(rootDir string, root *os.Root, coversOutDir string) *coverPublisher {
	return &coverPublisher{
		rootDir:       rootDir,
		root:          root,
		coversOutDir:  coversOutDir,
		byRel:         make(map[string][32]byte),
		uniqueSHAs:    make(map[[32]byte]struct{}),
		createdShards: make(map[string]struct{}, 256),
	}
}

func validateRelCoverPath(cf string) ([]string, error) {
	if strings.ContainsRune(cf, 0) {
		return nil, errors.New("NUL byte in cover path")
	}
	if strings.Contains(cf, "\\") {
		return nil, errors.New("backslash not allowed in cover path")
	}
	if strings.HasPrefix(cf, "/") || filepath.IsAbs(cf) {
		return nil, errors.New("absolute cover path not allowed")
	}
	parts := strings.Split(cf, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("invalid cover path component %q", part)
		}
	}
	return parts, nil
}

func verifyExistingCoverFile(path string, expectedSHA [32]byte) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return fmt.Errorf("existing cover target %q is not a non-empty regular file", path)
	}
	if fi.Size() > maxGoldenCoverBytes {
		return fmt.Errorf("existing cover target %q size %d exceeds limit %d", path, fi.Size(), maxGoldenCoverBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	ffi, err := f.Stat()
	if err != nil {
		return err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(fi, ffi) {
		return fmt.Errorf("existing cover target %q changed during verification", path)
	}

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxGoldenCoverBytes+1))
	if err != nil {
		return fmt.Errorf("read existing cover target %q: %w", path, err)
	}
	if n <= 0 || n > maxGoldenCoverBytes {
		return fmt.Errorf("existing cover target %q byte length %d out of bounds", path, n)
	}
	var got [32]byte
	copy(got[:], h.Sum(nil))
	if got != expectedSHA {
		return fmt.Errorf("existing cover target %q sha256 mismatch: got %s, want %s",
			path, hex.EncodeToString(got[:]), hex.EncodeToString(expectedSHA[:]))
	}
	return nil
}

func writeAtomicImmutableFile(dir, dstPath string, data []byte, expectedSHA [32]byte) (created bool, err error) {
	tmp, err := os.CreateTemp(dir, ".cover-*.tmp")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Link(tmpPath, dstPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			if verr := verifyExistingCoverFile(dstPath, expectedSHA); verr != nil {
				return false, verr
			}
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// linkImmutableFile hardlinks srcAbs via a temporary path in shardDir, verifies
// the linked entry refers to the exact same regular file inode as expectedFI
// and stream-verifies its SHA-256 from the open temp fd (closing the os.Root ->
// os.Link pathname and same-inode in-place modification TOCTOU windows), then
// atomically publishes it to dstPath without overwriting existing immutable
// targets. On EXDEV it falls back to writing data (already read from the
// verified fd).
func linkImmutableFile(srcAbs, shardDir, dstPath string, expectedFI os.FileInfo, expectedSHA [32]byte, data []byte) (linked, copied bool, err error) {
	var tmpPath string
	for range 8 {
		var rb [12]byte
		if _, rerr := rand.Read(rb[:]); rerr != nil {
			return false, false, fmt.Errorf("generate temp link name: %w", rerr)
		}
		cand := filepath.Join(shardDir, ".cover-link-"+hex.EncodeToString(rb[:])+".tmp")
		lerr := os.Link(srcAbs, cand)
		if lerr == nil {
			tmpPath = cand
			break
		}
		if errors.Is(lerr, os.ErrExist) {
			continue
		}
		if errors.Is(lerr, syscall.EXDEV) {
			created, cerr := writeAtomicImmutableFile(shardDir, dstPath, data, expectedSHA)
			if cerr != nil {
				return false, false, cerr
			}
			return false, created, nil
		}
		return false, false, lerr
	}
	if tmpPath == "" {
		return false, false, errors.New("could not allocate unique temp cover link path")
	}
	defer func() { _ = os.Remove(tmpPath) }()

	tfi, err := os.Lstat(tmpPath)
	if err != nil {
		return false, false, err
	}
	if tfi.Mode()&os.ModeSymlink != 0 || !tfi.Mode().IsRegular() || !os.SameFile(expectedFI, tfi) {
		return false, false, errors.New("cover file changed during link")
	}
	tf, err := os.Open(tmpPath)
	if err != nil {
		return false, false, err
	}
	tffi, statErr := tf.Stat()
	if statErr != nil {
		_ = tf.Close()
		return false, false, statErr
	}
	if !tffi.Mode().IsRegular() || !os.SameFile(tfi, tffi) || !os.SameFile(expectedFI, tffi) {
		_ = tf.Close()
		return false, false, errors.New("cover file changed during link verification")
	}
	if tffi.Size() != int64(len(data)) {
		_ = tf.Close()
		return false, false, fmt.Errorf("cover file size changed during link: got %d, want %d", tffi.Size(), len(data))
	}
	h := sha256.New()
	n, readErr := io.Copy(h, io.LimitReader(tf, int64(len(data))+1))
	closeErr := tf.Close()
	if readErr != nil {
		return false, false, fmt.Errorf("read linked cover file: %w", readErr)
	}
	if closeErr != nil {
		return false, false, closeErr
	}
	if n != int64(len(data)) {
		return false, false, fmt.Errorf("cover file size changed during link verification: got %d, want %d", n, len(data))
	}
	var gotSHA [32]byte
	copy(gotSHA[:], h.Sum(nil))
	if gotSHA != expectedSHA {
		return false, false, fmt.Errorf("cover file sha256 changed during link: got %s, want %s",
			hex.EncodeToString(gotSHA[:]), hex.EncodeToString(expectedSHA[:]))
	}

	if err := os.Link(tmpPath, dstPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			if verr := verifyExistingCoverFile(dstPath, expectedSHA); verr != nil {
				return false, false, verr
			}
			return false, false, nil
		}
		return false, false, err
	}
	return true, false, nil
}

func (p *coverPublisher) publish(relRaw string) ([32]byte, error) {
	cf := strings.TrimSpace(relRaw)
	if cf == "" {
		return [32]byte{}, nil
	}
	if p.root == nil {
		return [32]byte{}, errors.New("cover_file specified without -golden-covers-root")
	}
	if cached, found := p.byRel[cf]; found {
		p.deduped++
		return cached, nil
	}

	parts, err := validateRelCoverPath(cf)
	if err != nil {
		return [32]byte{}, err
	}

	// Reject symlinks on every directory component as well as the leaf file.
	for i := 1; i < len(parts); i++ {
		dirRel := strings.Join(parts[:i], "/")
		di, lerr := p.root.Lstat(dirRel)
		if lerr != nil {
			return [32]byte{}, lerr
		}
		if di.Mode()&os.ModeSymlink != 0 {
			return [32]byte{}, fmt.Errorf("symlink directory component %q not allowed", dirRel)
		}
		if !di.IsDir() {
			return [32]byte{}, fmt.Errorf("path component %q is not a directory", dirRel)
		}
	}

	lfi, err := p.root.Lstat(cf)
	if err != nil {
		return [32]byte{}, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return [32]byte{}, errors.New("symlink cover file not allowed")
	}
	if !lfi.Mode().IsRegular() {
		return [32]byte{}, errors.New("cover file is not a regular file")
	}
	if lfi.Size() <= 0 || lfi.Size() > maxGoldenCoverBytes {
		return [32]byte{}, fmt.Errorf("cover file size %d out of bounds (1..%d)", lfi.Size(), maxGoldenCoverBytes)
	}

	f, err := p.root.Open(cf)
	if err != nil {
		return [32]byte{}, err
	}
	defer func() { _ = f.Close() }()

	ffi, err := f.Stat()
	if err != nil {
		return [32]byte{}, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return [32]byte{}, errors.New("cover file changed during open")
	}

	data, err := io.ReadAll(io.LimitReader(f, maxGoldenCoverBytes+1))
	if err != nil {
		return [32]byte{}, err
	}
	if len(data) == 0 || len(data) > maxGoldenCoverBytes {
		return [32]byte{}, fmt.Errorf("cover byte length %d out of bounds", len(data))
	}
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return [32]byte{}, errors.New("cover file is not a JPEG (bad magic bytes)")
	}
	imgCfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return [32]byte{}, fmt.Errorf("invalid JPEG header: %w", err)
	}
	if imgCfg.Width <= 0 || imgCfg.Height <= 0 ||
		imgCfg.Width > maxGoldenCoverDim || imgCfg.Height > maxGoldenCoverDim ||
		int64(imgCfg.Width)*int64(imgCfg.Height) > maxGoldenCoverPixels {
		return [32]byte{}, fmt.Errorf("invalid JPEG dimensions %dx%d", imgCfg.Width, imgCfg.Height)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return [32]byte{}, fmt.Errorf("invalid JPEG payload: %w", err)
	}

	sum := sha256.Sum256(data)
	hexStr := hex.EncodeToString(sum[:])
	shard := hexStr[:2]
	shardDir := filepath.Join(p.coversOutDir, shard)
	if _, made := p.createdShards[shard]; !made {
		if merr := os.MkdirAll(shardDir, 0o755); merr != nil {
			return [32]byte{}, fmt.Errorf("mkdir cover shard %q: %w", shardDir, merr)
		}
		p.createdShards[shard] = struct{}{}
	}
	dstPath := filepath.Join(shardDir, hexStr+".jpg")

	if _, statErr := os.Lstat(dstPath); statErr == nil {
		if verr := verifyExistingCoverFile(dstPath, sum); verr != nil {
			return [32]byte{}, verr
		}
		p.deduped++
		p.byRel[cf] = sum
		p.uniqueSHAs[sum] = struct{}{}
		return sum, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return [32]byte{}, statErr
	}

	srcAbs := filepath.Join(p.rootDir, filepath.FromSlash(cf))
	linked, copied, err := linkImmutableFile(srcAbs, shardDir, dstPath, ffi, sum, data)
	if err != nil {
		return [32]byte{}, fmt.Errorf("link cover %q -> %q: %w", cf, dstPath, err)
	}
	switch {
	case linked:
		p.linksCreated++
	case copied:
		p.copiesCreated++
	default:
		p.deduped++
	}

	p.byRel[cf] = sum
	p.uniqueSHAs[sum] = struct{}{}
	return sum, nil
}
