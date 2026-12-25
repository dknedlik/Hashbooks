package web

import (
	"bytes"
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
	"fmt"
	"html"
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
	"sync/atomic"
	"testing"
	"time"

	"pagezero/internal/catalog"
	"pagezero/internal/mcp"
	"pagezero/internal/model"
	"pagezero/internal/service"
	"pagezero/internal/store"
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
	env.mcpSrv = mcp.New(env.svc, env.cat)
	if opts.Now == nil {
		opts.Now = func() time.Time { return env.now }
	}
	opts.DisableRateLimit = true
	srv, err := New(st, env.svc, env.cat, env.mcpSrv, opts)
	if err != nil {
		t.Fatalf("new web server: %v", err)
	}
	env.srv = srv
	return env
}

func (e *testEnv) do(method, target string, body io.Reader, contentType string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	req.Host = "pagezero.test"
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

func assertZeroJSAndCSP(t *testing.T, route string, rec *httptest.ResponseRecorder, isHTML bool) {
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
		Key:         "work:dune",
		Title:       "Dune",
		Authors:     []string{"Frank Herbert"},
		Year:        1965,
		Moods:       model.MoodAdventurous | model.MoodAtmospheric,
		GenreThemes: model.GenreSciFi,
		Pace:        model.PaceMedium,
		Focus:       model.FocusPlot,
		MedianPages: 412,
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
	for _, path := range []string{"/static/app.css", "/static/icon.svg", "/manifest.webmanifest"} {
		rec := env.get(path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d", path, rec.Code)
		}
		assertZeroJSAndCSP(t, path, rec, false)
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
		"/shelf?status=reading&mood=dark&sort=title_asc",
		fmt.Sprintf("/book/%d", work.ID),
		"/add",
		"/add?q=dune",
		"/import",
		"/stats",
		"/stats?year=2026&format=paperback",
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

	// MCP route preserves Bearer auth & CSP.
	mcpRec := env.do(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "application/json", nil, nil)
	if mcpRec.Code != http.StatusUnauthorized {
		t.Errorf("unauth /mcp: expected 401, got %d", mcpRec.Code)
	}
	assertZeroJSAndCSP(t, "/mcp", mcpRec, false)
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
		map[string]string{"Origin": "https://pagezero.test"},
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

	// 6. Chunked streaming CSV Import + Review Queue resolve.
	importHTML := env.get("/import", sid).Body.String()
	impCSRF := extractCSRFForAction(t, importHTML, "/import")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("csrf", impCSRF)
	fw, _ := mw.CreateFormFile("file", "goodreads.csv")
	_, _ = fw.Write([]byte("Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n" +
		"1,The Dispossessed,Ursula K. Le Guin,,,5,Paperback,read\n" +
		"2,Mystery Novel Unknown,Jane Doe,,,4,Hardcover,to-read\n"))
	_ = mw.Close()

	impRec := env.do(http.MethodPost, "/import", &mp, mw.FormDataContentType(), []*http.Cookie{sid}, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if impRec.Code != http.StatusOK {
		t.Fatalf("import stream: expected 200, got %d", impRec.Code)
	}
	assertZeroJSAndCSP(t, "/import-stream", impRec, true)
	impBody := impRec.Body.String()
	if !strings.Contains(impBody, "Row 1") || !strings.Contains(impBody, "Row 2") || !strings.Contains(impBody, "/import/1") {
		t.Fatalf("expected streaming progress rows & link in import response: %s", impBody)
	}

	detailRec := env.get("/import/1", sid)
	if detailRec.Code != http.StatusOK || !strings.Contains(detailRec.Body.String(), "Mystery Novel Unknown") {
		t.Fatalf("expected unmatched row in /import/1: %d", detailRec.Code)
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
	newTokCookie := findCookie(tokRec, "pz_newtok")
	if newTokCookie == nil {
		t.Fatal("expected one-time token flash cookie")
	}
	firstSettings := env.get("/settings", sid, newTokCookie)
	reTok := regexp.MustCompile(`(pz_[A-Za-z0-9_-]+)`)
	m := reTok.FindStringSubmatch(firstSettings.Body.String())
	if len(m) != 2 {
		t.Fatalf("expected raw pz_... token shown once on /settings")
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
					"iss": "https://appleid.apple.com", "aud": "org.pagezero.web", "sub": sub,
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
			ClientID: "org.pagezero.web", TeamID: "TEAM123", KeyID: "KEY123", PrivateKeyPEM: ecPEM,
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
	for _, want := range []string{"script-src 'none'", "img-src 'self'", "form-action 'self' https://mock.google https://mock.github https://mock.apple"} {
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
		"otpauth://totp/PZ:a@b.co?secret=JBSWY3DPEHPK3PXP",
		"otpauth://totp/PageZero:reader@example.com?issuer=PageZero&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		"otpauth://totp/PageZero:very-long-account-name@subdomain.example.org?issuer=PageZero&secret=ABCDEFGHIJKLMNOPQRSTUVWXYZ234567&algorithm=SHA1&digits=6&period=30",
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
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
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

	// Owner rematch resolves Shōgun and leaves Rare Title needing review.
	rematchRec := env.postForm(rematchAction, url.Values{"csrf": {rematchCSRF}}, aliceCookie)
	if rematchRec.Code != http.StatusSeeOther || rematchRec.Header().Get("Location") != detailURL {
		t.Fatalf("POST %s = %d (%s)", rematchAction, rematchRec.Code, rematchRec.Header().Get("Location"))
	}
	flashCookies := rematchRec.Result().Cookies()
	afterRematch := env.get(detailURL, append([]*http.Cookie{aliceCookie}, flashCookies...)...)
	assertZeroJSAndCSP(t, detailURL, afterRematch, true)
	if !strings.Contains(afterRematch.Body.String(), "Re-matched 1 books; 1 still need review.") {
		t.Fatalf("missing rematch flash message in %s", afterRematch.Body.String())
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

	// Cover handler: transient error serves non-cached SVG fallback; normal miss serves max-age=300 SVG.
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
	if missRec.Code != http.StatusOK || missRec.Header().Get("Cache-Control") != "public, max-age=300" || !strings.Contains(missRec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("normal fallback cover = %d, CC=%q, CT=%q", missRec.Code, missRec.Header().Get("Cache-Control"), missRec.Header().Get("Content-Type"))
	}
}
