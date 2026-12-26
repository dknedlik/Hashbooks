package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	defaultWALBenchDuration        = 2 * time.Second
	defaultWALBenchCompactInterval = 250 * time.Millisecond
	defaultWALBenchMinPool         = 64
	defaultWALBenchMinMaxRes       = 1024
	defaultWALBenchFlushInterval   = 20 * time.Millisecond
	defaultWALBenchSampleInterval  = 10 * time.Millisecond
	walBenchNote                   = "b"
)

// DefaultWALBenchWriters is the default concurrency sweep for S2 WAL benchmarks.
var DefaultWALBenchWriters = []int{1, 2, 4, 8, 16, 32, 64, 128, 256, 512}

// WALBenchConfig configures a direct internal/store WAL fsync and group-commit
// benchmark suite (load-test-plan.md §2.2, §5 S2).
//
// DisableSync is always forced to false so every commit exercises real fsync
// group-commit batching and updates wal_syncs_total / wal_sync_ns_total.
type WALBenchConfig struct {
	DataDir string

	// MaxResidentUsers is passed to store.Open for normal scenarios.
	// Note: store.Options.MaxResidentUsers is fixed at Open time. When 0,
	// defaults to max(poolSize*2, 1024) so eviction does not distort the pure
	// WAL fsync curve.
	MaxResidentUsers int

	// FlushMaxResidentUsers is used if the "flush" interference scenario runs;
	// if it differs from MaxResidentUsers, the store is reopened once for that
	// sub-scenario. When 0, defaults to max(poolSize/4, 1) strictly < poolSize.
	FlushMaxResidentUsers int

	// MaxConcurrentFlushes is forwarded to store.Options when > 0.
	MaxConcurrentFlushes int

	// Writers specifies the concurrency levels for sweep scenarios.
	// Defaults to DefaultWALBenchWriters (1, 2, 4, 8, 16, 32, 64, 128, 256, 512).
	Writers []int

	// Duration is the measured window length per scenario (default 2s).
	Duration time.Duration

	// Warmup is an optional unmeasured warm-up duration run before each scenario.
	Warmup time.Duration

	// WriteOp chooses the mutation for disjoint, same-user, compact, and flush
	// scenarios: "progress" (default, AppendProgress) or "book" (PutUserBook).
	WriteOp string

	// Scenarios selects which scenarios to execute:
	//   "floor"     - 1-writer hardware fsync floor
	//   "disjoint"  - per-writer disjoint user/book sweep
	//   "same-user" - all writers contending on user 0 (conflict splits)
	//   "batch"     - single-fsync multi-op CommitUserProgress (opBatch) sweep
	//   "compact"   - disjoint writes with concurrent background st.Compact()
	//   "flush"     - rotating disjoint writes with dirty-eviction pressure
	// When empty, runs "disjoint" (plus "floor" if 1 is absent from Writers),
	// "same-user", "batch", and optionally "compact"/"flush" via the bool flags.
	Scenarios []string

	// SameUserWriters, when > 0, runs "same-user" at a single writer count
	// instead of sweeping Writers.
	SameUserWriters int

	// InterferenceWriters sets writer count for "compact" and "flush"
	// scenarios (defaults to min(maxWriters, 64)).
	InterferenceWriters int

	// CompactInterference adds the "compact" scenario when Scenarios is empty.
	CompactInterference bool

	// CompactInterval is the pause between background st.Compact() calls in
	// "compact" mode (default 250ms).
	CompactInterval time.Duration

	// FlushInterference adds the "flush" scenario when Scenarios is empty.
	FlushInterference bool

	// UserPoolSize sets a minimum scratch user pool size (defaults to
	// max(maxWriters, 64); doubled when "flush" is active and unset).
	UserPoolSize int

	// OutputPath, if non-empty, receives JSON (for ".json") or JSONL (otherwise).
	OutputPath string

	// Progress, if non-nil, receives human-readable status lines.
	Progress func(string)
}

// WALBenchScenarioResult captures throughput, WAL sync deltas, eviction/cache
// deltas, interference flags, and merged HDR latency statistics for one point.
type WALBenchScenarioResult struct {
	Scenario            string  `json:"scenario"`
	Mode                string  `json:"mode"`
	Writers             int     `json:"writers"`
	DurationMS          float64 `json:"duration_ms"`
	Ops                 uint64  `json:"ops"`
	Errors              uint64  `json:"errors"`
	OpsPerSec           float64 `json:"ops_per_sec"`
	DeltaWALSyncs       uint64  `json:"delta_wal_syncs_total"`
	DeltaWALSyncNS      uint64  `json:"delta_wal_sync_ns_total"`
	AvgWALSyncMS        float64 `json:"avg_wal_sync_ms"`
	AvgOpsPerSync       float64 `json:"avg_ops_per_sync"`
	DeltaLSN            uint64  `json:"delta_lsn"`
	DeltaWALBytes       int64   `json:"delta_wal_bytes"`
	DeltaDirtyEvictions uint64  `json:"delta_dirty_evictions_total"`
	DeltaCleanEvictions uint64  `json:"delta_clean_evictions_total"`
	DeltaHydrations     uint64  `json:"delta_hydrations_total"`
	DeltaBackgroundErrs uint64  `json:"delta_background_errors"`
	CompactsCompleted   uint64  `json:"compacts_completed,omitempty"`
	CompactErrors       int64   `json:"compact_errors,omitempty"`
	LastCompactErr      string  `json:"last_compact_err,omitempty"`
	CompactingSeen      bool    `json:"compacting_seen"`
	SearchRepackingSeen bool    `json:"search_repacking_seen"`
	Valid               bool    `json:"valid"`
	// Latency holds merged HDR latency for successful operations only (err == nil).
	Latency HistogramSummary `json:"latency"`
	// ErrorLatency holds merged HDR latency for failed operations only (err != nil).
	ErrorLatency HistogramSummary `json:"error_latency"`
}

// WALBenchReport aggregates store snapshots and results across all scenarios.
type WALBenchReport struct {
	StartedAt        time.Time                `json:"started_at"`
	FinishedAt       time.Time                `json:"finished_at"`
	DataDir          string                   `json:"data_dir"`
	MaxResidentUsers int                      `json:"max_resident_users"`
	InitialStats     store.StoreStats         `json:"initial_stats"`
	FinalStats       store.StoreStats         `json:"final_stats"`
	Scenarios        []WALBenchScenarioResult `json:"scenarios"`
}

// FormatMarkdown renders a concise Markdown table summarizing all scenarios.
func (r *WALBenchReport) FormatMarkdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "### WAL Benchmark Report\n\n")
	fmt.Fprintf(&b, "- Data dir: `%s`\n", r.DataDir)
	fmt.Fprintf(&b, "- MaxResidentUsers: `%d`\n", r.MaxResidentUsers)
	fmt.Fprintf(&b, "- Duration: `%s`\n", r.FinishedAt.Sub(r.StartedAt).Round(time.Millisecond))
	fmt.Fprintf(&b, "- Note: `Op p50/p95/p99/p99.9/max ms` measure successful client operation latency only (failed ops are tracked separately in `error_latency`). `PhysAvgSync ms` measures physical WAL fsync duration from store counters (`delta_wal_sync_ns_total / delta_wal_syncs_total`).\n\n")

	tw := tabwriter.NewWriter(&b, 0, 2, 1, ' ', 0)
	_, _ = fmt.Fprintln(tw, "| Scenario | Mode | W | Valid | Ops | Errs | CompactErrs | Ops/s | Syncs | PhysAvgSync ms | Ops/Sync | Op p50 ms | Op p95 ms | Op p99 ms | Op p99.9 ms | Op max ms | dLSN | dWAL B | dDirtyEv | dHydr | Flags |")
	_, _ = fmt.Fprintln(tw, "|---|---|---:|:---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|")
	for _, s := range r.Scenarios {
		flags := walBenchFlags(s)
		validStr := "false"
		if s.Valid {
			validStr = "true"
		}
		_, _ = fmt.Fprintf(tw, "| %s | %s | %d | %s | %d | %d | %d | %.1f | %d | %.3f | %.2f | %.3f | %.3f | %.3f | %.3f | %.3f | %d | %d | %d | %d | %s |\n",
			s.Scenario,
			s.Mode,
			s.Writers,
			validStr,
			s.Ops,
			s.Errors,
			s.CompactErrors,
			s.OpsPerSec,
			s.DeltaWALSyncs,
			s.AvgWALSyncMS,
			s.AvgOpsPerSync,
			s.Latency.P50MS,
			s.Latency.P95MS,
			s.Latency.P99MS,
			s.Latency.P999MS,
			s.Latency.MaxMS,
			s.DeltaLSN,
			s.DeltaWALBytes,
			s.DeltaDirtyEvictions,
			s.DeltaHydrations,
			flags,
		)
	}
	_ = tw.Flush()
	return b.String()
}

func walBenchFlags(s WALBenchScenarioResult) string {
	var flags []string
	if s.CompactingSeen {
		flags = append(flags, "compacting")
	}
	if s.SearchRepackingSeen {
		flags = append(flags, "repacking")
	}
	if s.CompactsCompleted > 0 {
		flags = append(flags, fmt.Sprintf("compacts=%d", s.CompactsCompleted))
	}
	if s.CompactErrors > 0 {
		flags = append(flags, fmt.Sprintf("compacterr=%d", s.CompactErrors))
	}
	if s.DeltaBackgroundErrs > 0 {
		flags = append(flags, fmt.Sprintf("bgerr=%d", s.DeltaBackgroundErrs))
	}
	if len(flags) == 0 {
		return "-"
	}
	return strings.Join(flags, ",")
}

// Write atomically writes the report to path. Files ending in ".json" receive
// the full indented WALBenchReport JSON; all other extensions receive one JSON
// object per scenario (JSONL).
func (r *WALBenchReport) Write(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("wal-bench: output path is empty")
	}
	var data []byte
	if strings.EqualFold(filepath.Ext(path), ".json") {
		var err error
		data, err = json.MarshalIndent(r, "", "  ")
		if err != nil {
			return fmt.Errorf("wal-bench: marshal json report: %w", err)
		}
		data = append(data, '\n')
	} else {
		var b strings.Builder
		for _, sc := range r.Scenarios {
			line, err := json.Marshal(sc)
			if err != nil {
				return fmt.Errorf("wal-bench: marshal jsonl scenario %q: %w", sc.Scenario, err)
			}
			b.Write(line)
			b.WriteByte('\n')
		}
		data = []byte(b.String())
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("wal-bench: mkdir output dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("wal-bench: write temp report %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("wal-bench: rename report %s -> %s: %w", tmp, path, err)
	}
	return nil
}

type walBenchUser struct {
	userID uint32
	book   model.UserBook
	read   model.ReadThrough
}

type walBenchStep struct {
	scenario    string
	mode        string
	writers     int
	compact     bool
	flushRotate bool
}

// RunWALBench runs the configured WAL fsync/group-commit benchmark scenarios
// against cfg.DataDir with DisableSync forced to false.
func RunWALBench(ctx context.Context, cfg WALBenchConfig) (*WALBenchReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, plan, poolSize, maxRes, flushMaxRes, err := normalizeWALBenchConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := checkWALBenchSafety(cfg.DataDir); err != nil {
		return nil, err
	}

	report := &WALBenchReport{
		StartedAt:        time.Now().UTC(),
		DataDir:          cfg.DataDir,
		MaxResidentUsers: maxRes,
	}

	openOpts := store.Options{
		DisableSync:          false, // MUST stay false for real fsync group-commit telemetry.
		MaxResidentUsers:     maxRes,
		MaxConcurrentFlushes: cfg.MaxConcurrentFlushes,
	}
	st, err := store.Open(cfg.DataDir, openOpts)
	if err != nil {
		return nil, fmt.Errorf("wal-bench: open store %s: %w", cfg.DataDir, err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	report.InitialStats = st.Stats()

	reportWALProgress(cfg, "ensuring scratch pool of %d users in %s", poolSize, cfg.DataDir)
	pool, err := ensureWALBenchPool(ctx, st, poolSize)
	if err != nil {
		return nil, err
	}
	if len(pool) == 0 {
		return nil, errors.New("wal-bench: scratch user pool is empty")
	}

	// Run non-flush scenarios first against the initial open store, then
	// reopen once only if "flush" needs a different MaxResidentUsers.
	hasFlush := false
	for _, step := range plan {
		if step.scenario == "flush" {
			hasFlush = true
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reportWALProgress(cfg, "running scenario=%s mode=%s writers=%d duration=%s",
			step.scenario, step.mode, step.writers, cfg.Duration)
		res, err := runWALBenchStep(ctx, st, pool, cfg, step)
		if err != nil {
			return nil, fmt.Errorf("wal-bench: scenario %s (w=%d): %w", step.scenario, step.writers, err)
		}
		report.Scenarios = append(report.Scenarios, res)
	}

	if hasFlush {
		if flushMaxRes != maxRes {
			reportWALProgress(cfg, "reopening store with MaxResidentUsers=%d for flush interference", flushMaxRes)
			if err := st.Close(); err != nil {
				st = nil
				return nil, fmt.Errorf("wal-bench: close store before flush reopen: %w", err)
			}
			st = nil
			flushOpts := store.Options{
				DisableSync:          false,
				MaxResidentUsers:     flushMaxRes,
				EvictInterval:        defaultWALBenchFlushInterval,
				MaxConcurrentFlushes: cfg.MaxConcurrentFlushes,
			}
			st, err = store.Open(cfg.DataDir, flushOpts)
			if err != nil {
				return nil, fmt.Errorf("wal-bench: reopen store for flush scenario: %w", err)
			}
		}
		for _, step := range plan {
			if step.scenario != "flush" {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			reportWALProgress(cfg, "running scenario=%s mode=%s writers=%d maxRes=%d pool=%d duration=%s",
				step.scenario, step.mode, step.writers, flushMaxRes, len(pool), cfg.Duration)
			res, err := runWALBenchStep(ctx, st, pool, cfg, step)
			if err != nil {
				return nil, fmt.Errorf("wal-bench: scenario %s (w=%d): %w", step.scenario, step.writers, err)
			}
			report.Scenarios = append(report.Scenarios, res)
		}
	}

	report.FinalStats = st.Stats()
	if err := st.Close(); err != nil {
		st = nil
		return nil, fmt.Errorf("wal-bench: close store: %w", err)
	}
	st = nil

	report.FinishedAt = time.Now().UTC()
	if cfg.OutputPath != "" {
		if err := report.Write(cfg.OutputPath); err != nil {
			return nil, err
		}
		reportWALProgress(cfg, "wrote WAL bench report to %s", cfg.OutputPath)
	}
	return report, nil
}

func checkWALBenchSafety(dir string) error {
	cleaned := filepath.Clean(dir)
	if cleaned == "." || cleaned == "data" || strings.Contains(filepath.ToSlash(cleaned), "testdata/v1_golden") {
		return fmt.Errorf("wal-bench: refusing unsafe data dir %q", dir)
	}
	if err := checkStressMarker(dir); err != nil {
		return fmt.Errorf("wal-bench: %w", err)
	}
	return nil
}

func normalizeWALBenchConfig(cfg WALBenchConfig) (WALBenchConfig, []walBenchStep, int, int, int, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return cfg, nil, 0, 0, 0, errors.New("wal-bench: DataDir is required")
	}
	if cfg.Duration <= 0 {
		cfg.Duration = defaultWALBenchDuration
	}
	if cfg.Warmup < 0 {
		return cfg, nil, 0, 0, 0, errors.New("wal-bench: Warmup must be non-negative")
	}
	if cfg.CompactInterval <= 0 {
		cfg.CompactInterval = defaultWALBenchCompactInterval
	}
	if cfg.WriteOp == "" {
		cfg.WriteOp = "progress"
	}
	switch cfg.WriteOp {
	case "progress", "book":
	default:
		return cfg, nil, 0, 0, 0, fmt.Errorf("wal-bench: unsupported WriteOp %q (want \"progress\" or \"book\")", cfg.WriteOp)
	}

	if len(cfg.Writers) == 0 {
		cfg.Writers = slices.Clone(DefaultWALBenchWriters)
	} else {
		seen := make(map[int]struct{}, len(cfg.Writers))
		out := make([]int, 0, len(cfg.Writers))
		for _, w := range cfg.Writers {
			if w <= 0 {
				return cfg, nil, 0, 0, 0, fmt.Errorf("wal-bench: writer count must be > 0, got %d", w)
			}
			if _, dup := seen[w]; dup {
				continue
			}
			seen[w] = struct{}{}
			out = append(out, w)
		}
		cfg.Writers = out
	}

	maxWriters := 1
	for _, w := range cfg.Writers {
		if w > maxWriters {
			maxWriters = w
		}
	}
	if cfg.SameUserWriters > maxWriters {
		maxWriters = cfg.SameUserWriters
	}
	if cfg.InterferenceWriters > maxWriters {
		maxWriters = cfg.InterferenceWriters
	}

	interfWriters := cfg.InterferenceWriters
	if interfWriters <= 0 {
		interfWriters = min(maxWriters, 64)
	}

	scenarios := cfg.Scenarios
	if len(scenarios) == 0 {
		if !slices.Contains(cfg.Writers, 1) {
			scenarios = append(scenarios, "floor")
		}
		scenarios = append(scenarios, "disjoint", "same-user", "batch")
		if cfg.CompactInterference {
			scenarios = append(scenarios, "compact")
		}
		if cfg.FlushInterference {
			scenarios = append(scenarios, "flush")
		}
	}

	var plan []walBenchStep
	hasFlush := false
	for _, raw := range scenarios {
		name := strings.ToLower(strings.TrimSpace(raw))
		switch name {
		case "floor":
			plan = append(plan, walBenchStep{scenario: "floor", mode: cfg.WriteOp, writers: 1})
		case "disjoint":
			for _, w := range cfg.Writers {
				plan = append(plan, walBenchStep{scenario: "disjoint", mode: cfg.WriteOp, writers: w})
			}
		case "same-user":
			if cfg.SameUserWriters > 0 {
				plan = append(plan, walBenchStep{scenario: "same-user", mode: cfg.WriteOp, writers: cfg.SameUserWriters})
			} else {
				for _, w := range cfg.Writers {
					plan = append(plan, walBenchStep{scenario: "same-user", mode: cfg.WriteOp, writers: w})
				}
			}
		case "batch":
			for _, w := range cfg.Writers {
				plan = append(plan, walBenchStep{scenario: "batch", mode: "batch", writers: w})
			}
		case "compact":
			plan = append(plan, walBenchStep{scenario: "compact", mode: cfg.WriteOp, writers: interfWriters, compact: true})
		case "flush":
			hasFlush = true
			plan = append(plan, walBenchStep{scenario: "flush", mode: cfg.WriteOp, writers: interfWriters, flushRotate: true})
		default:
			return cfg, nil, 0, 0, 0, fmt.Errorf("wal-bench: unknown scenario %q", raw)
		}
	}
	if len(plan) == 0 {
		return cfg, nil, 0, 0, 0, errors.New("wal-bench: no scenarios selected")
	}

	poolSize := max(maxWriters, defaultWALBenchMinPool)
	if hasFlush {
		poolSize = max(poolSize, max(interfWriters*2, defaultWALBenchMinPool))
	}
	if cfg.UserPoolSize > poolSize {
		poolSize = cfg.UserPoolSize
	}

	maxRes := cfg.MaxResidentUsers
	if maxRes <= 0 {
		maxRes = max(poolSize*2, defaultWALBenchMinMaxRes)
	}

	flushMaxRes := cfg.FlushMaxResidentUsers
	if hasFlush && flushMaxRes <= 0 {
		flushMaxRes = max(poolSize/4, 1)
		if flushMaxRes >= poolSize {
			flushMaxRes = max(poolSize-1, 1)
		}
	}
	if !hasFlush {
		flushMaxRes = maxRes
	}

	return cfg, plan, poolSize, maxRes, flushMaxRes, nil
}

func ensureWALBenchPool(ctx context.Context, st *store.Store, poolSize int) ([]walBenchUser, error) {
	workID, err := ensureWALBenchWork(st)
	if err != nil {
		return nil, err
	}
	baseTS := time.Now().UTC().Unix()
	pool := make([]walBenchUser, poolSize)

	for i := range poolSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("wal-bench-user-%d", i)
		u, ok := st.FindUserByKey(key)
		if !ok {
			u, err = st.CreateUser(model.User{
				Key:         key,
				Handle:      fmt.Sprintf("wal_bench_%d", i),
				DisplayName: fmt.Sprintf("WAL Bench %d", i),
				CreatedAt:   baseTS,
			})
			if err != nil {
				return nil, fmt.Errorf("wal-bench: create scratch user %d: %w", i, err)
			}
		}

		var book model.UserBook
		var read model.ReadThrough
		var haveBook, haveRead bool
		if err := st.ViewLibrary(u.ID, func(lv store.LibraryView) error {
			lv.Books(func(b model.UserBook) bool {
				book = b
				haveBook = true
				lv.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
					read = rt
					haveRead = true
					return false
				})
				return false
			})
			return nil
		}); err != nil {
			return nil, fmt.Errorf("wal-bench: inspect library for user %d: %w", u.ID, err)
		}

		if !haveBook {
			book, err = st.PutUserBook(u.ID, model.UserBook{
				WorkID:    workID,
				Status:    model.StatusReading,
				Rating:    12,
				AddedAt:   baseTS,
				UpdatedAt: baseTS,
			})
			if err != nil {
				return nil, fmt.Errorf("wal-bench: seed book for user %d: %w", u.ID, err)
			}
		}
		if !haveRead {
			read, err = st.PutReadThrough(u.ID, model.ReadThrough{
				UserBookID: book.ID,
				WorkID:     book.WorkID,
				Outcome:    model.OutcomeInProgress,
			})
			if err != nil {
				return nil, fmt.Errorf("wal-bench: seed read-through for user %d: %w", u.ID, err)
			}
		}
		pool[i] = walBenchUser{
			userID: u.ID,
			book:   book,
			read:   read,
		}
	}
	return pool, nil
}

func ensureWALBenchWork(st *store.Store) (uint32, error) {
	if st.Stats().Works > 0 {
		if _, ok := st.GetWork(1); ok {
			return 1, nil
		}
		var found uint32
		total := uint32(st.Stats().Works)
		st.ViewCatalog(func(cv store.CatalogView) {
			for id := uint32(1); id <= total; id++ {
				if _, ok := cv.WorkNumeric(id); ok {
					found = id
					return
				}
			}
		})
		if found != 0 {
			return found, nil
		}
	}
	w, err := st.PutWork(model.Work{
		Key:         "/works/OL1W",
		Title:       "WAL Bench Seed Work",
		Authors:     []string{"HashBooks Benchmark"},
		Year:        2025,
		MedianPages: 300,
	})
	if err != nil {
		return 0, fmt.Errorf("wal-bench: seed catalog work: %w", err)
	}
	return w.ID, nil
}

func runWALBenchStep(ctx context.Context, st *store.Store, pool []walBenchUser, cfg WALBenchConfig, step walBenchStep) (WALBenchScenarioResult, error) {
	if cfg.Warmup > 0 {
		if _, err := runWALBenchPhase(ctx, st, pool, cfg, step, cfg.Warmup, false); err != nil {
			return WALBenchScenarioResult{}, err
		}
	}
	return runWALBenchPhase(ctx, st, pool, cfg, step, cfg.Duration, true)
}

func runWALBenchPhase(ctx context.Context, st *store.Store, pool []walBenchUser, cfg WALBenchConfig, step walBenchStep, dur time.Duration, measure bool) (WALBenchScenarioResult, error) {
	phaseCtx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()

	var (
		stop                atomic.Bool
		compactMu           sync.Mutex
		windowEnded         bool
		compactsCompleted   uint64
		compactErrors       int64
		lastCompactErr      string
		compactingSeen      atomic.Bool
		searchRepackingSeen atomic.Bool
		bgWG                sync.WaitGroup
	)

	stopWatcherDone := make(chan struct{})
	go func() {
		defer close(stopWatcherDone)
		<-phaseCtx.Done()
		stop.Store(true)
	}()

	okHists := make([]*Histogram, step.writers)
	errHists := make([]*Histogram, step.writers)
	if measure {
		for i := range step.writers {
			okHists[i] = NewHistogram()
			errHists[i] = NewHistogram()
		}
	}
	opCounts := make([]uint64, step.writers)
	errCounts := make([]uint64, step.writers)

	before := st.Stats()
	start := time.Now()
	baseTS := start.UTC().Unix()

	if measure {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			ticker := time.NewTicker(defaultWALBenchSampleInterval)
			defer ticker.Stop()
			for {
				s := st.Stats()
				if s.Compacting {
					compactingSeen.Store(true)
				}
				if s.SearchRepacking {
					searchRepackingSeen.Store(true)
				}
				select {
				case <-phaseCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()

		if step.compact {
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				timer := time.NewTimer(cfg.CompactInterval)
				defer timer.Stop()
				for {
					select {
					case <-phaseCtx.Done():
						return
					case <-timer.C:
						if phaseCtx.Err() != nil || stop.Load() {
							return
						}
						err := st.Compact()
						compactMu.Lock()
						if err != nil {
							compactErrors++
							lastCompactErr = err.Error()
						} else if !windowEnded {
							// Count only compactions that both started and finished
							// before the worker measurement window ended.
							compactsCompleted++
						}
						compactMu.Unlock()
						if phaseCtx.Err() != nil || stop.Load() {
							return
						}
						timer.Reset(cfg.CompactInterval)
					}
				}
			}()
		}
	}

	var wg sync.WaitGroup
	wg.Add(step.writers)
	poolLen := len(pool)
	sameUser := step.scenario == "same-user"

	for wid := range step.writers {
		go func(workerID int) {
			defer wg.Done()
			var (
				okH    = okHists[workerID]
				errH   = errHists[workerID]
				ops    uint64
				errs   uint64
				iter   uint64
				book   model.UserBook
				read   model.ReadThrough
				prog   model.ProgressLog
				commit store.UserProgressCommit
				fixedU = pool[0]
			)
			if !sameUser {
				fixedU = pool[workerID%poolLen]
			}
			perWorker := poolLen / step.writers
			if perWorker < 1 {
				perWorker = 1
			}
			for !stop.Load() {
				u := fixedU
				if step.flushRotate && perWorker > 1 {
					u = pool[workerID*perWorker+int(iter%uint64(perWorker))]
				}
				var err error
				var t0 time.Time
				switch step.mode {
				case "book":
					book = u.book
					book.UpdatedAt = baseTS + int64(iter)
					book.Rating = model.Rating(iter % 21)
					if measure {
						t0 = time.Now()
					}
					_, err = st.PutUserBook(u.userID, book)
				case "batch":
					book = u.book
					book.UpdatedAt = baseTS + int64(iter)
					read = u.read
					commit.Book = &book
					commit.Read = &read
					commit.Log.ID = 0
					commit.Log.ReadThroughID = read.ID
					commit.Log.LoggedAt = baseTS + int64(iter)
					commit.Log.Unit = model.UnitPercent
					commit.Log.Value = uint32(iter % 101)
					commit.Note = walBenchNote
					if measure {
						t0 = time.Now()
					}
					_, err = st.CommitUserProgress(u.userID, commit)
				default:
					prog.ID = 0
					prog.ReadThroughID = u.read.ID
					prog.LoggedAt = baseTS + int64(iter)
					prog.Unit = model.UnitPercent
					prog.Value = uint32(iter % 101)
					if measure {
						t0 = time.Now()
					}
					_, err = st.AppendProgress(u.userID, prog)
				}
				if measure {
					dur := time.Since(t0)
					if err != nil {
						errH.Record(dur)
					} else {
						okH.Record(dur)
					}
				}
				if err != nil {
					errs++
				} else {
					ops++
				}
				iter++
			}
			opCounts[workerID] = ops
			errCounts[workerID] = errs
		}(wid)
	}

	wg.Wait()
	elapsed := time.Since(start)
	stop.Store(true)
	compactMu.Lock()
	windowEnded = true
	compactMu.Unlock()
	after := st.Stats()
	cancel()
	<-stopWatcherDone
	bgWG.Wait()

	if err := ctx.Err(); err != nil {
		return WALBenchScenarioResult{}, err
	}
	if !measure {
		return WALBenchScenarioResult{}, nil
	}

	mergedOK := NewHistogram()
	mergedErr := NewHistogram()
	var totalOps, totalErrs uint64
	for i := range step.writers {
		totalOps += opCounts[i]
		totalErrs += errCounts[i]
		if err := mergedOK.Merge(okHists[i]); err != nil {
			return WALBenchScenarioResult{}, fmt.Errorf("merge ok histogram worker %d: %w", i, err)
		}
		if err := mergedErr.Merge(errHists[i]); err != nil {
			return WALBenchScenarioResult{}, fmt.Errorf("merge err histogram worker %d: %w", i, err)
		}
	}

	dSyncs, dSyncNS, walDeltaValid := deltaWALPair(before.WALSyncsTotal, before.WALSyncNsTotal, after.WALSyncsTotal, after.WALSyncNsTotal)
	var avgSyncMS, avgOpsPerSync float64
	if walDeltaValid && dSyncs > 0 {
		avgSyncMS = float64(dSyncNS) / float64(dSyncs) / 1e6
		avgOpsPerSync = float64(totalOps) / float64(dSyncs)
	}
	var opsPerSec float64
	if elapsed > 0 {
		opsPerSec = float64(totalOps) / elapsed.Seconds()
	}

	compactMu.Lock()
	finalCompactsCompleted := compactsCompleted
	finalCompactErrors := compactErrors
	finalLastCompactErr := lastCompactErr
	compactMu.Unlock()

	return WALBenchScenarioResult{
		Scenario:            step.scenario,
		Mode:                step.mode,
		Writers:             step.writers,
		DurationMS:          float64(elapsed) / 1e6,
		Ops:                 totalOps,
		Errors:              totalErrs,
		OpsPerSec:           opsPerSec,
		DeltaWALSyncs:       dSyncs,
		DeltaWALSyncNS:      dSyncNS,
		AvgWALSyncMS:        avgSyncMS,
		AvgOpsPerSync:       avgOpsPerSync,
		DeltaLSN:            deltaU64(after.LSN, before.LSN),
		DeltaWALBytes:       after.WALBytes - before.WALBytes,
		DeltaDirtyEvictions: deltaU64(after.DirtyEvictionsTotal, before.DirtyEvictionsTotal),
		DeltaCleanEvictions: deltaU64(after.CleanEvictionsTotal, before.CleanEvictionsTotal),
		DeltaHydrations:     deltaU64(after.HydrationsTotal, before.HydrationsTotal),
		DeltaBackgroundErrs: deltaU64(after.BackgroundErrors, before.BackgroundErrors),
		CompactsCompleted:   finalCompactsCompleted,
		CompactErrors:       finalCompactErrors,
		LastCompactErr:      finalLastCompactErr,
		CompactingSeen:      compactingSeen.Load(),
		SearchRepackingSeen: searchRepackingSeen.Load(),
		Valid:               totalErrs == 0 && finalCompactErrors == 0,
		Latency:             mergedOK.Summary(),
		ErrorLatency:        mergedErr.Summary(),
	}, nil
}

func deltaU64(after, before uint64) uint64 {
	if after < before {
		return 0
	}
	return after - before
}

func reportWALProgress(cfg WALBenchConfig, format string, args ...any) {
	if cfg.Progress != nil {
		cfg.Progress(fmt.Sprintf(format, args...))
	}
}
