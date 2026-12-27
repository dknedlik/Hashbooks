package web

import (
	"bytes"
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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

var (
	reReauthField      = regexp.MustCompile(`name="reauth_token"\s+value="([^"]+)"`)
	reShareURLCode     = regexp.MustCompile(`https?://[^"<>\s]+/s/[A-Za-z0-9_-]{22}`)
	reShareForm        = regexp.MustCompile(`(?s)<form[^>]+action="/share"[^>]*>.*?</form>`)
	reShareCSRFField   = regexp.MustCompile(`name="csrf"\s+value="([^"]+)"`)
	reShareActionField = regexp.MustCompile(`name="action"\s+value="([^"]+)"`)
)

func extractShareCSRF(t *testing.T, body, shareAction string) string {
	t.Helper()
	for _, form := range reShareForm.FindAllString(body, -1) {
		am := reShareActionField.FindStringSubmatch(form)
		if len(am) != 2 || am[1] != shareAction {
			continue
		}
		cm := reShareCSRFField.FindStringSubmatch(form)
		if len(cm) == 2 {
			return cm[1]
		}
	}
	t.Fatalf("could not find /share form CSRF token for action %q", shareAction)
	return ""
}

func extractDeleteReauthToken(t *testing.T, body string) string {
	t.Helper()
	m := reReauthField.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("could not find delete reauth_token in settings HTML")
	}
	return m[1]
}

func assertAllPublicShareHeaders(t *testing.T, label string, rec *httptest.ResponseRecorder) {
	t.Helper()
	h := rec.Header()
	if got := h.Get("Content-Security-Policy"); got != publicShareCSP {
		t.Errorf("%s: CSP = %q, want %q", label, got, publicShareCSP)
	}
	if got := h.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("%s: Referrer-Policy = %q, want no-referrer", label, got)
	}
	if got := h.Get("X-Robots-Tag"); got != "noindex, nofollow, noarchive" {
		t.Errorf("%s: X-Robots-Tag = %q, want noindex, nofollow, noarchive", label, got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", label, got)
	}
	if got := h.Get("Cache-Control"); got != "no-store" {
		t.Errorf("%s: Cache-Control = %q, want no-store", label, got)
	}
	if strings.Contains(strings.ToLower(h.Get("Vary")), "cookie") {
		t.Errorf("%s: must not emit Vary: Cookie, got %q", label, h.Get("Vary"))
	}
}

func writeTestCoverJPEG(t *testing.T, coverRoot string, w, h int, col color.RGBA) [32]byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode test cover jpeg: %v", err)
	}
	raw := buf.Bytes()
	digest := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(digest[:])
	dir := filepath.Join(coverRoot, hexSum[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hexSum+".jpg"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return digest
}

func writeHostileOversizedCoverPNG(t *testing.T, coverRoot string, w, h int) [32]byte {
	t.Helper()
	// Paletted 1-color PNG compresses tiny on disk (< 30 KiB) while declaring huge dimensions (> 2048x2048).
	pal := color.Palette{color.RGBA{0x10, 0x20, 0x30, 0xFF}}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode oversized png: %v", err)
	}
	raw := buf.Bytes()
	digest := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(digest[:])
	dir := filepath.Join(coverRoot, hexSum[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hexSum+".jpg"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestPhase4PublicShareStrictHeadersAndErrors(t *testing.T) {
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Options{
		InsecureHTTP: true,
		BaseURL:      "https://books.example.com",
	})
	env.now = now
	// Enable rate limiting explicitly (newTestEnv forces DisableRateLimit=true).
	env.srv.opts.DisableRateLimit = false
	env.srv.genLimit = newIPLimiter(20, 60, func() time.Time { return env.now })
	env.srv.authLimit = newIPLimiter(2, 10, func() time.Time { return env.now })
	env.srv.shareLimit = newIPLimiter(5, 20, func() time.Time { return env.now })
	env.srv.shareCardLimit = newIPLimiter(1, 5, func() time.Time { return env.now })

	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"alice"},
		"email":    {"alice@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	// Create one expired link and one revoked link to check indistinguishable 404s.
	expLink, expTok, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{
		Kind:      model.ShareKindFavorites,
		ExpiresAt: now.Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("create expiring link: %v", err)
	}
	revLink, revTok, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{
		Kind: model.ShareKindFavorites,
	})
	if err != nil {
		t.Fatalf("create revocable link: %v", err)
	}
	if err := env.svc.RevokeShareLink(1, revLink.ID); err != nil {
		t.Fatalf("revoke link: %v", err)
	}
	activeLink, activeTok, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{
		Kind: model.ShareKindFavorites,
	})
	if err != nil || expLink.ID == 0 || activeLink.ID == 0 {
		t.Fatalf("create active link: %v", err)
	}

	// Advance clock past expLink's expiry.
	env.now = env.now.Add(2 * time.Minute)

	// Send cookies (session + hb_nojs=0) to prove /s/* completely ignores them!
	progCookie := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "0"}
	notFoundPaths := []string{
		"/s",
		"/s/",
		"/s/malformed!token",
		"/s/AAAAAAAAAAAAAAAAAAAAAA", // valid base64url, unknown token
		"/s/" + expTok,
		"/s/" + revTok,
		"/s/" + revTok + "/card.jpg",
		"/s/" + activeTok + "/extra",
	}
	var baselineBody string
	for _, p := range notFoundPaths {
		rec := env.do(http.MethodGet, p, nil, "", []*http.Cookie{sid, progCookie}, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", p, rec.Code)
		}
		assertAllPublicShareHeaders(t, p, rec)
		assertStrictZeroJSAndCSP(t, p, rec, true)
		if !bytes.Equal(rec.Body.Bytes(), env.srv.static404[1].raw) {
			t.Errorf("%s: body did not match strict static404[1]", p)
		}
		if baselineBody == "" {
			baselineBody = rec.Body.String()
		} else if rec.Body.String() != baselineBody {
			t.Errorf("%s: 404 body differs from baseline (distinguishable error)", p)
		}
	}

	// Non-GET/HEAD method on /s/* returns 405 with strict headers.
	postRec := env.do(http.MethodPost, "/s/"+activeTok, nil, "", nil, nil)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /s/{token}: got %d, want 405", postRec.Code)
	}
	assertAllPublicShareHeaders(t, "POST /s/{token}", postRec)

	// Dedicated tighter rate limiter on /s/{token}/card.jpg returns strict static429[1].
	var hit429 bool
	for i := range 10 {
		rec := env.do(http.MethodGet, "/s/"+activeTok+"/card.jpg", nil, "", []*http.Cookie{sid, progCookie}, nil)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			assertAllPublicShareHeaders(t, fmt.Sprintf("card 429 #%d", i), rec)
			assertStrictZeroJSAndCSP(t, fmt.Sprintf("card 429 #%d", i), rec, true)
			if !bytes.Equal(rec.Body.Bytes(), env.srv.static429[1].raw) {
				t.Errorf("card 429 body did not match strict static429[1]")
			}
			break
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("card #%d: unexpected status %d", i, rec.Code)
		}
		assertAllPublicShareHeaders(t, fmt.Sprintf("card 200 #%d", i), rec)
	}
	if !hit429 {
		t.Fatal("expected tighter /s/{token}/card.jpg rate limiter to trigger 429")
	}

	// RedactSharePath unit checks.
	if got := RedactSharePath("/s/" + activeTok); got != "/s/[redacted]" {
		t.Errorf("RedactSharePath page = %q", got)
	}
	if got := RedactSharePath("/s/" + activeTok + "/card.jpg?v=1"); got != "/s/[redacted]/card.jpg?v=1" {
		t.Errorf("RedactSharePath card = %q", got)
	}
	if got := RedactSharePath("/shelf?q=dune"); got != "/shelf?q=dune" {
		t.Errorf("RedactSharePath non-share = %q", got)
	}
}

func TestPhase4ShareCardJPEGComposeCacheInvalidationAndHostileCover(t *testing.T) {
	var outboundHits atomic.Int32
	fakeRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outboundHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fakeRemote.Close()

	dir := t.TempDir()
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.May, 10, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	coverRoot := filepath.Join(dir, "covers")
	cat := catalog.New(st, svc, catalog.Options{
		OpenLibraryBaseURL: fakeRemote.URL,
		CoversBaseURL:      fakeRemote.URL,
		CoverDir:           coverRoot,
		Now:                func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		BaseURL:          "https://books.example.com",
		Now:              func() time.Time { return now },
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(srv.Close)

	user, err := svc.RegisterLocal(service.RegisterInput{
		Handle:      "reader",
		DisplayName: "Reader",
		Email:       "reader@example.com",
		Password:    "correct-horse-battery",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	validDigest := writeTestCoverJPEG(t, coverRoot, 300, 450, color.RGBA{0x2C, 0x55, 0x30, 0xFF})
	hostileDigest := writeHostileOversizedCoverPNG(t, coverRoot, 3000, 3000)

	// Book 1: valid cached cover.
	w1, _ := st.PutWork(model.Work{Key: "w:1", Title: "Dune", Authors: []string{"Frank Herbert"}, Year: 1965})
	e1, _ := st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Dune", Format: model.FormatPaperback, PageCount: 412, CoverSHA256: validDigest, OpenLibraryCoverID: 12345})
	// Book 2: hostile 3000x3000 cover bomb (must be skipped cleanly without OOM or outbound HTTP!).
	w2, _ := st.PutWork(model.Work{Key: "w:2", Title: "Hyperion", Authors: []string{"Dan Simmons"}, Year: 1989})
	e2, _ := st.PutEdition(model.Edition{WorkID: w2.ID, Title: "Hyperion", Format: model.FormatHardcover, PageCount: 482, CoverSHA256: hostileDigest, OpenLibraryCoverID: 67890})
	// Book 3: no cover + Unicode title + private review/note that MUST NEVER leak!
	w3, _ := st.PutWork(model.Work{Key: "w:3", Title: "物語 — “Quiet” Book", Authors: []string{"Author 三"}, Year: 2024})
	e3, _ := st.PutEdition(model.Edition{WorkID: w3.ID, Title: "物語 — “Quiet” Book", Format: model.FormatAudiobook, AudioSeconds: 18000, OpenLibraryCoverID: 99999})

	for idx, pair := range []struct {
		w, e uint32
		rank uint8
	}{{w1.ID, e1.ID, 1}, {w2.ID, e2.ID, 2}, {w3.ID, e3.ID, 3}} {
		if _, err := svc.AddBook(user.ID, service.AddBookInput{
			WorkID:    pair.w,
			EditionID: pair.e,
			Status:    model.StatusFinished,
		}); err != nil {
			t.Fatalf("add book %d: %v", idx, err)
		}
		if _, err := svc.SetFavorite(user.ID, pair.w, true, pair.rank); err != nil {
			t.Fatalf("set fav %d: %v", idx, err)
		}
		if _, err := svc.RateAndReview(user.ID, pair.w, service.RateReviewInput{
			Rating:             18,
			ReviewText:         "SUPER-SECRET-PRIVATE-REVIEW",
			PrivateNotes:       "SUPER-SECRET-PRIVATE-NOTES",
			ContentWarningNote: "SUPER-SECRET-CW",
		}); err != nil {
			t.Fatalf("review %d: %v", idx, err)
		}
	}

	link, rawTok, err := svc.CreateShareLink(user.ID, service.CreateShareLinkInput{
		Kind:       model.ShareKindFavorites,
		Title:      "My Top Reads 2026",
		ShowHandle: false,
	})
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}

	// 1. HTML share page with hostile Host header: must use BaseURL, never r.Host, never leak private text!
	reqPage := httptest.NewRequest(http.MethodGet, "http://evil.attacker.test/s/"+rawTok, nil)
	reqPage.Header.Set("Accept-Encoding", "gzip")
	recPage := httptest.NewRecorder()
	srv.ServeHTTP(recPage, reqPage)
	if recPage.Code != http.StatusOK {
		t.Fatalf("GET /s/{token}: got %d", recPage.Code)
	}
	assertAllPublicShareHeaders(t, "GET /s/{token}", recPage)
	pageBody := gunzipBody(t, recPage)
	checkPage := httptest.NewRecorder()
	for k, vs := range recPage.Header() {
		checkPage.Header()[k] = vs
	}
	checkPage.Body.WriteString(pageBody)
	assertStrictZeroJSAndCSP(t, "GET /s/{token} (gz)", checkPage, true)
	if !strings.Contains(pageBody, `https://books.example.com/s/`+rawTok+`/card.jpg`) {
		t.Errorf("expected canonical og:image URL from BaseURL in share page")
	}
	if strings.Contains(pageBody, "evil.attacker.test") {
		t.Errorf("share page poisoned by Host header")
	}
	for _, secret := range []string{"SUPER-SECRET-PRIVATE-REVIEW", "SUPER-SECRET-PRIVATE-NOTES", "SUPER-SECRET-CW", "@reader"} {
		if strings.Contains(pageBody, secret) {
			t.Errorf("share page leaked disallowed string %q", secret)
		}
	}

	// 2. First GET /s/{token}/card.jpg: renders valid 1200x630 JPEG, skips hostile cover, makes 0 outbound HTTP calls!
	reqCard1 := httptest.NewRequest(http.MethodGet, "http://books.example.com/s/"+rawTok+"/card.jpg", nil)
	recCard1 := httptest.NewRecorder()
	srv.ServeHTTP(recCard1, reqCard1)
	if recCard1.Code != http.StatusOK {
		t.Fatalf("GET /s/{token}/card.jpg: got %d", recCard1.Code)
	}
	assertAllPublicShareHeaders(t, "card.jpg #1", recCard1)
	if ct := recCard1.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q, want image/jpeg", ct)
	}
	jpgBytes := recCard1.Body.Bytes()
	if len(jpgBytes) < 3 || jpgBytes[0] != 0xFF || jpgBytes[1] != 0xD8 || jpgBytes[2] != 0xFF {
		t.Fatalf("invalid JPEG magic bytes: %x", jpgBytes[:min(8, len(jpgBytes))])
	}
	cfg, fmtName, err := image.DecodeConfig(bytes.NewReader(jpgBytes))
	if err != nil || fmtName != "jpeg" || cfg.Width != 1200 || cfg.Height != 630 {
		t.Fatalf("DecodeConfig = (%dx%d, %q, %v), want 1200x630 jpeg", cfg.Width, cfg.Height, fmtName, err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(jpgBytes)); err != nil {
		t.Fatalf("jpeg.Decode failed: %v", err)
	}
	if got := outboundHits.Load(); got != 0 {
		t.Fatalf("card.jpg/share made %d outbound HTTP calls, want 0", got)
	}

	// 3. Second GET hits LRU cache cleanly.
	srv.shareCards.mu.Lock()
	cachedCount := len(srv.shareCards.entries)
	srv.shareCards.mu.Unlock()
	if cachedCount != 1 {
		t.Fatalf("expected 1 cached share card entry, got %d", cachedCount)
	}
	reqCard2 := httptest.NewRequest(http.MethodGet, "http://books.example.com/s/"+rawTok+"/card.jpg", nil)
	recCard2 := httptest.NewRecorder()
	srv.ServeHTTP(recCard2, reqCard2)
	if recCard2.Code != http.StatusOK || !bytes.Equal(recCard2.Body.Bytes(), jpgBytes) {
		t.Fatalf("cached card mismatch: code=%d len=%d vs %d", recCard2.Code, recCard2.Body.Len(), len(jpgBytes))
	}

	// 4. Revoke link + purge cache -> immediate 404.
	if err := svc.RevokeShareLink(user.ID, link.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	srv.shareCards.purgeLink(user.ID, link.ID)
	srv.shareCards.mu.Lock()
	afterPurge := len(srv.shareCards.entries)
	srv.shareCards.mu.Unlock()
	if afterPurge != 0 {
		t.Fatalf("expected 0 cached entries after purgeLink, got %d", afterPurge)
	}
	reqCard3 := httptest.NewRequest(http.MethodGet, "http://books.example.com/s/"+rawTok+"/card.jpg", nil)
	recCard3 := httptest.NewRecorder()
	srv.ServeHTTP(recCard3, reqCard3)
	if recCard3.Code != http.StatusNotFound {
		t.Fatalf("revoked card.jpg: got %d, want 404", recCard3.Code)
	}
	assertAllPublicShareHeaders(t, "revoked card.jpg", recCard3)

	// 5. LRU cache enforces both byte cap and entry cap.
	smallCache := newShareCardCache()
	smallCache.maxBytes = 100
	smallCache.maxEntries = 3
	for i := range 5 {
		var k shareCardKey
		k.shareRev = uint32(i + 1)
		smallCache.put(shareCardEntry{
			key:    k,
			userID: 1,
			linkID: uint32(i + 1),
			data:   bytes.Repeat([]byte{byte(i)}, 40),
		})
	}
	smallCache.mu.Lock()
	if smallCache.totalBytes > smallCache.maxBytes || len(smallCache.entries) > smallCache.maxEntries {
		t.Errorf("LRU exceeded caps: bytes=%d/%d entries=%d/%d", smallCache.totalBytes, smallCache.maxBytes, len(smallCache.entries), smallCache.maxEntries)
	}
	smallCache.mu.Unlock()
}

func TestPhase4ShareBaseURLRequiredAndManagementPOST(t *testing.T) {
	// 1. BaseURL unset -> POST /share create fails cleanly (400) and creates 0 links!
	noBase := newTestEnv(t, Options{InsecureHTTP: true, BaseURL: ""})
	reg0 := noBase.postAnonForm(t, "/register", url.Values{
		"handle":   {"nobase"},
		"email":    {"nobase@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid0 := findCookie(reg0, noBase.srv.sessionCookieName())
	settings0 := noBase.get("/settings", sid0)
	if !strings.Contains(settings0.Body.String(), "-base-url") {
		t.Errorf("expected settings notice when BaseURL is unset")
	}
	// Mint a valid CSRF token for "share:create" from the session directly to prove handler refuses even with valid CSRF.
	sess0, _, err := noBase.svc.AuthenticateSession(sid0.Value)
	if err != nil {
		t.Fatal(err)
	}
	csrfNoBase := service.SignCSRF(sess0.CSRFSecret, "share:create")
	recNoBase := noBase.postForm("/share", url.Values{
		"csrf":   {csrfNoBase},
		"action": {"create"},
		"kind":   {"favorites"},
	}, sid0)
	if recNoBase.Code != http.StatusBadRequest {
		t.Fatalf("POST /share without BaseURL: got %d, want 400", recNoBase.Code)
	}
	links0, _ := noBase.svc.ListShareLinks(1)
	if len(links0) != 0 {
		t.Fatalf("expected 0 share links when BaseURL unset, got %d", len(links0))
	}

	// 2. With valid BaseURL -> full create / one-time URL / per-action CSRF / regenerate / id==0 rejection / revoke flow.
	env := newTestEnv(t, Options{InsecureHTTP: true, BaseURL: "https://books.example.com"})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"sharer"},
		"email":    {"sharer@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	// Missing CSRF rejected with 403.
	noCSRF := env.postForm("/share", url.Values{"action": {"create"}, "kind": {"favorites"}}, sid)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("POST /share without CSRF: got %d, want 403", noCSRF.Code)
	}

	// Legacy shared "share" CSRF token must be rejected with 403 for all actions.
	sessMain, _, err := env.svc.AuthenticateSession(sid.Value)
	if err != nil {
		t.Fatal(err)
	}
	legacyCSRF := service.SignCSRF(sessMain.CSRFSecret, "share")
	for _, act := range []string{"create", "regenerate", "revoke"} {
		vals := url.Values{"csrf": {legacyCSRF}, "action": {act}, "kind": {"favorites"}, "id": {"1"}}
		if rec := env.postForm("/share", vals, sid); rec.Code != http.StatusForbidden {
			t.Fatalf("POST /share %s with legacy 'share' CSRF: got %d, want 403", act, rec.Code)
		}
	}

	settings1 := env.get("/settings", sid)
	csrfCreate := extractShareCSRF(t, settings1.Body.String(), "create")

	// Create link.
	createRec := env.postForm("/share", url.Values{
		"csrf":        {csrfCreate},
		"action":      {"create"},
		"kind":        {"wrap_year"},
		"year":        {"2026"},
		"title":       {"2026 Reading"},
		"show_handle": {"1"},
	}, sid)
	if createRec.Code != http.StatusSeeOther || createRec.Header().Get("Location") != "/settings" {
		t.Fatalf("POST /share create: got %d -> %q", createRec.Code, createRec.Header().Get("Location"))
	}
	flashCookie := findCookie(createRec, env.srv.shareFlashCookieName())
	if flashCookie == nil {
		t.Fatal("expected one-time share flash cookie")
	}

	// First GET /settings displays raw canonical URL once (with data-copy button).
	settings2 := env.get("/settings", sid, flashCookie)
	body2 := settings2.Body.String()
	firstURL := reShareURLCode.FindString(body2)
	if firstURL == "" || !strings.HasPrefix(firstURL, "https://books.example.com/s/") {
		t.Fatalf("expected canonical share URL on first settings render, got %q", firstURL)
	}
	if !strings.Contains(body2, `data-copy="`+firstURL+`"`) {
		t.Errorf("expected data-copy attribute for one-time share URL")
	}

	// Reloading /settings does NOT show raw URL again!
	settings3 := env.get("/settings", sid, flashCookie)
	body3 := settings3.Body.String()
	if strings.Contains(body3, firstURL) {
		t.Fatalf("raw share URL must only be shown once")
	}

	firstTok := strings.TrimPrefix(firstURL, "https://books.example.com/s/")
	if rec := env.get("/s/" + firstTok); rec.Code != http.StatusOK {
		t.Fatalf("GET created /s/{token}: got %d, want 200", rec.Code)
	}
	// Populate card cache for firstTok.
	if rec := env.get("/s/" + firstTok + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("GET created card.jpg: got %d, want 200", rec.Code)
	}

	links, _ := env.svc.ListShareLinks(1)
	if len(links) != 1 {
		t.Fatalf("expected 1 link, got %d", len(links))
	}
	linkIDStr := fmt.Sprintf("%d", links[0].ID)

	// Extract distinct per-action CSRF tokens from settings3 and verify cross-action reuse is rejected with 403!
	csrfCreate3 := extractShareCSRF(t, body3, "create")
	csrfRegen3 := extractShareCSRF(t, body3, "regenerate")
	csrfRevoke3 := extractShareCSRF(t, body3, "revoke")
	crossCases := []struct {
		name   string
		token  string
		action string
	}{
		{"create->regenerate", csrfCreate3, "regenerate"},
		{"create->revoke", csrfCreate3, "revoke"},
		{"regenerate->create", csrfRegen3, "create"},
		{"regenerate->revoke", csrfRegen3, "revoke"},
		{"revoke->create", csrfRevoke3, "create"},
		{"revoke->regenerate", csrfRevoke3, "regenerate"},
	}
	for _, tc := range crossCases {
		bad := env.postForm("/share", url.Values{
			"csrf":   {tc.token},
			"action": {tc.action},
			"kind":   {"favorites"},
			"id":     {linkIDStr},
		}, sid)
		if bad.Code != http.StatusForbidden {
			t.Fatalf("cross-action CSRF %s: got %d, want 403", tc.name, bad.Code)
		}
	}
	if linksCheck, _ := env.svc.ListShareLinks(1); len(linksCheck) != 1 || linksCheck[0].Rev != links[0].Rev {
		t.Fatalf("rejected cross-action CSRF mutated share links: got %+v", linksCheck)
	}

	// Reject id == 0 on both regenerate and revoke (using their own per-action CSRF tokens)!
	for _, pair := range []struct {
		act  string
		csrf string
	}{
		{"regenerate", csrfRegen3},
		{"revoke", csrfRevoke3},
	} {
		bad := env.postForm("/share", url.Values{
			"csrf":   {pair.csrf},
			"action": {pair.act},
			"id":     {"0"},
		}, sid)
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("POST /share %s id=0: got %d, want 400", pair.act, bad.Code)
		}
	}
	if linksCheck, _ := env.svc.ListShareLinks(1); len(linksCheck) != 1 {
		t.Fatalf("id=0 must not revoke existing links")
	}

	// Regenerate link -> old token 404, cache purged, new URL shown once and returns 200.
	regenRec := env.postForm("/share", url.Values{
		"csrf":   {csrfRegen3},
		"action": {"regenerate"},
		"id":     {linkIDStr},
	}, sid)
	if regenRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /share regenerate: got %d", regenRec.Code)
	}
	regenFlash := findCookie(regenRec, env.srv.shareFlashCookieName())
	if regenFlash == nil {
		t.Fatal("expected share flash cookie after regenerate")
	}
	settings4 := env.get("/settings", sid, regenFlash)
	secondURL := reShareURLCode.FindString(settings4.Body.String())
	if secondURL == "" || secondURL == firstURL {
		t.Fatalf("expected fresh regenerated URL, got %q (old %q)", secondURL, firstURL)
	}
	if rec := env.get("/s/" + firstTok + "/card.jpg"); rec.Code != http.StatusNotFound {
		t.Fatalf("old token after regenerate: got %d, want 404", rec.Code)
	}
	secondTok := strings.TrimPrefix(secondURL, "https://books.example.com/s/")
	if rec := env.get("/s/" + secondTok + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("new token after regenerate: got %d, want 200", rec.Code)
	}

	// Revoke link -> 404 + cache purged.
	csrfRevoke4 := extractShareCSRF(t, settings4.Body.String(), "revoke")
	revRec := env.postForm("/share", url.Values{
		"csrf":   {csrfRevoke4},
		"action": {"revoke"},
		"id":     {linkIDStr},
	}, sid)
	if revRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /share revoke: got %d", revRec.Code)
	}
	if rec := env.get("/s/" + secondTok + "/card.jpg"); rec.Code != http.StatusNotFound {
		t.Fatalf("revoked token card.jpg: got %d, want 404", rec.Code)
	}
	env.srv.shareCards.mu.Lock()
	remaining := len(env.srv.shareCards.entries)
	env.srv.shareCards.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 cached cards after revoke, got %d", remaining)
	}
}

func TestPhase4ScopeShareCheckboxAndLabeling(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"scopetest"},
		"email":    {"scope@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	settings := env.get("/settings", sid)
	body := settings.Body.String()
	// Share checkbox must exist and be UNCHECKED by default.
	if !strings.Contains(body, `name="scopes" value="share">`) {
		t.Fatalf("expected unchecked share scope checkbox in settings.html")
	}
	if strings.Contains(body, `value="share" checked`) {
		t.Fatalf("share scope checkbox must NOT be checked by default")
	}

	csrf := extractCSRFForAction(t, body, "/settings/tokens/create")
	rec := env.postForm("/settings/tokens/create", url.Values{
		"csrf":   {csrf},
		"label":  {"Share Bot"},
		"scopes": {"read", "share"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create token: got %d", rec.Code)
	}

	toks, err := env.svc.ListAccessTokens(1)
	if err != nil || len(toks) != 1 {
		t.Fatalf("ListAccessTokens: len=%d err=%v", len(toks), err)
	}
	wantScopes := model.ScopeRead | model.ScopeShare
	if toks[0].Scopes != wantScopes {
		t.Fatalf("scopes = %d, want %d", toks[0].Scopes, wantScopes)
	}
	if got := scopeLabel(toks[0].Scopes); got != "read, share" {
		t.Fatalf("scopeLabel = %q, want %q", got, "read, share")
	}
	if got := scopeLabel(model.ScopeRead | model.ScopeWrite | model.ScopeShare); got != "read, write, share" {
		t.Fatalf("scopeLabel all = %q", got)
	}

	settingsAfter := env.get("/settings", sid)
	if !strings.Contains(settingsAfter.Body.String(), "read, share") {
		t.Errorf("expected rendered token table to display %q", "read, share")
	}
}

func TestPhase4ExportJSONStrictIncludeRemovedAndSettingsLinks(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"exporter"},
		"email":    {"exporter@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	settings := env.get("/settings", sid)
	for _, href := range []string{
		`href="/settings/export.json"`,
		`href="/settings/export.json?include_removed=1"`,
		`href="/export/reads.csv"`,
		`href="/export/notes.csv"`,
	} {
		if !strings.Contains(settings.Body.String(), href) {
			t.Errorf("settings.html missing export link %s", href)
		}
	}

	w1, _ := env.st.PutWork(model.Work{Key: "w:live", Title: "Live Book", Authors: []string{"A"}})
	e1, _ := env.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Live Book", Format: model.FormatPaperback})
	w2, _ := env.st.PutWork(model.Work{Key: "w:rem", Title: "Removed Book", Authors: []string{"B"}})
	e2, _ := env.st.PutEdition(model.Edition{WorkID: w2.ID, Title: "Removed Book", Format: model.FormatPaperback})
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: w1.ID, EditionID: e1.ID, Status: model.StatusFinished}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: w2.ID, EditionID: e2.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.RemoveBook(1, w2.ID, false); err != nil {
		t.Fatal(err)
	}

	decodeBookCount := func(path string) int {
		rec := env.get(path, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", path, rec.Code)
		}
		var doc struct {
			Books []json.RawMessage `json:"books"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		return len(doc.Books)
	}
	if n := decodeBookCount("/settings/export.json"); n != 1 {
		t.Fatalf("default export books = %d, want 1", n)
	}
	if n := decodeBookCount("/settings/export.json?include_removed=0"); n != 1 {
		t.Fatalf("include_removed=0 books = %d, want 1", n)
	}
	if n := decodeBookCount("/settings/export.json?include_removed=1"); n != 2 {
		t.Fatalf("include_removed=1 books = %d, want 2", n)
	}

	for _, bad := range []string{
		"/settings/export.json?include_removed=yes",
		"/settings/export.json?include_removed=true",
		"/settings/export.json?include_removed=",
		"/settings/export.json?include_removed=2",
		"/settings/export.json?include_removed=1&include_removed=1",
	} {
		rec := env.get(bad, sid)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: got %d, want 400", bad, rec.Code)
		}
	}
}

func TestPhase4DeleteAccountReauthPurgeImportAndIsolation(t *testing.T) {
	now := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Options{
		InsecureHTTP: true,
		BaseURL:      "https://books.example.com",
	})
	env.now = now

	// User 1 (victim/target to erase) and User 2 (bystander whose state must remain intact).
	reg1 := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"eraseuser"},
		"email":    {"erase@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid1 := findCookie(reg1, env.srv.sessionCookieName())
	reg2 := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"keepuser"},
		"email":    {"keep@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid2 := findCookie(reg2, env.srv.sessionCookieName())

	// Seed transient state for both users.
	sess1, _, err := env.svc.AuthenticateSession(sid1.Value)
	if err != nil {
		t.Fatal(err)
	}
	sess2, _, err := env.svc.AuthenticateSession(sid2.Value)
	if err != nil {
		t.Fatal(err)
	}
	env.srv.totpMu.Lock()
	env.srv.totpPending[sess1.TokenHash] = pendingTOTP{userID: 1, base32: "ABC", expires: now.Add(time.Hour)}
	env.srv.totpPending[sess2.TokenHash] = pendingTOTP{userID: 2, base32: "DEF", expires: now.Add(time.Hour)}
	env.srv.totpMu.Unlock()

	nonce1, err := env.srv.storePendingOAuth2FA(1)
	if err != nil {
		t.Fatal(err)
	}
	nonce2, err := env.srv.storePendingOAuth2FA(2)
	if err != nil {
		t.Fatal(err)
	}
	linkNonce1, err := env.srv.stageOAuthLink(stagedOAuthLink{provider: "apple", subjectID: "s1", expectedUserID: 1, expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	linkNonce2, err := env.srv.stageOAuthLink(stagedOAuthLink{provider: "apple", subjectID: "s2", expectedUserID: 2, expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.tokFlashMu.Lock()
	env.srv.tokFlash["tf1"] = oneTimeToken{kind: "token", userID: 1, label: "t1", raw: "hb_1", expires: now.Add(time.Hour)}
	env.srv.tokFlash["tf2"] = oneTimeToken{kind: "token", userID: 2, label: "t2", raw: "hb_2", expires: now.Add(time.Hour)}
	env.srv.tokFlashMu.Unlock()

	// Seed share links and warm share card cache for both users.
	_, tok1, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{Kind: model.ShareKindFavorites})
	if err != nil {
		t.Fatal(err)
	}
	_, tok2, err := env.svc.CreateShareLink(2, service.CreateShareLinkInput{Kind: model.ShareKindFavorites})
	if err != nil {
		t.Fatal(err)
	}
	if rec := env.get("/s/" + tok1 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("warm card 1: %d", rec.Code)
	}
	if rec := env.get("/s/" + tok2 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("warm card 2: %d", rec.Code)
	}

	// Seed an import job + staged CSV + leftover temp file for User 1.
	job1, err := env.st.PutImportJob(1, model.ImportJob{
		UserID:    1,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportPending,
		CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	csv1Path := env.srv.imports.csvPath(job1.ID)
	tmp1Path := filepath.Join(env.srv.imports.dir, fmt.Sprintf(".job-%d-partial.tmp", job1.ID))
	if err := os.WriteFile(csv1Path, []byte("Title,Author\nDune,Frank Herbert\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp1Path, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. CSRF required.
	noCSRF := env.postForm("/settings/delete-account", url.Values{
		"confirm_handle": {"eraseuser"},
		"password":       {"correct-horse-battery"},
	}, sid1)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("delete without CSRF: got %d, want 403", noCSRF.Code)
	}

	// 2. Re-auth proof required: wrong user's token must fail and not erase.
	s1Page := env.get("/settings", sid1)
	csrf1 := extractCSRFForAction(t, s1Page.Body.String(), "/settings/delete-account")
	reauth1 := extractDeleteReauthToken(t, s1Page.Body.String())

	s2Page := env.get("/settings", sid2)
	reauth2 := extractDeleteReauthToken(t, s2Page.Body.String())

	wrongUserReauth := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf1},
		"reauth_token":   {reauth2},
		"confirm_handle": {"eraseuser"},
		"password":       {"correct-horse-battery"},
	}, sid1)
	if wrongUserReauth.Code != http.StatusForbidden {
		t.Fatalf("delete with other user's reauth_token: got %d, want 403", wrongUserReauth.Code)
	}

	// 3. Wrong password consumes single-use reauth_token -> replay with right password must ALSO fail!
	wrongPW := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf1},
		"reauth_token":   {reauth1},
		"confirm_handle": {"eraseuser"},
		"password":       {"wrong-password"},
	}, sid1)
	if wrongPW.Code != http.StatusForbidden {
		t.Fatalf("delete with wrong password: got %d, want 403", wrongPW.Code)
	}
	replay := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf1},
		"reauth_token":   {reauth1},
		"confirm_handle": {"eraseuser"},
		"password":       {"correct-horse-battery"},
	}, sid1)
	if replay.Code != http.StatusForbidden {
		t.Fatalf("replay of single-use reauth_token: got %d, want 403", replay.Code)
	}

	// 4. Fresh reauth_token + valid CSRF + handle + password -> erases User 1 cleanly!
	s1Fresh := env.get("/settings", sid1)
	csrfFresh := extractCSRFForAction(t, s1Fresh.Body.String(), "/settings/delete-account")
	reauthFresh := extractDeleteReauthToken(t, s1Fresh.Body.String())

	delRec := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrfFresh},
		"reauth_token":   {reauthFresh},
		"confirm_handle": {"eraseuser"},
		"password":       {"correct-horse-battery"},
	}, sid1)
	if delRec.Code != http.StatusSeeOther || delRec.Header().Get("Location") != "/" {
		t.Fatalf("delete-account: got %d -> %q (%s)", delRec.Code, delRec.Header().Get("Location"), delRec.Body.String())
	}
	clearedSid := findCookie(delRec, env.srv.sessionCookieName())
	if clearedSid == nil || clearedSid.MaxAge != -1 {
		t.Errorf("expected session cookie cleared on delete-account, got %+v", clearedSid)
	}

	// 5. Verify all transient state purged for User 1, preserved for User 2.
	env.srv.totpMu.Lock()
	_, hasTOTP1 := env.srv.totpPending[sess1.TokenHash]
	_, hasTOTP2 := env.srv.totpPending[sess2.TokenHash]
	env.srv.totpMu.Unlock()
	if hasTOTP1 || !hasTOTP2 {
		t.Errorf("totpPending purge mismatch: u1=%v u2=%v", hasTOTP1, hasTOTP2)
	}

	env.srv.oauth2FAMu.Lock()
	_, has2FA1 := env.srv.oauth2FAPending[nonce1]
	_, has2FA2 := env.srv.oauth2FAPending[nonce2]
	env.srv.oauth2FAMu.Unlock()
	if has2FA1 || !has2FA2 {
		t.Errorf("oauth2FAPending purge mismatch: u1=%v u2=%v", has2FA1, has2FA2)
	}

	env.srv.stagedLinksMu.Lock()
	_, hasLink1 := env.srv.stagedLinks[linkNonce1]
	_, hasLink2 := env.srv.stagedLinks[linkNonce2]
	env.srv.stagedLinksMu.Unlock()
	if hasLink1 || !hasLink2 {
		t.Errorf("stagedLinks purge mismatch: u1=%v u2=%v", hasLink1, hasLink2)
	}

	env.srv.tokFlashMu.Lock()
	_, hasTF1 := env.srv.tokFlash["tf1"]
	_, hasTF2 := env.srv.tokFlash["tf2"]
	env.srv.tokFlashMu.Unlock()
	if hasTF1 || !hasTF2 {
		t.Errorf("tokFlash purge mismatch: u1=%v u2=%v", hasTF1, hasTF2)
	}

	// Staged CSV + temp file removed durably.
	if _, err := os.Stat(csv1Path); !os.IsNotExist(err) {
		t.Errorf("expected staged CSV %s to be deleted, stat err=%v", csv1Path, err)
	}
	if _, err := os.Stat(tmp1Path); !os.IsNotExist(err) {
		t.Errorf("expected temp file %s to be deleted, stat err=%v", tmp1Path, err)
	}
	// Future import reservations for erased user are blocked.
	if _, ok := env.srv.imports.tryReserveUser(1); ok {
		t.Errorf("expected erased user 1 to be blocked from future import admissions")
	}

	// Share card cache purged for User 1, intact for User 2.
	if rec := env.get("/s/" + tok1 + "/card.jpg"); rec.Code != http.StatusNotFound {
		t.Errorf("erased user share card: got %d, want 404", rec.Code)
	}
	if rec := env.get("/s/" + tok2 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Errorf("live user share card: got %d, want 200", rec.Code)
	}

	// Erased user can no longer access authenticated routes.
	for _, route := range []string{"/shelf", "/settings", "/settings/export.json"} {
		rec := env.get(route, sid1)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("erased user GET %s: got %d -> %q, want 303 -> /login", route, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Erased user cannot have new transient entries reinserted.
	if _, err := env.srv.storePendingOAuth2FA(1); err == nil {
		t.Errorf("expected storePendingOAuth2FA to reject erased user 1")
	}
	if _, err := env.srv.stageOAuthLink(stagedOAuthLink{provider: "apple", subjectID: "s3", expectedUserID: 1, expires: now.Add(time.Hour)}); err == nil {
		t.Errorf("expected stageOAuthLink to reject erased user 1")
	}

	// 6. Test OAuth-only user deletion (checkbox + fresh session + typed handle) and stale session rejection.
	oauthRes, err := env.svc.LoginOrRegisterOAuth(service.OAuthProfile{
		Provider:      "github",
		SubjectID:     "gh-oauth-erase",
		Email:         "oauth@example.com",
		EmailVerified: true,
		DisplayName:   "OAuth User",
	})
	if err != nil {
		t.Fatalf("LoginOrRegisterOAuth: %v", err)
	}
	oauthSid := &http.Cookie{Name: env.srv.sessionCookieName(), Value: oauthRes.SessionToken}

	// Stale session (> 15 min) must be rejected.
	env.now = env.now.Add(20 * time.Minute)
	oauthSettingsStale := env.get("/settings", oauthSid)
	oauthCSRFStale := extractCSRFForAction(t, oauthSettingsStale.Body.String(), "/settings/delete-account")
	oauthReauthStale := extractDeleteReauthToken(t, oauthSettingsStale.Body.String())
	staleDel := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {oauthCSRFStale},
		"reauth_token":   {oauthReauthStale},
		"confirm_handle": {oauthRes.User.Handle},
		"confirm_delete": {"1"},
	}, oauthSid)
	if staleDel.Code != http.StatusForbidden {
		t.Fatalf("stale OAuth session delete: got %d, want 403", staleDel.Code)
	}

	// Fresh OAuth session succeeds with confirm_delete=1 + handle.
	freshTok, _, err := env.svc.CreateSession(oauthRes.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	freshOAuthSid := &http.Cookie{Name: env.srv.sessionCookieName(), Value: freshTok}
	oauthSettings := env.get("/settings", freshOAuthSid)
	oauthCSRF := extractCSRFForAction(t, oauthSettings.Body.String(), "/settings/delete-account")
	oauthReauth := extractDeleteReauthToken(t, oauthSettings.Body.String())

	// Missing checkbox rejected.
	noCheck := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {oauthCSRF},
		"reauth_token":   {oauthReauth},
		"confirm_handle": {oauthRes.User.Handle},
	}, freshOAuthSid)
	if noCheck.Code != http.StatusForbidden {
		t.Fatalf("OAuth delete without confirm_delete: got %d, want 403", noCheck.Code)
	}

	// Fresh token + checkbox + handle succeeds.
	oauthSettings2 := env.get("/settings", freshOAuthSid)
	oauthCSRF2 := extractCSRFForAction(t, oauthSettings2.Body.String(), "/settings/delete-account")
	oauthReauth2 := extractDeleteReauthToken(t, oauthSettings2.Body.String())
	okOAuthDel := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {oauthCSRF2},
		"reauth_token":   {oauthReauth2},
		"confirm_handle": {oauthRes.User.Handle},
		"confirm_delete": {"1"},
	}, freshOAuthSid)
	if okOAuthDel.Code != http.StatusSeeOther || okOAuthDel.Header().Get("Location") != "/" {
		t.Fatalf("OAuth delete-account: got %d -> %q", okOAuthDel.Code, okOAuthDel.Header().Get("Location"))
	}
}

func TestPhase4ImportQueueRunTaskRemovesCSVOnErrNotFound(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	csvPath := env.srv.imports.csvPath(9999)
	if err := os.WriteFile(csvPath, []byte("Title,Author\nDune,Frank Herbert\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// User 4242 does not exist -> RunImportForJob returns store.ErrNotFound -> staged CSV must be removed!
	env.srv.imports.runTask(importTask{userID: 4242, jobID: 9999, csvPath: csvPath})
	if _, err := os.Stat(csvPath); !os.IsNotExist(err) {
		t.Fatalf("expected staged CSV %s to be deleted on store.ErrNotFound, stat err=%v", csvPath, err)
	}
}

func TestPhase4RejectedImportTracksJobBeforeReleaseAndDeletesCSV(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	q := env.srv.imports

	// 1. Race between in-flight staging reservation -> enqueueReserved (rejected due to blockedUsers)
	// and CancelAndPurgeUser: enqueueReserved MUST record the job ID before releasing userReserving,
	// so CancelAndPurgeUser observes and purges the staged CSV and .tmp files even when jobIDs == nil!
	if _, ok := q.tryReserveUser(1); !ok {
		t.Fatal("tryReserveUser(1) failed")
	}
	const raceJobID uint32 = 777
	csvPath := q.csvPath(raceJobID)
	tmpPath := filepath.Join(q.dir, fmt.Sprintf(".job-%d-part.tmp", raceJobID))
	if err := os.WriteFile(csvPath, []byte("Title,Author\nDune,Frank Herbert\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	purgeDone := make(chan error, 1)
	go func() {
		// Pass nil jobIDs to prove CancelAndPurgeUser learns raceJobID from enqueueReserved's userSeenJobs.
		purgeDone <- q.CancelAndPurgeUser(1, nil)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !q.isUserBlocked(1) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for CancelAndPurgeUser to block user 1")
		}
		time.Sleep(time.Millisecond)
	}

	if err := q.enqueueReserved(importTask{userID: 1, jobID: raceJobID, csvPath: csvPath}); !errors.Is(err, errImportQueueBlocked) {
		t.Fatalf("enqueueReserved while blocked: got %v, want errImportQueueBlocked", err)
	}
	if err := <-purgeDone; err != nil {
		t.Fatalf("CancelAndPurgeUser returned error: %v", err)
	}
	if _, err := os.Stat(csvPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged CSV %s survived concurrent CancelAndPurgeUser: stat err=%v", csvPath, err)
	}
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged tmp %s survived concurrent CancelAndPurgeUser: stat err=%v", tmpPath, err)
	}

	// 2. abortRejectedImport MUST delete both staged CSV and .tmp files even when PutImportJob fails
	// (e.g., user already erased or store unavailable).
	const erasedJobID uint32 = 888
	erasedCSV := q.csvPath(erasedJobID)
	erasedTmp := filepath.Join(q.dir, fmt.Sprintf(".job-%d-leftover.tmp", erasedJobID))
	if err := os.WriteFile(erasedCSV, []byte("Title,Author\nSecret,Author\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(erasedTmp, []byte("secret-tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := env.srv.abortRejectedImport(99999, model.ImportJob{
		ID:     erasedJobID,
		UserID: 99999,
		Source: model.ImportGoodreadsCSV,
		Status: model.ImportPending,
	}, erasedCSV)
	if err == nil {
		t.Fatal("expected abortRejectedImport to return PutImportJob error for missing user")
	}
	if _, statErr := os.Stat(erasedCSV); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("abortRejectedImport failed to remove staged CSV on PutImportJob error: stat err=%v", statErr)
	}
	if _, statErr := os.Stat(erasedTmp); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("abortRejectedImport failed to remove .tmp file on PutImportJob error: stat err=%v", statErr)
	}
}

func TestPhase4CancelAndPurgeUserPropagatesErrorsAndRetainsState(t *testing.T) {
	now := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Options{InsecureHTTP: true})
	env.now = now

	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"purgeerr"},
		"email":    {"purgeerr@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	// Seed an import job and staged CSV for user 1.
	job1, err := env.st.PutImportJob(1, model.ImportJob{
		UserID:    1,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportPending,
		CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	csv1 := env.srv.imports.csvPath(job1.ID)
	if err := os.WriteFile(csv1, []byte("Title,Author\nDune,Frank Herbert\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Inject syncDir failure -> delete-account must fail with 500, NOT erase user,
	// keep user blocked, and retain pending job ID for retry!
	env.srv.imports.syncDir = func(string) error { return errors.New("injected dir sync failure") }
	sPage := env.get("/settings", sid)
	csrf := extractCSRFForAction(t, sPage.Body.String(), "/settings/delete-account")
	reauth := extractDeleteReauthToken(t, sPage.Body.String())

	delFail := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf},
		"reauth_token":   {reauth},
		"confirm_handle": {"purgeerr"},
		"password":       {"correct-horse-battery"},
	}, sid)
	if delFail.Code != http.StatusInternalServerError {
		t.Fatalf("delete-account with syncDir failure: got %d, want 500", delFail.Code)
	}
	u1, ok := env.st.GetUser(1)
	if !ok || u1.Erased {
		t.Fatalf("user 1 must NOT be erased when CancelAndPurgeUser fails: ok=%v erased=%v", ok, u1.Erased)
	}
	if !env.srv.imports.isUserBlocked(1) {
		t.Fatal("user 1 must remain blocked after CancelAndPurgeUser error")
	}
	env.srv.imports.mu.Lock()
	_, retained := env.srv.imports.userSeenJobs[1][job1.ID]
	env.srv.imports.mu.Unlock()
	if !retained {
		t.Fatalf("expected job %d to remain in userSeenJobs[1] after cleanup error", job1.ID)
	}

	// Restore syncDir and retry delete-account -> succeeds and erases cleanly.
	env.srv.imports.syncDir = syncImportDir
	sPage2 := env.get("/settings", sid)
	csrf2 := extractCSRFForAction(t, sPage2.Body.String(), "/settings/delete-account")
	reauth2 := extractDeleteReauthToken(t, sPage2.Body.String())
	delOK := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf2},
		"reauth_token":   {reauth2},
		"confirm_handle": {"purgeerr"},
		"password":       {"correct-horse-battery"},
	}, sid)
	if delOK.Code != http.StatusSeeOther || delOK.Header().Get("Location") != "/" {
		t.Fatalf("retried delete-account after syncDir restored: got %d -> %q", delOK.Code, delOK.Header().Get("Location"))
	}
	if u1After, ok := env.st.GetUser(1); !ok || !u1After.Erased {
		t.Fatalf("expected user 1 erased after retry, ok=%v erased=%v", ok, u1After.Erased)
	}

	// 2. Non-ErrNotExist os.Remove failure (non-empty directory at csvPath) propagates error,
	// retains pending job ID and blocked state, and succeeds on retry once cleared.
	const blockedJobID uint32 = 66
	blockingDir := env.srv.imports.csvPath(blockedJobID)
	if err := os.MkdirAll(filepath.Join(blockingDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.imports.CancelAndPurgeUser(2, []uint32{blockedJobID}); err == nil {
		t.Fatal("expected CancelAndPurgeUser to return error when os.Remove fails on non-empty dir")
	}
	if !env.srv.imports.isUserBlocked(2) {
		t.Fatal("user 2 must remain blocked after os.Remove error")
	}
	env.srv.imports.mu.Lock()
	_, retained2 := env.srv.imports.userSeenJobs[2][blockedJobID]
	env.srv.imports.mu.Unlock()
	if !retained2 {
		t.Fatalf("expected job %d retained in userSeenJobs[2] for retry", blockedJobID)
	}
	// Clear blocker and retry with nil jobIDs -> retained job ID is purged and cleared!
	if err := os.RemoveAll(blockingDir); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.imports.CancelAndPurgeUser(2, nil); err != nil {
		t.Fatalf("retry CancelAndPurgeUser(2, nil): %v", err)
	}
	env.srv.imports.mu.Lock()
	_, stillRetained := env.srv.imports.userSeenJobs[2]
	env.srv.imports.mu.Unlock()
	if stillRetained {
		t.Fatal("expected userSeenJobs[2] to be cleared after successful retry")
	}
}

func TestPhase4DeleteAccountPostCommitBarrierErrorPurgesTransientState(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		BaseURL:          "https://books.example.com",
		Now:              func() time.Time { return now },
		DisableRateLimit: true,
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(srv.Close)

	env := &testEnv{st: st, svc: svc, cat: cat, srv: srv, now: now}
	reg1 := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"barriervictim"},
		"email":    {"barriervictim@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid1 := findCookie(reg1, srv.sessionCookieName())
	reg2 := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"barrierkeep"},
		"email":    {"barrierkeep@example.com"},
		"password": {"correct-horse-battery"},
	})
	sid2 := findCookie(reg2, srv.sessionCookieName())

	sess1, _, err := svc.AuthenticateSession(sid1.Value)
	if err != nil {
		t.Fatal(err)
	}
	sess2, _, err := svc.AuthenticateSession(sid2.Value)
	if err != nil {
		t.Fatal(err)
	}

	// Seed transient state + cached share cards for both users.
	srv.totpMu.Lock()
	srv.totpPending[sess1.TokenHash] = pendingTOTP{userID: 1, base32: "AAA", expires: now.Add(time.Hour)}
	srv.totpPending[sess2.TokenHash] = pendingTOTP{userID: 2, base32: "BBB", expires: now.Add(time.Hour)}
	srv.totpMu.Unlock()

	nonce1, err := srv.storePendingOAuth2FA(1)
	if err != nil {
		t.Fatal(err)
	}
	nonce2, err := srv.storePendingOAuth2FA(2)
	if err != nil {
		t.Fatal(err)
	}
	_, tok1, err := svc.CreateShareLink(1, service.CreateShareLinkInput{Kind: model.ShareKindFavorites})
	if err != nil {
		t.Fatal(err)
	}
	_, tok2, err := svc.CreateShareLink(2, service.CreateShareLinkInput{Kind: model.ShareKindFavorites})
	if err != nil {
		t.Fatal(err)
	}
	if rec := env.get("/s/" + tok1 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("warm card 1: %d", rec.Code)
	}
	if rec := env.get("/s/" + tok2 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Fatalf("warm card 2: %d", rec.Code)
	}

	// Fetch settings CSRF + reauth BEFORE sabotaging erasure.barrier.tmp.
	s1Page := env.get("/settings", sid1)
	csrf1 := extractCSRFForAction(t, s1Page.Body.String(), "/settings/delete-account")
	reauth1 := extractDeleteReauthToken(t, s1Page.Body.String())

	// Create a directory at erasure.barrier.tmp so opEraseUser commits (u.Erased == true)
	// and syncErasureBarrier fails with an error post-commit!
	if err := os.Mkdir(filepath.Join(dbDir, "erasure.barrier.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}

	delRec := env.postForm("/settings/delete-account", url.Values{
		"csrf":           {csrf1},
		"reauth_token":   {reauth1},
		"confirm_handle": {"barriervictim"},
		"password":       {"correct-horse-battery"},
	}, sid1)
	if delRec.Code != http.StatusInternalServerError {
		t.Fatalf("delete-account with post-commit barrier error: got %d, want 500", delRec.Code)
	}
	if !strings.Contains(delRec.Body.String(), "Your account was deleted") {
		t.Errorf("expected clear post-commit error message, got %q", delRec.Body.String())
	}

	// User 1 IS erased in store.
	if u1, ok := st.GetUser(1); !ok || !u1.Erased {
		t.Fatalf("expected user 1 to be erased in store despite barrier sync error, ok=%v erased=%v", ok, u1.Erased)
	}
	// Session cookie MUST still be cleared.
	cleared := findCookie(delRec, srv.sessionCookieName())
	if cleared == nil || cleared.MaxAge != -1 {
		t.Fatalf("expected session cookie cleared on post-commit barrier error, got %+v", cleared)
	}
	// All transient state for user 1 MUST still be purged, while user 2 remains intact.
	srv.totpMu.Lock()
	_, hasTOTP1 := srv.totpPending[sess1.TokenHash]
	_, hasTOTP2 := srv.totpPending[sess2.TokenHash]
	srv.totpMu.Unlock()
	if hasTOTP1 || !hasTOTP2 {
		t.Errorf("totpPending mismatch after post-commit error: u1=%v u2=%v", hasTOTP1, hasTOTP2)
	}
	srv.oauth2FAMu.Lock()
	_, has2FA1 := srv.oauth2FAPending[nonce1]
	_, has2FA2 := srv.oauth2FAPending[nonce2]
	srv.oauth2FAMu.Unlock()
	if has2FA1 || !has2FA2 {
		t.Errorf("oauth2FAPending mismatch after post-commit error: u1=%v u2=%v", has2FA1, has2FA2)
	}
	if rec := env.get("/s/" + tok1 + "/card.jpg"); rec.Code != http.StatusNotFound {
		t.Errorf("erased user share card after post-commit error: got %d, want 404", rec.Code)
	}
	if rec := env.get("/s/" + tok2 + "/card.jpg"); rec.Code != http.StatusOK {
		t.Errorf("bystander share card after post-commit error: got %d, want 200", rec.Code)
	}
	if !srv.imports.isUserBlocked(1) {
		t.Errorf("erased user 1 must remain blocked in importQueue after post-commit barrier error")
	}
}

func TestPhase4DeleteAccountPostDrainRevalidationTOCTOU(t *testing.T) {
	now := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Options{InsecureHTTP: true})
	env.now = now

	runMidDrainCase := func(t *testing.T, handle, email string, mutateMidDrain func(userID uint32, sid *http.Cookie)) {
		t.Helper()
		reg := env.postAnonForm(t, "/register", url.Values{
			"handle":   {handle},
			"email":    {email},
			"password": {"correct-horse-battery"},
		})
		sid := findCookie(reg, env.srv.sessionCookieName())
		if sid == nil {
			t.Fatal("missing session cookie")
		}
		_, pubUser, err := env.svc.AuthenticateSession(sid.Value)
		if err != nil {
			t.Fatal(err)
		}
		uid := pubUser.ID

		settingsPage := env.get("/settings", sid)
		csrf := extractCSRFForAction(t, settingsPage.Body.String(), "/settings/delete-account")
		reauth := extractDeleteReauthToken(t, settingsPage.Body.String())

		// Hold an import reservation so CancelAndPurgeUser pauses mid-drain inside handleSettingsDeleteAccount.
		if _, ok := env.srv.imports.tryReserveUser(uid); !ok {
			t.Fatalf("tryReserveUser(%d) failed", uid)
		}

		resCh := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			resCh <- env.postForm("/settings/delete-account", url.Values{
				"csrf":           {csrf},
				"reauth_token":   {reauth},
				"confirm_handle": {handle},
				"password":       {"correct-horse-battery"},
			}, sid)
		}()

		// Wait until pre-drain authorization passed and CancelAndPurgeUser blocked uid.
		deadline := time.Now().Add(2 * time.Second)
		for !env.srv.imports.isUserBlocked(uid) {
			if time.Now().After(deadline) {
				env.srv.imports.releaseUser(uid, 0)
				t.Fatalf("timed out waiting for handleSettingsDeleteAccount to enter drain for user %d", uid)
			}
			time.Sleep(time.Millisecond)
		}

		// Perform mid-drain session revocation / credential change, then finish the drain.
		mutateMidDrain(uid, sid)
		env.srv.imports.releaseUser(uid, 0)

		rec := <-resCh
		if rec.Code != http.StatusForbidden {
			t.Fatalf("delete-account after mid-drain mutation: got %d, want 403 (body=%q)", rec.Code, rec.Body.String())
		}
		u, ok := env.st.GetUser(uid)
		if !ok || u.Erased {
			t.Fatalf("user %d must NOT be erased after mid-drain mutation: ok=%v erased=%v", uid, ok, u.Erased)
		}
		if env.srv.imports.isUserBlocked(uid) {
			t.Fatalf("user %d must be unblocked in importQueue after rejected post-drain revalidation", uid)
		}
		if _, reserved := env.srv.imports.tryReserveUser(uid); !reserved {
			t.Fatalf("user %d should be able to reserve imports again after rejected delete", uid)
		}
		env.srv.imports.releaseUser(uid, 0)
	}

	t.Run("SessionRevokedMidDrain", func(t *testing.T) {
		runMidDrainCase(t, "toctousess", "toctousess@example.com", func(_ uint32, sid *http.Cookie) {
			if err := env.svc.Logout(sid.Value); err != nil {
				t.Errorf("Logout mid-drain: %v", err)
			}
		})
	})

	t.Run("PasswordChangedMidDrainViaService", func(t *testing.T) {
		runMidDrainCase(t, "toctoupwsvc", "toctoupwsvc@example.com", func(uid uint32, _ *http.Cookie) {
			if err := env.svc.ChangePassword(uid, "correct-horse-battery", "brand-new-strong-password"); err != nil {
				t.Errorf("ChangePassword mid-drain: %v", err)
			}
		})
	})

	t.Run("PasswordHashMutatedMidDrainWithLiveSession", func(t *testing.T) {
		runMidDrainCase(t, "toctoupwhash", "toctoupwhash@example.com", func(uid uint32, _ *http.Cookie) {
			u, ok := env.st.GetUser(uid)
			if !ok {
				t.Errorf("GetUser(%d) missing", uid)
				return
			}
			newHash, err := env.svc.HashPassword("rotated-password-mid-drain")
			if err != nil {
				t.Errorf("HashPassword: %v", err)
				return
			}
			u.PasswordHash = newHash
			if _, err := env.st.UpdateUser(u); err != nil {
				t.Errorf("UpdateUser mid-drain: %v", err)
			}
		})
	})
}

func TestPhase4ShareCardSelfHealedCoverRevZeroHydrations(t *testing.T) {
	dir := t.TempDir()
	coverRoot := filepath.Join(dir, "covers")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{
		DisableSync:      true,
		MaxResidentUsers: 1,
		UserIdleTTL:      time.Millisecond,
		EvictInterval:    5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      coverRoot,
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		BaseURL:          "https://books.example.test",
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(srv.Close)

	u1, err := svc.RegisterLocal(service.RegisterInput{
		Handle: "selfhealowner", Email: "selfhealowner@example.test", Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	u2, err := svc.RegisterLocal(service.RegisterInput{
		Handle: "selfhealevictor", Email: "selfhealevictor@example.test", Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write cover directly to disk WITHOUT calling cat.RefreshCoverCache().
	digest := writeTestCoverJPEG(t, coverRoot, 240, 360, color.RGBA{0x2C, 0x55, 0x30, 0xFF})
	if rev := cat.CoverRevision(); rev != 0 {
		t.Fatalf("initial CoverRevision = %d, want 0 before self-heal", rev)
	}

	w, err := st.PutWork(model.Work{Key: "sh-w1", Title: "Self-Healed Cover Book", Authors: []string{"Author"}, MedianPages: 300})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatHardcover, PageCount: 300, CoverSHA256: digest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddBook(u1.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusFinished}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetFavorite(u1.ID, w.ID, true, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddBook(u2.ID, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}

	_, tok, err := svc.CreateShareLink(u1.ID, service.CreateShareLinkInput{
		Kind:       model.ShareKindFavorites,
		Title:      "Self-Heal Test",
		ShowHandle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompactForce(); err != nil {
		t.Fatal(err)
	}

	// First render triggers OpenCoverImage self-heal, bumping CoverRevision from 0 -> 1.
	req1 := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/"+tok+"/card.jpg", nil)
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first card.jpg status = %d, want 200", rec1.Code)
	}
	if rev := cat.CoverRevision(); rev == 0 {
		t.Fatalf("expected CoverRevision to bump during OpenCoverImage self-heal, got 0")
	}

	// Evict u1 to COLD by sleeping past UserIdleTTL and accessing u2.
	evictBefore := st.Stats().CleanEvictionsTotal + st.Stats().DirtyEvictionsTotal
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(8 * time.Millisecond)
		if _, err := svc.ListBooks(u2.ID, service.BooksFilter{ShelfSlot: -1}); err != nil {
			t.Fatal(err)
		}
		cur := st.Stats()
		if (cur.CleanEvictionsTotal+cur.DirtyEvictionsTotal) > evictBefore && cur.ResidentUsers <= 1 {
			break
		}
	}
	if cur := st.Stats(); cur.ResidentUsers > 1 {
		t.Fatalf("failed to evict share owner to cold: stats=%+v", cur)
	}

	// Second request MUST hit the cache stored under the refreshed coverRev with 0 PZU1 hydrations!
	hydrationsBefore := st.Stats().HydrationsTotal
	req2 := httptest.NewRequest(http.MethodGet, "https://books.example.test/s/"+tok+"/card.jpg", nil)
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second card.jpg status = %d, want 200", rec2.Code)
	}
	if !bytes.Equal(rec1.Body.Bytes(), rec2.Body.Bytes()) {
		t.Fatalf("cached card bytes differ from initial render")
	}
	if hydrationsAfter := st.Stats().HydrationsTotal; hydrationsAfter != hydrationsBefore {
		t.Fatalf("expected 0 PZU1 hydrations on cold-user card cache hit after self-heal, got %d", hydrationsAfter-hydrationsBefore)
	}
}
