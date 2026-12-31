package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestStage4Slice2bReferenceFirstCoversAndLockedRefetchEnforcement(t *testing.T) {
	var remoteHits atomic.Int32
	failFastClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			remoteHits.Add(1)
			t.Errorf("unexpected outbound HTTP request to %s", r.URL.String())
			return nil, errors.New("outbound HTTP forbidden")
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true})
	coverDir := filepath.Join(env.dir, "covers")
	// Remote covers ENABLED to prove cover-lock enforcement blocks HTTP even when remote covers are on.
	cat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:                coverDir,
		DisableRemote:           false,
		DisableRemoteCoverFetch: false,
		GoogleBooksAPIKey:       "fake-key-must-not-be-called",
		HTTPClient:              failFastClient,
	})
	t.Cleanup(func() { _ = cat.Close() })
	env.cat = cat
	env.srv.cat = cat

	alice, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "coverlock",
		Email:    "coverlock@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"coverlock"},
		"password":   {"password1234"},
	})
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d", loginRec.Code)
	}
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	styleBBytes := makeTestCoverJPEG(t, color.RGBA{R: 25, G: 70, B: 145, A: 255})
	refSHA := writeFakeCoverFile(t, env.dir, styleBBytes)
	refHex := hex.EncodeToString(refSHA[:])

	deltaBytes := makeTestCoverJPEG(t, color.RGBA{R: 165, G: 45, B: 35, A: 255})
	deltaSHA := writeFakeCoverFile(t, env.dir, deltaBytes)
	deltaHex := hex.EncodeToString(deltaSHA[:])
	env.cat.RefreshCoverCache()

	// Locked work with delta created BEFORE ReferenceEdition.
	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42101W",
		Title:   "Dune",
		Authors: []string{"Frank Herbert"},
		Flags:   model.WorkFlagCoverLocked,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.PutWorkMeta(model.WorkMeta{WorkID: work.ID, Description: "Desert planet Arrakis."}); err != nil {
		t.Fatal(err)
	}
	deltaOwn, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Dune (Mass Market)",
		Format:      model.FormatPaperback,
		CoverSHA256: deltaSHA,
		Flags:       model.EditionFlagDelta,
	})
	if err != nil {
		t.Fatal(err)
	}
	refEd, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Dune (Golden Reference)",
		Format:             model.FormatHardcover,
		OpenLibraryCoverID: 12345,
		CoverSHA256:        refSHA,
		Flags:              model.EditionFlagReference,
	})
	if err != nil {
		t.Fatal(err)
	}
	deltaNoCover, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Dune (Audiobook)",
		Format:             model.FormatAudiobook,
		OpenLibraryCoverID: 67890,
		Flags:              model.EditionFlagDelta,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1) bestWorkCoverEdition and GET /covers/work/{id} ALWAYS serve the locked ReferenceEdition Style B cover.
	bestEd, ok := env.srv.bestWorkCoverEdition(work.ID)
	if !ok || bestEd.ID != refEd.ID {
		t.Fatalf("bestWorkCoverEdition(%d) = (%d, %v), want refEd %d", work.ID, bestEd.ID, ok, refEd.ID)
	}
	for _, p := range []string{
		fmt.Sprintf("/covers/work/%d", work.ID),
		fmt.Sprintf("/covers/work/%d?local=1", work.ID),
	} {
		rec := env.get(p, sid)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(rec.Body.Bytes(), styleBBytes) {
			t.Fatalf("GET %s = %d CT=%q len=%d, want locked Style B ref JPEG", p, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}

	// 2) Explicit EditionDelta with its own cover serves delta cover; delta WITHOUT own cover inherits locked Style B ref cover!
	for _, p := range []string{
		fmt.Sprintf("/covers/edition/%d", deltaOwn.ID),
		fmt.Sprintf("/covers/edition/%d?local=1", deltaOwn.ID),
	} {
		rec := env.get(p, sid)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(rec.Body.Bytes(), deltaBytes) {
			t.Fatalf("GET %s = %d CT=%q, want delta own JPEG", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	for _, p := range []string{
		fmt.Sprintf("/covers/edition/%d", deltaNoCover.ID),
		fmt.Sprintf("/covers/edition/%d?local=1", deltaNoCover.ID),
	} {
		rec := env.get(p, sid)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(rec.Body.Bytes(), styleBBytes) {
			t.Fatalf("GET %s = %d CT=%q, want inherited locked Style B ref JPEG", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	// 3) Shelf & book detail for work-level book (EditionID == 0) render the ReferenceEdition Style B cover
	//    (never displaced by deltaOwn) and hide the "Refresh cover" button.
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{
		WorkID: work.ID,
		Status: model.StatusReading,
	}); err != nil {
		t.Fatal(err)
	}
	shelfRec := env.get("/shelf", sid, nojs)
	assertStrictZeroJSAndCSP(t, "/shelf", shelfRec, true)
	shelfHTML := shelfRec.Body.String()
	if !strings.Contains(shelfHTML, "/covers/"+refHex+".jpg") {
		t.Fatalf("/shelf missing ReferenceEdition cover /covers/%s.jpg", refHex)
	}
	if strings.Contains(shelfHTML, "/covers/"+deltaHex+".jpg") {
		t.Fatalf("/shelf unexpectedly served delta cover /covers/%s.jpg instead of ReferenceEdition", deltaHex)
	}

	bookURL := fmt.Sprintf("/book/%d", work.ID)
	refetchAction := bookURL + "/cover/refetch"
	bookRec := env.get(bookURL, sid, nojs)
	assertStrictZeroJSAndCSP(t, bookURL, bookRec, true)
	bookHTML := bookRec.Body.String()
	if !strings.Contains(bookHTML, "/covers/"+refHex+".jpg") {
		t.Fatalf("GET %s missing ReferenceEdition cover /covers/%s.jpg", bookURL, refHex)
	}
	if strings.Contains(bookHTML, refetchAction) || strings.Contains(bookHTML, "Refresh cover") {
		t.Fatalf("GET %s must hide Refresh cover button for locked ReferenceEdition", bookURL)
	}

	// 4) Crafted POST /book/{id}/cover/refetch with valid action-bound CSRF MUST be rejected with 403 Forbidden
	//    and zero cover mutation / zero remote HTTP calls.
	sess, _, err := env.svc.AuthenticateSession(sid.Value)
	if err != nil {
		t.Fatalf("failed to authenticate session: %v", err)
	}
	craftedCSRF := service.SignCSRF(sess.CSRFSecret, fmt.Sprintf("book:%d:cover:refetch", work.ID))
	postRec := env.postForm(refetchAction, url.Values{"csrf": {craftedCSRF}}, sid, nojs)
	if postRec.Code != http.StatusForbidden {
		t.Fatalf("crafted POST %s on locked ReferenceEdition = %d, want 403 Forbidden", refetchAction, postRec.Code)
	}
	assertStrictZeroJSAndCSP(t, refetchAction, postRec, true)
	stillRef, _ := env.st.GetEdition(refEd.ID)
	if stillRef.CoverSHA256 != refSHA {
		t.Fatalf("crafted POST mutated locked ReferenceEdition CoverSHA256: got %x, want %x", stillRef.CoverSHA256, refSHA)
	}

	// Verify journal and share card also inherit the locked ReferenceEdition Style B cover (not deltaOwn).
	finishDate := model.Date(env.now.Year()*10000 + int(env.now.Month())*100 + env.now.Day())
	if _, _, err := env.svc.FinishBook(alice.ID, work.ID, service.FinishBookInput{
		EndedDate: finishDate,
	}); err != nil {
		t.Fatal(err)
	}
	journalURL := fmt.Sprintf("/journal/%d", env.now.Year())
	journalRec := env.get(journalURL, sid, nojs)
	assertStrictZeroJSAndCSP(t, journalURL, journalRec, true)
	if !strings.Contains(journalRec.Body.String(), "/covers/"+refHex+".jpg") || strings.Contains(journalRec.Body.String(), "/covers/"+deltaHex+".jpg") {
		t.Fatalf("%s cover mismatch: want ref %s, not delta %s", journalURL, refHex, deltaHex)
	}
	_, rawTok, err := env.svc.CreateShareLink(alice.ID, service.CreateShareLinkInput{
		Kind:  model.ShareKindWrapYear,
		Year:  uint16(env.now.Year()),
		Title: "Year Wrap",
	})
	if err != nil {
		t.Fatal(err)
	}
	shareRec := env.get("/s/" + rawTok)
	if shareRec.Code != http.StatusOK || !strings.Contains(shareRec.Body.String(), "/covers/"+refHex+".jpg") || strings.Contains(shareRec.Body.String(), "/covers/"+deltaHex+".jpg") {
		t.Fatalf("/s/%s = %d cover mismatch: want ref %s, not delta %s", rawTok, shareRec.Code, refHex, deltaHex)
	}

	// Also verify when user explicitly selects refEd.ID.
	if _, err := env.svc.ChangeEdition(alice.ID, work.ID, refEd.ID); err != nil {
		t.Fatal(err)
	}
	bookExplicitRef := env.get(bookURL, sid, nojs)
	if strings.Contains(bookExplicitRef.Body.String(), refetchAction) {
		t.Fatalf("GET %s with explicit refEd must hide Refresh cover button", bookURL)
	}
	postExplicitRef := env.postForm(refetchAction, url.Values{"csrf": {craftedCSRF}}, sid, nojs)
	if postExplicitRef.Code != http.StatusForbidden {
		t.Fatalf("crafted POST %s with explicit refEd = %d, want 403 Forbidden", refetchAction, postExplicitRef.Code)
	}

	// 5) Missing locked ReferenceEdition cover file on disk -> local fallback SVG (no sibling substitution, 0 HTTP).
	refDiskPath := filepath.Join(coverDir, refHex[:2], refHex+".jpg")
	if err := os.Remove(refDiskPath); err != nil {
		t.Fatal(err)
	}
	env.cat.RefreshCoverCache()
	for _, p := range []string{
		fmt.Sprintf("/covers/work/%d", work.ID),
		fmt.Sprintf("/covers/work/%d?local=1", work.ID),
		fmt.Sprintf("/covers/edition/%d", refEd.ID),
		fmt.Sprintf("/covers/edition/%d?local=1", refEd.ID),
	} {
		rec := env.get(p, sid)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "image/svg+xml") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s (missing locked ref file) = %d CT=%q CC=%q, want 200 image/svg+xml no-store", p, rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
		}
	}

	// 6) Unlocked work: ReferenceEdition STILL wins bestWorkCoverEdition over a delta with its own cached cover!
	wUnlocked, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42102W",
		Title:   "Dune Messiah",
		Authors: []string{"Frank Herbert"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.st.PutEdition(model.Edition{
		WorkID:      wUnlocked.ID,
		Title:       "Dune Messiah (Delta)",
		Format:      model.FormatPaperback,
		CoverSHA256: deltaSHA,
		Flags:       model.EditionFlagDelta,
	})
	if err != nil {
		t.Fatal(err)
	}
	refUnlocked, err := env.st.PutEdition(model.Edition{
		WorkID: wUnlocked.ID,
		Title:  "Dune Messiah (Reference Without Local Cover)",
		Format: model.FormatHardcover,
		Flags:  model.EditionFlagReference,
	})
	if err != nil {
		t.Fatal(err)
	}
	bestUnlocked, ok := env.srv.bestWorkCoverEdition(wUnlocked.ID)
	if !ok || bestUnlocked.ID != refUnlocked.ID {
		t.Fatalf("bestWorkCoverEdition(unlocked %d) = (%d, %v), want refUnlocked %d (delta must not displace ReferenceEdition)", wUnlocked.ID, bestUnlocked.ID, ok, refUnlocked.ID)
	}

	if hits := remoteHits.Load(); hits != 0 {
		t.Fatalf("expected 0 remote HTTP calls across all locked/reference cover tests, got %d", hits)
	}
}

func TestStage4Slice2bQuietCoversHidesRefetchButtonAndBlocksHTTP(t *testing.T) {
	var remoteHits atomic.Int32
	failFastClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			remoteHits.Add(1)
			t.Errorf("unexpected outbound HTTP request to %s", r.URL.String())
			return nil, errors.New("outbound HTTP forbidden in quiet cover mode")
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true})
	cat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:                filepath.Join(env.dir, "covers"),
		DisableRemote:           false,
		DisableRemoteCoverFetch: true,
		GoogleBooksAPIKey:       "fake-key-must-not-be-called",
		HTTPClient:              failFastClient,
	})
	t.Cleanup(func() { _ = cat.Close() })
	env.cat = cat
	env.srv.cat = cat

	alice, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "quietuser",
		Email:    "quietuser@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"quietuser"},
		"password":   {"password1234"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42103W",
		Title:   "Solaris",
		Authors: []string{"Stanislaw Lem"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.PutWorkMeta(model.WorkMeta{WorkID: work.ID, Description: "Oceanic planet Solaris."}); err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Solaris",
		Format:             model.FormatPaperback,
		OpenLibraryCoverID: 333333,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{
		WorkID:    work.ID,
		EditionID: ed.ID,
		Status:    model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	// GET /book/{id} hides "Refresh cover" when DisableRemoteCoverFetch is true.
	bookURL := fmt.Sprintf("/book/%d", work.ID)
	refetchAction := bookURL + "/cover/refetch"
	bookRec := env.get(bookURL, sid, nojs)
	assertStrictZeroJSAndCSP(t, bookURL, bookRec, true)
	if strings.Contains(bookRec.Body.String(), refetchAction) || strings.Contains(bookRec.Body.String(), "Refresh cover") {
		t.Fatalf("GET %s must hide Refresh cover when DisableRemoteCoverFetch=true", bookURL)
	}

	// GET /covers/edition/{id} returns SVG fallback with 0 outbound HTTP.
	covRec := env.get(fmt.Sprintf("/covers/edition/%d", ed.ID), sid)
	if covRec.Code != http.StatusOK || !strings.Contains(covRec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("GET /covers/edition/%d = %d CT=%q, want 200 svg", ed.ID, covRec.Code, covRec.Header().Get("Content-Type"))
	}

	// Crafted POST /book/{id}/cover/refetch flashes disabled error with 0 outbound HTTP.
	sess, _, _ := env.svc.AuthenticateSession(sid.Value)
	craftedCSRF := service.SignCSRF(sess.CSRFSecret, fmt.Sprintf("book:%d:cover:refetch", work.ID))
	postRec := env.postForm(refetchAction, url.Values{"csrf": {craftedCSRF}}, sid)
	if postRec.Code != http.StatusSeeOther || postRec.Header().Get("Location") != bookURL {
		t.Fatalf("quiet POST %s = %d loc=%q, want 303 %s", refetchAction, postRec.Code, postRec.Header().Get("Location"), bookURL)
	}
	if errFlash := popFlashValue(t, postRec, env, "err"); !strings.Contains(strings.ToLower(errFlash), "disabled") {
		t.Fatalf("quiet POST %s err flash = %q, want disabled message", refetchAction, errFlash)
	}

	if hits := remoteHits.Load(); hits != 0 {
		t.Fatalf("DisableRemoteCoverFetch=true made %d remote HTTP calls, want 0", hits)
	}
}

// Regression test for Astra 6.3 P2 #2:
// On /add, the submitted edition_id must be deterministic (ReferenceEdition or
// lowest-ID legacy edition), NEVER varying based on which JPEG happens to be
// cached on disk, while CoverURL still uses bestWorkCoverEdition.
func TestStage4Slice2bAddFormEditionIDIndependentOfCoverCache(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	cat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:                filepath.Join(env.dir, "covers"),
		DisableRemote:           true,
		DisableRemoteCoverFetch: true,
	})
	t.Cleanup(func() { _ = cat.Close() })
	env.cat = cat
	env.srv.cat = cat

	if _, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "addformuser",
		Email:    "addformuser@example.test",
		Password: "password1234",
	}); err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"addformuser"},
		"password":   {"password1234"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())

	ed2Bytes := makeTestCoverJPEG(t, color.RGBA{R: 60, G: 120, B: 90, A: 255})
	ed2SHA := writeFakeCoverFile(t, env.dir, ed2Bytes)
	ed2Hex := hex.EncodeToString(ed2SHA[:])
	env.cat.RefreshCoverCache()

	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42150W",
		Title:   "Deterministic Edition Form Book",
		Authors: []string{"Test Author"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ed1, err := env.st.PutEdition(model.Edition{
		WorkID: work.ID,
		Title:  "First Legacy Edition",
		Format: model.FormatHardcover,
	})
	if err != nil {
		t.Fatal(err)
	}
	ed2, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Second Legacy Edition With Cover",
		Format:      model.FormatPaperback,
		CoverSHA256: ed2SHA,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := env.get("/add?q=Deterministic", sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /add = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	wantFormEd := fmt.Sprintf(`name="edition_id" value="%d"`, ed1.ID)
	wrongFormEd := fmt.Sprintf(`name="edition_id" value="%d"`, ed2.ID)
	if !strings.Contains(body, wantFormEd) || strings.Contains(body, wrongFormEd) {
		t.Fatalf("/add form edition_id did not stay deterministic on lowest-ID ed1=%d (got ed2=%d)", ed1.ID, ed2.ID)
	}
	if !strings.Contains(body, "/covers/"+ed2Hex+".jpg") {
		t.Fatalf("/add expected CoverURL to still use bestWorkCoverEdition cached cover /covers/%s.jpg", ed2Hex)
	}
}

// Regression test for Astra 6.3 P2 #3:
// When a user's selected EditionDelta has a non-zero CoverSHA256 whose JPEG is
// missing on disk, share HTML and generated JPEG share cards fall back locally
// to the work's ReferenceEdition JPEG instead of a plain placeholder.
func TestStage4Slice2bShareCardFallbackToReferenceWhenDeltaMissingOnDisk(t *testing.T) {
	var remoteHits atomic.Int32
	failFastClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			remoteHits.Add(1)
			t.Errorf("unexpected outbound HTTP request to %s", r.URL.String())
			return nil, errors.New("outbound HTTP forbidden")
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true})
	cat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:                filepath.Join(env.dir, "covers"),
		DisableRemote:           false,
		DisableRemoteCoverFetch: true,
		HTTPClient:              failFastClient,
	})
	t.Cleanup(func() { _ = cat.Close() })
	env.cat = cat
	env.srv.cat = cat

	alice, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "sharefallback",
		Email:    "sharefallback@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}

	refBytes := makeTestCoverJPEG(t, color.RGBA{R: 20, G: 90, B: 160, A: 255})
	refSHA := writeFakeCoverFile(t, env.dir, refBytes)
	refHex := hex.EncodeToString(refSHA[:])
	missingDeltaSHA := sha256.Sum256([]byte("delta-cover-deleted-from-disk"))
	env.cat.RefreshCoverCache()

	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42160W",
		Title:   "Neuromancer",
		Authors: []string{"William Gibson"},
		Flags:   model.WorkFlagCoverLocked,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Neuromancer (Golden Ref)",
		Format:      model.FormatHardcover,
		CoverSHA256: refSHA,
		Flags:       model.EditionFlagReference,
	}); err != nil {
		t.Fatal(err)
	}
	deltaEd, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Neuromancer (Missing Delta Cover)",
		Format:      model.FormatPaperback,
		CoverSHA256: missingDeltaSHA,
		Flags:       model.EditionFlagDelta,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{
		WorkID:    work.ID,
		EditionID: deltaEd.ID,
		Status:    model.StatusReading,
	}); err != nil {
		t.Fatal(err)
	}
	finishDate := model.Date(env.now.Year()*10000 + int(env.now.Month())*100 + env.now.Day())
	if _, _, err := env.svc.FinishBook(alice.ID, work.ID, service.FinishBookInput{
		EditionID: deltaEd.ID,
		EndedDate: finishDate,
	}); err != nil {
		t.Fatal(err)
	}

	_, rawTok, err := env.svc.CreateShareLink(alice.ID, service.CreateShareLinkInput{
		Kind:  model.ShareKindWrapYear,
		Year:  uint16(env.now.Year()),
		Title: "Fallback Wrap",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Share HTML must fall back to the ReferenceEdition's local JPEG.
	shareRec := env.get("/s/" + rawTok)
	if shareRec.Code != http.StatusOK {
		t.Fatalf("GET /s/%s = %d, want 200", rawTok, shareRec.Code)
	}
	if !strings.Contains(shareRec.Body.String(), "/covers/"+refHex+".jpg") {
		t.Fatalf("share HTML missing fallback ReferenceEdition cover /covers/%s.jpg", refHex)
	}

	// Share JPEG card must draw the ReferenceEdition JPEG (not the drawn placeholder).
	cardRec := env.get("/s/" + rawTok + "/card.jpg")
	if cardRec.Code != http.StatusOK || cardRec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("GET /s/%s/card.jpg = %d CT=%q, want 200 image/jpeg", rawTok, cardRec.Code, cardRec.Header().Get("Content-Type"))
	}
	// Compare against rendering the same projection with FallbackCoverSHA256 cleared to prove the ref JPEG was drawn.
	target, ok := env.svc.ResolveShareLink(rawTok)
	if !ok {
		t.Fatal("ResolveShareLink failed")
	}
	proj, _, err := env.svc.BuildShareProjection(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.CardBooks) != 1 || proj.CardBooks[0].CoverSHA256 != missingDeltaSHA || proj.CardBooks[0].FallbackCoverSHA256 != refSHA {
		t.Fatalf("ShareBook covers = (%x, %x), want (%x, %x)", proj.CardBooks[0].CoverSHA256, proj.CardBooks[0].FallbackCoverSHA256, missingDeltaSHA, refSHA)
	}
	projNoFallback := proj
	projNoFallback.CardBooks = append([]service.ShareBook(nil), proj.CardBooks...)
	projNoFallback.CardBooks[0].FallbackCoverSHA256 = [32]byte{}
	placeholderJPG, err := composeShareCardJPEG(env.cat, projNoFallback)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(cardRec.Body.Bytes(), placeholderJPG) {
		t.Fatal("share card JPEG matched placeholder instead of drawing fallback ReferenceEdition cover")
	}
	if hits := remoteHits.Load(); hits != 0 {
		t.Fatalf("share fallback made %d outbound HTTP calls, want 0", hits)
	}
}

// Regression test for Astra 6.3 P2 #4:
// When DisableRemoteCoverFetch is true, remote edition/candidate listings
// suppress uncached /covers/preview/{id} image URLs so templates render clean
// placeholder markup instead of 404 broken images.
func TestStage4Slice2bQuietModeSuppressesUncachedPreviewImages(t *testing.T) {
	var coverPreviewHits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "openlibrary.local.test" && strings.HasSuffix(r.URL.Path, "/editions.json") {
				body := `{"entries":[{"key":"/books/OL42199M","title":"Quiet Editions Test","covers":[999111],"number_of_pages":310}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			}
			coverPreviewHits.Add(1)
			t.Errorf("unexpected outbound cover HTTP request to %s", r.URL.String())
			return nil, errors.New("cover HTTP forbidden in quiet mode")
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true})
	cat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:                filepath.Join(env.dir, "covers"),
		OpenLibraryBaseURL:      "http://openlibrary.local.test",
		CoversBaseURL:           "http://covers.local.test",
		HTTPClient:              client,
		DisableRemote:           false,
		DisableRemoteCoverFetch: true,
	})
	t.Cleanup(func() { _ = cat.Close() })
	env.cat = cat
	env.srv.cat = cat

	alice, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "previewquiet",
		Email:    "previewquiet@example.test",
		Password: "password1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"previewquiet"},
		"password":   {"password1234"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL42199W",
		Title:   "Quiet Editions Test",
		Authors: []string{"Author"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.PutWorkMeta(model.WorkMeta{WorkID: work.ID, Description: "Test description."}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{
		WorkID: work.ID,
		Status: model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	rec := env.get(fmt.Sprintf("/book/%d?editions=1", work.ID), sid, nojs)
	assertStrictZeroJSAndCSP(t, "/book/editions", rec, true)
	body := rec.Body.String()
	if strings.Contains(body, "/covers/preview/999111") {
		t.Fatalf("GET /book/%d?editions=1 emitted uncached /covers/preview/999111 in quiet mode", work.ID)
	}
	if !strings.Contains(body, "No cover") {
		t.Fatalf("GET /book/%d?editions=1 missing clean 'No cover' placeholder in quiet mode", work.ID)
	}

	// Direct GET /covers/preview/999111 returns 404 without outbound HTTP.
	prevRec := env.get("/covers/preview/999111", sid)
	if prevRec.Code != http.StatusNotFound {
		t.Fatalf("GET /covers/preview/999111 in quiet mode = %d, want 404", prevRec.Code)
	}
	if hits := coverPreviewHits.Load(); hits != 0 {
		t.Fatalf("quiet mode preview made %d outbound cover HTTP calls, want 0", hits)
	}
}
