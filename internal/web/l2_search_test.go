package web

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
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
)

var rePrefillHref = regexp.MustCompile(`href="(/add\?[^"]*prefill_l2=[^"]*)"`)

func buildMiniL2Archive(t *testing.T) *olarchive.Reader {
	t.Helper()
	isbn13, ok := olarchive.ParseISBN13("9780143034902")
	if !ok {
		t.Fatal("failed to parse ISBN-13 9780143034902")
	}
	archPath := filepath.Join(t.TempDir(), "ol-archive.bin")
	_, err := olarchive.Build(archPath, []olarchive.WorkRecord{
		{
			OLWorkNum:        501,
			Title:            "The Shadow of the Wind",
			Authors:          []string{"Carlos Ruiz Zafón"},
			FirstPublishYear: 2001,
			SeedPopularity:   900,
			Description:      "Barcelona, 1945: A city slowly heals in the aftermath of the Spanish Civil War.",
			Subjects:         []string{"Mystery", "Historical fiction"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 601,
					Title:        "The Shadow of the Wind",
					ISBN13:       isbn13,
					ISBN10:       "0143034901",
					Format:       olarchive.FormatPrint,
					Pages:        487,
					PublishYear:  2004,
					Publisher:    "Penguin Books",
					Language:     "eng",
				},
			},
		},
		{
			OLWorkNum:        502,
			Title:            "Volume of Shadows",
			Authors:          []string{"Archive Author"},
			FirstPublishYear: 2010,
			SeedPopularity:   500,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 602,
					Title:        "Volume of Shadows",
					Format:       olarchive.FormatPrint,
					Pages:        300,
					PublishYear:  2010,
					Language:     "eng",
				},
			},
		},
	}, olarchive.WriterOptions{})
	if err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}
	arch, err := olarchive.Open(archPath)
	if err != nil {
		t.Fatalf("olarchive.Open: %v", err)
	}
	t.Cleanup(func() { _ = arch.Close() })
	return arch
}

func newL2TestEnv(t *testing.T, arch *olarchive.Reader, disableRemote bool, httpCalls *atomic.Int64) (*testEnv, *http.Cookie, uint32) {
	t.Helper()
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
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			panic(fmt.Sprintf("unexpected remote HTTP request: %s %s", r.Method, r.URL.String()))
		}),
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: disableRemote,
		HTTPClient:    httpClient,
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
	user, err := svc.RegisterLocal(service.RegisterInput{
		Handle:   "alice",
		Email:    "alice@example.com",
		Password: "strong password 123",
	})
	if err != nil {
		t.Fatalf("register local: %v", err)
	}
	sid := findCookie(env.postAnonForm(t, "/login", url.Values{
		"identifier": {"alice"},
		"password":   {"strong password 123"},
	}), srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie after login")
	}
	return env, sid, user.ID
}

func extractPrefillHref(t *testing.T, htmlBody string) string {
	t.Helper()
	m := rePrefillHref.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		t.Fatalf("no prefill_l2 link found in HTML:\n%s", htmlBody)
	}
	u := html.UnescapeString(m[1])
	if idx := strings.IndexByte(u, '#'); idx >= 0 {
		u = u[:idx]
	}
	return u
}

func TestAddL2Search(t *testing.T) {
	arch := buildMiniL2Archive(t)

	modes := []struct {
		name          string
		disableRemote bool
	}{
		{name: "DisableRemoteFalse_PanickingHTTP", disableRemote: false},
		{name: "DisableRemoteTrue", disableRemote: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			var httpCalls atomic.Int64
			env, sid, userID := newL2TestEnv(t, arch, mode.disableRemote, &httpCalls)

			// Confirm the book is NOT in L1.
			if _, ok := env.st.FindWorkByKey("/works/OL501W"); ok {
				t.Fatal("expected /works/OL501W to be absent from L1 initially")
			}

			// 1. Live type-ahead title search renders Zero-JS prefill link (no auto-materialize form).
			liveTitle := env.do(http.MethodGet, "/add?q=Shadow+Wind", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
			if liveTitle.Code != http.StatusOK {
				t.Fatalf("live title search status = %d", liveTitle.Code)
			}
			liveTitleBody := liveTitle.Body.String()
			for _, want := range []string{"The Shadow of the Wind", "Carlos Ruiz Zafón", "prefill_l2=%2Fworks%2FOL501W", "prefill_ed=%2Fbooks%2FOL601M", "prefill_isbn=9780143034902"} {
				if !strings.Contains(liveTitleBody, want) {
					t.Fatalf("live title search missing %q:\n%s", want, liveTitleBody)
				}
			}
			if strings.Contains(liveTitleBody, `action="/add"`) {
				t.Fatalf("L2 hit unexpectedly rendered direct POST /add auto-materialize form:\n%s", liveTitleBody)
			}

			// 2. Normal submit title search (no remote=1).
			submitTitle := env.get("/add?q=Shadow+Wind", sid)
			if submitTitle.Code != http.StatusOK {
				t.Fatalf("submit title search status = %d", submitTitle.Code)
			}
			if !strings.Contains(submitTitle.Body.String(), "The Shadow of the Wind") {
				t.Fatalf("submit title search missing L2 title:\n%s", submitTitle.Body.String())
			}

			// 3. Live ISBN lookup.
			liveISBN := env.do(http.MethodGet, "/add?q=9780143034902", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
			if liveISBN.Code != http.StatusOK {
				t.Fatalf("live ISBN search status = %d", liveISBN.Code)
			}
			if !strings.Contains(liveISBN.Body.String(), "The Shadow of the Wind") {
				t.Fatalf("live ISBN search missing L2 title:\n%s", liveISBN.Body.String())
			}

			// 4. Normal ISBN submit (no remote=1).
			submitISBN := env.get("/add?q=9780143034902", sid)
			if submitISBN.Code != http.StatusOK {
				t.Fatalf("submit ISBN search status = %d", submitISBN.Code)
			}
			if !strings.Contains(submitISBN.Body.String(), "The Shadow of the Wind") {
				t.Fatalf("submit ISBN search missing L2 title:\n%s", submitISBN.Body.String())
			}

			// 5. Following the Zero-JS prefill_l2 link populates the editable manual form without mutating global L1.
			prefillURL := extractPrefillHref(t, liveTitleBody)
			prefillRec := env.get(prefillURL, sid)
			if prefillRec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", prefillURL, prefillRec.Code)
			}
			prefillBody := prefillRec.Body.String()
			for _, want := range []string{
				`name="l2_work_key" value="/works/OL501W"`,
				`value="The Shadow of the Wind"`,
				`value="Carlos Ruiz Zafón"`,
				`value="9780143034902"`,
				`value="487"`,
				`value="2001"`,
			} {
				if !strings.Contains(prefillBody, want) {
					t.Fatalf("prefill form missing %q:\n%s", want, prefillBody)
				}
			}
			if _, ok := env.st.FindWorkByKey("/works/OL501W"); ok {
				t.Fatal("prefill GET unexpectedly mutated global L1")
			}

			// 6. Submitting the pre-filled manual form creates a user-local work + SubmissionNewWork with zero L1 mutation.
			manualCSRF := extractCSRFForAction(t, prefillBody, "/add/manual")
			addRec := env.postForm("/add/manual", url.Values{
				"csrf":        {manualCSRF},
				"title":       {"The Shadow of the Wind"},
				"authors":     {"Carlos Ruiz Zafón"},
				"isbn":        {"9780143034902"},
				"year":        {"2001"},
				"pages":       {"487"},
				"format":      {"print"},
				"status":      {"tbr"},
				"l2_work_key": {"/works/OL501W"},
			}, sid)
			if addRec.Code != http.StatusSeeOther {
				t.Fatalf("POST /add/manual status = %d, want 303", addRec.Code)
			}
			loc := addRec.Header().Get("Location")
			if !strings.HasPrefix(loc, "/book/") {
				t.Fatalf("POST /add/manual redirect = %q, want /book/<id>", loc)
			}
			wid64, err := strconv.ParseUint(strings.TrimPrefix(loc, "/book/"), 10, 32)
			if err != nil || wid64 == 0 {
				t.Fatalf("invalid work ID in redirect %q", loc)
			}
			workID := uint32(wid64)

			// Global L1 must remain completely untouched.
			if _, ok := env.st.FindWorkByKey("/works/OL501W"); ok {
				t.Fatal("expected /works/OL501W to remain absent from global L1")
			}
			if _, ok := env.st.GetWork(workID); ok {
				t.Fatalf("user-local work %d leaked into global L1 GetWork", workID)
			}
			work, ok := env.st.GetWorkForUser(workID, userID)
			if !ok || work.OwnerUserID != userID {
				t.Fatalf("GetWorkForUser(%d, %d) = (%+v, %v), want OwnerUserID=%d", workID, userID, work, ok, userID)
			}
			var inShelf bool
			var shelfStatus model.Status
			if err := env.st.ViewLibrary(userID, func(v store.LibraryView) error {
				if ub, found := v.GetBook(work.ID); found {
					inShelf = true
					shelfStatus = ub.Status
				}
				return nil
			}); err != nil {
				t.Fatalf("ViewLibrary: %v", err)
			}
			if !inShelf || shelfStatus != model.StatusTBR {
				t.Fatalf("book shelf state = (inShelf=%v, status=%v), want (true, tbr)", inShelf, shelfStatus)
			}

			// 7. Even a direct POST /add for an L2 work_key creates a user-local work + SubmissionNewWork without mutating global L1.
			sess, _, err := env.svc.AuthenticateSession(sid.Value)
			if err != nil {
				t.Fatalf("AuthenticateSession: %v", err)
			}
			directAddCSRF := service.SignCSRF(sess.CSRFSecret, "add")
			directRec := env.postForm("/add", url.Values{
				"csrf":     {directAddCSRF},
				"work_key": {"/works/OL502W"},
				"status":   {"tbr"},
			}, sid)
			if directRec.Code != http.StatusSeeOther || !strings.HasPrefix(directRec.Header().Get("Location"), "/book/") {
				t.Fatalf("direct POST /add for L2 work_key = %d loc=%q, want 303 /book/<id>", directRec.Code, directRec.Header().Get("Location"))
			}
			if _, ok := env.st.FindWorkByKey("/works/OL502W"); ok {
				t.Fatal("direct POST /add mutated global L1 for /works/OL502W")
			}

			if got := httpCalls.Load(); got != 0 {
				t.Fatalf("expected 0 HTTP requests, got %d", got)
			}
		})
	}
}

func TestAddL2SearchL1FastPath(t *testing.T) {
	arch := buildMiniL2Archive(t)
	var httpCalls atomic.Int64
	env, sid, _ := newL2TestEnv(t, arch, false, &httpCalls)

	for i := 1; i <= 8; i++ {
		if _, err := env.st.PutWork(model.Work{
			Key:     fmt.Sprintf("local:vol:%d", i),
			Title:   fmt.Sprintf("Volume %d", i),
			Authors: []string{"Local Author"},
		}); err != nil {
			t.Fatalf("PutWork %d: %v", i, err)
		}
	}

	// Live search with >=8 L1 hits must stay strictly on the L1 fast path (skip L2).
	liveRec := env.do(http.MethodGet, "/add?q=Volume", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
	if liveRec.Code != http.StatusOK {
		t.Fatalf("live search status = %d", liveRec.Code)
	}
	liveBody := liveRec.Body.String()
	for i := 1; i <= 8; i++ {
		want := fmt.Sprintf("Volume %d", i)
		if !strings.Contains(liveBody, want) {
			t.Fatalf("live search missing L1 hit %q", want)
		}
	}
	if strings.Contains(liveBody, "Volume of Shadows") {
		t.Fatalf("live search with 8 L1 hits unexpectedly hit L2 archive:\n%s", liveBody)
	}

	// Normal submit (no remote=1) with >=8 L1 hits must also stay on L1 fast path.
	submitRec := env.get("/add?q=Volume", sid)
	if submitRec.Code != http.StatusOK {
		t.Fatalf("submit search status = %d", submitRec.Code)
	}
	if strings.Contains(submitRec.Body.String(), "Volume of Shadows") {
		t.Fatalf("submit search with 8 L1 hits unexpectedly hit L2 archive")
	}

	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", got)
	}
}
