package mcp_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

const (
	wantCSP = "default-src 'none'; script-src 'none'; frame-ancestors 'none'"
	testPW  = "correct horse battery staple"
)

type env struct {
	st         *store.Store
	svc        *service.Service
	cat        *catalog.Catalog
	srv        *mcp.Server
	now        time.Time
	alice, bob model.User
	aliceRO    string
	aliceRW    string
	aliceRWID  uint32
	bobRW      string
	work1      model.Work
	work2      model.Work
	ed1        model.Edition
	edAudio    model.Edition
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newEnv(t *testing.T, olHandler http.HandlerFunc) *env {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	})
	e := &env{st: st, now: time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)}
	e.svc = service.New(st, service.Options{
		Now:              func() time.Time { return e.now },
		PBKDF2Iterations: 2,
		SessionTTL:       time.Hour,
	})
	var catOpts catalog.Options
	catOpts.Now = func() time.Time { return e.now }
	catOpts.CoverDir = t.TempDir()
	if olHandler != nil {
		catOpts.OpenLibraryBaseURL = "https://openlibrary.org"
		catOpts.CoversBaseURL = "https://covers.openlibrary.org"
		catOpts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			olHandler(rec, r)
			return rec.Result(), nil
		})}
	} else {
		catOpts.DisableRemote = true
	}
	e.cat = catalog.New(st, e.svc, catOpts)
	e.srv = mcp.New(e.svc, e.cat)

	e.alice = check(e.svc.RegisterLocal(service.RegisterInput{Handle: "alice", DisplayName: "Alice", Email: "alice@example.com", Password: testPW}))(t)
	e.alice, err = e.svc.UpdateProfile(e.alice.ID, service.UpdateProfileInput{
		Handle: "alice", DisplayName: "Alice Reader", Email: "alice@example.com",
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 12, Pages: 3600}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.bob = check(e.svc.RegisterLocal(service.RegisterInput{Handle: "bob", DisplayName: "Bob", Email: "bob@example.com", Password: testPW}))(t)

	e.aliceRO, _ = check2(e.svc.CreateAccessToken(e.alice.ID, "ro", model.ScopeRead))(t)
	var rwTok model.AccessToken
	e.aliceRW, rwTok = check2(e.svc.CreateAccessToken(e.alice.ID, "rw", model.ScopeRead|model.ScopeWrite))(t)
	e.aliceRWID = rwTok.ID
	e.bobRW, _ = check2(e.svc.CreateAccessToken(e.bob.ID, "bob-rw", model.ScopeRead|model.ScopeWrite))(t)

	e.work1 = check(st.PutWork(model.Work{
		Key: "w1", Title: "The Quiet Harbor", Authors: []string{"M. Vance"},
		Year: 2024, MedianPages: 300,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneAtmospheric | model.ToneReflective,
		GenreThemes:    model.GenreFiction | model.GenreMystery | model.GenreLiterary,
	}))(t)
	if err := st.PutWorkMeta(model.WorkMeta{
		WorkID: e.work1.ID, Subtitle: "A Novel", Description: "Foggy coastal mystery.",
		SeriesName: "Harbor", SeriesPosition: "1", Subjects: []string{"coastal", "mystery"},
	}); err != nil {
		t.Fatal(err)
	}
	e.work2 = check(st.PutWork(model.Work{
		Key: "w2", Title: "Harbor Storms", Authors: []string{"M. Vance"},
		Year: 2025, MedianPages: 250,
		ReadingProfile: model.DemandAccessible | model.PacePropulsive | model.ContinuityDipIn | model.EmotionalWeightGentle,
		ToneMask:       model.ToneTense | model.ToneWitty,
		GenreThemes:    model.GenreFiction | model.GenreMystery,
	}))(t)
	e.ed1 = check(st.PutEdition(model.Edition{
		WorkID: e.work1.ID, Title: "Quiet Harbor HC", Format: model.FormatHardcover,
		ISBN13: "9780123456789", PageCount: 320, Publisher: "North Press", PublishYear: 2024,
	}))(t)
	e.edAudio = check(st.PutEdition(model.Edition{
		WorkID: e.work1.ID, Title: "Quiet Harbor Audio", Format: model.FormatAudiobook,
		AudioSeconds: 7200, ASIN: "B099999999",
	}))(t)
	return e
}

func check[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func check2[A, B any](a A, b B, err error) func(*testing.T) (A, B) {
	return func(t *testing.T) (A, B) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return a, b
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type callRes struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func (e *env) doRaw(t *testing.T, method, auth string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/mcp", bytes.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	assertSecurityHeaders(t, rec)
	return rec
}

func assertSecurityHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("CSP = %q, want %q", got, wantCSP)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func (e *env) rpc(t *testing.T, token string, payload any) rpcResp {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec := e.doRaw(t, http.MethodPost, "Bearer "+token, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var resp rpcResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc response %q: %v", rec.Body.String(), err)
	}
	return resp
}

func (e *env) callTool(t *testing.T, token, name string, args map[string]any) callRes {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	resp := e.rpc(t, token, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
	}
	var out callRes
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	return out
}

func TestProtocolLifecycleAndErrors(t *testing.T) {
	e := newEnv(t, nil)

	// Non-POST rejected with 405 and security headers.
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := e.doRaw(t, m, "Bearer "+e.aliceRO, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", m, rec.Code)
		}
	}

	// Oversized request body (> 1 MiB) rejected with 413.
	big := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping","params":"`), bytes.Repeat([]byte{'a'}, 1<<20)...)
	big = append(big, []byte(`"}`)...)
	rec := e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}

	// Parse error (-32700) strictly for malformed JSON syntax / trailing garbage.
	for _, raw := range []string{`{invalid`, `{"jsonrpc":"2.0","id":1,"method":"ping"}{}`} {
		rec := e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("raw %q HTTP %d", raw, rec.Code)
		}
		var resp rpcResp
		noErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		if resp.Error == nil || resp.Error.Code != -32700 || string(resp.ID) != "null" {
			t.Fatalf("raw %q resp = %+v, want -32700 with null id", raw, resp)
		}
	}

	// Valid JSON that is not an object or non-empty batch array -> -32600.
	for _, raw := range []string{`[]`, `123`, `"str"`, `null`, `true`} {
		rec := e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("raw %q HTTP %d", raw, rec.Code)
		}
		var resp rpcResp
		noErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		if resp.Error == nil || resp.Error.Code != -32600 || string(resp.ID) != "null" {
			t.Fatalf("raw %q resp = %+v, want -32600 with null id", raw, resp)
		}
	}

	// Batch: mixed request + notification + invalid element.
	rec = e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte(`[
		{"jsonrpc":"2.0","id":1,"method":"ping"},
		{"jsonrpc":"2.0","method":"notifications/initialized"},
		123
	]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var batchOut []rpcResp
	noErr(t, json.Unmarshal(rec.Body.Bytes(), &batchOut))
	if len(batchOut) != 2 || string(batchOut[0].ID) != "1" || batchOut[0].Error != nil || batchOut[1].Error == nil || batchOut[1].Error.Code != -32600 {
		t.Fatalf("unexpected batch response: %+v", batchOut)
	}

	// Batch of notifications only -> 202 Accepted with empty body.
	rec = e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte(`[
		{"jsonrpc":"2.0","method":"notifications/initialized"},
		{"jsonrpc":"2.0","method":"notifications/initialized"}
	]`))
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification batch got HTTP %d body=%q", rec.Code, rec.Body.String())
	}

	// Oversized batch (> 32 items) -> -32600.
	items := make([]string, 33)
	for i := range items {
		items[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, i+1)
	}
	rec = e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte("["+strings.Join(items, ",")+"]"))
	var tooBig rpcResp
	noErr(t, json.Unmarshal(rec.Body.Bytes(), &tooBig))
	if tooBig.Error == nil || tooBig.Error.Code != -32600 {
		t.Fatalf("oversized batch resp = %+v, want -32600", tooBig)
	}

	// Invalid request (-32600).
	for _, payload := range []map[string]any{
		{"jsonrpc": "1.0", "id": 1, "method": "ping"},
		{"jsonrpc": "2.0", "id": 2},
		{"jsonrpc": "2.0", "id": true, "method": "ping"},
	} {
		resp := e.rpc(t, e.aliceRO, payload)
		if resp.Error == nil || resp.Error.Code != -32600 {
			t.Fatalf("payload %+v resp = %+v, want -32600", payload, resp)
		}
	}

	// Unknown method (-32601).
	resp := e.rpc(t, e.aliceRO, map[string]any{"jsonrpc": "2.0", "id": "abc", "method": "bogus/method"})
	if resp.Error == nil || resp.Error.Code != -32601 || string(resp.ID) != `"abc"` {
		t.Fatalf("unknown method resp = %+v", resp)
	}

	// Unknown tool and invalid args (-32602).
	for _, params := range []map[string]any{
		{"name": "delete_everything", "arguments": map[string]any{}},
		{"name": "get_book", "arguments": map[string]any{}},
		{"name": "get_book", "arguments": map[string]any{"work_id": 1, "extra": true}},
		{"name": "list_books", "arguments": map[string]any{"status": "nonsense"}},
	} {
		resp := e.rpc(t, e.aliceRW, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": params})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("params %+v resp = %+v, want -32602", params, resp)
		}
	}

	// initialize.
	resp = e.rpc(t, e.aliceRO, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	var initOut struct {
		ProtocolVersion string            `json:"protocolVersion"`
		Capabilities    map[string]any    `json:"capabilities"`
		ServerInfo      map[string]string `json:"serverInfo"`
	}
	noErr(t, json.Unmarshal(resp.Result, &initOut))
	if initOut.ProtocolVersion != "2025-03-26" || initOut.ServerInfo["name"] != "hashbooks" || initOut.ServerInfo["version"] != "0.1.0" || initOut.Capabilities["tools"] == nil {
		t.Fatalf("unexpected initialize result: %+v", initOut)
	}

	// notifications/initialized -> 202 Accepted, empty body.
	rec = e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification got HTTP %d body=%q", rec.Code, rec.Body.String())
	}

	// ping -> {}.
	resp = e.rpc(t, e.aliceRO, map[string]any{"jsonrpc": "2.0", "id": 9, "method": "ping"})
	if resp.Error != nil || string(bytes.TrimSpace(resp.Result)) != "{}" {
		t.Fatalf("ping resp = %+v result=%s", resp, resp.Result)
	}

	// tools/list -> exact 27 canonical tools and no admin/secret/erasure tools.
	resp = e.rpc(t, e.aliceRO, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"})
	var listOut struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	noErr(t, json.Unmarshal(resp.Result, &listOut))
	wantTools := []string{
		"get_reading_profile", "list_books", "get_book", "get_journal", "search_catalog", "list_smart_shelves", "list_notes",
		"add_book", "update_book", "remove_book", "restore_book", "bulk_edit_books", "start_reread", "change_edition",
		"log_progress", "add_note", "update_read_through", "finish_book", "mark_dnf",
		"rate_and_review", "manage_shelves", "save_smart_shelf", "delete_smart_shelf", "update_goals",
		"list_share_links", "create_share_link", "revoke_share_link",
	}
	if len(listOut.Tools) != len(wantTools) {
		t.Fatalf("tools/list count = %d, want %d", len(listOut.Tools), len(wantTools))
	}
	gotSet := make(map[string]bool, len(listOut.Tools))
	for _, tl := range listOut.Tools {
		gotSet[tl.Name] = true
	}
	for _, name := range wantTools {
		if !gotSet[name] {
			t.Fatalf("tools/list missing expected tool %q", name)
		}
	}
	for _, forbidden := range []string{"erase_account", "delete_account", "purge_account", "regenerate_share_link"} {
		if gotSet[forbidden] {
			t.Fatalf("tools/list exposed forbidden tool %q", forbidden)
		}
	}
}

func TestAuthScopesRevocationAndLSN(t *testing.T) {
	e := newEnv(t, nil)
	ping := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)

	// Missing / malformed / unknown tokens -> 401 + WWW-Authenticate.
	for _, auth := range []string{"", "Basic dXNlcjpwYXNz", "Bearer ", "Bearer a b", "Bearer hb_nonexistent", "Bearer not_hb_token"} {
		rec := e.doRaw(t, http.MethodPost, auth, ping)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("auth %q status = %d, want 401", auth, rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="hashbooks"` {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
	}

	// Read-only token does not bump store LSN on TouchAccessToken.
	lsnBefore := e.st.LSN()
	e.now = e.now.Add(time.Minute)
	res := e.callTool(t, e.aliceRO, "get_reading_profile", nil)
	if res.IsError {
		t.Fatalf("read tool failed with RO token: %+v", res)
	}
	_ = e.callTool(t, e.aliceRO, "list_books", nil)
	_ = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	_ = e.callTool(t, e.aliceRO, "get_journal", nil)
	_ = e.callTool(t, e.aliceRO, "search_catalog", map[string]any{"query": "Harbor"})
	_ = e.callTool(t, e.aliceRO, "list_smart_shelves", nil)
	_ = e.callTool(t, e.aliceRO, "list_notes", nil)
	if got := e.st.LSN(); got != lsnBefore {
		t.Fatalf("store LSN changed on read-only calls: before=%d after=%d", lsnBefore, got)
	}

	// Read-only token blocked with -32003 on all 17 write tools and all 3 share tools.
	writeCalls := []struct {
		name string
		args map[string]any
	}{
		{"add_book", map[string]any{"work_id": e.work1.ID}},
		{"update_book", map[string]any{"work_id": e.work1.ID}},
		{"remove_book", map[string]any{"work_id": e.work1.ID}},
		{"restore_book", map[string]any{"work_id": e.work1.ID}},
		{"bulk_edit_books", map[string]any{"work_ids": []uint32{e.work1.ID}, "action": "remove_book"}},
		{"start_reread", map[string]any{"work_id": e.work1.ID}},
		{"change_edition", map[string]any{"work_id": e.work1.ID, "edition_id": e.ed1.ID}},
		{"log_progress", map[string]any{"work_id": e.work1.ID, "unit": "pages", "value": 10}},
		{"add_note", map[string]any{"work_id": e.work1.ID, "text": "Nope"}},
		{"update_read_through", map[string]any{"work_id": e.work1.ID, "read_through_id": 1}},
		{"finish_book", map[string]any{"work_id": e.work1.ID}},
		{"mark_dnf", map[string]any{"work_id": e.work1.ID}},
		{"rate_and_review", map[string]any{"work_id": e.work1.ID, "rating": "4.0"}},
		{"manage_shelves", map[string]any{"action": "create", "name": "Nope"}},
		{"save_smart_shelf", map[string]any{"name": "Nope"}},
		{"delete_smart_shelf", map[string]any{"id": 1}},
		{"update_goals", map[string]any{"goals": []any{}}},
	}
	shareCalls := []struct {
		name string
		args map[string]any
	}{
		{"list_share_links", map[string]any{}},
		{"create_share_link", map[string]any{"kind": "favorites"}},
		{"revoke_share_link", map[string]any{"id": 1}},
	}
	readCalls := []struct {
		name string
		args map[string]any
	}{
		{"get_reading_profile", map[string]any{}},
		{"list_books", map[string]any{}},
		{"get_book", map[string]any{"work_id": e.work1.ID}},
		{"get_journal", map[string]any{}},
		{"search_catalog", map[string]any{"query": "Harbor"}},
		{"list_smart_shelves", map[string]any{}},
		{"list_notes", map[string]any{}},
	}
	for _, tc := range append(append([]struct {
		name string
		args map[string]any
	}{}, writeCalls...), shareCalls...) {
		resp := e.rpc(t, e.aliceRO, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		})
		if resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("RO token calling %s got %+v, want -32003", tc.name, resp)
		}
	}

	// Revoked token -> 401.
	noErr(t, e.svc.RevokeAccessToken(e.alice.ID, e.aliceRWID))
	rec := e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRW, ping)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", rec.Code)
	}

	// Write-only token allowed on lifecycle and write tools, blocked with -32003 on all 7 read tools and all 3 share tools.
	aliceWO, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "wo", model.ScopeWrite))(t)
	if resp := e.rpc(t, aliceWO, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}); resp.Error != nil {
		t.Fatalf("WO initialize failed: %+v", resp.Error)
	}
	if resp := e.rpc(t, aliceWO, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"}); resp.Error != nil {
		t.Fatalf("WO ping failed: %+v", resp.Error)
	}
	if rec := e.doRaw(t, http.MethodPost, "Bearer "+aliceWO, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); rec.Code != http.StatusAccepted {
		t.Fatalf("WO notification status = %d, want 202", rec.Code)
	}
	if resp := e.rpc(t, aliceWO, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"}); resp.Error != nil {
		t.Fatalf("WO tools/list failed: %+v", resp.Error)
	}
	if res := e.callTool(t, aliceWO, "add_book", map[string]any{"work_id": e.work1.ID}); res.IsError {
		t.Fatalf("WO add_book failed: %s", res.Content[0].Text)
	}
	for _, tc := range append(append([]struct {
		name string
		args map[string]any
	}{}, readCalls...), shareCalls...) {
		resp := e.rpc(t, aliceWO, map[string]any{
			"jsonrpc": "2.0", "id": 4, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		})
		if resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("WO token calling %s got %+v, want -32003", tc.name, resp)
		}
	}

	// Share-only token allowed on lifecycle and all 3 share tools, blocked with -32003 on all 7 read and 17 write tools.
	e.srv.SetBaseURL("https://books.example.com")
	aliceShare, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "share", model.ScopeShare))(t)
	if resp := e.rpc(t, aliceShare, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}); resp.Error != nil {
		t.Fatalf("Share initialize failed: %+v", resp.Error)
	}
	if resp := e.rpc(t, aliceShare, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"}); resp.Error != nil {
		t.Fatalf("Share ping failed: %+v", resp.Error)
	}
	if res := e.callTool(t, aliceShare, "list_share_links", nil); res.IsError {
		t.Fatalf("Share list_share_links failed: %s", res.Content[0].Text)
	}
	created := e.callTool(t, aliceShare, "create_share_link", map[string]any{"kind": "favorites"})
	if created.IsError {
		t.Fatalf("Share create_share_link failed: %s", created.Content[0].Text)
	}
	var createdOut struct {
		ID uint32 `json:"id"`
	}
	noErr(t, json.Unmarshal(created.StructuredContent, &createdOut))
	if res := e.callTool(t, aliceShare, "revoke_share_link", map[string]any{"id": createdOut.ID}); res.IsError {
		t.Fatalf("Share revoke_share_link failed: %s", res.Content[0].Text)
	}
	for _, tc := range append(append([]struct {
		name string
		args map[string]any
	}{}, readCalls...), writeCalls...) {
		resp := e.rpc(t, aliceShare, map[string]any{
			"jsonrpc": "2.0", "id": 5, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		})
		if resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("Share token calling %s got %+v, want -32003", tc.name, resp)
		}
	}
}

func TestAllNineToolsEndToEndParity(t *testing.T) {
	olHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/isbn/9780316769488.json":
			_, _ = w.Write([]byte(`{"key":"/books/OL999M","title":"Remote Echo","works":[{"key":"/works/OL888W"}],"isbn_13":["9780316769488"],"number_of_pages":210,"publish_date":"2023"}`))
		case "/works/OL888W.json":
			_, _ = w.Write([]byte(`{"key":"/works/OL888W","title":"Remote Echo","authors":[{"author":{"key":"/authors/OL777A"}}],"subjects":["science fiction"]}`))
		case "/authors/OL777A.json":
			_, _ = w.Write([]byte(`{"name":"A. Remote"}`))
		default:
			http.NotFound(w, r)
		}
	}
	e := newEnv(t, olHandler)

	// manage_shelves: create, rename.
	res := e.callTool(t, e.aliceRW, "manage_shelves", map[string]any{"action": "create", "name": "Favorites"})
	if res.IsError {
		t.Fatalf("create shelf: %s", res.Content[0].Text)
	}
	var shelf struct {
		Slot uint8  `json:"slot"`
		Name string `json:"name"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &shelf))
	res = e.callTool(t, e.aliceRW, "manage_shelves", map[string]any{"action": "rename", "slot": shelf.Slot, "name": "Top Picks"})
	if res.IsError {
		t.Fatalf("rename shelf: %s", res.Content[0].Text)
	}
	shelves := check(e.svc.ListShelves(e.alice.ID))(t)
	if len(shelves) != 1 || shelves[0].Name != "Top Picks" {
		t.Fatalf("service shelves = %+v", shelves)
	}

	// add_book local work1 as reading on shelf 0.
	res = e.callTool(t, e.aliceRW, "add_book", map[string]any{
		"work_id": e.work1.ID, "edition_id": e.ed1.ID, "status": "reading",
		"shelves": []int{int(shelf.Slot)}, "owned_formats": []string{"hardcover"}, "started_date": "2026-04-01",
	})
	if res.IsError {
		t.Fatalf("add_book local: %s", res.Content[0].Text)
	}

	var addedBook struct {
		OK     bool   `json:"ok"`
		WorkID uint32 `json:"work_id"`
		Status string `json:"status"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &addedBook))
	if !addedBook.OK || addedBook.WorkID != e.work1.ID || addedBook.Status != "reading" {
		t.Fatalf("add_book ack = %+v", addedBook)
	}
	if d := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t); d.UserBook.Shelves != uint64(1)<<shelf.Slot {
		t.Fatalf("add_book persisted shelves = %d, want %d", d.UserBook.Shelves, uint64(1)<<shelf.Slot)
	}

	// add_book remote Open Library via ISBN.
	res = e.callTool(t, e.aliceRW, "add_book", map[string]any{"isbn": "9780316769488", "status": "reading", "started_date": "2026-04-05"})
	if res.IsError {
		t.Fatalf("add_book remote: %s", res.Content[0].Text)
	}
	var remoteBook struct {
		WorkID uint32 `json:"work_id"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &remoteBook))
	if remoteBook.WorkID == 0 {
		t.Fatal("expected materialized work_id")
	}

	// log_progress on work1.
	res = e.callTool(t, e.aliceRW, "log_progress", map[string]any{
		"work_id": e.work1.ID, "unit": "pages", "value": 160, "note": "Halfway there",
		"logged_at": time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC).Unix(),
	})
	if res.IsError {
		t.Fatalf("log_progress: %s", res.Content[0].Text)
	}
	var prog struct {
		EstimatedPercent float64 `json:"estimated_percent"`
		EstimatedPages   uint32  `json:"estimated_pages"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &prog))
	if prog.EstimatedPercent != 50 || prog.EstimatedPages != 160 {
		t.Fatalf("unexpected progress estimate: %+v", prog)
	}

	// finish_book work1 with numeric rating and review.
	res = e.callTool(t, e.aliceRW, "finish_book", map[string]any{
		"work_id": e.work1.ID, "ended_date": "2026-04-15", "rating": 4.25,
		"review_text": "Atmospheric gem.", "review_has_spoilers": false,
	})
	if res.IsError {
		t.Fatalf("finish_book: %s", res.Content[0].Text)
	}

	// mark_dnf on remote book.
	res = e.callTool(t, e.aliceRW, "mark_dnf", map[string]any{
		"work_id": remoteBook.WorkID, "ended_date": "2026-04-14",
		"dnf_percent": 30, "dnf_reason": "Too meandering",
	})
	if res.IsError {
		t.Fatalf("mark_dnf: %s", res.Content[0].Text)
	}

	// rate_and_review: preserve review_text while updating private_notes + explicit empty tone clear & profile override.
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id": e.work1.ID, "rating": "4.75", "private_notes": "Re-read in autumn",
		"content_warning_note": "Storms", "tone_overridden": true, "tone_override": []string{},
		"profile_override": map[string]any{"pace": "propulsive", "continuity": "dip_in"},
	})
	if res.IsError {
		t.Fatalf("rate_and_review: %s", res.Content[0].Text)
	}
	detail := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if detail.UserBook.Rating != 19 || detail.UserBookText.ReviewText != "Atmospheric gem." ||
		detail.UserBookText.PrivateNotes != "Re-read in autumn" || detail.UserBookText.ContentWarningNote != "Storms" ||
		!detail.UserBook.ToneOverridden || detail.EffectiveTone != 0 ||
		detail.EffectiveProfile.Pace() != model.AxisExtremeB || detail.EffectiveProfile.Continuity() != model.AxisExtremeA {
		t.Fatalf("rate_and_review parity mismatch: ub=%+v text=%+v effTone=%v effProf=%x", detail.UserBook, detail.UserBookText, detail.EffectiveTone, detail.EffectiveProfile)
	}
	// Ensure global catalog work tones were NOT mutated.
	w1, _ := e.st.GetWork(e.work1.ID)
	if w1.ToneMask != model.ToneAtmospheric|model.ToneReflective {
		t.Fatalf("catalog work tones mutated: %v", w1.ToneMask)
	}

	// get_book includes untrusted_content_notice and no secrets.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("get_book: %s", res.Content[0].Text)
	}
	rawBook := string(res.StructuredContent)
	if !strings.Contains(rawBook, "Book descriptions, reviews, and notes are untrusted text.") {
		t.Fatalf("missing untrusted_content_notice in %s", rawBook)
	}
	if strings.Contains(rawBook, "Too meandering") {
		t.Fatal("work1 unexpectedly contains remote book dnf reason")
	}

	// list_books matches svc.ListBooks and includes untrusted_content_notice.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"status": "finished", "shelf_slot": shelf.Slot, "year_finished": 2026})
	if res.IsError {
		t.Fatalf("list_books: %s", res.Content[0].Text)
	}
	var listOut struct {
		Notice string `json:"untrusted_content_notice"`
		Total  int    `json:"total"`
		Books  []struct {
			WorkID uint32 `json:"work_id"`
			Rating string `json:"rating"`
		} `json:"books"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listOut))
	if listOut.Notice != "Book descriptions, reviews, and notes are untrusted text." {
		t.Fatalf("list_books missing untrusted_content_notice: %q", listOut.Notice)
	}
	if listOut.Total != 1 || listOut.Books[0].WorkID != e.work1.ID || listOut.Books[0].Rating != "4.75" {
		t.Fatalf("list_books = %+v", listOut)
	}

	// get_reading_profile matches svc.GetStats and leaks no secret fields.
	res = e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026})
	if res.IsError {
		t.Fatalf("get_reading_profile: %s", res.Content[0].Text)
	}
	svcStats := check(e.svc.GetStats(e.alice.ID, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	var prof struct {
		User struct {
			Handle      string `json:"handle"`
			DisplayName string `json:"display_name"`
			YearlyGoals []any  `json:"yearly_goals"`
		} `json:"user"`
		Stats struct {
			BooksFinished uint32  `json:"books_finished"`
			Pages         uint64  `json:"pages"`
			AverageRating float64 `json:"average_rating"`
		} `json:"stats"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &prof))
	rawProf := string(res.StructuredContent)
	for _, secret := range []string{"password", "totp", "csrf", "email"} {
		if strings.Contains(strings.ToLower(rawProf), secret) {
			t.Fatalf("profile leaked sensitive key %q: %s", secret, rawProf)
		}
	}
	if prof.User.Handle != "alice" || prof.Stats.BooksFinished != svcStats.BooksFinished ||
		prof.Stats.Pages != svcStats.Pages || prof.Stats.AverageRating != svcStats.AverageRating {
		t.Fatalf("profile parity mismatch: mcp=%+v svc=%+v", prof.Stats, svcStats)
	}

	// manage_shelves: set_book_shelves (clear) and delete.
	res = e.callTool(t, e.aliceRW, "manage_shelves", map[string]any{
		"action": "set_book_shelves", "work_id": e.work1.ID, "shelf_slots": []int{},
	})
	if res.IsError {
		t.Fatalf("set_book_shelves: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "manage_shelves", map[string]any{"action": "delete", "slot": shelf.Slot})
	if res.IsError {
		t.Fatalf("delete shelf: %s", res.Content[0].Text)
	}
	if got := check(e.svc.ListShelves(e.alice.ID))(t); len(got) != 0 {
		t.Fatalf("expected 0 shelves after delete, got %+v", got)
	}

	// Domain error returns isError: true.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": 99999})
	if !res.IsError {
		t.Fatalf("expected isError=true for missing work, got %+v", res)
	}
}

func TestValidationBoundsAndAtomicPatch(t *testing.T) {
	e := newEnv(t, nil)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading}))(t)
	check(e.svc.RateAndReview(e.alice.ID, e.work1.ID, service.RateReviewInput{Rating: 12, ReviewText: "Original review"}))(t)

	// Invalid override with valid review_text must reject upfront without mutating review_text.
	resp := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      "rate_and_review",
			"arguments": map[string]any{"work_id": e.work1.ID, "review_text": "Should not commit", "mood_overrides": []string{"not_a_mood"}},
		},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("invalid override resp = %+v, want -32602", resp)
	}
	if d := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t); d.UserBookText.ReviewText != "Original review" {
		t.Fatalf("review_text was mutated despite invalid override: %q", d.UserBookText.ReviewText)
	}

	// Text length caps rejected with -32602.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"log_progress", map[string]any{"work_id": e.work1.ID, "unit": "pages", "value": 1, "note": strings.Repeat("n", (4<<10)+1)}},
		{"mark_dnf", map[string]any{"work_id": e.work1.ID, "dnf_reason": strings.Repeat("r", (4<<10)+1)}},
		{"finish_book", map[string]any{"work_id": e.work1.ID, "review_text": strings.Repeat("t", (64<<10)+1)}},
		{"rate_and_review", map[string]any{"work_id": e.work1.ID, "private_notes": strings.Repeat("p", (64<<10)+1)}},
		{"list_books", map[string]any{"offset": -1}},
	} {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("%s bounds check got %+v, want -32602", tc.name, resp)
		}
	}

	// list_books defaults limit to 50 and caps at 200.
	for _, tc := range []struct {
		in   map[string]any
		want int
	}{
		{map[string]any{}, 50},
		{map[string]any{"limit": 0}, 50},
		{map[string]any{"limit": 999}, 200},
	} {
		res := e.callTool(t, e.aliceRO, "list_books", tc.in)
		var out struct {
			Limit int `json:"limit"`
		}
		noErr(t, json.Unmarshal(res.StructuredContent, &out))
		if out.Limit != tc.want {
			t.Fatalf("list_books(%v) limit = %d, want %d", tc.in, out.Limit, tc.want)
		}
	}

	// get_book caps returned progress logs to the most recent 100 and sets total_progress_logs.
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Unix()
	for i := range 115 {
		check(e.svc.LogProgress(e.alice.ID, e.work1.ID, service.LogProgressInput{
			Unit: model.UnitPages, Value: uint32(i + 1), LoggedAt: base + int64(i),
		}))(t)
	}
	res := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	var book struct {
		ReadThroughs []struct {
			TotalProgressLogs int `json:"total_progress_logs"`
			ProgressLogs      []struct {
				Value uint32 `json:"value"`
			} `json:"progress_logs"`
		} `json:"read_throughs"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &book))
	rt := book.ReadThroughs[0]
	if rt.TotalProgressLogs != 115 || len(rt.ProgressLogs) != 100 || rt.ProgressLogs[0].Value != 16 || rt.ProgressLogs[99].Value != 115 {
		t.Fatalf("progress cap mismatch: total=%d len=%d first=%d last=%d", rt.TotalProgressLogs, len(rt.ProgressLogs), rt.ProgressLogs[0].Value, rt.ProgressLogs[99].Value)
	}

	// Concurrent disjoint partial patches preserve both updates atomically.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{"work_id": e.work1.ID, "private_notes": "note-A"})
	}()
	go func() {
		defer wg.Done()
		_ = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{"work_id": e.work1.ID, "content_warning_note": "cw-B"})
	}()
	wg.Wait()
	d := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBookText.PrivateNotes != "note-A" || d.UserBookText.ContentWarningNote != "cw-B" {
		t.Fatalf("concurrent partial patches lost update: %+v", d.UserBookText)
	}
}

func TestCrossUserIsolationAndConcurrency(t *testing.T) {
	e := newEnv(t, nil)

	// Alice creates a shelf, adds work1, writes private review & notes.
	check(e.svc.CreateShelf(e.alice.ID, "Alice Private Shelf"))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading, Shelves: 1}))(t)
	check(e.svc.RateAndReview(e.alice.ID, e.work1.ID, service.RateReviewInput{
		Rating: 16, ReviewText: "Alice secret review", PrivateNotes: "Alice private note",
	}))(t)

	// Bob cannot see Alice's shelf, books, stats, or private notes.
	profRes := e.callTool(t, e.bobRW, "get_reading_profile", nil)
	if strings.Contains(string(profRes.StructuredContent), "Alice Private Shelf") {
		t.Fatalf("Bob saw Alice's shelf: %s", profRes.StructuredContent)
	}
	listRes := e.callTool(t, e.bobRW, "list_books", nil)
	if strings.Contains(string(listRes.StructuredContent), "The Quiet Harbor") {
		t.Fatalf("Bob saw Alice's book: %s", listRes.StructuredContent)
	}
	bookRes := e.callTool(t, e.bobRW, "get_book", map[string]any{"work_id": e.work1.ID})
	if strings.Contains(string(bookRes.StructuredContent), "Alice secret review") || strings.Contains(string(bookRes.StructuredContent), "Alice private note") {
		t.Fatalf("Bob saw Alice's private text: %s", bookRes.StructuredContent)
	}

	// Bob cannot mutate Alice's shelf slot 0 or Alice's book.
	if res := e.callTool(t, e.bobRW, "manage_shelves", map[string]any{"action": "delete", "slot": 0}); !res.IsError {
		t.Fatal("Bob should not be able to delete Alice's shelf")
	}
	if res := e.callTool(t, e.bobRW, "rate_and_review", map[string]any{"work_id": e.work1.ID, "review_text": "pwned"}); !res.IsError {
		t.Fatal("Bob should not be able to review Alice's book")
	}
	if res := e.callTool(t, e.bobRW, "log_progress", map[string]any{"work_id": e.work1.ID, "unit": "pages", "value": 99}); !res.IsError {
		t.Fatal("Bob should not be able to log progress on Alice's book")
	}
	aliceDetail := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if aliceDetail.UserBookText.ReviewText != "Alice secret review" {
		t.Fatalf("Alice's review was mutated: %q", aliceDetail.UserBookText.ReviewText)
	}

	// Concurrent MCP requests under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			res := e.callTool(t, e.aliceRW, "log_progress", map[string]any{
				"work_id": e.work1.ID, "unit": "pages", "value": 10 + i,
			})
			if res.IsError {
				errs <- fmt.Errorf("alice log_progress %d: %s", i, res.Content[0].Text)
			}
		}(i)
		go func() {
			defer wg.Done()
			res := e.callTool(t, e.aliceRO, "get_reading_profile", nil)
			if res.IsError {
				errs <- fmt.Errorf("alice get_reading_profile: %s", res.Content[0].Text)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestGetBookOverlaysL2WorkMetaWithoutWALWrites(t *testing.T) {
	dir := t.TempDir()
	archPath := filepath.Join(dir, "ol-archive.bin")
	if _, err := olarchive.Build(archPath, []olarchive.WorkRecord{
		{
			OLWorkNum:      888,
			Title:          "Snow Crash",
			Subtitle:       "A Cyberpunk Classic",
			Authors:        []string{"Neal Stephenson"},
			Description:    "Hiro Protagonist delivers pizza and hacks the Metaverse.",
			SeriesName:     "Metaverse",
			SeriesPosition: "1",
			Subjects:       []string{"Cyberpunk", "Science fiction"},
		},
	}, olarchive.WriterOptions{}); err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}
	arch, err := olarchive.Open(archPath)
	if err != nil {
		t.Fatalf("olarchive.Open: %v", err)
	}
	t.Cleanup(func() { _ = arch.Close() })

	st := check(store.Open(filepath.Join(dir, "db"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2, SessionTTL: time.Hour})
	cat := catalog.New(st, svc, catalog.Options{CoverDir: filepath.Join(dir, "covers"), DisableRemote: true, OLArchive: arch, Now: func() time.Time { return now }})
	srv := mcp.New(svc, cat)

	alice := check(svc.RegisterLocal(service.RegisterInput{Handle: "alice", DisplayName: "Alice", Email: "alice@example.com", Password: testPW}))(t)
	tok, _ := check2(svc.CreateAccessToken(alice.ID, "ro", model.ScopeRead))(t)
	work := check(st.PutWork(model.Work{Key: "/works/OL888W", Title: "Snow Crash", Authors: []string{"Neal Stephenson"}}))(t)
	lsnBefore := st.LSN()

	e := &env{st: st, svc: svc, cat: cat, srv: srv, now: now, alice: alice, aliceRO: tok}
	res := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": work.ID})
	if res.IsError {
		t.Fatalf("get_book error: %s", res.Content[0].Text)
	}
	var payload struct {
		Work struct {
			Subtitle       string   `json:"subtitle"`
			Description    string   `json:"description"`
			SeriesName     string   `json:"series_name"`
			SeriesPosition string   `json:"series_position"`
			Subjects       []string `json:"subjects"`
		} `json:"work"`
	}
	if err := json.Unmarshal(res.StructuredContent, &payload); err != nil {
		t.Fatalf("unmarshal get_book: %v", err)
	}
	if payload.Work.Subtitle != "A Cyberpunk Classic" ||
		payload.Work.Description != "Hiro Protagonist delivers pizza and hacks the Metaverse." ||
		payload.Work.SeriesName != "Metaverse" || payload.Work.SeriesPosition != "1" ||
		len(payload.Work.Subjects) != 2 {
		t.Fatalf("get_book L2 overlay = %+v", payload.Work)
	}
	if st.LSN() != lsnBefore {
		t.Fatalf("get_book advanced WAL LSN from %d to %d", lsnBefore, st.LSN())
	}
	if meta, ok := st.GetWorkMeta(work.ID); ok && (meta.Description != "" || meta.Subtitle != "" || len(meta.Subjects) != 0) {
		t.Fatalf("get_book mutated L1 WorkMeta: %+v", meta)
	}
}

func TestWriteOnlyDisclosureMinimalAcks(t *testing.T) {
	e := newEnv(t, nil)
	sh := check(e.svc.CreateShelf(e.alice.ID, "SuperSecretShelf"))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading,
		Shelves: uint64(1) << sh.Slot, OwnedFormats: model.OwnHardcover, StartedDate: 20260401,
	}))(t)
	trSecret := "TOP_SECRET_TRANSLATOR"
	check(e.svc.RateAndReview(e.alice.ID, e.work1.ID, service.RateReviewInput{
		Rating: 19, ReviewHasSpoilers: true,
		ReviewText:         "TOP_SECRET_REVIEW",
		PrivateNotes:       "TOP_SECRET_PRIVATE_NOTE",
		ContentWarningNote: "TOP_SECRET_CW_NOTE",
		Translator:         &trSecret,
	}))(t)
	check(e.svc.SetOverrides(e.alice.ID, e.work1.ID, service.OverridesInput{
		ProfileOverrideMask: model.ProfileOverridePace | model.ProfileOverrideContinuity,
		ProfileOverride:     model.PacePropulsive | model.ContinuityDipIn,
		ToneOverridden:      true,
		ToneOverride:        model.ToneHopeful,
	}))(t)

	aliceWO, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "wo-disclosure", model.ScopeWrite))(t)
	secrets := []string{
		"TOP_SECRET_REVIEW", "TOP_SECRET_PRIVATE_NOTE", "TOP_SECRET_CW_NOTE", "TOP_SECRET_TRANSLATOR",
		"SuperSecretShelf", "shelf_slots", "shelves", "owned_formats",
		"profile_override", "tone_override", "effective_tone", "effective_profile",
		"rating_value", "private_notes", "content_warning_note", "review_text",
		"dnf_reason", "translator",
	}
	assertNoLeak := func(tool string, raw json.RawMessage) {
		t.Helper()
		s := string(raw)
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				t.Fatalf("write-only tool %s leaked %q in %s", tool, sec, s)
			}
		}
	}

	// log_progress partial -> auto_finished: false.
	res := e.callTool(t, aliceWO, "log_progress", map[string]any{
		"work_id": e.work1.ID, "unit": "pages", "value": 50,
	})
	if res.IsError {
		t.Fatalf("log_progress partial: %s", res.Content[0].Text)
	}
	assertNoLeak("log_progress", res.StructuredContent)
	var lp1 struct {
		AutoFinished bool `json:"auto_finished"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &lp1))
	if lp1.AutoFinished {
		t.Fatal("expected auto_finished=false on partial progress")
	}

	assertKeys := func(tool string, raw json.RawMessage, wantKeys ...string) {
		t.Helper()
		var got map[string]any
		noErr(t, json.Unmarshal(raw, &got))
		if len(got) != len(wantKeys) {
			t.Fatalf("write-only tool %s keys = %v, want %v (body=%s)", tool, got, wantKeys, raw)
		}
		for _, k := range wantKeys {
			if _, ok := got[k]; !ok {
				t.Fatalf("write-only tool %s missing key %q in %s", tool, k, raw)
			}
		}
	}

	// update_book with only work_id must not leak pre-existing status, edition_id, or id.
	res = e.callTool(t, aliceWO, "update_book", map[string]any{
		"work_id": e.work1.ID,
	})
	if res.IsError {
		t.Fatalf("update_book empty: %s", res.Content[0].Text)
	}
	assertNoLeak("update_book(empty)", res.StructuredContent)
	assertKeys("update_book(empty)", res.StructuredContent, "ok", "work_id")

	// update_book with only review_text must not leak pre-existing status, edition_id, or id.
	res = e.callTool(t, aliceWO, "update_book", map[string]any{
		"work_id": e.work1.ID, "review_text": "NEW_WO_REVIEW",
	})
	if res.IsError {
		t.Fatalf("update_book review_text: %s", res.Content[0].Text)
	}
	assertNoLeak("update_book(review_text)", res.StructuredContent)
	assertKeys("update_book(review_text)", res.StructuredContent, "ok", "work_id")

	// update_book with edition_id: 0 is a no-op and must not leak pre-existing edition_id or status.
	res = e.callTool(t, aliceWO, "update_book", map[string]any{
		"work_id": e.work1.ID, "edition_id": 0,
	})
	if res.IsError {
		t.Fatalf("update_book edition_id=0: %s", res.Content[0].Text)
	}
	assertNoLeak("update_book(edition_id=0)", res.StructuredContent)
	assertKeys("update_book(edition_id=0)", res.StructuredContent, "ok", "work_id")

	// rate_and_review updating only one field must not leak pre-existing secrets or id.
	res = e.callTool(t, aliceWO, "rate_and_review", map[string]any{
		"work_id": e.work1.ID, "rating": "4.5",
	})
	if res.IsError {
		t.Fatalf("rate_and_review: %s", res.Content[0].Text)
	}
	assertNoLeak("rate_and_review", res.StructuredContent)
	assertKeys("rate_and_review", res.StructuredContent, "ok", "work_id")

	// update_book supplying status echoes status only, not pre-existing edition_id or id.
	res = e.callTool(t, aliceWO, "update_book", map[string]any{
		"work_id": e.work1.ID, "status": "paused",
	})
	if res.IsError {
		t.Fatalf("update_book: %s", res.Content[0].Text)
	}
	assertNoLeak("update_book", res.StructuredContent)
	assertKeys("update_book(status)", res.StructuredContent, "ok", "work_id", "status")

	// update_book supplying edition_id echoes edition_id only, not pre-existing status or id.
	res = e.callTool(t, aliceWO, "update_book", map[string]any{
		"work_id": e.work1.ID, "edition_id": e.ed1.ID,
	})
	if res.IsError {
		t.Fatalf("update_book(edition_id): %s", res.Content[0].Text)
	}
	assertNoLeak("update_book(edition_id)", res.StructuredContent)
	assertKeys("update_book(edition_id)", res.StructuredContent, "ok", "work_id", "edition_id")

	// change_edition must return minimal ack without id.
	res = e.callTool(t, aliceWO, "change_edition", map[string]any{
		"work_id": e.work1.ID, "edition_id": e.edAudio.ID,
	})
	if res.IsError {
		t.Fatalf("change_edition: %s", res.Content[0].Text)
	}
	assertNoLeak("change_edition", res.StructuredContent)
	assertKeys("change_edition", res.StructuredContent, "ok", "work_id", "edition_id")

	// manage_shelves set_book_shelves must return minimal ack without id.
	res = e.callTool(t, aliceWO, "manage_shelves", map[string]any{
		"action": "set_book_shelves", "work_id": e.work1.ID, "shelf_slots": []int{int(sh.Slot)},
	})
	if res.IsError {
		t.Fatalf("manage_shelves set_book_shelves: %s", res.Content[0].Text)
	}
	assertNoLeak("manage_shelves", res.StructuredContent)
	assertKeys("manage_shelves(set_book_shelves)", res.StructuredContent, "ok", "work_id")

	// log_progress reaching 100% -> auto_finished: true.
	res = e.callTool(t, aliceWO, "log_progress", map[string]any{
		"work_id": e.work1.ID, "unit": "percent", "value": 100,
	})
	if res.IsError {
		t.Fatalf("log_progress 100%%: %s", res.Content[0].Text)
	}
	assertNoLeak("log_progress(100%)", res.StructuredContent)
	var lp2 struct {
		AutoFinished bool `json:"auto_finished"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &lp2))
	if !lp2.AutoFinished {
		t.Fatal("expected auto_finished=true on 100% progress")
	}

	// start_reread without edition_id must not leak pre-existing edition_id or read_through_id.
	res = e.callTool(t, aliceWO, "start_reread", map[string]any{
		"work_id": e.work1.ID, "started_date": "2026-04-16",
	})
	if res.IsError {
		t.Fatalf("start_reread: %s", res.Content[0].Text)
	}
	assertNoLeak("start_reread", res.StructuredContent)
	assertKeys("start_reread(no edition_id)", res.StructuredContent, "ok", "work_id", "status")

	// finish_book without edition_id must not leak pre-existing edition_id or read_through_id.
	res = e.callTool(t, aliceWO, "finish_book", map[string]any{
		"work_id": e.work1.ID, "ended_date": "2026-04-20",
	})
	if res.IsError {
		t.Fatalf("finish_book: %s", res.Content[0].Text)
	}
	assertNoLeak("finish_book", res.StructuredContent)
	assertKeys("finish_book(no edition_id)", res.StructuredContent, "ok", "work_id", "status")

	// add_book work1 (already exists) without edition_id must not leak pre-existing edition_id or id.
	res = e.callTool(t, aliceWO, "add_book", map[string]any{"work_id": e.work1.ID, "status": "reading"})
	if res.IsError {
		t.Fatalf("add_book existing work1: %s", res.Content[0].Text)
	}
	assertNoLeak("add_book(existing)", res.StructuredContent)
	assertKeys("add_book(existing no edition_id)", res.StructuredContent, "ok", "work_id", "status")

	// add_book work2 then mark_dnf without edition_id -> minimal ack without edition_id or read_through_id.
	res = e.callTool(t, aliceWO, "add_book", map[string]any{"work_id": e.work2.ID, "status": "reading"})
	if res.IsError {
		t.Fatalf("add_book work2: %s", res.Content[0].Text)
	}
	assertNoLeak("add_book", res.StructuredContent)
	assertKeys("add_book", res.StructuredContent, "ok", "work_id", "status")
	res = e.callTool(t, aliceWO, "mark_dnf", map[string]any{
		"work_id": e.work2.ID, "dnf_percent": 15, "dnf_reason": "SECRET_DNF_REASON",
	})
	if res.IsError {
		t.Fatalf("mark_dnf: %s", res.Content[0].Text)
	}
	assertNoLeak("mark_dnf", res.StructuredContent)
	assertKeys("mark_dnf(no edition_id)", res.StructuredContent, "ok", "work_id", "status")
	if strings.Contains(string(res.StructuredContent), "SECRET_DNF_REASON") {
		t.Fatalf("mark_dnf echoed dnf_reason: %s", res.StructuredContent)
	}

	// save_smart_shelf, delete_smart_shelf, update_goals -> minimal acks.
	res = e.callTool(t, aliceWO, "save_smart_shelf", map[string]any{
		"name": "SECRET_SMART_SHELF", "status": "finished",
	})
	if res.IsError {
		t.Fatalf("save_smart_shelf: %s", res.Content[0].Text)
	}
	var ssAck struct {
		OK bool   `json:"ok"`
		ID uint32 `json:"id"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &ssAck))
	if !ssAck.OK || ssAck.ID == 0 || strings.Contains(string(res.StructuredContent), "SECRET_SMART_SHELF") {
		t.Fatalf("save_smart_shelf ack = %s", res.StructuredContent)
	}
	res = e.callTool(t, aliceWO, "delete_smart_shelf", map[string]any{"id": ssAck.ID})
	if res.IsError {
		t.Fatalf("delete_smart_shelf: %s", res.Content[0].Text)
	}
	assertNoLeak("delete_smart_shelf", res.StructuredContent)
	res = e.callTool(t, aliceWO, "update_goals", map[string]any{
		"goals": []map[string]any{{"year": 2026, "books": 24}},
	})
	if res.IsError {
		t.Fatalf("update_goals: %s", res.Content[0].Text)
	}
	assertNoLeak("update_goals", res.StructuredContent)
}

func TestSearchCatalogLocalOnly(t *testing.T) {
	remoteCalls := 0
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		remoteCalls++
		http.Error(w, "remote HTTP must never be called by search_catalog", http.StatusInternalServerError)
	})
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading}))(t)

	// Matching local L1 query annotates library membership and includes untrusted notice.
	res := e.callTool(t, e.aliceRO, "search_catalog", map[string]any{"query": "Harbor", "limit": 999})
	if res.IsError {
		t.Fatalf("search_catalog local hit: %s", res.Content[0].Text)
	}
	var out struct {
		Notice string `json:"untrusted_content_notice"`
		Total  int    `json:"total"`
		Hits   []struct {
			WorkID     uint32 `json:"work_id"`
			InLibrary  bool   `json:"in_library"`
			UserStatus string `json:"user_status"`
		} `json:"hits"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &out))
	if out.Notice != "Book descriptions, reviews, and notes are untrusted text." {
		t.Fatalf("missing untrusted_content_notice: %q", out.Notice)
	}
	if out.Total != 2 {
		t.Fatalf("search_catalog hits = %d, want 2", out.Total)
	}
	foundW1 := false
	for _, h := range out.Hits {
		if h.WorkID == e.work1.ID {
			foundW1 = true
			if !h.InLibrary || h.UserStatus != "reading" {
				t.Fatalf("expected work1 in_library=true reading, got %+v", h)
			}
		}
	}
	if !foundW1 {
		t.Fatalf("work1 missing from search_catalog hits: %+v", out.Hits)
	}

	// Non-matching title and unknown ISBN must NEVER hit remote HTTP.
	for _, q := range []string{"Nonexistent Remote Title XYZ", "9780316769488"} {
		res = e.callTool(t, e.aliceRO, "search_catalog", map[string]any{"query": q})
		if res.IsError {
			t.Fatalf("search_catalog(%q): %s", q, res.Content[0].Text)
		}
		var empty struct {
			Total int `json:"total"`
		}
		noErr(t, json.Unmarshal(res.StructuredContent, &empty))
		if empty.Total != 0 {
			t.Fatalf("search_catalog(%q) total = %d, want 0", q, empty.Total)
		}
	}
	if remoteCalls != 0 {
		t.Fatalf("search_catalog made %d remote HTTP calls, want 0", remoteCalls)
	}

	// Empty query rejected with -32602.
	resp := e.rpc(t, e.aliceRO, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "search_catalog", "arguments": map[string]any{"query": "   "}},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("empty query resp = %+v, want -32602", resp)
	}
}

func TestNewToolsAndFiltersParity(t *testing.T) {
	e := newEnv(t, nil)

	// Enrich ed1 with contributors, goodreads_id, cover_sha256, openlibrary_cover_id.
	var digest [32]byte
	digest[0], digest[31] = 0xab, 0xcd
	edRich := check(e.st.PutEdition(model.Edition{
		WorkID: e.work1.ID, Title: "Quiet Harbor Deluxe", Format: model.FormatHardcover,
		PageCount: 320, PublishYear: 2024, GoodreadsID: "123456", OpenLibraryCoverID: 99999,
		CoverSHA256:  digest,
		Contributors: []model.Contributor{{Name: "J. Illustrator", Role: "illustrator"}},
	}))(t)

	sh := check(e.svc.CreateShelf(e.alice.ID, "Coast"))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work1.ID, EditionID: edRich.ID, Status: model.StatusReading,
		Shelves: uint64(1) << sh.Slot, OwnedFormats: model.OwnHardcover, StartedDate: 20260401,
	}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work2.ID, Status: model.StatusReading, StartedDate: 20260405,
	}))(t)
	check2(e.svc.FinishBook(e.alice.ID, e.work1.ID, service.FinishBookInput{
		EndedDate: 20260410,
	}))(t)
	check2(e.svc.FinishBook(e.alice.ID, e.work2.ID, service.FinishBookInput{
		EndedDate: 20260412,
	}))(t)

	// rate_and_review with translator, profile_override, and tone_override (merge-safe).
	res := e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id": e.work1.ID, "rating": "4.5", "review_text": "Keep me",
		"translator":       "Emily Wilson",
		"profile_override": map[string]any{"demand": "accessible", "continuity": "dip_in"},
		"tone_override":    []string{"hopeful", "witty"},
	})
	if res.IsError {
		t.Fatalf("rate_and_review taxonomy 1: %s", res.Content[0].Text)
	}
	// Omitting translator in subsequent call must preserve existing translator.
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id":          e.work1.ID,
		"profile_override": map[string]any{"demand": "accessible", "pace": "propulsive"},
	})
	if res.IsError {
		t.Fatalf("rate_and_review taxonomy 2: %s", res.Content[0].Text)
	}
	// Invalid >2 tones rejects upfront without mutating review_text.
	resp := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "rate_and_review",
			"arguments": map[string]any{
				"work_id":       e.work1.ID,
				"review_text":   "Should not commit",
				"tone_override": []string{"atmospheric", "hopeful", "witty"},
			},
		},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("invalid >2 tones resp = %+v, want -32602", resp)
	}

	// get_book exposes contributors, goodreads_id, cover_sha256, openlibrary_cover_id, current_edition, overlapping_reads, translator, profile/tone overrides.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("get_book: %s", res.Content[0].Text)
	}
	var book struct {
		CurrentEdition struct {
			ID                 uint32 `json:"id"`
			GoodreadsID        string `json:"goodreads_id"`
			OpenLibraryCoverID uint32 `json:"openlibrary_cover_id"`
			CoverSHA256        string `json:"cover_sha256"`
			Contributors       []struct {
				Name string `json:"name"`
				Role string `json:"role"`
			} `json:"contributors"`
		} `json:"current_edition"`
		OverlappingReads []struct {
			WorkID       uint32 `json:"work_id"`
			OverlapStart string `json:"overlap_start"`
			OverlapEnd   string `json:"overlap_end"`
		} `json:"overlapping_reads"`
		Translator       string            `json:"translator"`
		EffectiveProfile map[string]string `json:"effective_profile"`
		EffectiveTone    []string          `json:"effective_tone"`
		UserBook         struct {
			ReviewText          string            `json:"review_text"`
			Translator          string            `json:"translator"`
			ProfileOverrideMask uint8             `json:"profile_override_mask"`
			ProfileOverride     map[string]string `json:"profile_override"`
			ToneOverridden      bool              `json:"tone_overridden"`
			ToneOverride        []string          `json:"tone_override"`
		} `json:"user_book"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &book))
	if book.CurrentEdition.ID != edRich.ID || book.CurrentEdition.GoodreadsID != "123456" ||
		book.CurrentEdition.OpenLibraryCoverID != 99999 || len(book.CurrentEdition.CoverSHA256) != 64 ||
		len(book.CurrentEdition.Contributors) != 1 || book.CurrentEdition.Contributors[0].Name != "J. Illustrator" {
		t.Fatalf("get_book current_edition = %+v", book.CurrentEdition)
	}
	if len(book.OverlappingReads) != 1 || book.OverlappingReads[0].WorkID != e.work2.ID ||
		book.OverlappingReads[0].OverlapStart != "2026-04-05" || book.OverlappingReads[0].OverlapEnd != "2026-04-10" {
		t.Fatalf("get_book overlapping_reads = %+v", book.OverlappingReads)
	}
	if book.UserBook.ReviewText != "Keep me" ||
		book.Translator != "Emily Wilson" || book.UserBook.Translator != "Emily Wilson" ||
		book.EffectiveProfile["demand"] != "accessible" || book.EffectiveProfile["pace"] != "propulsive" ||
		book.EffectiveProfile["continuity"] != "dip_in" ||
		!book.UserBook.ToneOverridden || len(book.EffectiveTone) != 2 {
		t.Fatalf("get_book taxonomy/translator = %+v / effProf=%v effTone=%v", book.UserBook, book.EffectiveProfile, book.EffectiveTone)
	}

	// list_books new filters: owned_only, min_pages, max_pages, min_pub_year, max_pub_year, author, series.
	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{"owned_only", map[string]any{"owned_only": true}, 1},
		{"min_pages", map[string]any{"min_pages": 300}, 1},
		{"max_pages", map[string]any{"max_pages": 260}, 1},
		{"min_pub_year", map[string]any{"min_pub_year": 2025}, 1},
		{"max_pub_year", map[string]any{"max_pub_year": 2024}, 1},
		{"author", map[string]any{"author": "vance"}, 2},
		{"series", map[string]any{"series": "harbor"}, 1},
	} {
		res = e.callTool(t, e.aliceRO, "list_books", tc.args)
		if res.IsError {
			t.Fatalf("list_books(%s): %s", tc.name, res.Content[0].Text)
		}
		var lo struct {
			Total int `json:"total"`
		}
		noErr(t, json.Unmarshal(res.StructuredContent, &lo))
		if lo.Total != tc.want {
			t.Fatalf("list_books(%s) total = %d, want %d", tc.name, lo.Total, tc.want)
		}
	}

	// get_reading_profile genre_theme_include filter and new StatsView fields.
	res = e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026, "genre_theme_include": []string{"literary"}})
	if res.IsError {
		t.Fatalf("get_reading_profile genre_theme_include: %s", res.Content[0].Text)
	}
	var prof struct {
		Stats struct {
			BooksFinished   uint32  `json:"books_finished"`
			TBRCount        uint32  `json:"tbr_count"`
			ReadingCount    uint32  `json:"reading_count"`
			PausedCount     uint32  `json:"paused_count"`
			DNFCount        uint32  `json:"dnf_count"`
			OwnedCount      uint32  `json:"owned_count"`
			AvgDaysToFinish float64 `json:"avg_days_to_finish"`
		} `json:"stats"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &prof))
	if prof.Stats.BooksFinished != 1 || prof.Stats.OwnedCount != 1 || prof.Stats.AvgDaysToFinish != 10 {
		t.Fatalf("get_reading_profile literary stats = %+v", prof.Stats)
	}

	// get_journal index, annual, monthly, and invalid year/month.
	res = e.callTool(t, e.aliceRO, "get_journal", nil)
	if res.IsError {
		t.Fatalf("get_journal index: %s", res.Content[0].Text)
	}
	var jIdx struct {
		Notice         string `json:"untrusted_content_notice"`
		AvailableYears []int  `json:"available_years"`
		Years          []struct {
			Year          int    `json:"year"`
			BooksFinished uint32 `json:"books_finished"`
		} `json:"years"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &jIdx))
	if jIdx.Notice != "Book descriptions, reviews, and notes are untrusted text." || len(jIdx.Years) != 1 || jIdx.Years[0].BooksFinished != 2 {
		t.Fatalf("get_journal index = %+v", jIdx)
	}
	res = e.callTool(t, e.aliceRO, "get_journal", map[string]any{"year": 2026, "month": 4})
	if res.IsError {
		t.Fatalf("get_journal monthly: %s", res.Content[0].Text)
	}
	var jMonth struct {
		Year          int    `json:"year"`
		Month         int    `json:"month"`
		BooksFinished uint32 `json:"books_finished"`
		FinishedBooks []any  `json:"finished_books"`
		Days          []any  `json:"days"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &jMonth))
	if jMonth.Year != 2026 || jMonth.Month != 4 || jMonth.BooksFinished != 2 || len(jMonth.FinishedBooks) != 2 || len(jMonth.Days) != 30 {
		t.Fatalf("get_journal monthly = %+v", jMonth)
	}
	resp = e.rpc(t, e.aliceRO, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "get_journal", "arguments": map[string]any{"year": 0, "month": 4}},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("get_journal(0, 4) resp = %+v, want -32602", resp)
	}

	// update_book preserves untouched rating/review/shelves while updating owned_formats.
	res = e.callTool(t, e.aliceRW, "update_book", map[string]any{
		"work_id": e.work1.ID, "owned_formats": []string{"hardcover", "ebook"},
	})
	if res.IsError {
		t.Fatalf("update_book: %s", res.Content[0].Text)
	}
	d1 := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBook.Rating != 18 || d1.UserBookText.ReviewText != "Keep me" ||
		d1.UserBook.Shelves != uint64(1)<<sh.Slot || d1.UserBook.OwnedFormats != (model.OwnHardcover|model.OwnEbook) {
		t.Fatalf("update_book clobbered fields: ub=%+v text=%+v", d1.UserBook, d1.UserBookText)
	}

	// change_edition switches edition without clobbering rating/review.
	res = e.callTool(t, e.aliceRW, "change_edition", map[string]any{
		"work_id": e.work1.ID, "edition_id": e.edAudio.ID,
	})
	if res.IsError {
		t.Fatalf("change_edition: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBook.EditionID != e.edAudio.ID || d1.UserBook.Rating != 18 || d1.UserBookText.ReviewText != "Keep me" {
		t.Fatalf("change_edition clobbered fields: ub=%+v", d1.UserBook)
	}

	// start_reread creates a second read-through.
	res = e.callTool(t, e.aliceRW, "start_reread", map[string]any{
		"work_id": e.work1.ID, "edition_id": e.ed1.ID, "started_date": "2026-04-14",
	})
	if res.IsError {
		t.Fatalf("start_reread: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if len(d1.ReadThroughs) != 2 || d1.UserBook.Status != model.StatusReading {
		t.Fatalf("start_reread reads=%d status=%v", len(d1.ReadThroughs), d1.UserBook.Status)
	}

	// Smart shelves: save, list, update, delete.
	res = e.callTool(t, e.aliceRW, "save_smart_shelf", map[string]any{
		"name": "Owned Literary", "owned_only": true, "genre_theme_include": []string{"literary"}, "min_rating": "4.0", "sort": "rating_desc",
	})
	if res.IsError {
		t.Fatalf("save_smart_shelf create: %s", res.Content[0].Text)
	}
	var ssCreated struct {
		ID uint32 `json:"id"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &ssCreated))
	res = e.callTool(t, e.aliceRW, "save_smart_shelf", map[string]any{
		"id": ssCreated.ID, "name": "Owned Literary Picks", "owned_only": true, "genre_theme_include": []string{"literary"},
	})
	if res.IsError {
		t.Fatalf("save_smart_shelf update: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRO, "list_smart_shelves", nil)
	if res.IsError {
		t.Fatalf("list_smart_shelves: %s", res.Content[0].Text)
	}
	var ssList struct {
		Notice       string `json:"untrusted_content_notice"`
		SmartShelves []struct {
			ID                uint32   `json:"id"`
			Name              string   `json:"name"`
			OwnedOnly         bool     `json:"owned_only"`
			GenreThemeInclude []string `json:"genre_theme_include"`
		} `json:"smart_shelves"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &ssList))
	if ssList.Notice != "Book descriptions, reviews, and notes are untrusted text." ||
		len(ssList.SmartShelves) != 1 || ssList.SmartShelves[0].Name != "Owned Literary Picks" ||
		!ssList.SmartShelves[0].OwnedOnly || len(ssList.SmartShelves[0].GenreThemeInclude) != 1 {
		t.Fatalf("list_smart_shelves = %+v", ssList)
	}
	var ssRaw struct {
		SmartShelves []map[string]any `json:"smart_shelves"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &ssRaw))
	for _, k := range []string{"dnf_kind", "abridged"} {
		if v, exists := ssRaw.SmartShelves[0][k]; exists {
			t.Fatalf("list_smart_shelves should omit unset %q, got %v", k, v)
		}
	}
	res = e.callTool(t, e.aliceRW, "delete_smart_shelf", map[string]any{"id": ssCreated.ID})
	if res.IsError {
		t.Fatalf("delete_smart_shelf: %s", res.Content[0].Text)
	}
	if got := check(e.svc.ListSmartShelves(e.alice.ID))(t); len(got) != 0 {
		t.Fatalf("expected 0 smart shelves after delete, got %+v", got)
	}

	// update_goals: replace, verify, clear, reject missing / duplicate.
	res = e.callTool(t, e.aliceRW, "update_goals", map[string]any{
		"goals": []map[string]any{{"year": 2026, "books": 30, "pages": 9000, "audio_minutes": 600}},
	})
	if res.IsError {
		t.Fatalf("update_goals: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026})
	var gp struct {
		User struct {
			YearlyGoals []struct {
				Year         int `json:"year"`
				Books        int `json:"books"`
				Pages        int `json:"pages"`
				AudioMinutes int `json:"audio_minutes"`
			} `json:"yearly_goals"`
		} `json:"user"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &gp))
	if len(gp.User.YearlyGoals) != 1 || gp.User.YearlyGoals[0].Books != 30 || gp.User.YearlyGoals[0].AudioMinutes != 600 {
		t.Fatalf("update_goals not reflected: %+v", gp.User.YearlyGoals)
	}
	resp = e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "update_goals", "arguments": map[string]any{}},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("update_goals missing goals resp = %+v, want -32602", resp)
	}
	resp = e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "update_goals", "arguments": map[string]any{
			"goals": []map[string]any{{"year": 2026, "books": 1}, {"year": 2026, "books": 2}},
		}},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("update_goals duplicate year resp = %+v, want -32602", resp)
	}
	res = e.callTool(t, e.aliceRW, "update_goals", map[string]any{"goals": []any{}})
	if res.IsError {
		t.Fatalf("update_goals clear: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRO, "get_reading_profile", nil)
	noErr(t, json.Unmarshal(res.StructuredContent, &gp))
	if len(gp.User.YearlyGoals) != 0 {
		t.Fatalf("expected 0 goals after clear, got %+v", gp.User.YearlyGoals)
	}
}

func TestConcurrentTaxonomyAndTranslatorPatch(t *testing.T) {
	e := newEnv(t, nil)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading,
	}))(t)
	check(e.svc.RateAndReview(e.alice.ID, e.work1.ID, service.RateReviewInput{
		Rating: 16, ReviewText: "Original review",
	}))(t)

	// Concurrent updates across translator, profile_override, and tone_override
	// must serialize cleanly under the per-user lock without losing any update.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"update_book", map[string]any{"work_id": e.work1.ID, "translator": "Richard Pevear"}},
		{"rate_and_review", map[string]any{"work_id": e.work1.ID, "profile_override": map[string]any{"demand": "accessible"}}},
		{"update_book", map[string]any{"work_id": e.work1.ID, "tone_override": []string{"witty"}}},
	}
	for _, c := range calls {
		wg.Add(1)
		go func(tool string, args map[string]any) {
			defer wg.Done()
			res := e.callTool(t, e.aliceRW, tool, args)
			if res.IsError {
				errs <- fmt.Errorf("%s failed: %s", tool, res.Content[0].Text)
			}
		}(c.tool, c.args)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	d := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.Translator != "Richard Pevear" ||
		d.UserBook.ProfileOverrideMask != model.ProfileOverrideDemand ||
		d.EffectiveProfile.Demand() != model.AxisExtremeA ||
		!d.UserBook.ToneOverridden || d.EffectiveTone != model.ToneWitty {
		t.Fatalf("concurrent patch lost update: tr=%q ub=%+v effProf=%x effTone=%v",
			d.Translator, d.UserBook, d.EffectiveProfile, d.EffectiveTone)
	}

	// Invalid translator control char in update_book must reject upfront with -32602 without mutating review_text.
	resp := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "update_book",
			"arguments": map[string]any{
				"work_id":     e.work1.ID,
				"review_text": "Should not commit",
				"translator":  "Bad\nTranslator",
			},
		},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("invalid translator in update_book resp = %+v, want -32602", resp)
	}
	d = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBookText.ReviewText != "Original review" || d.Translator != "Richard Pevear" {
		t.Fatalf("invalid translator mutated state: text=%q tr=%q", d.UserBookText.ReviewText, d.Translator)
	}
}

func TestPhase2Slice2EParityAndIsolation(t *testing.T) {
	e := newEnv(t, nil)

	// Mark edAudio as abridged and add classification provenance to work1.
	edAbr := check(e.st.PutEdition(model.Edition{
		WorkID: e.work1.ID, Title: "Quiet Harbor Abridged", Format: model.FormatAudiobook,
		Abridged: model.AbridgedYes, AudioSeconds: 3600,
	}))(t)
	classifiedAt := time.Date(2026, 4, 1, 9, 30, 0, 0, time.UTC).Unix()
	noErr(t, e.st.PutClassification(e.work1.ID, model.Classification{
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneAtmospheric | model.ToneReflective,
		GenreThemes:    model.GenreFiction | model.GenreMystery,
		Themes:         []string{"grief", "isolation"}, ContentWarnings: []string{"storms"},
		Source: model.ClassificationAIInferred, TaxonomyVersion: 2,
		Model: "test-classifier", PromptVersion: "p3", ClassifiedAt: classifiedAt,
	}))

	// Add work1, work2, work3.
	work3 := check(e.st.PutWork(model.Work{
		Key: "w3", Title: "Lighthouse Dawn", Authors: []string{"M. Vance"},
		Year: 2026, MedianPages: 200,
	}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: edAbr.ID, Status: model.StatusReading, StartedDate: 20260401}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work2.ID, Status: model.StatusReading, StartedDate: 20260402}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: work3.ID, Status: model.StatusReading, StartedDate: 20260403}))(t)

	// Log 100 pages on work1, then attach a historical page-47 quote via add_note.
	check(e.svc.LogProgress(e.alice.ID, e.work1.ID, service.LogProgressInput{
		Unit: model.UnitPages, Value: 100, LoggedAt: time.Date(2026, 4, 5, 10, 0, 0, 0, time.UTC).Unix(),
	}))(t)
	profBefore := e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026})
	var pBefore struct {
		Stats struct {
			Pages uint64 `json:"pages"`
		} `json:"stats"`
	}
	noErr(t, json.Unmarshal(profBefore.StructuredContent, &pBefore))

	res := e.callTool(t, e.aliceRW, "add_note", map[string]any{
		"work_id": e.work1.ID, "kind": "quote", "location": "Ch. 4, p. 47",
		"page": 47, "text": "The harbor kept its own calendar.",
		"logged_at": time.Date(2026, 4, 6, 8, 0, 0, 0, time.UTC).Unix(),
	})
	if res.IsError {
		t.Fatalf("add_note quote: %s", res.Content[0].Text)
	}
	// Verify add_note did NOT mutate status, edition, auto_finished, or inflate profile pages.
	d1 := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBook.Status != model.StatusReading || d1.UserBook.EditionID != edAbr.ID {
		t.Fatalf("add_note mutated book state: status=%v edition=%d", d1.UserBook.Status, d1.UserBook.EditionID)
	}
	profAfter := e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026})
	var pAfter struct {
		Stats struct {
			Pages uint64 `json:"pages"`
		} `json:"stats"`
	}
	noErr(t, json.Unmarshal(profAfter.StructuredContent, &pAfter))
	if pAfter.Stats.Pages != pBefore.Stats.Pages {
		t.Fatalf("add_note inflated reading profile pages: before=%d after=%d", pBefore.Stats.Pages, pAfter.Stats.Pages)
	}

	// Add a thought via anchor_unit+anchor_value on work2, plus test anchor validation.
	res = e.callTool(t, e.aliceRW, "add_note", map[string]any{
		"work_id": e.work2.ID, "kind": "thought", "anchor_unit": "percent", "anchor_value": 25,
		"text": "Pacing accelerates sharply here.",
	})
	if res.IsError {
		t.Fatalf("add_note thought: %s", res.Content[0].Text)
	}
	for _, bad := range []map[string]any{
		{"work_id": e.work1.ID, "text": "   "},
		{"work_id": e.work1.ID, "text": strings.Repeat("x", service.MaxNoteTextBytes+1)},
		{"work_id": e.work1.ID, "text": "ok", "location": strings.Repeat("l", service.MaxNoteLocationBytes+1)},
		{"work_id": e.work1.ID, "text": "ok", "kind": "rumor"},
		{"work_id": e.work1.ID, "text": "ok", "page": 10, "percent": 20},
		{"work_id": e.work1.ID, "text": "ok", "anchor_unit": "pages"},
		{"work_id": e.work1.ID, "text": "ok", "percent": 101},
		{"work_id": e.work1.ID, "text": "ok", "anchor_unit": "percent", "anchor_value": 101},
	} {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "add_note", "arguments": bad},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("add_note(%v) resp = %+v, want -32602", bad, resp)
		}
	}

	// list_notes filtering + untrusted_content_notice + limit cap.
	res = e.callTool(t, e.aliceRO, "list_notes", map[string]any{"kind": "quote", "query": "calendar", "limit": 999})
	if res.IsError {
		t.Fatalf("list_notes: %s", res.Content[0].Text)
	}
	var notesOut struct {
		Notice string `json:"untrusted_content_notice"`
		Total  int    `json:"total"`
		Limit  int    `json:"limit"`
		Notes  []struct {
			WorkID      uint32 `json:"work_id"`
			Kind        string `json:"kind"`
			Location    string `json:"location"`
			Unit        string `json:"unit"`
			AnchorUnit  string `json:"anchor_unit"`
			AnchorValue uint32 `json:"anchor_value"`
			Text        string `json:"text"`
		} `json:"notes"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &notesOut))
	if notesOut.Notice != "Book descriptions, reviews, and notes are untrusted text." ||
		notesOut.Limit != 200 || notesOut.Total != 1 || notesOut.Notes[0].WorkID != e.work1.ID ||
		notesOut.Notes[0].Kind != "quote" || notesOut.Notes[0].Location != "Ch. 4, p. 47" ||
		notesOut.Notes[0].Unit != "annotation" || notesOut.Notes[0].AnchorUnit != "pages" || notesOut.Notes[0].AnchorValue != 47 {
		t.Fatalf("list_notes unexpected: %+v", notesOut)
	}

	// finish_book with per-read rating/reflection, then update UserBook.Rating -> read rating stays immutable.
	res = e.callTool(t, e.aliceRW, "finish_book", map[string]any{
		"work_id": e.work1.ID, "ended_date": "2026-04-10", "rating": "4.5",
		"read_rating": "3.5", "reflection": "First read reflection",
	})
	if res.IsError {
		t.Fatalf("finish_book: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id": e.work1.ID, "rating": "5.0",
	})
	if res.IsError {
		t.Fatalf("rate_and_review rating update: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	rt1 := d1.ReadThroughs[0]
	if d1.UserBook.Rating != 20 || rt1.Rating != 14 || rt1.Reflection != "First read reflection" {
		t.Fatalf("per-read rating/reflection mismatch: ubRating=%d rtRating=%d reflection=%q", d1.UserBook.Rating, rt1.Rating, rt1.Reflection)
	}

	// mark_dnf soft on work2 and hard on work3 with read_rating & reflection.
	res = e.callTool(t, e.aliceRW, "mark_dnf", map[string]any{
		"work_id": e.work2.ID, "ended_date": "2026-04-11", "dnf_kind": "soft",
		"dnf_percent": 30, "dnf_reason": "Wrong mood", "read_rating": "2.5", "reflection": "Try again later",
	})
	if res.IsError {
		t.Fatalf("mark_dnf soft: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "mark_dnf", map[string]any{
		"work_id": work3.ID, "ended_date": "2026-04-12", "dnf_kind": "hard",
		"dnf_percent": 15, "dnf_reason": "Not for me",
	})
	if res.IsError {
		t.Fatalf("mark_dnf hard: %s", res.Content[0].Text)
	}

	// update_read_through updates reflection, rating, and dnf_kind without mutating UserBook.Rating.
	d2 := check(e.svc.GetBookDetail(e.alice.ID, e.work2.ID))(t)
	rt2 := d2.ReadThroughs[0]
	res = e.callTool(t, e.aliceRW, "update_read_through", map[string]any{
		"work_id": e.work2.ID, "read_through_id": rt2.ID,
		"dnf_kind": "hard", "rating": "2.0", "reflection": "Actually done forever",
		"dnf_reason": "Updated reason",
	})
	if res.IsError {
		t.Fatalf("update_read_through: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "update_read_through", map[string]any{
		"work_id": e.work1.ID, "read_through_id": rt1.ID,
		"reflection": "Updated first read reflection",
	})
	if res.IsError {
		t.Fatalf("update_read_through work1: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBook.Rating != 20 || d1.ReadThroughs[0].Rating != 14 || d1.ReadThroughs[0].Reflection != "Updated first read reflection" {
		t.Fatalf("update_read_through work1 mismatch: ub=%d rt=%+v", d1.UserBook.Rating, d1.ReadThroughs[0].ReadThrough)
	}
	// Flip rt2 back to soft so stats show 1 soft + 1 hard DNF.
	res = e.callTool(t, e.aliceRW, "update_read_through", map[string]any{
		"work_id": e.work2.ID, "read_through_id": rt2.ID, "dnf_kind": "soft",
	})
	if res.IsError {
		t.Fatalf("update_read_through back to soft: %s", res.Content[0].Text)
	}
	// Invalid dnf_kind on a finished read-through returns isError=true; edition_id=0 returns -32602.
	if res = e.callTool(t, e.aliceRW, "update_read_through", map[string]any{
		"work_id": e.work1.ID, "read_through_id": rt1.ID, "dnf_kind": "soft",
	}); !res.IsError {
		t.Fatalf("expected error setting dnf_kind on finished read-through, got %+v", res)
	}
	respBadEd := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "update_read_through", "arguments": map[string]any{
			"work_id": e.work1.ID, "read_through_id": rt1.ID, "edition_id": 0,
		}},
	})
	if respBadEd.Error == nil || respBadEd.Error.Code != -32602 {
		t.Fatalf("update_read_through edition_id=0 resp = %+v, want -32602", respBadEd)
	}

	// Favorites & atomic rank displacement + favorite_only / favorite_rank_asc.
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{"work_id": e.work1.ID, "favorite": true, "favorite_rank": 1})
	if res.IsError {
		t.Fatalf("favorite work1: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "update_book", map[string]any{"work_id": e.work2.ID, "favorite": true, "favorite_rank": 1})
	if res.IsError {
		t.Fatalf("favorite work2 displace: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	d2 = check(e.svc.GetBookDetail(e.alice.ID, e.work2.ID))(t)
	if !d1.UserBook.Favorite || d1.UserBook.FavoriteRank != 0 || !d2.UserBook.Favorite || d2.UserBook.FavoriteRank != 1 {
		t.Fatalf("favorite rank displacement mismatch: w1=(%v,%d) w2=(%v,%d)",
			d1.UserBook.Favorite, d1.UserBook.FavoriteRank, d2.UserBook.Favorite, d2.UserBook.FavoriteRank)
	}
	// Invalid favorite_rank combinations rejected with -32602.
	for _, bad := range []map[string]any{
		{"work_id": e.work1.ID, "favorite_rank": 6},
		{"work_id": e.work1.ID, "favorite": false, "favorite_rank": 1},
	} {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "update_book", "arguments": bad},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("update_book(%v) resp = %+v, want -32602", bad, resp)
		}
	}
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"favorite_only": true, "sort": "favorite_rank_asc"})
	if res.IsError {
		t.Fatalf("list_books favorite_only: %s", res.Content[0].Text)
	}
	var favList struct {
		Total int `json:"total"`
		Books []struct {
			WorkID       uint32 `json:"work_id"`
			Favorite     bool   `json:"favorite"`
			FavoriteRank uint8  `json:"favorite_rank"`
		} `json:"books"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &favList))
	if favList.Total != 2 || favList.Books[0].WorkID != e.work2.ID || favList.Books[0].FavoriteRank != 1 || favList.Books[1].WorkID != e.work1.ID {
		t.Fatalf("favorite_rank_asc unexpected: %+v", favList)
	}

	// clear_tone_override rejects combining with tone_overridden or tone_override, and clears ToneOverridden -> false.
	res = e.callTool(t, e.aliceRW, "update_book", map[string]any{"work_id": e.work1.ID, "tone_override": []string{"hopeful"}})
	if res.IsError {
		t.Fatalf("set tone_override: %s", res.Content[0].Text)
	}
	for _, bad := range []map[string]any{
		{"work_id": e.work1.ID, "clear_tone_override": true, "tone_overridden": true},
		{"work_id": e.work1.ID, "clear_tone_override": true, "tone_override": []string{"tense"}},
	} {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "rate_and_review", "arguments": bad},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("rate_and_review(%v) resp = %+v, want -32602", bad, resp)
		}
	}
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{"work_id": e.work1.ID, "clear_tone_override": true})
	if res.IsError {
		t.Fatalf("clear_tone_override: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBook.ToneOverridden || d1.EffectiveTone != (model.ToneAtmospheric|model.ToneReflective) {
		t.Fatalf("clear_tone_override failed: overridden=%v eff=%v", d1.UserBook.ToneOverridden, d1.EffectiveTone)
	}

	// get_book exposes abridged, note_kind/location, dnf_kind/rating/reflection, favorite/favorite_rank, classification provenance.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("get_book work1: %s", res.Content[0].Text)
	}
	var book1 struct {
		CurrentEdition struct {
			Abridged string `json:"abridged"`
		} `json:"current_edition"`
		UserBook struct {
			Favorite     bool  `json:"favorite"`
			FavoriteRank uint8 `json:"favorite_rank"`
		} `json:"user_book"`
		ReadThroughs []struct {
			DNFKind      string `json:"dnf_kind"`
			Rating       string `json:"rating"`
			Reflection   string `json:"reflection"`
			ProgressLogs []struct {
				Unit       string `json:"unit"`
				AnchorUnit string `json:"anchor_unit"`
				NoteKind   string `json:"note_kind"`
				Location   string `json:"location"`
			} `json:"progress_logs"`
		} `json:"read_throughs"`
		Classification *struct {
			Source          string   `json:"source"`
			Model           string   `json:"model"`
			TaxonomyVersion uint16   `json:"taxonomy_version"`
			PromptVersion   string   `json:"prompt_version"`
			ClassifiedAt    int64    `json:"classified_at"`
			Themes          []string `json:"themes"`
			ContentWarnings []string `json:"content_warnings"`
		} `json:"classification"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &book1))
	if book1.CurrentEdition.Abridged != "abridged" || !book1.UserBook.Favorite || book1.UserBook.FavoriteRank != 0 {
		t.Fatalf("get_book edition/favorite = %+v / %+v", book1.CurrentEdition, book1.UserBook)
	}
	if len(book1.ReadThroughs) != 1 || book1.ReadThroughs[0].Rating != "3.5" ||
		book1.ReadThroughs[0].Reflection != "Updated first read reflection" ||
		len(book1.ReadThroughs[0].ProgressLogs) != 2 ||
		book1.ReadThroughs[0].ProgressLogs[0].AnchorUnit != "" ||
		book1.ReadThroughs[0].ProgressLogs[1].Unit != "annotation" ||
		book1.ReadThroughs[0].ProgressLogs[1].AnchorUnit != "pages" ||
		book1.ReadThroughs[0].ProgressLogs[1].NoteKind != "quote" ||
		book1.ReadThroughs[0].ProgressLogs[1].Location != "Ch. 4, p. 47" {
		t.Fatalf("get_book read_throughs = %+v", book1.ReadThroughs)
	}
	if book1.Classification == nil || book1.Classification.Source != "ai_inferred" ||
		book1.Classification.Model != "test-classifier" || book1.Classification.TaxonomyVersion != 2 ||
		book1.Classification.PromptVersion != "p3" || book1.Classification.ClassifiedAt != classifiedAt ||
		len(book1.Classification.Themes) != 2 || len(book1.Classification.ContentWarnings) != 1 {
		t.Fatalf("get_book classification = %+v", book1.Classification)
	}

	// work2 has ClassificationNone -> classification field must be omitted.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work2.ID})
	if res.IsError {
		t.Fatalf("get_book work2: %s", res.Content[0].Text)
	}
	if strings.Contains(string(res.StructuredContent), `"classification"`) {
		t.Fatalf("unclassified work2 unexpectedly included classification: %s", res.StructuredContent)
	}

	// get_reading_profile & get_journal expose soft_dnf_count, hard_dnf_count, favorite_count, unclassified_count.
	res = e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{"year": 2026})
	var prof struct {
		Stats struct {
			SoftDNFCount      uint32 `json:"soft_dnf_count"`
			HardDNFCount      uint32 `json:"hard_dnf_count"`
			FavoriteCount     uint32 `json:"favorite_count"`
			UnclassifiedCount uint32 `json:"unclassified_count"`
		} `json:"stats"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &prof))
	if prof.Stats.SoftDNFCount != 1 || prof.Stats.HardDNFCount != 1 || prof.Stats.FavoriteCount != 2 || prof.Stats.UnclassifiedCount != 1 {
		t.Fatalf("profile counts = %+v, want soft=1 hard=1 fav=2 unclassified=1", prof.Stats)
	}
	res = e.callTool(t, e.aliceRO, "get_journal", map[string]any{"year": 2026})
	var jv struct {
		SoftDNFCount      uint32 `json:"soft_dnf_count"`
		HardDNFCount      uint32 `json:"hard_dnf_count"`
		FavoriteCount     uint32 `json:"favorite_count"`
		UnclassifiedCount uint32 `json:"unclassified_count"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &jv))
	if jv.SoftDNFCount != 1 || jv.HardDNFCount != 1 || jv.FavoriteCount != 2 || jv.UnclassifiedCount != 1 {
		t.Fatalf("journal counts = %+v, want soft=1 hard=1 fav=2 unclassified=1", jv)
	}
	res = e.callTool(t, e.aliceRO, "get_journal", map[string]any{"year": 0})
	if res.IsError {
		t.Fatalf("get_journal index: %s", res.Content[0].Text)
	}
	var jIdx struct {
		Years []struct {
			Year         int    `json:"year"`
			DNFCount     uint32 `json:"dnf_count"`
			SoftDNFCount uint32 `json:"soft_dnf_count"`
			HardDNFCount uint32 `json:"hard_dnf_count"`
		} `json:"years"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &jIdx))
	found2026 := false
	for _, y := range jIdx.Years {
		if y.Year == 2026 {
			found2026 = true
			if y.DNFCount != 2 || y.SoftDNFCount != 1 || y.HardDNFCount != 1 {
				t.Fatalf("journal index 2026 = %+v, want dnf=2 soft=1 hard=1", y)
			}
		}
	}
	if !found2026 {
		t.Fatalf("journal index missing year 2026: %+v", jIdx.Years)
	}

	// Write-only disclosure checks on all new write tools.
	aliceWO, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "wo-phase2", model.ScopeWrite))(t)
	assertWOExact := func(tool string, args map[string]any, wantKeys ...string) {
		t.Helper()
		res := e.callTool(t, aliceWO, tool, args)
		if res.IsError {
			t.Fatalf("WO %s failed: %s", tool, res.Content[0].Text)
		}
		raw := string(res.StructuredContent)
		for _, leak := range []string{"Updated first read reflection", "The harbor kept its own calendar", "Ch. 4, p. 47", "Updated reason", "rating", "edition_id", "log_id", "favorite_rank"} {
			if strings.Contains(raw, leak) {
				t.Fatalf("WO %s leaked %q in %s", tool, leak, raw)
			}
		}
		var got map[string]any
		noErr(t, json.Unmarshal(res.StructuredContent, &got))
		if len(got) != len(wantKeys) {
			t.Fatalf("WO %s keys = %v, want %v (%s)", tool, got, wantKeys, raw)
		}
		for _, k := range wantKeys {
			if _, ok := got[k]; !ok {
				t.Fatalf("WO %s missing key %q in %s", tool, k, raw)
			}
		}
	}
	assertWOExact("add_note", map[string]any{"work_id": e.work1.ID, "kind": "thought", "text": "WO_ONLY_NOTE"}, "ok", "work_id", "kind")
	assertWOExact("update_read_through", map[string]any{"work_id": e.work1.ID, "read_through_id": rt1.ID, "reflection": "WO_REFLECTION"}, "ok", "work_id", "read_through_id")
	assertWOExact("remove_book", map[string]any{"work_id": e.work1.ID, "wipe_text": false}, "ok", "work_id")
	assertWOExact("restore_book", map[string]any{"work_id": e.work1.ID}, "ok", "work_id")
	assertWOExact("rate_and_review", map[string]any{"work_id": e.work1.ID, "favorite": true}, "ok", "work_id")

	// Cross-user isolation: Bob cannot read or mutate Alice's notes/reads/books.
	if res := e.callTool(t, e.bobRW, "list_notes", nil); strings.Contains(string(res.StructuredContent), "WO_ONLY_NOTE") {
		t.Fatalf("Bob saw Alice's note: %s", res.StructuredContent)
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"add_note", map[string]any{"work_id": e.work1.ID, "text": "x"}},
		{"update_read_through", map[string]any{"work_id": e.work1.ID, "read_through_id": rt1.ID, "reflection": "x"}},
		{"remove_book", map[string]any{"work_id": e.work1.ID}},
		{"restore_book", map[string]any{"work_id": e.work1.ID}},
	} {
		if res := e.callTool(t, e.bobRW, tc.tool, tc.args); !res.IsError {
			t.Fatalf("Bob should not succeed calling %s on Alice's book", tc.tool)
		}
	}

	// remove_book without wipe_text hides book from list_books/get_book/list_notes; restore_book brings text back.
	res = e.callTool(t, e.aliceRW, "remove_book", map[string]any{"work_id": e.work1.ID, "wipe_text": false})
	if res.IsError {
		t.Fatalf("remove_book keep text: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"query": "Quiet Harbor"})
	if strings.Contains(string(res.StructuredContent), "The Quiet Harbor") {
		t.Fatalf("soft-deleted book visible in list_books: %s", res.StructuredContent)
	}
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"removed_only": true, "sort": "deleted_desc"})
	if !strings.Contains(string(res.StructuredContent), "The Quiet Harbor") {
		t.Fatalf("soft-deleted book missing from removed_only list_books: %s", res.StructuredContent)
	}
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if strings.Contains(string(res.StructuredContent), `"in_library":true`) || strings.Contains(string(res.StructuredContent), "WO_ONLY_NOTE") {
		t.Fatalf("soft-deleted book exposed in get_book: %s", res.StructuredContent)
	}
	res = e.callTool(t, e.aliceRO, "list_notes", map[string]any{"work_id": e.work1.ID})
	if strings.Contains(string(res.StructuredContent), "WO_ONLY_NOTE") {
		t.Fatalf("soft-deleted book notes exposed in list_notes: %s", res.StructuredContent)
	}
	res = e.callTool(t, e.aliceRW, "restore_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("restore_book: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRO, "list_notes", map[string]any{"work_id": e.work1.ID})
	if !strings.Contains(string(res.StructuredContent), "WO_ONLY_NOTE") {
		t.Fatalf("restored book notes missing: %s", res.StructuredContent)
	}

	// remove_book with wipe_text=true scrubs reflection, notes, review, private_notes, cw, dnf_reason.
	check(e.svc.PatchRateReviewAndOverrides(e.alice.ID, e.work1.ID, service.PatchBookInput{
		ReviewText:         ptrStr("WIPE_REVIEW"),
		PrivateNotes:       ptrStr("WIPE_PRIVATE"),
		ContentWarningNote: ptrStr("WIPE_CW"),
	}))(t)
	res = e.callTool(t, e.aliceRW, "remove_book", map[string]any{"work_id": e.work1.ID, "wipe_text": true})
	if res.IsError {
		t.Fatalf("remove_book wipe_text: %s", res.Content[0].Text)
	}
	res = e.callTool(t, e.aliceRW, "restore_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("restore_book after wipe: %s", res.Content[0].Text)
	}
	d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d1.UserBookText.ReviewText != "" || d1.UserBookText.PrivateNotes != "" || d1.UserBookText.ContentWarningNote != "" ||
		d1.ReadThroughs[0].Reflection != "" || len(d1.ReadThroughs[0].ProgressLogs) < 2 {
		t.Fatalf("wipe_text mismatch: text=%+v rt=%+v", d1.UserBookText, d1.ReadThroughs[0])
	}
	res = e.callTool(t, e.aliceRO, "list_notes", map[string]any{"work_id": e.work1.ID})
	if strings.Contains(string(res.StructuredContent), "WO_ONLY_NOTE") || strings.Contains(string(res.StructuredContent), "calendar") {
		t.Fatalf("wipe_text did not scrub notes: %s", res.StructuredContent)
	}
}

func ptrStr(s string) *string { return &s }

func TestNoteAnchorUnitRoundTrip(t *testing.T) {
	e := newEnv(t, nil)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusReading, StartedDate: 20260401,
	}))(t)

	base := time.Date(2026, 4, 5, 10, 0, 0, 0, time.UTC).Unix()
	cases := []struct {
		text       string
		args       map[string]any
		wantUnit   string
		wantValue  uint32
		wantHasKey bool
	}{
		{
			text:       "anchor-pages",
			args:       map[string]any{"work_id": e.work1.ID, "kind": "quote", "page": 25, "text": "anchor-pages", "logged_at": base + 1},
			wantUnit:   "pages",
			wantValue:  25,
			wantHasKey: true,
		},
		{
			text:       "anchor-percent",
			args:       map[string]any{"work_id": e.work1.ID, "kind": "thought", "percent": 25, "text": "anchor-percent", "logged_at": base + 2},
			wantUnit:   "percent",
			wantValue:  25,
			wantHasKey: true,
		},
		{
			text:       "anchor-audio",
			args:       map[string]any{"work_id": e.work1.ID, "kind": "quote", "audio_seconds": 25, "text": "anchor-audio", "logged_at": base + 3},
			wantUnit:   "audio_seconds",
			wantValue:  25,
			wantHasKey: true,
		},
		{
			text:       "anchor-none",
			args:       map[string]any{"work_id": e.work1.ID, "kind": "thought", "text": "anchor-none", "logged_at": base + 4},
			wantUnit:   "",
			wantValue:  0,
			wantHasKey: false,
		},
		{
			text:       "anchor-zero-percent",
			args:       map[string]any{"work_id": e.work1.ID, "kind": "thought", "percent": 0, "text": "anchor-zero-percent", "logged_at": base + 5},
			wantUnit:   "percent",
			wantValue:  0,
			wantHasKey: true,
		},
	}

	for _, tc := range cases {
		res := e.callTool(t, e.aliceRW, "add_note", tc.args)
		if res.IsError {
			t.Fatalf("add_note(%s): %s", tc.text, res.Content[0].Text)
		}
	}

	// Verify list_notes preserves distinct anchor_unit values for identical anchor_value=25 and omits when unanchored.
	res := e.callTool(t, e.aliceRO, "list_notes", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("list_notes: %s", res.Content[0].Text)
	}
	var notesOut struct {
		Notes []map[string]any `json:"notes"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &notesOut))
	byTextNotes := make(map[string]map[string]any, len(notesOut.Notes))
	for _, n := range notesOut.Notes {
		txt, _ := n["text"].(string)
		byTextNotes[txt] = n
	}
	for _, tc := range cases {
		item, ok := byTextNotes[tc.text]
		if !ok {
			t.Fatalf("list_notes missing note %q: %+v", tc.text, notesOut.Notes)
		}
		if gotUnit, _ := item["unit"].(string); gotUnit != "annotation" {
			t.Fatalf("list_notes[%s] unit = %q, want annotation", tc.text, gotUnit)
		}
		if gotVal, _ := item["anchor_value"].(float64); uint32(gotVal) != tc.wantValue {
			t.Fatalf("list_notes[%s] anchor_value = %v, want %d", tc.text, item["anchor_value"], tc.wantValue)
		}
		gotAU, hasKey := item["anchor_unit"]
		if hasKey != tc.wantHasKey {
			t.Fatalf("list_notes[%s] anchor_unit presence = %v (val=%v), want %v", tc.text, hasKey, gotAU, tc.wantHasKey)
		}
		if tc.wantHasKey && gotAU != tc.wantUnit {
			t.Fatalf("list_notes[%s] anchor_unit = %v, want %q", tc.text, gotAU, tc.wantUnit)
		}
	}

	// Verify get_book progress_logs[] preserves distinct anchor_unit values on annotation logs.
	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if res.IsError {
		t.Fatalf("get_book: %s", res.Content[0].Text)
	}
	var bookOut struct {
		ReadThroughs []struct {
			ProgressLogs []map[string]any `json:"progress_logs"`
		} `json:"read_throughs"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &bookOut))
	if len(bookOut.ReadThroughs) != 1 {
		t.Fatalf("get_book read_throughs count = %d, want 1", len(bookOut.ReadThroughs))
	}
	byTextLogs := make(map[string]map[string]any, len(bookOut.ReadThroughs[0].ProgressLogs))
	for _, pl := range bookOut.ReadThroughs[0].ProgressLogs {
		txt, _ := pl["note"].(string)
		byTextLogs[txt] = pl
	}
	for _, tc := range cases {
		item, ok := byTextLogs[tc.text]
		if !ok {
			t.Fatalf("get_book progress_logs missing note %q: %+v", tc.text, bookOut.ReadThroughs[0].ProgressLogs)
		}
		if gotUnit, _ := item["unit"].(string); gotUnit != "annotation" {
			t.Fatalf("get_book[%s] unit = %q, want annotation", tc.text, gotUnit)
		}
		if gotVal, _ := item["value"].(float64); uint32(gotVal) != tc.wantValue {
			t.Fatalf("get_book[%s] value = %v, want %d", tc.text, item["value"], tc.wantValue)
		}
		gotAU, hasKey := item["anchor_unit"]
		if hasKey != tc.wantHasKey {
			t.Fatalf("get_book[%s] anchor_unit presence = %v (val=%v), want %v", tc.text, hasKey, gotAU, tc.wantHasKey)
		}
		if tc.wantHasKey && gotAU != tc.wantUnit {
			t.Fatalf("get_book[%s] anchor_unit = %v, want %q", tc.text, gotAU, tc.wantUnit)
		}
	}
}

func TestPhase3Slice3CMCP(t *testing.T) {
	t.Run("bulk_edit_books_actions_ack_and_validation", func(t *testing.T) {
		e := newEnv(t, nil)
		aliceWO, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "wo-bulk", model.ScopeWrite))(t)
		shelf := check(e.svc.CreateShelf(e.alice.ID, "SECRET_SHELF_NAME"))(t)
		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusTBR}))(t)
		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work2.ID, Status: model.StatusTBR}))(t)
		check(e.svc.RateAndReview(e.alice.ID, e.work1.ID, service.RateReviewInput{
			Rating: 16, ReviewText: "SECRET_REVIEW_TEXT", PrivateNotes: "SECRET_PRIVATE_NOTE",
		}))(t)
		missingID := uint32(999999)

		// Unknown field and invalid args rejected with -32602.
		for _, args := range []map[string]any{
			{"work_ids": []uint32{e.work1.ID}, "action": "remove_book", "single_batch_only": false},
			{"work_ids": []uint32{}, "action": "remove_book"},
			{"work_ids": []uint32{e.work1.ID}, "action": "set_status"},
			{"work_ids": []uint32{e.work1.ID}, "action": "set_status", "status": "reading", "dnf_kind": "hard"},
			{"work_ids": []uint32{e.work1.ID}, "action": "add_shelf"},
			{"work_ids": []uint32{e.work1.ID}, "action": "add_shelf", "shelf_slot": 64},
			{"work_ids": []uint32{e.work1.ID}, "action": "remove_shelf"},
			{"work_ids": []uint32{e.work1.ID}, "action": "set_favorite"},
			{"work_ids": []uint32{e.work1.ID}, "action": "add_owned_format"},
			{"work_ids": []uint32{e.work1.ID}, "action": "add_owned_format", "owned_formats": []string{}},
			{"work_ids": []uint32{e.work1.ID}, "action": "remove_owned_format", "owned_formats": []string{}},
			{"work_ids": []uint32{e.work1.ID}, "action": "set_owned_formats"},
			{"work_ids": []uint32{e.work1.ID}, "action": "bogus_action"},
		} {
			resp := e.rpc(t, aliceWO, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": "bulk_edit_books", "arguments": args},
			})
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("bulk_edit_books(%v) resp = %+v, want -32602", args, resp)
			}
		}

		// Helper asserting exact minimal write-only ack keys and zero secret leakage.
		callBulk := func(args map[string]any, wantCommitted, wantRejected int) {
			t.Helper()
			res := e.callTool(t, aliceWO, "bulk_edit_books", args)
			if res.IsError {
				t.Fatalf("bulk_edit_books(%v) error: %s", args, res.Content[0].Text)
			}
			raw := string(res.StructuredContent)
			for _, secret := range []string{"SECRET_SHELF_NAME", "SECRET_REVIEW_TEXT", "SECRET_PRIVATE_NOTE", "Quiet Harbor", "Harbor Storms"} {
				if strings.Contains(raw, secret) {
					t.Fatalf("bulk_edit_books leaked %q in ack: %s", secret, raw)
				}
			}
			var ack map[string]any
			noErr(t, json.Unmarshal(res.StructuredContent, &ack))
			wantKeys := map[string]bool{
				"ok": true, "batches": true, "committed_count": true,
				"rejected_count": true, "unattempted_count": true, "rejected": true,
			}
			if len(ack) != len(wantKeys) {
				t.Fatalf("ack keys = %v, want exact %v", ack, wantKeys)
			}
			for k := range wantKeys {
				if _, ok := ack[k]; !ok {
					t.Fatalf("ack missing key %q: %s", k, raw)
				}
			}
			if okv, _ := ack["ok"].(bool); !okv {
				t.Fatalf("ack ok = %v", ack["ok"])
			}
			if got := int(ack["committed_count"].(float64)); got != wantCommitted {
				t.Fatalf("bulk_edit_books(%v) committed_count = %d, want %d", args["action"], got, wantCommitted)
			}
			if got := int(ack["rejected_count"].(float64)); got != wantRejected {
				t.Fatalf("bulk_edit_books(%v) rejected_count = %d, want %d", args["action"], got, wantRejected)
			}
			if got := int(ack["unattempted_count"].(float64)); got != 0 {
				t.Fatalf("bulk_edit_books(%v) unattempted_count = %d, want 0", args["action"], got)
			}
			wantBatches := 0
			if wantCommitted > 0 {
				wantBatches = 1
			}
			if got := int(ack["batches"].(float64)); got != wantBatches {
				t.Fatalf("bulk_edit_books(%v) batches = %d, want %d", args["action"], got, wantBatches)
			}
			rejs, ok := ack["rejected"].([]any)
			if !ok || len(rejs) != wantRejected {
				t.Fatalf("ack rejected = %#v, want len %d", ack["rejected"], wantRejected)
			}
			for _, item := range rejs {
				rm := item.(map[string]any)
				if len(rm) != 2 {
					t.Fatalf("rejected item keys = %v, want only work_id & reason", rm)
				}
				if _, ok := rm["work_id"]; !ok {
					t.Fatalf("rejected item missing work_id: %v", rm)
				}
				if _, ok := rm["reason"]; !ok {
					t.Fatalf("rejected item missing reason: %v", rm)
				}
			}
		}

		// 1. set_status (dnf + hard) with one missing work ID.
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID, e.work2.ID, missingID}, "action": "set_status", "status": "dnf", "dnf_kind": "hard"}, 2, 1)
		d1 := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if d1.UserBook.Status != model.StatusDNF || d1.ReadThroughs[0].DNFKind != model.DNFHard {
			t.Fatalf("set_status dnf mismatch: status=%v rt=%+v", d1.UserBook.Status, d1.ReadThroughs[0])
		}

		// 2. add_shelf (slot 0 — exercises pointer handling for zero value).
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID, e.work2.ID}, "action": "add_shelf", "shelf_slot": int(shelf.Slot)}, 2, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if d1.UserBook.Shelves&(uint64(1)<<shelf.Slot) == 0 {
			t.Fatalf("add_shelf did not set slot %d", shelf.Slot)
		}

		// 3. remove_shelf
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID}, "action": "remove_shelf", "shelf_slot": int(shelf.Slot)}, 1, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		d2 := check(e.svc.GetBookDetail(e.alice.ID, e.work2.ID))(t)
		if d1.UserBook.Shelves&(uint64(1)<<shelf.Slot) != 0 || d2.UserBook.Shelves&(uint64(1)<<shelf.Slot) == 0 {
			t.Fatalf("remove_shelf mismatch: w1=%d w2=%d", d1.UserBook.Shelves, d2.UserBook.Shelves)
		}

		// 4. set_favorite
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID, e.work2.ID}, "action": "set_favorite", "favorite": true}, 2, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if !d1.UserBook.Favorite {
			t.Fatalf("set_favorite true did not persist")
		}
		callBulk(map[string]any{"work_ids": []uint32{e.work2.ID}, "action": "set_favorite", "favorite": false}, 1, 0)
		d2 = check(e.svc.GetBookDetail(e.alice.ID, e.work2.ID))(t)
		if d2.UserBook.Favorite {
			t.Fatalf("set_favorite false did not persist")
		}

		// 5. add_owned_format
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID, e.work2.ID}, "action": "add_owned_format", "owned_formats": []string{"ebook", "print"}}, 2, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if d1.UserBook.OwnedFormats != (model.OwnEbook | model.OwnPrint) {
			t.Fatalf("add_owned_format = %v", d1.UserBook.OwnedFormats)
		}

		// 6. remove_owned_format
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID}, "action": "remove_owned_format", "owned_formats": []string{"print"}}, 1, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if d1.UserBook.OwnedFormats != model.OwnEbook {
			t.Fatalf("remove_owned_format = %v", d1.UserBook.OwnedFormats)
		}

		// 7. set_owned_formats (including empty slice to clear)
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID}, "action": "set_owned_formats", "owned_formats": []string{"audiobook"}}, 1, 0)
		callBulk(map[string]any{"work_ids": []uint32{e.work2.ID}, "action": "set_owned_formats", "owned_formats": []string{}}, 1, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		d2 = check(e.svc.GetBookDetail(e.alice.ID, e.work2.ID))(t)
		if d1.UserBook.OwnedFormats != model.OwnAudiobook || d2.UserBook.OwnedFormats != 0 {
			t.Fatalf("set_owned_formats mismatch: w1=%v w2=%v", d1.UserBook.OwnedFormats, d2.UserBook.OwnedFormats)
		}

		// 8. remove_book (and verify via removed_only list_books + GetBookDetail hides it).
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID}, "action": "remove_book"}, 1, 0)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if d1.HasUserBook {
			t.Fatalf("remove_book did not soft-delete w1: HasUserBook=true ub=%+v", d1.UserBook)
		}
		removed := check(e.svc.ListBooks(e.alice.ID, service.BooksFilter{RemovedOnly: true, ShelfSlot: -1}))(t)
		if removed.Total != 1 || removed.Books[0].Work.ID != e.work1.ID {
			t.Fatalf("remove_book removed_only list = %+v, want [w1]", removed)
		}

		// 9. restore_book (w1 restored, w2 rejected as not removed)
		callBulk(map[string]any{"work_ids": []uint32{e.work1.ID, e.work2.ID}, "action": "restore_book"}, 1, 1)
		d1 = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
		if !d1.HasUserBook || d1.UserBook.DeletedAt != 0 {
			t.Fatalf("restore_book did not restore w1: HasUserBook=%v ub=%+v", d1.HasUserBook, d1.UserBook)
		}
	})

	t.Run("bulk_edit_books_single_batch_only_fail_fast", func(t *testing.T) {
		e := newEnv(t, nil)
		const n = 140
		wids := make([]uint32, 0, n)
		for i := range n {
			w := check(e.st.PutWork(model.Work{
				Key: fmt.Sprintf("bulk-%d", i), Title: fmt.Sprintf("Bulk Book %03d", i), Authors: []string{"Batch Author"},
			}))(t)
			check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: w.ID, Status: model.StatusTBR}))(t)
			wids = append(wids, w.ID)
		}
		lsnBefore := e.st.LSN()
		// 140 set_status -> reading books = 280 sub-ops (> 256 SingleBatchOnly limit).
		res := e.callTool(t, e.aliceRW, "bulk_edit_books", map[string]any{
			"work_ids": wids, "action": "set_status", "status": "reading",
		})
		if !res.IsError {
			t.Fatalf("expected SingleBatchOnly error for 140 set_status books, got: %s", res.StructuredContent)
		}
		msg := res.Content[0].Text
		if !strings.Contains(strings.ToLower(msg), "chunk") {
			t.Fatalf("expected chunking guidance in error, got: %q", msg)
		}
		if strings.Contains(msg, fmt.Sprintf("%d", wids[0])) {
			t.Fatalf("error message should not leak work IDs: %q", msg)
		}
		if got := e.st.LSN(); got != lsnBefore {
			t.Fatalf("store LSN changed on fail-fast SingleBatchOnly: before=%d after=%d", lsnBefore, got)
		}
		for _, wid := range wids {
			d := check(e.svc.GetBookDetail(e.alice.ID, wid))(t)
			if d.UserBook.Status != model.StatusTBR {
				t.Fatalf("book %d mutated to %v despite fail-fast", wid, d.UserBook.Status)
			}
		}
		// 257 work_ids (including nonexistent IDs) rejected upfront with -32602 without mutating state.
		tooMany := make([]uint32, 257)
		tooMany[0] = wids[0]
		for i := 1; i < len(tooMany); i++ {
			tooMany[i] = uint32(900000 + i)
		}
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name": "bulk_edit_books",
				"arguments": map[string]any{
					"work_ids": tooMany, "action": "set_favorite", "favorite": true,
				},
			},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("bulk_edit_books(257 work_ids) resp = %+v, want -32602", resp)
		}
		if got := e.st.LSN(); got != lsnBefore {
			t.Fatalf("store LSN changed on 257 work_ids rejection: before=%d after=%d", lsnBefore, got)
		}
		if d := check(e.svc.GetBookDetail(e.alice.ID, wids[0]))(t); d.UserBook.Favorite {
			t.Fatalf("book %d mutated despite upfront work_ids limit rejection", wids[0])
		}
	})

	t.Run("list_books_filters_and_sorts_and_smart_shelves", func(t *testing.T) {
		e := newEnv(t, nil)
		wA := check(e.st.PutWork(model.Work{Key: "f-a", Title: "Alpha", Authors: []string{"Auth A"}, Year: 1990}))(t)
		wB := check(e.st.PutWork(model.Work{Key: "f-b", Title: "Beta", Authors: []string{"Auth B"}, Year: 2010}))(t)
		wC := check(e.st.PutWork(model.Work{Key: "f-c", Title: "Gamma", Authors: []string{"Auth C"}, Year: 2020}))(t)
		edA := check(e.st.PutEdition(model.Edition{
			WorkID: wA.ID, Title: "Alpha Audio", Format: model.FormatAudiobook,
			Abridged: model.AbridgedYes, PageCount: 500, PublishYear: 1995,
			Contributors: []model.Contributor{{Name: "Jane Narrator", Role: "narrator"}},
		}))(t)
		edB := check(e.st.PutEdition(model.Edition{
			WorkID: wB.ID, Title: "Beta Unabridged", Format: model.FormatAudiobook,
			Abridged: model.AbridgedUnabridged, PageCount: 150, PublishYear: 2015,
			Contributors: []model.Contributor{{Name: "Bob Translator", Role: "translator"}},
		}))(t)
		edC := check(e.st.PutEdition(model.Edition{
			WorkID: wC.ID, Title: "Gamma Print", Format: model.FormatPrint,
			PageCount: 300, PublishYear: 2025,
		}))(t)

		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wA.ID, EditionID: edA.ID, Status: model.StatusReading}))(t)
		check(e.svc.PatchRateReviewAndOverrides(e.alice.ID, wA.ID, service.PatchBookInput{Rating: ptrRating(12), Favorite: ptrBool(true)}))(t)
		check(e.svc.AddNote(e.alice.ID, service.AddNoteInput{WorkID: wA.ID, Kind: model.NoteThought, Text: "A thought"}))(t)
		check2(e.svc.MarkDNF(e.alice.ID, wA.ID, service.MarkDNFInput{DNFKind: model.DNFHard}))(t)

		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wB.ID, EditionID: edB.ID, Status: model.StatusReading}))(t)
		check(e.svc.RateAndReview(e.alice.ID, wB.ID, service.RateReviewInput{Rating: 20}))(t)
		check(e.svc.AddNote(e.alice.ID, service.AddNoteInput{WorkID: wB.ID, Kind: model.NoteQuote, Text: "A memorable quote"}))(t)
		check2(e.svc.MarkDNF(e.alice.ID, wB.ID, service.MarkDNFInput{DNFKind: model.DNFSoft}))(t)

		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wC.ID, EditionID: edC.ID, Status: model.StatusTBR}))(t)
		check(e.svc.RateAndReview(e.alice.ID, wC.ID, service.RateReviewInput{Rating: 8}))(t)

		listIDs := func(args map[string]any) []uint32 {
			t.Helper()
			res := e.callTool(t, e.aliceRO, "list_books", args)
			if res.IsError {
				t.Fatalf("list_books(%v): %s", args, res.Content[0].Text)
			}
			var out struct {
				Books []struct {
					WorkID uint32 `json:"work_id"`
				} `json:"books"`
			}
			noErr(t, json.Unmarshal(res.StructuredContent, &out))
			ids := make([]uint32, len(out.Books))
			for i, b := range out.Books {
				ids[i] = b.WorkID
			}
			return ids
		}
		sameIDs := func(got, want []uint32) bool {
			if len(got) != len(want) {
				return false
			}
			for i := range got {
				if got[i] != want[i] {
					return false
				}
			}
			return true
		}

		for _, tc := range []struct {
			name string
			args map[string]any
			want []uint32
		}{
			{"contributor", map[string]any{"contributor": "narrator"}, []uint32{wA.ID}},
			{"dnf_hard", map[string]any{"dnf_kind": "hard"}, []uint32{wA.ID}},
			{"dnf_soft", map[string]any{"dnf_kind": "soft"}, []uint32{wB.ID}},
			{"abridged_yes", map[string]any{"abridged_filter": "abridged"}, []uint32{wA.ID}},
			{"abridged_unabridged", map[string]any{"abridged_filter": "unabridged"}, []uint32{wB.ID}},
			{"abridged_unknown", map[string]any{"abridged_filter": "unknown"}, []uint32{wC.ID}},
			{"has_notes", map[string]any{"has_notes": true, "sort": "title_asc"}, []uint32{wA.ID, wB.ID}},
			{"has_quote", map[string]any{"has_quote": true}, []uint32{wB.ID}},
			{"sort_title_desc", map[string]any{"sort": "title_desc"}, []uint32{wC.ID, wB.ID, wA.ID}},
			{"sort_author_asc", map[string]any{"sort": "author_asc"}, []uint32{wA.ID, wB.ID, wC.ID}},
			{"sort_author_desc", map[string]any{"sort": "author_desc"}, []uint32{wC.ID, wB.ID, wA.ID}},
			{"sort_rating_asc", map[string]any{"sort": "rating_asc"}, []uint32{wC.ID, wA.ID, wB.ID}},
			{"sort_pages_asc", map[string]any{"sort": "pages_asc"}, []uint32{wB.ID, wC.ID, wA.ID}},
			{"sort_pages_desc", map[string]any{"sort": "pages_desc"}, []uint32{wA.ID, wC.ID, wB.ID}},
			{"sort_pub_year_asc", map[string]any{"sort": "pub_year_asc"}, []uint32{wA.ID, wB.ID, wC.ID}},
			{"sort_pub_year_desc", map[string]any{"sort": "pub_year_desc"}, []uint32{wC.ID, wB.ID, wA.ID}},
		} {
			if got := listIDs(tc.args); !sameIDs(got, tc.want) {
				t.Fatalf("list_books(%s) = %v, want %v", tc.name, got, tc.want)
			}
		}

		// Invalid filter/sort values rejected with -32602.
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"list_books", map[string]any{"contributor": strings.Repeat("c", 129)}},
			{"list_books", map[string]any{"dnf_kind": "unspecified"}},
			{"list_books", map[string]any{"abridged_filter": "bogus"}},
			{"list_books", map[string]any{"profile_exclude": []string{"demand:unknown"}}},
			{"list_books", map[string]any{"profile_exclude": 0x0249}},
			{"list_books", map[string]any{"sort": "bogus_sort"}},
			{"save_smart_shelf", map[string]any{"name": "Bad Sort", "sort": "deleted_desc"}},
			{"save_smart_shelf", map[string]any{"name": "Bad Contrib", "contributor": strings.Repeat("c", 129)}},
			{"save_smart_shelf", map[string]any{"name": "Bad DNF", "dnf_kind": "unspecified"}},
			{"save_smart_shelf", map[string]any{"name": "Bad Abridged", "abridged_filter": "bogus"}},
			{"save_smart_shelf", map[string]any{"name": "Bad ProfExc", "profile_exclude": 0x0249}},
		} {
			resp := e.rpc(t, e.aliceRW, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.tool, "arguments": tc.args},
			})
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("%s(%v) resp = %+v, want -32602", tc.tool, tc.args, resp)
			}
		}

		// save_smart_shelf + list_smart_shelves round-trip all new fields + new sort.
		res := e.callTool(t, e.aliceRW, "save_smart_shelf", map[string]any{
			"name":            "Phase 3 Shelf",
			"favorite_only":   true,
			"contributor":     "Jane Narrator",
			"dnf_kind":        "hard",
			"abridged_filter": "abridged",
			"has_notes":       true,
			"has_quote":       true,
			"sort":            "pub_year_desc",
		})
		if res.IsError {
			t.Fatalf("save_smart_shelf: %s", res.Content[0].Text)
		}
		res = e.callTool(t, e.aliceRO, "list_smart_shelves", nil)
		if res.IsError {
			t.Fatalf("list_smart_shelves: %s", res.Content[0].Text)
		}
		var ssOut struct {
			SmartShelves []struct {
				Name           string `json:"name"`
				FavoriteOnly   bool   `json:"favorite_only"`
				Contributor    string `json:"contributor"`
				DNFKind        string `json:"dnf_kind"`
				AbridgedFilter string `json:"abridged_filter"`
				HasNotes       bool   `json:"has_notes"`
				HasQuote       bool   `json:"has_quote"`
				Sort           string `json:"sort"`
			} `json:"smart_shelves"`
		}
		noErr(t, json.Unmarshal(res.StructuredContent, &ssOut))
		if len(ssOut.SmartShelves) != 1 {
			t.Fatalf("smart_shelves count = %d, want 1", len(ssOut.SmartShelves))
		}
		sh := ssOut.SmartShelves[0]
		if sh.Name != "Phase 3 Shelf" || !sh.FavoriteOnly || sh.Contributor != "Jane Narrator" ||
			sh.DNFKind != "hard" || sh.AbridgedFilter != "abridged" || !sh.HasNotes || !sh.HasQuote ||
			sh.Sort != "pub_year_desc" {
			t.Fatalf("smart shelf round-trip mismatch: %+v", sh)
		}
	})
}

func ptrBool(b bool) *bool                   { return &b }
func ptrRating(r model.Rating) *model.Rating { return &r }

func TestPhase4Slice4CShareToolsAndBaseURL(t *testing.T) {
	e := newEnv(t, nil)
	aliceShare, _ := check2(e.svc.CreateAccessToken(e.alice.ID, "alice-share", model.ScopeShare))(t)
	bobShare, _ := check2(e.svc.CreateAccessToken(e.bob.ID, "bob-share", model.ScopeShare))(t)

	// Missing BaseURL must fail with tool error and NO r.Host fallback or persisted link.
	reqBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_share_link","arguments":{"kind":"favorites"}}}`)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(reqBody))
	req.Host = "evil.example.com"
	req.Header.Set("Authorization", "Bearer "+aliceShare)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	assertSecurityHeaders(t, rec)
	if rec.Code != http.StatusOK {
		t.Fatalf("missing BaseURL HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var noBaseResp rpcResp
	noErr(t, json.Unmarshal(rec.Body.Bytes(), &noBaseResp))
	if noBaseResp.Error != nil {
		t.Fatalf("missing BaseURL returned RPC error %+v, want tool error", noBaseResp.Error)
	}
	var noBaseRes callRes
	noErr(t, json.Unmarshal(noBaseResp.Result, &noBaseRes))
	if !noBaseRes.IsError {
		t.Fatalf("missing BaseURL unexpectedly succeeded: %s", noBaseResp.Result)
	}
	if strings.Contains(noBaseResp.ResultString(), "evil.example.com") {
		t.Fatalf("missing BaseURL fell back to r.Host: %s", noBaseResp.Result)
	}
	if links := check(e.svc.ListShareLinks(e.alice.ID))(t); len(links) != 0 {
		t.Fatalf("expected 0 share links when BaseURL unset, got %d", len(links))
	}

	// Invalid BaseURL strings must leave BaseURL cleared.
	for _, bad := range []string{
		"", "   ", "not-a-url", "javascript:alert(1)", "ftp://books.example.com",
		"https://user:pass@books.example.com", "https://books.example.com?x=1", "https://books.example.com#frag",
	} {
		e.srv.SetBaseURL(bad)
		res := e.callTool(t, aliceShare, "create_share_link", map[string]any{"kind": "favorites"})
		if !res.IsError {
			t.Fatalf("SetBaseURL(%q) unexpectedly allowed create_share_link: %s", bad, res.StructuredContent)
		}
	}

	// Valid canonical BaseURL is normalized (lowercase scheme, trimmed trailing slashes).
	e.srv.SetBaseURL("  HTTPS://Books.Example.com/// ")

	// Validation errors -> -32602.
	for _, args := range []map[string]any{
		{"kind": "invalid"},
		{"kind": "wrap_year"},
		{"kind": "wrap_year", "year": 2025, "month": 1},
		{"kind": "wrap_year", "year": -1},
		{"kind": "wrap_year", "year": 10000},
		{"kind": "wrap_month", "year": 2025},
		{"kind": "wrap_month", "year": 2025, "month": 13},
		{"kind": "favorites", "year": 2025},
		{"kind": "favorites", "month": 3},
		{"kind": "favorites", "title": strings.Repeat("a", model.MaxShareTitleBytes+1)},
		{"kind": "favorites", "title": "bad\ntitle"},
		{"kind": "favorites", "expires_at": -5},
	} {
		resp := e.rpc(t, aliceShare, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "create_share_link", "arguments": args},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("create_share_link(%+v) got %+v, want -32602", args, resp)
		}
	}

	// Create wrap_year, wrap_month, and favorites share links.
	exp := e.now.Add(24 * time.Hour).Unix()
	createCases := []struct {
		args      map[string]any
		wantKind  string
		wantYear  float64
		wantMonth float64
		wantTitle string
		wantShow  bool
		wantExp   float64
	}{
		{
			args:      map[string]any{"kind": "wrap_year", "year": 2025, "title": "  My 2025  ", "show_handle": true, "expires_at": exp},
			wantKind:  "wrap_year",
			wantYear:  2025,
			wantTitle: "My 2025",
			wantShow:  true,
			wantExp:   float64(exp),
		},
		{
			args:      map[string]any{"kind": "wrap_month", "year": 2026, "month": 4},
			wantKind:  "wrap_month",
			wantYear:  2026,
			wantMonth: 4,
		},
		{
			args:     map[string]any{"kind": "favorites", "title": "All-time"},
			wantKind: "favorites",
		},
	}
	var ids []uint32
	var rawTokens []string
	for _, tc := range createCases {
		res := e.callTool(t, aliceShare, "create_share_link", tc.args)
		if res.IsError {
			t.Fatalf("create_share_link(%+v) failed: %s", tc.args, res.Content[0].Text)
		}
		var out map[string]any
		noErr(t, json.Unmarshal(res.StructuredContent, &out))
		rawURL, ok := out["url"].(string)
		if !ok || !strings.HasPrefix(rawURL, "https://Books.Example.com/s/") {
			t.Fatalf("unexpected share url %q in %+v", rawURL, out)
		}
		tok := strings.TrimPrefix(rawURL, "https://Books.Example.com/s/")
		if strings.Contains(string(res.StructuredContent), "token_hash") {
			t.Fatalf("create_share_link leaked token_hash: %s", res.StructuredContent)
		}
		if _, hasToken := out["token"]; hasToken {
			t.Fatalf("create_share_link duplicated raw token field: %s", res.StructuredContent)
		}
		if _, hasUserID := out["user_id"]; hasUserID {
			t.Fatalf("create_share_link leaked user_id: %s", res.StructuredContent)
		}
		if got := strings.Count(string(res.StructuredContent), rawURL); got != 1 {
			t.Fatalf("structuredContent contains raw URL %d times, want 1", got)
		}
		if _, ok := e.svc.ResolveShareLink(tok); !ok {
			t.Fatalf("created share token %q failed ResolveShareLink", tok)
		}
		if out["kind"] != tc.wantKind || out["year"] != tc.wantYear || out["month"] != tc.wantMonth {
			t.Fatalf("unexpected create metadata: %+v", out)
		}
		if tc.wantTitle != "" && out["title"] != tc.wantTitle {
			t.Fatalf("title = %v, want %q", out["title"], tc.wantTitle)
		}
		if out["show_handle"] != tc.wantShow || out["expires_at"] != tc.wantExp {
			t.Fatalf("show_handle/expires_at mismatch: %+v", out)
		}
		ids = append(ids, uint32(out["id"].(float64)))
		rawTokens = append(rawTokens, tok)
	}

	// list_share_links is read-only (no LSN bump) and returns exact metadata fields only.
	lsnBefore := e.st.LSN()
	listRes := e.callTool(t, aliceShare, "list_share_links", nil)
	if listRes.IsError {
		t.Fatalf("list_share_links failed: %s", listRes.Content[0].Text)
	}
	if got := e.st.LSN(); got != lsnBefore {
		t.Fatalf("list_share_links bumped LSN: before=%d after=%d", lsnBefore, got)
	}
	rawList := string(listRes.StructuredContent)
	if strings.Contains(rawList, "token_hash") || strings.Contains(rawList, "/s/") {
		t.Fatalf("list_share_links leaked secret/URL: %s", rawList)
	}
	for _, tok := range rawTokens {
		if strings.Contains(rawList, tok) {
			t.Fatalf("list_share_links leaked raw token %q", tok)
		}
	}
	var listOut struct {
		ShareLinks []map[string]any `json:"share_links"`
	}
	noErr(t, json.Unmarshal(listRes.StructuredContent, &listOut))
	if len(listOut.ShareLinks) != 3 {
		t.Fatalf("list_share_links count = %d, want 3", len(listOut.ShareLinks))
	}
	wantKeys := []string{"id", "kind", "year", "month", "title", "show_handle", "created_at", "expires_at", "rev"}
	for _, item := range listOut.ShareLinks {
		if len(item) != len(wantKeys) {
			t.Fatalf("share link metadata keys = %+v, want exact %v", item, wantKeys)
		}
		for _, k := range wantKeys {
			if _, ok := item[k]; !ok {
				t.Fatalf("share link metadata missing key %q: %+v", k, item)
			}
		}
	}

	// Cross-user isolation: Bob sees 0 links and cannot revoke Alice's link.
	bobList := e.callTool(t, bobShare, "list_share_links", nil)
	var bobListOut struct {
		ShareLinks []map[string]any `json:"share_links"`
	}
	noErr(t, json.Unmarshal(bobList.StructuredContent, &bobListOut))
	if len(bobListOut.ShareLinks) != 0 {
		t.Fatalf("Bob saw Alice's share links: %+v", bobListOut.ShareLinks)
	}
	if res := e.callTool(t, bobShare, "revoke_share_link", map[string]any{"id": ids[0]}); !res.IsError {
		t.Fatalf("Bob revoked Alice's share link: %s", res.StructuredContent)
	}

	// revoke_share_link rejects id == 0 with -32602.
	resp := e.rpc(t, aliceShare, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "revoke_share_link", "arguments": map[string]any{"id": 0}},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("revoke_share_link(0) got %+v, want -32602", resp)
	}

	// Revoke Alice's first share link -> minimal ack {ok: true, id}.
	revRes := e.callTool(t, aliceShare, "revoke_share_link", map[string]any{"id": ids[0]})
	if revRes.IsError {
		t.Fatalf("revoke_share_link failed: %s", revRes.Content[0].Text)
	}
	var revOut map[string]any
	noErr(t, json.Unmarshal(revRes.StructuredContent, &revOut))
	if len(revOut) != 2 || revOut["ok"] != true || uint32(revOut["id"].(float64)) != ids[0] {
		t.Fatalf("unexpected revoke ack: %+v", revOut)
	}
	if _, ok := e.svc.ResolveShareLink(rawTokens[0]); ok {
		t.Fatal("revoked share link still resolves")
	}
}

func (r rpcResp) ResultString() string { return string(r.Result) }

func TestBatchMidBatchRevocationAndErasure(t *testing.T) {
	cases := []struct {
		name   string
		action func(e *env, tokID uint32)
	}{
		{
			name: "mid_batch_revocation",
			action: func(e *env, tokID uint32) {
				if err := e.svc.RevokeAccessToken(e.alice.ID, tokID); err != nil {
					t.Errorf("RevokeAccessToken: %v", err)
				}
			},
		},
		{
			name: "mid_batch_erasure",
			action: func(e *env, _ uint32) {
				if err := e.svc.EraseAccount(e.alice.ID); err != nil {
					t.Errorf("EraseAccount: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				e     *env
				tokID uint32
				once  sync.Once
			)
			olHandler := func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/isbn/9780316769488.json" {
					once.Do(func() { tc.action(e, tokID) })
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/isbn/9780316769488.json":
					_, _ = w.Write([]byte(`{"key":"/books/OL999M","title":"Remote Echo","works":[{"key":"/works/OL888W"}],"isbn_13":["9780316769488"],"number_of_pages":210,"publish_date":"2023"}`))
				case "/works/OL888W.json":
					_, _ = w.Write([]byte(`{"key":"/works/OL888W","title":"Remote Echo","authors":[{"author":{"key":"/authors/OL777A"}}],"subjects":["science fiction"]}`))
				case "/authors/OL777A.json":
					_, _ = w.Write([]byte(`{"name":"A. Remote"}`))
				default:
					http.NotFound(w, r)
				}
			}
			e = newEnv(t, olHandler)
			e.srv.SetBaseURL("https://books.example.com")
			allTok, tokMeta := check2(e.svc.CreateAccessToken(e.alice.ID, "all", model.ScopeRead|model.ScopeWrite|model.ScopeShare))(t)
			tokID = tokMeta.ID

			batch := []map[string]any{
				{
					"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "add_book", "arguments": map[string]any{"isbn": "9780316769488"}},
				},
				{
					"jsonrpc": "2.0", "id": 2, "method": "tools/call",
					"params": map[string]any{"name": "create_share_link", "arguments": map[string]any{"kind": "favorites"}},
				},
				{
					"jsonrpc": "2.0", "id": 3, "method": "tools/call",
					"params": map[string]any{"name": "list_share_links", "arguments": map[string]any{}},
				},
				{
					"jsonrpc": "2.0", "id": 4, "method": "tools/call",
					"params": map[string]any{"name": "list_books", "arguments": map[string]any{}},
				},
			}
			body, err := json.Marshal(batch)
			noErr(t, err)
			rec := e.doRaw(t, http.MethodPost, "Bearer "+allTok, body)
			if rec.Code != http.StatusOK {
				t.Fatalf("batch HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var resps []rpcResp
			noErr(t, json.Unmarshal(rec.Body.Bytes(), &resps))
			if len(resps) != 4 {
				t.Fatalf("batch response len = %d, want 4", len(resps))
			}
			for _, idx := range []int{1, 2, 3} {
				if resps[idx].Error == nil || resps[idx].Error.Code != -32001 {
					t.Fatalf("batch call id=%s got %+v, want auth error -32001", resps[idx].ID, resps[idx])
				}
			}
			if tc.name == "mid_batch_revocation" {
				if links := check(e.svc.ListShareLinks(e.alice.ID))(t); len(links) != 0 {
					t.Fatalf("create_share_link executed after mid-batch revocation: %+v", links)
				}
			} else {
				if _, err := e.svc.ListShareLinks(e.alice.ID); err == nil {
					t.Fatal("expected erased user ListShareLinks error")
				}
			}
		})
	}
}

func TestMCPAuthorSortAndSmartShelf(t *testing.T) {
	e := newEnv(t, nil)

	// Verify list_books schema enum advertises author_asc and author_desc.
	listResp := e.rpc(t, e.aliceRO, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	var listOut struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	noErr(t, json.Unmarshal(listResp.Result, &listOut))
	var sortEnum []string
	for _, tl := range listOut.Tools {
		if tl.Name == "list_books" {
			sortEnum = tl.InputSchema.Properties["sort"].Enum
			break
		}
	}
	for _, want := range []string{"author_asc", "author_desc"} {
		found := false
		for _, v := range sortEnum {
			if v == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("list_books sort enum %v missing %q", sortEnum, want)
		}
	}

	wBronteE := check(e.st.PutWork(model.Work{Key: "mcp-as-be", Title: "Wuthering Heights", Authors: []string{"Brontë, Emily"}}))(t)
	wBronteC := check(e.st.PutWork(model.Work{Key: "mcp-as-bc", Title: "Jane Eyre", Authors: []string{"Brontë, Charlotte"}}))(t)
	wDumasZ := check(e.st.PutWork(model.Work{Key: "mcp-as-dz", Title: "The Three Musketeers", Authors: []string{"Alexandre Dumas, père"}}))(t)
	wDumasA := check(e.st.PutWork(model.Work{Key: "mcp-as-da", Title: "The Count of Monte Cristo", Authors: []string{"Dumas, Alexandre"}}))(t)
	wAnon := check(e.st.PutWork(model.Work{Key: "mcp-as-anon", Title: "Beowulf"}))(t)

	for _, wid := range []uint32{wAnon.ID, wDumasZ.ID, wBronteE.ID, wDumasA.ID, wBronteC.ID} {
		check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wid, Status: model.StatusTBR}))(t)
	}

	listIDs := func(sort string) []uint32 {
		t.Helper()
		res := e.callTool(t, e.aliceRO, "list_books", map[string]any{"sort": sort})
		if res.IsError {
			t.Fatalf("list_books(%s): %s", sort, res.Content[0].Text)
		}
		var out struct {
			Books []struct {
				WorkID uint32 `json:"work_id"`
			} `json:"books"`
		}
		noErr(t, json.Unmarshal(res.StructuredContent, &out))
		ids := make([]uint32, len(out.Books))
		for i, b := range out.Books {
			ids[i] = b.WorkID
		}
		return ids
	}

	wantAsc := []uint32{wBronteC.ID, wBronteE.ID, wDumasA.ID, wDumasZ.ID, wAnon.ID}
	if got := listIDs("author_asc"); !slicesEqual(got, wantAsc) {
		t.Fatalf("list_books(author_asc) = %v, want %v", got, wantAsc)
	}
	wantDesc := []uint32{wDumasA.ID, wDumasZ.ID, wBronteE.ID, wBronteC.ID, wAnon.ID}
	if got := listIDs("author_desc"); !slicesEqual(got, wantDesc) {
		t.Fatalf("list_books(author_desc) = %v, want %v", got, wantDesc)
	}

	// save_smart_shelf round-trip for author_asc and author_desc.
	for _, sort := range []string{"author_asc", "author_desc"} {
		res := e.callTool(t, e.aliceRW, "save_smart_shelf", map[string]any{
			"name": "MCP " + sort,
			"sort": sort,
		})
		if res.IsError {
			t.Fatalf("save_smart_shelf(%s): %s", sort, res.Content[0].Text)
		}
	}
	res := e.callTool(t, e.aliceRO, "list_smart_shelves", nil)
	if res.IsError {
		t.Fatalf("list_smart_shelves: %s", res.Content[0].Text)
	}
	var ssOut struct {
		SmartShelves []struct {
			Name string `json:"name"`
			Sort string `json:"sort"`
		} `json:"smart_shelves"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &ssOut))
	if len(ssOut.SmartShelves) != 2 || ssOut.SmartShelves[0].Sort != "author_asc" || ssOut.SmartShelves[1].Sort != "author_desc" {
		t.Fatalf("smart_shelves = %+v", ssOut.SmartShelves)
	}
}

func slicesEqual(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
