package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"hashbooks/internal/store"
)

const (
	defaultWatchInterval  = 1 * time.Second
	defaultMinDiskFreePct = 15.0
	defaultFlightCooldown = 60 * time.Second

	metricsFetchTimeout  = 5 * time.Second
	flightFetchTimeout   = 15 * time.Second
	adminDialTimeout     = 2 * time.Second
	maxAdminMetricsBytes = 1 << 20  // 1 MiB safety cap for GET /metrics JSON
	maxFlightReadBytes   = 20 << 20 // 20 MiB cap (server enforces 16 MiB max)
)

// ErrDiskLow is returned by RunWatch when free space on the monitored
// filesystem drops below WatchConfig.MinDiskFreePct.
var ErrDiskLow = errors.New("disk free space below minimum threshold")

// ErrDiskCheckFailed is returned by RunWatch on Linux when free disk space
// cannot be determined (fail closed) and DisableDiskGuard is false.
var ErrDiskCheckFailed = errors.New("disk free space check failed")

// adminHistogramSummary mirrors cmd/hashbooks/admin.go for GET /metrics.
type adminHistogramSummary struct {
	Count      uint64  `json:"count"`
	P50Seconds float64 `json:"p50_seconds"`
	P95Seconds float64 `json:"p95_seconds"`
	P99Seconds float64 `json:"p99_seconds"`
	MaxSeconds float64 `json:"max_seconds"`
}

// adminMetricsResponse mirrors cmd/hashbooks/admin.go for GET /metrics.
type adminMetricsResponse struct {
	Goroutines            int                   `json:"goroutines"`
	GCHeapLiveBytes       uint64                `json:"gc_heap_live_bytes"`
	GCHeapObjects         uint64                `json:"gc_heap_objects"`
	GCCyclesTotal         uint64                `json:"gc_cycles_total"`
	MutexWaitTotalSeconds float64               `json:"mutex_wait_total_seconds"`
	GCPausesTotal         adminHistogramSummary `json:"gc_pauses_total"`
	SchedLatency          adminHistogramSummary `json:"sched_latency"`
	Store                 store.StoreStats      `json:"store"`
}

// ProcMetrics holds OS-level per-process and host CPU telemetry sampled from
// /proc on Linux (zero-valued on non-Linux hosts).
type ProcMetrics struct {
	RSSAnonBytes      int64   `json:"rss_anon_bytes,omitempty"`
	Threads           int     `json:"threads,omitempty"`
	SmapsRSSBytes     int64   `json:"smaps_rss_bytes,omitempty"`
	SmapsPSSBytes     int64   `json:"smaps_pss_bytes,omitempty"`
	PrivateDirtyBytes int64   `json:"private_dirty_bytes,omitempty"`
	SwapBytes         int64   `json:"swap_bytes,omitempty"`
	CPUUserPct        float64 `json:"cpu_user_pct,omitempty"`
	CPUSysPct         float64 `json:"cpu_sys_pct,omitempty"`
	HostStealPct      float64 `json:"host_steal_pct,omitempty"`
	HostIOWaitPct     float64 `json:"host_iowait_pct,omitempty"`
	IOReadMBS         float64 `json:"io_read_mb_s,omitempty"`
	IOWriteMBS        float64 `json:"io_write_mb_s,omitempty"`
	FDCount           int     `json:"fd_count,omitempty"`
}

// DiskMetrics holds block-device I/O rates and average await latencies computed
// from /proc/diskstats on Linux (zero-valued on non-Linux hosts).
type DiskMetrics struct {
	Device    string  `json:"device,omitempty"`
	DeviceErr string  `json:"device_err,omitempty"`
	ReadIOPS  float64 `json:"read_iops,omitempty"`
	WriteIOPS float64 `json:"write_iops,omitempty"`
	ReadMBS   float64 `json:"read_mb_s,omitempty"`
	WriteMBS  float64 `json:"write_mb_s,omitempty"`
	RAwaitMS  float64 `json:"r_await_ms,omitempty"`
	WAwaitMS  float64 `json:"w_await_ms,omitempty"`
}

// TelemetrySample represents a single watch tick written as one JSON line.
type TelemetrySample struct {
	Timestamp      time.Time `json:"ts"`
	MetricsTS      time.Time `json:"metrics_ts,omitzero"` // completion time of GET /metrics used for rate deltas
	PollDurMS      float64   `json:"poll_duration_ms"`
	AdminError     string    `json:"admin_error,omitempty"`
	OSError        string    `json:"os_error,omitempty"`
	DiskFreePct    float64   `json:"disk_free_pct"`
	HasRates       bool      `json:"has_rates"`
	FlightCaptured string    `json:"flight_captured,omitempty"`
	FlightReason   string    `json:"flight_reason,omitempty"`
	FlightError    string    `json:"flight_error,omitempty"`

	Goroutines            int                   `json:"goroutines"`
	GCHeapLiveBytes       uint64                `json:"gc_heap_live_bytes"`
	GCHeapObjects         uint64                `json:"gc_heap_objects"`
	GCCyclesTotal         uint64                `json:"gc_cycles_total"`
	MutexWaitTotalSeconds float64               `json:"mutex_wait_total_seconds"`
	GCPausesTotal         adminHistogramSummary `json:"gc_pauses_total"`
	// SchedLatency is the cumulative lifetime scheduler latency histogram from
	// GET /metrics (since server start), not a per-interval window.
	SchedLatency adminHistogramSummary `json:"sched_latency"`
	Store        store.StoreStats      `json:"store"`

	HydrationsPerSec      float64 `json:"hydrations_per_sec"`
	CleanEvictionsPerSec  float64 `json:"clean_evictions_per_sec"`
	DirtyEvictionsPerSec  float64 `json:"dirty_evictions_per_sec"`
	WALSyncsPerSec        float64 `json:"wal_syncs_per_sec"`
	AvgWALSyncMS          float64 `json:"avg_wal_sync_ms"`
	GCCyclesPerMin        float64 `json:"gc_cycles_per_min"`
	DeltaMutexWaitSeconds float64 `json:"delta_mutex_wait_seconds"`

	Proc ProcMetrics `json:"proc"`
	Disk DiskMetrics `json:"disk"`
}

// WatchConfig configures the hb-load watch telemetry loop.
type WatchConfig struct {
	AdminSock               string
	PID                     int
	DataPath                string
	OutputPath              string
	Interval                time.Duration
	Duration                time.Duration
	MinDiskFreePct          float64 // 0 defaults to 15.0; must be in (0, 100] unless DisableDiskGuard is true
	DisableDiskGuard        bool    // explicit opt-out from low-disk and failed-statfs aborts
	FlightDir               string
	FlightSchedP99Threshold time.Duration
	FlightPollMSThreshold   float64
	FlightCooldown          time.Duration
	FlightOnDiskLow         bool
	FlightTrigger           <-chan struct{}
	Progress                func(string)
}

func normalizeWatchConfig(cfg WatchConfig) (WatchConfig, error) {
	if cfg.PID < 0 {
		return cfg, fmt.Errorf("invalid pid %d", cfg.PID)
	}
	if cfg.Interval <= 0 {
		cfg.Interval = defaultWatchInterval
	}
	if cfg.Duration < 0 {
		return cfg, fmt.Errorf("negative duration %s", cfg.Duration)
	}
	if cfg.DisableDiskGuard {
		cfg.MinDiskFreePct = -1
	} else if cfg.MinDiskFreePct == 0 {
		cfg.MinDiskFreePct = defaultMinDiskFreePct
	} else if cfg.MinDiskFreePct < 0 || cfg.MinDiskFreePct > 100 || math.IsNaN(cfg.MinDiskFreePct) || math.IsInf(cfg.MinDiskFreePct, 0) {
		return cfg, fmt.Errorf("invalid min_disk_free_pct %.2f (must be in (0, 100], or set DisableDiskGuard)", cfg.MinDiskFreePct)
	}
	if cfg.FlightCooldown <= 0 {
		cfg.FlightCooldown = defaultFlightCooldown
	}
	if cfg.FlightDir == "" {
		if cfg.OutputPath != "" {
			cfg.FlightDir = filepath.Dir(cfg.OutputPath)
		} else {
			cfg.FlightDir = "."
		}
	}
	if cfg.DataPath == "" {
		cfg.DataPath = "."
	}
	return cfg, nil
}

func newAdminHTTPClient(adminSock string, timeout time.Duration) (*http.Client, *http.Transport) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = adminDialTimeout
			return d.DialContext(ctx, "unix", adminSock)
		},
		MaxIdleConns:        2,
		MaxIdleConnsPerHost: 2,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, tr
}

// FetchMetrics fetches a single GET /metrics snapshot from adminSock with a 5s
// timeout and returns the decoded response alongside the poll duration in ms.
func FetchMetrics(ctx context.Context, adminSock string) (adminMetricsResponse, float64, error) {
	if adminSock == "" {
		return adminMetricsResponse{}, 0, errors.New("admin socket path is empty")
	}
	client, tr := newAdminHTTPClient(adminSock, metricsFetchTimeout)
	defer tr.CloseIdleConnections()
	return fetchMetricsWithClient(ctx, client)
}

func fetchMetricsWithClient(ctx context.Context, client *http.Client) (adminMetricsResponse, float64, error) {
	start := time.Now()
	elapsedMS := func() float64 {
		return float64(time.Since(start)) / float64(time.Millisecond)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/metrics", nil)
	if err != nil {
		return adminMetricsResponse{}, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return adminMetricsResponse{}, elapsedMS(), err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAdminMetricsBytes+1))
	if err != nil {
		return adminMetricsResponse{}, elapsedMS(), err
	}
	if len(body) > maxAdminMetricsBytes {
		return adminMetricsResponse{}, elapsedMS(), fmt.Errorf("admin /metrics response exceeded %d bytes", maxAdminMetricsBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return adminMetricsResponse{}, elapsedMS(), fmt.Errorf("admin /metrics returned HTTP %d", resp.StatusCode)
	}
	var out adminMetricsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return adminMetricsResponse{}, elapsedMS(), fmt.Errorf("decode admin /metrics: %w", err)
	}
	return out, elapsedMS(), nil
}

// FetchFlight downloads GET /debug/flight from adminSock with a 15s timeout and
// atomically writes it to flight-<utc-compact>.trace inside outDir, returning
// the full path of the written trace file.
func FetchFlight(ctx context.Context, adminSock, outDir string) (string, error) {
	if adminSock == "" {
		return "", errors.New("admin socket path is empty")
	}
	if outDir == "" {
		outDir = "."
	}
	client, tr := newAdminHTTPClient(adminSock, flightFetchTimeout)
	defer tr.CloseIdleConnections()
	return fetchFlightWithClient(ctx, client, outDir)
}

func fetchFlightWithClient(ctx context.Context, client *http.Client, outDir string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/debug/flight", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		return "", fmt.Errorf("admin /debug/flight returned HTTP %d", resp.StatusCode)
	}

	if err := os.MkdirAll(outDir, 0755); err != nil {
		return "", fmt.Errorf("create flight dir %q: %w", outDir, err)
	}
	tmp, err := os.CreateTemp(outDir, ".flight-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp flight file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxFlightReadBytes+1))
	if err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("read flight trace: %w", err)
	}
	if n > maxFlightReadBytes {
		_ = tmp.Close()
		return "", fmt.Errorf("flight trace exceeded %d bytes cap", maxFlightReadBytes)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod flight trace: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync flight trace: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close flight trace: %w", err)
	}

	now := time.Now().UTC()
	finalPath := filepath.Join(outDir, fmt.Sprintf("flight-%s.trace", now.Format("20060102T150405Z")))
	if _, statErr := os.Lstat(finalPath); statErr == nil {
		finalPath = filepath.Join(outDir, fmt.Sprintf("flight-%s.trace", now.Format("20060102T150405.000000000Z")))
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return "", fmt.Errorf("rename flight trace to %q: %w", finalPath, err)
	}
	cleanup = false
	return finalPath, nil
}

// deltaWALPair computes paired WAL sync count and total duration deltas.
// If either counter regresses (e.g. server restart or counter reset), both
// deltas are returned as 0 with valid == false.
func deltaWALPair(prevCount, prevNS, curCount, curNS uint64) (dCount, dNS uint64, valid bool) {
	if curCount < prevCount || curNS < prevNS {
		return 0, 0, false
	}
	return curCount - prevCount, curNS - prevNS, true
}

// applyAdminSample populates admin fields on s and computes counter deltas when
// prev is non-nil and dtSec > 0.
func applyAdminSample(s *TelemetrySample, cur adminMetricsResponse, prev *adminMetricsResponse, dtSec float64) {
	s.Goroutines = cur.Goroutines
	s.GCHeapLiveBytes = cur.GCHeapLiveBytes
	s.GCHeapObjects = cur.GCHeapObjects
	s.GCCyclesTotal = cur.GCCyclesTotal
	s.MutexWaitTotalSeconds = cur.MutexWaitTotalSeconds
	s.GCPausesTotal = cur.GCPausesTotal
	s.SchedLatency = cur.SchedLatency
	s.Store = cur.Store

	if prev == nil || dtSec <= 0 {
		return
	}
	s.HasRates = true
	s.HydrationsPerSec = float64(deltaU64(cur.Store.HydrationsTotal, prev.Store.HydrationsTotal)) / dtSec
	s.CleanEvictionsPerSec = float64(deltaU64(cur.Store.CleanEvictionsTotal, prev.Store.CleanEvictionsTotal)) / dtSec
	s.DirtyEvictionsPerSec = float64(deltaU64(cur.Store.DirtyEvictionsTotal, prev.Store.DirtyEvictionsTotal)) / dtSec

	if dSyncs, dSyncNS, ok := deltaWALPair(prev.Store.WALSyncsTotal, prev.Store.WALSyncNsTotal, cur.Store.WALSyncsTotal, cur.Store.WALSyncNsTotal); ok {
		s.WALSyncsPerSec = float64(dSyncs) / dtSec
		if dSyncs > 0 {
			s.AvgWALSyncMS = float64(dSyncNS) / float64(dSyncs) / 1e6
		}
	}
	s.GCCyclesPerMin = float64(deltaU64(cur.GCCyclesTotal, prev.GCCyclesTotal)) / dtSec * 60.0

	if !math.IsNaN(cur.MutexWaitTotalSeconds) && !math.IsInf(cur.MutexWaitTotalSeconds, 0) &&
		!math.IsNaN(prev.MutexWaitTotalSeconds) && !math.IsInf(prev.MutexWaitTotalSeconds, 0) &&
		cur.MutexWaitTotalSeconds >= prev.MutexWaitTotalSeconds {
		s.DeltaMutexWaitSeconds = cur.MutexWaitTotalSeconds - prev.MutexWaitTotalSeconds
	}
}

func emitWatchProgress(cfg WatchConfig, msg string) {
	if cfg.Progress != nil {
		cfg.Progress(msg)
	}
}

// RunWatch polls admin.sock and OS /proc telemetry at cfg.Interval, writing one
// flushed JSON line per tick to cfg.OutputPath (or stdout if empty).
func RunWatch(ctx context.Context, cfg WatchConfig) error {
	var err error
	cfg, err = normalizeWatchConfig(cfg)
	if err != nil {
		return err
	}

	var outFile *os.File
	var outW io.Writer = os.Stdout
	if cfg.OutputPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.OutputPath), 0755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
		outFile, err = os.OpenFile(cfg.OutputPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return fmt.Errorf("open output %q: %w", cfg.OutputPath, err)
		}
		defer func() { _ = outFile.Close() }()
		outW = outFile
	}
	bw := bufio.NewWriterSize(outW, 64<<10)

	var metricsClient, flightClient *http.Client
	var metricsTr, flightTr *http.Transport
	if cfg.AdminSock != "" {
		metricsClient, metricsTr = newAdminHTTPClient(cfg.AdminSock, metricsFetchTimeout)
		defer metricsTr.CloseIdleConnections()
		flightClient, flightTr = newAdminHTTPClient(cfg.AdminSock, flightFetchTimeout)
		defer flightTr.CloseIdleConnections()
	}

	watchCtx := ctx
	var cancel context.CancelFunc
	if cfg.Duration > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, cfg.Duration)
		defer cancel()
	}

	sigCh, stopSig := notifyFlightSignal()
	defer stopSig()
	flightTrigger := cfg.FlightTrigger

	sampler := newOSSampler(cfg.PID, cfg.DataPath)

	var prevAdmin *adminMetricsResponse
	var prevAdminAt time.Time
	var prevTickAt time.Time
	var lastFlightAt time.Time
	var lastFlightSchedCount uint64
	var schedFlightTriggered bool
	pendingManualFlight := false

	type flightResult struct {
		reason string
		path   string
		err    error
	}
	var flightInFlight atomic.Bool
	var flightWG sync.WaitGroup
	flightResultCh := make(chan flightResult, 4)
	flightCtx, cancelFlight := context.WithCancel(watchCtx)

	writeSample := func(s *TelemetrySample) error {
		raw, mErr := json.Marshal(s)
		if mErr != nil {
			return fmt.Errorf("marshal telemetry sample: %w", mErr)
		}
		if _, wErr := bw.Write(raw); wErr != nil {
			return fmt.Errorf("write telemetry sample: %w", wErr)
		}
		if wErr := bw.WriteByte('\n'); wErr != nil {
			return fmt.Errorf("write telemetry newline: %w", wErr)
		}
		if fErr := bw.Flush(); fErr != nil {
			return fmt.Errorf("flush telemetry sample: %w", fErr)
		}
		return nil
	}

	drainFlightResults := func(s *TelemetrySample) {
		for {
			select {
			case res := <-flightResultCh:
				if s != nil {
					if s.FlightReason == "" {
						s.FlightReason = res.reason
					}
					if res.err != nil {
						s.FlightError = res.err.Error()
					} else {
						s.FlightCaptured = filepath.Base(res.path)
					}
				}
				if res.err != nil {
					emitWatchProgress(cfg, fmt.Sprintf("flight capture failed (%s): %v", res.reason, res.err))
				} else {
					emitWatchProgress(cfg, fmt.Sprintf("flight captured (%s): %s", res.reason, res.path))
				}
			default:
				return
			}
		}
	}

	waitForFlight := func(cancelFirst bool, s *TelemetrySample) {
		if cancelFirst {
			cancelFlight()
		}
		done := make(chan struct{})
		go func() {
			flightWG.Wait()
			close(done)
		}()
		timer := time.NewTimer(flightFetchTimeout)
		defer timer.Stop()
		select {
		case <-done:
			drainFlightResults(s)
		case <-timer.C:
			emitWatchProgress(cfg, fmt.Sprintf("flight capture wait timed out after %s", flightFetchTimeout))
		}
	}
	defer waitForFlight(true, nil)

	drainTriggers := func() {
		if flightTrigger != nil {
			select {
			case _, ok := <-flightTrigger:
				if !ok {
					flightTrigger = nil
				} else {
					pendingManualFlight = true
				}
			default:
			}
		}
		if sigCh != nil {
			select {
			case _, ok := <-sigCh:
				if !ok {
					sigCh = nil
				} else {
					pendingManualFlight = true
				}
			default:
			}
		}
	}

	startFlightCapture := func(s *TelemetrySample, reason string) bool {
		if flightClient == nil {
			return false
		}
		if !flightInFlight.CompareAndSwap(false, true) {
			emitWatchProgress(cfg, fmt.Sprintf("flight capture skipped (%s): capture already in progress", reason))
			return false
		}
		lastFlightAt = time.Now()
		s.FlightReason = reason
		flightWG.Add(1)
		go func() {
			defer flightWG.Done()
			defer flightInFlight.Store(false)
			fCtx, fCancel := context.WithTimeout(flightCtx, flightFetchTimeout)
			defer fCancel()
			path, fErr := fetchFlightWithClient(fCtx, flightClient, cfg.FlightDir)
			select {
			case flightResultCh <- flightResult{
				reason: reason,
				path:   path,
				err:    fErr,
			}:
			default:
			}
		}()
		return true
	}

	runTick := func() error {
		now := time.Now()
		intervalSec := cfg.Interval.Seconds()
		if !prevTickAt.IsZero() {
			if dt := now.Sub(prevTickAt).Seconds(); dt > 0 {
				intervalSec = dt
			}
		}
		prevTickAt = now

		sample := TelemetrySample{
			Timestamp:   now.UTC(),
			DiskFreePct: -1,
		}
		drainFlightResults(&sample)

		if metricsClient != nil {
			m, pollMS, mErr := fetchMetricsWithClient(watchCtx, metricsClient)
			metricsDoneAt := time.Now()
			sample.PollDurMS = pollMS
			if mErr != nil {
				sample.AdminError = mErr.Error()
			} else {
				sample.MetricsTS = metricsDoneAt.UTC()
				var dtSec float64
				if prevAdmin != nil {
					dtSec = metricsDoneAt.Sub(prevAdminAt).Seconds()
				}
				applyAdminSample(&sample, m, prevAdmin, dtSec)
				mc := m
				prevAdmin = &mc
				prevAdminAt = metricsDoneAt
			}
		}

		proc, disk, diskFreePct, osErr := sampler.sample(intervalSec)
		sample.Proc = proc
		sample.Disk = disk
		sample.DiskFreePct = diskFreePct
		if osErr != nil {
			sample.OSError = osErr.Error()
		}

		if !cfg.DisableDiskGuard && cfg.MinDiskFreePct > 0 {
			diskCheckInvalid := sample.DiskFreePct < 0 || math.IsNaN(sample.DiskFreePct) || math.IsInf(sample.DiskFreePct, 0)
			if diskCheckInvalid && runtime.GOOS == "linux" {
				wErr := writeSample(&sample)
				msg := fmt.Sprintf("ABORT: disk free space check failed at %s and / (disk_free_pct=%v)", cfg.DataPath, sample.DiskFreePct)
				emitWatchProgress(cfg, msg)
				_, _ = fmt.Fprintln(os.Stderr, msg)
				baseErr := fmt.Errorf("%w: %s", ErrDiskCheckFailed, msg)
				if osErr != nil {
					baseErr = errors.Join(baseErr, osErr)
				}
				if wErr != nil {
					return errors.Join(baseErr, wErr)
				}
				return baseErr
			}

			diskLow := !diskCheckInvalid && sample.DiskFreePct < cfg.MinDiskFreePct
			if diskLow {
				if cfg.FlightOnDiskLow && flightClient != nil {
					if startFlightCapture(&sample, "disk_low") {
						waitForFlight(false, &sample)
					}
				}
				wErr := writeSample(&sample)
				msg := fmt.Sprintf("ABORT: disk free %.2f%% < %.2f%% at %s (or /)", sample.DiskFreePct, cfg.MinDiskFreePct, cfg.DataPath)
				emitWatchProgress(cfg, msg)
				_, _ = fmt.Fprintln(os.Stderr, msg)
				if wErr != nil {
					return errors.Join(fmt.Errorf("%w: %s", ErrDiskLow, msg), wErr)
				}
				return fmt.Errorf("%w: %s", ErrDiskLow, msg)
			}
		}

		drainTriggers()
		if pendingManualFlight {
			pendingManualFlight = false
			startFlightCapture(&sample, "manual")
		} else if flightClient != nil && sample.AdminError == "" {
			if cfg.FlightSchedP99Threshold > 0 {
				if sample.SchedLatency.Count < lastFlightSchedCount {
					schedFlightTriggered = false
					lastFlightSchedCount = 0
				}
				if sample.SchedLatency.P99Seconds <= cfg.FlightSchedP99Threshold.Seconds() {
					schedFlightTriggered = false
				}
			}
			cooldownOK := lastFlightAt.IsZero() || time.Since(lastFlightAt) >= cfg.FlightCooldown
			if cooldownOK {
				switch {
				case cfg.FlightSchedP99Threshold > 0 &&
					!schedFlightTriggered &&
					sample.SchedLatency.P99Seconds > cfg.FlightSchedP99Threshold.Seconds() &&
					sample.SchedLatency.Count > lastFlightSchedCount:
					if startFlightCapture(&sample, fmt.Sprintf("sched_p99=%.6fs", sample.SchedLatency.P99Seconds)) {
						schedFlightTriggered = true
						lastFlightSchedCount = sample.SchedLatency.Count
					}
				case cfg.FlightPollMSThreshold > 0 && sample.PollDurMS > cfg.FlightPollMSThreshold:
					startFlightCapture(&sample, fmt.Sprintf("poll_ms=%.2f", sample.PollDurMS))
				}
			}
		}

		return writeSample(&sample)
	}

	// Capture an immediate initial sample before waiting for the first ticker edge.
	if err := runTick(); err != nil {
		return err
	}

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-watchCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		case _, ok := <-flightTrigger:
			if !ok {
				flightTrigger = nil
			} else {
				pendingManualFlight = true
			}
		case _, ok := <-sigCh:
			if !ok {
				sigCh = nil
			} else {
				pendingManualFlight = true
			}
		case <-ticker.C:
			if err := runTick(); err != nil {
				return err
			}
		}
	}
}
