// Package web implements HashBooks's Zero-JS server-rendered HTTP interface
// using only the Go standard library.
package web

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

const (
	baseCSPPrefix         = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; form-action "
	strictZeroJSCSPPrefix = "default-src 'self'; script-src 'none'; style-src 'self'; img-src 'self'; form-action "
	baseCSPSuffix         = "; frame-ancestors 'none'; base-uri 'none'"

	defaultMaxBody     = 1 << 20                // 1 MiB
	maxCoverUploadBody = (2 << 20) + (64 << 10) // 2 MiB cover image + multipart form overhead
	maxImportBody      = 26 << 20               // 26 MiB (25 MiB CSV + multipart overhead)

	totpPendingTTL           = 10 * time.Minute
	maxPendingTOTP           = 2048
	oauth2FAPendingTTL       = 5 * time.Minute
	maxPendingOAuth2FA       = 2048
	stagedLinkTTL            = 2 * time.Minute
	maxStagedLinks           = 2048
	oneTimeTokenTTL          = 5 * time.Minute
	deleteReauthTTL          = 10 * time.Minute
	maxDeleteReauth          = 2048
	coverRefetchCooldown     = 30 * time.Second
	maxCoverRefetchCooldowns = 4096
	freshSessionMaxAge       = 15 * time.Minute
	maxRateLimitEntries      = 8192
)

// Options configures a Web Server instance.
type Options struct {
	InsecureHTTP bool
	BaseURL      string
	Issuer       string
	Now          func() time.Time
	HTTPClient   *http.Client

	Google OAuthConfig
	GitHub OAuthConfig
	Apple  AppleOAuthConfig

	TrustProxy       bool
	DisableLocalAuth bool

	ImportDir       string
	ImportWorkers   int
	ImportQueueSize int

	// DisableRateLimit disables IP token-bucket limiting (useful for benchmarks/tests).
	DisableRateLimit bool
}

// Server serves HashBooks's Zero-JS HTML app, covers, static assets, and optional MCP endpoint.
type Server struct {
	st     *store.Store
	svc    *service.Service
	cat    *catalog.Catalog
	mcpSrv *mcp.Server
	opts   Options
	mux    *http.ServeMux

	pages         map[string]*template.Template
	staticAssets  map[string]*staticAsset
	staticLanding [2]staticPage
	static404     [2]staticPage
	static429     [2]staticPage
	htmlCSP       string
	strictHTMLCSP string

	imports    *importQueue
	shareCards *shareCardCache

	oauthKey  [32]byte
	appleJWKS appleJWKSCache

	oauth2FAMu      sync.Mutex
	oauth2FAPending map[string]pendingOAuth2FA

	stagedLinksMu sync.Mutex
	stagedLinks   map[string]stagedOAuthLink

	totpMu      sync.Mutex
	totpPending map[[32]byte]pendingTOTP

	tokFlashMu sync.Mutex
	tokFlash   map[string]oneTimeToken

	deleteReauthMu sync.Mutex
	deleteReauth   map[string]deleteReauthProof

	deleteInFlightMu sync.Mutex
	deleteInFlight   map[uint32]int

	coverRefetchMu       sync.Mutex
	coverRefetchCooldown map[coverRefetchKey]time.Time

	genLimit       *ipLimiter
	authLimit      *ipLimiter
	shareLimit     *ipLimiter
	shareCardLimit *ipLimiter
}

type staticAsset struct {
	contentType string
	rawETag     string
	gzETag      string
	raw         []byte
	gzipped     []byte
}

type staticPage struct {
	raw       []byte
	gz        []byte
	etagRaw   string
	etagGz    string
	lenRawStr string
	lenGzStr  string
}

func buildStaticPage(t *template.Template, data any) (staticPage, error) {
	var rawBuf bytes.Buffer
	if err := t.ExecuteTemplate(&rawBuf, "base", data); err != nil {
		return staticPage{}, err
	}
	raw := rawBuf.Bytes()
	sum := sha256.Sum256(raw)
	hexSum := fmt.Sprintf("%x", sum[:16])

	var gzBuf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
	if err != nil {
		return staticPage{}, err
	}
	if _, err := gw.Write(raw); err != nil {
		return staticPage{}, err
	}
	if err := gw.Close(); err != nil {
		return staticPage{}, err
	}
	var gz []byte
	var etagGz, lenGzStr string
	if gzBuf.Len() < len(raw) {
		gz = gzBuf.Bytes()
		etagGz = `"` + hexSum + `-gz"`
		lenGzStr = strconv.Itoa(len(gz))
	}
	return staticPage{
		raw:       raw,
		gz:        gz,
		etagRaw:   `"` + hexSum + `"`,
		etagGz:    etagGz,
		lenRawStr: strconv.Itoa(len(raw)),
		lenGzStr:  lenGzStr,
	}, nil
}

func staticContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".webmanifest":
		return "application/manifest+json; charset=utf-8"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

func preloadStaticAssets(sub fs.FS) (map[string]*staticAsset, error) {
	entries, err := fs.ReadDir(sub, ".")
	if err != nil {
		return nil, err
	}
	assets := make(map[string]*staticAsset, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		raw, err := fs.ReadFile(sub, name)
		if err != nil {
			return nil, fmt.Errorf("read static asset %s: %w", name, err)
		}
		sum := sha256.Sum256(raw)
		hexSum := fmt.Sprintf("%x", sum[:16])
		asset := &staticAsset{
			contentType: staticContentType(name),
			rawETag:     `"` + hexSum + `"`,
			raw:         raw,
		}
		ext := strings.ToLower(path.Ext(name))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			var buf bytes.Buffer
			gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			if err != nil {
				return nil, fmt.Errorf("gzip writer for %s: %w", name, err)
			}
			if _, err := gw.Write(raw); err != nil {
				return nil, fmt.Errorf("gzip write %s: %w", name, err)
			}
			if err := gw.Close(); err != nil {
				return nil, fmt.Errorf("gzip close %s: %w", name, err)
			}
			if buf.Len() < len(raw) {
				asset.gzipped = buf.Bytes()
				asset.gzETag = `"` + hexSum + `-gz"`
			}
		}
		assets[name] = asset
	}
	return assets, nil
}

type pendingOAuth2FA struct {
	userID  uint32
	expires time.Time
}

type stagedOAuthLink struct {
	provider       string
	subjectID      string
	email          string
	displayName    string
	emailVerified  bool
	expectedUserID uint32
	expires        time.Time
}

type pendingTOTP struct {
	userID  uint32
	secret  []byte
	uri     string
	base32  string
	expires time.Time
}

type oneTimeToken struct {
	kind    string // "token" or "share"
	userID  uint32
	label   string
	raw     string
	expires time.Time
}

type deleteReauthProof struct {
	userID      uint32
	sessionHash [32]byte
	expires     time.Time
}

type coverRefetchKey struct {
	userID    uint32
	editionID uint32
}

type rateBucket struct {
	key      string
	tokens   float64
	lastSeen time.Time
}

type ipLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	now     func() time.Time
	buckets map[string]*list.Element
	lru     *list.List
}

func newIPLimiter(rate, burst float64, now func() time.Time) *ipLimiter {
	return &ipLimiter{
		rate:    rate,
		burst:   burst,
		now:     now,
		buckets: make(map[string]*list.Element),
		lru:     list.New(),
	}
}

func (l *ipLimiter) allow(ip string) bool {
	if l == nil {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.buckets[ip]; ok {
		b := elem.Value.(*rateBucket)
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
		}
		b.lastSeen = now
		l.lru.MoveToFront(elem)
		if b.tokens < 1 {
			return false
		}
		b.tokens--
		return true
	}
	if len(l.buckets) >= maxRateLimitEntries {
		if back := l.lru.Back(); back != nil {
			oldest := back.Value.(*rateBucket)
			delete(l.buckets, oldest.key)
			l.lru.Remove(back)
		}
	}
	b := &rateBucket{key: ip, tokens: l.burst - 1, lastSeen: now}
	l.buckets[ip] = l.lru.PushFront(b)
	return true
}

func cspOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	origin := scheme + "://" + u.Host
	if strings.ContainsAny(origin, ";'\" \t\r\n") {
		return ""
	}
	return origin
}

func buildCSP(opts Options) string {
	return buildCSPWithPrefix(baseCSPPrefix, opts)
}

func buildCSPWithPrefix(prefix string, opts Options) string {
	origins := []string{"'self'"}
	seen := map[string]bool{"'self'": true}
	addOrigin := func(raw string) {
		if o := cspOrigin(raw); o != "" && !seen[o] {
			seen[o] = true
			origins = append(origins, o)
		}
	}
	if opts.Google.enabled() {
		addOrigin(firstNonEmpty(opts.Google.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth"))
	}
	if opts.GitHub.enabled() {
		addOrigin(firstNonEmpty(opts.GitHub.AuthURL, "https://github.com/login/oauth/authorize"))
	}
	if opts.Apple.enabled() {
		addOrigin(firstNonEmpty(opts.Apple.AuthURL, "https://appleid.apple.com/auth/authorize"))
	}
	return prefix + strings.Join(origins, " ") + baseCSPSuffix
}

// New constructs a Server ready to handle HTTP requests via ServeHTTP.
func New(st *store.Store, svc *service.Service, cat *catalog.Catalog, mcpSrv *mcp.Server, opts Options) (*Server, error) {
	if st == nil || svc == nil || cat == nil {
		return nil, errors.New("store, service, and catalog are required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if strings.TrimSpace(opts.Issuer) == "" {
		opts.Issuer = "HashBooks"
	}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	assets, err := preloadStaticAssets(sub)
	if err != nil {
		return nil, err
	}
	var oauthKey [32]byte
	if _, err := rand.Read(oauthKey[:]); err != nil {
		return nil, err
	}
	s := &Server{
		st:                   st,
		svc:                  svc,
		cat:                  cat,
		mcpSrv:               mcpSrv,
		opts:                 opts,
		mux:                  http.NewServeMux(),
		pages:                make(map[string]*template.Template),
		staticAssets:         assets,
		htmlCSP:              buildCSP(opts),
		strictHTMLCSP:        buildCSPWithPrefix(strictZeroJSCSPPrefix, opts),
		shareCards:           newShareCardCache(),
		oauthKey:             oauthKey,
		oauth2FAPending:      make(map[string]pendingOAuth2FA),
		stagedLinks:          make(map[string]stagedOAuthLink),
		totpPending:          make(map[[32]byte]pendingTOTP),
		tokFlash:             make(map[string]oneTimeToken),
		deleteReauth:         make(map[string]deleteReauthProof),
		deleteInFlight:       make(map[uint32]int),
		coverRefetchCooldown: make(map[coverRefetchKey]time.Time),
	}
	if !opts.DisableRateLimit {
		s.genLimit = newIPLimiter(20, 60, opts.Now)
		s.authLimit = newIPLimiter(2, 10, opts.Now)
		s.shareLimit = newIPLimiter(5, 20, opts.Now)
		s.shareCardLimit = newIPLimiter(1, 5, opts.Now)
	}
	hadExplicitImportDir := opts.ImportDir != ""
	importDir := opts.ImportDir
	if importDir == "" {
		importDir = defaultImportDir()
	}
	iq, err := newImportQueue(st, cat, importDir, opts.ImportWorkers, opts.ImportQueueSize, opts.Now)
	if err != nil {
		return nil, err
	}
	s.imports = iq
	if err := s.parseTemplates(); err != nil {
		iq.close()
		return nil, err
	}
	if err := s.prerenderStaticPages(); err != nil {
		iq.close()
		return nil, err
	}
	s.registerRoutes()
	iq.start()
	if hadExplicitImportDir {
		if err := iq.recoverPendingImports(); err != nil {
			iq.close()
			return nil, err
		}
	}
	return s, nil
}

// Close gracefully stops background import workers and waits for them to exit.
func (s *Server) Close() {
	if s != nil && s.imports != nil {
		s.imports.close()
	}
}

func (s *Server) now() time.Time { return s.opts.Now().UTC() }

func (s *Server) parseTemplates() error {
	funcs := template.FuncMap{
		"join":       strings.Join,
		"formatName": formatLabel,
		"statusName": statusLabel,
		"outcomeStr": outcomeLabel,
		"ratingStr":  ratingLabel,
		"ratingPct": func(r model.Rating) int {
			return int(r) * 5
		},
		"dateStr": func(d model.Date) string {
			return d.String()
		},
		"timeStr": func(ts int64) string {
			if ts == 0 {
				return ""
			}
			return time.Unix(ts, 0).UTC().Format("2006-01-02")
		},
		"yearStr":  formatYear,
		"audioStr": formatAudioDuration,
		"hasTone": func(mask, bit model.ToneMask) bool {
			return mask.Has(bit)
		},
		"toneBit": func(name string) model.ToneMask {
			t, _ := model.ParseTone(name)
			return t
		},
		"toneLabel":            toneDisplayLabel,
		"genreLabel":           genreDisplayLabel,
		"classificationSource": classificationSourceLabel,
		"abridgedLabel":        abridgedLabel,
		"dnfKindLabel":         dnfKindLabel,
		"noteKindLabel":        noteKindLabel,
		"anchorLabel":          anchorLabel,
		"isAnnotation": func(u model.ProgressUnit) bool {
			return u == model.UnitAnnotation
		},
		"hasShelf": func(mask uint64, slot uint8) bool {
			return mask&(uint64(1)<<slot) != 0
		},
		"hasOwned": func(mask, bit model.OwnedFormats) bool {
			return mask&bit != 0
		},
		"toneList": func(m model.ToneMask) []string {
			return m.Names()
		},
		"genreList": func(m model.GenreThemeMask) []string {
			return m.Names()
		},
		"scopeLabel": scopeLabel,
		"add":        func(a, b int) int { return a + b },
		"mul":        func(a, b int) int { return a * b },
		"pct": func(cur, total uint64) int {
			if total == 0 {
				return 0
			}
			return min(100, int(cur*100/total))
		},
		"float1": func(v float64) string {
			return fmt.Sprintf("%.1f", v)
		},
		"float2": func(v float64) string {
			return fmt.Sprintf("%.2f", v)
		},
		"unitName": func(u model.ProgressUnit) string {
			switch u {
			case model.UnitPages:
				return "pages"
			case model.UnitPercent:
				return "%"
			case model.UnitAudioSeconds:
				return "min"
			default:
				return ""
			}
		},
		"unitVal": func(u model.ProgressUnit, v uint32) uint32 {
			if u == model.UnitAudioSeconds {
				return v / 60
			}
			return v
		},
	}

	pageFiles := []string{
		"landing.html",
		"auth.html",
		"book.html",
		"add.html",
		"import.html",
		"import_detail.html",
		"stats.html",
		"journal.html",
		"settings.html",
		"link_complete.html",
		"error.html",
	}
	for _, name := range pageFiles {
		t, err := template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/"+name)
		if err != nil {
			return fmt.Errorf("parse template %s: %w", name, err)
		}
		dedentTemplateSet(t)
		s.pages[name] = t
	}
	shareTmpl, err := template.New("share.html").Funcs(funcs).ParseFS(templateFS, "templates/share.html")
	if err != nil {
		return fmt.Errorf("parse template share.html: %w", err)
	}
	dedentTemplateSet(shareTmpl)
	s.pages["share.html"] = shareTmpl
	return nil
}

func (s *Server) registerRoutes() {
	// Static & PWA
	s.mux.HandleFunc("GET /static/", s.handleStatic)
	s.mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)

	// Covers
	s.mux.HandleFunc("GET /covers/edition/{id}", s.handleEditionCover)
	s.mux.HandleFunc("GET /covers/work/{id}", s.handleWorkCover)
	s.mux.HandleFunc("GET /covers/preview/{id}", s.handleCoverPreview)
	s.mux.HandleFunc("GET /covers/pending/{sha}", s.handlePendingCover)
	s.mux.HandleFunc("GET /covers/{file}", s.handleCoverFile)

	// Auth & Landing
	s.mux.HandleFunc("GET /", s.handleRoot)
	s.mux.HandleFunc("GET /login", s.handleLoginGet)
	s.mux.HandleFunc("POST /login", s.handleLoginPost)
	s.mux.HandleFunc("GET /register", s.handleRegisterGet)
	s.mux.HandleFunc("POST /register", s.handleRegisterPost)
	s.mux.HandleFunc("POST /logout", s.handleLogout)
	s.mux.HandleFunc("POST /auth/totp", s.handleAuthTOTPPost)
	s.mux.HandleFunc("POST /auth/{provider}", s.handleOAuthStart)
	s.mux.HandleFunc("GET /auth/{provider}/callback", s.handleOAuthCallback)
	s.mux.HandleFunc("POST /auth/{provider}/callback", s.handleOAuthCallback)

	// Reading App
	s.mux.HandleFunc("GET /shelf", s.handleShelf)
	s.mux.HandleFunc("POST /shelf/bulk", s.handleShelfBulk)
	s.mux.HandleFunc("POST /shelf/smart", s.handleSmartShelfCreate)
	s.mux.HandleFunc("POST /shelf/smart/{id}/delete", s.handleSmartShelfDelete)
	s.mux.HandleFunc("GET /book/{id}", s.handleBookGet)
	s.mux.HandleFunc("POST /book/{id}/status", s.handleBookStatus)
	s.mux.HandleFunc("POST /book/{id}/progress", s.handleBookProgress)
	s.mux.HandleFunc("POST /book/{id}/reread", s.handleBookReRead)
	s.mux.HandleFunc("POST /book/{id}/finish", s.handleBookFinish)
	s.mux.HandleFunc("POST /book/{id}/dnf", s.handleBookDNF)
	s.mux.HandleFunc("POST /book/{id}/review", s.handleBookReview)
	s.mux.HandleFunc("POST /book/{id}/overrides", s.handleBookOverrides)
	s.mux.HandleFunc("POST /book/{id}/translator", s.handleBookTranslator)
	s.mux.HandleFunc("POST /book/{id}/shelves", s.handleBookShelves)
	s.mux.HandleFunc("POST /book/{id}/edition", s.handleBookEdition)
	s.mux.HandleFunc("POST /book/{id}/edition/new", s.handleBookEditionNew)
	s.mux.HandleFunc("POST /book/{id}/format", s.handleBookFormat)
	s.mux.HandleFunc("POST /book/{id}/cover/refetch", s.handleBookCoverRefetch)
	s.mux.HandleFunc("POST /book/{id}/suggest-fix", s.handleBookSuggestFix)
	s.mux.HandleFunc("POST /book/{id}/submit-cover", s.handleBookSubmitCover)
	s.mux.HandleFunc("POST /book/{id}/submission/{subID}/withdraw", s.handleBookSubmissionWithdraw)
	s.mux.HandleFunc("POST /book/{id}/favorite", s.handleBookFavorite)
	s.mux.HandleFunc("POST /book/{id}/remove", s.handleBookRemove)
	s.mux.HandleFunc("POST /book/{id}/restore", s.handleBookRestore)
	s.mux.HandleFunc("POST /book/{id}/read/{rid}", s.handleBookReadUpdate)
	s.mux.HandleFunc("POST /book/{id}/note", s.handleBookNote)

	// Discovery & Add
	s.mux.HandleFunc("GET /add", s.handleAddGet)
	s.mux.HandleFunc("POST /add", s.handleAddPost)
	s.mux.HandleFunc("POST /add/manual", s.handleAddManual)

	// Imports
	s.mux.HandleFunc("GET /import", s.handleImportGet)
	s.mux.HandleFunc("POST /import", s.handleImportPost)
	s.mux.HandleFunc("GET /import/{jobID}", s.handleImportDetail)
	s.mux.HandleFunc("POST /import/{jobID}/resolve", s.handleImportResolve)
	s.mux.HandleFunc("POST /import/{jobID}/rematch", s.handleImportRematch)

	// Analytics & Reading Journal
	s.mux.HandleFunc("GET /stats", s.handleStats)
	s.mux.HandleFunc("GET /journal", s.handleJournalIndex)
	s.mux.HandleFunc("GET /journal/{year}", s.handleJournalYear)
	s.mux.HandleFunc("GET /journal/{year}/{month}", s.handleJournalMonth)

	// Settings & Export
	s.mux.HandleFunc("GET /settings", s.handleSettingsGet)
	s.mux.HandleFunc("POST /settings/profile", s.handleSettingsProfile)
	s.mux.HandleFunc("POST /settings/preferences", s.handleSettingsPreferences)
	s.mux.HandleFunc("POST /settings/password", s.handleSettingsPassword)
	s.mux.HandleFunc("POST /settings/totp/setup", s.handleTOTPSetup)
	s.mux.HandleFunc("POST /settings/totp/enable", s.handleTOTPEnable)
	s.mux.HandleFunc("POST /settings/totp/disable", s.handleTOTPDisable)
	s.mux.HandleFunc("POST /settings/shelves/create", s.handleShelfCreate)
	s.mux.HandleFunc("POST /settings/shelves/rename", s.handleShelfRename)
	s.mux.HandleFunc("POST /settings/shelves/delete", s.handleShelfDelete)
	s.mux.HandleFunc("POST /settings/tokens/create", s.handleTokenCreate)
	s.mux.HandleFunc("POST /settings/tokens/revoke", s.handleTokenRevoke)
	s.mux.HandleFunc("POST /share", s.handleSharePost)
	s.mux.HandleFunc("POST /settings/delete-account", s.handleSettingsDeleteAccount)
	s.mux.HandleFunc("POST /settings/link/{provider}", s.handleOAuthLinkStart)
	s.mux.HandleFunc("GET /settings/link/complete", s.handleOAuthLinkCompleteGet)
	s.mux.HandleFunc("POST /settings/link/complete", s.handleOAuthLinkCompletePost)
	s.mux.HandleFunc("GET /settings/export.json", s.handleExportJSON)
	s.mux.HandleFunc("GET /settings/export.csv", s.handleExportCSV)
	s.mux.HandleFunc("GET /export/reads.csv", s.handleExportReadsCSV)
	s.mux.HandleFunc("GET /export/notes.csv", s.handleExportNotesCSV)
}

// ServeHTTP applies global security headers, body limits, and rate limiting before routing.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Public share cards (/s, /s/*) are strictly isolated BEFORE cookie inspection,
	// general rate limiting, or mux routing.
	if r.URL.Path == "/s" || strings.HasPrefix(r.URL.Path, "/s/") {
		s.servePublicShare(w, r)
		return
	}

	csp := s.htmlCSP
	if s.isStrictZeroJS(r) {
		csp = s.strictHTMLCSP
	}

	// MCP sets its own strict API CSP and Bearer auth.
	if r.URL.Path == "/mcp" {
		if s.mcpSrv == nil {
			w.Header().Set("Content-Security-Policy", csp)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "same-origin")
			w.Header().Set("Cache-Control", "no-store")
			s.renderError(w, r, http.StatusNotFound, "MCP server is not enabled.")
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		s.mcpSrv.ServeHTTP(w, r)
		return
	}

	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Cache-Control", "no-store")

	if !strings.HasPrefix(r.URL.Path, "/static/") && !strings.HasPrefix(r.URL.Path, "/covers/") {
		if !s.allowRate(r, false) {
			s.serveStatic429(w, r)
			return
		}
	}

	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
		limit := int64(defaultMaxBody)
		if r.URL.Path == "/import" {
			limit = maxImportBody
		} else if strings.HasPrefix(r.URL.Path, "/book/") && strings.HasSuffix(r.URL.Path, "/submit-cover") {
			limit = maxCoverUploadBody
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}

	if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/manifest.webmanifest" {
		s.mux.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.handleRoot(w, r)
		return
	}
	withGzip(w, r, s.mux.ServeHTTP)
}

func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remoteAddr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	remoteAddr = remoteAddr.Unmap()
	if !s.opts.TrustProxy || (!remoteAddr.IsLoopback() && !remoteAddr.IsPrivate()) {
		return host
	}
	if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
		var leftmostValid netip.Addr
		for vi := len(values) - 1; vi >= 0; vi-- {
			parts := strings.Split(values[vi], ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if cand == "" {
					continue
				}
				addr, err := netip.ParseAddr(cand)
				if err != nil {
					continue
				}
				addr = addr.Unmap()
				leftmostValid = addr
				if !addr.IsLoopback() && !addr.IsPrivate() {
					return addr.String()
				}
			}
		}
		if leftmostValid.IsValid() {
			return leftmostValid.String()
		}
	}
	return host
}

func (s *Server) allowRate(r *http.Request, strict bool) bool {
	if s.opts.DisableRateLimit {
		return true
	}
	ip := s.clientIP(r)
	if strict {
		return s.authLimit.allow(ip)
	}
	return s.genLimit.allow(ip)
}

func (s *Server) sessionCookieName() string {
	if s.opts.InsecureHTTP {
		return "sid"
	}
	return "__Host-sid"
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookieName(),
		Value:    token,
		Path:     "/",
		MaxAge:   int((30 * 24 * time.Hour).Seconds()),
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) currentSession(r *http.Request) (model.Session, model.User, bool) {
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil || c.Value == "" {
		return model.Session{}, model.User{}, false
	}
	sess, user, err := s.svc.AuthenticateSession(c.Value)
	if err != nil {
		return model.Session{}, model.User{}, false
	}
	return sess, user, true
}

func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) (model.Session, model.User, bool) {
	sess, user, ok := s.currentSession(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return model.Session{}, model.User{}, false
	}
	return sess, user, true
}

func (s *Server) checkOrigin(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		if s.opts.BaseURL != "" {
			bu, err := url.Parse(strings.TrimSpace(s.opts.BaseURL))
			if err != nil || bu.Scheme == "" || bu.Host == "" {
				return false
			}
			if !strings.EqualFold(scheme, bu.Scheme) || !strings.EqualFold(u.Host, bu.Host) {
				return false
			}
		} else {
			expectedScheme := "https"
			if s.opts.InsecureHTTP {
				expectedScheme = "http"
			}
			if !strings.EqualFold(scheme, expectedScheme) || !strings.EqualFold(u.Host, r.Host) {
				return false
			}
		}
	}
	return true
}

func (s *Server) anonCSRFCookieName() string {
	if s.opts.InsecureHTTP {
		return "csrf"
	}
	return "__Host-csrf"
}

func isValidAnonCSRF(v string) bool {
	if len(v) < 32 || len(v) > 64 {
		return false
	}
	for i := range len(v) {
		c := v[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func (s *Server) ensureAnonCSRF(w http.ResponseWriter, r *http.Request) string {
	name := s.anonCSRFCookieName()
	if c, err := r.Cookie(name); err == nil && isValidAnonCSRF(c.Value) {
		return c.Value
	}
	tok, err := randomURLString(24)
	if err != nil {
		return ""
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    tok,
		Path:     "/",
		MaxAge:   3600,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
	return tok
}

func (s *Server) verifyAnonCSRF(r *http.Request, formToken string) bool {
	if !isValidAnonCSRF(formToken) {
		return false
	}
	c, err := r.Cookie(s.anonCSRFCookieName())
	if err != nil || !isValidAnonCSRF(c.Value) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(formToken)) == 1
}

func (s *Server) requireAnonCSRF(w http.ResponseWriter, r *http.Request) bool {
	if !s.checkOrigin(r) {
		s.renderError(w, r, http.StatusForbidden, "Cross-site request blocked.")
		return false
	}
	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderError(w, r, http.StatusRequestEntityTooLarge, "Request exceeds size limit.")
			return false
		}
		s.renderError(w, r, http.StatusBadRequest, "Invalid form submission.")
		return false
	}
	if !s.verifyAnonCSRF(r, r.FormValue("csrf")) {
		s.renderError(w, r, http.StatusForbidden, "Invalid or missing CSRF token. Reload the page and try again.")
		return false
	}
	return true
}

func (s *Server) requireCSRF(w http.ResponseWriter, r *http.Request, sess model.Session, action string) bool {
	if !s.checkOrigin(r) {
		s.renderError(w, r, http.StatusForbidden, "Cross-site request blocked.")
		return false
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.renderError(w, r, http.StatusRequestEntityTooLarge, "Upload exceeds size limit.")
				return false
			}
			s.renderError(w, r, http.StatusBadRequest, "Invalid multipart form.")
			return false
		}
	} else {
		if err := r.ParseForm(); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				s.renderError(w, r, http.StatusRequestEntityTooLarge, "Request exceeds size limit.")
				return false
			}
			s.renderError(w, r, http.StatusBadRequest, "Invalid form submission.")
			return false
		}
	}
	token := r.FormValue("csrf")
	if token == "" || !service.VerifyCSRF(sess.CSRFSecret, action, token) {
		s.renderError(w, r, http.StatusForbidden, "Invalid or missing CSRF token.")
		return false
	}
	return true
}

func (s *Server) flashCookieName(kind string) string {
	prefix := "__Host-hb_"
	if s.opts.InsecureHTTP {
		prefix = "hb_"
	}
	return prefix + kind
}

func (s *Server) setFlash(w http.ResponseWriter, kind, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.flashCookieName(kind),
		Value:    url.QueryEscape(msg),
		Path:     "/",
		MaxAge:   60,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) (msg, errMsg string) {
	for _, item := range []struct {
		kind string
		dst  *string
	}{{"msg", &msg}, {"err", &errMsg}} {
		name := s.flashCookieName(item.kind)
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			if decoded, err := url.QueryUnescape(c.Value); err == nil {
				*item.dst = decoded
			}
			http.SetCookie(w, &http.Cookie{
				Name:     name,
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: true,
				Secure:   !s.opts.InsecureHTTP,
				SameSite: http.SameSiteLaxMode,
			})
		}
	}
	return msg, errMsg
}

func (s *Server) tokFlashCookieName() string {
	if s.opts.InsecureHTTP {
		return "hb_newtok"
	}
	return "__Host-hb_newtok"
}

func (s *Server) shareFlashCookieName() string {
	if s.opts.InsecureHTTP {
		return "hb_newshare"
	}
	return "__Host-hb_newshare"
}

func (s *Server) storeOneTimeFlash(w http.ResponseWriter, cookieName, kind string, userID uint32, label, raw string) {
	id, err := randomURLString(16)
	if err != nil {
		return
	}
	now := s.now()
	s.tokFlashMu.Lock()
	if u, ok := s.st.GetUser(userID); !ok || u.Erased {
		s.tokFlashMu.Unlock()
		return
	}
	for k, v := range s.tokFlash {
		if now.After(v.expires) {
			delete(s.tokFlash, k)
		}
	}
	s.tokFlash[id] = oneTimeToken{kind: kind, userID: userID, label: label, raw: raw, expires: now.Add(oneTimeTokenTTL)}
	s.tokFlashMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   int(oneTimeTokenTTL.Seconds()),
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) popOneTimeFlash(w http.ResponseWriter, r *http.Request, cookieName, kind string, userID uint32) (label, raw string) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return "", ""
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
	s.tokFlashMu.Lock()
	tok, ok := s.tokFlash[c.Value]
	delete(s.tokFlash, c.Value)
	s.tokFlashMu.Unlock()
	if !ok || tok.kind != kind || tok.userID != userID || s.now().After(tok.expires) {
		return "", ""
	}
	return tok.label, tok.raw
}

func (s *Server) storeOneTimeToken(w http.ResponseWriter, userID uint32, label, raw string) {
	s.storeOneTimeFlash(w, s.tokFlashCookieName(), "token", userID, label, raw)
}

func (s *Server) popOneTimeToken(w http.ResponseWriter, r *http.Request, userID uint32) (label, raw string) {
	return s.popOneTimeFlash(w, r, s.tokFlashCookieName(), "token", userID)
}

func (s *Server) storeOneTimeShareURL(w http.ResponseWriter, userID uint32, label, rawURL string) {
	s.storeOneTimeFlash(w, s.shareFlashCookieName(), "share", userID, label, rawURL)
}

func (s *Server) popOneTimeShareURL(w http.ResponseWriter, r *http.Request, userID uint32) (label, rawURL string) {
	return s.popOneTimeFlash(w, r, s.shareFlashCookieName(), "share", userID)
}

func (s *Server) issueDeleteReauthToken(userID uint32, sessHash [32]byte) string {
	tok, err := randomURLString(24)
	if err != nil {
		return ""
	}
	now := s.now()
	s.deleteReauthMu.Lock()
	defer s.deleteReauthMu.Unlock()
	if u, ok := s.st.GetUser(userID); !ok || u.Erased {
		return ""
	}
	if len(s.deleteReauth) >= maxDeleteReauth {
		for k, v := range s.deleteReauth {
			if now.After(v.expires) {
				delete(s.deleteReauth, k)
			}
		}
		if len(s.deleteReauth) >= maxDeleteReauth {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.deleteReauth {
				if oldestKey == "" || v.expires.Before(oldestExp) {
					oldestKey, oldestExp = k, v.expires
				}
			}
			delete(s.deleteReauth, oldestKey)
		}
	}
	s.deleteReauth[tok] = deleteReauthProof{
		userID:      userID,
		sessionHash: sessHash,
		expires:     now.Add(deleteReauthTTL),
	}
	return tok
}

func (s *Server) consumeDeleteReauthToken(tok string, userID uint32, sessHash [32]byte) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	now := s.now()
	s.deleteReauthMu.Lock()
	proof, ok := s.deleteReauth[tok]
	if ok && (proof.userID == userID || now.After(proof.expires)) {
		delete(s.deleteReauth, tok)
	}
	s.deleteReauthMu.Unlock()
	if !ok || now.After(proof.expires) {
		return false
	}
	return proof.userID == userID && subtle.ConstantTimeCompare(proof.sessionHash[:], sessHash[:]) == 1
}

func (s *Server) beginDeleteAccount(userID uint32) {
	s.deleteInFlightMu.Lock()
	s.deleteInFlight[userID]++
	s.deleteInFlightMu.Unlock()
}

func (s *Server) endDeleteAccount(userID uint32, unblockIfSole bool) {
	s.deleteInFlightMu.Lock()
	defer s.deleteInFlightMu.Unlock()
	remaining := s.deleteInFlight[userID] - 1
	if remaining <= 0 {
		delete(s.deleteInFlight, userID)
		remaining = 0
	} else {
		s.deleteInFlight[userID] = remaining
	}
	if unblockIfSole && remaining == 0 {
		if u, ok := s.st.GetUser(userID); ok && !u.Erased {
			s.imports.UnblockUser(userID)
		}
	}
}

// purgeUserTransientState removes all in-memory transient auth/flash/share-card
// entries belonging to userID (called on account erasure).
func (s *Server) purgeUserTransientState(userID uint32) {
	if userID == 0 {
		return
	}
	s.totpMu.Lock()
	for k, v := range s.totpPending {
		if v.userID == userID {
			delete(s.totpPending, k)
		}
	}
	s.totpMu.Unlock()

	s.oauth2FAMu.Lock()
	for k, v := range s.oauth2FAPending {
		if v.userID == userID {
			delete(s.oauth2FAPending, k)
		}
	}
	s.oauth2FAMu.Unlock()

	s.stagedLinksMu.Lock()
	for k, v := range s.stagedLinks {
		if v.expectedUserID == userID {
			delete(s.stagedLinks, k)
		}
	}
	s.stagedLinksMu.Unlock()

	s.tokFlashMu.Lock()
	for k, v := range s.tokFlash {
		if v.userID == userID {
			delete(s.tokFlash, k)
		}
	}
	s.tokFlashMu.Unlock()

	s.deleteReauthMu.Lock()
	for k, v := range s.deleteReauth {
		if v.userID == userID {
			delete(s.deleteReauth, k)
		}
	}
	s.deleteReauthMu.Unlock()

	s.shareCards.purgeUser(userID)
}

func (s *Server) noJSCookieName() string {
	if s.opts.InsecureHTTP {
		return "hb_nojs"
	}
	return "__Host-hb_nojs"
}

func (s *Server) isStrictZeroJS(r *http.Request) bool {
	if len(r.Header["Cookie"]) == 0 {
		return false
	}
	c, err := r.Cookie(s.noJSCookieName())
	return err == nil && c.Value == "1"
}

func (s *Server) strictVariantIdx(r *http.Request) int {
	if s.isStrictZeroJS(r) {
		return 1
	}
	return 0
}

func (s *Server) hasCookie(r *http.Request, name string) bool {
	if len(r.Header["Cookie"]) == 0 {
		return false
	}
	c, err := r.Cookie(name)
	return err == nil && c.Value != ""
}

func (s *Server) hasSessionCookie(r *http.Request) bool {
	return s.hasCookie(r, s.sessionCookieName())
}

func (s *Server) hasFlashCookie(r *http.Request) bool {
	if len(r.Header["Cookie"]) == 0 {
		return false
	}
	return s.hasCookie(r, s.flashCookieName("msg")) || s.hasCookie(r, s.flashCookieName("err"))
}

type errorPageData struct {
	pageBase
	Status  int
	Heading string
	Message string
}

func (s *Server) prerenderStaticPages() error {
	landingTmpl, ok := s.pages["landing.html"]
	if !ok {
		return errors.New("missing landing.html template")
	}
	errTmpl, ok := s.pages["error.html"]
	if !ok {
		return errors.New("missing error.html template")
	}
	for i := range 2 {
		strict := i == 1
		lp, err := buildStaticPage(landingTmpl, struct{ pageBase }{
			pageBase: pageBase{
				Title:            "HashBooks — Quiet Reading Tracker",
				StrictZeroJS:     strict,
				DisableLocalAuth: s.opts.DisableLocalAuth,
			},
		})
		if err != nil {
			return fmt.Errorf("prerender landing (strict=%v): %w", strict, err)
		}
		s.staticLanding[i] = lp

		p404, err := buildStaticPage(errTmpl, errorPageData{
			pageBase: pageBase{
				Title:            "404 — HashBooks",
				StrictZeroJS:     strict,
				DisableLocalAuth: s.opts.DisableLocalAuth,
			},
			Status:  http.StatusNotFound,
			Heading: http.StatusText(http.StatusNotFound),
			Message: "We could not find that page.",
		})
		if err != nil {
			return fmt.Errorf("prerender 404 (strict=%v): %w", strict, err)
		}
		s.static404[i] = p404

		p429, err := buildStaticPage(errTmpl, errorPageData{
			pageBase: pageBase{
				Title:            "429 — HashBooks",
				StrictZeroJS:     strict,
				DisableLocalAuth: s.opts.DisableLocalAuth,
			},
			Status:  http.StatusTooManyRequests,
			Heading: http.StatusText(http.StatusTooManyRequests),
			Message: "Too many requests. Please slow down.",
		})
		if err != nil {
			return fmt.Errorf("prerender 429 (strict=%v): %w", strict, err)
		}
		s.static429[i] = p429
	}
	return nil
}

func addVaryToken(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for part := range strings.SplitSeq(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

func setStaticVaryHeaders(h http.Header) {
	if len(h["Vary"]) == 0 {
		h.Set("Vary", "Cookie, Accept-Encoding")
		return
	}
	addVaryToken(h, "Cookie")
	addVaryToken(h, "Accept-Encoding")
}

func (s *Server) serveStaticLanding(w http.ResponseWriter, r *http.Request) {
	p := &s.staticLanding[s.strictVariantIdx(r)]
	useGzip := r.Method != http.MethodHead && len(p.gz) > 0 && len(r.Header["Accept-Encoding"]) > 0 && acceptsGzip(r)
	etag := p.etagRaw
	body := p.raw
	lenStr := p.lenRawStr
	if useGzip {
		etag = p.etagGz
		body = p.gz
		lenStr = p.lenGzStr
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=0, must-revalidate")
	setStaticVaryHeaders(h)
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if useGzip {
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", lenStr)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) serveStaticError(w http.ResponseWriter, r *http.Request, status int, p *staticPage) {
	useGzip := r.Method != http.MethodHead && len(p.gz) > 0 && len(r.Header["Accept-Encoding"]) > 0 && acceptsGzip(r)
	body := p.raw
	lenStr := p.lenRawStr
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	setStaticVaryHeaders(h)
	if useGzip {
		body = p.gz
		lenStr = p.lenGzStr
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", lenStr)
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) serveStatic404(w http.ResponseWriter, r *http.Request) {
	s.serveStaticError(w, r, http.StatusNotFound, &s.static404[s.strictVariantIdx(r)])
}

func (s *Server) serveStatic429(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "1")
	s.serveStaticError(w, r, http.StatusTooManyRequests, &s.static429[s.strictVariantIdx(r)])
}

type pageBase struct {
	Title            string
	Nav              string
	User             *model.User
	CSRF             map[string]string
	FlashMsg         string
	FlashErr         string
	BodyClass        string
	StrictZeroJS     bool
	DisableLocalAuth bool
	RefreshSec       int
}

func (s *Server) baseData(w http.ResponseWriter, r *http.Request, title, nav string, user *model.User, sess *model.Session, actions ...string) pageBase {
	msg, errMsg := s.popFlash(w, r)
	var csrf map[string]string
	if sess != nil && len(actions) > 0 {
		csrf = make(map[string]string, len(actions))
		for _, a := range actions {
			csrf[a] = service.SignCSRF(sess.CSRFSecret, a)
		}
	}
	return pageBase{
		Title:            title,
		Nav:              nav,
		User:             user,
		CSRF:             csrf,
		FlashMsg:         msg,
		FlashErr:         errMsg,
		StrictZeroJS:     s.isStrictZeroJS(r),
		DisableLocalAuth: s.opts.DisableLocalAuth,
	}
}

const (
	defaultRenderBufCap = 32 << 10
	maxPooledRenderBuf  = 256 << 10
)

var renderBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, defaultRenderBufCap))
	},
}

func getRenderBuf() *bytes.Buffer {
	buf := renderBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putRenderBuf(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledRenderBuf {
		return
	}
	buf.Reset()
	renderBufPool.Put(buf)
}

func (s *Server) render(w http.ResponseWriter, tmplName string, status int, data any) {
	t, ok := s.pages[tmplName]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	buf := getRenderBuf()
	defer putRenderBuf(buf)
	if err := t.ExecuteTemplate(buf, "base", data); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, message string) {
	if status == http.StatusNotFound && !s.hasSessionCookie(r) && !s.hasFlashCookie(r) {
		if message == "" || message == "We could not find that page." {
			s.serveStatic404(w, r)
			return
		}
	}
	if status == http.StatusTooManyRequests && !s.hasSessionCookie(r) && !s.hasFlashCookie(r) {
		if message == "" || message == "Too many requests. Please slow down." {
			s.serveStatic429(w, r)
			return
		}
	}
	var userPtr *model.User
	var sessPtr *model.Session
	var actions []string
	if sess, user, ok := s.currentSession(r); ok {
		userPtr = &user
		sessPtr = &sess
		actions = []string{"logout"}
	} else if !s.hasFlashCookie(r) {
		if status == http.StatusNotFound && (message == "" || message == "We could not find that page.") {
			s.serveStatic404(w, r)
			return
		}
		if status == http.StatusTooManyRequests && (message == "" || message == "Too many requests. Please slow down.") {
			s.serveStatic429(w, r)
			return
		}
	}
	data := errorPageData{
		pageBase: s.baseData(w, r, fmt.Sprintf("%d — HashBooks", status), "", userPtr, sessPtr, actions...),
		Status:   status,
		Heading:  http.StatusText(status),
		Message:  message,
	}
	s.render(w, "error.html", status, data)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
