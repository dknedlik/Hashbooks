package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"image"
	"image/png"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

var (
	reScriptTag  = regexp.MustCompile(`(?i)<script\b`)
	reInlineEvt  = regexp.MustCompile(`(?i)\bon[a-z]+\s*=`)
	reJSProtocol = regexp.MustCompile(`(?i)javascript:`)
	reCSRFField  = regexp.MustCompile(`name="csrf"\s+value="([^"]+)"`)
	reActionForm = regexp.MustCompile(`(?s)<form[^>]*action="([^"]+)"[^>]*>(.*?)</form>`)
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

type testEnv struct {
	t      *testing.T
	dir    string
	now    time.Time
	st     *store.Store
	svc    *service.Service
	cat    *catalog.Catalog
	mcpSrv *mcp.Server
	srv    *Server
}

func newTestEnv(t *testing.T, opts Options) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	env := &testEnv{t: t, dir: dir, now: now, st: st}
	env.svc = service.New(st, service.Options{
		Now:              func() time.Time { return env.now },
		PBKDF2Iterations: 1000,
	})
	env.cat = catalog.New(st, env.svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return env.now },
	})
	t.Cleanup(func() { _ = env.cat.Close() })
	env.mcpSrv = mcp.New(env.svc, env.cat)
	if opts.Now == nil {
		opts.Now = func() time.Time { return env.now }
	}
	if opts.ImportDir == "" {
		opts.ImportDir = filepath.Join(dir, "imports")
	}
	opts.DisableRateLimit = true
	srv, err := New(st, env.svc, env.cat, env.mcpSrv, opts)
	if err != nil {
		t.Fatalf("new web server: %v", err)
	}
	t.Cleanup(srv.Close)
	env.srv = srv
	return env
}

func waitForImportJob(t *testing.T, st *store.Store, userID, jobID uint32) model.ImportJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var job model.ImportJob
		_ = st.ViewLibrary(userID, func(v store.LibraryView) error {
			v.ImportJobs(func(j model.ImportJob) bool {
				if j.ID == jobID {
					job = j
					return false
				}
				return true
			})
			return nil
		})
		if job.ID != 0 && job.Status != model.ImportPending && job.Status != model.ImportRunning {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for import job %d to finish", jobID)
	return model.ImportJob{}
}

func (e *testEnv) do(method, target string, body io.Reader, contentType string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	req.Host = "hashbooks.test"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) get(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, target, nil, "", cookies, nil)
}

func (e *testEnv) postForm(target string, vals url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	headers := map[string]string{"Sec-Fetch-Site": "same-origin"}
	return e.do(http.MethodPost, target, strings.NewReader(vals.Encode()), "application/x-www-form-urlencoded", cookies, headers)
}

func (e *testEnv) anonCSRF(t *testing.T) (*http.Cookie, string) {
	t.Helper()
	rec := e.get("/login")
	c := findCookie(rec, e.srv.anonCSRFCookieName())
	if c == nil {
		t.Fatalf("missing anon CSRF cookie %q on GET /login", e.srv.anonCSRFCookieName())
	}
	return c, c.Value
}

func (e *testEnv) postAnonForm(t *testing.T, target string, vals url.Values) *httptest.ResponseRecorder {
	t.Helper()
	c, tok := e.anonCSRF(t)
	if vals == nil {
		vals = url.Values{}
	}
	vals.Set("csrf", tok)
	return e.postForm(target, vals, c)
}

const allowedAppScriptTag = `<script src="/static/app.js" defer></script>`

func assertZeroJSAndCSP(t *testing.T, route string, rec *httptest.ResponseRecorder, isHTML bool) {
	t.Helper()
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("%s: missing script-src 'self' in CSP: %q", route, csp)
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("%s: forbidden unsafe directive in CSP: %q", route, csp)
	}
	if isHTML && !strings.Contains(csp, "img-src 'self'") {
		t.Errorf("%s: missing img-src 'self' in CSP: %q", route, csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s: missing X-Content-Type-Options: nosniff", route)
	}
	body := rec.Body.String()
	sanitized := strings.ReplaceAll(body, allowedAppScriptTag, "")
	if reScriptTag.MatchString(sanitized) {
		t.Errorf("%s: response contains forbidden <script tag (only %s allowed)", route, allowedAppScriptTag)
	}
	if reInlineEvt.MatchString(body) {
		m := reInlineEvt.FindString(body)
		t.Errorf("%s: response contains forbidden inline event handler %q", route, m)
	}
	if reJSProtocol.MatchString(body) {
		t.Errorf("%s: response contains forbidden javascript: URL", route)
	}
}

func assertStrictZeroJSAndCSP(t *testing.T, route string, rec *httptest.ResponseRecorder, isHTML bool) {
	t.Helper()
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'none'") {
		t.Errorf("%s: missing script-src 'none' in CSP: %q", route, csp)
	}
	if isHTML && !strings.Contains(csp, "img-src 'self'") {
		t.Errorf("%s: missing img-src 'self' in CSP: %q", route, csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s: missing X-Content-Type-Options: nosniff", route)
	}
	body := rec.Body.String()
	if reScriptTag.MatchString(body) {
		t.Errorf("%s: response contains forbidden <script tag", route)
	}
	if reInlineEvt.MatchString(body) {
		m := reInlineEvt.FindString(body)
		t.Errorf("%s: response contains forbidden inline event handler %q", route, m)
	}
	if reJSProtocol.MatchString(body) {
		t.Errorf("%s: response contains forbidden javascript: URL", route)
	}
}

func extractCSRFForAction(t *testing.T, htmlBody, action string) string {
	t.Helper()
	matches := reActionForm.FindAllStringSubmatch(htmlBody, -1)
	for _, m := range matches {
		if m[1] == action {
			if cm := reCSRFField.FindStringSubmatch(m[2]); len(cm) == 2 {
				return html.UnescapeString(cm[1])
			}
		}
	}
	t.Fatalf("could not find CSRF token for form action %q", action)
	return ""
}

func findCookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestZeroJSAndStrictCSPAllRoutes(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: false})

	// Seed a work, edition, and a content-addressed cover file.
	work, err := env.st.PutWork(model.Work{
		Key:            "work:dune",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		Year:           1965,
		ReadingProfile: model.DemandDemanding | model.PacePropulsive | model.ContinuityCumulative,
		ToneMask:       model.ToneAtmospheric | model.ToneTense,
		GenreThemes:    model.GenreFiction | model.GenreSciFi,
		MedianPages:    412,
	})
	if err != nil {
		t.Fatalf("put work: %v", err)
	}
	digest := sha256.Sum256([]byte("fake-jpeg"))
	digestHex := hex.EncodeToString(digest[:])
	coverDir := filepath.Join(env.dir, "covers", digestHex[:2])
	if err := os.MkdirAll(coverDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coverDir, digestHex+".jpg"), []byte("fake-jpeg"), 0644); err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Dune",
		Format:      model.FormatPaperback,
		ISBN13:      "9780441172719",
		PageCount:   412,
		CoverSHA256: digest,
	})
	if err != nil {
		t.Fatalf("put edition: %v", err)
	}

	// Logged-out routes + 404.
	for _, path := range []string{"/", "/login", "/register", "/nonexistent-page"} {
		rec := env.get(path)
		assertZeroJSAndCSP(t, path, rec, true)
	}
	// Static & manifest.
	for _, path := range []string{"/static/app.css", "/static/app.js", "/static/icon.svg", "/manifest.webmanifest"} {
		rec := env.get(path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d", path, rec.Code)
		}
		assertZeroJSAndCSP(t, path, rec, false)
		if path == "/static/app.js" && !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
			t.Errorf("%s: expected javascript Content-Type, got %q", path, rec.Header().Get("Content-Type"))
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Errorf("%s: expected immutable cache-control, got %q", path, cc)
		}
	}
	// Content-addressed cover.
	recCover := env.get("/covers/" + digestHex + ".jpg")
	if recCover.Code != http.StatusOK {
		t.Fatalf("cover file: expected 200, got %d", recCover.Code)
	}
	assertZeroJSAndCSP(t, "/covers/file", recCover, false)
	if cc := recCover.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("cover file: expected immutable cache-control, got %q", cc)
	}
	// Edition fallback SVG cover (separate work with no sibling cached cover).
	workNoCover, _ := env.st.PutWork(model.Work{Key: "work:audio-only", Title: "Audio Only", Authors: []string{"Someone"}})
	edNoCover, _ := env.st.PutEdition(model.Edition{WorkID: workNoCover.ID, Title: "Audio Only", Format: model.FormatAudiobook, AudioSeconds: 75600})
	recEdCover := env.get(fmt.Sprintf("/covers/edition/%d", edNoCover.ID))
	if recEdCover.Code != http.StatusOK || !strings.Contains(recEdCover.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("edition cover: expected 200 svg, got %d %q", recEdCover.Code, recEdCover.Header().Get("Content-Type"))
	}
	assertZeroJSAndCSP(t, "/covers/edition", recEdCover, false)

	// Register user & get session cookie (__Host-sid).
	regRec := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"alice"},
		"display_name": {"Alice"},
		"email":        {"alice@example.com"},
		"password":     {"correct-horse-battery"},
	})
	if regRec.Code != http.StatusSeeOther {
		t.Fatalf("register: expected 303, got %d (%s)", regRec.Code, regRec.Body.String())
	}
	sid := findCookie(regRec, "__Host-sid")
	if sid == nil {
		t.Fatalf("expected __Host-sid cookie in prod mode")
	}
	if !sid.Secure || !sid.HttpOnly || sid.SameSite != http.SameSiteLaxMode {
		t.Errorf("unexpected __Host-sid flags: Secure=%v HttpOnly=%v SameSite=%v", sid.Secure, sid.HttpOnly, sid.SameSite)
	}

	_, _ = env.svc.AddBook(1, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading})

	// Authenticated routes.
	authRoutes := []string{
		"/shelf",
		"/shelf?status=reading&tone=atmospheric&sort=title_asc",
		"/shelf?favorite_only=1&has_notes=1&has_quote=1&abridged=unabridged&contributor=Frank&sort=pages_desc",
		"/shelf?status=dnf&dnf_kind=hard&sort=pub_year_asc",
		"/shelf?show=removed",
		fmt.Sprintf("/book/%d", work.ID),
		"/add",
		"/add?q=dune",
		"/import",
		"/stats",
		"/stats?year=2026&format=paperback&genre=sci-fi",
		"/journal",
		"/journal/2026",
		"/journal/2026/1",
		"/settings",
	}
	for _, route := range authRoutes {
		rec := env.get(route, sid)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d", route, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: expected no-store, got %q", route, cc)
		}
		assertZeroJSAndCSP(t, route, rec, true)
	}

	// Logged-in GET / redirects 303 to /shelf.
	rootRec := env.get("/", sid)
	if rootRec.Code != http.StatusSeeOther || rootRec.Header().Get("Location") != "/shelf" {
		t.Errorf("logged-in /: expected 303 -> /shelf, got %d -> %q", rootRec.Code, rootRec.Header().Get("Location"))
	}

	// MCP route preserves Bearer auth & strict script-src 'none' CSP.
	mcpRec := env.do(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "application/json", nil, nil)
	if mcpRec.Code != http.StatusUnauthorized {
		t.Errorf("unauth /mcp: expected 401, got %d", mcpRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/mcp", mcpRec, false)

	// Public share /s/* route preserves always-strict script-src 'none' CSP & no Vary: Cookie even on 404.
	share404 := env.get("/s/invalid-token-0000000", sid)
	if share404.Code != http.StatusNotFound {
		t.Errorf("/s/invalid-token-0000000: expected 404, got %d", share404.Code)
	}
	assertStrictZeroJSAndCSP(t, "/s/invalid-token-0000000", share404, true)
	if strings.Contains(strings.ToLower(share404.Header().Get("Vary")), "cookie") {
		t.Errorf("/s/invalid-token-0000000: unexpected Vary: Cookie (%q)", share404.Header().Get("Vary"))
	}
}

func TestCSRFAandDevCookieSecurity(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	regRec := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"bob"},
		"email":    {"bob@example.com"},
		"password": {"long-secret-pass"},
	})
	if regRec.Code != http.StatusSeeOther {
		t.Fatalf("register failed: %d", regRec.Code)
	}
	sid := findCookie(regRec, "sid")
	if sid == nil {
		t.Fatalf("expected dev sid cookie when InsecureHTTP=true")
	}
	if sid.Secure {
		t.Errorf("dev sid cookie should not have Secure flag")
	}

	// Missing CSRF token -> 403.
	rec1 := env.postForm("/settings/shelves/create", url.Values{"name": {"Evil"}}, sid)
	if rec1.Code != http.StatusForbidden {
		t.Errorf("missing CSRF: expected 403, got %d", rec1.Code)
	}
	assertZeroJSAndCSP(t, "csrf-403", rec1, true)

	// Cross-site Sec-Fetch-Site -> 403 even with valid CSRF.
	settingsBody := env.get("/settings", sid).Body.String()
	csrf := extractCSRFForAction(t, settingsBody, "/settings/shelves/create")
	rec2 := env.do(
		http.MethodPost,
		"/settings/shelves/create",
		strings.NewReader(url.Values{"csrf": {csrf}, "name": {"Bad"}}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{sid},
		map[string]string{"Sec-Fetch-Site": "cross-site"},
	)
	if rec2.Code != http.StatusForbidden {
		t.Errorf("cross-site POST: expected 403, got %d", rec2.Code)
	}

	// Login-CSRF negative test: POST /login omitting Sec-Fetch-Site, Origin, and CSRF cookie/field -> 403.
	recLoginCSRF := env.do(
		http.MethodPost,
		"/login",
		strings.NewReader(url.Values{"identifier": {"bob"}, "password": {"long-secret-pass"}}.Encode()),
		"application/x-www-form-urlencoded",
		nil,
		nil,
	)
	if recLoginCSRF.Code != http.StatusForbidden {
		t.Errorf("login CSRF without cookie/field/headers: expected 403, got %d", recLoginCSRF.Code)
	}

	// Origin scheme mismatch (https Origin on http dev server) -> 403!
	csrfC, csrfTok := env.anonCSRF(t)
	recBadScheme := env.do(
		http.MethodPost,
		"/login",
		strings.NewReader(url.Values{"csrf": {csrfTok}, "identifier": {"bob"}, "password": {"long-secret-pass"}}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{csrfC},
		map[string]string{"Origin": "https://hashbooks.test"},
	)
	if recBadScheme.Code != http.StatusForbidden {
		t.Errorf("origin scheme mismatch: expected 403, got %d", recBadScheme.Code)
	}

	// Malformed Origin fails closed -> 403!
	recBadOrigin := env.do(
		http.MethodPost,
		"/login",
		strings.NewReader(url.Values{"csrf": {csrfTok}, "identifier": {"bob"}, "password": {"long-secret-pass"}}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{csrfC},
		map[string]string{"Origin": "not-a-valid-origin"},
	)
	if recBadOrigin.Code != http.StatusForbidden {
		t.Errorf("malformed origin: expected 403, got %d", recBadOrigin.Code)
	}
}

func TestEndToEndFlowsAndImportAndMCPToken(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	// 1. Register + Login.
	regRec := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"reader"},
		"display_name": {"Avid Reader"},
		"email":        {"reader@example.com"},
		"password":     {"secretpass123"},
	})
	sid := findCookie(regRec, "sid")
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	// 2. TOTP setup -> verify QR SVG rendered -> session isolation -> enable -> login requires TOTP.
	settingsHTML := env.get("/settings", sid).Body.String()
	setupCSRF := extractCSRFForAction(t, settingsHTML, "/settings/totp/setup")
	if rec := env.postForm("/settings/totp/setup", url.Values{"csrf": {setupCSRF}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("totp setup: %d", rec.Code)
	}
	settingsHTML = env.get("/settings", sid).Body.String()
	if !strings.Contains(settingsHTML, `<svg xmlns="http://www.w3.org/2000/svg"`) {
		t.Fatalf("expected inline QR SVG on settings page during TOTP setup")
	}
	assertZeroJSAndCSP(t, "/settings-totp-qr", env.get("/settings", sid), true)

	// Extract secret from rendered settings HTML and verify keyed by session hash (not userID).
	reB32 := regexp.MustCompile(`Secret:\s*<code class="mono">([A-Z2-7]+)</code>`)
	bm := reB32.FindStringSubmatch(settingsHTML)
	if len(bm) != 2 {
		t.Fatalf("could not extract pending TOTP base32 secret from settings HTML")
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(bm[1])
	if err != nil {
		t.Fatalf("decode pending TOTP secret: %v", err)
	}
	// A second session for the same user must NOT see session 1's pending TOTP secret.
	secondTok, _, err := env.svc.CreateSession(1)
	if err != nil {
		t.Fatal(err)
	}
	secondSID := &http.Cookie{Name: "sid", Value: secondTok, Path: "/"}
	if strings.Contains(env.get("/settings", secondSID).Body.String(), bm[1]) {
		t.Fatalf("second session must not see first session's pending TOTP secret")
	}
	code := service.TOTPCode(secret, env.now)
	enableCSRF := extractCSRFForAction(t, settingsHTML, "/settings/totp/enable")
	if rec := env.postForm("/settings/totp/enable", url.Values{"csrf": {enableCSRF}, "code": {code}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("totp enable: %d", rec.Code)
	}
	// Login without TOTP prompts for TOTP.
	loginNeed := env.postAnonForm(t, "/login", url.Values{"identifier": {"reader"}, "password": {"secretpass123"}})
	if !strings.Contains(loginNeed.Body.String(), "6-digit authenticator code") {
		t.Fatalf("expected TOTP step prompt on login")
	}
	// Login with next time-step TOTP succeeds.
	env.now = env.now.Add(30 * time.Second)
	nextCode := service.TOTPCode(secret, env.now)
	loginOK := env.postAnonForm(t, "/login", url.Values{"identifier": {"reader"}, "password": {"secretpass123"}, "totp": {nextCode}})
	if loginOK.Code != http.StatusSeeOther || findCookie(loginOK, "sid") == nil {
		t.Fatalf("login with TOTP failed: %d", loginOK.Code)
	}
	sid = findCookie(loginOK, "sid")

	// 3. Add Book manually.
	addHTML := env.get("/add", sid).Body.String()
	manualCSRF := extractCSRFForAction(t, addHTML, "/add/manual")
	addRec := env.postForm("/add/manual", url.Values{
		"csrf":    {manualCSRF},
		"title":   {"The Dispossessed"},
		"authors": {"Ursula K. Le Guin"},
		"year":    {"1974"},
		"pages":   {"387"},
		"format":  {"paperback"},
		"status":  {"reading"},
	}, sid)
	if addRec.Code != http.StatusSeeOther {
		t.Fatalf("add manual: %d", addRec.Code)
	}
	bookURL := addRec.Header().Get("Location")
	if !strings.HasPrefix(bookURL, "/book/") {
		t.Fatalf("unexpected book redirect: %q", bookURL)
	}

	// 4. Shelf filter.
	shelfRec := env.get("/shelf?status=reading&q=dispossessed", sid)
	if !strings.Contains(shelfRec.Body.String(), "The Dispossessed") {
		t.Fatalf("expected book on filtered shelf")
	}

	// 5. Log Progress -> Rate & Review (with spoiler) -> Finish -> Start Re-Read -> Mark DNF.
	bookHTML := env.get(bookURL, sid).Body.String()
	progCSRF := extractCSRFForAction(t, bookHTML, bookURL+"/progress")
	if rec := env.postForm(bookURL+"/progress", url.Values{
		"csrf": {progCSRF}, "unit": {"pages"}, "value": {"120"}, "note": {"Chapter 4"},
	}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("log progress: %d", rec.Code)
	}
	bookHTML = env.get(bookURL, sid).Body.String()
	revCSRF := extractCSRFForAction(t, bookHTML, bookURL+"/review")
	if rec := env.postForm(bookURL+"/review", url.Values{
		"csrf": {revCSRF}, "rating": {"19"}, "review_text": {"Brilliant ending!"}, "spoilers": {"1"},
	}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("review: %d", rec.Code)
	}
	bookHTML = env.get(bookURL, sid).Body.String()
	if !strings.Contains(bookHTML, "Show review (contains spoilers)") || !strings.Contains(bookHTML, "4.75") {
		t.Fatalf("expected spoiler details and 4.75 rating on book page")
	}
	finCSRF := extractCSRFForAction(t, bookHTML, bookURL+"/finish")
	if rec := env.postForm(bookURL+"/finish", url.Values{"csrf": {finCSRF}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("finish: %d", rec.Code)
	}
	bookHTML = env.get(bookURL, sid).Body.String()
	rereadCSRF := extractCSRFForAction(t, bookHTML, bookURL+"/reread")
	if rec := env.postForm(bookURL+"/reread", url.Values{"csrf": {rereadCSRF}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("reread: %d", rec.Code)
	}
	bookHTML = env.get(bookURL, sid).Body.String()
	dnfCSRF := extractCSRFForAction(t, bookHTML, bookURL+"/dnf")
	if rec := env.postForm(bookURL+"/dnf", url.Values{"csrf": {dnfCSRF}, "dnf_percent": {"40"}, "dnf_reason": {"Too slow"}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("dnf: %d", rec.Code)
	}
	bookHTML = env.get(bookURL, sid).Body.String()
	if !strings.Contains(bookHTML, "Too slow") || !strings.Contains(bookHTML, "40%") {
		t.Fatalf("expected DNF reason & percent in timeline")
	}

	// 6. Queued background CSV Import + Zero-JS meta-refresh + Review Queue resolve.
	// Seed one global L1 catalog work so row 1 matches global L1 while step 3's manual
	// book remains strictly user-local (never polluting global L1).
	if _, err := env.st.PutWork(model.Work{
		Key:     "/works/OL59863W",
		Title:   "The Left Hand of Darkness",
		Authors: []string{"Ursula K. Le Guin"},
		Year:    1969,
	}); err != nil {
		t.Fatalf("seed global L1 work for import: %v", err)
	}
	importHTML := env.get("/import", sid).Body.String()
	impCSRF := extractCSRFForAction(t, importHTML, "/import")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("csrf", impCSRF)
	fw, _ := mw.CreateFormFile("file", "goodreads.csv")
	_, _ = fw.Write([]byte("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n" +
		"1,The Left Hand of Darkness,Ursula K. Le Guin,,,5,Paperback,read\n" +
		"2,Mystery Novel Unknown,Jane Doe,,,4,Hardcover,to-read\n"))
	_ = mw.Close()

	impRec := env.do(http.MethodPost, "/import", &mp, mw.FormDataContentType(), []*http.Cookie{sid}, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if impRec.Code != http.StatusSeeOther || impRec.Header().Get("Location") != "/import/1" {
		t.Fatalf("import queue: expected 303 /import/1, got %d (%q)", impRec.Code, impRec.Header().Get("Location"))
	}
	_, sessUser, err := env.svc.AuthenticateSession(sid.Value)
	if err != nil {
		t.Fatalf("auth session: %v", err)
	}
	doneJob := waitForImportJob(t, env.st, sessUser.ID, 1)
	if doneJob.Status != model.ImportNeedsReview || doneJob.MatchedRows != 1 || doneJob.NeedsReviewRows != 1 {
		t.Fatalf("unexpected completed import job: %+v", doneJob)
	}

	detailRec := env.get("/import/1", sid)
	if detailRec.Code != http.StatusOK || !strings.Contains(detailRec.Body.String(), "Mystery Novel Unknown") {
		t.Fatalf("expected unmatched row in /import/1: %d", detailRec.Code)
	}
	if strings.Contains(detailRec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("completed import detail should not emit meta refresh")
	}
	assertZeroJSAndCSP(t, "/import/1", detailRec, true)
	resCSRF := extractCSRFForAction(t, detailRec.Body.String(), "/import/1/resolve")
	resRec := env.postForm("/import/1/resolve", url.Values{
		"csrf": {resCSRF}, "row_index": {"2"}, "action": {"create_local"},
	}, sid)
	if resRec.Code != http.StatusSeeOther {
		t.Fatalf("resolve row: %d", resRec.Code)
	}
	detailAfter := env.get("/import/1", sid).Body.String()
	if !strings.Contains(detailAfter, "All rows resolved") {
		t.Fatalf("expected all rows resolved after create_local")
	}

	// 7. Create MCP token (shown ONCE) -> call /mcp -> Revoke -> /mcp rejects.
	settingsHTML = env.get("/settings", sid).Body.String()
	tokCSRF := extractCSRFForAction(t, settingsHTML, "/settings/tokens/create")
	tokRec := env.postForm("/settings/tokens/create", url.Values{
		"csrf": {tokCSRF}, "label": {"Test Agent"}, "scopes": {"read"},
	}, sid)
	newTokCookie := findCookie(tokRec, "hb_newtok")
	if newTokCookie == nil {
		t.Fatal("expected one-time token flash cookie")
	}
	firstSettings := env.get("/settings", sid, newTokCookie)
	reTok := regexp.MustCompile(`(hb_[A-Za-z0-9_-]+)`)
	m := reTok.FindStringSubmatch(firstSettings.Body.String())
	if len(m) != 2 {
		t.Fatalf("expected raw hb_... token shown once on /settings")
	}
	rawToken := m[1]
	// Second GET must NOT display raw token again.
	secondSettings := env.get("/settings", sid)
	if strings.Contains(secondSettings.Body.String(), rawToken) {
		t.Fatalf("raw token must only be displayed once")
	}
	mcpOK := env.do(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "application/json", nil, map[string]string{"Authorization": "Bearer " + rawToken})
	if mcpOK.Code != http.StatusOK {
		t.Fatalf("MCP ping with valid token: expected 200, got %d", mcpOK.Code)
	}
	revTokCSRF := extractCSRFForAction(t, secondSettings.Body.String(), "/settings/tokens/revoke")
	if rec := env.postForm("/settings/tokens/revoke", url.Values{"csrf": {revTokCSRF}, "token_id": {"1"}}, sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke token: %d", rec.Code)
	}
	mcpRevoked := env.do(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "application/json", nil, map[string]string{"Authorization": "Bearer " + rawToken})
	if mcpRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("MCP ping with revoked token: expected 401, got %d", mcpRevoked.Code)
	}

	// 8. Export JSON & CSV.
	jsonRec := env.get("/settings/export.json", sid)
	if jsonRec.Code != http.StatusOK || !strings.Contains(jsonRec.Body.String(), "The Dispossessed") {
		t.Fatalf("export.json failed: %d", jsonRec.Code)
	}
	csvRec := env.get("/settings/export.csv", sid)
	if csvRec.Code != http.StatusOK || !strings.Contains(csvRec.Body.String(), "The Dispossessed") {
		t.Fatalf("export.csv failed: %d", csvRec.Code)
	}
}

func TestCrossUserIsolation(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	regA := env.postAnonForm(t, "/register", url.Values{"handle": {"usera"}, "email": {"a@example.com"}, "password": {"password123"}})
	sidA := findCookie(regA, "sid")
	regB := env.postAnonForm(t, "/register", url.Values{"handle": {"userb"}, "email": {"b@example.com"}, "password": {"password123"}})
	sidB := findCookie(regB, "sid")

	// User A creates a book, private review, import job, and token.
	addHTML := env.get("/add", sidA).Body.String()
	manualCSRF := extractCSRFForAction(t, addHTML, "/add/manual")
	bookURL := env.postForm("/add/manual", url.Values{
		"csrf": {manualCSRF}, "title": {"Secret Diary"}, "authors": {"Alice"}, "status": {"reading"},
	}, sidA).Header().Get("Location")
	bookHTMLA := env.get(bookURL, sidA).Body.String()
	revCSRF := extractCSRFForAction(t, bookHTMLA, bookURL+"/review")
	env.postForm(bookURL+"/review", url.Values{"csrf": {revCSRF}, "rating": {"20"}, "review_text": {"Only for Alice"}}, sidA)

	job, err := env.st.PutImportJob(1, model.ImportJob{UserID: 1, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1, CreatedAt: env.now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	_, tokA, err := env.svc.CreateAccessToken(1, "Alice Agent", model.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}

	// User B cannot see A's book on shelf, private review, import job, token, or export.
	if strings.Contains(env.get("/shelf", sidB).Body.String(), "Secret Diary") {
		t.Errorf("user B shelf leaked user A book")
	}
	if strings.Contains(env.get(bookURL, sidB).Body.String(), "Only for Alice") {
		t.Errorf("user B book detail leaked user A review")
	}
	if rec := env.get(fmt.Sprintf("/import/%d", job.ID), sidB); rec.Code != http.StatusNotFound {
		t.Errorf("user B should get 404 on user A import job, got %d", rec.Code)
	}
	// Give User B their own token so their settings page renders a revoke form, then try revoking A's token.
	_, _, err = env.svc.CreateAccessToken(2, "Bob Agent", model.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	settingsB := env.get("/settings", sidB).Body.String()
	revTokB := extractCSRFForAction(t, settingsB, "/settings/tokens/revoke")
	env.postForm("/settings/tokens/revoke", url.Values{"csrf": {revTokB}, "token_id": {fmt.Sprintf("%d", tokA.ID)}}, sidB)
	toksA, _ := env.svc.ListAccessTokens(1)
	if len(toksA) != 1 || toksA[0].RevokedAt != 0 {
		t.Errorf("user B must not be able to revoke user A token")
	}
	if strings.Contains(env.get("/settings/export.json", sidB).Body.String(), "Secret Diary") {
		t.Errorf("user B export.json leaked user A book")
	}
}

func TestOAuthGoogleGitHubAppleAndAccountLinking(t *testing.T) {
	// Generate EC key for Apple ES256 client_secret & RSA key for Apple RS256 id_token.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var lastAppleNonce string

	mockClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case "https://mock.google/token":
				_ = r.ParseForm()
				if r.Form.Get("code_verifier") == "" {
					return jsonResponse(400, map[string]string{"error": "missing_pkce"}), nil
				}
				return jsonResponse(200, map[string]string{"access_token": "gtok"}), nil
			case "https://mock.google/userinfo":
				return jsonResponse(200, map[string]any{
					"sub": "g-sub-1", "email": "existing@example.com", "email_verified": true, "name": "Existing User",
				}), nil
			case "https://mock.github/token":
				return jsonResponse(200, map[string]string{"access_token": "ghtok"}), nil
			case "https://mock.github/user":
				return jsonResponse(200, map[string]any{"id": 4242, "login": "octocat", "name": "Octo Cat"}), nil
			case "https://mock.github/emails":
				return jsonResponse(200, []map[string]any{{"email": "octo@example.com", "primary": true, "verified": true}}), nil
			case "https://mock.apple/token":
				_ = r.ParseForm()
				if r.Form.Get("client_secret") == "" {
					return jsonResponse(400, map[string]string{"error": "missing_client_secret"}), nil
				}
				hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
				sub := "apple-sub-99"
				if r.Form.Get("code") == "a1" {
					sub = "apple-sub-ada"
				}
				claims, _ := json.Marshal(map[string]any{
					"iss": "https://appleid.apple.com", "aud": "org.hashbooks.web", "sub": sub,
					"exp":   time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC).Unix(),
					"nonce": lastAppleNonce, "email": "apple@example.com", "email_verified": "true",
				})
				si := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(claims)
				digest := sha256.Sum256([]byte(si))
				sig, _ := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
				idTok := si + "." + base64.RawURLEncoding.EncodeToString(sig)
				return jsonResponse(200, map[string]string{"id_token": idTok}), nil
			case "https://mock.apple/keys":
				return jsonResponse(200, map[string]any{
					"keys": []map[string]string{{
						"kty": "RSA", "kid": "k1",
						"n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
						"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
					}},
				}), nil
			default:
				return jsonResponse(404, map[string]string{"error": "not_found"}), nil
			}
		}),
	}

	env := newTestEnv(t, Options{
		InsecureHTTP: true,
		HTTPClient:   mockClient,
		Google: OAuthConfig{
			ClientID: "g-id", ClientSecret: "g-sec",
			AuthURL: "https://mock.google/auth", TokenURL: "https://mock.google/token", UserInfoURL: "https://mock.google/userinfo",
		},
		GitHub: OAuthConfig{
			ClientID: "gh-id", ClientSecret: "gh-sec",
			AuthURL: "https://mock.github/auth", TokenURL: "https://mock.github/token", UserInfoURL: "https://mock.github/user", EmailsURL: "https://mock.github/emails",
		},
		Apple: AppleOAuthConfig{
			ClientID: "org.hashbooks.web", TeamID: "TEAM123", KeyID: "KEY123", PrivateKeyPEM: ecPEM,
			AuthURL: "https://mock.apple/auth", TokenURL: "https://mock.apple/token", JWKSURL: "https://mock.apple/keys",
		},
	})

	// Seed verified local account with email existing@example.com.
	u, err := env.svc.RegisterLocal(service.RegisterInput{Handle: "existing", Email: "existing@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	uFull, _ := env.st.GetUser(u.ID)
	uFull.EmailVerified = true
	_, _ = env.st.UpdateUser(uFull)

	// Verify CSP form-action includes ONLY configured OAuth authorization origins.
	landingCSP := env.get("/").Header().Get("Content-Security-Policy")
	for _, want := range []string{"script-src 'self'", "img-src 'self'", "form-action 'self' https://mock.google https://mock.github https://mock.apple"} {
		if !strings.Contains(landingCSP, want) {
			t.Errorf("CSP missing %q: %s", want, landingCSP)
		}
	}

	// 1. Google login hits verified email conflict -> 409, NO silent takeover!
	gStart := env.postAnonForm(t, "/auth/google", url.Values{})
	gLoc, _ := url.Parse(gStart.Header().Get("Location"))
	gCookie := findCookie(gStart, "oauth_state")
	gCB := env.get("/auth/google/callback?code=c1&state="+url.QueryEscape(gLoc.Query().Get("state")), gCookie)
	if gCB.Code != http.StatusConflict || !strings.Contains(gCB.Body.String(), "already exists") {
		t.Fatalf("expected 409 account link required on verified email conflict, got %d (%s)", gCB.Code, gCB.Body.String())
	}
	assertZeroJSAndCSP(t, "oauth-conflict", gCB, true)

	// Invalid state -> 400.
	gBad := env.get("/auth/google/callback?code=c1&state=wrong", gCookie)
	if gBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad oauth state, got %d", gBad.Code)
	}

	// 2. Authenticated linking via POST /settings/link/google succeeds.
	loginRec := env.postAnonForm(t, "/login", url.Values{"identifier": {"existing"}, "password": {"password123"}})
	sid := findCookie(loginRec, "sid")
	settingsHTML := env.get("/settings", sid).Body.String()
	linkCSRF := extractCSRFForAction(t, settingsHTML, "/settings/link/google")
	linkStart := env.postForm("/settings/link/google", url.Values{"csrf": {linkCSRF}}, sid)
	lLoc, _ := url.Parse(linkStart.Header().Get("Location"))
	lCookie := findCookie(linkStart, "oauth_state")
	linkCB := env.get("/auth/google/callback?code=c2&state="+url.QueryEscape(lLoc.Query().Get("state")), sid, lCookie)
	if linkCB.Code != http.StatusSeeOther || linkCB.Header().Get("Location") != "/settings" {
		t.Fatalf("expected 303 -> /settings after linking Google, got %d", linkCB.Code)
	}
	ids := env.st.ListAuthIdentities(u.ID)
	if len(ids) != 1 || ids[0].Provider != "google" {
		t.Fatalf("expected linked google identity, got %+v", ids)
	}

	// 2b. Apple form_post account-linking succeeds WITHOUT sending session cookie on cross-site POST!
	settingsHTML = env.get("/settings", sid).Body.String()
	appleLinkCSRF := extractCSRFForAction(t, settingsHTML, "/settings/link/apple")
	appleLinkStart := env.postForm("/settings/link/apple", url.Values{"csrf": {appleLinkCSRF}}, sid)
	alLoc, _ := url.Parse(appleLinkStart.Header().Get("Location"))
	lastAppleNonce = alLoc.Query().Get("nonce")
	alCookie := findCookie(appleLinkStart, "oauth_state")
	appleLinkCB := env.do(
		http.MethodPost,
		"/auth/apple/callback",
		strings.NewReader(url.Values{
			"code":  {"a-link"},
			"state": {alLoc.Query().Get("state")},
		}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{alCookie}, // NO session cookie!
		map[string]string{"Sec-Fetch-Site": "cross-site"},
	)
	if appleLinkCB.Code != http.StatusSeeOther || !strings.HasPrefix(appleLinkCB.Header().Get("Location"), "/settings/link/complete?nonce=") {
		t.Fatalf("apple link callback: expected 303 -> /settings/link/complete, got %d -> %q", appleLinkCB.Code, appleLinkCB.Header().Get("Location"))
	}
	completeURL := appleLinkCB.Header().Get("Location")
	completeGet := env.get(completeURL, sid)
	if completeGet.Code != http.StatusOK || !strings.Contains(completeGet.Body.String(), "Confirm link") {
		t.Fatalf("apple link complete GET: expected 200 confirm page, got %d", completeGet.Code)
	}
	assertZeroJSAndCSP(t, "/settings/link/complete", completeGet, true)
	completeCSRF := extractCSRFForAction(t, completeGet.Body.String(), "/settings/link/complete")
	cu, _ := url.Parse(completeURL)
	completePost := env.postForm("/settings/link/complete", url.Values{
		"csrf":  {completeCSRF},
		"nonce": {cu.Query().Get("nonce")},
	}, sid)
	if completePost.Code != http.StatusSeeOther || completePost.Header().Get("Location") != "/settings" {
		t.Fatalf("apple link complete POST: expected 303 -> /settings, got %d", completePost.Code)
	}
	if _, ok := env.st.FindAuthIdentity("apple", "apple-sub-99"); !ok {
		t.Fatalf("expected apple identity linked to existing user")
	}

	// 3. GitHub new user signup/login works, then enroll TOTP (OAuth-only user!),
	//    verify next GitHub login requires 2FA challenge, AND verify OAuth-only TOTP disable via code!
	ghStart := env.postAnonForm(t, "/auth/github", url.Values{})
	ghLoc, _ := url.Parse(ghStart.Header().Get("Location"))
	ghCookie := findCookie(ghStart, "oauth_state")
	ghCB := env.get("/auth/github/callback?code=c3&state="+url.QueryEscape(ghLoc.Query().Get("state")), ghCookie)
	if ghCB.Code != http.StatusSeeOther || ghCB.Header().Get("Location") != "/shelf" {
		t.Fatalf("github callback: expected 303 -> /shelf, got %d", ghCB.Code)
	}
	ghSID := findCookie(ghCB, "sid")
	ghSettings := env.get("/settings", ghSID).Body.String()
	ghSetupCSRF := extractCSRFForAction(t, ghSettings, "/settings/totp/setup")
	env.postForm("/settings/totp/setup", url.Values{"csrf": {ghSetupCSRF}}, ghSID)
	ghSettings = env.get("/settings", ghSID).Body.String()
	reB32 := regexp.MustCompile(`Secret:\s*<code class="mono">([A-Z2-7]+)</code>`)
	bm := reB32.FindStringSubmatch(ghSettings)
	if len(bm) != 2 {
		t.Fatalf("missing TOTP secret for GitHub user")
	}
	ghSecret, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(bm[1])
	ghEnableCSRF := extractCSRFForAction(t, ghSettings, "/settings/totp/enable")
	env.postForm("/settings/totp/enable", url.Values{"csrf": {ghEnableCSRF}, "code": {service.TOTPCode(ghSecret, env.now)}}, ghSID)

	// Re-login via GitHub MUST redirect to TOTP challenge, NOT issue session immediately!
	ghStart2 := env.postAnonForm(t, "/auth/github", url.Values{})
	ghLoc2, _ := url.Parse(ghStart2.Header().Get("Location"))
	ghCookie2 := findCookie(ghStart2, "oauth_state")
	ghCB2 := env.get("/auth/github/callback?code=c4&state="+url.QueryEscape(ghLoc2.Query().Get("state")), ghCookie2)
	if ghCB2.Code != http.StatusSeeOther || !strings.HasPrefix(ghCB2.Header().Get("Location"), "/login?totp_challenge=") {
		t.Fatalf("github login with TOTP enabled: expected 303 -> /login?totp_challenge=..., got %d -> %q", ghCB2.Code, ghCB2.Header().Get("Location"))
	}
	if findCookie(ghCB2, "sid") != nil {
		t.Fatalf("OAuth login with TOTP enabled MUST NOT issue session cookie before 2FA verification")
	}
	challengeURL := ghCB2.Header().Get("Location")
	chU, _ := url.Parse(challengeURL)
	challengeNonce := chU.Query().Get("totp_challenge")
	chGet := env.get(challengeURL)
	if chGet.Code != http.StatusOK || !strings.Contains(chGet.Body.String(), "Two-factor verification") {
		t.Fatalf("expected 2FA challenge form, got %d", chGet.Code)
	}
	env.now = env.now.Add(30 * time.Second)
	chPostBad := env.postAnonForm(t, "/auth/totp", url.Values{"totp_challenge": {challengeNonce}, "totp": {"000000"}})
	if chPostBad.Code != http.StatusUnauthorized || findCookie(chPostBad, "sid") != nil {
		t.Fatalf("invalid OAuth 2FA code should return 401 without session, got %d", chPostBad.Code)
	}
	chPostOK := env.postAnonForm(t, "/auth/totp", url.Values{"totp_challenge": {challengeNonce}, "totp": {service.TOTPCode(ghSecret, env.now)}})
	if chPostOK.Code != http.StatusSeeOther || chPostOK.Header().Get("Location") != "/shelf" || findCookie(chPostOK, "sid") == nil {
		t.Fatalf("valid OAuth 2FA code should issue session and redirect /shelf, got %d -> %q", chPostOK.Code, chPostOK.Header().Get("Location"))
	}
	// Challenge nonce is single-use.
	chReplay := env.postAnonForm(t, "/auth/totp", url.Values{"totp_challenge": {challengeNonce}, "totp": {service.TOTPCode(ghSecret, env.now)}})
	if chReplay.Code != http.StatusUnauthorized {
		t.Fatalf("replayed OAuth 2FA challenge should fail with 401, got %d", chReplay.Code)
	}

	// OAuth-only user disables TOTP using current authenticator code (no password field!).
	ghSID2 := findCookie(chPostOK, "sid")
	ghSettings2 := env.get("/settings", ghSID2).Body.String()
	if !strings.Contains(ghSettings2, `name="totp_code"`) {
		t.Fatalf("OAuth-only settings should show totp_code input to disable TOTP")
	}
	ghDisableCSRF := extractCSRFForAction(t, ghSettings2, "/settings/totp/disable")
	env.now = env.now.Add(30 * time.Second)
	env.postForm("/settings/totp/disable", url.Values{"csrf": {ghDisableCSRF}, "totp_code": {service.TOTPCode(ghSecret, env.now)}}, ghSID2)
	ghIdentity, _ := env.st.FindAuthIdentity("github", "4242")
	ghUser, _ := env.st.GetUser(ghIdentity.UserID)
	if len(ghUser.TOTPSecretEnc) != 0 {
		t.Fatalf("expected TOTP disabled for OAuth-only user after valid code verification")
	}

	// 4. Apple form_post cross-site login callback with first-login name capture works.
	aStart := env.postAnonForm(t, "/auth/apple", url.Values{})
	aLoc, _ := url.Parse(aStart.Header().Get("Location"))
	lastAppleNonce = aLoc.Query().Get("nonce")
	aCookie := findCookie(aStart, "oauth_state")
	aCB := env.do(
		http.MethodPost,
		"/auth/apple/callback",
		strings.NewReader(url.Values{
			"code":  {"a1"},
			"state": {aLoc.Query().Get("state")},
			"user":  {`{"name":{"firstName":"Ada","lastName":"Lovelace"}}`},
		}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{aCookie},
		map[string]string{"Sec-Fetch-Site": "cross-site"},
	)
	if aCB.Code != http.StatusSeeOther || aCB.Header().Get("Location") != "/shelf" {
		t.Fatalf("apple callback: expected 303 -> /shelf, got %d (%s)", aCB.Code, aCB.Body.String())
	}
	appleID, ok := env.st.FindAuthIdentity("apple", "apple-sub-ada")
	if !ok {
		t.Fatalf("expected apple identity stored")
	}
	appleUser, _ := env.st.GetUser(appleID.UserID)
	if appleUser.DisplayName != "Ada Lovelace" {
		t.Errorf("expected captured Apple display name 'Ada Lovelace', got %q", appleUser.DisplayName)
	}
}

func TestIPLimiterBoundedLRU(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	lim := newIPLimiter(1, 5, func() time.Time { return now })
	for i := range maxRateLimitEntries + 500 {
		ip := fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)
		if !lim.allow(ip) {
			t.Fatalf("fresh IP %s should be allowed", ip)
		}
	}
	if len(lim.buckets) != maxRateLimitEntries || lim.lru.Len() != maxRateLimitEntries {
		t.Fatalf("expected bounded LRU size %d, got map=%d list=%d", maxRateLimitEntries, len(lim.buckets), lim.lru.Len())
	}
}

func TestQREncoderAllSizes(t *testing.T) {
	samples := []string{
		"otpauth://totp/HB:a@b.co?secret=JBSWY3DPEHPK3PXP",
		"otpauth://totp/HashBooks:reader@example.com?issuer=HashBooks&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		"otpauth://totp/HashBooks:very-long-account-name@subdomain.example.org?issuer=HashBooks&secret=ABCDEFGHIJKLMNOPQRSTUVWXYZ234567&algorithm=SHA1&digits=6&period=30",
		strings.Repeat("Q", 200), // Version 10-M near-max capacity
	}
	for i, s := range samples {
		svg, err := RenderQRSVG(s)
		if err != nil {
			t.Fatalf("sample %d (len=%d): unexpected error: %v", i, len(s), err)
		}
		out := string(svg)
		if !strings.HasPrefix(out, `<svg xmlns="http://www.w3.org/2000/svg"`) || !strings.HasSuffix(out, `</svg>`) {
			t.Errorf("sample %d: invalid SVG wrapper", i)
		}
		if strings.Contains(strings.ToLower(out), "<script") {
			t.Errorf("sample %d: SVG must not contain scripts", i)
		}
	}
	if _, err := RenderQRSVG(strings.Repeat("X", 300)); err == nil {
		t.Errorf("expected error when exceeding QR v10-M capacity")
	}
}

func TestImportRematchAndRemoteCandidatePicker(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	var olCalls atomic.Int32
	var failCover atomic.Bool
	olClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.Path, "/b/id/") {
				if failCover.Load() {
					return nil, context.DeadlineExceeded
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			olCalls.Add(1)
			switch r.URL.Path {
			case "/search.json":
				switch r.URL.Query().Get("title") {
				case "Shōgun":
					return jsonResponse(http.StatusOK, map[string]any{
						"docs": []map[string]any{
							{"key": "OL101W", "title": "Shogun", "author_name": []string{"James Clavell"}, "edition_key": []string{"OL101M"}, "edition_count": 42},
							{"key": "OL102W", "title": "Shogun", "author_name": []string{"James Clavell"}, "edition_key": []string{"OL102M"}, "edition_count": 1},
						},
					}), nil
				case "Rare Title":
					return jsonResponse(http.StatusOK, map[string]any{
						"docs": []map[string]any{
							{"key": "OL201W", "title": "Different Translation", "author_name": []string{"Mystery Writer"}, "first_publish_year": 1995, "edition_key": []string{"OL201M"}, "edition_count": 3},
						},
					}), nil
				default:
					return jsonResponse(http.StatusOK, map[string]any{"docs": []any{}}), nil
				}
			case "/books/OL101M.json":
				return jsonResponse(http.StatusOK, map[string]any{"key": "/books/OL101M", "title": "Shogun", "works": []map[string]string{{"key": "/works/OL101W"}}}), nil
			case "/works/OL101W.json":
				return jsonResponse(http.StatusOK, map[string]any{"title": "Shogun", "authors": []map[string]any{{"author": map[string]string{"key": "/authors/OL101A"}}}}), nil
			case "/authors/OL101A.json":
				return jsonResponse(http.StatusOK, map[string]any{"name": "James Clavell"}), nil
			case "/books/OL201M.json":
				return jsonResponse(http.StatusOK, map[string]any{"key": "/books/OL201M", "title": "Different Translation", "works": []map[string]string{{"key": "/works/OL201W"}}}), nil
			case "/works/OL201W.json":
				return jsonResponse(http.StatusOK, map[string]any{"title": "Different Translation", "authors": []map[string]any{{"author": map[string]string{"key": "/authors/OL201A"}}}}), nil
			case "/authors/OL201A.json":
				return jsonResponse(http.StatusOK, map[string]any{"name": "Mystery Writer"}), nil
			default:
				return jsonResponse(http.StatusNotFound, map[string]any{}), nil
			}
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:         filepath.Join(dir, "covers"),
		HTTPClient:       olClient,
		RemoteRatePerSec: 1000,
		Now:              func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		Now:              func() time.Time { return now },
		DisableRateLimit: true,
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}

	alice, err := svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	aliceLogin := env.postAnonForm(t, "/login", url.Values{"identifier": {"alice@example.test"}, "password": {"password123"}})
	aliceCookie := findCookie(aliceLogin, env.srv.sessionCookieName())
	bobLogin := env.postAnonForm(t, "/login", url.Values{"identifier": {"bob@example.test"}, "password": {"password123"}})
	bobCookie := findCookie(bobLogin, env.srv.sessionCookieName())
	if aliceCookie == nil || bobCookie == nil {
		t.Fatalf("expected session cookies for alice and bob")
	}

	job, err := st.PutImportJob(alice.ID, model.ImportJob{
		UserID: alice.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 2, NeedsReviewRows: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range []struct {
		title, author string
		status        model.ImportRowStatus
	}{
		{"Shōgun", "James Clavell", model.ImportRowAmbiguous},
		{"Rare Title", "Mystery Writer", model.ImportRowUnmatched},
	} {
		raw, _ := json.Marshal(map[string]any{
			"Work":    map[string]any{"Title": item.title, "Authors": []string{item.author}},
			"Edition": map[string]any{"Title": item.title},
			"Reading": map[string]any{"Book": map[string]any{"Status": model.StatusTBR}},
		})
		if err := st.PutImportRow(alice.ID, model.ImportRow{
			UserID: alice.ID, JobID: job.ID, RowIndex: uint32(i + 1), Status: item.status,
			RawTitle: item.title, RawAuthor: item.author, RawJSON: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Normal GET /import/{jobID} must NOT hit Open Library.
	detailURL := fmt.Sprintf("/import/%d", job.ID)
	detailRec := env.get(detailURL, aliceCookie)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", detailURL, detailRec.Code)
	}
	assertZeroJSAndCSP(t, detailURL, detailRec, true)
	if olCalls.Load() != 0 {
		t.Fatalf("normal import detail should not call Open Library, got %d calls", olCalls.Load())
	}

	rematchAction := fmt.Sprintf("/import/%d/rematch", job.ID)
	rematchCSRF := extractCSRFForAction(t, detailRec.Body.String(), rematchAction)

	// Missing CSRF rejected with 403.
	badCSRF := env.postForm(rematchAction, url.Values{}, aliceCookie)
	if badCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF rematch = %d, want 403", badCSRF.Code)
	}

	// Cross-user rematch rejected with 404.
	bobDetail := env.get(detailURL, bobCookie)
	if bobDetail.Code != http.StatusNotFound {
		t.Fatalf("cross-user GET %s = %d, want 404", detailURL, bobDetail.Code)
	}
	bobSess, _, _ := svc.AuthenticateSession(bobCookie.Value)
	bobCSRF := service.SignCSRF(bobSess.CSRFSecret, fmt.Sprintf("import:%d:rematch", job.ID))
	crossRec := env.postForm(rematchAction, url.Values{"csrf": {bobCSRF}}, bobCookie)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-user POST %s = %d, want 404", rematchAction, crossRec.Code)
	}

	// Seed Shōgun locally before rematch so local ReRunImportReview resolves row 1
	// without making any remote Open Library HTTP requests.
	if _, err := st.PutWork(model.Work{Key: "/works/OL701W", Title: "Shōgun", Authors: []string{"James Clavell"}}); err != nil {
		t.Fatal(err)
	}

	// Owner rematch enqueues job and redirects 303 to detail page, resolving Shōgun locally in background.
	rematchRec := env.do(http.MethodPost, rematchAction,
		strings.NewReader(url.Values{"csrf": {rematchCSRF}}.Encode()),
		"application/x-www-form-urlencoded",
		[]*http.Cookie{aliceCookie},
		map[string]string{"Sec-Fetch-Site": "same-origin", "Accept-Encoding": "gzip"},
	)
	if rematchRec.Code != http.StatusSeeOther || rematchRec.Header().Get("Location") != detailURL {
		t.Fatalf("POST %s = %d (%q), want 303 %s", rematchAction, rematchRec.Code, rematchRec.Header().Get("Location"), detailURL)
	}
	rematched := waitForImportJob(t, st, alice.ID, job.ID)
	if rematched.Status != model.ImportNeedsReview || rematched.MatchedRows != 1 || rematched.NeedsReviewRows != 1 {
		t.Fatalf("unexpected rematched job: %+v", rematched)
	}
	rematchDoneRec := env.get(detailURL, aliceCookie)
	assertZeroJSAndCSP(t, detailURL, rematchDoneRec, true)
	if strings.Contains(rematchDoneRec.Body.String(), "Shōgun") {
		t.Errorf("expected Shōgun to be resolved and removed from review list")
	}
	if !strings.Contains(rematchDoneRec.Body.String(), "Rare Title") {
		t.Errorf("expected Rare Title to remain in review list")
	}

	// On-demand Open Library candidate picker for row 2.
	lookupURL := fmt.Sprintf("/import/%d?lookup=2", job.ID)
	lookupRec := env.get(lookupURL, aliceCookie)
	if lookupRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", lookupURL, lookupRec.Code)
	}
	assertZeroJSAndCSP(t, lookupURL, lookupRec, true)
	lookupBody := lookupRec.Body.String()
	for _, want := range []string{"Different Translation", "Mystery Writer", "1995", "3 editions", "Pick this book", `name="work_key" value="/works/OL201W"`, `name="edition_key" value="/books/OL201M"`} {
		if !strings.Contains(lookupBody, want) {
			t.Errorf("lookup page missing %q", want)
		}
	}

	// Picking a remote Open Library candidate materializes the work and completes the job.
	resolveAction := fmt.Sprintf("/import/%d/resolve", job.ID)
	resolveCSRF := extractCSRFForAction(t, lookupBody, resolveAction)
	pickRec := env.postForm(resolveAction, url.Values{
		"csrf":        {resolveCSRF},
		"row_index":   {"2"},
		"action":      {"pick_work"},
		"work_key":    {"/works/OL201W"},
		"edition_key": {"/books/OL201M"},
	}, aliceCookie)
	if pickRec.Code != http.StatusSeeOther || pickRec.Header().Get("Location") != detailURL {
		t.Fatalf("remote pick resolve = %d (%s)", pickRec.Code, pickRec.Header().Get("Location"))
	}
	finalDetail := env.get(detailURL, aliceCookie)
	if !strings.Contains(finalDetail.Body.String(), "All rows resolved") {
		t.Fatalf("expected all rows resolved after remote pick")
	}

	// 4. Verify ImportFailed partial CSV cannot be re-matched via HTTP or Catalog.
	failedJob, err := st.PutImportJob(alice.ID, model.ImportJob{
		UserID: alice.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportFailed,
		ErrorText: "partial csv failure", TotalRows: 2, MatchedRows: 1, NeedsReviewRows: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(alice.ID, model.ImportRow{
		UserID: alice.ID, JobID: failedJob.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Partial Row",
	}); err != nil {
		t.Fatal(err)
	}
	failedDetailURL := fmt.Sprintf("/import/%d", failedJob.ID)
	failedDetailBody := env.get(failedDetailURL, aliceCookie).Body.String()
	failedRematchAction := fmt.Sprintf("/import/%d/rematch", failedJob.ID)
	failedRematchCSRF := extractCSRFForAction(t, failedDetailBody, failedRematchAction)
	failedRematchRec := env.postForm(failedRematchAction, url.Values{"csrf": {failedRematchCSRF}}, aliceCookie)
	if failedRematchRec.Code != http.StatusSeeOther || failedRematchRec.Header().Get("Location") != failedDetailURL {
		t.Fatalf("failed job rematch = %d (%q), want 303 %s", failedRematchRec.Code, failedRematchRec.Header().Get("Location"), failedDetailURL)
	}
	var gotFailed model.ImportJob
	_ = st.ViewLibrary(alice.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == failedJob.ID {
				gotFailed = j
				return false
			}
			return true
		})
		return nil
	})
	if gotFailed.Status != model.ImportFailed || gotFailed.ErrorText != "partial csv failure" {
		t.Fatalf("failed job after rematch = %+v, want ImportFailed with preserved ErrorText", gotFailed)
	}
	if _, err := cat.ReRunImportReview(t.Context(), alice.ID, failedJob.ID, nil); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("ReRunImportReview on failed job = %v, want store.ErrConflict", err)
	}
	if _, err := cat.ReRunImportReview(t.Context(), alice.ID, job.ID, nil); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("ReRunImportReview on completed job = %v, want store.ErrConflict", err)
	}

	// Cover handler: transient error and normal miss both serve no-store SVG fallback on mutable sequential IDs.
	w, err := st.PutWork(model.Work{Title: "Cover Test", Authors: []string{"Artist"}})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: w.ID, OpenLibraryCoverID: 555})
	if err != nil {
		t.Fatal(err)
	}
	failCover.Store(true)
	transientRec := env.get(fmt.Sprintf("/covers/edition/%d", ed.ID))
	if transientRec.Code != http.StatusOK || transientRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(transientRec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("transient cover = %d, CC=%q, CT=%q", transientRec.Code, transientRec.Header().Get("Cache-Control"), transientRec.Header().Get("Content-Type"))
	}
	failCover.Store(false)
	missRec := env.get(fmt.Sprintf("/covers/edition/%d", ed.ID))
	if missRec.Code != http.StatusOK || missRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(missRec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("normal fallback cover = %d, CC=%q, CT=%q", missRec.Code, missRec.Header().Get("Cache-Control"), missRec.Header().Get("Content-Type"))
	}
}

func TestAutoApplyFiltersAndShelfPagination(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	user, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "reader",
		Email:    "reader@example.test",
		Password: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{"identifier": {"reader"}, "password": {"password123"}})
	cookie := findCookie(loginRec, env.srv.sessionCookieName())
	if cookie == nil {
		t.Fatal("missing session cookie")
	}
	shelf1, err := env.svc.CreateShelf(user.ID, "Favorites")
	if err != nil {
		t.Fatal(err)
	}

	for i := range 60 {
		f := model.FormatPaperback
		if i%2 == 0 {
			f = model.FormatAudiobook
		}
		w, err := env.st.PutWork(model.Work{
			Key:            fmt.Sprintf("pg:w:%d", i+1),
			Title:          fmt.Sprintf("Volume %02d", i+1),
			Authors:        []string{"Jane Doe"},
			Year:           2026,
			ReadingProfile: model.PacePropulsive | model.ContinuityDipIn,
			ToneMask:       model.ToneTense,
			GenreThemes:    model.GenreFiction | model.GenreSciFi,
			MedianPages:    300,
		})
		if err != nil {
			t.Fatal(err)
		}
		ed, err := env.st.PutEdition(model.Edition{WorkID: w.ID, Title: w.Title, Format: f, PageCount: 300})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.AddBook(user.ID, service.AddBookInput{
			WorkID:    w.ID,
			EditionID: ed.ID,
			Status:    model.StatusFinished,
			Shelves:   uint64(1) << shelf1.Slot,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := env.svc.FinishBook(user.ID, w.ID, service.FinishBookInput{EndedDate: 20260501}); err != nil {
			t.Fatal(err)
		}
	}

	// Default /shelf shows 48 books with auto-apply <details class="filter-menu"> controls and pagination.
	p1Rec := env.get("/shelf?format=audiobook&tone=tense", cookie)
	if p1Rec.Code != http.StatusOK {
		t.Fatalf("GET filtered shelf = %d", p1Rec.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?format=audiobook&tone=tense", p1Rec, true)
	p1Body := p1Rec.Body.String()
	for _, want := range []string{
		`class="filter-menu filter-menu-active"`,
		`Format: Audiobook`,
		`Tone: Tense`,
		`name="format" value="audiobook"`,
		`name="tone" value="tense"`,
		`href="/shelf?format=audiobook&amp;profile=propulsive&amp;tone=tense"`,
		`href="/shelf?tone=tense"`,
	} {
		if !strings.Contains(p1Body, want) {
			t.Errorf("filtered shelf missing %q", want)
		}
	}
	if strings.Contains(p1Body, "<select") {
		t.Errorf("shelf should not contain <select> controls after Pass 3")
	}

	// Unfiltered pagination across 60 books.
	page1 := env.get("/shelf", cookie)
	assertZeroJSAndCSP(t, "/shelf", page1, true)
	if got := strings.Count(page1.Body.String(), `class="book-card"`); got != 48 {
		t.Fatalf("page 1 book-card count = %d, want 48", got)
	}
	if !strings.Contains(page1.Body.String(), "Page 1 of 2") || !strings.Contains(page1.Body.String(), "Show all (60)") {
		t.Fatalf("missing pagination links on page 1")
	}
	page2 := env.get("/shelf?page=2", cookie)
	if got := strings.Count(page2.Body.String(), `class="book-card"`); got != 12 {
		t.Fatalf("page 2 book-card count = %d, want 12", got)
	}
	showAll := env.get("/shelf?show=all", cookie)
	if got := strings.Count(showAll.Body.String(), `class="book-card"`); got != 60 {
		t.Fatalf("show=all book-card count = %d, want 60", got)
	}
	if !strings.Contains(showAll.Body.String(), "Paginate (48/page)") {
		t.Fatalf("show=all missing paginate link")
	}

	// Stats uses clickable year pills + auto-apply <details class="filter-menu"> links without <select>.
	statsRec := env.get("/stats?year=2026&format=audiobook", cookie)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET /stats = %d", statsRec.Code)
	}
	assertZeroJSAndCSP(t, "/stats", statsRec, true)
	statsBody := statsRec.Body.String()
	if strings.Contains(statsBody, "<select") {
		t.Errorf("/stats should not contain <select> controls after Pass 3")
	}
	for _, want := range []string{
		`class="year-pills"`,
		`href="/stats?format=audiobook"`,
		`class="filter-menu filter-menu-active"`,
		`Format: Audiobook`,
		`Reset`,
	} {
		if !strings.Contains(statsBody, want) {
			t.Errorf("/stats missing %q", want)
		}
	}
}

func TestRemoteEditionsAndCoverPreviewAndGzip(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var imgBuf bytes.Buffer
	_ = png.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, 200, 300)))
	samplePNG := imgBuf.Bytes()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})

	var editionsCalls, previewCalls atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.Path, "/b/id/") {
				previewCalls.Add(1)
				if r.URL.Path == "/b/id/999-S.jpg" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"image/png"}},
						Body:       io.NopCloser(bytes.NewReader(samplePNG)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			switch r.URL.Path {
			case "/works/OL42W/editions.json":
				editionsCalls.Add(1)
				return jsonResponse(http.StatusOK, map[string]any{
					"entries": []map[string]any{
						{
							"key":             "/books/OL421M",
							"title":           "Dune Collector Edition",
							"physical_format": "hardcover",
							"publish_date":    "2019",
							"number_of_pages": 688,
							"publishers":      []string{"Ace Books"},
							"languages":       []map[string]string{{"key": "/languages/eng"}},
							"isbn_13":         []string{"9780593099322"},
							"covers":          []int64{999},
						},
					},
				}), nil
			case "/books/OL421M.json":
				return jsonResponse(http.StatusOK, map[string]any{
					"key":             "/books/OL421M",
					"title":           "Dune Collector Edition",
					"physical_format": "hardcover",
					"publish_date":    "2019",
					"number_of_pages": 688,
					"isbn_13":         []string{"9780593099322"},
					"covers":          []int64{999},
					"works":           []map[string]string{{"key": "/works/OL42W"}},
				}), nil
			case "/works/OL42W.json":
				return jsonResponse(http.StatusOK, map[string]any{
					"title":   "Dune",
					"authors": []map[string]any{{"author": map[string]string{"key": "/authors/OL42A"}}},
				}), nil
			case "/authors/OL42A.json":
				return jsonResponse(http.StatusOK, map[string]any{"name": "Frank Herbert"}), nil
			case "/search.json":
				return jsonResponse(http.StatusOK, map[string]any{
					"docs": []map[string]any{
						{"key": "OL42W", "title": "Dune", "author_name": []string{"Frank Herbert"}, "edition_key": []string{"OL421M"}, "cover_i": 999},
					},
				}), nil
			default:
				return jsonResponse(http.StatusNotFound, map[string]any{}), nil
			}
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:         filepath.Join(dir, "covers"),
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
		Now:              func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}

	alice, err := svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice"}, "password": {"password123"}}), srv.sessionCookieName())
	bobCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"bob"}, "password": {"password123"}}), srv.sessionCookieName())

	work, _ := st.PutWork(model.Work{Key: "/works/OL42W", Title: "Dune", Authors: []string{"Frank Herbert"}, MedianPages: 412})
	ed1, _ := st.PutEdition(model.Edition{WorkID: work.ID, Title: "Dune", Format: model.FormatPaperback, PageCount: 412})
	_, _ = svc.AddBook(alice.ID, service.AddBookInput{WorkID: work.ID, EditionID: ed1.ID, Status: model.StatusReading})
	rating := model.Rating(19)
	review := "Classic desert sci-fi."
	_, _ = svc.PatchRateReviewAndOverrides(alice.ID, work.ID, service.PatchBookInput{Rating: &rating, ReviewText: &review})

	// Normal GET /book/{id} never fetches remote editions synchronously (only ?editions=1 does);
	// missing WorkMeta description may enqueue async ScheduleEnsureWorkMeta.
	bookURL := fmt.Sprintf("/book/%d", work.ID)
	normalRec := env.get(bookURL, aliceCookie)
	assertZeroJSAndCSP(t, bookURL, normalRec, true)
	if editionsCalls.Load() != 0 {
		t.Fatalf("normal GET /book made %d OL editions calls, want 0", editionsCalls.Load())
	}
	if !strings.Contains(normalRec.Body.String(), "Browse Open Library editions") {
		t.Fatalf("missing browse editions link")
	}

	// Lazy GET /book/{id}?editions=1 fetches editions and renders preview thumbnail.
	edRec := env.get(bookURL+"?editions=1", aliceCookie)
	assertZeroJSAndCSP(t, bookURL+"?editions=1", edRec, true)
	edBody := edRec.Body.String()
	for _, want := range []string{
		"/covers/preview/999",
		"Dune Collector Edition",
		"Ace Books",
		"9780593099322",
		"Use this edition",
		`name="edition_key" value="/books/OL421M"`,
	} {
		if !strings.Contains(edBody, want) {
			t.Errorf("editions view missing %q", want)
		}
	}

	// Missing CSRF rejected with 403; cross-user rejected with 404.
	edAction := fmt.Sprintf("/book/%d/edition", work.ID)
	if got := env.postForm(edAction, url.Values{"edition_key": {"/books/OL421M"}}, aliceCookie).Code; got != http.StatusForbidden {
		t.Fatalf("missing CSRF edition switch = %d, want 403", got)
	}
	bobSess, _, _ := svc.AuthenticateSession(bobCookie.Value)
	bobCSRF := service.SignCSRF(bobSess.CSRFSecret, fmt.Sprintf("book:%d:edition", work.ID))
	if got := env.postForm(edAction, url.Values{"csrf": {bobCSRF}, "edition_key": {"/books/OL421M"}}, bobCookie).Code; got != http.StatusNotFound {
		t.Fatalf("cross-user edition switch = %d, want 404", got)
	}

	// Switch to remote edition with a fake ISBN injected; fake ISBN must NOT be attached; rating & review stay intact.
	csrf := extractCSRFForAction(t, edBody, edAction)
	swRec := env.postForm(edAction, url.Values{"csrf": {csrf}, "edition_key": {"/books/OL421M"}, "isbn": {"9780000000002"}}, aliceCookie)
	if swRec.Code != http.StatusSeeOther {
		t.Fatalf("switch edition = %d", swRec.Code)
	}
	afterDetail, err := svc.GetBookDetail(alice.ID, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterDetail.UserBook.Rating != rating || afterDetail.UserBookText.ReviewText != review {
		t.Fatalf("rating/review lost after edition switch: rating=%v review=%q", afterDetail.UserBook.Rating, afterDetail.UserBookText.ReviewText)
	}
	if _, leaked := st.GetEdition(afterDetail.UserBook.EditionID); leaked {
		t.Fatalf("remote edition switch mutated global L1 for edition %d", afterDetail.UserBook.EditionID)
	}
	switchedEd, _ := st.GetEditionForUser(afterDetail.UserBook.EditionID, alice.ID)
	if switchedEd.OpenLibraryKey != "/books/OL421M" || switchedEd.OwnerUserID != alice.ID || switchedEd.Flags != model.EditionFlagDelta {
		t.Fatalf("expected user-local delta /books/OL421M, got %+v", switchedEd)
	}
	if switchedEd.ISBN13 == "9780000000002" {
		t.Fatalf("fake user-submitted ISBN was attached to materialized edition!")
	}
	flashCookies := swRec.Result().Cookies()
	afterRec := env.get(bookURL, append([]*http.Cookie{aliceCookie}, flashCookies...)...)
	if !strings.Contains(afterRec.Body.String(), "Switched to selected edition.") {
		t.Errorf("missing edition switch flash message")
	}

	// /covers/preview/{id}: unauthenticated redirects; authenticated serves JPEG + caches in LRU.
	unauthPrev := env.get("/covers/preview/999")
	if unauthPrev.Code != http.StatusSeeOther || unauthPrev.Header().Get("Location") != "/login" {
		t.Fatalf("unauth preview = %d -> %q, want 303 -> /login", unauthPrev.Code, unauthPrev.Header().Get("Location"))
	}
	prev1 := env.get("/covers/preview/999", aliceCookie)
	if prev1.Code != http.StatusOK || prev1.Header().Get("Content-Type") != "image/jpeg" || prev1.Header().Get("Cache-Control") != "private, max-age=86400" {
		t.Fatalf("preview = %d CT=%q CC=%q", prev1.Code, prev1.Header().Get("Content-Type"), prev1.Header().Get("Cache-Control"))
	}
	if got := env.get("/covers/preview/999", aliceCookie); got.Code != http.StatusOK || previewCalls.Load() != 1 {
		t.Fatalf("expected LRU hit (1 call), got code=%d calls=%d", got.Code, previewCalls.Load())
	}
	if badPrev := env.get("/covers/preview/0", aliceCookie); badPrev.Code != http.StatusNotFound || badPrev.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid preview id = %d CC=%q", badPrev.Code, badPrev.Header().Get("Cache-Control"))
	}

	// Import candidate picker shows preview thumbnail when OpenLibraryCoverID > 0.
	job, _ := st.PutImportJob(alice.ID, model.ImportJob{UserID: alice.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1})
	rawJSON, _ := json.Marshal(map[string]any{"Work": map[string]any{"Title": "Dune", "Authors": []string{"Frank Herbert"}}, "Edition": map[string]any{"Title": "Dune"}, "Reading": map[string]any{"Book": map[string]any{"Status": model.StatusTBR}}})
	_ = st.PutImportRow(alice.ID, model.ImportRow{UserID: alice.ID, JobID: job.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Dune", RawAuthor: "Frank Herbert", RawJSON: string(rawJSON)})
	lookupRec := env.get(fmt.Sprintf("/import/%d?lookup=1", job.ID), aliceCookie)
	assertZeroJSAndCSP(t, "/import/lookup", lookupRec, true)
	if !strings.Contains(lookupRec.Body.String(), "/covers/preview/999") {
		t.Errorf("import candidate picker missing /covers/preview/999 thumbnail")
	}

	// Gzip middleware: compresses HTML with Vary: Accept-Encoding.
	gzRec := env.do(http.MethodGet, "/shelf", nil, "", []*http.Cookie{aliceCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if gzRec.Code != http.StatusOK || gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip shelf = %d CE=%q", gzRec.Code, gzRec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(gzRec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("missing Vary: Accept-Encoding on gzip response: %q", gzRec.Header().Values("Vary"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !strings.Contains(string(decompressed), "Your Shelf") {
		t.Fatalf("decompressed shelf invalid: err=%v len=%d", err, len(decompressed))
	}

	// Gzip middleware skips /covers/.
	prevGZ := env.do(http.MethodGet, "/covers/preview/999", nil, "", []*http.Cookie{aliceCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if prevGZ.Header().Get("Content-Encoding") != "" {
		t.Fatalf("preview cover should not be gzipped, got %q", prevGZ.Header().Get("Content-Encoding"))
	}

	// Gzip middleware skips HEAD and tiny responses (< 512B).
	headRec := env.do(http.MethodHead, "/shelf", nil, "", []*http.Cookie{aliceCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if headRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD should not be gzipped, got %q", headRec.Header().Get("Content-Encoding"))
	}
	redirRec := env.do(http.MethodGet, "/", nil, "", []*http.Cookie{aliceCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if redirRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("tiny redirect should not be gzipped, got %q", redirRec.Header().Get("Content-Encoding"))
	}

	// POST /import validates and queues cleanly, redirecting 303 to /import/{id}.
	importPage := env.get("/import", aliceCookie)
	importCSRF := extractCSRFForAction(t, importPage.Body.String(), "/import")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("csrf", importCSRF)
	_ = mw.WriteField("source", "goodreads")
	fw, _ := mw.CreateFormFile("file", "books.csv")
	_, _ = fw.Write([]byte("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"))
	_ = mw.Close()
	impRec := env.do(http.MethodPost, "/import", &mp, mw.FormDataContentType(), []*http.Cookie{aliceCookie}, map[string]string{
		"Accept-Encoding": "gzip",
		"Sec-Fetch-Site":  "same-origin",
	})
	if impRec.Code != http.StatusSeeOther || !strings.HasPrefix(impRec.Header().Get("Location"), "/import/") {
		t.Fatalf("POST /import queue = %d loc=%q", impRec.Code, impRec.Header().Get("Location"))
	}
	var queuedJobID uint32
	if _, err := fmt.Sscanf(impRec.Header().Get("Location"), "/import/%d", &queuedJobID); err != nil || queuedJobID == 0 {
		t.Fatalf("unexpected import location %q", impRec.Header().Get("Location"))
	}
	waitForImportJob(t, st, alice.ID, queuedJobID)

	// Pending import row appears in /import/{jobID} review list with "Pending" label.
	pendingJob, _ := st.PutImportJob(alice.ID, model.ImportJob{UserID: alice.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1})
	_ = st.PutImportRow(alice.ID, model.ImportRow{UserID: alice.ID, JobID: pendingJob.ID, RowIndex: 1, Status: model.ImportRowPending, RawTitle: "Interrupted Book", RawAuthor: "Someone"})
	pendingRec := env.get(fmt.Sprintf("/import/%d", pendingJob.ID), aliceCookie)
	if pendingRec.Code != http.StatusOK || !strings.Contains(pendingRec.Body.String(), "Pending") || !strings.Contains(pendingRec.Body.String(), "Re-match all unresolved") {
		t.Fatalf("pending row missing from import detail review list")
	}
}

func TestMaskedCSRFPerRender(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	_, err := env.svc.RegisterLocal(service.RegisterInput{Handle: "breach", Email: "breach@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	cookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"breach"}, "password": {"password123"}}), env.srv.sessionCookieName())
	sess, _, err := env.svc.AuthenticateSession(cookie.Value)
	if err != nil {
		t.Fatalf("failed to authenticate session: %v", err)
	}

	r1 := env.get("/shelf", cookie)
	r2 := env.get("/shelf", cookie)
	tok1 := extractCSRFForAction(t, r1.Body.String(), "/logout")
	tok2 := extractCSRFForAction(t, r2.Body.String(), "/logout")
	if tok1 == tok2 {
		t.Fatalf("expected different randomly masked CSRF tokens per render, both were %q", tok1)
	}
	if !service.VerifyCSRF(sess.CSRFSecret, "logout", tok1) || !service.VerifyCSRF(sess.CSRFSecret, "logout", tok2) {
		t.Fatalf("both masked CSRF tokens must verify cleanly")
	}
}

func TestSmartShelvesCollectionsAndAutoFinishWeb(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	alice, err := env.svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice"}, "password": {"password123"}}), env.srv.sessionCookieName())
	bobCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"bob"}, "password": {"password123"}}), env.srv.sessionCookieName())

	// Seed a series by Alexandre Dumas.
	w1, _ := env.st.PutWork(model.Work{Key: "d1", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas"}, Year: 1844, MedianPages: 600})
	e1, _ := env.st.PutEdition(model.Edition{WorkID: w1.ID, Title: w1.Title, Format: model.FormatHardcover, PageCount: 600, PublishYear: 1844})
	_ = env.st.PutWorkMeta(model.WorkMeta{WorkID: w1.ID, SeriesName: "Musketeers Cycle", SeriesPosition: "1"})
	_, _ = env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: w1.ID, EditionID: e1.ID, Status: model.StatusReading, OwnedFormats: model.OwnHardcover})

	w2, _ := env.st.PutWork(model.Work{Key: "d2", Title: "Twenty Years After", Authors: []string{"Alexandre Dumas"}, Year: 1845, MedianPages: 700})
	e2, _ := env.st.PutEdition(model.Edition{WorkID: w2.ID, Title: w2.Title, Format: model.FormatPaperback, PageCount: 700, PublishYear: 1845})
	_ = env.st.PutWorkMeta(model.WorkMeta{WorkID: w2.ID, SeriesName: "Musketeers Cycle", SeriesPosition: "2"})
	_, _ = env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: w2.ID, EditionID: e2.ID, Status: model.StatusTBR})

	// Book detail renders clickable Author and Series links.
	bookPath := fmt.Sprintf("/book/%d", w1.ID)
	bookRec := env.get(bookPath, aliceCookie)
	assertZeroJSAndCSP(t, bookPath, bookRec, true)
	bookBody := bookRec.Body.String()
	if !strings.Contains(bookBody, `/shelf?author=Alexandre&#43;Dumas`) {
		t.Fatalf("missing clickable author link on book detail")
	}
	if !strings.Contains(bookBody, `/shelf?series=Musketeers&#43;Cycle`) {
		t.Fatalf("missing clickable series link on book detail")
	}

	// Auto-finish on 100% progress via web POST flashes "Finished! Marked as read."
	progCSRF := extractCSRFForAction(t, bookBody, fmt.Sprintf("/book/%d/progress", w1.ID))
	progRec := env.postForm(fmt.Sprintf("/book/%d/progress", w1.ID), url.Values{
		"csrf":  {progCSRF},
		"unit":  {"percent"},
		"value": {"100"},
	}, aliceCookie)
	if progRec.Code != http.StatusSeeOther {
		t.Fatalf("progress POST = %d, want 303", progRec.Code)
	}
	flashCookie := findCookie(progRec, env.srv.flashCookieName("msg"))
	if flashCookie == nil {
		t.Fatalf("missing flash cookie on auto-finish")
	}
	flashVal, _ := url.QueryUnescape(flashCookie.Value)
	if flashVal != "Finished! Marked as read." {
		t.Fatalf("flash = %q, want %q", flashVal, "Finished! Marked as read.")
	}

	// Series view orders #1 before #2 and displays active chip.
	seriesRec := env.get("/shelf?series=Musketeers+Cycle", aliceCookie)
	assertZeroJSAndCSP(t, "/shelf?series=Musketeers+Cycle", seriesRec, true)
	sBody := seriesRec.Body.String()
	idx1 := strings.Index(sBody, "The Three Musketeers")
	idx2 := strings.Index(sBody, "Twenty Years After")
	if idx1 < 0 || idx2 < 0 || idx1 > idx2 {
		t.Fatalf("series order wrong on /shelf: idx1=%d idx2=%d", idx1, idx2)
	}
	if !strings.Contains(sBody, "Series: Musketeers Cycle") {
		t.Fatalf("missing active series filter chip")
	}

	// Missing CSRF on POST /shelf/smart -> 403.
	badCSRF := env.postForm("/shelf/smart", url.Values{"name": {"Hack"}}, aliceCookie)
	if badCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF on smart shelf create = %d, want 403", badCSRF.Code)
	}

	// Save smart shelf with XSS payload name; verify escaping and zero-JS/CSP.
	saveCSRF := extractCSRFForAction(t, sBody, "/shelf/smart")
	xssName := `<script>alert(1)</script> Owned`
	createRec := env.postForm("/shelf/smart", url.Values{
		"csrf":   {saveCSRF},
		"name":   {xssName},
		"author": {"Alexandre Dumas"},
		"owned":  {"1"},
	}, aliceCookie)
	if createRec.Code != http.StatusSeeOther {
		t.Fatalf("create smart shelf = %d, want 303", createRec.Code)
	}
	loc := createRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/shelf?smart=") {
		t.Fatalf("unexpected redirect location: %q", loc)
	}

	// Visit active smart shelf: matches only owned book (w1), escapes name, no <script>.
	smartRec := env.get(loc, aliceCookie)
	assertZeroJSAndCSP(t, loc, smartRec, true)
	smartBody := smartRec.Body.String()
	if !strings.Contains(smartBody, "The Three Musketeers") || strings.Contains(smartBody, "Twenty Years After") {
		t.Fatalf("smart shelf filtering failed on %s", loc)
	}
	if !strings.Contains(smartBody, "&lt;script&gt;alert(1)&lt;/script&gt; Owned") {
		t.Fatalf("smart shelf name not properly HTML-escaped")
	}

	// Cross-user isolation: Bob cannot view Alice's smart shelf.
	bobRec := env.get(loc, bobCookie)
	if bobRec.Code != http.StatusSeeOther || bobRec.Header().Get("Location") != "/shelf" {
		t.Fatalf("cross-user smart shelf = %d loc=%q, want 303 /shelf", bobRec.Code, bobRec.Header().Get("Location"))
	}

	// Delete CSRF enforcement + clean delete.
	delAction := strings.Replace(loc, "/shelf?smart=", "/shelf/smart/", 1) + "/delete"
	badDel := env.postForm(delAction, url.Values{}, aliceCookie)
	if badDel.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF on smart shelf delete = %d, want 403", badDel.Code)
	}
	delCSRF := extractCSRFForAction(t, smartBody, delAction)
	delRec := env.postForm(delAction, url.Values{"csrf": {delCSRF}}, aliceCookie)
	if delRec.Code != http.StatusSeeOther || delRec.Header().Get("Location") != "/shelf" {
		t.Fatalf("delete smart shelf = %d loc=%q, want 303 /shelf", delRec.Code, delRec.Header().Get("Location"))
	}
	if remaining, _ := env.svc.ListSmartShelves(alice.ID); len(remaining) != 0 {
		t.Fatalf("expected smart shelf deleted, got %+v", remaining)
	}
}

func TestAppJSGzipBudgetAndSafety(t *testing.T) {
	raw, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read static/app.js: %v", err)
	}
	var gzBuf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if err != nil {
		t.Fatalf("gzip writer: %v", err)
	}
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	env := newTestEnv(t, Options{InsecureHTTP: true, DisableRateLimit: true})
	httpRec := env.do(http.MethodGet, "/static/app.js", nil, "", nil, map[string]string{"Accept-Encoding": "gzip"})
	if httpRec.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js = %d, want 200", httpRec.Code)
	}
	if httpRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET /static/app.js Content-Encoding = %q, want gzip", httpRec.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(httpRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decompress served app.js: %v", err)
	}
	servedRaw, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(servedRaw, raw) {
		t.Fatalf("served app.js mismatch after gunzip: err=%v len=%d/%d", err, len(servedRaw), len(raw))
	}

	t.Logf("app.js size: %d bytes raw, %d bytes gzip.BestSpeed, %d bytes HTTP served gzipped (budget: 1024)", len(raw), gzBuf.Len(), httpRec.Body.Len())
	if gzBuf.Len() > 1024 {
		t.Fatalf("app.js exceeds 1,024 byte gzip.BestSpeed budget: %d bytes", gzBuf.Len())
	}
	if httpRec.Body.Len() > 1024 {
		t.Fatalf("served /static/app.js exceeds 1,024 byte gzip budget: %d bytes", httpRec.Body.Len())
	}
	src := string(raw)
	for _, forbidden := range []string{"eval(", "new Function", "javascript:", "document.write"} {
		if strings.Contains(src, forbidden) {
			t.Errorf("app.js contains forbidden pattern %q", forbidden)
		}
	}
}

func TestPrecompressedStaticAssetsAndETag(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true, DisableRateLimit: true})
	for _, path := range []string{"/static/app.js", "/static/app.css", "/static/icon.svg", "/manifest.webmanifest"} {
		t.Run(path, func(t *testing.T) {
			fsName := strings.TrimPrefix(path, "/static/")
			fsName = strings.TrimPrefix(fsName, "/")
			raw, err := staticFS.ReadFile("static/" + fsName)
			if err != nil {
				t.Fatalf("read static/%s: %v", fsName, err)
			}

			// 1. Gzip request serves pre-compressed bytes (or raw if smaller) with gz ETag + Content-Length.
			gzRec := env.do(http.MethodGet, path, nil, "", nil, map[string]string{"Accept-Encoding": "gzip"})
			if gzRec.Code != http.StatusOK {
				t.Fatalf("GET %s (gzip) = %d, want 200", path, gzRec.Code)
			}
			gzETag := gzRec.Header().Get("ETag")
			if gzETag == "" {
				t.Fatalf("GET %s missing ETag header", path)
			}
			if gotCL := gzRec.Header().Get("Content-Length"); gotCL != fmt.Sprintf("%d", gzRec.Body.Len()) {
				t.Fatalf("GET %s Content-Length = %q, want %d", path, gotCL, gzRec.Body.Len())
			}
			isGzip := gzRec.Header().Get("Content-Encoding") == "gzip"
			var decoded []byte
			if isGzip {
				if !strings.Contains(strings.ToLower(gzRec.Header().Get("Vary")), "accept-encoding") {
					t.Fatalf("GET %s missing Vary: Accept-Encoding", path)
				}
				gr, err := gzip.NewReader(bytes.NewReader(gzRec.Body.Bytes()))
				if err != nil {
					t.Fatalf("gunzip %s: %v", path, err)
				}
				decoded, err = io.ReadAll(gr)
				_ = gr.Close()
				if err != nil {
					t.Fatalf("read gunzipped %s: %v", path, err)
				}
			} else {
				decoded = gzRec.Body.Bytes()
			}
			if !bytes.Equal(decoded, raw) {
				t.Fatalf("GET %s (gzip) decoded bytes mismatch", path)
			}
			t.Logf("%s: %d B raw, %d B served (encoding=%q, etag=%s)", path, len(raw), gzRec.Body.Len(), gzRec.Header().Get("Content-Encoding"), gzETag)

			// 2. If-None-Match matching gzETag returns 304 Not Modified (strong, weak, list, wildcard).
			for _, inm := range []string{gzETag, "W/" + gzETag, `"other", ` + gzETag, "*"} {
				notMod := env.do(http.MethodGet, path, nil, "", nil, map[string]string{
					"Accept-Encoding": "gzip",
					"If-None-Match":   inm,
				})
				if notMod.Code != http.StatusNotModified {
					t.Fatalf("GET %s If-None-Match=%q = %d, want 304", path, inm, notMod.Code)
				}
				if notMod.Body.Len() != 0 {
					t.Fatalf("GET %s 304 should have empty body, got %d bytes", path, notMod.Body.Len())
				}
			}

			// 3. Non-gzip request falls back to raw uncompressed body with distinct strong rawETag.
			rawRec := env.do(http.MethodGet, path, nil, "", nil, map[string]string{"Accept-Encoding": "identity"})
			if rawRec.Code != http.StatusOK {
				t.Fatalf("GET %s (identity) = %d, want 200", path, rawRec.Code)
			}
			if ce := rawRec.Header().Get("Content-Encoding"); ce != "" {
				t.Fatalf("GET %s (identity) Content-Encoding = %q, want empty", path, ce)
			}
			if !bytes.Equal(rawRec.Body.Bytes(), raw) {
				t.Fatalf("GET %s (identity) body mismatch", path)
			}
			rawETag := rawRec.Header().Get("ETag")
			if isGzip {
				if rawETag == gzETag {
					t.Fatalf("GET %s expected distinct ETags for raw (%q) vs gzip (%q)", path, rawETag, gzETag)
				}
				// Sending raw ETag with Accept-Encoding: gzip must NOT return 304.
				crossGzip := env.do(http.MethodGet, path, nil, "", nil, map[string]string{
					"Accept-Encoding": "gzip",
					"If-None-Match":   rawETag,
				})
				if crossGzip.Code != http.StatusOK {
					t.Fatalf("GET %s (gzip with raw ETag) = %d, want 200", path, crossGzip.Code)
				}
				// Sending gz ETag with Accept-Encoding: identity must NOT return 304.
				crossRaw := env.do(http.MethodGet, path, nil, "", nil, map[string]string{
					"Accept-Encoding": "identity",
					"If-None-Match":   gzETag,
				})
				if crossRaw.Code != http.StatusOK {
					t.Fatalf("GET %s (identity with gz ETag) = %d, want 200", path, crossRaw.Code)
				}
			}
			// Matching raw ETag with Accept-Encoding: identity returns 304.
			rawNotMod := env.do(http.MethodGet, path, nil, "", nil, map[string]string{
				"Accept-Encoding": "identity",
				"If-None-Match":   rawETag,
			})
			if rawNotMod.Code != http.StatusNotModified {
				t.Fatalf("GET %s (identity with raw ETag) = %d, want 304", path, rawNotMod.Code)
			}
		})
	}
}

func TestLiveSearchAndStrictZeroJSMode(t *testing.T) {
	var remoteSearchCalls atomic.Int32
	var remoteOtherCalls atomic.Int32
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/search.json" {
				remoteSearchCalls.Add(1)
				return jsonResponse(http.StatusOK, map[string]any{
					"docs": []map[string]any{
						{"key": "OL100W", "title": "Remote Left Hand", "author_name": []string{"Remote Author"}, "edition_key": []string{"OL100M"}},
					},
				}), nil
			}
			remoteOtherCalls.Add(1)
			return jsonResponse(http.StatusNotFound, map[string]any{}), nil
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:         filepath.Join(dir, "covers"),
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
		Now:              func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}

	alice, err := svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	sid := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice"}, "password": {"password123"}}), srv.sessionCookieName())

	work, err := st.PutWork(model.Work{Key: "work:lhod", Title: "The Left Hand of Darkness", Authors: []string{"Ursula K. Le Guin"}, Year: 1969, MedianPages: 304})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: work.ID, Title: work.Title, Format: model.FormatPaperback, PageCount: 304, OpenLibraryCoverID: 99999})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddBook(alice.ID, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}

	// 1. Live /shelf search returns all 4 query-dependent fragments without full chrome and does NOT consume flash cookie.
	flashCookie := &http.Cookie{Name: srv.flashCookieName("msg"), Value: url.QueryEscape("Keep this flash"), Path: "/"}
	liveShelf := env.do(http.MethodGet, "/shelf?q=left", nil, "", []*http.Cookie{sid, flashCookie}, map[string]string{"X-HB-Live": "1"})
	if liveShelf.Code != http.StatusOK {
		t.Fatalf("live shelf = %d, want 200", liveShelf.Code)
	}
	assertZeroJSAndCSP(t, "live-shelf", liveShelf, true)
	lsBody := liveShelf.Body.String()
	for _, want := range []string{`id="shelf-tabs"`, `id="shelf-smart"`, `id="shelf-filters"`, `id="shelf-results"`, `id="shelf-count"`, "The Left Hand of Darkness", "q=left"} {
		if !strings.Contains(lsBody, want) {
			t.Errorf("live shelf fragment missing %q", want)
		}
	}
	for _, unwanted := range []string{"<!DOCTYPE html>", "<main>", "site-header", `id="f-q"`, "shelf-search-form"} {
		if strings.Contains(lsBody, unwanted) {
			t.Errorf("live shelf fragment must not include %q", unwanted)
		}
	}
	if !strings.Contains(lsBody, `href="/shelf?status=reading&amp;q=left"`) {
		t.Errorf("live shelf tabs missing updated q=left href: %s", lsBody)
	}
	if !strings.Contains(lsBody, `href="/shelf?q=left&amp;owned=1"`) {
		t.Errorf("live shelf filter bar missing updated q=left href: %s", lsBody)
	}
	if cleared := findCookie(liveShelf, srv.flashCookieName("msg")); cleared != nil {
		t.Errorf("live shelf must not consume flash cookie, got Set-Cookie: %+v", cleared)
	}
	// Normal /shelf still receives and displays the flash and wires data-live-search to all 4 containers.
	fullShelf := env.get("/shelf", sid, flashCookie)
	assertZeroJSAndCSP(t, "/shelf", fullShelf, true)
	if !strings.Contains(fullShelf.Body.String(), "Keep this flash") {
		t.Errorf("expected pending flash to survive live search")
	}
	if !strings.Contains(fullShelf.Body.String(), `data-live-search="#shelf-results,#shelf-tabs,#shelf-filters,#shelf-smart"`) {
		t.Errorf("shelf search form missing updated data-live-search attribute")
	}

	// 2. Live /add search with remote=1 is local-only (L1-first with optional L2 archive fallback; 0 OL calls).
	liveAdd := env.do(http.MethodGet, "/add?q=left&remote=1", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
	if liveAdd.Code != http.StatusOK {
		t.Fatalf("live add = %d, want 200", liveAdd.Code)
	}
	laBody := liveAdd.Body.String()
	if !strings.Contains(laBody, `id="add-results"`) || !strings.Contains(laBody, "The Left Hand of Darkness") {
		t.Errorf("live add fragment missing expected match: %s", laBody)
	}
	if strings.Contains(laBody, "<!DOCTYPE html>") || strings.Contains(laBody, "site-header") {
		t.Errorf("live add fragment must not contain full page chrome")
	}
	if got := remoteSearchCalls.Load(); got != 0 {
		t.Fatalf("live /add?remote=1 made %d Open Library calls, want 0", got)
	}

	// Cover URLs emitted by both live /shelf and live /add must be local-only (0 remote cover/work fetches).
	coverRe := regexp.MustCompile(`src="(/covers/[^"]+)"`)
	for label, body := range map[string]string{"live-shelf": lsBody, "live-add": laBody} {
		matches := coverRe.FindAllStringSubmatch(body, -1)
		if len(matches) == 0 {
			t.Fatalf("%s emitted no /covers/ URLs to verify", label)
		}
		for _, m := range matches {
			coverURL := html.UnescapeString(m[1])
			if !strings.Contains(coverURL, "local=1") {
				t.Errorf("%s uncached cover URL %q missing local=1", label, coverURL)
			}
			covRec := env.get(coverURL, sid)
			if covRec.Code != http.StatusOK || !strings.Contains(covRec.Header().Get("Content-Type"), "image/svg+xml") || covRec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s cover GET %s = %d CT=%q CC=%q, want 200 svg no-store", label, coverURL, covRec.Code, covRec.Header().Get("Content-Type"), covRec.Header().Get("Cache-Control"))
			}
		}
	}
	if got := remoteOtherCalls.Load(); got != 0 {
		t.Fatalf("live cover fetches made %d remote HTTP calls, want 0", got)
	}

	// Normal /add?q=left&remote=1 (without X-HB-Live) DOES call Open Library.
	fullAdd := env.get("/add?q=left&remote=1", sid)
	if fullAdd.Code != http.StatusOK {
		t.Fatalf("full add remote = %d, want 200", fullAdd.Code)
	}
	if got := remoteSearchCalls.Load(); got < 1 {
		t.Fatalf("expected normal /add?remote=1 to call Open Library, got %d calls", got)
	}

	// 3. Token reveal shows Copy button in Progressive mode.
	settingsBody := env.get("/settings", sid).Body.String()
	tokCSRF := extractCSRFForAction(t, settingsBody, "/settings/tokens/create")
	tokRec := env.postForm("/settings/tokens/create", url.Values{"csrf": {tokCSRF}, "label": {"prog-tok"}, "scopes": {"read"}}, sid)
	if tokRec.Code != http.StatusSeeOther {
		t.Fatalf("create token (prog) = %d", tokRec.Code)
	}
	progSettings := env.get("/settings", append([]*http.Cookie{sid}, tokRec.Result().Cookies()...)...)
	assertZeroJSAndCSP(t, "/settings (prog token)", progSettings, true)
	if !strings.Contains(progSettings.Body.String(), `data-copy="`) {
		t.Errorf("expected data-copy button in Progressive mode")
	}

	// 4. Toggle Strict Zero-JS mode ON -> all routes emit script-src 'none', zero <script>, no Copy button.
	prefCSRF := extractCSRFForAction(t, settingsBody, "/settings/preferences")
	prefOn := env.postForm("/settings/preferences", url.Values{"csrf": {prefCSRF}, "strict_nojs": {"1"}}, sid)
	if prefOn.Code != http.StatusSeeOther {
		t.Fatalf("enable strict nojs = %d", prefOn.Code)
	}
	nojsCookie := findCookie(prefOn, srv.noJSCookieName())
	if nojsCookie == nil || nojsCookie.Value != "1" || nojsCookie.MaxAge <= 0 {
		t.Fatalf("unexpected hb_nojs cookie when enabled: %+v", nojsCookie)
	}

	assertStrictZeroJSAndCSP(t, "/ (strict)", env.get("/", nojsCookie), true)
	for _, route := range []string{"/shelf", "/add", "/settings"} {
		rec := env.get(route, sid, nojsCookie)
		if rec.Code != http.StatusOK {
			t.Errorf("%s (strict): expected 200, got %d", route, rec.Code)
		}
		assertStrictZeroJSAndCSP(t, route+" (strict)", rec, true)
	}

	strictSettingsBody := env.get("/settings", sid, nojsCookie).Body.String()
	tokCSRF2 := extractCSRFForAction(t, strictSettingsBody, "/settings/tokens/create")
	tokRec2 := env.postForm("/settings/tokens/create", url.Values{"csrf": {tokCSRF2}, "label": {"strict-tok"}, "scopes": {"read"}}, sid, nojsCookie)
	strictReveal := env.get("/settings", append([]*http.Cookie{sid, nojsCookie}, tokRec2.Result().Cookies()...)...)
	assertStrictZeroJSAndCSP(t, "/settings (strict token)", strictReveal, true)
	if strings.Contains(strictReveal.Body.String(), "data-copy=") {
		t.Errorf("data-copy button must be omitted in Strict Zero-JS mode")
	}

	// 5. Toggle Strict Zero-JS mode OFF -> cookie cleared, progressive CSP + script tag restored.
	prefCSRF2 := extractCSRFForAction(t, strictSettingsBody, "/settings/preferences")
	prefOff := env.postForm("/settings/preferences", url.Values{"csrf": {prefCSRF2}, "strict_nojs": {"0"}}, sid, nojsCookie)
	if prefOff.Code != http.StatusSeeOther {
		t.Fatalf("disable strict nojs = %d", prefOff.Code)
	}
	clearedNojs := findCookie(prefOff, srv.noJSCookieName())
	if clearedNojs == nil || clearedNojs.MaxAge >= 0 {
		t.Fatalf("expected hb_nojs cookie cleared, got %+v", clearedNojs)
	}
	for _, route := range []string{"/shelf", "/add", "/settings"} {
		rec := env.get(route, sid)
		assertZeroJSAndCSP(t, route+" (restored)", rec, true)
		if !strings.Contains(rec.Body.String(), allowedAppScriptTag) {
			t.Errorf("%s (restored): missing %s", route, allowedAppScriptTag)
		}
	}
	landingRestored := env.get("/")
	assertZeroJSAndCSP(t, "/ (restored)", landingRestored, true)
	if !strings.Contains(landingRestored.Body.String(), allowedAppScriptTag) {
		t.Errorf("/ (restored): missing %s", allowedAppScriptTag)
	}
}

func TestClientIPTrustProxy(t *testing.T) {
	reqWith := func(remoteAddr string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remoteAddr
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}

	untrusted := newTestEnv(t, Options{InsecureHTTP: true, TrustProxy: false}).srv
	if got := untrusted.clientIP(reqWith("127.0.0.1:8080", map[string]string{
		"CF-Connecting-IP": "198.51.100.7",
		"X-Forwarded-For":  "203.0.113.5",
	})); got != "127.0.0.1" {
		t.Fatalf("TrustProxy=false should ignore proxy headers, got %q", got)
	}

	trusted := newTestEnv(t, Options{InsecureHTTP: true, TrustProxy: true}).srv
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want    string
	}{
		{
			name:    "loopback ignores spoofable CF-Connecting-IP and uses rightmost public XFF",
			remote:  "127.0.0.1:1234",
			headers: map[string]string{"CF-Connecting-IP": "198.51.100.77", "X-Forwarded-For": "198.51.100.1, 203.0.113.9"},
			want:    "203.0.113.9",
		},
		{
			name:    "private proxy walks XFF right to left skipping private hops",
			remote:  "10.0.0.5:4321",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1, 203.0.113.2, 10.2.0.1, 127.0.0.1"},
			want:    "203.0.113.2",
		},
		{
			name:    "ipv4-mapped ipv6 loopback trusts XFF",
			remote:  "[::ffff:127.0.0.1]:9000",
			headers: map[string]string{"X-Forwarded-For": "spoof, 198.51.100.42, 192.168.1.1"},
			want:    "198.51.100.42",
		},
		{
			name:    "all private/loopback XFF returns leftmost valid",
			remote:  "127.0.0.1:9000",
			headers: map[string]string{"X-Forwarded-For": "192.168.1.10, 10.0.0.2, 127.0.0.1"},
			want:    "192.168.1.10",
		},
		{
			name:    "public remote addr ignores spoofed headers",
			remote:  "203.0.113.99:5555",
			headers: map[string]string{"CF-Connecting-IP": "198.51.100.7", "X-Forwarded-For": "198.51.100.8"},
			want:    "203.0.113.99",
		},
		{
			name:    "trusted proxy with no headers falls back to remote host",
			remote:  "172.16.0.10:3333",
			headers: nil,
			want:    "172.16.0.10",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trusted.clientIP(reqWith(tc.remote, tc.headers)); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}

	// Verify multiple X-Forwarded-For header fields are walked in wire order right-to-left.
	t.Run("multiple XFF header lines in wire order", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "127.0.0.1:8080"
		r.Header.Add("X-Forwarded-For", "198.51.100.1, 203.0.113.5")
		r.Header.Add("X-Forwarded-For", "10.0.0.2, 127.0.0.1")
		if got := trusted.clientIP(r); got != "203.0.113.5" {
			t.Fatalf("clientIP (multi-header) = %q, want %q", got, "203.0.113.5")
		}
		r2 := httptest.NewRequest(http.MethodGet, "/", nil)
		r2.RemoteAddr = "127.0.0.1:8080"
		r2.Header.Add("X-Forwarded-For", "198.51.100.1")
		r2.Header.Add("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
		if got := trusted.clientIP(r2); got != "203.0.113.9" {
			t.Fatalf("clientIP (multi-header public in second) = %q, want %q", got, "203.0.113.9")
		}
	})

	// Verify rate limiter actually separates clients behind trusted proxy.
	trusted.authLimit = newIPLimiter(0.001, 1, trusted.now)
	r1 := reqWith("127.0.0.1:8000", map[string]string{"X-Forwarded-For": "198.51.100.1"})
	r2 := reqWith("127.0.0.1:8000", map[string]string{"X-Forwarded-For": "198.51.100.2"})
	trusted.opts.DisableRateLimit = false
	if !trusted.allowRate(r1, true) || trusted.allowRate(r1, true) {
		t.Fatalf("expected client 1 to consume its own bucket")
	}
	if !trusted.allowRate(r2, true) {
		t.Fatalf("expected client 2 behind same proxy to have an independent bucket")
	}
}

func TestDisableLocalAuth(t *testing.T) {
	oauthClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case "github.com":
				return jsonResponse(200, map[string]any{"access_token": "gho_test"}), nil
			case "api.github.com":
				switch r.URL.Path {
				case "/user":
					return jsonResponse(200, map[string]any{"id": 999, "login": "oauth-only", "name": "OAuth Reader"}), nil
				case "/user/emails":
					return jsonResponse(200, []map[string]any{{"email": "oauth@example.com", "verified": true, "primary": true}}), nil
				}
			}
			return jsonResponse(404, map[string]any{}), nil
		}),
	}
	env := newTestEnv(t, Options{
		InsecureHTTP:     true,
		DisableLocalAuth: true,
		HTTPClient:       oauthClient,
		GitHub: OAuthConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-secret",
		},
	})

	// Local auth endpoints return 403.
	if rec := env.get("/register"); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /register = %d, want 403", rec.Code)
	}
	if rec := env.postAnonForm(t, "/register", url.Values{"handle": {"x"}, "email": {"x@example.com"}, "password": {"password123"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /register = %d, want 403", rec.Code)
	}
	if rec := env.postAnonForm(t, "/login", url.Values{"identifier": {"x"}, "password": {"password123"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /login = %d, want 403", rec.Code)
	}

	// Landing is a pure marketing page: hides /register CTA, nav "Create account", and OAuth forms.
	landing := env.get("/")
	if landing.Code != http.StatusOK {
		t.Fatalf("GET / = %d", landing.Code)
	}
	landingBody := landing.Body.String()
	if strings.Contains(landingBody, `href="/register"`) || strings.Contains(landingBody, "Start your shelf") || strings.Contains(landingBody, "Create account") {
		t.Fatalf("landing should hide register links when DisableLocalAuth is true")
	}
	if !strings.Contains(landingBody, `href="/login"`) {
		t.Fatalf("landing should keep Sign in link")
	}
	if strings.Contains(landingBody, `action="/auth/`) || strings.Contains(landingBody, `name="csrf"`) {
		t.Fatalf("landing should not render OAuth or CSRF forms")
	}

	// /login hides password form and register link, keeps OAuth button.
	loginPage := env.get("/login")
	if loginPage.Code != http.StatusOK {
		t.Fatalf("GET /login = %d", loginPage.Code)
	}
	loginBody := loginPage.Body.String()
	if strings.Contains(loginBody, `action="/login"`) || strings.Contains(loginBody, `href="/register"`) || strings.Contains(loginBody, `type="password"`) {
		t.Fatalf("/login should hide local password form and register link when DisableLocalAuth is true")
	}
	if !strings.Contains(loginBody, `action="/auth/github"`) {
		t.Fatalf("/login should show GitHub OAuth button")
	}

	// OAuth login still works.
	startRec := env.postAnonForm(t, "/auth/github", nil)
	if startRec.Code != http.StatusFound {
		t.Fatalf("POST /auth/github = %d, want 302", startRec.Code)
	}
	loc, _ := url.Parse(startRec.Header().Get("Location"))
	state := loc.Query().Get("state")
	oauthCookies := startRec.Result().Cookies()
	cbRec := env.get("/auth/github/callback?code=ok&state="+url.QueryEscape(state), oauthCookies...)
	if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/shelf" {
		t.Fatalf("OAuth callback = %d (%q)", cbRec.Code, cbRec.Header().Get("Location"))
	}
	sid := findCookie(cbRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("expected session cookie after OAuth login")
	}

	// Settings hides Change Password form and POST /settings/password returns 403.
	settingsBody := env.get("/settings", sid).Body.String()
	if strings.Contains(settingsBody, `action="/settings/password"`) || !strings.Contains(settingsBody, "Local password management is disabled.") {
		t.Fatalf("settings should hide password form and show disabled note")
	}
	pwRec := env.postForm("/settings/password", url.Values{
		"old_password": {"password123"}, "new_password": {"newpassword123"},
	}, sid)
	if pwRec.Code != http.StatusForbidden {
		t.Fatalf("POST /settings/password = %d, want 403", pwRec.Code)
	}

	// Enroll TOTP on the OAuth user and verify /auth/totp challenge still works.
	_, user, ok := env.srv.svc.AuthenticateSession(sid.Value)
	if ok != nil {
		t.Fatalf("AuthenticateSession: %v", ok)
	}
	secret := []byte("01234567890123456789")
	if err := env.svc.EnableTOTP(user.ID, secret, service.TOTPCode(secret, env.now)); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(60 * time.Second)
	startRec2 := env.postAnonForm(t, "/auth/github", nil)
	loc2, _ := url.Parse(startRec2.Header().Get("Location"))
	cbRec2 := env.get("/auth/github/callback?code=ok&state="+url.QueryEscape(loc2.Query().Get("state")), startRec2.Result().Cookies()...)
	if cbRec2.Code != http.StatusSeeOther || !strings.HasPrefix(cbRec2.Header().Get("Location"), "/login?totp_challenge=") {
		t.Fatalf("OAuth 2FA callback = %d (%q)", cbRec2.Code, cbRec2.Header().Get("Location"))
	}
	chalRec := env.get(cbRec2.Header().Get("Location"))
	chalBody := chalRec.Body.String()
	if !strings.Contains(chalBody, `action="/auth/totp"`) {
		t.Fatalf("expected TOTP challenge form on /login even when DisableLocalAuth is true")
	}
	reChal := regexp.MustCompile(`name="totp_challenge"\s+value="([^"]+)"`)
	cm := reChal.FindStringSubmatch(chalBody)
	if len(cm) != 2 {
		t.Fatalf("missing totp_challenge hidden field")
	}
	totpCSRF := extractCSRFForAction(t, chalBody, "/auth/totp")
	anonCookie := findCookie(chalRec, env.srv.anonCSRFCookieName())
	totpRec := env.postForm("/auth/totp", url.Values{
		"csrf":           {totpCSRF},
		"totp_challenge": {cm[1]},
		"totp":           {service.TOTPCode(secret, env.now)},
	}, anonCookie)
	if totpRec.Code != http.StatusSeeOther || totpRec.Header().Get("Location") != "/shelf" {
		t.Fatalf("POST /auth/totp = %d (%q)", totpRec.Code, totpRec.Header().Get("Location"))
	}

	// MCP Bearer token still works when DisableLocalAuth is true.
	rawTok, _, err := env.svc.CreateAccessToken(user.ID, "mcp", model.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	mcpRec := env.do(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), "application/json", nil, map[string]string{
		"Authorization": "Bearer " + rawTok,
	})
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("MCP request = %d body=%s", mcpRec.Code, mcpRec.Body.String())
	}

	// Logout still works.
	logoutCSRF := extractCSRFForAction(t, env.get("/settings", sid).Body.String(), "/logout")
	logoutRec := env.postForm("/logout", url.Values{"csrf": {logoutCSRF}}, sid)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/" {
		t.Fatalf("POST /logout = %d (%q)", logoutRec.Code, logoutRec.Header().Get("Location"))
	}
}

func TestImportQueueLifecycleGuardsAndRecovery(t *testing.T) {
	gate := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate) }) }
	defer releaseGate()

	dir := t.TempDir()
	importDir := filepath.Join(dir, "imports")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})

	var inRemote atomic.Int32
	var maxRemote atomic.Int32
	olClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := inRemote.Add(1)
			for {
				prev := maxRemote.Load()
				if n <= prev || maxRemote.CompareAndSwap(prev, n) {
					break
				}
			}
			<-gate
			inRemote.Add(-1)
			return jsonResponse(404, map[string]any{}), nil
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:           filepath.Join(dir, "covers"),
		OpenLibraryBaseURL: "http://ol.test",
		CoversBaseURL:      "http://covers.test",
		HTTPClient:         olClient,
		RemoteRatePerSec:   100,
		SearchTimeout:      5 * time.Second,
		Now:                func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		ImportDir:        importDir,
		ImportWorkers:    2,
		ImportQueueSize:  8,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}
	// Seed users and sessions.
	users := make([]model.User, 4)
	cookies := make([]*http.Cookie, 4)
	for i := range 4 {
		u, err := svc.RegisterLocal(service.RegisterInput{
			Handle: fmt.Sprintf("q%d", i), Email: fmt.Sprintf("q%d@example.com", i), Password: "password123",
		})
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := svc.CreateSession(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		users[i] = u
		cookies[i] = &http.Cookie{Name: srv.sessionCookieName(), Value: tok}
	}

	upload := func(c *http.Cookie, csvBody string) *httptest.ResponseRecorder {
		csrf := extractCSRFForAction(t, env.get("/import", c).Body.String(), "/import")
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		_ = mw.WriteField("csrf", csrf)
		fw, _ := mw.CreateFormFile("file", "export.csv")
		_, _ = fw.Write([]byte(csvBody))
		_ = mw.Close()
		return env.do(http.MethodPost, "/import", &mp, mw.FormDataContentType(), []*http.Cookie{c}, map[string]string{
			"Sec-Fetch-Site": "same-origin",
		})
	}

	// 1. Invalid CSV rejected immediately without queuing.
	badRec := upload(cookies[0], "NotA,Valid,Header\n1,2,3\n")
	if badRec.Code != http.StatusSeeOther || badRec.Header().Get("Location") != "/import" {
		t.Fatalf("bad CSV = %d (%q), want 303 /import", badRec.Code, badRec.Header().Get("Location"))
	}
	var u0Jobs int
	_ = st.ViewLibrary(users[0].ID, func(v store.LibraryView) error {
		v.ImportJobs(func(model.ImportJob) bool { u0Jobs++; return true })
		return nil
	})
	if u0Jobs != 0 {
		t.Fatalf("bad CSV should not create a job, got %d", u0Jobs)
	}

	// 2. Queue 4 users simultaneously through 2-worker pool; verify all 4 complete cleanly
	// with zero outbound HTTP calls and clean up their staged CSV files.
	csvFor := func(i int) string {
		return fmt.Sprintf("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Blocked Book %d,Author Name %d,,,4,Paperback,read\n", i, i)
	}
	locs := make([]string, 4)
	for i := range 4 {
		rec := upload(cookies[i], csvFor(i))
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/import/") {
			t.Fatalf("user %d import = %d (%q)", i, rec.Code, rec.Header().Get("Location"))
		}
		locs[i] = rec.Header().Get("Location")
	}

	releaseGate()
	for i := range 4 {
		jobID := uint32(i + 1)
		j := waitForImportJob(t, st, users[i].ID, jobID)
		if j.Status != model.ImportNeedsReview {
			t.Fatalf("job %d status = %v, want NeedsReview", jobID, j.Status)
		}
		if _, err := os.Stat(filepath.Join(importDir, fmt.Sprintf("job-%d.csv", jobID))); !os.IsNotExist(err) {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if _, err = os.Stat(filepath.Join(importDir, fmt.Sprintf("job-%d.csv", jobID))); os.IsNotExist(err) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !os.IsNotExist(err) {
				t.Fatalf("expected staged job-%d.csv to be deleted, stat err=%v", jobID, err)
			}
		}
	}
	if inRemote.Load() != 0 || maxRemote.Load() != 0 {
		t.Fatalf("CSV import must perform 0 remote HTTP calls, got inRemote=%d maxRemote=%d", inRemote.Load(), maxRemote.Load())
	}

	// 3 & 4. Per-user single-active-import guard and running/queued detail pages
	// (<meta http-equiv="refresh" content="2">, skip ImportRows, hide rematch button).
	activeRunJob, err := st.PutImportJob(users[0].ID, model.ImportJob{
		UserID: users[0].ID, Source: model.ImportGoodreadsCSV, Status: model.ImportRunning, TotalRows: 1, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(users[0].ID, model.ImportRow{
		UserID: users[0].ID, JobID: activeRunJob.ID, RowIndex: 99, Status: model.ImportRowUnmatched, RawTitle: "HiddenWhileRunning",
	}); err != nil {
		t.Fatal(err)
	}
	queuedJob, err := st.PutImportJob(users[3].ID, model.ImportJob{
		UserID: users[3].ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.imports.mu.Lock()
	srv.imports.userActive[users[0].ID] = activeRunJob.ID
	srv.imports.activeProgress[activeRunJob.ID] = importLiveState{Running: true, Total: 1}
	srv.imports.pendingOrder = append(srv.imports.pendingOrder, queuedJob.ID)
	srv.imports.mu.Unlock()

	activeRunLoc := fmt.Sprintf("/import/%d", activeRunJob.ID)
	queuedLoc := fmt.Sprintf("/import/%d", queuedJob.ID)
	dupRec := upload(cookies[0], csvFor(99))
	if dupRec.Code != http.StatusSeeOther || dupRec.Header().Get("Location") != activeRunLoc {
		t.Fatalf("duplicate user import = %d (%q), want 303 %s", dupRec.Code, dupRec.Header().Get("Location"), activeRunLoc)
	}
	runningHTML := env.get(activeRunLoc, cookies[0]).Body.String()
	queuedHTML := env.get(queuedLoc, cookies[3]).Body.String()
	if !strings.Contains(runningHTML, `<meta http-equiv="refresh" content="2">`) || !strings.Contains(runningHTML, "<progress") {
		t.Fatalf("running import page missing meta-refresh or progress bar:\n%s", runningHTML)
	}
	if strings.Contains(runningHTML, "HiddenWhileRunning") {
		t.Fatalf("running import detail should skip ImportRows while polling")
	}
	if !strings.Contains(queuedHTML, `<meta http-equiv="refresh" content="2">`) || !strings.Contains(queuedHTML, "Queued for import") {
		t.Fatalf("queued import page missing meta-refresh or queued notice:\n%s", queuedHTML)
	}

	srv.imports.mu.Lock()
	delete(srv.imports.userActive, users[0].ID)
	delete(srv.imports.activeProgress, activeRunJob.ID)
	srv.imports.pendingOrder = nil
	srv.imports.mu.Unlock()
	activeRunJob.Status = model.ImportCompleted
	if _, err := st.PutImportJob(users[0].ID, activeRunJob); err != nil {
		t.Fatal(err)
	}
	queuedJob.Status = model.ImportCompleted
	if _, err := st.PutImportJob(users[3].ID, queuedJob); err != nil {
		t.Fatal(err)
	}

	// 5. Completed detail page stops refreshing.
	afterHTML := env.get(locs[0], cookies[0]).Body.String()
	if strings.Contains(afterHTML, `http-equiv="refresh"`) {
		t.Fatalf("completed import should stop auto-refreshing")
	}

	// 6. Startup recovery: mark orphaned running + missing-CSV pending failed (with recounted rows); re-enqueue pending with staged CSV.
	orphRunning, err := st.PutImportJob(users[0].ID, model.ImportJob{
		UserID: users[0].ID, Source: model.ImportGoodreadsCSV, Status: model.ImportRunning, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	doneWork, err := st.PutWork(model.Work{Key: "work:recovery-done", Title: "Done Row", Authors: []string{"Author"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(users[0].ID, model.ImportRow{
		UserID: users[0].ID, JobID: orphRunning.ID, RowIndex: 1, Status: model.ImportRowMatched, RawTitle: "Done Row", ResolvedWorkID: doneWork.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(users[0].ID, model.ImportRow{
		UserID: users[0].ID, JobID: orphRunning.ID, RowIndex: 2, Status: model.ImportRowUnmatched, RawTitle: "Pending Row",
	}); err != nil {
		t.Fatal(err)
	}
	orphRunningCSV := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", orphRunning.ID))
	if err := os.WriteFile(orphRunningCSV, []byte("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphPending, err := st.PutImportJob(users[1].ID, model.ImportJob{
		UserID: users[1].ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	recoverJob, err := st.PutImportJob(users[2].ID, model.ImportJob{
		UserID: users[2].ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	recoverCSV := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", recoverJob.ID))
	if err := os.WriteFile(recoverCSV, []byte("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Recovered Book,Jane Doe,,,5,Hardcover,read\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv2, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		ImportDir:        importDir,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv2.Close)

	jRun := waitForImportJob(t, st, users[0].ID, orphRunning.ID)
	if jRun.Status != model.ImportFailed || jRun.ErrorText != restartInterruptedMsg || jRun.TotalRows != 2 || jRun.MatchedRows != 1 || jRun.NeedsReviewRows != 1 {
		t.Fatalf("orphaned running job = %+v, want Failed restart message with recounted rows (2 total, 1 matched, 1 review)", jRun)
	}
	jMiss := waitForImportJob(t, st, users[1].ID, orphPending.ID)
	if jMiss.Status != model.ImportFailed || jMiss.ErrorText != restartInterruptedMsg {
		t.Fatalf("missing-CSV pending job = %+v, want Failed restart message", jMiss)
	}
	jRec := waitForImportJob(t, st, users[2].ID, recoverJob.ID)
	if jRec.Status != model.ImportNeedsReview || jRec.TotalRows != 1 {
		t.Fatalf("recovered pending job = %+v, want NeedsReview with 1 row", jRec)
	}
	srv2.Close()
	if _, err := os.Stat(recoverCSV); !os.IsNotExist(err) {
		t.Fatalf("expected recovered CSV %s to be deleted, stat err=%v", recoverCSV, err)
	}

	// 7. Re-match live progress counts only unresolved rows (0 -> N), not existing matched totals.
	task := importTask{userID: users[0].ID, jobID: 99, rematch: true, unresolvedTotal: 2}
	srv.imports.markRunning(task)
	_, st0 := srv.imports.status(99)
	if st0.Processed != 0 || st0.Total != 2 {
		t.Fatalf("initial rematch progress = %+v, want 0/2", st0)
	}
	srv.imports.updateRematchProgress(99, 1, 2, catalog.ImportProgress{ImportJob: model.ImportJob{TotalRows: 100, MatchedRows: 99, NeedsReviewRows: 1}})
	_, st1 := srv.imports.status(99)
	if st1.Processed != 1 || st1.Total != 2 {
		t.Fatalf("mid rematch progress = %+v, want 1/2", st1)
	}
	srv.imports.clearTask(task)
}

func TestAddLiveISBNAndRemoteEditionForLocalWork(t *testing.T) {
	var remoteHits atomic.Int32
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			remoteHits.Add(1)
			switch r.URL.Path {
			case "/isbn/9780441172719.json", "/books/OL999M.json":
				return jsonResponse(http.StatusOK, map[string]any{
					"key":             "/books/OL999M",
					"title":           "Dune (Deluxe)",
					"works":           []map[string]any{{"key": "/works/OL1W"}},
					"isbn_13":         []string{"9780441172719"},
					"physical_format": "hardcover",
					"number_of_pages": 688,
				}), nil
			case "/works/OL1W.json":
				return jsonResponse(http.StatusOK, map[string]any{
					"key":     "/works/OL1W",
					"title":   "Dune",
					"authors": []map[string]any{{"name": "Frank Herbert"}},
				}), nil
			default:
				return jsonResponse(http.StatusNotFound, map[string]any{}), nil
			}
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:         filepath.Join(dir, "covers"),
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
		Now:              func() time.Time { return now },
	})
	t.Cleanup(func() { _ = cat.Close() })
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}

	if _, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.test", Password: "long password 123"}); err != nil {
		t.Fatal(err)
	}
	sid := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"reader"}, "password": {"long password 123"}}), srv.sessionCookieName())

	// Local work with an ISBN-10-only edition (0140449264 <-> 9780140449266).
	localWork, err := st.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune", Authors: []string{"Frank Herbert"}})
	if err != nil {
		t.Fatal(err)
	}
	localEd, err := st.PutEdition(model.Edition{WorkID: localWork.ID, Title: "Dune", ISBN10: "0140449264", Format: model.FormatPaperback})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Live /add search resolves ISBN-10 and equivalent ISBN-13 from L1 RAM with zero remote calls.
	for _, q := range []string{"0140449264", "978-0-140-44926-6"} {
		rec := env.do(http.MethodGet, "/add?q="+q+"&remote=1", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Dune") || remoteHits.Load() != 0 {
			t.Fatalf("live ISBN search %q: code=%d remoteHits=%d body=%s", q, rec.Code, remoteHits.Load(), rec.Body.String())
		}
	}

	// 2. Non-live /add?q=9780441172719&remote=1 finds a remote edition for existing localWork:
	// the form preserves work_id, work_key, edition_key, and isbn (not localEd.ID!).
	addPage := env.get("/add?q=9780441172719&remote=1", sid)
	if addPage.Code != http.StatusOK {
		t.Fatalf("GET /add remote ISBN = %d", addPage.Code)
	}
	body := addPage.Body.String()
	if !strings.Contains(body, `name="edition_key" value="/books/OL999M"`) ||
		strings.Contains(body, fmt.Sprintf(`name="edition_id" value="%d"`, localEd.ID)) {
		t.Fatalf("remote edition form substituted local edition:\n%s", body)
	}
	csrf := extractCSRFForAction(t, body, "/add")

	// 3. POST /add creates a user-local EditionDelta for the new remote edition without mutating global L1.
	form := url.Values{
		"csrf":        {csrf},
		"work_id":     {fmt.Sprintf("%d", localWork.ID)},
		"work_key":    {"/works/OL1W"},
		"edition_key": {"/books/OL999M"},
		"isbn":        {"9780441172719"},
		"status":      {"tbr"},
	}
	post := env.postForm("/add", form, sid)
	if post.Code != http.StatusSeeOther || post.Header().Get("Location") != fmt.Sprintf("/book/%d", localWork.ID) {
		t.Fatalf("POST /add = %d (%q)", post.Code, post.Header().Get("Location"))
	}
	if globalEds := st.ListEditions(localWork.ID); len(globalEds) != 1 {
		t.Fatalf("POST /add mutated global L1 editions: got %d, want 1", len(globalEds))
	}
	_, readerUser, err := svc.AuthenticateSession(sid.Value)
	if err != nil {
		t.Fatal(err)
	}
	eds := st.ListEditionsForUser(localWork.ID, readerUser.ID)
	if len(eds) != 2 {
		t.Fatalf("expected 2 editions visible to owner after user-local delta creation, got %d: %+v", len(eds), eds)
	}
	var materialized bool
	for _, ed := range eds {
		if ed.OpenLibraryKey == "/books/OL999M" && ed.ISBN13 == "9780441172719" && ed.OwnerUserID == readerUser.ID && ed.Flags == model.EditionFlagDelta {
			materialized = true
		}
	}
	if !materialized {
		t.Fatalf("remote edition /books/OL999M was not saved as user-local delta: %+v", eds)
	}
}

func TestBookDetailOverlaysL2WorkMetaWithoutWALWrites(t *testing.T) {
	dir := t.TempDir()
	archPath := filepath.Join(dir, "ol-archive.bin")
	if _, err := olarchive.Build(archPath, []olarchive.WorkRecord{
		{
			OLWorkNum:      777,
			Title:          "Hyperion",
			Subtitle:       "The Shrike's Song",
			Authors:        []string{"Dan Simmons"},
			Description:    "Seven pilgrims journey to the Time Tombs.",
			SeriesName:     "Hyperion Cantos",
			SeriesPosition: "1",
			Subjects:       []string{"Science fiction", "Pilgrims"},
		},
	}, olarchive.WriterOptions{}); err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}
	arch, err := olarchive.Open(archPath)
	if err != nil {
		t.Fatalf("olarchive.Open: %v", err)
	}
	t.Cleanup(func() { _ = arch.Close() })

	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		OLArchive:     arch,
		Now:           func() time.Time { return now },
	})
	mcpSrv := mcp.New(svc, cat)
	srv, err := New(st, svc, cat, mcpSrv, Options{
		InsecureHTTP:     true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("new web server: %v", err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, mcpSrv: mcpSrv, srv: srv}

	if _, err := svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.com", Password: "strong password 123"}); err != nil {
		t.Fatalf("register local: %v", err)
	}
	sid := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice"}, "password": {"strong password 123"}}), srv.sessionCookieName())
	work, err := st.PutWork(model.Work{Key: "/works/OL777W", Title: "Hyperion", Authors: []string{"Dan Simmons"}})
	if err != nil {
		t.Fatalf("put work: %v", err)
	}
	lsnBefore := st.LSN()

	rec := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /book/%d = %d", work.ID, rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"The Shrike&#39;s Song", "Seven pilgrims journey to the Time Tombs.", "Hyperion Cantos #1"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected /book/%d to contain %q from L2 overlay, got:\n%s", work.ID, want, body)
		}
	}
	if st.LSN() != lsnBefore {
		t.Fatalf("GET /book/%d advanced WAL LSN from %d to %d", work.ID, lsnBefore, st.LSN())
	}
	if meta, ok := st.GetWorkMeta(work.ID); ok && (meta.Description != "" || meta.Subtitle != "" || meta.SeriesName != "") {
		t.Fatalf("GET /book/%d mutated L1 WorkMeta: %+v", work.ID, meta)
	}
}

func TestImportDetailLookupRefinement(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{Now: func() time.Time { return now }})

	var mu sync.Mutex
	var reqPaths []string
	var searchQueries []url.Values
	olClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			reqPaths = append(reqPaths, r.URL.Path)
			mu.Unlock()
			if r.URL.Path != "/search.json" {
				return jsonResponse(http.StatusNotFound, map[string]any{}), nil
			}
			mu.Lock()
			searchQueries = append(searchQueries, r.URL.Query())
			mu.Unlock()
			q := r.URL.Query().Get("q")
			switch q {
			case "Blood Royal Jeffrey Farnol", "Blood Royal":
				return jsonResponse(http.StatusOK, map[string]any{
					"docs": []map[string]any{
						{"key": "OL901W", "title": "Blood Royal", "author_name": []string{"Jeffrey Farnol"}, "first_publish_year": 1922, "edition_key": []string{"OL901M"}, "edition_count": 2},
					},
				}), nil
			default:
				return jsonResponse(http.StatusOK, map[string]any{"docs": []any{}}), nil
			}
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:         filepath.Join(dir, "covers"),
		HTTPClient:       olClient,
		RemoteRatePerSec: 1000,
		Now:              func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		Now:              func() time.Time { return now },
		DisableRateLimit: true,
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(srv.Close)
	env := &testEnv{t: t, dir: dir, now: now, st: st, svc: svc, cat: cat, srv: srv}

	alice, err := svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice@example.test"}, "password": {"password123"}}), srv.sessionCookieName())
	nojsCookie := &http.Cookie{Name: srv.noJSCookieName(), Value: "1"}

	job, err := st.PutImportJob(alice.ID, model.ImportJob{
		UserID: alice.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawTitle := "Totally Obscure Placeholder Edition"
	if err := st.PutImportRow(alice.ID, model.ImportRow{
		UserID: alice.ID, JobID: job.ID, RowIndex: 1, Status: model.ImportRowUnmatched,
		RawTitle: rawTitle, RawAuthor: "Jeffrey Farnol", RawISBN: "9781234567897",
	}); err != nil {
		t.Fatal(err)
	}

	deadLink := fmt.Sprintf(`href="/import/%d?lookup=1#row-1"`, job.ID)
	formAction := fmt.Sprintf(`action="/import/%d#row-1"`, job.ID)

	// 1. Before lookup: shows "Find on Open Library" link and makes no remote call.
	initial := env.get(fmt.Sprintf("/import/%d", job.ID), aliceCookie, nojsCookie)
	if initial.Code != http.StatusOK {
		t.Fatalf("initial GET = %d", initial.Code)
	}
	assertStrictZeroJSAndCSP(t, "/import/detail initial", initial, true)
	if !strings.Contains(initial.Body.String(), "Find on Open Library") || !strings.Contains(initial.Body.String(), deadLink) {
		t.Fatalf("expected initial Find on Open Library link before lookup")
	}
	mu.Lock()
	if len(searchQueries) != 0 {
		t.Fatalf("expected 0 Open Library calls before lookup, got %d", len(searchQueries))
	}
	mu.Unlock()

	// 2. After initial lookup: dead same-URL <a> link is replaced by an editable GET form.
	firstLookup := env.get(fmt.Sprintf("/import/%d?lookup=1", job.ID), aliceCookie, nojsCookie)
	if firstLookup.Code != http.StatusOK {
		t.Fatalf("first lookup GET = %d", firstLookup.Code)
	}
	assertStrictZeroJSAndCSP(t, "/import/detail lookup", firstLookup, true)
	firstBody := firstLookup.Body.String()
	if strings.Contains(firstBody, deadLink) {
		t.Fatalf("expected dead same-URL link %s to be replaced after lookup", deadLink)
	}
	for _, want := range []string{
		`method="get"`,
		formAction,
		`<input type="hidden" name="lookup" value="1">`,
		fmt.Sprintf(`<input type="search" name="q" value="%s"`, html.EscapeString(rawTitle)),
		`Search again`,
		`No Open Library matches found.`,
	} {
		if !strings.Contains(firstBody, want) {
			t.Errorf("first lookup body missing %q", want)
		}
	}
	var sawISBN bool
	mu.Lock()
	for _, p := range reqPaths {
		if p == "/isbn/9781234567897.json" {
			sawISBN = true
		}
	}
	mu.Unlock()
	if !sawISBN {
		t.Errorf("expected initial lookup to request /isbn/9781234567897.json, got paths %v", reqPaths)
	}

	// 3. Refined query overrides raw title and clears ISBN; returns Zero-JS / strict CSP HTML.
	mu.Lock()
	reqPaths = nil
	searchQueries = nil
	mu.Unlock()
	refined := env.get(fmt.Sprintf("/import/%d?lookup=1&q=%s", job.ID, url.QueryEscape("  Blood Royal  ")), aliceCookie, nojsCookie)
	if refined.Code != http.StatusOK {
		t.Fatalf("refined lookup GET = %d", refined.Code)
	}
	assertStrictZeroJSAndCSP(t, "/import/detail refined lookup", refined, true)
	refinedBody := refined.Body.String()
	if strings.Contains(refinedBody, deadLink) {
		t.Fatalf("expected dead same-URL link %s to remain absent after refined lookup", deadLink)
	}
	for _, want := range []string{
		formAction,
		`<input type="search" name="q" value="Blood Royal"`,
		`name="work_key" value="/works/OL901W"`,
		`Jeffrey Farnol`,
		`Pick this book`,
	} {
		if !strings.Contains(refinedBody, want) {
			t.Errorf("refined lookup body missing %q", want)
		}
	}
	mu.Lock()
	for _, p := range reqPaths {
		if strings.HasPrefix(p, "/isbn/") {
			t.Errorf("expected no /isbn/ request when user overrides q, got %q", p)
		}
	}
	if len(searchQueries) == 0 {
		t.Fatalf("expected Open Library search call for refined query")
	}
	for _, q := range searchQueries {
		if q.Get("isbn") != "" || strings.Contains(q.Get("q"), "9781234567897") {
			t.Errorf("expected no isbn search when user overrides q, got %v", q)
		}
		if gotQ := q.Get("q"); gotQ != "Blood Royal Jeffrey Farnol" && gotQ != "Blood Royal" {
			t.Errorf("expected refined override query for %q, got %q (raw=%v)", "Blood Royal", gotQ, q)
		}
	}
	mu.Unlock()

	// 4. Overlong q (> 200 bytes) is trimmed cleanly on a valid UTF-8 boundary.
	longQ := strings.Repeat("é", 120) // 240 UTF-8 bytes
	mu.Lock()
	searchQueries = nil
	mu.Unlock()
	longRec := env.get(fmt.Sprintf("/import/%d?lookup=1&q=%s", job.ID, url.QueryEscape(longQ)), aliceCookie, nojsCookie)
	if longRec.Code != http.StatusOK {
		t.Fatalf("long q lookup GET = %d", longRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/import/detail long q", longRec, true)
	mu.Lock()
	for _, p := range reqPaths {
		if strings.HasPrefix(p, "/isbn/") {
			t.Errorf("expected no /isbn/ request when user overrides q, got %q", p)
		}
	}
	if len(searchQueries) == 0 {
		t.Fatalf("expected Open Library search call for long q")
	}
	gotLong := strings.TrimSuffix(searchQueries[0].Get("q"), " Jeffrey Farnol")
	if gotLong == "" || len(gotLong) > maxImportLookupQueryBytes || !utf8.ValidString(gotLong) {
		t.Errorf("expected truncated valid UTF-8 query <= %d bytes, got len=%d valid=%v", maxImportLookupQueryBytes, len(gotLong), utf8.ValidString(gotLong))
	}
	mu.Unlock()
	if !strings.Contains(longRec.Body.String(), fmt.Sprintf(`value="%s"`, gotLong)) {
		t.Errorf("expected form input to reflect truncated query")
	}
}
