package web

import (
	"bytes"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"pagezero/internal/model"
)

const (
	defaultShelfPageSize = 48
	maxShelfShowAll      = 2000
	maxPooledShelfBuf    = 256 << 10
)

var shelfBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 32<<10))
	},
}

type shelfQueryParams struct {
	Q         string
	Status    string
	Shelf     string
	Format    string
	Year      string
	Mood      string
	Pace      string
	Focus     string
	Genre     string
	MinRating string
	MaxRating string
	Sort      string
	Show      string
}

type shelfPageData struct {
	User          model.User
	LogoutCSRF    string
	FlashMsg      string
	FlashErr      string
	Cards         []shelfCard
	Total         int
	ShownCount    int
	Page          int
	TotalPages    int
	PageSize      int
	ShowAll       bool
	ShowAllCapped bool
	Tabs          []statusTab
	Shelves       []model.UserShelf
	Years         []int
	Moods         []string
	Genres        []string
	Formats       []optionItem
	Paces         []optionItem
	Focuses       []optionItem
	Sorts         []optionItem
	Params        shelfQueryParams
	HasAnyFilters bool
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
	buf.WriteString(url.QueryEscape(v))
}

func writeShelfHref(buf *bytes.Buffer, p shelfQueryParams, overrideKey, overrideVal string, page int) {
	buf.WriteString("/shelf")
	first := true
	pick := func(k, cur string) string {
		if k == overrideKey {
			return overrideVal
		}
		return cur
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
	appendQueryParam(buf, &first, "sort", pick("sort", p.Sort))
	appendQueryParam(buf, &first, "show", pick("show", p.Show))
	if page > 1 {
		appendQueryParam(buf, &first, "page", strconv.Itoa(page))
	}
}

func writeHiddenInput(buf *bytes.Buffer, name, val string) {
	if val == "" {
		return
	}
	buf.WriteString(`<input type="hidden" name="`)
	buf.WriteString(name)
	buf.WriteString(`" value="`)
	buf.WriteString(html.EscapeString(val))
	buf.WriteString(`">`)
}

func writeFilterMenu(buf *bytes.Buffer, label, activeLabel, paramKey, activeVal, anyLabel string, p shelfQueryParams, opts []optionItem) {
	buf.WriteString(`<details class="filter-menu`)
	if activeVal != "" {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>`)
	buf.WriteString(html.EscapeString(label))
	if activeVal != "" && activeLabel != "" {
		buf.WriteString(`: `)
		buf.WriteString(html.EscapeString(activeLabel))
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
		buf.WriteString(html.EscapeString(anyLabel))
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
		buf.WriteString(html.EscapeString(opt.Label))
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

func writeInt(buf *bytes.Buffer, n int) {
	var tmp [20]byte
	buf.Write(strconv.AppendInt(tmp[:0], int64(n), 10))
}

func writeUint(buf *bytes.Buffer, n uint64) {
	var tmp [20]byte
	buf.Write(strconv.AppendUint(tmp[:0], n, 10))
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
  <title>Shelf — PageZero</title>
  <link rel="manifest" href="/manifest.webmanifest">
  <link rel="icon" type="image/svg+xml" href="/static/icon.svg">
  <link rel="apple-touch-icon" href="/static/icon.svg">
  <link rel="stylesheet" href="/static/app.css">
</head>
<body>
  <header class="site-header">
    <div class="container nav-bar">
      <a class="brand" href="/shelf">
        <span class="brand-mark" aria-hidden="true">P</span>
        <span>PageZero</span>
      </a>
      <nav class="nav-links" aria-label="Primary">
        <a href="/shelf" aria-current="page">Shelf</a>
        <a href="/add">Add</a>
        <a href="/stats">Stats</a>
        <a href="/import">Import</a>
        <a href="/settings">Settings</a>
        <form class="nav-logout" method="post" action="/logout">
          <input type="hidden" name="csrf" value="`)
	buf.WriteString(html.EscapeString(data.LogoutCSRF))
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
		buf.WriteString(html.EscapeString(data.FlashMsg))
		buf.WriteString("</div>\n")
	}
	if data.FlashErr != "" {
		buf.WriteString(`      <div class="flash flash-err" role="alert">`)
		buf.WriteString(html.EscapeString(data.FlashErr))
		buf.WriteString("</div>\n")
	}

	buf.WriteString(`<div class="row-between">
  <h1>Your Shelf</h1>
  <a class="btn btn-primary btn-sm" href="/add">+ Add book</a>
</div>
<nav class="tabs" aria-label="Reading status">`)
	for _, tab := range data.Tabs {
		buf.WriteString(`<a class="tab`)
		if tab.Active {
			buf.WriteString(` tab-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHref(buf, p, "status", tab.Key, 0)
		buf.WriteString(`"><span>`)
		buf.WriteString(html.EscapeString(tab.Label))
		buf.WriteString(`</span><span class="tab-count">`)
		writeInt(buf, tab.Count)
		buf.WriteString(`</span></a>`)
	}
	buf.WriteString(`</nav>

<section class="shelf-toolbar" aria-label="Search and filters">
  <form method="get" action="/shelf" class="shelf-search-form">`)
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
	writeHiddenInput(buf, "sort", p.Sort)
	writeHiddenInput(buf, "show", p.Show)
	buf.WriteString(`    <label class="sr-only" for="f-q">Search shelf</label>
    <input id="f-q" name="q" type="search" value="`)
	buf.WriteString(html.EscapeString(p.Q))
	buf.WriteString(`" placeholder="Search title or author…">
    <button class="btn btn-sm" type="submit">Search</button>
  </form>

  <div class="filter-bar">`)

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
	if sortVal == "" {
		sortVal = "added_desc"
	}
	writeFilterMenu(buf, "Sort", activeOptionLabel(data.Sorts, sortVal), "sort", sortVal, "", p, data.Sorts)

	if data.HasAnyFilters {
		buf.WriteString(`<a class="btn btn-sm" href="/shelf">Clear</a>`)
	}

	buf.WriteString(`<span class="small muted filter-count">`)
	writeInt(buf, data.ShownCount)
	if data.ShownCount != data.Total {
		buf.WriteString(` of `)
		writeInt(buf, data.Total)
	}
	buf.WriteString(` books</span>
  </div>
</section>
`)

	if len(data.Cards) > 0 {
		buf.WriteString(`<div class="book-grid">`)
		for i := range data.Cards {
			card := &data.Cards[i]
			buf.WriteString(`<a class="book-card" href="/book/`)
			writeUint(buf, uint64(card.Work.ID))
			buf.WriteString(`"><div class="book-cover-frame">`)
			if card.CoverURL != "" {
				buf.WriteString(`<img src="`)
				buf.WriteString(html.EscapeString(card.CoverURL))
				buf.WriteString(`" alt="Cover of `)
				buf.WriteString(html.EscapeString(card.Work.Title))
				buf.WriteString(`" loading="lazy" decoding="async">`)
			}
			buf.WriteString(`</div><div class="book-card-title">`)
			buf.WriteString(html.EscapeString(card.Work.Title))
			buf.WriteString(`</div>`)
			if len(card.Work.Authors) > 0 {
				buf.WriteString(`<div class="book-card-author">`)
				for j, a := range card.Work.Authors {
					if j > 0 {
						buf.WriteString(`, `)
					}
					buf.WriteString(html.EscapeString(a))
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
				buf.WriteString(card.UserBook.Rating.String())
				buf.WriteString(`</span>`)
			}
			buf.WriteString(`</div>`)
			if card.HasProgress {
				buf.WriteString(`<progress class="progress" value="`)
				writeInt(buf, card.ProgressPct)
				buf.WriteString(`" max="100"></progress><span class="tiny muted">`)
				buf.WriteString(html.EscapeString(card.ProgressText))
				buf.WriteString(`</span>`)
			}
			buf.WriteString(`</a>`)
		}
		buf.WriteString(`</div>`)

		if data.Total > data.PageSize {
			buf.WriteString(`<nav class="pagination" aria-label="Shelf pages">`)
			if data.ShowAll {
				buf.WriteString(`<span class="small muted">Showing `)
				writeInt(buf, data.ShownCount)
				if data.ShowAllCapped {
					buf.WriteString(` of `)
					writeInt(buf, data.Total)
					buf.WriteString(` (capped at `)
					writeInt(buf, maxShelfShowAll)
					buf.WriteString(`)`)
				}
				buf.WriteString(`</span>`)
				buf.WriteString(`<a class="btn btn-sm" href="`)
				writeShelfHref(buf, p, "show", "", 1)
				buf.WriteString(`">Paginate (`)
				writeInt(buf, data.PageSize)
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
				writeInt(buf, data.Page)
				buf.WriteString(` of `)
				writeInt(buf, data.TotalPages)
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
				writeInt(buf, data.Total)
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

	buf.WriteString(`
    </div>
  </main>

  <footer class="site-footer">
    <div class="container footer-inner">
      <span>PageZero — quiet, private, zero-JS reading log.</span>
      <span>Your library, exportable anytime.</span>
    </div>
  </footer>
</body>
</html>
`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
