package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type validatingWorkload struct {
	next     func(vu *VUState, baseURL string, spec *RequestSpec) error
	onResp   func(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte)
	validate func(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) error
}

func (w *validatingWorkload) NextRequest(vu *VUState, baseURL string, spec *RequestSpec) error {
	return w.next(vu, baseURL, spec)
}

func (w *validatingWorkload) OnResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) {
	if w.onResp != nil {
		w.onResp(vu, spec, status, header, body)
	}
}

func (w *validatingWorkload) ValidateResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) error {
	if w.validate != nil {
		return w.validate(vu, spec, status, header, body)
	}
	return nil
}

func TestValidateBaseURLRefusesPort443(t *testing.T) {
	refused := []string{
		"https://example.com",
		"https://example.com:443",
		"https://example.com:0443",
		"https://example.com:00443",
		"http://127.0.0.1:443",
		"http://127.0.0.1:0443",
	}
	for _, raw := range refused {
		t.Run("refuse_"+raw, func(t *testing.T) {
			if _, _, err := ValidateBaseURL(raw); err == nil {
				t.Fatalf("ValidateBaseURL(%q) = nil error, want refusal for port 443", raw)
			} else if !strings.Contains(err.Error(), "443") {
				t.Fatalf("ValidateBaseURL(%q) error = %q, want mention of port 443", raw, err.Error())
			}
		})
	}

	allowed := []struct {
		raw      string
		wantNorm string
		wantTLS  bool
	}{
		{
			raw:      "https://bench.hashbooks.org:18443",
			wantNorm: "https://bench.hashbooks.org:18443",
			wantTLS:  true,
		},
		{
			raw:      "http://127.0.0.1:18080",
			wantNorm: "http://127.0.0.1:18080",
			wantTLS:  false,
		},
	}
	for _, tc := range allowed {
		t.Run("allow_"+tc.raw, func(t *testing.T) {
			norm, isHTTPS, err := ValidateBaseURL(tc.raw)
			if err != nil {
				t.Fatalf("ValidateBaseURL(%q) unexpected error: %v", tc.raw, err)
			}
			if norm != tc.wantNorm || isHTTPS != tc.wantTLS {
				t.Fatalf("ValidateBaseURL(%q) = (%q, %v), want (%q, %v)", tc.raw, norm, isHTTPS, tc.wantNorm, tc.wantTLS)
			}
		})
	}
}

// TestClosedLoopRespectsDurationPastDrainTimeout is a regression test for C1:
// DrainTimeout must only start after Duration expires, never prematurely
// canceling active closed-loop workers.
func TestClosedLoopRespectsDurationPastDrainTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	wl := WorkloadFunc(func(vu *VUState, baseURL string, spec *RequestSpec) error {
		spec.Route = "GET /ping"
		spec.Method = http.MethodGet
		spec.Path = "/ping"
		return nil
	})

	start := time.Now()
	res, err := RunHTTP(context.Background(), DriverConfig{
		BaseURL:      srv.URL,
		Mode:         ModeClosed,
		Workers:      2,
		Duration:     1500 * time.Millisecond,
		DrainTimeout: 200 * time.Millisecond,
		Anonymous:    true,
		SkipCanary:   true,
	}, wl)
	wallElapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunHTTP unexpected error: %v", err)
	}
	if res.DurationSec < 1.3 {
		t.Fatalf("DurationSec = %.3f (wall=%v), want >= 1.3 (DrainTimeout must not cut Duration short)", res.DurationSec, wallElapsed)
	}
	if res.RequestsCompleted == 0 {
		t.Fatalf("RequestsCompleted = 0, want > 0")
	}
	if res.RequestsCanceled != 0 {
		t.Fatalf("RequestsCanceled = %d, want 0", res.RequestsCanceled)
	}
	if !res.Valid {
		t.Fatalf("Valid = false (reasons=%v), want true", res.InvalidReasons)
	}
}

// TestEarlyResponseBodyReuseNoRace is a regression test for H1: when a server
// responds immediately without draining r.Body, reusing and mutating vu.Scratch
// on subsequent requests must not race with net/http's transport goroutine.
func TestEarlyResponseBodyReuseNoRace(t *testing.T) {
	var toggle atomic.Uint64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately do NOT read r.Body before responding.
		if toggle.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte("too large"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("accepted"))
	}))
	defer srv.Close()

	const bodySize = 64 << 10 // 64 KiB
	wl := &validatingWorkload{
		next: func(vu *VUState, baseURL string, spec *RequestSpec) error {
			if cap(vu.Scratch) < bodySize {
				vu.Scratch = make([]byte, bodySize)
			} else {
				vu.Scratch = vu.Scratch[:bodySize]
			}
			// Mutate every byte of vu.Scratch immediately before each request.
			fill := byte(vu.SessionID)
			for i := range vu.Scratch {
				vu.Scratch[i] = fill ^ byte(i)
			}
			spec.Route = "POST /upload"
			spec.Method = http.MethodPost
			spec.Path = "/upload"
			spec.ContentType = "application/octet-stream"
			spec.Body = vu.Scratch
			return nil
		},
		onResp: func(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) {
			// Also overwrite vu.Scratch immediately on response return.
			for i := 0; i < len(vu.Scratch); i += 64 {
				vu.Scratch[i] = 0xAA
			}
		},
	}

	res, err := RunHTTP(context.Background(), DriverConfig{
		BaseURL:      srv.URL,
		Mode:         ModeClosed,
		Workers:      4,
		Duration:     400 * time.Millisecond,
		DrainTimeout: 2 * time.Second,
		Anonymous:    true,
		SkipCanary:   true,
	}, wl)
	if err != nil {
		t.Fatalf("RunHTTP unexpected error: %v", err)
	}
	if res.RequestsCompleted == 0 {
		t.Fatalf("RequestsCompleted = 0, want > 0")
	}
	if res.Status.Status2xx+res.Status.Status4xx == 0 {
		t.Fatalf("expected HTTP 2xx/4xx responses (2xx=%d 4xx=%d errors=%d), want > 0",
			res.Status.Status2xx, res.Status.Status4xx, res.Status.Errors)
	}
}

// TestDriverValidityRejectsDropsErrorsAndAppErrors is a regression test for
// H3, H2, L3, and M6.
func TestDriverValidityRejectsDropsErrorsAndAppErrors(t *testing.T) {
	t.Run("app_error_validator_marks_invalid", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		}))
		defer srv.Close()

		wl := &validatingWorkload{
			next: func(vu *VUState, baseURL string, spec *RequestSpec) error {
				spec.Route = "GET /mcp"
				spec.Method = http.MethodGet
				spec.Path = "/mcp"
				spec.ReadBody = true
				return nil
			},
			validate: func(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) error {
				if bytes.Contains(body, []byte(`"error"`)) {
					return errors.New("json-rpc error payload")
				}
				return nil
			},
		}

		res, err := RunHTTP(context.Background(), DriverConfig{
			BaseURL:    srv.URL,
			Mode:       ModeClosed,
			Workers:    1,
			Duration:   150 * time.Millisecond,
			Anonymous:  true,
			SkipCanary: true,
		}, wl)
		if err != nil {
			t.Fatalf("RunHTTP unexpected error: %v", err)
		}
		if res.Status.AppErrors == 0 {
			t.Fatalf("Status.AppErrors = 0, want > 0")
		}
		if res.Valid {
			t.Fatalf("Valid = true, want false when AppErrors > 0")
		}
	})

	t.Run("http_500_marks_invalid", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal error"))
		}))
		defer srv.Close()

		wl := WorkloadFunc(func(vu *VUState, baseURL string, spec *RequestSpec) error {
			spec.Route = "GET /boom"
			spec.Method = http.MethodGet
			spec.Path = "/boom"
			return nil
		})

		res, err := RunHTTP(context.Background(), DriverConfig{
			BaseURL:    srv.URL,
			Mode:       ModeClosed,
			Workers:    1,
			Duration:   150 * time.Millisecond,
			Anonymous:  true,
			SkipCanary: true,
		}, wl)
		if err != nil {
			t.Fatalf("RunHTTP unexpected error: %v", err)
		}
		if res.Status.Status5xx == 0 {
			t.Fatalf("Status.Status5xx = 0, want > 0")
		}
		if res.Valid {
			t.Fatalf("Valid = true, want false when Status5xx > 0")
		}
	})

	t.Run("zero_total_requests_marks_invalid", func(t *testing.T) {
		wl := WorkloadFunc(func(vu *VUState, baseURL string, spec *RequestSpec) error {
			time.Sleep(10 * time.Millisecond)
			return ErrSkipRequest
		})

		res, err := RunHTTP(context.Background(), DriverConfig{
			BaseURL:    "http://127.0.0.1:18080",
			Mode:       ModeClosed,
			Workers:    1,
			Duration:   80 * time.Millisecond,
			Anonymous:  true,
			SkipCanary: true,
		}, wl)
		if err != nil {
			t.Fatalf("RunHTTP unexpected error: %v", err)
		}
		if res.Status.Total != 0 {
			t.Fatalf("Status.Total = %d, want 0", res.Status.Total)
		}
		if res.Valid {
			t.Fatalf("Valid = true, want false when Status.Total == 0")
		}
	})

	t.Run("pooled_body_reader_concurrent_read_close", func(t *testing.T) {
		payload := bytes.Repeat([]byte("hashbooks-payload-"), 256)
		r := newPooledBodyReader(payload)

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, 128)
				for range 32 {
					_, err := r.Read(buf)
					if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("unexpected Read error: %v", err)
						return
					}
				}
			}()
		}
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := r.Close(); err != nil {
					t.Errorf("unexpected Close error: %v", err)
				}
			}()
		}
		wg.Wait()

		// Additional Close calls must remain idempotent.
		if err := r.Close(); err != nil {
			t.Fatalf("repeated Close returned error: %v", err)
		}
		n, err := r.Read(make([]byte, 16))
		if n != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Read after Close = (%d, %v), want (0, %v)", n, err, io.ErrClosedPipe)
		}
	})

	t.Run("final_partial_interval_emitted_to_jsonl", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		jsonlPath := filepath.Join(t.TempDir(), "results.jsonl")
		wl := WorkloadFunc(func(vu *VUState, baseURL string, spec *RequestSpec) error {
			spec.Route = "GET /short"
			spec.Method = http.MethodGet
			spec.Path = "/short"
			return nil
		})

		res, err := RunHTTP(context.Background(), DriverConfig{
			BaseURL:    srv.URL,
			Mode:       ModeClosed,
			Workers:    1,
			Duration:   150 * time.Millisecond,
			Interval:   10 * time.Second,
			JSONLPath:  jsonlPath,
			Anonymous:  true,
			SkipCanary: true,
		}, wl)
		if err != nil {
			t.Fatalf("RunHTTP unexpected error: %v", err)
		}
		if res.Status.Total == 0 {
			t.Fatalf("Status.Total = 0, want > 0")
		}

		f, err := os.Open(jsonlPath)
		if err != nil {
			t.Fatalf("open jsonl: %v", err)
		}
		defer func() { _ = f.Close() }()

		var intervals int
		var intervalTotal uint64
		var summaries int
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			var header struct {
				Kind   string       `json:"kind"`
				Status StatusCounts `json:"status"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
				t.Fatalf("unmarshal jsonl line %q: %v", scanner.Text(), err)
			}
			switch header.Kind {
			case "interval":
				intervals++
				intervalTotal += header.Status.Total
			case "summary":
				summaries++
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("scan jsonl: %v", err)
		}
		if intervals == 0 {
			t.Fatalf("expected final partial interval line when Duration < Interval, got 0")
		}
		if intervalTotal == 0 {
			t.Fatalf("interval total requests = 0, want > 0")
		}
		if summaries != 1 {
			t.Fatalf("summary lines = %d, want 1", summaries)
		}
	})
}

// TestDeltaWALPairReset is a regression test for M8: any counter regression in
// either WAL sync count or total duration must invalidate the pair so no bogus
// average latency ratio is emitted.
func TestDeltaWALPairReset(t *testing.T) {
	cases := []struct {
		name      string
		prevCount uint64
		prevNS    uint64
		curCount  uint64
		curNS     uint64
		wantCount uint64
		wantNS    uint64
		wantValid bool
	}{
		{
			name:      "normal_increment",
			prevCount: 100,
			prevNS:    500_000_000,
			curCount:  125,
			curNS:     625_000_000,
			wantCount: 25,
			wantNS:    125_000_000,
			wantValid: true,
		},
		{
			name:      "zero_change",
			prevCount: 42,
			prevNS:    99_000,
			curCount:  42,
			curNS:     99_000,
			wantCount: 0,
			wantNS:    0,
			wantValid: true,
		},
		{
			name:      "count_regression",
			prevCount: 100,
			prevNS:    500_000_000,
			curCount:  10,
			curNS:     600_000_000,
			wantCount: 0,
			wantNS:    0,
			wantValid: false,
		},
		{
			name:      "ns_regression",
			prevCount: 100,
			prevNS:    500_000_000,
			curCount:  120,
			curNS:     100_000_000,
			wantCount: 0,
			wantNS:    0,
			wantValid: false,
		},
		{
			name:      "both_regressing",
			prevCount: 100,
			prevNS:    500_000_000,
			curCount:  5,
			curNS:     10_000_000,
			wantCount: 0,
			wantNS:    0,
			wantValid: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dCount, dNS, valid := deltaWALPair(tc.prevCount, tc.prevNS, tc.curCount, tc.curNS)
			if dCount != tc.wantCount || dNS != tc.wantNS || valid != tc.wantValid {
				t.Fatalf("deltaWALPair(%d, %d, %d, %d) = (%d, %d, %v), want (%d, %d, %v)",
					tc.prevCount, tc.prevNS, tc.curCount, tc.curNS,
					dCount, dNS, valid, tc.wantCount, tc.wantNS, tc.wantValid)
			}

			var prev, cur adminMetricsResponse
			prev.Store.WALSyncsTotal = tc.prevCount
			prev.Store.WALSyncNsTotal = tc.prevNS
			cur.Store.WALSyncsTotal = tc.curCount
			cur.Store.WALSyncNsTotal = tc.curNS

			var sample TelemetrySample
			applyAdminSample(&sample, cur, &prev, 1.0)
			if !tc.wantValid {
				if sample.WALSyncsPerSec != 0 || sample.AvgWALSyncMS != 0 {
					t.Fatalf("applyAdminSample produced bogus WAL metrics on regression: rate=%v avg_ms=%v",
						sample.WALSyncsPerSec, sample.AvgWALSyncMS)
				}
			} else if tc.wantCount > 0 {
				wantRate := float64(tc.wantCount)
				wantAvgMS := float64(tc.wantNS) / float64(tc.wantCount) / 1e6
				if sample.WALSyncsPerSec != wantRate || sample.AvgWALSyncMS != wantAvgMS {
					t.Fatalf("applyAdminSample WAL = (rate=%v, avg_ms=%v), want (%v, %v)",
						sample.WALSyncsPerSec, sample.AvgWALSyncMS, wantRate, wantAvgMS)
				}
			}
		})
	}
}

// TestWatchConfigRejectsNegativeDiskGuard is a regression test for H8.
func TestWatchConfigRejectsNegativeDiskGuard(t *testing.T) {
	invalid := []float64{-1, -0.01, 100.1, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, pct := range invalid {
		if _, err := normalizeWatchConfig(WatchConfig{MinDiskFreePct: pct}); err == nil {
			t.Fatalf("normalizeWatchConfig(MinDiskFreePct=%v) = nil error, want rejection", pct)
		}
	}

	defCfg, err := normalizeWatchConfig(WatchConfig{})
	if err != nil {
		t.Fatalf("normalizeWatchConfig(default) unexpected error: %v", err)
	}
	if defCfg.MinDiskFreePct != 15.0 {
		t.Fatalf("default MinDiskFreePct = %v, want 15.0", defCfg.MinDiskFreePct)
	}

	disabledCfg, err := normalizeWatchConfig(WatchConfig{
		MinDiskFreePct:   -5,
		DisableDiskGuard: true,
	})
	if err != nil {
		t.Fatalf("normalizeWatchConfig(DisableDiskGuard=true) unexpected error: %v", err)
	}
	if !disabledCfg.DisableDiskGuard || disabledCfg.MinDiskFreePct != -1 {
		t.Fatalf("disabled config = (DisableDiskGuard=%v, MinDiskFreePct=%v), want (true, -1)",
			disabledCfg.DisableDiskGuard, disabledCfg.MinDiskFreePct)
	}

	customCfg, err := normalizeWatchConfig(WatchConfig{MinDiskFreePct: 20.0})
	if err != nil {
		t.Fatalf("normalizeWatchConfig(20.0) unexpected error: %v", err)
	}
	if customCfg.MinDiskFreePct != 20.0 {
		t.Fatalf("custom MinDiskFreePct = %v, want 20.0", customCfg.MinDiskFreePct)
	}
}
