package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestFormatYearBCEAndMinInt16(t *testing.T) {
	cases := []struct {
		in   int16
		want string
	}{
		{0, ""},
		{1965, "1965"},
		{1, "1"},
		{-1, "1 BCE"},
		{-450, "450 BCE"},
		{-32768, "32768 BCE"},
	}
	for _, tc := range cases {
		if got := formatYear(tc.in); got != tc.want {
			t.Errorf("formatYear(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := formatYearParam("-32768"); got != "32768 BCE" {
		t.Errorf("formatYearParam(-32768) = %q, want 32768 BCE", got)
	}
	if got := formatYearParam("1990"); got != "1990" {
		t.Errorf("formatYearParam(1990) = %q, want 1990", got)
	}
}

func TestJournalRoutesThemesAndValidation(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"juser"},
		"email":    {"juser@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	w1, err := env.st.PutWork(model.Work{
		Key:         "work:histories",
		Title:       "The Histories",
		Authors:     []string{"Herodotus"},
		Year:        -430,
		MedianPages: 640,
	})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := env.st.PutEdition(model.Edition{
		WorkID:      w1.ID,
		Title:       w1.Title,
		Format:      model.FormatPaperback,
		PageCount:   640,
		PublishYear: 2003,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:      w1.ID,
		EditionID:   e1.ID,
		Status:      model.StatusReading,
		StartedDate: 20260201,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.UpdateStatus(1, w1.ID, model.StatusFinished, e1.ID, 20260215); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.RateAndReview(1, w1.ID, service.RateReviewInput{Rating: 18}); err != nil {
		t.Fatal(err)
	}

	wPaused, err := env.st.PutWork(model.Work{Key: "work:paused", Title: "Paused Book", Authors: []string{"A. Author"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{WorkID: wPaused.ID, Status: model.StatusPaused}); err != nil {
		t.Fatal(err)
	}

	// Invalid year / month return 400 cleanly.
	for _, bad := range []string{"/journal/abc", "/journal/0", "/journal/10000", "/journal/2026/0", "/journal/2026/13", "/journal/2026/xyz"} {
		rec := env.get(bad, sid)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", bad, rec.Code)
		}
	}

	// Index view omits unstyled theme toggle controls and ignores ?theme=.
	recIdx := env.get("/journal?theme=linen", sid)
	if recIdx.Code != http.StatusOK {
		t.Fatalf("GET /journal = %d", recIdx.Code)
	}
	assertZeroJSAndCSP(t, "/journal?theme=linen", recIdx, true)
	if body := recIdx.Body.String(); strings.Contains(body, "journal-theme-") || strings.Contains(body, "?theme=") || strings.Contains(body, "aria-label=\"Journal themes\"") || !strings.Contains(body, "2026") || !strings.Contains(body, "1 paused book") {
		t.Fatalf("unexpected /journal index body:\n%s", body)
	}

	// Untrusted theme value is strictly ignored.
	recBadTheme := env.get(`/journal?theme=evil%22%20onclick%3D%22alert(1)`, sid)
	if recBadTheme.Code != http.StatusOK {
		t.Fatalf("GET /journal bad theme = %d", recBadTheme.Code)
	}
	assertZeroJSAndCSP(t, "/journal bad theme", recBadTheme, true)
	if strings.Contains(recBadTheme.Body.String(), "evil") || strings.Contains(recBadTheme.Body.String(), "journal-theme-") {
		t.Fatalf("untrusted theme leaked into response")
	}

	// Annual wrap.
	recAnn := env.get("/journal/2026", sid)
	if recAnn.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026 = %d", recAnn.Code)
	}
	assertZeroJSAndCSP(t, "/journal/2026", recAnn, true)
	annBody := recAnn.Body.String()
	for _, want := range []string{"Jan 1–Dec 31, 2026", "The Histories", "430 BCE", "5th century BCE", "Herodotus", "640 pages", "Currently paused"} {
		if !strings.Contains(annBody, want) {
			t.Errorf("GET /journal/2026 missing %q", want)
		}
	}

	// Monthly wrap.
	recMo := env.get("/journal/2026/2", sid)
	if recMo.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026/2 = %d", recMo.Code)
	}
	assertZeroJSAndCSP(t, "/journal/2026/2", recMo, true)
	if !strings.Contains(recMo.Body.String(), "February 2026 Reading Journal") || !strings.Contains(recMo.Body.String(), "Feb 1–Feb 28, 2026") {
		t.Fatalf("unexpected /journal/2026/2 heading/period")
	}

	// Nav link present in both fast shelf renderer and base template.
	recShelf := env.get("/shelf", sid)
	if !strings.Contains(recShelf.Body.String(), `href="/journal"`) {
		t.Errorf("expected /shelf fast renderer nav to contain /journal link")
	}
}

func TestBookDetailEnrichmentsAndAddManualDuplicateWarning(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"buser"},
		"email":    {"buser@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	w1, err := env.st.PutWork(model.Work{
		Key:         "work:odyssey",
		Title:       "The Odyssey",
		Authors:     []string{"Homer"},
		Year:        -800,
		MedianPages: 541,
	})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := env.st.PutEdition(model.Edition{
		WorkID:       w1.ID,
		Title:        w1.Title,
		Format:       model.FormatHardcover,
		ISBN13:       "9780393089059",
		PageCount:    541,
		PublishYear:  2017,
		Contributors: []model.Contributor{{Name: "Emily Wilson", Role: "Translator"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := env.st.PutWork(model.Work{
		Key:     "work:iliad",
		Title:   "The Iliad",
		Authors: []string{"Homer"},
		Year:    -750,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:      w1.ID,
		EditionID:   e1.ID,
		Status:      model.StatusReading,
		StartedDate: 20260201,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:      w2.ID,
		Status:      model.StatusReading,
		StartedDate: 20260205,
	}); err != nil {
		t.Fatal(err)
	}

	recBook := env.get(fmt.Sprintf("/book/%d", w1.ID), sid)
	if recBook.Code != http.StatusOK {
		t.Fatalf("GET /book/%d = %d", w1.ID, recBook.Code)
	}
	assertZeroJSAndCSP(t, "/book/enrichments", recBook, true)
	body := recBook.Body.String()
	for _, want := range []string{"Emily Wilson (Translator)", "Original: 800 BCE", "Edition: 2017", "Also reading at the same time", "The Iliad"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /book/%d missing %q", w1.ID, want)
		}
	}

	// /add search shows edition-agnostic "In library — <status>".
	recAdd := env.get("/add?q=odyssey", sid)
	if recAdd.Code != http.StatusOK {
		t.Fatalf("GET /add?q=odyssey = %d", recAdd.Code)
	}
	if !strings.Contains(recAdd.Body.String(), "In library &mdash; Reading") || !strings.Contains(recAdd.Body.String(), "badge-reading") {
		t.Errorf("expected /add search result to show 'In library — Reading' with badge-reading")
	}

	// /add/manual detects ISBN conflict without creating a work (both without and with allow_duplicate=1).
	worksBefore := len(env.st.SearchWorks("", 0))
	csrf := extractCSRFForAction(t, recAdd.Body.String(), "/add/manual")
	isbn10, ok := model.ISBN13To10("9780393089059")
	if !ok {
		t.Fatal("failed to convert test ISBN-13 to ISBN-10")
	}
	for _, tc := range []struct {
		name           string
		isbn           string
		allowDuplicate string
	}{
		{name: "isbn13_no_confirm", isbn: "9780393089059", allowDuplicate: ""},
		{name: "isbn13_with_confirm", isbn: "9780393089059", allowDuplicate: "1"},
		{name: "isbn10_with_confirm", isbn: isbn10, allowDuplicate: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vals := url.Values{
				"csrf":    {csrf},
				"title":   {"Odyssey Copy"},
				"authors": {"Homer"},
				"isbn":    {tc.isbn},
				"status":  {"tbr"},
			}
			if tc.allowDuplicate != "" {
				vals.Set("allow_duplicate", tc.allowDuplicate)
			}
			recConflict := env.postForm("/add/manual", vals, sid)
			if recConflict.Code != http.StatusOK {
				t.Fatalf("POST /add/manual %s = %d, want 200 inline error", tc.name, recConflict.Code)
			}
			cbody := recConflict.Body.String()
			for _, want := range []string{"ISBN conflict:", fmt.Sprintf("/book/%d", w1.ID), "Remove or change the conflicting ISBN"} {
				if !strings.Contains(cbody, want) {
					t.Errorf("POST /add/manual %s missing %q", tc.name, want)
				}
			}
			if strings.Contains(cbody, `name="allow_duplicate"`) || strings.Contains(cbody, "Add anyway") {
				t.Errorf("POST /add/manual %s should not offer allow_duplicate bypass on ISBN conflict", tc.name)
			}
			if got := len(env.st.SearchWorks("", 0)); got != worksBefore {
				t.Fatalf("POST /add/manual %s created orphaned work: got %d works, want %d", tc.name, got, worksBefore)
			}
			csrf = extractCSRFForAction(t, cbody, "/add/manual")
		})
	}

	// Non-ISBN title+author duplicate still triggers a confirmable warning.
	recDup := env.postForm("/add/manual", url.Values{
		"csrf":    {csrf},
		"title":   {"The Odyssey"},
		"authors": {"Homer"},
		"status":  {"tbr"},
	}, sid)
	if recDup.Code != http.StatusOK {
		t.Fatalf("POST /add/manual title dup = %d, want 200 warning", recDup.Code)
	}
	dupBody := recDup.Body.String()
	if !strings.Contains(dupBody, "Possible duplicate found") || !strings.Contains(dupBody, fmt.Sprintf("/book/%d", w1.ID)) || !strings.Contains(dupBody, `name="allow_duplicate" value="1"`) {
		t.Fatalf("expected confirmable duplicate warning linking to /book/%d", w1.ID)
	}
	if got := len(env.st.SearchWorks("", 0)); got != worksBefore {
		t.Fatalf("title dup warning created orphaned work: got %d works, want %d", got, worksBefore)
	}

	// Confirming with allow_duplicate=1 (without conflicting ISBN) creates the enriched manual book.
	csrf2 := extractCSRFForAction(t, dupBody, "/add/manual")
	recCreate := env.postForm("/add/manual", url.Values{
		"csrf":            {csrf2},
		"allow_duplicate": {"1"},
		"title":           {"The Odyssey"},
		"subtitle":        {"A New Verse Translation"},
		"authors":         {"Homer"},
		"contributors":    {"Emily Wilson (Translator), Claire Danes (Narrator)"},
		"series_name":     {"Epic Cycle"},
		"series_position": {"2"},
		"description":     {"Odysseus sails home."},
		"year":            {"-800"},
		"pages":           {"541"},
		"format":          {"audiobook"},
		"status":          {"tbr"},
	}, sid)
	if recCreate.Code != http.StatusSeeOther {
		t.Fatalf("POST /add/manual allow_duplicate = %d, want 303", recCreate.Code)
	}
	loc := recCreate.Header().Get("Location")
	newIDStr := strings.TrimPrefix(loc, "/book/")
	newID, err := strconv.ParseUint(newIDStr, 10, 32)
	if err != nil || uint32(newID) == w1.ID {
		t.Fatalf("expected redirect to new manual work, got %q", loc)
	}
	recNew := env.get(loc, sid)
	if recNew.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", loc, recNew.Code)
	}
	newBody := recNew.Body.String()
	for _, want := range []string{"A New Verse Translation", "Odysseus sails home.", "Epic Cycle #2", "Emily Wilson (Translator)", "Claire Danes (Narrator)", "Original: 800 BCE"} {
		if !strings.Contains(newBody, want) {
			t.Errorf("GET %s missing %q", loc, want)
		}
	}
}

func TestJournalHeatmapStreaks(t *testing.T) {
	fixedNow := time.Date(2026, time.February, 14, 12, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Options{
		InsecureHTTP: true,
		Now:          func() time.Time { return fixedNow },
	})
	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"streakuser"},
		"email":    {"streak@example.com"},
		"password": {"password1234"},
	})
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	work, err := env.st.PutWork(model.Work{
		Key:         "work:streak",
		Title:       "Streak Book",
		Authors:     []string{"A. Reader"},
		MedianPages: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := env.st.PutEdition(model.Edition{
		WorkID:    work.ID,
		Title:     work.Title,
		Format:    model.FormatHardcover,
		PageCount: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:      work.ID,
		EditionID:   ed.ID,
		Status:      model.StatusReading,
		StartedDate: 20260201,
	}); err != nil {
		t.Fatal(err)
	}

	// Log a 4-day consecutive run earlier in Feb (Feb 1-4) and a 3-day run ending on fixedNow (Feb 12-14).
	for _, d := range []struct {
		day  int
		page uint32
	}{
		{1, 20}, {2, 40}, {3, 60}, {4, 80},
		{12, 100}, {13, 120}, {14, 140},
	} {
		at := time.Date(2026, time.February, d.day, 10, 0, 0, 0, time.UTC).Unix()
		if _, err := env.svc.LogProgress(1, work.ID, service.LogProgressInput{
			Unit:      model.UnitPages,
			Value:     d.page,
			EditionID: ed.ID,
			LoggedAt:  at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Period containing today: current streak = 3, longest streak = 4.
	recMo := env.get("/journal/2026/2", sid)
	if recMo.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026/2 = %d", recMo.Code)
	}
	moBody := recMo.Body.String()
	for _, want := range []string{
		"current streak 3, longest streak 4",
		"Current streak: 3d · Longest streak: 4d",
	} {
		if !strings.Contains(moBody, want) {
			t.Errorf("GET /journal/2026/2 missing %q", want)
		}
	}

	// Annual view also reports current streak = 3, longest streak = 4.
	recYr := env.get("/journal/2026", sid)
	if recYr.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026 = %d", recYr.Code)
	}
	yrBody := recYr.Body.String()
	for _, want := range []string{
		"current streak 3, longest streak 4",
		"Current streak: 3d · Longest streak: 4d",
	} {
		if !strings.Contains(yrBody, want) {
			t.Errorf("GET /journal/2026 missing %q", want)
		}
	}

	// Historical month not containing today: current streak = 0, longest streak = 0.
	recPast := env.get("/journal/2026/1", sid)
	if recPast.Code != http.StatusOK {
		t.Fatalf("GET /journal/2026/1 = %d", recPast.Code)
	}
	if !strings.Contains(recPast.Body.String(), "Current streak: 0d · Longest streak: 0d") {
		t.Errorf("GET /journal/2026/1 expected zero streaks for inactive month")
	}
}
