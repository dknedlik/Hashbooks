// Package catalog discovers, materializes, and enriches books for HashBooks.
package catalog

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

type Options struct {
	CoverDir                string
	OpenLibraryBaseURL      string
	CoversBaseURL           string
	AllowedHosts            []string
	HTTPClient              *http.Client
	UserAgent               string
	SearchTimeout           time.Duration
	CoverTimeout            time.Duration
	RemoteRatePerSec        float64
	GoogleBooksAPIKey       string
	GoogleBooksRatePerSec   float64
	DisableRemote           bool
	DisableRemoteCoverFetch bool
	OLArchive               *olarchive.Reader
	Now                     func() time.Time

	// Unexported test-only overrides; production stays strictly pinned to
	// https://www.googleapis.com and https://books.google.com / https://books.googleusercontent.com.
	googleBooksBaseURL    string
	googleCoverAllowHosts []string
	googleQueueTimeout    time.Duration
	importRowTimeout      time.Duration
}

type Catalog struct {
	st              *store.Store
	svc             *service.Service
	opts            Options
	http            http.Client
	googleAPIHTTP   http.Client
	googleCoverHTTP http.Client

	searches      flight[[]SearchHit]
	covers        flight[[32]byte]
	googleCovers  flight[googleQueryOutcome]
	refetchCovers flight[string]
	previews      flight[[]byte]
	workCovers    flight[uint32]
	classes       flight[model.Classification]
	authorFlight  flight[string]
	workFlight    flight[olBook]
	flights       *flightTracker
	coverSlots    chan struct{}

	cacheMu sync.Mutex
	cache   map[string]*list.Element
	lru     list.List

	authorMu    sync.Mutex
	authorNames map[string]*list.Element
	authorLRU   list.List

	workMu    sync.Mutex
	workCache map[string]*list.Element
	workLRU   list.List

	previewMu    sync.Mutex
	previewCache map[uint32]*list.Element
	previewLRU   list.List

	coverRefreshMu      sync.Mutex
	coverMu             sync.RWMutex
	coverGen            uint64
	coverLastRefreshGen uint64
	coverRefreshActive  bool
	coverExists         map[[32]byte]uint64
	coverDeleted        map[[32]byte]uint64
	coverAvailRev       atomic.Uint64
	coverNeg            ttlCache[string]

	metaBG workMetaBG

	coverRatePerSec  float64
	googleRatePerSec float64
	apiRate          rateLimiter
	coverRate        rateLimiter
	googleRate       rateLimiter

	// Serialize short catalog writes and per-job review transitions.
	writeMu sync.Mutex
	jobs    [64]sync.Mutex
	imports sync.Map // job IDs active in this process
}

var (
	errOffline              = errors.New("remote catalog is disabled")
	ErrRemoteCoversDisabled = errors.New("remote cover fetching is disabled")
)

const (
	defaultOpenLibrary           = "https://openlibrary.org"
	defaultCovers                = "https://covers.openlibrary.org"
	defaultGoogleBooksAPI        = "https://www.googleapis.com"
	defaultRemoteRatePerSec      = 3
	defaultCoverRatePerSec       = 10
	defaultGoogleBooksRatePerSec = 5
	maxJSON                      = 2 << 20
	maxCover                     = 5 << 20
	cacheSize                    = 2000
	cacheTTL                     = 15 * time.Minute
	previewCacheSize             = 256
	authorCacheSize              = 4096
	workCacheSize                = 512
	workCacheTTL                 = 15 * time.Minute
)

func New(st *store.Store, svc *service.Service, opts Options) *Catalog {
	explicit := make(map[string]bool)
	for _, host := range opts.AllowedHosts {
		explicit[strings.ToLower(host)] = true
	}
	for _, base := range []string{opts.OpenLibraryBaseURL, opts.CoversBaseURL} {
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			explicit[strings.ToLower(u.Host)] = true
		}
	}
	if opts.OpenLibraryBaseURL == "" {
		opts.OpenLibraryBaseURL = defaultOpenLibrary
	}
	if opts.CoversBaseURL == "" {
		opts.CoversBaseURL = defaultCovers
	}
	if opts.CoverDir == "" {
		opts.CoverDir = "covers"
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "HashBooks/0.1 (+https://hashbooks.org)"
	}
	if opts.SearchTimeout <= 0 {
		opts.SearchTimeout = 2 * time.Second
	}
	if opts.CoverTimeout <= 0 {
		opts.CoverTimeout = 5 * time.Second
	}
	opts.GoogleBooksAPIKey = strings.TrimSpace(opts.GoogleBooksAPIKey)
	googleAPIHosts := make(map[string]bool)
	if opts.googleBooksBaseURL != "" {
		if u, err := url.Parse(opts.googleBooksBaseURL); err == nil && u.Host != "" {
			googleAPIHosts[strings.ToLower(u.Host)] = true
		}
	} else {
		opts.googleBooksBaseURL = defaultGoogleBooksAPI
	}
	googleCoverHosts := make(map[string]bool)
	for _, host := range opts.googleCoverAllowHosts {
		if h := strings.ToLower(strings.TrimSpace(host)); h != "" {
			googleCoverHosts[h] = true
		}
	}
	coverRatePerSec := float64(defaultCoverRatePerSec)
	if !(opts.RemoteRatePerSec > 0) || math.IsInf(opts.RemoteRatePerSec, 0) {
		opts.RemoteRatePerSec = defaultRemoteRatePerSec
	} else {
		coverRatePerSec = opts.RemoteRatePerSec
	}
	googleRatePerSec := float64(defaultGoogleBooksRatePerSec)
	if opts.GoogleBooksRatePerSec > 0 && !math.IsInf(opts.GoogleBooksRatePerSec, 0) {
		googleRatePerSec = opts.GoogleBooksRatePerSec
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if svc == nil {
		svc = service.New(st, service.Options{Now: opts.Now})
	}
	var client http.Client
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
	}
	client.Jar = nil
	baseCheckRedirect := client.CheckRedirect
	baseTransport := client.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many Open Library redirects")
		}
		if err := validateURL(req.URL, explicit); err != nil {
			return err
		}
		if baseCheckRedirect != nil {
			if err := baseCheckRedirect(req, via); err != nil {
				return err
			}
		}
		req.Host = ""
		return validateURL(req.URL, explicit)
	}
	client.Transport = guardedTransport{baseTransport, explicit}

	googleAPIClient := newGoogleClient(opts.HTTPClient, baseTransport, baseCheckRedirect, googleAPIHosts, validateGoogleAPIURL)
	googleCoverClient := newGoogleClient(opts.HTTPClient, baseTransport, baseCheckRedirect, googleCoverHosts, validateGoogleCoverURL)

	flights := newFlightTracker()
	c := &Catalog{st: st, svc: svc, opts: opts, http: client,
		googleAPIHTTP:    googleAPIClient,
		googleCoverHTTP:  googleCoverClient,
		searches:         flight[[]SearchHit]{tracker: flights},
		covers:           flight[[32]byte]{tracker: flights},
		googleCovers:     flight[googleQueryOutcome]{tracker: flights},
		refetchCovers:    flight[string]{tracker: flights},
		previews:         flight[[]byte]{tracker: flights},
		workCovers:       flight[uint32]{tracker: flights},
		classes:          flight[model.Classification]{tracker: flights},
		authorFlight:     flight[string]{tracker: flights},
		workFlight:       flight[olBook]{tracker: flights},
		flights:          flights,
		coverRatePerSec:  coverRatePerSec,
		googleRatePerSec: googleRatePerSec,
		coverSlots:       make(chan struct{}, 12),
		cache:            make(map[string]*list.Element),
		authorNames:      make(map[string]*list.Element),
		workCache:        make(map[string]*list.Element),
		previewCache:     make(map[uint32]*list.Element),
		coverExists:      make(map[[32]byte]uint64),
		coverNeg:         newTTLCache[string](coverNegCacheSize),
		metaBG:           newWorkMetaBG()}
	c.RefreshCoverCache()
	return c
}

type guardedTransport struct {
	http.RoundTripper
	hosts map[string]bool
}

func validateURL(u *url.URL, hosts map[string]bool) error {
	if u != nil && u.User == nil && u.Opaque == "" {
		host := strings.ToLower(u.Host)
		if hosts[host] && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
		if u.Scheme == "https" && u.Port() == "" &&
			(host == "openlibrary.org" || host == "covers.openlibrary.org" ||
				host == "archive.org" || strings.HasSuffix(host, ".archive.org")) {
			return nil
		}
	}
	return errors.New("remote URL is outside the Open Library allowlist")
}

func (t guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validateURL(req.URL, t.hosts); err != nil {
		return nil, err
	}
	return t.RoundTripper.RoundTrip(req)
}

type importLookup struct{}

type longLookup struct{}

type remoteStatus int

func (s remoteStatus) Error() string { return fmt.Sprintf("Open Library returned HTTP %d", s) }

type rateWaitError struct{ err error }

func (e rateWaitError) Error() string { return e.err.Error() }
func (e rateWaitError) Unwrap() error { return e.err }

type rateLimiter struct {
	mu   sync.Mutex
	next time.Time
}

func (rl *rateLimiter) wait(ctx context.Context, ratePerSec float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	interval := time.Duration(min(float64(time.Second)/ratePerSec, float64(24*time.Hour)))
	if interval < 0 {
		interval = 0
	}
	rl.mu.Lock()
	now := time.Now()
	slot := now
	if rl.next.After(now) {
		slot = rl.next
	}
	if deadline, ok := ctx.Deadline(); ok && slot.After(deadline) {
		rl.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	nextAfter := slot.Add(interval)
	rl.next = nextAfter
	wait := slot.Sub(now)
	rl.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	select {
	case <-ctx.Done():
		timer.Stop()
		rl.mu.Lock()
		if rl.next.Equal(nextAfter) {
			rl.next = slot
		}
		rl.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			rl.mu.Lock()
			if rl.next.Equal(nextAfter) {
				rl.next = slot
			}
			rl.mu.Unlock()
			return err
		}
		return nil
	}
}

func (c *Catalog) fetch(ctx context.Context, base, path string, timeout time.Duration, limit int64) ([]byte, error) {
	return c.fetchWithLimiter(ctx, c.waitRemote, base, path, timeout, limit)
}

func (c *Catalog) fetchCover(ctx, queueCtx context.Context, cancelQueue context.CancelFunc, path string, timeout time.Duration, limit int64) ([]byte, error) {
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	return c.fetchWithLimiter(ctx, func(_ context.Context) error {
		defer cancelQueue()
		return c.waitCoverRemote(queueCtx)
	}, c.opts.CoversBaseURL, path, timeout, limit)
}

func (c *Catalog) fetchWithLimiter(ctx context.Context, waitFn func(context.Context) error, base, path string, timeout time.Duration, limit int64) ([]byte, error) {
	if c.opts.DisableRemote {
		return nil, errOffline
	}
	if err := waitFn(ctx); err != nil {
		return nil, rateWaitError{err: err}
	}
	u, err := url.Parse(base)
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid Open Library base URL")
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	res, err := c.http.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, remoteStatus(res.StatusCode)
	}
	p, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil && reqCtx.Err() != nil {
		return nil, reqCtx.Err()
	}
	if int64(len(p)) > limit {
		return nil, errors.New("remote Open Library response exceeds size limit")
	}
	return p, err
}

func (c *Catalog) waitRemote(ctx context.Context) error {
	return c.apiRate.wait(ctx, c.opts.RemoteRatePerSec)
}

func (c *Catalog) waitCoverRemote(ctx context.Context) error {
	return c.coverRate.wait(ctx, c.coverRatePerSec)
}

type flightTracker struct {
	mu     sync.Mutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newFlightTracker() *flightTracker {
	ctx, cancel := context.WithCancel(context.Background())
	return &flightTracker{ctx: ctx, cancel: cancel}
}

func (ft *flightTracker) tryAdd() bool {
	if ft == nil {
		return true
	}
	ft.mu.Lock()
	if ft.closed {
		ft.mu.Unlock()
		return false
	}
	ft.wg.Add(1)
	ft.mu.Unlock()
	return true
}

func (ft *flightTracker) done() {
	if ft != nil {
		ft.wg.Done()
	}
}

func (ft *flightTracker) closeAndWait() {
	if ft == nil {
		return
	}
	ft.mu.Lock()
	ft.closed = true
	cancel := ft.cancel
	ft.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	ft.wg.Wait()
}

type call[T any] struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	data     T
	err      error
	panicked bool
	panicVal any
}

type flight[T any] struct {
	mu      sync.Mutex
	calls   map[string]*call[T]
	tracker *flightTracker
}

func (f *flight[T]) releaseWaiter(key string, p *call[T]) {
	var cancel context.CancelFunc
	f.mu.Lock()
	p.waiters--
	if p.waiters == 0 && !p.finished {
		if f.calls[key] == p {
			delete(f.calls, key)
		}
		cancel = p.cancel
	}
	f.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (f *flight[T]) do(ctx context.Context, key string, fn func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	f.mu.Lock()
	if existing := f.calls[key]; existing != nil {
		existing.waiters++
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			f.releaseWaiter(key, existing)
			var zero T
			return zero, ctx.Err()
		case <-existing.done:
			return existing.data, existing.err
		}
	}
	if !f.tracker.tryAdd() {
		f.mu.Unlock()
		var zero T
		return zero, context.Canceled
	}
	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var stopCloseWatch func() bool
	if f.tracker != nil && f.tracker.ctx != nil {
		stopCloseWatch = context.AfterFunc(f.tracker.ctx, cancel)
	}
	p := &call[T]{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	if f.calls == nil {
		f.calls = make(map[string]*call[T])
	}
	f.calls[key] = p
	f.mu.Unlock()
	go func() {
		completed := false
		defer func() {
			if !completed {
				r := recover()
				p.panicked = true
				p.panicVal = r
				p.err = fmt.Errorf("singleflight panic: %v", r)
			}
			f.mu.Lock()
			p.finished = true
			if f.calls[key] == p {
				delete(f.calls, key)
			}
			close(p.done)
			f.mu.Unlock()
			if stopCloseWatch != nil {
				stopCloseWatch()
			}
			cancel()
			f.tracker.done()
		}()
		p.data, p.err = fn(flightCtx)
		completed = true
	}()
	select {
	case <-ctx.Done():
		f.releaseWaiter(key, p)
		var zero T
		return zero, ctx.Err()
	case <-p.done:
		if p.panicked {
			panic(p.panicVal)
		}
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		return p.data, p.err
	}
}

type cacheEntry struct {
	key     string
	hits    []SearchHit
	expires time.Time
}

func (c *Catalog) cached(key string) ([]SearchHit, bool) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if el := c.cache[key]; el != nil {
		e := el.Value.(cacheEntry)
		if c.opts.Now().Before(e.expires) {
			c.lru.MoveToFront(el)
			return e.hits, true
		}
		c.lru.Remove(el)
		delete(c.cache, key)
	}
	return nil, false
}

func (c *Catalog) remember(key string, hits []SearchHit) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.lru.Len() == cacheSize {
		last := c.lru.Back()
		delete(c.cache, last.Value.(cacheEntry).key)
		c.lru.Remove(last)
	}
	c.cache[key] = c.lru.PushFront(cacheEntry{key, hits, c.opts.Now().Add(cacheTTL)})
}

type authorCacheEntry struct {
	key  string
	name string
}

func (c *Catalog) cachedAuthor(key string) (string, bool) {
	c.authorMu.Lock()
	defer c.authorMu.Unlock()
	if el := c.authorNames[key]; el != nil {
		c.authorLRU.MoveToFront(el)
		return el.Value.(authorCacheEntry).name, true
	}
	return "", false
}

func (c *Catalog) rememberAuthor(key, name string) {
	c.authorMu.Lock()
	defer c.authorMu.Unlock()
	if el := c.authorNames[key]; el != nil {
		el.Value = authorCacheEntry{key, name}
		c.authorLRU.MoveToFront(el)
		return
	}
	if c.authorLRU.Len() >= authorCacheSize {
		last := c.authorLRU.Back()
		delete(c.authorNames, last.Value.(authorCacheEntry).key)
		c.authorLRU.Remove(last)
	}
	c.authorNames[key] = c.authorLRU.PushFront(authorCacheEntry{key, name})
}

type workCacheEntry struct {
	key     string
	work    olBook
	expires time.Time
}

func (c *Catalog) cachedWork(key string) (olBook, bool) {
	c.workMu.Lock()
	defer c.workMu.Unlock()
	if el := c.workCache[key]; el != nil {
		e := el.Value.(workCacheEntry)
		if c.opts.Now().Before(e.expires) {
			c.workLRU.MoveToFront(el)
			return e.work, true
		}
		c.workLRU.Remove(el)
		delete(c.workCache, key)
	}
	return olBook{}, false
}

func (c *Catalog) rememberWork(key string, work olBook) {
	c.workMu.Lock()
	defer c.workMu.Unlock()
	if el := c.workCache[key]; el != nil {
		el.Value = workCacheEntry{key, work, c.opts.Now().Add(workCacheTTL)}
		c.workLRU.MoveToFront(el)
		return
	}
	if c.workLRU.Len() >= workCacheSize {
		last := c.workLRU.Back()
		delete(c.workCache, last.Value.(workCacheEntry).key)
		c.workLRU.Remove(last)
	}
	c.workCache[key] = c.workLRU.PushFront(workCacheEntry{key, work, c.opts.Now().Add(workCacheTTL)})
}

type ttlEntry[K comparable] struct {
	key     K
	expires time.Time
}

type ttlCache[K comparable] struct {
	mu      sync.Mutex
	maxSize int
	entries map[K]*list.Element
	lru     list.List
}

func newTTLCache[K comparable](maxSize int) ttlCache[K] {
	return ttlCache[K]{
		maxSize: maxSize,
		entries: make(map[K]*list.Element),
	}
}

func (tc *ttlCache[K]) contains(key K, now time.Time) bool {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	el := tc.entries[key]
	if el == nil {
		return false
	}
	e := el.Value.(ttlEntry[K])
	if !now.Before(e.expires) {
		tc.lru.Remove(el)
		delete(tc.entries, key)
		return false
	}
	tc.lru.MoveToFront(el)
	return true
}

func (tc *ttlCache[K]) add(key K, now time.Time, ttl time.Duration) {
	if tc.maxSize <= 0 || ttl <= 0 {
		return
	}
	expires := now.Add(ttl)
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.entries == nil {
		tc.entries = make(map[K]*list.Element)
	}
	if el := tc.entries[key]; el != nil {
		el.Value = ttlEntry[K]{key: key, expires: expires}
		tc.lru.MoveToFront(el)
		return
	}
	for tc.lru.Len() >= tc.maxSize {
		last := tc.lru.Back()
		if last == nil {
			break
		}
		delete(tc.entries, last.Value.(ttlEntry[K]).key)
		tc.lru.Remove(last)
	}
	tc.entries[key] = tc.lru.PushFront(ttlEntry[K]{key: key, expires: expires})
}

func (tc *ttlCache[K]) delete(key K) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if el := tc.entries[key]; el != nil {
		tc.lru.Remove(el)
		delete(tc.entries, key)
	}
}

// DisableRemote reports whether remote catalog and cover HTTP requests are disabled.
func (c *Catalog) DisableRemote() bool { return c == nil || c.opts.DisableRemote }

// DisableRemoteCovers reports whether runtime remote cover HTTP fetches
// (Apple Books, Google Books, Open Library covers) are disabled.
func (c *Catalog) DisableRemoteCovers() bool {
	return c == nil || c.opts.DisableRemote || c.opts.DisableRemoteCoverFetch
}

func (c *Catalog) coverOfflineErr() error {
	if c == nil || c.opts.DisableRemote {
		return errOffline
	}
	if c.opts.DisableRemoteCoverFetch {
		return ErrRemoteCoversDisabled
	}
	return nil
}

// Close stops background catalog workers (such as ScheduleEnsureWorkMeta) and
// drains in-flight singleflight goroutines. It is safe to call multiple times.
func (c *Catalog) Close() error {
	if c == nil {
		return nil
	}
	c.metaBG.mu.Lock()
	c.metaBG.closed = true
	cancel := c.metaBG.cancel
	c.metaBG.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.metaBG.wg.Wait()
	c.flights.closeAndWait()
	return nil
}
