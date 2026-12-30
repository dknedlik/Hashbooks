package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

func encodeColoredPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	ok(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func serverHost(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	ok(t, err)
	return u.Host
}

func TestGoogleBooksCoverISBNRewriteZoomCacheAndZeroSecondCalls(t *testing.T) {
	const apiKey = "gb-test-secret-key-isbn-98765"
	validCover := encodeColoredPNG(t, 300, 450, color.RGBA{R: 30, G: 90, B: 170, A: 255})

	var coverCalls atomic.Int32
	var gotZoom atomic.Value
	var gotEdge atomic.Value
	var gotTLS atomic.Bool

	// TLS server ensures http:// -> https:// rewrite actually happens before dialing.
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coverCalls.Add(1)
		gotTLS.Store(r.TLS != nil)
		gotZoom.Store(r.URL.Query().Get("zoom"))
		gotEdge.Store(r.URL.Query().Get("edge"))
		if r.URL.Query().Get("key") != "" {
			t.Errorf("API key leaked to cover CDN request")
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(validCover)
	}))
	t.Cleanup(coverSrv.Close)

	coverHost := serverHost(t, coverSrv.URL)

	var apiCalls atomic.Int32
	var gotQuery atomic.Value
	var gotMaxResults atomic.Value
	var gotAPIKey atomic.Value
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		if r.URL.Path != "/books/v1/volumes" {
			http.NotFound(w, r)
			return
		}
		gotQuery.Store(r.URL.Query().Get("q"))
		gotMaxResults.Store(r.URL.Query().Get("maxResults"))
		gotAPIKey.Store(r.URL.Query().Get("key"))
		// Deliberately return http:// + edge=curl + zoom=1 to verify rewrite & upgrade.
		resp := googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "vol-dune",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Dune",
					Authors: []string{"Frank Herbert"},
					ImageLinks: googleBookImageLinks{
						Thumbnail:      "http://" + coverHost + "/books/content?id=vol-dune&printsec=frontcover&img=1&zoom=1&edge=curl&source=gbs_api",
						SmallThumbnail: "http://" + coverHost + "/books/content?id=vol-dune&printsec=frontcover&img=1&zoom=5&edge=curl&source=gbs_api",
					},
				},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(apiSrv.Close)

	var olCalls atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		olCalls.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(olSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     apiKey,
		GoogleBooksRatePerSec: 1000,
		RemoteRatePerSec:      1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})

	work := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		ISBN13:             "9780441172719",
		OpenLibraryCoverID: 9999,
	}))(t)

	// Concurrent ResolveCover calls should singleflight into 1 API + 1 cover download.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, err := c.ResolveCover(t.Context(), ed.ID)
			if err != nil || got.ContentType != "image/jpeg" {
				t.Errorf("concurrent ResolveCover = (%+v, %v)", got, err)
			}
		})
	}
	wg.Wait()

	if apiCalls.Load() != 1 {
		t.Fatalf("apiCalls = %d, want 1", apiCalls.Load())
	}
	if coverCalls.Load() != 1 {
		t.Fatalf("coverCalls = %d, want 1", coverCalls.Load())
	}
	if olCalls.Load() != 0 {
		t.Fatalf("olCalls = %d, want 0 (Google Books should run first)", olCalls.Load())
	}
	if gotQuery.Load() != "isbn:9780441172719" {
		t.Errorf("q = %v, want isbn:9780441172719", gotQuery.Load())
	}
	if gotMaxResults.Load() != "3" {
		t.Errorf("maxResults = %v, want 3", gotMaxResults.Load())
	}
	if gotAPIKey.Load() != apiKey {
		t.Errorf("key mismatch")
	}
	if !gotTLS.Load() {
		t.Errorf("expected https:// rewrite to dial TLS")
	}
	if gotEdge.Load() != "" {
		t.Errorf("edge param was not stripped: %q", gotEdge.Load())
	}
	if gotZoom.Load() != "2" {
		t.Errorf("zoom = %v, want 2", gotZoom.Load())
	}

	// Verify local content-addressed cache & persisted edition CoverSHA256.
	reloaded, found := st.GetEdition(ed.ID)
	if !found || reloaded.CoverSHA256 == ([32]byte{}) {
		t.Fatalf("edition CoverSHA256 was not persisted: %+v", reloaded)
	}
	digestHex := hex.EncodeToString(reloaded.CoverSHA256[:])
	wantPath := filepath.Join(c.opts.CoverDir, digestHex[:2], digestHex+".jpg")
	diskBytes := checked(os.ReadFile(wantPath))(t)
	if sha256.Sum256(diskBytes) != reloaded.CoverSHA256 {
		t.Fatalf("stored cover SHA256 mismatch")
	}
	cfg := checked(jpeg.DecodeConfig(bytes.NewReader(diskBytes)))(t)
	if cfg.Width != 300 || cfg.Height != 450 {
		t.Errorf("decoded cover dims = %dx%d, want 300x450", cfg.Width, cfg.Height)
	}

	// Second ResolveCover must hit local cache with ZERO HTTP calls.
	res2 := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if res2.ContentType != "image/jpeg" || res2.FilePath != wantPath || res2.SHA256Hex != digestHex {
		t.Fatalf("second ResolveCover = %+v, want cached %s", res2, wantPath)
	}
	if apiCalls.Load() != 1 || coverCalls.Load() != 1 || olCalls.Load() != 0 {
		t.Fatalf("second ResolveCover made HTTP calls: api=%d cover=%d ol=%d",
			apiCalls.Load(), coverCalls.Load(), olCalls.Load())
	}
}

func TestGoogleBooksZoom2FallbackToZoom1(t *testing.T) {
	validCover := encodeColoredPNG(t, 200, 300, color.RGBA{R: 15, G: 140, B: 80, A: 255})
	tinyCover := encodeColoredPNG(t, 80, 120, color.RGBA{R: 200, G: 200, B: 200, A: 255})

	var zooms []string
	var mu sync.Mutex
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z := r.URL.Query().Get("zoom")
		mu.Lock()
		zooms = append(zooms, z)
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		if z == "2" {
			// Return tiny placeholder for zoom=2 so code must fall back to zoom=1.
			_, _ = w.Write(tinyCover)
			return
		}
		_, _ = w.Write(validCover)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "vol-zoom",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Neuromancer",
					Authors: []string{"William Gibson"},
					ImageLinks: googleBookImageLinks{
						Thumbnail: "http://" + coverHost + "/books/content?id=vol-zoom&zoom=1&edge=curl",
					},
				},
			}},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-zoom",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})

	work := checked(st.PutWork(model.Work{Title: "Neuromancer", Authors: []string{"William Gibson"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, ISBN10: "0441569595"}))(t)

	res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if res.ContentType != "image/jpeg" {
		t.Fatalf("ResolveCover = %+v, want image/jpeg", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(zooms) != 2 || zooms[0] != "2" || zooms[1] != "1" {
		t.Fatalf("zoom attempts = %v, want [2 1]", zooms)
	}
}

func TestGoogleBooksTitleAuthorFallbackAndRejectsWrongAuthorAndDerivatives(t *testing.T) {
	validCover := encodeColoredPNG(t, 240, 360, color.RGBA{R: 120, G: 50, B: 90, A: 255})

	var coverRequests atomic.Int32
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coverRequests.Add(1)
		if r.URL.Path == "/good" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(validCover)
			return
		}
		t.Errorf("unexpected download of rejected candidate cover: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	var seenQueries []string
	var mu sync.Mutex
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		mu.Lock()
		seenQueries = append(seenQueries, q)
		mu.Unlock()
		if strings.Contains(q, "Wrong Author Book") {
			// Only returns a volume by a completely different author -> must be rejected.
			resp := googleBooksResponse{
				TotalItems: 1,
				Items: []googleBookVolume{{
					ID: "bad-author",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Wrong Author Book",
						Authors: []string{"Totally Different Writer"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/wrong-author",
						},
					},
				}},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		// Mix: (1) study guide derivative, (2) wrong author, (3) sequel title, (4) canonical match.
		resp := googleBooksResponse{
			TotalItems: 4,
			Items: []googleBookVolume{
				{
					ID: "deriv",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "The Left Hand of Darkness: Study Guide",
						Authors: []string{"Ursula K. Le Guin"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/deriv",
						},
					},
				},
				{
					ID: "wrong-author",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "The Left Hand of Darkness",
						Authors: []string{"Random Impostor"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/wrong",
						},
					},
				},
				{
					ID: "sequel",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Beyond the Left Hand of Darkness",
						Authors: []string{"Ursula K. Le Guin"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/sequel",
						},
					},
				},
				{
					ID: "canonical",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Left Hand of Darkness",
						Authors: []string{"Ursula Le Guin"},
						ImageLinks: googleBookImageLinks{
							Medium: "http://" + coverHost + "/good",
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-ta",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})

	// Case 1: Wrong author only -> rejected -> SVG fallback, 0 cover downloads.
	wBad := checked(st.PutWork(model.Work{Title: "Wrong Author Book", Authors: []string{"Expected Author"}}))(t)
	eBad := checked(st.PutEdition(model.Edition{WorkID: wBad.ID}))(t)
	resBad := checked(c.ResolveCover(t.Context(), eBad.ID))(t)
	if resBad.ContentType != "image/svg+xml" {
		t.Fatalf("wrong author cover was accepted: %+v", resBad)
	}
	if coverRequests.Load() != 0 {
		t.Fatalf("coverRequests = %d, want 0 for wrong author", coverRequests.Load())
	}

	// Case 2: No ISBN; parenthetical + subtitle cleaned; skips derivative/wrong-author/sequel and grabs canonical match.
	wGood := checked(st.PutWork(model.Work{
		Title:   "The Left Hand of Darkness: 50th Anniversary Edition (Hainish Cycle, #4)",
		Authors: []string{"Ursula K. Le Guin"},
	}))(t)
	eGood := checked(st.PutEdition(model.Edition{WorkID: wGood.ID}))(t)
	resGood := checked(c.ResolveCover(t.Context(), eGood.ID))(t)
	if resGood.ContentType != "image/jpeg" {
		t.Fatalf("canonical title+author fallback failed: %+v", resGood)
	}
	if coverRequests.Load() != 1 {
		t.Fatalf("coverRequests = %d, want 1", coverRequests.Load())
	}
	mu.Lock()
	lastQ := seenQueries[len(seenQueries)-1]
	mu.Unlock()
	if !strings.Contains(lastQ, `intitle:"The Left Hand of Darkness"`) || !strings.Contains(lastQ, `inauthor:"Ursula K. Le Guin"`) {
		t.Errorf("unexpected title+author query: %q", lastQ)
	}
}

func TestGoogleBooksFallbackToOpenLibraryOnMiss404AndBadDims(t *testing.T) {
	olCover := encodeColoredPNG(t, 220, 330, color.RGBA{R: 180, G: 90, B: 30, A: 255})
	tinyCover := encodeColoredPNG(t, 100, 120, color.RGBA{R: 50, G: 50, B: 50, A: 255})
	wideBadAspect := encodeColoredPNG(t, 300, 220, color.RGBA{R: 50, G: 50, B: 50, A: 255})

	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tiny":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyCover)
		case "/wide":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(wideBadAspect)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "9780000000002"):
			// Empty miss
			_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
		case strings.Contains(q, "9780000000019"):
			// API 404
			http.NotFound(w, r)
		case strings.Contains(q, "9780000000026"):
			// Bad dims (too tiny + bad aspect ratio)
			_ = json.NewEncoder(w).Encode(googleBooksResponse{
				TotalItems: 1,
				Items: []googleBookVolume{{
					ID: "bad-dims",
					VolumeInfo: googleBookVolumeInfo{
						Title: "Bad Dims Book",
						IndustryIdentifiers: []googleBookIndustryIdentifier{
							{Type: "ISBN_13", Identifier: "9780000000026"},
						},
						ImageLinks: googleBookImageLinks{
							Large:     "http://" + coverHost + "/tiny",
							Thumbnail: "http://" + coverHost + "/wide",
						},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
		}
	}))
	t.Cleanup(apiSrv.Close)

	var olHits atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		olHits.Add(1)
		if strings.HasPrefix(r.URL.Path, "/b/id/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(olCover)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(olSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     "test-key-fallback",
		GoogleBooksRatePerSec: 1000,
		RemoteRatePerSec:      1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})

	cases := []struct {
		name      string
		isbn13    string
		olCoverID uint32
	}{
		{"empty miss", "9780000000002", 501},
		{"http 404", "9780000000019", 502},
		{"bad dims", "9780000000026", 503},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := checked(st.PutWork(model.Work{Title: tc.name, Authors: []string{"Fallback Author"}}))(t)
			ed := checked(st.PutEdition(model.Edition{
				WorkID:             w.ID,
				ISBN13:             tc.isbn13,
				OpenLibraryCoverID: tc.olCoverID,
			}))(t)
			res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
			if res.ContentType != "image/jpeg" || res.FilePath == "" {
				t.Fatalf("%s: expected Open Library fallback JPEG, got %+v", tc.name, res)
			}
		})
	}
	if olHits.Load() < 3 {
		t.Fatalf("olHits = %d, want >= 3", olHits.Load())
	}
}

func TestGoogleBooksAPIKeyNeverLeaksInErrors(t *testing.T) {
	const secretKey = "AIzaSySuperSecretKeyValue+With/Special=Chars"

	// Closed server produces a connection-refused *url.Error containing the full URL with ?key=...
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	// Redirect server to evil host produces a CheckRedirect *url.Error containing the full URL with ?key=...
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("evil host must never be contacted")
	}))
	t.Cleanup(evilSrv.Close)

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal?key="+url.QueryEscape(secretKey), http.StatusFound)
	}))
	t.Cleanup(redirSrv.Close)

	assertNoKeyLeak := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected non-nil error")
		}
		msg := err.Error()
		for _, needle := range []string{secretKey, url.QueryEscape(secretKey), "SuperSecretKeyValue"} {
			if strings.Contains(msg, needle) {
				t.Fatalf("API key leaked in error string: %q", msg)
			}
		}
	}

	cDead, _, _, _, _ := setup(t, Options{
		GoogleBooksAPIKey:     secretKey,
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    deadURL,
	})
	_, err := cDead.fetchGoogleBooksVolumes(t.Context(), "isbn:9780441172719")
	assertNoKeyLeak(t, err)

	cRedir, _, _, _, _ := setup(t, Options{
		GoogleBooksAPIKey:     secretKey,
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    redirSrv.URL,
	})
	_, err = cRedir.fetchGoogleBooksVolumes(t.Context(), "isbn:9780441172719")
	assertNoKeyLeak(t, err)
	if !errors.Is(err, errOutsideGoogleAllowlist) {
		t.Fatalf("expected errOutsideGoogleAllowlist, got %v", err)
	}

	// Direct sanitizer check on raw, URL-escaped, and nested errors.
	rawErr := &url.Error{
		Op:  "Get",
		URL: "https://www.googleapis.com/books/v1/volumes?key=" + url.QueryEscape(secretKey) + "&q=isbn:123",
		Err: fmt.Errorf("upstream echoed %s and %s", secretKey, url.QueryEscape(secretKey)),
	}
	assertNoKeyLeak(t, sanitizeGoogleErr(rawErr, secretKey))
}

func TestGoogleBooksNegativeCacheSkipsRepeatCalls(t *testing.T) {
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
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

	var hits404, hitsMiss, hits429 atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "9781111111113"):
			hits404.Add(1)
			http.NotFound(w, r)
		case strings.Contains(q, "9782222222224"):
			hitsMiss.Add(1)
			_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
		case strings.Contains(q, "9783333333335"):
			hits429.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
		}
	}))
	t.Cleanup(apiSrv.Close)

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.NotFound(w, nil)
	}))
	t.Cleanup(olSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     "test-key-neg",
		GoogleBooksRatePerSec: 1000,
		RemoteRatePerSec:      1000,
		Now:                   nowFn,
		googleBooksBaseURL:    apiSrv.URL,
	})

	// 1) HTTP 404 -> cached for 24h (even with title+author present, stops on API error and caches all queries).
	w404 := checked(st.PutWork(model.Work{Title: "Missing 404", Authors: []string{"Author A"}}))(t)
	e404 := checked(st.PutEdition(model.Edition{WorkID: w404.ID, ISBN13: "9781111111113"}))(t)
	if res := checked(c.ResolveCover(t.Context(), e404.ID))(t); res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG, got %+v", res)
	}
	if res := checked(c.ResolveCover(t.Context(), e404.ID))(t); res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG, got %+v", res)
	}
	if hits404.Load() != 1 {
		t.Fatalf("hits404 = %d, want 1 (24h negative cache should skip repeat calls)", hits404.Load())
	}

	// 2) Empty miss -> cached for 24h.
	wMiss := checked(st.PutWork(model.Work{Title: "Missing Empty", Authors: []string{"Author B"}}))(t)
	eMiss := checked(st.PutEdition(model.Edition{WorkID: wMiss.ID, ISBN13: "9782222222224"}))(t)
	_ = checked(c.ResolveCover(t.Context(), eMiss.ID))(t)
	firstMissHits := hitsMiss.Load()
	if firstMissHits != 1 {
		t.Fatalf("firstMissHits = %d, want 1", firstMissHits)
	}
	_ = checked(c.ResolveCover(t.Context(), eMiss.ID))(t)
	if hitsMiss.Load() != firstMissHits {
		t.Fatalf("hitsMiss grew from %d to %d despite 24h negative cache", firstMissHits, hitsMiss.Load())
	}

	// 3) HTTP 429 transient -> cached for 5m, retries after 5m1s, while 404 stays cached until 24h.
	w429 := checked(st.PutWork(model.Work{Title: "Rate Limited", Authors: []string{"Author C"}}))(t)
	e429 := checked(st.PutEdition(model.Edition{WorkID: w429.ID, ISBN13: "9783333333335"}))(t)
	_ = checked(c.ResolveCover(t.Context(), e429.ID))(t)
	_ = checked(c.ResolveCover(t.Context(), e429.ID))(t)
	if hits429.Load() != 1 {
		t.Fatalf("hits429 = %d, want 1 before 5m expiry", hits429.Load())
	}

	advance(6 * time.Minute)
	_ = checked(c.ResolveCover(t.Context(), e429.ID))(t)
	if hits429.Load() != 2 {
		t.Fatalf("hits429 = %d, want 2 after 6m", hits429.Load())
	}
	// 404 must still be cached at 6m.
	_ = checked(c.ResolveCover(t.Context(), e404.ID))(t)
	if hits404.Load() != 1 {
		t.Fatalf("hits404 = %d at 6m, want 1", hits404.Load())
	}
	// After 24h, 404 negative cache expires.
	advance(24 * time.Hour)
	_ = checked(c.ResolveCover(t.Context(), e404.ID))(t)
	if hits404.Load() != 2 {
		t.Fatalf("hits404 = %d after 24h, want 2", hits404.Load())
	}
}

func TestGoogleBooksHostAllowlistRejectsRedirectToEvilHost(t *testing.T) {
	var evilHits atomic.Int32
	evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(encodeColoredPNG(t, 240, 360, color.RGBA{R: 255, G: 0, B: 0, A: 255}))
	}))
	t.Cleanup(evilSrv.Close)

	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/evil.jpg", http.StatusFound)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "redir",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Redirect Test",
					Authors: []string{"Author"},
					ImageLinks: googleBookImageLinks{
						Large: "http://" + coverHost + "/books/content?id=redir&zoom=1",
					},
				},
			}},
		})
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-redir",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost}, // evilSrv host is NOT allowlisted!
	})

	// Direct cover fetch rejects redirect to evil host.
	_, err := c.fetchGoogleCover(t.Context(), coverSrv.URL+"/books/content?id=redir&zoom=2")
	if !errors.Is(err, errOutsideGoogleAllowlist) {
		t.Fatalf("fetchGoogleCover redirect err = %v, want errOutsideGoogleAllowlist", err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("evil host was contacted %d times", evilHits.Load())
	}

	// End-to-end ResolveCover also refuses the redirected evil image and falls back to SVG.
	w := checked(st.PutWork(model.Work{Title: "Redirect Test", Authors: []string{"Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)
	res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if res.ContentType != "image/svg+xml" {
		t.Fatalf("expected SVG fallback after rejected redirect, got %+v", res)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("evil host was contacted %d times", evilHits.Load())
	}

	// Verify production allowlist rules strictly pin hosts & https with no port/userinfo.
	apiAllowed := []string{"https://www.googleapis.com/books/v1/volumes?q=isbn:123"}
	apiBlocked := []string{
		"http://www.googleapis.com/books/v1/volumes",
		"https://www.googleapis.com:443/books/v1/volumes",
		"https://user:pass@www.googleapis.com/books/v1/volumes",
		"https://books.google.com/books/content",
		"https://openlibrary.org/books/v1/volumes",
		"https://evil.example/books/v1/volumes",
	}
	for _, raw := range apiAllowed {
		u := checked(url.Parse(raw))(t)
		if err := validateGoogleAPIURL(u, nil); err != nil {
			t.Errorf("validateGoogleAPIURL(%q) = %v, want nil", raw, err)
		}
	}
	for _, raw := range apiBlocked {
		u := checked(url.Parse(raw))(t)
		if err := validateGoogleAPIURL(u, nil); err == nil {
			t.Errorf("validateGoogleAPIURL(%q) = nil, want error", raw)
		}
	}

	coverAllowed := []string{
		"https://books.google.com/books/content?id=1&zoom=2",
		"https://books.googleusercontent.com/books/content?id=1",
	}
	coverBlocked := []string{
		"http://books.google.com/books/content?id=1",
		"https://books.google.com:443/books/content?id=1",
		"https://user@books.google.com/books/content?id=1",
		"https://www.googleapis.com/books/content?id=1",
		"https://covers.openlibrary.org/b/id/1-M.jpg",
		"https://evil.example/cover.jpg",
	}
	for _, raw := range coverAllowed {
		u := checked(url.Parse(raw))(t)
		if err := validateGoogleCoverURL(u, nil); err != nil {
			t.Errorf("validateGoogleCoverURL(%q) = %v, want nil", raw, err)
		}
	}
	for _, raw := range coverBlocked {
		u := checked(url.Parse(raw))(t)
		if err := validateGoogleCoverURL(u, nil); err == nil {
			t.Errorf("validateGoogleCoverURL(%q) = nil, want error", raw)
		}
	}
}

func TestRefetchCoverReplacesCachedOLCoverAndPreservesOnFailure(t *testing.T) {
	olCover := encodeColoredPNG(t, 200, 300, color.RGBA{R: 190, G: 190, B: 190, A: 255})
	gbCover := encodeColoredPNG(t, 280, 420, color.RGBA{R: 25, G: 110, B: 210, A: 255})

	var gbFail atomic.Bool
	var olFail atomic.Bool

	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if gbFail.Load() {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(gbCover)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if gbFail.Load() {
			_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
			return
		}
		_ = json.NewEncoder(w).Encode(googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "refetch-vol",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Dune",
					Authors: []string{"Frank Herbert"},
					ImageLinks: googleBookImageLinks{
						Large: "http://" + coverHost + "/books/content?id=refetch&zoom=1",
					},
				},
			}},
		})
	}))
	t.Cleanup(apiSrv.Close)

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if olFail.Load() {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(olCover)
	}))
	t.Cleanup(olSrv.Close)

	// Start without Google Books key to seed an old OL cover in local cache.
	cNoGB, st, svc, _, _ := setup(t, Options{
		HTTPClient:         coverSrv.Client(),
		CoversBaseURL:      olSrv.URL,
		OpenLibraryBaseURL: olSrv.URL,
		RemoteRatePerSec:   1000,
	})
	w := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed := checked(st.PutEdition(model.Edition{
		WorkID:             w.ID,
		ISBN13:             "9780441172719",
		OpenLibraryCoverID: 777,
	}))(t)
	oldRes := checked(cNoGB.ResolveCover(t.Context(), ed.ID))(t)
	if oldRes.ContentType != "image/jpeg" {
		t.Fatalf("seed OL cover failed: %+v", oldRes)
	}
	ed, _ = st.GetEdition(ed.ID)
	oldDigest := ed.CoverSHA256
	oldHex := hex.EncodeToString(oldDigest[:])

	// Re-open catalog with Google Books enabled.
	c := New(st, svc, Options{
		CoverDir:              cNoGB.opts.CoverDir,
		HTTPClient:            coverSrv.Client(),
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     "test-key-refetch",
		GoogleBooksRatePerSec: 1000,
		RemoteRatePerSec:      1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})
	installDeterministicAppleMiss(c)
	t.Cleanup(func() { _ = c.Close() })

	// Normal ResolveCover keeps cached OL cover without calling Google Books.
	kept := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if kept.SHA256Hex != oldHex {
		t.Fatalf("ResolveCover replaced cached cover unexpectedly: got %s want %s", kept.SHA256Hex, oldHex)
	}

	// RefetchCover when BOTH Google Books and OL fail must preserve existing CoverSHA256!
	gbFail.Store(true)
	olFail.Store(true)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("RefetchCover failure err = %v, want store.ErrNotFound", err)
	}
	afterFail, _ := st.GetEdition(ed.ID)
	if afterFail.CoverSHA256 != oldDigest {
		t.Fatalf("RefetchCover overwrote existing CoverSHA256 on failure")
	}

	// RefetchCover when Google Books succeeds replaces the old OL cover with the new GB cover!
	gbFail.Store(false)
	newHex, err := c.RefetchCover(t.Context(), ed)
	if err != nil {
		t.Fatalf("RefetchCover failed: %v", err)
	}
	if newHex == "" || newHex == oldHex {
		t.Fatalf("RefetchCover digest = %q, want new digest different from %q", newHex, oldHex)
	}
	afterSuccess, _ := st.GetEdition(ed.ID)
	if hex.EncodeToString(afterSuccess.CoverSHA256[:]) != newHex {
		t.Fatalf("persisted CoverSHA256 = %x, want %s", afterSuccess.CoverSHA256, newHex)
	}

	// Subsequent ResolveCover serves the new Google Books cover from disk.
	finalRes := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if finalRes.SHA256Hex != newHex {
		t.Fatalf("ResolveCover after RefetchCover = %s, want %s", finalRes.SHA256Hex, newHex)
	}
}

func TestExtractGoogleCoverURLsOrderAndNormalization(t *testing.T) {
	urls := extractGoogleCoverURLs(googleBookImageLinks{
		Large:          "http://books.google.com/books/content?id=1&zoom=3&edge=curl",
		Medium:         "https://books.google.com/books/content?id=1&zoom=2",
		Small:          "http://books.googleusercontent.com/books/content?id=2&edge=curl",
		Thumbnail:      "javascript:alert(1)",
		SmallThumbnail: "ftp://books.google.com/invalid",
	})
	want := []string{
		"https://books.google.com/books/content?id=1&zoom=2",
		"https://books.google.com/books/content?id=1&zoom=1",
		"https://books.googleusercontent.com/books/content?id=2",
	}
	if len(urls) != len(want) {
		t.Fatalf("extractGoogleCoverURLs = %v, want %v", urls, want)
	}
	for i := range want {
		if urls[i] != want[i] {
			t.Errorf("urls[%d] = %q, want %q", i, urls[i], want[i])
		}
	}
}

func TestGoogleBooksContextCanceledNotNegativelyCached(t *testing.T) {
	var hits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		GoogleBooksAPIKey:     "test-key-cancel",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
	})
	w := checked(st.PutWork(model.Work{Title: "Cancel Book", Authors: []string{"Cancel Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ResolveCover(ctx, ed.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if c.isCoverNegative("gb:isbn:9780441172719") {
		t.Fatal("canceled request must not populate negative cache")
	}
	_ = hits.Load()
}

func TestGoogleBooksSaturatedRateLimiterBoundsWaitAndFallsBackToOL(t *testing.T) {
	olCover := encodeColoredPNG(t, 220, 330, color.RGBA{R: 40, G: 130, B: 200, A: 255})

	var gbCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gbCalls.Add(1)
		_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
	}))
	t.Cleanup(apiSrv.Close)

	var olCalls atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		olCalls.Add(1)
		if strings.HasPrefix(r.URL.Path, "/b/id/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(olCover)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(olSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     "test-key-saturated",
		GoogleBooksRatePerSec: 1,
		RemoteRatePerSec:      1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleQueueTimeout:    40 * time.Millisecond,
	})

	// Saturate googleRate far into the future so an unbounded wait would hang for 1h.
	c.googleRate.mu.Lock()
	c.googleRate.next = time.Now().Add(time.Hour)
	c.googleRate.mu.Unlock()

	w := checked(st.PutWork(model.Work{Title: "Saturated Book", Authors: []string{"Test Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{
		WorkID:             w.ID,
		ISBN13:             "9780441172719",
		OpenLibraryCoverID: 777,
	}))(t)

	start := time.Now()
	res, err := c.ResolveCover(t.Context(), ed.ID)
	elapsed := time.Since(start)
	ok(t, err)
	if elapsed > 2*time.Second {
		t.Fatalf("ResolveCover took %v on saturated googleRate; expected bounded queue wait", elapsed)
	}
	if res.ContentType != "image/jpeg" || res.FilePath == "" {
		t.Fatalf("expected Open Library fallback JPEG, got %+v", res)
	}
	if gbCalls.Load() != 0 {
		t.Fatalf("gbCalls = %d, want 0 (should time out in limiter before hitting Google API)", gbCalls.Load())
	}
	if olCalls.Load() == 0 {
		t.Fatal("expected Open Library fallback to be called")
	}
	if c.isCoverNegative("gb:isbn:9780441172719") {
		t.Fatal("rateWaitError timeout must not poison Google Books negative cache")
	}

	// Verify detached flightCtx after caller cancellation also exits promptly via googleQueueTimeout.
	// Use a separate work so ed's newly cached sibling cover does not satisfy ResolveCover locally.
	w2 := checked(st.PutWork(model.Work{Title: "Saturated Book Two", Authors: []string{"Test Author"}}))(t)
	ed2 := checked(st.PutEdition(model.Edition{
		WorkID: w2.ID,
		ISBN13: "9780441569595",
	}))(t)
	cancelCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	res2, err := c.ResolveCover(cancelCtx, ed2.ID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled caller res=%+v err = %v, want context.DeadlineExceeded", res2, err)
	}
	// Wait briefly past googleQueueTimeout and verify flight slot was cleaned up.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		c.googleCovers.mu.Lock()
		active := len(c.googleCovers.calls)
		c.googleCovers.mu.Unlock()
		if active == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.googleCovers.mu.Lock()
	active := len(c.googleCovers.calls)
	c.googleCovers.mu.Unlock()
	if active != 0 {
		t.Fatalf("detached Google cover flight leaked after caller cancel: active=%d", active)
	}
}

func TestGoogleBooksTitleAuthorKeyIsolatesDerivativesAlternatesAndAuthors(t *testing.T) {
	keyOf := func(t *testing.T, ed model.Edition, w model.Work) string {
		t.Helper()
		qs := googleBooksQueries(ed, w)
		for _, q := range qs {
			if !q.isISBN {
				return q.negKey
			}
		}
		t.Fatalf("no title/author query generated for ed=%+v work=%+v", ed, w)
		return ""
	}

	kDune := keyOf(t, model.Edition{}, model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}})
	kDuneNorm := keyOf(t, model.Edition{}, model.Work{Title: "  DUNE ", Authors: []string{"  frank   herbert "}})
	if kDune != kDuneNorm {
		t.Fatalf("normalized equivalent keys differed: %q vs %q", kDune, kDuneNorm)
	}

	kDuneAdapt := keyOf(t, model.Edition{}, model.Work{Title: "Dune (adaptation)", Authors: []string{"Frank Herbert"}})
	if kDune == kDuneAdapt {
		t.Fatalf("Dune and Dune (adaptation) must not share key: %q", kDune)
	}

	kDuneCoAuthor := keyOf(t, model.Edition{}, model.Work{Title: "Dune", Authors: []string{"Frank Herbert", "Brian Herbert"}})
	if kDune == kDuneCoAuthor {
		t.Fatalf("sole-author and co-authored Dune must not share key: %q", kDune)
	}
	kDuneSwapped := keyOf(t, model.Edition{}, model.Work{Title: "Dune", Authors: []string{"Brian Herbert", "Frank Herbert"}})
	if kDuneCoAuthor == kDuneSwapped {
		t.Fatalf("different primary author order must not share key: %q", kDuneCoAuthor)
	}

	kBlood := keyOf(t, model.Edition{}, model.Work{Title: "Blood Royal", Authors: []string{"Alexandre Dumas"}})
	kBloodAlt := keyOf(t, model.Edition{}, model.Work{Title: "Blood Royal: Or, The Son of Milady", Authors: []string{"Alexandre Dumas"}})
	if kBlood == kBloodAlt {
		t.Fatalf("title with alternate title must not share key with plain title: %q", kBlood)
	}

	// End-to-end: Google returns ONLY a "Dune (adaptation)" volume.
	// Resolving "Dune" must reject it and negatively cache ONLY "Dune",
	// leaving "Dune (adaptation)" free to resolve its cover without cross-contamination.
	adaptCover := encodeColoredPNG(t, 240, 360, color.RGBA{R: 170, G: 60, B: 40, A: 255})
	var coverCalls atomic.Int32
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		coverCalls.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(adaptCover)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	var apiCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiCalls.Add(1)
		_ = json.NewEncoder(w).Encode(googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "dune-adapt",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Dune (adaptation)",
					Authors: []string{"Frank Herbert"},
					ImageLinks: googleBookImageLinks{
						Large: "http://" + coverHost + "/books/content?id=dune-adapt",
					},
				},
			}},
		})
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-isolate",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})

	wCanonical := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	edCanonical := checked(st.PutEdition(model.Edition{WorkID: wCanonical.ID}))(t)

	wAdapt := checked(st.PutWork(model.Work{Title: "Dune (adaptation)", Authors: []string{"Frank Herbert"}}))(t)
	edAdapt := checked(st.PutEdition(model.Edition{WorkID: wAdapt.ID}))(t)

	// 1. Canonical "Dune" rejects the adaptation volume -> SVG fallback & negative cache for "Dune".
	resCanon := checked(c.ResolveCover(t.Context(), edCanonical.ID))(t)
	if resCanon.ContentType != "image/svg+xml" {
		t.Fatalf("canonical Dune accepted adaptation cover: %+v", resCanon)
	}
	if coverCalls.Load() != 0 {
		t.Fatalf("coverCalls = %d after canonical Dune miss, want 0", coverCalls.Load())
	}
	if !c.isCoverNegative(kDune) {
		t.Fatal("expected canonical Dune key to be negatively cached")
	}
	if c.isCoverNegative(kDuneAdapt) {
		t.Fatal("canonical Dune miss poisoned Dune (adaptation) negative cache")
	}

	// 2. "Dune (adaptation)" must NOT be blocked by "Dune"'s negative cache and resolves its cover.
	resAdapt := checked(c.ResolveCover(t.Context(), edAdapt.ID))(t)
	if resAdapt.ContentType != "image/jpeg" {
		t.Fatalf("Dune (adaptation) ResolveCover = %+v, want image/jpeg", resAdapt)
	}
	if apiCalls.Load() != 2 || coverCalls.Load() != 1 {
		t.Fatalf("expected 2 API calls and 1 cover download, got api=%d cover=%d", apiCalls.Load(), coverCalls.Load())
	}

	// 3. Re-checking another canonical "Dune" edition must still hit "Dune"'s negative cache (not inherit adaptation cover).
	edCanonical2 := checked(st.PutEdition(model.Edition{WorkID: wCanonical.ID}))(t)
	resCanon2 := checked(c.ResolveCover(t.Context(), edCanonical2.ID))(t)
	if resCanon2.ContentType != "image/svg+xml" {
		t.Fatalf("second canonical Dune edition = %+v, want SVG", resCanon2)
	}
	if apiCalls.Load() != 2 {
		t.Fatalf("apiCalls = %d, want 2 (second canonical Dune should use Dune negative cache)", apiCalls.Load())
	}
}

func TestGoogleVolumeMatchesISBNVerification(t *testing.T) {
	// Dune: ISBN-13 = 9780441172719, equivalent ISBN-10 = 0441172717.
	// Mismatched ISBN-13 = 9780140449266 (The Odyssey).
	qISBN13 := googleCoverQuery{q: "isbn:9780441172719", negKey: "gb:isbn:9780441172719", isbn: "9780441172719", isISBN: true}
	qISBN10 := googleCoverQuery{q: "isbn:0441172717", negKey: "gb:isbn:0441172717", isbn: "0441172717", isISBN: true}
	qTitle := googleCoverQuery{q: `intitle:"The Monk and the Hangman's Daughter" inauthor:"Ambrose Bierce"`, isISBN: false}

	cases := []struct {
		name        string
		vol         googleBookVolume
		q           googleCoverQuery
		targetTitle string
		workAuthors []string
		want        bool
	}{
		{
			name: "matching ISBN-13",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Dune",
				Authors: []string{"Frank Herbert"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "978-0-441-17271-9"},
				},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        true,
		},
		{
			name: "matching ISBN-10 for ISBN-13 query",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title: "Dune",
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_10", Identifier: "0-441-17271-7"},
				},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        true,
		},
		{
			name: "matching ISBN-13 for ISBN-10 query",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title: "Dune",
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780441172719"},
				},
			}},
			q:           qISBN10,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        true,
		},
		{
			name: "mismatched ISBN with different title and author rejected",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "The Odyssey",
				Authors: []string{"Homer"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780140449266"},
				},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        false,
		},
		{
			name: "mismatched ISBN with empty target title/authors rejected",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Dune",
				Authors: []string{"Frank Herbert"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780140449266"},
				},
			}},
			q:           qISBN13,
			targetTitle: "",
			workAuthors: nil,
			want:        false,
		},
		{
			name: "missing industryIdentifiers falls back to matching title and author",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Dune",
				Authors: []string{"Frank Herbert"},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        true,
		},
		{
			name: "missing industryIdentifiers rejects mismatched author",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Dune",
				Authors: []string{"Impostor Author"},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        false,
		},
		{
			name: "comprehensive summary and analysis rejected for title query",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "A Comprehensive Summary and Analysis of The Monk and the Hangman's Daughter",
				Authors: []string{"Ambrose Bierce"},
			}},
			q:           qTitle,
			targetTitle: "The Monk and the Hangman's Daughter",
			workAuthors: []string{"Ambrose Bierce"},
			want:        false,
		},
		{
			name: "comprehensive summary and analysis rejected even with matching ISBN",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "A Comprehensive Summary and Analysis of The Monk and the Hangman's Daughter",
				Authors: []string{"Ambrose Bierce"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780441172719"},
				},
			}},
			q:           qISBN13,
			targetTitle: "The Monk and the Hangman's Daughter",
			workAuthors: []string{"Ambrose Bierce"},
			want:        false,
		},
		{
			name: "summary prefix without analysis rejected",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Summary of The Monk and the Hangman's Daughter",
				Authors: []string{"Ambrose Bierce"},
			}},
			q:           qTitle,
			targetTitle: "The Monk and the Hangman's Daughter",
			workAuthors: []string{"Ambrose Bierce"},
			want:        false,
		},
		{
			name: "cliffnotes companion rejected",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "CliffNotes on The Monk and the Hangman's Daughter",
				Authors: []string{"Ambrose Bierce"},
			}},
			q:           qTitle,
			targetTitle: "The Monk and the Hangman's Daughter",
			workAuthors: []string{"Ambrose Bierce"},
			want:        false,
		},
		{
			name: "canonical title passes",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "The Monk and the Hangman's Daughter",
				Authors: []string{"Ambrose Bierce"},
			}},
			q:           qTitle,
			targetTitle: "The Monk and the Hangman's Daughter",
			workAuthors: []string{"Ambrose Bierce"},
			want:        true,
		},
		{
			name: "normal title with summary word not falsely dropped",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Summary Justice",
				Authors: []string{"John Doe"},
			}},
			q:           googleCoverQuery{isISBN: false},
			targetTitle: "Summary Justice",
			workAuthors: []string{"John Doe"},
			want:        true,
		},
		{
			name: "normal edition with reader's guide subtitle not falsely dropped",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:    "The Left Hand of Darkness",
				Subtitle: "With a Reader's Guide",
				Authors:  []string{"Ursula K. Le Guin"},
			}},
			q:           googleCoverQuery{isISBN: false},
			targetTitle: "The Left Hand of Darkness",
			workAuthors: []string{"Ursula K. Le Guin"},
			want:        true,
		},
		{
			name: "explicit summary query still matches summary candidate",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "A Comprehensive Summary and Analysis of The Monk and the Hangman's Daughter",
				Authors: []string{"Study Author"},
			}},
			q:           googleCoverQuery{isISBN: false},
			targetTitle: "A Comprehensive Summary and Analysis of The Monk and the Hangman's Daughter",
			workAuthors: []string{"Study Author"},
			want:        true,
		},
		{
			name: "conflicting ISBN with matching title and author rejected",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "Dune",
				Authors: []string{"Frank Herbert"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780140449266"},
				},
			}},
			q:           qISBN13,
			targetTitle: "Dune",
			workAuthors: []string{"Frank Herbert"},
			want:        false,
		},
		{
			name: "legitimate nonfiction complete guide with exact ISBN passes",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "A Complete Guide to Go",
				Authors: []string{"Jane Programmer"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780441172719"},
				},
			}},
			q:           qISBN13,
			targetTitle: "A Complete Guide to Go",
			workAuthors: []string{"Jane Programmer"},
			want:        true,
		},
		{
			name: "legitimate nonfiction comprehensive guide with exact ISBN passes",
			vol: googleBookVolume{VolumeInfo: googleBookVolumeInfo{
				Title:   "A Comprehensive Guide to PostgreSQL",
				Authors: []string{"Jane Programmer"},
				IndustryIdentifiers: []googleBookIndustryIdentifier{
					{Type: "ISBN_13", Identifier: "9780441172719"},
				},
			}},
			q:           qISBN13,
			targetTitle: "A Comprehensive Guide to PostgreSQL",
			workAuthors: []string{"Jane Programmer"},
			want:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := googleVolumeMatches(tc.vol, tc.q, tc.targetTitle, tc.workAuthors); got != tc.want {
				t.Fatalf("googleVolumeMatches() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGoogleBooksConflictingAndAbsentISBNDoNotBeatExactISBN(t *testing.T) {
	exactCover := encodeColoredPNG(t, 240, 360, color.RGBA{R: 35, G: 120, B: 210, A: 255})
	absentCover := encodeColoredPNG(t, 240, 360, color.RGBA{R: 200, G: 120, B: 30, A: 255})

	var requested []string
	var mu sync.Mutex
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/exact":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(exactCover)
		case "/absent":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(absentCover)
		default:
			t.Errorf("unexpected download of conflicting-ISBN cover: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(googleBooksResponse{
			TotalItems: 3,
			Items: []googleBookVolume{
				{
					// Earlier volume with conflicting ISBN but matching title & author -> must be rejected!
					ID: "vol-conflict",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Dune",
						Authors: []string{"Frank Herbert"},
						IndustryIdentifiers: []googleBookIndustryIdentifier{
							{Type: "ISBN_13", Identifier: "9780140449266"},
						},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/conflict",
						},
					},
				},
				{
					// Middle volume with absent ISBN and matching title & author -> must rank behind exact ISBN!
					ID: "vol-absent",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Dune",
						Authors: []string{"Frank Herbert"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/absent",
						},
					},
				},
				{
					// Later volume with exact matching ISBN -> must be preferred first!
					ID: "vol-exact",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Dune",
						Authors: []string{"Frank Herbert"},
						IndustryIdentifiers: []googleBookIndustryIdentifier{
							{Type: "ISBN_13", Identifier: "9780441172719"},
						},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/exact",
						},
					},
				},
			},
		})
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-isbn-rank",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})
	w := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)

	res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if res.ContentType != "image/jpeg" || res.FilePath == "" {
		t.Fatalf("ResolveCover = %+v, want exact-ISBN JPEG cover", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requested) != 1 || requested[0] != "/exact" {
		t.Fatalf("cover download requests = %v, want [/exact] only", requested)
	}
}

func TestGoogleBooksPlaceholderFallsThroughToNextCandidateAndOL(t *testing.T) {
	realCover := encodeMinimalistCoverPNG(t, 240, 360)

	var zooms []string
	var mu sync.Mutex
	coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/googlebooks/images/no_cover_thumb.gif" {
			t.Errorf("no_cover_thumb URL should be skipped before requesting: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/googlebooks/images/no_cover_thumb_redir.gif" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(realCover)
			return
		}
		z := r.URL.Query().Get("zoom")
		mu.Lock()
		zooms = append(zooms, z)
		mu.Unlock()
		if z == "2" {
			// zoom=2 redirects to no_cover_thumb -> rejected by fetchGoogleCover, falls through to zoom=1.
			http.Redirect(w, r, "/googlebooks/images/no_cover_thumb_redir.gif", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(realCover)
	}))
	t.Cleanup(coverSrv.Close)
	coverHost := serverHost(t, coverSrv.URL)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "vol-ph",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Dune",
					Authors: []string{"Frank Herbert"},
					IndustryIdentifiers: []googleBookIndustryIdentifier{
						{Type: "ISBN_13", Identifier: "9780441172719"},
					},
					ImageLinks: googleBookImageLinks{
						Large:     "http://" + coverHost + "/googlebooks/images/no_cover_thumb.gif",
						Thumbnail: "http://" + coverHost + "/books/content?id=vol-ph&zoom=1",
					},
				},
			}},
		})
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:            coverSrv.Client(),
		GoogleBooksAPIKey:     "test-key-placeholder",
		GoogleBooksRatePerSec: 1000,
		googleBooksBaseURL:    apiSrv.URL,
		googleCoverAllowHosts: []string{coverHost},
	})
	w := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)

	res := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	if res.ContentType != "image/jpeg" || res.FilePath == "" {
		t.Fatalf("ResolveCover = %+v, want image/jpeg from zoom=1 fallback", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(zooms) != 2 || zooms[0] != "2" || zooms[1] != "1" {
		t.Fatalf("zoom attempts = %v, want [2 1]", zooms)
	}
}

func TestRefetchCoverSingleflightAndBoundedDeadline(t *testing.T) {
	t.Run("singleflight_coalesces_concurrent_refetches", func(t *testing.T) {
		gbCover := encodeColoredPNG(t, 280, 420, color.RGBA{R: 40, G: 130, B: 210, A: 255})
		var apiCalls atomic.Int32
		var coverCalls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})

		coverSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			coverCalls.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(gbCover)
		}))
		t.Cleanup(coverSrv.Close)
		coverHost := serverHost(t, coverSrv.URL)

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if apiCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			_ = json.NewEncoder(w).Encode(googleBooksResponse{
				TotalItems: 1,
				Items: []googleBookVolume{{
					ID: "sf-vol",
					VolumeInfo: googleBookVolumeInfo{
						Title:   "Dune",
						Authors: []string{"Frank Herbert"},
						ImageLinks: googleBookImageLinks{
							Large: "http://" + coverHost + "/books/content?id=sf&zoom=1",
						},
					},
				}},
			})
		}))
		t.Cleanup(apiSrv.Close)

		olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, nil)
		}))
		t.Cleanup(olSrv.Close)

		c, st, _, _, _ := setup(t, Options{
			HTTPClient:            coverSrv.Client(),
			CoversBaseURL:         olSrv.URL,
			OpenLibraryBaseURL:    olSrv.URL,
			GoogleBooksAPIKey:     "test-key-sf",
			GoogleBooksRatePerSec: 1000,
			RemoteRatePerSec:      1000,
			googleBooksBaseURL:    apiSrv.URL,
			googleCoverAllowHosts: []string{coverHost},
		})
		installDeterministicAppleMiss(c)

		w := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
		ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)

		const workers = 10
		digests := make([]string, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				digests[idx], errs[idx] = c.RefetchCover(t.Context(), ed)
			}(i)
		}

		// Wait for the leader to enter the provider pass and let followers join the flight.
		<-started
		time.Sleep(40 * time.Millisecond)
		close(release)
		wg.Wait()

		if apiCalls.Load() != 1 || coverCalls.Load() != 1 {
			t.Fatalf("expected 1 coalesced provider pass, got api=%d cover=%d", apiCalls.Load(), coverCalls.Load())
		}
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker[%d] err = %v, want nil", i, errs[i])
			}
			if digests[i] == "" || digests[i] != digests[0] {
				t.Fatalf("worker[%d] digest = %q, want %q", i, digests[i], digests[0])
			}
		}
	})

	t.Run("bounded_deadline_aborts_hanging_provider", func(t *testing.T) {
		prev := coverRefetchTimeout
		coverRefetchTimeout = 150 * time.Millisecond
		t.Cleanup(func() { coverRefetchTimeout = prev })

		hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		t.Cleanup(hangSrv.Close)

		c, st, _, _, _ := setup(t, Options{
			CoversBaseURL:         hangSrv.URL,
			OpenLibraryBaseURL:    hangSrv.URL,
			GoogleBooksAPIKey:     "test-key-hang",
			GoogleBooksRatePerSec: 1000,
			RemoteRatePerSec:      1000,
			googleBooksBaseURL:    hangSrv.URL,
		})
		installDeterministicAppleMiss(c)

		w := checked(st.PutWork(model.Work{Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
		ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719"}))(t)

		start := time.Now()
		_, err := c.RefetchCover(context.Background(), ed)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrCoverTransient) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RefetchCover hanging provider err = %v, want ErrCoverTransient + DeadlineExceeded", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("RefetchCover took %v, want bounded near %v", elapsed, coverRefetchTimeout)
		}
	})
}

func TestRefetchCoverTransientErrorsReturnErrCoverTransient(t *testing.T) {
	var appleStatus atomic.Int32
	var gbStatus atomic.Int32
	var olStatus atomic.Int32

	appleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code := int(appleStatus.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultCount":0,"results":[]}`))
	}))
	t.Cleanup(appleSrv.Close)

	gbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code := int(gbStatus.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(googleBooksResponse{TotalItems: 0})
	}))
	t.Cleanup(gbSrv.Close)

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code := int(olStatus.Load())
		if code == http.StatusNotFound {
			http.NotFound(w, nil)
			return
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(olSrv.Close)

	c, st, _, _, _ := setup(t, Options{
		CoversBaseURL:         olSrv.URL,
		OpenLibraryBaseURL:    olSrv.URL,
		GoogleBooksAPIKey:     "test-key-transient",
		GoogleBooksRatePerSec: 1000,
		RemoteRatePerSec:      1000,
		googleBooksBaseURL:    gbSrv.URL,
	})
	appleCfg := defaultAppleBooksConfig()
	appleCfg.apiBaseURL = appleSrv.URL
	appleCfg.apiAllowHosts = map[string]bool{serverHost(t, appleSrv.URL): true}
	appleCfg.ratePerSec = 1000
	appleCfg.subDeadline = 2 * time.Second
	c.setAppleBooksConfig(appleCfg)

	w := checked(st.PutWork(model.Work{Key: "/works/OL99999W", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9780441172719", OpenLibraryCoverID: 555}))(t)

	// 1. Clean permanent misses across all providers -> store.ErrNotFound (not ErrCoverTransient).
	appleStatus.Store(http.StatusOK)
	gbStatus.Store(http.StatusOK)
	olStatus.Store(http.StatusNotFound)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrCoverTransient) {
		t.Fatalf("clean miss err = %v, want store.ErrNotFound (non-transient)", err)
	}

	// 2. Google Books 429 (with Apple & OL miss) -> ErrCoverTransient.
	gbStatus.Store(http.StatusTooManyRequests)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("Google 429 err = %v, want ErrCoverTransient", err)
	}

	// 3. Google Books 500 (with Apple & OL miss) -> ErrCoverTransient.
	gbStatus.Store(http.StatusInternalServerError)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("Google 500 err = %v, want ErrCoverTransient", err)
	}

	// 4. Open Library 500 and 429 (with Apple & GB miss) -> ErrCoverTransient.
	gbStatus.Store(http.StatusOK)
	olStatus.Store(http.StatusInternalServerError)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("OL 500 err = %v, want ErrCoverTransient", err)
	}
	olStatus.Store(http.StatusTooManyRequests)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("OL 429 err = %v, want ErrCoverTransient", err)
	}

	// 5. Apple Books 429 (and subsequent cooldown call) with GB & OL miss -> ErrCoverTransient.
	olStatus.Store(http.StatusNotFound)
	appleStatus.Store(http.StatusTooManyRequests)
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("Apple 429 err = %v, want ErrCoverTransient", err)
	}
	// Second call hits Apple cooldown without HTTP, still reports ErrCoverTransient.
	if _, err := c.RefetchCover(t.Context(), ed); !errors.Is(err, ErrCoverTransient) {
		t.Fatalf("Apple cooldown err = %v, want ErrCoverTransient", err)
	}
}
