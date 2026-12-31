package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

type SearchOptions struct {
	Limit         int
	IncludeRemote bool
	LocalOnly     bool
}

func (c *Catalog) lookupWorkByKeyOrAlias(key string) (model.Work, bool) {
	if key == "" {
		return model.Work{}, false
	}
	if c.svc != nil {
		return c.svc.GetWorkByKey(key)
	}
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return model.Work{}, false
	}
	normalized := model.NormalizeWorkKey(trimmed)
	var work model.Work
	var ok bool
	c.st.ViewCatalog(func(cv store.CatalogView) {
		var id uint32
		if normalized != "" {
			id, ok = cv.LookupWorkByKeyOrAlias(normalized)
		}
		if !ok && normalized != trimmed {
			id, ok = cv.LookupWorkByKeyOrAlias(trimmed)
		}
		if ok {
			work, ok = cv.GetWork(id)
		}
	})
	return work, ok
}

func (c *Catalog) resolveWorkIDByKeyOrAlias(key string) (uint32, bool) {
	if key == "" {
		return 0, false
	}
	if c.svc != nil {
		return c.svc.ResolveWorkByKey(key)
	}
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return 0, false
	}
	normalized := model.NormalizeWorkKey(trimmed)
	var id uint32
	var ok bool
	c.st.ViewCatalog(func(cv store.CatalogView) {
		if normalized != "" {
			id, ok = cv.LookupWorkByKeyOrAlias(normalized)
		}
		if !ok && normalized != trimmed {
			id, ok = cv.LookupWorkByKeyOrAlias(trimmed)
		}
	})
	return id, ok
}

func (c *Catalog) sameWorkKey(workID uint32, canonicalKey, otherKey string) bool {
	if otherKey == "" {
		return true
	}
	if canonicalKey != "" && canonicalKey == otherKey {
		return true
	}
	if workID == 0 {
		return false
	}
	resolvedID, ok := c.resolveWorkIDByKeyOrAlias(otherKey)
	return ok && resolvedID == workID
}

// HasOLArchive reports whether a local L2 Open Library archive is attached.
func (c *Catalog) HasOLArchive() bool {
	return c != nil && c.opts.OLArchive != nil
}

type SearchHit struct {
	Work         model.Work
	Edition      model.Edition
	EditionCount int
	InLibrary    bool
	UserStatus   model.Status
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
	isbn := model.ValidISBN(query)
	if isbn != "" {
		if ed, ok := c.localISBN(isbn); ok {
			work, _ := c.st.GetWork(ed.WorkID)
			return c.annotate(userID, []SearchHit{{Work: work, Edition: ed}})
		}
		if c.opts.OLArchive != nil {
			hit, _, found, err := c.archiveLookupISBN(isbn)
			if err != nil {
				return SearchResults{}, err
			}
			if found {
				return c.annotate(userID, []SearchHit{hit})
			}
		}
	}
	var local []model.Work
	if isbn == "" {
		local = c.st.SearchWorks(query, limit)
	}
	var l2Hits []SearchHit
	var l2Err error
	if isbn == "" && query != "" && c.opts.OLArchive != nil && (opts.IncludeRemote || len(local) < min(limit, 8)) {
		l2Hits, l2Err = c.archiveColdSearch(query, limit)
	}
	var remote []SearchHit
	var remoteErr error
	if !opts.LocalOnly && !c.opts.DisableRemote && query != "" {
		needRemote := isbn != "" ||
			(opts.IncludeRemote && (c.opts.OLArchive == nil || len(l2Hits) < min(limit, 5))) ||
			(!opts.IncludeRemote && len(local)+len(l2Hits) < 5)
		if needRemote {
			remote, remoteErr = c.remoteSearch(ctx, query, isbn, limit)
		}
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
	for i, h := range l2Hits {
		if h.Work.ID != 0 {
			add(SearchHit{Work: h.Work})
			l2Hits[i].Work.ID = h.Work.ID
		} else if work, ok := c.lookupWorkByKeyOrAlias(h.Work.Key); ok {
			add(SearchHit{Work: work})
			l2Hits[i].Work.ID = work.ID
		}
	}
	for _, h := range l2Hits {
		if h.Work.ID == 0 {
			add(h)
		}
	}
	for i, h := range remote {
		if isbn == "" {
			if work, ok := c.lookupWorkByKeyOrAlias(h.Work.Key); ok {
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
	if remoteErr != nil {
		return result, remoteErr
	}
	return result, l2Err
}

// ErrLibraryLoad wraps errors encountered while reading or hydrating a user's library.
var ErrLibraryLoad = errors.New("library load failed")

func (c *Catalog) annotate(userID uint32, hits []SearchHit) (SearchResults, error) {
	if userID == 0 || len(hits) == 0 {
		return SearchResults{Hits: hits}, nil
	}
	err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		for i := range hits {
			if b, ok := v.GetBook(hits[i].Work.ID); ok && b.DeletedAt == 0 {
				hits[i].InLibrary, hits[i].UserStatus = true, b.Status
			}
		}
		return nil
	})
	if err != nil {
		return SearchResults{Hits: hits}, fmt.Errorf("%w: %w", ErrLibraryLoad, err)
	}
	return SearchResults{Hits: hits}, nil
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

func foldRune(r rune) (string, bool) {
	switch r {
	case 'à', 'á', 'â', 'ã', 'ä', 'å', 'ā', 'ă', 'ą', 'ǎ':
		return "a", true
	case 'æ':
		return "ae", true
	case 'ç', 'ć', 'ĉ', 'ċ', 'č':
		return "c", true
	case 'ď', 'đ', 'ð':
		return "d", true
	case 'è', 'é', 'ê', 'ë', 'ē', 'ĕ', 'ė', 'ę', 'ě':
		return "e", true
	case 'ĝ', 'ğ', 'ġ', 'ģ':
		return "g", true
	case 'ĥ', 'ħ':
		return "h", true
	case 'ì', 'í', 'î', 'ï', 'ĩ', 'ī', 'ĭ', 'į', 'ı':
		return "i", true
	case 'ĵ':
		return "j", true
	case 'ķ':
		return "k", true
	case 'ĺ', 'ļ', 'ľ', 'ŀ', 'ł':
		return "l", true
	case 'ñ', 'ń', 'ņ', 'ň':
		return "n", true
	case 'ò', 'ó', 'ô', 'õ', 'ö', 'ø', 'ō', 'ŏ', 'ő', 'ǒ':
		return "o", true
	case 'œ':
		return "oe", true
	case 'ŕ', 'ŗ', 'ř':
		return "r", true
	case 'ś', 'ŝ', 'ş', 'š', 'ș':
		return "s", true
	case 'ß':
		return "ss", true
	case 'ţ', 'ť', 'ŧ', 'ț':
		return "t", true
	case 'ù', 'ú', 'û', 'ü', 'ũ', 'ū', 'ŭ', 'ů', 'ű', 'ų', 'ǔ':
		return "u", true
	case 'ŵ':
		return "w", true
	case 'ý', 'ÿ', 'ŷ':
		return "y", true
	case 'ź', 'ż', 'ž':
		return "z", true
	case 'þ':
		return "th", true
	default:
		return "", false
	}
}

// FoldMatch normalizes text for exact title/author alias indexing and matching.
func FoldMatch(s string) string {
	return foldMatch(s)
}

func foldMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case '\'', '\u2019', '\u2018', '\u02bc', '`':
			continue
		}
		if rep, ok := foldRune(r); ok {
			b.WriteString(rep)
			lastSpace = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

var (
	reAltTitleSep     = regexp.MustCompile(`(?i)(?:[:;,]\s*or(?:,|\s+)|\s+or,)`)
	reDerivativeTitle = regexp.MustCompile(`(?i)\[\s*adaptation\s*\]|\(\s*adaptation\s*\)|\b(?:adapted by|abridged adaptation|retold by|graphic novel adaptation|sparknotes|cliffsnotes|study guide|summary (?:and|&) analysis)\b`)
)

func hasASCIIFoldPrefix(s, sep string) bool {
	if len(s) < len(sep) {
		return false
	}
	for i := range len(sep) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != sep[i] {
			return false
		}
	}
	return true
}

func mainTitle(s string) string {
	s = model.NormalizeWhitespace(s)
	for i := range s {
		if i == 0 {
			continue
		}
		rest := s[i:]
		for _, sep := range []string{":", ", or ", ", or,", "; or ", "; or,", " or,"} {
			if hasASCIIFoldPrefix(rest, sep) {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

// cleanSearchTitle strips trailing parenthetical (...) and bracketed [...]
// qualifiers from a title while preserving the original core title if stripping
// would leave it empty.
func cleanSearchTitle(s string) string {
	orig := model.NormalizeWhitespace(s)
	if orig == "" {
		return ""
	}
	cur := orig
	for len(cur) > 0 {
		last := cur[len(cur)-1]
		var openCh byte
		switch last {
		case ')':
			openCh = '('
		case ']':
			openCh = '['
		default:
			return cur
		}
		depth := 0
		openIdx := -1
		for i := len(cur) - 1; i >= 0; i-- {
			switch cur[i] {
			case last:
				depth++
			case openCh:
				depth--
				if depth == 0 {
					openIdx = i
				}
			}
			if openIdx >= 0 {
				break
			}
		}
		if openIdx <= 0 {
			break
		}
		next := strings.TrimSpace(cur[:openIdx])
		if next == "" {
			break
		}
		cur = next
	}
	return cur
}

// alternateTitles extracts alternate titles appearing after separators such as
// ": Or,", ": or ", "; or ", ", or,", or " or,".
func alternateTitles(s string) []string {
	cleaned := cleanSearchTitle(s)
	if cleaned == "" {
		return nil
	}
	matches := reAltTitleSep.FindAllStringIndex(cleaned, -1)
	if len(matches) == 0 {
		return nil
	}
	mainFold := foldMatch(mainTitle(cleaned))
	seen := make(map[string]bool, len(matches)+1)
	if mainFold != "" {
		seen[mainFold] = true
	}
	var out []string
	for i, loc := range matches {
		start := loc[1]
		end := len(cleaned)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		part := strings.Trim(cleaned[start:end], " \t\r\n,;:-–—")
		part = cleanSearchTitle(part)
		part = strings.Trim(part, " \t\r\n,;:-–—")
		if part == "" {
			continue
		}
		f := foldMatch(part)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, part)
	}
	return out
}

// isDerivativeTitle conservatively detects adaptation, study-guide, and summary
// titles so canonical works are preferred during import matching and review.
func isDerivativeTitle(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return reDerivativeTitle.MatchString(s)
}

func authorGenerationalSuffix(tokens []string) string {
	for _, tok := range tokens {
		switch tok {
		case "fils", "jr", "sr", "ii", "iii":
			return tok
		}
	}
	return ""
}

func authorPairMatch(a, b string) bool {
	fa, fb := foldMatch(a), foldMatch(b)
	if fa == "" || fb == "" {
		return false
	}
	if fa == fb {
		return true
	}
	ta, tb := strings.Fields(fa), strings.Fields(fb)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	// Do not match across generational suffixes (e.g. "Alexandre Dumas fils" vs "Alexandre Dumas").
	if authorGenerationalSuffix(ta) != authorGenerationalSuffix(tb) {
		return false
	}
	// Handle extra trailing surnames such as "Miguel de Cervantes Saavedra" vs "Miguel de Cervantes".
	short, long := ta, tb
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) >= 2 && slices.Equal(short, long[:len(short)]) {
		return true
	}
	// Handle same surname with matching first initial or first-token prefix.
	lastA, lastB := ta[len(ta)-1], tb[len(tb)-1]
	if lastA != lastB {
		return false
	}
	firstA, firstB := ta[0], tb[0]
	if firstA == "" || firstB == "" {
		return false
	}
	ra, _ := utf8Rune(firstA)
	rb, _ := utf8Rune(firstB)
	return ra == rb || strings.HasPrefix(firstA, firstB) || strings.HasPrefix(firstB, firstA)
}

func utf8Rune(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 0
}

func authorsMatch(a, b []string) bool {
	for _, xa := range a {
		for _, xb := range b {
			if authorPairMatch(xa, xb) {
				return true
			}
		}
	}
	return false
}

func (c *Catalog) localISBN(isbn string) (model.Edition, bool) {
	return c.st.FindEditionByISBN(isbn)
}

func (c *Catalog) remoteSearch(ctx context.Context, query, isbn string, limit int) ([]SearchHit, error) {
	key := "isbn:" + isbn
	if isbn == "" {
		key = strconv.Itoa(limit) + ":" + normalized(query)
	}
	return c.remoteSearchKey(ctx, key, func(searchCtx context.Context) ([]SearchHit, error) {
		if isbn != "" {
			hit, _, err := c.remoteBook(searchCtx, "", "", isbn)
			if err == nil {
				return []SearchHit{hit}, nil
			}
			if err == remoteStatus(http.StatusNotFound) {
				return nil, nil
			}
			return nil, err
		}
		return c.searchTitles(searchCtx, query, limit)
	})
}

func (c *Catalog) searchStructured(ctx context.Context, title, author string, limit int) ([]SearchHit, error) {
	title = model.NormalizeWhitespace(title)
	author = model.NormalizeWhitespace(author)
	if title == "" {
		return nil, nil
	}
	key := "struct:" + strconv.Itoa(limit) + ":" + foldMatch(title) + "\x00" + foldMatch(author)
	return c.remoteSearchKey(ctx, key, func(searchCtx context.Context) ([]SearchHit, error) {
		q := url.Values{
			"title":  {title},
			"limit":  {strconv.Itoa(limit)},
			"fields": {olSearchFields},
		}
		if author != "" {
			q.Set("author", author)
		}
		return c.searchOL(searchCtx, q, limit)
	})
}

func (c *Catalog) remoteSearchKey(ctx context.Context, key string, fn func(context.Context) ([]SearchHit, error)) ([]SearchHit, error) {
	if ctx.Value(importLookup{}) == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.jsonTimeout(ctx))
		defer cancel()
	}
	hits, err := c.searches.do(ctx, key, func(flightCtx context.Context) ([]SearchHit, error) {
		if cached, ok := c.cached(key); ok {
			return cached, nil
		}
		searchCtx := flightCtx
		if flightCtx.Value(importLookup{}) == nil {
			var cancel context.CancelFunc
			searchCtx, cancel = context.WithTimeout(flightCtx, c.jsonTimeout(flightCtx))
			defer cancel()
		}
		hits, err := fn(searchCtx)
		if err == nil && len(hits) > 0 {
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

func mergeISBNHit(isbnHit, other SearchHit) SearchHit {
	if other.EditionCount > isbnHit.EditionCount {
		isbnHit.EditionCount = other.EditionCount
	}
	if isbnHit.Work.ID == 0 && other.Work.ID != 0 {
		isbnHit.Work.ID = other.Work.ID
	}
	if isbnHit.Work.Year == 0 && other.Work.Year != 0 {
		isbnHit.Work.Year = other.Work.Year
	}
	if isbnHit.Work.MedianPages == 0 && other.Work.MedianPages != 0 {
		isbnHit.Work.MedianPages = other.Work.MedianPages
	}
	if isbnHit.Work.GenreThemes == 0 && other.Work.GenreThemes != 0 {
		isbnHit.Work.GenreThemes = other.Work.GenreThemes
	}
	if len(isbnHit.Work.Authors) == 0 && len(other.Work.Authors) > 0 {
		isbnHit.Work.Authors = other.Work.Authors
	}
	if isbnHit.Edition.OpenLibraryKey == "" && other.Edition.OpenLibraryKey != "" {
		isbnHit.Edition.OpenLibraryKey = other.Edition.OpenLibraryKey
	}
	if isbnHit.Edition.OpenLibraryCoverID == 0 && other.Edition.OpenLibraryCoverID != 0 {
		isbnHit.Edition.OpenLibraryCoverID = other.Edition.OpenLibraryCoverID
	}
	return isbnHit
}

// FindRemoteCandidates looks up up to limit deduplicated Open Library candidates
// for an unresolved import row without modifying the local catalog.
func (c *Catalog) FindRemoteCandidates(ctx context.Context, query, author, isbn string, limit int) ([]SearchHit, error) {
	return c.FindRemoteCandidatesWithQuery(ctx, query, author, isbn, "", limit)
}

// FindRemoteCandidatesWithQuery looks up up to limit deduplicated candidates
// across local L2 ol-archive (when attached) and remote Open Library search
// using an optional user-provided overrideQuery, without modifying L1 state.
func (c *Catalog) FindRemoteCandidatesWithQuery(ctx context.Context, rawTitle, rawAuthor, rawISBN, overrideQuery string, limit int) ([]SearchHit, error) {
	if c.opts.DisableRemote && c.opts.OLArchive == nil {
		return nil, errOffline
	}
	ctx = context.WithValue(ctx, longLookup{}, true)
	limit = searchLimit(limit, 5)
	fetchLimit := max(limit*2, 10)
	rawTitle = model.NormalizeWhitespace(rawTitle)
	rawAuthor = model.NormalizeWhitespace(rawAuthor)
	overrideQuery = model.NormalizeWhitespace(overrideQuery)
	isbn := model.ValidISBN(rawISBN)

	targetAuthors := cleanStrings(strings.Split(rawAuthor, ","))
	var primaryAuthor string
	if len(targetAuthors) > 0 {
		primaryAuthor = targetAuthors[0]
	}

	cleaned := cleanSearchTitle(rawTitle)
	main := mainTitle(cleaned)
	if main == "" {
		main = cleaned
	}
	alts := alternateTitles(rawTitle)

	type rankedCandidate struct {
		hit       SearchHit
		isbnMatch bool
	}
	var candidates []rankedCandidate
	var firstErr error
	seen := make(map[string]int)
	add := func(h SearchHit, fromISBN bool) {
		if h.Work.Key == "" && foldMatch(h.Work.Title) == "" {
			return
		}
		k := first(model.NormalizeWorkKey(h.Work.Key), h.Work.Key)
		if k != "" {
			if local, ok := c.lookupWorkByKeyOrAlias(k); ok {
				if local.Key != "" {
					k = local.Key
				}
				if h.Work.ID == 0 {
					h.Work.ID = local.ID
				}
			}
		}
		if k == "" {
			var primary string
			if len(h.Work.Authors) > 0 {
				primary = foldMatch(h.Work.Authors[0])
			}
			k = "t:" + foldMatch(h.Work.Title) + "\x00" + primary
		}
		if idx, exists := seen[k]; exists {
			existing := candidates[idx]
			keep := existing.hit
			switch {
			case existing.isbnMatch && !fromISBN:
				keep = mergeISBNHit(existing.hit, h)
			case fromISBN && !existing.isbnMatch:
				keep = mergeISBNHit(h, existing.hit)
			case h.EditionCount > keep.EditionCount ||
				(keep.Edition.OpenLibraryKey == "" && h.Edition.OpenLibraryKey != ""):
				if keep.Work.ID != 0 && h.Work.ID == 0 {
					h.Work.ID = keep.Work.ID
				}
				keep = h
			case keep.Work.ID == 0 && h.Work.ID != 0:
				keep.Work.ID = h.Work.ID
			}
			candidates[idx] = rankedCandidate{
				hit:       keep,
				isbnMatch: existing.isbnMatch || fromISBN,
			}
			return
		}
		seen[k] = len(candidates)
		candidates = append(candidates, rankedCandidate{hit: h, isbnMatch: fromISBN})
	}

	// Step 1: Exact ISBN lookup (when not using an explicit override query).
	if overrideQuery == "" && isbn != "" {
		if c.opts.OLArchive != nil {
			hit, _, found, err := c.archiveLookupISBN(isbn)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if found {
				add(hit, true)
			}
		}
		if len(candidates) == 0 && !c.opts.DisableRemote && ctx.Err() == nil {
			hits, err := c.remoteSearch(ctx, isbn, isbn, 1)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			for _, h := range hits {
				add(h, true)
			}
		}
	}

	// Step 2: Local L2 ol-archive cold search (instantaneous hits even if remote is slow/empty).
	if c.opts.OLArchive != nil {
		seenL2 := make(map[string]bool)
		runL2 := func(q string) {
			q = model.NormalizeWhitespace(q)
			normQ := normalized(q)
			if normQ == "" || seenL2[normQ] {
				return
			}
			seenL2[normQ] = true
			hits, err := c.archiveColdSearch(q, fetchLimit)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			for _, h := range hits {
				add(h, false)
			}
		}
		if overrideQuery != "" {
			if overrideISBN := model.ValidISBN(overrideQuery); overrideISBN != "" {
				hit, _, found, err := c.archiveLookupISBN(overrideISBN)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if found {
					add(hit, true)
				}
			} else {
				if primaryAuthor != "" && !strings.Contains(foldMatch(overrideQuery), foldMatch(primaryAuthor)) {
					runL2(overrideQuery + " " + primaryAuthor)
				}
				if len(candidates) < limit {
					runL2(overrideQuery)
				}
			}
		} else if cleaned != "" {
			if primaryAuthor != "" {
				runL2(cleaned + " " + primaryAuthor)
				if main != "" && foldMatch(main) != foldMatch(cleaned) {
					runL2(main + " " + primaryAuthor)
				}
				for _, alt := range alts {
					runL2(alt + " " + primaryAuthor)
				}
			} else {
				runL2(cleaned)
				if main != "" && foldMatch(main) != foldMatch(cleaned) {
					runL2(main)
				}
				for _, alt := range alts {
					runL2(alt)
				}
			}
		}
	}

	// Step 3: Remote Open Library fallback ladder.
	l2Strong := 0
	for _, cand := range candidates {
		if !isDerivativeTitle(cand.hit.Work.Title) &&
			(len(targetAuthors) == 0 || authorsMatch(cand.hit.Work.Authors, targetAuthors)) {
			l2Strong++
		}
	}
	if !c.opts.DisableRemote && l2Strong < limit && ctx.Err() == nil {
		if overrideQuery != "" {
			if overrideISBN := model.ValidISBN(overrideQuery); overrideISBN != "" {
				hits, err := c.remoteSearch(ctx, overrideISBN, overrideISBN, 1)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				for _, h := range hits {
					add(h, true)
				}
			} else {
				got := false
				if primaryAuthor != "" && !strings.Contains(foldMatch(overrideQuery), foldMatch(primaryAuthor)) {
					hits, err := c.remoteSearch(ctx, model.NormalizeWhitespace(overrideQuery+" "+primaryAuthor), "", fetchLimit)
					if err != nil && firstErr == nil {
						firstErr = err
					}
					for _, h := range hits {
						add(h, false)
					}
					if len(hits) > 0 {
						got = true
					}
				}
				if !got && ctx.Err() == nil {
					hits, err := c.remoteSearch(ctx, overrideQuery, "", fetchLimit)
					if err != nil && firstErr == nil {
						firstErr = err
					}
					for _, h := range hits {
						add(h, false)
					}
				}
			}
		} else if cleaned != "" {
			gotRemote := false
			// 3a: Structured search on main title + author.
			hits, err := c.searchStructured(ctx, main, primaryAuthor, fetchLimit)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			for _, h := range hits {
				add(h, false)
			}
			if len(hits) > 0 {
				gotRemote = true
			}
			// 3b: Structured search on alternate titles + author.
			if len(alts) > 0 && ctx.Err() == nil && (!gotRemote || len(candidates) < limit) {
				for _, alt := range alts {
					if ctx.Err() != nil {
						break
					}
					hits, err = c.searchStructured(ctx, alt, primaryAuthor, fetchLimit)
					if err != nil && firstErr == nil {
						firstErr = err
					}
					for _, h := range hits {
						add(h, false)
					}
					if len(hits) > 0 {
						gotRemote = true
					}
				}
			}
			// 3c: Free-text remoteSearch(cleaned + " " + author).
			if !gotRemote && ctx.Err() == nil {
				q := model.NormalizeWhitespace(cleaned + " " + primaryAuthor)
				hits, err = c.remoteSearch(ctx, q, "", fetchLimit)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				for _, h := range hits {
					add(h, false)
				}
				if len(hits) > 0 {
					gotRemote = true
				}
			}
			// 3d: Title-only fallback when author-constrained lookups returned nothing.
			if !gotRemote && primaryAuthor != "" && main != "" && ctx.Err() == nil {
				hits, err = c.searchStructured(ctx, main, "", fetchLimit)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				for _, h := range hits {
					add(h, false)
				}
				if len(hits) > 0 {
					gotRemote = true
				}
				if !gotRemote && len(alts) > 0 && ctx.Err() == nil {
					for _, alt := range alts {
						if ctx.Err() != nil {
							break
						}
						hits, err = c.searchStructured(ctx, alt, "", fetchLimit)
						if err != nil && firstErr == nil {
							firstErr = err
						}
						for _, h := range hits {
							add(h, false)
						}
						if len(hits) > 0 {
							break
						}
					}
				}
			}
		}
	}

	rankTier := func(h SearchHit) int {
		authorOK := len(targetAuthors) > 0 && authorsMatch(h.Work.Authors, targetAuthors)
		deriv := isDerivativeTitle(h.Work.Title)
		switch {
		case !deriv && authorOK:
			return 0
		case deriv && authorOK:
			return 1
		case !deriv:
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(candidates, func(a, b rankedCandidate) int {
		if a.isbnMatch != b.isbnMatch {
			if a.isbnMatch {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(rankTier(a.hit), rankTier(b.hit)); c != 0 {
			return c
		}
		return cmp.Compare(b.hit.EditionCount, a.hit.EditionCount)
	})

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]SearchHit, len(candidates))
	for i, cand := range candidates {
		out[i] = cand.hit
	}
	if len(out) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		if c.opts.DisableRemote {
			return nil, errOffline
		}
	}
	return out, nil
}

type olKey struct {
	Key string
}

type olAuthor struct {
	olKey
	Author olKey
	Name   string
}

type olBook struct {
	Key          string
	Title        string
	Subtitle     string
	Description  json.RawMessage
	Notes        json.RawMessage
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

const olSearchFields = "key,title,author_name,edition_key,first_publish_year,number_of_pages_median,cover_i,cover_edition_key,subject,edition_count"

type olSearchDoc struct {
	Key          string
	Title        string
	Authors      []string `json:"author_name"`
	EditionKeys  []string `json:"edition_key"`
	CoverEdition string   `json:"cover_edition_key"`
	EditionCount int      `json:"edition_count"`
	Year         int16    `json:"first_publish_year"`
	MedianPages  uint32   `json:"number_of_pages_median"`
	Cover        int64    `json:"cover_i"`
	Subjects     []string `json:"subject"`
}

func (c *Catalog) jsonTimeout(ctx context.Context) time.Duration {
	t := c.opts.SearchTimeout
	if t >= time.Second && t < 6*time.Second &&
		(ctx.Value(importLookup{}) != nil || ctx.Value(longLookup{}) != nil) {
		return 6 * time.Second
	}
	return t
}

func (c *Catalog) getJSON(ctx context.Context, path string, dst any) error {
	p, err := c.fetch(ctx, c.opts.OpenLibraryBaseURL, path, c.jsonTimeout(ctx), maxJSON)
	if err != nil {
		return err
	}
	return json.Unmarshal(p, dst)
}

func (c *Catalog) searchTitles(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	q := url.Values{
		"q":      {query},
		"limit":  {strconv.Itoa(limit)},
		"fields": {olSearchFields},
	}
	return c.searchOL(ctx, q, limit)
}

func (c *Catalog) searchOL(ctx context.Context, q url.Values, limit int) ([]SearchHit, error) {
	var result struct{ Docs []olSearchDoc }
	if err := c.getJSON(ctx, "/search.json?"+q.Encode(), &result); err != nil {
		return nil, err
	}
	var hits []SearchHit
	for _, doc := range result.Docs[:min(len(result.Docs), limit)] {
		key := model.NormalizeOLWorkKey(doc.Key)
		if key == "" || normalized(doc.Title) == "" {
			continue
		}
		editionKey := model.NormalizeOLEditionKey(doc.CoverEdition)
		for _, raw := range doc.EditionKeys {
			if editionKey != "" {
				break
			}
			editionKey = model.NormalizeOLEditionKey(raw)
		}
		hits = append(hits, SearchHit{
			Work: model.Work{Key: key, Title: model.NormalizeWhitespace(doc.Title), Authors: cleanStrings(doc.Authors),
				Year: doc.Year, MedianPages: doc.MedianPages, GenreThemes: MapSubjectsToGenres(doc.Subjects)},
			Edition:      model.Edition{OpenLibraryKey: editionKey, Title: doc.Title, OpenLibraryCoverID: coverID(doc.Cover)},
			EditionCount: doc.EditionCount,
		})
	}
	return hits, nil
}

const (
	isbnBatchSize   = 25
	maxBibkeyURLLen = 1500
)

type olBooksBatchEntry struct {
	BibKey  string `json:"bib_key"`
	Details olBook `json:"details"`
}

// batchFetchISBNs prefetches edition details for multiple ISBNs via Open Library's
// /api/books?bibkeys=...&format=json&jscmd=details endpoint in batches of 25.
// On non-200 (e.g. 404) or decode errors, it stops gracefully and returns any
// entries already fetched so callers seamlessly fall back to /isbn/<isbn>.json.
func (c *Catalog) batchFetchISBNs(ctx context.Context, primaryISBNs []string) (map[string]olBook, error) {
	prefetched := make(map[string]olBook, len(primaryISBNs))
	fetchPass := func(isbns []string) bool {
		seen := make(map[string]bool, len(isbns))
		batch := make([]string, 0, isbnBatchSize)
		batchLen := 0
		flush := func() bool {
			if len(batch) == 0 {
				return true
			}
			bibkeys := make([]string, len(batch))
			for i, id := range batch {
				bibkeys[i] = "ISBN:" + id
			}
			path := "/api/books?bibkeys=" + strings.Join(bibkeys, ",") + "&format=json&jscmd=details"
			batch = batch[:0]
			batchLen = 0
			var resp map[string]olBooksBatchEntry
			if err := c.getJSON(ctx, path, &resp); err != nil {
				return false
			}
			for k, entry := range resp {
				if model.NormalizeOLEditionKey(entry.Details.Key) == "" {
					continue
				}
				id := model.ValidISBN(strings.TrimPrefix(k, "ISBN:"))
				if id == "" {
					id = model.ValidISBN(strings.TrimPrefix(entry.BibKey, "ISBN:"))
				}
				if id != "" {
					prefetched[id] = entry.Details
				}
			}
			return true
		}
		for _, raw := range isbns {
			if ctx.Err() != nil {
				return false
			}
			id := model.ValidISBN(raw)
			if id == "" || seen[id] {
				continue
			}
			if _, ok := prefetched[id]; ok {
				continue
			}
			seen[id] = true
			addLen := len("ISBN:") + len(id) + 1
			if len(batch) >= isbnBatchSize || (len(batch) > 0 && batchLen+addLen > maxBibkeyURLLen) {
				if !flush() {
					return false
				}
			}
			batch = append(batch, id)
			batchLen += addLen
		}
		return flush()
	}

	if !fetchPass(primaryISBNs) {
		return prefetched, ctx.Err()
	}
	var missingAlts []string
	for _, id := range primaryISBNs {
		if _, ok := prefetched[id]; ok {
			continue
		}
		if alt := model.AlternateISBN(id); alt != "" {
			if _, ok := prefetched[alt]; !ok {
				missingAlts = append(missingAlts, alt)
			}
		}
	}
	if len(missingAlts) > 0 {
		fetchPass(missingAlts)
	}
	return prefetched, ctx.Err()
}

func (c *Catalog) getWorkJSON(ctx context.Context, workKey string) (olBook, error) {
	if cached, ok := c.cachedWork(workKey); ok {
		return cached, nil
	}
	return c.workFlight.do(ctx, workKey, func(flightCtx context.Context) (olBook, error) {
		if cached, ok := c.cachedWork(workKey); ok {
			return cached, nil
		}
		workCtx := flightCtx
		if flightCtx.Value(importLookup{}) == nil {
			var cancel context.CancelFunc
			workCtx, cancel = context.WithTimeout(flightCtx, c.jsonTimeout(flightCtx))
			defer cancel()
		}
		var work olBook
		if err := c.getJSON(workCtx, workKey+".json", &work); err != nil {
			return olBook{}, err
		}
		c.rememberWork(workKey, work)
		return work, nil
	})
}

func (c *Catalog) remoteBook(ctx context.Context, workKey, editionKey, isbn string) (SearchHit, model.WorkMeta, error) {
	return c.remoteBookWith(ctx, workKey, editionKey, isbn, nil, nil)
}

func (c *Catalog) remoteBookWith(ctx context.Context, workKey, editionKey, isbn string, previewAuthors []string, prefetched *olBook) (SearchHit, model.WorkMeta, error) {
	if editionKey == "" && isbn == "" && workKey != "" {
		return c.remoteWorkOnly(ctx, workKey, previewAuthors)
	}
	fetchedByISBN := editionKey == "" && isbn != ""
	var ed, work olBook
	if prefetched != nil && editionKey == "" {
		ed = *prefetched
	} else {
		path := editionKey
		if path == "" && isbn != "" {
			path = "/isbn/" + isbn
		}
		if path == "" {
			return SearchHit{}, model.WorkMeta{}, store.ErrInvalid
		}
		err := c.getJSON(ctx, path+".json", &ed)
		if err == remoteStatus(http.StatusNotFound) && editionKey == "" && isbn != "" {
			if alt := model.AlternateISBN(isbn); alt != "" {
				altErr := c.getJSON(ctx, "/isbn/"+alt+".json", &ed)
				if altErr == nil {
					isbn = alt
					err = nil
				} else if altErr != remoteStatus(http.StatusNotFound) {
					err = altErr
				}
			}
		}
		if err != nil {
			return SearchHit{}, model.WorkMeta{}, err
		}
	}
	if key := model.NormalizeOLEditionKey(ed.Key); key != "" {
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
		key := model.NormalizeOLWorkKey(link.Key)
		if parent == "" {
			parent = key
		}
		if key != "" && key == workKey {
			parent = key
			break
		}
	}
	if workKey != "" && parent != "" && workKey != parent {
		id1, ok1 := c.resolveWorkIDByKeyOrAlias(workKey)
		id2, ok2 := c.resolveWorkIDByKeyOrAlias(parent)
		if !ok1 || !ok2 || id1 != id2 {
			return SearchHit{}, model.WorkMeta{}, store.ErrConflict
		}
	}
	workKey = first(workKey, parent)
	w := model.Work{}
	if workKey != "" {
		if local, ok := c.lookupWorkByKeyOrAlias(workKey); ok {
			w = local
		}
	}
	_, haveMeta := c.st.GetWorkMeta(w.ID)
	if workKey != "" && (!haveMeta || (w.ID != 0 && len(w.Authors) == 0)) {
		var err error
		work, err = c.getWorkJSON(ctx, workKey)
		if err != nil && err != remoteStatus(http.StatusNotFound) {
			return SearchHit{}, model.WorkMeta{}, err
		}
	}
	isbnArg := ""
	if fetchedByISBN {
		isbnArg = isbn
	}
	edition := ed.edition(isbnArg)
	edition.OpenLibraryKey = editionKey
	if edition.OpenLibraryCoverID == 0 {
		edition.OpenLibraryCoverID = firstCover(work.Covers)
	}
	subjects := cleanStrings(slices.Concat(work.Subjects, ed.Subjects))
	meta := model.WorkMeta{Subtitle: first(work.Subtitle, ed.Subtitle),
		Description: first(description(work.Description), description(ed.Description)), Subjects: subjects}
	if w.ID != 0 && len(w.Authors) > 0 {
		return SearchHit{Work: w, Edition: edition}, meta, nil
	}
	var names []string
	// Prefer inline author names (e.g. from /api/books?jscmd=details) to avoid /authors/*.json calls.
	edHasInline := slices.ContainsFunc(ed.Authors[:min(len(ed.Authors), 16)], func(a olAuthor) bool {
		return model.NormalizeWhitespace(a.Name) != ""
	})
	useEdAuthors := edHasInline || len(work.Authors) == 0
	authors := work.Authors
	if useEdAuthors {
		authors = ed.Authors
	}
	var err error
	names, err = c.fetchAuthorNames(ctx, authors)
	if err != nil {
		return SearchHit{}, model.WorkMeta{}, err
	}
	if !useEdAuthors && len(cleanStrings(names)) == 0 && len(ed.Authors) > 0 {
		names, err = c.fetchAuthorNames(ctx, ed.Authors)
		if err != nil {
			return SearchHit{}, model.WorkMeta{}, err
		}
	}
	if len(cleanStrings(names)) == 0 {
		for _, person := range edition.Contributors {
			if strings.EqualFold(person.Role, "author") {
				names = append(names, person.Name)
			}
		}
	}
	if len(cleanStrings(names)) == 0 {
		names = previewAuthors
	}
	if w.ID != 0 {
		w.Authors = cleanStrings(names)
		return SearchHit{Work: w, Edition: edition}, meta, nil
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

func (c *Catalog) remoteWorkOnly(ctx context.Context, workKey string, previewAuthors []string) (SearchHit, model.WorkMeta, error) {
	work, err := c.getWorkJSON(ctx, workKey)
	if err != nil {
		return SearchHit{}, model.WorkMeta{}, err
	}
	subjects := cleanStrings(work.Subjects)
	meta := model.WorkMeta{
		Subtitle:    work.Subtitle,
		Description: description(work.Description),
		Subjects:    subjects,
	}
	edition := model.Edition{
		Title:              model.NormalizeWhitespace(work.Title),
		Format:             model.FormatUnknown,
		OpenLibraryCoverID: firstCover(work.Covers),
	}
	if local, ok := c.lookupWorkByKeyOrAlias(workKey); ok {
		if len(local.Authors) > 0 {
			return SearchHit{Work: local, Edition: edition}, meta, nil
		}
		names, err := c.fetchAuthorNames(ctx, work.Authors)
		if err != nil {
			return SearchHit{}, model.WorkMeta{}, err
		}
		names = cleanStrings(names)
		if len(names) == 0 {
			names = cleanStrings(previewAuthors)
		}
		local.Authors = names
		return SearchHit{Work: local, Edition: edition}, meta, nil
	}
	names, err := c.fetchAuthorNames(ctx, work.Authors)
	if err != nil {
		return SearchHit{}, model.WorkMeta{}, err
	}
	names = cleanStrings(names)
	if len(names) == 0 {
		names = cleanStrings(previewAuthors)
	}
	w := model.Work{
		Key:         workKey,
		Title:       model.NormalizeWhitespace(work.Title),
		Authors:     names,
		Year:        year(work.FirstPublish),
		MedianPages: work.MedianPages,
		GenreThemes: MapSubjectsToGenres(subjects),
	}
	return SearchHit{Work: w, Edition: edition}, meta, w.Validate()
}

func (c *Catalog) fetchAuthorName(ctx context.Context, key string) (string, error) {
	if name, ok := c.cachedAuthor(key); ok {
		return name, nil
	}
	return c.authorFlight.do(ctx, key, func(flightCtx context.Context) (string, error) {
		if name, ok := c.cachedAuthor(key); ok {
			return name, nil
		}
		authorCtx := flightCtx
		if flightCtx.Value(importLookup{}) == nil {
			var cancel context.CancelFunc
			authorCtx, cancel = context.WithTimeout(flightCtx, c.jsonTimeout(flightCtx))
			defer cancel()
		}
		var author struct{ Name string }
		if err := c.getJSON(authorCtx, key+".json", &author); err != nil {
			if err == remoteStatus(http.StatusNotFound) {
				c.rememberAuthor(key, "")
				return "", nil
			}
			return "", err
		}
		name := model.NormalizeWhitespace(author.Name)
		c.rememberAuthor(key, name)
		return name, nil
	})
}

func (c *Catalog) fetchAuthorNames(ctx context.Context, authors []olAuthor) ([]string, error) {
	var names []string
	for _, a := range authors[:min(len(authors), 16)] {
		key := model.NormalizeOLAuthorKey(first(a.Author.Key, a.Key))
		if inline := model.NormalizeWhitespace(a.Name); inline != "" {
			if key != "" {
				c.rememberAuthor(key, inline)
			}
			names = append(names, inline)
			continue
		}
		if key != "" {
			name, err := c.fetchAuthorName(ctx, key)
			if err != nil {
				return nil, err
			}
			if name != "" {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

type remoteBookError struct{ error }

func (e remoteBookError) Unwrap() error { return e.error }

func (c *Catalog) MaterializeOpenLibrary(ctx context.Context, workKey, editionKey, isbn string) (model.Work, model.Edition, error) {
	return c.materialize(context.WithValue(ctx, longLookup{}, true), workKey, editionKey, isbn, SearchHit{})
}

func (c *Catalog) materialize(ctx context.Context, workKey, editionKey, isbn string, preview SearchHit) (model.Work, model.Edition, error) {
	return c.materializeWith(ctx, workKey, editionKey, isbn, preview, nil)
}

// authoritativePreviewAuthors returns normalized authors from an authoritative
// Open Library search preview hit (one carrying an OL work or edition key).
// Unkeyed previews (such as user-supplied CSV rows) never supply shared catalog authors.
func authoritativePreviewAuthors(preview SearchHit) []string {
	if preview.Work.Key == "" && preview.Edition.OpenLibraryKey == "" {
		return nil
	}
	return cleanStrings(preview.Work.Authors)
}

func (c *Catalog) materializeWith(ctx context.Context, workKey, editionKey, isbn string, preview SearchHit, prefetched *olBook) (model.Work, model.Edition, error) {
	if workKey != "" {
		workKey = model.NormalizeOLWorkKey(workKey)
		if workKey == "" {
			return model.Work{}, model.Edition{}, store.ErrInvalid
		}
	}
	if editionKey != "" {
		editionKey = model.NormalizeOLEditionKey(editionKey)
		if editionKey == "" {
			return model.Work{}, model.Edition{}, store.ErrInvalid
		}
	}
	isbn = model.ValidISBN(isbn)
	previewAuthors := authoritativePreviewAuthors(preview)
	if w, ed, ok, err := c.localRemoteBook(workKey, editionKey, isbn); ok || err != nil {
		if err == nil && len(w.Authors) == 0 && len(previewAuthors) > 0 {
			c.writeMu.Lock()
			w, err = c.backfillWorkAuthorsLocked(w.ID, previewAuthors)
			c.writeMu.Unlock()
			if err != nil {
				return model.Work{}, model.Edition{}, err
			}
		}
		return w, ed, err
	}
	if c.opts.OLArchive != nil && prefetched == nil {
		hit, meta, found, err := c.archiveLookupBook(workKey, editionKey, isbn)
		if err != nil {
			return model.Work{}, model.Edition{}, err
		}
		if found {
			return c.persistResolvedBook(ctx, hit, meta, preview)
		}
	}
	hit, meta, err := c.remoteBookWith(ctx, workKey, editionKey, isbn, previewAuthors, prefetched)
	if err != nil {
		return model.Work{}, model.Edition{}, remoteBookError{err}
	}
	return c.persistResolvedBook(ctx, hit, meta, preview)
}

// backfillWorkAuthorsLocked re-reads workID under c.writeMu and, if its Authors
// list is empty, populates it from the first non-empty candidate slice.
func (c *Catalog) backfillWorkAuthorsLocked(workID uint32, candidates ...[]string) (model.Work, error) {
	old, ok := c.st.GetWork(workID)
	if !ok || len(old.Authors) > 0 {
		return old, nil
	}
	for _, raw := range candidates {
		if authors := cleanStrings(raw); len(authors) > 0 {
			old.Authors = authors
			return c.st.PutWork(old)
		}
	}
	return old, nil
}

type resolvedWorkDedupeFn func(resolved model.Work, resolvedEd model.Edition, meta model.WorkMeta) (model.Work, bool)

func (c *Catalog) persistResolvedBook(ctx context.Context, hit SearchHit, meta model.WorkMeta, preview SearchHit) (model.Work, model.Edition, error) {
	w, ed, _, err := c.persistResolvedBookWithDedupe(ctx, hit, meta, preview, nil)
	return w, ed, err
}

func (c *Catalog) persistResolvedBookWithDedupe(
	ctx context.Context,
	hit SearchHit,
	meta model.WorkMeta,
	preview SearchHit,
	dedupe resolvedWorkDedupeFn,
) (model.Work, model.Edition, bool, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.Work{}, model.Edition{}, false, err
	}
	w, ed := hit.Work, hit.Edition
	previewAuthors := authoritativePreviewAuthors(preview)
	if old, existing, ok, err := c.localRemoteBook(w.Key, ed.OpenLibraryKey, first(ed.ISBN13, ed.ISBN10)); ok || err != nil {
		if err != nil {
			return old, existing, false, err
		}
		if len(old.Authors) == 0 {
			if old, err = c.backfillWorkAuthorsLocked(old.ID, w.Authors, previewAuthors); err != nil {
				return old, existing, false, err
			}
		}
		return old, existing, false, nil
	}
	if existing, ok := c.st.FindEditionByGoodreadsID(ed.GoodreadsID); ed.GoodreadsID != "" && ok {
		old, _ := c.st.GetWork(existing.WorkID)
		if old.Key == "" || c.sameWorkKey(old.ID, old.Key, w.Key) {
			if len(old.Authors) == 0 {
				var err error
				if old, err = c.backfillWorkAuthorsLocked(old.ID, w.Authors, previewAuthors); err != nil {
					return old, existing, false, err
				}
			}
			return old, existing, false, nil
		}
		return model.Work{}, model.Edition{}, false, store.ErrConflict
	}
	var err error
	if old, ok := c.lookupWorkByKeyOrAlias(w.Key); w.Key != "" && ok {
		if len(old.Authors) == 0 {
			if old, err = c.backfillWorkAuthorsLocked(old.ID, w.Authors, previewAuthors); err != nil {
				return old, model.Edition{}, false, err
			}
		}
		w = old
	} else if w.ID == 0 {
		if len(w.Authors) == 0 {
			w.Authors = previewAuthors
		}
		if w.MedianPages == 0 && (preview.Work.Key != "" || preview.Edition.OpenLibraryKey != "") {
			w.MedianPages = preview.Work.MedianPages
		}
		if dedupe != nil {
			if canon, ok := dedupe(w, ed, meta); ok {
				return canon, model.Edition{}, true, nil
			}
		}
		w, err = c.st.PutWork(w)
		if err != nil {
			return w, model.Edition{}, false, err
		}
	} else if len(w.Authors) == 0 {
		if w, err = c.backfillWorkAuthorsLocked(w.ID, previewAuthors); err != nil {
			return w, model.Edition{}, false, err
		}
	}
	if meta.Description != "" || len(meta.Subjects) != 0 || meta.Subtitle != "" || meta.SeriesName != "" || meta.SeriesPosition != "" {
		if _, err := c.mergeWorkMeta(w.ID, meta); err != nil {
			return w, model.Edition{}, false, err
		}
	}
	ed.WorkID = w.ID
	ed, err = c.st.PutEdition(ed)
	return w, ed, false, err
}

func (c *Catalog) persistResolvedWorkOnly(ctx context.Context, hit SearchHit, meta model.WorkMeta) (model.Work, error) {
	w, _, err := c.persistResolvedWorkOnlyWithDedupe(ctx, hit, meta, nil)
	return w, err
}

func (c *Catalog) persistResolvedWorkOnlyWithDedupe(
	ctx context.Context,
	hit SearchHit,
	meta model.WorkMeta,
	dedupe resolvedWorkDedupeFn,
) (model.Work, bool, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.Work{}, false, err
	}
	w := hit.Work
	var err error
	if old, ok := c.lookupWorkByKeyOrAlias(w.Key); w.Key != "" && ok {
		if len(old.Authors) == 0 && len(w.Authors) > 0 {
			if old, err = c.backfillWorkAuthorsLocked(old.ID, w.Authors); err != nil {
				return old, false, err
			}
		}
		w = old
	} else if w.ID == 0 {
		if dedupe != nil {
			if canon, ok := dedupe(w, model.Edition{}, meta); ok {
				return canon, true, nil
			}
		}
		w, err = c.st.PutWork(w)
		if err != nil {
			return w, false, err
		}
	}
	if meta.Description != "" || len(meta.Subjects) != 0 || meta.Subtitle != "" || meta.SeriesName != "" || meta.SeriesPosition != "" {
		if _, err := c.mergeWorkMeta(w.ID, meta); err != nil {
			return w, false, err
		}
	}
	return w, false, nil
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
		if (workKey != "" && w.Key != "" && !c.sameWorkKey(w.ID, w.Key, workKey)) ||
			(editionKey != "" && ed.OpenLibraryKey != "" && ed.OpenLibraryKey != editionKey) {
			return model.Work{}, model.Edition{}, false, store.ErrConflict
		}
		return w, ed, true, nil
	}
	if workKey != "" && editionKey == "" && isbn == "" {
		if w, ok := c.lookupWorkByKeyOrAlias(workKey); ok {
			if eds := c.st.ListEditions(w.ID); len(eds) > 0 {
				return w, eds[0], true, nil
			}
		}
	}
	return model.Work{}, model.Edition{}, false, nil
}

func (c *Catalog) ListRemoteEditions(ctx context.Context, workKey string, limit int) ([]RemoteEdition, error) {
	rawKey := strings.TrimSpace(workKey)
	var (
		local    model.Work
		hasLocal bool
	)
	workKey = model.NormalizeOLWorkKey(rawKey)
	if workKey == "" {
		local, hasLocal = c.lookupWorkByKeyOrAlias(rawKey)
		if hasLocal {
			workKey = primaryOLWorkKey(local)
		}
	}
	if workKey == "" {
		return nil, store.ErrInvalid
	}
	limit = searchLimit(limit, 25)
	if c.opts.OLArchive != nil {
		var (
			rec   olarchive.WorkRecord
			found bool
			err   error
		)
		if workNum, ok := olarchive.ParseOLWorkNum(workKey); ok {
			rec, found, err = c.opts.OLArchive.LookupWork(workNum)
			if err != nil {
				return nil, err
			}
		}
		if !found || !archiveRecordHasUsableEdition(rec) {
			if !hasLocal {
				local, hasLocal = c.lookupWorkByKeyOrAlias(workKey)
			}
			if hasLocal {
				aliasRec, aliasFound, aliasErr := c.archiveLookupWorkMatch(local, archiveRecordHasUsableEdition)
				if aliasErr != nil {
					return nil, aliasErr
				}
				if aliasFound && archiveRecordHasUsableEdition(aliasRec) {
					rec, found = aliasRec, true
				}
			}
		}
		if found && archiveRecordHasUsableEdition(rec) {
			editions := make([]RemoteEdition, 0, min(limit, len(rec.Editions)))
			for _, raw := range rec.Editions {
				if len(editions) >= limit {
					break
				}
				ed := archiveEditionToModel(raw, rec.CoverID)
				if ed.OpenLibraryKey != "" {
					editions = append(editions, RemoteEdition{Edition: ed, WorkKey: workKey})
				}
			}
			if len(editions) > 0 {
				return editions, nil
			}
		}
	}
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
	formatSuffix        = regexp.MustCompile(`(?i)\s*\[(sound recording|electronic resource)\]\s*$`)
	yearPattern         = regexp.MustCompile(`\b[0-9]{4}\b`)
	audioHours          = regexp.MustCompile(`(?i)\b([0-9]+)\s*h(?:ours?|rs?)?\b(?:[[:space:]]*([0-9]+)\s*m(?:in(?:ute)?s?)?\b)?`)
	audioMinutes        = regexp.MustCompile(`(?i)\b([0-9]+)\s*m(?:in(?:ute)?s?)?\b`)
	reNotAbridged       = regexp.MustCompile(`(?i)\bnot\s+(?:an?\s+)?abridged\b`)
	reUnabridgedWord    = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:un-?abridged|non-?abridged)(?:$|[^a-z])`)
	reAbridgedWord      = regexp.MustCompile(`(?i)(?:^|[^a-z-])abridged(?:$|[^a-z])`)
	reTitleAbridgedTag  = regexp.MustCompile(`(?i)[\(\[]\s*(un-?abridged|non-?abridged|abridged)(?:\s+(?:edition|version|audiobook|audio|recording|text))?\s*[\)\]]`)
	reTitleAbridgedTail = regexp.MustCompile(`(?i)(?:[-–—:]|,)\s*(un-?abridged|non-?abridged|abridged)\s+(?:edition|version|audiobook|audio|recording)\s*$`)
	reExactAbridgedNote = regexp.MustCompile(`(?i)^(un-?abridged|non-?abridged|abridged)(?:\s+(?:edition|version|audiobook|audio|text|recording))?$`)
)

func abridgedTokenState(tok string) model.AbridgedState {
	if strings.EqualFold(tok, "abridged") {
		return model.AbridgedYes
	}
	return model.AbridgedUnabridged
}

// detectAbridgedMetadata conservatively classifies short edition format strings
// (e.g. Open Library physical_format, CSV Binding/Format). Negations or
// conflicting signals return AbridgedUnknown.
func detectAbridgedMetadata(s string) model.AbridgedState {
	s = model.NormalizeWhitespace(s)
	if s == "" || reNotAbridged.MatchString(s) {
		return model.AbridgedUnknown
	}
	hasUnabridged := reUnabridgedWord.MatchString(s)
	hasAbridged := reAbridgedWord.MatchString(s)
	switch {
	case hasAbridged && hasUnabridged:
		return model.AbridgedUnknown
	case hasUnabridged:
		return model.AbridgedUnabridged
	case hasAbridged:
		return model.AbridgedYes
	default:
		return model.AbridgedUnknown
	}
}

// detectAbridgedTitle only reads explicit parenthetical/bracketed qualifiers or
// trailing edition labels so book titles like "An Abridged History" stay unknown.
func detectAbridgedTitle(title string) model.AbridgedState {
	title = model.NormalizeWhitespace(title)
	if title == "" {
		return model.AbridgedUnknown
	}
	result := model.AbridgedUnknown
	for _, m := range reTitleAbridgedTag.FindAllStringSubmatch(title, -1) {
		result = mergeAbridgedStates(result, abridgedTokenState(m[1]))
		if result == model.AbridgedUnknown {
			return model.AbridgedUnknown
		}
	}
	if m := reTitleAbridgedTail.FindStringSubmatch(title); m != nil {
		result = mergeAbridgedStates(result, abridgedTokenState(m[1]))
	}
	return result
}

// detectAbridgedExactNote only classifies standalone edition notes/descriptions
// like "Abridged." or "Unabridged edition." to avoid false positives in prose.
func detectAbridgedExactNote(s string) model.AbridgedState {
	s = strings.TrimRight(model.NormalizeWhitespace(s), ".!")
	if s == "" {
		return model.AbridgedUnknown
	}
	if m := reExactAbridgedNote.FindStringSubmatch(s); m != nil {
		return abridgedTokenState(m[1])
	}
	return model.AbridgedUnknown
}

func mergeAbridgedStates(states ...model.AbridgedState) model.AbridgedState {
	result := model.AbridgedUnknown
	for _, s := range states {
		if s == model.AbridgedUnknown {
			continue
		}
		if result == model.AbridgedUnknown {
			result = s
		} else if result != s {
			return model.AbridgedUnknown
		}
	}
	return result
}

func (raw olBook) edition(isbn string) model.Edition {
	format := bookFormat(raw.PhysicalFormat)
	if format == model.FormatUnknown {
		format = bookFormat(formatSuffix.FindString(raw.Title))
	}
	ed := model.Edition{
		Title: model.NormalizeWhitespace(formatSuffix.ReplaceAllString(raw.Title, "")), Format: format,
		Abridged: mergeAbridgedStates(
			detectAbridgedMetadata(raw.PhysicalFormat),
			detectAbridgedTitle(raw.Title),
			detectAbridgedExactNote(description(raw.Notes)),
			detectAbridgedExactNote(description(raw.Description)),
		),
		OpenLibraryKey: model.NormalizeOLEditionKey(raw.Key), OpenLibraryCoverID: firstCover(raw.Covers),
		PublishYear: year(raw.PublishDate), PageCount: raw.Pages, AudioSeconds: audioDuration(raw.Pagination),
	}
	if ed.AudioSeconds != 0 {
		ed.Format = model.FormatAudiobook
	}
	if ed.Format == model.FormatAudiobook {
		ed.PageCount = 0
	}
	for _, s := range append([]string{isbn}, raw.ISBN13...) {
		if s := model.ValidISBN(s); len(s) == 13 {
			ed.ISBN13 = s
			break
		}
	}
	for _, s := range append([]string{isbn}, raw.ISBN10...) {
		if s := model.ValidISBN(s); len(s) == 10 {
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
		// Kind (2)
		case "general fiction", "novels", "novel":
			head = "fiction"
		case "non-fiction", "non fiction":
			head = "nonfiction"

		// Genre (11)
		case "fantasy fiction":
			head = "fantasy"
		case "science fiction", "science-fiction", "scifi":
			head = "sci-fi"
		case "detective and mystery stories", "mystery fiction", "detective fiction", "mysteries":
			head = "mystery"
		case "thriller fiction", "thrillers", "suspense fiction", "suspense":
			head = "thriller"
		case "horror fiction", "horror tales", "horror stories":
			head = "horror"
		case "historical fiction":
			head = "historical"
		case "romance fiction", "love stories":
			head = "romance"
		case "adventure stories", "adventure fiction", "action and adventure":
			head = "adventure"
		case "literary fiction":
			head = "literary"
		case "dystopian fiction", "dystopias", "dystopia":
			head = "dystopian"
		case "crime fiction", "crime and criminals", "true crime":
			head = "crime"

		// Subject (9)
		case "biographies", "biography & autobiography", "autobiography":
			head = "biography"
		case "world history", "ancient history", "modern history":
			head = "history"
		case "religions", "theology", "spirituality":
			head = "religion"
		case "sciences", "popular science", "natural science", "physics", "biology", "astronomy", "mathematics":
			head = "science"
		case "war stories", "military history", "world war":
			head = "war"
		case "nature", "natural history", "ecology", "environment", "travel", "voyages and travels", "travel writing", "description and travel":
			head = "nature-travel"
		case "art", "arts", "culture", "music", "architecture", "photography", "cinema", "film", "performing arts", "literary criticism":
			head = "arts-culture"
		case "society", "politics", "politics and government", "political science", "sociology", "economics", "social sciences", "current events", "public policy", "law":
			head = "society-politics"

		// Form (5)
		case "poems", "verse":
			head = "poetry"
		case "plays", "theater", "theatre", "tragedy", "comedy":
			head = "drama"
		case "essay", "literary essays":
			head = "essays"
		case "memoirs", "personal narratives":
			head = "memoir"
		case "short stories", "short story", "short fiction":
			head = "short-stories"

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
