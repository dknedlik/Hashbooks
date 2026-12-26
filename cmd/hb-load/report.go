package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	defaultAlignTolerance   = 2 * time.Second
	reportScanInitBufBytes  = 64 << 10
	reportScanMaxLineBytes  = 4 << 20 // 4 MiB max JSONL line
	reportHighlightLimit    = 5
	bytesPerMiB             = 1024.0 * 1024.0
	defaultMaxResidentUsers = 50000
	defaultMemLimitGiB      = 12.0
	defaultLimitNOFILE      = 65536
	defaultKeepaliveConns   = 1024
)

// ReportConfig configures GenerateReport.
type ReportConfig struct {
	// ResultsPath is the path to results.jsonl produced by hb-load run.
	ResultsPath string

	// TelemetryPath is an optional path to telemetry.jsonl produced by
	// hb-load watch. Missing or empty files are handled cleanly so reports can
	// be generated from results.jsonl alone.
	TelemetryPath string

	// WALBenchPath is an optional path to wal-bench.json or wal-bench.jsonl
	// produced by hb-load bench-wal.
	WALBenchPath string

	// StageLabel is an optional stage identifier (e.g. "S4", "S5").
	StageLabel string

	// OutputPath is an optional path where FormatMarkdown() output is written
	// atomically via temp file + rename.
	OutputPath string

	// AlignTolerance bounds |interval.ts - sample.ts| when joining
	// IntervalSnapshot records to TelemetrySample records (defaults to 2s).
	AlignTolerance time.Duration
}

// RouteReportRow is one sorted row of the per-route latency table.
type RouteReportRow struct {
	Route          string           `json:"route"`
	Status         StatusCounts     `json:"status"`
	Service        HistogramSummary `json:"service"`
	Session        HistogramSummary `json:"session"`
	DispatchLagP99 float64          `json:"dispatch_lag_p99_ms"`
}

// FlightTraceRecord records a flight-*.trace file captured by hb-load watch.
type FlightTraceRecord struct {
	Timestamp time.Time `json:"ts"`
	Path      string    `json:"path"`
	Reason    string    `json:"reason,omitempty"`
}

// WindowLatencyStats summarizes interval-level service and session p99
// latencies within a telemetry condition window (e.g. during vs outside
// compaction). Zero-request intervals are excluded so idle intervals do not
// bias mean/median p99 downward.
type WindowLatencyStats struct {
	Intervals             int     `json:"intervals"`
	ExcludedIdleIntervals int     `json:"excluded_idle_intervals,omitempty"`
	Requests              uint64  `json:"requests"`
	MeanP99MS             float64 `json:"mean_p99_ms"`
	MedianP99MS           float64 `json:"median_p99_ms"`
	MaxP99MS              float64 `json:"max_p99_ms"`
	MeanSessionP99MS      float64 `json:"mean_session_p99_ms"`
	MedianSessionP99MS    float64 `json:"median_session_p99_ms"`
	MaxSessionP99MS       float64 `json:"max_session_p99_ms"`
}

// TelemetrySummary aggregates peak, median, rate, disk, flight, and window
// metrics from telemetry.jsonl filtered to the run's UTC window.
type TelemetrySummary struct {
	TotalInFile      int       `json:"total_in_file"`
	InWindow         int       `json:"in_window"`
	BaselineIncluded bool      `json:"baseline_included,omitempty"`
	SampleCount      int       `json:"sample_count"`
	AdminSampleCount int       `json:"admin_sample_count"`
	AdminErrorCount  int       `json:"admin_error_count"`
	OSErrorCount     int       `json:"os_error_count"`
	FirstTS          time.Time `json:"first_ts,omitempty"`
	LastTS           time.Time `json:"last_ts,omitempty"`

	// Memory & runtime (peak and median)
	PeakRSSAnonMiB      float64 `json:"peak_rss_anon_mib"`
	MedianRSSAnonMiB    float64 `json:"median_rss_anon_mib"`
	HasRSSAnon          bool    `json:"has_rss_anon"`
	PeakPSSMiB          float64 `json:"peak_pss_mib"`
	MedianPSSMiB        float64 `json:"median_pss_mib"`
	HasPSS              bool    `json:"has_pss"`
	PeakGCHeapLiveMiB   float64 `json:"peak_gc_heap_live_mib"`
	MedianGCHeapLiveMiB float64 `json:"median_gc_heap_live_mib"`
	PeakGCHeapObjects   uint64  `json:"peak_gc_heap_objects"`
	MedianGCHeapObjects float64 `json:"median_gc_heap_objects"`
	PeakGoroutines      int     `json:"peak_goroutines"`
	MedianGoroutines    float64 `json:"median_goroutines"`
	PeakFDCount         int     `json:"peak_fd_count"`
	MedianFDCount       float64 `json:"median_fd_count"`
	HasFDCount          bool    `json:"has_fd_count"`

	// Store counters & derived rates
	PeakUsers                int64   `json:"peak_users"`
	PeakResidentUsers        int64   `json:"peak_resident_users"`
	PeakDirtyUsers           int64   `json:"peak_dirty_users"`
	PeakWALBytesMiB          float64 `json:"peak_wal_bytes_mib"`
	PeakActiveImports        int64   `json:"peak_active_import_users"`
	BackgroundErrors         uint64  `json:"background_errors"`
	PeakHydrationsPerSec     float64 `json:"peak_hydrations_per_sec"`
	PeakCleanEvictionsPerSec float64 `json:"peak_clean_evictions_per_sec"`
	PeakDirtyEvictionsPerSec float64 `json:"peak_dirty_evictions_per_sec"`
	PeakWALSyncsPerSec       float64 `json:"peak_wal_syncs_per_sec"`
	WeightedAvgWALSyncMS     float64 `json:"weighted_avg_wal_sync_ms"`
	WALSyncMSFromCounters    bool    `json:"wal_sync_ms_from_counters"`
	WALSyncMSBasis           string  `json:"wal_sync_ms_basis,omitempty"`
	DeltaWALSyncs            uint64  `json:"delta_wal_syncs"`
	DeltaWALSyncNS           uint64  `json:"delta_wal_sync_ns"`
	PeakGCCyclesPerMin       float64 `json:"peak_gc_cycles_per_min"`
	TotalDeltaMutexWaitSec   float64 `json:"total_delta_mutex_wait_seconds"`
	MaxGCPauseMS             float64 `json:"max_gc_pause_ms"`
	MaxSchedP99MS            float64 `json:"max_sched_p99_ms"`
	MaxSchedMaxMS            float64 `json:"max_sched_max_ms"`

	// OS / disk / admin poll latency
	HasDiskStats     bool    `json:"has_disk_stats"`
	DiskDevice       string  `json:"disk_device,omitempty"`
	DiskDeviceErr    string  `json:"disk_device_err,omitempty"`
	PeakRAwaitMS     float64 `json:"peak_r_await_ms"`
	PeakWAwaitMS     float64 `json:"peak_w_await_ms"`
	PeakReadMBS      float64 `json:"peak_read_mb_s"`
	PeakWriteMBS     float64 `json:"peak_write_mb_s"`
	PeakHostStealPct float64 `json:"peak_host_steal_pct"`
	MinDiskFreePct   float64 `json:"min_disk_free_pct"`
	HasDiskFreePct   bool    `json:"has_disk_free_pct"`
	MaxPollDurMS     float64 `json:"max_poll_duration_ms"`

	// Background operations & flight captures
	CompactingObserved      bool                `json:"compacting_observed"`
	CompactingSamples       int                 `json:"compacting_samples"`
	SearchRepackingObserved bool                `json:"search_repacking_observed"`
	SearchRepackingSamples  int                 `json:"search_repacking_samples"`
	FlightTraces            []FlightTraceRecord `json:"flight_traces,omitempty"`

	// Interval p99 split by background window (when joined intervals exist)
	DuringCompacting  WindowLatencyStats `json:"during_compacting"`
	OutsideCompacting WindowLatencyStats `json:"outside_compacting"`
	DuringRepacking   WindowLatencyStats `json:"during_repacking"`
	OutsideRepacking  WindowLatencyStats `json:"outside_repacking"`
}

// AlignedHighlight captures one high-latency interval aligned with the nearest
// telemetry sample.
type AlignedHighlight struct {
	TS             string  `json:"ts"`
	ElapsedSec     float64 `json:"elapsed_sec"`
	RPS            float64 `json:"rps"`
	Reqs           uint64  `json:"reqs"`
	P99MS          float64 `json:"p99_ms"`
	SessionP99MS   float64 `json:"session_p99_ms"`
	MaxMS          float64 `json:"max_ms"`
	Errors         uint64  `json:"errors"`
	Status5xx      uint64  `json:"status_5xx"`
	Aligned        bool    `json:"aligned"`
	AlignDeltaMS   float64 `json:"align_delta_ms"`
	RSSAnonMiB     float64 `json:"rss_anon_mib"`
	ResidentUsers  int64   `json:"resident_users"`
	WALSyncsPerSec float64 `json:"wal_syncs_per_sec"`
	AvgWALSyncMS   float64 `json:"avg_wal_sync_ms"`
	Compacting     bool    `json:"compacting"`
	Repacking      bool    `json:"search_repacking"`
	HostStealPct   float64 `json:"host_steal_pct"`
}

// TuningRecommendation describes one concrete configuration setting with an
// explicit provenance label ("measured", "baseline", or "heuristic").
type TuningRecommendation struct {
	Section string `json:"section"`
	Param   string `json:"param"`
	Value   string `json:"value"`
	Basis   string `json:"basis"`
	Reason  string `json:"reason"`
}

// CapacityReport is the structured result of merging results.jsonl, optional
// telemetry.jsonl, and optional wal-bench output.
type CapacityReport struct {
	GeneratedAt          time.Time              `json:"generated_at"`
	StageLabel           string                 `json:"stage_label,omitempty"`
	ResultsPath          string                 `json:"results_path"`
	TelemetryPath        string                 `json:"telemetry_path,omitempty"`
	WALBenchPath         string                 `json:"wal_bench_path,omitempty"`
	AlignTolerance       time.Duration          `json:"align_tolerance"`
	HasSummary           bool                   `json:"has_summary"`
	Verdict              string                 `json:"verdict"`
	Summary              *RunResult             `json:"summary,omitempty"`
	IntervalCount        int                    `json:"interval_count"`
	JoinedIntervals      int                    `json:"joined_intervals"`
	UnmatchedIntervals   int                    `json:"unmatched_intervals"`
	Routes               []RouteReportRow       `json:"routes,omitempty"`
	TelemetryPresent     bool                   `json:"telemetry_present"`
	TelemetryTotalInFile int                    `json:"telemetry_total_in_file"`
	TelemetryInWindow    int                    `json:"telemetry_in_window"`
	Telemetry            *TelemetrySummary      `json:"telemetry,omitempty"`
	WALBench             *WALBenchReport        `json:"wal_bench,omitempty"`
	Highlights           []AlignedHighlight     `json:"highlights,omitempty"`
	Recommendations      []TuningRecommendation `json:"recommendations,omitempty"`
	Warnings             []string               `json:"warnings,omitempty"`
}

type alignedInterval struct {
	interval IntervalSnapshot
	sample   *TelemetrySample
	delta    time.Duration
}

// GenerateReport reads results.jsonl, optional telemetry.jsonl, and optional
// wal-bench output, aligns intervals with telemetry by UTC timestamp, computes
// subsystem ceilings and tuning recommendations, and optionally writes the
// rendered Markdown report atomically to cfg.OutputPath.
func GenerateReport(cfg ReportConfig) (*CapacityReport, error) {
	if strings.TrimSpace(cfg.ResultsPath) == "" {
		return nil, errors.New("report: ResultsPath is required")
	}
	tol := cfg.AlignTolerance
	if tol <= 0 {
		tol = defaultAlignTolerance
	}

	report := &CapacityReport{
		GeneratedAt:    time.Now().UTC(),
		StageLabel:     strings.TrimSpace(cfg.StageLabel),
		ResultsPath:    cfg.ResultsPath,
		TelemetryPath:  cfg.TelemetryPath,
		WALBenchPath:   cfg.WALBenchPath,
		AlignTolerance: tol,
	}

	intervals, summary, resWarnings, err := loadResultsJSONL(cfg.ResultsPath)
	if err != nil {
		return nil, err
	}
	report.Warnings = append(report.Warnings, resWarnings...)
	report.IntervalCount = len(intervals)
	if summary != nil {
		report.HasSummary = true
		report.Summary = summary
		report.Routes = buildRouteRows(summary.Routes)
		if summary.Valid {
			report.Verdict = "PASS"
		} else {
			report.Verdict = "INVALID"
		}
	} else if len(intervals) > 0 {
		synth, routes := synthesizeFromIntervals(intervals)
		report.Summary = synth
		report.Routes = routes
		report.Verdict = "INDETERMINATE"
		report.Warnings = append(report.Warnings, "results.jsonl has no \"kind\":\"summary\" line; verdict is INDETERMINATE and totals were synthesized from interval snapshots (global dispatch p99 and exact arrival counters unavailable).")
	} else {
		return nil, fmt.Errorf("report: no interval or summary records found in %s", cfg.ResultsPath)
	}

	var samples []TelemetrySample
	if strings.TrimSpace(cfg.TelemetryPath) != "" {
		allSamples, telWarnings, err := loadTelemetryJSONL(cfg.TelemetryPath)
		if err != nil {
			return nil, err
		}
		report.Warnings = append(report.Warnings, telWarnings...)
		report.TelemetryTotalInFile = len(allSamples)

		if len(allSamples) > 0 {
			runStart, runEnd, hasWin := resolveRunUTCWindow(report.Summary, intervals)
			if !hasWin {
				report.Warnings = append(report.Warnings, fmt.Sprintf("unable to determine run UTC window from %s; %d telemetry samples in %s were ignored.", cfg.ResultsPath, len(allSamples), cfg.TelemetryPath))
			} else {
				inWindow, baselineIncluded := filterTelemetryToWindow(allSamples, runStart, runEnd, tol)
				report.TelemetryInWindow = len(inWindow)
				if len(inWindow) == 0 {
					report.Warnings = append(report.Warnings, fmt.Sprintf("no telemetry samples overlap the run UTC window (%s -> %s, tolerance %s); %d samples in %s were ignored and not used for telemetry or tuning recommendations.",
						runStart.Format(time.RFC3339), runEnd.Format(time.RFC3339), tol, len(allSamples), cfg.TelemetryPath))
				} else {
					samples = inWindow
					report.TelemetryPresent = true
					report.Telemetry = summarizeTelemetry(inWindow, len(allSamples), baselineIncluded)
					report.TelemetryInWindow = report.Telemetry.InWindow
				}
			}
		}
	}

	if strings.TrimSpace(cfg.WALBenchPath) != "" {
		wb, wbWarn, err := loadWALBench(cfg.WALBenchPath)
		if err != nil {
			return nil, err
		}
		if wbWarn != "" {
			report.Warnings = append(report.Warnings, wbWarn)
		}
		report.WALBench = wb
	}

	aligned, joined, unmatched := alignIntervalsToTelemetry(intervals, samples, tol)
	report.JoinedIntervals = joined
	report.UnmatchedIntervals = unmatched

	if report.TelemetryPresent && report.Telemetry != nil && joined > 0 {
		populateWindowStats(report.Telemetry, aligned)
	}

	report.Highlights = buildHighlights(aligned, reportHighlightLimit)
	report.Recommendations = buildRecommendations(report)

	if strings.TrimSpace(cfg.OutputPath) != "" {
		if err := WriteReport(cfg.OutputPath, report.FormatMarkdown()); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// WriteReport atomically writes content to path using a temp file and rename.
func WriteReport(path string, content string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("report: output path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("report: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".report-*.tmp")
	if err != nil {
		return fmt.Errorf("report: create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("report: write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("report: chmod temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("report: sync temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("report: close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("report: rename %s -> %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}

func newReportScanner(f *os.File) *bufio.Scanner {
	sc := bufio.NewScanner(f)
	buf := make([]byte, 0, reportScanInitBufBytes)
	sc.Buffer(buf, reportScanMaxLineBytes)
	return sc
}

func loadResultsJSONL(path string) ([]IntervalSnapshot, *RunResult, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("report: open results %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	type resultPeek struct {
		Kind       string   `json:"kind"`
		BaseURL    string   `json:"base_url"`
		ElapsedSec *float64 `json:"elapsed_sec"`
	}

	var intervals []IntervalSnapshot
	var summary *RunResult
	var warnings []string

	sc := newReportScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var peek resultPeek
		if err := json.Unmarshal([]byte(line), &peek); err != nil {
			return nil, nil, nil, fmt.Errorf("report: parse results %s line %d: %w", path, lineNo, err)
		}
		switch peek.Kind {
		case "interval":
			var snap IntervalSnapshot
			if err := json.Unmarshal([]byte(line), &snap); err != nil {
				return nil, nil, nil, fmt.Errorf("report: parse interval %s line %d: %w", path, lineNo, err)
			}
			intervals = append(intervals, snap)
		case "summary":
			var res RunResult
			if err := json.Unmarshal([]byte(line), &res); err != nil {
				return nil, nil, nil, fmt.Errorf("report: parse summary %s line %d: %w", path, lineNo, err)
			}
			cp := res
			summary = &cp
		case "":
			switch {
			case peek.BaseURL != "":
				var res RunResult
				if err := json.Unmarshal([]byte(line), &res); err != nil {
					return nil, nil, nil, fmt.Errorf("report: parse summary %s line %d: %w", path, lineNo, err)
				}
				cp := res
				summary = &cp
			case peek.ElapsedSec != nil:
				var snap IntervalSnapshot
				if err := json.Unmarshal([]byte(line), &snap); err != nil {
					return nil, nil, nil, fmt.Errorf("report: parse interval %s line %d: %w", path, lineNo, err)
				}
				intervals = append(intervals, snap)
			default:
				warnings = append(warnings, fmt.Sprintf("skipped unrecognized results.jsonl record at line %d", lineNo))
			}
		default:
			warnings = append(warnings, fmt.Sprintf("skipped unknown results.jsonl kind %q at line %d", peek.Kind, lineNo))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("report: scan results %s: %w", path, err)
	}
	return intervals, summary, warnings, nil
}

func loadTelemetryJSONL(path string) ([]TelemetrySample, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, []string{fmt.Sprintf("telemetry file %s not found; generating report without server telemetry.", path)}, nil
		}
		return nil, nil, fmt.Errorf("report: open telemetry %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var samples []TelemetrySample
	sc := newReportScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var s TelemetrySample
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, nil, fmt.Errorf("report: parse telemetry %s line %d: %w", path, lineNo, err)
		}
		if !s.Timestamp.IsZero() {
			s.Timestamp = s.Timestamp.UTC()
		}
		samples = append(samples, s)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, fmt.Errorf("report: scan telemetry %s: %w", path, err)
	}
	if len(samples) == 0 {
		return nil, []string{fmt.Sprintf("telemetry file %s is empty; generating report without server telemetry.", path)}, nil
	}
	slices.SortStableFunc(samples, func(a, b TelemetrySample) int {
		return a.Timestamp.Compare(b.Timestamp)
	})
	return samples, nil, nil
}

func loadWALBench(path string) (*WALBenchReport, string, error) {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, "", fmt.Errorf("report: read wal-bench %s: %w", path, err)
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			return nil, fmt.Sprintf("wal-bench file %s is empty; omitting WAL benchmark table.", path), nil
		}
		var wb WALBenchReport
		if err := json.Unmarshal(data, &wb); err != nil {
			return nil, "", fmt.Errorf("report: parse wal-bench json %s: %w", path, err)
		}
		return &wb, "", nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("report: open wal-bench %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	wb := &WALBenchReport{}
	sc := newReportScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var sr WALBenchScenarioResult
		if err := json.Unmarshal([]byte(line), &sr); err != nil {
			return nil, "", fmt.Errorf("report: parse wal-bench jsonl %s line %d: %w", path, lineNo, err)
		}
		wb.Scenarios = append(wb.Scenarios, sr)
	}
	if err := sc.Err(); err != nil {
		return nil, "", fmt.Errorf("report: scan wal-bench %s: %w", path, err)
	}
	if len(wb.Scenarios) == 0 {
		return nil, fmt.Sprintf("wal-bench file %s is empty; omitting WAL benchmark table.", path), nil
	}
	return wb, "", nil
}

func buildRouteRows(routes map[string]RouteMetrics) []RouteReportRow {
	if len(routes) == 0 {
		return nil
	}
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	slices.Sort(names)
	rows := make([]RouteReportRow, 0, len(names))
	for _, name := range names {
		rm := routes[name]
		rows = append(rows, RouteReportRow{
			Route:          name,
			Status:         rm.Status,
			Service:        rm.Latency.Service,
			Session:        rm.Latency.Session,
			DispatchLagP99: rm.Latency.DispatchLag.P99MS,
		})
	}
	return rows
}

func synthesizeFromIntervals(intervals []IntervalSnapshot) (*RunResult, []RouteReportRow) {
	var totalStatus StatusCounts
	var durSec float64
	var startedAt, lastTS string
	var skippedBusy, droppedBusy, droppedMax, reqCanceled uint64
	routeCounts := make(map[string]StatusCounts)
	routeMaxMS := make(map[string]float64)
	routeSessMaxMS := make(map[string]float64)

	for i, snap := range intervals {
		if i == 0 {
			if t, err := parseUTCTimestamp(snap.TS); err == nil {
				if snap.IntervalSec > 0 {
					startOffset := time.Duration(snap.IntervalSec * float64(time.Second))
					startedAt = t.Add(-startOffset).UTC().Format(time.RFC3339Nano)
				} else {
					startedAt = t.UTC().Format(time.RFC3339Nano)
				}
			} else {
				startedAt = snap.TS
			}
		}
		lastTS = snap.TS
		totalStatus.add(snap.Status)
		skippedBusy += snap.SkippedBusyUsers
		droppedBusy += snap.DroppedBusySessions
		droppedMax += snap.DroppedMaxInflight
		reqCanceled += snap.RequestsCanceled
		if snap.IntervalSec > 0 {
			durSec += snap.IntervalSec
		}
		for name, rm := range snap.Routes {
			sc := routeCounts[name]
			sc.add(rm.Status)
			routeCounts[name] = sc
			if rm.Latency.Service.MaxMS > routeMaxMS[name] {
				routeMaxMS[name] = rm.Latency.Service.MaxMS
			}
			if rm.Latency.Session.MaxMS > routeSessMaxMS[name] {
				routeSessMaxMS[name] = rm.Latency.Session.MaxMS
			}
		}
	}
	if durSec == 0 && len(intervals) > 0 {
		durSec = intervals[len(intervals)-1].ElapsedSec
	}
	var rps float64
	if durSec > 0 {
		rps = float64(totalStatus.Total) / durSec
	}
	var unexp429Pct float64
	if totalStatus.Total > 0 {
		unexp429Pct = float64(totalStatus.Unexpected429) / float64(totalStatus.Total) * 100.0
	}
	reasons := []string{"missing summary line: global dispatch p99 and exact arrival counters unavailable"}
	if unexp429Pct > maxUnexpected429Pct {
		reasons = append(reasons, fmt.Sprintf("unexpected 429 rate %.3f%% > %.3f%%", unexp429Pct, maxUnexpected429Pct))
	}

	res := &RunResult{
		Kind:                "summary",
		TS:                  lastTS,
		StartedAt:           startedAt,
		EndedAt:             lastTS,
		DurationSec:         durSec,
		RPS:                 rps,
		Status:              totalStatus,
		RequestsCanceled:    reqCanceled,
		SkippedBusyUsers:    skippedBusy,
		DroppedBusySessions: droppedBusy,
		DroppedMaxInflight:  droppedMax,
		Unexpected429Pct:    unexp429Pct,
		Valid:               false,
		InvalidReasons:      reasons,
	}

	names := make([]string, 0, len(routeCounts))
	for name := range routeCounts {
		names = append(names, name)
	}
	slices.Sort(names)
	rows := make([]RouteReportRow, 0, len(names))
	for _, name := range names {
		rows = append(rows, RouteReportRow{
			Route:  name,
			Status: routeCounts[name],
			Service: HistogramSummary{
				Count: routeCounts[name].Total,
				MaxMS: routeMaxMS[name],
			},
			Session: HistogramSummary{
				Count: routeCounts[name].Total,
				MaxMS: routeSessMaxMS[name],
			},
		})
	}
	return res, rows
}

func resolveRunUTCWindow(summary *RunResult, intervals []IntervalSnapshot) (start, end time.Time, ok bool) {
	var hasStart, hasEnd bool
	if summary != nil {
		if t, err := parseUTCTimestamp(summary.StartedAt); err == nil {
			start = t
			hasStart = true
		}
		if t, err := parseUTCTimestamp(summary.EndedAt); err == nil {
			end = t
			hasEnd = true
		}
	}
	for i, snap := range intervals {
		t, err := parseUTCTimestamp(snap.TS)
		if err != nil {
			continue
		}
		if !hasStart {
			if i == 0 && snap.IntervalSec > 0 {
				start = t.Add(-time.Duration(snap.IntervalSec * float64(time.Second)))
			} else {
				start = t
			}
			hasStart = true
		} else if t.Before(start) {
			start = t
		}
		if !hasEnd || t.After(end) {
			end = t
			hasEnd = true
		}
	}
	if !hasStart || !hasEnd {
		return time.Time{}, time.Time{}, false
	}
	if end.Before(start) {
		end = start
	}
	return start.UTC(), end.UTC(), true
}

// filterTelemetryToWindow keeps samples strictly within [runStart, runEnd + tol]
// plus at most 1 pre-run baseline sample immediately before runStart within
// [runStart - tol, runStart) for counter deltas (only when at least one sample
// falls inside [runStart, runEnd + tol]).
func filterTelemetryToWindow(all []TelemetrySample, runStart, runEnd time.Time, tol time.Duration) (inWindow []TelemetrySample, baselineIncluded bool) {
	winStart := runStart.Add(-tol)
	winEnd := runEnd.Add(tol)
	preIdx := -1
	var filtered []TelemetrySample
	for i := range all {
		ts := all[i].Timestamp
		if ts.IsZero() || ts.Before(winStart) {
			continue
		}
		if ts.Before(runStart) {
			preIdx = i
			continue
		}
		if ts.After(winEnd) {
			continue
		}
		filtered = append(filtered, all[i])
	}
	if len(filtered) == 0 {
		return nil, false
	}
	if preIdx >= 0 {
		out := make([]TelemetrySample, 0, len(filtered)+1)
		out = append(out, all[preIdx])
		out = append(out, filtered...)
		return out, true
	}
	return filtered, false
}

func parseUTCTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

func alignIntervalsToTelemetry(intervals []IntervalSnapshot, samples []TelemetrySample, tolerance time.Duration) ([]alignedInterval, int, int) {
	out := make([]alignedInterval, len(intervals))
	if len(samples) == 0 {
		for i, snap := range intervals {
			out[i] = alignedInterval{interval: snap}
		}
		return out, 0, len(intervals)
	}

	// Build index of samples with non-zero timestamps (samples is already sorted).
	indexed := make([]int, 0, len(samples))
	for i := range samples {
		if !samples[i].Timestamp.IsZero() {
			indexed = append(indexed, i)
		}
	}
	if len(indexed) == 0 {
		for i, snap := range intervals {
			out[i] = alignedInterval{interval: snap}
		}
		return out, 0, len(intervals)
	}

	joined, unmatched := 0, 0
	for i, snap := range intervals {
		ai := alignedInterval{interval: snap}
		target, err := parseUTCTimestamp(snap.TS)
		if err != nil {
			unmatched++
			out[i] = ai
			continue
		}

		pos, _ := slices.BinarySearchFunc(indexed, target, func(idx int, t time.Time) int {
			return samples[idx].Timestamp.Compare(t)
		})

		bestIdx := -1
		var bestDelta time.Duration
		for _, cand := range []int{pos - 1, pos} {
			if cand < 0 || cand >= len(indexed) {
				continue
			}
			sIdx := indexed[cand]
			d := samples[sIdx].Timestamp.Sub(target)
			if d < 0 {
				d = -d
			}
			if bestIdx < 0 || d < bestDelta {
				bestIdx = sIdx
				bestDelta = d
			}
		}

		if bestIdx >= 0 && bestDelta <= tolerance {
			ai.sample = &samples[bestIdx]
			ai.delta = bestDelta
			joined++
		} else {
			unmatched++
		}
		out[i] = ai
	}
	return out, joined, unmatched
}

func summarizeTelemetry(samples []TelemetrySample, totalInFile int, baselineIncluded bool) *TelemetrySummary {
	inWindowCount := len(samples)
	if baselineIncluded && inWindowCount > 0 {
		inWindowCount--
	}
	ts := &TelemetrySummary{
		TotalInFile:      totalInFile,
		InWindow:         inWindowCount,
		BaselineIncluded: baselineIncluded,
		SampleCount:      inWindowCount,
	}

	var rssVals, pssVals, heapLiveVals, heapObjVals, goroutineVals, fdVals []float64
	var nonZeroAvgSyncMS []float64
	var prevAdmin *TelemetrySample
	var totalDeltaSyncs, totalDeltaSyncNS uint64
	var minDiskFree float64
	var hasDiskFree bool

	startIdx := 0
	if baselineIncluded && len(samples) > 0 {
		// Seed delta baseline from the single pre-run sample without polluting
		// peaks, medians, compacting flags, or flight traces.
		if samples[0].AdminError == "" {
			prevAdmin = &samples[0]
		}
		startIdx = 1
	}

	for i := startIdx; i < len(samples); i++ {
		s := &samples[i]
		if !s.Timestamp.IsZero() {
			if ts.FirstTS.IsZero() || s.Timestamp.Before(ts.FirstTS) {
				ts.FirstTS = s.Timestamp
			}
			if s.Timestamp.After(ts.LastTS) {
				ts.LastTS = s.Timestamp
			}
		}
		if s.PollDurMS > ts.MaxPollDurMS {
			ts.MaxPollDurMS = s.PollDurMS
		}
		if s.FlightCaptured != "" {
			ts.FlightTraces = append(ts.FlightTraces, FlightTraceRecord{
				Timestamp: s.Timestamp,
				Path:      s.FlightCaptured,
				Reason:    s.FlightReason,
			})
		}

		if s.AdminError != "" {
			ts.AdminErrorCount++
		} else {
			ts.AdminSampleCount++
			heapMiB := float64(s.GCHeapLiveBytes) / bytesPerMiB
			heapLiveVals = append(heapLiveVals, heapMiB)
			if heapMiB > ts.PeakGCHeapLiveMiB {
				ts.PeakGCHeapLiveMiB = heapMiB
			}

			heapObjVals = append(heapObjVals, float64(s.GCHeapObjects))
			if s.GCHeapObjects > ts.PeakGCHeapObjects {
				ts.PeakGCHeapObjects = s.GCHeapObjects
			}

			goroutineVals = append(goroutineVals, float64(s.Goroutines))
			if s.Goroutines > ts.PeakGoroutines {
				ts.PeakGoroutines = s.Goroutines
			}

			if s.Store.Users > ts.PeakUsers {
				ts.PeakUsers = s.Store.Users
			}
			if s.Store.ResidentUsers > ts.PeakResidentUsers {
				ts.PeakResidentUsers = s.Store.ResidentUsers
			}
			if s.Store.DirtyUsers > ts.PeakDirtyUsers {
				ts.PeakDirtyUsers = s.Store.DirtyUsers
			}
			walMiB := float64(s.Store.WALBytes) / bytesPerMiB
			if walMiB > ts.PeakWALBytesMiB {
				ts.PeakWALBytesMiB = walMiB
			}
			if s.Store.ActiveImportUsers > ts.PeakActiveImports {
				ts.PeakActiveImports = s.Store.ActiveImportUsers
			}
			if s.Store.BackgroundErrors > ts.BackgroundErrors {
				ts.BackgroundErrors = s.Store.BackgroundErrors
			}

			if s.Store.Compacting {
				ts.CompactingObserved = true
				ts.CompactingSamples++
			}
			if s.Store.SearchRepacking {
				ts.SearchRepackingObserved = true
				ts.SearchRepackingSamples++
			}

			if s.HydrationsPerSec > ts.PeakHydrationsPerSec {
				ts.PeakHydrationsPerSec = s.HydrationsPerSec
			}
			if s.CleanEvictionsPerSec > ts.PeakCleanEvictionsPerSec {
				ts.PeakCleanEvictionsPerSec = s.CleanEvictionsPerSec
			}
			if s.DirtyEvictionsPerSec > ts.PeakDirtyEvictionsPerSec {
				ts.PeakDirtyEvictionsPerSec = s.DirtyEvictionsPerSec
			}
			if s.WALSyncsPerSec > ts.PeakWALSyncsPerSec {
				ts.PeakWALSyncsPerSec = s.WALSyncsPerSec
			}
			if s.AvgWALSyncMS > 0 {
				nonZeroAvgSyncMS = append(nonZeroAvgSyncMS, s.AvgWALSyncMS)
			}
			if s.GCCyclesPerMin > ts.PeakGCCyclesPerMin {
				ts.PeakGCCyclesPerMin = s.GCCyclesPerMin
			}

			if pauseMS := s.GCPausesTotal.MaxSeconds * 1000.0; pauseMS > ts.MaxGCPauseMS {
				ts.MaxGCPauseMS = pauseMS
			}
			if schedP99MS := s.SchedLatency.P99Seconds * 1000.0; schedP99MS > ts.MaxSchedP99MS {
				ts.MaxSchedP99MS = schedP99MS
			}
			if schedMaxMS := s.SchedLatency.MaxSeconds * 1000.0; schedMaxMS > ts.MaxSchedMaxMS {
				ts.MaxSchedMaxMS = schedMaxMS
			}

			if prevAdmin != nil {
				if dSyncs, dSyncNS, ok := deltaWALPair(
					prevAdmin.Store.WALSyncsTotal, prevAdmin.Store.WALSyncNsTotal,
					s.Store.WALSyncsTotal, s.Store.WALSyncNsTotal,
				); ok && dSyncs > 0 {
					totalDeltaSyncs += dSyncs
					totalDeltaSyncNS += dSyncNS
				}
				if validFloat(s.MutexWaitTotalSeconds) && validFloat(prevAdmin.MutexWaitTotalSeconds) &&
					s.MutexWaitTotalSeconds >= prevAdmin.MutexWaitTotalSeconds {
					ts.TotalDeltaMutexWaitSec += s.MutexWaitTotalSeconds - prevAdmin.MutexWaitTotalSeconds
				}
			}
			prevAdmin = s
		}

		if s.OSError != "" {
			ts.OSErrorCount++
		} else {
			if s.Proc.RSSAnonBytes > 0 {
				ts.HasRSSAnon = true
				v := float64(s.Proc.RSSAnonBytes) / bytesPerMiB
				rssVals = append(rssVals, v)
				if v > ts.PeakRSSAnonMiB {
					ts.PeakRSSAnonMiB = v
				}
			}
			if s.Proc.SmapsPSSBytes > 0 {
				ts.HasPSS = true
				v := float64(s.Proc.SmapsPSSBytes) / bytesPerMiB
				pssVals = append(pssVals, v)
				if v > ts.PeakPSSMiB {
					ts.PeakPSSMiB = v
				}
			}
			if s.Proc.FDCount > 0 {
				ts.HasFDCount = true
				fdVals = append(fdVals, float64(s.Proc.FDCount))
				if s.Proc.FDCount > ts.PeakFDCount {
					ts.PeakFDCount = s.Proc.FDCount
				}
			}
			if s.Proc.HostStealPct > ts.PeakHostStealPct {
				ts.PeakHostStealPct = s.Proc.HostStealPct
			}

			if s.Disk.DeviceErr != "" && ts.DiskDeviceErr == "" {
				ts.DiskDeviceErr = s.Disk.DeviceErr
			}
			if s.Disk.Device != "" && s.Disk.DeviceErr == "" {
				ts.HasDiskStats = true
				if ts.DiskDevice == "" {
					ts.DiskDevice = s.Disk.Device
				}
				if s.Disk.RAwaitMS > ts.PeakRAwaitMS {
					ts.PeakRAwaitMS = s.Disk.RAwaitMS
				}
				if s.Disk.WAwaitMS > ts.PeakWAwaitMS {
					ts.PeakWAwaitMS = s.Disk.WAwaitMS
				}
				if s.Disk.ReadMBS > ts.PeakReadMBS {
					ts.PeakReadMBS = s.Disk.ReadMBS
				}
				if s.Disk.WriteMBS > ts.PeakWriteMBS {
					ts.PeakWriteMBS = s.Disk.WriteMBS
				}
			}
			if s.DiskFreePct >= 0 {
				if !hasDiskFree || s.DiskFreePct < minDiskFree {
					minDiskFree = s.DiskFreePct
					hasDiskFree = true
				}
			}
		}
	}

	ts.MedianRSSAnonMiB = medianFloat64(rssVals)
	ts.MedianPSSMiB = medianFloat64(pssVals)
	ts.MedianGCHeapLiveMiB = medianFloat64(heapLiveVals)
	ts.MedianGCHeapObjects = medianFloat64(heapObjVals)
	ts.MedianGoroutines = medianFloat64(goroutineVals)
	ts.MedianFDCount = medianFloat64(fdVals)
	ts.DeltaWALSyncs = totalDeltaSyncs
	ts.DeltaWALSyncNS = totalDeltaSyncNS
	ts.HasDiskFreePct = hasDiskFree
	ts.MinDiskFreePct = minDiskFree

	if totalDeltaSyncs > 0 {
		ts.WeightedAvgWALSyncMS = float64(totalDeltaSyncNS) / float64(totalDeltaSyncs) / 1e6
		ts.WALSyncMSFromCounters = true
		ts.WALSyncMSBasis = "weighted (ΣΔns/ΣΔsyncs)"
	} else if len(nonZeroAvgSyncMS) > 0 {
		var sum float64
		for _, v := range nonZeroAvgSyncMS {
			sum += v
		}
		ts.WeightedAvgWALSyncMS = sum / float64(len(nonZeroAvgSyncMS))
		ts.WALSyncMSBasis = "unweighted mean (fallback)"
	} else {
		ts.WALSyncMSBasis = "unavailable"
	}

	return ts
}

func populateWindowStats(ts *TelemetrySummary, aligned []alignedInterval) {
	var duringCompSvc, outsideCompSvc []float64
	var duringCompSess, outsideCompSess []float64
	var duringRepackSvc, outsideRepackSvc []float64
	var duringRepackSess, outsideRepackSess []float64
	var duringCompReqs, outsideCompReqs uint64
	var duringRepackReqs, outsideRepackReqs uint64
	var duringCompIdle, outsideCompIdle int
	var duringRepackIdle, outsideRepackIdle int

	for _, ai := range aligned {
		if ai.sample == nil || ai.sample.AdminError != "" {
			continue
		}
		reqs := ai.interval.Status.Total
		if reqs == 0 {
			if ai.sample.Store.Compacting {
				duringCompIdle++
			} else {
				outsideCompIdle++
			}
			if ai.sample.Store.SearchRepacking {
				duringRepackIdle++
			} else {
				outsideRepackIdle++
			}
			continue
		}
		svcP99 := ai.interval.Overall.Service.P99MS
		sessP99 := ai.interval.Overall.Session.P99MS
		if ai.sample.Store.Compacting {
			duringCompSvc = append(duringCompSvc, svcP99)
			duringCompSess = append(duringCompSess, sessP99)
			duringCompReqs += reqs
		} else {
			outsideCompSvc = append(outsideCompSvc, svcP99)
			outsideCompSess = append(outsideCompSess, sessP99)
			outsideCompReqs += reqs
		}
		if ai.sample.Store.SearchRepacking {
			duringRepackSvc = append(duringRepackSvc, svcP99)
			duringRepackSess = append(duringRepackSess, sessP99)
			duringRepackReqs += reqs
		} else {
			outsideRepackSvc = append(outsideRepackSvc, svcP99)
			outsideRepackSess = append(outsideRepackSess, sessP99)
			outsideRepackReqs += reqs
		}
	}

	ts.DuringCompacting = computeWindowStats(duringCompSvc, duringCompSess, duringCompReqs, duringCompIdle)
	ts.OutsideCompacting = computeWindowStats(outsideCompSvc, outsideCompSess, outsideCompReqs, outsideCompIdle)
	ts.DuringRepacking = computeWindowStats(duringRepackSvc, duringRepackSess, duringRepackReqs, duringRepackIdle)
	ts.OutsideRepacking = computeWindowStats(outsideRepackSvc, outsideRepackSess, outsideRepackReqs, outsideRepackIdle)
}

func computeWindowStats(svcP99s, sessP99s []float64, reqs uint64, excludedIdle int) WindowLatencyStats {
	if len(svcP99s) == 0 {
		return WindowLatencyStats{ExcludedIdleIntervals: excludedIdle}
	}
	var svcSum, svcMax float64
	for _, v := range svcP99s {
		svcSum += v
		if v > svcMax {
			svcMax = v
		}
	}
	var sessSum, sessMax float64
	for _, v := range sessP99s {
		sessSum += v
		if v > sessMax {
			sessMax = v
		}
	}
	return WindowLatencyStats{
		Intervals:             len(svcP99s),
		ExcludedIdleIntervals: excludedIdle,
		Requests:              reqs,
		MeanP99MS:             svcSum / float64(len(svcP99s)),
		MedianP99MS:           medianFloat64(svcP99s),
		MaxP99MS:              svcMax,
		MeanSessionP99MS:      sessSum / float64(len(sessP99s)),
		MedianSessionP99MS:    medianFloat64(sessP99s),
		MaxSessionP99MS:       sessMax,
	}
}

func buildHighlights(aligned []alignedInterval, limit int) []AlignedHighlight {
	if len(aligned) == 0 || limit <= 0 {
		return nil
	}
	sorted := slices.Clone(aligned)
	slices.SortFunc(sorted, func(a, b alignedInterval) int {
		ap := max(a.interval.Overall.Session.P99MS, a.interval.Overall.Service.P99MS)
		bp := max(b.interval.Overall.Session.P99MS, b.interval.Overall.Service.P99MS)
		switch {
		case ap > bp:
			return -1
		case ap < bp:
			return 1
		case a.interval.Status.Total > b.interval.Status.Total:
			return -1
		case a.interval.Status.Total < b.interval.Status.Total:
			return 1
		default:
			return strings.Compare(a.interval.TS, b.interval.TS)
		}
	})
	if len(sorted) > limit {
		sorted = sorted[:limit]
	}

	out := make([]AlignedHighlight, 0, len(sorted))
	for _, ai := range sorted {
		h := AlignedHighlight{
			TS:           ai.interval.TS,
			ElapsedSec:   ai.interval.ElapsedSec,
			RPS:          ai.interval.RPS,
			Reqs:         ai.interval.Status.Total,
			P99MS:        ai.interval.Overall.Service.P99MS,
			SessionP99MS: ai.interval.Overall.Session.P99MS,
			MaxMS:        ai.interval.Overall.Service.MaxMS,
			Errors:       ai.interval.Status.Errors,
			Status5xx:    ai.interval.Status.Status5xx,
		}
		if ai.sample != nil {
			h.Aligned = true
			h.AlignDeltaMS = float64(ai.delta) / float64(time.Millisecond)
			h.RSSAnonMiB = float64(ai.sample.Proc.RSSAnonBytes) / bytesPerMiB
			h.ResidentUsers = ai.sample.Store.ResidentUsers
			h.WALSyncsPerSec = ai.sample.WALSyncsPerSec
			h.AvgWALSyncMS = ai.sample.AvgWALSyncMS
			h.Compacting = ai.sample.Store.Compacting
			h.Repacking = ai.sample.Store.SearchRepacking
			h.HostStealPct = ai.sample.Proc.HostStealPct
		}
		out = append(out, h)
	}
	return out
}

func buildRecommendations(r *CapacityReport) []TuningRecommendation {
	var recs []TuningRecommendation
	t := r.Telemetry
	hasTel := r.TelemetryPresent && t != nil

	// --- hashbooks.service ---
	maxResVal := fmt.Sprintf("%d", defaultMaxResidentUsers)
	maxResBasis := "baseline"
	maxResReason := "No telemetry available; retaining baseline production flag."
	if hasTel && t.PeakResidentUsers > 0 && t.HasRSSAnon && t.PeakRSSAnonMiB > 0 {
		mibPerUser := t.PeakRSSAnonMiB / float64(t.PeakResidentUsers)
		if t.PeakRSSAnonMiB > defaultMemLimitGiB*1024*0.80 && t.PeakResidentUsers > 1000 {
			safe := int(float64(t.PeakResidentUsers) * (defaultMemLimitGiB * 1024 * 0.70) / t.PeakRSSAnonMiB)
			safe = max(safe, 2000)
			// Round down to nearest 1000 for clean ops config.
			safe = (safe / 1000) * 1000
			maxResVal = fmt.Sprintf("%d", safe)
			maxResBasis = "measured"
			maxResReason = fmt.Sprintf("Peak RssAnon %.1f MiB at %d resident users (~%.2f KiB/user) exceeded 80%% of 12 GiB limit; scaled to target ~70%% headroom.", t.PeakRSSAnonMiB, t.PeakResidentUsers, mibPerUser*1024)
		} else {
			maxResBasis = "measured"
			maxResReason = fmt.Sprintf("Peak RssAnon %.1f MiB at %d resident users (~%.2f KiB/user) fits comfortably inside 12 GiB limit.", t.PeakRSSAnonMiB, t.PeakResidentUsers, mibPerUser*1024)
		}
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "-max-resident-users",
		Value:   maxResVal,
		Basis:   maxResBasis,
		Reason:  maxResReason,
	})

	ttlVal := "30m"
	ttlBasis := "baseline"
	ttlReason := "Matches funnel idle window (4m active + 30m idle TTL); no telemetry available to adjust."
	if hasTel {
		if t.PeakCleanEvictionsPerSec > 50 || t.PeakDirtyEvictionsPerSec > 20 {
			ttlVal = "30m"
			ttlBasis = "measured"
			ttlReason = fmt.Sprintf("Observed eviction churn (peak %.1f clean/s, %.1f dirty/s, %.1f hydrations/s); raise -max-resident-users before lengthening TTL, or shorten TTL only if RAM-bound.", t.PeakCleanEvictionsPerSec, t.PeakDirtyEvictionsPerSec, t.PeakHydrationsPerSec)
		} else {
			ttlBasis = "measured"
			ttlReason = fmt.Sprintf("Eviction churn stayed low (peak %.1f clean/s, %.1f dirty/s, %.1f hydrations/s); baseline 30m TTL is appropriate.", t.PeakCleanEvictionsPerSec, t.PeakDirtyEvictionsPerSec, t.PeakHydrationsPerSec)
		}
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "-user-idle-ttl",
		Value:   ttlVal,
		Basis:   ttlBasis,
		Reason:  ttlReason,
	})

	memLimitVal := "12GiB"
	memLimitBasis := "baseline"
	memLimitReason := "75% of 16 GiB Netcup VPS RAM; no telemetry available."
	if hasTel && t.AdminSampleCount > 0 {
		peakHeapGiB := t.PeakGCHeapLiveMiB / 1024.0
		if peakHeapGiB >= defaultMemLimitGiB*0.85 {
			memLimitBasis = "measured"
			memLimitReason = fmt.Sprintf("Peak gc_heap_live %.2f GiB reached %.0f%% of 12 GiB (peak GC %.1f cycles/min); reduce -max-resident-users rather than raising -mem-limit above 12 GiB on 16 GiB RAM.", peakHeapGiB, peakHeapGiB/defaultMemLimitGiB*100, t.PeakGCCyclesPerMin)
		} else {
			memLimitBasis = "measured"
			memLimitReason = fmt.Sprintf("Peak gc_heap_live %.2f GiB (median %.1f MiB, peak GC %.1f cycles/min) stayed safely below 12 GiB on 16 GiB host.", peakHeapGiB, t.MedianGCHeapLiveMiB, t.PeakGCCyclesPerMin)
		}
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "-mem-limit",
		Value:   memLimitVal,
		Basis:   memLimitBasis,
		Reason:  memLimitReason,
	})

	compactBytesVal := "64MiB"
	compactBytesBasis := "baseline"
	compactBytesReason := "Baseline WAL compaction threshold; no telemetry available."
	if hasTel && t.AdminSampleCount > 0 {
		if t.CompactingObserved && t.DuringCompacting.Intervals > 0 && t.OutsideCompacting.Intervals > 0 {
			compactBytesBasis = "measured"
			compactBytesReason = fmt.Sprintf("Peak WAL %.1f MiB; compaction observed (%d samples) with interval svc p99 max %.2f ms (sess %.2f ms) during vs %.2f ms (sess %.2f ms) outside.",
				t.PeakWALBytesMiB, t.CompactingSamples,
				t.DuringCompacting.MaxP99MS, t.DuringCompacting.MaxSessionP99MS,
				t.OutsideCompacting.MaxP99MS, t.OutsideCompacting.MaxSessionP99MS)
		} else if t.PeakWALBytesMiB > 64 {
			compactBytesVal = "64MiB"
			compactBytesBasis = "measured"
			compactBytesReason = fmt.Sprintf("Peak WAL reached %.1f MiB (>64 MiB threshold); keep 64MiB to bound recovery time and dirty backlog.", t.PeakWALBytesMiB)
		} else {
			compactBytesBasis = "measured"
			compactBytesReason = fmt.Sprintf("Peak WAL %.1f MiB remained under 64 MiB; baseline threshold is sufficient.", t.PeakWALBytesMiB)
		}
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "-compact-wal-bytes",
		Value:   compactBytesVal,
		Basis:   compactBytesBasis,
		Reason:  compactBytesReason,
	})

	compactIntVal := "6h"
	compactIntBasis := "baseline"
	compactIntReason := "Baseline periodic compaction interval; verify with overnight S6 soak."
	if hasTel && t.CompactingObserved {
		compactIntBasis = "measured"
		compactIntReason = fmt.Sprintf("Compaction executed cleanly during run (%d samples; peak WAL %.1f MiB); retain 6h periodic ceiling.", t.CompactingSamples, t.PeakWALBytesMiB)
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "-compact-interval",
		Value:   compactIntVal,
		Basis:   compactIntBasis,
		Reason:  compactIntReason,
	})

	nofileVal := fmt.Sprintf("%d", defaultLimitNOFILE)
	nofileBasis := "baseline"
	nofileReason := "Baseline descriptor limit for HTTP keep-alive + shard files; no fd_count telemetry available."
	if hasTel && t.HasFDCount && t.PeakFDCount > 0 {
		target := t.PeakFDCount * 4
		if target < defaultLimitNOFILE {
			target = defaultLimitNOFILE
		} else {
			target = ((target + 8191) / 8192) * 8192
		}
		nofileVal = fmt.Sprintf("%d", target)
		nofileBasis = "measured"
		nofileReason = fmt.Sprintf("Peak fd_count=%d (median %.0f); sized to >=4x peak (floor %d).", t.PeakFDCount, t.MedianFDCount, defaultLimitNOFILE)
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "LimitNOFILE",
		Value:   nofileVal,
		Basis:   nofileBasis,
		Reason:  nofileReason,
	})

	oomBasis := "baseline"
	oomReason := "Protects HashBooks process relative to auxiliary daemons on dedicated VPS."
	if hasTel && t.HasRSSAnon && t.PeakRSSAnonMiB > defaultMemLimitGiB*1024*0.90 {
		oomBasis = "heuristic"
		oomReason = fmt.Sprintf("Peak RssAnon %.1f MiB approached 12 GiB limit; enforce -max-resident-users before relying on OOMScoreAdjust=-500.", t.PeakRSSAnonMiB)
	}
	recs = append(recs, TuningRecommendation{
		Section: "hashbooks.service",
		Param:   "OOMScoreAdjust",
		Value:   "-500",
		Basis:   oomBasis,
		Reason:  oomReason,
	})

	// --- Caddyfile ---
	kaBasis := "baseline"
	kaReason := "Shorter than Go HTTP IdleTimeout (150s) to eliminate idle-reuse POST 502 races."
	if r.Summary != nil && r.Summary.Status.Status5xx > 0 {
		kaBasis = "heuristic"
		kaReason = fmt.Sprintf("Observed %d HTTP 5xx responses; confirm Caddy keepalive (45s) < HashBooks IdleTimeout (150s) and inspect logs for upstream EOFs.", r.Summary.Status.Status5xx)
	}
	recs = append(recs, TuningRecommendation{
		Section: "Caddyfile",
		Param:   "keepalive",
		Value:   "45s",
		Basis:   kaBasis,
		Reason:  kaReason,
	})

	kaConns := defaultKeepaliveConns
	kaConnsBasis := "baseline"
	kaConnsReason := "Baseline upstream connection pool per host; no goroutine/RPS pressure requiring resize."
	if r.Summary != nil && r.Summary.RPS > 500 {
		if r.Summary.RPS > 2000 {
			kaConns = 2048
		}
		kaConnsBasis = "heuristic"
		kaConnsReason = fmt.Sprintf("Sustained %.1f RPS observed; size upstream pool to avoid connect/TIME_WAIT churn during bursts.", r.Summary.RPS)
	}
	recs = append(recs, TuningRecommendation{
		Section: "Caddyfile",
		Param:   "keepalive_idle_conns_per_host",
		Value:   fmt.Sprintf("%d", kaConns),
		Basis:   kaConnsBasis,
		Reason:  kaConnsReason,
	})

	// --- /etc/sysctl.d/99-hashbooks.conf ---
	somaxBasis := "baseline"
	somaxReason := "Covers burst accept queues for Caddy + HashBooks loopback/WAN sockets."
	if r.Summary != nil && r.Summary.Overall.DispatchLag.P99MS > 1.0 {
		somaxBasis = "heuristic"
		somaxReason = fmt.Sprintf("Open-loop dispatch lag p99 %.3f ms (>1 ms); verify load-gen saturation first, then confirm somaxconn=4096.", r.Summary.Overall.DispatchLag.P99MS)
	}
	recs = append(recs,
		TuningRecommendation{
			Section: "/etc/sysctl.d/99-hashbooks.conf",
			Param:   "net.core.somaxconn",
			Value:   "4096",
			Basis:   somaxBasis,
			Reason:  somaxReason,
		},
		TuningRecommendation{
			Section: "/etc/sysctl.d/99-hashbooks.conf",
			Param:   "net.ipv4.tcp_max_syn_backlog",
			Value:   "4096",
			Basis:   "baseline",
			Reason:  "Matches somaxconn for viral/HN SYN bursts.",
		},
		TuningRecommendation{
			Section: "/etc/sysctl.d/99-hashbooks.conf",
			Param:   "net.ipv4.ip_local_port_range",
			Value:   "10240 65535",
			Basis:   "baseline",
			Reason:  "Provides ~55k ephemeral ports for Caddy-to-HashBooks and load-gen connections.",
		},
		TuningRecommendation{
			Section: "/etc/sysctl.d/99-hashbooks.conf",
			Param:   "net.core.rmem_max / net.core.wmem_max",
			Value:   "7500000",
			Basis:   "baseline",
			Reason:  "Enables full UDP receive/send buffers for Caddy HTTP/3 (QUIC).",
		},
		TuningRecommendation{
			Section: "/etc/sysctl.d/99-hashbooks.conf",
			Param:   "vm.swappiness",
			Value:   "1",
			Basis:   "baseline",
			Reason:  "Keeps Go heap and hot PZU1/mmap page cache resident rather than swapping under memory pressure.",
		},
	)

	return recs
}

// FormatMarkdown renders the full capacity report as GitHub-flavored Markdown.
func (r *CapacityReport) FormatMarkdown() string {
	var b strings.Builder

	title := "# HashBooks Capacity Report"
	if r.StageLabel != "" {
		title = fmt.Sprintf("# HashBooks Capacity Report — %s", r.StageLabel)
	}
	fmt.Fprintf(&b, "%s\n\n", title)

	// 1. Metadata & Validity Verdict
	b.WriteString("## Run Summary\n\n")
	if r.StageLabel != "" {
		fmt.Fprintf(&b, "- **Stage:** `%s`\n", r.StageLabel)
	}
	fmt.Fprintf(&b, "- **Generated At (UTC):** `%s`\n", r.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Results:** `%s` (%d intervals, summary present: `%t`)\n", r.ResultsPath, r.IntervalCount, r.HasSummary)
	if r.TelemetryPath != "" {
		baselineNote := ""
		if r.Telemetry != nil && r.Telemetry.BaselineIncluded {
			baselineNote = " + 1 pre-run baseline"
		}
		fmt.Fprintf(&b, "- **Telemetry:** `%s` (loaded: `%t`, in-window: `%d/%d` samples%s, joined intervals: `%d/%d`, tolerance: `%s`)\n",
			r.TelemetryPath, r.TelemetryPresent, r.TelemetryInWindow, r.TelemetryTotalInFile, baselineNote, r.JoinedIntervals, r.IntervalCount, r.AlignTolerance)
	} else {
		b.WriteString("- **Telemetry:** _not provided_\n")
	}
	if r.WALBenchPath != "" {
		fmt.Fprintf(&b, "- **WAL Bench:** `%s`\n", r.WALBenchPath)
	}

	if s := r.Summary; s != nil {
		verdict := r.Verdict
		if verdict == "" {
			if !r.HasSummary {
				verdict = "INDETERMINATE"
			} else if s.Valid {
				verdict = "PASS"
			} else {
				verdict = "INVALID"
			}
		}
		fmt.Fprintf(&b, "- **Verdict:** **%s**\n", verdict)
		if len(s.InvalidReasons) > 0 {
			fmt.Fprintf(&b, "- **Invalid Reasons:** %s\n", strings.Join(s.InvalidReasons, "; "))
		}
		if s.Mode != "" {
			fmt.Fprintf(&b, "- **Mode:** `%s`\n", s.Mode)
		}
		if s.BaseURL != "" {
			fmt.Fprintf(&b, "- **Base URL:** `%s`\n", s.BaseURL)
		}
		if s.StartedAt != "" || s.EndedAt != "" {
			fmt.Fprintf(&b, "- **Window (UTC):** `%s` -> `%s`\n", s.StartedAt, s.EndedAt)
		}
		fmt.Fprintf(&b, "- **Duration / Throughput:** `%.2fs` · `%.2f RPS` · `%d` total requests\n", s.DurationSec, s.RPS, s.Status.Total)
		fmt.Fprintf(&b, "- **Outcomes:** 2xx=`%d` · 3xx=`%d` · 4xx=`%d` · 429=`%d` (unexpected=`%d`, `%.3f%%`) · 5xx=`%d` · err=`%d` · app_err=`%d` · expect_mismatch=`%d`\n",
			s.Status.Status2xx, s.Status.Status3xx, s.Status.Status4xx,
			s.Status.Status429, s.Status.Unexpected429, s.Unexpected429Pct,
			s.Status.Status5xx, s.Status.Errors, s.Status.AppErrors, s.Status.ExpectMismatch)
		if r.HasSummary || s.SessionsOffered > 0 || s.SessionsAdmitted > 0 || s.RequestsDispatched > 0 ||
			s.RequestsCompleted > 0 || s.RequestsCanceled > 0 || s.DroppedBusySessions > 0 || s.DroppedMaxInflight > 0 {
			fmt.Fprintf(&b, "- **Sessions & Requests:** offered=`%d` · admitted=`%d` · started=`%d` · completed=`%d` · dispatched=`%d` · req_completed=`%d` · canceled=`%d` · skipped_busy=`%d` · dropped_busy=`%d` · dropped_max_inflight=`%d`\n",
				s.SessionsOffered, s.SessionsAdmitted, s.SessionsStarted, s.SessionsCompleted,
				s.RequestsDispatched, s.RequestsCompleted, s.RequestsCanceled,
				s.SkippedBusyUsers, s.DroppedBusySessions, s.DroppedMaxInflight)
		}
		if r.HasSummary {
			fmt.Fprintf(&b, "- **Overall Service Latency (ms):** p50=`%.3f` · p95=`%.3f` · p99=`%.3f` · p999=`%.3f` · max=`%.3f` (overflow=`%d`)\n",
				s.Overall.Service.P50MS, s.Overall.Service.P95MS, s.Overall.Service.P99MS,
				s.Overall.Service.P999MS, s.Overall.Service.MaxMS, s.Overall.Service.Overflow)
			fmt.Fprintf(&b, "- **Overall Session Latency (ms):** p50=`%.3f` · p95=`%.3f` · p99=`%.3f` · p999=`%.3f` · max=`%.3f` (overflow=`%d`)\n",
				s.Overall.Session.P50MS, s.Overall.Session.P95MS, s.Overall.Session.P99MS,
				s.Overall.Session.P999MS, s.Overall.Session.MaxMS, s.Overall.Session.Overflow)
			if s.ArrivalLagTotal > 0 {
				fmt.Fprintf(&b, "- **Overall Dispatch Lag (ms):** p50=`%.3f` · p95=`%.3f` · p99=`%.3f` · max=`%.3f` (arrival_total=`%d`, over_1ms=`%d`)\n",
					s.Overall.DispatchLag.P50MS, s.Overall.DispatchLag.P95MS,
					s.Overall.DispatchLag.P99MS, s.Overall.DispatchLag.MaxMS,
					s.ArrivalLagTotal, s.ArrivalLagOver1ms)
			} else {
				fmt.Fprintf(&b, "- **Overall Dispatch Lag (ms):** p50=`%.3f` · p95=`%.3f` · p99=`%.3f` · max=`%.3f`\n",
					s.Overall.DispatchLag.P50MS, s.Overall.DispatchLag.P95MS,
					s.Overall.DispatchLag.P99MS, s.Overall.DispatchLag.MaxMS)
			}
			fmt.Fprintf(&b, "- **Overall Think Lag (ms):** count=`%d` · p50=`%.3f` · p95=`%.3f` · p99=`%.3f` · max=`%.3f`\n",
				s.ThinkLag.Count, s.ThinkLag.P50MS, s.ThinkLag.P95MS, s.ThinkLag.P99MS, s.ThinkLag.MaxMS)
		}
	}

	if len(r.Warnings) > 0 {
		b.WriteString("\n> [!WARNING]\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "> - %s\n", w)
		}
	}

	// 2. Per-route Latency Table
	b.WriteString("\n## Per-Route Latency\n\n")
	if len(r.Routes) == 0 {
		b.WriteString("_No per-route metrics recorded._\n")
	} else {
		b.WriteString("| Route | Reqs | 2xx | 3xx | 4xx | 429 | 5xx | Err | Svc p50 (ms) | Svc p95 (ms) | Svc p99 (ms) | Svc p999 (ms) | Svc max (ms) | Sess p99 (ms) | DispatchLag p99 (ms) |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, row := range r.Routes {
			if r.HasSummary {
				fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %d | %d | %d | %d | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f |\n",
					row.Route, row.Status.Total,
					row.Status.Status2xx, row.Status.Status3xx, row.Status.Status4xx,
					row.Status.Status429, row.Status.Status5xx, row.Status.Errors,
					row.Service.P50MS, row.Service.P95MS, row.Service.P99MS,
					row.Service.P999MS, row.Service.MaxMS, row.Session.P99MS, row.DispatchLagP99)
			} else {
				fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %d | %d | %d | %d | n/a | n/a | n/a | n/a | %.3f | n/a | n/a |\n",
					row.Route, row.Status.Total,
					row.Status.Status2xx, row.Status.Status3xx, row.Status.Status4xx,
					row.Status.Status429, row.Status.Status5xx, row.Status.Errors,
					row.Service.MaxMS)
			}
		}
	}

	// 3. Telemetry Summary
	b.WriteString("\n## Server Telemetry Summary\n\n")
	if !r.TelemetryPresent || r.Telemetry == nil {
		b.WriteString("_No server telemetry loaded (telemetry.jsonl omitted, missing, empty, or zero overlap with run UTC window)._\n")
	} else {
		t := r.Telemetry
		baselineSuffix := ""
		if t.BaselineIncluded {
			baselineSuffix = "; +1 pre-run baseline used only for deltas"
		}
		fmt.Fprintf(&b, "- **Samples:** `%d` in-window of `%d` total in file (`%d` admin OK, `%d` admin errors, `%d` OS errors%s)\n",
			t.InWindow, t.TotalInFile, t.AdminSampleCount, t.AdminErrorCount, t.OSErrorCount, baselineSuffix)
		if !t.FirstTS.IsZero() {
			fmt.Fprintf(&b, "- **Telemetry Window (UTC):** `%s` -> `%s`\n",
				t.FirstTS.Format(time.RFC3339), t.LastTS.Format(time.RFC3339))
		}
		fmt.Fprintf(&b, "- **Max Admin Poll Duration:** `%.2f ms`\n\n", t.MaxPollDurMS)

		b.WriteString("### Memory & Runtime\n\n")
		b.WriteString("| Metric | Peak | Median |\n|---|---:|---:|\n")
		fmt.Fprintf(&b, "| `RssAnon` (MiB) | %s | %s |\n", fmtOptFloat(t.HasRSSAnon, t.PeakRSSAnonMiB, "%.2f"), fmtOptFloat(t.HasRSSAnon, t.MedianRSSAnonMiB, "%.2f"))
		fmt.Fprintf(&b, "| `PSS` (MiB) | %s | %s |\n", fmtOptFloat(t.HasPSS, t.PeakPSSMiB, "%.2f"), fmtOptFloat(t.HasPSS, t.MedianPSSMiB, "%.2f"))
		fmt.Fprintf(&b, "| `gc_heap_live_bytes` (MiB) | %.2f | %.2f |\n", t.PeakGCHeapLiveMiB, t.MedianGCHeapLiveMiB)
		fmt.Fprintf(&b, "| `gc_heap_objects` | %d | %.0f |\n", t.PeakGCHeapObjects, t.MedianGCHeapObjects)
		fmt.Fprintf(&b, "| `goroutines` | %d | %.0f |\n", t.PeakGoroutines, t.MedianGoroutines)
		fmt.Fprintf(&b, "| `fd_count` | %s | %s |\n", fmtOptInt(t.HasFDCount, t.PeakFDCount), fmtOptFloat(t.HasFDCount, t.MedianFDCount, "%.0f"))

		b.WriteString("\n### Store Rates, WAL & Contention\n\n")
		b.WriteString("| Metric | Value |\n|---|---:|\n")
		fmt.Fprintf(&b, "| Peak `users` / `resident_users` / `dirty_users` | `%d` / `%d` / `%d` |\n", t.PeakUsers, t.PeakResidentUsers, t.PeakDirtyUsers)
		fmt.Fprintf(&b, "| Peak `wal_bytes` (MiB) | %.2f |\n", t.PeakWALBytesMiB)
		fmt.Fprintf(&b, "| Peak `hydrations/s` | %.2f |\n", t.PeakHydrationsPerSec)
		fmt.Fprintf(&b, "| Peak `clean_evictions/s` | %.2f |\n", t.PeakCleanEvictionsPerSec)
		fmt.Fprintf(&b, "| Peak `dirty_evictions/s` | %.2f |\n", t.PeakDirtyEvictionsPerSec)
		fmt.Fprintf(&b, "| Peak `wal_syncs/s` | %.2f |\n", t.PeakWALSyncsPerSec)
		switch {
		case t.WALSyncMSFromCounters:
			fmt.Fprintf(&b, "| Weighted avg `wal_sync_ms` | %.3f ms (ΣΔns/ΣΔsyncs, %d syncs) |\n", t.WeightedAvgWALSyncMS, t.DeltaWALSyncs)
		case t.WeightedAvgWALSyncMS > 0:
			fmt.Fprintf(&b, "| Avg `wal_sync_ms` | %.3f ms (unweighted mean (fallback)) |\n", t.WeightedAvgWALSyncMS)
		default:
			b.WriteString("| Avg `wal_sync_ms` | unavailable |\n")
		}
		fmt.Fprintf(&b, "| Peak `gc_cycles/min` | %.2f |\n", t.PeakGCCyclesPerMin)
		fmt.Fprintf(&b, "| Total `Δmutex_wait_total_seconds` | %.6f s |\n", t.TotalDeltaMutexWaitSec)
		fmt.Fprintf(&b, "| Max `gc_pauses_total` / `sched_latency` p99 / max | %.3f ms / %.3f ms / %.3f ms |\n", t.MaxGCPauseMS, t.MaxSchedP99MS, t.MaxSchedMaxMS)
		fmt.Fprintf(&b, "| Peak `active_import_users` / max `background_errors` | `%d` / `%d` |\n", t.PeakActiveImports, t.BackgroundErrors)

		b.WriteString("\n### Disk & Host\n\n")
		b.WriteString("| Metric | Value |\n|---|---:|\n")
		if t.HasDiskStats {
			fmt.Fprintf(&b, "| Block device | `%s` |\n", t.DiskDevice)
			fmt.Fprintf(&b, "| Peak `r_await_ms` / `w_await_ms` | %.3f / %.3f |\n", t.PeakRAwaitMS, t.PeakWAwaitMS)
			fmt.Fprintf(&b, "| Peak `read_mb_s` / `write_mb_s` | %.2f / %.2f |\n", t.PeakReadMBS, t.PeakWriteMBS)
			if t.DiskDeviceErr != "" {
				fmt.Fprintf(&b, "| Disk device error | %s |\n", t.DiskDeviceErr)
			}
		} else {
			reason := "no block device detected"
			if t.DiskDeviceErr != "" {
				reason = t.DiskDeviceErr
			}
			fmt.Fprintf(&b, "| Block device | unavailable (%s) |\n", reason)
			b.WriteString("| Peak `r_await_ms` / `w_await_ms` | unavailable |\n")
			b.WriteString("| Peak `read_mb_s` / `write_mb_s` | unavailable |\n")
		}
		fmt.Fprintf(&b, "| Peak `host_steal_pct` | %.2f%% |\n", t.PeakHostStealPct)
		fmt.Fprintf(&b, "| Min `disk_free_pct` | %s |\n", fmtOptFloat(t.HasDiskFreePct, t.MinDiskFreePct, "%.2f%%"))
		fmt.Fprintf(&b, "| Max `poll_duration_ms` | %.2f ms |\n", t.MaxPollDurMS)

		b.WriteString("\n### Background Operations Impact\n\n")
		fmt.Fprintf(&b, "- `compacting` observed: `%t` (%d samples)\n", t.CompactingObserved, t.CompactingSamples)
		fmt.Fprintf(&b, "- `search_repacking` observed: `%t` (%d samples)\n", t.SearchRepackingObserved, t.SearchRepackingSamples)
		if r.JoinedIntervals > 0 {
			b.WriteString("\n| Window | Intervals | Excluded Idle | Requests | Mean Svc p99 (ms) | Median Svc p99 (ms) | Max Svc p99 (ms) | Mean Sess p99 (ms) | Median Sess p99 (ms) | Max Sess p99 (ms) |\n")
			b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			writeWindowRow(&b, "During `compacting`", t.DuringCompacting)
			writeWindowRow(&b, "Outside `compacting`", t.OutsideCompacting)
			writeWindowRow(&b, "During `search_repacking`", t.DuringRepacking)
			writeWindowRow(&b, "Outside `search_repacking`", t.OutsideRepacking)
		}

		b.WriteString("\n### Captured Flight Traces\n\n")
		if len(t.FlightTraces) == 0 {
			b.WriteString("_No `flight-*.trace` files captured during this run._\n")
		} else {
			for _, ft := range t.FlightTraces {
				reason := ft.Reason
				if reason == "" {
					reason = "unspecified"
				}
				fmt.Fprintf(&b, "- `%s` (`%s`, reason: `%s`)\n", ft.Path, ft.Timestamp.Format(time.RFC3339), reason)
			}
		}
	}

	// 4. Time-series Aligned Highlights
	b.WriteString("\n## Worst p99 Intervals (Time-Series Aligned)\n\n")
	if len(r.Highlights) == 0 {
		b.WriteString("_No interval snapshots recorded._\n")
	} else {
		b.WriteString("| Timestamp (UTC) | Elapsed (s) | RPS | Reqs | Svc p99 (ms) | Sess p99 (ms) | Max (ms) | 5xx | Err | Align | RssAnon (MiB) | Res Users | wal_syncs/s | avg_wal_sync_ms | Compacting | Repacking | Steal % |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---|---:|\n")
		for _, h := range r.Highlights {
			if h.Aligned {
				fmt.Fprintf(&b, "| `%s` | %.1f | %.1f | %d | %.3f | %.3f | %.3f | %d | %d | %.0fms | %.1f | %d | %.1f | %.3f | %t | %t | %.2f |\n",
					h.TS, h.ElapsedSec, h.RPS, h.Reqs, h.P99MS, h.SessionP99MS, h.MaxMS,
					h.Status5xx, h.Errors, h.AlignDeltaMS, h.RSSAnonMiB,
					h.ResidentUsers, h.WALSyncsPerSec, h.AvgWALSyncMS,
					h.Compacting, h.Repacking, h.HostStealPct)
			} else {
				fmt.Fprintf(&b, "| `%s` | %.1f | %.1f | %d | %.3f | %.3f | %.3f | %d | %d | n/a | n/a | n/a | n/a | n/a | n/a | n/a | n/a |\n",
					h.TS, h.ElapsedSec, h.RPS, h.Reqs, h.P99MS, h.SessionP99MS, h.MaxMS,
					h.Status5xx, h.Errors)
			}
		}
	}

	// 5. Optional WAL Bench Table
	if r.WALBench != nil && len(r.WALBench.Scenarios) > 0 {
		b.WriteString("\n")
		b.WriteString(r.WALBench.FormatMarkdown())
		if !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	}

	// 6. Evidence-Based Tuning Recommendations
	b.WriteString("\n## Evidence-Based Tuning Recommendations\n\n")
	b.WriteString("> Basis tags: `measured` = derived from observed run metrics/telemetry; `heuristic` = adjusted from partial signal; `baseline` = default production baseline (not directly measured in this run).\n\n")

	sectionOrder := []string{
		"hashbooks.service",
		"Caddyfile",
		"/etc/sysctl.d/99-hashbooks.conf",
	}
	for _, sec := range sectionOrder {
		fmt.Fprintf(&b, "### `%s`\n\n", sec)
		b.WriteString("| Parameter | Recommended Value | Basis | Rationale |\n")
		b.WriteString("|---|---|---|---|\n")
		for _, rec := range r.Recommendations {
			if rec.Section != sec {
				continue
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s |\n", rec.Param, rec.Value, rec.Basis, rec.Reason)
		}
		b.WriteByte('\n')
	}

	return b.String()
}

func writeWindowRow(b *strings.Builder, label string, w WindowLatencyStats) {
	if w.Intervals == 0 {
		fmt.Fprintf(b, "| %s | 0 | %d | 0 | n/a | n/a | n/a | n/a | n/a | n/a |\n", label, w.ExcludedIdleIntervals)
		return
	}
	fmt.Fprintf(b, "| %s | %d | %d | %d | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f |\n",
		label, w.Intervals, w.ExcludedIdleIntervals, w.Requests,
		w.MeanP99MS, w.MedianP99MS, w.MaxP99MS,
		w.MeanSessionP99MS, w.MedianSessionP99MS, w.MaxSessionP99MS)
}

func fmtOptFloat(ok bool, val float64, format string) string {
	if !ok {
		return "n/a"
	}
	return fmt.Sprintf(format, val)
}

func fmtOptInt(ok bool, val int) string {
	if !ok {
		return "n/a"
	}
	return fmt.Sprintf("%d", val)
}

func validFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func medianFloat64(vals []float64) float64 {
	n := len(vals)
	if n == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	mid := n / 2
	if n%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}
