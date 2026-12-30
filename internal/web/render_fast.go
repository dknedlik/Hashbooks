package web

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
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
	Smart          string
	Q              string
	Status         string
	Shelf          string
	Format         string
	Year           string
	Genre          string
	GenreExclude   string
	Profile        string
	ProfileExclude string
	Tone           string
	ToneExclude    string
	Unclassified   string
	UnknownTone    string
	UnknownGenre   string
	UnknownKind    string
	MinRating      string
	MaxRating      string
	Owned          string
	MinPages       string
	MaxPages       string
	MinPubYear     string
	MaxPubYear     string
	Author         string
	Series         string
	FavoriteOnly   string
	Contributor    string
	Language       string
	MinAudioHours  string
	MaxAudioHours  string
	DNFKind        string
	Abridged       string
	HasNotes       string
	HasQuote       string
	PickThree      string
	Sort           string
	Show           string
}

type shelfPageData struct {
	User             model.User
	LogoutCSRF       string
	SmartCreateCSRF  string
	SmartDeleteCSRF  string
	BulkCSRF         string
	FlashMsg         string
	FlashErr         string
	Cards            []shelfCard
	Total            int
	ShownCount       int
	Page             int
	TotalPages       int
	PageSize         int
	ShowAll          bool
	ShowAllCapped    bool
	IsTrash          bool
	Tabs             []statusTab
	Shelves          []model.UserShelf
	SmartShelves     []model.SmartShelf
	ActiveSmartID    uint32
	ActiveSmartName  string
	Years            []int
	Formats          []optionItem
	Sorts            []optionItem
	GenreIncludeMask model.GenreThemeMask
	GenreExcludeMask model.GenreThemeMask
	ProfileInclude   uint16
	ProfileExclude   uint16
	ToneIncludeMask  model.ToneMask
	ToneExcludeMask  model.ToneMask
	TaxonomyFlags    uint8
	MinPubYear       int16
	MaxPubYear       int16
	Params           shelfQueryParams
	HasAnyFilters    bool
	StrictZeroJS     bool
}

var (
	allRatingFilterOptions = []optionItem{
		{"20", "5★"},
		{"18", "4.5★+"},
		{"16", "4★+"},
		{"12", "3★+"},
	}
	allDNFKindFilterOptions = []optionItem{
		{"hard", "Hard DNF"},
		{"soft", "Soft DNF"},
	}
	allAbridgedFilterOptions = []optionItem{
		{"unabridged", "Unabridged"},
		{"abridged", "Abridged"},
		{"unknown", "Unknown"},
	}
)

type lengthOption struct {
	Min   string
	Max   string
	Label string
}

var (
	allLengthFilterOptions = []lengthOption{
		{"", "249", "Short (<250p)"},
		{"250", "500", "Medium (250–500p)"},
		{"500", "", "Long (500p+)"},
		{"700", "", "Doorstoppers (700p+)"},
	}
	allAudioHoursFilterOptions = []lengthOption{
		{"", "6", "Short (<6h)"},
		{"6", "12", "6–12h"},
		{"12", "", "12h+"},
		{"20", "", "20h+"},
	}
)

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
	if k1 != "" && k1 != "sort" && k1 != "show" && k1 != "smart" && k1 != "pick_three" {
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
		if p.PickThree != "" {
			appendQueryParam(buf, &first, "pick_three", p.PickThree)
		}
		if page > 1 {
			appendQueryParamInt(buf, &first, "page", int64(page))
		}
		return
	}
	if p.Smart != "" && (k1 == "sort" || k1 == "show" || k1 == "pick_three") {
		appendQueryParam(buf, &first, "smart", p.Smart)
		appendQueryParam(buf, &first, "sort", pick("sort", p.Sort))
		appendQueryParam(buf, &first, "show", pick("show", p.Show))
		appendQueryParam(buf, &first, "pick_three", pick("pick_three", p.PickThree))
		return
	}
	appendQueryParam(buf, &first, "status", pick("status", p.Status))
	appendQueryParam(buf, &first, "q", pick("q", p.Q))
	appendQueryParam(buf, &first, "shelf", pick("shelf", p.Shelf))
	appendQueryParam(buf, &first, "format", pick("format", p.Format))
	appendQueryParam(buf, &first, "year", pick("year", p.Year))
	appendQueryParam(buf, &first, "genre", pick("genre", p.Genre))
	appendQueryParam(buf, &first, "genre_exclude", pick("genre_exclude", p.GenreExclude))
	appendQueryParam(buf, &first, "profile", pick("profile", p.Profile))
	appendQueryParam(buf, &first, "profile_exclude", pick("profile_exclude", p.ProfileExclude))
	appendQueryParam(buf, &first, "tone", pick("tone", p.Tone))
	appendQueryParam(buf, &first, "tone_exclude", pick("tone_exclude", p.ToneExclude))
	appendQueryParam(buf, &first, "unclassified", pick("unclassified", p.Unclassified))
	appendQueryParam(buf, &first, "unknown_tone", pick("unknown_tone", p.UnknownTone))
	appendQueryParam(buf, &first, "unknown_genre", pick("unknown_genre", p.UnknownGenre))
	appendQueryParam(buf, &first, "unknown_kind", pick("unknown_kind", p.UnknownKind))
	appendQueryParam(buf, &first, "min_rating", pick("min_rating", p.MinRating))
	appendQueryParam(buf, &first, "max_rating", pick("max_rating", p.MaxRating))
	appendQueryParam(buf, &first, "owned", pick("owned", p.Owned))
	appendQueryParam(buf, &first, "min_pages", pick("min_pages", p.MinPages))
	appendQueryParam(buf, &first, "max_pages", pick("max_pages", p.MaxPages))
	appendQueryParam(buf, &first, "min_pub_year", pick("min_pub_year", p.MinPubYear))
	appendQueryParam(buf, &first, "max_pub_year", pick("max_pub_year", p.MaxPubYear))
	appendQueryParam(buf, &first, "author", pick("author", p.Author))
	appendQueryParam(buf, &first, "series", pick("series", p.Series))
	appendQueryParam(buf, &first, "favorite_only", pick("favorite_only", p.FavoriteOnly))
	appendQueryParam(buf, &first, "contributor", pick("contributor", p.Contributor))
	appendQueryParam(buf, &first, "language", pick("language", p.Language))
	appendQueryParam(buf, &first, "min_audio_hours", pick("min_audio_hours", p.MinAudioHours))
	appendQueryParam(buf, &first, "max_audio_hours", pick("max_audio_hours", p.MaxAudioHours))
	appendQueryParam(buf, &first, "dnf_kind", pick("dnf_kind", p.DNFKind))
	appendQueryParam(buf, &first, "abridged", pick("abridged", p.Abridged))
	appendQueryParam(buf, &first, "has_notes", pick("has_notes", p.HasNotes))
	appendQueryParam(buf, &first, "has_quote", pick("has_quote", p.HasQuote))
	appendQueryParam(buf, &first, "pick_three", pick("pick_three", p.PickThree))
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

func writeShelfFilterHiddenInputs(buf *bytes.Buffer, p shelfQueryParams, skip1, skip2 string, includeShow bool) {
	emit := func(name, val string) {
		if name == skip1 || name == skip2 {
			return
		}
		writeHiddenInput(buf, name, val)
	}
	emit("status", p.Status)
	emit("q", p.Q)
	emit("shelf", p.Shelf)
	emit("format", p.Format)
	emit("year", p.Year)
	emit("genre", p.Genre)
	emit("genre_exclude", p.GenreExclude)
	emit("profile", p.Profile)
	emit("profile_exclude", p.ProfileExclude)
	emit("tone", p.Tone)
	emit("tone_exclude", p.ToneExclude)
	emit("unclassified", p.Unclassified)
	emit("unknown_tone", p.UnknownTone)
	emit("unknown_genre", p.UnknownGenre)
	emit("unknown_kind", p.UnknownKind)
	emit("min_rating", p.MinRating)
	emit("max_rating", p.MaxRating)
	emit("owned", p.Owned)
	emit("min_pages", p.MinPages)
	emit("max_pages", p.MaxPages)
	emit("min_pub_year", p.MinPubYear)
	emit("max_pub_year", p.MaxPubYear)
	emit("author", p.Author)
	emit("series", p.Series)
	emit("favorite_only", p.FavoriteOnly)
	emit("contributor", p.Contributor)
	emit("language", p.Language)
	emit("min_audio_hours", p.MinAudioHours)
	emit("max_audio_hours", p.MaxAudioHours)
	emit("dnf_kind", p.DNFKind)
	emit("abridged", p.Abridged)
	emit("has_notes", p.HasNotes)
	emit("has_quote", p.HasQuote)
	emit("pick_three", p.PickThree)
	emit("sort", p.Sort)
	if includeShow {
		emit("show", p.Show)
	} else if p.Show != "removed" {
		emit("show", p.Show)
	}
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

func writeGenreGroupMenu(buf *bytes.Buffer, label string, groupMask model.GenreThemeMask, opts []optionItem, data *shelfPageData) {
	p := data.Params
	incInGroup := data.GenreIncludeMask & groupMask
	excInGroup := data.GenreExcludeMask & groupMask
	active := incInGroup != 0 || excInGroup != 0

	var summaryParts []string
	for _, opt := range opts {
		bit, _ := model.ParseGenreTheme(opt.Value)
		if incInGroup&bit != 0 {
			summaryParts = append(summaryParts, opt.Label)
		} else if excInGroup&bit != 0 {
			summaryParts = append(summaryParts, "not "+opt.Label)
		}
	}

	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>`)
	writeEscapedHTML(buf, label)
	if len(summaryParts) > 0 {
		buf.WriteString(`: `)
		if len(summaryParts) <= 2 {
			writeEscapedHTML(buf, strings.Join(summaryParts, ", "))
		} else {
			writeEscapedHTML(buf, summaryParts[0])
			buf.WriteString(` +`)
			writeInt(buf, int64(len(summaryParts)-1))
		}
	}
	buf.WriteString(`</summary><div class="filter-menu-panel" role="menu">`)
	if active {
		clearInc := strings.Join((data.GenreIncludeMask &^ groupMask).Names(), ",")
		clearExc := strings.Join((data.GenreExcludeMask &^ groupMask).Names(), ",")
		buf.WriteString(`<a class="filter-menu-item" href="`)
		writeShelfHrefPair(buf, p, "genre", clearInc, "genre_exclude", clearExc)
		buf.WriteString(`">Any `)
		writeEscapedHTML(buf, strings.ToLower(label))
		buf.WriteString(`</a>`)
	}
	for _, opt := range opts {
		bit, _ := model.ParseGenreTheme(opt.Value)
		isInc := data.GenreIncludeMask&bit != 0
		isExc := data.GenreExcludeMask&bit != 0
		nextIncMask := data.GenreIncludeMask ^ bit
		nextExcForInc := data.GenreExcludeMask &^ bit
		nextExcMask := data.GenreExcludeMask ^ bit
		nextIncForExc := data.GenreIncludeMask &^ bit

		buf.WriteString(`<div class="row-between">`)
		buf.WriteString(`<a class="filter-menu-item`)
		if isInc {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "genre", strings.Join(nextIncMask.Names(), ","), "genre_exclude", strings.Join(nextExcForInc.Names(), ","))
		buf.WriteString(`">`)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`</a><a class="tiny muted filter-menu-item`)
		if isExc {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" title="Exclude `)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "genre", strings.Join(nextIncForExc.Names(), ","), "genre_exclude", strings.Join(nextExcMask.Names(), ","))
		buf.WriteString(`">`)
		if isExc {
			buf.WriteString(`&minus; excluded`)
		} else {
			buf.WriteString(`&minus;`)
		}
		buf.WriteString(`</a></div>`)
	}
	buf.WriteString(`</div></details>`)
}

func writeProfileFilterMenu(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	active := data.ProfileInclude != 0 || data.ProfileExclude != 0
	var summaryParts []string
	summaryParts = append(summaryParts, profileFilterLabels(data.ProfileInclude)...)
	for _, lbl := range profileFilterLabels(data.ProfileExclude) {
		summaryParts = append(summaryParts, "not "+lbl)
	}

	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Reading Profile`)
	if len(summaryParts) > 0 {
		buf.WriteString(`: `)
		if len(summaryParts) <= 2 {
			writeEscapedHTML(buf, strings.Join(summaryParts, ", "))
		} else {
			writeEscapedHTML(buf, summaryParts[0])
			buf.WriteString(` +`)
			writeInt(buf, int64(len(summaryParts)-1))
		}
	}
	buf.WriteString(`</summary><div class="filter-menu-panel" role="menu">`)
	if active {
		buf.WriteString(`<a class="filter-menu-item" href="`)
		writeShelfHrefPair(buf, p, "profile", "", "profile_exclude", "")
		buf.WriteString(`">Any profile</a>`)
	}
	for _, def := range allProfileAxes {
		buf.WriteString(`<div class="tiny muted filter-menu-heading">`)
		writeEscapedHTML(buf, def.Label)
		buf.WriteString(`</div>`)
		poles := [2]struct {
			val   model.AxisValue
			label string
		}{
			{model.AxisExtremeA, def.ExtALabel},
			{model.AxisExtremeB, def.ExtBLabel},
		}
		for _, pole := range poles {
			bit := model.ProfileFilterBit(def.Axis, pole.val)
			isInc := data.ProfileInclude&bit != 0
			isExc := data.ProfileExclude&bit != 0
			nextInc := data.ProfileInclude ^ bit
			nextExcForInc := data.ProfileExclude &^ bit
			nextExc := data.ProfileExclude ^ bit
			nextIncForExc := data.ProfileInclude &^ bit

			buf.WriteString(`<div class="row-between">`)
			buf.WriteString(`<a class="filter-menu-item`)
			if isInc {
				buf.WriteString(` is-active`)
			}
			buf.WriteString(`" href="`)
			writeShelfHrefPair(buf, p, "profile", formatProfileFilterParam(nextInc), "profile_exclude", formatProfileFilterParam(nextExcForInc))
			buf.WriteString(`">`)
			writeEscapedHTML(buf, pole.label)
			buf.WriteString(`</a><a class="tiny muted filter-menu-item`)
			if isExc {
				buf.WriteString(` is-active`)
			}
			buf.WriteString(`" title="Exclude `)
			writeEscapedHTML(buf, pole.label)
			buf.WriteString(`" href="`)
			writeShelfHrefPair(buf, p, "profile", formatProfileFilterParam(nextIncForExc), "profile_exclude", formatProfileFilterParam(nextExc))
			buf.WriteString(`">`)
			if isExc {
				buf.WriteString(`&minus; excluded`)
			} else {
				buf.WriteString(`&minus;`)
			}
			buf.WriteString(`</a></div>`)
		}
	}
	buf.WriteString(`</div></details>`)
}

func writeToneFilterMenu(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	active := data.ToneIncludeMask != 0 || data.ToneExcludeMask != 0
	var summaryParts []string
	for _, opt := range allToneOptions {
		bit, _ := model.ParseTone(opt.Value)
		if data.ToneIncludeMask&bit != 0 {
			summaryParts = append(summaryParts, opt.Label)
		} else if data.ToneExcludeMask&bit != 0 {
			summaryParts = append(summaryParts, "not "+opt.Label)
		}
	}

	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Tone`)
	if len(summaryParts) > 0 {
		buf.WriteString(`: `)
		if len(summaryParts) <= 2 {
			writeEscapedHTML(buf, strings.Join(summaryParts, ", "))
		} else {
			writeEscapedHTML(buf, summaryParts[0])
			buf.WriteString(` +`)
			writeInt(buf, int64(len(summaryParts)-1))
		}
	}
	buf.WriteString(`</summary><div class="filter-menu-panel" role="menu">`)
	if active {
		buf.WriteString(`<a class="filter-menu-item" href="`)
		writeShelfHrefPair(buf, p, "tone", "", "tone_exclude", "")
		buf.WriteString(`">Any tone</a>`)
	}
	for _, opt := range allToneOptions {
		bit, _ := model.ParseTone(opt.Value)
		isInc := data.ToneIncludeMask&bit != 0
		isExc := data.ToneExcludeMask&bit != 0
		nextInc := data.ToneIncludeMask ^ bit
		nextExcForInc := data.ToneExcludeMask &^ bit
		nextExc := data.ToneExcludeMask ^ bit
		nextIncForExc := data.ToneIncludeMask &^ bit

		buf.WriteString(`<div class="row-between">`)
		buf.WriteString(`<a class="filter-menu-item`)
		if isInc {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "tone", strings.Join(nextInc.Names(), ","), "tone_exclude", strings.Join(nextExcForInc.Names(), ","))
		buf.WriteString(`">`)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`</a><a class="tiny muted filter-menu-item`)
		if isExc {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" title="Exclude `)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "tone", strings.Join(nextIncForExc.Names(), ","), "tone_exclude", strings.Join(nextExc.Names(), ","))
		buf.WriteString(`">`)
		if isExc {
			buf.WriteString(`&minus; excluded`)
		} else {
			buf.WriteString(`&minus;`)
		}
		buf.WriteString(`</a></div>`)
	}
	buf.WriteString(`</div></details>`)
}

func writeUnknownTaxonomyMenu(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	unkProfile := data.ProfileInclude & model.ProfileExcludeUnknownBits
	active := data.TaxonomyFlags != 0 || unkProfile != 0

	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Unknown / Unclassified`)
	if active {
		buf.WriteString(` (on)`)
	}
	buf.WriteString(`</summary><div class="filter-menu-panel smart-save-panel"><form method="get" action="/shelf" class="stack">`)
	// Emit all non-unknown params; rebuild profile without unknown bits so checkboxes control them.
	pCopy := p
	pCopy.Unclassified = ""
	pCopy.UnknownTone = ""
	pCopy.UnknownGenre = ""
	pCopy.UnknownKind = ""
	pCopy.Profile = formatProfileFilterParam(data.ProfileInclude &^ model.ProfileExcludeUnknownBits)
	writeShelfFilterHiddenInputs(buf, pCopy, "", "", false)

	writeCheck := func(name, val, label string, checked bool) {
		buf.WriteString(`<label class="check-row small"><input type="checkbox" name="`)
		buf.WriteString(name)
		buf.WriteString(`" value="`)
		writeEscapedHTML(buf, val)
		buf.WriteByte('"')
		if checked {
			buf.WriteString(` checked`)
		}
		buf.WriteString(`><span>`)
		writeEscapedHTML(buf, label)
		buf.WriteString(`</span></label>`)
	}
	writeCheck("unclassified", "1", "Unclassified works only", data.TaxonomyFlags&model.TaxonomyFlagUnclassifiedOnly != 0)
	writeCheck("unknown_kind", "1", "Unknown kind", data.TaxonomyFlags&model.TaxonomyFlagUnknownKind != 0)
	writeCheck("unknown_genre", "1", "Unknown genre/subject/form", data.TaxonomyFlags&model.TaxonomyFlagUnknownGenre != 0)
	writeCheck("unknown_tone", "1", "Unknown tone", data.TaxonomyFlags&model.TaxonomyFlagUnknownTone != 0)
	for _, def := range allProfileAxes {
		bit := model.ProfileFilterBit(def.Axis, model.AxisUnknown)
		writeCheck("profile", def.Key+":unknown", "Unknown "+strings.ToLower(def.Label), data.ProfileInclude&bit != 0)
	}
	buf.WriteString(`<button class="btn btn-primary btn-sm" type="submit">Apply</button></form></div></details>`)
}

func writeFilterGuideMenu(buf *bytes.Buffer) {
	buf.WriteString(`<details class="filter-menu"><summary>Filter guide</summary><div class="filter-menu-panel smart-save-panel"><div class="stack small">`)
	buf.WriteString(`<div><strong>Demand</strong>: Attention and effort asked of the reader &mdash; not page count or cast size.</div>`)
	buf.WriteString(`<div><strong>Pace</strong>: Forward momentum and tempo &mdash; not reading difficulty.</div>`)
	buf.WriteString(`<div><strong>Tense</strong>: Suspense, danger, or dread &mdash; not emotional anguish (use Heavy).</div>`)
	buf.WriteString(`<div><strong>Heavy</strong>: Sustained grief, trauma, or emotional weight &mdash; not simply &ldquo;someone dies&rdquo;.</div>`)
	buf.WriteString(`<div><strong>Gentle</strong>: Soft emotional landing and warmth &mdash; not simply a happy ending.</div>`)
	buf.WriteString(`<div><strong>Dip-in</strong>: Readable in standalone pieces, chapters, or essays &mdash; not trivial or light.</div>`)
	buf.WriteString(`</div></div></details>`)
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

func writeAudioHoursFilterMenu(buf *bytes.Buffer, p shelfQueryParams) {
	active := p.MinAudioHours != "" || p.MaxAudioHours != ""
	activeLabel := ""
	for _, opt := range allAudioHoursFilterOptions {
		if p.MinAudioHours == opt.Min && p.MaxAudioHours == opt.Max {
			activeLabel = opt.Label
			break
		}
	}
	if active && activeLabel == "" {
		switch {
		case p.MinAudioHours != "" && p.MaxAudioHours != "":
			activeLabel = p.MinAudioHours + "–" + p.MaxAudioHours + "h"
		case p.MinAudioHours != "":
			activeLabel = p.MinAudioHours + "h+"
		default:
			activeLabel = "≤" + p.MaxAudioHours + "h"
		}
	}
	buf.WriteString(`<details class="filter-menu`)
	if active {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Audio`)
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
	writeShelfHrefPair(buf, p, "min_audio_hours", "", "max_audio_hours", "")
	buf.WriteString(`">Any duration</a>`)
	for _, opt := range allAudioHoursFilterOptions {
		buf.WriteString(`<a class="filter-menu-item`)
		if p.MinAudioHours == opt.Min && p.MaxAudioHours == opt.Max {
			buf.WriteString(` is-active`)
		}
		buf.WriteString(`" href="`)
		writeShelfHrefPair(buf, p, "min_audio_hours", opt.Min, "max_audio_hours", opt.Max)
		buf.WriteString(`">`)
		writeEscapedHTML(buf, opt.Label)
		buf.WriteString(`</a>`)
	}
	buf.WriteString(`</div></details>`)
}

func writeContributorFilterMenu(buf *bytes.Buffer, p shelfQueryParams) {
	buf.WriteString(`<details class="filter-menu`)
	if p.Contributor != "" {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Contributor`)
	if p.Contributor != "" {
		buf.WriteString(`: `)
		writeEscapedHTML(buf, p.Contributor)
	}
	buf.WriteString(`</summary><div class="filter-menu-panel smart-save-panel"><form method="get" action="/shelf" class="stack">`)
	writeShelfFilterHiddenInputs(buf, p, "contributor", "", false)
	buf.WriteString(`<label class="sr-only" for="f-contributor">Contributor</label><input id="f-contributor" name="contributor" type="search" maxlength="128" value="`)
	writeEscapedHTML(buf, p.Contributor)
	buf.WriteString(`" placeholder="Translator or narrator"><button class="btn btn-primary btn-sm" type="submit">Apply</button>`)
	if p.Contributor != "" {
		buf.WriteString(`<a class="filter-menu-item" href="`)
		writeShelfHref(buf, p, "contributor", "", 0)
		buf.WriteString(`">Any contributor</a>`)
	}
	buf.WriteString(`</form></div></details>`)
}

func writeLanguageFilterMenu(buf *bytes.Buffer, p shelfQueryParams) {
	buf.WriteString(`<details class="filter-menu`)
	if p.Language != "" {
		buf.WriteString(` filter-menu-active`)
	}
	buf.WriteString(`"><summary>Language`)
	if p.Language != "" {
		buf.WriteString(`: `)
		writeEscapedHTML(buf, p.Language)
	}
	buf.WriteString(`</summary><div class="filter-menu-panel smart-save-panel"><form method="get" action="/shelf" class="stack">`)
	writeShelfFilterHiddenInputs(buf, p, "language", "", false)
	buf.WriteString(`<label class="sr-only" for="f-language">Language</label><input id="f-language" name="language" type="search" maxlength="32" value="`)
	writeEscapedHTML(buf, p.Language)
	buf.WriteString(`" placeholder="e.g. eng, fra, jpn"><button class="btn btn-primary btn-sm" type="submit">Apply</button>`)
	if p.Language != "" {
		buf.WriteString(`<a class="filter-menu-item" href="`)
		writeShelfHref(buf, p, "language", "", 0)
		buf.WriteString(`">Any language</a>`)
	}
	buf.WriteString(`</form></div></details>`)
}

func writeEraPresetChips(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	buf.WriteString(`<div class="filter-chips" aria-label="Publication eras">`)
	for _, ep := range model.EraPresets {
		minStr := strconv.Itoa(int(ep.MinYear))
		maxStr := strconv.Itoa(int(ep.MaxYear))
		isActive := data.MinPubYear == ep.MinYear && data.MaxPubYear == ep.MaxYear
		buf.WriteString(`<a class="`)
		if isActive {
			buf.WriteString(`filter-chip`)
		} else {
			buf.WriteString(`smart-pill`)
		}
		buf.WriteString(`" href="`)
		if isActive {
			writeShelfHrefPair(buf, p, "min_pub_year", "", "max_pub_year", "")
		} else {
			writeShelfHrefPair(buf, p, "min_pub_year", minStr, "max_pub_year", maxStr)
		}
		buf.WriteString(`">`)
		writeEscapedHTML(buf, ep.Label)
		buf.WriteString(`</a>`)
	}
	buf.WriteString(`</div>`)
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
	writeShelfFilterHiddenInputs(buf, p, "q", "", true)
	buf.WriteString(`    <label class="sr-only" for="f-q">Search shelf</label>
    <input id="f-q" name="q" type="search" autocomplete="off" value="`)
	writeEscapedHTML(buf, p.Q)
	buf.WriteString(`" placeholder="Search title or author…">
    <button class="btn btn-sm" type="submit">Search</button>
  </form>

  `)
	writeShelfFilterBar(buf, data)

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
			writeShelfFilterHiddenInputs(buf, p, "pick_three", "show", false)
			buf.WriteString(`<label class="sr-only" for="smart-name">Smart shelf name</label><input id="smart-name" name="name" type="text" maxlength="64" required placeholder="e.g. Dip-in Essays"><button class="btn btn-primary btn-sm" type="submit">Save</button></form></div></details>`)
		}
		buf.WriteString(`</div>`)
	}
	buf.WriteString(`</div>`)
}

func writeShelfFilterBar(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	buf.WriteString(`<div id="shelf-filters" class="shelf-filters"><div class="filter-bar">`)

	if len(data.Shelves) > 0 {
		shelfOpts := make([]optionItem, len(data.Shelves))
		for i, sh := range data.Shelves {
			shelfOpts[i] = optionItem{Value: strconv.Itoa(int(sh.Slot)), Label: sh.Name}
		}
		writeFilterMenu(buf, "Shelf", activeOptionLabel(shelfOpts, p.Shelf), "shelf", p.Shelf, "All shelves", p, shelfOpts)
	}

	// Flagship Dip-in filter and quick Exclude Cumulative toggle.
	dipInBit := model.ProfileFilterBit(model.AxisContinuity, model.AxisExtremeA)
	cumBit := model.ProfileFilterBit(model.AxisContinuity, model.AxisExtremeB)
	dipInActive := data.ProfileInclude&dipInBit != 0
	buf.WriteString(`<a class="filter-toggle`)
	if dipInActive {
		buf.WriteString(` filter-toggle-active`)
	}
	buf.WriteString(`" href="`)
	writeShelfHrefPair(buf, p,
		"profile", formatProfileFilterParam(data.ProfileInclude^dipInBit),
		"profile_exclude", formatProfileFilterParam(data.ProfileExclude&^dipInBit),
	)
	buf.WriteString(`">Dip-in</a>`)

	excCumActive := data.ProfileExclude&cumBit != 0
	buf.WriteString(`<a class="filter-toggle`)
	if excCumActive {
		buf.WriteString(` filter-toggle-active`)
	}
	buf.WriteString(`" href="`)
	writeShelfHrefPair(buf, p,
		"profile", formatProfileFilterParam(data.ProfileInclude&^cumBit),
		"profile_exclude", formatProfileFilterParam(data.ProfileExclude^cumBit),
	)
	buf.WriteString(`">Exclude Cumulative</a>`)

	writeProfileFilterMenu(buf, data)
	writeToneFilterMenu(buf, data)
	writeGenreGroupMenu(buf, "Kind", model.KindMask, allKindOptions, data)
	writeGenreGroupMenu(buf, "Genre", model.GenreMask, allGenreOptions, data)
	writeGenreGroupMenu(buf, "Subject", model.SubjectMask, allSubjectOptions, data)
	writeGenreGroupMenu(buf, "Form", model.FormMask, allFormOptions, data)
	writeUnknownTaxonomyMenu(buf, data)

	writeFilterMenu(buf, "Format", activeOptionLabel(data.Formats, p.Format), "format", p.Format, "Any format", p, data.Formats)
	writeFilterMenu(buf, "Abridged", activeOptionLabel(allAbridgedFilterOptions, p.Abridged), "abridged", p.Abridged, "Any edition", p, allAbridgedFilterOptions)
	writeLanguageFilterMenu(buf, p)
	writeAudioHoursFilterMenu(buf, p)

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

	buf.WriteString(`<a class="filter-toggle`)
	nextFav := "1"
	if p.FavoriteOnly == "1" {
		buf.WriteString(` filter-toggle-active`)
		nextFav = ""
	}
	buf.WriteString(`" href="`)
	writeShelfHref(buf, p, "favorite_only", nextFav, 0)
	buf.WriteString(`">Favorites</a>`)

	buf.WriteString(`<a class="filter-toggle`)
	nextNotes := "1"
	if p.HasNotes == "1" {
		buf.WriteString(` filter-toggle-active`)
		nextNotes = ""
	}
	buf.WriteString(`" href="`)
	writeShelfHref(buf, p, "has_notes", nextNotes, 0)
	buf.WriteString(`">Has notes</a>`)

	buf.WriteString(`<a class="filter-toggle`)
	nextQuote := "1"
	if p.HasQuote == "1" {
		buf.WriteString(` filter-toggle-active`)
		nextQuote = ""
	}
	buf.WriteString(`" href="`)
	writeShelfHref(buf, p, "has_quote", nextQuote, 0)
	buf.WriteString(`">Has quote</a>`)

	writeFilterMenu(buf, "DNF", activeOptionLabel(allDNFKindFilterOptions, p.DNFKind), "dnf_kind", p.DNFKind, "Any DNF", p, allDNFKindFilterOptions)
	writeContributorFilterMenu(buf, p)

	// "Pick three" button: samples up to 3 matching TBR books without replacement pre-pagination.
	buf.WriteString(`<a class="filter-toggle`)
	nextPick := "1"
	if p.PickThree == "1" {
		buf.WriteString(` filter-toggle-active`)
		nextPick = ""
	}
	buf.WriteString(`" href="`)
	writeShelfHref(buf, p, "pick_three", nextPick, 0)
	buf.WriteString(`">Pick three</a>`)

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
	writeFilterGuideMenu(buf)

	if data.HasAnyFilters {
		buf.WriteString(`<a class="btn btn-sm" href="/shelf">Clear</a>`)
	}

	writeShelfCount(buf, data)
	buf.WriteString(`
  </div>`)
	writeEraPresetChips(buf, data)
	writeActiveFilterChips(buf, data)
	buf.WriteString(`</div>`)
}

func writeActiveFilterChips(buf *bytes.Buffer, data *shelfPageData) {
	p := data.Params
	if p.Author == "" && p.Series == "" && p.Contributor == "" && p.Language == "" &&
		p.MinPubYear == "" && p.MaxPubYear == "" && p.MinAudioHours == "" && p.MaxAudioHours == "" &&
		p.FavoriteOnly == "" && p.DNFKind == "" && p.Abridged == "" && p.HasNotes == "" && p.HasQuote == "" &&
		p.GenreExclude == "" && p.ProfileExclude == "" && p.ToneExclude == "" &&
		p.Unclassified == "" && p.UnknownTone == "" && p.UnknownGenre == "" && p.UnknownKind == "" && p.PickThree == "" {
		return
	}
	buf.WriteString(`<div class="filter-chips" aria-label="Active collection filters">`)
	if p.Author != "" {
		writeFilterChip(buf, p, "Author", p.Author, "author", "")
	}
	if p.Series != "" {
		writeFilterChip(buf, p, "Series", p.Series, "series", "")
	}
	if p.Contributor != "" {
		writeFilterChip(buf, p, "Contributor", p.Contributor, "contributor", "")
	}
	if p.Language != "" {
		writeFilterChip(buf, p, "Language", p.Language, "language", "")
	}
	if p.MinPubYear != "" || p.MaxPubYear != "" {
		pubLabel := ""
		if ep, ok := findMatchingEraPreset(data.MinPubYear, data.MaxPubYear); ok {
			pubLabel = ep.Label
		} else {
			minLabel := formatYearParam(p.MinPubYear)
			maxLabel := formatYearParam(p.MaxPubYear)
			switch {
			case p.MinPubYear != "" && p.MaxPubYear != "":
				pubLabel = minLabel + "–" + maxLabel
			case p.MinPubYear != "":
				pubLabel = minLabel + "+"
			default:
				pubLabel = "Pre-" + maxLabel
			}
		}
		writeFilterChip(buf, p, "Published", pubLabel, "min_pub_year", "max_pub_year")
	}
	if p.MinAudioHours != "" || p.MaxAudioHours != "" {
		audioLabel := ""
		switch {
		case p.MinAudioHours != "" && p.MaxAudioHours != "":
			audioLabel = p.MinAudioHours + "–" + p.MaxAudioHours + "h"
		case p.MinAudioHours != "":
			audioLabel = p.MinAudioHours + "h+"
		default:
			audioLabel = "≤" + p.MaxAudioHours + "h"
		}
		writeFilterChip(buf, p, "Audio", audioLabel, "min_audio_hours", "max_audio_hours")
	}
	if p.GenreExclude != "" {
		writeFilterChip(buf, p, "Exclude genre", p.GenreExclude, "genre_exclude", "")
	}
	if p.ProfileExclude != "" {
		writeFilterChip(buf, p, "Exclude profile", strings.Join(profileFilterLabels(data.ProfileExclude), ", "), "profile_exclude", "")
	}
	if p.ToneExclude != "" {
		writeFilterChip(buf, p, "Exclude tone", p.ToneExclude, "tone_exclude", "")
	}
	if p.Unclassified != "" {
		writeFilterChip(buf, p, "Unclassified only", "", "unclassified", "")
	}
	if p.UnknownKind != "" {
		writeFilterChip(buf, p, "Unknown kind", "", "unknown_kind", "")
	}
	if p.UnknownGenre != "" {
		writeFilterChip(buf, p, "Unknown genre", "", "unknown_genre", "")
	}
	if p.UnknownTone != "" {
		writeFilterChip(buf, p, "Unknown tone", "", "unknown_tone", "")
	}
	if p.PickThree != "" {
		writeFilterChip(buf, p, "Pick three (TBR)", "", "pick_three", "")
	}
	if p.FavoriteOnly != "" {
		writeFilterChip(buf, p, "Favorites", "", "favorite_only", "")
	}
	if p.DNFKind != "" {
		writeFilterChip(buf, p, "DNF", activeOptionLabel(allDNFKindFilterOptions, p.DNFKind), "dnf_kind", "")
	}
	if p.Abridged != "" {
		writeFilterChip(buf, p, "Edition", activeOptionLabel(allAbridgedFilterOptions, p.Abridged), "abridged", "")
	}
	if p.HasNotes != "" {
		writeFilterChip(buf, p, "Has notes", "", "has_notes", "")
	}
	if p.HasQuote != "" {
		writeFilterChip(buf, p, "Has quote", "", "has_quote", "")
	}
	buf.WriteString(`</div>`)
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

func writeShelfBulkForm(buf *bytes.Buffer, data *shelfPageData) {
	buf.WriteString(`<details class="filter-menu"><summary>Bulk edit</summary><div class="filter-menu-panel"><form id="bulk-form" method="post" action="/shelf/bulk" class="stack" aria-label="Bulk edit selected books">`)
	writeHiddenInput(buf, "csrf", data.BulkCSRF)
	buf.WriteString(`<input type="hidden" name="return" value="`)
	writeShelfHrefBase(buf, data.Params, "", "", "", "", data.Page)
	buf.WriteString(`">`)
	if data.IsTrash {
		buf.WriteString(`<input type="hidden" name="action" value="restore_book">`)
		buf.WriteString(`<button class="btn btn-sm" type="submit">Restore selected</button>`)
	} else {
		buf.WriteString(`<fieldset><legend class="small muted">Action</legend>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="set_status" checked> Set status</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="add_shelf"> Add to shelf</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="remove_shelf"> Remove from shelf</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="set_favorite"> Set favorite</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="add_owned_format"> Add owned format</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="remove_owned_format"> Remove owned format</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="set_owned_formats"> Set owned formats</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="action" value="remove_book"> Move to trash</label>`)
		buf.WriteString(`</fieldset>`)

		buf.WriteString(`<fieldset><legend class="small muted">Status</legend>`)
		buf.WriteString(`<label class="small"><input type="radio" name="status" value="" checked> Unset</label>`)
		for _, opt := range allStatusOptions {
			buf.WriteString(`<label class="small"><input type="radio" name="status" value="`)
			writeEscapedHTML(buf, opt.Value)
			buf.WriteString(`"> `)
			writeEscapedHTML(buf, opt.Label)
			buf.WriteString(`</label>`)
		}
		buf.WriteString(`</fieldset>`)

		buf.WriteString(`<fieldset><legend class="small muted">DNF kind</legend>`)
		buf.WriteString(`<label class="small"><input type="radio" name="dnf_kind" value="" checked> Unspecified</label>`)
		for _, opt := range allDNFKindFilterOptions {
			buf.WriteString(`<label class="small"><input type="radio" name="dnf_kind" value="`)
			writeEscapedHTML(buf, opt.Value)
			buf.WriteString(`"> `)
			writeEscapedHTML(buf, opt.Label)
			buf.WriteString(`</label>`)
		}
		buf.WriteString(`</fieldset>`)

		if len(data.Shelves) > 0 {
			buf.WriteString(`<fieldset><legend class="small muted">Shelf</legend>`)
			for _, sh := range data.Shelves {
				buf.WriteString(`<label class="small"><input type="radio" name="shelf_slot" value="`)
				writeUint(buf, uint64(sh.Slot))
				buf.WriteString(`"> `)
				writeEscapedHTML(buf, sh.Name)
				buf.WriteString(`</label>`)
			}
			buf.WriteString(`</fieldset>`)
		}

		buf.WriteString(`<fieldset><legend class="small muted">Favorite</legend>`)
		buf.WriteString(`<label class="small"><input type="radio" name="favorite" value="1"> Favorite</label>`)
		buf.WriteString(`<label class="small"><input type="radio" name="favorite" value="0"> Not favorite</label>`)
		buf.WriteString(`</fieldset>`)

		buf.WriteString(`<fieldset><legend class="small muted">Owned formats</legend>`)
		for _, opt := range allFormatOptions {
			buf.WriteString(`<label class="small"><input type="checkbox" name="owned_formats" value="`)
			writeEscapedHTML(buf, opt.Value)
			buf.WriteString(`"> `)
			writeEscapedHTML(buf, opt.Label)
			buf.WriteString(`</label>`)
		}
		buf.WriteString(`</fieldset>`)
		buf.WriteString(`<button class="btn btn-sm" type="submit">Apply to selected</button>`)
	}
	buf.WriteString(`</form></div></details>`)
}

func writeShelfResults(w http.ResponseWriter, buf *bytes.Buffer, data *shelfPageData) error {
	p := data.Params
	buf.WriteString(`<div id="shelf-results" aria-live="polite">`)
	if len(data.Cards) > 0 {
		writeShelfBulkForm(buf, data)
		buf.WriteString(`<div class="book-grid">`)
		for i := range data.Cards {
			card := &data.Cards[i]
			buf.WriteString(`<div class="book-card">`)
			buf.WriteString(`<label class="small muted"><input type="checkbox" name="work_ids" value="`)
			writeUint(buf, uint64(card.Work.ID))
			buf.WriteString(`" form="bulk-form"> Select</label>`)
			buf.WriteString(`<a href="/book/`)
			writeUint(buf, uint64(card.Work.ID))
			buf.WriteString(`"><div class="book-cover-frame">`)
			title := card.DisplayTitle
			if title == "" {
				title = displayTitle(card.Work.Title, card.Edition)
			}
			if card.CoverURL == "" && card.Work.ID != 0 {
				buf.WriteString(`<img src="/covers/work/`)
				writeUint(buf, uint64(card.Work.ID))
				buf.WriteString(`" alt="Cover of `)
				writeEscapedHTML(buf, title)
				buf.WriteString(`" loading="lazy" decoding="async">`)
			} else if isSafeRelativeURL(card.CoverURL) {
				buf.WriteString(`<img src="`)
				writeEscapedHTML(buf, card.CoverURL)
				buf.WriteString(`" alt="Cover of `)
				writeEscapedHTML(buf, title)
				buf.WriteString(`" loading="lazy" decoding="async">`)
			}
			buf.WriteString(`</div><div class="book-card-title">`)
			writeEscapedHTML(buf, title)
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
			switch card.EffectiveProfile.Continuity() {
			case model.AxisExtremeA:
				buf.WriteString(`<span class="badge">Dip-in</span>`)
			case model.AxisExtremeB:
				buf.WriteString(`<span class="badge">Cumulative</span>`)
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
				buf.WriteString(`</a></div>`)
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
