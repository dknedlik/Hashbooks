package mcp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestStage4Slice4bMCPForUserAndFormatOverride(t *testing.T) {
	e := newEnv(t, nil)

	// 1. Alice creates a strictly private user-local Work + ReferenceEdition.
	privRes, err := e.svc.CreateUserWorkAndAdd(e.alice.ID, service.CreateUserWorkAndAddInput{
		Title:       "Alice Private Novel",
		Authors:     []string{"Secret Author"},
		Year:        2025,
		PageCount:   340,
		Format:      model.FormatPaperback,
		Description: "Private draft notes.",
		Status:      model.StatusReading,
	})
	if err != nil {
		t.Fatalf("CreateUserWorkAndAdd: %v", err)
	}
	privWorkID := privRes.Work.ID
	privEdID := privRes.Edition.ID

	// 2. Alice also adds global work1 and attaches a private EditionDelta on work1.
	if _, err := e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID:    e.work1.ID,
		EditionID: e.ed1.ID,
		Status:    model.StatusReading,
	}); err != nil {
		t.Fatalf("AddBook alice work1: %v", err)
	}
	aliceDeltaEd, err := e.svc.CreateUserEdition(e.alice.ID, e.work1.ID, service.CreateUserEditionInput{
		Title:        "Alice Private Audio Delta",
		Format:       model.FormatAudiobook,
		AudioSeconds: 36000,
	})
	if err != nil {
		t.Fatalf("CreateUserEdition: %v", err)
	}
	// Switch Alice back to ed1 first so we can exercise MCP change_edition onto aliceDeltaEd.
	if _, err := e.svc.ChangeEdition(e.alice.ID, e.work1.ID, e.ed1.ID); err != nil {
		t.Fatalf("ChangeEdition back to ed1: %v", err)
	}
	// Bob also has global work1 on his shelf.
	if _, err := e.svc.AddBook(e.bob.ID, service.AddBookInput{
		WorkID:    e.work1.ID,
		EditionID: e.ed1.ID,
		Status:    model.StatusTBR,
	}); err != nil {
		t.Fatalf("AddBook bob work1: %v", err)
	}

	// 3. Alice reads her private work via get_book and list_books.
	getPriv := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": privWorkID})
	if getPriv.IsError {
		t.Fatalf("Alice get_book(private) error: %s", getPriv.Content[0].Text)
	}
	var privOut struct {
		Work struct {
			ID          uint32   `json:"id"`
			Title       string   `json:"title"`
			Authors     []string `json:"authors"`
			Description string   `json:"description"`
		} `json:"work"`
		CurrentEdition struct {
			ID     uint32 `json:"id"`
			Format string `json:"format"`
		} `json:"current_edition"`
		UserBook struct {
			WorkID         uint32 `json:"work_id"`
			FormatOverride string `json:"format_override"`
		} `json:"user_book"`
	}
	if err := json.Unmarshal([]byte(getPriv.Content[0].Text), &privOut); err != nil {
		t.Fatalf("unmarshal get_book(private): %v", err)
	}
	if privOut.Work.ID != privWorkID || privOut.Work.Title != "Alice Private Novel" || privOut.CurrentEdition.ID != privEdID {
		t.Fatalf("unexpected get_book(private): %+v", privOut)
	}
	if privOut.UserBook.FormatOverride != "unknown" {
		t.Fatalf("initial format_override = %q, want unknown", privOut.UserBook.FormatOverride)
	}

	// 4. Alice sets and clears format_override via update_book (matching SetUserBookFormatOverride).
	// Read-only token must still be denied on update_book, and MCP headers/POST-only preserved.
	rawRO, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{
			"name":      "update_book",
			"arguments": map[string]any{"work_id": privWorkID, "format_override": "audiobook"},
		},
	})
	roResp := e.doRaw(t, http.MethodPost, "Bearer "+e.aliceRO, rawRO)
	if roResp.Header().Get("Content-Security-Policy") != wantCSP || roResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("MCP headers changed: CSP=%q CC=%q", roResp.Header().Get("Content-Security-Policy"), roResp.Header().Get("Cache-Control"))
	}
	if roResp.Code != http.StatusOK || !strings.Contains(roResp.Body.String(), "scope") {
		t.Fatalf("expected scope denial for aliceRO update_book: code=%d body=%s", roResp.Code, roResp.Body.String())
	}
	if getResp := e.doRaw(t, http.MethodGet, "Bearer "+e.aliceRO, nil); getResp.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp = %d, want 405", getResp.Code)
	}

	setFmt := e.callTool(t, e.aliceRW, "update_book", map[string]any{
		"work_id":         privWorkID,
		"format_override": "audiobook",
		"private_notes":   "Listening on commute",
	})
	if setFmt.IsError {
		t.Fatalf("Alice update_book(format_override=audiobook): %s", setFmt.Content[0].Text)
	}
	var ack map[string]any
	if err := json.Unmarshal([]byte(setFmt.Content[0].Text), &ack); err != nil {
		t.Fatalf("unmarshal update_book ack: %v", err)
	}
	if ack["format_override"] != "audiobook" {
		t.Fatalf("update_book ack format_override = %v, want audiobook", ack["format_override"])
	}

	// Verify get_book and list_books reflect format_override == "audiobook".
	getAfterSet := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": privWorkID})
	if getAfterSet.IsError {
		t.Fatalf("get_book after set format_override: %s", getAfterSet.Content[0].Text)
	}
	if err := json.Unmarshal([]byte(getAfterSet.Content[0].Text), &privOut); err != nil {
		t.Fatalf("unmarshal get_book after set: %v", err)
	}
	if privOut.UserBook.FormatOverride != "audiobook" {
		t.Fatalf("get_book user_book.format_override = %q, want audiobook", privOut.UserBook.FormatOverride)
	}

	listRes := e.callTool(t, e.aliceRO, "list_books", map[string]any{"query": "Alice Private Novel"})
	if listRes.IsError {
		t.Fatalf("list_books: %s", listRes.Content[0].Text)
	}
	var listOut struct {
		Books []struct {
			WorkID         uint32 `json:"work_id"`
			Format         string `json:"format"`
			FormatOverride string `json:"format_override"`
		} `json:"books"`
	}
	if err := json.Unmarshal([]byte(listRes.Content[0].Text), &listOut); err != nil {
		t.Fatalf("unmarshal list_books: %v", err)
	}
	if len(listOut.Books) != 1 || listOut.Books[0].WorkID != privWorkID || listOut.Books[0].Format != "audiobook" || listOut.Books[0].FormatOverride != "audiobook" {
		t.Fatalf("unexpected list_books output: %+v", listOut.Books)
	}

	// Clear format_override with "" -> resets to "unknown" and inherits paperback edition format.
	clearFmt := e.callTool(t, e.aliceRW, "update_book", map[string]any{
		"work_id":         privWorkID,
		"format_override": "",
	})
	if clearFmt.IsError {
		t.Fatalf("clear format_override with empty string: %s", clearFmt.Content[0].Text)
	}
	getAfterClear := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": privWorkID})
	if err := json.Unmarshal([]byte(getAfterClear.Content[0].Text), &privOut); err != nil {
		t.Fatalf("unmarshal get_book after clear: %v", err)
	}
	if privOut.UserBook.FormatOverride != "unknown" {
		t.Fatalf("user_book.format_override after clear = %q, want unknown", privOut.UserBook.FormatOverride)
	}
	// Also test invalid format_override rejected with JSON-RPC invalid params (-32602).
	badFmtResp := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name":      "update_book",
			"arguments": map[string]any{"work_id": privWorkID, "format_override": "vinyl"},
		},
	})
	if badFmtResp.Error == nil || badFmtResp.Error.Code != -32602 {
		t.Fatalf("expected -32602 invalid params for invalid format_override, got %+v", badFmtResp)
	}

	// 5. Alice switches her global work1 onto her private EditionDelta via MCP change_edition,
	//    and rates/reviews her private work via rate_and_review.
	chEd := e.callTool(t, e.aliceRW, "change_edition", map[string]any{
		"work_id":    e.work1.ID,
		"edition_id": aliceDeltaEd.ID,
	})
	if chEd.IsError {
		t.Fatalf("Alice change_edition(private delta): %s", chEd.Content[0].Text)
	}
	aliceGlobal := e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": e.work1.ID})
	if aliceGlobal.IsError || !strings.Contains(aliceGlobal.Content[0].Text, "Alice Private Audio Delta") {
		t.Fatalf("Alice get_book(work1) missing private EditionDelta: %s", aliceGlobal.Content[0].Text)
	}

	rr := e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id":     privWorkID,
		"rating":      "4.5",
		"review_text": "Loved my private book!",
	})
	if rr.IsError {
		t.Fatalf("Alice rate_and_review(private): %s", rr.Content[0].Text)
	}

	// 6. Cross-tenant isolation: Bob gets not-found on Alice's private work and private EditionDelta!
	bobGetPriv := e.callTool(t, e.bobRW, "get_book", map[string]any{"work_id": privWorkID})
	if !bobGetPriv.IsError || strings.Contains(bobGetPriv.Content[0].Text, "Alice Private Novel") {
		t.Fatalf("Bob get_book(Alice private) leaked or succeeded: %+v", bobGetPriv)
	}
	bobAddPriv := e.callTool(t, e.bobRW, "add_book", map[string]any{"work_id": privWorkID})
	if !bobAddPriv.IsError {
		t.Fatalf("Bob add_book(Alice private) unexpectedly succeeded: %+v", bobAddPriv)
	}
	bobUpdPriv := e.callTool(t, e.bobRW, "update_book", map[string]any{"work_id": privWorkID, "format_override": "ebook"})
	if !bobUpdPriv.IsError {
		t.Fatalf("Bob update_book(Alice private) unexpectedly succeeded: %+v", bobUpdPriv)
	}
	bobGetGlobal := e.callTool(t, e.bobRW, "get_book", map[string]any{"work_id": e.work1.ID})
	if bobGetGlobal.IsError {
		t.Fatalf("Bob get_book(global work1): %s", bobGetGlobal.Content[0].Text)
	}
	if strings.Contains(bobGetGlobal.Content[0].Text, "Alice Private Audio Delta") {
		t.Fatal("Bob get_book(work1) leaked Alice's private EditionDelta")
	}
	bobChDelta := e.callTool(t, e.bobRW, "change_edition", map[string]any{
		"work_id":    e.work1.ID,
		"edition_id": aliceDeltaEd.ID,
	})
	if !bobChDelta.IsError {
		t.Fatalf("Bob change_edition(Alice private delta) unexpectedly succeeded: %+v", bobChDelta)
	}
	bobUpdDelta := e.callTool(t, e.bobRW, "update_book", map[string]any{
		"work_id":    e.work1.ID,
		"edition_id": aliceDeltaEd.ID,
	})
	if !bobUpdDelta.IsError {
		t.Fatalf("Bob update_book(Alice private delta) unexpectedly succeeded: %+v", bobUpdDelta)
	}
}
