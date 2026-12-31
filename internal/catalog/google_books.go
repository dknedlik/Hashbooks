package catalog

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

var errOutsideGoogleAllowlist = errors.New("remote URL is outside the Google Books allowlist")

type googleStatus int

func (s googleStatus) Error() string { return fmt.Sprintf("Google Books returned HTTP %d", s) }

type googleURLValidator func(u *url.URL, extraHosts map[string]bool) error

type googleGuardedTransport struct {
	http.RoundTripper
	hosts    map[string]bool
	validate googleURLValidator
}

func (t googleGuardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.validate(req.URL, t.hosts); err != nil {
		return nil, err
	}
	return t.RoundTripper.RoundTrip(req)
}

func newGoogleClient(
	base *http.Client,
	baseTransport http.RoundTripper,
	baseCheckRedirect func(*http.Request, []*http.Request) error,
	extraHosts map[string]bool,
	validate googleURLValidator,
) http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many Google Books redirects")
		}
		if err := validate(req.URL, extraHosts); err != nil {
			return err
		}
		if baseCheckRedirect != nil {
			if err := baseCheckRedirect(req, via); err != nil {
				return err
			}
		}
		req.Host = ""
		return validate(req.URL, extraHosts)
	}
	client.Transport = googleGuardedTransport{
		RoundTripper: baseTransport,
		hosts:        extraHosts,
		validate:     validate,
	}
	return client
}

func validateGoogleAPIURL(u *url.URL, extraHosts map[string]bool) error {
	if u != nil && u.User == nil && u.Opaque == "" {
		host := strings.ToLower(u.Host)
		if extraHosts[host] && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
		if u.Scheme == "https" && u.Port() == "" && host == "www.googleapis.com" {
			return nil
		}
	}
	return errOutsideGoogleAllowlist
}

func validateGoogleCoverURL(u *url.URL, extraHosts map[string]bool) error {
	if u != nil && u.User == nil && u.Opaque == "" {
		host := strings.ToLower(u.Host)
		if extraHosts[host] && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
		if u.Scheme == "https" && u.Port() == "" &&
			(host == "books.google.com" || host == "books.googleusercontent.com") {
			return nil
		}
	}
	return errOutsideGoogleAllowlist
}

func scrubSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	s = strings.ReplaceAll(s, secret, "[REDACTED]")
	if esc := url.QueryEscape(secret); esc != secret {
		s = strings.ReplaceAll(s, esc, "[REDACTED]")
	}
	if pathEsc := url.PathEscape(secret); pathEsc != secret {
		s = strings.ReplaceAll(s, pathEsc, "[REDACTED]")
	}
	return s
}

func redactGoogleURL(rawURL, apiKey string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "[redacted-url]"
	}
	q := u.Query()
	changed := false
	for k := range q {
		if strings.EqualFold(k, "key") {
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return scrubSecret(u.String(), apiKey)
}

func sanitizeGoogleErr(err error, apiKey string) error {
	if err == nil {
		return nil
	}
	if ue, ok := err.(*url.Error); ok {
		return &url.Error{
			Op:  scrubSecret(ue.Op, apiKey),
			URL: redactGoogleURL(ue.URL, apiKey),
			Err: sanitizeGoogleErr(ue.Err, apiKey),
		}
	}
	msg := err.Error()
	cleaned := scrubSecret(msg, apiKey)
	if cleaned != msg {
		return errors.New(cleaned)
	}
	return err
}

const googleQueueTimeout = 10 * time.Second

func (c *Catalog) googleQueueWaitTimeout() time.Duration {
	if c.opts.googleQueueTimeout > 0 {
		return c.opts.googleQueueTimeout
	}
	return googleQueueTimeout
}

func (c *Catalog) googleBooksEnabled() bool {
	return c.opts.GoogleBooksAPIKey != ""
}

func (c *Catalog) waitGoogleRemote(ctx context.Context) error {
	return c.googleRate.wait(ctx, c.googleRatePerSec)
}

type googleBooksResponse struct {
	TotalItems int                `json:"totalItems"`
	Items      []googleBookVolume `json:"items"`
}

type googleBookVolume struct {
	ID         string               `json:"id"`
	VolumeInfo googleBookVolumeInfo `json:"volumeInfo"`
}

type googleBookVolumeInfo struct {
	Title               string                         `json:"title"`
	Subtitle            string                         `json:"subtitle"`
	Authors             []string                       `json:"authors"`
	IndustryIdentifiers []googleBookIndustryIdentifier `json:"industryIdentifiers"`
	ImageLinks          googleBookImageLinks           `json:"imageLinks"`
}

type googleBookIndustryIdentifier struct {
	Type       string `json:"type"`
	Identifier string `json:"identifier"`
}

type googleBookImageLinks struct {
	Large          string `json:"large"`
	Medium         string `json:"medium"`
	Small          string `json:"small"`
	Thumbnail      string `json:"thumbnail"`
	SmallThumbnail string `json:"smallThumbnail"`
}

type googleCoverQuery struct {
	q      string
	negKey string
	isbn   string
	isISBN bool
}

func (q googleCoverQuery) isbnValue() string {
	if q.isbn != "" {
		return q.isbn
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(q.q)), "isbn:"); ok {
		return strings.TrimSpace(rest)
	}
	return ""
}

// reGoogleDerivativeTitle conservatively extends isDerivativeTitle strictly for
// unmistakable Google Books summary and study-guide titles without catching
// legitimate nonfiction guides (e.g. "A Complete Guide to Go").
var reGoogleDerivativeTitle = regexp.MustCompile(
	`(?i)` +
		`^(?:an?\s+)?(?:(?:comprehensive|complete|detailed|concise|brief|quick|executive|ultimate|unofficial|chapter(?:-by-chapter)?|book)\s+)?summary\b(?:\s*(?:of|for|:|-|–|—|,)|\s+(?:and|&)\s+)` +
		`|^(?:an?\s+)?(?:(?:comprehensive|complete|detailed|unofficial|ultimate)\s+)?(?:study|reading|literature|companion|discussion)\s+guide\s+(?:to|for)\b` +
		`|^(?:workbook|study\s+notes|chapter\s+summaries)\s+(?:for|of|to)\b` +
		`|\b(?:cliff\s*notes|cliffs\s*notes|spark\s*notes|supersummary|litcharts|bookrags|york\s+notes|coles\s+notes|monarch\s+notes|brightsummaries|instaread)\b` +
		`|\bsummary\s*(?:,|&|\band\b)\s*(?:analysis|review|study\s+guide)\b` +
		`|(?:^|[:\-–—(\[]\s*)(?:book\s+)?summary\s*(?:[:\-–—)\]]|$)`,
)

func isGoogleDerivativeTitle(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return isDerivativeTitle(s) || reGoogleDerivativeTitle.MatchString(s)
}

func canonicalISBN13(s string) string {
	if isbn13, ok := model.NormalizeISBN13(s); ok {
		return isbn13
	}
	if isbn13, ok := model.ISBN10To13(s); ok {
		return isbn13
	}
	return ""
}

type googleISBNMatch uint8

const (
	googleISBNAbsent googleISBNMatch = iota
	googleISBNExact
	googleISBNConflict
)

func googleVolumeMatchesISBN(ids []googleBookIndustryIdentifier, queryISBN string) googleISBNMatch {
	want13 := canonicalISBN13(queryISBN)
	wantValid := model.ValidISBN(queryISBN)
	hasISBN := false
	for _, id := range ids {
		if id.Type != "" && !strings.EqualFold(id.Type, "ISBN_10") && !strings.EqualFold(id.Type, "ISBN_13") {
			continue
		}
		got13 := canonicalISBN13(id.Identifier)
		gotValid := model.ValidISBN(id.Identifier)
		if got13 == "" && gotValid == "" {
			if strings.TrimSpace(id.Identifier) != "" &&
				(strings.EqualFold(id.Type, "ISBN_10") || strings.EqualFold(id.Type, "ISBN_13")) {
				hasISBN = true
			}
			continue
		}
		hasISBN = true
		if got13 != "" && want13 != "" && got13 == want13 {
			return googleISBNExact
		}
		if gotValid != "" && wantValid != "" && gotValid == wantValid {
			return googleISBNExact
		}
	}
	if hasISBN {
		return googleISBNConflict
	}
	return googleISBNAbsent
}

func cleanMainTitle(s string) string {
	return cleanSearchTitle(mainTitle(cleanSearchTitle(s)))
}

func quoteGoogleTerm(s string) string {
	s = strings.ReplaceAll(s, `"`, "")
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, " \t:+") {
		return `"` + s + `"`
	}
	return s
}

func primaryAuthor(authors []string) string {
	for _, a := range authors {
		if cleaned := model.NormalizeWhitespace(a); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func googleTitleAuthorCacheKey(rawTitle string, workAuthors []string, queryTitle, primaryAuth string) string {
	ft := foldMatch(queryTitle)
	fa := foldMatch(primaryAuth)
	if ft == "" || fa == "" {
		return ""
	}
	rawFold := foldMatch(rawTitle)
	deriv := "0"
	if isGoogleDerivativeTitle(rawTitle) {
		deriv = "1"
	}
	var alts []string
	for _, alt := range alternateTitles(rawTitle) {
		if af := stripLeadingArticle(foldMatch(alt)); af != "" && !slices.Contains(alts, af) {
			alts = append(alts, af)
		}
	}
	slices.Sort(alts)
	var authors []string
	for _, a := range workAuthors {
		if af := foldMatch(a); af != "" && !slices.Contains(authors, af) {
			authors = append(authors, af)
		}
	}
	slices.Sort(authors)
	return "gb:ta:" + ft + "\x00" + rawFold + "\x00" + deriv + "\x00" +
		strings.Join(alts, "\x1f") + "\x00" + fa + "\x00" + strings.Join(authors, "\x1f")
}

func googleBooksQueries(ed model.Edition, work model.Work) []googleCoverQuery {
	var out []googleCoverQuery
	seen := make(map[string]bool, 3)
	add := func(q googleCoverQuery) {
		if q.negKey == "" || seen[q.negKey] {
			return
		}
		seen[q.negKey] = true
		out = append(out, q)
	}
	if isbn13 := model.ValidISBN(ed.ISBN13); isbn13 != "" {
		add(googleCoverQuery{
			q:      "isbn:" + isbn13,
			negKey: "gb:isbn:" + isbn13,
			isbn:   isbn13,
			isISBN: true,
		})
	}
	if isbn10 := model.ValidISBN(ed.ISBN10); isbn10 != "" {
		add(googleCoverQuery{
			q:      "isbn:" + isbn10,
			negKey: "gb:isbn:" + isbn10,
			isbn:   isbn10,
			isISBN: true,
		})
	}
	rawTitle := first(ed.Title, work.Title)
	title := cleanMainTitle(rawTitle)
	author := primaryAuthor(work.Authors)
	if title != "" && author != "" {
		qt := quoteGoogleTerm(title)
		qa := quoteGoogleTerm(author)
		negKey := googleTitleAuthorCacheKey(rawTitle, work.Authors, title, author)
		if negKey != "" && qt != "" && qa != "" {
			add(googleCoverQuery{
				q:      "intitle:" + qt + " inauthor:" + qa,
				negKey: negKey,
				isISBN: false,
			})
		}
	}
	return out
}

func stripLeadingArticle(s string) string {
	for _, prefix := range []string{"the ", "a ", "an "} {
		if rest, ok := strings.CutPrefix(s, prefix); ok && rest != "" {
			return rest
		}
	}
	return s
}

func googleTitleMatches(targetRaw, candTitle string) bool {
	wantMain := stripLeadingArticle(foldMatch(cleanMainTitle(targetRaw)))
	if wantMain == "" {
		return false
	}
	gotMain := stripLeadingArticle(foldMatch(cleanMainTitle(candTitle)))
	gotFull := stripLeadingArticle(foldMatch(cleanSearchTitle(candTitle)))
	if gotMain == wantMain || gotFull == wantMain {
		return true
	}
	for _, alt := range alternateTitles(targetRaw) {
		if altFold := stripLeadingArticle(foldMatch(alt)); altFold != "" && (altFold == gotMain || altFold == gotFull) {
			return true
		}
	}
	return false
}

func googleVolumeCandidateTitle(vi googleBookVolumeInfo) string {
	if strings.TrimSpace(vi.Subtitle) == "" {
		return vi.Title
	}
	return vi.Title + ": " + vi.Subtitle
}

func googleVolumeMatchesDetail(vol googleBookVolume, q googleCoverQuery, targetTitle string, workAuthors []string) (matched, exactISBN bool) {
	vi := vol.VolumeInfo
	fullCandTitle := googleVolumeCandidateTitle(vi)
	if !isGoogleDerivativeTitle(targetTitle) && isGoogleDerivativeTitle(fullCandTitle) {
		return false, false
	}
	if q.isISBN {
		switch googleVolumeMatchesISBN(vi.IndustryIdentifiers, q.isbnValue()) {
		case googleISBNExact:
			return true, true
		case googleISBNConflict:
			return false, false
		case googleISBNAbsent:
			if strings.TrimSpace(targetTitle) == "" || len(workAuthors) == 0 {
				return false, false
			}
		}
	}
	if len(vi.Authors) == 0 || !authorsMatch(workAuthors, vi.Authors) {
		return false, false
	}
	return googleTitleMatches(targetTitle, vi.Title), false
}

func googleVolumeMatches(vol googleBookVolume, q googleCoverQuery, targetTitle string, workAuthors []string) bool {
	matched, _ := googleVolumeMatchesDetail(vol, q, targetTitle, workAuthors)
	return matched
}

func extractGoogleCoverURLs(links googleBookImageLinks) []string {
	rawLinks := []string{
		links.Large,
		links.Medium,
		links.Small,
		links.Thumbnail,
		links.SmallThumbnail,
	}
	var out []string
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, raw := range rawLinks {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || u.Opaque != "" || u.Host == "" {
			continue
		}
		if strings.Contains(strings.ToLower(u.Path), "no_cover_thumb") {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			u.Scheme = "https"
		default:
			continue
		}
		q := u.Query()
		if strings.EqualFold(q.Get("edge"), "curl") {
			q.Del("edge")
		}
		if q.Has("zoom") {
			for _, z := range []string{"2", "1"} {
				qCopy := cloneValues(q)
				qCopy.Set("zoom", z)
				uCopy := *u
				uCopy.RawQuery = qCopy.Encode()
				add(uCopy.String())
			}
		} else {
			u.RawQuery = q.Encode()
			add(u.String())
		}
	}
	return out
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = slices.Clone(vs)
	}
	return out
}

func googleErrorNegTTL(err error) (time.Duration, bool) {
	if err == nil || errors.Is(err, errOffline) || errors.Is(err, ErrRemoteCoversDisabled) || errors.Is(err, context.Canceled) {
		return 0, false
	}
	var rw rateWaitError
	if errors.As(err, &rw) {
		return 0, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return coverNegTTLTransient, true
	}
	if errors.Is(err, errOutsideGoogleAllowlist) {
		return coverNegTTLNotFound, true
	}
	var st googleStatus
	if errors.As(err, &st) {
		if st == http.StatusNotFound || st == http.StatusGone {
			return coverNegTTLNotFound, true
		}
		return coverNegTTLTransient, true
	}
	if strings.Contains(err.Error(), "exceeds size limit") {
		return coverNegTTLNotFound, true
	}
	return coverNegTTLTransient, true
}

func isGoogleTransientErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var st googleStatus
	if errors.As(err, &st) {
		return st == http.StatusTooManyRequests || st == http.StatusForbidden || st >= 500
	}
	return !errors.Is(err, errOutsideGoogleAllowlist) && !strings.Contains(err.Error(), "exceeds size limit")
}

func (c *Catalog) fetchGoogleBooksVolumes(ctx context.Context, query string) ([]googleBookVolume, error) {
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	if !c.googleBooksEnabled() {
		return nil, nil
	}
	queueCtx, cancelQueue := context.WithTimeout(ctx, c.googleQueueWaitTimeout())
	waitErr := c.waitGoogleRemote(queueCtx)
	cancelQueue()
	if waitErr != nil {
		return nil, rateWaitError{err: waitErr}
	}
	baseURL := strings.TrimRight(c.opts.googleBooksBaseURL, "/")
	u, err := url.Parse(baseURL)
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid Google Books base URL")
	}
	params := url.Values{}
	params.Set("q", query)
	params.Set("maxResults", "3")
	params.Set("key", c.opts.GoogleBooksAPIKey)
	endpoint := baseURL + "/books/v1/volumes?" + params.Encode()

	timeout := c.opts.SearchTimeout
	if c.opts.CoverTimeout > 0 && c.opts.CoverTimeout < timeout {
		timeout = c.opts.CoverTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	res, err := c.googleAPIHTTP.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, googleStatus(res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxJSON+1))
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	if int64(len(body)) > maxJSON {
		return nil, errors.New("remote Google Books response exceeds size limit")
	}
	var parsed googleBooksResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	return parsed.Items, nil
}

func (c *Catalog) fetchGoogleCover(ctx context.Context, rawURL string) ([]byte, error) {
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	queueCtx, cancelQueue := context.WithTimeout(ctx, c.googleQueueWaitTimeout())
	defer cancelQueue()
	release, err := c.acquireCoverSlot(queueCtx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := c.waitGoogleRemote(queueCtx); err != nil {
		return nil, rateWaitError{err: err}
	}
	cancelQueue()

	reqCtx, cancel := context.WithTimeout(ctx, c.opts.CoverTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	res, err := c.googleCoverHTTP.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, googleStatus(res.StatusCode)
	}
	if res.Request != nil && res.Request.URL != nil &&
		strings.Contains(strings.ToLower(res.Request.URL.Path), "no_cover_thumb") {
		return nil, googleStatus(http.StatusNotFound)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxCover+1))
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, sanitizeGoogleErr(err, c.opts.GoogleBooksAPIKey)
	}
	if int64(len(body)) > maxCover {
		return nil, errors.New("remote Google Books cover exceeds size limit")
	}
	return body, nil
}

type googleQueryOutcome struct {
	digest     [32]byte
	stopLookup bool
	transient  bool
	negTTL     time.Duration
	recordNeg  bool
}

func (c *Catalog) executeGoogleCoverQuery(ctx context.Context, q googleCoverQuery, targetTitle string, workAuthors []string) (googleQueryOutcome, error) {
	volumes, err := c.fetchGoogleBooksVolumes(ctx, q.q)
	if err != nil {
		ttl, record := googleErrorNegTTL(err)
		if errors.Is(err, context.Canceled) {
			return googleQueryOutcome{stopLookup: true}, err
		}
		var rw rateWaitError
		return googleQueryOutcome{
			stopLookup: true,
			transient:  errors.As(err, &rw) || isGoogleTransientErr(err),
			negTTL:     ttl,
			recordNeg:  record && ctx.Err() == nil,
		}, nil
	}

	var exactURLs, fallbackURLs []string
	for _, vol := range volumes {
		matched, exactISBN := googleVolumeMatchesDetail(vol, q, targetTitle, workAuthors)
		if !matched {
			continue
		}
		target := &fallbackURLs
		if exactISBN {
			target = &exactURLs
		}
		for _, u := range extractGoogleCoverURLs(vol.VolumeInfo.ImageLinks) {
			if !slices.Contains(*target, u) {
				*target = append(*target, u)
			}
		}
	}
	urls := exactURLs
	for _, u := range fallbackURLs {
		if !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return googleQueryOutcome{negTTL: coverNegTTLNotFound, recordNeg: true}, nil
	}

	for _, coverURL := range urls {
		if ctx.Err() != nil {
			return googleQueryOutcome{stopLookup: true, transient: true}, nil
		}
		raw, err := c.fetchGoogleCover(ctx, coverURL)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return googleQueryOutcome{stopLookup: true}, err
			}
			var rw rateWaitError
			if errors.As(err, &rw) {
				return googleQueryOutcome{stopLookup: true, transient: true}, nil
			}
			if isGoogleTransientErr(err) {
				return googleQueryOutcome{
					stopLookup: true,
					transient:  true,
					negTTL:     coverNegTTLTransient,
					recordNeg:  ctx.Err() == nil,
				}, nil
			}
			continue
		}
		digest, ok, err := c.saveCoverBytes(raw)
		if err != nil {
			return googleQueryOutcome{stopLookup: true}, err
		}
		if ok {
			return googleQueryOutcome{digest: digest}, nil
		}
	}

	return googleQueryOutcome{negTTL: coverNegTTLNotFound, recordNeg: ctx.Err() == nil}, nil
}

func (c *Catalog) resolveGoogleBooksCover(
	callerCtx, resolveCtx context.Context,
	resolveDeadline time.Time,
	ed model.Edition,
	work model.Work,
) (CoverResult, bool, bool, error) {
	if c.DisableRemoteCovers() || !c.googleBooksEnabled() {
		return CoverResult{}, false, false, nil
	}
	queries := googleBooksQueries(ed, work)
	if len(queries) == 0 {
		return CoverResult{}, false, false, nil
	}
	targetTitle := first(ed.Title, work.Title)
	transient := false
	for i, q := range queries {
		if resolveCtx.Err() != nil {
			if callerCtx.Err() != nil {
				return CoverResult{}, false, false, callerCtx.Err()
			}
			return CoverResult{}, false, true, nil
		}
		if c.isCoverNegative(q.negKey) {
			continue
		}
		outcome, err := c.googleCovers.do(resolveCtx, q.negKey, func(flightCtx context.Context) (googleQueryOutcome, error) {
			if !resolveDeadline.IsZero() {
				var cancel context.CancelFunc
				flightCtx, cancel = context.WithDeadline(flightCtx, resolveDeadline)
				defer cancel()
			}
			if current, ok := c.st.GetEdition(ed.ID); ok {
				if _, cached := c.cachedCover(current.CoverSHA256); cached {
					return googleQueryOutcome{digest: current.CoverSHA256}, nil
				}
			}
			if c.isCoverNegative(q.negKey) {
				return googleQueryOutcome{}, nil
			}
			out, err := c.executeGoogleCoverQuery(flightCtx, q, targetTitle, work.Authors)
			if err != nil {
				return googleQueryOutcome{}, err
			}
			if out.digest != ([32]byte{}) {
				c.clearCoverNegative(q.negKey)
				recorded, recErr := c.recordCoverDigest(ed.ID, out.digest, false)
				if recErr != nil {
					return googleQueryOutcome{}, recErr
				}
				out.digest = recorded
				return out, nil
			}
			if out.recordNeg {
				c.rememberCoverNegative(q.negKey, out.negTTL)
			}
			return out, nil
		})
		if err != nil {
			if callerCtx.Err() != nil {
				return CoverResult{}, false, false, callerCtx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return CoverResult{}, false, false, err
			}
			return CoverResult{}, false, true, nil
		}
		if outcome.transient {
			transient = true
		}
		if outcome.digest != ([32]byte{}) {
			digest, err := c.recordCoverDigest(ed.ID, outcome.digest, false)
			if err != nil {
				return CoverResult{}, false, false, err
			}
			result, ok := c.cachedCover(digest)
			return result, ok, false, nil
		}
		if outcome.stopLookup {
			if outcome.recordNeg {
				for _, rem := range queries[i+1:] {
					c.rememberCoverNegative(rem.negKey, outcome.negTTL)
				}
			}
			break
		}
	}
	return CoverResult{}, false, transient, nil
}

// RefetchCover bypasses any existing local ed.CoverSHA256 cache and negative
// cache, trying Apple Books first, then Google Books (when configured), and
// finally Open Library. It coalesces concurrent requests for the same edition,
// bounds the overall pass by coverRefetchTimeout, and only replaces
// ed.CoverSHA256 if a valid cover is downloaded and cached. If no provider
// succeeds and at least one failed transiently, it returns ErrCoverTransient.
func (c *Catalog) RefetchCover(ctx context.Context, ed model.Edition) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	current, ok := c.st.GetEdition(ed.ID)
	if !ok {
		return "", store.ErrNotFound
	}
	if c.isEditionCoverLocked(current) {
		return "", store.ErrCoverLocked
	}
	if err := c.coverOfflineErr(); err != nil {
		return "", err
	}

	timeout := coverRefetchTimeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	refetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	key := strconv.FormatUint(uint64(current.ID), 10)
	digest, err := c.refetchCovers.do(refetchCtx, key, func(flightCtx context.Context) (string, error) {
		flightCtx, cancelFlight := context.WithTimeout(flightCtx, timeout)
		defer cancelFlight()
		return c.refetchCoverOnce(flightCtx, current.ID)
	})
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrCoverTransient) {
			return "", fmt.Errorf("%w: %w", ErrCoverTransient, err)
		}
		return "", err
	}
	return digest, nil
}

func (c *Catalog) refetchCoverOnce(ctx context.Context, editionID uint32) (string, error) {
	current, ok := c.st.GetEdition(editionID)
	if !ok {
		return "", store.ErrNotFound
	}
	if c.isEditionCoverLocked(current) {
		return "", store.ErrCoverLocked
	}
	if err := c.coverOfflineErr(); err != nil {
		return "", err
	}
	work, _ := c.st.GetWork(current.WorkID)
	targetTitle := first(current.Title, work.Title)
	transient := false

	ctxErr := func() error {
		err := ctx.Err()
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrCoverTransient, err)
		}
		return err
	}

	if digest, appleTransient, err := c.refetchAppleBooksCover(ctx, current, work); err != nil {
		if ctx.Err() != nil {
			return "", ctxErr()
		}
		return "", err
	} else if digest != "" {
		return digest, nil
	} else if appleTransient {
		transient = true
	}

	if ctx.Err() != nil {
		return "", ctxErr()
	}

	if c.googleBooksEnabled() {
		queries := googleBooksQueries(current, work)
		for _, q := range queries {
			if ctx.Err() != nil {
				return "", ctxErr()
			}
			c.clearCoverNegative(q.negKey)
			outcome, err := c.executeGoogleCoverQuery(ctx, q, targetTitle, work.Authors)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctxErr()
				}
				return "", err
			}
			if outcome.transient {
				transient = true
			}
			if outcome.digest != ([32]byte{}) {
				c.clearCoverNegative(q.negKey)
				digest, err := c.recordCoverDigest(current.ID, outcome.digest, true)
				if err != nil {
					return "", err
				}
				return hex.EncodeToString(digest[:]), nil
			}
			if outcome.recordNeg {
				c.rememberCoverNegative(q.negKey, outcome.negTTL)
			}
			if outcome.stopLookup {
				break
			}
		}
	}

	if ctx.Err() != nil {
		return "", ctxErr()
	}

	downloadOL := func(path string) (string, bool, error) {
		c.clearCoverNegative(path)
		digest, err := c.downloadCoverChecked(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return "", true, ctxErr()
			}
			if errors.Is(err, ErrCoverTransient) || errors.Is(err, context.DeadlineExceeded) {
				return "", true, nil
			}
			var rw rateWaitError
			if errors.As(err, &rw) {
				return "", true, nil
			}
			return "", false, err
		}
		if digest != ([32]byte{}) {
			digest, err = c.recordCoverDigest(current.ID, digest, true)
			if err != nil {
				return "", false, err
			}
			return hex.EncodeToString(digest[:]), false, nil
		}
		return "", false, nil
	}

	// Fall back to Open Library cover paths (bypassing existing local cache).
	for _, path := range coverPaths(current) {
		if ctx.Err() != nil {
			return "", ctxErr()
		}
		digest, olTransient, err := downloadOL(path)
		if err != nil {
			return "", err
		}
		if digest != "" {
			return digest, nil
		}
		if olTransient {
			transient = true
		}
	}

	if ctx.Err() != nil {
		return "", ctxErr()
	}

	if current.OpenLibraryCoverID == 0 && primaryOLWorkKey(work) != "" {
		coverID, err := c.lazyWorkCoverID(ctx, work)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctxErr()
			}
			var rw rateWaitError
			if errors.Is(err, ErrCoverTransient) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &rw) {
				transient = true
			} else {
				return "", err
			}
		} else if coverID > 0 {
			c.persistCoverID(current.ID, coverID)
			path := fmt.Sprintf("/b/id/%d-M.jpg?default=false", coverID)
			digest, olTransient, err := downloadOL(path)
			if err != nil {
				return "", err
			}
			if digest != "" {
				return digest, nil
			}
			if olTransient {
				transient = true
			}
		}
	}

	if transient {
		return "", ErrCoverTransient
	}
	return "", store.ErrNotFound
}
