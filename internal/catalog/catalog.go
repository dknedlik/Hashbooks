// Package catalog discovers, materializes, and enriches books for PageZero.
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
	"time"

	"pagezero/internal/model"
	"pagezero/internal/service"
	"pagezero/internal/store"
)

type Options struct {
	CoverDir           string
	OpenLibraryBaseURL string
	CoversBaseURL      string
	AllowedHosts       []string
	HTTPClient         *http.Client
	UserAgent          string
	SearchTimeout      time.Duration
	CoverTimeout       time.Duration
	RemoteRatePerSec   float64
	DisableRemote      bool
	Now                func() time.Time
}

type Catalog struct {
	st   *store.Store
	svc  *service.Service
	opts Options
	http http.Client

	searches   flight[[]SearchHit]
	covers     flight[[32]byte]
	previews   flight[[]byte]
	workCovers flight[uint32]
	classes    flight[model.Classification]
	coverSlots chan struct{}

	cacheMu sync.Mutex
	cache   map[string]*list.Element
	lru     list.List

	previewMu    sync.Mutex
	previewCache map[uint32]*list.Element
	previewLRU   list.List

	rateMu sync.Mutex
	next   time.Time

	// Serialize short catalog writes and per-job review transitions.
	writeMu sync.Mutex
	jobs    [64]sync.Mutex
	imports sync.Map // job IDs active in this process
}

var errOffline = errors.New("remote catalog is disabled")

const (
	defaultOpenLibrary = "https://openlibrary.org"
	defaultCovers      = "https://covers.openlibrary.org"
	maxJSON            = 2 << 20
	maxCover           = 5 << 20
	cacheSize          = 2000
	cacheTTL           = 15 * time.Minute
	previewCacheSize   = 256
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
		opts.UserAgent = "PageZero/0.1 (+https://hashbooks.org)"
	}
	if opts.SearchTimeout <= 0 {
		opts.SearchTimeout = 2 * time.Second
	}
	if opts.CoverTimeout <= 0 {
		opts.CoverTimeout = 5 * time.Second
	}
	if !(opts.RemoteRatePerSec > 0) || math.IsInf(opts.RemoteRatePerSec, 0) {
		opts.RemoteRatePerSec = 4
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
	checkRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many Open Library redirects")
		}
		if err := validateURL(req.URL, explicit); err != nil {
			return err
		}
		if checkRedirect != nil {
			if err := checkRedirect(req, via); err != nil {
				return err
			}
		}
		req.Host = ""
		return validateURL(req.URL, explicit)
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = guardedTransport{transport, explicit}
	return &Catalog{st: st, svc: svc, opts: opts, http: client,
		coverSlots:   make(chan struct{}, 12),
		cache:        make(map[string]*list.Element),
		previewCache: make(map[uint32]*list.Element)}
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

func (c *Catalog) fetch(ctx context.Context, base, path string, timeout time.Duration, limit int64) ([]byte, error) {
	if c.opts.DisableRemote {
		return nil, errOffline
	}
	if ctx.Value(importLookup{}) != nil {
		if err := c.waitRemote(ctx); err != nil {
			return nil, err
		}
	}
	u, err := url.Parse(base)
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid Open Library base URL")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, remoteStatus(res.StatusCode)
	}
	p, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if int64(len(p)) > limit {
		return nil, errors.New("remote Open Library response exceeds size limit")
	}
	return p, err
}

func (c *Catalog) waitRemote(ctx context.Context) error {
	for ctx.Err() == nil {
		c.rateMu.Lock()
		now := time.Now()
		wait := c.next.Sub(now)
		if wait <= 0 {
			interval := min(float64(time.Second)/c.opts.RemoteRatePerSec, float64(24*time.Hour))
			c.next = now.Add(time.Duration(interval))
			c.rateMu.Unlock()
			return nil
		}
		c.rateMu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

type call[T any] struct {
	done chan struct{}
	data T
	err  error
}

type flight[T any] struct {
	mu    sync.Mutex
	calls map[string]*call[T]
}

func (f *flight[T]) do(ctx context.Context, key string, fn func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	f.mu.Lock()
	if existing := f.calls[key]; existing != nil {
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case <-existing.done:
			return existing.data, existing.err
		}
	}
	p := &call[T]{done: make(chan struct{})}
	if f.calls == nil {
		f.calls = make(map[string]*call[T])
	}
	f.calls[key] = p
	f.mu.Unlock()
	completed := false
	defer func() {
		if !completed {
			r := recover()
			p.err = fmt.Errorf("singleflight panic: %v", r)
			f.mu.Lock()
			delete(f.calls, key)
			close(p.done)
			f.mu.Unlock()
			panic(r)
		}
		f.mu.Lock()
		delete(f.calls, key)
		close(p.done)
		f.mu.Unlock()
	}()
	p.data, p.err = fn(context.WithoutCancel(ctx))
	completed = true
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	return p.data, p.err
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
