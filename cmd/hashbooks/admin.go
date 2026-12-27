package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/trace"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"hashbooks/internal/store"
)

const (
	defaultCompactInterval        = 6 * time.Hour
	defaultCompactWALSize         = "64MiB"
	defaultCompactPoll            = 30 * time.Second
	maxAdminBodyBytes             = 8 << 10
	defaultFlightRecorderMinAge   = 10 * time.Second
	defaultFlightRecorderMaxBytes = 4 << 20
	maxFlightSnapshotBytes        = defaultFlightRecorderMaxBytes * 4
	maxConcurrentFlightReqs       = 2

	maxPprofSeconds          = 30
	defaultProfileSeconds    = 30
	defaultTraceSeconds      = 1
	pprofExtraWriteDeadline  = 10 * time.Second
	pprofStaticWriteDeadline = 15 * time.Second
	metricsWriteDeadline     = 5 * time.Second
	flightWriteDeadline      = 15 * time.Second
	adminReadDeadline        = 5 * time.Second
	adminRejectReadDeadline  = 100 * time.Millisecond
	adminForceCloseGrace     = 1 * time.Second
)

var errFlightSnapshotTooLarge = errors.New("flight recorder snapshot exceeds maximum size")

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		return 0, errFlightSnapshotTooLarge
	}
	return b.buf.Write(p)
}

type adminBackupRequest struct {
	DataDir string `json:"data_dir"`
	Out     string `json:"out"`
}

type adminBackupResponse struct {
	Out string `json:"out"`
}

type adminCompactRequest struct {
	DataDir string `json:"data_dir"`
}

type adminCompactResponse struct {
	LSN            uint64 `json:"lsn"`
	WALBytesBefore int64  `json:"wal_bytes_before"`
	WALBytesAfter  int64  `json:"wal_bytes_after"`
}

type adminErrorResponse struct {
	Error string `json:"error"`
}

type adminHistogramSummary struct {
	Count      uint64  `json:"count"`
	P50Seconds float64 `json:"p50_seconds"`
	P95Seconds float64 `json:"p95_seconds"`
	P99Seconds float64 `json:"p99_seconds"`
	// MaxSeconds is the upper bucket-bound estimate from runtime/metrics
	// (or the finite lower bound when the highest populated bucket is +Inf),
	// not the exact sample maximum.
	MaxSeconds float64 `json:"max_seconds"`
}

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

type adminServer struct {
	srv        *http.Server
	cancelBase context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once
	closeErr   error

	flightMu  sync.Mutex
	fr        *trace.FlightRecorder
	flightSem chan struct{}

	// Test hook invoked after snapshot capture while flightSem is still held
	// and before writing the HTTP response body.
	onFlightBeforeWrite func()
	// Test hook invoked at the start of Close before Shutdown.
	onCloseStart func()
	// Test hook invoked inside the Close stop goroutine before FlightRecorder.Stop.
	onFlightStop func()
}

func resolveAdminSock(dataDir, raw string) string {
	s := strings.TrimSpace(raw)
	if strings.EqualFold(s, "none") {
		return ""
	}
	if s != "" {
		return s
	}
	return filepath.Join(dataDir, "admin.sock")
}

func startAdminServer(sockPath, dataDir string, st *store.Store, logger *slog.Logger) (*adminServer, error) {
	if sockPath == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0700); err != nil {
		return nil, fmt.Errorf("create admin socket directory: %w", err)
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("admin socket path %q exists and is not a socket", sockPath)
		}
		if conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("admin socket %q is already in use", sockPath)
		} else if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return nil, fmt.Errorf("probe admin socket %q: %w", sockPath, dialErr)
		}
		if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("remove stale admin socket %q: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat admin socket %q: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen on admin socket %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod admin socket %q: %w", sockPath, err)
	}

	var fr *trace.FlightRecorder
	candidateFR := trace.NewFlightRecorder(trace.FlightRecorderConfig{
		MinAge:   defaultFlightRecorderMinAge,
		MaxBytes: defaultFlightRecorderMaxBytes,
	})
	if err := candidateFR.Start(); err != nil {
		logger.Warn("flight recorder disabled", "err", err)
	} else {
		fr = candidateFR
	}

	baseCtx, cancelBase := context.WithCancel(context.Background())
	mux := http.NewServeMux()
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	adminSrv := &adminServer{
		srv:        srv,
		cancelBase: cancelBase,
		done:       make(chan struct{}),
		fr:         fr,
		flightSem:  make(chan struct{}, maxConcurrentFlightReqs),
	}

	mux.HandleFunc("/backup", func(w http.ResponseWriter, r *http.Request) {
		setReadDeadline(w, adminReadDeadline)
		if r.Method != http.MethodPost {
			writeAdminJSON(w, http.StatusMethodNotAllowed, adminErrorResponse{Error: "method not allowed"})
			return
		}
		var req adminBackupRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxAdminBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "invalid request body"})
			return
		}
		if status, msg := validateAdminDataDir(req.DataDir, dataDir); status != 0 {
			writeAdminJSON(w, status, adminErrorResponse{Error: msg})
			return
		}
		outDir := strings.TrimSpace(req.Out)
		if outDir == "" || !filepath.IsAbs(outDir) {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "out must be an absolute path"})
			return
		}
		start := time.Now()
		if err := st.Backup(outDir); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, store.ErrInvalid):
				status = http.StatusBadRequest
			case errors.Is(err, store.ErrConflict):
				status = http.StatusConflict
			}
			logger.Error("online backup failed", "out", outDir, "err", err)
			writeAdminJSON(w, status, adminErrorResponse{Error: err.Error()})
			return
		}
		logger.Info("online backup completed", "out", outDir, "duration_ms", time.Since(start).Milliseconds())
		writeAdminJSON(w, http.StatusOK, adminBackupResponse{Out: outDir})
	})

	mux.HandleFunc("/compact", func(w http.ResponseWriter, r *http.Request) {
		setReadDeadline(w, adminReadDeadline)
		if r.Method != http.MethodPost {
			writeAdminJSON(w, http.StatusMethodNotAllowed, adminErrorResponse{Error: "method not allowed"})
			return
		}
		var req adminCompactRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxAdminBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "invalid request body"})
			return
		}
		if status, msg := validateAdminDataDir(req.DataDir, dataDir); status != 0 {
			writeAdminJSON(w, status, adminErrorResponse{Error: msg})
			return
		}
		force := r.URL.Query().Get("force") == "1"
		start := time.Now()
		walBefore := st.WALBytes()
		var err error
		if force {
			err = st.CompactForce()
		} else {
			err = st.Compact()
		}
		if err != nil {
			logger.Error("online compaction failed", "force", force, "err", err)
			writeAdminJSON(w, http.StatusInternalServerError, adminErrorResponse{Error: err.Error()})
			return
		}
		resp := adminCompactResponse{
			LSN:            st.LSN(),
			WALBytesBefore: walBefore,
			WALBytesAfter:  st.WALBytes(),
		}
		logger.Info("online compaction completed",
			"force", force,
			"lsn", resp.LSN,
			"wal_bytes_before", resp.WALBytesBefore,
			"wal_bytes_after", resp.WALBytesAfter,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		writeAdminJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("/metrics", adminGetOnly(metricsWriteDeadline, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeAdminJSON(w, http.StatusOK, collectAdminMetrics(st))
	}))

	// Explicit pprof registration on admin.sock only; main HTTP server never uses DefaultServeMux.
	mux.HandleFunc("/debug/pprof/", adminGetOnly(0, func(w http.ResponseWriter, r *http.Request) {
		if _, hasSeconds := r.URL.Query()["seconds"]; hasSeconds {
			d, err := parsePprofSeconds(r, 0, true)
			if err != nil {
				writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: err.Error()})
				return
			}
			if d <= 0 {
				writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: fmt.Sprintf("seconds must be an integer between 1 and %d", maxPprofSeconds)})
				return
			}
			setWriteDeadline(w, d+pprofExtraWriteDeadline)
		} else {
			setWriteDeadline(w, pprofStaticWriteDeadline)
		}
		pprof.Index(w, r)
	}))
	mux.HandleFunc("/debug/pprof/cmdline", adminGetOnly(pprofStaticWriteDeadline, pprof.Cmdline))
	mux.HandleFunc("/debug/pprof/symbol", adminGetOnly(pprofStaticWriteDeadline, pprof.Symbol))
	mux.HandleFunc("/debug/pprof/profile", adminGetOnly(0, func(w http.ResponseWriter, r *http.Request) {
		d, err := parsePprofSeconds(r, defaultProfileSeconds, true)
		if err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: err.Error()})
			return
		}
		setWriteDeadline(w, d+pprofExtraWriteDeadline)
		pprof.Profile(w, r)
	}))
	mux.HandleFunc("/debug/pprof/trace", adminGetOnly(0, func(w http.ResponseWriter, r *http.Request) {
		d, err := parsePprofSeconds(r, defaultTraceSeconds, false)
		if err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: err.Error()})
			return
		}
		setWriteDeadline(w, d+pprofExtraWriteDeadline)
		pprof.Trace(w, r)
	}))

	mux.HandleFunc("/debug/flight", adminGetOnly(flightWriteDeadline, func(w http.ResponseWriter, r *http.Request) {
		select {
		case adminSrv.flightSem <- struct{}{}:
			defer func() { <-adminSrv.flightSem }()
		default:
			w.Header().Set("Retry-After", "1")
			writeAdminJSON(w, http.StatusTooManyRequests, adminErrorResponse{Error: "too many concurrent flight recorder snapshots"})
			return
		}
		adminSrv.flightMu.Lock()
		activeFR := adminSrv.fr
		if activeFR == nil || !activeFR.Enabled() {
			adminSrv.flightMu.Unlock()
			writeAdminJSON(w, http.StatusServiceUnavailable, adminErrorResponse{Error: "flight recorder unavailable"})
			return
		}
		buf := limitedBuffer{max: maxFlightSnapshotBytes}
		_, err := activeFR.WriteTo(&buf)
		adminSrv.flightMu.Unlock()
		if err != nil {
			logger.Error("flight recorder snapshot failed", "err", err)
			writeAdminJSON(w, http.StatusInternalServerError, adminErrorResponse{Error: err.Error()})
			return
		}
		if hook := adminSrv.onFlightBeforeWrite; hook != nil {
			hook()
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="hashbooks-flight.trace"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(buf.buf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.buf.Bytes())
	}))

	go func() {
		defer close(adminSrv.done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin socket server stopped unexpectedly", "path", sockPath, "err", err)
		}
	}()

	return adminSrv, nil
}

func validateAdminDataDir(reqDataDir, serverDataDir string) (int, string) {
	reqDir := strings.TrimSpace(reqDataDir)
	if reqDir == "" || !filepath.IsAbs(reqDir) {
		return http.StatusBadRequest, "data_dir must be an absolute path"
	}
	serverInfo, err := os.Stat(serverDataDir)
	if err != nil {
		return http.StatusConflict, "admin socket serves a different store directory"
	}
	reqInfo, err := os.Stat(reqDir)
	if err != nil || !os.SameFile(serverInfo, reqInfo) {
		return http.StatusConflict, "admin socket serves a different store directory"
	}
	return 0, ""
}

func adminGetOnly(writeDeadline time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
				setReadDeadline(w, adminRejectReadDeadline)
				w.Header().Set("Connection", "close")
			}
			setWriteDeadline(w, adminReadDeadline)
			w.Header().Set("Allow", http.MethodGet)
			writeAdminJSON(w, http.StatusMethodNotAllowed, adminErrorResponse{Error: "method not allowed"})
			return
		}
		if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			setReadDeadline(w, adminRejectReadDeadline)
			setWriteDeadline(w, adminReadDeadline)
			w.Header().Set("Connection", "close")
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "request body not allowed on GET"})
			return
		}
		// Clear any prior connection read deadline (e.g. from an earlier POST
		// on a keep-alive connection) so net/http's background disconnect reader
		// does not cancel valid long-running bodyless GETs like pprof profiles.
		clearReadDeadline(w)
		if writeDeadline > 0 {
			setWriteDeadline(w, writeDeadline)
		}
		next(w, r)
	}
}

func setReadDeadline(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(d))
}

func clearReadDeadline(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
}

func setWriteDeadline(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(d))
}

func parsePprofSeconds(r *http.Request, defaultSec int, integerOnly bool) (time.Duration, error) {
	vals := r.URL.Query()["seconds"]
	if len(vals) == 0 {
		return time.Duration(defaultSec) * time.Second, nil
	}
	if len(vals) > 1 {
		return 0, errors.New("multiple seconds query parameters are not allowed")
	}
	raw := vals[0]
	if raw == "" {
		return time.Duration(defaultSec) * time.Second, nil
	}
	if integerOnly {
		sec, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || sec < 0 || sec > maxPprofSeconds {
			return 0, fmt.Errorf("seconds must be an integer between 0 and %d", maxPprofSeconds)
		}
		if sec == 0 {
			return time.Duration(defaultSec) * time.Second, nil
		}
		return time.Duration(sec) * time.Second, nil
	}
	sec, err := strconv.ParseFloat(raw, 64)
	if err != nil || !isFiniteFloat64(sec) || sec < 0 || sec > maxPprofSeconds {
		return 0, fmt.Errorf("seconds must be between 0 and %d", maxPprofSeconds)
	}
	if sec == 0 {
		return time.Duration(defaultSec) * time.Second, nil
	}
	return time.Duration(sec * float64(time.Second)), nil
}

func (a *adminServer) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		if hook := a.onCloseStart; hook != nil {
			hook()
		}
		shutdownErr := a.srv.Shutdown(ctx)
		if a.cancelBase != nil {
			a.cancelBase()
		}
		if shutdownErr != nil {
			forceErr := a.srv.Close()
			a.closeErr = errors.Join(shutdownErr, forceErr)
		}
		doneTimer := time.NewTimer(adminForceCloseGrace)
		select {
		case <-a.done:
			doneTimer.Stop()
		case <-doneTimer.C:
		}

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			a.flightMu.Lock()
			if hook := a.onFlightStop; hook != nil {
				hook()
			}
			if a.fr != nil {
				a.fr.Stop()
				a.fr = nil
			}
			a.flightMu.Unlock()
		}()
		if shutdownErr == nil {
			if _, hasDeadline := ctx.Deadline(); hasDeadline && ctx.Err() == nil {
				select {
				case <-stopDone:
				case <-ctx.Done():
					a.closeErr = errors.Join(a.closeErr, fmt.Errorf("flight recorder stop timed out: %w", ctx.Err()))
				}
				return
			}
		}
		stopTimer := time.NewTimer(adminForceCloseGrace)
		select {
		case <-stopDone:
			stopTimer.Stop()
		case <-stopTimer.C:
			a.closeErr = errors.Join(a.closeErr, errors.New("flight recorder stop timed out"))
		}
	})
	return a.closeErr
}

func collectAdminMetrics(st *store.Store) adminMetricsResponse {
	samples := []metrics.Sample{
		{Name: "/sched/pauses/total/gc:seconds"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/sync/mutex/wait/total:seconds"},
		{Name: "/sched/latencies:seconds"},
		{Name: "/gc/heap/objects:objects"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)

	resp := adminMetricsResponse{
		Goroutines: runtime.NumGoroutine(),
	}
	if samples[0].Value.Kind() == metrics.KindFloat64Histogram {
		resp.GCPausesTotal = summarizeFloat64Histogram(samples[0].Value.Float64Histogram())
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		resp.GCHeapLiveBytes = samples[1].Value.Uint64()
	}
	if samples[2].Value.Kind() == metrics.KindFloat64 {
		v := samples[2].Value.Float64()
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			resp.MutexWaitTotalSeconds = v
		}
	}
	if samples[3].Value.Kind() == metrics.KindFloat64Histogram {
		resp.SchedLatency = summarizeFloat64Histogram(samples[3].Value.Float64Histogram())
	}
	if samples[4].Value.Kind() == metrics.KindUint64 {
		resp.GCHeapObjects = samples[4].Value.Uint64()
	}
	if samples[5].Value.Kind() == metrics.KindUint64 {
		resp.GCCyclesTotal = samples[5].Value.Uint64()
	}
	if st != nil {
		resp.Store = st.Stats()
	}
	return resp
}

func summarizeFloat64Histogram(h *metrics.Float64Histogram) adminHistogramSummary {
	if h == nil || len(h.Counts) == 0 || len(h.Buckets) != len(h.Counts)+1 {
		return adminHistogramSummary{}
	}
	var total uint64
	lastIdx := -1
	for i, c := range h.Counts {
		total += c
		if c > 0 {
			lastIdx = i
		}
	}
	if total == 0 || lastIdx < 0 {
		return adminHistogramSummary{}
	}
	return adminHistogramSummary{
		Count:      total,
		P50Seconds: histogramQuantile(h, total, 0.50),
		P95Seconds: histogramQuantile(h, total, 0.95),
		P99Seconds: histogramQuantile(h, total, 0.99),
		MaxSeconds: finiteBucketValue(h.Buckets, lastIdx),
	}
}

func histogramQuantile(h *metrics.Float64Histogram, total uint64, q float64) float64 {
	target := q * float64(total)
	var cum float64
	for i, c := range h.Counts {
		if c == 0 {
			continue
		}
		prev := cum
		cum += float64(c)
		if cum >= target {
			lower := h.Buckets[i]
			upper := h.Buckets[i+1]
			if isFiniteFloat64(lower) && isFiniteFloat64(upper) {
				frac := (target - prev) / float64(c)
				if frac < 0 {
					frac = 0
				} else if frac > 1 {
					frac = 1
				}
				return lower + frac*(upper-lower)
			}
			return finiteBucketValue(h.Buckets, i)
		}
	}
	return 0
}

func finiteBucketValue(buckets []float64, idx int) float64 {
	if upper := buckets[idx+1]; isFiniteFloat64(upper) {
		return upper
	}
	if lower := buckets[idx]; isFiniteFloat64(lower) {
		return lower
	}
	return 0
}

func isFiniteFloat64(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func tryAdminPost(sockPath, endpoint string, payload any, out any) (bool, error) {
	if sockPath == "" {
		return false, nil
	}
	info, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat admin socket %q: %w", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("admin socket path %q is not a unix socket", sockPath)
	}

	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(raw)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = 2 * time.Second
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://unix"+endpoint, body)
	if err != nil {
		return false, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		return true, err
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return true, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp adminErrorResponse
		if json.Unmarshal(rawResp, &errResp) == nil && errResp.Error != "" {
			return true, errors.New(errResp.Error)
		}
		return true, fmt.Errorf("admin %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return true, fmt.Errorf("decode admin response: %w", err)
		}
	}
	return true, nil
}

func startCompactionLoop(ctx context.Context, st *store.Store, logger *slog.Logger, interval, pollEvery time.Duration, maxWALBytes int64) func() {
	if interval <= 0 && maxWALBytes <= 0 {
		return func() {}
	}
	if pollEvery <= 0 {
		pollEvery = defaultCompactPoll
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var sizeTicker, intervalTicker *time.Ticker
		var sizeC, intervalC <-chan time.Time
		if maxWALBytes > 0 {
			sizeTicker = time.NewTicker(pollEvery)
			defer sizeTicker.Stop()
			sizeC = sizeTicker.C
		}
		if interval > 0 {
			intervalTicker = time.NewTicker(interval)
			defer intervalTicker.Stop()
			intervalC = intervalTicker.C
		}
		compact := func(reason string, walBytes int64) bool {
			start := time.Now()
			if err := st.Compact(); err != nil {
				logger.Error("periodic compaction failed", "reason", reason, "wal_bytes", walBytes, "err", err)
				return false
			}
			logger.Info("periodic compaction completed",
				"reason", reason,
				"wal_bytes_before", walBytes,
				"lsn", st.LSN(),
				"duration_ms", time.Since(start).Milliseconds(),
			)
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-sizeC:
				walBytes := st.WALBytes()
				if walBytes < maxWALBytes {
					continue
				}
				if compact("wal_size", walBytes) && intervalTicker != nil {
					intervalTicker.Reset(interval)
				}
			case <-intervalC:
				walBytes := st.WALBytes()
				if walBytes <= 0 {
					continue
				}
				compact("interval", walBytes)
			}
		}
	}()
	return wg.Wait
}

func parseByteSizeOrZero(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "0b") {
		return 0, nil
	}
	return parseMemLimit(s)
}

func parseDurationOrZero(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("negative duration %q", raw)
	}
	return d, nil
}
