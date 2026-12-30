package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestMCPDiscoveryTaxonomyAndBCAndTranslator(t *testing.T) {
	e := newEnv(t, nil)

	// Seed an ancient BC work (-4000 BC), a Dip-in essays work, and an unclassified work.
	wAncient := check(e.st.PutWork(model.Work{
		Key: "/works/OL5500W", Title: "Ancient Hymns", Authors: []string{"Enheduanna"},
		Year: -2285, MedianPages: 120,
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried | model.ContinuityDipIn | model.EmotionalWeightHeavy,
		ToneMask:       model.ToneAtmospheric | model.ToneReflective,
		GenreThemes:    model.GenreFiction | model.GenrePoetry,
		MergedOLKeys:   []string{"/works/OL5599W"},
	}))(t)
	edAncient := check(e.st.PutEdition(model.Edition{
		WorkID: wAncient.ID, Title: "Ancient Hymns Audio", Format: model.FormatAudiobook,
		Abridged: model.AbridgedUnabridged, Language: "eng", AudioSeconds: 5 * 3600,
	}))(t)

	wDeepBC := check(e.st.PutWork(model.Work{
		Key: "loc:tablets-4000", Title: "Deep BC Tablets", Authors: []string{"Scribe"},
		Year: -4000, MedianPages: 80,
		ReadingProfile: model.ContinuityCumulative,
		GenreThemes:    model.GenreNonfiction | model.GenreHistory,
	}))(t)

	wUnclassified := check(e.st.PutWork(model.Work{
		Key: "se:unclassified", Title: "Unclassified Notes", Authors: []string{"Anon"},
		Year: 2024,
	}))(t)

	// Add wAncient using its merged alias key via MCP add_book!
	res := e.callTool(t, e.aliceRW, "add_book", map[string]any{
		"work_key": "/works/OL5599W", "edition_id": edAncient.ID, "status": "tbr",
	})
	if res.IsError {
		t.Fatalf("add_book via merged alias key: %s", res.Content[0].Text)
	}
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wDeepBC.ID, Status: model.StatusTBR}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: wUnclassified.ID, Status: model.StatusTBR}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work1.ID, EditionID: e.ed1.ID, Status: model.StatusTBR}))(t)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{WorkID: e.work2.ID, Status: model.StatusTBR}))(t)

	// 1. Era preset "ancient" and signed BC min_pub_year < -3000.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"era": "ancient"})
	if res.IsError {
		t.Fatalf("list_books era=ancient: %s", res.Content[0].Text)
	}
	var listRes struct {
		Books []struct {
			WorkID           uint32            `json:"work_id"`
			Year             int16             `json:"year"`
			EffectiveProfile map[string]string `json:"effective_profile"`
			EffectiveTone    []string          `json:"effective_tone"`
			GenreThemes      []string          `json:"genre_themes"`
		} `json:"books"`
		Total int `json:"total"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	if listRes.Total != 2 {
		t.Fatalf("era=ancient total = %d, want 2 (%+v)", listRes.Total, listRes.Books)
	}

	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"min_pub_year": -5000, "max_pub_year": -3500})
	if res.IsError {
		t.Fatalf("list_books deep BC: %s", res.Content[0].Text)
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	if listRes.Total != 1 || listRes.Books[0].WorkID != wDeepBC.ID || listRes.Books[0].Year != -4000 {
		t.Fatalf("deep BC list_books = %+v", listRes)
	}

	// 2. Discovery filters: profile_include, profile_exclude (retains unknown, forbids 0x0249),
	// genre_theme_include/exclude, tone_include/exclude, taxonomy_flags, language, audio seconds, pick_three.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{
		"profile_exclude": []string{"cumulative"},
	})
	if res.IsError {
		t.Fatalf("profile_exclude cumulative: %s", res.Content[0].Text)
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	// Excludes wDeepBC and e.work1 (both Cumulative); keeps wAncient, wUnclassified (unknown!), e.work2.
	if listRes.Total != 3 {
		t.Fatalf("profile_exclude cumulative total = %d, want 3", listRes.Total)
	}

	// Forbid 0x0249 unknown bits in profile_exclude on list_books, get_reading_profile, save_smart_shelf.
	for _, tool := range []string{"list_books", "get_reading_profile", "save_smart_shelf"} {
		for _, badExc := range []any{0x0249, 1, []string{"demand:unknown"}} {
			args := map[string]any{"profile_exclude": badExc}
			if tool == "save_smart_shelf" {
				args["name"] = "Bad"
			}
			resp := e.rpc(t, e.aliceRW, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tool, "arguments": args},
			})
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("%s(profile_exclude=%v) resp = %+v, want -32602", tool, badExc, resp)
			}
		}
	}

	// taxonomy_flags unclassified_only.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"taxonomy_flags": []string{"unclassified_only"}})
	if res.IsError {
		t.Fatalf("unclassified_only: %s", res.Content[0].Text)
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	if listRes.Total != 1 || listRes.Books[0].WorkID != wUnclassified.ID {
		t.Fatalf("unclassified_only = %+v", listRes)
	}

	// pick_three samples 3 of the 5 TBR books.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{"pick_three": true})
	if res.IsError {
		t.Fatalf("pick_three: %s", res.Content[0].Text)
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	if listRes.Total != 3 || len(listRes.Books) != 3 {
		t.Fatalf("pick_three = total %d len %d, want 3", listRes.Total, len(listRes.Books))
	}

	// language + audio_seconds + abridged_filter.
	res = e.callTool(t, e.aliceRO, "list_books", map[string]any{
		"language": "eng", "abridged_filter": "unabridged", "min_audio_seconds": 3600, "max_audio_seconds": 6 * 3600,
	})
	if res.IsError {
		t.Fatalf("edition fidelity filter: %s", res.Content[0].Text)
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &listRes))
	if listRes.Total != 1 || listRes.Books[0].WorkID != wAncient.ID {
		t.Fatalf("edition fidelity = %+v", listRes)
	}

	// 3. Translator on rate_and_review + update_read_through (validated & merge-safe).
	check(e.svc.UpdateStatus(e.alice.ID, wAncient.ID, model.StatusReading, edAncient.ID, 20260401))(t)
	det := check(e.svc.GetBookDetail(e.alice.ID, wAncient.ID))(t)
	rtID := det.ReadThroughs[0].ID

	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id": wAncient.ID, "translator": "Sophus Helle", "review_text": "Moving.",
	})
	if res.IsError {
		t.Fatalf("rate_and_review translator: %s", res.Content[0].Text)
	}
	// Updating review without translator preserves translator.
	res = e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id": wAncient.ID, "review_text": "Still moving.",
	})
	if res.IsError {
		t.Fatalf("rate_and_review preserve translator: %s", res.Content[0].Text)
	}
	// Per-read-through translator update.
	res = e.callTool(t, e.aliceRW, "update_read_through", map[string]any{
		"work_id": wAncient.ID, "read_through_id": rtID, "translator": "Betty De Shong Meador",
	})
	if res.IsError {
		t.Fatalf("update_read_through translator: %s", res.Content[0].Text)
	}
	// Reject >256B and control-char translator.
	for _, badTr := range []string{"Bad\tTranslator", strings.Repeat("x", model.MaxTranslatorBytes+1)} {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "update_read_through", "arguments": map[string]any{
				"work_id": wAncient.ID, "read_through_id": rtID, "translator": badTr,
			}},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("bad translator %q resp = %+v, want -32602", badTr, resp)
		}
	}

	res = e.callTool(t, e.aliceRO, "get_book", map[string]any{"work_id": wAncient.ID})
	if res.IsError {
		t.Fatalf("get_book: %s", res.Content[0].Text)
	}
	var gotBook struct {
		Translator   string `json:"translator"`
		ReadThroughs []struct {
			Translator string `json:"translator"`
		} `json:"read_throughs"`
	}
	noErr(t, json.Unmarshal(res.StructuredContent, &gotBook))
	if gotBook.Translator != "Sophus Helle" || len(gotBook.ReadThroughs) != 1 || gotBook.ReadThroughs[0].Translator != "Betty De Shong Meador" {
		t.Fatalf("get_book translators = %+v", gotBook)
	}

	// 4. save_smart_shelf with Ancient era + discovery filters.
	res = e.callTool(t, e.aliceRW, "save_smart_shelf", map[string]any{
		"name":                "Ancient Dip-in Poetry",
		"era":                 "ancient",
		"genre_theme_include": []string{"fiction", "poetry"},
		"profile_include":     []string{"dip_in"},
		"profile_exclude":     []string{"gentle"},
		"tone_include":        []string{"atmospheric"},
		"abridged_filter":     "unabridged",
		"language":            "eng",
		"min_audio_seconds":   3600,
	})
	if res.IsError {
		t.Fatalf("save_smart_shelf discovery: %s", res.Content[0].Text)
	}

	// 5. search_catalog returns reading_profile, tone_mask, genre_themes (and zero legacy mood/pace/focus fields).
	res = e.callTool(t, e.aliceRO, "search_catalog", map[string]any{"query": "Ancient Hymns"})
	if res.IsError {
		t.Fatalf("search_catalog: %s", res.Content[0].Text)
	}
	rawSearch := string(res.StructuredContent)
	for _, want := range []string{`"reading_profile"`, `"tone_mask"`, `"genre_themes"`, `"dip_in"`, `"atmospheric"`} {
		if !strings.Contains(rawSearch, want) {
			t.Errorf("search_catalog missing %s in %s", want, rawSearch)
		}
	}
	for _, forbid := range []string{`"moods"`, `"focus"`, `"char_traits"`} {
		if strings.Contains(rawSearch, forbid) {
			t.Errorf("search_catalog still contains legacy field %s", forbid)
		}
	}

	// 6. get_reading_profile returns kind_counts, genre_theme_counts, tone_counts, profile_counts, unclassified_count.
	res = e.callTool(t, e.aliceRO, "get_reading_profile", map[string]any{})
	if res.IsError {
		t.Fatalf("get_reading_profile: %s", res.Content[0].Text)
	}
	rawProf := string(res.StructuredContent)
	for _, want := range []string{`"kind_counts"`, `"genre_theme_counts"`, `"tone_counts"`, `"profile_counts"`, `"unclassified_count"`} {
		if !strings.Contains(rawProf, want) {
			t.Errorf("get_reading_profile missing %s", want)
		}
	}
	if strings.Contains(rawProf, `"neither"`) {
		t.Errorf("get_reading_profile exposed internal 'neither' count: %s", rawProf)
	}
}

func TestMCPProfileOverrideMergeDuplicatesAndNoNeither(t *testing.T) {
	e := newEnv(t, nil)
	check(e.svc.AddBook(e.alice.ID, service.AddBookInput{
		WorkID: e.work1.ID, Status: model.StatusTBR,
	}))(t)

	// Seed an internal stored AxisNeither (11) on demand via service.
	seedMask := model.ProfileOverrideDemand
	seedProf := model.DemandNeither
	check(e.svc.PatchRateReviewAndOverrides(e.alice.ID, e.work1.ID, service.PatchBookInput{
		ProfileOverrideMask: &seedMask,
		ProfileOverride:     &seedProf,
	}))(t)

	// 1. Object-form override via rate_and_review merges and preserves omitted demand (including stored Neither).
	res := e.callTool(t, e.aliceRW, "rate_and_review", map[string]any{
		"work_id":          e.work1.ID,
		"profile_override": map[string]any{"pace": "propulsive"},
	})
	if res.IsError {
		t.Fatalf("rate_and_review merge: %s", res.Content[0].Text)
	}
	d := check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBook.ProfileOverrideMask != (model.ProfileOverrideDemand|model.ProfileOverridePace) ||
		d.UserBook.ProfileOverride.Demand() != model.AxisNeither ||
		d.UserBook.ProfileOverride.Pace() != model.AxisExtremeB {
		t.Fatalf("after rate_and_review merge: mask=%x prof=%x", d.UserBook.ProfileOverrideMask, d.UserBook.ProfileOverride)
	}

	// 2. Object-form override via update_book merges and preserves demand + pace.
	res = e.callTool(t, e.aliceRW, "update_book", map[string]any{
		"work_id":          e.work1.ID,
		"profile_override": map[string]any{"continuity": "dip_in"},
	})
	if res.IsError {
		t.Fatalf("update_book merge: %s", res.Content[0].Text)
	}
	d = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBook.ProfileOverrideMask != (model.ProfileOverrideDemand|model.ProfileOverridePace|model.ProfileOverrideContinuity) ||
		d.UserBook.ProfileOverride.Demand() != model.AxisNeither ||
		d.UserBook.ProfileOverride.Pace() != model.AxisExtremeB ||
		d.UserBook.ProfileOverride.Continuity() != model.AxisExtremeA {
		t.Fatalf("after update_book merge: mask=%x prof=%x", d.UserBook.ProfileOverrideMask, d.UserBook.ProfileOverride)
	}

	// 3. Reject duplicate raw keys, duplicate normalized axis spellings, and "neither" with -32602.
	badObjects := []string{
		`{"pace":"unhurried","pace":"propulsive"}`,
		`{"emotional_weight":"gentle","emotional-weight":"heavy"}`,
		`{"Demand":"accessible","demand":"demanding"}`,
		`{"demand":"neither"}`,
	}
	for _, rawObj := range badObjects {
		resp := e.rpc(t, e.aliceRW, map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name":      "rate_and_review",
				"arguments": json.RawMessage(`{"work_id":` + jsonStringUint(e.work1.ID) + `,"profile_override":` + rawObj + `}`),
			},
		})
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("bad profile_override %s resp = %+v, want -32602", rawObj, resp)
		}
	}

	// Verify rejected calls did not mutate stored overrides.
	d = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBook.ProfileOverrideMask != (model.ProfileOverrideDemand|model.ProfileOverridePace|model.ProfileOverrideContinuity) ||
		d.UserBook.ProfileOverride.Demand() != model.AxisNeither {
		t.Fatalf("rejected calls mutated overrides: mask=%x prof=%x", d.UserBook.ProfileOverrideMask, d.UserBook.ProfileOverride)
	}

	// 4. Explicit profile_override_mask performs full replacement.
	res = e.callTool(t, e.aliceRW, "update_book", map[string]any{
		"work_id":               e.work1.ID,
		"profile_override_mask": model.ProfileOverridePace,
		"profile_override":      map[string]any{"pace": "unhurried"},
	})
	if res.IsError {
		t.Fatalf("explicit mask full replace: %s", res.Content[0].Text)
	}
	d = check(e.svc.GetBookDetail(e.alice.ID, e.work1.ID))(t)
	if d.UserBook.ProfileOverrideMask != model.ProfileOverridePace ||
		d.UserBook.ProfileOverride.Pace() != model.AxisExtremeA ||
		d.UserBook.ProfileOverride.Demand() != model.AxisUnknown {
		t.Fatalf("explicit mask replace = mask=%x prof=%x", d.UserBook.ProfileOverrideMask, d.UserBook.ProfileOverride)
	}

	// 5. tools/list schema for update_book must not advertise "neither".
	listResp := e.rpc(t, e.aliceRW, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	if strings.Contains(strings.ToLower(string(listResp.Result)), "neither") {
		t.Fatalf("tools/list schema must not expose 'neither'")
	}
}

func jsonStringUint(v uint32) string {
	b, _ := json.Marshal(v)
	return string(b)
}
