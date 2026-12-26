package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func gunzipBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Header().Get("Content-Encoding") != "gzip" {
		return rec.Body.String()
	}
	gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gr.Close() }()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return string(out)
}

func TestStaticLandingPage(t *testing.T) {
	env := newTestEnv(t, Options{
		InsecureHTTP: false,
		GitHub: OAuthConfig{
			ClientID:     "gh-id",
			ClientSecret: "gh-secret",
			AuthURL:      "https://mock.github/auth",
			TokenURL:     "https://mock.github/token",
		},
	})

	// 1. Anonymous identity GET /
	rawRec := env.get("/")
	if rawRec.Code != http.StatusOK {
		t.Fatalf("GET / identity = %d, want 200", rawRec.Code)
	}
	if len(rawRec.Result().Cookies()) != 0 {
		t.Fatalf("GET / must not set cookies, got %+v", rawRec.Result().Cookies())
	}
	if ce := rawRec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("GET / identity Content-Encoding = %q, want empty", ce)
	}
	rawBody := rawRec.Body.String()
	if cl, err := strconv.Atoi(rawRec.Header().Get("Content-Length")); err != nil || cl != len(rawBody) {
		t.Fatalf("GET / identity Content-Length = %q, body len = %d", rawRec.Header().Get("Content-Length"), len(rawBody))
	}
	if !strings.Contains(rawBody, `href="/login"`) || !strings.Contains(rawBody, `href="/register"`) {
		t.Fatalf("GET / missing /login or /register links")
	}
	if strings.Contains(rawBody, `action="/auth/`) || strings.Contains(rawBody, `name="csrf"`) {
		t.Fatalf("GET / must not contain OAuth or CSRF forms")
	}
	if vary := rawRec.Header().Get("Vary"); !strings.Contains(vary, "Cookie") || !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("GET / Vary = %q, want Cookie and Accept-Encoding", vary)
	}
	assertZeroJSAndCSP(t, "/ (identity)", rawRec, true)
	etagRaw := rawRec.Header().Get("ETag")
	if etagRaw == "" || strings.HasPrefix(etagRaw, "W/") {
		t.Fatalf("GET / identity expected strong ETag, got %q", etagRaw)
	}

	// OAuth button lives on /login.
	loginBody := env.get("/login").Body.String()
	if !strings.Contains(loginBody, `action="/auth/github"`) {
		t.Fatalf("GET /login missing GitHub OAuth form")
	}

	// 2. Anonymous gzipped GET /
	gzRec := env.do(http.MethodGet, "/", nil, "", nil, map[string]string{"Accept-Encoding": "gzip"})
	if gzRec.Code != http.StatusOK {
		t.Fatalf("GET / gzip = %d, want 200", gzRec.Code)
	}
	if len(gzRec.Result().Cookies()) != 0 {
		t.Fatalf("GET / gzip must not set cookies, got %+v", gzRec.Result().Cookies())
	}
	if ce := gzRec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("GET / gzip Content-Encoding = %q, want gzip", ce)
	}
	if cl, err := strconv.Atoi(gzRec.Header().Get("Content-Length")); err != nil || cl != gzRec.Body.Len() {
		t.Fatalf("GET / gzip Content-Length = %q, body len = %d", gzRec.Header().Get("Content-Length"), gzRec.Body.Len())
	}
	etagGz := gzRec.Header().Get("ETag")
	if etagGz == "" || strings.HasPrefix(etagGz, "W/") || etagGz == etagRaw {
		t.Fatalf("GET / gzip expected distinct strong ETag, raw=%q gz=%q", etagRaw, etagGz)
	}
	if got := gunzipBody(t, gzRec); got != rawBody {
		t.Fatalf("gunzipped GET / does not match identity body (raw=%d, gunzipped=%d)", len(rawBody), len(got))
	}

	// 3. Conditional GET -> 304 Not Modified for both representations.
	notModRaw := env.do(http.MethodGet, "/", nil, "", nil, map[string]string{"If-None-Match": etagRaw})
	if notModRaw.Code != http.StatusNotModified || notModRaw.Body.Len() != 0 {
		t.Fatalf("If-None-Match raw: code=%d len=%d, want 304 empty", notModRaw.Code, notModRaw.Body.Len())
	}
	notModGz := env.do(http.MethodGet, "/", nil, "", nil, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etagGz})
	if notModGz.Code != http.StatusNotModified || notModGz.Body.Len() != 0 {
		t.Fatalf("If-None-Match gz: code=%d len=%d, want 304 empty", notModGz.Code, notModGz.Body.Len())
	}
	// Mismatched representation ETag must return 200.
	mismatchRec := env.do(http.MethodGet, "/", nil, "", nil, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etagRaw})
	if mismatchRec.Code != http.StatusOK || mismatchRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("mismatched representation ETag: code=%d ce=%q, want 200 gzip", mismatchRec.Code, mismatchRec.Header().Get("Content-Encoding"))
	}

	// 4. HEAD / sends identity Content-Length with NO Content-Encoding and empty body.
	headRec := env.do(http.MethodHead, "/", nil, "", nil, map[string]string{"Accept-Encoding": "gzip"})
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD / = %d, want 200", headRec.Code)
	}
	if headRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD / must not set Content-Encoding, got %q", headRec.Header().Get("Content-Encoding"))
	}
	if cl, err := strconv.Atoi(headRec.Header().Get("Content-Length")); err != nil || cl != len(rawBody) {
		t.Fatalf("HEAD / Content-Length = %q, want %d", headRec.Header().Get("Content-Length"), len(rawBody))
	}
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD / body len = %d, want 0", headRec.Body.Len())
	}

	// 5. StrictZeroJS=1 variant omits <script> and sets CSP script-src 'none'.
	nojsCookie := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}
	strictRec := env.do(http.MethodGet, "/", nil, "", []*http.Cookie{nojsCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if strictRec.Code != http.StatusOK {
		t.Fatalf("GET / strict = %d, want 200", strictRec.Code)
	}
	if len(strictRec.Result().Cookies()) != 0 {
		t.Fatalf("GET / strict must not set cookies, got %+v", strictRec.Result().Cookies())
	}
	strictBody := gunzipBody(t, strictRec)
	strictCheck := httptest.NewRecorder()
	for k, vs := range strictRec.Header() {
		strictCheck.Header()[k] = vs
	}
	strictCheck.Body.WriteString(strictBody)
	assertStrictZeroJSAndCSP(t, "/ (strict gunzipped)", strictCheck, true)
	if strictRec.Header().Get("ETag") == etagGz {
		t.Fatalf("strict and progressive landing ETags must differ")
	}

	// 6. Flash cookie triggers dynamic fallback and clears flash cookie.
	flashCookie := &http.Cookie{Name: env.srv.flashCookieName("msg"), Value: url.QueryEscape("Signed out safely.")}
	flashRec := env.do(http.MethodGet, "/", nil, "", []*http.Cookie{flashCookie}, map[string]string{"Accept-Encoding": "gzip"})
	if flashRec.Code != http.StatusOK {
		t.Fatalf("GET / with flash = %d, want 200", flashRec.Code)
	}
	flashBody := gunzipBody(t, flashRec)
	if !strings.Contains(flashBody, "Signed out safely.") {
		t.Fatalf("GET / with flash did not render flash message")
	}
	cleared := findCookie(flashRec, env.srv.flashCookieName("msg"))
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("GET / with flash did not clear flash cookie: %+v", cleared)
	}

	// 7. Logged-in GET / still redirects 303 -> /shelf.
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"landinguser"},
		"email":    {"landing@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}
	authRoot := env.get("/", sid)
	if authRoot.Code != http.StatusSeeOther || authRoot.Header().Get("Location") != "/shelf" {
		t.Fatalf("logged-in GET / = %d -> %q, want 303 -> /shelf", authRoot.Code, authRoot.Header().Get("Location"))
	}
}

func TestStaticAnon404And429(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{CoverDir: filepath.Join(dir, "covers"), DisableRemote: true, Now: func() time.Time { return now }})
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
		DisableRateLimit: false,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(srv.Close)

	do := func(method, target string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Host = "hashbooks.test"
		req.RemoteAddr = "198.51.100.77:5555"
		for _, c := range cookies {
			req.AddCookie(c)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Anonymous 404 identity & gzipped + strict Zero-JS + If-None-Match:* still 404.
	r404Raw := do(http.MethodGet, "/no-such-page", nil, map[string]string{"If-None-Match": "*"})
	if r404Raw.Code != http.StatusNotFound {
		t.Fatalf("anon 404 identity = %d, want 404", r404Raw.Code)
	}
	if len(r404Raw.Result().Cookies()) != 0 {
		t.Fatalf("anon 404 must not set cookies")
	}
	assertZeroJSAndCSP(t, "anon-404-raw", r404Raw, true)
	r404Gz := do(http.MethodGet, "/no-such-page", nil, map[string]string{"Accept-Encoding": "gzip"})
	if r404Gz.Code != http.StatusNotFound || r404Gz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("anon 404 gzip: code=%d ce=%q, want 404 gzip", r404Gz.Code, r404Gz.Header().Get("Content-Encoding"))
	}
	if got := gunzipBody(t, r404Gz); got != r404Raw.Body.String() {
		t.Fatalf("anon 404 gunzipped body mismatch")
	}
	nojs := &http.Cookie{Name: srv.noJSCookieName(), Value: "1"}
	r404Strict := do(http.MethodGet, "/no-such-page", []*http.Cookie{nojs}, map[string]string{"Accept-Encoding": "gzip"})
	if r404Strict.Code != http.StatusNotFound {
		t.Fatalf("anon 404 strict = %d, want 404", r404Strict.Code)
	}
	strictCheck := httptest.NewRecorder()
	for k, vs := range r404Strict.Header() {
		strictCheck.Header()[k] = vs
	}
	strictCheck.Body.WriteString(gunzipBody(t, r404Strict))
	assertStrictZeroJSAndCSP(t, "anon-404-strict", strictCheck, true)

	// HEAD 404 sends identity Content-Length and empty body.
	r404Head := do(http.MethodHead, "/no-such-page", nil, map[string]string{"Accept-Encoding": "gzip"})
	if r404Head.Code != http.StatusNotFound || r404Head.Header().Get("Content-Encoding") != "" || r404Head.Body.Len() != 0 {
		t.Fatalf("anon 404 HEAD: code=%d ce=%q len=%d", r404Head.Code, r404Head.Header().Get("Content-Encoding"), r404Head.Body.Len())
	}

	// Authenticated 404 keeps logged-in navbar.
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "navuser", Email: "nav@example.com", Password: "password1234"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := svc.CreateSession(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	sid := &http.Cookie{Name: srv.sessionCookieName(), Value: tok}
	auth404 := do(http.MethodGet, "/no-such-page", []*http.Cookie{sid}, nil)
	if auth404.Code != http.StatusNotFound || !strings.Contains(auth404.Body.String(), `action="/logout"`) {
		t.Fatalf("authenticated 404 should render logged-in navbar, code=%d", auth404.Code)
	}

	// Exhaust general limiter (burst 60) and verify static 429 path.
	var hit429 bool
	for range 100 {
		rec := do(http.MethodGet, "/no-such-page", nil, nil)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("failed to trigger 429 rate limit")
	}

	// Even with a session cookie present, 429 serves static anonymous body directly with Retry-After.
	r429Raw := do(http.MethodGet, "/shelf", []*http.Cookie{sid}, nil)
	if r429Raw.Code != http.StatusTooManyRequests {
		t.Fatalf("429 identity = %d, want 429", r429Raw.Code)
	}
	if r429Raw.Header().Get("Retry-After") == "" {
		t.Fatalf("429 missing Retry-After header")
	}
	if len(r429Raw.Result().Cookies()) != 0 {
		t.Fatalf("429 must not set cookies")
	}
	if strings.Contains(r429Raw.Body.String(), `action="/logout"`) {
		t.Fatalf("429 must bypass currentSession and serve static anonymous body")
	}
	assertZeroJSAndCSP(t, "anon-429-raw", r429Raw, true)

	r429Gz := do(http.MethodGet, "/shelf", nil, map[string]string{"Accept-Encoding": "gzip"})
	if r429Gz.Code != http.StatusTooManyRequests || r429Gz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("429 gzip: code=%d ce=%q, want 429 gzip", r429Gz.Code, r429Gz.Header().Get("Content-Encoding"))
	}
	if got := gunzipBody(t, r429Gz); got != r429Raw.Body.String() {
		t.Fatalf("429 gunzipped body mismatch")
	}

	r429Strict := do(http.MethodGet, "/shelf", []*http.Cookie{nojs}, map[string]string{"Accept-Encoding": "gzip"})
	if r429Strict.Code != http.StatusTooManyRequests {
		t.Fatalf("429 strict = %d, want 429", r429Strict.Code)
	}
	strict429Check := httptest.NewRecorder()
	for k, vs := range r429Strict.Header() {
		strict429Check.Header()[k] = vs
	}
	strict429Check.Body.WriteString(gunzipBody(t, r429Strict))
	assertStrictZeroJSAndCSP(t, "anon-429-strict", strict429Check, true)
}

func TestAnonCSRFHardening(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	cookieName := env.srv.anonCSRFCookieName()

	hostileValues := []string{
		"short",
		strings.Repeat("a", 65),
		strings.Repeat("a", 31) + "'",
		strings.Repeat("a", 30) + "<>",
		strings.Repeat("a", 30) + `&"`,
		`"><script>alert(1)</script>1234567890`,
		strings.Repeat("a", 20) + " " + strings.Repeat("b", 20),
		strings.Repeat("a", 31) + "+",
		strings.Repeat("a", 31) + "/",
		strings.Repeat("a", 31) + "=",
	}

	for _, path := range []string{"/login", "/register"} {
		for _, bad := range hostileValues {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "hashbooks.test"
			req.Header.Set("Cookie", cookieName+"="+bad)
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s with bad csrf cookie %q: got %d", path, bad, rec.Code)
			}
			minted := findCookie(rec, cookieName)
			if minted == nil {
				t.Fatalf("%s with bad csrf cookie %q: did not re-mint cookie", path, bad)
			}
			if !isValidAnonCSRF(minted.Value) {
				t.Fatalf("%s re-minted invalid csrf token %q", path, minted.Value)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `value="`+minted.Value+`"`) {
				t.Fatalf("%s did not embed re-minted csrf token in HTML", path)
			}
			for _, forbidden := range []string{"<script>alert(1)</script>", `"><script>`, bad} {
				if len(forbidden) >= 8 && strings.Contains(body, forbidden) {
					t.Fatalf("%s leaked hostile csrf payload %q in HTML", path, forbidden)
				}
			}
			// verifyAnonCSRF must also reject matching hostile cookie+form tokens.
			postReq := httptest.NewRequest(http.MethodPost, path, nil)
			postReq.Header.Set("Cookie", cookieName+"="+bad)
			if env.srv.verifyAnonCSRF(postReq, bad) {
				t.Fatalf("verifyAnonCSRF accepted hostile token %q", bad)
			}
		}
	}
}

func TestZeroJSGunzippedAllRoutes(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: false})
	work, err := env.st.PutWork(model.Work{
		Key:         "work:gz-test",
		Title:       "The Left Hand of Darkness",
		Authors:     []string{"Ursula K. Le Guin"},
		Year:        1969,
		GenreThemes: model.GenreSciFi,
		MedianPages: 304,
	})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:    work.ID,
		Title:     work.Title,
		Format:    model.FormatPaperback,
		PageCount: 304,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"gzuser"},
		"email":    {"gz@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}

	routes := []struct {
		path string
		auth bool
	}{
		{"/", false},
		{"/login", false},
		{"/shelf", true},
		{"/shelf?favorite_only=1&has_notes=1&has_quote=1&abridged=unabridged&dnf_kind=hard&contributor=Le+Guin&sort=title_desc", true},
		{"/shelf?show=removed", true},
		{fmt.Sprintf("/book/%d", work.ID), true},
		{"/stats", true},
		{"/stats?genre=sci-fi", true},
		{"/journal", true},
		{"/journal/2026", true},
		{"/journal/2026/1", true},
		{"/add", true},
	}

	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}
	for _, rt := range routes {
		var cookies []*http.Cookie
		if rt.auth {
			cookies = append(cookies, sid)
		}

		// Progressive Zero-JS (gunzipped)
		rec := env.do(http.MethodGet, rt.path, nil, "", cookies, map[string]string{"Accept-Encoding": "gzip"})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s (gz): got %d, want 200", rt.path, rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s (gz): expected Content-Encoding: gzip, got %q", rt.path, rec.Header().Get("Content-Encoding"))
		}
		check := httptest.NewRecorder()
		for k, vs := range rec.Header() {
			check.Header()[k] = vs
		}
		check.Body.WriteString(gunzipBody(t, rec))
		assertZeroJSAndCSP(t, rt.path+" (gz)", check, true)

		// Strict Zero-JS (gunzipped)
		strictCookies := append(append([]*http.Cookie(nil), cookies...), nojs)
		srec := env.do(http.MethodGet, rt.path, nil, "", strictCookies, map[string]string{"Accept-Encoding": "gzip"})
		if srec.Code != http.StatusOK {
			t.Fatalf("%s (strict gz): got %d, want 200", rt.path, srec.Code)
		}
		if srec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s (strict gz): expected Content-Encoding: gzip, got %q", rt.path, srec.Header().Get("Content-Encoding"))
		}
		scheck := httptest.NewRecorder()
		for k, vs := range srec.Header() {
			scheck.Header()[k] = vs
		}
		scheck.Body.WriteString(gunzipBody(t, srec))
		assertStrictZeroJSAndCSP(t, rt.path+" (strict gz)", scheck, true)
	}
}

func seedBench500WithCovers(b *testing.B) (*Server, *http.Cookie, string) {
	b.Helper()
	dir := b.TempDir()
	coverDir := filepath.Join(dir, "covers")
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})
	cat := catalog.New(st, svc, catalog.Options{CoverDir: coverDir, DisableRemote: true, Now: func() time.Time { return now }})

	user, err := svc.RegisterLocal(service.RegisterInput{
		Handle:      "coverbench",
		DisplayName: "Cover Bench",
		Email:       "coverbench@example.com",
		Password:    "benchpassword123",
	})
	if err != nil {
		b.Fatalf("register: %v", err)
	}

	var firstCoverURL string
	for i := range 500 {
		payload := fmt.Appendf(nil, "fake-jpeg-cover-%04d", i+1)
		digest := sha256.Sum256(payload)
		digestHex := hex.EncodeToString(digest[:])
		shardDir := filepath.Join(coverDir, digestHex[:2])
		if err := os.MkdirAll(shardDir, 0755); err != nil {
			b.Fatalf("mkdir cover shard: %v", err)
		}
		if err := os.WriteFile(filepath.Join(shardDir, digestHex+".jpg"), payload, 0644); err != nil {
			b.Fatalf("write cover file: %v", err)
		}
		if i == 0 {
			firstCoverURL = "/covers/" + digestHex + ".jpg"
		}
		work, err := st.PutWork(model.Work{
			Key:         fmt.Sprintf("coverbench:work:%d", i+1),
			Title:       fmt.Sprintf("Illustrated Volume %d", i+1),
			Authors:     []string{fmt.Sprintf("Author %d", (i%40)+1)},
			Year:        int16(1950 + (i % 76)),
			MedianPages: uint32(200 + (i % 300)),
		})
		if err != nil {
			b.Fatalf("put work: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:      work.ID,
			Title:       work.Title,
			Format:      model.FormatPaperback,
			PageCount:   work.MedianPages,
			CoverSHA256: digest,
		})
		if err != nil {
			b.Fatalf("put edition: %v", err)
		}
		if _, err := st.PutUserBook(user.ID, model.UserBook{
			UserID:    user.ID,
			WorkID:    work.ID,
			EditionID: ed.ID,
			Status:    model.StatusFinished,
			Rating:    model.Rating((i % 20) + 1),
			AddedAt:   now.AddDate(0, 0, -(i % 365)).Unix(),
			UpdatedAt: now.AddDate(0, 0, -(i % 30)).Unix(),
		}); err != nil {
			b.Fatalf("put user book: %v", err)
		}
	}

	// Refresh in-memory cover existence cache after writing fixtures directly to disk.
	cat.RefreshCoverCache()

	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		b.Fatalf("new server: %v", err)
	}
	b.Cleanup(srv.Close)

	rawTok, _, err := svc.CreateSession(user.ID)
	if err != nil {
		b.Fatalf("create session: %v", err)
	}
	return srv, &http.Cookie{Name: "sid", Value: rawTok, Path: "/"}, firstCoverURL
}

func BenchmarkSSRShelfCovers(b *testing.B) {
	srv, cookie, firstCoverURL := seedBench500WithCovers(b)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"48", "/shelf"},
		{"500", "/shelf?show=all"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			// Sanity check once that Opt 8 cache hit emits /covers/<hex>.jpg.
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = "hashbooks.test"
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("expected 200, got %d", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), firstCoverURL) {
				b.Fatalf("expected %q in %s response (Opt 8 HasCover hit)", firstCoverURL, tc.path)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				req.Host = "hashbooks.test"
				req.AddCookie(cookie)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("expected 200, got %d", rec.Code)
				}
			}
		})
	}
}

func TestShelfPaginationClampingAndAltEditionProgress(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"pager"},
		"email":    {"pager@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	// Empty library + out-of-range page must not error or re-query invalidly.
	emptyRec := env.get("/shelf?page=999", sid)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty /shelf?page=999 = %d, want 200", emptyRec.Code)
	}

	// Seed 55 books (> 48 default page size) and add an alternate-edition reading progress log.
	var firstWorkID, altEdID uint32
	for i := 1; i <= 55; i++ {
		w, err := env.st.PutWork(model.Work{
			Key:         fmt.Sprintf("page-w-%d", i),
			Title:       fmt.Sprintf("Paged Book %03d", i),
			Authors:     []string{"Author P"},
			Year:        2020,
			MedianPages: 300,
		})
		if err != nil {
			t.Fatal(err)
		}
		ed, err := env.st.PutEdition(model.Edition{
			WorkID:    w.ID,
			Title:     w.Title,
			Format:    model.FormatPaperback,
			PageCount: 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		status := model.StatusTBR
		if i == 55 {
			status = model.StatusReading
			firstWorkID = w.ID
			alt, err := env.st.PutEdition(model.Edition{
				WorkID:    w.ID,
				Title:     w.Title + " (Large Print)",
				Format:    model.FormatHardcover,
				PageCount: 400,
			})
			if err != nil {
				t.Fatal(err)
			}
			altEdID = alt.ID
		}
		if _, err := env.svc.AddBook(1, service.AddBookInput{
			WorkID:    w.ID,
			EditionID: ed.ID,
			Status:    status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Log page 100 on the 400-page alternate edition -> 25% (not 50% of 200).
	if _, err := env.svc.LogProgress(1, firstWorkID, service.LogProgressInput{
		Unit:      model.UnitPages,
		Value:     100,
		EditionID: altEdID,
		LoggedAt:  env.now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// Out-of-range ?page=999 must clamp cleanly to page 2 (7 books) and show alternate edition progress (25%).
	clampRec := env.get("/shelf?page=999", sid)
	if clampRec.Code != http.StatusOK {
		t.Fatalf("/shelf?page=999 = %d, want 200", clampRec.Code)
	}
	clampBody := clampRec.Body.String()
	if !strings.Contains(clampBody, "Page 2 of 2") {
		t.Fatalf("expected clamped page 2 of 2 indicator, got snippet around pagination")
	}
	if !strings.Contains(clampBody, "p. 100 / 400 (25%)") {
		t.Fatalf("expected alternate-edition progress p. 100 / 400 (25%%) on clamped page 2")
	}

	// ?show=all renders all 55 books cleanly.
	allRec := env.get("/shelf?show=all", sid)
	if allRec.Code != http.StatusOK {
		t.Fatalf("/shelf?show=all = %d, want 200", allRec.Code)
	}
	if strings.Count(allRec.Body.String(), `class="book-card"`) != 55 {
		t.Fatalf("expected 55 book cards on ?show=all, got %d", strings.Count(allRec.Body.String(), `class="book-card"`))
	}
}

func TestHandleEditionCoverNeverReturnsEmptySVG(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 000 cover test when running as root")
	}
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	coverDir := filepath.Join(dir, "covers")
	now := time.Now().UTC().Truncate(time.Second)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	w, err := st.PutWork(model.Work{Key: "w:svg-fallback", Title: "Fallback Book", Authors: []string{"Ada"}})
	if err != nil {
		t.Fatal(err)
	}
	jpegBytes := []byte("\xff\xd8\xff\xe0dummy-jpeg")
	digest := sha256.Sum256(jpegBytes)
	digestHex := hex.EncodeToString(digest[:])
	shardDir := filepath.Join(coverDir, digestHex[:2])
	if err := os.MkdirAll(shardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	coverPath := filepath.Join(shardDir, digestHex+".jpg")
	if err := os.WriteFile(coverPath, jpegBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Make the regular file unreadable so CoverFilePath (Lstat) succeeds while OpenCoverFile fails.
	if err := os.Chmod(coverPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(coverPath, 0o600) })

	ed, err := st.PutEdition(model.Edition{
		WorkID:      w.ID,
		Title:       w.Title,
		Format:      model.FormatPaperback,
		CoverSHA256: digest,
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      coverDir,
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		ImportDir:        filepath.Join(dir, "imports"),
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/covers/edition/%d", ed.ID), nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /covers/edition/%d status = %d, want 200", ed.ID, rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Fatalf("Content-Type = %q, want image/svg+xml", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<svg") || len(body) == 0 {
		t.Fatalf("expected non-empty fallback SVG body, got %q", body)
	}
	if !strings.Contains(body, "Fallback Book") {
		t.Fatalf("expected fallback SVG to include title, got %q", body)
	}
}
