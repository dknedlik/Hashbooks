// Command hb-seed transforms Open Library monthly TSV dumps (.txt.gz or plain)
// into an immutable L2 ol-archive.bin and/or a hot L1 PZS1 snapshot.bin +
// seed-manifest.json using bounded RAM.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

const (
	lineBatchMaxLines      = 1024
	lineBatchMaxBytes      = 1 * 1024 * 1024
	maxPooledBatchCap      = 16 * 1024 * 1024
	workerBucketFlushBytes = 64 * 1024
)

type lineBatch struct {
	data  []byte
	lines []lineSpan
}

func (b *lineBatch) reset() {
	b.data = b.data[:0]
	b.lines = b.lines[:0]
}

var lineBatchPool = sync.Pool{
	New: func() any {
		return &lineBatch{
			data:  make([]byte, 0, lineBatchMaxBytes),
			lines: make([]lineSpan, 0, lineBatchMaxLines),
		}
	},
}

func acquireLineBatch() *lineBatch {
	b := lineBatchPool.Get().(*lineBatch)
	b.reset()
	return b
}

func releaseLineBatch(b *lineBatch) {
	if b == nil {
		return
	}
	if cap(b.data) > maxPooledBatchCap || cap(b.lines) > lineBatchMaxLines*4 {
		return
	}
	b.reset()
	lineBatchPool.Put(b)
}

type partitionStats struct {
	read              uint64
	accepted          uint64
	skipped           uint64
	unlinked          uint64
	invalidISBNs      uint64
	deadCoversDropped uint64
}

// runParallelPartition streams lines from path on 1 reader goroutine into pooled
// lineBatch buffers and processes them across workers goroutines in parallel.
// Errors cancel ctx promptly with zero goroutine leaks.
func runParallelPartition(
	path string,
	stage string,
	workers int,
	progress int,
	fn func(workerID int, batch *lineBatch, stats *partitionStats) error,
) (int64, partitionStats, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		errOnce  sync.Once
		firstErr error
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	batchCh := make(chan *lineBatch, workers*2)
	var processed atomic.Uint64
	var wg sync.WaitGroup
	perWorker := make([]partitionStats, workers)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			var local partitionStats
			defer func() { perWorker[workerID] = local }()
			for {
				select {
				case <-ctx.Done():
					return
				case batch, ok := <-batchCh:
					if !ok {
						return
					}
					prevRead := local.read
					err := fn(workerID, batch, &local)
					delta := local.read - prevRead
					releaseLineBatch(batch)
					if err != nil {
						setErr(err)
						return
					}
					if progress > 0 && delta > 0 {
						next := processed.Add(delta)
						prev := next - delta
						step := uint64(progress)
						if prev/step < next/step {
							log.Printf("hb-seed: %s processed %d records", stage, (next/step)*step)
						}
					}
				}
			}
		}(w)
	}

	var cur *lineBatch
	sendBatch := func(b *lineBatch) bool {
		select {
		case batchCh <- b:
			return true
		case <-ctx.Done():
			releaseLineBatch(b)
			return false
		}
	}

	fileSize, readErr := forEachTSVLine(path, func(line []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cur == nil {
			cur = acquireLineBatch()
		}
		off := len(cur.data)
		cur.data = append(cur.data, line...)
		cur.lines = append(cur.lines, lineSpan{off: uint32(off), len: uint32(len(line))})
		if len(cur.lines) >= lineBatchMaxLines || len(cur.data) >= lineBatchMaxBytes {
			toSend := cur
			cur = nil
			if !sendBatch(toSend) {
				return ctx.Err()
			}
		}
		return nil
	})
	if cur != nil {
		if readErr == nil && ctx.Err() == nil {
			_ = sendBatch(cur)
		} else {
			releaseLineBatch(cur)
		}
	}
	if readErr != nil && !errors.Is(readErr, context.Canceled) {
		setErr(readErr)
	}
	close(batchCh)
	wg.Wait()

	var total partitionStats
	for i := range perWorker {
		total.read += perWorker[i].read
		total.accepted += perWorker[i].accepted
		total.skipped += perWorker[i].skipped
		total.unlinked += perWorker[i].unlinked
		total.invalidISBNs += perWorker[i].invalidISBNs
		total.deadCoversDropped += perWorker[i].deadCoversDropped
	}
	return fileSize, total, firstErr
}

// Config configures an hb-seed build run.
type Config struct {
	AuthorsPath            string
	WorksPath              string
	EditionsPath           string
	RatingsPath            string
	ReadingLogPath         string
	CoversMetaPath         string
	OutArchive             string
	OutL1Dir               string
	GoldenPath             string
	GoldenV2Dir            string
	GoldenV2ManifestSHA256 string
	GoldenCoversRoot       string
	L1MaxWorks             int
	TempDir                string
	Buckets                int
	Workers                int
	NoColdIndex            bool
	Progress               int

	// Internal override for tests exercising multi-bucket joins with small IDs.
	bucketWorkSpan uint64
}

type demandCounts struct {
	ratings     uint32
	readingLogs uint32
}

func satInc(v *uint32) {
	if *v < math.MaxUint32 {
		*v++
	}
}

// InputFileInfo records metadata about an input dump file.
type InputFileInfo struct {
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// ParseStats records ingestion and filtering counts across all passes.
type ParseStats struct {
	RatingsRead         uint64 `json:"ratings_read"`
	RatingsAccepted     uint64 `json:"ratings_accepted"`
	ReadingLogRead      uint64 `json:"reading_log_read"`
	ReadingLogAccepted  uint64 `json:"reading_log_accepted"`
	AuthorsRead         uint64 `json:"authors_read"`
	AuthorsAccepted     uint64 `json:"authors_accepted"`
	AuthorsArenaBytes   int    `json:"authors_arena_bytes"`
	CoversMetaRead      uint64 `json:"covers_meta_read"`
	CoversMetaAccepted  uint64 `json:"covers_meta_accepted"`
	DeadCoversDropped   uint64 `json:"dead_covers_dropped"`
	WorksRead           uint64 `json:"works_read"`
	WorksAccepted       uint64 `json:"works_accepted"`
	WorksSkipped        uint64 `json:"works_skipped"`
	DuplicateWorks      uint64 `json:"duplicate_works"`
	EditionsRead        uint64 `json:"editions_read"`
	EditionsAccepted    uint64 `json:"editions_accepted"`
	EditionsSkipped     uint64 `json:"editions_skipped"`
	UnlinkedEditions    uint64 `json:"unlinked_editions"`
	DuplicateEditions   uint64 `json:"duplicate_editions"`
	CappedEditions      uint64 `json:"capped_editions"`
	InvalidISBNs        uint64 `json:"invalid_isbns"`
	L1EligibleWorks     uint64 `json:"l1_eligible_works"`
	L1SkippedDupEdition uint64 `json:"l1_skipped_dup_edition"`
}

// ArchiveManifestStats summarizes the built L2 ol-archive.bin file.
type ArchiveManifestStats struct {
	Path           string `json:"path"`
	Bytes          uint64 `json:"bytes"`
	Works          uint64 `json:"works"`
	Editions       uint64 `json:"editions"`
	ISBNs          uint64 `json:"isbns"`
	Terms          uint64 `json:"terms"`
	WorkBlocks     uint64 `json:"work_blocks"`
	HasColdIndex   bool   `json:"has_cold_index"`
	Verified       bool   `json:"verified"`
	WorksIdxPages  int    `json:"works_index_pages"`
	ISBNIdxPages   int    `json:"isbn_index_pages"`
	EdIdxPages     int    `json:"edition_index_pages"`
	ColdVocabPages int    `json:"cold_vocab_pages"`
}

// L1ManifestStats summarizes the built L1 snapshot.bin directory.
type L1ManifestStats struct {
	Dir                 string `json:"dir"`
	Works               uint32 `json:"works"`
	Editions            uint32 `json:"editions"`
	WorksWithoutEdition uint32 `json:"works_without_edition"`
	WorkMetas           uint32 `json:"work_metas"`
	ISBNAliases         uint32 `json:"isbn_aliases,omitempty"`
	TitleAliases        uint32 `json:"title_aliases,omitempty"`
	KeyOverrides        uint32 `json:"key_overrides,omitempty"`
	SnapshotBytes       int64  `json:"snapshot_bytes"`
	LSN                 uint64 `json:"lsn"`
}

// Manifest is emitted as seed-manifest.json in the L1 output directory.
type Manifest struct {
	SchemaVersion  string                   `json:"schema_version,omitempty"`
	BuildTimestamp string                   `json:"build_timestamp"`
	DurationMS     int64                    `json:"duration_ms"`
	Inputs         map[string]InputFileInfo `json:"inputs"`
	Config         struct {
		Buckets    int  `json:"buckets"`
		Workers    int  `json:"workers"`
		L1MaxWorks int  `json:"l1_max_works"`
		ColdIndex  bool `json:"cold_index"`
	} `json:"config"`
	ParseStats ParseStats             `json:"parse_stats"`
	Archive    *ArchiveManifestStats  `json:"archive,omitempty"`
	L1         *L1ManifestStats       `json:"l1,omitempty"`
	Golden     *GoldenManifestStats   `json:"golden,omitempty"`
	GoldenV2   *GoldenV2ManifestStats `json:"golden_v2,omitempty"`
}

func main() {
	var cfg Config
	flag.StringVar(&cfg.AuthorsPath, "authors", "", "path to ol_dump_authors_latest.txt.gz (optional)")
	flag.StringVar(&cfg.WorksPath, "works", "", "path to ol_dump_works_latest.txt.gz (required in OL dump mode)")
	flag.StringVar(&cfg.EditionsPath, "editions", "", "path to ol_dump_editions_latest.txt.gz (required in OL dump mode)")
	flag.StringVar(&cfg.RatingsPath, "ratings", "", "path to ol_dump_ratings_latest.txt.gz (optional)")
	flag.StringVar(&cfg.ReadingLogPath, "reading-log", "", "path to ol_dump_reading-log_latest.txt.gz (optional)")
	flag.StringVar(&cfg.CoversMetaPath, "covers-meta", "", "path to Open Library covers metadata dump .txt or .txt.gz (optional)")
	flag.StringVar(&cfg.GoldenPath, "golden", "", "path to golden_catalog_v1.jsonl (enables golden catalog import mode)")
	flag.StringVar(&cfg.GoldenV2Dir, "golden-v2", "", "path to golden_catalog_v2 directory (enables golden v2 multi-file import mode)")
	flag.StringVar(&cfg.GoldenV2ManifestSHA256, "golden-v2-manifest-sha256", "", "optional expected SHA-256 hex digest of manifest.json for -golden-v2 mode")
	flag.StringVar(&cfg.GoldenCoversRoot, "golden-covers-root", "", "base directory containing covers-l/ and covers-se-style-b/ for -golden or -golden-v2 mode")
	flag.StringVar(&cfg.OutArchive, "out-archive", "", "output path for L2 ol-archive.bin")
	flag.StringVar(&cfg.OutL1Dir, "out-l1", "", "output directory for L1 snapshot.bin + wal.log + seed-manifest.json")
	flag.IntVar(&cfg.L1MaxWorks, "l1-max-works", 1_000_000, "maximum works to include in L1 RAM seed")
	flag.StringVar(&cfg.TempDir, "temp-dir", "", "temporary directory for bucketed join and external sort")
	flag.IntVar(&cfg.Buckets, "buckets", 64, "number of OLWorkNum range buckets for bounded-RAM join")
	flag.IntVar(&cfg.Workers, "workers", max(runtime.NumCPU(), 1), "number of parallel parse/partition workers (minimum 1)")
	flag.BoolVar(&cfg.NoColdIndex, "no-cold-index", false, "omit cold inverted index from ol-archive.bin")
	flag.IntVar(&cfg.Progress, "progress", 1_000_000, "log progress every N records (0 disables)")
	flag.Parse()

	if _, err := run(cfg); err != nil {
		log.Fatalf("hb-seed: %v", err)
	}
}

func validateConfig(cfg *Config) error {
	if cfg.GoldenPath != "" && cfg.GoldenV2Dir != "" {
		return errors.New("-golden and -golden-v2 are mutually exclusive")
	}
	if cfg.GoldenV2ManifestSHA256 != "" {
		if cfg.GoldenV2Dir == "" {
			return errors.New("-golden-v2-manifest-sha256 requires -golden-v2")
		}
		if _, err := normalizeSHA256Hex(cfg.GoldenV2ManifestSHA256); err != nil {
			return fmt.Errorf("-golden-v2-manifest-sha256: %w", err)
		}
	}
	if cfg.GoldenV2Dir != "" {
		if cfg.OutL1Dir == "" {
			return errors.New("-out-l1 is required when -golden-v2 is set")
		}
		if cfg.WorksPath != "" || cfg.EditionsPath != "" || cfg.AuthorsPath != "" ||
			cfg.RatingsPath != "" || cfg.ReadingLogPath != "" || cfg.CoversMetaPath != "" ||
			cfg.OutArchive != "" {
			return errors.New("-golden-v2 cannot be combined with Open Library dump flags (-works, -editions, -authors, -ratings, -reading-log, -covers-meta, -out-archive)")
		}
		return nil
	}
	if cfg.GoldenPath != "" {
		if cfg.OutL1Dir == "" {
			return errors.New("-out-l1 is required when -golden is set")
		}
		if cfg.WorksPath != "" || cfg.EditionsPath != "" || cfg.AuthorsPath != "" ||
			cfg.RatingsPath != "" || cfg.ReadingLogPath != "" || cfg.CoversMetaPath != "" ||
			cfg.OutArchive != "" {
			return errors.New("-golden cannot be combined with Open Library dump flags (-works, -editions, -authors, -ratings, -reading-log, -covers-meta, -out-archive)")
		}
		return nil
	}
	if cfg.GoldenCoversRoot != "" {
		return errors.New("-golden-covers-root requires -golden or -golden-v2")
	}
	if cfg.WorksPath == "" {
		return errors.New("-works is required")
	}
	if cfg.EditionsPath == "" {
		return errors.New("-editions is required")
	}
	if cfg.OutArchive == "" && cfg.OutL1Dir == "" {
		return errors.New("at least one of -out-archive or -out-l1 is required")
	}
	if cfg.Buckets < 1 {
		return fmt.Errorf("-buckets must be >= 1, got %d", cfg.Buckets)
	}
	if cfg.Workers < 1 {
		cfg.Workers = max(runtime.NumCPU(), 1)
	}
	if cfg.L1MaxWorks < 0 {
		return fmt.Errorf("-l1-max-works must be >= 0, got %d", cfg.L1MaxWorks)
	}
	if cfg.bucketWorkSpan == 0 {
		cfg.bucketWorkSpan = defaultBucketWorkSpan
	}
	return nil
}

func checkBootstrapTarget(dir string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", dir)
	}
	for _, name := range []string{"snapshot.bin", "snapshot.prev.bin", "users"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("refusing to seed populated L1 directory: %s exists in %q", name, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if fi, err := os.Lstat(filepath.Join(dir, "wal.log")); err == nil && fi.Size() > 0 {
		return fmt.Errorf("refusing to seed populated L1 directory: wal.log is non-empty (%d bytes)", fi.Size())
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func run(cfg Config) (Manifest, error) {
	start := time.Now().UTC()
	if err := validateConfig(&cfg); err != nil {
		return Manifest{}, err
	}
	if cfg.GoldenPath != "" {
		return runGolden(cfg, start)
	}
	if cfg.GoldenV2Dir != "" {
		return runGoldenV2(cfg, start)
	}

	// Fail fast before expensive dump passes if L1 target is already populated.
	if cfg.OutL1Dir != "" {
		if err := checkBootstrapTarget(cfg.OutL1Dir); err != nil {
			return Manifest{}, err
		}
	}

	// Prepare an isolated per-run temp workspace so pre-existing files inside
	// cfg.TempDir and concurrent runs are never clobbered.
	if cfg.TempDir != "" {
		if err := os.MkdirAll(cfg.TempDir, 0o755); err != nil {
			return Manifest{}, err
		}
	}
	runTempDir, err := os.MkdirTemp(cfg.TempDir, "hb-seed-*")
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = os.RemoveAll(runTempDir) }()

	workBucketDir := filepath.Join(runTempDir, "buckets")
	if err := os.MkdirAll(workBucketDir, 0o755); err != nil {
		return Manifest{}, err
	}

	var stageArchivePath string
	archivePublished := false
	if cfg.OutArchive != "" {
		outDir := filepath.Dir(cfg.OutArchive)
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return Manifest{}, err
		}
		tmpFile, err := os.CreateTemp(outDir, ".olarchive-stage-*.tmp")
		if err != nil {
			return Manifest{}, err
		}
		stageArchivePath = tmpFile.Name()
		_ = tmpFile.Close()
		defer func() {
			if !archivePublished {
				_ = os.Remove(stageArchivePath)
			}
		}()
	} else {
		stageArchivePath = filepath.Join(runTempDir, "ol-archive.tmp.bin")
	}

	var m Manifest
	m.BuildTimestamp = start.Format(time.RFC3339)
	m.Inputs = make(map[string]InputFileInfo)
	m.Config.Buckets = cfg.Buckets
	m.Config.Workers = cfg.Workers
	m.Config.L1MaxWorks = cfg.L1MaxWorks
	m.Config.ColdIndex = !cfg.NoColdIndex

	logProg := func(stage string, n uint64) {
		if cfg.Progress > 0 && n%uint64(cfg.Progress) == 0 {
			log.Printf("hb-seed: %s processed %d records", stage, n)
		}
	}

	// Pass 1: Demand signals (ratings + reading-log).
	demand := make(map[uint32]demandCounts)
	if cfg.RatingsPath != "" {
		sz, err := forEachTSVLine(cfg.RatingsPath, func(line []byte) error {
			m.ParseStats.RatingsRead++
			logProg("ratings", m.ParseStats.RatingsRead)
			col, _, _ := bytes.Cut(line, []byte{'\t'})
			if wn, ok := parseOLWorkNumBytes(col); ok {
				dc := demand[wn]
				satInc(&dc.ratings)
				demand[wn] = dc
				m.ParseStats.RatingsAccepted++
			}
			return nil
		})
		if err != nil {
			return Manifest{}, fmt.Errorf("pass 1 (ratings): %w", err)
		}
		m.Inputs["ratings"] = InputFileInfo{Path: cfg.RatingsPath, Bytes: sz}
		log.Printf("hb-seed: pass 1 ratings done (%d/%d accepted)", m.ParseStats.RatingsAccepted, m.ParseStats.RatingsRead)
	}
	if cfg.ReadingLogPath != "" {
		sz, err := forEachTSVLine(cfg.ReadingLogPath, func(line []byte) error {
			m.ParseStats.ReadingLogRead++
			logProg("reading-log", m.ParseStats.ReadingLogRead)
			col, _, _ := bytes.Cut(line, []byte{'\t'})
			if wn, ok := parseOLWorkNumBytes(col); ok {
				dc := demand[wn]
				satInc(&dc.readingLogs)
				demand[wn] = dc
				m.ParseStats.ReadingLogAccepted++
			}
			return nil
		})
		if err != nil {
			return Manifest{}, fmt.Errorf("pass 1 (reading-log): %w", err)
		}
		m.Inputs["reading_log"] = InputFileInfo{Path: cfg.ReadingLogPath, Bytes: sz}
		log.Printf("hb-seed: pass 1 reading-log done (%d/%d accepted)", m.ParseStats.ReadingLogAccepted, m.ParseStats.ReadingLogRead)
	}

	// Pass 2: Authors into a flat, pointer-free byte arena.
	var authors *authorArena
	if cfg.AuthorsPath != "" {
		authors = newAuthorArena()
		sz, err := forEachTSVLine(cfg.AuthorsPath, func(line []byte) error {
			m.ParseStats.AuthorsRead++
			logProg("authors", m.ParseStats.AuthorsRead)
			_, key, _, payload, ok := splitDumpTSV(line)
			if !ok {
				return nil
			}
			id, name, valid := parseOLAuthorJSON(key, payload)
			if !valid {
				return nil
			}
			if authors.add(id, name) {
				m.ParseStats.AuthorsAccepted++
			}
			return nil
		})
		if err != nil {
			return Manifest{}, fmt.Errorf("pass 2 (authors): %w", err)
		}
		m.ParseStats.AuthorsArenaBytes = authors.bytes()
		m.Inputs["authors"] = InputFileInfo{Path: cfg.AuthorsPath, Bytes: sz}
		log.Printf("hb-seed: pass 2 authors done (%d/%d accepted, %.1f MiB arena)",
			m.ParseStats.AuthorsAccepted, m.ParseStats.AuthorsRead, float64(authors.bytes())/(1024*1024))
	}

	// Optional Pass 2B: Covers metadata quality index (pointer-free, read-only across Pass 3 & 5).
	var covers *coverMetaTable
	if cfg.CoversMetaPath != "" {
		covers = newCoverMetaTable()
		sz, err := forEachTSVLine(cfg.CoversMetaPath, func(line []byte) error {
			m.ParseStats.CoversMetaRead++
			logProg("covers-meta", m.ParseStats.CoversMetaRead)
			id, w, h, ok := parseCoverMetaLine(line)
			if !ok {
				return nil
			}
			tier := classifyCoverDimensions(w, h)
			covers.set(id, tier)
			if tier > coverTierDead {
				m.ParseStats.CoversMetaAccepted++
			}
			return nil
		})
		if err != nil {
			return Manifest{}, fmt.Errorf("pass 2 (covers-meta): %w", err)
		}
		if m.ParseStats.CoversMetaAccepted == 0 {
			return Manifest{}, fmt.Errorf("pass 2 (covers-meta): refused to apply empty or invalid covers metadata file %q (%d rows read, 0 live covers)",
				cfg.CoversMetaPath, m.ParseStats.CoversMetaRead)
		}
		m.Inputs["covers_meta"] = InputFileInfo{Path: cfg.CoversMetaPath, Bytes: sz}
		log.Printf("hb-seed: pass 2B covers-meta done (%d/%d live, %.1f MiB dense table)",
			m.ParseStats.CoversMetaAccepted, m.ParseStats.CoversMetaRead, float64(covers.bytes())/(1024*1024))
	}

	// Pass 3A: Partition works into ascending OLWorkNum range buckets in parallel.
	workWriters, err := openBucketWriters(workBucketDir, "work", cfg.Buckets)
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 3 (open work buckets): %w", err)
	}
	workScratches := make([]workParseScratch, cfg.Workers)
	workStageBufs := make([][][]byte, cfg.Workers)
	for w := range cfg.Workers {
		workScratches[w].covers = covers
		workStageBufs[w] = make([][]byte, cfg.Buckets)
	}
	worksSize, workStats, err := runParallelPartition(cfg.WorksPath, "works", cfg.Workers, cfg.Progress,
		func(workerID int, batch *lineBatch, st *partitionStats) error {
			scratch := &workScratches[workerID]
			stage := workStageBufs[workerID]
			for _, sp := range batch.lines {
				st.read++
				line := batch.data[sp.off : sp.off+sp.len]
				tw, valid := scratch.parseWorkLine(line, authors)
				if !valid {
					st.skipped++
					continue
				}
				if scratch.droppedDeadCover {
					st.deadCoversDropped++
				}
				b := bucketForWork(tw.rec.OLWorkNum, cfg.Buckets, cfg.bucketWorkSpan)
				stage[b] = appendFramedTempWork(stage[b], tw)
				if len(stage[b]) >= workerBucketFlushBytes {
					if err := workWriters.writeRaw(b, stage[b]); err != nil {
						return err
					}
					stage[b] = stage[b][:0]
				}
				st.accepted++
			}
			return nil
		})
	if err == nil {
		for w := range cfg.Workers {
			for b := range cfg.Buckets {
				if len(workStageBufs[w][b]) > 0 {
					if ferr := workWriters.writeRaw(b, workStageBufs[w][b]); ferr != nil {
						err = ferr
						break
					}
					workStageBufs[w][b] = nil
				}
			}
			if err != nil {
				break
			}
		}
	}
	workScratches = nil
	workStageBufs = nil
	closeWorkErr := workWriters.close()
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 3 (works): %w", err)
	}
	if closeWorkErr != nil {
		return Manifest{}, fmt.Errorf("pass 3 (flush work buckets): %w", closeWorkErr)
	}
	m.ParseStats.WorksRead = workStats.read
	m.ParseStats.WorksAccepted = workStats.accepted
	m.ParseStats.WorksSkipped = workStats.skipped
	m.Inputs["works"] = InputFileInfo{Path: cfg.WorksPath, Bytes: worksSize}
	log.Printf("hb-seed: pass 3A works done (%d/%d accepted, %d skipped, %d workers)",
		m.ParseStats.WorksAccepted, m.ParseStats.WorksRead, m.ParseStats.WorksSkipped, cfg.Workers)

	// Release the author arena now that work authors have been resolved.
	authors = nil
	runtime.GC()

	// Pass 3B: Partition editions into the exact same OLWorkNum range buckets in parallel.
	edWriters, err := openBucketWriters(workBucketDir, "ed", cfg.Buckets)
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 3 (open edition buckets): %w", err)
	}
	edScratches := make([]editionParseScratch, cfg.Workers)
	edStageBufs := make([][][]byte, cfg.Workers)
	for w := range cfg.Workers {
		edScratches[w].covers = covers
		edStageBufs[w] = make([][]byte, cfg.Buckets)
	}
	editionsSize, edStats, err := runParallelPartition(cfg.EditionsPath, "editions", cfg.Workers, cfg.Progress,
		func(workerID int, batch *lineBatch, st *partitionStats) error {
			scratch := &edScratches[workerID]
			stage := edStageBufs[workerID]
			for _, sp := range batch.lines {
				st.read++
				line := batch.data[sp.off : sp.off+sp.len]
				te, outcome, badISBNs := scratch.parseEditionLine(line)
				st.invalidISBNs += uint64(badISBNs)
				switch outcome {
				case editionMalformed:
					st.skipped++
					continue
				case editionUnlinked:
					st.unlinked++
					st.skipped++
					continue
				}
				if scratch.droppedDeadCover {
					st.deadCoversDropped++
				}
				b := bucketForWork(te.olWorkNum, cfg.Buckets, cfg.bucketWorkSpan)
				stage[b] = appendFramedTempEdition(stage[b], te)
				if len(stage[b]) >= workerBucketFlushBytes {
					if err := edWriters.writeRaw(b, stage[b]); err != nil {
						return err
					}
					stage[b] = stage[b][:0]
				}
				st.accepted++
			}
			return nil
		})
	if err == nil {
		for w := range cfg.Workers {
			for b := range cfg.Buckets {
				if len(edStageBufs[w][b]) > 0 {
					if ferr := edWriters.writeRaw(b, edStageBufs[w][b]); ferr != nil {
						err = ferr
						break
					}
					edStageBufs[w][b] = nil
				}
			}
			if err != nil {
				break
			}
		}
	}
	edScratches = nil
	edStageBufs = nil
	closeEdErr := edWriters.close()
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 3 (editions): %w", err)
	}
	if closeEdErr != nil {
		return Manifest{}, fmt.Errorf("pass 3 (flush edition buckets): %w", closeEdErr)
	}
	m.ParseStats.EditionsRead = edStats.read
	m.ParseStats.EditionsAccepted = edStats.accepted
	m.ParseStats.EditionsSkipped = edStats.skipped
	m.ParseStats.UnlinkedEditions = edStats.unlinked
	m.ParseStats.InvalidISBNs = edStats.invalidISBNs
	m.ParseStats.DeadCoversDropped = workStats.deadCoversDropped + edStats.deadCoversDropped
	m.Inputs["editions"] = InputFileInfo{Path: cfg.EditionsPath, Bytes: editionsSize}
	if cfg.OutL1Dir == "" {
		covers = nil
	}
	log.Printf("hb-seed: pass 3B editions done (%d/%d accepted, %d unlinked, %d invalid ISBNs, %d workers)",
		m.ParseStats.EditionsAccepted, m.ParseStats.EditionsRead, m.ParseStats.UnlinkedEditions, m.ParseStats.InvalidISBNs, cfg.Workers)

	// Pass 4: Pipelined per-bucket join (1-bucket double-buffered prefetch) ->
	// olarchive.Writer + bounded top-K L1 min-heap.
	aw, err := olarchive.NewWriter(stageArchivePath, olarchive.WriterOptions{
		DisableColdIndex: cfg.NoColdIndex,
		TempDir:          runTempDir,
		BuildUnix:        start.Unix(),
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 4 (new archive writer): %w", err)
	}

	topK := &l1MinHeap{limit: cfg.L1MaxWorks}
	currArena := newBucketArena()
	nextArena := newBucketArena()

	var prefetchDone chan struct{}
	startPrefetch := func(b int, arena *bucketArena) {
		ch := make(chan struct{})
		prefetchDone = ch
		go func() {
			defer close(ch)
			prepareBucket(b, workWriters.paths[b], edWriters.paths[b], arena)
		}()
	}
	waitPrefetch := func() {
		if prefetchDone != nil {
			<-prefetchDone
			prefetchDone = nil
		}
	}

	if cfg.Buckets > 0 {
		startPrefetch(0, currArena)
	}
	for b := range cfg.Buckets {
		waitPrefetch()
		if currArena.err != nil {
			_ = aw.Abort()
			return Manifest{}, currArena.err
		}
		if b+1 < cfg.Buckets {
			startPrefetch(b+1, nextArena)
		}

		m.ParseStats.DuplicateWorks += currArena.dupWorks
		m.ParseStats.DuplicateEditions += currArena.dupEditions
		m.ParseStats.CappedEditions += currArena.cappedEditions

		for i := range currArena.works {
			rec := &currArena.works[i].rec
			dc := demand[rec.OLWorkNum]
			delete(demand, rec.OLWorkNum)

			hasCover := rec.CoverID != 0
			hasISBN := false
			for _, ed := range rec.Editions {
				if ed.CoverID != 0 {
					hasCover = true
				}
				if ed.ISBN13 != 0 || ed.ISBN10 != "" {
					hasISBN = true
				}
				if hasCover && hasISBN {
					break
				}
			}
			rec.SeedPopularity = computeSeedPopularity(
				dc.readingLogs,
				dc.ratings,
				uint32(len(rec.Editions)),
				hasCover,
				hasISBN,
				rec.Description != "",
				len(rec.Authors) > 0,
			)
			if err := aw.AddWork(*rec); err != nil {
				waitPrefetch()
				_ = aw.Abort()
				return Manifest{}, fmt.Errorf("pass 4 (archive AddWork OL%dW): %w", rec.OLWorkNum, err)
			}
			if cfg.OutL1Dir != "" && cfg.L1MaxWorks > 0 && isL1Eligible(*rec, dc.readingLogs, dc.ratings) {
				m.ParseStats.L1EligibleWorks++
				topK.offer(l1Candidate{olWorkNum: rec.OLWorkNum, seedPop: rec.SeedPopularity})
			}
		}

		currArena, nextArena = nextArena, currArena
	}
	waitPrefetch()
	*currArena = bucketArena{}
	*nextArena = bucketArena{}
	// Release remaining demand map entries (works not present in the works dump).
	demand = nil

	archStats, err := aw.Close()
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 4 (finalize archive): %w", err)
	}
	if archStats.WorkCount == 0 {
		return Manifest{}, errors.New("pass 4 (archive): refused to publish empty 0-work archive (check -works and -editions inputs)")
	}
	verifiedStats, err := olarchive.Verify(stageArchivePath)
	if err != nil {
		return Manifest{}, fmt.Errorf("pass 4 (verify archive): %w", err)
	}
	if cfg.OutArchive != "" {
		if err := os.Rename(stageArchivePath, cfg.OutArchive); err != nil {
			return Manifest{}, fmt.Errorf("pass 4 (publish archive): %w", err)
		}
		archivePublished = true
		if df, err := os.Open(filepath.Dir(cfg.OutArchive)); err == nil {
			_ = df.Sync()
			_ = df.Close()
		}
	}
	archivePath := stageArchivePath
	if cfg.OutArchive != "" {
		archivePath = cfg.OutArchive
	}
	log.Printf("hb-seed: pass 4 archive verified (%d works, %d editions, %d ISBNs, %d terms, %.1f MiB)",
		verifiedStats.WorkCount, verifiedStats.EditionCount, verifiedStats.ISBNCount,
		verifiedStats.TermCount, float64(verifiedStats.FileSize)/(1024*1024))

	if cfg.OutArchive != "" {
		m.Archive = &ArchiveManifestStats{
			Path:           cfg.OutArchive,
			Bytes:          archStats.FileSize,
			Works:          archStats.WorkCount,
			Editions:       archStats.EditionCount,
			ISBNs:          archStats.ISBNCount,
			Terms:          archStats.TermCount,
			WorkBlocks:     archStats.WorkBlockCount,
			HasColdIndex:   archStats.HasColdIndex(),
			Verified:       true,
			WorksIdxPages:  archStats.WorksIndexPages,
			ISBNIdxPages:   archStats.ISBNIndexPages,
			EdIdxPages:     archStats.EditionIndexPages,
			ColdVocabPages: archStats.ColdVocabPages,
		}
	}

	// Pass 5: Build hot L1 snapshot.bin from top-K candidates in descending SeedPopularity order.
	if cfg.OutL1Dir != "" {
		if cfg.L1MaxWorks > 0 && topK.Len() == 0 {
			if cfg.AuthorsPath == "" {
				return Manifest{}, errors.New("pass 5 (build L1): 0 eligible L1 works (ref-based Open Library works require -authors to resolve author names)")
			}
			return Manifest{}, errors.New("pass 5 (build L1): 0 eligible L1 works; refusing to publish empty L1 snapshot")
		}
		l1Stats, skippedDupEds, err := buildL1Snapshot(archivePath, cfg.OutL1Dir, topK.sortedDesc(), covers)
		if err != nil {
			return Manifest{}, fmt.Errorf("pass 5 (build L1): %w", err)
		}
		m.ParseStats.L1SkippedDupEdition = skippedDupEds
		m.L1 = l1Stats
		log.Printf("hb-seed: pass 5 L1 snapshot done (%d works, %d editions, %d without edition, %.1f MiB)",
			l1Stats.Works, l1Stats.Editions, l1Stats.WorksWithoutEdition,
			float64(l1Stats.SnapshotBytes)/(1024*1024))
	}

	m.DurationMS = time.Since(start).Milliseconds()
	if cfg.OutL1Dir != "" {
		if err := writeManifestAtomic(filepath.Join(cfg.OutL1Dir, "seed-manifest.json"), m); err != nil {
			return Manifest{}, fmt.Errorf("write seed-manifest.json: %w", err)
		}
	}
	return m, nil
}

type stagedL1Edition struct {
	ed model.Edition
}

func buildL1Snapshot(archivePath, outDir string, candidates []l1Candidate, covers *coverMetaTable) (*L1ManifestStats, uint64, error) {
	reader, err := olarchive.Open(archivePath)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = reader.Close() }()

	sb, err := store.NewSeedBuilder(outDir)
	if err != nil {
		return nil, 0, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = sb.Abort()
		}
	}()

	var stagedEds []stagedL1Edition
	var ranked []scoredEdition
	seenISBN13 := make(map[string]struct{}, len(candidates))
	seenISBN10 := make(map[string]struct{}, len(candidates))
	seenOLKey := make(map[string]struct{}, len(candidates))
	var skippedDupEds uint64
	var worksWithoutEd uint32

	// Phase 1: Add all works in exact (SeedPopularity DESC, OLWorkNum ASC) order.
	for _, cand := range candidates {
		rec, found, err := reader.LookupWork(cand.olWorkNum)
		if err != nil {
			return nil, 0, fmt.Errorf("lookup OL%dW: %w", cand.olWorkNum, err)
		}
		if !found {
			return nil, 0, fmt.Errorf("candidate OL%dW missing from archive", cand.olWorkNum)
		}

		workID, err := sb.AddWork(model.Work{
			Key:            fmt.Sprintf("/works/OL%dW", rec.OLWorkNum),
			Title:          rec.Title,
			Authors:        rec.Authors,
			Year:           rec.FirstPublishYear,
			GenreThemes:    catalog.MapSubjectsToGenres(rec.Subjects),
			MedianPages:    medianPages(rec.Editions),
			SeedPopularity: rec.SeedPopularity,
		})
		if err != nil {
			return nil, 0, fmt.Errorf("AddWork OL%dW: %w", rec.OLWorkNum, err)
		}

		ranked = rankCanonicalEditions(rec.Editions, ranked, covers)
		if len(ranked) == 0 {
			worksWithoutEd++
			continue
		}

		picked := false
		skippedConflict := false
		for _, se := range ranked {
			edRec := rec.Editions[se.idx]

			// Verify archive canonical ownership so L1 never attaches an ISBN or
			// edition key that the L2 archive attributes to a different work.
			edOwner, edFound, err := reader.ResolveEdition(edRec.OLEditionNum)
			if err != nil {
				return nil, 0, fmt.Errorf("resolve edition OL%dM: %w", edRec.OLEditionNum, err)
			}
			if edFound && edOwner != rec.OLWorkNum {
				skippedConflict = true
				continue
			}
			if edRec.ISBN13 != 0 {
				isbnOwner, _, isbnFound, err := reader.ResolveISBN13(edRec.ISBN13)
				if err != nil {
					return nil, 0, fmt.Errorf("resolve ISBN %d: %w", edRec.ISBN13, err)
				}
				if isbnFound && isbnOwner != rec.OLWorkNum {
					skippedConflict = true
					continue
				}
			}

			var isbn13Str string
			if edRec.ISBN13 != 0 {
				isbn13Str = strconv.FormatUint(edRec.ISBN13, 10)
			}
			olEdKey := fmt.Sprintf("/books/OL%dM", edRec.OLEditionNum)

			// Defense-in-depth against duplicate IDs across L1 works.
			if _, dup := seenOLKey[olEdKey]; dup {
				skippedConflict = true
				continue
			}
			if isbn13Str != "" {
				if _, dup := seenISBN13[isbn13Str]; dup {
					skippedConflict = true
					continue
				}
			}
			if edRec.ISBN10 != "" {
				if _, dup := seenISBN10[edRec.ISBN10]; dup {
					skippedConflict = true
					continue
				}
			}

			seenOLKey[olEdKey] = struct{}{}
			if isbn13Str != "" {
				seenISBN13[isbn13Str] = struct{}{}
			}
			if edRec.ISBN10 != "" {
				seenISBN10[edRec.ISBN10] = struct{}{}
			}

			var contribs []model.Contributor
			for _, c := range edRec.Contributors {
				contribs = append(contribs, model.Contributor{Name: c.Name, Role: c.Role})
			}

			coverID := edRec.CoverID
			if coverID == 0 {
				coverID = rec.CoverID
			}

			stagedEds = append(stagedEds, stagedL1Edition{
				ed: model.Edition{
					WorkID:             workID,
					Title:              edRec.Title,
					Format:             olArchiveFormatToModel(edRec.Format),
					Abridged:           olArchiveAbridgedToModel(edRec.Abridged),
					ISBN13:             isbn13Str,
					ISBN10:             edRec.ISBN10,
					OpenLibraryKey:     olEdKey,
					PageCount:          edRec.Pages,
					Publisher:          edRec.Publisher,
					PublishYear:        edRec.PublishYear,
					Language:           edRec.Language,
					OpenLibraryCoverID: coverID,
					Contributors:       contribs,
				},
			})
			picked = true
			break
		}
		if !picked {
			if skippedConflict {
				skippedDupEds++
			}
			worksWithoutEd++
		}
	}

	// Phase 2: Add all canonical editions after works (WorkMeta intentionally kept sparse).
	for _, se := range stagedEds {
		if _, err := sb.AddEdition(se.ed); err != nil {
			return nil, 0, fmt.Errorf("AddEdition %s: %w", se.ed.OpenLibraryKey, err)
		}
	}

	stats, err := sb.Close()
	if err != nil {
		return nil, 0, err
	}
	ok = true
	return &L1ManifestStats{
		Dir:                 outDir,
		Works:               stats.Works,
		Editions:            stats.Editions,
		WorksWithoutEdition: worksWithoutEd,
		WorkMetas:           stats.WorkMetas,
		SnapshotBytes:       stats.SnapshotBytes,
		LSN:                 stats.LSN,
	}, skippedDupEds, nil
}

func writeManifestAtomic(path string, m Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".seed-manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
