package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
	"hashbooks/internal/web"
)

const (
	e2eL2Title1 = "The Botany Monograph of Cornwall"
	e2eL2ISBN1  = "9780143034902"
	e2eL2Title2 = "Almanac of the Distant Archipelago"
	e2eL2ISBN2  = "9780142437230"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// limitWorkload wraps a Workload and cancels the run context once maxReqs
// non-skipped requests have been generated.
type limitWorkload struct {
	inner   Workload
	maxReqs int64
	issued  atomic.Int64
	cancel  context.CancelFunc
}

func (l *limitWorkload) NextRequest(vu *VUState, baseURL string, spec *RequestSpec) error {
	if l.issued.Load() >= l.maxReqs {
		l.cancel()
		return ErrSkipRequest
	}
	err := l.inner.NextRequest(vu, baseURL, spec)
	if err != nil {
		return err
	}
	if l.issued.Add(1) >= l.maxReqs {
		l.cancel()
	}
	return nil
}

func (l *limitWorkload) OnResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) {
	l.inner.OnResponse(vu, spec, status, header, body)
}

func buildE2EBaseSnapshot(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "base")
	st, err := store.Open(dir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("open base snapshot store: %v", err)
	}
	for i := 1; i <= 24; i++ {
		// Give 12 works the shared token "chronicle" so L1 search yields >= 8 hits
		// and stays strictly on the L1 path; keep all titles distinct from L2.
		title := fmt.Sprintf("Lantern Harbor Story %d", i)
		if i <= 12 {
			title = fmt.Sprintf("Chronicle of Lantern Harbor %d", i)
		}
		w, err := st.PutWork(model.Work{
			Key:            fmt.Sprintf("/works/OL%dW", i),
			Title:          title,
			Authors:        []string{fmt.Sprintf("Author %d", i)},
			Year:           int16(1990 + (i % 30)),
			MedianPages:    uint32(200 + i*10),
			SeedPopularity: uint16(1000 - i*10),
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("PutWork %d: %v", i, err)
		}
		if _, err := st.PutEdition(model.Edition{
			WorkID:         w.ID,
			Title:          w.Title,
			Format:         model.FormatPrint,
			OpenLibraryKey: fmt.Sprintf("/books/OL%dM", i),
			PageCount:      w.MedianPages,
			PublishYear:    w.Year,
			Publisher:      "Harbor Press",
			Language:       "eng",
		}); err != nil {
			_ = st.Close()
			t.Fatalf("PutEdition %d: %v", i, err)
		}
	}
	if err := st.Compact(); err != nil {
		_ = st.Close()
		t.Fatalf("base snapshot Compact: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("base snapshot Close: %v", err)
	}
	return filepath.Join(dir, "snapshot.bin")
}

func buildE2EL2Archive(t *testing.T) string {
	t.Helper()
	isbn1, ok := olarchive.ParseISBN13(e2eL2ISBN1)
	if !ok {
		t.Fatalf("ParseISBN13(%s) failed", e2eL2ISBN1)
	}
	isbn2, ok := olarchive.ParseISBN13(e2eL2ISBN2)
	if !ok {
		t.Fatalf("ParseISBN13(%s) failed", e2eL2ISBN2)
	}
	archPath := filepath.Join(t.TempDir(), "ol-archive.bin")
	_, err := olarchive.Build(archPath, []olarchive.WorkRecord{
		{
			OLWorkNum:        900501,
			Title:            e2eL2Title1,
			Authors:          []string{"Botanical Society"},
			FirstPublishYear: 1898,
			SeedPopularity:   850,
			Description:      "An L2-only botanical monograph used for end-to-end smoke testing.",
			Subjects:         []string{"Botany", "Cornwall"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 900601,
					Title:        e2eL2Title1,
					ISBN13:       isbn1,
					ISBN10:       "0143034901",
					Format:       olarchive.FormatPrint,
					Pages:        320,
					PublishYear:  1901,
					Publisher:    "Cornwall Press",
					Language:     "eng",
				},
			},
		},
		{
			OLWorkNum:        900502,
			Title:            e2eL2Title2,
			Authors:          []string{"Maritime Guild"},
			FirstPublishYear: 1912,
			SeedPopularity:   700,
			Description:      "An L2-only almanac for end-to-end cold search fallback verification.",
			Subjects:         []string{"Almanac", "Navigation"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 900602,
					Title:        e2eL2Title2,
					ISBN13:       isbn2,
					ISBN10:       "0142437239",
					Format:       olarchive.FormatPrint,
					Pages:        280,
					PublishYear:  1914,
					Publisher:    "Archipelago House",
					Language:     "eng",
				},
			},
		},
	}, olarchive.WriterOptions{})
	if err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}
	return archPath
}

func assertNoErrorsOr5xx(t *testing.T, label string, res *RunResult) {
	t.Helper()
	if res.Status.Total == 0 {
		t.Fatalf("%s: expected > 0 requests, got 0", label)
	}
	if res.Status.Errors != 0 {
		t.Errorf("%s: transport/workload errors = %d, want 0", label, res.Status.Errors)
	}
	if res.Status.Status5xx != 0 {
		t.Errorf("%s: 5xx responses = %d, want 0", label, res.Status.Status5xx)
	}
	if res.Status.ExpectMismatch != 0 {
		t.Errorf("%s: ExpectMismatch = %d, want 0 (routes: %+v)", label, res.Status.ExpectMismatch, res.Routes)
	}
	if res.Status.Unexpected429 != 0 {
		t.Errorf("%s: Unexpected429 = %d, want 0", label, res.Status.Unexpected429)
	}
}

func TestE2ESmoke(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	markerPath := filepath.Join(dataDir, stressTestMarkerFile)
	if err := os.WriteFile(markerPath, []byte("e2e-smoke\n"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	baseSnap := buildE2EBaseSnapshot(t)
	archPath := buildE2EL2Archive(t)

	// 1. Seed a small real store + load-corpus.bin via public APIs.
	seedRes, err := Seed(ctx, SeedConfig{
		DataDir:         dataDir,
		BaseSnapshot:    baseSnap,
		OLArchivePath:   archPath,
		ActiveUsers:     20,
		ColdStubUsers:   5,
		Workers:         4,
		MaxBooksPerUser: 10,
		CompactWALBytes: -1,
		Seed:            42,
	})
	if err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if seedRes.ActiveUsers != 20 || seedRes.ColdStubUsers != 5 || seedRes.TotalUsers != 25 {
		t.Fatalf("unexpected seed counts: %+v", seedRes)
	}

	corpus, err := LoadCorpus(seedRes.CorpusPath)
	if err != nil {
		t.Fatalf("LoadCorpus(%s): %v", seedRes.CorpusPath, err)
	}
	if corpus.UserCount() != 25 {
		t.Fatalf("corpus.UserCount() = %d, want 25", corpus.UserCount())
	}
	if len(corpus.PopularWorks) == 0 || len(corpus.L1Queries) == 0 {
		t.Fatalf("expected L1 catalog pools populated: popular=%d l1_queries=%d",
			len(corpus.PopularWorks), len(corpus.L1Queries))
	}
	if len(corpus.L2Queries) == 0 || len(corpus.L2ISBNs) == 0 {
		t.Fatalf("expected L2 archive pools populated: l2_queries=%d l2_isbns=%d",
			len(corpus.L2Queries), len(corpus.L2ISBNs))
	}
	if len(corpus.AuthIndices) == 0 || len(corpus.MCPIndices) == 0 {
		t.Fatalf("expected AuthIndices and MCPIndices populated: auth=%d mcp=%d",
			len(corpus.AuthIndices), len(corpus.MCPIndices))
	}

	// 2. Start a real rate-limited web.Server bound to 127.0.0.1:0 so BaseURL
	// matches Origin checks exactly on a non-443 port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()

	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("store.Open seeded dir: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	arch, err := olarchive.Open(archPath)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("olarchive.Open: %v", err)
	}
	t.Cleanup(func() { _ = arch.Close() })

	var remoteHTTPCalls atomic.Int64
	noRemoteClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			remoteHTTPCalls.Add(1)
			panic(fmt.Sprintf("unexpected remote HTTP call: %s %s", r.Method, r.URL.String()))
		}),
	}

	// PBKDF2Iterations: 1000 only speeds up service.New's dummy hash; real user
	// passwords seeded by Seed() still verify at their embedded 210k iterations.
	svc := service.New(st, service.Options{PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(rootDir, "covers"),
		DisableRemote: true,
		HTTPClient:    noRemoteClient,
		OLArchive:     arch,
	})
	mcpSrv := mcp.New(svc, cat)
	webSrv, err := web.New(st, svc, cat, mcpSrv, web.Options{
		InsecureHTTP:     true,
		TrustProxy:       true,
		BaseURL:          baseURL,
		ImportDir:        filepath.Join(rootDir, "imports"),
		ImportWorkers:    1,
		ImportQueueSize:  8,
		DisableRateLimit: false,
	})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("web.New: %v", err)
	}

	httpSrv := &http.Server{
		Handler:           webSrv,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       150 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			serveErr <- err
		}
		close(serveErr)
	}()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		webSrv.Close()
		if err := <-serveErr; err != nil {
			t.Errorf("http server error: %v", err)
		}
		if got := remoteHTTPCalls.Load(); got != 0 {
			t.Errorf("expected 0 remote HTTP calls, got %d", got)
		}
	})

	// 3. Port 443 refusal (§6.1.5).
	t.Run("Port443Refusal", func(t *testing.T) {
		for _, badURL := range []string{
			"https://example.com",
			"https://example.com:443",
			"http://example.com:443",
		} {
			if _, _, err := ValidateBaseURL(badURL); err == nil {
				t.Errorf("ValidateBaseURL(%q) = nil, want error", badURL)
			}
		}
		if err := RunCanaryCheck(ctx, DriverConfig{BaseURL: "https://example.com", Corpus: corpus}); err == nil {
			t.Error("RunCanaryCheck accepted implicit port 443, want error")
		}
		if _, err := RunGate429(ctx, DriverConfig{BaseURL: "https://example.com:443"}); err == nil {
			t.Error("RunGate429 accepted explicit port 443, want error")
		}
	})

	// 4. Canary handshake (§6.1.5).
	t.Run("CanaryHandshake", func(t *testing.T) {
		if err := RunCanaryCheck(ctx, DriverConfig{BaseURL: baseURL, Corpus: corpus}); err != nil {
			t.Fatalf("RunCanaryCheck valid canary failed: %v", err)
		}
		badCorpus := *corpus
		badCorpus.Canary.SessionToken = "invalid-canary-token"
		if err := RunCanaryCheck(ctx, DriverConfig{BaseURL: baseURL, Corpus: &badCorpus}); err == nil {
			t.Fatal("RunCanaryCheck succeeded with invalid canary token, want error")
		}
		badHandle := *corpus
		badHandle.Canary.Handle = "wrong_canary_handle"
		if err := RunCanaryCheck(ctx, DriverConfig{BaseURL: baseURL, Corpus: &badHandle}); err == nil {
			t.Fatal("RunCanaryCheck succeeded with mismatched canary handle, want error")
		}
	})

	// 5. Direct L1 + L2 search fallback check (verifies e366cba end-to-end).
	t.Run("L1AndL2SearchFallback", func(t *testing.T) {
		client := &http.Client{Timeout: 5 * time.Second}
		cookie := corpus.SessionCookieName() + "=" + corpus.Canary.SessionToken
		cases := []struct {
			name    string
			query   string
			wantSub string
			ipIdx   uint32
		}{
			{name: "L1", query: "chronicle", wantSub: "Chronicle of Lantern Harbor", ipIdx: 2001},
			{name: "L2Title", query: e2eL2Title1, wantSub: e2eL2Title1, ipIdx: 2002},
			{name: "L2ISBN", query: e2eL2ISBN2, wantSub: e2eL2Title2, ipIdx: 2003},
		}
		for _, tc := range cases {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet,
				baseURL+"/add?q="+url.QueryEscape(tc.query), nil)
			if err != nil {
				t.Fatalf("%s build request: %v", tc.name, err)
			}
			req.Header.Set("Cookie", cookie)
			req.Header.Set("X-Forwarded-For", RFC2544IP(tc.ipIdx))
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s GET /add failed: %v", tc.name, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", tc.name, resp.StatusCode)
			}
			if !strings.Contains(string(body), tc.wantSub) {
				t.Errorf("%s body did not contain %q", tc.name, tc.wantSub)
			}
		}
	})

	// 7. Mixed workload smoke + JSONL capture for report round-trip.
	resultsJSONL := filepath.Join(t.TempDir(), "results.jsonl")
	t.Run("MixedWorkload", func(t *testing.T) {
		wl, err := NewWorkload("mixed", WorkloadConfig{
			Corpus:         corpus,
			ImportRows:     10,
			ImportCooldown: time.Hour,
		})
		if err != nil {
			t.Fatalf("NewWorkload(mixed): %v", err)
		}
		res, err := RunHTTP(ctx, DriverConfig{
			BaseURL:         baseURL,
			Mode:            ModeSession,
			SessionRate:     20,
			ReqsPerSession:  4,
			Duration:        400 * time.Millisecond,
			Interval:        100 * time.Millisecond,
			DisableThink:    true,
			MinUserInterval: -1,
			Corpus:          corpus,
			Seed:            101,
			JSONLPath:       resultsJSONL,
		}, wl)
		if err != nil {
			t.Fatalf("RunHTTP(mixed): %v", err)
		}
		assertNoErrorsOr5xx(t, "mixed", res)
		t.Logf("mixed: total=%d 2xx=%d 3xx=%d 4xx=%d rps=%.1f valid=%t reasons=%v",
			res.Status.Total, res.Status.Status2xx, res.Status.Status3xx, res.Status.Status4xx,
			res.RPS, res.Valid, res.InvalidReasons)
	})

	// 8. Targeted workload smoke checks (writes, mcp, import, login, anon).
	t.Run("TargetedWorkloads", func(t *testing.T) {
		t.Run("writes", func(t *testing.T) {
			wl, err := NewWorkload("writes", WorkloadConfig{Corpus: corpus})
			if err != nil {
				t.Fatalf("NewWorkload(writes): %v", err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := RunHTTP(runCtx, DriverConfig{
				BaseURL:    baseURL,
				Mode:       ModeClosed,
				Workers:    2,
				IPPoolSize: 500,
				Corpus:     corpus,
				Seed:       201,
			}, &limitWorkload{inner: wl, maxReqs: 24, cancel: cancel})
			if err != nil {
				t.Fatalf("RunHTTP(writes): %v", err)
			}
			assertNoErrorsOr5xx(t, "writes", res)
			if res.Status.Status3xx == 0 {
				t.Errorf("writes: expected 303 redirects, got Status3xx=0")
			}
		})

		t.Run("mcp", func(t *testing.T) {
			wl, err := NewWorkload("mcp", WorkloadConfig{Corpus: corpus})
			if err != nil {
				t.Fatalf("NewWorkload(mcp): %v", err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := RunHTTP(runCtx, DriverConfig{
				BaseURL:    baseURL,
				Mode:       ModeClosed,
				Workers:    2,
				IPPoolSize: 500,
				Corpus:     corpus,
				Seed:       202,
			}, &limitWorkload{inner: wl, maxReqs: 12, cancel: cancel})
			if err != nil {
				t.Fatalf("RunHTTP(mcp): %v", err)
			}
			assertNoErrorsOr5xx(t, "mcp", res)
			if res.Status.Status2xx == 0 {
				t.Errorf("mcp: expected 200 JSON-RPC responses, got Status2xx=0")
			}
		})

		t.Run("import", func(t *testing.T) {
			wl, err := NewWorkload("import", WorkloadConfig{
				Corpus:         corpus,
				ImportRows:     10,
				ImportCooldown: time.Hour,
			})
			if err != nil {
				t.Fatalf("NewWorkload(import): %v", err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := RunHTTP(runCtx, DriverConfig{
				BaseURL:    baseURL,
				Mode:       ModeClosed,
				Workers:    2,
				IPPoolSize: 500,
				Corpus:     corpus,
				Seed:       203,
			}, &limitWorkload{inner: wl, maxReqs: 4, cancel: cancel})
			if err != nil {
				t.Fatalf("RunHTTP(import): %v", err)
			}
			assertNoErrorsOr5xx(t, "import", res)
			if res.Status.Status3xx == 0 {
				t.Errorf("import: expected 303 redirects, got Status3xx=0")
			}
		})

		t.Run("login", func(t *testing.T) {
			wl, err := NewWorkload("login", WorkloadConfig{
				Corpus:          corpus,
				LoginIPPoolSize: 500,
			})
			if err != nil {
				t.Fatalf("NewWorkload(login): %v", err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := RunHTTP(runCtx, DriverConfig{
				BaseURL:    baseURL,
				Mode:       ModeClosed,
				Workers:    1,
				IPPoolSize: 500,
				Corpus:     corpus,
				Seed:       204,
			}, &limitWorkload{inner: wl, maxReqs: 2, cancel: cancel})
			if err != nil {
				t.Fatalf("RunHTTP(login): %v", err)
			}
			assertNoErrorsOr5xx(t, "login", res)
			if res.Status.Status3xx == 0 {
				t.Errorf("login: expected 303 redirects, got Status3xx=0")
			}
		})

		t.Run("anon", func(t *testing.T) {
			wl, err := NewWorkload("anon", WorkloadConfig{})
			if err != nil {
				t.Fatalf("NewWorkload(anon): %v", err)
			}
			runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := RunHTTP(runCtx, DriverConfig{
				BaseURL:    baseURL,
				Mode:       ModeClosed,
				Workers:    2,
				Anonymous:  true,
				SkipCanary: true,
				IPPoolSize: 500,
				Seed:       205,
			}, &limitWorkload{inner: wl, maxReqs: 24, cancel: cancel})
			if err != nil {
				t.Fatalf("RunHTTP(anon): %v", err)
			}
			assertNoErrorsOr5xx(t, "anon", res)
			if res.Status.Status2xx == 0 {
				t.Errorf("anon: expected 200 responses for / and /static/*, got Status2xx=0")
			}
		})
	})

	// 9. S0 429 sanity gate (§6.1.5) against a fresh rate-limited web.Server
	// instance so prior workload requests on RFC2544IP(0) cannot skew #61.
	t.Run("Gate429", func(t *testing.T) {
		gateLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen gate: %v", err)
		}
		gateBaseURL := "http://" + gateLn.Addr().String()
		gateWeb, err := web.New(st, svc, cat, mcpSrv, web.Options{
			InsecureHTTP:     true,
			TrustProxy:       true,
			BaseURL:          gateBaseURL,
			ImportDir:        filepath.Join(rootDir, "imports-gate"),
			ImportWorkers:    1,
			ImportQueueSize:  8,
			DisableRateLimit: false,
		})
		if err != nil {
			_ = gateLn.Close()
			t.Fatalf("web.New gate: %v", err)
		}
		gateHTTP := &http.Server{Handler: gateWeb, ReadHeaderTimeout: 5 * time.Second}
		gateDone := make(chan struct{})
		go func() {
			defer close(gateDone)
			_ = gateHTTP.Serve(gateLn)
		}()
		t.Cleanup(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = gateHTTP.Shutdown(shutdownCtx)
			gateWeb.Close()
			<-gateDone
		})

		res, err := RunGate429(ctx, DriverConfig{BaseURL: gateBaseURL})
		if err != nil {
			t.Fatalf("RunGate429 failed: %v (result: %+v)", err, res)
		}
		if !res.Passed {
			t.Fatalf("RunGate429 Passed=false: %+v", res)
		}
		if res.Phase1Count429 == 0 {
			t.Errorf("Phase1Count429 = 0, want > 0")
		}
		if res.Phase1Count5xx != 0 || res.Phase1Errors != 0 {
			t.Errorf("Phase1 5xx=%d errors=%d, want 0", res.Phase1Count5xx, res.Phase1Errors)
		}
		if res.Phase2Count429 != 0 || res.Phase2Count5xx != 0 || res.Phase2Errors != 0 {
			t.Errorf("Phase2 429=%d 5xx=%d errors=%d, want 0",
				res.Phase2Count429, res.Phase2Count5xx, res.Phase2Errors)
		}
		t.Logf("Gate429: first 429 at #%d (elapsed %v), phase1 429s=%d, phase2 429s=%d",
			res.First429At, res.First429Elapsed.Round(time.Millisecond), res.Phase1Count429, res.Phase2Count429)
	})

	// 10. JSONL + Report round-trip (§6.1.5).
	t.Run("ReportRoundTrip", func(t *testing.T) {
		reportPath := filepath.Join(t.TempDir(), "report.md")
		rep, err := GenerateReport(ReportConfig{
			ResultsPath: resultsJSONL,
			StageLabel:  "S0",
			OutputPath:  reportPath,
		})
		if err != nil {
			t.Fatalf("GenerateReport: %v", err)
		}
		if !rep.HasSummary {
			t.Error("expected rep.HasSummary == true")
		}
		if len(rep.Routes) == 0 {
			t.Error("expected non-empty rep.Routes")
		}
		md := rep.FormatMarkdown()
		for _, want := range []string{
			"S0",
			"## Run Summary",
			"## Per-Route Latency",
			"## Evidence-Based Tuning Recommendations",
		} {
			if !strings.Contains(md, want) {
				t.Errorf("report markdown missing %q", want)
			}
		}
		hasVerdict := strings.Contains(md, "VALID") || strings.Contains(md, "INVALID")
		if !hasVerdict {
			t.Error("report markdown missing VALID/INVALID verdict")
		}
		// Ensure at least one route row appears in the rendered table.
		if !strings.Contains(md, "| `"+rep.Routes[0].Route+"`") {
			t.Errorf("report markdown missing route row for %q", rep.Routes[0].Route)
		}
		diskBytes, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatalf("read written report %s: %v", reportPath, err)
		}
		if string(diskBytes) != md {
			t.Errorf("written report file differs from FormatMarkdown() output")
		}
	})

	// 10. Minimal WAL bench smoke test.
	t.Run("WALBenchSmoke", func(t *testing.T) {
		walDir := filepath.Join(t.TempDir(), "wal-bench")
		if err := os.MkdirAll(walDir, 0o755); err != nil {
			t.Fatalf("mkdir walDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(walDir, stressTestMarkerFile), []byte("wal-smoke\n"), 0o600); err != nil {
			t.Fatalf("write wal marker: %v", err)
		}
		wb, err := RunWALBench(ctx, WALBenchConfig{
			DataDir:          walDir,
			Scenarios:        []string{"floor"},
			Writers:          []int{1},
			Duration:         100 * time.Millisecond,
			UserPoolSize:     4,
			MaxResidentUsers: 16,
		})
		if err != nil {
			t.Fatalf("RunWALBench: %v", err)
		}
		if len(wb.Scenarios) != 1 {
			t.Fatalf("expected 1 wal-bench scenario, got %d", len(wb.Scenarios))
		}
		s := wb.Scenarios[0]
		if s.Ops == 0 {
			t.Errorf("wal-bench floor Ops = 0, want > 0")
		}
		if s.Errors != 0 {
			t.Errorf("wal-bench floor Errors = %d, want 0", s.Errors)
		}
		if s.DeltaWALSyncs == 0 {
			t.Errorf("wal-bench floor DeltaWALSyncs = 0, want > 0")
		}
		t.Logf("wal-bench floor: ops=%d syncs=%d avg_sync=%.3fms ops/s=%.1f",
			s.Ops, s.DeltaWALSyncs, s.AvgWALSyncMS, s.OpsPerSec)
	})
}
