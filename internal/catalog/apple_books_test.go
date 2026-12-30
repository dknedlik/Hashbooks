package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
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
)

func newAppleTestCatalog(t *testing.T, opts Options, cfg appleBooksConfig) (*Catalog, uint32, uint32) {
	t.Helper()
	c, st, _, _, _ := setup(t, opts)
	t.Cleanup(func() { _ = c.Close() })
	c.setAppleBooksConfig(cfg)
	w := checked(st.PutWork(model.Work{
		Title:   "Wuthering Heights",
		Authors: []string{"Emily Brontë"},
	}))(t)
	ed := checked(st.PutEdition(model.Edition{
		WorkID: w.ID,
		Title:  "Wuthering Heights",
		ISBN13: "9780141439556",
		Format: model.FormatEbook,
	}))(t)
	return c, w.ID, ed.ID
}

func makeValidCoverJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	ok(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}))
	return buf.Bytes()
}

func TestAppleBooksScoringMajorISBNBeatsPDMill(t *testing.T) {
	const (
		penguinISBN = "9780141439556"
		doverISBN   = "9780486292564"
	)

	entries := []appleEntry{
		{
			TrackID:         1,
			TrackName:       "Wuthering Heights (Dover Thrift Editions)",
			ArtistName:      "Emily Brontë",
			SellerName:      "Dover Publications",
			ArtworkURL100:   "https://is1-ssl.mzstatic.com/image/thumb/" + doverISBN + "/100x100bb.jpg",
			Description:     "Classic novel.",
			Price:           0.99,
			ReleaseDate:     "2012-01-01T00:00:00Z",
			UserRatingCount: 5,
		},
		{
			TrackID:           2,
			TrackName:         "Wuthering Heights",
			ArtistName:        "Emily Brontë",
			SellerName:        "Indie Press",
			ArtworkURL100:     "https://is1-ssl.mzstatic.com/image/thumb/" + penguinISBN + "/100x100bb.jpg",
			Description:       "Unlike Dover Thrift Editions, this edition preserves the 1847 text.",
			Price:             4.99,
			ReleaseDate:       "2018-05-01T00:00:00Z",
			UserRatingCount:   120,
			AverageUserRating: 4.6,
		},
		{
			TrackID:       3,
			TrackName:     "Wuthering Heights",
			ArtistName:    "Emily Brontë",
			SellerName:    "Musaicum Books",
			ArtworkURL100: "https://is1-ssl.mzstatic.com/image/thumb/abc/100x100bb.jpg",
			Description:   "Musaicum edition.",
			Price:         0,
			ReleaseDate:   "2020-01-01T00:00:00Z",
		},
	}

	ranked := rankAppleCandidates("Wuthering Heights", []string{"Emily Brontë"}, nil, penguinISBN, entries, defaultAppleMinScore)
	if len(ranked) != 1 {
		t.Fatalf("expected only Penguin ISBN candidate to pass minScore, got %d: %+v", len(ranked), ranked)
	}
	if ranked[0].entry.TrackID != 2 {
		t.Fatalf("expected trackId 2 (Penguin ISBN), got %d (score=%d)", ranked[0].entry.TrackID, ranked[0].score)
	}

	// Verify Dover ISBN penalty applies even when track title does not mention Dover.
	doverClean := appleEntry{
		TrackID:       4,
		TrackName:     "Wuthering Heights",
		ArtistName:    "Emily Brontë",
		SellerName:    "Unknown Seller",
		ArtworkURL100: "https://is1-ssl.mzstatic.com/image/thumb/" + doverISBN + "/100x100bb.jpg",
		Price:         2.99,
		ReleaseDate:   "2020-01-01T00:00:00Z",
	}
	score, pubName, pubTier, _ := appleScoreEntry("Wuthering Heights", "", doverClean, "", doverISBN)
	if pubTier != "pd_mill" || pubName != "Dover" || score >= 0 {
		t.Fatalf("expected negative pd_mill score for Dover ISBN, got name=%q tier=%q score=%d", pubName, pubTier, score)
	}
}

func TestAppleBooksRejectReason(t *testing.T) {
	authors := []string{"Emily Brontë"}
	baseArt := "https://is1-ssl.mzstatic.com/image/thumb/abc/100x100bb.jpg"

	cases := []struct {
		name       string
		entry      appleEntry
		wantReject bool
		wantSubstr string
	}{
		{
			name: "missing artwork",
			entry: appleEntry{
				TrackName:  "Wuthering Heights",
				ArtistName: "Emily Brontë",
			},
			wantReject: true,
			wantSubstr: "no_artwork",
		},
		{
			name: "surname only author rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights",
				ArtistName:    "Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "author_mismatch",
		},
		{
			name: "wrong sibling first name rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights",
				ArtistName:    "Charlotte Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "author_mismatch",
		},
		{
			name: "initial only first name rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights",
				ArtistName:    "E. Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "author_mismatch",
		},
		{
			name: "author in title cannot rescue mismatched artist",
			entry: appleEntry{
				TrackName:     "Wuthering Heights by Emily Brontë",
				ArtistName:    "Generic Publisher",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "author_mismatch",
		},
		{
			name: "sparknotes study guide rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights SparkNotes Study Guide",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "title_reject:",
		},
		{
			name: "omnibus rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights: Complete Omnibus Collection",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "title_reject:",
		},
		{
			name: "box set rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights Box Set",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "title_reject:",
		},
		{
			name: "multi work suffix rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights and Other Stories",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "multi_or_part",
		},
		{
			name: "foreign script title rejected",
			entry: appleEntry{
				TrackName:     "Грозовой перевал",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "foreign_language",
		},
		{
			name: "spanish edition rejected",
			entry: appleEntry{
				TrackName:     "Wuthering Heights (Spanish Edition)",
				ArtistName:    "Emily Brontë",
				ArtworkURL100: baseArt,
			},
			wantReject: true,
			wantSubstr: "title_reject:",
		},
		{
			name: "valid edition with inverted author accepted",
			entry: appleEntry{
				TrackName:     "Wuthering Heights (Penguin Classics)",
				ArtistName:    "Brontë, Emily",
				ArtworkURL100: baseArt,
				Description:   "A timeless English novel of passion and revenge on the Yorkshire moors.",
			},
			wantReject: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := appleRejectReason("Wuthering Heights", authors, nil, tc.entry, appleStripHTML(tc.entry.Description))
			if tc.wantReject && reason == "" {
				t.Fatalf("expected rejection containing %q, got accepted", tc.wantSubstr)
			}
			if tc.wantReject && tc.wantSubstr != "" && !strings.Contains(reason, tc.wantSubstr) {
				t.Fatalf("expected rejection containing %q, got %q", tc.wantSubstr, reason)
			}
			if !tc.wantReject && reason != "" {
				t.Fatalf("expected acceptance, got rejection %q", reason)
			}
		})
	}
}

func TestAppleBooksISBNInArtworkURLCannotEstablishIdentity(t *testing.T) {
	const penguinISBN = "9780141439556"
	entries := []appleEntry{
		{
			TrackID:       10,
			TrackName:     "Completely Unrelated Novel",
			ArtistName:    "Other Author",
			SellerName:    "Penguin Books",
			ArtworkURL100: "https://is1-ssl.mzstatic.com/image/thumb/" + penguinISBN + "/100x100bb.jpg",
			Price:         9.99,
			ReleaseDate:   "2022-01-01T00:00:00Z",
		},
		{
			TrackID:       11,
			TrackName:     "Wuthering Heights",
			ArtistName:    "Other Author",
			SellerName:    "Penguin Books",
			ArtworkURL100: "https://is1-ssl.mzstatic.com/image/thumb/" + penguinISBN + "/100x100bb.jpg",
			Price:         9.99,
			ReleaseDate:   "2022-01-01T00:00:00Z",
		},
	}
	ranked := rankAppleCandidates("Wuthering Heights", []string{"Emily Brontë"}, nil, penguinISBN, entries, defaultAppleMinScore)
	if len(ranked) != 0 {
		t.Fatalf("ISBN in artwork URL must not rescue mismatched title/author, got %+v", ranked)
	}
}

func TestAppleBooksURLAllowlistSecurity(t *testing.T) {
	badAPI := []string{
		"http://itunes.apple.com/search?term=dune",
		"https://itunes.apple.com:8443/search?term=dune",
		"https://itunes.apple.com:80/search?term=dune",
		"https://user:pass@itunes.apple.com/search?term=dune",
		"https://127.0.0.1/search?term=dune",
		"https://[::1]/search?term=dune",
		"https:///search?term=dune",
		"https://is1-ssl.mzstatic.com/search?term=dune",
		"https://evil.example/search?term=dune",
		// Non-ASCII authority characters that fold to ASCII under strings.ToLower must be rejected.
		"https://itune\u017f.apple.com/search?term=dune",
		"https://\u0130tunes.apple.com/search?term=dune",
	}
	for _, raw := range badAPI {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if err := validateAppleAPIURL(u, nil); err == nil {
			t.Errorf("expected API URL %q to be rejected", raw)
		}
	}
	goodAPI, err := url.Parse("https://itunes.apple.com:443/search?term=dune")
	ok(t, err)
	if err := validateAppleAPIURL(goodAPI, nil); err != nil {
		t.Fatalf("expected valid API URL to pass, got %v", err)
	}

	badArt := []string{
		"http://is1-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is1-ssl.mzstatic.com:8443/image/thumb/a/100x100bb.jpg",
		"https://user@is1-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://127.0.0.1/image/thumb/a/100x100bb.jpg",
		"https://[::1]/image/thumb/a/100x100bb.jpg",
		"https://mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://a1.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is0-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is6-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is1-\u017fsl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://evil.mzstatic.com.attacker.com/image/thumb/a/100x100bb.jpg",
		"https://evilmzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://itunes.apple.com/image/thumb/a/100x100bb.jpg",
	}
	for _, raw := range badArt {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if err := validateAppleArtworkURL(u, nil); err == nil {
			t.Errorf("expected artwork URL %q to be rejected", raw)
		}
	}
	for _, raw := range []string{
		"https://is1-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is2-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is3-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is4-ssl.mzstatic.com/image/thumb/a/100x100bb.jpg",
		"https://is5-ssl.mzstatic.com:443/image/thumb/a/100x100bb.jpg",
	} {
		u, err := url.Parse(raw)
		ok(t, err)
		if err := validateAppleArtworkURL(u, nil); err != nil {
			t.Errorf("expected artwork URL %q to pass, got %v", raw, err)
		}
		if _, ok := upgradeAppleArtworkURL(raw, "1200x1800", nil); !ok {
			t.Errorf("expected upgradeAppleArtworkURL to succeed for %q", raw)
		}
	}
	if _, ok := upgradeAppleArtworkURL("https://evil.example/a/100x100bb.jpg", "1200x1800", nil); ok {
		t.Fatal("upgradeAppleArtworkURL must reject evil host")
	}
}

func TestAppleBooksRedirectSizeAndMIMESecurity(t *testing.T) {
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("should never be reached"))
	}))
	t.Cleanup(evilSrv.Close)

	validCover := makeValidCoverJPEG(t, 600, 900, color.RGBA{R: 25, G: 60, B: 110, A: 255})

	var mode atomic.Value
	mode.Store("evil_redirect")

	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load().(string) {
		case "evil_redirect":
			http.Redirect(w, r, evilSrv.URL+"/steal.jpg", http.StatusFound)
		case "hop4":
			switch r.URL.Path {
			case "/h0/1200x1800bb.jpg":
				http.Redirect(w, r, "/h1/1200x1800bb.jpg", http.StatusFound)
			case "/h1/1200x1800bb.jpg":
				http.Redirect(w, r, "/h2/1200x1800bb.jpg", http.StatusFound)
			case "/h2/1200x1800bb.jpg":
				http.Redirect(w, r, "/h3/1200x1800bb.jpg", http.StatusFound)
			case "/h3/1200x1800bb.jpg":
				http.Redirect(w, r, "/h4/1200x1800bb.jpg", http.StatusFound)
			default:
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(validCover)
			}
		case "hop3":
			switch r.URL.Path {
			case "/h0/1200x1800bb.jpg":
				http.Redirect(w, r, "/h1/1200x1800bb.jpg", http.StatusFound)
			case "/h1/1200x1800bb.jpg":
				http.Redirect(w, r, "/h2/1200x1800bb.jpg", http.StatusFound)
			case "/h2/1200x1800bb.jpg":
				http.Redirect(w, r, "/h3/1200x1800bb.jpg", http.StatusFound)
			default:
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(validCover)
			}
		case "too_large":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(bytes.Repeat([]byte{0xFF}, appleMaxCover+1))
		case "html":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("<!doctype html><html><body>not an image</body></html>"))
		case "svg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		}
	}))
	t.Cleanup(artSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load().(string) {
		case "api_too_large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bytes.Repeat([]byte(" "), appleMaxJSON+1))
		case "api_cross_redirect":
			http.Redirect(w, r, artSrv.URL+"/x.jpg", http.StatusFound)
		default:
			http.Redirect(w, r, evilSrv.URL+"/search", http.StatusFound)
		}
	}))
	t.Cleanup(apiSrv.Close)

	cfg := appleBooksConfig{
		apiBaseURL:        apiSrv.URL + "/search",
		apiAllowHosts:     map[string]bool{serverHost(t, apiSrv.URL): true},
		artworkAllowHosts: map[string]bool{serverHost(t, artSrv.URL): true},
		ratePerSec:        1000,
		rateBurst:         100,
		subDeadline:       4 * time.Second,
		minScore:          defaultAppleMinScore,
	}
	c, _, _ := newAppleTestCatalog(t, Options{}, cfg)

	ctx := context.Background()
	mode.Store("evil_redirect")
	if _, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/h0/1200x1800bb.jpg"); !errors.Is(err, errOutsideAppleArtworkAllowlist) {
		t.Fatalf("expected artwork evil redirect rejection, got %v", err)
	}
	if _, err := c.fetchAppleBooksEntries(ctx, "dune"); !errors.Is(err, errOutsideAppleAPIAllowlist) {
		t.Fatalf("expected API evil redirect rejection, got %v", err)
	}

	mode.Store("api_cross_redirect")
	if _, err := c.fetchAppleBooksEntries(ctx, "dune"); !errors.Is(err, errOutsideAppleAPIAllowlist) {
		t.Fatalf("expected API->artwork cross-allowlist redirect rejection, got %v", err)
	}

	mode.Store("api_too_large")
	if _, err := c.fetchAppleBooksEntries(ctx, "dune"); !errors.Is(err, errAppleJSONTooLarge) {
		t.Fatalf("expected errAppleJSONTooLarge, got %v", err)
	}

	mode.Store("hop4")
	if _, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/h0/1200x1800bb.jpg"); err == nil || !strings.Contains(err.Error(), "too many Apple Books redirects") {
		t.Fatalf("expected >3 redirects rejected, got %v", err)
	}

	mode.Store("hop3")
	if body, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/h0/1200x1800bb.jpg"); err != nil || len(body) == 0 {
		t.Fatalf("expected 3 redirects to succeed, got len=%d err=%v", len(body), err)
	}

	mode.Store("too_large")
	if _, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/big/1200x1800bb.jpg"); !errors.Is(err, errAppleCoverTooLarge) {
		t.Fatalf("expected errAppleCoverTooLarge, got %v", err)
	}

	mode.Store("html")
	if _, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/fake.jpg"); !errors.Is(err, errAppleInvalidImage) {
		t.Fatalf("expected HTML disguised as jpg rejected, got %v", err)
	}

	mode.Store("svg")
	if _, err := c.fetchAppleArtwork(ctx, artSrv.URL+"/fake.svg.jpg"); !errors.Is(err, errAppleInvalidImage) {
		t.Fatalf("expected SVG disguised as jpg rejected, got %v", err)
	}
}

func TestAppleBooks429CooldownAndRetryAfterCap(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Verify Retry-After parsing invariants.
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{"", appleDefaultCooldown},
		{"invalid", appleDefaultCooldown},
		{"-5", appleDefaultCooldown},
		{"0", appleDefaultCooldown},
		{"12", 12 * time.Second},
		{"120", appleMaxCooldown},
		{"10000000000", appleMaxCooldown},
		{"9223372036854775807", appleMaxCooldown},
		{"99999999999999999999", appleMaxCooldown},
		{"-99999999999999999999", appleDefaultCooldown},
		{now.Add(15 * time.Second).Format(http.TimeFormat), 15 * time.Second},
		{now.Add(90 * time.Second).Format(http.TimeFormat), appleMaxCooldown},
	} {
		if got := parseAppleRetryAfter(tc.header, now); got != tc.want {
			t.Errorf("parseAppleRetryAfter(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}

	var calls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "999")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(appleITunesResponse{ResultCount: 0})
	}))
	t.Cleanup(apiSrv.Close)

	cfg := appleBooksConfig{
		apiBaseURL:    apiSrv.URL + "/search",
		apiAllowHosts: map[string]bool{serverHost(t, apiSrv.URL): true},
		ratePerSec:    1000,
		rateBurst:     100,
		subDeadline:   4 * time.Second,
		minScore:      defaultAppleMinScore,
	}
	c, workID, edID := newAppleTestCatalog(t, Options{Now: clock}, cfg)
	work, _ := c.st.GetWork(workID)
	ed, _ := c.st.GetEdition(edID)

	// First call hits 429 with Retry-After: 999 (capped to 30s).
	_, found, transient, err := c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed, work)
	if err != nil || found || !transient {
		t.Fatalf("expected transient miss on 429, got found=%v transient=%v err=%v", found, transient, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 API call, got %d", calls.Load())
	}

	// Second call 29s later must fail fast without hitting the server.
	advance(29 * time.Second)
	_, found, transient, err = c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed, work)
	if err != nil || found || !transient {
		t.Fatalf("expected transient cooldown miss, got found=%v transient=%v err=%v", found, transient, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cooldown to block outbound call, got %d calls", calls.Load())
	}

	// After 30s cap expires, the negative cache must NOT block the retry.
	advance(2 * time.Second)
	_, found, _, err = c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed, work)
	if err != nil || found {
		t.Fatalf("expected clean not-found after cooldown, got found=%v err=%v", found, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected retry after capped cooldown expiry, got %d calls", calls.Load())
	}
}

func TestAppleBooksDisableRemoteBlocksAllNetworkCalls(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	host := serverHost(t, srv.URL)
	cfg := appleBooksConfig{
		apiBaseURL:        srv.URL + "/search",
		apiAllowHosts:     map[string]bool{host: true},
		artworkAllowHosts: map[string]bool{host: true},
		ratePerSec:        1000,
		rateBurst:         100,
		subDeadline:       4 * time.Second,
		minScore:          defaultAppleMinScore,
	}
	c, workID, edID := newAppleTestCatalog(t, Options{DisableRemote: true}, cfg)
	work, _ := c.st.GetWork(workID)
	ed, _ := c.st.GetEdition(edID)

	if _, found, _, err := c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed, work); err != nil || found {
		t.Fatalf("expected disabled resolve to return no-op, got found=%v err=%v", found, err)
	}
	if _, _, err := c.refetchAppleBooksCover(context.Background(), ed, work); !errors.Is(err, errOffline) {
		t.Fatalf("expected errOffline on refetch, got %v", err)
	}
	if _, err := c.fetchAppleBooksEntries(context.Background(), "dune"); !errors.Is(err, errOffline) {
		t.Fatalf("expected errOffline on fetchAppleBooksEntries, got %v", err)
	}
	if _, err := c.fetchAppleArtwork(context.Background(), srv.URL+"/a/100x100bb.jpg"); !errors.Is(err, errOffline) {
		t.Fatalf("expected errOffline on fetchAppleArtwork, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("DisableRemote must prevent all network calls, got %d", calls.Load())
	}
}

func TestAppleBooksRateLimiterFailFastOnTightDeadline(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	var rl appleRateLimiter

	// Burst of 2 succeeds immediately.
	ok(t, rl.wait(context.Background(), nowFn, 1.0, 2))
	ok(t, rl.wait(context.Background(), nowFn, 1.0, 2))

	// 3rd request needs ~1s wait; tight 50ms deadline must fail fast immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := rl.wait(ctx, nowFn, 1.0, 2)
	elapsed := time.Since(start)
	var rw rateWaitError
	if !errors.As(err, &rw) {
		t.Fatalf("expected rateWaitError, got %v", err)
	}
	if elapsed >= 40*time.Millisecond {
		t.Fatalf("expected fail-fast wait, took %v", elapsed)
	}
}

func TestAppleBooksSingleflightUpgradeFallbackAndAtomicCache(t *testing.T) {
	cover600 := makeValidCoverJPEG(t, 600, 900, color.RGBA{R: 40, G: 110, B: 75, A: 255})

	var apiCalls atomic.Int32
	var hits1200 atomic.Int32
	var hits600 atomic.Int32

	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/1200x1800bb.jpg"):
			hits1200.Add(1)
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/600x900bb.jpg"):
			hits600.Add(1)
			time.Sleep(40 * time.Millisecond)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(cover600)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(artSrv.Close)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		resp := appleITunesResponse{
			ResultCount: 1,
			Results: []appleEntry{{
				TrackID:           99,
				TrackName:         "Wuthering Heights",
				ArtistName:        "Emily Brontë",
				SellerName:        "Penguin Classics",
				ArtworkURL100:     artSrv.URL + "/thumb/9780141439556/100x100bb.jpg",
				Description:       "The Penguin Classics edition of Emily Brontë's masterpiece.",
				Price:             9.99,
				ReleaseDate:       "2019-01-01T00:00:00Z",
				UserRatingCount:   250,
				AverageUserRating: 4.7,
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(apiSrv.Close)

	cfg := appleBooksConfig{
		apiBaseURL:        apiSrv.URL + "/search",
		apiAllowHosts:     map[string]bool{serverHost(t, apiSrv.URL): true},
		artworkAllowHosts: map[string]bool{serverHost(t, artSrv.URL): true},
		ratePerSec:        1000,
		rateBurst:         100,
		subDeadline:       4 * time.Second,
		minScore:          defaultAppleMinScore,
	}
	c, workID, edID := newAppleTestCatalog(t, Options{}, cfg)
	work, _ := c.st.GetWork(workID)
	ed, _ := c.st.GetEdition(edID)

	const callers = 4
	results := make([]CoverResult, callers)
	founds := make([]bool, callers)
	errs := make([]error, callers)

	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		go func() {
			defer wg.Done()
			results[i], founds[i], _, errs[i] = c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed, work)
		}()
	}
	wg.Wait()

	for i := range callers {
		if errs[i] != nil || !founds[i] {
			t.Fatalf("caller %d failed: found=%v err=%v", i, founds[i], errs[i])
		}
		if results[i].SHA256Hex != results[0].SHA256Hex {
			t.Fatalf("caller %d got mismatched sha %s vs %s", i, results[i].SHA256Hex, results[0].SHA256Hex)
		}
	}
	if apiCalls.Load() != 1 || hits1200.Load() != 1 || hits600.Load() != 1 {
		t.Fatalf("expected singleflight dedup (1/1/1), got api=%d 1200=%d 600=%d", apiCalls.Load(), hits1200.Load(), hits600.Load())
	}

	// Verify atomic cache persistence at <CoverDir>/<sha[:2]>/<sha>.jpg and 360px max width.
	sha := results[0].SHA256Hex
	wantPath := filepath.Join(c.opts.CoverDir, sha[:2], sha+".jpg")
	if results[0].FilePath != wantPath {
		t.Fatalf("FilePath = %q, want %q", results[0].FilePath, wantPath)
	}
	diskBytes, err := os.ReadFile(wantPath)
	ok(t, err)
	sum := sha256.Sum256(diskBytes)
	if hex.EncodeToString(sum[:]) != sha {
		t.Fatalf("disk sha256 mismatch")
	}
	imgCfg, format, err := image.DecodeConfig(bytes.NewReader(diskBytes))
	ok(t, err)
	if format != "jpeg" || imgCfg.Width != 360 || imgCfg.Height != 540 {
		t.Fatalf("expected 360x540 jpeg, got %dx%d %s", imgCfg.Width, imgCfg.Height, format)
	}
}

func TestResolveAndRefetchCoverAppleBooksPrimaryAnd429Fallthrough(t *testing.T) {
	appleCover := makeValidCoverJPEG(t, 400, 600, color.RGBA{R: 15, G: 95, B: 165, A: 255})
	gbCover := makeValidCoverJPEG(t, 400, 600, color.RGBA{R: 180, G: 55, B: 45, A: 255})
	olCover := makeValidCoverJPEG(t, 400, 600, color.RGBA{R: 50, G: 135, B: 70, A: 255})

	var (
		appleStatus atomic.Int32
		appleCalls  atomic.Int32
		gbCalls     atomic.Int32
		olCalls     atomic.Int32
		gbCoverSrv  *httptest.Server
	)
	appleStatus.Store(http.StatusOK)

	appleArtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/1200x1800bb.jpg") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(appleCover)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(appleArtSrv.Close)

	appleAPISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		appleCalls.Add(1)
		code := int(appleStatus.Load())
		if code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		resp := appleITunesResponse{
			ResultCount: 1,
			Results: []appleEntry{{
				TrackID:           101,
				TrackName:         "Wuthering Heights",
				ArtistName:        "Emily Brontë",
				SellerName:        "Penguin Classics",
				ArtworkURL100:     appleArtSrv.URL + "/thumb/9780141439556/100x100bb.jpg",
				Description:       "The Penguin Classics edition.",
				Price:             9.99,
				ReleaseDate:       "2019-01-01T00:00:00Z",
				UserRatingCount:   200,
				AverageUserRating: 4.7,
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(appleAPISrv.Close)

	gbCoverSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(gbCover)
	}))
	t.Cleanup(gbCoverSrv.Close)
	gbCoverHost := serverHost(t, gbCoverSrv.URL)

	gbAPISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gbCalls.Add(1)
		resp := googleBooksResponse{
			TotalItems: 1,
			Items: []googleBookVolume{{
				ID: "gb-wh",
				VolumeInfo: googleBookVolumeInfo{
					Title:   "Wuthering Heights",
					Authors: []string{"Emily Brontë"},
					ImageLinks: googleBookImageLinks{
						Large: "https://" + gbCoverHost + "/books/content?id=gb-wh&zoom=1",
					},
				},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(gbAPISrv.Close)

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		olCalls.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(olCover)
	}))
	t.Cleanup(olSrv.Close)

	appleCfg := appleBooksConfig{
		apiBaseURL:        appleAPISrv.URL + "/search",
		apiAllowHosts:     map[string]bool{serverHost(t, appleAPISrv.URL): true},
		artworkAllowHosts: map[string]bool{serverHost(t, appleArtSrv.URL): true},
		ratePerSec:        1000,
		rateBurst:         100,
		subDeadline:       4 * time.Second,
		minScore:          defaultAppleMinScore,
	}

	t.Run("resolve_prefers_apple_ahead_of_gb_and_ol", func(t *testing.T) {
		appleCalls.Store(0)
		gbCalls.Store(0)
		olCalls.Store(0)
		appleStatus.Store(http.StatusOK)

		c, _, edID := newAppleTestCatalog(t, Options{
			HTTPClient:            gbCoverSrv.Client(),
			CoversBaseURL:         olSrv.URL,
			OpenLibraryBaseURL:    olSrv.URL,
			GoogleBooksAPIKey:     "test-gb-key",
			GoogleBooksRatePerSec: 1000,
			RemoteRatePerSec:      1000,
			googleBooksBaseURL:    gbAPISrv.URL,
			googleCoverAllowHosts: []string{gbCoverHost},
		}, appleCfg)

		res := checked(c.ResolveCover(context.Background(), edID))(t)
		if res.ContentType != "image/jpeg" {
			t.Fatalf("expected image/jpeg, got %+v", res)
		}
		if appleCalls.Load() != 1 || gbCalls.Load() != 0 || olCalls.Load() != 0 {
			t.Fatalf("expected Apple-only resolution (1/0/0), got apple=%d gb=%d ol=%d",
				appleCalls.Load(), gbCalls.Load(), olCalls.Load())
		}
	})

	t.Run("resolve_429_cooldown_falls_through_to_google_books", func(t *testing.T) {
		appleCalls.Store(0)
		gbCalls.Store(0)
		olCalls.Store(0)
		appleStatus.Store(http.StatusTooManyRequests)

		c, _, edID := newAppleTestCatalog(t, Options{
			HTTPClient:            gbCoverSrv.Client(),
			CoversBaseURL:         olSrv.URL,
			OpenLibraryBaseURL:    olSrv.URL,
			GoogleBooksAPIKey:     "test-gb-key",
			GoogleBooksRatePerSec: 1000,
			RemoteRatePerSec:      1000,
			googleBooksBaseURL:    gbAPISrv.URL,
			googleCoverAllowHosts: []string{gbCoverHost},
		}, appleCfg)

		res := checked(c.ResolveCover(context.Background(), edID))(t)
		if res.ContentType != "image/jpeg" {
			t.Fatalf("expected GB fallthrough image/jpeg on Apple 429, got %+v", res)
		}
		if appleCalls.Load() != 1 || gbCalls.Load() != 1 || olCalls.Load() != 0 {
			t.Fatalf("expected Apple 429 fallthrough to GB (1/1/0), got apple=%d gb=%d ol=%d",
				appleCalls.Load(), gbCalls.Load(), olCalls.Load())
		}
	})

	t.Run("refetch_prefers_apple_and_falls_through_on_429", func(t *testing.T) {
		appleCalls.Store(0)
		gbCalls.Store(0)
		olCalls.Store(0)
		appleStatus.Store(http.StatusOK)

		c, _, edID := newAppleTestCatalog(t, Options{
			HTTPClient:            gbCoverSrv.Client(),
			CoversBaseURL:         olSrv.URL,
			OpenLibraryBaseURL:    olSrv.URL,
			GoogleBooksAPIKey:     "test-gb-key",
			GoogleBooksRatePerSec: 1000,
			RemoteRatePerSec:      1000,
			googleBooksBaseURL:    gbAPISrv.URL,
			googleCoverAllowHosts: []string{gbCoverHost},
		}, appleCfg)
		ed, _ := c.st.GetEdition(edID)

		appleHex := checked(c.RefetchCover(context.Background(), ed))(t)
		if appleHex == "" {
			t.Fatal("expected non-empty digest from Apple refetch")
		}
		if appleCalls.Load() != 1 || gbCalls.Load() != 0 || olCalls.Load() != 0 {
			t.Fatalf("expected Apple-only refetch (1/0/0), got apple=%d gb=%d ol=%d",
				appleCalls.Load(), gbCalls.Load(), olCalls.Load())
		}

		// Trigger 429 on Apple Books: RefetchCover must fall through to Google Books.
		appleStatus.Store(http.StatusTooManyRequests)
		gbHex := checked(c.RefetchCover(context.Background(), ed))(t)
		if gbHex == "" || gbHex == appleHex {
			t.Fatalf("expected new GB digest on Apple 429 refetch, got %q (apple=%q)", gbHex, appleHex)
		}
		if appleCalls.Load() != 2 || gbCalls.Load() != 1 || olCalls.Load() != 0 {
			t.Fatalf("expected refetch fallthrough (2/1/0), got apple=%d gb=%d ol=%d",
				appleCalls.Load(), gbCalls.Load(), olCalls.Load())
		}

		// Second call while Apple is in cooldown skips Apple HTTP and falls through to GB.
		_ = checked(c.RefetchCover(context.Background(), ed))(t)
		if appleCalls.Load() != 2 || gbCalls.Load() != 2 {
			t.Fatalf("expected cooldown to skip Apple HTTP (2/2), got apple=%d gb=%d",
				appleCalls.Load(), gbCalls.Load())
		}
	})
}

func TestAppleBooksDuneVsDuneMessiahAndIsolatedKeys(t *testing.T) {
	baseArt := "https://is1-ssl.mzstatic.com/image/thumb/9780441172719/100x100bb.jpg"
	herbert := []string{"Frank Herbert"}

	// Prefix/sequel/subtitle mismatches must be rejected.
	if reason := appleRejectReason("Dune", herbert, nil, appleEntry{
		TrackName:     "Dune Messiah",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "title_mismatch" {
		t.Fatalf("Dune Messiah for Dune = %q, want title_mismatch", reason)
	}
	if reason := appleRejectReason("Dune Messiah", herbert, nil, appleEntry{
		TrackName:     "Dune",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "title_mismatch" {
		t.Fatalf("Dune for Dune Messiah = %q, want title_mismatch", reason)
	}
	if reason := appleRejectReason("Dune", herbert, nil, appleEntry{
		TrackName:     "Dune: House Atreides",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "title_mismatch" {
		t.Fatalf("Dune: House Atreides for Dune = %q, want title_mismatch", reason)
	}
	// Symmetric subtitle check: non-benign target subtitle must reject bare base title.
	if reason := appleRejectReason("Dune: House Atreides", herbert, nil, appleEntry{
		TrackName:     "Dune",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "title_mismatch" {
		t.Fatalf("Dune for Dune: House Atreides = %q, want title_mismatch", reason)
	}
	if reason := appleRejectReason("Dune: Book One", herbert, nil, appleEntry{
		TrackName:     "Dune: Book Two",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "title_mismatch" {
		t.Fatalf("Dune: Book Two for Dune: Book One = %q, want title_mismatch", reason)
	}

	// Conflicting series volume metadata must be rejected.
	duneBook1 := []normalizedSeriesPair{{name: "dune chronicles", pos: "1"}}
	if reason := appleRejectReason("Dune", herbert, duneBook1, appleEntry{
		TrackName:     "Dune (Dune Chronicles #2)",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "series_mismatch" {
		t.Fatalf("Dune #2 for Dune #1 = %q, want series_mismatch", reason)
	}
	// Legitimate generic subtitle or matching series volume is still accepted symmetrically.
	if reason := appleRejectReason("Dune", herbert, duneBook1, appleEntry{
		TrackName:     "Dune: A Novel",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "" {
		t.Fatalf("Dune: A Novel for Dune rejected: %q", reason)
	}
	if reason := appleRejectReason("Dune: A Novel", herbert, duneBook1, appleEntry{
		TrackName:     "Dune",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "" {
		t.Fatalf("Dune for Dune: A Novel rejected: %q", reason)
	}
	if reason := appleRejectReason("Dune", herbert, duneBook1, appleEntry{
		TrackName:     "Dune (Dune Chronicles #1)",
		ArtistName:    "Frank Herbert",
		ArtworkURL100: baseArt,
	}, ""); reason != "" {
		t.Fatalf("Dune (Dune Chronicles #1) rejected: %q", reason)
	}

	// Non-benign target subtitle vs bare title: URL/description ISBN substring must NOT
	// corroborate, while exact structured entry.ISBN matching edition ISBN-13 may corroborate.
	const houseAtreidesISBN = "9780553110616"
	bareWithURLISBN := appleEntry{
		TrackID:           301,
		TrackName:         "Dune",
		ArtistName:        "Frank Herbert",
		SellerName:        "Penguin Books",
		Description:       "ISBN " + houseAtreidesISBN,
		ArtworkURL100:     "https://is1-ssl.mzstatic.com/image/thumb/" + houseAtreidesISBN + "/100x100bb.jpg",
		Price:             9.99,
		ReleaseDate:       "2020-01-01T00:00:00Z",
		UserRatingCount:   200,
		AverageUserRating: 4.5,
	}
	if ranked := rankAppleCandidates("Dune: House Atreides", herbert, nil, houseAtreidesISBN, []appleEntry{bareWithURLISBN}, 0); len(ranked) != 0 {
		t.Fatalf("bare Dune with URL/desc ISBN substring matched Dune: House Atreides: %+v", ranked)
	}
	bareWithExactISBN := bareWithURLISBN
	bareWithExactISBN.ISBN = houseAtreidesISBN
	if ranked := rankAppleCandidates("Dune: House Atreides", herbert, nil, houseAtreidesISBN, []appleEntry{bareWithExactISBN}, 0); len(ranked) != 1 {
		t.Fatalf("bare Dune with exact structured entry.ISBN should match Dune: House Atreides, got %d results", len(ranked))
	}

	// Distinct subtitles, series volumes, and edition ISBNs must never share flight/negative keys.
	qSub1 := appleBooksCacheKey("Dune: Book One", herbert, nil, "9780441172719")
	qSub2 := appleBooksCacheKey("Dune: Book Two", herbert, nil, "9780441172719")
	if qSub1.negKey == qSub2.negKey {
		t.Fatalf("distinct subtitles shared negKey: %q", qSub1.negKey)
	}
	qVol1 := appleBooksCacheKey("Dune", herbert, []normalizedSeriesPair{{name: "dune", pos: "1"}}, "")
	qVol2 := appleBooksCacheKey("Dune", herbert, []normalizedSeriesPair{{name: "dune", pos: "2"}}, "")
	if qVol1.negKey == qVol2.negKey {
		t.Fatalf("distinct series volumes shared negKey: %q", qVol1.negKey)
	}
	qISBN1 := appleBooksCacheKey("Dune", herbert, nil, "9780441172719")
	qISBN2 := appleBooksCacheKey("Dune", herbert, nil, "9780593099322")
	if qISBN1.negKey == qISBN2.negKey {
		t.Fatalf("distinct edition ISBNs shared negKey: %q", qISBN1.negKey)
	}

	// End-to-end negative cache isolation: a miss for Edition 1 must not poison Edition 2.
	cover2 := makeValidCoverJPEG(t, 400, 600, color.RGBA{R: 90, G: 70, B: 40, A: 255})
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(cover2)
	}))
	t.Cleanup(artSrv.Close)

	var apiCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if apiCalls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(appleITunesResponse{ResultCount: 0})
			return
		}
		_ = json.NewEncoder(w).Encode(appleITunesResponse{
			ResultCount: 1,
			Results: []appleEntry{{
				TrackID:           202,
				TrackName:         "Dune",
				ArtistName:        "Frank Herbert",
				SellerName:        "Penguin Classics",
				ArtworkURL100:     artSrv.URL + "/thumb/9780593099322/100x100bb.jpg",
				Price:             9.99,
				ReleaseDate:       "2020-01-01T00:00:00Z",
				UserRatingCount:   200,
				AverageUserRating: 4.8,
			}},
		})
	}))
	t.Cleanup(apiSrv.Close)

	c, st, _, _, _ := setup(t, Options{})
	t.Cleanup(func() { _ = c.Close() })
	c.setAppleBooksConfig(appleBooksConfig{
		apiBaseURL:        apiSrv.URL + "/search",
		apiAllowHosts:     map[string]bool{serverHost(t, apiSrv.URL): true},
		artworkAllowHosts: map[string]bool{serverHost(t, artSrv.URL): true},
		ratePerSec:        1000,
		rateBurst:         100,
		subDeadline:       4 * time.Second,
		minScore:          defaultAppleMinScore,
	})
	w := checked(st.PutWork(model.Work{Title: "Dune", Authors: herbert}))(t)
	ed1 := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: "9780441172719"}))(t)
	ed2 := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: "9780593099322"}))(t)

	_, found1, _, err := c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed1, w)
	ok(t, err)
	if found1 {
		t.Fatal("expected ed1 miss on first call")
	}
	res2, found2, _, err := c.resolveAppleBooksCover(context.Background(), context.Background(), time.Time{}, ed2, w)
	ok(t, err)
	if !found2 || res2.ContentType != "image/jpeg" {
		t.Fatalf("ed1 negative cache poisoned ed2: found2=%v res2=%+v", found2, res2)
	}
	if apiCalls.Load() != 2 {
		t.Fatalf("apiCalls = %d, want 2 (independent keys)", apiCalls.Load())
	}
}

func TestAppleBooksPDMillSellerPrecedenceOverURLISBN(t *testing.T) {
	const penguinISBN = "9780141439556"
	for _, seller := range []string{"DigiCat", "Musaicum Books", "e-artnow", "Good Press", "Dover Publications"} {
		t.Run(seller, func(t *testing.T) {
			entry := appleEntry{
				TrackID:           500,
				TrackName:         "Wuthering Heights",
				ArtistName:        "Emily Brontë",
				SellerName:        seller,
				ArtworkURL100:     "https://is1-ssl.mzstatic.com/image/thumb/" + penguinISBN + "/100x100bb.jpg",
				Description:       "Classic edition.",
				Price:             4.99,
				ReleaseDate:       "2021-01-01T00:00:00Z",
				UserRatingCount:   200,
				AverageUserRating: 4.5,
			}
			isbn13 := extractAppleISBN13(entry, entry.Description)
			if isbn13 != penguinISBN {
				t.Fatalf("expected URL ISBN extraction %q, got %q", penguinISBN, isbn13)
			}
			name, tier, bonus, _ := detectApplePublisher(entry, isbn13, entry.Description)
			if tier != "pd_mill" || bonus >= 0 {
				t.Fatalf("seller %q with Penguin URL ISBN = (%q, %q, %d), want pd_mill with negative penalty", seller, name, tier, bonus)
			}
			ranked := rankAppleCandidates("Wuthering Heights", []string{"Emily Brontë"}, nil, penguinISBN, []appleEntry{entry}, defaultAppleMinScore)
			if len(ranked) != 0 {
				t.Fatalf("PD-mill seller %q must not pass minScore via URL ISBN hint: %+v", seller, ranked)
			}
		})
	}
}

func TestAppleBooksDialTimePublicIPCheck(t *testing.T) {
	blocked := []string{
		"127.0.0.1:443",
		"[::1]:443",
		"10.0.0.1:443",
		"172.16.0.1:443",
		"192.168.1.1:443",
		"169.254.169.254:443",
		"[fe80::1]:443",
		"100.64.0.1:443",
		"0.0.0.0:443",
		"[::]:443",
		"[::ffff:127.0.0.1]:443",
		"[::ffff:10.0.0.1]:443",
		"[2001:db8::1]:443",
		"224.0.0.1:443",
	}
	for _, addr := range blocked {
		if err := applePublicDialControl("tcp4", addr, nil); !errors.Is(err, errAppleNonPublicAddress) {
			t.Errorf("applePublicDialControl(%q) = %v, want errAppleNonPublicAddress", addr, err)
		}
	}
	allowed := []string{
		"17.253.144.10:443",
		"[2620:149:a44::10]:443",
	}
	for _, addr := range allowed {
		if err := applePublicDialControl("tcp4", addr, nil); err != nil {
			t.Errorf("applePublicDialControl(%q) = %v, want nil", addr, err)
		}
	}

	// Verify production client's wrapped transport rejects loopback dial at dial time.
	prodClient := newAppleClient(nil, nil, nil, nil, validateAppleAPIURL)
	gt, ok := prodClient.Transport.(appleGuardedTransport)
	if !ok {
		t.Fatalf("expected appleGuardedTransport, got %T", prodClient.Transport)
	}
	tr, ok := gt.RoundTripper.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatalf("expected *http.Transport with DialContext, got %T", gt.RoundTripper)
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:443"); !errors.Is(err, errAppleNonPublicAddress) {
		t.Fatalf("production DialContext(127.0.0.1:443) = %v, want errAppleNonPublicAddress", err)
	}
}
