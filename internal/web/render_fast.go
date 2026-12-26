package web

import (
	"bytes"
	"net/http"
	"strconv"
	"sync"

	"hashbooks/internal/model"
)

const (
	defaultShelfPageSize = 48
	maxShelfShowAll      = 2000
	shelfBufInitCap      = 48 << 10
	shelfSpillThreshold  = 64 << 10
	maxPooledShelfBuf    = 256 << 10
)

var shelfBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, shelfBufInitCap))
	},
}

type shelfQueryParams struct {
	Smart      string
	Q          string
	Status     string
	Shelf      string
	Format     string
	Year       string
	Mood       string
	Pace       string
	Focus      string
	Genre      string
	MinRating  string
	MaxRating  string
	Owned      string
	MinPages   string
	MaxPages   string
	MinPubYear string
	MaxPubYear string
	Author     string
	Series     string
	Sort       string
	Show       string
}

type shelfPageData struct {
	User            model.User
	LogoutCSRF      string
	SmartCreateCSRF string
	SmartDeleteCSRF string
	FlashMsg        string
	FlashErr        string
	Cards           []shelfCard
	Total           int
	ShownCount      int
	Page            int
	TotalPages      int
	PageSize        int
	ShowAll         bool
	ShowAllCapped   bool
	IsTrash         bool
	Tabs            []statusTab
	Shelves         []model.UserShelf
	SmartShelves    []model.SmartShelf
	ActiveSmartID   uint32
	ActiveSmartName string
	Years           []int
	Moods           []string
	Genres          []string
	Formats         []optionItem
	Paces           []optionItem
	Focuses         []optionItem
	Sorts           []optionItem
	Params          shelfQueryParams
	HasAnyFilters   bool
	StrictZeroJS    bool
}

var (
	allRatingFilterOptions = []optionItem{
		{"20", "5★"},
		{"18", "4.5★+"},
		{"16", "4★+"},
		{"12", "3★+"},
	}
)

type lengthOption struct {
	Min   string
	Max   string
	Label string
}

var allLengthFilterOptions = []lengthOption{
	{"", "249", "Short (<250p)"},
	{"250", "500", "Medium (250–500p)"},
	{"500", "", "Long (500p+)"},
	{"700", "", "Doorstoppers (700p+)"},
}

func appendQueryParam(buf *bytes.Buffer, first *bool, k, v string) {
	if v == "" {
		return
	}
	if *first {
		buf.WriteByte('?')
		*first = false
	} else {
		buf.WriteString("&amp;")
	}
	buf.WriteString(k)
	buf.WriteByte('=')
	writeQueryEscaped(buf, v)
}

func appendQueryParamInt(buf *bytes.Buffer, first *bool, k string, v int64) {
	if *first {
		buf.WriteByte('?')
		*first = false
	} else {
		buf.WriteString("&amp;")
	}
	buf.WriteString(k)
	buf.WriteByte('=')
	writeInt(buf, v)
}

func writeShelfHref(buf *bytes.Buffer, p shelfQueryParams, overrideKey, overrideVal string, page int) {
	writeShelfHrefBase(buf, p, overrideKey, overrideVal, "", "", page)
}

func writeShelfHrefPair(buf *bytes.Buffer, p shelfQueryParams, k1, v1, k2, v2 string) {
	writeShelfHrefBase(buf, p, k1, v1, k2, v2, 0)
}

func writeShelfHrefBase(buf *bytes.Buffer, p shelfQueryParams, k1, v1, k2, v2 string, page int) {
	buf.WriteString("/shelf")
	first := true
	pick := func(k, cur string) string {
		if k == k1 {
			return v1
		}
		if k == k2 {
			return v2
		}
		return cur
	}
	// Editing any filter leaves the saved smart-shelf view so the change takes effect.
	if k1 != "" && k1 != "sort" && k1 != "show" && k1 != "smart" {
		if k1 != "page" {
			p.Smart = ""
		}
		if p.Show == "removed" {
			p.Show = ""
		}
	}
	if p.Smart != "" && k1 == "" && page >= 1 {
		appendQueryParam(buf, &first, "smart", p.Smart)
		if p.Sort != "" {
			appendQueryParam(buf, &first, "sort", p.Sort)
		}
		if p.Show != "" {
			appendQueryParam(buf, &first, "show", p.Show)
		}
		if page > 1 {
			appendQueryParamInt(buf, &first, "page", int64(page))
		}
		return
	}
	if p.Smart != "" && (k1 == "sort" || k1 == "show") {
		appendQueryParam(buf, &first, "smart", p.Smart)
		appendQueryParam(buf, &first, "sort", pick("sort", p.Sort))
		appendQueryParam(buf, &first, "show", pick("show", p.Show))
		return
	}
	appendQueryParam(buf, &first, "status", pick("status", p.Status))
	appendQueryParam(buf, &first, "q", pick("q", p.Q))
	appendQueryParam(buf, &first, "shelf", pick("shelf", p.Shelf))
	appendQueryParam(buf, &first, "format", pick("format", p.Format))
	appendQueryParam(buf, &first, "year", pick("year", p.Year))
	appendQueryParam(buf, &first, "mood", pick("mood", p.Mood))
	appendQueryParam(buf, &first, "pace", pick("pace", p.Pace))
	appendQueryParam(buf, &first, "focus", pick("focus", p.Focus))
	appendQueryParam(buf, &first, "genre", pick("genre", p.Genre))
	appendQueryParam(buf, &first, "min_rating", pick("min_rating", p.MinRating))
	appendQueryParam(buf, &first, "max_rating", pick("max_rating", p.MaxRating))
	appendQueryParam(buf, &first, "owned", pick("owned", p.Owned))
	appendQueryParam(buf, &first, "min_pages", pick("min_pages", p.MinPages))
	appendQueryParam(buf, &first, "max_pages", pick("max_pages", p.MaxPages))
	appendQueryParam(buf, &first, "min_pub_year", pick("min_pub_year", p.MinPubYear))
	appendQueryParam(buf, &first, "max_pub_year", pick("max_pub_year", p.MaxPubYear))
	appendQueryParam(buf, &first, "author", pick("author", p.Author))
	appendQueryParam(buf, &first, "series", pick("series", p.Series))
	appendQueryParam(buf, &first, "sort", pick("sort", p.Sort))
	appendQueryParam(buf, &first, "show", pick("show", p.Show))
	if page > 1 {
		appendQueryParamInt(buf, &first, "page", int64(page))
	}
}

func writeHiddenInput(buf *bytes.Buffer, name, val string) {
	if val == "" {
		return
	}
	buf.WriteString(`<input type="hidden" name="`)
	buf.WriteString(name)
	buf.WriteString(`" value="`)
	writeEscapedHTML(buf, val)
	buf.WriteString(`">`)
}

func writeFilterMenu(buf *bytes.Buffer, label, activeLabel, paramKey, activeVal, anyLabel string, p shelfQueryParams, opts []optionItem) {
	buf.WriteString(`<details class="filter-menu`)
	if activeVal != "" {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>`)
	writeEscapedHTML(buf, label)
	if activeVal != "" && activeLabel != "" {
		buf.WriteString(`: `)
		writeEscapedHTML(buf, activeLabel)
	}
	buf.WriteString(`</summary><div class="filter-menu-panel" role="menu">`)
	if anyLabel != "" {
		buf.WriteString(`<a class="filter-menu-item`)
		if activeVal == "" {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHref(buf, p, paramKey, "", 0)
		buf.WriteString(`">`)
		writeEscapedHTML(buf, anyLabel)
		buf.WriteString(`</a>`)
	}
	for _, opt := range opts {
		buf.WriteString(`<a class="filter-menu-item`)
		if activeVal == opt.Value {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHref(buf, p, paramKey, opt.Value, 0)
		buf.WriteString(`">`)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`</a>`)
	}
	buf.WriteString(`</div></details>`)
}

func writeLengthFilterMenu(buf *bytes.Buffer, p shelfQueryParams) {
	active := p.MinPages != "" || p.MaxPages != ""
	activeLabel := ""
	for _, opt := range allLengthFilterOptions {
		if p.MinPages == opt.Min && p.MaxPages == opt.Max {
			activeLabel = opt.Label
			break
		}
	}
	if active && activeLabel == "" {
		switch {
		case p.MinPages != "" && p.MaxPages != "":
			activeLabel = p.MinPages + "–" + p.MaxPages + "p"
		case p.MinPages != "":
			activeLabel = p.MinPages + "p+"
		default:
			activeLabel = "≤" + p.MaxPages + "p"
		}
	}
	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Length`)
	if activeLabel != "" {
		buf.WriteString(`: `)
		writeEscapedHTML(buf, activeLabel)
	}
	buf.WriteString(`</summary><div class="filter-menu-panel" role="menu">`)
	buf.WriteString(`<a class="filter-menu-item`)
	if !active {
		buf.WriteString(` is-active`)
	}
	buf.WriteString(`" href="`)
	writeShelfHrefPair(buf, p, "min_pages", "", "max_pages", "")
	buf.WriteString(`">Any length</a>`)
	for _, opt := range allLengthFilterOptions {
		buf.WriteString(`<a class="filter-menu-item`)
		if p.MinPages == opt.Min && p.MaxPages == opt.Max {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "min_pages", opt.Min, "max_pages", opt.Max)
		buf.WriteString(`">`)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`</a>`)
	}
	buf.WriteString(`</div></details>`)
}

func activeOptionLabel(opts []optionItem, val string) string {
	for _, opt := range opts {
		if opt.Value == val {
			return opt.Label
		}
	}
	return val
}

func writeFilterChip(buf *bytes.Buffer, p shelfQueryParams, label, val, k1, k2 string) {
	buf.WriteString(`<a class="filter-chip" href="`)
	writeShelfHrefPair(buf, p, k1, "", k2, "")
	buf.WriteString(`"><span>`)
	writeEscapedHTML(buf, label)
	if val != "" {
		buf.WriteString(`: `)
		writeEscapedHTML(buf, val)
	}
	buf.WriteString(`</span> <span aria-hidden="true">&times;</span></a>`)
}

// renderShelfFast writes the entire /shelf HTML page using a pooled bytes.Buffer
// and direct typed writes — zero html/template reflection, zero per-book fmt.Fprintf.
func renderShelfFast(w http.ResponseWriter, data *shelfPageData) {
	buf := shelfBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledShelfBuf {
			buf.Reset()
			shelfBufPool.Put(buf)
		}
	}()

	p := data.Params

	buf.WriteString(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
  <meta name="theme-color" content="#2C5530">
  <meta name="apple-mobile-web-app-capable" content="yes">
  <meta name="apple-mobile-web-app-status-bar-style" content="default">
  <title>Shelf — HashBooks</title>
  <link rel="manifest" href="/manifest.webmanifest">
  <link rel="icon" type="image/svg+xml" href="/static/icon.svg">
  <link rel="apple-touch-icon" href="/static/icon.svg">
  <link rel="stylesheet" href="/static/app.css">
`)
	if !data.StrictZeroJS {
		buf.WriteString("  <script src=\"/static/app.js\" defer></script>\n")
	}
	buf.WriteString(`</head>
<body>
  <header class="site-header">
    <div class="container nav-bar">
      <a class="brand" href="/shelf">
        <span class="brand-mark" aria-hidden="true">#</span>
        <span>HashBooks</span>
      </a>
      <nav class="nav-links" aria-label="Primary">
        <a href="/shelf" aria-current="page">Shelf</a>
        <a href="/add">Add</a>
        <a href="/stats">Stats</a>
        <a href="/journal">Journal</a>
        <a href="/import">Import</a>
        <a href="/settings">Settings</a>
        <form class="nav-logout" method="post" action="/logout">
          <input type="hidden" name="csrf" value="`)
	writeEscapedHTML(buf, data.LogoutCSRF)
	buf.WriteString(`">
          <button type="submit">Sign out</button>
        </form>
      </nav>
    </div>
  </header>

  <main>
    <div class="container">
`)

	if data.FlashMsg != "" {
		buf.WriteString(`      <div class="flash flash-ok" role="status">`)
		writeEscapedHTML(buf, data.FlashMsg)
		buf.WriteString("</div>\n")
	}
	if data.FlashErr != "" {
		buf.WriteString(`      <div class="flash flash-err" role="alert">`)
		writeEscapedHTML(buf, data.FlashErr)
		buf.WriteString("</div>\n")
	}

	buf.WriteString(`<div class="row-between">
  <h1>`)
	if data.IsTrash {
		buf.WriteString(`Trash`)
	} else if data.ActiveSmartName != "" {
		writeEscapedHTML(buf, data.ActiveSmartName)
	} else {
		buf.WriteString(`Your Shelf`)
	}
	buf.WriteString(`</h1>
  <div class="row">`)
	if data.IsTrash {
		buf.WriteString(`<a class="btn btn-sm" href="/shelf">Active shelf</a>`)
	} else {
		buf.WriteString(`<a class="btn btn-sm" href="/shelf?show=removed">Trash</a>`)
		buf.WriteString(`<a class="btn btn-primary btn-sm" href="/add">+ Add book</a>`)
	}
	buf.WriteString(`</div>
</div>`)
	writeShelfTabs(buf, data)
	writeShelfSmartBar(buf, data)

	buf.WriteString(`
<section class="shelf-toolbar" aria-label="Search and filters">
  <form method="get" action="/shelf" class="shelf-search-form" data-live-search="#shelf-results,#shelf-tabs,#shelf-filters,#shelf-smart">`)
	writeHiddenInput(buf, "status", p.Status)
	writeHiddenInput(buf, "shelf", p.Shelf)
	writeHiddenInput(buf, "format", p.Format)
	writeHiddenInput(buf, "year", p.Year)
	writeHiddenInput(buf, "mood", p.Mood)
	writeHiddenInput(buf, "pace", p.Pace)
	writeHiddenInput(buf, "focus", p.Focus)
	writeHiddenInput(buf, "genre", p.Genre)
	writeHiddenInput(buf, "min_rating", p.MinRating)
	writeHiddenInput(buf, "max_rating", p.MaxRating)
	writeHiddenInput(buf, "owned", p.Owned)
	writeHiddenInput(buf, "min_pages", p.MinPages)
	writeHiddenInput(buf, "max_pages", p.MaxPages)
	writeHiddenInput(buf, "min_pub_year", p.MinPubYear)
	writeHiddenInput(buf, "max_pub_year", p.MaxPubYear)
	writeHiddenInput(buf, "author", p.Author)
	writeHiddenInput(buf, "series", p.Series)
	writeHiddenInput(buf, "sort", p.Sort)
	writeHiddenInput(buf, "show", p.Show)
	buf.WriteString(`    <label class="sr-only" for="f-q">Search shelf</label>
    <input id="f-q" name="q" type="search" autocomplete="off" value="`)
	writeEscapedHTML(buf, p.Q)
	buf.WriteString(`" placeholder="Search title or author…">
    <button class="btn btn-sm" type="submit">Search</button>
  </form>

  `)
	writeShelfFilterBar(buf, data)

	if p.Author != "" || p.Series != "" || p.MinPubYear != "" || p.MaxPubYear != "" {
		buf.WriteString(`<div class="filter-chips" aria-label="Active collection filters">`)
		if p.Author != "" {
			writeFilterChip(buf, p, "Author", p.Author, "author", "")
		}
		if p.Series != "" {
			writeFilterChip(buf, p, "Series", p.Series, "series", "")
		}
		if p.MinPubYear != "" || p.MaxPubYear != "" {
			minLabel := formatYearParam(p.MinPubYear)
			maxLabel := formatYearParam(p.MaxPubYear)
			pubLabel := ""
			switch {
			case p.MinPubYear != "" && p.MaxPubYear != "":
				pubLabel = minLabel + "–" + maxLabel
			case p.MinPubYear != "":
				pubLabel = minLabel + "+"
			default:
				pubLabel = "Pre-" + maxLabel
			}
			writeFilterChip(buf, p, "Published", pubLabel, "min_pub_year", "max_pub_year")
		}
		buf.WriteString(`</div>`)
	}

	buf.WriteString(`
</section>
`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	if err := writeShelfResults(w, buf, data); err != nil {
		return
	}

	buf.WriteString(`
    </div>
  </main>

  <footer class="site-footer">
    <div class="container footer-inner">
      <span>HashBooks — quiet, private, zero-JS reading log.</span>
      <span>Your library, exportable anytime.</span>
    </div>
  </footer>
</body>
</html>
`)

	if buf.Len() > 0 {
		_, _ = w.Write(buf.Bytes())
	}
}

func renderShelfLiveFast(w http.ResponseWriter, data *shelfPageData) {
	buf := shelfBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledShelfBuf {
			buf.Reset()
			shelfBufPool.Put(buf)
		}
	}()

	writeShelfTabs(buf, data)
	writeShelfSmartBar(buf, data)
	writeShelfFilterBar(buf, data)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	if err := writeShelfResults(w, buf, data); err != nil {
		return
	}
	if buf.Len() > 0 {
		_, _ = w.Write(buf.Bytes())
	}
}

func writeShelfTabs(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	buf.WriteString(`<nav id="shelf-tabs" class="tabs" aria-label="Reading status">`)
	for _, tab := range data.Tabs {
		buf.WriteString(`<a class="tab`)
		if tab.Active {
			buf.WriteString(` tab-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHref(buf, p, "status", tab.Key, 0)
		buf.WriteString(`"><span>`)
		writeEscapedHTML(buf, tab.Label)
		buf.WriteString(`</span><span class="tab-count">`)
		writeInt(buf, int64(tab.Count))
		buf.WriteString(`</span></a>`)
	}
	buf.WriteString(`</nav>`)
}

func writeShelfSmartBar(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	canSaveSmart := data.ActiveSmartID == 0 && (data.HasAnyFilters || p.Status != "")
	buf.WriteString(`<div id="shelf-smart">`)
	if len(data.SmartShelves) > 0 || canSaveSmart || data.ActiveSmartID != 0 {
		buf.WriteString(`<div class="smart-shelf-bar" aria-label="Smart shelves">`)
		for _, sh := range data.SmartShelves {
			buf.WriteString(`<a class="smart-pill`)
			if data.ActiveSmartID == sh.ID {
				buf.WriteString(` smart-pill-active`)
			}
			buf.WriteString(`" href="/shelf?smart=`)
			writeUint(buf, uint64(sh.ID))
			buf.WriteString(`">`)
			writeEscapedHTML(buf, sh.Name)
			buf.WriteString(`</a>`)
		}
		if data.ActiveSmartID != 0 {
			buf.WriteString(`<form class="smart-delete-form" method="post" action="/shelf/smart/`)
			writeUint(buf, uint64(data.ActiveSmartID))
			buf.WriteString(`/delete"><input type="hidden" name="csrf" value="`)
			writeEscapedHTML(buf, data.SmartDeleteCSRF)
			buf.WriteString(`"><button class="btn btn-sm btn-danger" type="submit">Delete smart shelf</button></form>`)
		}
		if canSaveSmart {
			buf.WriteString(`<details class="filter-menu smart-save-menu"><summary>+ Save as Smart Shelf</summary><div class="filter-menu-panel smart-save-panel"><form method="post" action="/shelf/smart" class="stack">`)
			writeHiddenInput(buf, "csrf", data.SmartCreateCSRF)
			writeHiddenInput(buf, "status", p.Status)
			writeHiddenInput(buf, "shelf", p.Shelf)
			writeHiddenInput(buf, "format", p.Format)
			writeHiddenInput(buf, "year", p.Year)
			writeHiddenInput(buf, "mood", p.Mood)
			writeHiddenInput(buf, "pace", p.Pace)
			writeHiddenInput(buf, "focus", p.Focus)
			writeHiddenInput(buf, "genre", p.Genre)
			writeHiddenInput(buf, "min_rating", p.MinRating)
			writeHiddenInput(buf, "max_rating", p.MaxRating)
			writeHiddenInput(buf, "owned", p.Owned)
			writeHiddenInput(buf, "min_pages", p.MinPages)
			writeHiddenInput(buf, "max_pages", p.MaxPages)
			writeHiddenInput(buf, "min_pub_year", p.MinPubYear)
			writeHiddenInput(buf, "max_pub_year", p.MaxPubYear)
			writeHiddenInput(buf, "author", p.Author)
			writeHiddenInput(buf, "series", p.Series)
			writeHiddenInput(buf, "q", p.Q)
			writeHiddenInput(buf, "sort", p.Sort)
			buf.WriteString(`<label class="sr-only" for="smart-name">Smart shelf name</label><input id="smart-name" name="name" type="text" maxlength="64" required placeholder="e.g. Cozy Fantasy 4★+"><button class="btn btn-primary btn-sm" type="submit">Save</button></form></div></details>`)
		}
		buf.WriteString(`</div>`)
	}
	buf.WriteString(`</div>`)
}

func writeShelfFilterBar(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	buf.WriteString(`<div id="shelf-filters" class="filter-bar">`)

	if len(data.Shelves) > 0 {
		shelfOpts := make([]optionItem, len(data.Shelves))
		for i, sh := range data.Shelves {
			shelfOpts[i] = optionItem{Value: strconv.Itoa(int(sh.Slot)), Label: sh.Name}
		}
		writeFilterMenu(buf, "Shelf", activeOptionLabel(shelfOpts, p.Shelf), "shelf", p.Shelf, "All shelves", p, shelfOpts)
	}

	writeFilterMenu(buf, "Format", activeOptionLabel(data.Formats, p.Format), "format", p.Format, "Any format", p, data.Formats)

	if len(data.Years) > 0 {
		yearOpts := make([]optionItem, len(data.Years))
		for i, y := range data.Years {
			s := strconv.Itoa(y)
			yearOpts[i] = optionItem{Value: s, Label: s}
		}
		writeFilterMenu(buf, "Year", p.Year, "year", p.Year, "Any year", p, yearOpts)
	}

	writeFilterMenu(buf, "Rating", activeOptionLabel(allRatingFilterOptions, p.MinRating), "min_rating", p.MinRating, "Any rating", p, allRatingFilterOptions)
	writeLengthFilterMenu(buf, p)

	buf.WriteString(`<a class="filter-toggle`)
	nextOwned := "1"
	if p.Owned == "1" {
		buf.WriteString(` filter-toggle-active`)
		nextOwned = ""
	}
	buf.WriteString(`" href="`)
	writeShelfHref(buf, p, "owned", nextOwned, 0)
	buf.WriteString(`">Owned</a>`)

	moodOpts := make([]optionItem, len(data.Moods))
	for i, m := range data.Moods {
		moodOpts[i] = optionItem{Value: m, Label: m}
	}
	writeFilterMenu(buf, "Mood", p.Mood, "mood", p.Mood, "Any mood", p, moodOpts)

	writeFilterMenu(buf, "Pace", activeOptionLabel(data.Paces, p.Pace), "pace", p.Pace, "Any pace", p, data.Paces)
	writeFilterMenu(buf, "Focus", activeOptionLabel(data.Focuses, p.Focus), "focus", p.Focus, "Any focus", p, data.Focuses)

	genreOpts := make([]optionItem, len(data.Genres))
	for i, g := range data.Genres {
		genreOpts[i] = optionItem{Value: g, Label: g}
	}
	writeFilterMenu(buf, "Genre", p.Genre, "genre", p.Genre, "Any genre", p, genreOpts)

	sortVal := p.Sort
	if sortVal == "" && p.Series == "" {
		if data.IsTrash {
			sortVal = "deleted_desc"
		} else {
			sortVal = "added_desc"
		}
	}
	sortLabel := activeOptionLabel(data.Sorts, sortVal)
	if sortVal == "" && p.Series != "" {
		sortLabel = "Series order"
	}
	writeFilterMenu(buf, "Sort", sortLabel, "sort", sortVal, "", p, data.Sorts)

	if data.HasAnyFilters {
		buf.WriteString(`<a class="btn btn-sm" href="/shelf">Clear</a>`)
	}

	writeShelfCount(buf, data)
	buf.WriteString(`
  </div>`)
}

func writeShelfCount(buf *bytes.Buffer, data *shelfPageData) {
	buf.WriteString(`<span id="shelf-count" class="small muted filter-count">`)
	writeInt(buf, int64(data.ShownCount))
	if data.ShownCount != data.Total {
		buf.WriteString(` of `)
		writeInt(buf, int64(data.Total))
	}
	buf.WriteString(` books</span>`)
}

func isSafeRelativeURL(s string) bool {
	if len(s) == 0 || s[0] != '/' {
		return false
	}
	if len(s) > 1 && (s[1] == '/' || s[1] == '\\') {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}

func writeShelfResults(w http.ResponseWriter, buf *bytes.Buffer, data *shelfPageData) error {
	p := data.Params
	buf.WriteString(`<div id="shelf-results" aria-live="polite">`)
	if len(data.Cards) > 0 {
		buf.WriteString(`<div class="book-grid">`)
		for i := range data.Cards {
			card := &data.Cards[i]
			if data.IsTrash {
				buf.WriteString(`<div class="book-card">`)
				buf.WriteString(`<a href="/book/`)
				writeUint(buf, uint64(card.Work.ID))
				buf.WriteString(`"><div class="book-cover-frame">`)
			} else {
				buf.WriteString(`<a class="book-card" href="/book/`)
				writeUint(buf, uint64(card.Work.ID))
				buf.WriteString(`"><div class="book-cover-frame">`)
			}
			if isSafeRelativeURL(card.CoverURL) {
				buf.WriteString(`<img src="`)
				writeEscapedHTML(buf, card.CoverURL)
				buf.WriteString(`" alt="Cover of `)
				writeEscapedHTML(buf, card.Work.Title)
				buf.WriteString(`" loading="lazy" decoding="async">`)
			}
			buf.WriteString(`</div><div class="book-card-title">`)
			writeEscapedHTML(buf, card.Work.Title)
			buf.WriteString(`</div>`)
			if len(card.Work.Authors) > 0 {
				buf.WriteString(`<div class="book-card-author">`)
				for j, a := range card.Work.Authors {
					if j > 0 {
						buf.WriteString(`, `)
					}
					writeEscapedHTML(buf, a)
				}
				buf.WriteString(`</div>`)
			}
			buf.WriteString(`<div class="row"><span class="badge badge-`)
			buf.WriteString(card.StatusKey)
			buf.WriteString(`">`)
			buf.WriteString(statusLabel(card.UserBook.Status))
			buf.WriteString(`</span>`)
			if card.UserBook.Rating != 0 {
				buf.WriteString(`<span class="badge badge-star">&#9733; `)
				buf.WriteString(formatRating(card.UserBook.Rating))
				buf.WriteString(`</span>`)
			}
			if card.UserBook.Favorite {
				buf.WriteString(`<span class="badge">Fav`)
				if card.UserBook.FavoriteRank > 0 {
					buf.WriteString(` #`)
					writeUint(buf, uint64(card.UserBook.FavoriteRank))
				}
				buf.WriteString(`</span>`)
			}
			buf.WriteString(`</div>`)
			if !data.IsTrash && card.HasProgress {
				buf.WriteString(`<progress class="progress" value="`)
				writeInt(buf, int64(card.ProgressPct))
				buf.WriteString(`" max="100"></progress><span class="tiny muted">`)
				writeEscapedHTML(buf, card.ProgressText)
				buf.WriteString(`</span>`)
			}
			if data.IsTrash {
				buf.WriteString(`</a><form method="post" action="/book/`)
				writeUint(buf, uint64(card.Work.ID))
				buf.WriteString(`/restore"><input type="hidden" name="csrf" value="`)
				writeEscapedHTML(buf, card.RestoreCSRF)
				buf.WriteString(`"><input type="hidden" name="return" value="trash"><button class="btn btn-sm" type="submit">Restore</button></form></div>`)
			} else {
				buf.WriteString(`</a>`)
			}
			if w != nil && buf.Len() > shelfSpillThreshold {
				if _, err := w.Write(buf.Bytes()); err != nil {
					buf.Reset()
					return err
				}
				buf.Reset()
			}
		}
		buf.WriteString(`</div>`)

		if data.Total > data.PageSize {
			buf.WriteString(`<nav class="pagination" aria-label="Shelf pages">`)
			if data.ShowAll {
				buf.WriteString(`<span class="small muted">Showing `)
				writeInt(buf, int64(data.ShownCount))
				if data.ShowAllCapped {
					buf.WriteString(` of `)
					writeInt(buf, int64(data.Total))
					buf.WriteString(` (capped at `)
					writeInt(buf, maxShelfShowAll)
					buf.WriteString(`)`)
				}
				buf.WriteString(`</span>`)
				buf.WriteString(`<a class="btn btn-sm" href="`)
				writeShelfHref(buf, p, "show", "", 1)
				buf.WriteString(`">Paginate (`)
				writeInt(buf, int64(data.PageSize))
				buf.WriteString(`/page)</a>`)
			} else {
				buf.WriteString(`<div class="row">`)
				if data.Page > 1 {
					buf.WriteString(`<a class="btn btn-sm" href="`)
					writeShelfHref(buf, p, "", "", data.Page-1)
					buf.WriteString(`" rel="prev">&larr; Prev</a>`)
				} else {
					buf.WriteString(`<span class="btn btn-sm btn-disabled" aria-disabled="true">&larr; Prev</span>`)
				}
				buf.WriteString(`<span class="small muted">Page `)
				writeInt(buf, int64(data.Page))
				buf.WriteString(` of `)
				writeInt(buf, int64(data.TotalPages))
				buf.WriteString(`</span>`)
				if data.Page < data.TotalPages {
					buf.WriteString(`<a class="btn btn-sm" href="`)
					writeShelfHref(buf, p, "", "", data.Page+1)
					buf.WriteString(`" rel="next">Next &rarr;</a>`)
				} else {
					buf.WriteString(`<span class="btn btn-sm btn-disabled" aria-disabled="true">Next &rarr;</span>`)
				}
				buf.WriteString(`</div><a class="btn btn-sm" href="`)
				writeShelfHref(buf, p, "show", "all", 0)
				buf.WriteString(`">Show all (`)
				writeInt(buf, int64(data.Total))
				buf.WriteString(`)</a>`)
			}
			buf.WriteString(`</nav>`)
		}
	} else {
		buf.WriteString(`<div class="card empty-state">
  <h2>No books match yet</h2>
  <p class="muted">Add your first book manually, search Open Library, or import a CSV export.</p>
  <div class="row">
    <a class="btn btn-primary" href="/add">Add a book</a>
    <a class="btn" href="/import">Import CSV</a>
  </div>
</div>`)
	}
	buf.WriteString(`</div>`)
	return nil
}
