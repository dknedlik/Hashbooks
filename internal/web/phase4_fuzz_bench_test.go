package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func writeBenchCoverJPEG(tb testing.TB, coverRoot string, w, h int, col color.RGBA) [32]byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := col
			c.R = uint8((int(col.R) + x/4) & 0xff)
			c.G = uint8((int(col.G) + y/4) & 0xff)
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		tb.Fatalf("encode cover jpeg: %v", err)
	}
	raw := buf.Bytes()
	digest := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(digest[:])
	dir := filepath.Join(coverRoot, hexSum[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatalf("mkdir cover dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, hexSum+".jpg"), raw, 0o644); err != nil {
		tb.Fatalf("write cover jpg: %v", err)
	}
	return digest
}

func assertStrictPublicShareResponse(t testing.TB, path string, rec *httptest.ResponseRecorder, method string) {
	t.Helper()
	h := rec.Header()

	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'none'") || csp != publicShareCSP {
		t.Fatalf("%s %s: CSP = %q, want strict %q", method, path, csp, publicShareCSP)
	}
	if got := h.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("%s %s: Referrer-Policy = %q, want no-referrer", method, path, got)
	}
	if got := h.Get("X-Robots-Tag"); !strings.Contains(strings.ToLower(got), "noindex") {
		t.Fatalf("%s %s: X-Robots-Tag = %q, want noindex", method, path, got)
	}
	if got := h.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s %s: Cache-Control = %q, want no-store", method, path, got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("%s %s: X-Content-Type-Options = %q, want nosniff", method, path, got)
	}
	if strings.Contains(strings.ToLower(h.Get("Vary")), "cookie") {
		t.Fatalf("%s %s: emitted forbidden Vary: Cookie (%q)", method, path, h.Get("Vary"))
	}
	if len(h.Values("Set-Cookie")) != 0 {
		t.Fatalf("%s %s: emitted Set-Cookie on public share route: %v", method, path, h.Values("Set-Cookie"))
	}

	if method == http.MethodHead {
		return
	}

	ct := h.Get("Content-Type")
	if strings.HasPrefix(ct, "image/jpeg") {
		raw := rec.Body.Bytes()
		if len(raw) < 3 || raw[0] != 0xFF || raw[1] != 0xD8 || raw[2] != 0xFF {
			t.Fatalf("%s %s: image/jpeg response lacks JPEG SOI header (len=%d)", method, path, len(raw))
		}
		return
	}

	body := rec.Body.Bytes()
	if strings.EqualFold(h.Get("Content-Encoding"), "gzip") {
		gr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s %s: gzip.NewReader: %v", method, path, err)
		}
		decompressed, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("%s %s: gunzip: %v", method, path, err)
		}
		body = decompressed
	}
	if reScriptTag.Match(body) {
		t.Fatalf("%s %s: response HTML contains forbidden <script> tag", method, path)
	}
	if reInlineEvt.Match(body) {
		t.Fatalf("%s %s: response HTML contains forbidden inline on*= event handler", method, path)
	}
	if reJSProtocol.Match(body) {
		t.Fatalf("%s %s: response HTML contains forbidden javascript: URI", method, path)
	}
}

// FuzzShareRouteAndCSP fuzzes /s/<anything> and /s/<anything>/card.jpg across
// HTTP methods, cookies, and arbitrary paths, verifying strict script-src 'none',
// Referrer-Policy: no-referrer, X-Robots-Tag: noindex, Cache-Control: no-store,
// zero <script>, zero Vary: Cookie, and zero panics.
func FuzzShareRouteAndCSP(f *testing.F) {
	dir := f.TempDir()
	coverRoot := filepath.Join(dir, "covers")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		f.Fatalf("store.Open: %v", err)
	}
	f.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      coverRoot,
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	f.Cleanup(func() { _ = cat.Close() })

	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		BaseURL:          "https://books.example.test",
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		f.Fatalf("web.New: %v", err)
	}
	f.Cleanup(srv.Close)

	u, err := svc.RegisterLocal(service.RegisterInput{
		Handle:      "sharefuzz",
		DisplayName: "Share Fuzz",
		Email:       "sharefuzz@example.test",
		Password:    "password1234",
	})
	if err != nil {
		f.Fatalf("RegisterLocal: %v", err)
	}
	sessTok, _, err := svc.CreateSession(u.ID)
	if err != nil {
		f.Fatalf("CreateSession: %v", err)
	}

	colors := [...]color.RGBA{
		{0x44, 0x62, 0x80, 0xFF},
		{0x7A, 0x45, 0x3A, 0xFF},
		{0x36, 0x68, 0x52, 0xFF},
		{0x6A, 0x52, 0x7A, 0xFF},
	}
	for i, col := range colors {
		digest := writeBenchCoverJPEG(f, coverRoot, 240, 360, col)
		w, err := st.PutWork(model.Work{
			Key:         fmt.Sprintf("fuzz-w-%d", i+1),
			Title:       fmt.Sprintf("Fuzz Book %d <script>alert(1)</script>", i+1),
			Authors:     []string{fmt.Sprintf("Author %d", i+1)},
			Year:        int16(2000 + i),
			MedianPages: 320,
		})
		if err != nil {
			f.Fatalf("PutWork: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:      w.ID,
			Title:       w.Title,
			Format:      model.FormatHardcover,
			PageCount:   320,
			CoverSHA256: digest,
		})
		if err != nil {
			f.Fatalf("PutEdition: %v", err)
		}
		if _, err := svc.AddBook(u.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
			f.Fatalf("AddBook: %v", err)
		}
		rat := model.Rating(18)
		if _, _, err := svc.FinishBook(u.ID, w.ID, service.FinishBookInput{
			StartedDate: 20260102,
			EndedDate:   20260205,
			Rating:      &rat,
		}); err != nil {
			f.Fatalf("FinishBook: %v", err)
		}
		if _, err := svc.SetFavorite(u.ID, w.ID, true, uint8(i+1)); err != nil {
			f.Fatalf("SetFavorite: %v", err)
		}
	}

	_, wrapTok, err := svc.CreateShareLink(u.ID, service.CreateShareLinkInput{
		Kind:       model.ShareKindWrapYear,
		Year:       2026,
		Title:      "2026 Wrap",
		ShowHandle: true,
	})
	if err != nil {
		f.Fatalf("CreateShareLink wrap: %v", err)
	}
	_, favTok, err := svc.CreateShareLink(u.ID, service.CreateShareLinkInput{
		Kind:       model.ShareKindFavorites,
		Title:      "Top Picks",
		ShowHandle: false,
	})
	if err != nil {
		f.Fatalf("CreateShareLink fav: %v", err)
	}
	revLink, revTok, err := svc.CreateShareLink(u.ID, service.CreateShareLinkInput{
		Kind: model.ShareKindFavorites,
	})
	if err != nil {
		f.Fatalf("CreateShareLink rev: %v", err)
	}
	if err := svc.RevokeShareLink(u.ID, revLink.ID); err != nil {
		f.Fatalf("RevokeShareLink: %v", err)
	}

	// Seeds covering valid tokens, revoked tokens, traversal, XSS payloads, empty/extra slashes.
	f.Add(wrapTok, false, uint8(0), true, true)
	f.Add(wrapTok, true, uint8(0), true, false)
	f.Add(favTok, false, uint8(0), false, true)
	f.Add(favTok, true, uint8(1), true, false)
	f.Add(revTok, false, uint8(0), true, true)
	f.Add(revTok, true, uint8(0), true, false)
	f.Add("", false, uint8(0), true, false)
	f.Add("/", false, uint8(0), true, false)
	f.Add("../settings", false, uint8(0), true, false)
	f.Add("%2e%2e%2fsettings", false, uint8(0), true, false)
	f.Add("<script>alert(1)</script>", false, uint8(0), true, true)
	f.Add("AAAAAAAAAAAAAAAAAAAAAA", false, uint8(0), true, true)
	f.Add("AAAAAAAAAAAAAAAAAAAAAA", true, uint8(0), true, false)
	f.Add(wrapTok+"/extra", false, uint8(0), true, false)
	f.Add(wrapTok, false, uint8(2), true, false) // POST -> 405
	f.Add("card.jpg", true, uint8(0), false, false)

	methods := [...]string{
		http.MethodGet,
		http.MethodHead,
		http.MethodPost,
		http.MethodPut,
		http.MethodDelete,
		http.MethodOptions,
	}

	f.Fuzz(func(t *testing.T, seg string, wantCard bool, methodIdx uint8, sendCookies bool, acceptGzip bool) {
		if len(seg) > 2048 {
			return
		}
		method := methods[int(methodIdx)%len(methods)]
		var reqPath string
		if seg == "" && !wantCard {
			reqPath = "/s"
		} else if wantCard {
			reqPath = "/s/" + seg + "/card.jpg"
		} else {
			reqPath = "/s/" + seg
		}

		// Construct request with valid base target, then assign arbitrary /s/* path directly
		// so ServeHTTP's /s/* dispatcher is tested against raw arbitrary paths without url.Parse panics.
		req := httptest.NewRequest(method, "https://books.example.test/s/seed", nil)
		req.URL.Path = reqPath
		req.URL.RawPath = ""
		if acceptGzip {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		if sendCookies {
			req.AddCookie(&http.Cookie{Name: srv.sessionCookieName(), Value: sessTok})
			req.AddCookie(&http.Cookie{Name: srv.noJSCookieName(), Value: "0"})
		}

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		assertStrictPublicShareResponse(t, reqPath, rec, method)
		// Also verify RedactSharePath never panics on the fuzzed path.
		_ = RedactSharePath(reqPath)
	})
}

// ---------- Benchmark: BenchmarkShareCardCompose ----------

func BenchmarkShareCardCompose(b *testing.B) {
	dir := b.TempDir()
	coverRoot := filepath.Join(dir, "covers")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      coverRoot,
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	b.Cleanup(func() { _ = cat.Close() })

	colors := [...]color.RGBA{
		{0x2C, 0x55, 0x30, 0xFF},
		{0x4A, 0x3C, 0x58, 0xFF},
		{0x6E, 0x45, 0x35, 0xFF},
		{0x2B, 0x4A, 0x64, 0xFF},
	}
	titles := [...]string{
		"The Left Hand of Darkness",
		"Piranesi",
		"The Master and Margarita",
		"A Wizard of Earthsea",
	}
	authors := [...][]string{
		{"Ursula K. Le Guin"},
		{"Susanna Clarke"},
		{"Mikhail Bulgakov"},
		{"Ursula K. Le Guin"},
	}

	cardBooks := make([]service.ShareBook, 4)
	for i := range 4 {
		digest := writeBenchCoverJPEG(b, coverRoot, 300, 450, colors[i])
		cardBooks[i] = service.ShareBook{
			WorkID:      uint32(i + 1),
			EditionID:   uint32(i + 1),
			Title:       titles[i],
			Authors:     authors[i],
			WorkYear:    int16(1968 + i*14),
			CoverSHA256: digest,
			Format:      model.FormatHardcover,
			Rating:      model.Rating(18 + i%3),
		}
	}

	proj := service.ShareProjection{
		Kind:          model.ShareKindWrapYear,
		Year:          2026,
		Title:         "My 2026 Reading Wrap",
		OwnerHandle:   "alice",
		BooksFinished: 48,
		Pages:         16420,
		AudioMinutes:  3750,
		AverageRating: 4.3,
		RatedCount:    41,
		TotalBooks:    48,
		Books:         cardBooks,
		CardBooks:     cardBooks,
	}

	// Warm up sync.Pool canvas and validate 1200x630 JPEG output.
	warm, err := composeShareCardJPEG(cat, proj)
	if err != nil {
		b.Fatalf("warmup composeShareCardJPEG: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(warm))
	if err != nil {
		b.Fatalf("jpeg.DecodeConfig: %v", err)
	}
	if cfg.Width != shareCardWidth || cfg.Height != shareCardHeight {
		b.Fatalf("card dimensions = %dx%d, want %dx%d", cfg.Width, cfg.Height, shareCardWidth, shareCardHeight)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		raw, err := composeShareCardJPEG(cat, proj)
		if err != nil || len(raw) == 0 {
			b.Fatalf("composeShareCardJPEG: err=%v len=%d", err, len(raw))
		}
	}
}

// ---------- Benchmark: BenchmarkShareLookupColdUser ----------

func BenchmarkShareLookupColdUser(b *testing.B) {
	dir := b.TempDir()
	coverRoot := filepath.Join(dir, "covers")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{
		DisableSync:      true,
		MaxResidentUsers: 1,
		UserIdleTTL:      time.Millisecond,
		EvictInterval:    5 * time.Millisecond,
	})
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      coverRoot,
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	b.Cleanup(func() { _ = cat.Close() })

	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		BaseURL:          "https://books.example.test",
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		b.Fatalf("web.New: %v", err)
	}
	b.Cleanup(srv.Close)

	// User 1 (share owner) + User 2 (eviction pusher).
	u1, err := svc.RegisterLocal(service.RegisterInput{
		Handle: "coldowner", Email: "coldowner@example.test", Password: "password1234",
	})
	if err != nil {
		b.Fatalf("RegisterLocal u1: %v", err)
	}
	u2, err := svc.RegisterLocal(service.RegisterInput{
		Handle: "evictor", Email: "evictor@example.test", Password: "password1234",
	})
	if err != nil {
		b.Fatalf("RegisterLocal u2: %v", err)
	}

	digest := writeBenchCoverJPEG(b, coverRoot, 240, 360, color.RGBA{0x2C, 0x55, 0x30, 0xFF})
	// Intentionally omit cat.RefreshCoverCache() so warmReq triggers OpenCoverImage's
	// cover-index self-heal and verifies servePublicShareCard stores under the refreshed coverRev.
	w, err := st.PutWork(model.Work{Key: "cold-w1", Title: "Cold Book", Authors: []string{"Author"}, MedianPages: 300})
	if err != nil {
		b.Fatalf("PutWork: %v", err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatHardcover, PageCount: 300, CoverSHA256: digest})
	if err != nil {
		b.Fatalf("PutEdition: %v", err)
	}
	if _, err := svc.AddBook(u1.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
		b.Fatalf("AddBook u1: %v", err)
	}
	if _, err := svc.SetFavorite(u1.ID, w.ID, true, 1); err != nil {
		b.Fatalf("SetFavorite u1: %v", err)
	}
	if _, err := svc.AddBook(u2.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
		b.Fatalf("AddBook u2: %v", err)
	}

	_, activeTok, err := svc.CreateShareLink(u1.ID, service.CreateShareLinkInput{
		Kind:       model.ShareKindFavorites,
		Title:      "Cold Favorites",
		ShowHandle: true,
	})
	if err != nil {
		b.Fatalf("CreateShareLink: %v", err)
	}
	if err := st.CompactForce(); err != nil {
		b.Fatalf("CompactForce: %v", err)
	}

	// Warm /s/<tok>/card.jpg once so shareCardCache holds u1's rendered JPEG.
	warmReq := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/"+activeTok+"/card.jpg", nil)
	warmRec := httptest.NewRecorder()
	srv.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warm card.jpg status = %d, want 200", warmRec.Code)
	}

	// Evict u1 to COLD by sleeping past UserIdleTTL and accessing u2 until eviction completes.
	evictBefore := st.Stats().CleanEvictionsTotal + st.Stats().DirtyEvictionsTotal
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(8 * time.Millisecond)
		if _, err := svc.ListBooks(u2.ID, service.BooksFilter{ShelfSlot: -1}); err != nil {
			b.Fatalf("ListBooks u2: %v", err)
		}
		cur := st.Stats()
		if (cur.CleanEvictionsTotal+cur.DirtyEvictionsTotal) > evictBefore && cur.ResidentUsers <= 1 {
			break
		}
	}
	if cur := st.Stats(); cur.ResidentUsers > 1 {
		b.Fatalf("failed to evict share owner to cold: stats=%+v", cur)
	}

	b.Run("CardCacheHit_ZeroHydrations", func(b *testing.B) {
		hydrationsBefore := st.Stats().HydrationsTotal
		req := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/"+activeTok+"/card.jpg", nil)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("card cache hit status = %d, want 200", rec.Code)
			}
		}
		b.StopTimer()
		hydrationsAfter := st.Stats().HydrationsTotal
		if hydrationsAfter != hydrationsBefore {
			b.Fatalf("expected 0 PZU1 hydrations on cold-user card cache hit, got %d", hydrationsAfter-hydrationsBefore)
		}
	})

	b.Run("InvalidTokenPage_ZeroHydrations", func(b *testing.B) {
		hydrationsBefore := st.Stats().HydrationsTotal
		req := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/AAAAAAAAAAAAAAAAAAAAAA", nil)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				b.Fatalf("invalid token page status = %d, want 404", rec.Code)
			}
		}
		b.StopTimer()
		hydrationsAfter := st.Stats().HydrationsTotal
		if hydrationsAfter != hydrationsBefore {
			b.Fatalf("expected 0 PZU1 hydrations on invalid token page, got %d", hydrationsAfter-hydrationsBefore)
		}
	})

	b.Run("InvalidTokenCard_ZeroHydrations", func(b *testing.B) {
		hydrationsBefore := st.Stats().HydrationsTotal
		req := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/AAAAAAAAAAAAAAAAAAAAAA/card.jpg", nil)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				b.Fatalf("invalid token card status = %d, want 404", rec.Code)
			}
		}
		b.StopTimer()
		hydrationsAfter := st.Stats().HydrationsTotal
		if hydrationsAfter != hydrationsBefore {
			b.Fatalf("expected 0 PZU1 hydrations on invalid token card, got %d", hydrationsAfter-hydrationsBefore)
		}
	})
}
