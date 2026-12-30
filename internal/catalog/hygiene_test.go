package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.SetRGBA(0, 0, color.RGBA{R: 80, G: 130, B: 190, A: 255})
	var buf bytes.Buffer
	ok(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestScheduleEnsureWorkMetaAsyncDedupeCooldownAndClose(t *testing.T) {
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}

	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:   10,
			Title:       "L2 Book",
			Authors:     []string{"Author"},
			Description: "Hydrated from L2.",
			Subjects:    []string{"Fiction"},
		},
	}, olarchive.WriterOptions{DisableColdIndex: true})

	var err500Calls, miss404Calls, l3Calls atomic.Int32
	blockCh := make(chan struct{})
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/works/OL20W.json":
				l3Calls.Add(1)
				return mockJSON(http.StatusOK, `{"key":"/works/OL20W","title":"L3 Book","description":"Hydrated from L3.","subjects":["Mystery"]}`), nil
			case "/works/OL30W.json":
				miss404Calls.Add(1)
				return mockJSON(http.StatusNotFound, `{}`), nil
			case "/works/OL40W.json":
				err500Calls.Add(1)
				return mockJSON(http.StatusInternalServerError, `{}`), nil
			case "/works/OL50W.json", "/works/OL51W.json":
				select {
				case <-blockCh:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return mockJSON(http.StatusOK, `{"title":"Slow","description":"Slow desc.","subjects":["History"]}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		OLArchive:        arch,
		RemoteRatePerSec: 1000,
		SearchTimeout:    500 * time.Millisecond,
		Now:              nowFn,
	})
	defer func() { _ = c.Close() }()

	// Invalid IDs are ignored.
	if c.ScheduleEnsureWorkMeta(0) {
		t.Fatal("expected workID 0 to be rejected")
	}

	// L2 async hydration.
	wL2 := checked(st.PutWork(model.Work{Key: "/works/OL10W", Title: "L2 Book", Authors: []string{"Author"}}))(t)
	if !c.ScheduleEnsureWorkMeta(wL2.ID) {
		t.Fatal("expected L2 work to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		m, ok := st.GetWorkMeta(wL2.ID)
		return ok && m.Description == "Hydrated from L2." && len(m.Subjects) == 1
	})
	// Cooldown prevents immediate re-enqueue.
	if c.ScheduleEnsureWorkMeta(wL2.ID) {
		t.Fatal("expected completed L2 work to be in cooldown")
	}

	// L3 async hydration.
	wL3 := checked(st.PutWork(model.Work{Key: "/works/OL20W", Title: "L3 Book", Authors: []string{"Author"}}))(t)
	if !c.ScheduleEnsureWorkMeta(wL3.ID) {
		t.Fatal("expected L3 work to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		m, ok := st.GetWorkMeta(wL3.ID)
		return ok && m.Description == "Hydrated from L3." && len(m.Subjects) == 1
	})
	if l3Calls.Load() != 1 {
		t.Fatalf("expected 1 L3 call, got %d", l3Calls.Load())
	}

	// 404 cooldown (24h).
	w404 := checked(st.PutWork(model.Work{Key: "/works/OL30W", Title: "Missing", Authors: []string{"Author"}}))(t)
	if !c.ScheduleEnsureWorkMeta(w404.ID) {
		t.Fatal("expected 404 work to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return miss404Calls.Load() == 1
	})
	advance(1 * time.Hour)
	if c.ScheduleEnsureWorkMeta(w404.ID) {
		t.Fatal("expected 404 work to remain in 24h cooldown after 1h")
	}
	advance(23 * time.Hour)
	if !c.ScheduleEnsureWorkMeta(w404.ID) {
		t.Fatal("expected 404 work to retry after 24h cooldown")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return miss404Calls.Load() == 2
	})

	// 500 transient error cooldown (15m).
	w500 := checked(st.PutWork(model.Work{Key: "/works/OL40W", Title: "Error", Authors: []string{"Author"}}))(t)
	if !c.ScheduleEnsureWorkMeta(w500.ID) {
		t.Fatal("expected 500 work to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return err500Calls.Load() == 1
	})
	advance(5 * time.Minute)
	if c.ScheduleEnsureWorkMeta(w500.ID) {
		t.Fatal("expected 500 work to remain in 15m cooldown after 5m")
	}
	advance(10 * time.Minute)
	if !c.ScheduleEnsureWorkMeta(w500.ID) {
		t.Fatal("expected 500 work to retry after 15m cooldown")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return err500Calls.Load() == 2
	})

	// Bounded queue + deduplication while workers are blocked.
	wSlow1 := checked(st.PutWork(model.Work{Key: "/works/OL50W", Title: "Slow 1", Authors: []string{"Author"}}))(t)
	wSlow2 := checked(st.PutWork(model.Work{Key: "/works/OL51W", Title: "Slow 2", Authors: []string{"Author"}}))(t)
	if !c.ScheduleEnsureWorkMeta(wSlow1.ID) {
		t.Fatal("expected wSlow1 to enqueue")
	}
	if !c.ScheduleEnsureWorkMeta(wSlow2.ID) {
		t.Fatal("expected wSlow2 to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		c.metaBG.mu.Lock()
		n := len(c.metaBG.inFlight)
		c.metaBG.mu.Unlock()
		return n == workMetaWorkers
	})
	// Duplicate in-flight rejected.
	if c.ScheduleEnsureWorkMeta(wSlow1.ID) {
		t.Fatal("expected duplicate in-flight workID to return false")
	}
	// Fill queue to capacity; next distinct ID must fail without blocking.
	var queued int
	for i := range workMetaQueueSize + 5 {
		if c.ScheduleEnsureWorkMeta(uint32(10000 + i)) {
			queued++
		}
	}
	if queued != workMetaQueueSize {
		t.Fatalf("queued = %d, want %d", queued, workMetaQueueSize)
	}
	close(blockCh)
	ok(t, c.Close())
	// Close is idempotent and prevents further enqueues.
	ok(t, c.Close())
	if c.ScheduleEnsureWorkMeta(99999) {
		t.Fatal("expected enqueue after Close to return false")
	}

	// Closing a brand-new Catalog that never spawned workers is a clean no-op.
	idle, _, _, _, _ := setup(t, Options{DisableRemote: true})
	ok(t, idle.Close())
}

func TestResolveCoverSiblingFallbackWhenOwnCoverDead(t *testing.T) {
	validPNG := encodeTestPNG(t, 200, 300)
	tinyPNG := encodeTestPNG(t, 100, 150)

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/b/id/2001-M.jpg":
				return mockResp(http.StatusOK, "image/png", validPNG), nil
			case "/b/id/2002-M.jpg":
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			case "/b/id/2003-M.jpg":
				return mockResp(http.StatusOK, "image/png", tinyPNG), nil
			case "/b/id/2004-M.jpg":
				return mockResp(http.StatusOK, "image/png", validPNG), nil
			default:
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}
		}),
	}
	c, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})

	// Case 1: ed has non-zero dead 404 cover ID; sibling has cached cover on disk.
	w1 := checked(st.PutWork(model.Work{Title: "Cached Sibling", Authors: []string{"Author"}}))(t)
	goodSib := checked(st.PutEdition(model.Edition{WorkID: w1.ID, OpenLibraryCoverID: 2001}))(t)
	cached := checked(c.ResolveCover(t.Context(), goodSib.ID))(t)
	if cached.ContentType != "image/jpeg" {
		t.Fatalf("expected cached sibling cover, got %+v", cached)
	}
	deadEd := checked(st.PutEdition(model.Edition{WorkID: w1.ID, OpenLibraryCoverID: 2002}))(t)
	got := checked(c.ResolveCover(t.Context(), deadEd.ID))(t)
	if got.ContentType != "image/jpeg" || got.FilePath != cached.FilePath {
		t.Fatalf("dead cover ID did not fall back to cached sibling: got %+v want %+v", got, cached)
	}
	reloaded, _ := st.GetEdition(deadEd.ID)
	if reloaded.OpenLibraryCoverID != 2002 {
		t.Fatalf("dead cover ID overwritten: got %d, want 2002", reloaded.OpenLibraryCoverID)
	}

	// Case 2: ed has non-zero invalid (tiny) cover ID; sibling only exists remotely.
	w2 := checked(st.PutWork(model.Work{Title: "Remote Sibling", Authors: []string{"Author"}}))(t)
	invalidEd := checked(st.PutEdition(model.Edition{WorkID: w2.ID, OpenLibraryCoverID: 2003}))(t)
	_ = checked(st.PutEdition(model.Edition{WorkID: w2.ID, OpenLibraryCoverID: 2004}))(t)
	got2 := checked(c.ResolveCover(t.Context(), invalidEd.ID))(t)
	if got2.ContentType != "image/jpeg" || got2.FilePath == "" {
		t.Fatalf("invalid cover ID did not fall back to remote sibling: %+v", got2)
	}
}

func TestCoverNegativeCacheTTLAndGuards(t *testing.T) {
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}

	validPNG := encodeTestPNG(t, 200, 300)
	var hits404, hits500, hitsCancel, hitsPreview404 atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/b/id/3001-M.jpg":
				hits404.Add(1)
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			case "/b/id/3002-M.jpg":
				if hits500.Add(1) == 1 {
					return mockResp(http.StatusServiceUnavailable, "text/plain", nil), nil
				}
				return mockResp(http.StatusOK, "image/png", validPNG), nil
			case "/b/id/3003-M.jpg":
				hitsCancel.Add(1)
				return nil, context.Canceled
			case "/b/id/3004-S.jpg":
				hitsPreview404.Add(1)
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			default:
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}
		}),
	}
	c, st, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
		Now:              nowFn,
	})
	w := checked(st.PutWork(model.Work{Title: "NegCache", Authors: []string{"Author"}}))(t)

	// 404 is cached for 24h.
	e404 := checked(st.PutEdition(model.Edition{WorkID: w.ID, OpenLibraryCoverID: 3001}))(t)
	if res := checked(c.ResolveCover(t.Context(), e404.ID))(t); res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG fallback, got %+v", res)
	}
	if res := checked(c.ResolveCover(t.Context(), e404.ID))(t); res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG fallback, got %+v", res)
	}
	if hits404.Load() != 1 {
		t.Fatalf("expected 404 cover to be negatively cached (1 call), got %d", hits404.Load())
	}
	advance(23 * time.Hour)
	_ = checked(c.ResolveCover(t.Context(), e404.ID))(t)
	if hits404.Load() != 1 {
		t.Fatalf("expected 404 still cached at 23h, got %d calls", hits404.Load())
	}
	advance(2 * time.Hour)
	_ = checked(c.ResolveCover(t.Context(), e404.ID))(t)
	if hits404.Load() != 2 {
		t.Fatalf("expected 404 retried after 24h, got %d calls", hits404.Load())
	}

	// Transient 503 is cached for 5m, then succeeds on retry.
	e500 := checked(st.PutEdition(model.Edition{WorkID: w.ID, OpenLibraryCoverID: 3002}))(t)
	if res := checked(c.ResolveCover(t.Context(), e500.ID))(t); res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG on 503, got %+v", res)
	}
	_ = checked(c.ResolveCover(t.Context(), e500.ID))(t)
	if hits500.Load() != 1 {
		t.Fatalf("expected 503 cached for 5m (1 call), got %d", hits500.Load())
	}
	advance(6 * time.Minute)
	if res := checked(c.ResolveCover(t.Context(), e500.ID))(t); res.ContentType != "image/jpeg" {
		t.Fatalf("expected 503 retry to succeed after 5m, got %+v", res)
	}
	if hits500.Load() != 2 {
		t.Fatalf("expected 2 calls after 5m TTL expiry, got %d", hits500.Load())
	}

	// Caller cancel and rateWaitError must NOT poison negative cache.
	// Use a separate work so e500's newly cached sibling cover does not satisfy ResolveCover locally.
	wCancel := checked(st.PutWork(model.Work{Title: "Canceled Cover Book", Authors: []string{"Author"}}))(t)
	eCancel := checked(st.PutEdition(model.Edition{WorkID: wCancel.ID, OpenLibraryCoverID: 3003}))(t)
	if _, err := c.ResolveCover(t.Context(), eCancel.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cover err = %v, want context.Canceled", err)
	}
	if c.isCoverNegative("/b/id/3003-M.jpg?default=false") {
		t.Fatal("context.Canceled poisoned negative cache")
	}
	if hitsCancel.Load() != 1 {
		t.Fatalf("expected 1 canceled attempt, got %d", hitsCancel.Load())
	}
	if _, record := coverErrorNegTTL(context.Canceled); record {
		t.Fatal("context.Canceled must not be negatively cached")
	}
	if _, record := coverErrorNegTTL(rateWaitError{err: context.DeadlineExceeded}); record {
		t.Fatal("rateWaitError must not be negatively cached")
	}
	if _, record := coverErrorNegTTL(errOffline); record {
		t.Fatal("errOffline must not be negatively cached")
	}
	if ttl, record := coverErrorNegTTL(remoteStatus(http.StatusNotFound)); !record || ttl != coverNegTTLNotFound {
		t.Fatalf("404 ttl=%v record=%v, want %v true", ttl, record, coverNegTTLNotFound)
	}
	if ttl, record := coverErrorNegTTL(remoteStatus(http.StatusInternalServerError)); !record || ttl != coverNegTTLTransient {
		t.Fatalf("500 ttl=%v record=%v, want %v true", ttl, record, coverNegTTLTransient)
	}

	// Preview negative cache.
	if _, err := c.PreviewCoverByID(t.Context(), 3004); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("preview 404 err = %v, want ErrNotFound", err)
	}
	if _, err := c.PreviewCoverByID(t.Context(), 3004); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cached preview 404 err = %v, want ErrNotFound", err)
	}
	if hitsPreview404.Load() != 1 {
		t.Fatalf("expected preview 404 cached (1 call), got %d", hitsPreview404.Load())
	}

	// Bounded LRU cap on coverNeg.
	for i := range coverNegCacheSize + 20 {
		c.rememberCoverNegative(fmt.Sprintf("/b/id/cap-%d-M.jpg", i), coverNegTTLNotFound)
	}
	c.coverNeg.mu.Lock()
	negLen := len(c.coverNeg.entries)
	negListLen := c.coverNeg.lru.Len()
	c.coverNeg.mu.Unlock()
	if negLen != coverNegCacheSize || negListLen != coverNegCacheSize {
		t.Fatalf("coverNeg not bounded: map=%d list=%d want=%d", negLen, negListLen, coverNegCacheSize)
	}
}

func TestCoverDimensionAndAspectRatioGuards(t *testing.T) {
	cases := []struct {
		id     uint32
		w, h   int
		accept bool
	}{
		{4001, 149, 200, false}, // too narrow
		{4002, 150, 199, false}, // too short
		{4003, 120, 180, false}, // too small overall
		{4004, 800, 200, false}, // banner (ratio 4.0)
		{4005, 250, 250, false}, // square (ratio 1.0 > 0.98)
		{4006, 150, 500, false}, // too skinny (ratio 0.30 < 0.40)
		{4007, 150, 200, true},  // exact minimum boundary (ratio 0.75)
		{4008, 200, 300, true},  // standard 2:3 book cover
	}
	fixtures := make(map[string][]byte, len(cases)+1)
	for _, tc := range cases {
		fixtures[fmt.Sprintf("/b/id/%d-M.jpg", tc.id)] = encodeTestPNG(t, tc.w, tc.h)
	}
	// Small -S.jpg preview thumbnail must still be allowed.
	fixtures["/b/id/4099-S.jpg"] = encodeTestPNG(t, 60, 90)

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if body, ok := fixtures[r.URL.Path]; ok {
				return mockResp(http.StatusOK, "image/png", body), nil
			}
			return mockResp(http.StatusNotFound, "text/plain", nil), nil
		}),
	}
	c, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	for _, tc := range cases {
		w := checked(st.PutWork(model.Work{Title: fmt.Sprintf("Dim %dx%d", tc.w, tc.h), Authors: []string{"Author"}}))(t)
		ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, OpenLibraryCoverID: tc.id}))(t)
		res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
		gotJPEG := res.ContentType == "image/jpeg"
		if gotJPEG != tc.accept {
			t.Errorf("%dx%d: gotJPEG=%v, want %v (%+v)", tc.w, tc.h, gotJPEG, tc.accept, res)
		}
		if !tc.accept && !c.isCoverNegative(fmt.Sprintf("/b/id/%d-M.jpg?default=false", tc.id)) {
			t.Errorf("%dx%d: rejected cover should be negatively cached", tc.w, tc.h)
		}
	}

	preview := checked(c.PreviewCoverByID(t.Context(), 4099))(t)
	if len(preview) == 0 {
		t.Fatal("expected small -S.jpg preview thumbnail to be accepted")
	}
}

func TestProviderRateLimiterGatesAllCalls(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			switch r.URL.Path {
			case "/search.json":
				return mockJSON(http.StatusOK, `{"docs":[]}`), nil
			case "/works/OL1W/editions.json":
				return mockJSON(http.StatusOK, `{"entries":[]}`), nil
			case "/works/OL1W.json":
				return mockJSON(http.StatusOK, `{"key":"/works/OL1W","title":"T"}`), nil
			default:
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}
		}),
	}

	// Default rate must be <= 3 req/s (3).
	def, _, _, _, _ := setup(t, Options{HTTPClient: client})
	if def.opts.RemoteRatePerSec != defaultRemoteRatePerSec || def.opts.RemoteRatePerSec > 3 {
		t.Fatalf("default RemoteRatePerSec = %v, want %v (<=3)", def.opts.RemoteRatePerSec, defaultRemoteRatePerSec)
	}

	// Explicit override at 5 req/s (200ms spacing) gates non-import calls.
	c, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 5, SearchTimeout: 2 * time.Second})
	start := time.Now()
	_, err := c.SearchCombined(t.Context(), 0, "alpha", SearchOptions{IncludeRemote: true})
	ok(t, err)
	_, err = c.ListRemoteEditions(t.Context(), "/works/OL1W", 5)
	ok(t, err)
	w := checked(st.PutWork(model.Work{Key: "/works/OL1W", Title: "T", Authors: []string{"A"}}))(t)
	_, err = c.EnsureWorkMeta(t.Context(), w.ID)
	ok(t, err)
	elapsed := time.Since(start)
	if calls.Load() != 3 {
		t.Fatalf("expected 3 HTTP calls, got %d", calls.Load())
	}
	if elapsed < 350*time.Millisecond {
		t.Fatalf("3 calls finished in %v, expected rate-limiter spacing >= ~400ms", elapsed)
	}

	// Context cancellation while waiting on the limiter returns promptly.
	slow, _, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 0.2}) // 5s interval
	// Consume the first immediate slot.
	_, err = slow.SearchCombined(t.Context(), 0, "first", SearchOptions{IncludeRemote: true})
	ok(t, err)
	cancelCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	waitStart := time.Now()
	_, err = slow.ListRemoteEditions(cancelCtx, "/works/OL1W", 5)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled wait err = %v, want DeadlineExceeded", err)
	}
	if time.Since(waitStart) > 500*time.Millisecond {
		t.Fatalf("limiter wait cancellation took %v, expected prompt exit", time.Since(waitStart))
	}
}
