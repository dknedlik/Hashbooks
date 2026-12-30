package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

var reTagScan = regexp.MustCompile(`(?is)</?([a-z][a-z0-9]*)\b[^>]*>`)

func assertNoNestedFormsOrInputInAnchor(t *testing.T, label, body string) {
	t.Helper()
	formDepth := 0
	anchorDepth := 0
	for _, m := range reTagScan.FindAllStringSubmatch(body, -1) {
		raw := strings.ToLower(m[0])
		tag := strings.ToLower(m[1])
		closing := strings.HasPrefix(raw, "</")
		switch tag {
		case "form":
			if closing {
				formDepth--
				if formDepth < 0 {
					t.Fatalf("%s: unmatched </form>", label)
				}
			} else {
				formDepth++
				if formDepth > 1 {
					t.Fatalf("%s: nested <form> tag detected", label)
				}
			}
		case "a":
			if closing {
				anchorDepth--
				if anchorDepth < 0 {
					t.Fatalf("%s: unmatched </a>", label)
				}
			} else {
				anchorDepth++
			}
		case "input":
			if !closing && anchorDepth > 0 {
				t.Fatalf("%s: <input> nested inside <a> tag: %s", label, raw)
			}
		}
	}
	if formDepth != 0 {
		t.Fatalf("%s: unclosed <form> (depth=%d)", label, formDepth)
	}
	if anchorDepth != 0 {
		t.Fatalf("%s: unclosed <a> (depth=%d)", label, anchorDepth)
	}
}

func extractBulkCSRF(t *testing.T, body string) string {
	t.Helper()
	return extractCSRFForAction(t, body, "/shelf/bulk")
}

func popFlashValue(t *testing.T, rec *httptest.ResponseRecorder, env *testEnv, kind string) string {
	t.Helper()
	c := findCookie(rec, env.srv.flashCookieName(kind))
	if c == nil {
		return ""
	}
	v, err := url.QueryUnescape(c.Value)
	if err != nil {
		t.Fatalf("unescape flash %s: %v", kind, err)
	}
	return v
}

func setupSlice3CUserAndBooks(t *testing.T) (*testEnv, *http.Cookie, uint32, []uint32, uint8) {
	t.Helper()
	env := newTestEnv(t, Options{InsecureHTTP: true})
	user, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "reader3c",
		Email:    "r3c@example.test",
		Password: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"reader3c"},
		"password":   {"correct-horse-battery"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	shelf, err := env.svc.CreateShelf(user.ID, "Sci-Fi Picks")
	if err != nil {
		t.Fatal(err)
	}

	type seed struct {
		key          string
		title        string
		author       string
		year         int16
		pages        uint32
		abridged     model.AbridgedState
		contributors []model.Contributor
		status       model.Status
		rating       model.Rating
		fav          bool
		favRank      uint8
	}
	seeds := []seed{
		{
			key:          "3c:alpha",
			title:        "Alpha Star",
			author:       "Author A",
			year:         1980,
			pages:        200,
			abridged:     model.AbridgedUnabridged,
			contributors: []model.Contributor{{Name: "Moira Vance", Role: "narrator"}},
			status:       model.StatusFinished,
			rating:       12,
			fav:          true,
			favRank:      1,
		},
		{
			key:          "3c:beta",
			title:        "Beta Moon",
			author:       "Author B",
			year:         2015,
			pages:        500,
			abridged:     model.AbridgedYes,
			contributors: []model.Contributor{{Name: "Ken Sato", Role: "translator"}},
			status:       model.StatusReading,
			rating:       20,
		},
		{
			key:      "3c:gamma",
			title:    "Gamma Tide",
			author:   "Author C",
			year:     1995,
			pages:    350,
			abridged: model.AbridgedUnknown,
			status:   model.StatusDNF,
			rating:   8,
		},
		{
			key:      "3c:delta",
			title:    "Delta Dawn",
			author:   "Author D",
			year:     2022,
			pages:    150,
			abridged: model.AbridgedUnabridged,
			status:   model.StatusDNF,
			rating:   16,
		},
	}

	workIDs := make([]uint32, 0, len(seeds))
	for _, sd := range seeds {
		w, err := env.st.PutWork(model.Work{
			Key:         sd.key,
			Title:       sd.title,
			Authors:     []string{sd.author},
			Year:        sd.year,
			MedianPages: sd.pages,
		})
		if err != nil {
			t.Fatalf("PutWork %s: %v", sd.key, err)
		}
		ed, err := env.st.PutEdition(model.Edition{
			WorkID:       w.ID,
			Title:        sd.title,
			Format:       model.FormatAudiobook,
			PageCount:    sd.pages,
			PublishYear:  sd.year,
			Abridged:     sd.abridged,
			Contributors: sd.contributors,
		})
		if err != nil {
			t.Fatalf("PutEdition %s: %v", sd.key, err)
		}
		if _, err := env.svc.AddBook(user.ID, service.AddBookInput{
			WorkID:      w.ID,
			EditionID:   ed.ID,
			Status:      model.StatusReading,
			StartedDate: 20260101,
		}); err != nil {
			t.Fatalf("AddBook %s: %v", sd.key, err)
		}
		if sd.status == model.StatusFinished {
			if _, _, err := env.svc.FinishBook(user.ID, w.ID, service.FinishBookInput{
				EndedDate: 20260115,
			}); err != nil {
				t.Fatalf("FinishBook %s: %v", sd.key, err)
			}
		}
		if sd.rating != 0 {
			r := sd.rating
			if _, err := env.svc.PatchRateReviewAndOverrides(user.ID, w.ID, service.PatchBookInput{
				Rating: &r,
			}); err != nil {
				t.Fatalf("PatchRating %s: %v", sd.key, err)
			}
		}
		if sd.fav {
			if _, err := env.svc.SetFavorite(user.ID, w.ID, true, sd.favRank); err != nil {
				t.Fatalf("SetFavorite %s: %v", sd.key, err)
			}
		}
		workIDs = append(workIDs, w.ID)
	}

	// Add a thought note on Alpha and a quote note on Beta.
	if _, err := env.svc.AddNote(user.ID, service.AddNoteInput{
		WorkID: workIDs[0],
		Kind:   model.NoteThought,
		Text:   "Opening chapter sets the tone.",
	}); err != nil {
		t.Fatalf("AddNote thought: %v", err)
	}
	if _, err := env.svc.AddNote(user.ID, service.AddNoteInput{
		WorkID: workIDs[1],
		Kind:   model.NoteQuote,
		Text:   "The moon remembers what the tide forgets.",
	}); err != nil {
		t.Fatalf("AddNote quote: %v", err)
	}

	// Mark Gamma as Hard DNF and Delta as Soft DNF.
	if _, _, err := env.svc.MarkDNF(user.ID, workIDs[2], service.MarkDNFInput{
		DNFKind: model.DNFHard,
	}); err != nil {
		t.Fatalf("MarkDNF gamma: %v", err)
	}
	if _, _, err := env.svc.MarkDNF(user.ID, workIDs[3], service.MarkDNFInput{
		DNFKind: model.DNFSoft,
	}); err != nil {
		t.Fatalf("MarkDNF delta: %v", err)
	}

	return env, sid, user.ID, workIDs, shelf.Slot
}

func TestShelfBulkActionsCSRFAndZeroJS(t *testing.T) {
	env, sid, uid, workIDs, slot := setupSlice3CUserAndBooks(t)
	w0 := strconv.FormatUint(uint64(workIDs[0]), 10)
	w1 := strconv.FormatUint(uint64(workIDs[1]), 10)
	slotStr := strconv.Itoa(int(slot))

	// Strict Zero-JS + strict CSP on /shelf with bulk controls & no nested forms.
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}
	shelfRec := env.get("/shelf", sid, nojs)
	if shelfRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf strict = %d", shelfRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/shelf strict", shelfRec, true)
	shelfBody := shelfRec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "/shelf", shelfBody)
	if !strings.Contains(shelfBody, `id="bulk-form"`) || !strings.Contains(shelfBody, `form="bulk-form"`) {
		t.Fatalf("missing bulk form or form=bulk-form checkboxes on /shelf")
	}

	bulkCSRF := extractBulkCSRF(t, shelfBody)

	// Missing & invalid CSRF rejected with 403.
	if rec := env.postForm("/shelf/bulk", url.Values{"work_ids": {w0}, "action": {"remove_book"}}, sid); rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF = %d, want 403", rec.Code)
	}
	if rec := env.postForm("/shelf/bulk", url.Values{"csrf": {"bad-token"}, "work_ids": {w0}, "action": {"remove_book"}}, sid); rec.Code != http.StatusForbidden {
		t.Fatalf("invalid CSRF = %d, want 403", rec.Code)
	}

	// Open-redirect targets rejected -> redirected safely to /shelf.
	for _, target := range []string{
		"https://evil.example/shelf",
		"//evil.example/shelf",
		`/\evil.example/shelf`,
		"/shelf/../settings",
		"/shelfevil",
		"/settings",
		"javascript:alert(1)",
		"/shelf\r\nX-Injected: 1",
	} {
		rec := env.postForm("/shelf/bulk", url.Values{
			"csrf":     {bulkCSRF},
			"return":   {target},
			"work_ids": {w0},
			"action":   {"set_favorite"},
			"favorite": {"1"},
		}, sid)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/shelf" {
			t.Fatalf("open redirect %q -> %d %q, want 303 /shelf", target, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Valid local /shelf?... return path preserved.
	rec := env.postForm("/shelf/bulk", url.Values{
		"csrf":       {bulkCSRF},
		"return":     {"/shelf?status=reading&sort=title_desc"},
		"work_ids":   {w0, w1},
		"action":     {"add_shelf"},
		"shelf_slot": {slotStr},
	}, sid)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/shelf?status=reading&sort=title_desc" {
		t.Fatalf("add_shelf redirect = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if msg := popFlashValue(t, rec, env, "msg"); !strings.Contains(msg, "Updated 2 books.") {
		t.Fatalf("add_shelf flash = %q", msg)
	}
	page, _ := env.svc.ListBooks(uid, service.BooksFilter{ShelfSlot: int(slot)})
	if page.Total != 2 {
		t.Fatalf("expected 2 books in shelf slot %d after add_shelf, got %d", slot, page.Total)
	}

	// remove_shelf
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":       {bulkCSRF},
		"work_ids":   {w1},
		"action":     {"remove_shelf"},
		"shelf_slot": {slotStr},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove_shelf = %d", rec.Code)
	}
	page, _ = env.svc.ListBooks(uid, service.BooksFilter{ShelfSlot: int(slot)})
	if page.Total != 1 {
		t.Fatalf("expected 1 book in shelf slot %d after remove_shelf, got %d", slot, page.Total)
	}

	// set_favorite (true & false)
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w1},
		"action":   {"set_favorite"},
		"favorite": {"1"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set_favorite=1 = %d", rec.Code)
	}
	if b, err := env.svc.GetBookDetail(uid, workIDs[1]); err != nil || !b.UserBook.Favorite {
		t.Fatalf("expected work %d favorite=true, err=%v", workIDs[1], err)
	}
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w1},
		"action":   {"set_favorite"},
		"favorite": {"0"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set_favorite=0 = %d", rec.Code)
	}
	if b, err := env.svc.GetBookDetail(uid, workIDs[1]); err != nil || b.UserBook.Favorite {
		t.Fatalf("expected work %d favorite=false, err=%v", workIDs[1], err)
	}

	// set_status (DNF with dnf_kind=hard) and reject dnf_kind with non-DNF status.
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w0},
		"action":   {"set_status"},
		"status":   {"reading"},
		"dnf_kind": {"hard"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("invalid dnf_kind status = %d", rec.Code)
	}
	if errMsg := popFlashValue(t, rec, env, "err"); errMsg == "" {
		t.Fatalf("expected error flash for dnf_kind with non-DNF status")
	}
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w0},
		"action":   {"set_status"},
		"status":   {"dnf"},
		"dnf_kind": {"hard"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set_status dnf = %d", rec.Code)
	}
	if b, err := env.svc.GetBookDetail(uid, workIDs[0]); err != nil || b.UserBook.Status != model.StatusDNF {
		t.Fatalf("expected work %d DNF, got %+v err=%v", workIDs[0], b.UserBook.Status, err)
	}

	// owned_formats actions: add, remove, set/clear.
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":          {bulkCSRF},
		"work_ids":      {w0, w1},
		"action":        {"add_owned_format"},
		"owned_formats": {"ebook", "audiobook"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("add_owned_format = %d", rec.Code)
	}
	if b, _ := env.svc.GetBookDetail(uid, workIDs[0]); b.UserBook.OwnedFormats != (model.OwnEbook | model.OwnAudiobook) {
		t.Fatalf("add_owned_format got %v", b.UserBook.OwnedFormats)
	}
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":          {bulkCSRF},
		"work_ids":      {w0},
		"action":        {"remove_owned_format"},
		"owned_formats": {"ebook"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove_owned_format = %d", rec.Code)
	}
	if b, _ := env.svc.GetBookDetail(uid, workIDs[0]); b.UserBook.OwnedFormats != model.OwnAudiobook {
		t.Fatalf("remove_owned_format got %v", b.UserBook.OwnedFormats)
	}
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w0},
		"action":   {"set_owned_formats"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set_owned_formats clear = %d", rec.Code)
	}
	if b, _ := env.svc.GetBookDetail(uid, workIDs[0]); b.UserBook.OwnedFormats != 0 {
		t.Fatalf("set_owned_formats clear got %v, want 0", b.UserBook.OwnedFormats)
	}

	// Partial invalid work ID: one real + one nonexistent -> 1 updated, 1 skipped.
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w1, "999999"},
		"action":   {"set_favorite"},
		"favorite": {"1"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("partial invalid bulk = %d", rec.Code)
	}
	if msg := popFlashValue(t, rec, env, "msg"); !strings.Contains(msg, "Updated 1 book (1 skipped).") {
		t.Fatalf("partial invalid flash = %q", msg)
	}

	// Malformed work ID and empty selection rejected with error flash.
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {"abc"},
		"action":   {"remove_book"},
	}, sid)
	if errMsg := popFlashValue(t, rec, env, "err"); errMsg == "" {
		t.Fatalf("expected error flash for malformed work_ids")
	}
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":   {bulkCSRF},
		"action": {"remove_book"},
	}, sid)
	if errMsg := popFlashValue(t, rec, env, "err"); errMsg == "" {
		t.Fatalf("expected error flash for empty work_ids")
	}

	// remove_book -> moves to Trash.
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {bulkCSRF},
		"work_ids": {w0, w1},
		"action":   {"remove_book"},
	}, sid)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove_book = %d", rec.Code)
	}
	if msg := popFlashValue(t, rec, env, "msg"); !strings.Contains(msg, "Updated 2 books.") {
		t.Fatalf("remove_book flash = %q", msg)
	}

	// Trash renders restore_book bulk control with strict Zero-JS & no nested forms.
	trashRec := env.get("/shelf?show=removed", sid, nojs)
	if trashRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed = %d", trashRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/shelf?show=removed strict", trashRec, true)
	trashBody := trashRec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "/shelf?show=removed", trashBody)
	if !strings.Contains(trashBody, `value="restore_book"`) {
		t.Fatalf("expected restore_book option in Trash bulk form")
	}
	trashCSRF := extractBulkCSRF(t, trashBody)
	rec = env.postForm("/shelf/bulk", url.Values{
		"csrf":     {trashCSRF},
		"return":   {"/shelf?show=removed"},
		"work_ids": {w0, w1},
		"action":   {"restore_book"},
	}, sid)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/shelf?show=removed" {
		t.Fatalf("restore_book redirect = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if msg := popFlashValue(t, rec, env, "msg"); !strings.Contains(msg, "Updated 2 books.") {
		t.Fatalf("restore_book flash = %q", msg)
	}
	trashPage, _ := env.svc.ListBooks(uid, service.BooksFilter{RemovedOnly: true})
	if trashPage.Total != 0 {
		t.Fatalf("expected empty trash after restore_book, got %d", trashPage.Total)
	}
}

func TestShelfNewFiltersAndSorts(t *testing.T) {
	env, sid, _, _, _ := setupSlice3CUserAndBooks(t)

	tests := []struct {
		query   string
		want    []string
		notWant []string
		chip    string
	}{
		{
			query:   "/shelf?favorite_only=1",
			want:    []string{"Alpha Star"},
			notWant: []string{"Beta Moon", "Gamma Tide", "Delta Dawn"},
			chip:    "Favorites",
		},
		{
			query:   "/shelf?fav=1",
			want:    []string{"Alpha Star"},
			notWant: []string{"Beta Moon", "Gamma Tide", "Delta Dawn"},
			chip:    "Favorites",
		},
		{
			query:   "/shelf?contributor=moira+vance",
			want:    []string{"Alpha Star"},
			notWant: []string{"Beta Moon", "Gamma Tide", "Delta Dawn"},
			chip:    "Contributor: moira vance",
		},
		{
			query:   "/shelf?dnf_kind=hard",
			want:    []string{"Gamma Tide"},
			notWant: []string{"Alpha Star", "Beta Moon", "Delta Dawn"},
			chip:    "DNF: Hard DNF",
		},
		{
			query:   "/shelf?abridged=abridged",
			want:    []string{"Beta Moon"},
			notWant: []string{"Alpha Star", "Gamma Tide", "Delta Dawn"},
			chip:    "Edition: Abridged",
		},
		{
			query:   "/shelf?abridged=unabridged",
			want:    []string{"Alpha Star", "Delta Dawn"},
			notWant: []string{"Beta Moon", "Gamma Tide"},
			chip:    "Edition: Unabridged",
		},
		{
			query:   "/shelf?has_notes=1",
			want:    []string{"Alpha Star", "Beta Moon"},
			notWant: []string{"Gamma Tide", "Delta Dawn"},
			chip:    "Has notes",
		},
		{
			query:   "/shelf?has_quote=1",
			want:    []string{"Beta Moon"},
			notWant: []string{"Alpha Star", "Gamma Tide", "Delta Dawn"},
			chip:    "Has quote",
		},
	}

	for _, tc := range tests {
		rec := env.get(tc.query, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", tc.query, rec.Code)
		}
		assertZeroJSAndCSP(t, tc.query, rec, true)
		body := rec.Body.String()
		for _, w := range tc.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing expected book %q", tc.query, w)
			}
		}
		for _, nw := range tc.notWant {
			if strings.Contains(body, nw) {
				t.Errorf("%s: unexpected book %q", tc.query, nw)
			}
		}
		if tc.chip != "" && !strings.Contains(body, tc.chip) {
			t.Errorf("%s: missing chip %q", tc.query, tc.chip)
		}
	}

	// Verify all 6 new sort orders on rendered /shelf HTML.
	sortTests := []struct {
		sort  string
		order []string
	}{
		{"title_desc", []string{"Gamma Tide", "Delta Dawn", "Beta Moon", "Alpha Star"}},
		{"rating_asc", []string{"Gamma Tide", "Alpha Star", "Delta Dawn", "Beta Moon"}},
		{"pages_asc", []string{"Delta Dawn", "Alpha Star", "Gamma Tide", "Beta Moon"}},
		{"pages_desc", []string{"Beta Moon", "Gamma Tide", "Alpha Star", "Delta Dawn"}},
		{"pub_year_asc", []string{"Alpha Star", "Gamma Tide", "Beta Moon", "Delta Dawn"}},
		{"pub_year_desc", []string{"Delta Dawn", "Beta Moon", "Gamma Tide", "Alpha Star"}},
	}
	for _, st := range sortTests {
		path := "/shelf?sort=" + st.sort
		rec := env.get(path, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, rec.Code)
		}
		body := rec.Body.String()
		prev := -1
		for _, title := range st.order {
			idx := strings.Index(body, `<div class="book-card-title">`+title+`</div>`)
			if idx < 0 {
				t.Fatalf("%s: missing card %q", path, title)
			}
			if idx <= prev {
				t.Fatalf("%s: wrong order at %q (idx=%d <= prev=%d)", path, title, idx, prev)
			}
			prev = idx
		}
	}
}

func TestShelfAuthorSort(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	user, err := env.svc.RegisterLocal(service.RegisterInput{
		Handle:   "authorweb",
		Email:    "authorweb@example.test",
		Password: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	uid := user.ID
	loginRec := env.postAnonForm(t, "/login", url.Values{
		"identifier": {"authorweb"},
		"password":   {"correct-horse-battery"},
	})
	sid := findCookie(loginRec, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	w1, _ := env.st.PutWork(model.Work{Key: "wa-bronte-e", Title: "Wuthering Heights", Authors: []string{"Brontë, Emily"}})
	w2, _ := env.st.PutWork(model.Work{Key: "wa-bronte-c", Title: "Jane Eyre", Authors: []string{"Brontë, Charlotte"}})
	w3, _ := env.st.PutWork(model.Work{Key: "wa-dumas-z", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas, père"}})
	w4, _ := env.st.PutWork(model.Work{Key: "wa-dumas-a", Title: "The Count of Monte Cristo", Authors: []string{"Dumas, Alexandre"}})
	w5, _ := env.st.PutWork(model.Work{Key: "wa-anon", Title: "Beowulf"})
	for _, wid := range []uint32{w5.ID, w3.ID, w1.ID, w4.ID, w2.ID} {
		if _, err := env.svc.AddBook(uid, service.AddBookInput{WorkID: wid, Status: model.StatusTBR}); err != nil {
			t.Fatalf("AddBook(%d): %v", wid, err)
		}
	}

	sortCases := []struct {
		sort  string
		label string
		order []string
	}{
		{
			sort:  "author_asc",
			label: "Author A–Z",
			order: []string{"Jane Eyre", "Wuthering Heights", "The Count of Monte Cristo", "The Three Musketeers", "Beowulf"},
		},
		{
			sort:  "author_desc",
			label: "Author Z–A",
			order: []string{"The Count of Monte Cristo", "The Three Musketeers", "Wuthering Heights", "Jane Eyre", "Beowulf"},
		},
	}

	for _, tc := range sortCases {
		path := "/shelf?sort=" + tc.sort
		rec := env.get(path, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		assertZeroJSAndCSP(t, path, rec, true)
		body := rec.Body.String()
		for _, opt := range []string{"sort=author_asc", "Author A–Z", "sort=author_desc", "Author Z–A"} {
			if !strings.Contains(body, opt) {
				t.Fatalf("%s: sort menu missing %q", path, opt)
			}
		}
		if !strings.Contains(body, tc.label) {
			t.Fatalf("%s: missing active sort label %q", path, tc.label)
		}
		prev := -1
		for _, title := range tc.order {
			idx := strings.Index(body, `<div class="book-card-title">`+title+`</div>`)
			if idx < 0 {
				t.Fatalf("%s: missing card %q", path, title)
			}
			if idx <= prev {
				t.Fatalf("%s: wrong order at %q (idx=%d <= prev=%d)", path, title, idx, prev)
			}
			prev = idx
		}
	}

	// Verify Trash view also renders author_asc / author_desc sort options.
	trashRec := env.get("/shelf?show=removed&sort=author_asc", sid)
	if trashRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed&sort=author_asc = %d", trashRec.Code)
	}
	assertZeroJSAndCSP(t, "/shelf?show=removed&sort=author_asc", trashRec, true)
	if !strings.Contains(trashRec.Body.String(), "Author A–Z") || !strings.Contains(trashRec.Body.String(), "Author Z–A") {
		t.Fatalf("trash sort menu missing Author A–Z / Author Z–A options")
	}

	// Save smart shelf with sort=author_asc from a filtered /shelf view and verify round-trip.
	filteredRec := env.get("/shelf?status=tbr&sort=author_asc", sid)
	if filteredRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf?status=tbr&sort=author_asc = %d", filteredRec.Code)
	}
	filteredBody := filteredRec.Body.String()
	if !strings.Contains(filteredBody, `name="sort" value="author_asc"`) {
		t.Fatalf("missing hidden sort=author_asc input on smart-save form")
	}
	saveCSRF := extractCSRFForAction(t, filteredBody, "/shelf/smart")
	createRec := env.postForm("/shelf/smart", url.Values{
		"csrf":   {saveCSRF},
		"name":   {"Author Sorted"},
		"status": {"tbr"},
		"sort":   {"author_asc"},
	}, sid)
	if createRec.Code != http.StatusSeeOther || !strings.HasPrefix(createRec.Header().Get("Location"), "/shelf?smart=") {
		t.Fatalf("create smart shelf with author_asc = %d %q", createRec.Code, createRec.Header().Get("Location"))
	}
	shelves, err := env.svc.ListSmartShelves(uid)
	if err != nil || len(shelves) != 1 || shelves[0].Sort != "author_asc" {
		t.Fatalf("ListSmartShelves = %+v, err=%v", shelves, err)
	}
	viewRec := env.get(createRec.Header().Get("Location"), sid)
	if viewRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", createRec.Header().Get("Location"), viewRec.Code)
	}
	assertZeroJSAndCSP(t, createRec.Header().Get("Location"), viewRec, true)
}

func TestSmartShelfSavesAndLoadsNewFields(t *testing.T) {
	env, sid, uid, _, _ := setupSlice3CUserAndBooks(t)

	// Open filtered /shelf and verify smart-save form includes all 6 new hidden inputs.
	filteredURL := "/shelf?favorite_only=1&contributor=Moira+Vance&abridged=unabridged&has_notes=1&sort=pages_desc"
	rec := env.get(filteredURL, sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET filtered shelf = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`name="favorite_only" value="1"`,
		`name="contributor" value="Moira Vance"`,
		`name="abridged" value="unabridged"`,
		`name="has_notes" value="1"`,
		`name="sort" value="pages_desc"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing hidden input %s on smart-save form", want)
		}
	}

	// Reject deleted_desc on SmartShelf creation.
	saveCSRF := extractCSRFForAction(t, body, "/shelf/smart")
	badRec := env.postForm("/shelf/smart", url.Values{
		"csrf": {saveCSRF},
		"name": {"Bad Trash Smart"},
		"sort": {"deleted_desc"},
	}, sid)
	if badRec.Code != http.StatusSeeOther || badRec.Header().Get("Location") != "/shelf" {
		t.Fatalf("deleted_desc smart shelf = %d %q", badRec.Code, badRec.Header().Get("Location"))
	}
	if errMsg := popFlashValue(t, badRec, env, "err"); errMsg == "" {
		t.Fatalf("expected error flash for deleted_desc smart shelf sort")
	}

	// Save smart shelf with all 6 new fields.
	createRec := env.postForm("/shelf/smart", url.Values{
		"csrf":          {saveCSRF},
		"name":          {"All 6 Fields"},
		"favorite_only": {"1"},
		"contributor":   {"Moira Vance"},
		"dnf_kind":      {"hard"},
		"abridged":      {"unabridged"},
		"has_notes":     {"1"},
		"has_quote":     {"1"},
		"sort":          {"title_desc"},
	}, sid)
	if createRec.Code != http.StatusSeeOther {
		t.Fatalf("create smart shelf = %d", createRec.Code)
	}
	loc := createRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/shelf?smart=") {
		t.Fatalf("unexpected location %q", loc)
	}

	shelves, err := env.svc.ListSmartShelves(uid)
	if err != nil || len(shelves) != 1 {
		t.Fatalf("ListSmartShelves = %+v, err=%v", shelves, err)
	}
	sh := shelves[0]
	if !sh.FavoriteOnly || sh.Contributor != "Moira Vance" || sh.DNFKind != model.DNFHard ||
		sh.AbridgedFilter != model.AbridgedFilterUnabridged || !sh.HasNotes || !sh.HasQuote || sh.Sort != "title_desc" {
		t.Fatalf("smart shelf fields not preserved: %+v", sh)
	}

	// Save a second smart shelf matching Alpha Star and verify rendering /shelf?smart=<id>.
	alphaRec := env.postForm("/shelf/smart", url.Values{
		"csrf":          {saveCSRF},
		"name":          {"Moira Favs"},
		"favorite_only": {"1"},
		"contributor":   {"Moira Vance"},
		"abridged":      {"unabridged"},
		"has_notes":     {"1"},
		"sort":          {"pub_year_desc"},
	}, sid)
	if alphaRec.Code != http.StatusSeeOther {
		t.Fatalf("create second smart shelf = %d", alphaRec.Code)
	}
	alphaLoc := alphaRec.Header().Get("Location")
	viewRec := env.get(alphaLoc, sid)
	if viewRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", alphaLoc, viewRec.Code)
	}
	assertZeroJSAndCSP(t, alphaLoc, viewRec, true)
	viewBody := viewRec.Body.String()
	if !strings.Contains(viewBody, "Alpha Star") || strings.Contains(viewBody, "Beta Moon") ||
		strings.Contains(viewBody, "Gamma Tide") || strings.Contains(viewBody, "Delta Dawn") {
		t.Fatalf("smart shelf %s returned wrong books", alphaLoc)
	}
	for _, want := range []string{"Favorites", "Contributor: Moira Vance", "Edition: Unabridged", "Has notes"} {
		if !strings.Contains(viewBody, want) {
			t.Fatalf("smart shelf %s missing active chip %q", alphaLoc, want)
		}
	}

	// Live search endpoint also returns updated HTML with bulk controls and no nested forms.
	liveRec := env.do(http.MethodGet, "/shelf?q=Alpha", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
	if liveRec.Code != http.StatusOK {
		t.Fatalf("live search = %d", liveRec.Code)
	}
	liveBody := liveRec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "live /shelf?q=Alpha", liveBody)
	if !strings.Contains(liveBody, "Alpha Star") || !strings.Contains(liveBody, `action="/shelf/bulk"`) {
		t.Fatalf("live search missing Alpha Star or bulk form")
	}
}

func TestShelfContributorFilterControlZeroJS(t *testing.T) {
	env, sid, _, _, _ := setupSlice3CUserAndBooks(t)
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Base /shelf in strict Zero-JS mode renders the visible native contributor input.
	rec := env.get("/shelf", sid, nojs)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /shelf strict = %d", rec.Code)
	}
	assertStrictZeroJSAndCSP(t, "/shelf strict contributor", rec, true)
	body := rec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "/shelf contributor", body)
	if strings.Contains(strings.ToLower(body), "<select") {
		t.Fatalf("/shelf must not contain <select> controls")
	}
	for _, want := range []string{
		`<summary>Contributor</summary>`,
		`<label class="sr-only" for="f-contributor">Contributor</label>`,
		`<input id="f-contributor" name="contributor" type="search" maxlength="128" value="" placeholder="Translator or narrator">`,
		`>Apply</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/shelf missing contributor control snippet %s", want)
		}
	}

	// Filtered /shelf preserves all other active filters inside the contributor form.
	filtered := "/shelf?status=reading&q=Beta&favorite_only=1&abridged=abridged&has_notes=1&sort=pages_desc&contributor=Ken+Sato"
	rec2 := env.get(filtered, sid, nojs)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET filtered shelf = %d", rec2.Code)
	}
	assertStrictZeroJSAndCSP(t, "filtered /shelf strict contributor", rec2, true)
	body2 := rec2.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "filtered /shelf contributor", body2)
	if strings.Contains(strings.ToLower(body2), "<select") {
		t.Fatalf("filtered /shelf must not contain <select> controls")
	}

	// Extract the contributor filter form block and inspect its hidden inputs and reset link.
	start := strings.Index(body2, `<summary>Contributor: Ken Sato</summary>`)
	if start < 0 {
		t.Fatalf("missing active contributor summary on filtered /shelf")
	}
	end := strings.Index(body2[start:], `</details>`)
	if end < 0 {
		t.Fatalf("unclosed contributor filter <details>")
	}
	block := body2[start : start+end]
	for _, want := range []string{
		`<form method="get" action="/shelf"`,
		`name="status" value="reading"`,
		`name="q" value="Beta"`,
		`name="favorite_only" value="1"`,
		`name="abridged" value="abridged"`,
		`name="has_notes" value="1"`,
		`name="sort" value="pages_desc"`,
		`<input id="f-contributor" name="contributor" type="search" maxlength="128" value="Ken Sato" placeholder="Translator or narrator">`,
		`Any contributor`,
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("contributor filter form missing %s\nblock=%s", want, block)
		}
	}
	if strings.Contains(block, `name="contributor" type="hidden"`) || strings.Contains(block, `type="hidden" name="contributor"`) {
		t.Fatalf("contributor filter form must not duplicate contributor as hidden input")
	}

	// Trash omits show=removed inside the contributor filter form so applying leaves Trash.
	trashRec := env.get("/shelf?show=removed", sid, nojs)
	if trashRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf?show=removed = %d", trashRec.Code)
	}
	trashBody := trashRec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "/shelf?show=removed contributor", trashBody)
	if strings.Contains(strings.ToLower(trashBody), "<select") {
		t.Fatalf("/shelf?show=removed must not contain <select> controls")
	}
	tStart := strings.Index(trashBody, `<summary>Contributor</summary>`)
	if tStart < 0 {
		t.Fatalf("missing contributor summary in Trash")
	}
	tEnd := strings.Index(trashBody[tStart:], `</details>`)
	if tEnd < 0 {
		t.Fatalf("unclosed contributor filter <details> in Trash")
	}
	tBlock := trashBody[tStart : tStart+tEnd]
	if strings.Contains(tBlock, `name="show" value="removed"`) {
		t.Fatalf("contributor filter form in Trash should omit show=removed")
	}

	// Live fragment includes the contributor control with zero nested forms or <select>.
	liveRec := env.do(http.MethodGet, "/shelf?contributor=Moira", nil, "", []*http.Cookie{sid}, map[string]string{"X-HB-Live": "1"})
	if liveRec.Code != http.StatusOK {
		t.Fatalf("live search = %d", liveRec.Code)
	}
	liveBody := liveRec.Body.String()
	assertNoNestedFormsOrInputInAnchor(t, "live contributor", liveBody)
	if strings.Contains(strings.ToLower(liveBody), "<select") {
		t.Fatalf("live fragment must not contain <select> controls")
	}
	if !strings.Contains(liveBody, `<summary>Contributor: Moira</summary>`) || !strings.Contains(liveBody, `id="f-contributor"`) {
		t.Fatalf("live fragment missing active contributor control")
	}
}
