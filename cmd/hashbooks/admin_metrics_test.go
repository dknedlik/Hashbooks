package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
	"hashbooks/internal/web"
)

func newUnixHTTPClient(sockPath string) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = 2 * time.Second
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	return &http.Client{Transport: transport}
}

func openTestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestAdminMetricsPprofAndFlight(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)

	if _, err := st.PutWork(model.Work{Key: "w:1", Title: "Dune", Authors: []string{"Frank Herbert"}}); err != nil {
		t.Fatalf("put work: %v", err)
	}
	runtime.GC()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Close(ctx)
	})

	client := newUnixHTTPClient(sockPath)
	defer client.CloseIdleConnections()

	// GET /metrics
	resp, err := client.Get("http://unix/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status=%d body=%s", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET /metrics Content-Type=%q, want application/json", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET /metrics Cache-Control=%q, want no-store", cc)
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawMap); err != nil {
		t.Fatalf("unmarshal /metrics raw map: %v", err)
	}
	for _, key := range []string{
		"goroutines",
		"gc_heap_live_bytes",
		"gc_heap_objects",
		"gc_cycles_total",
		"mutex_wait_total_seconds",
		"gc_pauses_total",
		"sched_latency",
		"store",
	} {
		if _, ok := rawMap[key]; !ok {
			t.Fatalf("GET /metrics missing field %q in %s", key, string(body))
		}
	}

	var m adminMetricsResponse
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal /metrics: %v", err)
	}
	if m.Goroutines <= 0 {
		t.Fatalf("expected goroutines > 0, got %d", m.Goroutines)
	}
	if m.GCHeapLiveBytes == 0 {
		t.Fatalf("expected gc_heap_live_bytes > 0, got %d", m.GCHeapLiveBytes)
	}
	if m.GCHeapObjects == 0 {
		t.Fatalf("expected gc_heap_objects > 0, got %d", m.GCHeapObjects)
	}
	if m.Store.Works != 1 || m.Store.LSN != st.LSN() {
		t.Fatalf("unexpected store stats: %+v (want works=1 lsn=%d)", m.Store, st.LSN())
	}

	// POST /metrics -> 405 Method Not Allowed with Allow: GET
	postResp, err := client.Post("http://unix/metrics", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /metrics: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics status=%d, want 405", postResp.StatusCode)
	}
	if allow := postResp.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("POST /metrics Allow=%q, want GET", allow)
	}

	// GET /debug/pprof/ and /debug/pprof/goroutine?debug=1
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1"} {
		pr, err := client.Get("http://unix" + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		pb, _ := io.ReadAll(pr.Body)
		_ = pr.Body.Close()
		if pr.StatusCode != http.StatusOK || len(pb) == 0 {
			t.Fatalf("GET %s status=%d len=%d", path, pr.StatusCode, len(pb))
		}
	}

	// GET /debug/flight
	frResp, err := client.Get("http://unix/debug/flight")
	if err != nil {
		t.Fatalf("GET /debug/flight: %v", err)
	}
	traceBytes, err := io.ReadAll(frResp.Body)
	_ = frResp.Body.Close()
	if err != nil {
		t.Fatalf("read /debug/flight body: %v", err)
	}
	if frResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/flight status=%d body=%s", frResp.StatusCode, string(traceBytes))
	}
	if ct := frResp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("GET /debug/flight Content-Type=%q, want application/octet-stream", ct)
	}
	if cc := frResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET /debug/flight Cache-Control=%q, want no-store", cc)
	}
	if !bytes.HasPrefix(traceBytes, []byte("go 1.")) {
		prefix := traceBytes
		if len(prefix) > 32 {
			prefix = prefix[:32]
		}
		t.Fatalf("expected Go trace header prefix 'go 1.', got %q (len=%d)", string(prefix), len(traceBytes))
	}

	// POST /debug/flight -> 405 Method Not Allowed with Allow: GET
	postFR, err := client.Post("http://unix/debug/flight", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /debug/flight: %v", err)
	}
	_ = postFR.Body.Close()
	if postFR.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /debug/flight status=%d, want 405", postFR.StatusCode)
	}
	if allow := postFR.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("POST /debug/flight Allow=%q, want GET", allow)
	}
}

func TestAdminFlightRecorderLifecycleAndConcurrency(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// First server: deterministically overlap an active /debug/flight response
	// with Close, verify >= 1 successful response, and verify idempotent Close.
	sock1 := shortTempSock(t)
	srv1, err := startAdminServer(sock1, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer #1: %v", err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	releaseFlight := func() { releaseOnce.Do(func() { close(release) }) }
	srv1.onFlightBeforeWrite = func() {
		enteredOnce.Do(func() { close(entered) })
		<-release
	}
	closeStarted := make(chan struct{})
	var closeStartedOnce sync.Once
	srv1.onCloseStart = func() {
		closeStartedOnce.Do(func() { close(closeStarted) })
	}

	client1 := newUnixHTTPClient(sock1)
	defer client1.CloseIdleConnections()

	var okCount atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := client1.Get("http://unix/debug/flight")
		if err != nil {
			t.Errorf("overlapping GET /debug/flight failed: %v", err)
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Errorf("read overlapping /debug/flight body: %v", readErr)
			return
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("overlapping GET /debug/flight status=%d body=%s", resp.StatusCode, string(body))
			return
		}
		if !bytes.HasPrefix(body, []byte("go 1.")) {
			t.Errorf("overlapping GET /debug/flight missing Go trace header, len=%d", len(body))
			return
		}
		okCount.Add(1)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		releaseFlight()
		t.Fatal("timed out waiting for /debug/flight handler to capture snapshot")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- srv1.Close(ctx)
	}()

	// Deterministically wait until Close has begun before releasing the paused handler.
	select {
	case <-closeStarted:
	case <-time.After(2 * time.Second):
		releaseFlight()
		t.Fatal("timed out waiting for Close to start")
	}
	// Give Shutdown a brief moment to enter its drain loop while the handler is still paused.
	time.Sleep(20 * time.Millisecond)

	// Release the in-flight response while Close is waiting for graceful drain.
	releaseFlight()

	if err := <-closeDone; err != nil {
		t.Fatalf("close #1: %v", err)
	}
	if err := srv1.Close(ctx); err != nil {
		t.Fatalf("second close #1: %v", err)
	}
	wg.Wait()
	if okCount.Load() < 1 {
		t.Fatalf("expected >= 1 successful overlapping /debug/flight response, got %d", okCount.Load())
	}

	// Second server in the same process must acquire the singleton FlightRecorder cleanly.
	sock2 := shortTempSock(t)
	srv2, err := startAdminServer(sock2, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer #2: %v", err)
	}
	defer func() {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		_ = srv2.Close(ctx2)
	}()

	client2 := newUnixHTTPClient(sock2)
	defer client2.CloseIdleConnections()

	resp, err := client2.Get("http://unix/debug/flight")
	if err != nil {
		t.Fatalf("GET /debug/flight on server #2: %v", err)
	}
	traceBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read /debug/flight #2: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/flight #2 status=%d body=%s", resp.StatusCode, string(traceBytes))
	}
	if !bytes.HasPrefix(traceBytes, []byte("go 1.")) {
		t.Fatalf("expected valid Go trace header on server #2, len=%d", len(traceBytes))
	}
}

func TestAdminPprofMethodAndSecondsValidation(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Close(ctx)
	})

	client := newUnixHTTPClient(sockPath)
	defer client.CloseIdleConnections()

	for _, path := range []string{
		"/debug/pprof/",
		"/debug/pprof/cmdline",
		"/debug/pprof/symbol",
		"/debug/pprof/profile",
		"/debug/pprof/trace",
	} {
		resp, err := client.Post("http://unix"+path, "application/json", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s status=%d, want 405", path, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
			t.Errorf("POST %s Allow=%q, want GET", path, allow)
		}
	}

	for _, path := range []string{
		"/debug/pprof/trace?seconds=999",
		"/debug/pprof/profile?seconds=999",
		"/debug/pprof/trace?seconds=-1",
		"/debug/pprof/profile?seconds=-1",
		"/debug/pprof/trace?seconds=NaN",
		"/debug/pprof/trace?seconds=Inf",
		"/debug/pprof/profile?seconds=1.5",
		"/debug/pprof/trace?seconds=1&seconds=999",
		"/debug/pprof/heap?seconds=3600",
		"/debug/pprof/goroutine?seconds=3600",
		"/debug/pprof/mutex?seconds=3600",
		"/debug/pprof/heap?seconds=-1",
		"/debug/pprof/heap?seconds=0",
		"/debug/pprof/heap?seconds=",
		"/debug/pprof/heap?seconds=1.5",
		"/debug/pprof/heap?seconds=1&seconds=999",
	} {
		resp, err := client.Get("http://unix" + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s status=%d body=%s, want 400", path, resp.StatusCode, string(body))
		}
	}

	// Valid named delta profile longer than adminReadDeadline (5s) must
	// complete full collection without premature read-deadline cancellation.
	deltaStart := time.Now()
	deltaResp, err := client.Get("http://unix/debug/pprof/heap?seconds=6")
	if err != nil {
		t.Fatalf("GET /debug/pprof/heap?seconds=6: %v", err)
	}
	deltaBody, err := io.ReadAll(deltaResp.Body)
	_ = deltaResp.Body.Close()
	deltaElapsed := time.Since(deltaStart)
	if err != nil {
		t.Fatalf("read /debug/pprof/heap?seconds=6 body: %v", err)
	}
	if deltaResp.StatusCode != http.StatusOK || len(deltaBody) == 0 {
		t.Fatalf("GET /debug/pprof/heap?seconds=6 status=%d len=%d body=%s, want 200 non-empty", deltaResp.StatusCode, len(deltaBody), string(deltaBody))
	}
	if deltaElapsed < 5500*time.Millisecond {
		t.Fatalf("GET /debug/pprof/heap?seconds=6 finished too early in %v (want >= 5.5s)", deltaElapsed)
	}
}

func TestAdminIncompleteGetBodyRejected(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Close(ctx)
	})

	cases := []struct {
		name       string
		raw        string
		wantStatus int
	}{
		{
			name:       "flight content-length",
			raw:        "GET /debug/flight HTTP/1.1\r\nHost: unix\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "trace content-length",
			raw:        "GET /debug/pprof/trace?seconds=1 HTTP/1.1\r\nHost: unix\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "metrics chunked",
			raw:        "GET /metrics HTTP/1.1\r\nHost: unix\r\nTransfer-Encoding: chunked\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "post flight content-length",
			raw:        "POST /debug/flight HTTP/1.1\r\nHost: unix\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusMethodNotAllowed,
		},
	}

	for _, tc := range cases {
		conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			t.Fatalf("%s: dial unix: %v", tc.name, err)
		}
		start := time.Now()
		_ = conn.SetDeadline(start.Add(1500 * time.Millisecond))
		if _, err := io.WriteString(conn, tc.raw); err != nil {
			_ = conn.Close()
			t.Fatalf("%s: write request: %v", tc.name, err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		elapsed := time.Since(start)
		if err != nil {
			_ = conn.Close()
			t.Fatalf("%s: read response failed in %v: %v", tc.name, elapsed, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		// Verify server-initiated connection closure without client closing first
		// (proves reqBody.Close() does not hang indefinitely draining the missing body).
		_, eofErr := br.ReadByte()
		closeElapsed := time.Since(start)
		_ = conn.Close()
		if elapsed >= 500*time.Millisecond {
			t.Errorf("%s: response took %v, want < 500ms", tc.name, elapsed)
		}
		if !errors.Is(eofErr, io.EOF) {
			t.Errorf("%s: expected server-initiated EOF after rejection, got err=%v (elapsed=%v)", tc.name, eofErr, closeElapsed)
		}
		if closeElapsed >= 1*time.Second {
			t.Errorf("%s: server-initiated close took %v, want < 1s", tc.name, closeElapsed)
		}
		if resp.StatusCode != tc.wantStatus {
			t.Errorf("%s: status=%d, want %d", tc.name, resp.StatusCode, tc.wantStatus)
		}
		if !resp.Close {
			t.Errorf("%s: resp.Close=%v, want true (Connection: close)", tc.name, resp.Close)
		}
	}

	// Verify flightSem was not leaked by the rejected GET /debug/flight request.
	if got := len(adminSrv.flightSem); got != 0 {
		t.Fatalf("expected flightSem len=0 after rejected GETs, got %d", got)
	}
	client := newUnixHTTPClient(sockPath)
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://unix/debug/flight")
	if err != nil {
		t.Fatalf("follow-up GET /debug/flight: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up GET /debug/flight status=%d, want 200", resp.StatusCode)
	}
}

func TestAdminFlightConcurrencyCap(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Close(ctx)
	})

	// Hold maxConcurrentFlightReqs slots inside the response write phase.
	entered := make(chan struct{}, maxConcurrentFlightReqs)
	release := make(chan struct{})
	adminSrv.onFlightBeforeWrite = func() {
		entered <- struct{}{}
		<-release
	}

	client := newUnixHTTPClient(sockPath)
	defer client.CloseIdleConnections()

	var wg sync.WaitGroup
	for range maxConcurrentFlightReqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("http://unix/debug/flight")
			if err != nil {
				t.Errorf("in-flight GET /debug/flight: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("in-flight GET /debug/flight status=%d, want 200", resp.StatusCode)
			}
		}()
	}

	for range maxConcurrentFlightReqs {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("timed out waiting for flight semaphore slots to fill")
		}
	}

	// Third concurrent request must be rejected with 429 while slots are held across response write.
	resp, err := client.Get("http://unix/debug/flight")
	if err != nil {
		close(release)
		t.Fatalf("saturated GET /debug/flight: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		close(release)
		t.Fatalf("saturated GET /debug/flight status=%d, want 429", resp.StatusCode)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "1" {
		close(release)
		t.Fatalf("saturated GET /debug/flight Retry-After=%q, want 1", ra)
	}

	close(release)
	wg.Wait()

	// Once released, requests must succeed again.
	adminSrv.onFlightBeforeWrite = nil
	okResp, err := client.Get("http://unix/debug/flight")
	if err != nil {
		t.Fatalf("post-release GET /debug/flight: %v", err)
	}
	_, _ = io.Copy(io.Discard, okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("post-release GET /debug/flight status=%d, want 200", okResp.StatusCode)
	}
}

func TestAdminSlowPprofTraceAndFlightShutdown(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}

	var flightCaptured atomic.Bool
	adminSrv.onFlightBeforeWrite = func() {
		flightCaptured.Store(true)
	}

	openSlowReq := func(path string) net.Conn {
		conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			t.Fatalf("dial unix %s for %s: %v", sockPath, path, err)
		}
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.SetReadBuffer(4096)
		}
		req := "GET " + path + " HTTP/1.1\r\nHost: unix\r\n\r\n"
		if _, err := io.WriteString(conn, req); err != nil {
			_ = conn.Close()
			t.Fatalf("write request %s: %v", path, err)
		}
		// Read only the HTTP status line so the response body remains undrained
		// to simulate a slow reader while the handler stays open.
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read status line for %s: %v", path, err)
		}
		if !strings.HasPrefix(statusLine, "HTTP/1.1 200 OK") {
			_ = conn.Close()
			t.Fatalf("unexpected status line for %s: %q", path, statusLine)
		}
		return conn
	}

	// Open /debug/flight before /debug/pprof/trace because a stalled trace socket
	// blocks runtime traceAdvance inside FlightRecorder.WriteTo until Close force-closes it.
	flightConn := openSlowReq("/debug/flight")
	defer func() { _ = flightConn.Close() }()
	if !flightCaptured.Load() {
		t.Fatal("expected /debug/flight handler to capture snapshot before Close")
	}

	// /debug/pprof/trace?seconds=5 writes HTTP/1.1 200 OK and holds the handler active
	// for 5s, deterministically overlapping the 200ms Close deadline.
	traceConn := openSlowReq("/debug/pprof/trace?seconds=5")
	defer func() { _ = traceConn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	closeErr := adminSrv.Close(ctx)
	elapsed := time.Since(start)
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("adminSrv.Close took %v with slow readers (want < 1.5s), err=%v", elapsed, closeErr)
	}
	if closeErr == nil {
		t.Fatalf("adminSrv.Close returned nil in %v, want context deadline error from force-close path", elapsed)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("adminSrv.Close err=%v, want context.DeadlineExceeded", closeErr)
	}
}

func TestAdminCloseBoundsFlightRecorderStopOnCleanShutdown(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st := openTestStore(t, dataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}

	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	var stopEnteredOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStop) }) }
	adminSrv.onFlightStop = func() {
		stopEnteredOnce.Do(func() { close(stopEntered) })
		<-releaseStop
	}

	// Ensure the stop goroutine always unblocks and completes FlightRecorder.Stop before test exit.
	t.Cleanup(func() {
		release()
		select {
		case <-stopEntered:
			adminSrv.flightMu.Lock()
			stillSet := adminSrv.fr != nil
			adminSrv.flightMu.Unlock()
			if stillSet {
				t.Errorf("expected flight recorder to be nil after stop goroutine completed")
			}
		case <-time.After(1 * time.Second):
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	closeErr := adminSrv.Close(ctx)
	elapsed := time.Since(start)

	select {
	case <-stopEntered:
	default:
		t.Fatal("expected Close to enter FlightRecorder stop hook on clean shutdown")
	}
	if elapsed > 1*time.Second {
		t.Fatalf("adminSrv.Close took %v with stalled FlightRecorder.Stop (want < 1s), err=%v", elapsed, closeErr)
	}
	if closeErr == nil {
		t.Fatalf("adminSrv.Close returned nil in %v, want timeout error", elapsed)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("adminSrv.Close err=%v, want context.DeadlineExceeded", closeErr)
	}
}

func TestPublicWebHandlerDoesNotExposeAdminEndpoints(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	st := openTestStore(t, dataDir)
	svc := service.New(st, service.Options{})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(base, "covers"),
		DisableRemote: true,
	})
	mcpSrv := mcp.New(svc, cat)
	webSrv, err := web.New(st, svc, cat, mcpSrv, web.Options{
		InsecureHTTP: true,
		ImportDir:    filepath.Join(dataDir, "imports"),
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(webSrv.Close)

	for _, path := range []string{"/debug/pprof/", "/metrics", "/debug/flight"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		webSrv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("public web handler GET %s status=%d, want 404", path, rec.Code)
		}
	}
}

func TestSummarizeFloat64HistogramInfBounds(t *testing.T) {
	h := &metrics.Float64Histogram{
		Buckets: []float64{math.Inf(-1), 0.001, 0.01, 0.1, math.Inf(1)},
		Counts:  []uint64{1, 2, 1, 1},
	}
	s := summarizeFloat64Histogram(h)
	if s.Count != 5 {
		t.Fatalf("count=%d, want 5", s.Count)
	}
	for name, v := range map[string]float64{
		"p50": s.P50Seconds,
		"p95": s.P95Seconds,
		"p99": s.P99Seconds,
		"max": s.MaxSeconds,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("%s is not finite: %v", name, v)
		}
	}
	if !(s.P50Seconds <= s.P95Seconds && s.P95Seconds <= s.P99Seconds && s.P99Seconds <= s.MaxSeconds) {
		t.Fatalf("quantiles not monotonic: %+v", s)
	}
	if s.MaxSeconds != 0.1 {
		t.Fatalf("max=%v, want 0.1 (lower bound of +Inf bucket)", s.MaxSeconds)
	}
	if empty := summarizeFloat64Histogram(&metrics.Float64Histogram{
		Buckets: []float64{0, 1},
		Counts:  []uint64{0},
	}); empty != (adminHistogramSummary{}) {
		t.Fatalf("expected zero summary for empty histogram, got %+v", empty)
	}
}

func TestRuntimeProfileFlagsAndEnv(t *testing.T) {
	prevMutex := runtime.SetMutexProfileFraction(-1)
	t.Cleanup(func() {
		runtime.SetMutexProfileFraction(prevMutex)
		runtime.SetBlockProfileRate(0)
	})

	t.Setenv("HB_MUTEX_PROFILE_FRACTION", "")
	t.Setenv("HB_BLOCK_PROFILE_RATE", "")

	dataDir := filepath.Join(t.TempDir(), "data")
	var out, errBuf bytes.Buffer

	// Default 0 accepted without changing mutex profile fraction.
	ctx, cancel := context.WithCancel(context.Background())
	code := runServeContext(ctx, []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
	}, &out, &errBuf, func(string) { cancel() })
	if code != 0 {
		t.Fatalf("serve default profile flags exit=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	if got := runtime.SetMutexProfileFraction(-1); got != prevMutex {
		t.Fatalf("default flags modified mutex profile fraction: got %d, want %d", got, prevMutex)
	}
	if strings.Contains(out.String(), "profiling enabled") {
		t.Fatalf("expected profiling not to log enabled when flags are 0, got:\n%s", out.String())
	}

	// Negative and invalid values rejected cleanly with exit 2 (flags and env vars).
	for _, args := range [][]string{
		{"serve", "-mutex-profile-fraction", "-1", "-data", dataDir, "-admin-sock", "none"},
		{"serve", "-mutex-profile-fraction", "abc", "-data", dataDir, "-admin-sock", "none"},
		{"serve", "-block-profile-rate", "-5", "-data", dataDir, "-admin-sock", "none"},
		{"serve", "-block-profile-rate", "nope", "-data", dataDir, "-admin-sock", "none"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(args, &out, &errBuf); code != 2 {
			t.Errorf("run(%v) = %d, want 2 (stderr=%q)", args, code, errBuf.String())
		}
	}

	t.Setenv("HB_MUTEX_PROFILE_FRACTION", "-2")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"serve", "-data", dataDir, "-admin-sock", "none"}, &out, &errBuf); code != 2 {
		t.Fatalf("negative HB_MUTEX_PROFILE_FRACTION exit=%d, want 2 (stderr=%q)", code, errBuf.String())
	}
	t.Setenv("HB_MUTEX_PROFILE_FRACTION", "")

	t.Setenv("HB_BLOCK_PROFILE_RATE", "-10")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"serve", "-data", dataDir, "-admin-sock", "none"}, &out, &errBuf); code != 2 {
		t.Fatalf("negative HB_BLOCK_PROFILE_RATE exit=%d, want 2 (stderr=%q)", code, errBuf.String())
	}

	// Positive env vars enable both profilers and log info messages.
	t.Setenv("HB_MUTEX_PROFILE_FRACTION", "7")
	t.Setenv("HB_BLOCK_PROFILE_RATE", "1000")
	out.Reset()
	errBuf.Reset()
	ctx2, cancel2 := context.WithCancel(context.Background())
	code = runServeContext(ctx2, []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
	}, &out, &errBuf, func(string) { cancel2() })
	if code != 0 {
		t.Fatalf("serve positive profile env exit=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	if got := runtime.SetMutexProfileFraction(-1); got != 7 {
		t.Fatalf("expected mutex profile fraction 7, got %d", got)
	}
	logs := out.String()
	for _, want := range []string{"mutex profiling enabled", "fraction=7", "block profiling enabled", "rate=1000"} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected startup log to contain %q, got:\n%s", want, logs)
		}
	}

	// Direct helper test with positive flag values.
	var helperBuf bytes.Buffer
	helperLogger := slog.New(slog.NewTextHandler(&helperBuf, nil))
	applyRuntimeProfileConfig(11, 250, helperLogger)
	if got := runtime.SetMutexProfileFraction(-1); got != 11 {
		t.Fatalf("expected mutex profile fraction 11 after helper, got %d", got)
	}
	// Calling with 0 leaves existing setting untouched.
	applyRuntimeProfileConfig(0, 0, helperLogger)
	if got := runtime.SetMutexProfileFraction(-1); got != 11 {
		t.Fatalf("expected mutex profile fraction to stay 11 when helper called with 0, got %d", got)
	}
}
