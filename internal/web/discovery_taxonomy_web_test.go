package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func writeFakeCoverFile(t *testing.T, dir string, data []byte) [32]byte {
	t.Helper()
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, "covers", h[:2])
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, h+".jpg"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return sum
}

// Contract C7: serveEditionCover(..., localOnly=true) checks cached sibling
// editions on the same work on ANY failed local open (zero CoverSHA256 OR stale
// nonzero digest missing on disk) before falling back to SVG, and NEVER
// triggers remote HTTP fetches.
func TestServeEditionCoverLocalOnlySiblingFallback(t *testing.T) {
	var remoteHits atomic.Int32
	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer remoteSrv.Close()

	env := newTestEnv(t, Options{InsecureHTTP: true})
	env.cat = catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:           filepath.Join(env.dir, "covers"),
		OpenLibraryBaseURL: remoteSrv.URL,
		CoversBaseURL:      remoteSrv.URL,
		HTTPClient:         remoteSrv.Client(),
	})
	env.srv.cat = env.cat

	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL7001W",
		Title:   "The Iliad",
		Authors: []string{"Homer"},
		Year:    -750,
	})
	if err != nil {
		t.Fatal(err)
	}

	jpegBytes := []byte("\xff\xd8\xff\xe0sibling-cached-jpeg")
	sibSHA := writeFakeCoverFile(t, env.dir, jpegBytes)
	edDirect, err := env.st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "The Iliad (Cached Sibling)",
		Format:      model.FormatHardcover,
		CoverSHA256: sibSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	recDirect := env.get(fmt.Sprintf("/covers/edition/%d?local=1", edDirect.ID))
	if recDirect.Code != http.StatusOK {
		t.Fatalf("local=1 direct hit status = %d, want 200", recDirect.Code)
	}
	if cc := recDirect.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("local=1 direct hit Cache-Control = %q, want no-cache", cc)
	}
	if etag := recDirect.Header().Get("ETag"); etag != `"`+hex.EncodeToString(sibSHA[:])+`"` {
		t.Fatalf("local=1 direct hit ETag = %q, want %q", etag, `"`+hex.EncodeToString(sibSHA[:])+`"`)
	}

	// Case 1: target edition has zero CoverSHA256 (even with OpenLibraryCoverID set).
	edZero, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "The Iliad (No Local Hash)",
		Format:             model.FormatPaperback,
		OpenLibraryCoverID: 123456,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec1 := env.get(fmt.Sprintf("/covers/edition/%d?local=1", edZero.ID))
	if rec1.Code != http.StatusOK {
		t.Fatalf("local=1 zero hash status = %d, want 200", rec1.Code)
	}
	if ct := rec1.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("local=1 zero hash Content-Type = %q, want image/jpeg", ct)
	}
	if !bytes.Equal(rec1.Body.Bytes(), jpegBytes) {
		t.Fatalf("local=1 zero hash body mismatch")
	}
	if cc := rec1.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("local=1 zero hash Cache-Control = %q, want no-store", cc)
	}
	if etag := rec1.Header().Get("ETag"); etag != "" {
		t.Fatalf("local=1 zero hash ETag = %q, want empty", etag)
	}

	// Case 2: target edition has a stale nonzero CoverSHA256 missing on disk.
	staleSHA := sha256.Sum256([]byte("missing-on-disk-cover"))
	edStale, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "The Iliad (Stale Hash)",
		Format:             model.FormatEbook,
		CoverSHA256:        staleSHA,
		OpenLibraryCoverID: 654321,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec2 := env.get(fmt.Sprintf("/covers/edition/%d?local=1", edStale.ID))
	if rec2.Code != http.StatusOK {
		t.Fatalf("local=1 stale hash status = %d, want 200", rec2.Code)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("local=1 stale hash Content-Type = %q, want image/jpeg", ct)
	}
	if !bytes.Equal(rec2.Body.Bytes(), jpegBytes) {
		t.Fatalf("local=1 stale hash body mismatch")
	}
	if cc := rec2.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("local=1 stale hash Cache-Control = %q, want no-store", cc)
	}
	if etag := rec2.Header().Get("ETag"); etag != "" {
		t.Fatalf("local=1 stale hash ETag = %q, want empty", etag)
	}

	// Case 3: separate work with no cached sibling falls back to SVG without remote hits.
	workAlone, err := env.st.PutWork(model.Work{
		Key:     "/works/OL7002W",
		Title:   "No Sibling Cover",
		Authors: []string{"Author"},
	})
	if err != nil {
		t.Fatal(err)
	}
	edAlone, err := env.st.PutEdition(model.Edition{
		WorkID:             workAlone.ID,
		Title:              "No Sibling Cover",
		Format:             model.FormatPrint,
		CoverSHA256:        staleSHA,
		OpenLibraryCoverID: 999999,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec3 := env.get(fmt.Sprintf("/covers/edition/%d?local=1", edAlone.ID))
	if rec3.Code != http.StatusOK {
		t.Fatalf("local=1 no sibling status = %d, want 200", rec3.Code)
	}
	if ct := rec3.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
		t.Fatalf("local=1 no sibling Content-Type = %q, want image/svg+xml", ct)
	}
	if cc := rec3.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("local=1 no sibling Cache-Control = %q, want no-store", cc)
	}

	if got := remoteHits.Load(); got != 0 {
		t.Fatalf("localOnly=true triggered %d remote Open Library HTTP requests, want 0", got)
	}
}

// Contract C8: Era preset Ancient (-32768..499, displayed BC–499 AD) and
// BC years < -3000 work cleanly in shelf filters, smart shelves, and manual forms.
func TestEraPresetAncientAndDeepBCYears(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"homerfan"},
		"display_name": {"Homer Fan"},
		"email":        {"homer@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Create deep-BC work (-4000 BC) via manual add form.
	addPage := env.get("/add", sid, nojs)
	addCSRF := extractCSRFForAction(t, addPage.Body.String(), "/add/manual")
	manualRec := env.postForm("/add/manual", url.Values{
		"csrf":    {addCSRF},
		"title":   {"Proto-Cuneiform Tablets"},
		"authors": {"Anonymous Scribe"},
		"year":    {"-4000"},
		"status":  {"tbr"},
	}, sid)
	if manualRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /add/manual -4000 = %d, want 303", manualRec.Code)
	}

	// Add an ancient work (-750), a modern work (2024), and an unknown-year work (0).
	wIliad, _ := env.st.PutWork(model.Work{Key: "w:iliad", Title: "The Iliad", Authors: []string{"Homer"}, Year: -750})
	wModern, _ := env.st.PutWork(model.Work{Key: "w:mod", Title: "Modern Essay", Authors: []string{"Jane"}, Year: 2024})
	wUnknown, _ := env.st.PutWork(model.Work{Key: "w:unk", Title: "Undated Fragment", Authors: []string{"Unknown"}, Year: 0})
	for _, wid := range []uint32{wIliad.ID, wModern.ID, wUnknown.ID} {
		if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: wid, Status: model.StatusTBR}); err != nil {
			t.Fatal(err)
		}
	}

	// Filter via Ancient era bounds (-32768..499): includes -4000 and -750, excludes 2024 and 0.
	rec := env.get("/shelf?min_pub_year=-32768&max_pub_year=499", sid, nojs)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Ancient shelf = %d", rec.Code)
	}
	assertStrictZeroJSAndCSP(t, "Ancient shelf", rec, true)
	body := rec.Body.String()
	for _, want := range []string{"Proto-Cuneiform Tablets", "The Iliad", "BC–499 AD"} {
		if !strings.Contains(body, want) {
			t.Errorf("Ancient shelf missing %q", want)
		}
	}
	for _, forbid := range []string{"Modern Essay", "Undated Fragment"} {
		if strings.Contains(body, forbid) {
			t.Errorf("Ancient shelf unexpectedly included %q", forbid)
		}
	}

	// Filter via ?era=ancient convenience param as well.
	eraRec := env.get("/shelf?era=ancient", sid, nojs)
	if eraRec.Code != http.StatusOK || !strings.Contains(eraRec.Body.String(), "Proto-Cuneiform Tablets") ||
		strings.Contains(eraRec.Body.String(), "Modern Essay") {
		t.Fatalf("GET /shelf?era=ancient failed: code=%d", eraRec.Code)
	}

	// Explicit < -3000 bound (-5000..-3500) matches only -4000.
	deepRec := env.get("/shelf?min_pub_year=-5000&max_pub_year=-3500", sid, nojs)
	if deepRec.Code != http.StatusOK || !strings.Contains(deepRec.Body.String(), "Proto-Cuneiform Tablets") ||
		strings.Contains(deepRec.Body.String(), "The Iliad") {
		t.Fatalf("deep BC range failed: code=%d", deepRec.Code)
	}

	// Save Ancient smart shelf (-32768..499) and verify round-trip.
	smartCSRF := extractCSRFForAction(t, body, "/shelf/smart")
	saveRec := env.postForm("/shelf/smart", url.Values{
		"csrf":         {smartCSRF},
		"name":         {"Ancient Classics"},
		"min_pub_year": {"-32768"},
		"max_pub_year": {"499"},
	}, sid)
	if saveRec.Code != http.StatusSeeOther {
		t.Fatalf("save Ancient smart shelf = %d", saveRec.Code)
	}
	shelves, err := env.svc.ListSmartShelves(1)
	if err != nil || len(shelves) != 1 || shelves[0].MinPubYear != -32768 || shelves[0].MaxPubYear != 499 {
		t.Fatalf("saved Ancient smart shelf = %+v, err=%v", shelves, err)
	}
	smartPage := env.get(fmt.Sprintf("/shelf?smart=%d", shelves[0].ID), sid, nojs)
	if smartPage.Code != http.StatusOK || !strings.Contains(smartPage.Body.String(), "Proto-Cuneiform Tablets") ||
		!strings.Contains(smartPage.Body.String(), "BC–499 AD") {
		t.Fatalf("GET Ancient smart shelf failed: code=%d", smartPage.Code)
	}
}

// Discovery filter query parsing: OR within / AND across / Exclude retains Unknown /
// 0x0249 rejection / UnclassifiedOnly / PickThree / AbridgedFilter Any vs Unknown /
// zero <select> and zero "Help us" UI.
func TestDiscoveryFilterQueryParsingAndGuardrails(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"reader"},
		"display_name": {"Reader"},
		"email":        {"reader@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Seed 5 TBR works exercising Kind/Genre/Subject/Form, ReadingProfile (including Neither),
	// ToneMask, Unclassified, Abridged (Unabridged vs Unknown), Language, AudioSeconds.
	w1, _ := env.st.PutWork(model.Work{
		Key: "w:1", Title: "DipIn Fantasy", Authors: []string{"A"}, Year: 2020,
		ReadingProfile: model.DemandAccessible | model.PacePropulsive | model.ContinuityDipIn | model.EmotionalWeightGentle,
		ToneMask:       model.ToneWitty,
		GenreThemes:    model.GenreFiction | model.GenreFantasy | model.GenreShortStories,
	})
	e1, _ := env.st.PutEdition(model.Edition{WorkID: w1.ID, Format: model.FormatAudiobook, Abridged: model.AbridgedUnabridged, Language: "eng", AudioSeconds: 10 * 3600})

	w2, _ := env.st.PutWork(model.Work{
		Key: "w:2", Title: "Cumulative SciFi", Authors: []string{"B"}, Year: 2021,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneAtmospheric | model.ToneTense,
		GenreThemes:    model.GenreFiction | model.GenreSciFi,
	})
	e2, _ := env.st.PutEdition(model.Edition{WorkID: w2.ID, Format: model.FormatAudiobook, Abridged: model.AbridgedYes, Language: "fra", AudioSeconds: 22 * 3600})

	w3, _ := env.st.PutWork(model.Work{
		Key: "w:3", Title: "Nonfiction Essays", Authors: []string{"C"}, Year: 2022,
		ReadingProfile: model.DemandNeither | model.PaceNeither | model.ContinuityDipIn | model.EmotionalWeightNeither,
		ToneMask:       model.ToneReflective,
		GenreThemes:    model.GenreNonfiction | model.GenrePhilosophy | model.GenreEssays,
	})
	e3, _ := env.st.PutEdition(model.Edition{WorkID: w3.ID, Format: model.FormatPaperback, Abridged: model.AbridgedUnknown, Language: "eng"})

	w4, _ := env.st.PutWork(model.Work{
		Key: "w:4", Title: "Unclassified Mystery", Authors: []string{"D"}, Year: 2023,
	})
	e4, _ := env.st.PutEdition(model.Edition{WorkID: w4.ID, Format: model.FormatEbook, Abridged: model.AbridgedUnknown})

	w5, _ := env.st.PutWork(model.Work{
		Key: "w:5", Title: "Extra TBR Book", Authors: []string{"E"}, Year: 2024,
		ReadingProfile: model.ContinuityDipIn,
		GenreThemes:    model.GenreFiction | model.GenreMystery,
	})

	for _, pair := range [][2]uint32{{w1.ID, e1.ID}, {w2.ID, e2.ID}, {w3.ID, e3.ID}, {w4.ID, e4.ID}, {w5.ID, 0}} {
		if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: pair[0], EditionID: pair[1], Status: model.StatusTBR}); err != nil {
			t.Fatal(err)
		}
	}

	// OR within group (fantasy OR sci-fi) AND across groups (fiction AND short-stories -> only w1).
	recOr := env.get("/shelf?genre=fantasy,sci-fi", sid, nojs)
	if recOr.Code != http.StatusOK || !strings.Contains(recOr.Body.String(), "DipIn Fantasy") ||
		!strings.Contains(recOr.Body.String(), "Cumulative SciFi") || strings.Contains(recOr.Body.String(), "Nonfiction Essays") {
		t.Fatalf("OR within genre failed: code=%d", recOr.Code)
	}
	recAnd := env.get("/shelf?genre=fiction,fantasy,sci-fi,short-stories", sid, nojs)
	if recAnd.Code != http.StatusOK || !strings.Contains(recAnd.Body.String(), "DipIn Fantasy") ||
		strings.Contains(recAnd.Body.String(), "Cumulative SciFi") {
		t.Fatalf("AND across Genre/Form failed: code=%d", recAnd.Code)
	}

	// Exclude retains Unknown: profile_exclude=cumulative drops w2, keeps w1, w3, w4 (unknown!), w5.
	recExc := env.get("/shelf?profile_exclude=cumulative", sid, nojs)
	if recExc.Code != http.StatusOK {
		t.Fatalf("profile_exclude=cumulative status = %d", recExc.Code)
	}
	excBody := recExc.Body.String()
	if strings.Contains(excBody, "Cumulative SciFi") {
		t.Fatalf("profile_exclude=cumulative failed to exclude Cumulative SciFi")
	}
	if !strings.Contains(excBody, "Unclassified Mystery") || !strings.Contains(excBody, "DipIn Fantasy") {
		t.Fatalf("profile_exclude=cumulative must retain Unknown (Unclassified Mystery) and DipIn Fantasy")
	}

	// Reject 0x0249 (unknown bits) in profile_exclude with HTTP 400.
	for _, bad := range []string{
		"/shelf?profile_exclude=demand:unknown",
		"/shelf?profile_exclude=0x0249",
		"/shelf?profile_exclude=1",
		"/stats?profile_exclude=0x0249",
	} {
		badRec := env.get(bad, sid, nojs)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400", bad, badRec.Code)
		}
	}

	// UnclassifiedOnly returns only w4.
	recUnk := env.get("/shelf?unclassified=1", sid, nojs)
	if recUnk.Code != http.StatusOK || !strings.Contains(recUnk.Body.String(), "Unclassified Mystery") ||
		strings.Contains(recUnk.Body.String(), "DipIn Fantasy") || strings.Contains(recUnk.Body.String(), "Nonfiction Essays") {
		t.Fatalf("unclassified=1 filter mismatch")
	}

	// PickThree samples at most 3 TBR books without replacement pre-pagination (out of 5 TBR books).
	recPick := env.get("/shelf?pick_three=1", sid, nojs)
	if recPick.Code != http.StatusOK {
		t.Fatalf("pick_three=1 status = %d", recPick.Code)
	}
	if got := strings.Count(recPick.Body.String(), `class="book-card"`); got != 3 {
		t.Fatalf("pick_three=1 book-card count = %d, want 3", got)
	}

	// AbridgedFilter Any vs Unknown vs Unabridged.
	recAny := env.get("/shelf", sid, nojs)
	if got := strings.Count(recAny.Body.String(), `class="book-card"`); got != 5 {
		t.Fatalf("unfiltered shelf count = %d, want 5", got)
	}
	recAbUnk := env.get("/shelf?abridged=unknown", sid, nojs)
	if recAbUnk.Code != http.StatusOK {
		t.Fatalf("abridged=unknown status = %d", recAbUnk.Code)
	}
	abUnkBody := recAbUnk.Body.String()
	if strings.Contains(abUnkBody, "DipIn Fantasy") || strings.Contains(abUnkBody, "Cumulative SciFi") ||
		!strings.Contains(abUnkBody, "Nonfiction Essays") || !strings.Contains(abUnkBody, "Unclassified Mystery") || !strings.Contains(abUnkBody, "Extra TBR Book") {
		t.Fatalf("abridged=unknown mismatch")
	}

	// Language & AudioHours filter.
	recAudio := env.get("/shelf?language=fra&min_audio_hours=15", sid, nojs)
	if recAudio.Code != http.StatusOK || !strings.Contains(recAudio.Body.String(), "Cumulative SciFi") ||
		strings.Contains(recAudio.Body.String(), "DipIn Fantasy") {
		t.Fatalf("language+min_audio_hours filter mismatch")
	}

	// Verify strict zero-JS, no <select>, Filter guide guardrails present, no "Neither" displayed as Medium/Balanced/Normal, and NO "Help us" UI!
	shelfBody := recAny.Body.String()
	assertStrictZeroJSAndCSP(t, "discovery shelf", recAny, true)
	assertNoNestedFormsOrInputInAnchor(t, "discovery shelf", shelfBody)
	if strings.Contains(strings.ToLower(shelfBody), "<select") {
		t.Fatalf("/shelf must not contain <select> controls")
	}
	for _, want := range []string{"Filter guide", "not page count or cast size", "not reading difficulty", "Dip-in", "Cumulative", "Exclude Cumulative", "Pick three"} {
		if !strings.Contains(shelfBody, want) {
			t.Errorf("/shelf missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(shelfBody), "help us") {
		t.Fatalf("/shelf must not contain deferred 'Help us' UI")
	}
}

// "Correct this" override + Translator CSRF/PRG + review doesn't wipe translator +
// control-char & >256B rejection + per-read-through translator + no "Help us" UI on book page.
func TestBookCorrectThisAndTranslatorFlow(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"translator_user"},
		"display_name": {"Translator User"},
		"email":        {"tr@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, _ := env.st.PutWork(model.Work{
		Key:            "/works/OL8001W",
		Title:          "The Odyssey",
		Authors:        []string{"Homer"},
		Year:           -725,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityNeither | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneAtmospheric,
		GenreThemes:    model.GenreFiction | model.GenrePoetry,
	})
	ed, _ := env.st.PutEdition(model.Edition{WorkID: work.ID, Title: "The Odyssey", Format: model.FormatHardcover})
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading, StartedDate: 20260101}); err != nil {
		t.Fatal(err)
	}

	page := env.get(fmt.Sprintf("/book/%d", work.ID), sid, nojs)
	if page.Code != http.StatusOK {
		t.Fatalf("GET book = %d", page.Code)
	}
	assertStrictZeroJSAndCSP(t, "book detail", page, true)
	body := page.Body.String()
	// Neither (ContinuityNeither) must NEVER display as Medium/Balanced/Normal.
	for _, bad := range []string{"Medium", "Balanced", "Normal", "Help us", "help us"} {
		if strings.Contains(body, bad) {
			t.Errorf("book page unexpectedly contained %q", bad)
		}
	}
	if !strings.Contains(body, `<summary class="small muted">Correct this</summary>`) {
		t.Fatalf("book page missing 'Correct this' control")
	}

	// 1. Set Translator via POST /book/{id}/translator (CSRF + PRG).
	trAction := fmt.Sprintf("/book/%d/translator", work.ID)
	trCSRF := extractCSRFForAction(t, body, trAction)
	trRec := env.postForm(trAction, url.Values{"csrf": {trCSRF}, "translator": {"Emily Wilson"}}, sid)
	if trRec.Code != http.StatusSeeOther {
		t.Fatalf("POST translator = %d, want 303", trRec.Code)
	}

	// 2. Reject control character and >256 byte translator without wiping existing value.
	for _, badTr := range []string{"Bad\nName", "Bad\x00Name", strings.Repeat("a", model.MaxTranslatorBytes+1)} {
		p := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
		csrf := extractCSRFForAction(t, p.Body.String(), trAction)
		badRec := env.postForm(trAction, url.Values{"csrf": {csrf}, "translator": {badTr}}, sid)
		if badRec.Code != http.StatusSeeOther {
			t.Fatalf("POST bad translator = %d", badRec.Code)
		}
		det, _ := env.svc.GetBookDetail(1, work.ID)
		if det.Translator != "Emily Wilson" {
			t.Fatalf("bad translator mutated stored value: got %q", det.Translator)
		}
	}

	// 3. Submit review WITHOUT translator field -> must preserve Translator!
	p := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	revAction := fmt.Sprintf("/book/%d/review", work.ID)
	revCSRF := extractCSRFForAction(t, p.Body.String(), revAction)
	revRec := env.postForm(revAction, url.Values{"csrf": {revCSRF}, "rating": {"20"}, "review_text": {"Epic!"}}, sid)
	if revRec.Code != http.StatusSeeOther {
		t.Fatalf("POST review = %d", revRec.Code)
	}
	det, _ := env.svc.GetBookDetail(1, work.ID)
	if det.Translator != "Emily Wilson" || det.UserBookText.ReviewText != "Epic!" {
		t.Fatalf("review wiped translator or failed: tr=%q rev=%q", det.Translator, det.UserBookText.ReviewText)
	}

	// 4. Submit "Correct this" override (reject >2 tones, accept valid <=2 tones + per-axis profile override) -> preserves Translator!
	ovAction := fmt.Sprintf("/book/%d/overrides", work.ID)
	p = env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	ovCSRF := extractCSRFForAction(t, p.Body.String(), ovAction)
	tooManyRec := env.postForm(ovAction, url.Values{
		"csrf":            {ovCSRF},
		"tone_overridden": {"1"},
		"tones":           {"atmospheric", "hopeful", "witty"},
	}, sid)
	if tooManyRec.Code != http.StatusSeeOther {
		t.Fatalf("POST >2 tones = %d", tooManyRec.Code)
	}
	det, _ = env.svc.GetBookDetail(1, work.ID)
	if det.UserBook.ToneOverridden {
		t.Fatalf(">2 tones should have been rejected")
	}

	p = env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	ovCSRF = extractCSRFForAction(t, p.Body.String(), ovAction)
	ovRec := env.postForm(ovAction, url.Values{
		"csrf":            {ovCSRF},
		"demand":          {"accessible"},
		"continuity":      {"dip_in"},
		"tone_overridden": {"1"},
		"tones":           {"hopeful", "witty"},
	}, sid)
	if ovRec.Code != http.StatusSeeOther {
		t.Fatalf("POST valid overrides = %d", ovRec.Code)
	}
	det, _ = env.svc.GetBookDetail(1, work.ID)
	if det.Translator != "Emily Wilson" ||
		det.EffectiveProfile.Demand() != model.AxisExtremeA ||
		det.EffectiveProfile.Continuity() != model.AxisExtremeA ||
		det.EffectiveTone != (model.ToneHopeful|model.ToneWitty) {
		t.Fatalf("overrides mismatch or wiped translator: tr=%q effProf=%x effTone=%x", det.Translator, det.EffectiveProfile, det.EffectiveTone)
	}

	// 5. Per-ReadThrough translator update & validation.
	if len(det.ReadThroughs) != 1 {
		t.Fatalf("expected 1 read-through, got %d", len(det.ReadThroughs))
	}
	rtID := det.ReadThroughs[0].ID
	rtAction := fmt.Sprintf("/book/%d/read/%d", work.ID, rtID)
	p = env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	rtCSRF := extractCSRFForAction(t, p.Body.String(), rtAction)
	rtRec := env.postForm(rtAction, url.Values{"csrf": {rtCSRF}, "translator": {"Robert Fagles"}}, sid)
	if rtRec.Code != http.StatusSeeOther {
		t.Fatalf("POST read translator = %d", rtRec.Code)
	}
	det, _ = env.svc.GetBookDetail(1, work.ID)
	if det.ReadThroughs[0].Translator != "Robert Fagles" {
		t.Fatalf("read-through translator = %q, want Robert Fagles", det.ReadThroughs[0].Translator)
	}
	// Canonical work must remain untouched.
	canonWork, _ := env.st.GetWork(work.ID)
	if canonWork.Title != "The Odyssey" || canonWork.ReadingProfile != work.ReadingProfile {
		t.Fatalf("canonical work mutated: %+v", canonWork)
	}
}

// StoryGraph SkippedLegacyCols banner on import_detail.html.
func TestImportDetailSkippedLegacyColsBanner(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"sg_user"},
		"display_name": {"SG User"},
		"email":        {"sg@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	job, err := env.st.PutImportJob(1, model.ImportJob{
		UserID:            1,
		Source:            model.ImportStoryGraphCSV,
		Status:            model.ImportCompleted,
		TotalRows:         3,
		MatchedRows:       3,
		SkippedLegacyCols: model.SkipColMoods | model.SkipColPace | model.SkipColFocus | model.SkipColDiverse,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := env.get(fmt.Sprintf("/import/%d", job.ID), sid, nojs)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /import/%d = %d", job.ID, rec.Code)
	}
	assertStrictZeroJSAndCSP(t, "import_detail skipped legacy cols", rec, true)
	body := rec.Body.String()
	for _, want := range []string{
		"Skipped legacy StoryGraph columns:",
		"moods",
		"pace",
		"character- or plot-driven?",
		"diverse characters?",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("import_detail missing %q", want)
		}
	}
	if strings.Contains(body, "loveable characters?") {
		t.Errorf("import_detail listed unskipped column 'loveable characters?'")
	}
}

// Verify merged alias work key resolution on POST /add without contacting remote OL.
func TestAddPostResolvesMergedWorkKeyAlias(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"alias_user"},
		"display_name": {"Alias User"},
		"email":        {"alias@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	work, err := env.st.PutWork(model.Work{
		Key:          "/works/OL9001W",
		Title:        "Canonical Odyssey",
		Authors:      []string{"Homer"},
		Year:         -725,
		MergedOLKeys: []string{"/works/OL9999W"},
	})
	if err != nil {
		t.Fatal(err)
	}

	addPage := env.get("/add", sid)
	// Extract CSRF from any /add form or sign via session; instead open /book/{id} which has an /add form.
	bookPage := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	addCSRF := extractCSRFForAction(t, bookPage.Body.String(), "/add")
	_ = addPage

	rec := env.postForm("/add", url.Values{
		"csrf":     {addCSRF},
		"work_key": {"/works/OL9999W"},
		"status":   {"tbr"},
	}, sid)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != fmt.Sprintf("/book/%d", work.ID) {
		t.Fatalf("POST /add with alias key = %d loc=%q, want 303 /book/%d", rec.Code, rec.Header().Get("Location"), work.ID)
	}
}

func TestAudioHoursBoundsValidationAndCanonicalization(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"audiobound"},
		"display_name": {"Audio Bound"},
		"email":        {"audio@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	shelfPage := env.get("/shelf?author=Homer", sid, nojs)
	if shelfPage.Code != http.StatusOK {
		t.Fatalf("GET /shelf = %d", shelfPage.Code)
	}
	smartCSRF := extractCSRFForAction(t, shelfPage.Body.String(), "/shelf/smart")

	invalidVals := []string{
		"-1",
		"0",
		"NaN",
		"Inf",
		"-Inf",
		"9999999999999",
		"00000000000000001",
		"1.00000000000000000",
		"0.0001",
		"abc",
	}
	for _, field := range []string{"min_audio_hours", "max_audio_hours"} {
		for _, bad := range invalidVals {
			rec := env.get("/shelf?"+field+"="+url.QueryEscape(bad), sid, nojs)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET /shelf?%s=%q = %d, want 400", field, bad, rec.Code)
			}
			postRec := env.postForm("/shelf/smart", url.Values{
				"csrf": {smartCSRF},
				"name": {"Bad Audio " + field + " " + bad},
				field:  {bad},
			}, sid)
			if postRec.Code != http.StatusSeeOther || postRec.Header().Get("Location") != "/shelf" {
				t.Errorf("POST /shelf/smart %s=%q = %d loc=%q, want 303 /shelf", field, bad, postRec.Code, postRec.Header().Get("Location"))
			}
			if errMsg := popFlashValue(t, postRec, env, "err"); errMsg == "" {
				t.Errorf("POST /shelf/smart %s=%q missing error flash", field, bad)
			}
		}
	}
	if shelves, err := env.svc.ListSmartShelves(1); err != nil || len(shelves) != 0 {
		t.Fatalf("invalid smart shelf saves created %d shelves (err=%v), want 0", len(shelves), err)
	}

	// Valid non-canonical input is accepted and echoed in canonical form.
	canonRec := env.get("/shelf?min_audio_hours=0001.5000&max_audio_hours=0004.0000", sid, nojs)
	if canonRec.Code != http.StatusOK {
		t.Fatalf("GET canonical audio hours = %d, want 200", canonRec.Code)
	}
	body := canonRec.Body.String()
	if strings.Contains(body, "0001.5000") || strings.Contains(body, "0004.0000") {
		t.Fatalf("non-canonical audio hours leaked into HTML links")
	}
	if !strings.Contains(body, "min_audio_hours=1.5") || !strings.Contains(body, "max_audio_hours=4") {
		t.Fatalf("canonical audio hours missing from HTML links")
	}

	// Compact canonicalization round-trips within maxAudioHoursParamLen for every tested value.
	for _, tc := range []struct {
		raw       string
		wantSecs  uint32
		wantCanon string
	}{
		{"1.111", 4000, "1.1111"},
		{"0.001", 4, "0.0011"},
		{"1", 3600, "1"},
		{"10.5", 37800, "10.5"},
	} {
		secs, ok := parseAudioHoursParam(tc.raw)
		if !ok || secs != tc.wantSecs {
			t.Fatalf("parseAudioHoursParam(%q) = (%d, %v), want (%d, true)", tc.raw, secs, ok, tc.wantSecs)
		}
		canon := formatAudioHoursParam(secs)
		if canon != tc.wantCanon {
			t.Errorf("formatAudioHoursParam(%d) = %q, want %q", secs, canon, tc.wantCanon)
		}
		if len(canon) > maxAudioHoursParamLen {
			t.Errorf("formatAudioHoursParam(%d) = %q exceeds maxAudioHoursParamLen (%d)", secs, canon, maxAudioHoursParamLen)
		}
		rtSecs, rtOK := parseAudioHoursParam(canon)
		if !rtOK || rtSecs != secs {
			t.Errorf("round-trip parseAudioHoursParam(%q) = (%d, %v), want (%d, true)", canon, rtSecs, rtOK, secs)
		}
		// Verify GET echoes the canonical value and it is accepted on subsequent GET and smart-shelf POST.
		getRec := env.get("/shelf?min_audio_hours="+url.QueryEscape(tc.raw), sid, nojs)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET /shelf?min_audio_hours=%q = %d, want 200", tc.raw, getRec.Code)
		}
		getBody := getRec.Body.String()
		if !strings.Contains(getBody, "min_audio_hours="+canon) {
			t.Errorf("GET /shelf?min_audio_hours=%q missing canonical link min_audio_hours=%s", tc.raw, canon)
		}
		if strings.Contains(getBody, "1.1111111111111112") {
			t.Errorf("GET /shelf?min_audio_hours=%q leaked uncompacted float", tc.raw)
		}
		rtGetRec := env.get("/shelf?min_audio_hours="+url.QueryEscape(canon), sid, nojs)
		if rtGetRec.Code != http.StatusOK {
			t.Errorf("GET /shelf?min_audio_hours=%q (canonical) = %d, want 200", canon, rtGetRec.Code)
		}
		saveRec := env.postForm("/shelf/smart", url.Values{
			"csrf":            {extractCSRFForAction(t, getBody, "/shelf/smart")},
			"name":            {"Audio " + tc.raw},
			"min_audio_hours": {canon},
		}, sid)
		if saveRec.Code != http.StatusSeeOther || popFlashValue(t, saveRec, env, "err") != "" {
			t.Errorf("POST /shelf/smart canonical min_audio_hours=%q failed: code=%d loc=%q", canon, saveRec.Code, saveRec.Header().Get("Location"))
		}
	}

	// Extreme uint32 seconds values format within maxAudioHoursParamLen and round-trip cleanly.
	for _, secs := range []uint32{1, 4, 3600, 4000, 37800, math.MaxUint32 - 1, math.MaxUint32} {
		canon := formatAudioHoursParam(secs)
		if canon == "" || len(canon) > maxAudioHoursParamLen {
			t.Errorf("formatAudioHoursParam(%d) = %q (len=%d), want non-empty <= %d", secs, canon, len(canon), maxAudioHoursParamLen)
		}
		rtSecs, rtOK := parseAudioHoursParam(canon)
		if !rtOK || rtSecs != secs {
			t.Errorf("parseAudioHoursParam(formatAudioHoursParam(%d)=%q) = (%d, %v), want (%d, true)", secs, canon, rtSecs, rtOK, secs)
		}
	}

	// Invalid non-empty min_audio_seconds and max_audio_seconds return HTTP 400 on GET /shelf.
	invalidSecsVals := []string{"-1", "0", "abc", "4294967296", "99999999999999999999"}
	for _, field := range []string{"min_audio_seconds", "max_audio_seconds"} {
		for _, bad := range invalidSecsVals {
			rec := env.get("/shelf?"+field+"="+url.QueryEscape(bad), sid, nojs)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET /shelf?%s=%q = %d, want 400", field, bad, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "Invalid audio seconds filter.") {
				t.Errorf("GET /shelf?%s=%q missing error message", field, bad)
			}
		}
	}

	// Valid min_audio_seconds=4000 canonicalizes compactly to 1.1111.
	secsRec := env.get("/shelf?min_audio_seconds=4000", sid, nojs)
	if secsRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf?min_audio_seconds=4000 = %d, want 200", secsRec.Code)
	}
	if !strings.Contains(secsRec.Body.String(), "min_audio_hours=1.1111") || strings.Contains(secsRec.Body.String(), "1.1111111111111112") {
		t.Fatalf("GET /shelf?min_audio_seconds=4000 did not canonicalize compactly to 1.1111")
	}
}

func TestShelfLiveSearchUpdatesEraAndActiveFilterChips(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"livechips"},
		"display_name": {"Live Chips"},
		"email":        {"livechips@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())

	req := httptest.NewRequest(http.MethodGet, "/shelf?min_pub_year=1900&max_pub_year=1999&author=Le%20Guin&genre_exclude=horror", nil)
	req.AddCookie(sid)
	req.Header.Set("X-HB-Live", "1")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("live /shelf = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	start := strings.Index(body, `id="shelf-filters"`)
	end := strings.Index(body, `id="shelf-results"`)
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("missing #shelf-filters before #shelf-results in live response")
	}
	filtersFrag := body[start:end]
	for _, want := range []string{
		`aria-label="Publication eras"`,
		`aria-label="Active collection filters"`,
		`Author: Le Guin`,
		`Exclude genre: horror`,
		`class="filter-chip" href="`,
	} {
		if !strings.Contains(filtersFrag, want) {
			t.Errorf("live #shelf-filters missing %q", want)
		}
	}
}

func TestStatsLinksPreserveExclusionsAndUnknownTaxonomyFlags(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"statsroundtrip"},
		"display_name": {"Stats Roundtrip"},
		"email":        {"statsrt@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Also verify buildStatsHref round-trips every exclusion and unknown taxonomy flag.
	in := statsQueryParams{
		Year:           "2026",
		Format:         "hardcover",
		Genre:          "fiction",
		GenreExclude:   "horror",
		Tone:           "witty",
		ToneExclude:    "tense",
		Profile:        "demand:unknown,dip_in",
		ProfileExclude: "cumulative",
		Shelf:          "2",
		Unclassified:   "1",
		UnknownTone:    "1",
		UnknownGenre:   "1",
		UnknownKind:    "1",
	}
	href := buildStatsHref(in)
	parsed, err := url.Parse(href)
	if err != nil {
		t.Fatalf("parse buildStatsHref: %v", err)
	}
	q := parsed.Query()
	for k, want := range map[string]string{
		"year":            "2026",
		"format":          "hardcover",
		"genre":           "fiction",
		"genre_exclude":   "horror",
		"tone":            "witty",
		"tone_exclude":    "tense",
		"profile":         "demand:unknown,dip_in",
		"profile_exclude": "cumulative",
		"shelf":           "2",
		"unclassified":    "1",
		"unknown_tone":    "1",
		"unknown_genre":   "1",
		"unknown_kind":    "1",
	} {
		if got := q.Get(k); got != want {
			t.Errorf("buildStatsHref %s = %q, want %q (href=%s)", k, got, want, href)
		}
	}

	statsRec := env.get(href, sid, nojs)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", href, statsRec.Code)
	}
	body := statsRec.Body.String()
	for _, want := range []string{
		"genre_exclude=horror",
		"tone_exclude=tense",
		"profile_exclude=cumulative",
		"unclassified=1",
		"unknown_genre=1",
		"unknown_kind=1",
		"unknown_tone=1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /stats nav links missing %q", want)
		}
	}
	if strings.Contains(body, "<th>Neither</th>") {
		t.Errorf("stats.html must not expose internal Neither column")
	}

	// Invalid taxonomy_flags returns 400.
	badRec := env.get("/stats?taxonomy_flags=0x10", sid, nojs)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("GET /stats?taxonomy_flags=0x10 = %d, want 400", badRec.Code)
	}
}

func TestBookOverridesHideNeitherAndPreserveStoredNeither(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"neitheruser"},
		"display_name": {"Neither User"},
		"email":        {"neither@example.com"},
		"password":     {"correct-horse-battery"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, err := env.st.PutWork(model.Work{Key: "/works/OL8100W", Title: "Stored Neither", Authors: []string{"A"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: work.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}
	ovMask := model.ProfileOverrideDemand
	ovVal := model.DemandNeither
	if _, err := env.svc.PatchRateReviewAndOverrides(1, work.ID, service.PatchBookInput{
		ProfileOverrideMask: &ovMask,
		ProfileOverride:     &ovVal,
	}); err != nil {
		t.Fatal(err)
	}

	page := env.get(fmt.Sprintf("/book/%d", work.ID), sid, nojs)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /book = %d", page.Code)
	}
	body := page.Body.String()
	if strings.Contains(body, `value="neither"`) || strings.Contains(body, "Neither extreme") {
		t.Fatalf("book.html must not expose Neither selection option")
	}
	if !strings.Contains(body, `<option value="keep" selected>Keep current setting</option>`) {
		t.Fatalf("book.html missing keep option for stored Neither override")
	}

	ovAction := fmt.Sprintf("/book/%d/overrides", work.ID)
	csrf := extractCSRFForAction(t, body, ovAction)

	// Editing an unrelated axis while keeping the stored Neither must preserve DemandNeither.
	keepRec := env.postForm(ovAction, url.Values{
		"csrf":   {csrf},
		"demand": {"keep"},
		"pace":   {"propulsive"},
	}, sid)
	if keepRec.Code != http.StatusSeeOther {
		t.Fatalf("POST overrides keep = %d", keepRec.Code)
	}
	det, err := env.svc.GetBookDetail(1, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if det.UserBook.ProfileOverrideMask != (model.ProfileOverrideDemand|model.ProfileOverridePace) ||
		det.UserBook.ProfileOverride.Demand() != model.AxisNeither ||
		det.UserBook.ProfileOverride.Pace() != model.AxisExtremeB {
		t.Fatalf("stored Neither lost on unrelated edit: mask=%x prof=%x", det.UserBook.ProfileOverrideMask, det.UserBook.ProfileOverride)
	}

	// Submitting explicit "neither" must be rejected.
	badRec := env.postForm(ovAction, url.Values{
		"csrf":   {csrf},
		"demand": {"neither"},
	}, sid)
	if badRec.Code != http.StatusSeeOther {
		t.Fatalf("POST overrides neither = %d", badRec.Code)
	}
	if errMsg := popFlashValue(t, badRec, env, "err"); errMsg == "" {
		t.Fatalf("expected error flash when submitting neither")
	}
	det2, err := env.svc.GetBookDetail(1, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if det2.UserBook.ProfileOverride.Demand() != model.AxisNeither {
		t.Fatalf("rejected neither submission mutated demand: %x", det2.UserBook.ProfileOverride)
	}
}

func TestBookDetailRemoteEditionsNonOLWithMergedAlias(t *testing.T) {
	arch := buildMiniL2Archive(t)
	var httpCalls atomic.Int64
	env, sid, userID := newL2TestEnv(t, arch, true, &httpCalls)

	locAliased, err := env.st.PutWork(model.Work{
		Key:          "loc:shadow-wind",
		Title:        "The Shadow of the Wind",
		Authors:      []string{"Carlos Ruiz Zafón"},
		Year:         2001,
		MergedOLKeys: []string{"/works/OL501W"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(userID, service.AddBookInput{
		WorkID: locAliased.ID,
		Status: model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	seAliased, err := env.st.PutWork(model.Work{
		Key:          "se:volume-of-shadows",
		Title:        "Volume of Shadows",
		Authors:      []string{"Archive Author"},
		Year:         2010,
		MergedOLKeys: []string{"/works/OL502W"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(userID, service.AddBookInput{
		WorkID: seAliased.ID,
		Status: model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	locBare, err := env.st.PutWork(model.Work{
		Key:     "loc:no-ol-alias",
		Title:   "Unlinked Local Work",
		Authors: []string{"Local Author"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(userID, service.AddBookInput{
		WorkID: locBare.ID,
		Status: model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	// loc: canonical work with valid MergedOLKeys exposes Browse Open Library editions and resolves L2 archive editions.
	locURL := fmt.Sprintf("/book/%d", locAliased.ID)
	baseRec := env.get(locURL, sid)
	if baseRec.Code != http.StatusOK || !strings.Contains(baseRec.Body.String(), locURL+"?editions=1#editions") {
		t.Fatalf("GET %s missing remote editions link: code=%d", locURL, baseRec.Code)
	}
	edRec := env.get(locURL+"?editions=1", sid)
	assertZeroJSAndCSP(t, locURL+"?editions=1", edRec, true)
	edBody := edRec.Body.String()
	if !strings.Contains(edBody, `name="edition_key" value="/books/OL601M"`) {
		t.Fatalf("GET %s?editions=1 did not render archived OL601M edition", locURL)
	}

	// Switching to the archived OL edition works via POST /book/{id}/edition with CSRF.
	edAction := locURL + "/edition"
	csrf := extractCSRFForAction(t, edBody, edAction)
	swRec := env.postForm(edAction, url.Values{
		"csrf":        {csrf},
		"edition_key": {"/books/OL601M"},
	}, sid)
	if swRec.Code != http.StatusSeeOther || swRec.Header().Get("Location") != locURL {
		t.Fatalf("POST %s = %d loc=%q, want 303 %s", edAction, swRec.Code, swRec.Header().Get("Location"), locURL)
	}
	if msg := popFlashValue(t, swRec, env, "msg"); msg == "" {
		t.Fatalf("POST %s did not succeed (err=%q)", edAction, popFlashValue(t, swRec, env, "err"))
	}
	det, err := env.svc.GetBookDetail(userID, locAliased.ID)
	if err != nil || det.CurrentEdition.OpenLibraryKey != "/books/OL601M" {
		t.Fatalf("after edition switch: err=%v edition=%+v, want /books/OL601M", err, det.CurrentEdition)
	}

	// se: canonical work with valid MergedOLKeys also resolves archived editions.
	seURL := fmt.Sprintf("/book/%d?editions=1", seAliased.ID)
	seRec := env.get(seURL, sid)
	assertZeroJSAndCSP(t, seURL, seRec, true)
	if !strings.Contains(seRec.Body.String(), `name="edition_key" value="/books/OL602M"`) {
		t.Fatalf("GET %s did not render archived OL602M edition", seURL)
	}

	// Bare loc: work without OL aliases must NOT offer or render Open Library editions.
	bareURL := fmt.Sprintf("/book/%d", locBare.ID)
	bareRec := env.get(bareURL+"?editions=1", sid)
	if bareRec.Code != http.StatusOK || strings.Contains(bareRec.Body.String(), "Browse Open Library editions") || strings.Contains(bareRec.Body.String(), `name="edition_key"`) {
		t.Fatalf("GET %s?editions=1 unexpectedly exposed Open Library editions for bare loc: work", bareURL)
	}

	if calls := httpCalls.Load(); calls != 0 {
		t.Fatalf("expected zero remote HTTP calls, got %d", calls)
	}
}

func makeTestCoverJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	for y := range 300 {
		for x := range 200 {
			p := c
			if (x/20+y/20)%2 == 0 {
				p.R = uint8((int(c.R) + x/2) % 256)
				p.G = uint8((int(c.G) + y/2) % 256)
			}
			img.SetRGBA(x, y, p)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode test cover jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestFallbackCoverTitleNoisyForeignLatin(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	work, err := env.st.PutWork(model.Work{
		Key:     "/works/OL9101W",
		Title:   "Ficciones (Penguin Classics)",
		Authors: []string{"Jorge Luis Borges"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Matching foreign-language edition marks the noisy Latin work title as foreign.
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:   work.ID,
		Title:    "Ficciones",
		Language: "spa",
		Format:   model.FormatHardcover,
	}); err != nil {
		t.Fatal(err)
	}
	// Sibling English edition provides the English display title.
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:   work.ID,
		Title:    "Fictions",
		Language: "eng",
		Format:   model.FormatPaperback,
	}); err != nil {
		t.Fatal(err)
	}
	got := env.srv.fallbackCoverTitle(work, model.Edition{})
	if got != "Fictions" {
		t.Fatalf("fallbackCoverTitle(%q, zero ed) = %q, want %q", work.Title, got, "Fictions")
	}
}

func TestBookCoverRefetchRouteAndSecurity(t *testing.T) {
	oldCover := makeTestCoverJPEG(t, color.RGBA{R: 40, G: 60, B: 90, A: 255})
	newCover := makeTestCoverJPEG(t, color.RGBA{R: 180, G: 70, B: 50, A: 255})

	var serveMode atomic.Int32 // 0 = serve newCover, 1 = 404 miss
	var coverHits atomic.Int32
	const fakeCoverBase = "http://covers.local.test"
	remoteHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/b/id/") {
			coverHits.Add(1)
			if serveMode.Load() == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(newCover)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	scopedClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "covers.local.test" {
				return nil, fmt.Errorf("blocked external host %q", r.URL.Host)
			}
			rec := httptest.NewRecorder()
			remoteHandler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true, BaseURL: "http://example.test"})
	env.cat = catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:           filepath.Join(env.dir, "covers"),
		OpenLibraryBaseURL: fakeCoverBase,
		CoversBaseURL:      fakeCoverBase,
		AllowedHosts:       []string{"covers.local.test"},
		HTTPClient:         scopedClient,
		RemoteRatePerSec:   1000,
	})
	t.Cleanup(func() { _ = env.cat.Close() })
	env.srv.cat = env.cat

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
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	oldSHA := writeFakeCoverFile(t, env.dir, oldCover)
	work, err := env.st.PutWork(model.Work{Key: "/works/OL9201W", Title: "Solaris", Authors: []string{"Stanislaw Lem"}})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Solaris",
		Format:             model.FormatPaperback,
		OpenLibraryCoverID: 12345,
		CoverSHA256:        oldSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}

	// Strict Zero-JS & CSP compatibility on GET /book/{id} with Refresh cover form.
	bookURL := fmt.Sprintf("/book/%d", work.ID)
	refetchAction := bookURL + "/cover/refetch"
	page := env.get(bookURL, aliceCookie, nojs)
	assertStrictZeroJSAndCSP(t, bookURL, page, true)
	body := page.Body.String()
	if !strings.Contains(body, `action="`+refetchAction+`"`) || !strings.Contains(body, "Refresh cover") {
		t.Fatalf("GET %s missing Refresh cover form button", bookURL)
	}
	csrf := extractCSRFForAction(t, body, refetchAction)

	// Unauthenticated request redirects to /login.
	unauth := env.postForm(refetchAction, url.Values{"csrf": {csrf}})
	if unauth.Code != http.StatusSeeOther || unauth.Header().Get("Location") != "/login" {
		t.Fatalf("unauthenticated POST %s = %d loc=%q, want 303 /login", refetchAction, unauth.Code, unauth.Header().Get("Location"))
	}

	// Missing CSRF rejected with 403.
	if rec := env.postForm(refetchAction, url.Values{}, aliceCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF POST %s = %d, want 403", refetchAction, rec.Code)
	}

	// Cross-origin request rejected with 403.
	badOrigin := env.do(http.MethodPost, refetchAction, strings.NewReader(url.Values{"csrf": {csrf}}.Encode()), "application/x-www-form-urlencoded", []*http.Cookie{aliceCookie}, map[string]string{
		"Origin": "https://evil.example",
	})
	if badOrigin.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST %s = %d, want 403", refetchAction, badOrigin.Code)
	}

	// Cross-user ownership check returns 404 and does not touch cover or remote.
	bobSess, _, _ := env.svc.AuthenticateSession(bobCookie.Value)
	bobCSRF := service.SignCSRF(bobSess.CSRFSecret, fmt.Sprintf("book:%d:cover:refetch", work.ID))
	crossUser := env.postForm(refetchAction, url.Values{"csrf": {bobCSRF}}, bobCookie)
	if crossUser.Code != http.StatusNotFound {
		t.Fatalf("cross-user POST %s = %d, want 404", refetchAction, crossUser.Code)
	}
	if coverHits.Load() != 0 {
		t.Fatalf("security rejections must not hit remote server, got %d hits", coverHits.Load())
	}

	// Successful refetch updates edition CoverSHA256 and flashes "Cover refreshed."
	okRec := env.postForm(refetchAction, url.Values{"csrf": {csrf}}, aliceCookie)
	if okRec.Code != http.StatusSeeOther || okRec.Header().Get("Location") != bookURL {
		t.Fatalf("valid POST %s = %d loc=%q, want 303 %s", refetchAction, okRec.Code, okRec.Header().Get("Location"), bookURL)
	}
	if msg := popFlashValue(t, okRec, env, "msg"); msg != "Cover refreshed." {
		t.Fatalf("valid POST %s msg flash = %q (err=%q coverHits=%d), want %q", refetchAction, msg, popFlashValue(t, okRec, env, "err"), coverHits.Load(), "Cover refreshed.")
	}
	updatedEd, _ := env.st.GetEdition(ed.ID)
	refreshedSHA := updatedEd.CoverSHA256
	if refreshedSHA == ([32]byte{}) || refreshedSHA == oldSHA {
		t.Fatalf("edition CoverSHA256 = %x, want non-zero digest different from old %x", refreshedSHA, oldSHA)
	}
	if !env.cat.HasCover(refreshedSHA) {
		t.Fatalf("catalog missing refreshed cover file for digest %x", refreshedSHA)
	}
	if coverHits.Load() == 0 {
		t.Fatal("expected RefetchCover to hit remote cover server")
	}

	// Immediate 2nd click is blocked by per-user/per-edition cooldown without hitting remote.
	hitsBeforeCooldown := coverHits.Load()
	coolRec := env.postForm(refetchAction, url.Values{"csrf": {csrf}}, aliceCookie)
	if coolRec.Code != http.StatusSeeOther || coolRec.Header().Get("Location") != bookURL {
		t.Fatalf("cooldown POST %s = %d loc=%q, want 303 %s", refetchAction, coolRec.Code, coolRec.Header().Get("Location"), bookURL)
	}
	if errFlash := popFlashValue(t, coolRec, env, "err"); errFlash != "Please wait a moment before refreshing this cover again." {
		t.Fatalf("cooldown POST %s err flash = %q, want wait message", refetchAction, errFlash)
	}
	if coverHits.Load() != hitsBeforeCooldown {
		t.Fatalf("cooldown POST hit remote server: before=%d after=%d", hitsBeforeCooldown, coverHits.Load())
	}

	// Remote miss after cooldown expires flashes friendly error and keeps existing CoverSHA256.
	env.now = env.now.Add(coverRefetchCooldown)
	serveMode.Store(1)
	missRec := env.postForm(refetchAction, url.Values{"csrf": {csrf}}, aliceCookie)
	if missRec.Code != http.StatusSeeOther || missRec.Header().Get("Location") != bookURL {
		t.Fatalf("miss POST %s = %d loc=%q, want 303 %s", refetchAction, missRec.Code, missRec.Header().Get("Location"), bookURL)
	}
	if errFlash := popFlashValue(t, missRec, env, "err"); errFlash == "" {
		t.Fatalf("miss POST %s expected err flash", refetchAction)
	}
	keptEd, _ := env.st.GetEdition(ed.ID)
	if keptEd.CoverSHA256 != refreshedSHA {
		t.Fatalf("miss POST cleared or altered cover: got %x, want %x", keptEd.CoverSHA256, refreshedSHA)
	}

	// EditionID == 0 picks best cover edition on the work.
	workNoSelected, err := env.st.PutWork(model.Work{Key: "/works/OL9202W", Title: "Eden", Authors: []string{"Stanislaw Lem"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = env.st.PutEdition(model.Edition{WorkID: workNoSelected.ID, Title: "Eden Bare", Format: model.FormatEbook})
	bestEd, _ := env.st.PutEdition(model.Edition{WorkID: workNoSelected.ID, Title: "Eden Cover", Format: model.FormatHardcover, OpenLibraryCoverID: 54321})
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: workNoSelected.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}
	serveMode.Store(0)
	noSelAction := fmt.Sprintf("/book/%d/cover/refetch", workNoSelected.ID)
	noSelPage := env.get(fmt.Sprintf("/book/%d", workNoSelected.ID), aliceCookie)
	noSelCSRF := extractCSRFForAction(t, noSelPage.Body.String(), noSelAction)
	noSelRec := env.postForm(noSelAction, url.Values{"csrf": {noSelCSRF}}, aliceCookie)
	if noSelRec.Code != http.StatusSeeOther || popFlashValue(t, noSelRec, env, "msg") != "Cover refreshed." {
		t.Fatalf("EditionID==0 POST %s = %d msg=%q err=%q", noSelAction, noSelRec.Code, popFlashValue(t, noSelRec, env, "msg"), popFlashValue(t, noSelRec, env, "err"))
	}
	bestAfter, _ := env.st.GetEdition(bestEd.ID)
	if bestAfter.CoverSHA256 != refreshedSHA {
		t.Fatalf("EditionID==0 did not refresh best cover edition: got %x, want %x", bestAfter.CoverSHA256, refreshedSHA)
	}

	// Zero editions on work flashes friendly error without crashing.
	workZeroEd, err := env.st.PutWork(model.Work{Key: "/works/OL9203W", Title: "Ghost Edition Book", Authors: []string{"Anon"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: workZeroEd.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}
	zeroAction := fmt.Sprintf("/book/%d/cover/refetch", workZeroEd.ID)
	zeroPage := env.get(fmt.Sprintf("/book/%d", workZeroEd.ID), aliceCookie)
	zeroCSRF := extractCSRFForAction(t, zeroPage.Body.String(), zeroAction)
	zeroRec := env.postForm(zeroAction, url.Values{"csrf": {zeroCSRF}}, aliceCookie)
	if zeroRec.Code != http.StatusSeeOther || zeroRec.Header().Get("Location") != fmt.Sprintf("/book/%d", workZeroEd.ID) {
		t.Fatalf("zero-edition POST %s = %d loc=%q", zeroAction, zeroRec.Code, zeroRec.Header().Get("Location"))
	}
	if errFlash := popFlashValue(t, zeroRec, env, "err"); errFlash == "" {
		t.Fatalf("zero-edition POST %s expected friendly err flash", zeroAction)
	}

	// Offline catalog (DisableRemote: true) flashes friendly error, preserves cover, makes zero remote calls.
	hitsBeforeOffline := coverHits.Load()
	offlineCat := catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:      filepath.Join(env.dir, "covers"),
		DisableRemote: true,
		HTTPClient:    scopedClient,
	})
	t.Cleanup(func() { _ = offlineCat.Close() })
	env.srv.cat = offlineCat
	offRec := env.postForm(refetchAction, url.Values{"csrf": {csrf}}, aliceCookie)
	if offRec.Code != http.StatusSeeOther || offRec.Header().Get("Location") != bookURL {
		t.Fatalf("offline POST %s = %d loc=%q", refetchAction, offRec.Code, offRec.Header().Get("Location"))
	}
	if errFlash := popFlashValue(t, offRec, env, "err"); !strings.Contains(strings.ToLower(errFlash), "disabled") {
		t.Fatalf("offline POST %s err flash = %q, want offline/disabled message", refetchAction, errFlash)
	}
	if coverHits.Load() != hitsBeforeOffline {
		t.Fatalf("offline POST made remote hits: before=%d after=%d", hitsBeforeOffline, coverHits.Load())
	}
	stillEd, _ := env.st.GetEdition(ed.ID)
	if stillEd.CoverSHA256 != refreshedSHA {
		t.Fatalf("offline POST altered cover: got %x, want %x", stillEd.CoverSHA256, refreshedSHA)
	}
}

func TestBookCoverRefetchCooldownAndTransientError(t *testing.T) {
	oldCover := makeTestCoverJPEG(t, color.RGBA{R: 30, G: 50, B: 80, A: 255})
	newCover := makeTestCoverJPEG(t, color.RGBA{R: 160, G: 90, B: 40, A: 255})

	var serveMode atomic.Int32 // 0 = 200 newCover, 1 = 429 transient
	var coverHits atomic.Int32
	const fakeCoverBase = "http://covers.local.test"
	remoteHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/b/id/") {
			coverHits.Add(1)
			if serveMode.Load() == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(newCover)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	scopedClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "covers.local.test" {
				return nil, fmt.Errorf("blocked external host %q", r.URL.Host)
			}
			rec := httptest.NewRecorder()
			remoteHandler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	env := newTestEnv(t, Options{InsecureHTTP: true, BaseURL: "http://example.test"})
	env.cat = catalog.New(env.st, env.svc, catalog.Options{
		CoverDir:           filepath.Join(env.dir, "covers"),
		OpenLibraryBaseURL: fakeCoverBase,
		CoversBaseURL:      fakeCoverBase,
		AllowedHosts:       []string{"covers.local.test"},
		HTTPClient:         scopedClient,
		RemoteRatePerSec:   1000,
	})
	t.Cleanup(func() { _ = env.cat.Close() })
	env.srv.cat = env.cat

	alice, err := env.svc.RegisterLocal(service.RegisterInput{Handle: "alice2", Email: "alice2@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := env.svc.RegisterLocal(service.RegisterInput{Handle: "bob2", Email: "bob2@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"alice2"}, "password": {"password123"}}), env.srv.sessionCookieName())
	bobCookie := findCookie(env.postAnonForm(t, "/login", url.Values{"identifier": {"bob2"}, "password": {"password123"}}), env.srv.sessionCookieName())

	oldSHA := writeFakeCoverFile(t, env.dir, oldCover)
	w1, err := env.st.PutWork(model.Work{Key: "/works/OL9301W", Title: "Dune", Authors: []string{"Frank Herbert"}})
	if err != nil {
		t.Fatal(err)
	}
	ed1, err := env.st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Dune", Format: model.FormatPaperback, OpenLibraryCoverID: 11111, CoverSHA256: oldSHA})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := env.st.PutWork(model.Work{Key: "/works/OL9302W", Title: "Dune Messiah", Authors: []string{"Frank Herbert"}})
	if err != nil {
		t.Fatal(err)
	}
	ed2, err := env.st.PutEdition(model.Edition{WorkID: w2.ID, Title: "Dune Messiah", Format: model.FormatHardcover, OpenLibraryCoverID: 22222, CoverSHA256: oldSHA})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: w1.ID, EditionID: ed1.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(alice.ID, service.AddBookInput{WorkID: w2.ID, EditionID: ed2.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(bob.ID, service.AddBookInput{WorkID: w1.ID, EditionID: ed1.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}

	action1 := fmt.Sprintf("/book/%d/cover/refetch", w1.ID)
	csrfAlice1 := extractCSRFForAction(t, env.get(fmt.Sprintf("/book/%d", w1.ID), aliceCookie).Body.String(), action1)
	csrfBob1 := extractCSRFForAction(t, env.get(fmt.Sprintf("/book/%d", w1.ID), bobCookie).Body.String(), action1)
	action2 := fmt.Sprintf("/book/%d/cover/refetch", w2.ID)
	csrfAlice2 := extractCSRFForAction(t, env.get(fmt.Sprintf("/book/%d", w2.ID), aliceCookie).Body.String(), action2)

	// 1. Alice refreshes w1/ed1 -> allowed.
	rec1 := env.postForm(action1, url.Values{"csrf": {csrfAlice1}}, aliceCookie)
	if rec1.Code != http.StatusSeeOther || popFlashValue(t, rec1, env, "msg") != "Cover refreshed." {
		t.Fatalf("first refetch = %d msg=%q err=%q", rec1.Code, popFlashValue(t, rec1, env, "msg"), popFlashValue(t, rec1, env, "err"))
	}
	hitsAfterFirst := coverHits.Load()
	if hitsAfterFirst == 0 {
		t.Fatal("expected first refetch to hit remote server")
	}

	// 2. Immediate 2nd click by Alice on w1/ed1 -> blocked by cooldown, remote skipped.
	recCool := env.postForm(action1, url.Values{"csrf": {csrfAlice1}}, aliceCookie)
	if recCool.Code != http.StatusSeeOther || recCool.Header().Get("Location") != fmt.Sprintf("/book/%d", w1.ID) {
		t.Fatalf("cooldown refetch = %d loc=%q", recCool.Code, recCool.Header().Get("Location"))
	}
	if errMsg := popFlashValue(t, recCool, env, "err"); errMsg != "Please wait a moment before refreshing this cover again." {
		t.Fatalf("cooldown err flash = %q", errMsg)
	}
	if coverHits.Load() != hitsAfterFirst {
		t.Fatalf("cooldown refetch hit remote server: before=%d after=%d", hitsAfterFirst, coverHits.Load())
	}

	// 3. Different user (Bob) on same edition (w1/ed1) -> allowed immediately.
	recBob := env.postForm(action1, url.Values{"csrf": {csrfBob1}}, bobCookie)
	if recBob.Code != http.StatusSeeOther || popFlashValue(t, recBob, env, "msg") != "Cover refreshed." {
		t.Fatalf("different user refetch = %d msg=%q err=%q", recBob.Code, popFlashValue(t, recBob, env, "msg"), popFlashValue(t, recBob, env, "err"))
	}
	if coverHits.Load() <= hitsAfterFirst {
		t.Fatal("expected different user refetch to hit remote server")
	}

	// 4. Same user (Alice) on different edition (w2/ed2) -> allowed immediately.
	hitsBeforeEd2 := coverHits.Load()
	recEd2 := env.postForm(action2, url.Values{"csrf": {csrfAlice2}}, aliceCookie)
	if recEd2.Code != http.StatusSeeOther || popFlashValue(t, recEd2, env, "msg") != "Cover refreshed." {
		t.Fatalf("different edition refetch = %d msg=%q err=%q", recEd2.Code, popFlashValue(t, recEd2, env, "msg"), popFlashValue(t, recEd2, env, "err"))
	}
	if coverHits.Load() <= hitsBeforeEd2 {
		t.Fatal("expected different edition refetch to hit remote server")
	}

	// 5. Transient error (HTTP 429) after cooldown expires preserves existing cover and flashes friendly message.
	updatedEd1, _ := env.st.GetEdition(ed1.ID)
	keptSHA := updatedEd1.CoverSHA256
	env.now = env.now.Add(coverRefetchCooldown)
	serveMode.Store(1)
	rec429 := env.postForm(action1, url.Values{"csrf": {csrfAlice1}}, aliceCookie)
	if rec429.Code != http.StatusSeeOther || rec429.Header().Get("Location") != fmt.Sprintf("/book/%d", w1.ID) {
		t.Fatalf("429 refetch = %d loc=%q", rec429.Code, rec429.Header().Get("Location"))
	}
	err429 := popFlashValue(t, rec429, env, "err")
	if err429 == "" || !strings.Contains(err429, "existing cover was kept") {
		t.Fatalf("429 refetch err flash = %q, want friendly cover-kept message", err429)
	}
	after429Ed1, _ := env.st.GetEdition(ed1.ID)
	if after429Ed1.CoverSHA256 != keptSHA {
		t.Fatalf("429 refetch altered cover: got %x, want %x", after429Ed1.CoverSHA256, keptSHA)
	}
	// Verify transient error classifier directly against typed and string markers.
	for _, te := range []error{
		catalog.ErrCoverTransient,
		fmt.Errorf("cover fetch failed: %w", catalog.ErrCoverTransient),
		fmt.Errorf("cover provider temporarily unavailable"),
		fmt.Errorf("provider cooldown active"),
		fmt.Errorf("transient upstream error"),
		fmt.Errorf("http 429 too many requests"),
		fmt.Errorf("dial timeout"),
		context.DeadlineExceeded,
	} {
		if !isTransientCoverRefetchError(te) {
			t.Errorf("isTransientCoverRefetchError(%q) = false, want true", te)
		}
	}

	// 6. Bounded map pruning: expired entries are pruned first, and active-only overflow fails closed.
	env.srv.coverRefetchMu.Lock()
	env.srv.coverRefetchCooldown = make(map[coverRefetchKey]time.Time, maxCoverRefetchCooldowns)
	for i := range maxCoverRefetchCooldowns - 1 {
		env.srv.coverRefetchCooldown[coverRefetchKey{userID: uint32(i + 100), editionID: 1}] = env.now.Add(10 * time.Second)
	}
	expiredKey := coverRefetchKey{userID: 99999, editionID: 1}
	env.srv.coverRefetchCooldown[expiredKey] = env.now.Add(-time.Second)
	env.srv.coverRefetchMu.Unlock()

	if !env.srv.claimCoverRefetchCooldown(500000, 99) {
		t.Fatal("claimCoverRefetchCooldown should succeed after pruning expired entry")
	}
	env.srv.coverRefetchMu.Lock()
	if gotLen := len(env.srv.coverRefetchCooldown); gotLen > maxCoverRefetchCooldowns {
		t.Fatalf("coverRefetchCooldown size after expired prune = %d, want <= %d", gotLen, maxCoverRefetchCooldowns)
	}
	if _, stillPresent := env.srv.coverRefetchCooldown[expiredKey]; stillPresent {
		t.Fatal("expired cooldown entry was not pruned")
	}
	// Now make all entries active, with one clearly oldest entry.
	oldestKey := coverRefetchKey{userID: 100, editionID: 1}
	env.srv.coverRefetchCooldown[oldestKey] = env.now.Add(time.Second)
	env.srv.coverRefetchMu.Unlock()

	rejectedKey := coverRefetchKey{userID: 500001, editionID: 99}
	if env.srv.claimCoverRefetchCooldown(rejectedKey.userID, rejectedKey.editionID) {
		t.Fatal("claimCoverRefetchCooldown should fail closed when map is full of active entries")
	}
	env.srv.coverRefetchMu.Lock()
	if gotLen := len(env.srv.coverRefetchCooldown); gotLen != maxCoverRefetchCooldowns {
		t.Fatalf("coverRefetchCooldown size after fail-closed rejection = %d, want %d", gotLen, maxCoverRefetchCooldowns)
	}
	if _, stillPresent := env.srv.coverRefetchCooldown[oldestKey]; !stillPresent {
		t.Fatal("active cooldown entry was evicted when map was full")
	}
	if _, inserted := env.srv.coverRefetchCooldown[rejectedKey]; inserted {
		t.Fatal("rejected cooldown entry was inserted when map was full")
	}
	env.srv.coverRefetchMu.Unlock()
}
