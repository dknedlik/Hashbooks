package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func registerAndLogin(t *testing.T, env *testEnv, handle, email string) (*http.Cookie, uint32) {
	t.Helper()
	u, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   handle,
		Email:    email,
		Password: "strong password 123",
	})
	if err != nil {
		t.Fatalf("RegisterLocal(%s): %v", handle, err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {handle},
		"password":   {"strong password 123"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatalf("missing session cookie for %s", handle)
	}
	return sid, u.ID
}

func sessionCSRF(t *testing.T, env *testEnv, sid *http.Cookie, action string) string {
	t.Helper()
	sess, _, err := env.svc.AuthenticateSession(sid.Value)
	if err != nil {
		t.Fatalf("AuthenticateSession: %v", err)
	}
	return service.SignCSRF(sess.CSRFSecret, action)
}

func TestStage4Slice4aL2PrefillUserLocalAddAndCrossTenantIsolation(t *testing.T) {
	arch := buildMiniL2Archive(t)
	var httpCalls atomic.Int64
	env, aliceSID, aliceID := newL2TestEnv(t, arch, false, &httpCalls)
	bobSID, bobID := registerAndLogin(t, env, "bob", "bob@example.com")
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Seed one unrelated global L1 work to measure global L1 counts before/after.
	globalWork, err := env.st.PutWork(model.Work{
		Key:     "/works/OL90001W",
		Title:   "Existing Global Work",
		Authors: []string{"Global Author"},
		Year:    1990,
	})
	if err != nil {
		t.Fatalf("PutWork global: %v", err)
	}
	if _, err := env.st.PutEdition(model.Edition{
		WorkID: globalWork.ID,
		Title:  "Existing Global Work",
		Format: model.FormatHardcover,
		Flags:  model.EditionFlagReference,
	}); err != nil {
		t.Fatalf("PutEdition global: %v", err)
	}
	globalWorksBefore := len(env.st.SearchWorks("", 0))
	globalEdsBefore := len(env.st.ListEditions(globalWork.ID))

	// 1. Strict Zero-JS L2 search on /add renders prefill_l2 link (never auto-materialize form).
	searchRec := env.get("/add?q=Shadow+Wind", aliceSID, nojs)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET /add?q=Shadow+Wind = %d", searchRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "GET /add?q=Shadow+Wind", searchRec, true)
	searchBody := searchRec.Body.String()
	if !strings.Contains(searchBody, "The Shadow of the Wind") || !strings.Contains(searchBody, "Use &amp; edit") {
		t.Fatalf("L2 search missing hit or Zero-JS prefill link:\n%s", searchBody)
	}
	if strings.Contains(searchBody, `name="work_key" value="/works/OL501W"`) {
		t.Fatalf("L2 hit unexpectedly rendered direct POST /add form:\n%s", searchBody)
	}

	// 2. Follow Zero-JS prefill link (GET /add?prefill_l2=...) and verify editable form pre-fill.
	prefillURL := extractPrefillHref(t, searchBody)
	prefillRec := env.get(prefillURL, aliceSID, nojs)
	if prefillRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", prefillURL, prefillRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "GET "+prefillURL, prefillRec, true)
	prefillBody := prefillRec.Body.String()
	for _, want := range []string{
		`Pre-filled from Open Library archive (/works/OL501W)`,
		`name="l2_work_key" value="/works/OL501W"`,
		`value="The Shadow of the Wind"`,
		`value="Carlos Ruiz Zafón"`,
		`value="9780143034902"`,
		`value="2001"`,
		`value="487"`,
	} {
		if !strings.Contains(prefillBody, want) {
			t.Fatalf("prefill form missing %q:\n%s", want, prefillBody)
		}
	}

	// 3. Alice edits the messy metadata (title + pages) and saves via POST /add/manual.
	manualCSRF := extractCSRFForAction(t, prefillBody, "/add/manual")
	saveRec := env.postForm("/add/manual", url.Values{
		"csrf":        {manualCSRF},
		"title":       {"The Shadow of the Wind (Edited)"},
		"authors":     {"Carlos Ruiz Zafón"},
		"isbn":        {"9780143034902"},
		"year":        {"2001"},
		"pages":       {"512"},
		"format":      {"paperback"},
		"status":      {"reading"},
		"l2_work_key": {"/works/OL501W"},
	}, aliceSID)
	if saveRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /add/manual = %d, want 303", saveRec.Code)
	}
	loc := saveRec.Header().Get("Location")
	wid64, err := strconv.ParseUint(strings.TrimPrefix(loc, "/book/"), 10, 32)
	if err != nil || wid64 == 0 {
		t.Fatalf("unexpected Location %q", loc)
	}
	privateWorkID := uint32(wid64)

	// 4. Verify user-local ownership + zero global L1 mutation.
	if got := len(env.st.SearchWorks("", 0)); got != globalWorksBefore {
		t.Fatalf("global L1 work count changed: got %d, want %d", got, globalWorksBefore)
	}
	if got := len(env.st.ListEditions(globalWork.ID)); got != globalEdsBefore {
		t.Fatalf("global L1 edition count changed: got %d, want %d", got, globalEdsBefore)
	}
	if _, ok := env.st.FindWorkByKey("/works/OL501W"); ok {
		t.Fatal("/works/OL501W unexpectedly materialized into global L1")
	}
	if _, ok := env.st.GetWork(privateWorkID); ok {
		t.Fatalf("private work %d leaked to unscoped GetWork", privateWorkID)
	}
	privWork, ok := env.st.GetWorkForUser(privateWorkID, aliceID)
	if !ok || privWork.OwnerUserID != aliceID || privWork.Title != "The Shadow of the Wind (Edited)" {
		t.Fatalf("GetWorkForUser(alice) = (%+v, %v)", privWork, ok)
	}
	if _, ok := env.st.GetWorkForUser(privateWorkID, bobID); ok {
		t.Fatalf("GetWorkForUser(bob) leaked Alice's private work %d", privateWorkID)
	}
	aliceEds := env.st.ListEditionsForUser(privateWorkID, aliceID)
	if len(aliceEds) != 1 || aliceEds[0].OwnerUserID != aliceID || aliceEds[0].Flags != model.EditionFlagReference || aliceEds[0].PageCount != 512 {
		t.Fatalf("Alice private editions = %+v, want 1 owner ReferenceEdition with 512 pages", aliceEds)
	}
	privateEdID := aliceEds[0].ID
	if _, ok := env.st.GetEdition(privateEdID); ok {
		t.Fatalf("private edition %d leaked to unscoped GetEdition", privateEdID)
	}

	// 5. Verify SubmissionNewWork queued with l2_work_key provenance and edited fields.
	subs := env.st.ListUserCatalogSubmissions(aliceID)
	if len(subs) != 1 {
		t.Fatalf("ListUserCatalogSubmissions(alice) len = %d, want 1: %+v", len(subs), subs)
	}
	sub := subs[0]
	if sub.Kind != model.SubmissionNewWork || sub.Status != model.SubmissionOpen || sub.WorkID != privateWorkID || sub.EditionID != privateEdID {
		t.Fatalf("unexpected SubmissionNewWork: %+v", sub)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(sub.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal PayloadJSON %q: %v", sub.PayloadJSON, err)
	}
	if payload["l2_work_key"] != "/works/OL501W" || payload["title"] != "The Shadow of the Wind (Edited)" || payload["pages"] != float64(512) {
		t.Fatalf("unexpected SubmissionNewWork payload: %+v", payload)
	}

	// 6. Owner (Alice) can view /book/{id}, /covers/work/{id}, /covers/edition/{edID}, and /shelf cleanly.
	aliceBook := env.get(fmt.Sprintf("/book/%d", privateWorkID), aliceSID, nojs)
	if aliceBook.Code != http.StatusOK {
		t.Fatalf("Alice GET /book/%d = %d, want 200", privateWorkID, aliceBook.Code)
	}
	assertStrictZeroJSAndCSP(t, "Alice private book", aliceBook, true)
	if !strings.Contains(aliceBook.Body.String(), "The Shadow of the Wind (Edited)") || !strings.Contains(aliceBook.Body.String(), "512 pages") {
		t.Fatalf("Alice book page missing edited metadata")
	}
	aliceWorkCov := env.get(fmt.Sprintf("/covers/work/%d", privateWorkID), aliceSID)
	if aliceWorkCov.Code != http.StatusOK || !strings.Contains(aliceWorkCov.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("Alice GET /covers/work/%d = %d CT=%q, want 200 svg", privateWorkID, aliceWorkCov.Code, aliceWorkCov.Header().Get("Content-Type"))
	}
	if cc := aliceWorkCov.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Alice private work cover Cache-Control = %q, want private, no-store", cc)
	}
	aliceEdCov := env.get(fmt.Sprintf("/covers/edition/%d", privateEdID), aliceSID)
	if aliceEdCov.Code != http.StatusOK || !strings.Contains(aliceEdCov.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("Alice GET /covers/edition/%d = %d CT=%q, want 200 svg", privateEdID, aliceEdCov.Code, aliceEdCov.Header().Get("Content-Type"))
	}
	if cc := aliceEdCov.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Alice private edition cover Cache-Control = %q, want private, no-store", cc)
	}
	aliceShelf := env.get("/shelf", aliceSID, nojs)
	if aliceShelf.Code != http.StatusOK || !strings.Contains(aliceShelf.Body.String(), "The Shadow of the Wind (Edited)") {
		t.Fatalf("Alice /shelf missing newly created private book")
	}

	// 7. Cross-tenant isolation: Bob & Anonymous get 404 (fail closed, private, no-store, zero leakage).
	if rec := env.get(fmt.Sprintf("/book/%d", privateWorkID), bobSID); rec.Code != http.StatusNotFound {
		t.Fatalf("Bob GET /book/%d = %d, want 404", privateWorkID, rec.Code)
	}
	if rec := env.get(fmt.Sprintf("/covers/work/%d", privateWorkID), bobSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Bob GET /covers/work/%d = %d CC=%q, want 404 private, no-store", privateWorkID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := env.get(fmt.Sprintf("/covers/edition/%d", privateEdID), bobSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Bob GET /covers/edition/%d = %d CC=%q, want 404 private, no-store", privateEdID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := env.get(fmt.Sprintf("/covers/work/%d", privateWorkID)); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Anon GET /covers/work/%d = %d CC=%q, want 404 no-store", privateWorkID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := env.get(fmt.Sprintf("/covers/edition/%d", privateEdID)); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Anon GET /covers/edition/%d = %d CC=%q, want 404 private, no-store", privateEdID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	bobEdNewCSRF := sessionCSRF(t, env, bobSID, fmt.Sprintf("book:%d:edition:new", privateWorkID))
	if rec := env.postForm(fmt.Sprintf("/book/%d/edition/new", privateWorkID), url.Values{
		"csrf":   {bobEdNewCSRF},
		"title":  {"Bob Intrusion"},
		"format": {"ebook"},
	}, bobSID); rec.Code != http.StatusNotFound {
		t.Fatalf("Bob POST /book/%d/edition/new = %d, want 404", privateWorkID, rec.Code)
	}
	bobFmtCSRF := sessionCSRF(t, env, bobSID, fmt.Sprintf("book:%d:format", privateWorkID))
	if rec := env.postForm(fmt.Sprintf("/book/%d/format", privateWorkID), url.Values{
		"csrf":   {bobFmtCSRF},
		"format": {"audiobook"},
	}, bobSID); rec.Code != http.StatusNotFound {
		t.Fatalf("Bob POST /book/%d/format = %d, want 404", privateWorkID, rec.Code)
	}

	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("expected 0 remote HTTP calls, got %d", got)
	}
}

func TestStage4Slice4aAddMyEditionOnLockedClassicAndIsolation(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	bobSID, bobID := registerAndLogin(t, env, "bob", "bob@example.com")
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Create a WorkFlagCoverLocked global classic with a cached ReferenceEdition JPEG cover.
	refBytes := makeTestCoverJPEG(t, color.RGBA{R: 35, G: 85, B: 155, A: 255})
	refSHA := writeCoverFixtureFile(t, env.cat, env.dir, refBytes)

	classic, err := env.st.PutWork(model.Work{
		Key:         "/works/OL77777W",
		Title:       "Pride and Prejudice",
		Authors:     []string{"Jane Austen"},
		Year:        1813,
		MedianPages: 432,
		Flags:       model.WorkFlagCoverLocked,
	})
	if err != nil {
		t.Fatalf("PutWork classic: %v", err)
	}
	refEd, err := env.st.PutEdition(model.Edition{
		WorkID:      classic.ID,
		Title:       "Pride and Prejudice",
		Format:      model.FormatHardcover,
		PageCount:   432,
		PublishYear: 1813,
		CoverSHA256: refSHA,
		Flags:       model.EditionFlagReference,
	})
	if err != nil {
		t.Fatalf("PutEdition ref: %v", err)
	}

	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: classic.ID, EditionID: refEd.ID, Status: model.StatusReading}); err != nil {
		t.Fatalf("AddBook alice: %v", err)
	}
	if _, err := env.svc.AddBook(bobID, service.AddBookInput{WorkID: classic.ID, EditionID: refEd.ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook bob: %v", err)
	}
	// Set a book-level FormatOverride first to confirm creating a concrete-format edition clears it.
	if err := env.svc.SetUserBookFormatOverride(aliceID, classic.ID, model.FormatPaperback); err != nil {
		t.Fatalf("SetUserBookFormatOverride: %v", err)
	}

	bookPath := fmt.Sprintf("/book/%d", classic.ID)
	bookRec := env.get(bookPath, aliceSID, nojs)
	if bookRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", bookPath, bookRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "GET "+bookPath, bookRec, true)
	bookBody := bookRec.Body.String()
	if !strings.Contains(bookBody, "Add my edition") {
		t.Fatalf("book page missing 'Add my edition' drawer")
	}

	// Reject bad CSRF with 403.
	if badRec := env.postForm(bookPath+"/edition/new", url.Values{
		"csrf":   {"invalid-token"},
		"format": {"audiobook"},
	}, aliceSID); badRec.Code != http.StatusForbidden {
		t.Fatalf("invalid CSRF POST /edition/new = %d, want 403", badRec.Code)
	}

	// Reject invalid ISBN cleanly without creating an edition.
	edNewCSRF := extractCSRFForAction(t, bookBody, bookPath+"/edition/new")
	badISBNRec := env.postForm(bookPath+"/edition/new", url.Values{
		"csrf":   {edNewCSRF},
		"format": {"audiobook"},
		"isbn":   {"not-a-valid-isbn"},
	}, aliceSID)
	if badISBNRec.Code != http.StatusSeeOther {
		t.Fatalf("invalid ISBN POST /edition/new = %d, want 303", badISBNRec.Code)
	}
	if len(env.st.ListEditionsForUser(classic.ID, aliceID)) != 1 {
		t.Fatalf("invalid ISBN unexpectedly created an edition")
	}

	// Submit Alice's user-local Audiobook EditionDelta.
	createRec := env.postForm(bookPath+"/edition/new", url.Values{
		"csrf":          {edNewCSRF},
		"title":         {"Pride and Prejudice (Rosamund Pike Audio)"},
		"format":        {"audiobook"},
		"asin":          {"B012345678"},
		"audio_hours":   {"15"},
		"audio_minutes": {"30"},
		"publisher":     {"Audible Studios"},
		"publish_year":  {"2015"},
		"abridged":      {"unabridged"},
		"language":      {"eng"},
		"narrator":      {"Rosamund Pike"},
		"translator":    {"Alice Note Translator"},
	}, aliceSID)
	if createRec.Code != http.StatusSeeOther || createRec.Header().Get("Location") != bookPath {
		t.Fatalf("POST %s/edition/new = %d loc=%q, want 303 %s", bookPath, createRec.Code, createRec.Header().Get("Location"), bookPath)
	}

	// Verify global L1 ReferenceEdition and global edition list are completely untouched.
	globalEds := env.st.ListEditions(classic.ID)
	if len(globalEds) != 1 || globalEds[0].ID != refEd.ID || globalEds[0].CoverSHA256 != refSHA || globalEds[0].Flags != model.EditionFlagReference {
		t.Fatalf("global editions mutated: %+v", globalEds)
	}

	// Verify Alice's new EditionDelta + UserBook switch + cleared FormatOverride.
	aliceDetail, err := env.svc.GetBookDetail(aliceID, classic.ID)
	if err != nil {
		t.Fatalf("GetBookDetail(alice): %v", err)
	}
	deltaID := aliceDetail.UserBook.EditionID
	if deltaID == 0 || deltaID == refEd.ID {
		t.Fatalf("Alice UserBook did not switch to new edition: edID=%d refEd=%d", deltaID, refEd.ID)
	}
	deltaEd, ok := env.st.GetEditionForUser(deltaID, aliceID)
	if !ok {
		t.Fatalf("GetEditionForUser(alice, %d) not found", deltaID)
	}
	if deltaEd.OwnerUserID != aliceID || deltaEd.Flags != model.EditionFlagDelta {
		t.Fatalf("delta edition ownership/flags = (owner=%d flags=%d), want (%d, %d)", deltaEd.OwnerUserID, deltaEd.Flags, aliceID, model.EditionFlagDelta)
	}
	if deltaEd.Format != model.FormatAudiobook || deltaEd.AudioSeconds != 15*3600+30*60 || deltaEd.Abridged != model.AbridgedUnabridged || deltaEd.ASIN != "B012345678" || deltaEd.Publisher != "Audible Studios" {
		t.Fatalf("delta edition fields unexpected: %+v", deltaEd)
	}
	if len(deltaEd.Contributors) != 2 || deltaEd.Contributors[0].Name != "Rosamund Pike" || deltaEd.Contributors[0].Role != "Narrator" {
		t.Fatalf("delta contributors unexpected: %+v", deltaEd.Contributors)
	}
	if aliceDetail.FormatOverride != model.FormatUnknown || aliceDetail.Format != model.FormatAudiobook {
		t.Fatalf("Alice format state = (eff=%v override=%v), want (audiobook, unknown)", aliceDetail.Format, aliceDetail.FormatOverride)
	}

	// Verify SubmissionNewEdition queued for Alice.
	subs := env.st.ListUserCatalogSubmissions(aliceID)
	if len(subs) != 1 || subs[0].Kind != model.SubmissionNewEdition || subs[0].WorkID != classic.ID || subs[0].EditionID != deltaID {
		t.Fatalf("SubmissionNewEdition = %+v", subs)
	}
	if !strings.Contains(subs[0].PayloadJSON, "Rosamund Pike") || !strings.Contains(subs[0].PayloadJSON, "B012345678") {
		t.Fatalf("SubmissionNewEdition payload missing expected fields: %s", subs[0].PayloadJSON)
	}

	// Verify Alice's cover endpoint for the delta inherits the locked ReferenceEdition JPEG (private, no-store).
	aliceDeltaCov := env.get(fmt.Sprintf("/covers/edition/%d", deltaID), aliceSID)
	if aliceDeltaCov.Code != http.StatusOK || aliceDeltaCov.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(aliceDeltaCov.Body.Bytes(), refBytes) {
		t.Fatalf("Alice GET /covers/edition/%d = %d CT=%q len=%d, want inherited JPEG", deltaID, aliceDeltaCov.Code, aliceDeltaCov.Header().Get("Content-Type"), aliceDeltaCov.Body.Len())
	}
	if cc := aliceDeltaCov.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("private delta cover Cache-Control = %q, want private, no-store", cc)
	}

	// Verify Bob and Anonymous get 404 (private, no-store) on Alice's private delta cover, and Bob never sees Alice's edition on /book/{classic}.
	if rec := env.get(fmt.Sprintf("/covers/edition/%d", deltaID), bobSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Bob GET /covers/edition/%d = %d CC=%q, want 404 private, no-store", deltaID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := env.get(fmt.Sprintf("/covers/edition/%d", deltaID)); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Anon GET /covers/edition/%d = %d CC=%q, want 404 private, no-store", deltaID, rec.Code, rec.Header().Get("Cache-Control"))
	}
	bobBook := env.get(bookPath, bobSID, nojs)
	if bobBook.Code != http.StatusOK {
		t.Fatalf("Bob GET %s = %d", bookPath, bobBook.Code)
	}
	bobBody := bobBook.Body.String()
	for _, forbid := range []string{"Rosamund Pike", "B012345678", "(My edition)"} {
		if strings.Contains(bobBody, forbid) {
			t.Fatalf("Bob's /book/%d leaked Alice's private delta (%q)", classic.ID, forbid)
		}
	}
	if _, after, ok := strings.Cut(bobBody, `name="edition_id"`); ok {
		if selBody, _, ok := strings.Cut(after, `</select>`); ok {
			if strings.Contains(selBody, fmt.Sprintf(`value="%d"`, deltaID)) {
				t.Fatalf("Bob's edition selector leaked Alice's private delta ID %d:\n%s", deltaID, selBody)
			}
		}
	}
	if bobEds := env.st.ListEditionsForUser(classic.ID, bobID); len(bobEds) != 1 || bobEds[0].ID != refEd.ID {
		t.Fatalf("Bob ListEditionsForUser = %+v, want only refEd %d", bobEds, refEd.ID)
	}
}

func TestStage4Slice4aFormatOverrideUIAndPRGRoundTrip(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, err := env.st.PutWork(model.Work{Key: "/works/OL88888W", Title: "Dune", Authors: []string{"Frank Herbert"}, Year: 1965})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{WorkID: work.ID, Title: "Dune", Format: model.FormatHardcover, PageCount: 412, Flags: model.EditionFlagReference})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}

	bookPath := fmt.Sprintf("/book/%d", work.ID)
	rec0 := env.get(bookPath, aliceSID, nojs)
	if rec0.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", bookPath, rec0.Code)
	}
	assertStrictZeroJSAndCSP(t, "GET "+bookPath, rec0, true)
	body0 := rec0.Body.String()
	if !strings.Contains(body0, `<span class="badge">Hardcover</span>`) {
		t.Fatalf("expected initial Hardcover badge on book page")
	}

	// Reject invalid CSRF.
	if badCSRF := env.postForm(bookPath+"/format", url.Values{"csrf": {"bad"}, "format": {"audiobook"}}, aliceSID); badCSRF.Code != http.StatusForbidden {
		t.Fatalf("invalid CSRF POST /format = %d, want 403", badCSRF.Code)
	}

	// Set FormatOverride -> Audiobook via PRG.
	fmtCSRF := extractCSRFForAction(t, body0, bookPath+"/format")
	setRec := env.postForm(bookPath+"/format", url.Values{"csrf": {fmtCSRF}, "format": {"audiobook"}}, aliceSID)
	if setRec.Code != http.StatusSeeOther || setRec.Header().Get("Location") != bookPath {
		t.Fatalf("POST /format audiobook = %d loc=%q", setRec.Code, setRec.Header().Get("Location"))
	}

	rec1 := env.get(bookPath, aliceSID, nojs)
	assertStrictZeroJSAndCSP(t, "GET "+bookPath+" after format override", rec1, true)
	if !strings.Contains(rec1.Body.String(), `<span class="badge">Audiobook (custom)</span>`) {
		t.Fatalf("expected 'Audiobook (custom)' badge after override:\n%s", rec1.Body.String())
	}
	shelfAudio := env.get("/shelf?format=audiobook", aliceSID, nojs)
	if shelfAudio.Code != http.StatusOK || !strings.Contains(shelfAudio.Body.String(), "Dune") {
		t.Fatalf("GET /shelf?format=audiobook did not reflect FormatOverride")
	}

	// Invalid format enum redirects with error flash and leaves override intact.
	badEnumRec := env.postForm(bookPath+"/format", url.Values{"csrf": {fmtCSRF}, "format": {"laserdisc"}}, aliceSID)
	if badEnumRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /format invalid enum = %d, want 303", badEnumRec.Code)
	}
	detAfterBad, err := env.svc.GetBookDetail(aliceID, work.ID)
	if err != nil || detAfterBad.FormatOverride != model.FormatAudiobook {
		t.Fatalf("invalid enum clobbered FormatOverride: %+v err=%v", detAfterBad.FormatOverride, err)
	}

	// Clear FormatOverride back to edition default (empty value).
	clearRec := env.postForm(bookPath+"/format", url.Values{"csrf": {fmtCSRF}, "format": {""}}, aliceSID)
	if clearRec.Code != http.StatusSeeOther || clearRec.Header().Get("Location") != bookPath {
		t.Fatalf("POST /format clear = %d loc=%q", clearRec.Code, clearRec.Header().Get("Location"))
	}
	rec2 := env.get(bookPath, aliceSID, nojs)
	if !strings.Contains(rec2.Body.String(), `<span class="badge">Hardcover</span>`) || strings.Contains(rec2.Body.String(), "Audiobook (custom)") {
		t.Fatalf("expected Hardcover default badge after clearing FormatOverride")
	}
	detCleared, err := env.svc.GetBookDetail(aliceID, work.ID)
	if err != nil || detCleared.FormatOverride != model.FormatUnknown || detCleared.Format != model.FormatHardcover {
		t.Fatalf("after clear: format=(%v, override=%v) err=%v", detCleared.Format, detCleared.FormatOverride, err)
	}
}

func TestStage4Slice4aSubmissionLimitDoesNotBlockUserCreates(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")

	work, err := env.st.PutWork(model.Work{Key: "/works/OL55555W", Title: "Foundation", Authors: []string{"Isaac Asimov"}, Year: 1951})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: work.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}

	// Fill Alice's open submission cap so subsequent CreateCatalogSubmission returns ErrSubmissionLimit.
	for i := range store.MaxOpenUserSubmissions {
		if _, err := env.st.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      aliceID,
			Kind:        model.SubmissionNewWork,
			Status:      model.SubmissionOpen,
			PayloadJSON: fmt.Sprintf(`{"seed":%d}`, i),
			CreatedAt:   env.now.Unix(),
			UpdatedAt:   env.now.Unix(),
		}); err != nil {
			t.Fatalf("seed submission %d: %v", i, err)
		}
	}

	// Manual add must still succeed cleanly!
	manualCSRF := sessionCSRF(t, env, aliceSID, "add_manual")
	manualRec := env.postForm("/add/manual", url.Values{
		"csrf":    {manualCSRF},
		"title":   {"My Private Monograph"},
		"authors": {"A. Scholar"},
		"status":  {"tbr"},
	}, aliceSID)
	if manualRec.Code != http.StatusSeeOther || !strings.HasPrefix(manualRec.Header().Get("Location"), "/book/") {
		t.Fatalf("POST /add/manual at submission limit = %d loc=%q, want 303 /book/<id>", manualRec.Code, manualRec.Header().Get("Location"))
	}

	// Add my edition must also still succeed cleanly!
	edNewCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:edition:new", work.ID))
	edRec := env.postForm(fmt.Sprintf("/book/%d/edition/new", work.ID), url.Values{
		"csrf":   {edNewCSRF},
		"format": {"ebook"},
	}, aliceSID)
	if edRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /book/%d/edition/new at submission limit = %d, want 303", work.ID, edRec.Code)
	}
	if len(env.st.ListEditionsForUser(work.ID, aliceID)) != 1 {
		t.Fatalf("expected user edition to be created despite ErrSubmissionLimit")
	}
}

func TestStage4Slice4aServiceCreateUserEditionFlagsOnPrivateWork(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	_, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	_, bobID := registerAndLogin(t, env, "bob", "bob@example.com")

	created, err := env.svc.CreateUserWorkAndAdd(aliceID, service.CreateUserWorkAndAddInput{
		Title:     "Private Novel",
		Authors:   []string{"Local Author"},
		Format:    model.FormatPaperback,
		PageCount: 250,
		Status:    model.StatusTBR,
	})
	if err != nil {
		t.Fatalf("CreateUserWorkAndAdd: %v", err)
	}
	if created.Work.OwnerUserID != aliceID || created.Edition.OwnerUserID != aliceID || created.Edition.Flags != model.EditionFlagReference {
		t.Fatalf("unexpected created work/edition: %+v", created)
	}

	// Adding a second edition to Alice's private work sets Flags=0 (not EditionFlagDelta, not EditionFlagReference).
	ed2, err := env.svc.CreateUserEdition(aliceID, created.Work.ID, service.CreateUserEditionInput{
		Title:        "Private Novel Audio",
		Format:       model.FormatAudiobook,
		AudioSeconds: 36000,
		Narrator:     "Jane Voice",
	})
	if err != nil {
		t.Fatalf("CreateUserEdition on private work: %v", err)
	}
	if ed2.OwnerUserID != aliceID || ed2.Flags != 0 {
		t.Fatalf("second edition on private work = (owner=%d flags=%d), want (%d, 0)", ed2.OwnerUserID, ed2.Flags, aliceID)
	}

	// Bob cannot create an edition on Alice's private work (ErrNotFound).
	if _, err := env.svc.CreateUserEdition(bobID, created.Work.ID, service.CreateUserEditionInput{
		Format: model.FormatEbook,
	}); err != service.ErrNotFound {
		t.Fatalf("Bob CreateUserEdition on Alice's private work err = %v, want ErrNotFound", err)
	}
}

func TestStage4Slice4aL2ExistingWorkAndMismatchedWorkIDNoL1Mutation(t *testing.T) {
	arch := buildMiniL2Archive(t)
	var httpCalls atomic.Int64
	env, aliceSID, aliceID := newL2TestEnv(t, arch, false, &httpCalls)

	// Seed global L1 work matching /works/OL501W (with a different global edition, NOT ISBN 9780143034902)
	// and a second unrelated global work /works/OL99999W.
	w501, err := env.st.PutWork(model.Work{
		Key:     "/works/OL501W",
		Title:   "The Shadow of the Wind",
		Authors: []string{"Carlos Ruiz Zafón"},
		Year:    2001,
	})
	if err != nil {
		t.Fatal(err)
	}
	ref501, err := env.st.PutEdition(model.Edition{
		WorkID: w501.ID,
		Title:  "The Shadow of the Wind",
		Format: model.FormatHardcover,
		Flags:  model.EditionFlagReference,
	})
	if err != nil {
		t.Fatal(err)
	}
	wOther, err := env.st.PutWork(model.Work{
		Key:     "/works/OL99999W",
		Title:   "Unrelated Work",
		Authors: []string{"Other Author"},
		Year:    1999,
	})
	if err != nil {
		t.Fatal(err)
	}

	// (a) L2 ISBN search hits existing global L1 work w501 -> POST /add creates user-local EditionDelta
	// and leaves global L1 edition count strictly unchanged (still 1: ref501).
	isbnRec := env.get("/add?q=9780143034902", aliceSID)
	if isbnRec.Code != http.StatusOK || !strings.Contains(isbnRec.Body.String(), "The Shadow of the Wind") {
		t.Fatalf("GET /add?q=9780143034902 = %d", isbnRec.Code)
	}
	addCSRF := sessionCSRF(t, env, aliceSID, "add")
	addRec := env.postForm("/add", url.Values{
		"csrf":        {addCSRF},
		"work_id":     {fmt.Sprintf("%d", w501.ID)},
		"work_key":    {"/works/OL501W"},
		"edition_key": {"/books/OL601M"},
		"isbn":        {"9780143034902"},
		"status":      {"tbr"},
	}, aliceSID)
	if addRec.Code != http.StatusSeeOther || addRec.Header().Get("Location") != fmt.Sprintf("/book/%d", w501.ID) {
		t.Fatalf("POST /add L2 ISBN on existing global work = %d loc=%q", addRec.Code, addRec.Header().Get("Location"))
	}
	if globalEds := env.st.ListEditions(w501.ID); len(globalEds) != 1 || globalEds[0].ID != ref501.ID {
		t.Fatalf("global L1 editions mutated: %+v, want only ref501", globalEds)
	}
	aliceEds := env.st.ListEditionsForUser(w501.ID, aliceID)
	if len(aliceEds) != 2 {
		t.Fatalf("Alice editions = %d, want 2 (global ref + private delta)", len(aliceEds))
	}
	var foundDelta bool
	for _, ed := range aliceEds {
		if ed.OwnerUserID == aliceID && ed.Flags == model.EditionFlagDelta && ed.OpenLibraryKey == "/books/OL601M" && ed.ISBN13 == "9780143034902" {
			foundDelta = true
		}
	}
	if !foundDelta {
		t.Fatalf("expected user-local EditionDelta for /books/OL601M: %+v", aliceEds)
	}

	// (b) Crafted POST /add with mismatched work_id (wOther) + work_key (/works/OL501W) or edition_key (/books/OL601M)
	// must reject BEFORE any write, leaving both global L1 and Alice's shelf/editions untouched.
	for _, tc := range []struct {
		name string
		vals url.Values
	}{
		{
			name: "mismatched_work_key",
			vals: url.Values{
				"csrf":     {addCSRF},
				"work_id":  {fmt.Sprintf("%d", wOther.ID)},
				"work_key": {"/works/OL501W"},
				"status":   {"tbr"},
			},
		},
		{
			name: "mismatched_edition_key_without_work_key",
			vals: url.Values{
				"csrf":        {addCSRF},
				"work_id":     {fmt.Sprintf("%d", wOther.ID)},
				"edition_key": {"/books/OL601M"},
				"status":      {"tbr"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.postForm("/add", tc.vals, aliceSID)
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/add" {
				t.Fatalf("crafted POST /add (%s) = %d loc=%q, want 303 /add", tc.name, rec.Code, rec.Header().Get("Location"))
			}
			if len(env.st.ListEditions(wOther.ID)) != 0 || len(env.st.ListEditionsForUser(wOther.ID, aliceID)) != 0 {
				t.Fatalf("crafted POST /add (%s) wrote editions to wOther", tc.name)
			}
			det, err := env.svc.GetBookDetail(aliceID, wOther.ID)
			if err != nil || det.HasUserBook {
				t.Fatalf("crafted POST /add (%s) added wOther to Alice's shelf: has=%v err=%v", tc.name, det.HasUserBook, err)
			}
		})
	}

	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP calls, got %d", got)
	}
}

func TestStage4Slice4aStrictValidationOverflowGuardAndLosslessContributors(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")

	work, err := env.st.PutWork(model.Work{Key: "/works/OL66666W", Title: "Audio Bounds Book", Authors: []string{"Test Author"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: work.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}

	manualCSRF := sessionCSRF(t, env, aliceSID, "add_manual")
	// 1. Strict /add/manual validation rejects malformed inputs with 400 and preserves form values (including 71582789 overflow guard!).
	for _, tc := range []struct {
		name  string
		field string
		val   string
	}{
		{"audio_minutes_uint32_wrap", "audio_minutes", "71582789"},
		{"invalid_year", "year", "notayear"},
		{"invalid_pages", "pages", "-5"},
		{"invalid_isbn", "isbn", "12345"},
		{"invalid_format", "format", "betamax"},
	} {
		t.Run("manual_"+tc.name, func(t *testing.T) {
			vals := url.Values{
				"csrf":    {manualCSRF},
				"title":   {"Preserved Title " + tc.name},
				"authors": {"Jane Author"},
				"status":  {"tbr"},
			}
			vals.Set(tc.field, tc.val)
			rec := env.postForm("/add/manual", vals, aliceSID)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST /add/manual (%s) = %d, want 400", tc.name, rec.Code)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "Preserved Title "+tc.name) {
				t.Fatalf("POST /add/manual (%s) did not preserve form title on validation error", tc.name)
			}
		})
	}

	// 2. /book/{id}/edition/new rejects 71582789 minutes without creating an edition.
	edNewCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:edition:new", work.ID))
	ovRec := env.postForm(fmt.Sprintf("/book/%d/edition/new", work.ID), url.Values{
		"csrf":          {edNewCSRF},
		"format":        {"audiobook"},
		"audio_minutes": {"71582789"},
	}, aliceSID)
	if ovRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /edition/new overflow minutes = %d, want 303", ovRec.Code)
	}
	if len(env.st.ListEditionsForUser(work.ID, aliceID)) != 0 {
		t.Fatal("overflow audio_minutes unexpectedly created an edition")
	}

	// 3. Lossless contributor names containing commas ("Smith, Jane") via narrator/translator.
	okRec := env.postForm(fmt.Sprintf("/book/%d/edition/new", work.ID), url.Values{
		"csrf":       {edNewCSRF},
		"format":     {"audiobook"},
		"narrator":   {"Smith, Jane; Doe, John"},
		"translator": {"Le Guin, Ursula K."},
	}, aliceSID)
	if okRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /edition/new lossless contributors = %d, want 303", okRec.Code)
	}
	eds := env.st.ListEditionsForUser(work.ID, aliceID)
	if len(eds) != 1 || len(eds[0].Contributors) != 3 {
		t.Fatalf("unexpected lossless contributors: %+v", eds)
	}
	if eds[0].Contributors[0].Name != "Smith, Jane" || eds[0].Contributors[0].Role != "Narrator" ||
		eds[0].Contributors[1].Name != "Doe, John" || eds[0].Contributors[1].Role != "Narrator" ||
		eds[0].Contributors[2].Name != "Le Guin, Ursula K." || eds[0].Contributors[2].Role != "Translator" {
		t.Fatalf("comma-containing contributor names were mangled: %+v", eds[0].Contributors)
	}

	// 4. Contributor count (> 20) and field byte-length (> 128 B) bounds enforced by CreateUserEdition.
	tooMany := make([]model.Contributor, 21)
	for i := range tooMany {
		tooMany[i] = model.Contributor{Name: fmt.Sprintf("Person %d", i), Role: "Narrator"}
	}
	if _, err := env.svc.CreateUserEdition(aliceID, work.ID, service.CreateUserEditionInput{
		Format:       model.FormatAudiobook,
		Contributors: tooMany,
	}); err != service.ErrInvalid {
		t.Fatalf("21 contributors err = %v, want ErrInvalid", err)
	}
	if _, err := env.svc.CreateUserEdition(aliceID, work.ID, service.CreateUserEditionInput{
		Format:   model.FormatAudiobook,
		Narrator: strings.Repeat("a", 129),
	}); err != service.ErrInvalid {
		t.Fatalf("129-byte contributor err = %v, want ErrInvalid", err)
	}
}

func TestStage4Slice4aEscapeHeavySubmissionPayloadGuaranteedWithinCap(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	_, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")

	// Escape-heavy string: `<`, `>`, `&`, `"` expand heavily under encoding/json (\u003c etc., 6 bytes per ASCII char!).
	escapeHeavy := strings.Repeat(`<"&>"`, 200)
	created, err := env.svc.CreateUserWorkAndAdd(aliceID, service.CreateUserWorkAndAddInput{
		Title:     escapeHeavy,
		Authors:   []string{escapeHeavy, escapeHeavy, escapeHeavy, escapeHeavy},
		Format:    model.FormatPaperback,
		L2WorkKey: "/works/OL501W",
		Status:    model.StatusTBR,
		Source:    "web_l2_prefill",
	})
	if err != nil {
		t.Fatalf("CreateUserWorkAndAdd escape-heavy: %v", err)
	}
	if _, err := env.svc.CreateUserEdition(aliceID, created.Work.ID, service.CreateUserEditionInput{
		Title:     escapeHeavy,
		Publisher: escapeHeavy,
		Format:    model.FormatAudiobook,
	}); err != nil {
		t.Fatalf("CreateUserEdition escape-heavy: %v", err)
	}
	subs := env.st.ListUserCatalogSubmissions(aliceID)
	if len(subs) != 2 {
		t.Fatalf("expected 2 submissions (new_work + new_edition) despite escape-heavy payload, got %d", len(subs))
	}
	for _, sub := range subs {
		if len(sub.PayloadJSON) == 0 || len(sub.PayloadJSON) > model.MaxSubmissionPayloadBytes {
			t.Fatalf("submission %d payload size = %d, want (0, %d]", sub.ID, len(sub.PayloadJSON), model.MaxSubmissionPayloadBytes)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(sub.PayloadJSON), &parsed); err != nil {
			t.Fatalf("submission %d invalid JSON %q: %v", sub.ID, sub.PayloadJSON, err)
		}
	}
}

func TestStage4Slice4aLookupL2WorkStrictConsistency(t *testing.T) {
	arch := buildMiniL2Archive(t)
	var httpCalls atomic.Int64
	env, _, _ := newL2TestEnv(t, arch, true, &httpCalls)

	// Conflicting workKey (/works/OL502W) + editionKey (/books/OL601M belongs to OL501W) -> ErrConflict.
	if _, _, _, found, err := env.cat.LookupL2Work("/works/OL502W", "/books/OL601M", ""); err != store.ErrConflict || found {
		t.Fatalf("conflicting work+edition = (found=%v, err=%v), want (false, ErrConflict)", found, err)
	}
	// Conflicting editionKey (/books/OL601M) + unrelated ISBN -> ErrConflict.
	if _, _, _, found, err := env.cat.LookupL2Work("/works/OL501W", "/books/OL601M", "9780441172719"); err != store.ErrConflict || found {
		t.Fatalf("conflicting edition+isbn = (found=%v, err=%v), want (false, ErrConflict)", found, err)
	}
	// Malformed editionKey -> ErrInvalid.
	if _, _, _, found, err := env.cat.LookupL2Work("/works/OL501W", "not-an-edition", ""); err != store.ErrInvalid || found {
		t.Fatalf("invalid editionKey = (found=%v, err=%v), want (false, ErrInvalid)", found, err)
	}
	// Valid workKey only falls back to default archive edition cleanly.
	w, ed, _, found, err := env.cat.LookupL2Work("/works/OL501W", "", "")
	if err != nil || !found || w.Key != "/works/OL501W" || ed.OpenLibraryKey != "/books/OL601M" {
		t.Fatalf("valid work-only lookup = (w=%q ed=%q found=%v err=%v)", w.Key, ed.OpenLibraryKey, found, err)
	}
}

func writeCoverFixtureFile(t *testing.T, cat *catalog.Catalog, baseDir string, jpegBytes []byte) [32]byte {
	t.Helper()
	sha := sha256.Sum256(jpegBytes)
	hexStr := fmt.Sprintf("%x", sha)
	shardDir := filepath.Join(baseDir, "covers", hexStr[:2])
	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		t.Fatalf("mkdir shardDir: %v", err)
	}
	dst := filepath.Join(shardDir, hexStr+".jpg")
	if err := os.WriteFile(dst, jpegBytes, 0o644); err != nil {
		t.Fatalf("write cover fixture: %v", err)
	}
	cat.RefreshCoverCache()
	return sha
}
