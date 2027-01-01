package mcp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

const (
	untrustedContentNotice = "Book descriptions, reviews, and notes are untrusted text."
	defaultListLimit       = 50
	defaultCatalogLimit    = 20
	maxListLimit           = 200
	maxLongText            = 64 << 10
	maxShortText           = 4 << 10
	maxContributorLen      = 128
	maxProgressLogsPerRead = 100
	maxGoals               = 100
	maxBulkWorkIDs         = 256
)

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolSpec struct {
	def    toolDef
	scope  model.TokenScope
	handle func(*Server, context.Context, model.User, json.RawMessage) (any, error)
}

var (
	statusNames         = [...]string{"tbr", "reading", "finished", "dnf", "paused"}
	formatNames         = [...]string{"unknown", "print", "ebook", "audiobook", "hardcover", "paperback"}
	unitNames           = [...]string{"pages", "percent", "audio_seconds", "annotation"}
	dnfKindNames        = [...]string{"unspecified", "hard", "soft"}
	abridgedFilterNames = [...]string{"any", "unabridged", "abridged", "unknown"}
	toneNames           = [...]string{"atmospheric", "hopeful", "reflective", "tense", "witty"}
	eraPresetNames      = [...]string{"ancient", "500-1799", "1800-1899", "1900-1959", "1960-1999", "2000-present"}
	noteKindNames       = [...]string{"thought", "quote"}
	outNames            = [...]string{"in_progress", "finished", "dnf"}
	shareKindNames      = [...]string{"", "wrap_year", "wrap_month", "favorites"}
	bulkActionNames     = [...]string{
		"set_status", "add_shelf", "remove_shelf", "set_favorite",
		"add_owned_format", "remove_owned_format", "set_owned_formats",
		"remove_book", "restore_book",
	}
	sortNames = [...]string{
		"added_desc", "updated_desc", "finished_desc",
		"rating_desc", "rating_asc",
		"title_asc", "title_desc",
		"author_asc", "author_desc",
		"pages_asc", "pages_desc",
		"pub_year_asc", "pub_year_desc",
		"deleted_desc", "favorite_rank_asc",
	}
	ownedNames = [...]struct {
		name string
		bit  model.OwnedFormats
	}{
		{"print", model.OwnPrint}, {"hardcover", model.OwnHardcover},
		{"paperback", model.OwnPaperback}, {"ebook", model.OwnEbook}, {"audiobook", model.OwnAudiobook},
	}
)

var tools = []toolSpec{
	{def("get_reading_profile", "Return reading stats, shelves, and safe user summary.", map[string]any{
		"year":                pInt("Calendar year (1-9999)."),
		"format":              pEnum(formatNames[1:]),
		"genre_theme_include": pArr("string", "27-bit taxonomy names/slugs to include (OR within Kind/Genre/Subject/Form, AND across groups)."),
		"genre_theme_exclude": pArr("string", "27-bit taxonomy names/slugs to exclude (retains unknown)."),
		"profile_include":     pAny("Reading profile filter poles (array of pole/<axis>:unknown strings or 12-bit mask 0..0x0fff)."),
		"profile_exclude":     pAny("Reading profile poles to exclude (array of pole strings or 12-bit mask; unknown bits 0x0249 are forbidden)."),
		"tone_include":        pArr("string", "Tones to include (OR): atmospheric, hopeful, reflective, tense, witty."),
		"tone_exclude":        pArr("string", "Tones to exclude (retains unknown)."),
		"taxonomy_flags":      pAny("Taxonomy flags bitmask (0..15) or array of flags: unclassified_only, unknown_tone, unknown_genre, unknown_kind."),
		"shelf_slot":          pInt("Shelf slot (0-63)."),
	}), model.ScopeRead, (*Server).handleGetReadingProfile},
	{def("list_books", "List and filter books in the authenticated user's library.", map[string]any{
		"status":              pEnum(statusNames[:]),
		"shelf_slot":          pInt("Shelf slot (0-63)."),
		"format":              pEnum(formatNames[1:]),
		"year_finished":       pInt("Year finished (1-9999)."),
		"genre_theme_include": pArr("string", "27-bit taxonomy names/slugs to include (OR within group, AND across groups)."),
		"genre_theme_exclude": pArr("string", "27-bit taxonomy names/slugs to exclude (retains unknown)."),
		"profile_include":     pAny("Reading profile filter poles (array of pole/<axis>:unknown strings or 12-bit mask 0..0x0fff)."),
		"profile_exclude":     pAny("Reading profile poles to exclude (array of pole strings or 12-bit mask; unknown bits 0x0249 are forbidden)."),
		"tone_include":        pArr("string", "Tones to include (OR): atmospheric, hopeful, reflective, tense, witty."),
		"tone_exclude":        pArr("string", "Tones to exclude (retains unknown)."),
		"taxonomy_flags":      pAny("Taxonomy flags bitmask (0..15) or array of flags: unclassified_only, unknown_tone, unknown_genre, unknown_kind."),
		"min_rating":          pAny("Minimum rating (0.25-5.00 or 'unrated')."),
		"max_rating":          pAny("Maximum rating."),
		"owned_only":          pBool("Only books with an owned format."),
		"favorite_only":       pBool("Only favorited books."),
		"removed_only":        pBool("Only soft-deleted books (trash)."),
		"min_pages":           pInt("Minimum page count."),
		"max_pages":           pInt("Maximum page count."),
		"min_pub_year":        pInt("Minimum original publication year (signed int16 BC/AD: -32768..9999; 0=unknown excluded when bounded). Era presets: ancient (-32768..499), 500-1799, 1800-1899, 1900-1959, 1960-1999, 2000-present."),
		"max_pub_year":        pInt("Maximum original publication year (signed int16 BC/AD: -32768..9999; 0=unknown excluded when bounded). Era presets: ancient (-32768..499), 500-1799, 1800-1899, 1900-1959, 1960-1999, 2000-present."),
		"era":                 pEnum(eraPresetNames[:]),
		"author":              pStr("Author substring filter."),
		"series":              pStr("Series name substring filter."),
		"contributor":         pStr("Edition contributor substring filter (max 128 bytes)."),
		"dnf_kind":            pEnum(dnfKindNames[1:]),
		"abridged_filter":     pEnum(abridgedFilterNames[:]),
		"language":            pStr("Selected edition language code filter (case-insensitive, max 32 bytes)."),
		"min_audio_seconds":   pInt("Minimum selected-edition audio duration in seconds."),
		"max_audio_seconds":   pInt("Maximum selected-edition audio duration in seconds."),
		"has_notes":           pBool("Only books with at least one reading note or quote."),
		"has_quote":           pBool("Only books with at least one quote note."),
		"pick_three":          pBool("Sample up to 3 matching TBR books without replacement before pagination."),
		"query":               pStr("Search title, edition, authors."),
		"sort":                pEnum(sortNames[:]),
		"limit":               pInt("Max results."),
		"offset":              pInt("Result offset."),
	}), model.ScopeRead, (*Server).handleListBooks},
	{def("get_book", "Return book details, reading history, progress logs, and similar works.", map[string]any{
		"work_id": pInt("Catalog work ID."),
	}, "work_id"), model.ScopeRead, (*Server).handleGetBook},
	{def("get_journal", "Return reading journal index (year=0) or annual/monthly wrap.", map[string]any{
		"year":  pInt("Calendar year (1-9999, or 0 for index)."),
		"month": pInt("Month (1-12, or 0 for annual wrap)."),
	}), model.ScopeRead, (*Server).handleGetJournal},
	{def("search_catalog", "Search local L1 and L2 catalog without contacting remote Open Library HTTP.", map[string]any{
		"query": pStr("Search query or ISBN."),
		"limit": pInt("Max results (capped at 200)."),
	}, "query"), model.ScopeRead, (*Server).handleSearchCatalog},
	{def("list_smart_shelves", "List the authenticated user's saved smart shelves.", map[string]any{}), model.ScopeRead, (*Server).handleListSmartShelves},
	{def("list_notes", "List decoupled reading notes and quotes across live library books.", map[string]any{
		"work_id": pInt("Filter by catalog work ID."),
		"kind":    pEnum(noteKindNames[:]),
		"query":   pStr("Search note text, location, book title, or author."),
		"limit":   pInt("Max results (capped at 200)."),
		"offset":  pInt("Result offset."),
	}), model.ScopeRead, (*Server).handleListNotes},
	{def("add_book", "Add a local work or materialize an Open Library book.", map[string]any{
		"work_id": pInt("Catalog work ID."), "work_key": pStr("Canonical or merged work key (Open Library, loc:, or se:)."),
		"edition_key": pStr("Open Library edition key."), "isbn": pStr("ISBN-10 or ISBN-13."),
		"edition_id": pInt("Edition ID."), "status": pEnum(statusNames[:]),
		"shelves": pAny("Shelf slots array (0-63) or uint64 bitmask."), "owned_formats": pArr("string", "Owned formats."),
		"started_date": pStr("Start date (YYYY-MM-DD)."),
	}), model.ScopeWrite, (*Server).handleAddBook},
	{def("update_book", "Non-destructively update selected fields on an existing library book.", map[string]any{
		"work_id": pInt("Catalog work ID."), "status": pEnum(statusNames[:]), "edition_id": pInt("Edition ID."),
		"format_override": pStr("Personal format override (print, ebook, audiobook, hardcover, paperback; pass '' or 'unknown' to clear and inherit edition format)."),
		"shelves_mask":    pInt("Shelf bitmask."), "shelf_slots": pArr("integer", "Shelf slots (0-63)."),
		"owned_formats": pArr("string", "Owned formats."),
		"started_date":  pStr("Start date (YYYY-MM-DD)."), "ended_date": pStr("End date (YYYY-MM-DD)."),
		"dnf_kind":    pEnum(dnfKindNames[:]),
		"dnf_percent": pInt("DNF percent (0-100)."), "dnf_pages": pInt("DNF pages."), "dnf_reason": pStr("DNF reason."),
		"read_translator": pStr("Private translator note for the active read-through (max 256 bytes, no control chars; omit to preserve)."),
		"read_rating":     pAny("Per-read rating (0.25-5.00 or 'unrated')."), "reflection": pStr("Per-read reflection."),
		"rating": pAny("Rating (0.25-5.00 or 'unrated')."), "review_text": pStr("Review text."),
		"review_has_spoilers": pBool("Spoiler flag."), "private_notes": pStr("Private notes."),
		"content_warning_note": pStr("Content warning note."),
		"translator":           pStr("Private book-level translator note (max 256 bytes, no control chars; omit to preserve)."),
		"favorite":             pBool("Favorite flag."), "favorite_rank": pInt("Pinned favorite rank (0-5)."),
		"profile_override_mask": pInt("4-bit per-axis ReadingProfile override mask (0..15: 1=demand, 2=pace, 4=continuity, 8=emotional_weight). Pass explicitly for full replacement; omit with object-form profile_override to merge only the specified axes."),
		"profile_override":      pAny("ReadingProfile override byte (0..255) or object mapping axes to values (accessible/demanding, unhurried/propulsive, dip_in/cumulative, gentle/heavy, unknown)."),
		"tone_overridden":       pBool("Whether personal tone override is active."),
		"tone_override":         pAny("Personal tone override (array of at most 2 tone names, or 5-bit mask with <=2 bits)."),
		"clear_tone_override":   pBool("Reset personal tone override to inherit catalog tones."),
	}, "work_id"), model.ScopeWrite, (*Server).handleUpdateBook},
	{def("remove_book", "Soft-delete a book from the user's library (optionally wiping user-authored text).", map[string]any{
		"work_id":   pInt("Catalog work ID."),
		"wipe_text": pBool("Also wipe reviews, private notes, translator notes, reflections, DNF reasons, and reading notes."),
	}, "work_id"), model.ScopeWrite, (*Server).handleRemoveBook},
	{def("restore_book", "Restore a soft-deleted book to the user's library.", map[string]any{
		"work_id": pInt("Catalog work ID."),
	}, "work_id"), model.ScopeWrite, (*Server).handleRestoreBook},
	{def("bulk_edit_books", "Apply one mutation action to a batch of library books inside a single atomic WAL batch (max 256 sub-ops / 16 MiB).", map[string]any{
		"work_ids":      pArr("integer", "Non-empty list of catalog work IDs."),
		"action":        pEnum(bulkActionNames[:]),
		"status":        pEnum(statusNames[:]),
		"dnf_kind":      pEnum(dnfKindNames[:]),
		"shelf_slot":    pInt("Shelf slot (0-63)."),
		"favorite":      pBool("Favorite flag."),
		"owned_formats": pArr("string", "Owned formats."),
	}, "work_ids", "action"), model.ScopeWrite, (*Server).handleBulkEditBooks},
	{def("start_reread", "Start a new in-progress read-through for a book in the user's library.", map[string]any{
		"work_id": pInt("Catalog work ID."), "edition_id": pInt("Edition ID."),
		"started_date": pStr("Start date (YYYY-MM-DD)."),
	}, "work_id"), model.ScopeWrite, (*Server).handleStartReread},
	{def("change_edition", "Switch the selected edition for a book in the user's library.", map[string]any{
		"work_id": pInt("Catalog work ID."), "edition_id": pInt("Edition ID."),
	}, "work_id", "edition_id"), model.ScopeWrite, (*Server).handleChangeEdition},
	{def("log_progress", "Append a progress entry for a book in the user's library.", map[string]any{
		"work_id": pInt("Catalog work ID."), "unit": pEnum(unitNames[:3]), "value": pInt("Progress value."),
		"note": pStr("Optional note."), "edition_id": pInt("Edition ID."), "logged_at": pInt("Unix timestamp."),
	}, "work_id", "unit", "value"), model.ScopeWrite, (*Server).handleLogProgress},
	{def("add_note", "Attach a decoupled thought or quote note without changing reading status or progress analytics.", map[string]any{
		"work_id":         pInt("Catalog work ID."),
		"text":            pStr("Note or quote text (max 4 KiB)."),
		"kind":            pEnum(noteKindNames[:]),
		"location":        pStr("Optional free-form location (max 128 bytes)."),
		"page":            pInt("Optional page anchor."),
		"percent":         pInt("Optional percent anchor (0-100)."),
		"audio_seconds":   pInt("Optional audiobook seconds anchor."),
		"anchor_unit":     pEnum(unitNames[:3]),
		"anchor_value":    pInt("Optional anchor value paired with anchor_unit."),
		"read_through_id": pInt("Optional read-through ID."),
		"logged_at":       pInt("Optional Unix timestamp."),
	}, "work_id", "text"), model.ScopeWrite, (*Server).handleAddNote},
	{def("update_read_through", "Update selected fields on a single owned read-through.", map[string]any{
		"work_id":         pInt("Catalog work ID."),
		"read_through_id": pInt("Read-through ID."),
		"edition_id":      pInt("Edition ID."),
		"dnf_kind":        pEnum(dnfKindNames[:]),
		"dnf_percent":     pInt("DNF percent (0-100)."),
		"dnf_pages":       pInt("DNF pages."),
		"dnf_reason":      pStr("DNF reason."),
		"translator":      pStr("Private per-read translator note (max 256 bytes, no control chars; omit to preserve)."),
		"rating":          pAny("Per-read rating (0.25-5.00 or 'unrated')."),
		"reflection":      pStr("Per-read reflection."),
		"started_date":    pStr("Start date (YYYY-MM-DD or '' to clear)."),
		"ended_date":      pStr("End date (YYYY-MM-DD or '' to clear)."),
	}, "work_id", "read_through_id"), model.ScopeWrite, (*Server).handleUpdateReadThrough},
	{def("finish_book", "Mark a book as finished with optional dates, rating, and review.", map[string]any{
		"work_id": pInt("Catalog work ID."), "edition_id": pInt("Edition ID."),
		"started_date": pStr("Start date (YYYY-MM-DD)."), "ended_date": pStr("Finish date (YYYY-MM-DD)."),
		"rating":      pAny("Rating (0.25-5.00)."),
		"read_rating": pAny("Per-read rating (0.25-5.00 or 'unrated')."), "reflection": pStr("Per-read reflection."),
		"review_text": pStr("Review text."), "review_has_spoilers": pBool("Spoiler flag."),
	}, "work_id"), model.ScopeWrite, (*Server).handleFinishBook},
	{def("mark_dnf", "Mark a book as did-not-finish with optional progress and reason.", map[string]any{
		"work_id": pInt("Catalog work ID."), "edition_id": pInt("Edition ID."),
		"ended_date": pStr("DNF date (YYYY-MM-DD)."), "dnf_kind": pEnum(dnfKindNames[1:]),
		"dnf_percent": pInt("Percent read (0-100)."),
		"dnf_pages":   pInt("Pages read."), "dnf_reason": pStr("Reason for stopping."),
		"read_rating": pAny("Per-read rating (0.25-5.00 or 'unrated')."), "reflection": pStr("Per-read reflection."),
	}, "work_id"), model.ScopeWrite, (*Server).handleMarkDNF},
	{def("rate_and_review", "Update rating, review, notes, translator note, and personal reading-profile/tone overrides.", map[string]any{
		"work_id": pInt("Catalog work ID."), "rating": pAny("Rating (0.25-5.00 or 'unrated')."),
		"review_text": pStr("Review text."), "review_has_spoilers": pBool("Spoiler flag."),
		"private_notes": pStr("Private notes."), "content_warning_note": pStr("Content warning note."),
		"translator": pStr("Private book-level translator note (max 256 bytes, no control chars; omit to preserve)."),
		"favorite":   pBool("Favorite flag."), "favorite_rank": pInt("Pinned favorite rank (0-5)."),
		"profile_override_mask": pInt("4-bit per-axis ReadingProfile override mask (0..15)."),
		"profile_override":      pAny("ReadingProfile override byte (0..255) or object mapping axes to values."),
		"tone_overridden":       pBool("Whether personal tone override is active."),
		"tone_override":         pAny("Personal tone override (array of at most 2 tone names, or 5-bit mask with <=2 bits)."),
		"clear_tone_override":   pBool("Reset personal tone override to inherit catalog tones."),
	}, "work_id"), model.ScopeWrite, (*Server).handleRateAndReview},
	{def("manage_shelves", "Create, rename, or delete shelves, or set book shelf membership.", map[string]any{
		"action": pEnum([]string{"create", "rename", "delete", "set_book_shelves"}),
		"name":   pStr("Shelf name."), "slot": pInt("Shelf slot (0-63)."), "work_id": pInt("Catalog work ID."),
		"shelves_mask": pInt("Shelf bitmask."), "shelf_slots": pArr("integer", "Shelf slots (0-63)."),
	}, "action"), model.ScopeWrite, (*Server).handleManageShelves},
	{def("save_smart_shelf", "Create or update a saved smart shelf filter.", map[string]any{
		"id":                  pInt("Smart shelf ID to update (0 or omit to create)."),
		"name":                pStr("Smart shelf name (1-64 chars)."),
		"status":              pStr("Book status filter or '' for any."),
		"shelf_slot":          pInt("Manual shelf slot (0-63, or -1 for any)."),
		"format":              pStr("Format filter or '' for any."),
		"year_finished":       pInt("Year finished (1-9999, or 0 for any)."),
		"genre_theme_include": pArr("string", "27-bit taxonomy names/slugs to include."),
		"genre_theme_exclude": pArr("string", "27-bit taxonomy names/slugs to exclude (retains unknown)."),
		"profile_include":     pAny("Reading profile filter poles (array of strings or 12-bit mask 0..0x0fff)."),
		"profile_exclude":     pAny("Reading profile poles to exclude (array of pole strings or 12-bit mask; unknown bits 0x0249 are forbidden)."),
		"tone_include":        pArr("string", "Tones to include (OR): atmospheric, hopeful, reflective, tense, witty."),
		"tone_exclude":        pArr("string", "Tones to exclude (retains unknown)."),
		"taxonomy_flags":      pAny("Taxonomy flags bitmask (0..15) or array of flags."),
		"min_rating":          pAny("Minimum rating (0.25-5.00 or 'unrated')."),
		"max_rating":          pAny("Maximum rating."),
		"owned_only":          pBool("Only books with an owned format."),
		"favorite_only":       pBool("Only favorited books."),
		"min_pages":           pInt("Minimum page count."),
		"max_pages":           pInt("Maximum page count."),
		"min_pub_year":        pInt("Minimum original publication year (signed int16 BC/AD: -32768..9999; 0=unknown excluded when bounded). Era presets: ancient (-32768..499), 500-1799, 1800-1899, 1900-1959, 1960-1999, 2000-present."),
		"max_pub_year":        pInt("Maximum original publication year (signed int16 BC/AD: -32768..9999; 0=unknown excluded when bounded). Era presets: ancient (-32768..499), 500-1799, 1800-1899, 1900-1959, 1960-1999, 2000-present."),
		"era":                 pEnum(eraPresetNames[:]),
		"author":              pStr("Author substring filter."),
		"series":              pStr("Series name substring filter."),
		"contributor":         pStr("Edition contributor substring filter (max 128 bytes)."),
		"dnf_kind":            pStr("DNF kind filter ('hard', 'soft', or '' for any)."),
		"abridged_filter":     pStr("Abridged filter ('any', 'unabridged', 'abridged', 'unknown', or '' for any)."),
		"language":            pStr("Selected edition language code filter (max 32 bytes)."),
		"min_audio_seconds":   pInt("Minimum selected-edition audio duration in seconds."),
		"max_audio_seconds":   pInt("Maximum selected-edition audio duration in seconds."),
		"has_notes":           pBool("Only books with at least one reading note or quote."),
		"has_quote":           pBool("Only books with at least one quote note."),
		"query":               pStr("Search query filter."),
		"sort":                pStr("Sort order (same values as list_books including 'author_asc'/'author_desc', or '' for default; disallows 'deleted_desc')."),
	}, "name"), model.ScopeWrite, (*Server).handleSaveSmartShelf},
	{def("delete_smart_shelf", "Delete a saved smart shelf by ID.", map[string]any{
		"id": pInt("Smart shelf ID."),
	}, "id"), model.ScopeWrite, (*Server).handleDeleteSmartShelf},
	{def("update_goals", "Replace the authenticated user's yearly reading goals.", map[string]any{
		"goals": map[string]any{
			"type":        "array",
			"description": "Yearly reading goals.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"year":          pInt("Calendar year (1-9999)."),
					"books":         pInt("Target book count."),
					"pages":         pInt("Target page count."),
					"audio_minutes": pInt("Target audio minutes."),
				},
				"required": []string{"year"},
			},
		},
	}, "goals"), model.ScopeWrite, (*Server).handleUpdateGoals},
	{def("list_share_links", "List active public share link metadata (omitting token hashes and URLs).", map[string]any{}), model.ScopeShare, (*Server).handleListShareLinks},
	{def("create_share_link", "Create an opt-in public share link and return its one-time URL.", map[string]any{
		"kind":        pEnum(shareKindNames[1:]),
		"year":        pInt("Calendar year (1-9999; required for wrap_year and wrap_month)."),
		"month":       pInt("Calendar month (1-12; required for wrap_month)."),
		"title":       pStr("Optional title (max 80 bytes)."),
		"show_handle": pBool("Optionally display the owner's handle on the shared page."),
		"expires_at":  pInt("Optional future Unix timestamp for expiration (0 for no expiry)."),
	}, "kind"), model.ScopeShare, (*Server).handleCreateShareLink},
	{def("revoke_share_link", "Revoke a single share link by ID.", map[string]any{
		"id": pInt("Share link ID (must be greater than 0)."),
	}, "id"), model.ScopeShare, (*Server).handleRevokeShareLink},
}

var toolSchemas = func() []toolDef {
	out := make([]toolDef, len(tools))
	for i, t := range tools {
		out[i] = t.def
	}
	return out
}()

func toolByName(name string) (toolSpec, bool) {
	for _, t := range tools {
		if t.def.Name == name {
			return t, true
		}
	}
	return toolSpec{}, false
}

func def(name, desc string, props map[string]any, req ...string) toolDef {
	s := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		s["required"] = req
	}
	return toolDef{name, desc, s}
}

func pInt(desc string) map[string]any    { return map[string]any{"type": "integer", "description": desc} }
func pStr(desc string) map[string]any    { return map[string]any{"type": "string", "description": desc} }
func pBool(desc string) map[string]any   { return map[string]any{"type": "boolean", "description": desc} }
func pAny(desc string) map[string]any    { return map[string]any{"description": desc} }
func pEnum(vals []string) map[string]any { return map[string]any{"type": "string", "enum": vals} }
func pArr(typ, desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": typ}, "description": desc}
}
func invalidParams(msg string) error { return &rpcError{codeInvalidParams, msg} }
func decodeArgs(raw json.RawMessage, d any) error {
	if err := decodeSingleJSON(raw, d, true); err != nil {
		return invalidParams("invalid arguments: " + err.Error())
	}
	return nil
}

type discoveryFilterArgs struct {
	Format            string
	GenreThemeInclude []string
	GenreThemeExclude []string
	ProfileInclude    json.RawMessage
	ProfileExclude    json.RawMessage
	ToneInclude       []string
	ToneExclude       []string
	TaxonomyFlags     json.RawMessage
}

type parsedDiscoveryFilters struct {
	Format            model.Format
	GenreThemeInclude model.GenreThemeMask
	GenreThemeExclude model.GenreThemeMask
	ProfileInclude    uint16
	ProfileExclude    uint16
	ToneInclude       model.ToneMask
	ToneExclude       model.ToneMask
	TaxonomyFlags     uint8
}

func parseGenreThemesList(list []string, field string) (model.GenreThemeMask, error) {
	var mask model.GenreThemeMask
	for _, raw := range list {
		bit, ok := model.ParseGenreTheme(raw)
		if !ok {
			return 0, invalidParams(fmt.Sprintf("invalid %s entry: %q", field, raw))
		}
		mask |= bit
	}
	return mask, nil
}

func parseToneFilterList(list []string, field string) (model.ToneMask, error) {
	var mask model.ToneMask
	for _, raw := range list {
		bit, ok := model.ParseTone(raw)
		if !ok {
			return 0, invalidParams(fmt.Sprintf("invalid %s entry: %q", field, raw))
		}
		mask |= bit
	}
	return mask, nil
}

func parseProfileFilterArg(raw json.RawMessage, field string, allowUnknown bool) (uint16, error) {
	if !hasValue(raw) {
		return 0, nil
	}
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '[' {
		var tokens []string
		if err := json.Unmarshal(t, &tokens); err != nil {
			return 0, invalidParams(fmt.Sprintf("invalid %s array", field))
		}
		var mask uint16
		for _, tok := range tokens {
			s := strings.ToLower(strings.TrimSpace(tok))
			if s == "" {
				return 0, invalidParams(fmt.Sprintf("invalid %s entry: %q", field, tok))
			}
			if axis, val, ok := model.ParseProfilePole(s); ok {
				mask |= model.ProfileFilterBit(axis, val)
				continue
			}
			if axisName, isUnk := strings.CutSuffix(s, ":unknown"); isUnk {
				if axis, ok := model.ParseProfileAxis(axisName); ok {
					if !allowUnknown {
						return 0, invalidParams(fmt.Sprintf("%s cannot exclude unknown (%q)", field, tok))
					}
					mask |= model.ProfileFilterBit(axis, model.AxisUnknown)
					continue
				}
			}
			if axisName, isUnk := strings.CutPrefix(s, "unknown_"); isUnk {
				if axis, ok := model.ParseProfileAxis(axisName); ok {
					if !allowUnknown {
						return 0, invalidParams(fmt.Sprintf("%s cannot exclude unknown (%q)", field, tok))
					}
					mask |= model.ProfileFilterBit(axis, model.AxisUnknown)
					continue
				}
			}
			return 0, invalidParams(fmt.Sprintf("invalid %s entry: %q", field, tok))
		}
		if allowUnknown && !model.ValidProfileInclude(mask) {
			return 0, invalidParams(fmt.Sprintf("invalid %s mask", field))
		}
		if !allowUnknown && !model.ValidProfileExclude(mask) {
			return 0, invalidParams(fmt.Sprintf("%s cannot set unknown bits (0x0249)", field))
		}
		return mask, nil
	}
	var mask uint16
	if err := json.Unmarshal(t, &mask); err != nil {
		return 0, invalidParams(fmt.Sprintf("invalid %s: expected string array or 12-bit integer", field))
	}
	if allowUnknown {
		if !model.ValidProfileInclude(mask) {
			return 0, invalidParams(fmt.Sprintf("invalid %s mask: must be 0..0x0fff", field))
		}
	} else {
		if !model.ValidProfileExclude(mask) {
			return 0, invalidParams(fmt.Sprintf("invalid %s mask: unknown bits (0x0249) are forbidden", field))
		}
	}
	return mask, nil
}

func parseTaxonomyFlagsArg(raw json.RawMessage) (uint8, error) {
	if !hasValue(raw) {
		return 0, nil
	}
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '[' {
		var names []string
		if err := json.Unmarshal(t, &names); err != nil {
			return 0, invalidParams("invalid taxonomy_flags array")
		}
		var flags uint8
		for _, name := range names {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "unclassified_only", "unclassified":
				flags |= model.TaxonomyFlagUnclassifiedOnly
			case "unknown_tone":
				flags |= model.TaxonomyFlagUnknownTone
			case "unknown_genre":
				flags |= model.TaxonomyFlagUnknownGenre
			case "unknown_kind":
				flags |= model.TaxonomyFlagUnknownKind
			default:
				return 0, invalidParams(fmt.Sprintf("invalid taxonomy_flags entry: %q", name))
			}
		}
		return flags, nil
	}
	var flags uint8
	if err := json.Unmarshal(t, &flags); err != nil {
		return 0, invalidParams("invalid taxonomy_flags: expected integer (0..15) or flag name array")
	}
	if !model.ValidTaxonomyFlags(flags) {
		return 0, invalidParams("taxonomy_flags must be between 0 and 15")
	}
	return flags, nil
}

func parseDiscoveryFilters(a discoveryFilterArgs) (parsedDiscoveryFilters, error) {
	var out parsedDiscoveryFilters
	var err error
	if a.Format != "" {
		idx, err := parseEnum(a.Format, formatNames[:], 1, "format")
		if err != nil {
			return out, err
		}
		out.Format = model.Format(idx)
	}
	if out.GenreThemeInclude, err = parseGenreThemesList(a.GenreThemeInclude, "genre_theme_include"); err != nil {
		return out, err
	}
	if out.GenreThemeExclude, err = parseGenreThemesList(a.GenreThemeExclude, "genre_theme_exclude"); err != nil {
		return out, err
	}
	if out.ProfileInclude, err = parseProfileFilterArg(a.ProfileInclude, "profile_include", true); err != nil {
		return out, err
	}
	if out.ProfileExclude, err = parseProfileFilterArg(a.ProfileExclude, "profile_exclude", false); err != nil {
		return out, err
	}
	if out.ToneInclude, err = parseToneFilterList(a.ToneInclude, "tone_include"); err != nil {
		return out, err
	}
	if out.ToneExclude, err = parseToneFilterList(a.ToneExclude, "tone_exclude"); err != nil {
		return out, err
	}
	if out.TaxonomyFlags, err = parseTaxonomyFlagsArg(a.TaxonomyFlags); err != nil {
		return out, err
	}
	return out, nil
}

func parseEraAndYearRange(era string, minY, maxY int16) (int16, int16, error) {
	if strings.TrimSpace(era) != "" {
		if minY != 0 || maxY != 0 {
			return 0, 0, invalidParams("cannot combine era with min_pub_year or max_pub_year")
		}
		ep, ok := model.FindEraPreset(era)
		if !ok {
			return 0, 0, invalidParams(fmt.Sprintf("invalid era preset: %q", era))
		}
		return ep.MinYear, ep.MaxYear, nil
	}
	if minY > 9999 || maxY > 9999 {
		return 0, 0, invalidParams("publication year must be <= 9999")
	}
	if minY != 0 && maxY != 0 && minY > maxY {
		return 0, 0, invalidParams("min_pub_year cannot exceed max_pub_year")
	}
	return minY, maxY, nil
}

func validateTranslatorArg(raw *string, field string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	s := *raw
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return nil, invalidParams(field + " must not contain control characters")
		}
	}
	if len(strings.TrimSpace(s)) > model.MaxTranslatorBytes {
		return nil, invalidParams(fmt.Sprintf("%s exceeds maximum length of %d bytes", field, model.MaxTranslatorBytes))
	}
	return raw, nil
}

func decodeProfileOverrideObject(t []byte) (uint8, model.ReadingProfile, error) {
	dec := json.NewDecoder(bytes.NewReader(t))
	tok, err := dec.Token()
	if err != nil {
		return 0, 0, invalidParams("invalid profile_override object")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return 0, 0, invalidParams("invalid profile_override object")
	}
	var prof model.ReadingProfile
	var inferredMask uint8
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, 0, invalidParams("invalid profile_override object")
		}
		k, ok := keyTok.(string)
		if !ok {
			return 0, 0, invalidParams("invalid profile_override object")
		}
		valTok, err := dec.Token()
		if err != nil {
			return 0, 0, invalidParams("invalid profile_override object")
		}
		v, ok := valTok.(string)
		if !ok {
			return 0, 0, invalidParams("invalid profile_override object: values must be strings")
		}
		axis, ok := model.ParseProfileAxis(k)
		if !ok {
			return 0, 0, invalidParams(fmt.Sprintf("invalid profile_override axis: %q", k))
		}
		axisBit := uint8(1) << axis
		if inferredMask&axisBit != 0 {
			return 0, 0, invalidParams(fmt.Sprintf("duplicate profile_override axis: %q", axis.String()))
		}
		val, ok := model.ParseAxisValue(axis, v)
		if !ok || val == model.AxisNeither {
			return 0, 0, invalidParams(fmt.Sprintf("invalid profile_override value %q for axis %q", v, k))
		}
		inferredMask |= axisBit
		prof = prof.WithAxis(axis, val)
	}
	if tok, err := dec.Token(); err != nil {
		return 0, 0, invalidParams("invalid profile_override object")
	} else if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return 0, 0, invalidParams("invalid profile_override object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, 0, invalidParams("invalid profile_override object")
	}
	return inferredMask, prof, nil
}

func (s *Server) mergeProfileOverride(userID, workID uint32, mask *uint8, prof *model.ReadingProfile) (*uint8, *model.ReadingProfile, error) {
	detail, err := s.svc.GetBookDetail(userID, workID)
	if err != nil {
		return nil, nil, err
	}
	mergedMask := detail.UserBook.ProfileOverrideMask | *mask
	mergedProf := detail.UserBook.ProfileOverride.ApplyOverride(*mask, *prof)
	return &mergedMask, &mergedProf, nil
}

func parseTaxonomyOverrideArgs(
	maskPtr *uint8,
	rawProfile json.RawMessage,
	toneOverridden *bool,
	rawTone json.RawMessage,
	clearToneOverride *bool,
) (
	outMask *uint8,
	outProfile *model.ReadingProfile,
	mergeProfile bool,
	outToneOverridden *bool,
	outTone *model.ToneMask,
	outClearTone *bool,
	err error,
) {
	if maskPtr != nil {
		if *maskPtr&^model.ProfileOverrideAllMask != 0 {
			return nil, nil, false, nil, nil, nil, invalidParams("profile_override_mask must be between 0 and 15")
		}
		m := *maskPtr
		outMask = &m
	}
	if hasValue(rawProfile) {
		t := bytes.TrimSpace(rawProfile)
		if len(t) > 0 && t[0] == '{' {
			inferredMask, prof, err := decodeProfileOverrideObject(t)
			if err != nil {
				return nil, nil, false, nil, nil, nil, err
			}
			if outMask == nil {
				outMask = &inferredMask
				mergeProfile = true
			} else if !model.ValidProfileOverride(*outMask, prof) {
				return nil, nil, false, nil, nil, nil, invalidParams("profile_override sets axes outside profile_override_mask")
			}
			outProfile = &prof
		} else {
			var b uint8
			if err := json.Unmarshal(t, &b); err != nil {
				return nil, nil, false, nil, nil, nil, invalidParams("invalid profile_override: expected object or uint8")
			}
			prof := model.ReadingProfile(b)
			if outMask != nil && !model.ValidProfileOverride(*outMask, prof) {
				return nil, nil, false, nil, nil, nil, invalidParams("profile_override sets bits outside profile_override_mask")
			}
			outProfile = &prof
		}
	}
	outToneOverridden = toneOverridden
	outClearTone = clearToneOverride
	if hasValue(rawTone) {
		t := bytes.TrimSpace(rawTone)
		var mask model.ToneMask
		if len(t) > 0 && t[0] == '[' {
			var names []string
			if err := json.Unmarshal(t, &names); err != nil {
				return nil, nil, false, nil, nil, nil, invalidParams("invalid tone_override array")
			}
			for _, name := range names {
				bit, ok := model.ParseTone(name)
				if !ok {
					return nil, nil, false, nil, nil, nil, invalidParams(fmt.Sprintf("invalid tone: %q", name))
				}
				mask |= bit
			}
		} else {
			var b uint8
			if err := json.Unmarshal(t, &b); err != nil {
				return nil, nil, false, nil, nil, nil, invalidParams("invalid tone_override: expected string array or uint8 mask")
			}
			mask = model.ToneMask(b)
		}
		if !mask.Valid() {
			return nil, nil, false, nil, nil, nil, invalidParams("tone_override allows at most 2 tones")
		}
		outTone = &mask
		if outToneOverridden == nil && (outClearTone == nil || !*outClearTone) {
			tr := true
			outToneOverridden = &tr
		}
	}
	if outClearTone != nil && *outClearTone {
		if (outToneOverridden != nil && *outToneOverridden) || (outTone != nil && *outTone != 0) {
			return nil, nil, false, nil, nil, nil, invalidParams("cannot combine clear_tone_override with tone_overridden or tone_override")
		}
	}
	return outMask, outProfile, mergeProfile, outToneOverridden, outTone, outClearTone, nil
}

// --- Read handlers ---

func (s *Server) handleGetReadingProfile(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Year              *int            `json:"year"`
		Format            string          `json:"format"`
		GenreThemeInclude []string        `json:"genre_theme_include"`
		GenreThemeExclude []string        `json:"genre_theme_exclude"`
		ProfileInclude    json.RawMessage `json:"profile_include"`
		ProfileExclude    json.RawMessage `json:"profile_exclude"`
		ToneInclude       []string        `json:"tone_include"`
		ToneExclude       []string        `json:"tone_exclude"`
		TaxonomyFlags     json.RawMessage `json:"taxonomy_flags"`
		ShelfSlot         *int            `json:"shelf_slot"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	df, err := parseDiscoveryFilters(discoveryFilterArgs{
		Format:            args.Format,
		GenreThemeInclude: args.GenreThemeInclude,
		GenreThemeExclude: args.GenreThemeExclude,
		ProfileInclude:    args.ProfileInclude,
		ProfileExclude:    args.ProfileExclude,
		ToneInclude:       args.ToneInclude,
		ToneExclude:       args.ToneExclude,
		TaxonomyFlags:     args.TaxonomyFlags,
	})
	if err != nil {
		return nil, err
	}
	filter := service.StatsFilter{
		Format:            df.Format,
		GenreThemeInclude: df.GenreThemeInclude,
		GenreThemeExclude: df.GenreThemeExclude,
		ProfileInclude:    df.ProfileInclude,
		ProfileExclude:    df.ProfileExclude,
		ToneInclude:       df.ToneInclude,
		ToneExclude:       df.ToneExclude,
		TaxonomyFlags:     df.TaxonomyFlags,
		ShelfSlot:         -1,
	}
	if args.Year != nil {
		filter.Year = *args.Year
	}
	if args.ShelfSlot != nil {
		filter.ShelfSlot = *args.ShelfSlot
	}
	stats, err := s.svc.GetStats(user.ID, filter)
	if err != nil {
		return nil, err
	}
	shelves, err := s.svc.ListShelves(user.ID)
	if err != nil {
		return nil, err
	}
	goals := make([]map[string]any, 0, len(user.YearlyGoals))
	for _, g := range user.YearlyGoals {
		goals = append(goals, map[string]any{"year": g.Year, "books": g.Books, "pages": g.Pages, "audio_minutes": g.AudioMinutes})
	}
	return map[string]any{
		"user":    map[string]any{"handle": user.Handle, "display_name": user.DisplayName, "yearly_goals": goals},
		"shelves": shelvesOut(shelves),
		"stats":   statsOut(stats),
	}, nil
}

func (s *Server) handleListBooks(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Status            string          `json:"status"`
		ShelfSlot         *int            `json:"shelf_slot"`
		Format            string          `json:"format"`
		YearFinished      int             `json:"year_finished"`
		GenreThemeInclude []string        `json:"genre_theme_include"`
		GenreThemeExclude []string        `json:"genre_theme_exclude"`
		ProfileInclude    json.RawMessage `json:"profile_include"`
		ProfileExclude    json.RawMessage `json:"profile_exclude"`
		ToneInclude       []string        `json:"tone_include"`
		ToneExclude       []string        `json:"tone_exclude"`
		TaxonomyFlags     json.RawMessage `json:"taxonomy_flags"`
		MinRating         json.RawMessage `json:"min_rating"`
		MaxRating         json.RawMessage `json:"max_rating"`
		OwnedOnly         bool            `json:"owned_only"`
		FavoriteOnly      bool            `json:"favorite_only"`
		RemovedOnly       bool            `json:"removed_only"`
		MinPages          uint32          `json:"min_pages"`
		MaxPages          uint32          `json:"max_pages"`
		MinPubYear        int16           `json:"min_pub_year"`
		MaxPubYear        int16           `json:"max_pub_year"`
		Era               string          `json:"era"`
		Author            string          `json:"author"`
		Series            string          `json:"series"`
		Contributor       string          `json:"contributor"`
		DNFKind           string          `json:"dnf_kind"`
		AbridgedFilter    string          `json:"abridged_filter"`
		Language          string          `json:"language"`
		MinAudioSeconds   uint32          `json:"min_audio_seconds"`
		MaxAudioSeconds   uint32          `json:"max_audio_seconds"`
		HasNotes          bool            `json:"has_notes"`
		HasQuote          bool            `json:"has_quote"`
		PickThree         bool            `json:"pick_three"`
		Query             string          `json:"query"`
		Sort              string          `json:"sort"`
		Limit             int             `json:"limit"`
		Offset            int             `json:"offset"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Offset < 0 {
		return nil, invalidParams("offset must be non-negative")
	}
	for _, tf := range []struct {
		name, val string
		limit     int
	}{
		{"author", args.Author, maxShortText},
		{"series", args.Series, maxShortText},
		{"contributor", args.Contributor, maxContributorLen},
		{"language", args.Language, 32},
		{"query", args.Query, maxShortText},
	} {
		if err := checkTextLen(tf.name, tf.val, tf.limit); err != nil {
			return nil, err
		}
	}
	if !model.ValidBooksSort(args.Sort) {
		return nil, invalidParams(fmt.Sprintf("invalid sort: %q", args.Sort))
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultListLimit
	} else if limit > maxListLimit {
		limit = maxListLimit
	}
	df, err := parseDiscoveryFilters(discoveryFilterArgs{
		Format:            args.Format,
		GenreThemeInclude: args.GenreThemeInclude,
		GenreThemeExclude: args.GenreThemeExclude,
		ProfileInclude:    args.ProfileInclude,
		ProfileExclude:    args.ProfileExclude,
		ToneInclude:       args.ToneInclude,
		ToneExclude:       args.ToneExclude,
		TaxonomyFlags:     args.TaxonomyFlags,
	})
	if err != nil {
		return nil, err
	}
	minPubYear, maxPubYear, err := parseEraAndYearRange(args.Era, args.MinPubYear, args.MaxPubYear)
	if err != nil {
		return nil, err
	}
	f := service.BooksFilter{
		ShelfSlot: -1, Format: df.Format, YearFinished: args.YearFinished,
		GenreThemeInclude: df.GenreThemeInclude, GenreThemeExclude: df.GenreThemeExclude,
		ProfileInclude: df.ProfileInclude, ProfileExclude: df.ProfileExclude,
		ToneInclude: df.ToneInclude, ToneExclude: df.ToneExclude,
		TaxonomyFlags: df.TaxonomyFlags,
		OwnedOnly:     args.OwnedOnly, FavoriteOnly: args.FavoriteOnly, RemovedOnly: args.RemovedOnly,
		MinPages: args.MinPages, MaxPages: args.MaxPages,
		MinPubYear: minPubYear, MaxPubYear: maxPubYear, Author: args.Author, Series: args.Series,
		Contributor: args.Contributor, Language: args.Language,
		MinAudioSeconds: args.MinAudioSeconds, MaxAudioSeconds: args.MaxAudioSeconds,
		HasNotes: args.HasNotes, HasQuote: args.HasQuote, PickThree: args.PickThree,
		Query: args.Query, Sort: args.Sort, Limit: limit, Offset: args.Offset,
	}
	if args.ShelfSlot != nil {
		f.ShelfSlot = *args.ShelfSlot
	}
	if args.Status != "" {
		idx, err := parseEnum(args.Status, statusNames[:], 0, "status")
		if err != nil {
			return nil, err
		}
		st := model.Status(idx)
		f.Status = &st
	}
	if args.DNFKind != "" {
		idx, err := parseEnum(args.DNFKind, dnfKindNames[:], 1, "dnf_kind")
		if err != nil {
			return nil, err
		}
		f.DNFKind = model.DNFKind(idx)
	}
	if args.AbridgedFilter != "" {
		af, ok := model.ParseAbridgedFilter(args.AbridgedFilter)
		if !ok {
			return nil, invalidParams(fmt.Sprintf("invalid abridged_filter: %q", args.AbridgedFilter))
		}
		f.AbridgedFilter = af
	}
	if hasValue(args.MinRating) {
		if f.MinRating, err = parseRating(args.MinRating); err != nil {
			return nil, err
		}
	}
	if hasValue(args.MaxRating) {
		if f.MaxRating, err = parseRating(args.MaxRating); err != nil {
			return nil, err
		}
	}
	page, err := s.svc.ListBooks(user.ID, f)
	if err != nil {
		return nil, err
	}
	books := make([]map[string]any, 0, len(page.Books))
	for _, b := range page.Books {
		item := map[string]any{
			"work_id": b.Work.ID, "work_key": b.Work.Key, "title": b.Work.Title, "authors": orEmpty(b.Work.Authors),
			"year": b.Work.Year, "median_pages": b.Work.MedianPages, "edition_id": b.Edition.ID,
			"edition_title": b.Edition.Title, "format": formatNames[b.Format],
			"format_override": formatNames[b.FormatOverride],
			"abridged":        b.Edition.Abridged.String(), "language": b.Edition.Language,
			"page_count": b.Edition.PageCount, "audio_seconds": b.Edition.AudioSeconds,
			"status": statusNames[b.UserBook.Status],
			"rating": b.UserBook.Rating.String(), "rating_value": b.UserBook.Rating,
			"favorite": b.UserBook.Favorite, "favorite_rank": b.UserBook.FavoriteRank,
			"shelves": b.UserBook.Shelves, "shelf_slots": maskSlots(b.UserBook.Shelves),
			"owned_formats": ownedStrings(b.UserBook.OwnedFormats), "last_finished": b.LastFinished.String(),
			"effective_profile": readingProfileOut(b.EffectiveProfile),
			"effective_tone":    orEmpty(b.EffectiveTone.Names()),
			"genre_themes":      orEmpty(b.Work.GenreThemes.Names()),
			"added_at":          b.UserBook.AddedAt, "updated_at": b.UserBook.UpdatedAt,
		}
		if b.UserBook.DeletedAt != 0 {
			item["deleted_at"] = b.UserBook.DeletedAt
		}
		books = append(books, item)
	}
	return map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"books":                    books, "total": page.Total, "limit": page.Limit, "offset": page.Offset,
	}, nil
}

func (s *Server) handleGetBook(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID uint32 `json:"work_id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	d, err := s.svc.GetBookDetail(user.ID, args.WorkID)
	if err != nil {
		return nil, err
	}
	if s.cat != nil && d.Work.OwnerUserID == 0 {
		d.WorkMeta = s.cat.OverlayWorkMeta(d.Work, d.WorkMeta)
	}
	editions := make([]map[string]any, 0, len(d.Editions))
	for _, e := range d.Editions {
		editions = append(editions, editionOut(e))
	}
	var currentEdition any
	if d.CurrentEdition.ID != 0 {
		currentEdition = editionOut(d.CurrentEdition)
	}
	similar := make([]map[string]any, 0, len(d.SimilarWorks))
	for _, sw := range d.SimilarWorks {
		similar = append(similar, map[string]any{"work_id": sw.Work.ID, "title": sw.Work.Title, "authors": orEmpty(sw.Work.Authors), "score": sw.Score})
	}
	overlaps := make([]map[string]any, 0, len(d.OverlappingReads))
	for _, ov := range d.OverlappingReads {
		overlaps = append(overlaps, map[string]any{
			"work_id": ov.WorkID, "edition_id": ov.EditionID, "title": ov.Title, "authors": orEmpty(ov.Authors),
			"cover_sha256": coverHex(ov.CoverSHA256), "openlibrary_cover_id": ov.OpenLibraryCoverID,
			"overlap_start": ov.OverlapStart.String(), "overlap_end": ov.OverlapEnd.String(),
			"ongoing": ov.Ongoing, "outcome": outNames[ov.Outcome],
			"started_date": ov.StartedDate.String(), "ended_date": ov.EndedDate.String(),
		})
	}
	reads := make([]map[string]any, 0, len(d.ReadThroughs))
	for _, r := range d.ReadThroughs {
		totalLogs := len(r.ProgressLogs)
		sliceLogs := r.ProgressLogs
		if totalLogs > maxProgressLogsPerRead {
			sliceLogs = sliceLogs[totalLogs-maxProgressLogsPerRead:]
		}
		logs := make([]map[string]any, 0, len(sliceLogs))
		for _, p := range sliceLogs {
			logs = append(logs, progressOut(p))
		}
		m := readOut(r.ReadThrough)
		m["edition"], m["dnf_reason"], m["translator"], m["progress_logs"] = editionOut(r.Edition), r.DNFReason, r.Translator, logs
		if totalLogs > maxProgressLogsPerRead {
			m["total_progress_logs"] = totalLogs
		}
		reads = append(reads, m)
	}
	var ub any
	if d.HasUserBook {
		m := userBookOut(d.UserBook)
		m["review_text"], m["private_notes"], m["content_warning_note"], m["translator"] = d.UserBookText.ReviewText, d.UserBookText.PrivateNotes, d.UserBookText.ContentWarningNote, d.UserBookText.Translator
		ub = m
	}
	out := map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"work": map[string]any{
			"id": d.Work.ID, "key": d.Work.Key, "title": d.Work.Title, "authors": orEmpty(d.Work.Authors),
			"year": d.Work.Year, "median_pages": d.Work.MedianPages, "subtitle": d.WorkMeta.Subtitle,
			"description": d.WorkMeta.Description, "series_name": d.WorkMeta.SeriesName, "series_position": d.WorkMeta.SeriesPosition,
			"subjects":        orEmpty(d.WorkMeta.Subjects),
			"reading_profile": readingProfileOut(d.Work.ReadingProfile),
			"tone_mask":       orEmpty(d.Work.ToneMask.Names()),
			"genre_themes":    orEmpty(d.Work.GenreThemes.Names()),
		},
		"editions": editions, "current_edition": currentEdition,
		"similar_works": similar, "overlapping_reads": overlaps,
		"in_library": d.HasUserBook, "user_book": ub, "read_throughs": reads,
		"translator":        d.Translator,
		"effective_profile": readingProfileOut(d.EffectiveProfile),
		"effective_tone":    orEmpty(d.EffectiveTone.Names()),
		"shelves":           shelvesOut(d.Shelves),
	}
	if c := d.WorkMeta.Classification; c.Source != model.ClassificationNone {
		out["classification"] = map[string]any{
			"source":           classificationSourceName(c.Source),
			"model":            c.Model,
			"taxonomy_version": c.TaxonomyVersion,
			"prompt_version":   c.PromptVersion,
			"classified_at":    c.ClassifiedAt,
			"themes":           orEmpty(c.Themes),
			"content_warnings": orEmpty(c.ContentWarnings),
		}
	}
	return out, nil
}

func (s *Server) handleGetJournal(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Year  int `json:"year"`
		Month int `json:"month"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Year < 0 || args.Year > 9999 || args.Month < 0 || args.Month > 12 || (args.Year == 0 && args.Month != 0) {
		return nil, invalidParams("invalid year or month")
	}
	jv, err := s.svc.GetJournal(user.ID, args.Year, args.Month)
	if err != nil {
		return nil, err
	}
	availableYears := jv.AvailableYears
	if availableYears == nil {
		availableYears = []int{}
	}
	years := make([]map[string]any, 0, len(jv.Years))
	for _, y := range jv.Years {
		years = append(years, map[string]any{
			"year": y.Year, "books_finished": y.BooksFinished, "dnf_count": y.DNFCount,
			"soft_dnf_count": y.SoftDNFCount, "hard_dnf_count": y.HardDNFCount,
			"pages": y.Pages, "audio_minutes": y.AudioMinutes,
			"average_rating": y.AverageRating, "rated_count": y.RatedCount,
		})
	}
	finished := make([]map[string]any, 0, len(jv.FinishedBooks))
	for _, b := range jv.FinishedBooks {
		finished = append(finished, journalBookOut(b))
	}
	var longest, highest any
	if jv.LongestBook != nil {
		longest = journalBookOut(*jv.LongestBook)
	}
	if jv.HighestRated != nil {
		highest = journalBookOut(*jv.HighestRated)
	}
	authors := make([]map[string]any, 0, len(jv.MostReadAuthors))
	for _, a := range jv.MostReadAuthors {
		authors = append(authors, map[string]any{"name": a.Name, "count": a.Count})
	}
	centuries := make([]map[string]any, 0, len(jv.PubCenturies))
	for _, c := range jv.PubCenturies {
		centuries = append(centuries, map[string]any{"century": c.Century, "label": c.Label, "count": c.Count})
	}
	days := make([]map[string]any, 0, len(jv.Days))
	for _, d := range jv.Days {
		days = append(days, map[string]any{
			"date": d.Date.String(), "activity": d.Activity, "books_finished": d.BooksFinished,
			"pages": d.Pages, "audio_minutes": d.AudioMinutes,
		})
	}
	return map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"year":                     jv.Year, "month": jv.Month,
		"available_years": availableYears, "years": years,
		"finished_books": finished, "dnf_count": jv.DNFCount,
		"soft_dnf_count": jv.SoftDNFCount, "hard_dnf_count": jv.HardDNFCount,
		"paused_count": jv.PausedCount, "favorite_count": jv.FavoriteCount,
		"unclassified_count": jv.UnclassifiedCount,
		"books_finished":     jv.BooksFinished, "pages": jv.Pages, "audio_minutes": jv.AudioMinutes,
		"rating_histogram": ratingHistOut(jv.RatingHistogram),
		"average_rating":   jv.AverageRating, "rated_count": jv.RatedCount,
		"longest_book": longest, "highest_rated": highest,
		"most_read_authors": authors, "avg_days_to_finish": jv.AvgDaysToFinish,
		"pub_centuries": centuries, "days": days, "goal_progress": goalProgressOut(jv.GoalProgress),
	}, nil
}

func (s *Server) handleSearchCatalog(ctx context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, invalidParams("query is required")
	}
	if err := checkTextLen("query", query, maxShortText); err != nil {
		return nil, err
	}
	if s.cat == nil {
		return nil, errors.New("catalog is unavailable")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultCatalogLimit
	} else if limit > maxListLimit {
		limit = maxListLimit
	}
	res, err := s.cat.SearchCombined(ctx, user.ID, query, catalog.SearchOptions{
		Limit:     limit,
		LocalOnly: true,
	})
	if err != nil {
		return nil, err
	}
	hits := make([]map[string]any, 0, len(res.Hits))
	for _, h := range res.Hits {
		var status string
		if h.InLibrary {
			status = statusNames[h.UserStatus]
		}
		hits = append(hits, map[string]any{
			"work_id": h.Work.ID, "work_key": h.Work.Key, "title": h.Work.Title, "authors": orEmpty(h.Work.Authors),
			"year": h.Work.Year, "median_pages": h.Work.MedianPages,
			"reading_profile": readingProfileOut(h.Work.ReadingProfile),
			"tone_mask":       orEmpty(h.Work.ToneMask.Names()),
			"genre_themes":    orEmpty(h.Work.GenreThemes.Names()),
			"edition_id":      h.Edition.ID, "edition_title": h.Edition.Title, "format": formatNames[h.Edition.Format],
			"abridged": h.Edition.Abridged.String(), "language": h.Edition.Language,
			"isbn13": h.Edition.ISBN13, "isbn10": h.Edition.ISBN10, "openlibrary_key": h.Edition.OpenLibraryKey,
			"page_count": h.Edition.PageCount, "audio_seconds": h.Edition.AudioSeconds,
			"cover_sha256": coverHex(h.Edition.CoverSHA256), "openlibrary_cover_id": h.Edition.OpenLibraryCoverID,
			"in_library": h.InLibrary, "user_status": status,
		})
	}
	return map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"hits":                     hits, "total": len(hits),
	}, nil
}

func (s *Server) handleListSmartShelves(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct{}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	shelves, err := s.svc.ListSmartShelves(user.ID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(shelves))
	for _, sh := range shelves {
		status := ""
		if sh.HasStatus {
			status = statusNames[sh.Status]
		}
		item := map[string]any{
			"id": sh.ID, "name": sh.Name, "status": status, "shelf_slot": sh.ShelfSlot,
			"format": formatNames[sh.Format], "year_finished": sh.YearFinished,
			"genre_theme_include": orEmpty(model.GenreThemeMask(sh.GenreThemeInclude).Names()),
			"genre_theme_exclude": orEmpty(model.GenreThemeMask(sh.GenreThemeExclude).Names()),
			"profile_include":     profileFilterOut(sh.ProfileInclude),
			"profile_exclude":     profileFilterOut(sh.ProfileExclude),
			"tone_include":        orEmpty(sh.ToneInclude.Names()),
			"tone_exclude":        orEmpty(sh.ToneExclude.Names()),
			"taxonomy_flags":      sh.TaxonomyFlags,
			"min_rating":          sh.MinRating.String(), "max_rating": sh.MaxRating.String(),
			"owned_only": sh.OwnedOnly, "favorite_only": sh.FavoriteOnly,
			"min_pages": sh.MinPages, "max_pages": sh.MaxPages,
			"min_pub_year": sh.MinPubYear, "max_pub_year": sh.MaxPubYear,
			"author": sh.Author, "series": sh.Series, "contributor": sh.Contributor,
			"abridged_filter":   sh.AbridgedFilter.String(),
			"language":          sh.Language,
			"min_audio_seconds": sh.MinAudioSeconds, "max_audio_seconds": sh.MaxAudioSeconds,
			"has_notes": sh.HasNotes, "has_quote": sh.HasQuote,
			"query": sh.Query, "sort": sh.Sort,
		}
		if sh.DNFKind != model.DNFUnspecified {
			item["dnf_kind"] = sh.DNFKind.String()
		}
		out = append(out, item)
	}
	return map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"smart_shelves":            out,
	}, nil
}

func (s *Server) handleListNotes(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID uint32 `json:"work_id"`
		Kind   string `json:"kind"`
		Query  string `json:"query"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Offset < 0 {
		return nil, invalidParams("offset must be non-negative")
	}
	if err := checkTextLen("query", args.Query, maxShortText); err != nil {
		return nil, err
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultListLimit
	} else if limit > maxListLimit {
		limit = maxListLimit
	}
	f := service.NotesFilter{WorkID: args.WorkID, Query: args.Query, Limit: limit, Offset: args.Offset}
	if args.Kind != "" {
		idx, err := parseEnum(args.Kind, noteKindNames[:], 0, "kind")
		if err != nil {
			return nil, err
		}
		k := model.NoteKind(idx)
		f.Kind = &k
	}
	page, err := s.svc.ListNotes(user.ID, f)
	if err != nil {
		return nil, err
	}
	notes := make([]map[string]any, 0, len(page.Notes))
	for _, n := range page.Notes {
		item := map[string]any{
			"log_id":          n.LogID,
			"work_id":         n.WorkID,
			"work_title":      n.WorkTitle,
			"work_authors":    orEmpty(n.WorkAuthors),
			"edition_id":      n.EditionID,
			"read_through_id": n.ReadThroughID,
			"logged_at":       n.LoggedAt,
			"unit":            n.Unit.String(),
			"anchor_value":    n.AnchorValue,
			"kind":            noteKindNames[n.Kind],
			"location":        n.Location,
			"text":            n.Text,
		}
		if n.AnchorValue > 0 || n.Unit != model.UnitAnnotation || n.AnchorUnit != model.UnitPages {
			item["anchor_unit"] = n.AnchorUnit.String()
		}
		notes = append(notes, item)
	}
	return map[string]any{
		"untrusted_content_notice": untrustedContentNotice,
		"notes":                    notes,
		"total":                    page.Total,
		"limit":                    page.Limit,
		"offset":                   page.Offset,
	}, nil
}

// --- Write handlers ---

func (s *Server) handleAddBook(ctx context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID       uint32          `json:"work_id"`
		WorkKey      string          `json:"work_key"`
		EditionKey   string          `json:"edition_key"`
		ISBN         string          `json:"isbn"`
		EditionID    uint32          `json:"edition_id"`
		Status       string          `json:"status"`
		Shelves      json.RawMessage `json:"shelves"`
		OwnedFormats []string        `json:"owned_formats"`
		StartedDate  string          `json:"started_date"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	hasRemote := args.WorkKey != "" || args.EditionKey != "" || args.ISBN != ""
	if (args.WorkID == 0) == !hasRemote {
		return nil, invalidParams("provide either work_id or one of work_key, edition_key, isbn")
	}
	in := service.AddBookInput{WorkID: args.WorkID, EditionID: args.EditionID}
	var err error
	if args.Status != "" {
		idx, err := parseEnum(args.Status, statusNames[:], 0, "status")
		if err != nil {
			return nil, err
		}
		in.Status = model.Status(idx)
	}
	if hasValue(args.Shelves) {
		if in.Shelves, err = parseShelves(args.Shelves); err != nil {
			return nil, err
		}
	}
	if in.OwnedFormats, err = parseOwnedFormats(args.OwnedFormats); err != nil {
		return nil, err
	}
	if in.StartedDate, err = parseDate(args.StartedDate); err != nil {
		return nil, err
	}
	if in.WorkID == 0 {
		if args.WorkKey != "" && args.EditionKey == "" && args.ISBN == "" {
			if resolvedID, ok := s.svc.ResolveWorkByKey(args.WorkKey); ok {
				in.WorkID = resolvedID
			}
		}
	}
	if in.WorkID == 0 {
		if s.cat == nil {
			return nil, errors.New("remote catalog is unavailable")
		}
		w, ed, err := s.cat.MaterializeOpenLibrary(ctx, args.WorkKey, args.EditionKey, args.ISBN)
		if err != nil {
			return nil, err
		}
		in.WorkID = w.ID
		if in.EditionID == 0 {
			in.EditionID = ed.ID
		}
	}
	b, err := s.svc.AddBook(user.ID, in)
	if err != nil {
		return nil, err
	}
	ack := map[string]any{"ok": true, "work_id": b.WorkID, "status": statusNames[in.Status]}
	if in.EditionID != 0 {
		ack["edition_id"] = in.EditionID
	}
	return ack, nil
}

func (s *Server) handleUpdateBook(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID              uint32          `json:"work_id"`
		Status              *string         `json:"status"`
		EditionID           *uint32         `json:"edition_id"`
		FormatOverride      *string         `json:"format_override"`
		ShelvesMask         *uint64         `json:"shelves_mask"`
		ShelfSlots          *[]int          `json:"shelf_slots"`
		OwnedFormats        *[]string       `json:"owned_formats"`
		StartedDate         *string         `json:"started_date"`
		EndedDate           *string         `json:"ended_date"`
		DNFKind             *string         `json:"dnf_kind"`
		DNFPercent          *uint8          `json:"dnf_percent"`
		DNFPages            *uint32         `json:"dnf_pages"`
		DNFReason           *string         `json:"dnf_reason"`
		ReadTranslator      *string         `json:"read_translator"`
		ReadRating          json.RawMessage `json:"read_rating"`
		Reflection          *string         `json:"reflection"`
		Rating              json.RawMessage `json:"rating"`
		ReviewText          *string         `json:"review_text"`
		ReviewHasSpoilers   *bool           `json:"review_has_spoilers"`
		PrivateNotes        *string         `json:"private_notes"`
		ContentWarningNote  *string         `json:"content_warning_note"`
		Translator          *string         `json:"translator"`
		Favorite            *bool           `json:"favorite"`
		FavoriteRank        *uint8          `json:"favorite_rank"`
		ProfileOverrideMask *uint8          `json:"profile_override_mask"`
		ProfileOverride     json.RawMessage `json:"profile_override"`
		ToneOverridden      *bool           `json:"tone_overridden"`
		ToneOverride        json.RawMessage `json:"tone_override"`
		ClearToneOverride   *bool           `json:"clear_tone_override"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if args.ShelvesMask != nil && args.ShelfSlots != nil {
		return nil, invalidParams("cannot specify both shelves_mask and shelf_slots")
	}
	var in service.UpdateBookInput
	if args.Status != nil {
		idx, err := parseEnum(*args.Status, statusNames[:], 0, "status")
		if err != nil {
			return nil, err
		}
		st := model.Status(idx)
		in.Status = &st
	}
	in.EditionID = args.EditionID
	if args.FormatOverride != nil {
		rawFmt := strings.ToLower(strings.TrimSpace(*args.FormatOverride))
		if rawFmt == "" || rawFmt == "unknown" {
			f := model.FormatUnknown
			in.FormatOverride = &f
		} else {
			idx, err := parseEnum(rawFmt, formatNames[:], 1, "format_override")
			if err != nil {
				return nil, err
			}
			f := model.Format(idx)
			in.FormatOverride = &f
		}
	}
	if args.ShelvesMask != nil {
		mask := *args.ShelvesMask
		in.Shelves = &mask
	} else if args.ShelfSlots != nil {
		mask, err := slotsToMask(*args.ShelfSlots)
		if err != nil {
			return nil, err
		}
		in.Shelves = &mask
	}
	if args.OwnedFormats != nil {
		owned, err := parseOwnedFormats(*args.OwnedFormats)
		if err != nil {
			return nil, err
		}
		in.OwnedFormats = &owned
	}
	if args.StartedDate != nil {
		d, err := parseDate(*args.StartedDate)
		if err != nil {
			return nil, err
		}
		in.StartedDate = &d
	}
	if args.EndedDate != nil {
		d, err := parseDate(*args.EndedDate)
		if err != nil {
			return nil, err
		}
		in.EndedDate = &d
	}
	if args.DNFKind != nil {
		idx, err := parseEnum(*args.DNFKind, dnfKindNames[:], 0, "dnf_kind")
		if err != nil {
			return nil, err
		}
		dk := model.DNFKind(idx)
		in.DNFKind = &dk
	}
	if args.DNFPercent != nil {
		if *args.DNFPercent > 100 {
			return nil, invalidParams("dnf_percent must be between 0 and 100")
		}
		in.DNFPercent = args.DNFPercent
	}
	in.DNFPages = args.DNFPages
	if args.DNFReason != nil {
		if err := checkTextLen("dnf_reason", *args.DNFReason, service.MaxDNFReasonBytes); err != nil {
			return nil, err
		}
		in.DNFReason = args.DNFReason
	}
	var err error
	if in.ReadTranslator, err = validateTranslatorArg(args.ReadTranslator, "read_translator"); err != nil {
		return nil, err
	}
	if hasValue(args.ReadRating) {
		rr, err := parseRating(args.ReadRating)
		if err != nil {
			return nil, err
		}
		in.ReadRating = &rr
	}
	if args.Reflection != nil {
		if err := checkTextLen("reflection", *args.Reflection, service.MaxReflectionBytes); err != nil {
			return nil, err
		}
		in.Reflection = args.Reflection
	}
	if hasValue(args.Rating) {
		r, err := parseRating(args.Rating)
		if err != nil {
			return nil, err
		}
		in.Rating = &r
	}
	for _, tf := range []struct {
		name string
		val  *string
	}{
		{"review_text", args.ReviewText},
		{"private_notes", args.PrivateNotes},
		{"content_warning_note", args.ContentWarningNote},
	} {
		if tf.val != nil {
			if err := checkTextLen(tf.name, *tf.val, maxLongText); err != nil {
				return nil, err
			}
		}
	}
	if in.Translator, err = validateTranslatorArg(args.Translator, "translator"); err != nil {
		return nil, err
	}
	if err := validateFavoriteArgs(args.Favorite, args.FavoriteRank); err != nil {
		return nil, err
	}
	in.Favorite = args.Favorite
	in.FavoriteRank = args.FavoriteRank
	in.ReviewText = args.ReviewText
	in.ReviewHasSpoilers = args.ReviewHasSpoilers
	in.PrivateNotes = args.PrivateNotes
	in.ContentWarningNote = args.ContentWarningNote
	var mergeProfile bool
	in.ProfileOverrideMask, in.ProfileOverride, mergeProfile, in.ToneOverridden, in.ToneOverride, in.ClearToneOverride, err =
		parseTaxonomyOverrideArgs(args.ProfileOverrideMask, args.ProfileOverride, args.ToneOverridden, args.ToneOverride, args.ClearToneOverride)
	if err != nil {
		return nil, err
	}
	if mergeProfile {
		in.ProfileOverrideMask, in.ProfileOverride, err = s.mergeProfileOverride(user.ID, args.WorkID, in.ProfileOverrideMask, in.ProfileOverride)
		if err != nil {
			return nil, err
		}
	}
	b, err := s.svc.UpdateBook(user.ID, args.WorkID, in)
	if err != nil {
		return nil, err
	}
	ack := map[string]any{"ok": true, "work_id": b.WorkID}
	if args.EditionID != nil && *args.EditionID != 0 {
		ack["edition_id"] = *args.EditionID
	}
	if args.Status != nil {
		ack["status"] = statusNames[*in.Status]
	}
	if args.FormatOverride != nil {
		ack["format_override"] = formatNames[b.FormatOverride]
	}
	return ack, nil
}

func (s *Server) handleRemoveBook(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID   uint32 `json:"work_id"`
		WipeText bool   `json:"wipe_text"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if err := s.svc.RemoveBook(user.ID, args.WorkID, args.WipeText); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "work_id": args.WorkID}, nil
}

func (s *Server) handleRestoreBook(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID uint32 `json:"work_id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if err := s.svc.RestoreBook(user.ID, args.WorkID); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "work_id": args.WorkID}, nil
}

func (s *Server) handleBulkEditBooks(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkIDs      []uint32  `json:"work_ids"`
		Action       string    `json:"action"`
		Status       *string   `json:"status"`
		DNFKind      *string   `json:"dnf_kind"`
		ShelfSlot    *int      `json:"shelf_slot"`
		Favorite     *bool     `json:"favorite"`
		OwnedFormats *[]string `json:"owned_formats"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if len(args.WorkIDs) == 0 {
		return nil, invalidParams("work_ids must be non-empty")
	}
	if len(args.WorkIDs) > maxBulkWorkIDs {
		return nil, invalidParams(fmt.Sprintf("work_ids exceeds maximum of %d", maxBulkWorkIDs))
	}
	actionIdx, err := parseEnum(args.Action, bulkActionNames[:], 0, "action")
	if err != nil {
		return nil, err
	}
	in := service.BulkEditInput{
		WorkIDs:         args.WorkIDs,
		Action:          service.BulkEditAction(bulkActionNames[actionIdx]),
		SingleBatchOnly: true,
	}
	switch in.Action {
	case service.BulkActionSetStatus:
		if args.Status == nil {
			return nil, invalidParams("status is required for set_status")
		}
		stIdx, err := parseEnum(*args.Status, statusNames[:], 0, "status")
		if err != nil {
			return nil, err
		}
		st := model.Status(stIdx)
		in.Status = &st
		if args.DNFKind != nil {
			dkIdx, err := parseEnum(*args.DNFKind, dnfKindNames[:], 0, "dnf_kind")
			if err != nil {
				return nil, err
			}
			in.DNFKind = model.DNFKind(dkIdx)
		}
		if st != model.StatusDNF && in.DNFKind != model.DNFUnspecified {
			return nil, invalidParams("dnf_kind is only valid when status is 'dnf'")
		}
	case service.BulkActionAddShelf, service.BulkActionRemoveShelf:
		if args.ShelfSlot == nil {
			return nil, invalidParams("shelf_slot is required for " + string(in.Action))
		}
		if *args.ShelfSlot < 0 || *args.ShelfSlot >= 64 {
			return nil, invalidParams("shelf_slot must be between 0 and 63")
		}
		in.ShelfSlot = *args.ShelfSlot
	case service.BulkActionSetFavorite:
		if args.Favorite == nil {
			return nil, invalidParams("favorite is required for set_favorite")
		}
		in.Favorite = args.Favorite
	case service.BulkActionAddOwnedFormat, service.BulkActionRemoveOwnedFormat:
		if args.OwnedFormats == nil {
			return nil, invalidParams("owned_formats is required for " + string(in.Action))
		}
		owned, err := parseOwnedFormats(*args.OwnedFormats)
		if err != nil {
			return nil, err
		}
		if owned == 0 {
			return nil, invalidParams("owned_formats must be non-empty for " + string(in.Action))
		}
		in.OwnedFormats = &owned
	case service.BulkActionSetOwnedFormats:
		if args.OwnedFormats == nil {
			return nil, invalidParams("owned_formats is required for set_owned_formats")
		}
		owned, err := parseOwnedFormats(*args.OwnedFormats)
		if err != nil {
			return nil, err
		}
		in.OwnedFormats = &owned
	case service.BulkActionRemoveBook, service.BulkActionRestoreBook:
	}
	res, err := s.svc.BulkEditBooks(user.ID, in)
	if err != nil {
		if errors.Is(err, service.ErrInvalid) && len(res.UnattemptedIDs) > 0 {
			return nil, errors.New("bulk edit exceeds single atomic batch limit (256 sub-ops or 16 MiB); split work_ids into smaller chunks and retry")
		}
		return nil, err
	}
	rejected := make([]map[string]any, 0, len(res.Rejected))
	for _, rej := range res.Rejected {
		rejected = append(rejected, map[string]any{
			"work_id": rej.WorkID,
			"reason":  rej.Reason,
		})
	}
	return map[string]any{
		"ok":                true,
		"batches":           res.Batches,
		"committed_count":   len(res.CommittedIDs),
		"rejected_count":    len(res.Rejected),
		"unattempted_count": len(res.UnattemptedIDs),
		"rejected":          rejected,
	}, nil
}

func (s *Server) handleStartReread(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID      uint32 `json:"work_id"`
		EditionID   uint32 `json:"edition_id"`
		StartedDate string `json:"started_date"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	started, err := parseDate(args.StartedDate)
	if err != nil {
		return nil, err
	}
	rt, err := s.svc.StartReRead(user.ID, args.WorkID, args.EditionID, started)
	if err != nil {
		return nil, err
	}
	ack := map[string]any{"ok": true, "work_id": rt.WorkID, "status": "reading"}
	if args.EditionID != 0 {
		ack["edition_id"] = args.EditionID
	}
	return ack, nil
}

func (s *Server) handleChangeEdition(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID    uint32 `json:"work_id"`
		EditionID uint32 `json:"edition_id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 || args.EditionID == 0 {
		return nil, invalidParams("work_id and edition_id are required")
	}
	b, err := s.svc.ChangeEdition(user.ID, args.WorkID, args.EditionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok": true, "work_id": b.WorkID, "edition_id": args.EditionID,
	}, nil
}

func (s *Server) handleLogProgress(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID    uint32  `json:"work_id"`
		Unit      string  `json:"unit"`
		Value     *uint32 `json:"value"`
		Note      string  `json:"note"`
		EditionID uint32  `json:"edition_id"`
		LoggedAt  int64   `json:"logged_at"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 || args.Value == nil {
		return nil, invalidParams("work_id, unit, and value are required")
	}
	if err := checkTextLen("note", args.Note, maxShortText); err != nil {
		return nil, err
	}
	idx, err := parseEnum(args.Unit, unitNames[:3], 0, "unit")
	if err != nil {
		return nil, err
	}
	p, err := s.svc.LogProgress(user.ID, args.WorkID, service.LogProgressInput{
		Unit: model.ProgressUnit(idx), Value: *args.Value, Note: args.Note, LoggedAt: args.LoggedAt, EditionID: args.EditionID,
	})
	if err != nil {
		return nil, err
	}
	return progressOut(p), nil
}

func (s *Server) handleAddNote(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID        uint32  `json:"work_id"`
		Text          string  `json:"text"`
		Kind          string  `json:"kind"`
		Location      string  `json:"location"`
		Page          *uint32 `json:"page"`
		Percent       *uint32 `json:"percent"`
		AudioSeconds  *uint32 `json:"audio_seconds"`
		AnchorUnit    *string `json:"anchor_unit"`
		AnchorValue   *uint32 `json:"anchor_value"`
		ReadThroughID uint32  `json:"read_through_id"`
		LoggedAt      int64   `json:"logged_at"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if err := checkTextLen("text", args.Text, service.MaxNoteTextBytes); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Text) == "" {
		return nil, invalidParams("text is required")
	}
	if err := checkTextLen("location", args.Location, service.MaxNoteLocationBytes); err != nil {
		return nil, err
	}
	in := service.AddNoteInput{
		WorkID:        args.WorkID,
		ReadThroughID: args.ReadThroughID,
		Location:      args.Location,
		Text:          args.Text,
		LoggedAt:      args.LoggedAt,
	}
	if strings.TrimSpace(args.Kind) != "" {
		idx, err := parseEnum(args.Kind, noteKindNames[:], 0, "kind")
		if err != nil {
			return nil, err
		}
		in.Kind = model.NoteKind(idx)
	}
	anchorForms := 0
	if args.Page != nil {
		anchorForms++
	}
	if args.Percent != nil {
		anchorForms++
	}
	if args.AudioSeconds != nil {
		anchorForms++
	}
	if args.AnchorUnit != nil || args.AnchorValue != nil {
		anchorForms++
	}
	if anchorForms > 1 {
		return nil, invalidParams("specify at most one anchor: page, percent, audio_seconds, or anchor_unit+anchor_value")
	}
	switch {
	case args.Page != nil:
		in.AnchorUnit, in.AnchorValue = model.UnitPages, *args.Page
	case args.Percent != nil:
		if *args.Percent > 100 {
			return nil, invalidParams("percent must be between 0 and 100")
		}
		in.AnchorUnit, in.AnchorValue = model.UnitPercent, *args.Percent
	case args.AudioSeconds != nil:
		in.AnchorUnit, in.AnchorValue = model.UnitAudioSeconds, *args.AudioSeconds
	case args.AnchorUnit != nil || args.AnchorValue != nil:
		if args.AnchorUnit == nil || args.AnchorValue == nil {
			return nil, invalidParams("anchor_unit and anchor_value must be provided together")
		}
		idx, err := parseEnum(*args.AnchorUnit, unitNames[:3], 0, "anchor_unit")
		if err != nil {
			return nil, err
		}
		u := model.ProgressUnit(idx)
		if u == model.UnitPercent && *args.AnchorValue > 100 {
			return nil, invalidParams("percent anchor_value must be between 0 and 100")
		}
		in.AnchorUnit, in.AnchorValue = u, *args.AnchorValue
	}
	entry, err := s.svc.AddNote(user.ID, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "work_id": entry.WorkID, "kind": noteKindNames[entry.Kind]}, nil
}

func (s *Server) handleUpdateReadThrough(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID        uint32          `json:"work_id"`
		ReadThroughID uint32          `json:"read_through_id"`
		EditionID     *uint32         `json:"edition_id"`
		DNFKind       *string         `json:"dnf_kind"`
		DNFPercent    *uint8          `json:"dnf_percent"`
		DNFPages      *uint32         `json:"dnf_pages"`
		DNFReason     *string         `json:"dnf_reason"`
		Translator    *string         `json:"translator"`
		Rating        json.RawMessage `json:"rating"`
		Reflection    *string         `json:"reflection"`
		StartedDate   *string         `json:"started_date"`
		EndedDate     *string         `json:"ended_date"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 || args.ReadThroughID == 0 {
		return nil, invalidParams("work_id and read_through_id are required")
	}
	var in service.ReadThroughPatch
	if args.EditionID != nil {
		if *args.EditionID == 0 {
			return nil, invalidParams("edition_id must be positive")
		}
		in.EditionID = args.EditionID
	}
	if args.DNFKind != nil {
		idx, err := parseEnum(*args.DNFKind, dnfKindNames[:], 0, "dnf_kind")
		if err != nil {
			return nil, err
		}
		dk := model.DNFKind(idx)
		in.DNFKind = &dk
	}
	if args.DNFPercent != nil {
		if *args.DNFPercent > 100 {
			return nil, invalidParams("dnf_percent must be between 0 and 100")
		}
		in.DNFPercent = args.DNFPercent
	}
	in.DNFPages = args.DNFPages
	if args.DNFReason != nil {
		if err := checkTextLen("dnf_reason", *args.DNFReason, service.MaxDNFReasonBytes); err != nil {
			return nil, err
		}
		in.DNFReason = args.DNFReason
	}
	var err error
	if in.Translator, err = validateTranslatorArg(args.Translator, "translator"); err != nil {
		return nil, err
	}
	if hasValue(args.Rating) {
		r, err := parseRating(args.Rating)
		if err != nil {
			return nil, err
		}
		in.Rating = &r
	}
	if args.Reflection != nil {
		if err := checkTextLen("reflection", *args.Reflection, service.MaxReflectionBytes); err != nil {
			return nil, err
		}
		in.Reflection = args.Reflection
	}
	if args.StartedDate != nil {
		d, err := parseDate(*args.StartedDate)
		if err != nil {
			return nil, err
		}
		in.StartedDate = &d
	}
	if args.EndedDate != nil {
		d, err := parseDate(*args.EndedDate)
		if err != nil {
			return nil, err
		}
		in.EndedDate = &d
	}
	rt, err := s.svc.UpdateReadThrough(user.ID, args.WorkID, args.ReadThroughID, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "work_id": args.WorkID, "read_through_id": rt.ID}, nil
}

func (s *Server) handleFinishBook(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID            uint32          `json:"work_id"`
		EditionID         uint32          `json:"edition_id"`
		StartedDate       string          `json:"started_date"`
		EndedDate         string          `json:"ended_date"`
		Rating            json.RawMessage `json:"rating"`
		ReadRating        json.RawMessage `json:"read_rating"`
		Reflection        *string         `json:"reflection"`
		ReviewText        *string         `json:"review_text"`
		ReviewHasSpoilers *bool           `json:"review_has_spoilers"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if args.ReviewText != nil {
		if err := checkTextLen("review_text", *args.ReviewText, maxLongText); err != nil {
			return nil, err
		}
	}
	if args.Reflection != nil {
		if err := checkTextLen("reflection", *args.Reflection, service.MaxReflectionBytes); err != nil {
			return nil, err
		}
	}
	var err error
	in := service.FinishBookInput{
		EditionID: args.EditionID, Reflection: args.Reflection,
		ReviewText: args.ReviewText, ReviewHasSpoilers: args.ReviewHasSpoilers,
	}
	if in.StartedDate, err = parseDate(args.StartedDate); err != nil {
		return nil, err
	}
	if in.EndedDate, err = parseDate(args.EndedDate); err != nil {
		return nil, err
	}
	if hasValue(args.Rating) {
		r, err := parseRating(args.Rating)
		if err != nil {
			return nil, err
		}
		in.Rating = &r
	}
	if hasValue(args.ReadRating) {
		rr, err := parseRating(args.ReadRating)
		if err != nil {
			return nil, err
		}
		in.ReadRating = &rr
	}
	b, _, err := s.svc.FinishBook(user.ID, args.WorkID, in)
	if err != nil {
		return nil, err
	}
	ack := map[string]any{"ok": true, "work_id": b.WorkID, "status": statusNames[b.Status]}
	if args.EditionID != 0 {
		ack["edition_id"] = args.EditionID
	}
	return ack, nil
}

func (s *Server) handleMarkDNF(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID     uint32          `json:"work_id"`
		EditionID  uint32          `json:"edition_id"`
		EndedDate  string          `json:"ended_date"`
		DNFKind    string          `json:"dnf_kind"`
		DNFPercent *uint8          `json:"dnf_percent"`
		DNFPages   uint32          `json:"dnf_pages"`
		DNFReason  string          `json:"dnf_reason"`
		ReadRating json.RawMessage `json:"read_rating"`
		Reflection *string         `json:"reflection"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	if err := checkTextLen("dnf_reason", args.DNFReason, service.MaxDNFReasonBytes); err != nil {
		return nil, err
	}
	if args.Reflection != nil {
		if err := checkTextLen("reflection", *args.Reflection, service.MaxReflectionBytes); err != nil {
			return nil, err
		}
	}
	ended, err := parseDate(args.EndedDate)
	if err != nil {
		return nil, err
	}
	in := service.MarkDNFInput{
		EditionID: args.EditionID, EndedDate: ended, DNFPages: args.DNFPages,
		DNFReason: args.DNFReason, Reflection: args.Reflection,
	}
	if args.DNFKind != "" {
		idx, err := parseEnum(args.DNFKind, dnfKindNames[:], 1, "dnf_kind")
		if err != nil {
			return nil, err
		}
		in.DNFKind = model.DNFKind(idx)
	}
	if args.DNFPercent != nil {
		if *args.DNFPercent > 100 {
			return nil, invalidParams("dnf_percent must be between 0 and 100")
		}
		in.DNFPercent = *args.DNFPercent
	}
	if hasValue(args.ReadRating) {
		rr, err := parseRating(args.ReadRating)
		if err != nil {
			return nil, err
		}
		in.ReadRating = &rr
	}
	b, _, err := s.svc.MarkDNF(user.ID, args.WorkID, in)
	if err != nil {
		return nil, err
	}
	ack := map[string]any{"ok": true, "work_id": b.WorkID, "status": statusNames[b.Status]}
	if args.EditionID != 0 {
		ack["edition_id"] = args.EditionID
	}
	return ack, nil
}

func (s *Server) handleRateAndReview(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		WorkID              uint32          `json:"work_id"`
		Rating              json.RawMessage `json:"rating"`
		ReviewText          *string         `json:"review_text"`
		ReviewHasSpoilers   *bool           `json:"review_has_spoilers"`
		PrivateNotes        *string         `json:"private_notes"`
		ContentWarningNote  *string         `json:"content_warning_note"`
		Translator          *string         `json:"translator"`
		Favorite            *bool           `json:"favorite"`
		FavoriteRank        *uint8          `json:"favorite_rank"`
		ProfileOverrideMask *uint8          `json:"profile_override_mask"`
		ProfileOverride     json.RawMessage `json:"profile_override"`
		ToneOverridden      *bool           `json:"tone_overridden"`
		ToneOverride        json.RawMessage `json:"tone_override"`
		ClearToneOverride   *bool           `json:"clear_tone_override"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.WorkID == 0 {
		return nil, invalidParams("work_id is required")
	}
	var in service.PatchBookInput
	if hasValue(args.Rating) {
		r, err := parseRating(args.Rating)
		if err != nil {
			return nil, err
		}
		in.Rating = &r
	}
	for _, tf := range []struct {
		name string
		val  *string
	}{
		{"review_text", args.ReviewText},
		{"private_notes", args.PrivateNotes},
		{"content_warning_note", args.ContentWarningNote},
	} {
		if tf.val != nil {
			if err := checkTextLen(tf.name, *tf.val, maxLongText); err != nil {
				return nil, err
			}
		}
	}
	var err error
	if in.Translator, err = validateTranslatorArg(args.Translator, "translator"); err != nil {
		return nil, err
	}
	if err := validateFavoriteArgs(args.Favorite, args.FavoriteRank); err != nil {
		return nil, err
	}
	in.Favorite = args.Favorite
	in.FavoriteRank = args.FavoriteRank
	in.ReviewText = args.ReviewText
	in.ReviewHasSpoilers = args.ReviewHasSpoilers
	in.PrivateNotes = args.PrivateNotes
	in.ContentWarningNote = args.ContentWarningNote
	var mergeProfile bool
	in.ProfileOverrideMask, in.ProfileOverride, mergeProfile, in.ToneOverridden, in.ToneOverride, in.ClearToneOverride, err =
		parseTaxonomyOverrideArgs(args.ProfileOverrideMask, args.ProfileOverride, args.ToneOverridden, args.ToneOverride, args.ClearToneOverride)
	if err != nil {
		return nil, err
	}
	if mergeProfile {
		in.ProfileOverrideMask, in.ProfileOverride, err = s.mergeProfileOverride(user.ID, args.WorkID, in.ProfileOverrideMask, in.ProfileOverride)
		if err != nil {
			return nil, err
		}
	}
	b, err := s.svc.PatchRateReviewAndOverrides(user.ID, args.WorkID, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "work_id": b.WorkID}, nil
}

func (s *Server) handleManageShelves(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Action      string  `json:"action"`
		Name        string  `json:"name"`
		Slot        *uint8  `json:"slot"`
		WorkID      uint32  `json:"work_id"`
		ShelvesMask *uint64 `json:"shelves_mask"`
		ShelfSlots  *[]int  `json:"shelf_slots"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	switch args.Action {
	case "create":
		if strings.TrimSpace(args.Name) == "" {
			return nil, invalidParams("name is required for create")
		}
		if err := checkTextLen("name", args.Name, maxShortText); err != nil {
			return nil, err
		}
		sh, err := s.svc.CreateShelf(user.ID, args.Name)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "slot": sh.Slot, "name": sh.Name}, nil
	case "rename":
		if args.Slot == nil || strings.TrimSpace(args.Name) == "" {
			return nil, invalidParams("slot and name are required for rename")
		}
		if err := checkTextLen("name", args.Name, maxShortText); err != nil {
			return nil, err
		}
		sh, err := s.svc.RenameShelf(user.ID, *args.Slot, args.Name)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "slot": sh.Slot, "name": sh.Name}, nil
	case "delete":
		if args.Slot == nil {
			return nil, invalidParams("slot is required for delete")
		}
		if err := s.svc.DeleteShelf(user.ID, *args.Slot); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "deleted": true, "slot": *args.Slot}, nil
	case "set_book_shelves":
		if args.WorkID == 0 || (args.ShelvesMask == nil) == (args.ShelfSlots == nil) {
			return nil, invalidParams("work_id and exactly one of shelves_mask or shelf_slots are required")
		}
		var mask uint64
		var err error
		if args.ShelvesMask != nil {
			mask = *args.ShelvesMask
		} else if mask, err = slotsToMask(*args.ShelfSlots); err != nil {
			return nil, err
		}
		b, err := s.svc.SetBookShelves(user.ID, args.WorkID, mask)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "work_id": b.WorkID}, nil
	default:
		return nil, invalidParams("unknown shelf action: " + args.Action)
	}
}

func (s *Server) handleSaveSmartShelf(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		ID                uint32          `json:"id"`
		Name              string          `json:"name"`
		Status            string          `json:"status"`
		ShelfSlot         *int            `json:"shelf_slot"`
		Format            string          `json:"format"`
		YearFinished      int             `json:"year_finished"`
		GenreThemeInclude []string        `json:"genre_theme_include"`
		GenreThemeExclude []string        `json:"genre_theme_exclude"`
		ProfileInclude    json.RawMessage `json:"profile_include"`
		ProfileExclude    json.RawMessage `json:"profile_exclude"`
		ToneInclude       []string        `json:"tone_include"`
		ToneExclude       []string        `json:"tone_exclude"`
		TaxonomyFlags     json.RawMessage `json:"taxonomy_flags"`
		MinRating         json.RawMessage `json:"min_rating"`
		MaxRating         json.RawMessage `json:"max_rating"`
		OwnedOnly         bool            `json:"owned_only"`
		FavoriteOnly      bool            `json:"favorite_only"`
		MinPages          uint32          `json:"min_pages"`
		MaxPages          uint32          `json:"max_pages"`
		MinPubYear        int16           `json:"min_pub_year"`
		MaxPubYear        int16           `json:"max_pub_year"`
		Era               string          `json:"era"`
		Author            string          `json:"author"`
		Series            string          `json:"series"`
		Contributor       string          `json:"contributor"`
		DNFKind           string          `json:"dnf_kind"`
		AbridgedFilter    string          `json:"abridged_filter"`
		Language          string          `json:"language"`
		MinAudioSeconds   uint32          `json:"min_audio_seconds"`
		MaxAudioSeconds   uint32          `json:"max_audio_seconds"`
		HasNotes          bool            `json:"has_notes"`
		HasQuote          bool            `json:"has_quote"`
		Query             string          `json:"query"`
		Sort              string          `json:"sort"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.YearFinished < 0 || args.YearFinished > 9999 {
		return nil, invalidParams("year_finished must be between 0 and 9999")
	}
	if err := checkTextLen("contributor", args.Contributor, maxContributorLen); err != nil {
		return nil, err
	}
	if err := checkTextLen("language", args.Language, 32); err != nil {
		return nil, err
	}
	slot := -1
	if args.ShelfSlot != nil {
		if *args.ShelfSlot < -1 || *args.ShelfSlot >= 64 {
			return nil, invalidParams("shelf_slot must be between -1 and 63")
		}
		slot = *args.ShelfSlot
	}
	df, err := parseDiscoveryFilters(discoveryFilterArgs{
		Format:            args.Format,
		GenreThemeInclude: args.GenreThemeInclude,
		GenreThemeExclude: args.GenreThemeExclude,
		ProfileInclude:    args.ProfileInclude,
		ProfileExclude:    args.ProfileExclude,
		ToneInclude:       args.ToneInclude,
		ToneExclude:       args.ToneExclude,
		TaxonomyFlags:     args.TaxonomyFlags,
	})
	if err != nil {
		return nil, err
	}
	minPubYear, maxPubYear, err := parseEraAndYearRange(args.Era, args.MinPubYear, args.MaxPubYear)
	if err != nil {
		return nil, err
	}
	shelf := model.SmartShelf{
		ID:                args.ID,
		Name:              args.Name,
		ShelfSlot:         int8(slot),
		Format:            df.Format,
		YearFinished:      uint16(args.YearFinished),
		GenreThemeInclude: uint32(df.GenreThemeInclude),
		GenreThemeExclude: uint32(df.GenreThemeExclude),
		ProfileInclude:    df.ProfileInclude,
		ProfileExclude:    df.ProfileExclude,
		ToneInclude:       df.ToneInclude,
		ToneExclude:       df.ToneExclude,
		TaxonomyFlags:     df.TaxonomyFlags,
		OwnedOnly:         args.OwnedOnly,
		FavoriteOnly:      args.FavoriteOnly,
		MinPages:          args.MinPages,
		MaxPages:          args.MaxPages,
		MinPubYear:        minPubYear,
		MaxPubYear:        maxPubYear,
		Author:            args.Author,
		Series:            args.Series,
		Contributor:       args.Contributor,
		Language:          args.Language,
		MinAudioSeconds:   args.MinAudioSeconds,
		MaxAudioSeconds:   args.MaxAudioSeconds,
		HasNotes:          args.HasNotes,
		HasQuote:          args.HasQuote,
		Query:             args.Query,
		Sort:              args.Sort,
	}
	if args.Status != "" {
		idx, err := parseEnum(args.Status, statusNames[:], 0, "status")
		if err != nil {
			return nil, err
		}
		shelf.HasStatus = true
		shelf.Status = model.Status(idx)
	}
	if args.DNFKind != "" {
		idx, err := parseEnum(args.DNFKind, dnfKindNames[:], 1, "dnf_kind")
		if err != nil {
			return nil, err
		}
		shelf.DNFKind = model.DNFKind(idx)
	}
	if args.AbridgedFilter != "" {
		af, ok := model.ParseAbridgedFilter(args.AbridgedFilter)
		if !ok {
			return nil, invalidParams(fmt.Sprintf("invalid abridged_filter: %q", args.AbridgedFilter))
		}
		shelf.AbridgedFilter = af
	}
	if hasValue(args.MinRating) {
		if shelf.MinRating, err = parseRating(args.MinRating); err != nil {
			return nil, err
		}
	}
	if hasValue(args.MaxRating) {
		if shelf.MaxRating, err = parseRating(args.MaxRating); err != nil {
			return nil, err
		}
	}
	if !model.ValidSmartShelfSort(shelf.Sort) {
		return nil, invalidParams(fmt.Sprintf("invalid sort: %q", shelf.Sort))
	}
	saved, err := s.svc.SaveSmartShelf(user.ID, shelf)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "id": saved.ID}, nil
}

func (s *Server) handleDeleteSmartShelf(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		ID uint32 `json:"id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID == 0 {
		return nil, invalidParams("id is required")
	}
	if err := s.svc.DeleteSmartShelf(user.ID, args.ID); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "deleted": true, "id": args.ID}, nil
}

func (s *Server) handleUpdateGoals(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Goals *[]struct {
			Year         uint16 `json:"year"`
			Books        uint16 `json:"books"`
			Pages        uint32 `json:"pages"`
			AudioMinutes uint32 `json:"audio_minutes"`
		} `json:"goals"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Goals == nil {
		return nil, invalidParams("goals array is required")
	}
	if len(*args.Goals) > maxGoals {
		return nil, invalidParams(fmt.Sprintf("goals exceeds maximum count of %d", maxGoals))
	}
	goals := make([]model.YearlyGoal, 0, len(*args.Goals))
	seen := make(map[uint16]bool, len(*args.Goals))
	for _, g := range *args.Goals {
		yg := model.YearlyGoal{
			Year: g.Year, Books: g.Books, Pages: g.Pages, AudioMinutes: g.AudioMinutes,
		}
		if err := yg.Validate(); err != nil {
			return nil, invalidParams(err.Error())
		}
		if seen[yg.Year] {
			return nil, invalidParams(fmt.Sprintf("duplicate goal year: %d", yg.Year))
		}
		seen[yg.Year] = true
		goals = append(goals, yg)
	}
	if err := s.svc.UpdateGoals(user.ID, goals); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "count": len(goals)}, nil
}

func (s *Server) handleListShareLinks(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct{}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	links, err := s.svc.ListShareLinks(user.ID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(links))
	for _, l := range links {
		out = append(out, shareLinkOut(l))
	}
	return map[string]any{"share_links": out}, nil
}

func (s *Server) handleCreateShareLink(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		Kind       string `json:"kind"`
		Year       int    `json:"year"`
		Month      int    `json:"month"`
		Title      string `json:"title"`
		ShowHandle bool   `json:"show_handle"`
		ExpiresAt  int64  `json:"expires_at"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	kindVal, err := parseEnum(args.Kind, shareKindNames[:], 1, "kind")
	if err != nil {
		return nil, err
	}
	kind := model.ShareKind(kindVal)
	if args.Year < 0 || args.Year > 9999 {
		return nil, invalidParams("year must be between 0 and 9999")
	}
	if args.Month < 0 || args.Month > 12 {
		return nil, invalidParams("month must be between 0 and 12")
	}
	switch kind {
	case model.ShareKindWrapYear:
		if args.Year == 0 || args.Month != 0 {
			return nil, invalidParams("wrap_year requires year (1-9999) and month 0")
		}
	case model.ShareKindWrapMonth:
		if args.Year == 0 || args.Month < 1 || args.Month > 12 {
			return nil, invalidParams("wrap_month requires year (1-9999) and month (1-12)")
		}
	case model.ShareKindFavorites:
		if args.Year != 0 || args.Month != 0 {
			return nil, invalidParams("favorites must omit year and month")
		}
	}
	title := strings.TrimSpace(args.Title)
	if err := checkTextLen("title", title, model.MaxShareTitleBytes); err != nil {
		return nil, err
	}
	if strings.ContainsAny(title, "\x00\r\n") {
		return nil, invalidParams("title must not contain control characters")
	}
	if args.ExpiresAt < 0 {
		return nil, invalidParams("expires_at must be non-negative")
	}
	baseURL := s.getBaseURL()
	if baseURL == "" {
		return nil, errors.New("canonical BaseURL is not configured")
	}
	link, rawToken, err := s.svc.CreateShareLink(user.ID, service.CreateShareLinkInput{
		Kind:       kind,
		Year:       uint16(args.Year),
		Month:      uint8(args.Month),
		Title:      title,
		ShowHandle: args.ShowHandle,
		ExpiresAt:  args.ExpiresAt,
	})
	if err != nil {
		return nil, err
	}
	out := shareLinkOut(link)
	out["url"] = baseURL + "/s/" + rawToken
	return out, nil
}

func (s *Server) handleRevokeShareLink(_ context.Context, user model.User, raw json.RawMessage) (any, error) {
	var args struct {
		ID uint32 `json:"id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID == 0 {
		return nil, invalidParams("id must be greater than 0")
	}
	if err := s.svc.RevokeShareLink(user.ID, args.ID); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "id": args.ID}, nil
}

// --- Parsing & formatting helpers ---

func hasValue(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && !bytes.Equal(t, nullID)
}

func checkTextLen(field, s string, limit int) error {
	if len(s) > limit {
		return invalidParams(fmt.Sprintf("%s exceeds maximum length of %d bytes", field, limit))
	}
	return nil
}

func validateFavoriteArgs(favorite *bool, favoriteRank *uint8) error {
	if favoriteRank != nil && *favoriteRank > model.MaxPinnedFavorites {
		return invalidParams(fmt.Sprintf("favorite_rank must be between 0 and %d", model.MaxPinnedFavorites))
	}
	if favorite != nil && !*favorite && favoriteRank != nil && *favoriteRank > 0 {
		return invalidParams("cannot set favorite_rank > 0 when favorite is false")
	}
	return nil
}

func classificationSourceName(s model.ClassificationSource) string {
	switch s {
	case model.ClassificationAIInferred:
		return "ai_inferred"
	case model.ClassificationCommunity:
		return "community"
	case model.ClassificationCurated:
		return "curated"
	default:
		return "none"
	}
}

func parseEnum(val string, names []string, start int, kind string) (int, error) {
	v := strings.ToLower(strings.TrimSpace(val))
	for i := start; i < len(names); i++ {
		if v == names[i] {
			return i, nil
		}
	}
	return 0, invalidParams(fmt.Sprintf("invalid %s: %q", kind, val))
}

func parseOwnedFormats(list []string) (model.OwnedFormats, error) {
	var mask model.OwnedFormats
	for _, raw := range list {
		v, ok := strings.ToLower(strings.TrimSpace(raw)), false
		for _, e := range ownedNames {
			if v == e.name {
				mask, ok = mask|e.bit, true
				break
			}
		}
		if !ok {
			return 0, invalidParams(fmt.Sprintf("invalid owned format: %q", raw))
		}
	}
	return mask, nil
}

func parseRating(raw json.RawMessage) (model.Rating, error) {
	t, text := bytes.TrimSpace(raw), ""
	if len(t) > 0 && t[0] == '"' {
		if err := json.Unmarshal(t, &text); err != nil {
			return 0, invalidParams("invalid rating")
		}
	} else {
		var n json.Number
		if err := json.Unmarshal(t, &n); err != nil {
			return 0, invalidParams("invalid rating")
		}
		text = n.String()
	}
	r, err := model.ParseRating(text)
	if err != nil {
		return 0, invalidParams(err.Error())
	}
	return r, nil
}

func parseDate(s string) (model.Date, error) {
	if s = strings.TrimSpace(s); s == "" {
		return 0, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0, invalidParams(fmt.Sprintf("invalid date %q: expected YYYY-MM-DD", s))
	}
	y, m, d := t.Date()
	date := model.Date(y*10000 + int(m)*100 + d)
	if !date.Valid() {
		return 0, invalidParams(fmt.Sprintf("invalid date: %q", s))
	}
	return date, nil
}

func parseShelves(raw json.RawMessage) (uint64, error) {
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '[' {
		var slots []int
		if err := json.Unmarshal(t, &slots); err != nil {
			return 0, invalidParams("invalid shelves array")
		}
		return slotsToMask(slots)
	}
	var mask uint64
	if err := json.Unmarshal(t, &mask); err != nil {
		return 0, invalidParams("invalid shelves mask")
	}
	return mask, nil
}

func slotsToMask(slots []int) (uint64, error) {
	var mask uint64
	for _, s := range slots {
		if s < 0 || s >= 64 {
			return 0, invalidParams("shelf slot must be between 0 and 63")
		}
		mask |= uint64(1) << s
	}
	return mask, nil
}

func maskSlots(mask uint64) []int {
	slots := make([]int, 0)
	for i := range 64 {
		if mask&(uint64(1)<<i) != 0 {
			slots = append(slots, i)
		}
	}
	return slots
}

func ownedStrings(v model.OwnedFormats) []string {
	out := make([]string, 0)
	for _, e := range ownedNames {
		if v&e.bit != 0 {
			out = append(out, e.name)
		}
	}
	return out
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func coverHex(sum [32]byte) string {
	if sum == [32]byte{} {
		return ""
	}
	return hex.EncodeToString(sum[:])
}

func shareLinkOut(l service.ShareLinkView) map[string]any {
	return map[string]any{
		"id":          l.ID,
		"kind":        l.Kind.String(),
		"year":        l.Year,
		"month":       l.Month,
		"title":       l.Title,
		"show_handle": l.ShowHandle,
		"created_at":  l.CreatedAt,
		"expires_at":  l.ExpiresAt,
		"rev":         l.Rev,
	}
}

func shelvesOut(shelves []model.UserShelf) []map[string]any {
	out := make([]map[string]any, 0, len(shelves))
	for _, sh := range shelves {
		out = append(out, map[string]any{"slot": sh.Slot, "name": sh.Name})
	}
	return out
}

func editionOut(e model.Edition) map[string]any {
	contribs := make([]map[string]any, 0, len(e.Contributors))
	for _, c := range e.Contributors {
		contribs = append(contribs, map[string]any{"name": c.Name, "role": c.Role})
	}
	return map[string]any{
		"id": e.ID, "work_id": e.WorkID, "title": e.Title, "format": formatNames[e.Format],
		"abridged": e.Abridged.String(),
		"isbn13":   e.ISBN13, "isbn10": e.ISBN10, "asin": e.ASIN, "openlibrary_key": e.OpenLibraryKey,
		"goodreads_id": e.GoodreadsID, "page_count": e.PageCount, "audio_seconds": e.AudioSeconds,
		"publisher": e.Publisher, "publish_year": e.PublishYear, "language": e.Language,
		"cover_sha256": coverHex(e.CoverSHA256), "openlibrary_cover_id": e.OpenLibraryCoverID,
		"contributors": contribs,
	}
}

func readingProfileOut(p model.ReadingProfile) map[string]string {
	return map[string]string{
		"demand":           p.AxisString(model.AxisDemand),
		"pace":             p.AxisString(model.AxisPace),
		"continuity":       p.AxisString(model.AxisContinuity),
		"emotional_weight": p.AxisString(model.AxisEmotionalWeight),
	}
}

func profileFilterOut(mask uint16) []string {
	out := make([]string, 0)
	for a := range model.ProfileAxis(4) {
		if mask&model.ProfileFilterBit(a, model.AxisUnknown) != 0 {
			out = append(out, a.String()+":unknown")
		}
		if mask&model.ProfileFilterBit(a, model.AxisExtremeA) != 0 {
			out = append(out, model.FormatAxisValue(a, model.AxisExtremeA))
		}
		if mask&model.ProfileFilterBit(a, model.AxisExtremeB) != 0 {
			out = append(out, model.FormatAxisValue(a, model.AxisExtremeB))
		}
	}
	return out
}

func userBookOut(b model.UserBook) map[string]any {
	return map[string]any{
		"id": b.ID, "work_id": b.WorkID, "edition_id": b.EditionID, "status": statusNames[b.Status],
		"format_override": formatNames[b.FormatOverride],
		"rating":          b.Rating.String(), "rating_value": b.Rating, "shelves": b.Shelves, "shelf_slots": maskSlots(b.Shelves),
		"owned_formats":         ownedStrings(b.OwnedFormats),
		"profile_override_mask": b.ProfileOverrideMask,
		"profile_override":      readingProfileOut(b.ProfileOverride),
		"tone_overridden":       b.ToneOverridden,
		"tone_override":         orEmpty(b.ToneOverride.Names()),
		"review_has_spoilers":   b.ReviewHasSpoilers, "favorite": b.Favorite, "favorite_rank": b.FavoriteRank,
		"added_at": b.AddedAt, "updated_at": b.UpdatedAt,
	}
}

func readOut(r model.ReadThrough) map[string]any {
	return map[string]any{
		"id": r.ID, "edition_id": r.EditionID, "outcome": outNames[r.Outcome],
		"dnf_kind": r.DNFKind.String(), "rating": r.Rating.String(), "rating_value": r.Rating,
		"started_date": r.StartedDate.String(), "ended_date": r.EndedDate.String(),
		"dnf_percent": r.DNFPercent, "dnf_pages": r.DNFPages,
		"reflection": r.Reflection,
	}
}

func progressOut(p service.ProgressResult) map[string]any {
	out := map[string]any{
		"id": p.ID, "read_through_id": p.ReadThroughID, "logged_at": p.LoggedAt, "unit": p.Unit.String(),
		"value": p.Value, "note": p.Note, "note_kind": p.NoteKind.String(), "location": p.Location,
		"estimated_percent": p.EstimatedPercent,
		"estimated_pages":   p.EstimatedPages, "auto_finished": p.AutoFinished,
	}
	if p.Unit == model.UnitAnnotation && (p.Value > 0 || p.AnchorUnit != model.UnitPages) {
		out["anchor_unit"] = p.AnchorUnit.String()
	}
	return out
}

func journalBookOut(b service.JournalBook) map[string]any {
	return map[string]any{
		"work_id": b.WorkID, "edition_id": b.EditionID, "read_through_id": b.ReadThroughID,
		"title": b.Title, "authors": orEmpty(b.Authors), "work_year": b.WorkYear,
		"cover_sha256": coverHex(b.CoverSHA256), "openlibrary_cover_id": b.OpenLibraryCoverID,
		"format": formatNames[b.Format], "rating": b.Rating.String(), "rating_value": b.Rating,
		"pages": b.Pages, "audio_minutes": b.AudioMinutes,
		"started_date": b.StartedDate.String(), "ended_date": b.EndedDate.String(),
		"days_to_finish": b.DaysToFinish,
	}
}

func ratingHistOut(h [21]uint32) map[string]uint32 {
	out := map[string]uint32{}
	for i := 1; i < len(h); i++ {
		if h[i] != 0 {
			out[model.Rating(i).String()] = h[i]
		}
	}
	return out
}

func goalProgressOut(gp *service.GoalProgress) any {
	if gp == nil {
		return nil
	}
	return map[string]any{
		"year": gp.Target.Year, "target_books": gp.Target.Books, "target_pages": gp.Target.Pages,
		"target_audio_minutes": gp.Target.AudioMinutes, "books_finished": gp.BooksFinished,
		"pages": gp.Pages, "audio_minutes": gp.AudioMinutes,
	}
}

func statsOut(st service.StatsView) map[string]any {
	monthly := make([]map[string]any, len(st.Monthly))
	for i, m := range st.Monthly {
		monthly[i] = map[string]any{"month": int(m.Month), "books_finished": m.BooksFinished, "pages": m.Pages, "audio_minutes": m.AudioMinutes}
	}
	heatmap := make([]map[string]any, len(st.Heatmap))
	for i, d := range st.Heatmap {
		heatmap[i] = map[string]any{"date": d.Date.String(), "activity": d.Activity, "books_finished": d.BooksFinished, "pages": d.Pages, "audio_minutes": d.AudioMinutes}
	}
	kinds := map[string]uint32{}
	if st.KindCounts[0] != 0 {
		kinds["fiction"] = st.KindCounts[0]
	}
	if st.KindCounts[1] != 0 {
		kinds["nonfiction"] = st.KindCounts[1]
	}
	genres := map[string]uint32{}
	for i, c := range st.GenreThemeCounts {
		if c != 0 {
			if n := (model.GenreThemeMask(1) << i).Names(); len(n) == 1 {
				genres[n[0]] = c
			}
		}
	}
	tones := map[string]uint32{}
	for i, c := range st.ToneCounts {
		if c != 0 && i < len(toneNames) {
			tones[toneNames[i]] = c
		}
	}
	profiles := map[string]map[string]uint32{}
	for a := range model.ProfileAxis(4) {
		c := st.ProfileCounts[a]
		profiles[a.String()] = map[string]uint32{
			"unknown": c.Unknown,
			model.FormatAxisValue(a, model.AxisExtremeA): c.ExtremeA,
			model.FormatAxisValue(a, model.AxisExtremeB): c.ExtremeB,
		}
	}
	formats := map[string]uint32{}
	for i, c := range st.FormatCounts {
		if c != 0 {
			formats[formatNames[i]] = c
		}
	}
	years := st.AvailableYears
	if years == nil {
		years = []int{}
	}
	return map[string]any{
		"books_finished": st.BooksFinished, "pages": st.Pages, "audio_minutes": st.AudioMinutes,
		"tbr_count": st.TBRCount, "reading_count": st.ReadingCount, "paused_count": st.PausedCount,
		"dnf_count": st.DNFCount, "soft_dnf_count": st.SoftDNFCount, "hard_dnf_count": st.HardDNFCount,
		"owned_count": st.OwnedCount, "favorite_count": st.FavoriteCount,
		"unclassified_count": st.UnclassifiedCount,
		"avg_days_to_finish": st.AvgDaysToFinish,
		"average_rating":     st.AverageRating, "rated_count": st.RatedCount,
		"rating_histogram": ratingHistOut(st.RatingHistogram),
		"kind_counts":      kinds, "genre_theme_counts": genres,
		"tone_counts": tones, "profile_counts": profiles,
		"format_counts": formats, "monthly": monthly, "heatmap": heatmap,
		"goal_progress": goalProgressOut(st.GoalProgress), "available_years": years,
	}
}
