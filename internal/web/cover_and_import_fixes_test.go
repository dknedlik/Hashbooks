package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestEditionCoverNoLongLivedIDCache(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	if _, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "cachetester",
		Email:    "cachetester@example.test",
		Password: "password1234",
	}); err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"cachetester"},
		"password":   {"password1234"},
	})
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d", loginRec.Code)
	}
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	bodyA := []byte("fake-jpeg-cover-A")
	shaA := sha256.Sum256(bodyA)
	hexA := hex.EncodeToString(shaA[:])
	dirA := filepath.Join(env.dir, "covers", hexA[:2])
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, hexA+".jpg"), bodyA, 0o644); err != nil {
		t.Fatal(err)
	}

	bodyB := []byte("fake-jpeg-cover-B-swapped")
	shaB := sha256.Sum256(bodyB)
	hexB := hex.EncodeToString(shaB[:])
	dirB := filepath.Join(env.dir, "covers", hexB[:2])
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, hexB+".jpg"), bodyB, 0o644); err != nil {
		t.Fatal(err)
	}

	work, err := env.st.PutWork(model.Work{Key: "/works/OL101W", Title: "Cover Swap Book", Authors: []string{"Author"}})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Cover Swap Book",
		Format:      model.FormatPaperback,
		CoverSHA256: shaA,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Content-addressed /covers/<sha>.jpg remains immutable.
	immRec := env.get("/covers/" + hexA + ".jpg")
	if immRec.Code != http.StatusOK || !strings.Contains(immRec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("immutable cover = %d CC=%q", immRec.Code, immRec.Header().Get("Cache-Control"))
	}

	for _, coverPath := range []string{
		fmt.Sprintf("/covers/edition/%d", ed.ID),
		fmt.Sprintf("/covers/edition/%d?local=1", ed.ID),
		fmt.Sprintf("/covers/work/%d", work.ID),
	} {
		rec := env.get(coverPath, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", coverPath, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
			t.Fatalf("GET %s Content-Type = %q, want image/jpeg", coverPath, ct)
		}
		cc := rec.Header().Get("Cache-Control")
		if strings.Contains(cc, "max-age=86400") || cc != "no-cache" {
			t.Fatalf("GET %s Cache-Control = %q, want no-cache (no long-lived max-age)", coverPath, cc)
		}
		wantETagA := `"` + hexA + `"`
		if got := rec.Header().Get("ETag"); got != wantETagA {
			t.Fatalf("GET %s ETag = %q, want %q", coverPath, got, wantETagA)
		}
		if lm := rec.Header().Get("Last-Modified"); lm != "" {
			t.Fatalf("GET %s unexpected Last-Modified = %q", coverPath, lm)
		}
		if rec.Body.String() != string(bodyA) {
			t.Fatalf("GET %s body = %q, want %q", coverPath, rec.Body.String(), string(bodyA))
		}

		// Matching If-None-Match returns 304 Not Modified.
		notMod := env.do(http.MethodGet, coverPath, nil, "", []*http.Cookie{sid}, map[string]string{"If-None-Match": wantETagA})
		if notMod.Code != http.StatusNotModified {
			t.Fatalf("GET %s with matching If-None-Match = %d, want 304", coverPath, notMod.Code)
		}
		if notMod.Header().Get("ETag") != wantETagA {
			t.Fatalf("304 ETag = %q, want %q", notMod.Header().Get("ETag"), wantETagA)
		}
	}

	// Swap CoverSHA256 on the exact same editionID.
	ed.CoverSHA256 = shaB
	if _, err := env.st.PutEdition(ed); err != nil {
		t.Fatal(err)
	}

	wantETagA := `"` + hexA + `"`
	wantETagB := `"` + hexB + `"`
	for _, coverPath := range []string{
		fmt.Sprintf("/covers/edition/%d", ed.ID),
		fmt.Sprintf("/covers/edition/%d?local=1", ed.ID),
		fmt.Sprintf("/covers/work/%d", work.ID),
	} {
		swapped := env.do(http.MethodGet, coverPath, nil, "", []*http.Cookie{sid}, map[string]string{"If-None-Match": wantETagA})
		if swapped.Code != http.StatusOK {
			t.Fatalf("GET %s after swap with stale If-None-Match = %d, want 200", coverPath, swapped.Code)
		}
		if got := swapped.Header().Get("ETag"); got != wantETagB {
			t.Fatalf("GET %s after swap ETag = %q, want %q", coverPath, got, wantETagB)
		}
		if cc := swapped.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("GET %s after swap Cache-Control = %q, want no-cache", coverPath, cc)
		}
		if swapped.Body.String() != string(bodyB) {
			t.Fatalf("GET %s after swap body = %q, want %q", coverPath, swapped.Body.String(), string(bodyB))
		}
	}

	// Fallback SVGs on edition and zero-edition work never carry long-lived max-age.
	wZero, err := env.st.PutWork(model.Work{Key: "/works/OL102W", Title: "SVG Only Work", Authors: []string{"Secret Author"}})
	if err != nil {
		t.Fatal(err)
	}
	// Unauthenticated requests to /covers/work/{id} must return 404 without leaking title/author SVG.
	for _, unauthPath := range []string{
		fmt.Sprintf("/covers/work/%d", work.ID),
		fmt.Sprintf("/covers/work/%d", wZero.ID),
	} {
		unauthRec := env.get(unauthPath)
		if unauthRec.Code != http.StatusNotFound {
			t.Fatalf("unauthenticated GET %s = %d, want 404", unauthPath, unauthRec.Code)
		}
		if cc := unauthRec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("unauthenticated GET %s Cache-Control = %q, want no-store", unauthPath, cc)
		}
		if body := unauthRec.Body.String(); strings.Contains(body, "<svg") || strings.Contains(body, "SVG Only Work") || strings.Contains(body, "Secret Author") {
			t.Fatalf("unauthenticated GET %s leaked cover body: %q", unauthPath, body)
		}
	}
	wSvgRec := env.get(fmt.Sprintf("/covers/work/%d", wZero.ID), sid)
	if wSvgRec.Code != http.StatusOK || !strings.Contains(wSvgRec.Header().Get("Content-Type"), "image/svg+xml") || wSvgRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /covers/work/%d = %d CT=%q CC=%q, want 200 svg no-store", wZero.ID, wSvgRec.Code, wSvgRec.Header().Get("Content-Type"), wSvgRec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(wSvgRec.Body.String(), "<svg") || !strings.Contains(wSvgRec.Body.String(), "SVG Only Work") {
		t.Fatalf("GET /covers/work/%d unexpected SVG body: %q", wZero.ID, wSvgRec.Body.String())
	}
}

func TestShelfZeroEditionIDStillRendersCoverImg(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	user, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "coverreader",
		Email:    "coverreader@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"coverreader"},
		"password":   {"password1234"},
	})
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d", loginRec.Code)
	}
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	jpgBytes := []byte("fake-jpeg-print-edition")
	jpgSHA := sha256.Sum256(jpgBytes)
	jpgHex := hex.EncodeToString(jpgSHA[:])
	coverDir := filepath.Join(env.dir, "covers", jpgHex[:2])
	if err := os.MkdirAll(coverDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coverDir, jpgHex+".jpg"), jpgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Book 1: work with a print edition (cached cover), but UserBook.EditionID == 0.
	wPrint, err := env.st.PutWork(model.Work{Key: "/works/OL201W", Title: "Print Fallback Novel", Authors: []string{"Jane Author"}, Year: 2020})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:      wPrint.ID,
		Title:       "Print Fallback Novel",
		Format:      model.FormatPaperback,
		CoverSHA256: jpgSHA,
	}); err != nil {
		t.Fatal(err)
	}
	// Prime coverExists index just as catalog.New does when the cover file already exists on disk.
	if f, _, ok := env.cat.OpenCoverFile(jpgHex); !ok {
		t.Fatalf("expected cover file %s to be openable", jpgHex)
	} else {
		_ = f.Close()
	}
	if _, err := env.svc.AddBook(user.ID, service.AddBookInput{
		WorkID:    wPrint.ID,
		EditionID: 0,
		Status:    model.StatusReading,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.svc.FinishBook(user.ID, wPrint.ID, service.FinishBookInput{
		EditionID:   0,
		StartedDate: 20260301,
		EndedDate:   20260310,
	}); err != nil {
		t.Fatal(err)
	}

	// Book 2: work with ZERO editions and UserBook.EditionID == 0 (overlapping dates with Book 1).
	wNoEd, err := env.st.PutWork(model.Work{Key: "/works/OL202W", Title: "Editionless Chronicle", Authors: []string{"John Author"}, Year: 2022})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(user.ID, service.AddBookInput{
		WorkID:    wNoEd.ID,
		EditionID: 0,
		Status:    model.StatusReading,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.svc.FinishBook(user.ID, wNoEd.ID, service.FinishBookInput{
		EditionID:   0,
		StartedDate: 20260305,
		EndedDate:   20260315,
	}); err != nil {
		t.Fatal(err)
	}

	reCoverFrame := regexp.MustCompile(`(?s)<div class="book-cover-frame">(.*?)</div>`)
	reImgSrc := regexp.MustCompile(`<img\b[^>]*\bsrc="(/covers/[^"]+)"`)

	checkFrames := func(label, body string, wantMinFrames int, expectLocalWork bool) {
		t.Helper()
		frames := reCoverFrame.FindAllStringSubmatch(body, -1)
		if len(frames) < wantMinFrames {
			t.Fatalf("%s: found %d .book-cover-frame elements, want >= %d", label, len(frames), wantMinFrames)
		}
		var sawCachedJPG, sawWorkCover bool
		for i, frame := range frames {
			inner := frame[1]
			m := reImgSrc.FindStringSubmatch(inner)
			if m == nil {
				t.Fatalf("%s: .book-cover-frame[%d] has no <img src=\"/covers/...\">: %q", label, i, inner)
			}
			u := html.UnescapeString(m[1])
			if u == "/covers/"+jpgHex+".jpg" {
				sawCachedJPG = true
			}
			if strings.HasPrefix(u, fmt.Sprintf("/covers/work/%d", wNoEd.ID)) {
				sawWorkCover = true
				if expectLocalWork && !strings.Contains(u, "local=1") {
					t.Errorf("%s: live work cover URL %q missing local=1", label, u)
				}
			}
			covRec := env.get(u, sid)
			if covRec.Code != http.StatusOK {
				t.Fatalf("%s: GET %s = %d, want 200", label, u, covRec.Code)
			}
			ct := covRec.Header().Get("Content-Type")
			switch {
			case ct == "image/jpeg":
				if covRec.Body.Len() == 0 {
					t.Fatalf("%s: GET %s returned empty JPEG", label, u)
				}
			case strings.HasPrefix(ct, "image/svg+xml"):
				if !strings.Contains(covRec.Body.String(), "<svg") {
					t.Fatalf("%s: GET %s returned invalid SVG: %q", label, u, covRec.Body.String())
				}
				if covRec.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("%s: GET %s SVG Cache-Control = %q, want no-store", label, u, covRec.Header().Get("Cache-Control"))
				}
			default:
				t.Fatalf("%s: GET %s unexpected Content-Type = %q", label, u, ct)
			}
		}
		if !sawCachedJPG {
			t.Errorf("%s: expected cached cover %q for zero-EditionID work with print edition", label, "/covers/"+jpgHex+".jpg")
		}
		if !sawWorkCover {
			t.Errorf("%s: expected /covers/work/%d for zero-edition work", label, wNoEd.ID)
		}
	}

	// 1. Full /shelf
	shelfRec := env.get("/shelf", sid)
	if shelfRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf = %d", shelfRec.Code)
	}
	assertZeroJSAndCSP(t, "/shelf", shelfRec, true)
	checkFrames("GET /shelf", shelfRec.Body.String(), 2, false)

	// 2. Live /shelf fragment (X-HB-Live: 1)
	liveShelfRec := env.do(http.MethodGet, "/shelf", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
	if liveShelfRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf (live) = %d", liveShelfRec.Code)
	}
	checkFrames("GET /shelf (live)", liveShelfRec.Body.String(), 2, true)

	// 3. Annual journal /journal/2026
	journalRec := env.get("/journal/2026", sid)
	if journalRec.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026 = %d", journalRec.Code)
	}
	assertZeroJSAndCSP(t, "/journal/2026", journalRec, true)
	checkFrames("GET /journal/2026", journalRec.Body.String(), 2, false)

	// 4. Book detail for zero-edition work (hero + overlapping read card)
	bookRec := env.get(fmt.Sprintf("/book/%d", wNoEd.ID), sid)
	if bookRec.Code != http.StatusOK {
		t.Fatalf("GET /book/%d = %d", wNoEd.ID, bookRec.Code)
	}
	assertZeroJSAndCSP(t, "/book/zero-edition", bookRec, true)
	checkFrames("GET /book/zero-edition", bookRec.Body.String(), 2, false)

	// Verify /covers/work/{id} also passes CSP checks.
	workCovRec := env.get(fmt.Sprintf("/covers/work/%d", wNoEd.ID), sid)
	assertZeroJSAndCSP(t, "/covers/work", workCovRec, false)
}

func TestImportDetailRunningHeaderAndLocalCandidateMeta(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	user, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "importer",
		Email:    "importer@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"importer"},
		"password":   {"password1234"},
	})
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d", loginRec.Code)
	}
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	// Part 1: Running import job shows live counts in header and meta refresh.
	runningJob, err := env.st.PutImportJob(user.ID, model.ImportJob{
		UserID:    user.ID,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportRunning,
		CreatedAt: env.now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.imports.mu.Lock()
	env.srv.imports.activeProgress[runningJob.ID] = importLiveState{
		Running:     true,
		Total:       67,
		Processed:   3,
		Matched:     3,
		NeedsReview: 0,
		Skipped:     0,
	}
	env.srv.imports.mu.Unlock()

	runRec := env.get(fmt.Sprintf("/import/%d", runningJob.ID), sid)
	if runRec.Code != http.StatusOK {
		t.Fatalf("GET running /import/%d = %d", runningJob.ID, runRec.Code)
	}
	assertZeroJSAndCSP(t, "/import/running", runRec, true)
	runBody := runRec.Body.String()
	wantHeader := "67 rows (3 matched, 0 need review, 0 skipped)"
	if !strings.Contains(runBody, wantHeader) {
		t.Errorf("running import header missing %q; body:\n%s", wantHeader, runBody)
	}
	if !strings.Contains(runBody, `<meta http-equiv="refresh" content="2">`) {
		t.Errorf("running import missing meta refresh tag")
	}

	// Part 1b: Rematch running state preserves job-wide counters in header while showing live rematch progress.
	rematchJob, err := env.st.PutImportJob(user.ID, model.ImportJob{
		UserID:          user.ID,
		Source:          model.ImportGoodreadsCSV,
		Status:          model.ImportRunning,
		TotalRows:       100,
		MatchedRows:     91,
		NeedsReviewRows: 9,
		SkippedRows:     0,
		CreatedAt:       env.now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.imports.mu.Lock()
	env.srv.imports.activeProgress[rematchJob.ID] = importLiveState{
		Running:     true,
		Total:       9,
		Processed:   3,
		Matched:     2,
		NeedsReview: 1,
		Skipped:     0,
	}
	env.srv.imports.mu.Unlock()

	rematchRec := env.get(fmt.Sprintf("/import/%d", rematchJob.ID), sid)
	if rematchRec.Code != http.StatusOK {
		t.Fatalf("GET rematch /import/%d = %d", rematchJob.ID, rematchRec.Code)
	}
	assertZeroJSAndCSP(t, "/import/rematch-running", rematchRec, true)
	rematchBody := rematchRec.Body.String()
	wantRematchHeader := "100 rows (91 matched, 9 need review, 0 skipped)"
	if !strings.Contains(rematchBody, wantRematchHeader) {
		t.Errorf("rematch header missing %q; body:\n%s", wantRematchHeader, rematchBody)
	}
	wantRematchProgress := "3 / 9 processed"
	if !strings.Contains(rematchBody, wantRematchProgress) {
		t.Errorf("rematch progress missing %q; body:\n%s", wantRematchProgress, rematchBody)
	}
	if strings.Contains(rematchBody, "9 rows (2 matched") {
		t.Errorf("rematch header mixed live subset total with job-wide counters")
	}

	// Part 2: Needs Review local candidates render year, edition count (when > 0), and OL key.
	w1, err := env.st.PutWork(model.Work{
		Key:     "/works/OL12345W",
		Title:   "Dune",
		Authors: []string{"Frank Herbert"},
		Year:    1965,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Dune", Format: model.FormatHardcover}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Dune", Format: model.FormatPaperback}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutWork(model.Work{
		Key:     "/works/OL99999W",
		Title:   "Dune",
		Authors: []string{"Frank Herbert"},
		Year:    1984,
	}); err != nil {
		t.Fatal(err)
	}

	reviewJob, err := env.st.PutImportJob(user.ID, model.ImportJob{
		UserID:          user.ID,
		Source:          model.ImportGoodreadsCSV,
		Status:          model.ImportNeedsReview,
		TotalRows:       1,
		NeedsReviewRows: 1,
		CreatedAt:       env.now.Unix(),
		CompletedAt:     env.now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.PutImportRow(user.ID, model.ImportRow{
		JobID:     reviewJob.ID,
		RowIndex:  1,
		RawTitle:  "Dune",
		RawAuthor: "Frank Herbert",
		Status:    model.ImportRowAmbiguous,
	}); err != nil {
		t.Fatal(err)
	}

	strictCookie := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}
	revRec := env.get(fmt.Sprintf("/import/%d", reviewJob.ID), sid, strictCookie)
	if revRec.Code != http.StatusOK {
		t.Fatalf("GET review /import/%d = %d", reviewJob.ID, revRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/import/review (strict zero-JS)", revRec, true)
	revBody := revRec.Body.String()

	for _, want := range []string{
		"Dune — Frank Herbert (1965)",
		"2 editions",
		"OL12345W",
		"Dune — Frank Herbert (1984)",
		"OL99999W",
	} {
		if !strings.Contains(revBody, want) {
			t.Errorf("review page missing local candidate metadata %q; body:\n%s", want, revBody)
		}
	}
	if strings.Contains(revBody, "0 editions") {
		t.Errorf("review page must not render '0 editions' when edition count is 0")
	}
}
