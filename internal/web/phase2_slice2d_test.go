package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func setupSlice2DUserAndBook(t *testing.T, abridged model.AbridgedState) (*testEnv, *http.Cookie, uint32, uint32, uint32) {
	t.Helper()
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"reader2d"},
		"email":    {"r2d@example.com"},
		"password": {"correct-horse-battery"},
	})
	if reg.Code != http.StatusSeeOther {
		t.Fatalf("register failed: %d", reg.Code)
	}
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}
	work, err := env.st.PutWork(model.Work{
		Key:            "work:phase2d",
		Title:          "The Dispossessed",
		Authors:        []string{"Ursula K. Le Guin"},
		Year:           1974,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneReflective | model.ToneHopeful,
		GenreThemes:    model.GenreFiction | model.GenreSciFi | model.GenreLiterary,
		MedianPages:    387,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.PutClassification(work.ID, model.Classification{
		ReadingProfile:  model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:        model.ToneReflective | model.ToneHopeful,
		GenreThemes:     model.GenreFiction | model.GenreSciFi | model.GenreLiterary,
		Source:          model.ClassificationAIInferred,
		Model:           "hb-cls-1",
		TaxonomyVersion: 2,
		ClassifiedAt:    time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC).Unix(),
		Themes:          []string{"anarchism", "utopia"},
		ContentWarnings: []string{"famine"},
	}); err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:       work.ID,
		Title:        work.Title,
		Format:       model.FormatAudiobook,
		Abridged:     abridged,
		AudioSeconds: 36000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:      work.ID,
		EditionID:   ed.ID,
		Status:      model.StatusReading,
		StartedDate: 20260110,
	}); err != nil {
		t.Fatal(err)
	}
	return env, sid, 1, work.ID, ed.ID
}

func TestToneAndProfileOverridePrecheckedAndClearAndProvenance(t *testing.T) {
	env, sid, uid, workID, _ := setupSlice2DUserAndBook(t, model.AbridgedUnknown)

	// Set a tone + profile override directly.
	overridden := true
	tones := model.ToneAtmospheric | model.ToneTense
	profMask := model.ProfileOverrideDemand
	profVal := model.DemandAccessible
	if _, err := env.svc.PatchRateReviewAndOverrides(uid, workID, service.PatchBookInput{
		ProfileOverrideMask: &profMask,
		ProfileOverride:     &profVal,
		ToneOverridden:      &overridden,
		ToneOverride:        &tones,
	}); err != nil {
		t.Fatal(err)
	}

	page := env.get(fmt.Sprintf("/book/%d", workID), sid)
	if page.Code != http.StatusOK {
		t.Fatalf("GET book: %d", page.Code)
	}
	assertZeroJSAndCSP(t, "book with taxonomy overrides", page, true)
	body := page.Body.String()

	// Check provenance on overridden tones and profile.
	if !strings.Contains(body, "Atmospheric (custom)") || !strings.Contains(body, "Tense (custom)") {
		t.Fatalf("expected (custom) provenance on overridden tones")
	}
	if !strings.Contains(body, "Accessible (custom)") {
		t.Fatalf("expected (custom) provenance on overridden profile axis")
	}
	// Check tone checkboxes are pre-checked for saved overrides, NOT unset tones.
	if !strings.Contains(body, `<input type="checkbox" name="tones" value="atmospheric" checked>`) {
		t.Fatalf("expected atmospheric tone checkbox to be pre-checked")
	}
	if !strings.Contains(body, `<input type="checkbox" name="tones" value="tense" checked>`) {
		t.Fatalf("expected tense tone checkbox to be pre-checked")
	}
	if strings.Contains(body, `<input type="checkbox" name="tones" value="witty" checked>`) {
		t.Fatalf("expected witty tone checkbox to be unchecked")
	}
	// Check classification provenance.
	for _, want := range []string{"AI-inferred", "hb-cls-1", "Taxonomy v2", "2026-03-15", "anarchism, utopia", "famine"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected classification provenance %q in book page", want)
		}
	}
	// AbridgedUnknown must be omitted.
	if strings.Contains(body, "Unabridged") || strings.Contains(body, "Abridged") {
		t.Errorf("expected AbridgedUnknown to be omitted")
	}

	// Re-submit overrides keeping pre-checked tones and profile.
	ovAction := fmt.Sprintf("/book/%d/overrides", workID)
	csrf := extractCSRFForAction(t, body, ovAction)
	rec := env.postForm(ovAction, url.Values{
		"csrf":            {csrf},
		"demand":          {"accessible"},
		"tone_overridden": {"1"},
		"tones":           {"atmospheric", "tense"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST overrides: %d", rec.Code)
	}
	det, err := env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if !det.UserBook.ToneOverridden || det.UserBook.ToneOverride != (model.ToneAtmospheric|model.ToneTense) ||
		det.UserBook.ProfileOverrideMask != model.ProfileOverrideDemand || det.EffectiveProfile.Demand() != model.AxisExtremeA {
		t.Fatalf("overrides wiped or changed: ub=%+v effProf=%x", det.UserBook, det.EffectiveProfile)
	}

	// Clear tone override back to catalog defaults.
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), ovAction)
	rec = env.postForm(ovAction, url.Values{
		"csrf":                {csrf},
		"tone_overridden":     {"1"},
		"tones":               {"atmospheric"},
		"clear_tone_override": {"1"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST clear overrides: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if det.UserBook.ToneOverridden || det.UserBook.ToneOverride != 0 {
		t.Fatalf("expected tone overrides cleared, got overridden=%v mask=%v", det.UserBook.ToneOverridden, det.UserBook.ToneOverride)
	}
	if det.EffectiveTone != (model.ToneReflective | model.ToneHopeful) {
		t.Fatalf("expected effective tones to revert to catalog default, got %v", det.EffectiveTone)
	}
}

func TestTranslatorReviewAndAbridgedAndExportsAndStatsGenre(t *testing.T) {
	env, sid, uid, workID, _ := setupSlice2DUserAndBook(t, model.AbridgedUnabridged)

	page := env.get(fmt.Sprintf("/book/%d", workID), sid)
	body := page.Body.String()
	if !strings.Contains(body, "Unabridged") {
		t.Fatalf("expected Unabridged label on book page")
	}
	if !strings.Contains(body, `<summary class="small muted">Add translation</summary>`) {
		t.Fatalf("expected collapsed Add translation details section")
	}

	trAction := fmt.Sprintf("/book/%d/translator", workID)
	trCSRF := extractCSRFForAction(t, body, trAction)
	trRec := env.postForm(trAction, url.Values{
		"csrf":       {trCSRF},
		"translator": {"Emily Wilson"},
	}, sid)
	if trRec.Code != http.StatusSeeOther {
		t.Fatalf("POST translator: %d", trRec.Code)
	}
	det, err := env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if det.Translator != "Emily Wilson" {
		t.Fatalf("expected translator Emily Wilson, got %q", det.Translator)
	}

	// Submitting review without translator field preserves saved Translator.
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	reviewAction := fmt.Sprintf("/book/%d/review", workID)
	csrf := extractCSRFForAction(t, page.Body.String(), reviewAction)
	rec := env.postForm(reviewAction, url.Values{
		"csrf":        {csrf},
		"rating":      {"18"},
		"review_text": {"Brilliant updated"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST review without translator: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if det.Translator != "Emily Wilson" {
		t.Fatalf("omitting translator field wiped Translator: %q", det.Translator)
	}

	// Favorite pin/unpin.
	favAction := fmt.Sprintf("/book/%d/favorite", workID)
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), favAction)
	rec = env.postForm(favAction, url.Values{
		"csrf":          {csrf},
		"favorite":      {"1"},
		"favorite_rank": {"2"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST favorite: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if !det.UserBook.Favorite || det.UserBook.FavoriteRank != 2 {
		t.Fatalf("expected Favorite=true Rank=2, got %v %d", det.UserBook.Favorite, det.UserBook.FavoriteRank)
	}
	// Reject favorite=0 with rank > 0.
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), favAction)
	env.postForm(favAction, url.Values{
		"csrf":          {csrf},
		"favorite_rank": {"3"},
	}, sid)
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if !det.UserBook.Favorite || det.UserBook.FavoriteRank != 2 {
		t.Fatalf("expected invalid favorite=0 rank=3 to leave favorite untouched, got %v %d", det.UserBook.Favorite, det.UserBook.FavoriteRank)
	}

	// Log real progress first, then add decoupled Quote note and verify shelf skips annotation.
	if _, err := env.svc.LogProgress(uid, workID, service.LogProgressInput{
		Unit:     model.UnitPercent,
		Value:    42,
		LoggedAt: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	noteAction := fmt.Sprintf("/book/%d/note", workID)
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), noteAction)
	rec = env.postForm(noteAction, url.Values{
		"csrf":         {csrf},
		"kind":         {"quote"},
		"location":     {"Ch. 7, p. 201"},
		"anchor_unit":  {"pages"},
		"anchor_value": {"201"},
		"text":         {"You cannot buy the revolution."},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST note: %d", rec.Code)
	}
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	body = page.Body.String()
	for _, want := range []string{"Quote", "Ch. 7, p. 201", "You cannot buy the revolution."} {
		if !strings.Contains(body, want) {
			t.Errorf("expected note content %q on book page", want)
		}
	}
	shelfRec := env.get("/shelf", sid)
	if !strings.Contains(shelfRec.Body.String(), "42%") {
		t.Fatalf("expected /shelf to keep 42%% progress and skip UnitAnnotation")
	}

	// Mark DNF with dnf_kind=soft, then update read-through rating/reflection/dnf_kind to hard.
	dnfAction := fmt.Sprintf("/book/%d/dnf", workID)
	csrf = extractCSRFForAction(t, body, dnfAction)
	rec = env.postForm(dnfAction, url.Values{
		"csrf":        {csrf},
		"dnf_kind":    {"soft"},
		"dnf_percent": {"45"},
		"ended_date":  {"2026-02-05"},
		"dnf_reason":  {"Too busy"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST dnf: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if len(det.ReadThroughs) != 1 || det.ReadThroughs[0].DNFKind != model.DNFSoft {
		t.Fatalf("expected soft DNF, got %+v", det.ReadThroughs)
	}
	rid := det.ReadThroughs[0].ID
	readAction := fmt.Sprintf("/book/%d/read/%d", workID, rid)
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), readAction)
	rec = env.postForm(readAction, url.Values{
		"csrf":       {csrf},
		"rating":     {"3.5"},
		"reflection": {"Will not return"},
		"dnf_kind":   {"hard"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST read update: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	rt := det.ReadThroughs[0]
	if rt.Rating != 14 || rt.Reflection != "Will not return" || rt.DNFKind != model.DNFHard {
		t.Fatalf("unexpected updated ReadThrough: rating=%d refl=%q kind=%v", rt.Rating, rt.Reflection, rt.DNFKind)
	}

	// Stats & Journal show Phase 2 counts and stats genre filter works.
	statsRec := env.get("/stats?genre=sci-fi", sid)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET /stats?genre=sci-fi: %d", statsRec.Code)
	}
	assertZeroJSAndCSP(t, "/stats?genre=sci-fi", statsRec, true)
	sBody := statsRec.Body.String()
	for _, want := range []string{"Genre &amp; Subject: Sci-Fi", "Favorites:", "Soft DNF:", "Hard DNF:", "Unclassified:"} {
		if !strings.Contains(sBody, want) {
			t.Errorf("expected %q on /stats", want)
		}
	}
	for _, jPath := range []string{"/journal", "/journal/2026"} {
		jRec := env.get(jPath, sid)
		if jRec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", jPath, jRec.Code)
		}
		jBody := strings.ToLower(jRec.Body.String())
		for _, want := range []string{"favorites:", "unclassified:", "soft", "hard"} {
			if !strings.Contains(jBody, want) {
				t.Errorf("expected %q on %s", want, jPath)
			}
		}
	}

	// Companion CSV exports require auth and return proper headers + content.
	if unauth := env.get("/export/reads.csv"); unauth.Code != http.StatusSeeOther {
		t.Fatalf("unauth reads.csv: %d, want 303", unauth.Code)
	}
	if unauth := env.get("/export/notes.csv"); unauth.Code != http.StatusSeeOther {
		t.Fatalf("unauth notes.csv: %d, want 303", unauth.Code)
	}
	readsCSV := env.get("/export/reads.csv", sid)
	if readsCSV.Code != http.StatusOK {
		t.Fatalf("GET /export/reads.csv: %d", readsCSV.Code)
	}
	if readsCSV.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(readsCSV.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("bad reads.csv headers: %v", readsCSV.Header())
	}
	if !strings.Contains(readsCSV.Body.String(), "The Dispossessed") {
		t.Fatalf("expected book title in reads.csv")
	}
	notesCSV := env.get("/export/notes.csv", sid)
	if notesCSV.Code != http.StatusOK {
		t.Fatalf("GET /export/notes.csv: %d", notesCSV.Code)
	}
	if notesCSV.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(notesCSV.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("bad notes.csv headers: %v", notesCSV.Header())
	}
	if !strings.Contains(notesCSV.Body.String(), "You cannot buy the revolution.") {
		t.Fatalf("expected quote text in notes.csv")
	}

	// Soft delete -> Trash view -> Restore.
	removeAction := fmt.Sprintf("/book/%d/remove", workID)
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), removeAction)
	rec = env.postForm(removeAction, url.Values{"csrf": {csrf}}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST remove: %d", rec.Code)
	}
	activeShelf := env.get("/shelf", sid)
	if strings.Contains(activeShelf.Body.String(), "The Dispossessed") {
		t.Fatalf("removed book should not appear on active /shelf")
	}
	trashShelf := env.get("/shelf?show=removed", sid)
	if trashShelf.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed: %d", trashShelf.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?show=removed", trashShelf, true)
	tBody := trashShelf.Body.String()
	if !strings.Contains(tBody, "The Dispossessed") {
		t.Fatalf("expected removed book in trash view")
	}
	restoreAction := fmt.Sprintf("/book/%d/restore", workID)
	csrf = extractCSRFForAction(t, tBody, restoreAction)
	rec = env.postForm(restoreAction, url.Values{"csrf": {csrf}, "return": {"trash"}}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST restore: %d", rec.Code)
	}
	activeShelf = env.get("/shelf", sid)
	if !strings.Contains(activeShelf.Body.String(), "The Dispossessed") {
		t.Fatalf("restored book should reappear on active /shelf")
	}

	// Remove with wipe_text=1 wipes review text.
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), removeAction)
	rec = env.postForm(removeAction, url.Values{"csrf": {csrf}, "wipe_text": {"1"}}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST remove wipe_text: %d", rec.Code)
	}
	// Book detail shows In Trash + restore button.
	removedPage := env.get(fmt.Sprintf("/book/%d", workID), sid)
	if !strings.Contains(removedPage.Body.String(), "In Trash") {
		t.Fatalf("expected In Trash badge on soft-deleted book page")
	}
	csrf = extractCSRFForAction(t, removedPage.Body.String(), restoreAction)
	rec = env.postForm(restoreAction, url.Values{"csrf": {csrf}}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST restore from book page: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatal(err)
	}
	if det.UserBookText.ReviewText != "" {
		t.Fatalf("expected wipe_text=1 to clear ReviewText, got %q", det.UserBookText.ReviewText)
	}
}

func TestPhase2AstraReviewFixes(t *testing.T) {
	env, sid, uid, workID, edID := setupSlice2DUserAndBook(t, model.AbridgedUnknown)
	if _, err := env.st.PutEdition(model.Edition{
		WorkID: workID,
		Title:  "The Dispossessed",
		ISBN13: "9780061054884",
		Format: model.FormatPaperback,
	}); err != nil {
		t.Fatalf("PutEdition isbn: %v", err)
	}

	// Add a second book with an earlier title so we can verify Trash search & sort.
	workA, err := env.st.PutWork(model.Work{
		Key:     "work:phase2d-alpha",
		Title:   "Alpha Orbit",
		Authors: []string{"A. Author"},
		Year:    2020,
	})
	if err != nil {
		t.Fatalf("PutWork alpha: %v", err)
	}
	edA, err := env.st.PutEdition(model.Edition{
		WorkID: workA.ID,
		Title:  workA.Title,
		Format: model.FormatHardcover,
	})
	if err != nil {
		t.Fatalf("PutEdition alpha: %v", err)
	}
	if _, err := env.svc.AddBook(uid, service.AddBookInput{
		WorkID:    workA.ID,
		EditionID: edA.ID,
		Status:    model.StatusTBR,
	}); err != nil {
		t.Fatalf("AddBook alpha: %v", err)
	}

	// P2 #10: Read-through rating editor uses a consistent 0-5 star scale.
	if _, _, err := env.svc.FinishBook(uid, workID, service.FinishBookInput{}); err != nil {
		t.Fatalf("FinishBook: %v", err)
	}
	det, err := env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatalf("GetBookDetail: %v", err)
	}
	if len(det.ReadThroughs) != 1 {
		t.Fatalf("expected 1 read-through, got %d", len(det.ReadThroughs))
	}
	rid := det.ReadThroughs[0].ID
	readAction := fmt.Sprintf("/book/%d/read/%d", workID, rid)

	page := env.get(fmt.Sprintf("/book/%d", workID), sid)
	if !strings.Contains(page.Body.String(), "0–5 stars") {
		t.Fatalf("expected read-through rating label to state 0–5 stars")
	}
	csrf := extractCSRFForAction(t, page.Body.String(), readAction)
	rec := env.postForm(readAction, url.Values{
		"csrf":   {csrf},
		"rating": {"4"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST read rating 4: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatalf("GetBookDetail after rating 4: %v", err)
	}
	if got := det.ReadThroughs[0].Rating; got != model.Rating(16) {
		t.Fatalf("submitting read-through rating '4' got %d, want 16 (4.0 stars)", got)
	}
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	if !strings.Contains(page.Body.String(), `value="4.0"`) {
		t.Fatalf("expected read-through rating input to display value=\"4.0\"")
	}

	// Half-star value parses consistently, and old quarter-star integer "16" is rejected.
	csrf = extractCSRFForAction(t, page.Body.String(), readAction)
	rec = env.postForm(readAction, url.Values{
		"csrf":   {csrf},
		"rating": {"4.5"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST read rating 4.5: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatalf("GetBookDetail after rating 4.5: %v", err)
	}
	if got := det.ReadThroughs[0].Rating; got != model.Rating(18) {
		t.Fatalf("submitting read-through rating '4.5' got %d, want 18 (4.5 stars)", got)
	}

	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), readAction)
	rec = env.postForm(readAction, url.Values{
		"csrf":   {csrf},
		"rating": {"16"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST read rating 16: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatalf("GetBookDetail after invalid rating 16: %v", err)
	}
	if got := det.ReadThroughs[0].Rating; got != model.Rating(18) {
		t.Fatalf("invalid read-through rating '16' changed rating to %d, want unchanged 18", got)
	}

	// Verify empty string clears rating.
	page = env.get(fmt.Sprintf("/book/%d", workID), sid)
	csrf = extractCSRFForAction(t, page.Body.String(), readAction)
	rec = env.postForm(readAction, url.Values{
		"csrf":   {csrf},
		"rating": {""},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST read rating empty: %d", rec.Code)
	}
	det, err = env.svc.GetBookDetail(uid, workID)
	if err != nil {
		t.Fatalf("GetBookDetail after clearing rating: %v", err)
	}
	if got := det.ReadThroughs[0].Rating; got != 0 {
		t.Fatalf("clearing read-through rating got %d, want 0", got)
	}

	// Silence unused edID from helper.
	_ = edID

	// Soft-delete both books via service, then backdate Alpha Orbit's DeletedAt so
	// deleted_desc (The Dispossessed first) is the opposite of title_asc (Alpha Orbit first).
	if err := env.svc.RemoveBook(uid, workA.ID, false); err != nil {
		t.Fatalf("RemoveBook alpha: %v", err)
	}
	if err := env.svc.RemoveBook(uid, workID, false); err != nil {
		t.Fatalf("RemoveBook dispossessed: %v", err)
	}
	var alphaUB model.UserBook
	if err := env.st.ViewLibrary(uid, func(v store.LibraryView) error {
		alphaUB, _ = v.GetBook(workA.ID)
		return nil
	}); err != nil {
		t.Fatalf("ViewLibrary alpha: %v", err)
	}
	alphaUB.DeletedAt -= 60
	if _, err := env.st.PutUserBook(uid, alphaUB); err != nil {
		t.Fatalf("PutUserBook alpha backdate: %v", err)
	}

	// P2 #4: /add local ISBN and text lookup paths must NOT show trashed book as "In library".
	for _, tc := range []struct {
		name string
		path string
	}{
		{"isbn fast path", "/add?q=9780061054884"},
		{"text fast path", "/add?q=Dispossessed"},
	} {
		addRec := env.get(tc.path, sid)
		if addRec.Code != http.StatusOK {
			t.Fatalf("%s GET %s: %d", tc.name, tc.path, addRec.Code)
		}
		body := addRec.Body.String()
		if !strings.Contains(body, "The Dispossessed") {
			t.Fatalf("%s expected trashed catalog work title in results", tc.name)
		}
		if strings.Contains(body, "In library") {
			t.Fatalf("%s must not show 'In library' badge for trashed book", tc.name)
		}
		if !strings.Contains(body, "+ Add") {
			t.Fatalf("%s expected '+ Add' button for trashed book", tc.name)
		}
	}

	// P2 #6: Trash view supports query filter, sort, and default deleted_desc sort.
	trashDefault := env.get("/shelf?show=removed", sid)
	if trashDefault.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed: %d", trashDefault.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?show=removed", trashDefault, true)
	dBody := trashDefault.Body.String()
	if !strings.Contains(dBody, "Recently Deleted") {
		t.Fatalf("expected default Trash sort label 'Recently Deleted'")
	}
	if !strings.Contains(dBody, `name="show" value="removed"`) {
		t.Fatalf("expected Trash search form to preserve show=removed")
	}
	if !strings.Contains(dBody, `name="sort" value="deleted_desc"`) {
		t.Fatalf("expected Trash search form to preserve default sort=deleted_desc")
	}
	idxDisp := strings.Index(dBody, "The Dispossessed")
	idxAlpha := strings.Index(dBody, "Alpha Orbit")
	if idxDisp < 0 || idxAlpha < 0 || idxDisp > idxAlpha {
		t.Fatalf("expected deleted_desc default order (The Dispossessed before Alpha Orbit), got disp=%d alpha=%d", idxDisp, idxAlpha)
	}

	trashFiltered := env.get("/shelf?show=removed&q=Dispossessed", sid)
	if trashFiltered.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed&q=Dispossessed: %d", trashFiltered.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?show=removed&q=Dispossessed", trashFiltered, true)
	fBody := trashFiltered.Body.String()
	if !strings.Contains(fBody, "The Dispossessed") || strings.Contains(fBody, "Alpha Orbit") {
		t.Fatalf("expected Trash query filter to show only The Dispossessed")
	}

	trashSorted := env.get("/shelf?show=removed&sort=title_asc", sid)
	if trashSorted.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed&sort=title_asc: %d", trashSorted.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?show=removed&sort=title_asc", trashSorted, true)
	sBody := trashSorted.Body.String()
	idxAlpha = strings.Index(sBody, "Alpha Orbit")
	idxDisp = strings.Index(sBody, "The Dispossessed")
	if idxAlpha < 0 || idxDisp < 0 || idxAlpha > idxDisp {
		t.Fatalf("expected title_asc Trash order (Alpha Orbit before The Dispossessed), got alpha=%d disp=%d", idxAlpha, idxDisp)
	}
	if !strings.Contains(sBody, `name="sort" value="title_asc"`) {
		t.Fatalf("expected Trash search form to preserve sort=title_asc")
	}
}

func TestBookNoteAnchorUnitDisplay(t *testing.T) {
	env, sid, uid, workID, _ := setupSlice2DUserAndBook(t, model.AbridgedUnknown)

	notes := []service.AddNoteInput{
		{WorkID: workID, Kind: model.NoteThought, AnchorUnit: model.UnitPages, AnchorValue: 25, Text: "page-anchor-note"},
		{WorkID: workID, Kind: model.NoteThought, AnchorUnit: model.UnitPercent, AnchorValue: 25, Text: "pct-anchor-note"},
		{WorkID: workID, Kind: model.NoteThought, AnchorUnit: model.UnitAudioSeconds, AnchorValue: 25, Text: "sec-anchor-note"},
		{WorkID: workID, Kind: model.NoteQuote, Location: "Ch. 2", AnchorUnit: model.UnitPages, AnchorValue: 40, Text: "loc-plus-anchor-note"},
		{WorkID: workID, Kind: model.NoteThought, Location: "p. 12", AnchorUnit: model.UnitPages, AnchorValue: 12, Text: "dedup-anchor-note"},
		{WorkID: workID, Kind: model.NoteThought, AnchorUnit: model.UnitAnnotation, AnchorValue: 0, Text: "unanchored-note"},
	}
	for _, in := range notes {
		if _, err := env.svc.AddNote(uid, in); err != nil {
			t.Fatalf("AddNote %q: %v", in.Text, err)
		}
	}

	page := env.get(fmt.Sprintf("/book/%d", workID), sid)
	if page.Code != http.StatusOK {
		t.Fatalf("GET book: %d", page.Code)
	}
	assertZeroJSAndCSP(t, "book with distinct note anchor units", page, true)
	body := collapseWS(page.Body.String())

	for _, want := range []string{
		`<span class="muted">p. 25</span> &mdash; page-anchor-note`,
		`<span class="muted">25%</span> &mdash; pct-anchor-note`,
		`<span class="muted">25s</span> &mdash; sec-anchor-note`,
		`<span class="muted">Ch. 2 (p. 40)</span> &mdash; loc-plus-anchor-note`,
		`<span class="muted">p. 12</span> &mdash; dedup-anchor-note`,
		`<span class="tag">Thought</span> &mdash; unanchored-note`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in book page body", want)
		}
	}
}
