package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"pagezero/internal/model"
	"pagezero/internal/store"
)

type SearchOptions struct {
	Limit         int
	IncludeRemote bool
}

type SearchHit struct {
	Work       model.Work
	Edition    model.Edition
	InLibrary  bool
	UserStatus model.Status
}

type SearchResults struct {
	Hits []SearchHit
}

type RemoteEdition struct {
	model.Edition
	WorkKey string
}

func (c *Catalog) SearchCombined(ctx context.Context, userID uint32, query string, opts SearchOptions) (SearchResults, error) {
	limit := searchLimit(opts.Limit, 20)
	query = model.NormalizeWhitespace(query)
	isbn := validISBN(query)
	if isbn != "" {
		if ed, ok := c.localISBN(isbn); ok {
			work, _ := c.st.GetWork(ed.WorkID)
			return c.annotate(userID, []SearchHit{{Work: work, Edition: ed}})
		}
	}
	var local []model.Work
	if isbn == "" {
		local = c.st.SearchWorks(query, limit)
	}
	var remote []SearchHit
	var remoteErr error
	if !c.opts.DisableRemote && query != "" && (isbn != "" || opts.IncludeRemote || len(local) < 5) {
		remote, remoteErr = c.remoteSearch(ctx, query, isbn, limit)
	}
	var hits []SearchHit
	keys, names := make(map[string]bool), make(map[[2]string]bool)
	add := func(h SearchHit) {
		name := workName(h.Work)
		if len(hits) < limit && !names[name] && (h.Work.Key == "" || !keys[h.Work.Key]) {
			keys[h.Work.Key], names[name] = true, true
			hits = append(hits, h)
		}
	}
	for _, w := range local {
		add(SearchHit{Work: w})
	}
	// Prefer stored matches even when the search index ranked their canonical title lower.
	for i, h := range remote {
		if isbn == "" {
			if work, ok := c.st.FindWorkByKey(h.Work.Key); ok {
				add(SearchHit{Work: work})
				remote[i].Work.ID = work.ID
			}
		}
	}
	for _, h := range remote {
		if h.Work.ID == 0 || isbn != "" {
			add(h)
		}
	}
	result, err := c.annotate(userID, hits)
	if err != nil {
		return result, err
	}
	return result, remoteErr
}

func (c *Catalog) annotate(userID uint32, hits []SearchHit) (SearchResults, error) {
	if userID == 0 || len(hits) == 0 {
		return SearchResults{Hits: hits}, nil
	}
	err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		for i := range hits {
			if b, ok := v.GetBook(hits[i].Work.ID); ok {
				hits[i].InLibrary, hits[i].UserStatus = true, b.Status
			}
		}
		return nil
	})
	return SearchResults{Hits: hits}, err
}

func searchLimit(limit, fallback int) int {
	if limit <= 0 {
		return fallback
	}
	return min(limit, 100)
}

func workName(w model.Work) [2]string {
	var author string
	if len(w.Authors) > 0 {
		author = w.Authors[0]
	}
	return [2]string{normalized(w.Title), normalized(author)}
}

func normalized(s string) string { return strings.ToLower(model.NormalizeWhitespace(s)) }

func validISBN(s string) string {
	s = model.CleanISBN(s)
	if _, ok := model.ISBN10To13(s); ok {
		return s
	}
	if len(s) == 13 && (strings.HasPrefix(s, "978") || strings.HasPrefix(s, "979")) {
		sum := 0
		for i := range len(s) {
			if s[i] < '0' || s[i] > '9' {
				return ""
			}
			sum += int(s[i]-'0') * (1 + 2*(i%2))
		}
		if sum%10 == 0 {
			return s
		}
	}
	return ""
}

func (c *Catalog) localISBN(isbn string) (model.Edition, bool) {
	if ed, ok := c.st.FindEditionByISBN(isbn); ok {
		return ed, true
	}
	// A legacy edition can carry only the ISBN-10 for a 978 ISBN.
	if len(isbn) == 13 && strings.HasPrefix(isbn, "978") {
		stem := isbn[3:12]
		for _, digit := range "0123456789X" {
			isbn10 := stem + string(digit)
			if converted, ok := model.ISBN10To13(isbn10); ok && converted == isbn {
				return c.st.FindEditionByISBN(isbn10)
			}
		}
	}
	return model.Edition{}, false
}

func (c *Catalog) remoteSearch(ctx context.Context, query, isbn string, limit int) ([]SearchHit, error) {
	key := "isbn:" + isbn
	if isbn == "" {
		key = strconv.Itoa(limit) + ":" + normalized(query)
	}
	if ctx.Value(importLookup{}) == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.SearchTimeout)
		defer cancel()
	}
	hits, err := c.searches.do(ctx, key, func(flightCtx context.Context) ([]SearchHit, error) {
		if cached, ok := c.cached(key); ok {
			return cached, nil
		}
		searchCtx := flightCtx
		if flightCtx.Value(importLookup{}) == nil {
			var cancel context.CancelFunc
			searchCtx, cancel = context.WithTimeout(flightCtx, c.opts.SearchTimeout)
			defer cancel()
		}
		var hits []SearchHit
		var err error
		if isbn != "" {
			var hit SearchHit
			hit, _, err = c.remoteBook(searchCtx, "", "", isbn)
			if err == nil {
				hits = []SearchHit{hit}
			} else if err == remoteStatus(http.StatusNotFound) {
				err = nil
			}
		} else {
			hits, err = c.searchTitles(searchCtx, query, limit)
		}
		if err == nil {
			c.remember(key, hits)
		}
		return hits, err
	})
	hits = slices.Clone(hits)
	for i := range hits {
		hits[i].Work.Authors = slices.Clone(hits[i].Work.Authors)
		hits[i].Edition.Contributors = slices.Clone(hits[i].Edition.Contributors)
	}
	return hits, err
}

type olKey struct {
	Key string
}

type olAuthor struct {
	olKey
	Author olKey
}

type olBook struct {
	Key          string
	Title        string
	Subtitle     string
	Description  json.RawMessage
	Subjects     []string
	Authors      []olAuthor
	Works        []olKey
	Languages    []olKey
	Covers       []int64
	ISBN10       []string `json:"isbn_10"`
	ISBN13       []string `json:"isbn_13"`
	Identifiers  map[string][]string
	Contributors []struct {
		Role string
		Name string
	}
	Publishers     []string
	PublishDate    string `json:"publish_date"`
	FirstPublish   string `json:"first_publish_date"`
	PhysicalFormat string `json:"physical_format"`
	Pagination     string
	Pages          uint32 `json:"number_of_pages"`
	MedianPages    uint32 `json:"number_of_pages_median"`
}

type olSearchDoc struct {
	Key          string
	Title        string
	Authors      []string `json:"author_name"`
	EditionKeys  []string `json:"edition_key"`
	CoverEdition string   `json:"cover_edition_key"`
	Year         int16    `json:"first_publish_year"`
	MedianPages  uint32   `json:"number_of_pages_median"`
	Cover        int64    `json:"cover_i"`
	Subjects     []string `json:"subject"`
}

func (c *Catalog) getJSON(ctx context.Context, path string, dst any) error {
	p, err := c.fetch(ctx, c.opts.OpenLibraryBaseURL, path, c.opts.SearchTimeout, maxJSON)
	if err != nil {
		return err
	}
	return json.Unmarshal(p, dst)
}

func (c *Catalog) searchTitles(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	q := url.Values{
		"q": {query}, "limit": {strconv.Itoa(limit)},
		"fields": {"key,title,author_name,edition_key,first_publish_year,number_of_pages_median,cover_i,cover_edition_key,subject"},
	}
	var result struct{ Docs []olSearchDoc }
	if err := c.getJSON(ctx, "/search.json?"+q.Encode(), &result); err != nil {
		return nil, err
	}
	var hits []SearchHit
	for _, doc := range result.Docs[:min(len(result.Docs), limit)] {
		key := olID(doc.Key, "works", 'W')
		if key == "" || normalized(doc.Title) == "" {
			continue
		}
		editionKey := olID(doc.CoverEdition, "books", 'M')
		for _, raw := range doc.EditionKeys {
			if editionKey != "" {
				break
			}
			editionKey = olID(raw, "books", 'M')
		}
		hits = append(hits, SearchHit{
			Work: model.Work{Key: key, Title: model.NormalizeWhitespace(doc.Title), Authors: cleanStrings(doc.Authors),
				Year: doc.Year, MedianPages: doc.MedianPages, GenreThemes: MapSubjectsToGenres(doc.Subjects)},
			Edition: model.Edition{OpenLibraryKey: editionKey, Title: doc.Title, OpenLibraryCoverID: coverID(doc.Cover)},
		})
	}
	return hits, nil
}

func olID(key, kind string, suffix byte) string {
	prefix := "/" + kind + "/"
	id := strings.TrimPrefix(key, prefix)
	if len(id) < 4 || !strings.HasPrefix(id, "OL") || id[len(id)-1] != suffix {
		return ""
	}
	for i := 2; i < len(id)-1; i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
	}
	return prefix + id
}

func (c *Catalog) remoteBook(ctx context.Context, workKey, editionKey, isbn string) (SearchHit, model.WorkMeta, error) {
	var ed, work olBook
	path := editionKey
	if path == "" && isbn != "" {
		path = "/isbn/" + isbn
	}
	if path == "" {
		return SearchHit{}, model.WorkMeta{}, store.ErrInvalid
	}
	if err := c.getJSON(ctx, path+".json", &ed); err != nil {
		return SearchHit{}, model.WorkMeta{}, err
	}
	if key := olID(ed.Key, "books", 'M'); key != "" {
		if editionKey != "" && editionKey != key {
			return SearchHit{}, model.WorkMeta{}, store.ErrConflict
		}
		editionKey = key
	}
	if editionKey == "" {
		return SearchHit{}, model.WorkMeta{}, store.ErrInvalid
	}
	var parent string
	for _, link := range ed.Works {
		key := olID(link.Key, "works", 'W')
		if parent == "" {
			parent = key
		}
		if key != "" && key == workKey {
			parent = key
			break
		}
	}
	if workKey != "" && parent != "" && workKey != parent {
		return SearchHit{}, model.WorkMeta{}, store.ErrConflict
	}
	workKey = first(workKey, parent)
	w := model.Work{}
	if workKey != "" {
		if local, ok := c.st.FindWorkByKey(workKey); ok {
			w = local
		}
	}
	_, haveMeta := c.st.GetWorkMeta(w.ID)
	if workKey != "" && !haveMeta {
		if err := c.getJSON(ctx, workKey+".json", &work); err != nil && err != remoteStatus(http.StatusNotFound) {
			return SearchHit{}, model.WorkMeta{}, err
		}
	}
	edition := ed.edition(isbn)
	edition.OpenLibraryKey = editionKey
	if edition.OpenLibraryCoverID == 0 {
		edition.OpenLibraryCoverID = firstCover(work.Covers)
	}
	subjects := cleanStrings(append(work.Subjects, ed.Subjects...))
	meta := model.WorkMeta{Subtitle: first(work.Subtitle, ed.Subtitle),
		Description: first(description(work.Description), description(ed.Description)), Subjects: subjects}
	if w.ID != 0 {
		return SearchHit{Work: w, Edition: edition}, meta, nil
	}
	authors := work.Authors
	if len(authors) == 0 {
		authors = ed.Authors
	}
	var names []string
	for _, a := range authors[:min(len(authors), 16)] {
		if key := olID(first(a.Author.Key, a.Key), "authors", 'A'); key != "" {
			var author struct{ Name string }
			if err := c.getJSON(ctx, key+".json", &author); err != nil && err != remoteStatus(http.StatusNotFound) {
				return SearchHit{}, model.WorkMeta{}, err
			}
			names = append(names, author.Name)
		}
	}
	if len(cleanStrings(names)) == 0 {
		for _, person := range edition.Contributors {
			if strings.EqualFold(person.Role, "author") {
				names = append(names, person.Name)
			}
		}
	}
	w = model.Work{Key: workKey, Title: model.NormalizeWhitespace(first(work.Title, edition.Title)), Authors: cleanStrings(names),
		Year: year(first(work.FirstPublish, ed.FirstPublish)), MedianPages: work.MedianPages, GenreThemes: MapSubjectsToGenres(subjects)}
	if w.Year == 0 {
		w.Year = edition.PublishYear
	}
	if w.MedianPages == 0 {
		w.MedianPages = ed.MedianPages
	}
	return SearchHit{Work: w, Edition: edition}, meta, w.Validate()
}

type remoteBookError struct{ error }

func (e remoteBookError) Unwrap() error { return e.error }

func (c *Catalog) MaterializeOpenLibrary(ctx context.Context, workKey, editionKey, isbn string) (model.Work, model.Edition, error) {
	return c.materialize(ctx, workKey, editionKey, isbn, SearchHit{})
}

func (c *Catalog) materialize(ctx context.Context, workKey, editionKey, isbn string, preview SearchHit) (model.Work, model.Edition, error) {
	if workKey != "" {
		workKey = olID(workKey, "works", 'W')
		if workKey == "" {
			return model.Work{}, model.Edition{}, store.ErrInvalid
		}
	}
	if editionKey != "" {
		editionKey = olID(editionKey, "books", 'M')
		if editionKey == "" {
			return model.Work{}, model.Edition{}, store.ErrInvalid
		}
	}
	isbn = validISBN(isbn)
	if w, ed, ok, err := c.localRemoteBook(workKey, editionKey, isbn); ok || err != nil {
		return w, ed, err
	}
	hit, meta, err := c.remoteBook(ctx, workKey, editionKey, isbn)
	if err != nil {
		return model.Work{}, model.Edition{}, remoteBookError{err}
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.Work{}, model.Edition{}, err
	}
	w, ed := hit.Work, hit.Edition
	if old, existing, ok, err := c.localRemoteBook(w.Key, ed.OpenLibraryKey, first(ed.ISBN13, ed.ISBN10)); ok || err != nil {
		return old, existing, err
	}
	if existing, ok := c.st.FindEditionByGoodreadsID(ed.GoodreadsID); ed.GoodreadsID != "" && ok {
		old, _ := c.st.GetWork(existing.WorkID)
		if old.Key == "" || old.Key == w.Key {
			return old, existing, nil
		}
		return model.Work{}, model.Edition{}, store.ErrConflict
	}
	if old, ok := c.st.FindWorkByKey(w.Key); w.Key != "" && ok {
		w = old
	} else if w.ID == 0 {
		if len(w.Authors) == 0 {
			w.Authors = preview.Work.Authors
		}
		if w.MedianPages == 0 {
			w.MedianPages = preview.Work.MedianPages
		}
		w, err = c.st.PutWork(w)
		if err != nil {
			return w, model.Edition{}, err
		}
	}
	if meta.Description != "" || len(meta.Subjects) != 0 || meta.Subtitle != "" {
		if old, ok := c.st.GetWorkMeta(w.ID); !ok || (old.Description == "" && len(old.Subjects) == 0 && old.Subtitle == "") {
			meta.WorkID, meta.SeriesName, meta.SeriesPosition = w.ID, old.SeriesName, old.SeriesPosition
			if err := c.st.PutWorkMeta(meta); err != nil {
				return w, model.Edition{}, err
			}
		}
	}
	ed.WorkID = w.ID
	ed, err = c.st.PutEdition(ed)
	return w, ed, err
}

func (c *Catalog) localRemoteBook(workKey, editionKey, isbn string) (model.Work, model.Edition, bool, error) {
	var ed model.Edition
	if editionKey != "" {
		ed, _ = c.st.FindEditionByOpenLibraryKey(editionKey)
	}
	if ed.ID == 0 && isbn != "" {
		ed, _ = c.localISBN(isbn)
	}
	if ed.ID != 0 {
		w, _ := c.st.GetWork(ed.WorkID)
		if (workKey != "" && w.Key != "" && w.Key != workKey) ||
			(editionKey != "" && ed.OpenLibraryKey != "" && ed.OpenLibraryKey != editionKey) {
			return model.Work{}, model.Edition{}, false, store.ErrConflict
		}
		return w, ed, true, nil
	}
	if workKey != "" && editionKey == "" && isbn == "" {
		if w, ok := c.st.FindWorkByKey(workKey); ok {
			if eds := c.st.ListEditions(w.ID); len(eds) > 0 {
				return w, eds[0], true, nil
			}
		}
	}
	return model.Work{}, model.Edition{}, false, nil
}

func (c *Catalog) ListRemoteEditions(ctx context.Context, workKey string, limit int) ([]RemoteEdition, error) {
	workKey = olID(workKey, "works", 'W')
	if workKey == "" {
		return nil, store.ErrInvalid
	}
	limit = searchLimit(limit, 25)
	var result struct{ Entries []olBook }
	if err := c.getJSON(ctx, fmt.Sprintf("%s/editions.json?limit=%d", workKey, limit), &result); err != nil {
		return nil, err
	}
	var editions []RemoteEdition
	for _, raw := range result.Entries[:min(limit, len(result.Entries))] {
		ed := raw.edition("")
		if ed.OpenLibraryKey != "" {
			editions = append(editions, RemoteEdition{Edition: ed, WorkKey: workKey})
		}
	}
	return editions, nil
}

var (
	formatSuffix = regexp.MustCompile(`(?i)\s*\[(sound recording|electronic resource)\]\s*$`)
	yearPattern  = regexp.MustCompile(`\b[0-9]{4}\b`)
	audioHours   = regexp.MustCompile(`(?i)\b([0-9]+)\s*h(?:ours?|rs?)?\b(?:[[:space:]]*([0-9]+)\s*m(?:in(?:ute)?s?)?\b)?`)
	audioMinutes = regexp.MustCompile(`(?i)\b([0-9]+)\s*m(?:in(?:ute)?s?)?\b`)
)

func (raw olBook) edition(isbn string) model.Edition {
	format := bookFormat(raw.PhysicalFormat)
	if format == model.FormatUnknown {
		format = bookFormat(formatSuffix.FindString(raw.Title))
	}
	ed := model.Edition{
		Title: model.NormalizeWhitespace(formatSuffix.ReplaceAllString(raw.Title, "")), Format: format,
		OpenLibraryKey: olID(raw.Key, "books", 'M'), OpenLibraryCoverID: firstCover(raw.Covers),
		PublishYear: year(raw.PublishDate), PageCount: raw.Pages, AudioSeconds: audioDuration(raw.Pagination),
	}
	if ed.AudioSeconds != 0 {
		ed.Format = model.FormatAudiobook
	}
	if ed.Format == model.FormatAudiobook {
		ed.PageCount = 0
	}
	for _, s := range append([]string{isbn}, raw.ISBN13...) {
		if s := validISBN(s); len(s) == 13 {
			ed.ISBN13 = s
			break
		}
	}
	for _, s := range append([]string{isbn}, raw.ISBN10...) {
		if s := validISBN(s); len(s) == 10 {
			ed.ISBN10 = s
			break
		}
	}
	if ed.ISBN13 == "" {
		ed.ISBN13, _ = model.ISBN10To13(ed.ISBN10)
	}
	if ids := raw.Identifiers["goodreads"]; len(ids) > 0 {
		ed.GoodreadsID = strings.TrimSpace(ids[0])
	}
	if ids := raw.Identifiers["amazon"]; len(ids) > 0 {
		ed.ASIN = asin(ids[0])
	}
	if len(raw.Languages) > 0 {
		ed.Language = strings.TrimPrefix(raw.Languages[0].Key, "/languages/")
	}
	if len(raw.Publishers) > 0 {
		ed.Publisher = strings.TrimSpace(raw.Publishers[0])
	}
	for _, p := range raw.Contributors {
		person := model.Contributor{Name: model.NormalizeWhitespace(p.Name), Role: model.NormalizeWhitespace(p.Role)}
		if person.Validate() == nil {
			ed.Contributors = append(ed.Contributors, person)
		}
	}
	return ed
}

func coverID(id int64) uint32 {
	if id > 0 && id <= math.MaxUint32 {
		return uint32(id)
	}
	return 0
}

func firstCover(covers []int64) uint32 {
	for _, id := range covers {
		if id := coverID(id); id != 0 {
			return id
		}
	}
	return 0
}

func year(s string) int16 {
	if y, err := strconv.ParseInt(strings.TrimSpace(s), 10, 16); err == nil {
		return int16(y)
	}
	y, _ := strconv.Atoi(yearPattern.FindString(s))
	return int16(y)
}

func audioDuration(s string) uint32 {
	// Separate compact units so "14h30m" and "14h 30m" parse alike.
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "h-", "h ")
	s = compactAudio.ReplaceAllString(s, "${1} ${2}")
	if m := audioHours.FindStringSubmatch(s); m != nil {
		return durationSeconds(m[1], first(m[2], minutePart(s)))
	}
	return durationSeconds("", minutePart(s))
}

var compactAudio = regexp.MustCompile(`([hm])([0-9])`)

func minutePart(s string) string {
	if m := audioMinutes.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func durationSeconds(hours, minutes string) uint32 {
	h, _ := strconv.ParseUint(hours, 10, 32)
	m, _ := strconv.ParseUint(minutes, 10, 32)
	if seconds := h*3600 + m*60; seconds <= math.MaxUint32 {
		return uint32(seconds)
	}
	return 0
}

func description(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var object struct{ Value string }
	_ = json.Unmarshal(raw, &object)
	return strings.TrimSpace(object.Value)
}

func cleanStrings(values []string) []string {
	var cleaned []string
	seen := make(map[string]bool)
	for _, value := range values {
		if value = model.NormalizeWhitespace(value); value != "" && !seen[strings.ToLower(value)] {
			seen[strings.ToLower(value)] = true
			cleaned = append(cleaned, value)
		}
	}
	return cleaned
}

func first(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func MapSubjectsToGenres(subjects []string) (mask model.GenreThemeMask) {
	for _, subject := range subjects {
		subject = normalized(strings.ReplaceAll(subject, "_", " "))
		head, _, _ := strings.Cut(subject, ",")
		head, _, _ = strings.Cut(head, " -- ")
		switch head = strings.TrimSpace(head); head {
		case "science fiction", "science-fiction", "scifi":
			head = "sci-fi"
		case "fantasy fiction":
			head = "fantasy"
		case "detective and mystery stories", "mystery fiction":
			head = "mystery"
		case "thriller fiction", "thrillers", "suspense fiction":
			head = "thriller"
		case "horror fiction", "horror tales":
			head = "horror"
		case "historical fiction":
			head = "historical"
		case "romance fiction", "love stories":
			head = "romance"
		case "adventure stories", "adventure fiction":
			head = "adventure"
		case "dystopian fiction", "dystopias":
			head = "dystopian"
		case "crime fiction", "crime and criminals":
			head = "crime"
		case "classic literature", "classic":
			head = "classics"
		case "literary fiction":
			head = "literary"
		case "non-fiction", "non fiction":
			head = "nonfiction"
		default:
			if strings.HasSuffix(head, " fiction") {
				head = "fiction"
			}
		}
		if genre, ok := model.ParseGenreTheme(head); ok {
			mask |= genre
		}
	}
	return mask
}
