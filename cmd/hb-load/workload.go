package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"hashbooks/internal/service"
)

// Logical route names kept low-cardinality so per-route histograms and
// results.jsonl maps remain bounded regardless of catalog size or user count.
const (
	routeRoot              = "GET /"
	routeStaticCSS         = "GET /static/app.css"
	routeStaticJS          = "GET /static/app.js"
	routeStaticIcon        = "GET /static/icon.svg"
	routeNotFoundScan      = "GET /nonexistent-404-scan"
	routeShelf             = "GET /shelf"
	routeShelfLive         = "GET /shelf (live)"
	routeBookDetail        = "GET /book/{id}"
	routeAddSearchL1       = "GET /add (L1)"
	routeAddSearchL1Live   = "GET /add (L1 live)"
	routeAddSearchL2       = "GET /add (L2)"
	routeAddSearchL2Live   = "GET /add (L2 live)"
	routeAddSearchISBN     = "GET /add (ISBN)"
	routeAddSearchISBNLive = "GET /add (ISBN live)"
	routeStats             = "GET /stats"
	routeSettings          = "GET /settings"
	routeExportJSON        = "GET /settings/export.json"
	routeExportCSV         = "GET /settings/export.csv"
	routeCoverHit          = "GET /covers/{sha}.jpg"
	routeCoverFallback     = "GET /covers/edition/{id}?local=1"
	routeCoverMiss         = "GET /covers/{sha}.jpg (404 miss)"
	routeWriteProgress     = "POST /book/{id}/progress"
	routeWriteStatus       = "POST /book/{id}/status"
	routeWriteAddL1        = "POST /add (L1)"
	routeWriteAddL2        = "POST /add (L2)"
	routeWriteFinish       = "POST /book/{id}/finish"
	routeWriteReview       = "POST /book/{id}/review"
	routeWriteBookShelves  = "POST /book/{id}/shelves"
	routeWriteCreateShelf  = "POST /settings/shelves/create"
	routeWriteSmartShelf   = "POST /shelf/smart"
	routeLogin             = "POST /login"
	routeLoginCSRFFetch    = "GET /settings (logout csrf)"
	routeLogout            = "POST /logout"
	routeMCPRead           = "POST /mcp (read)"
	routeMCPWrite          = "POST /mcp (write)"
	routeImport            = "POST /import"

	defaultImportRows       = 200
	defaultImportCooldown   = 30 * time.Second
	defaultL2PromotionPct   = 30
	defaultStatsYear        = 2026
	anonCSRFTokenLen        = 32
	nonexistentCoverHexKey  = "000000000000000000000000000000000000000000000000000000000000dead"
	nonexistentCoverPath    = "/covers/" + nonexistentCoverHexKey + ".jpg"
	urlSafeAlphabet         = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	goodreadsCSVHeader      = "Book Id,Title,Author,ISBN,ISBN13,My Rating,Date Read,Exclusive Shelf\n"
	storygraphCSVHeader     = "Title,Authors,ISBN/UID,Read Status,Dates Read,Star Rating\n"
	logoutFormActionMarker  = `action="/logout"`
	csrfHiddenInputMarker   = `name="csrf" value="`
	maxLogoutCSRFFormSearch = 512
	maxReserveCandidates    = 64
	maxMCPReadBodyBytes     = 512 << 10
	defaultProgressNote     = "load-test"
	defaultReviewText       = "Solid read with crisp pacing and memorable characters."
	upperHexDigits          = "0123456789ABCDEF"

	// Paired login -> GET /settings (CSRF scrape) -> POST /logout state machine
	// stored in vu.Vars.CustomUint64 so every started login completes logout
	// within the same session.
	authFlowIdle          uint64 = 0
	authFlowNeedCSRF      uint64 = 1
	authFlowReadyToLogout uint64 = 2
)

var (
	shelfFilterTokens = [...]string{
		"the", "of", "and", "in", "a", "to", "war", "love", "life", "time",
		"dark", "star", "moon", "city", "house", "road", "king", "girl", "man", "sea",
	}
	defaultL1FallbackQueries = [...]string{
		"the great gatsby", "pride and prejudice", "dune", "foundation",
		"moby dick", "dracula", "frankenstein", "jane eyre",
	}
	// Exact status values accepted by internal/web/handlers.go parseStatus().
	writeStatuses = [...]string{"reading", "tbr", "finished"}
	// Strictly in-place status toggles (no ReadThrough creation in service.UpdateStatus).
	soakStatuses = [...]string{"tbr", "paused"}
	writeUnits   = [...]string{"pages", "percent", "audio_minutes"}
	// Exact unit names accepted by internal/mcp/tools.go log_progress.
	mcpUnits      = [...]string{"pages", "percent", "audio_seconds"}
	writeRatings  = [...]string{"3.0", "3.5", "4.0", "4.5", "5.0"}
	ownedFormats  = [...]string{"print", "ebook"}
	smartSorts    = [...]string{"title_asc", "rating_desc", "added_desc"}
	smartStatuses = [...]string{"reading", "tbr", "finished"}
	csvShelves    = [...]string{"read", "currently-reading", "to-read"}
)

// WorkloadConfig configures NewWorkload.
type WorkloadConfig struct {
	// Corpus supplies seeded user credentials, CSRF secrets, MCP tokens,
	// L1/L2 search queries, ISBNs, popular works, and cover keys. Required for
	// all authenticated profiles; optional for "anon".
	Corpus *Corpus

	// CoversEnabled overlays GET /covers/{sha256}.jpg requests into profiles
	// that support cover traffic ("mixed", "ro", "rw", "soak"). When enabled
	// without CoverMultiplier or CoverWeight, defaults to 1.0x app/HTML weight
	// (matching load-test-plan §1.4).
	CoversEnabled bool

	// CoverMultiplier sets the cover request ratio relative to app requests
	// (e.g. 1.0 matches the ~1.0x HTML RPS multiplier in load-test-plan §1.4).
	// Takes precedence over CoversEnabled's default weight.
	CoverMultiplier float64

	// CoverWeight explicitly overrides the cover category weight when > 0.
	CoverWeight int

	// ImportRows sets the row count per generated CSV upload (default 200;
	// pass 2000 for large import bursts).
	ImportRows int

	// ImportCooldown enforces minimum per-user spacing between POST /import
	// requests (best-effort atomic timestamp check, default 30s).
	ImportCooldown time.Duration

	// SameUserWorkID optionally forces writes to target a single WorkID for
	// same-stripe / same-book adversarial contention micro-scenarios.
	SameUserWorkID uint32

	// L2PromotionShare is the percentage (0..100) of POST /add requests that
	// submit an L2-only ISBN from Corpus.L2ISBNs when populated (default 30).
	L2PromotionShare int

	// LoginIPPoolSize caps the rotating RFC 2544 IP pool used by the dedicated
	// "login" profile (defaults to RFC2544UsableCount). Note: login churn in
	// "mixed" and "soak" uses vu.IP from http_driver, so spread those runs
	// across >= rate/2 distinct IPs to avoid authLimit (2/s burst 10 per IP).
	LoginIPPoolSize uint32

	// Date overrides the YYYY-MM-DD date sent in status/finish forms (defaults
	// to the current UTC date captured at construction time).
	Date string

	// Year overrides the stats year query parameter (defaults to 2026).
	Year int
}

type workloadCategory uint8

const (
	catShelf workloadCategory = iota
	catBook
	catAddSearch
	catStats
	catSettings
	catWrite
	catAuth
	catMCP
	catImport
	catCover
	catAnonRoot
	catAnonCSS
	catAnonJS
	catAnonIcon
	catAnon404
)

type weightedCategory struct {
	cat workloadCategory
	cum int
}

type workloadProfile struct {
	name             string
	table            []weightedCategory
	totalWeight      int
	boundedWrites    bool // soak: avoid unbounded manual/smart shelf creation
	pairAuthLogout   bool // mixed/soak: cycle login -> GET /settings (csrf) -> logout
	rotateLoginIP    bool // login: rotate RFC 2544 IP per request via loginIPSeq
	requiresCorpus   bool
	requiresAuthPool bool
	requiresMCPPool  bool
}

// WorkloadImpl implements Workload using stdlib + hashbooks/internal/service
// only, reusing vu.Scratch and vu.RespScratch on hot paths.
type WorkloadImpl struct {
	profile          workloadProfile
	corpus           *Corpus
	sessionCookie    string
	anonCSRFCookie   string
	dateStr          string
	yearStr          string
	sameUserWorkID   uint32
	l2PromotionPct   int
	loginIPPoolSize  uint32
	importCooldownNS int64

	// Prebuilt CSV payloads (built once at construction; zero hot-loop gen).
	goodreadsCSV  []byte
	storygraphCSV []byte

	// Precomputed non-zero EditionIDs from Corpus.PopularWorks for SVG/local
	// cover fallback requests (GET /covers/edition/{id}?local=1).
	coverEditionIDs []uint32

	// Lock-free atomic state.
	mcpSeq         atomic.Uint64
	shelfSeq       atomic.Uint64
	loginIPSeq     atomic.Uint64
	importCooldown []atomic.Int64 // indexed by Corpus user index; unix nanos
}

// NewWorkload constructs a code-accurate HashBooks Workload for the named
// profile:
//   - "mixed" (default): §1.4 authenticated session mix (34/18/16/6/2/12/2/4/1 + optional covers)
//   - "ro" / "readonly": read-only mix for S3 clean-eviction thrash
//   - "rw" / "evict-rw": 80% reads / 20% writes for S3 dirty-eviction thrash
//   - "writes": 100% authenticated WAL writes
//   - "soak": steady-state mix (paired login/logout, bounded updates, no unbounded shelf growth)
//   - "anon": anonymous edge surge (GET /, /static/*, 404 scan)
//   - "login": 100% PBKDF2 POST /login burst across distinct RFC 2544 IPs
//   - "mcp": 100% POST /mcp JSON-RPC burst using Corpus.MCPIndices
//   - "import": 100% POST /import Goodreads/StoryGraph CSV bursts
func NewWorkload(name string, cfg WorkloadConfig) (Workload, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if norm == "" {
		norm = "mixed"
	}

	prof, err := buildProfile(norm, cfg)
	if err != nil {
		return nil, err
	}

	if prof.requiresCorpus && cfg.Corpus == nil {
		return nil, fmt.Errorf("workload %q requires a non-nil Corpus", norm)
	}
	if prof.requiresCorpus && len(cfg.Corpus.Users) == 0 {
		return nil, fmt.Errorf("workload %q requires a Corpus with at least 1 user", norm)
	}
	if prof.requiresAuthPool && len(cfg.Corpus.AuthIndices) == 0 {
		return nil, fmt.Errorf("workload %q requires a Corpus with password-enabled users (AuthIndices)", norm)
	}
	if prof.requiresMCPPool && len(cfg.Corpus.MCPIndices) == 0 {
		return nil, fmt.Errorf("workload %q requires a Corpus with MCP tokens (MCPIndices)", norm)
	}

	importRows := cfg.ImportRows
	if importRows <= 0 {
		importRows = defaultImportRows
	}
	cooldown := cfg.ImportCooldown
	if cooldown <= 0 {
		cooldown = defaultImportCooldown
	}
	l2Pct := cfg.L2PromotionShare
	if l2Pct <= 0 {
		l2Pct = defaultL2PromotionPct
	} else if l2Pct > 100 {
		l2Pct = 100
	}
	loginPool := cfg.LoginIPPoolSize
	if loginPool == 0 || loginPool > RFC2544UsableCount {
		loginPool = RFC2544UsableCount
	}
	dateStr := strings.TrimSpace(cfg.Date)
	if dateStr == "" {
		dateStr = time.Now().UTC().Format("2006-01-02")
	}
	year := cfg.Year
	if year <= 0 {
		year = defaultStatsYear
	}

	w := &WorkloadImpl{
		profile:          prof,
		corpus:           cfg.Corpus,
		sessionCookie:    "sid",
		anonCSRFCookie:   "csrf",
		dateStr:          dateStr,
		yearStr:          strconv.Itoa(year),
		sameUserWorkID:   cfg.SameUserWorkID,
		l2PromotionPct:   l2Pct,
		loginIPPoolSize:  loginPool,
		importCooldownNS: cooldown.Nanoseconds(),
	}
	if cfg.Corpus != nil {
		w.sessionCookie = cfg.Corpus.SessionCookieName()
		if cfg.Corpus.Meta.CookieSecure {
			w.anonCSRFCookie = "__Host-csrf"
		}
		w.importCooldown = make([]atomic.Int64, len(cfg.Corpus.Users))
		for _, cw := range cfg.Corpus.PopularWorks {
			if cw.EditionID != 0 {
				w.coverEditionIDs = append(w.coverEditionIDs, cw.EditionID)
			}
		}
	}

	// Pre-build Goodreads and StoryGraph CSV payloads once if this profile can
	// emit POST /import.
	for _, e := range prof.table {
		if e.cat == catImport {
			var l2ISBNs []string
			if cfg.Corpus != nil {
				l2ISBNs = cfg.Corpus.L2ISBNs
			}
			w.goodreadsCSV = buildGoodreadsCSV(importRows, l2ISBNs)
			w.storygraphCSV = buildStoryGraphCSV(importRows, l2ISBNs)
			break
		}
	}

	return w, nil
}

func buildProfile(name string, cfg WorkloadConfig) (workloadProfile, error) {
	var raw []struct {
		cat    workloadCategory
		weight int
	}
	add := func(cat workloadCategory, weight int) {
		if weight > 0 {
			raw = append(raw, struct {
				cat    workloadCategory
				weight int
			}{cat, weight})
		}
	}
	coverWeightFor := func(appTotal int) int {
		if cfg.CoverWeight > 0 {
			return cfg.CoverWeight
		}
		if cfg.CoverMultiplier > 0 {
			return max(int(math.Round(float64(appTotal)*cfg.CoverMultiplier)), 1)
		}
		if cfg.CoversEnabled {
			// Match load-test-plan §1.4 (~1.0x HTML RPS multiplier).
			return max(appTotal, 1)
		}
		return 0
	}

	var p workloadProfile
	p.name = name

	switch name {
	case "mixed":
		// docs/load-test-plan.md §1.4 authenticated session shares (sum = 95).
		add(catShelf, 34)
		add(catBook, 18)
		add(catAddSearch, 16)
		add(catStats, 6)
		add(catSettings, 2)
		add(catWrite, 12)
		add(catAuth, 2)
		add(catMCP, 4)
		add(catImport, 1)
		add(catCover, coverWeightFor(95))
		p.pairAuthLogout = true
		p.requiresCorpus = true

	case "ro", "readonly":
		// Read-only mix for S3 clean-eviction thrash.
		add(catShelf, 43)
		add(catBook, 23)
		add(catAddSearch, 21)
		add(catStats, 8)
		add(catSettings, 5)
		add(catCover, coverWeightFor(100))
		p.requiresCorpus = true

	case "rw", "evict-rw":
		// 80% reads / 20% writes for S3 dirty-eviction thrash.
		add(catShelf, 34)
		add(catBook, 18)
		add(catAddSearch, 16)
		add(catStats, 8)
		add(catSettings, 4)
		add(catWrite, 20)
		add(catCover, coverWeightFor(100))
		p.requiresCorpus = true

	case "writes":
		// 100% authenticated WAL writes for S2 HTTP write ceiling & same-stripe tests.
		add(catWrite, 100)
		p.requiresCorpus = true

	case "soak":
		// Steady-state mix for S6: paired login/logout, bounded updates,
		// paired shelf/book reads, zero unbounded shelf/smart-shelf growth.
		add(catShelf, 35)
		add(catBook, 18)
		add(catAddSearch, 15)
		add(catStats, 6)
		add(catSettings, 2)
		add(catWrite, 12)
		add(catAuth, 4)
		add(catMCP, 4)
		add(catCover, coverWeightFor(96))
		p.boundedWrites = true
		p.pairAuthLogout = true
		p.requiresCorpus = true

	case "anon":
		// Anonymous edge surge: GET /, /static/*, and 404 scan.
		add(catAnonRoot, 50)
		add(catAnonCSS, 20)
		add(catAnonJS, 10)
		add(catAnonIcon, 5)
		add(catAnon404, 15)
		p.requiresCorpus = false

	case "login":
		// Dedicated PBKDF2 POST /login CPU saturation burst across distinct IPs.
		add(catAuth, 100)
		p.rotateLoginIP = true
		p.requiresCorpus = true
		p.requiresAuthPool = true

	case "mcp":
		// 100% POST /mcp JSON-RPC burst using Corpus.MCPIndices.
		add(catMCP, 100)
		p.requiresCorpus = true
		p.requiresMCPPool = true

	case "import":
		// 100% POST /import Goodreads/StoryGraph CSV bursts.
		add(catImport, 100)
		p.requiresCorpus = true

	default:
		return workloadProfile{}, fmt.Errorf("unknown workload profile %q (expected mixed, ro, rw, writes, soak, anon, login, mcp, or import)", name)
	}

	cum := 0
	table := make([]weightedCategory, 0, len(raw))
	for _, item := range raw {
		cum += item.weight
		table = append(table, weightedCategory{cat: item.cat, cum: cum})
	}
	p.table = table
	p.totalWeight = cum
	return p, nil
}

// NextRequest implements Workload.
func (w *WorkloadImpl) NextRequest(vu *VUState, baseURL string, spec *RequestSpec) error {
	// Drive any in-progress paired login -> GET /settings -> POST /logout flow
	// to completion before returning to random category selection.
	if w.profile.pairAuthLogout && (vu.Vars.CustomUint64 == authFlowNeedCSRF || vu.Vars.CustomUint64 == authFlowReadyToLogout) {
		return w.buildAuth(vu, vu.UserIdx, baseURL, spec)
	}

	cat := w.pickCategory(vu.RNG)

	switch cat {
	case catAnonRoot:
		spec.Route = routeRoot
		spec.Method = http.MethodGet
		spec.Path = "/"
		spec.ExpectStatus = http.StatusOK
		return nil
	case catAnonCSS:
		spec.Route = routeStaticCSS
		spec.Method = http.MethodGet
		spec.Path = "/static/app.css"
		spec.ExpectStatus = http.StatusOK
		return nil
	case catAnonJS:
		spec.Route = routeStaticJS
		spec.Method = http.MethodGet
		spec.Path = "/static/app.js"
		spec.ExpectStatus = http.StatusOK
		return nil
	case catAnonIcon:
		spec.Route = routeStaticIcon
		spec.Method = http.MethodGet
		spec.Path = "/static/icon.svg"
		spec.ExpectStatus = http.StatusOK
		return nil
	case catAnon404:
		spec.Route = routeNotFoundScan
		spec.Method = http.MethodGet
		spec.Path = "/nonexistent-404-scan"
		spec.ExpectStatus = http.StatusNotFound
		return nil
	}

	userIdx := w.resolveUserIdx(vu)
	if userIdx < 0 {
		return ErrSkipRequest
	}

	switch cat {
	case catShelf:
		w.buildShelf(vu, userIdx, spec)
	case catBook:
		w.buildBookDetail(vu, userIdx, spec)
	case catAddSearch:
		w.buildAddSearch(vu, userIdx, spec)
	case catStats:
		w.buildStats(vu, userIdx, spec)
	case catSettings:
		w.buildSettingsOrExport(vu, userIdx, spec)
	case catWrite:
		return w.buildWrite(vu, userIdx, baseURL, spec)
	case catAuth:
		return w.buildAuth(vu, userIdx, baseURL, spec)
	case catMCP:
		return w.buildMCP(vu, userIdx, spec)
	case catImport:
		return w.buildImport(vu, userIdx, baseURL, spec)
	case catCover:
		w.buildCover(vu, userIdx, spec)
	default:
		return errors.New("workload: unhandled category")
	}
	return nil
}

// OnResponse implements Workload. For paired login/logout sessions it advances
// the per-session auth state machine, extracting the newly issued session cookie
// from POST /login and scraping the logout CSRF token from GET /settings so the
// corpus's permanent seeded session is never destroyed.
func (w *WorkloadImpl) OnResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) {
	if !w.profile.pairAuthLogout {
		return
	}
	switch spec.Route {
	case routeLogin:
		if status == http.StatusSeeOther {
			if tok := extractCookieValue(header, w.sessionCookie); tok != "" {
				vu.Vars.TempCookie = tok
				vu.Vars.CSRFToken = ""
				vu.Vars.CustomUint64 = authFlowNeedCSRF
				return
			}
		}
		vu.Vars.TempCookie = ""
		vu.Vars.CSRFToken = ""
		vu.Vars.CustomUint64 = authFlowIdle
	case routeLoginCSRFFetch:
		if status == http.StatusOK && len(body) > 0 {
			if tok := extractLogoutCSRF(body); tok != "" {
				vu.Vars.CSRFToken = tok
				vu.Vars.CustomUint64 = authFlowReadyToLogout
				return
			}
		}
		// Unable to scrape token; drop temp state so auth flow does not spin.
		vu.Vars.TempCookie = ""
		vu.Vars.CSRFToken = ""
		vu.Vars.CustomUint64 = authFlowIdle
	case routeLogout:
		vu.Vars.TempCookie = ""
		vu.Vars.CSRFToken = ""
		vu.Vars.CustomUint64 = authFlowIdle
	}
}

type mcpJSONRPCEnvelope struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result *struct {
		IsError bool `json:"isError"`
	} `json:"result"`
}

// ValidateResponse implements ResponseValidator to catch application-level
// failures inside HTTP 200/303 responses (JSON-RPC errors, isError tool
// results, flash error cookies hb_err/__Host-hb_err, failed login redirects,
// and unexpected cover Content-Types).
func (w *WorkloadImpl) ValidateResponse(_ *VUState, spec *RequestSpec, status int, header http.Header, body []byte) error {
	switch spec.Route {
	case routeMCPRead, routeMCPWrite:
		if status != http.StatusOK {
			return nil
		}
		var env mcpJSONRPCEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			return fmt.Errorf("%s invalid JSON-RPC body: %w", spec.Route, err)
		}
		if env.Error != nil {
			return fmt.Errorf("%s JSON-RPC error %d: %s", spec.Route, env.Error.Code, env.Error.Message)
		}
		if env.Result != nil && env.Result.IsError {
			return fmt.Errorf("%s tool returned isError=true", spec.Route)
		}
		return nil

	case routeCoverHit, routeCoverFallback:
		if status != http.StatusOK {
			return nil
		}
		if ct := strings.ToLower(strings.TrimSpace(header.Get("Content-Type"))); ct != "" && !strings.HasPrefix(ct, "image/") {
			return fmt.Errorf("%s unexpected Content-Type %q", spec.Route, ct)
		}
		return nil

	case routeLogin:
		if errMsg := extractFlashError(header); errMsg != "" {
			return fmt.Errorf("%s flash error: %s", spec.Route, errMsg)
		}
		if status != http.StatusSeeOther {
			return nil
		}
		locPath := redirectLocationPath(header.Get("Location"))
		if locPath != "/shelf" {
			return fmt.Errorf("%s unexpected redirect Location %q (want /shelf)", spec.Route, header.Get("Location"))
		}
		if extractCookieValue(header, w.sessionCookie) == "" {
			return fmt.Errorf("%s missing %s session cookie", spec.Route, w.sessionCookie)
		}
		return nil

	case routeLogout,
		routeWriteProgress, routeWriteStatus, routeWriteAddL1, routeWriteAddL2,
		routeWriteFinish, routeWriteReview, routeWriteBookShelves,
		routeWriteCreateShelf, routeWriteSmartShelf, routeImport:
		if errMsg := extractFlashError(header); errMsg != "" {
			return fmt.Errorf("%s flash error: %s", spec.Route, errMsg)
		}
		return nil
	}
	return nil
}

func (w *WorkloadImpl) pickCategory(rng *rand.Rand) workloadCategory {
	if len(w.profile.table) == 1 {
		return w.profile.table[0].cat
	}
	r := rng.IntN(w.profile.totalWeight)
	for _, entry := range w.profile.table {
		if r < entry.cum {
			return entry.cat
		}
	}
	return w.profile.table[len(w.profile.table)-1].cat
}

func (w *WorkloadImpl) resolveUserIdx(vu *VUState) int {
	if w.corpus == nil || len(w.corpus.Users) == 0 {
		return -1
	}
	if vu.UserIdx >= 0 && vu.UserIdx < len(w.corpus.Users) {
		if vu.InWorkingSet(vu.UserIdx) {
			return vu.UserIdx
		}
		return -1
	}
	hasSession := func(idx int) bool {
		return w.corpus.UserSessionToken(idx) != ""
	}
	if idx, ok := w.selectAndReserveUser(vu, -1, w.corpus.ActiveIndices, hasSession, nil); ok {
		return idx
	}
	if vu.WorkingSetLen == 0 && len(w.corpus.ActiveIndices) == 0 {
		n := len(w.corpus.Users)
		start := vu.RNG.IntN(n)
		tries := min(n, maxReserveCandidates)
		for i := range tries {
			var cand int
			if n <= maxReserveCandidates {
				cand = (start + i) % n
			} else {
				cand = vu.RNG.IntN(n)
			}
			if vu.InWorkingSet(cand) && vu.TryReserveUser(cand) {
				return cand
			}
		}
	}
	return -1
}

// selectAndReserveUser chooses an eligible user strictly within vu.InWorkingSet
// and reserves any user != vu.UserIdx via vu.TryReserveUser (automatically
// released by http_driver after the request). If claim is non-nil and fails for
// a reserved extra user, the reservation is released immediately.
func (w *WorkloadImpl) selectAndReserveUser(
	vu *VUState,
	primary int,
	pool []uint32,
	eligible func(idx int) bool,
	claim func(idx int) bool,
) (int, bool) {
	tryCandidate := func(cand int) bool {
		if cand < 0 || cand >= len(w.corpus.Users) {
			return false
		}
		if !vu.InWorkingSet(cand) || !eligible(cand) {
			return false
		}
		if !vu.TryReserveUser(cand) {
			return false
		}
		if claim != nil && !claim(cand) {
			vu.ReleaseUser(cand)
			return false
		}
		return true
	}

	if tryCandidate(primary) {
		return primary, true
	}
	if idx, ok := w.probeAndReserveSlice(vu, pool, tryCandidate); ok {
		return idx, true
	}
	if vu.WorkingSetLen > 0 {
		if idx, ok := w.probeAndReserveSlice(vu, vu.WorkingSet[:vu.WorkingSetLen], tryCandidate); ok {
			return idx, true
		}
	}
	return -1, false
}

func (w *WorkloadImpl) probeAndReserveSlice(
	vu *VUState,
	candidates []uint32,
	tryCandidate func(idx int) bool,
) (int, bool) {
	n := len(candidates)
	if n == 0 {
		return -1, false
	}
	if n <= maxReserveCandidates {
		start := vu.RNG.IntN(n)
		for i := range n {
			cand := int(candidates[(start+i)%n])
			if tryCandidate(cand) {
				return cand, true
			}
		}
		return -1, false
	}
	for range maxReserveCandidates {
		cand := int(candidates[vu.RNG.IntN(n)])
		if tryCandidate(cand) {
			return cand, true
		}
	}
	return -1, false
}

func (w *WorkloadImpl) userHasPassword(idx int) bool {
	return w.corpus.UserHandle(idx) != "" && w.corpus.UserPassword(idx) != ""
}

func (w *WorkloadImpl) userHasMCPToken(idx int) bool {
	return w.corpus.UserMCPToken(idx) != ""
}

func (w *WorkloadImpl) sessionCookieHeader(userIdx int) string {
	tok := w.corpus.UserSessionToken(userIdx)
	if tok == "" {
		return ""
	}
	return w.sessionCookie + "=" + tok
}

func (w *WorkloadImpl) pickUserOrPopularWork(userIdx int, rng *rand.Rand) uint32 {
	if owned := w.corpus.UserWorkIDs(userIdx); len(owned) > 0 {
		return owned[rng.IntN(len(owned))]
	}
	if len(w.corpus.PopularWorks) > 0 {
		return w.corpus.PopularWorks[rng.IntN(len(w.corpus.PopularWorks))].WorkID
	}
	return 0
}

// pickOwnedWork returns only a WorkID owned by userIdx (0 if empty). Used for
// ownership-dependent mutations so unowned works are never mutated.
func (w *WorkloadImpl) pickOwnedWork(userIdx int, rng *rand.Rand) uint32 {
	owned := w.corpus.UserWorkIDs(userIdx)
	if len(owned) == 0 {
		return 0
	}
	return owned[rng.IntN(len(owned))]
}

func (w *WorkloadImpl) pickOwnedWriteWork(userIdx int, rng *rand.Rand) uint32 {
	if w.sameUserWorkID != 0 {
		return w.sameUserWorkID
	}
	return w.pickOwnedWork(userIdx, rng)
}

func (w *WorkloadImpl) pickPopularCatalogWork(rng *rand.Rand) CatalogWork {
	if len(w.corpus.PopularWorks) == 0 {
		return CatalogWork{}
	}
	return w.corpus.PopularWorks[rng.IntN(len(w.corpus.PopularWorks))]
}

// ---------------------------------------------------------------------------
// Read Endpoints
// ---------------------------------------------------------------------------

func (w *WorkloadImpl) buildShelf(vu *VUState, userIdx int, spec *RequestSpec) {
	spec.Method = http.MethodGet
	spec.Cookie = w.sessionCookieHeader(userIdx)
	spec.ExpectStatus = http.StatusOK

	switch vu.RNG.IntN(6) {
	case 0:
		spec.Route = routeShelf
		spec.Path = "/shelf"
	case 1:
		spec.Route = routeShelf
		spec.Path = "/shelf?status=reading"
	case 2:
		spec.Route = routeShelf
		spec.Path = "/shelf?sort=title_asc"
	case 3:
		spec.Route = routeShelf
		spec.Path = "/shelf?sort=rating_desc"
	case 4:
		spec.Route = routeShelf
		spec.Path = "/shelf?page=2"
	default:
		tok := shelfFilterTokens[vu.RNG.IntN(len(shelfFilterTokens))]
		spec.Route = routeShelfLive
		spec.Path = "/shelf?q=" + tok
		spec.Live = true
	}
}

func (w *WorkloadImpl) buildBookDetail(vu *VUState, userIdx int, spec *RequestSpec) {
	workID := w.pickUserOrPopularWork(userIdx, vu.RNG)
	if workID == 0 {
		w.buildShelf(vu, userIdx, spec)
		return
	}
	vu.Vars.LastWorkID = workID
	buf := append(vu.Scratch[:0], "/book/"...)
	buf = strconv.AppendUint(buf, uint64(workID), 10)
	vu.Scratch = buf

	spec.Route = routeBookDetail
	spec.Method = http.MethodGet
	spec.Path = string(buf)
	spec.Cookie = w.sessionCookieHeader(userIdx)
	spec.ExpectStatus = http.StatusOK
}

func (w *WorkloadImpl) buildAddSearch(vu *VUState, userIdx int, spec *RequestSpec) {
	rng := vu.RNG
	live := rng.IntN(2) == 0
	roll := rng.IntN(100)

	var q string
	var route string
	switch {
	case roll < 60:
		q = w.pickL1Query(rng)
		if live {
			route = routeAddSearchL1Live
		} else {
			route = routeAddSearchL1
		}
	case roll < 85:
		if len(w.corpus.L2Queries) > 0 {
			q = w.corpus.L2Queries[rng.IntN(len(w.corpus.L2Queries))]
			if live {
				route = routeAddSearchL2Live
			} else {
				route = routeAddSearchL2
			}
		} else {
			q = w.pickL1Query(rng)
			if live {
				route = routeAddSearchL1Live
			} else {
				route = routeAddSearchL1
			}
		}
	default:
		if len(w.corpus.L2ISBNs) > 0 {
			q = w.corpus.L2ISBNs[rng.IntN(len(w.corpus.L2ISBNs))]
			if live {
				route = routeAddSearchISBNLive
			} else {
				route = routeAddSearchISBN
			}
		} else {
			q = w.pickL1Query(rng)
			if live {
				route = routeAddSearchL1Live
			} else {
				route = routeAddSearchL1
			}
		}
	}

	buf := append(vu.Scratch[:0], "/add?q="...)
	buf = appendFormEscape(buf, q)
	vu.Scratch = buf

	spec.Route = route
	spec.Method = http.MethodGet
	spec.Path = string(buf)
	spec.Cookie = w.sessionCookieHeader(userIdx)
	spec.Live = live
	spec.ExpectStatus = http.StatusOK
}

func (w *WorkloadImpl) pickL1Query(rng *rand.Rand) string {
	if len(w.corpus.L1Queries) > 0 {
		return w.corpus.L1Queries[rng.IntN(len(w.corpus.L1Queries))]
	}
	return defaultL1FallbackQueries[rng.IntN(len(defaultL1FallbackQueries))]
}

func (w *WorkloadImpl) buildStats(vu *VUState, userIdx int, spec *RequestSpec) {
	spec.Route = routeStats
	spec.Method = http.MethodGet
	if vu.RNG.IntN(2) == 0 {
		spec.Path = "/stats"
	} else {
		spec.Path = "/stats?year=" + w.yearStr
	}
	spec.Cookie = w.sessionCookieHeader(userIdx)
	spec.ExpectStatus = http.StatusOK
}

func (w *WorkloadImpl) buildSettingsOrExport(vu *VUState, userIdx int, spec *RequestSpec) {
	spec.Method = http.MethodGet
	spec.Cookie = w.sessionCookieHeader(userIdx)
	spec.ExpectStatus = http.StatusOK

	roll := vu.RNG.IntN(100)
	switch {
	case roll < 75:
		spec.Route = routeSettings
		spec.Path = "/settings"
	case roll < 90:
		spec.Route = routeExportJSON
		spec.Path = "/settings/export.json"
	default:
		spec.Route = routeExportCSV
		spec.Path = "/settings/export.csv"
	}
}

func (w *WorkloadImpl) buildCover(vu *VUState, userIdx int, spec *RequestSpec) {
	spec.Method = http.MethodGet
	spec.Cookie = w.sessionCookieHeader(userIdx)
	if len(w.corpus.CoverKeys) > 0 && vu.RNG.IntN(100) < 85 {
		idx := vu.RNG.IntN(len(w.corpus.CoverKeys))
		spec.Route = routeCoverHit
		spec.Path = w.corpus.CoverPath(idx)
		spec.ExpectStatus = http.StatusOK
		return
	}
	// Prefer GET /covers/edition/{id}?local=1 for genuine local SVG fallback
	// (200 image/svg+xml or cached image/jpeg) per load-test-plan §1.4.
	if len(w.coverEditionIDs) > 0 {
		edID := w.coverEditionIDs[vu.RNG.IntN(len(w.coverEditionIDs))]
		buf := append(vu.Scratch[:0], "/covers/edition/"...)
		buf = strconv.AppendUint(buf, uint64(edID), 10)
		buf = append(buf, "?local=1"...)
		vu.Scratch = buf
		spec.Route = routeCoverFallback
		spec.Path = string(buf)
		spec.ExpectStatus = http.StatusOK
		return
	}
	// internal/web handleCoverFile returns 404 for nonexistent sha256 keys.
	spec.Route = routeCoverMiss
	spec.Path = nonexistentCoverPath
	spec.ExpectStatus = http.StatusNotFound
}

// ---------------------------------------------------------------------------
// Authenticated WAL Writes (docs/load-test-plan.md §1.4 sub-weights)
//   progress 45%, status 20%, add 15%, finish 8%, review 6%, shelves 6%
// ---------------------------------------------------------------------------

func (w *WorkloadImpl) buildWrite(vu *VUState, userIdx int, baseURL string, spec *RequestSpec) error {
	rng := vu.RNG
	secret := w.corpus.UserCSRFSecret(userIdx)
	cookie := w.sessionCookieHeader(userIdx)
	if cookie == "" {
		return ErrSkipRequest
	}

	if w.profile.boundedWrites {
		// Soak mode restricts writes strictly to idempotent/in-place updates on
		// owned books (internal/web has no book delete route, LogProgress
		// calls AppendProgress, and reading/finished toggles allocate ReadThrough
		// rows, whereas tbr/paused status, review, and shelves overwrite in place).
		roll := rng.IntN(100)
		switch {
		case roll < 40:
			return w.buildWriteStatus(vu, userIdx, secret, cookie, baseURL, spec)
		case roll < 70:
			return w.buildWriteReview(vu, userIdx, secret, cookie, baseURL, spec)
		default:
			return w.buildWriteBookShelves(vu, userIdx, secret, cookie, baseURL, spec)
		}
	}

	roll := rng.IntN(100)
	switch {
	case roll < 45:
		return w.buildWriteProgress(vu, userIdx, secret, cookie, baseURL, spec)
	case roll < 65:
		return w.buildWriteStatus(vu, userIdx, secret, cookie, baseURL, spec)
	case roll < 80:
		return w.buildWriteAdd(vu, userIdx, secret, cookie, baseURL, spec)
	case roll < 88:
		return w.buildWriteFinish(vu, userIdx, secret, cookie, baseURL, spec)
	case roll < 94:
		return w.buildWriteReview(vu, userIdx, secret, cookie, baseURL, spec)
	default:
		switch rng.IntN(3) {
		case 0:
			return w.buildWriteBookShelves(vu, userIdx, secret, cookie, baseURL, spec)
		case 1:
			return w.buildWriteCreateShelf(vu, secret, cookie, baseURL, spec)
		default:
			return w.buildWriteSmartShelf(vu, secret, cookie, baseURL, spec)
		}
	}
}

func (w *WorkloadImpl) fallbackOwnedWrite(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	if w.profile.boundedWrites {
		w.buildShelf(vu, userIdx, spec)
		return nil
	}
	return w.buildWriteAdd(vu, userIdx, secret, cookie, baseURL, spec)
}

func (w *WorkloadImpl) finishFormPost(spec *RequestSpec, route, path, cookie, baseURL string, body []byte) {
	spec.Route = route
	spec.Method = http.MethodPost
	spec.Path = path
	spec.ContentType = "application/x-www-form-urlencoded"
	spec.Cookie = cookie
	spec.Origin = baseURL
	spec.Body = body
	spec.ExpectStatus = http.StatusSeeOther
	spec.Allow429 = false
}

func (w *WorkloadImpl) buildWriteProgress(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	workID := w.pickOwnedWriteWork(userIdx, vu.RNG)
	if workID == 0 {
		return w.fallbackOwnedWrite(vu, userIdx, secret, cookie, baseURL, spec)
	}
	unit := writeUnits[vu.RNG.IntN(len(writeUnits))]
	var val uint64
	switch unit {
	case "pages":
		val = uint64(1 + vu.RNG.IntN(350))
	case "percent":
		// Stay below 100 so books don't auto-finish prematurely on every log.
		val = uint64(1 + vu.RNG.IntN(99))
	default: // audio_minutes
		val = uint64(5 + vu.RNG.IntN(600))
	}
	action := bookCSRFAction(workID, "progress")
	csrf := service.SignCSRF(secret, action)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "unit", unit)
	buf = appendFormFieldUint(buf, false, "value", val)
	buf = appendFormField(buf, false, "note", defaultProgressNote)
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteProgress, bookActionPath(workID, "progress"), cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteStatus(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	workID := w.pickOwnedWriteWork(userIdx, vu.RNG)
	if workID == 0 {
		return w.fallbackOwnedWrite(vu, userIdx, secret, cookie, baseURL, spec)
	}
	var status string
	if w.profile.boundedWrites {
		status = soakStatuses[vu.RNG.IntN(len(soakStatuses))]
	} else {
		status = writeStatuses[vu.RNG.IntN(len(writeStatuses))]
	}
	action := bookCSRFAction(workID, "status")
	csrf := service.SignCSRF(secret, action)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "status", status)
	buf = appendFormField(buf, false, "date", w.dateStr)
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteStatus, bookActionPath(workID, "status"), cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteAdd(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	rng := vu.RNG
	csrf := service.SignCSRF(secret, "add")
	status := writeStatuses[rng.IntN(len(writeStatuses))]

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)

	// Prefer L2 ISBN promotion for l2PromotionPct% of POST /add when available.
	if w.sameUserWorkID == 0 && len(w.corpus.L2ISBNs) > 0 && rng.IntN(100) < w.l2PromotionPct {
		isbn := w.corpus.L2ISBNs[rng.IntN(len(w.corpus.L2ISBNs))]
		buf = appendFormField(buf, false, "isbn", isbn)
		buf = appendFormField(buf, false, "status", status)
		vu.Scratch = buf
		w.finishFormPost(spec, routeWriteAddL2, "/add", cookie, baseURL, buf)
		return nil
	}

	var cw CatalogWork
	if w.sameUserWorkID != 0 {
		cw.WorkID = w.sameUserWorkID
	} else {
		cw = w.pickPopularCatalogWork(rng)
	}
	if cw.WorkID == 0 {
		if userIdx >= 0 {
			w.buildShelf(vu, userIdx, spec)
			return nil
		}
		return ErrSkipRequest
	}
	vu.Vars.AddedWorkID = cw.WorkID
	buf = appendFormFieldUint(buf, false, "work_id", uint64(cw.WorkID))
	if cw.EditionID != 0 {
		buf = appendFormFieldUint(buf, false, "edition_id", uint64(cw.EditionID))
	}
	buf = appendFormField(buf, false, "status", status)
	vu.Scratch = buf
	w.finishFormPost(spec, routeWriteAddL1, "/add", cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteFinish(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	workID := w.pickOwnedWriteWork(userIdx, vu.RNG)
	if workID == 0 {
		return w.fallbackOwnedWrite(vu, userIdx, secret, cookie, baseURL, spec)
	}
	rating := writeRatings[vu.RNG.IntN(len(writeRatings))]
	action := bookCSRFAction(workID, "finish")
	csrf := service.SignCSRF(secret, action)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "ended_date", w.dateStr)
	buf = appendFormField(buf, false, "started_date", w.dateStr)
	buf = appendFormField(buf, false, "rating", rating)
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteFinish, bookActionPath(workID, "finish"), cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteReview(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	workID := w.pickOwnedWriteWork(userIdx, vu.RNG)
	if workID == 0 {
		return w.fallbackOwnedWrite(vu, userIdx, secret, cookie, baseURL, spec)
	}
	rating := writeRatings[vu.RNG.IntN(len(writeRatings))]
	spoilers := ""
	if vu.RNG.IntN(4) == 0 {
		spoilers = "1"
	}
	action := bookCSRFAction(workID, "review")
	csrf := service.SignCSRF(secret, action)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "rating", rating)
	buf = appendFormField(buf, false, "review_text", defaultReviewText)
	if spoilers != "" {
		buf = appendFormField(buf, false, "spoilers", spoilers)
	}
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteReview, bookActionPath(workID, "review"), cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteBookShelves(vu *VUState, userIdx int, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	workID := w.pickOwnedWriteWork(userIdx, vu.RNG)
	if workID == 0 {
		return w.fallbackOwnedWrite(vu, userIdx, secret, cookie, baseURL, spec)
	}
	var slot int
	hasShelf := false
	switch w.corpus.Users[userIdx].Bucket {
	case BucketAvid:
		slot = vu.RNG.IntN(2)
		hasShelf = true
	case BucketPower:
		slot = vu.RNG.IntN(4)
		hasShelf = true
	case BucketWhale:
		slot = vu.RNG.IntN(6)
		hasShelf = true
	}
	owned := ownedFormats[vu.RNG.IntN(len(ownedFormats))]
	action := bookCSRFAction(workID, "shelves")
	csrf := service.SignCSRF(secret, action)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	if hasShelf {
		buf = appendFormFieldUint(buf, false, "shelf", uint64(slot))
	}
	buf = appendFormField(buf, false, "owned", owned)
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteBookShelves, bookActionPath(workID, "shelves"), cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteCreateShelf(vu *VUState, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	id := w.shelfSeq.Add(1)
	csrf := service.SignCSRF(secret, "settings:shelves:create")

	var nameBuf [32]byte
	name := strconv.AppendUint(append(nameBuf[:0], "Shelf "...), id, 10)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "name", string(name))
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteCreateShelf, "/settings/shelves/create", cookie, baseURL, buf)
	return nil
}

func (w *WorkloadImpl) buildWriteSmartShelf(vu *VUState, secret [32]byte, cookie, baseURL string, spec *RequestSpec) error {
	id := w.shelfSeq.Add(1)
	csrf := service.SignCSRF(secret, "shelf:smart")
	status := smartStatuses[vu.RNG.IntN(len(smartStatuses))]
	sort := smartSorts[vu.RNG.IntN(len(smartSorts))]
	qTok := shelfFilterTokens[vu.RNG.IntN(len(shelfFilterTokens))]

	var nameBuf [32]byte
	name := strconv.AppendUint(append(nameBuf[:0], "Smart "...), id, 10)

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", csrf)
	buf = appendFormField(buf, false, "name", string(name))
	buf = appendFormField(buf, false, "status", status)
	buf = appendFormField(buf, false, "sort", sort)
	buf = appendFormField(buf, false, "q", qTok)
	vu.Scratch = buf

	w.finishFormPost(spec, routeWriteSmartShelf, "/shelf/smart", cookie, baseURL, buf)
	return nil
}

// ---------------------------------------------------------------------------
// Auth / Login Churn (POST /login -> GET /settings csrf scrape -> POST /logout)
// ---------------------------------------------------------------------------

func (w *WorkloadImpl) buildAuth(vu *VUState, userIdx int, baseURL string, spec *RequestSpec) error {
	if w.profile.pairAuthLogout && vu.Vars.TempCookie != "" {
		switch vu.Vars.CustomUint64 {
		case authFlowNeedCSRF:
			// Step 2: scrape logout CSRF from the freshly issued session without
			// touching the corpus's permanent seeded session.
			spec.Route = routeLoginCSRFFetch
			spec.Method = http.MethodGet
			spec.Path = "/settings"
			spec.Cookie = w.sessionCookie + "=" + vu.Vars.TempCookie
			spec.ExpectStatus = http.StatusOK
			spec.ReadBody = true
			spec.MaxBodyBytes = 128 << 10
			return nil
		case authFlowReadyToLogout:
			// Step 3: log out the temporary session created in Step 1.
			buf := vu.Scratch[:0]
			buf = appendFormField(buf, true, "csrf", vu.Vars.CSRFToken)
			vu.Scratch = buf

			spec.Route = routeLogout
			spec.Method = http.MethodPost
			spec.Path = "/logout"
			spec.ContentType = "application/x-www-form-urlencoded"
			spec.Cookie = w.sessionCookie + "=" + vu.Vars.TempCookie
			spec.Origin = baseURL
			spec.Body = buf
			spec.ExpectStatus = http.StatusSeeOther
			spec.Allow429 = false
			return nil
		}
	}

	// In paired login/logout profiles, only start a login when at least 3 steps
	// remain in the current session (login -> settings -> logout). This also
	// skips paired churn in ModeClosed (SessionLen == 1) where SessionVars reset.
	if w.profile.pairAuthLogout && vu.SessionLen-vu.StepInSession < 3 {
		if userIdx >= 0 {
			w.buildShelf(vu, userIdx, spec)
			return nil
		}
		return ErrSkipRequest
	}

	authIdx, ok := w.selectAndReserveUser(vu, userIdx, w.corpus.AuthIndices, w.userHasPassword, nil)
	if !ok {
		if w.profile.name == "login" {
			return ErrSkipRequest
		}
		if userIdx >= 0 {
			w.buildShelf(vu, userIdx, spec)
			return nil
		}
		return ErrSkipRequest
	}
	handle := w.corpus.UserHandle(authIdx)
	password := w.corpus.UserPassword(authIdx)

	// Double-submit anonymous CSRF token matching cookie ("csrf" / "__Host-csrf").
	var tokBuf [anonCSRFTokenLen]byte
	for i := range tokBuf {
		tokBuf[i] = urlSafeAlphabet[vu.RNG.IntN(len(urlSafeAlphabet))]
	}
	tok := string(tokBuf[:])

	buf := vu.Scratch[:0]
	buf = appendFormField(buf, true, "csrf", tok)
	buf = appendFormField(buf, false, "identifier", handle)
	buf = appendFormField(buf, false, "password", password)
	vu.Scratch = buf

	spec.Route = routeLogin
	spec.Method = http.MethodPost
	spec.Path = "/login"
	spec.ContentType = "application/x-www-form-urlencoded"
	spec.Cookie = w.anonCSRFCookie + "=" + tok
	spec.Origin = baseURL
	spec.Body = buf
	spec.ExpectStatus = http.StatusSeeOther
	spec.Allow429 = false
	if w.profile.rotateLoginIP {
		idx := uint32((w.loginIPSeq.Add(1) - 1) % uint64(w.loginIPPoolSize))
		spec.XForwardedFor = RFC2544IP(idx)
	}
	return nil
}

// ---------------------------------------------------------------------------
// MCP JSON-RPC (POST /mcp) — real tools from internal/mcp/tools.go
//   Read (75%): get_reading_profile, list_books, get_book
//   Write (25%): log_progress, add_book
// ---------------------------------------------------------------------------

func (w *WorkloadImpl) buildMCP(vu *VUState, userIdx int, spec *RequestSpec) error {
	mcpUserIdx, ok := w.selectAndReserveUser(vu, userIdx, w.corpus.MCPIndices, w.userHasMCPToken, nil)
	if !ok {
		if w.profile.name == "mcp" {
			return ErrSkipRequest
		}
		w.buildShelf(vu, userIdx, spec)
		return nil
	}
	token := w.corpus.UserMCPToken(mcpUserIdx)

	rng := vu.RNG
	id := w.mcpSeq.Add(1)
	buf := vu.Scratch[:0]
	buf = append(buf, `{"jsonrpc":"2.0","id":`...)
	buf = strconv.AppendUint(buf, id, 10)
	buf = append(buf, `,"method":"tools/call","params":{"name":"`...)

	var route string
	isRead := w.profile.boundedWrites || rng.IntN(100) < 75
	if isRead {
		route = routeMCPRead
		switch rng.IntN(3) {
		case 0:
			buf = append(buf, `get_reading_profile","arguments":{"year":`...)
			buf = append(buf, w.yearStr...)
			buf = append(buf, `}}}`...)
		case 1:
			buf = append(buf, `list_books","arguments":{"limit":25}}}`...)
		default:
			workID := w.pickOwnedWork(mcpUserIdx, rng)
			if workID == 0 {
				buf = append(buf, `list_books","arguments":{"limit":25}}}`...)
			} else {
				buf = append(buf, `get_book","arguments":{"work_id":`...)
				buf = strconv.AppendUint(buf, uint64(workID), 10)
				buf = append(buf, `}}}`...)
			}
		}
	} else {
		route = routeMCPWrite
		ownedWorkID := w.pickOwnedWork(mcpUserIdx, rng)
		if rng.IntN(2) == 0 && ownedWorkID != 0 {
			unit := mcpUnits[rng.IntN(len(mcpUnits))]
			var val uint64
			switch unit {
			case "pages":
				val = uint64(1 + rng.IntN(350))
			case "percent":
				val = uint64(1 + rng.IntN(99))
			default: // audio_seconds
				val = uint64(60 * (5 + rng.IntN(600)))
			}
			buf = append(buf, `log_progress","arguments":{"work_id":`...)
			buf = strconv.AppendUint(buf, uint64(ownedWorkID), 10)
			buf = append(buf, `,"unit":"`...)
			buf = append(buf, unit...)
			buf = append(buf, `","value":`...)
			buf = strconv.AppendUint(buf, val, 10)
			buf = append(buf, `}}}`...)
		} else {
			cw := w.pickPopularCatalogWork(rng)
			if cw.WorkID == 0 {
				route = routeMCPRead
				buf = append(buf, `list_books","arguments":{"limit":25}}}`...)
			} else {
				status := writeStatuses[rng.IntN(len(writeStatuses))]
				buf = append(buf, `add_book","arguments":{"work_id":`...)
				buf = strconv.AppendUint(buf, uint64(cw.WorkID), 10)
				buf = append(buf, `,"status":"`...)
				buf = append(buf, status...)
				buf = append(buf, `"}}}`...)
			}
		}
	}
	vu.Scratch = buf

	spec.Route = route
	spec.Method = http.MethodPost
	spec.Path = "/mcp"
	spec.Authorization = "Bearer " + token
	spec.ContentType = "application/json"
	spec.Body = buf
	spec.ExpectStatus = http.StatusOK
	spec.Allow429 = false
	spec.ReadBody = true
	spec.MaxBodyBytes = maxMCPReadBodyBytes
	return nil
}

// ---------------------------------------------------------------------------
// CSV Import (POST /import) — prebuilt Goodreads / StoryGraph CSVs
// ---------------------------------------------------------------------------

func (w *WorkloadImpl) buildImport(vu *VUState, userIdx int, baseURL string, spec *RequestSpec) error {
	nowNS := time.Now().UnixNano()
	chosen := userIdx

	canImport := func(idx int) bool {
		return w.corpus.UserSessionToken(idx) != "" && w.isImportCooldownReady(idx, nowNS)
	}
	claimImport := func(idx int) bool {
		return w.tryClaimImportUser(idx, nowNS)
	}

	if !canImport(chosen) || !w.tryClaimImportUser(chosen, nowNS) {
		if w.profile.name == "import" {
			cand, ok := w.selectAndReserveUser(vu, -1, w.corpus.ActiveIndices, canImport, claimImport)
			if !ok {
				if vu.WorkingSetLen == 0 && len(w.corpus.ActiveIndices) == 0 {
					n := len(w.corpus.Users)
					tries := min(n, maxReserveCandidates)
					start := vu.RNG.IntN(n)
					for i := range tries {
						var idx int
						if n <= maxReserveCandidates {
							idx = (start + i) % n
						} else {
							idx = vu.RNG.IntN(n)
						}
						if !vu.InWorkingSet(idx) || !canImport(idx) {
							continue
						}
						if !vu.TryReserveUser(idx) {
							continue
						}
						if !claimImport(idx) {
							vu.ReleaseUser(idx)
							continue
						}
						cand = idx
						ok = true
						break
					}
				}
			}
			if !ok {
				return ErrSkipRequest
			}
			chosen = cand
		} else {
			// In mixed mode, stay on vu.UserIdx and fall back cleanly to shelf.
			w.buildShelf(vu, userIdx, spec)
			return nil
		}
	}

	cookie := w.sessionCookieHeader(chosen)
	if cookie == "" {
		return ErrSkipRequest
	}
	csrf := service.SignCSRF(w.corpus.UserCSRFSecret(chosen), "import")

	source := "goodreads"
	filename := "goodreads_library_export.csv"
	csvData := w.goodreadsCSV
	if vu.RNG.IntN(2) == 1 {
		source = "storygraph"
		filename = "storygraph_export.csv"
		csvData = w.storygraphCSV
	}

	buf := bytes.NewBuffer(vu.Scratch[:0])
	mw := multipart.NewWriter(buf)
	if err := mw.WriteField("csrf", csrf); err != nil {
		return err
	}
	if err := mw.WriteField("source", source); err != nil {
		return err
	}
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(csvData); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	vu.Scratch = buf.Bytes()

	spec.Route = routeImport
	spec.Method = http.MethodPost
	spec.Path = "/import"
	spec.ContentType = mw.FormDataContentType()
	spec.Cookie = cookie
	spec.Origin = baseURL
	spec.Body = vu.Scratch
	spec.ExpectStatus = http.StatusSeeOther
	spec.Allow429 = false
	return nil
}

func (w *WorkloadImpl) isImportCooldownReady(userIdx int, nowNS int64) bool {
	if userIdx < 0 || userIdx >= len(w.importCooldown) {
		return false
	}
	return nowNS >= w.importCooldown[userIdx].Load()
}

func (w *WorkloadImpl) tryClaimImportUser(userIdx int, nowNS int64) bool {
	if userIdx < 0 || userIdx >= len(w.importCooldown) {
		return false
	}
	slot := &w.importCooldown[userIdx]
	nextAllowed := slot.Load()
	if nowNS < nextAllowed {
		return false
	}
	return slot.CompareAndSwap(nextAllowed, nowNS+w.importCooldownNS)
}

func buildGoodreadsCSV(rows int, l2ISBNs []string) []byte {
	var buf bytes.Buffer
	buf.Grow(len(goodreadsCSVHeader) + rows*104)
	buf.WriteString(goodreadsCSVHeader)
	for i := range rows {
		id := i + 1
		shelf := csvShelves[i%len(csvShelves)]
		rating := i % 6
		var isbn13 string
		if len(l2ISBNs) > 0 && i%4 == 0 {
			isbn13 = l2ISBNs[i%len(l2ISBNs)]
		} else {
			isbn13 = syntheticISBN13(id)
		}
		// Book Id,Title,Author,ISBN,ISBN13,My Rating,Date Read,Exclusive Shelf
		buf.WriteString(strconv.Itoa(100000 + id))
		buf.WriteString(",Load Test Book ")
		buf.WriteString(strconv.Itoa(id))
		buf.WriteString(",Author ")
		buf.WriteString(strconv.Itoa((id % 500) + 1))
		buf.WriteString(`,="","=""`)
		buf.WriteString(isbn13)
		buf.WriteString(`""",`)
		buf.WriteString(strconv.Itoa(rating))
		if shelf == "read" {
			buf.WriteString(",2026/01/15,")
		} else {
			buf.WriteString(",,")
		}
		buf.WriteString(shelf)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func buildStoryGraphCSV(rows int, l2ISBNs []string) []byte {
	var buf bytes.Buffer
	buf.Grow(len(storygraphCSVHeader) + rows*80)
	buf.WriteString(storygraphCSVHeader)
	for i := range rows {
		id := i + 1
		shelf := csvShelves[i%len(csvShelves)]
		var isbn13 string
		if len(l2ISBNs) > 0 && i%4 == 0 {
			isbn13 = l2ISBNs[i%len(l2ISBNs)]
		} else {
			isbn13 = syntheticISBN13(id)
		}
		// Title,Authors,ISBN/UID,Read Status,Dates Read,Star Rating
		buf.WriteString("Load Test Book ")
		buf.WriteString(strconv.Itoa(id))
		buf.WriteString(",Author ")
		buf.WriteString(strconv.Itoa((id % 500) + 1))
		buf.WriteByte(',')
		buf.WriteString(isbn13)
		buf.WriteByte(',')
		buf.WriteString(shelf)
		if shelf == "read" {
			buf.WriteString(",2026/01/15,4.25")
		} else {
			buf.WriteString(",,")
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func syntheticISBN13(n int) string {
	// Valid ISBN-13 check digit under 978-prefix.
	var digits [13]byte
	digits[0], digits[1], digits[2] = '9', '7', '8'
	v := n % 1_000_000_000
	for i := 11; i >= 3; i-- {
		digits[i] = byte('0' + (v % 10))
		v /= 10
	}
	sum := 0
	for i := range 12 {
		d := int(digits[i] - '0')
		if i%2 == 1 {
			sum += d * 3
		} else {
			sum += d
		}
	}
	digits[12] = byte('0' + ((10 - (sum % 10)) % 10))
	return string(digits[:])
}

// ---------------------------------------------------------------------------
// Zero-Alloc Path, Form, Cookie & HTML Helpers
// ---------------------------------------------------------------------------

func bookCSRFAction(workID uint32, act string) string {
	var buf [40]byte
	b := append(buf[:0], "book:"...)
	b = strconv.AppendUint(b, uint64(workID), 10)
	b = append(b, ':')
	b = append(b, act...)
	return string(b)
}

func bookActionPath(workID uint32, act string) string {
	var buf [40]byte
	b := append(buf[:0], "/book/"...)
	b = strconv.AppendUint(b, uint64(workID), 10)
	b = append(b, '/')
	b = append(b, act...)
	return string(b)
}

func appendFormField(dst []byte, first bool, key, val string) []byte {
	if !first {
		dst = append(dst, '&')
	}
	dst = appendFormEscape(dst, key)
	dst = append(dst, '=')
	return appendFormEscape(dst, val)
}

func appendFormFieldUint(dst []byte, first bool, key string, val uint64) []byte {
	if !first {
		dst = append(dst, '&')
	}
	dst = appendFormEscape(dst, key)
	dst = append(dst, '=')
	return strconv.AppendUint(dst, val, 10)
}

// appendFormEscape encodes s per application/x-www-form-urlencoded (space -> '+')
// directly into dst without allocating.
func appendFormEscape(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		switch {
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~':
			dst = append(dst, c)
		case c == ' ':
			dst = append(dst, '+')
		default:
			dst = append(dst, '%', upperHexDigits[c>>4], upperHexDigits[c&0x0f])
		}
	}
	return dst
}

func extractCookieValue(header http.Header, cookieName string) string {
	prefix := cookieName + "="
	for _, raw := range header.Values("Set-Cookie") {
		if !strings.HasPrefix(raw, prefix) {
			continue
		}
		rest := raw[len(prefix):]
		if semi := strings.IndexByte(rest, ';'); semi >= 0 {
			rest = rest[:semi]
		}
		return rest
	}
	return ""
}

func extractFlashError(header http.Header) string {
	for _, raw := range header.Values("Set-Cookie") {
		var rest string
		switch {
		case strings.HasPrefix(raw, "__Host-hb_err="):
			rest = raw[len("__Host-hb_err="):]
		case strings.HasPrefix(raw, "hb_err="):
			rest = raw[len("hb_err="):]
		default:
			continue
		}
		val := rest
		attrs := ""
		if semi := strings.IndexByte(rest, ';'); semi >= 0 {
			val = rest[:semi]
			attrs = rest[semi+1:]
		}
		if val == "" || isCookieClearing(attrs) {
			continue
		}
		if decoded, err := url.QueryUnescape(val); err == nil {
			if decoded != "" {
				return decoded
			}
			continue
		}
		return val
	}
	return ""
}

func isCookieClearing(attrs string) bool {
	for part := range strings.SplitSeq(attrs, ";") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "max-age=0" || strings.HasPrefix(p, "max-age=-") {
			return true
		}
	}
	return false
}

func redirectLocationPath(loc string) string {
	loc = strings.TrimSpace(loc)
	if loc == "" {
		return ""
	}
	if u, err := url.Parse(loc); err == nil {
		return u.Path
	}
	if q := strings.IndexByte(loc, '?'); q >= 0 {
		return loc[:q]
	}
	return loc
}

func extractLogoutCSRF(body []byte) string {
	idx := bytes.Index(body, []byte(logoutFormActionMarker))
	if idx < 0 {
		return ""
	}
	sub := body[idx:]
	if len(sub) > maxLogoutCSRFFormSearch {
		sub = sub[:maxLogoutCSRFFormSearch]
	}
	valIdx := bytes.Index(sub, []byte(csrfHiddenInputMarker))
	if valIdx < 0 {
		return ""
	}
	rest := sub[valIdx+len(csrfHiddenInputMarker):]
	end := bytes.IndexByte(rest, '"')
	if end <= 0 || end > 256 {
		return ""
	}
	return string(rest[:end])
}

// Compile-time checks that WorkloadImpl satisfies Workload and ResponseValidator.
var (
	_ Workload          = (*WorkloadImpl)(nil)
	_ ResponseValidator = (*WorkloadImpl)(nil)
)
