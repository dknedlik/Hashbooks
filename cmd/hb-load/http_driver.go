package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DriverMode selects how the HTTP load driver schedules virtual users and
// requests.
type DriverMode string

const (
	// ModeSession runs an open-loop Poisson session arrival process from a
	// fixed epoch with closed-loop sequential requests per user (at most 1
	// request in flight per user, separated by lognormal think time).
	ModeSession DriverMode = "session"

	// ModeClosed runs a fixed pool of closed-loop worker goroutines issuing
	// requests back-to-back for pure throughput/CPU/WAL ceiling saturation.
	ModeClosed DriverMode = "closed"
)

const (
	defaultClientTimeout   = 30 * time.Second
	defaultDrainTimeout    = 5 * time.Second
	defaultReportInterval  = time.Second
	defaultReqsPerSession  = 10
	defaultZipfS           = 0.8
	defaultMaxInflight     = 4096
	defaultMaxReadBody     = 256 << 10
	defaultScratchCap      = 4 << 10
	defaultTLSSessionCache = 4096
	maxPooledBodyCap       = 512 << 10
	maxBusyUserRetries     = 16
	canaryIPIndex          = RFC2544UsableCount - 1
	gate429Phase1Count     = 100
	gate429Phase2Count     = 100
	gate429Phase1IPIndex   = 0
	gate429Phase2IPStart   = 1000
	gate429MinFirstIdx     = 55
	gate429MaxFirstIdxBase = 70
	maxUnexpected429Pct    = 0.5
	maxDroppedArrivalPct   = 0.5
	maxDispatchLagP99      = time.Millisecond
)

// ErrSkipRequest may be returned by Workload.NextRequest to skip issuing an
// HTTP request for the current step without recording an error.
var ErrSkipRequest = errors.New("hb-load: skip request")

// bodyBufPool provides reusable request body buffers for pooledBodyReader so
// net/http's transport goroutine owns an isolated copy of spec.Body until
// req.Body.Close() completes (eliminating async data races on reused vu.Scratch).
var bodyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, defaultScratchCap)
		return &b
	},
}

// pooledBodyReader wraps a pooled copy of a request body and returns the
// backing slice to bodyBufPool strictly inside Close(). Guarded by mu so
// concurrent Read and Close calls from net/http transport cancellation are
// completely race-free and Close is idempotent.
type pooledBodyReader struct {
	mu     sync.Mutex
	bufPtr *[]byte
	data   []byte
	off    int
	closed bool
}

func newPooledBodyReader(src []byte) *pooledBodyReader {
	bp := bodyBufPool.Get().(*[]byte)
	b := append((*bp)[:0], src...)
	*bp = b
	return &pooledBodyReader{
		bufPtr: bp,
		data:   b,
	}
}

func (r *pooledBodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *pooledBodyReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	bp := r.bufPtr
	r.bufPtr = nil
	r.data = nil
	r.mu.Unlock()

	if bp != nil && cap(*bp) <= maxPooledBodyCap {
		*bp = (*bp)[:0]
		bodyBufPool.Put(bp)
	}
	return nil
}

// SessionVars holds lightweight per-session carry-over state across sequential
// requests within a single virtual-user session (zero-alloc value struct).
type SessionVars struct {
	LastWorkID    uint32
	LastEditionID uint32
	AddedWorkID   uint32
	CSRFToken     string
	TempCookie    string
	TempCSRF      [32]byte
	CustomUint64  uint64
	CustomString  string
}

// RequestSpec describes a single HTTP request populated in-place by
// Workload.NextRequest. The driver calls Reset() before every NextRequest call.
type RequestSpec struct {
	Route          string                               // Logical metric bucket, e.g. "GET /shelf"
	Method         string                               // HTTP method (defaults to "GET" when empty)
	Path           string                               // Path + optional query relative to BaseURL (e.g. "/shelf?status=reading")
	Body           []byte                               // Optional request body bytes (commonly backed by vu.Scratch)
	BodyReader     func() (io.ReadCloser, int64, error) // Optional streaming body factory (takes precedence over Body)
	ContentType    string                               // Optional Content-Type header
	Cookie         string                               // Optional raw Cookie header (e.g. "sid=<token>"); never uses http.CookieJar
	Origin         string                               // Optional Origin header (for CSRF-protected POSTs)
	Referer        string                               // Optional Referer header
	Authorization  string                               // Optional Authorization header (e.g. "Bearer hb_...")
	XForwardedFor  string                               // Optional X-Forwarded-For override; if empty, driver uses vu.IP
	Accept         string                               // Optional Accept header
	AcceptEncoding string                               // Optional Accept-Encoding override
	IfNoneMatch    string                               // Optional If-None-Match header
	SecFetchSite   string                               // Optional Sec-Fetch-Site header
	ExtraHeaders   [][2]string                          // Optional additional header key/value pairs (retained capacity across Reset)
	Live           bool                                 // When true, sets X-HB-Live: 1
	ExpectStatus   uint16                               // Optional expected HTTP status (0 = no mismatch check)
	Allow429       bool                                 // When true, HTTP 429 is expected and excluded from the >0.5% validity gate
	ReadBody       bool                                 // When true, captures up to MaxBodyBytes into vu.RespScratch for OnResponse
	MaxBodyBytes   int                                  // Max bytes captured when ReadBody is true (defaults to 256 KiB if <= 0)
}

// Reset clears all RequestSpec fields while preserving ExtraHeaders capacity.
func (s *RequestSpec) Reset() {
	extra := s.ExtraHeaders[:0]
	*s = RequestSpec{ExtraHeaders: extra}
}

// VUState holds per-virtual-user / per-session mutable state and reusable
// scratch buffers. Owned exclusively by a single goroutine while active.
type VUState struct {
	WorkerID      int         // Worker ID (ModeClosed) or shard affinity slot (ModeSession)
	SessionID     uint64      // Monotonically increasing session sequence number
	UserIdx       int         // Index into Corpus.Users (-1 for anonymous requests)
	CohortSlot    int         // Zipf rank slot in active cohort (-1 if anonymous)
	WorkingSet    []uint32    // Read-only active working-set user indices (nil when anonymous)
	WorkingSetLen int         // Number of active users in WorkingSet
	StepInSession int         // 0-based request index within the current session
	SessionLen    int         // Planned request count for this session (1 in ModeClosed)
	IP            string      // Assigned RFC 2544 X-Forwarded-For IP
	RNG           *rand.Rand  // Deterministic per-VU PRNG backed by embedded PCG
	Scratch       []byte      // Reusable scratch buffer for building form/JSON payloads or paths
	RespScratch   []byte      // Reusable scratch buffer for captured response bodies (when spec.ReadBody)
	Vars          SessionVars // Lightweight per-session carry-over state

	pcg           rand.PCG
	spec          RequestSpec
	timer         *time.Timer
	driver        *httpDriver
	extraReserved []int
}

// InWorkingSet reports whether userIdx belongs to the active working set for
// this run. Returns true when no working set restriction is active.
func (vu *VUState) InWorkingSet(userIdx int) bool {
	if vu == nil || vu.driver == nil || len(vu.driver.inWorkingSet) == 0 {
		return true
	}
	return userIdx >= 0 && userIdx < len(vu.driver.inWorkingSet) && vu.driver.inWorkingSet[userIdx]
}

// TryReserveUser attempts to reserve userIdx exclusively for this VU (indexed
// by Corpus.Users index) while respecting the per-user minimum interval cap.
// Any extra reservation beyond vu.UserIdx is automatically released when the
// current request finishes (or earlier via ReleaseUser).
func (vu *VUState) TryReserveUser(userIdx int) bool {
	if vu == nil || userIdx < 0 {
		return false
	}
	if userIdx == vu.UserIdx {
		return true
	}
	if vu.driver == nil {
		return true
	}
	for _, r := range vu.extraReserved {
		if r == userIdx {
			return true
		}
	}
	if !vu.driver.tryAcquireUser(userIdx, vu.driver.nowNS()) {
		return false
	}
	vu.extraReserved = append(vu.extraReserved, userIdx)
	return true
}

// ReleaseUser releases an extra user reservation previously acquired via
// TryReserveUser. It never releases the VU's primary session user (vu.UserIdx).
func (vu *VUState) ReleaseUser(userIdx int) {
	if vu == nil || vu.driver == nil || userIdx == vu.UserIdx {
		return
	}
	for i, r := range vu.extraReserved {
		if r == userIdx {
			last := len(vu.extraReserved) - 1
			vu.extraReserved[i] = vu.extraReserved[last]
			vu.extraReserved = vu.extraReserved[:last]
			vu.driver.releaseUser(userIdx)
			return
		}
	}
}

func (vu *VUState) releaseExtraUsers() {
	if vu == nil || len(vu.extraReserved) == 0 {
		return
	}
	if vu.driver != nil {
		for _, userIdx := range vu.extraReserved {
			vu.driver.releaseUser(userIdx)
		}
	}
	vu.extraReserved = vu.extraReserved[:0]
}

// Workload generates code-accurate HTTP requests for a virtual user and
// optionally observes completed responses.
type Workload interface {
	// NextRequest populates spec in-place for the next HTTP request of vu.
	// Returning ErrSkipRequest skips the step without counting an error.
	NextRequest(vu *VUState, baseURL string, spec *RequestSpec) error

	// OnResponse is invoked after each completed HTTP response (whenever Do
	// returned a non-nil *http.Response without transport error). body is
	// populated only when spec.ReadBody was true and is backed by vu.RespScratch
	// (valid only for the duration of OnResponse).
	OnResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte)
}

// ResponseValidator is an optional interface that a Workload may implement to
// detect application-level failures inside HTTP responses (such as flash error
// cookies like hb_err/__Host-hb_err on 303 redirects or JSON-RPC error payloads
// on HTTP 200 /mcp responses). A non-nil returned error increments
// StatusCounts.AppErrors and marks the run INVALID.
type ResponseValidator interface {
	ValidateResponse(vu *VUState, spec *RequestSpec, status int, header http.Header, body []byte) error
}

// WorkloadFunc adapts a single request-building function into a Workload with a
// no-op OnResponse handler.
type WorkloadFunc func(vu *VUState, baseURL string, spec *RequestSpec) error

// NextRequest implements Workload.
func (f WorkloadFunc) NextRequest(vu *VUState, baseURL string, spec *RequestSpec) error {
	return f(vu, baseURL, spec)
}

// OnResponse implements Workload.
func (f WorkloadFunc) OnResponse(*VUState, *RequestSpec, int, http.Header, []byte) {}

// DriverConfig configures RunHTTP, RunCanaryCheck, and RunGate429.
type DriverConfig struct {
	// BaseURL is the target server origin (e.g. "http://127.0.0.1:18080" or
	// "https://bench.hashbooks.org:18443"). Port 443 is unconditionally refused.
	BaseURL string

	// Mode selects ModeSession (default) or ModeClosed.
	Mode DriverMode

	// Duration is how long to dispatch new arrivals/requests. If <= 0, the
	// driver runs until ctx is cancelled.
	Duration time.Duration

	// SessionRate is the open-loop Poisson session arrival rate (sessions/sec)
	// used in ModeSession. Must be > 0 in ModeSession.
	SessionRate float64

	// ReqsPerSession is the number of sequential requests executed per session
	// in ModeSession (defaults to 10 if <= 0). Set to 1 for single-request
	// open-loop arrivals (e.g. anonymous surge or login burst).
	ReqsPerSession int

	// Workers is the number of concurrent goroutines in ModeClosed (defaults to
	// 1 if <= 0).
	Workers int

	// MaxInflight caps concurrent active sessions (and therefore concurrent
	// in-flight HTTP requests, since each session has <= 1 request in flight)
	// in ModeSession so the load generator cannot OOM on server stalls.
	// Defaults to max(4096, Conns) if <= 0.
	MaxInflight int

	// Conns configures HTTP transport concurrency:
	//   - For HTTPS with HTTP/2 enabled (when Conns > 1 or H2MultiConn is true):
	//     allocates Conns independent http.Transport instances sharing a single
	//     tls.NewLRUClientSessionCache(4096) so multi-conn H2 think-time tests
	//     open distinct TCP/TLS connections.
	//   - For HTTP/1.1 (http:// or DisableHTTP2): sets MaxIdleConns,
	//     MaxIdleConnsPerHost, and MaxConnsPerHost.
	Conns int

	// H2MultiConn forces per-VU independent http.Transport allocation on HTTPS
	// even when Conns is not explicitly set.
	H2MultiConn bool

	// DisableHTTP2 forces HTTP/1.1 even on HTTPS targets (sets ForceAttemptHTTP2
	// false and an empty non-nil TLSNextProto map).
	DisableHTTP2 bool

	// DisableCompression sets http.Transport.DisableCompression.
	DisableCompression bool

	// CAFile is an optional path to a PEM root CA bundle for TLS pinning
	// (e.g. Caddy's exported "tls internal" root CA). InsecureSkipVerify is
	// never enabled.
	CAFile string

	// Timeout is the per-request HTTP client timeout (defaults to 30s if <= 0).
	Timeout time.Duration

	// DrainTimeout bounds how long in-flight HTTP requests may finish after
	// Duration expires (defaults to min(Timeout, 5s) if <= 0).
	DrainTimeout time.Duration

	// Corpus provides seeded active users and canary credentials. Optional for
	// anonymous workloads when SkipCanary is true.
	Corpus *Corpus

	// Anonymous bypasses Zipf user selection and per-user exclusivity tracking,
	// setting vu.UserIdx = -1 and rotating RFC 2544 IPs.
	Anonymous bool

	// WorkingSetSize optionally restricts active cohort sampling to the first
	// WorkingSetSize entries of Corpus.ActiveIndices (useful for eviction
	// thrash working-set sweeps). 0 uses the entire ActiveIndices cohort.
	WorkingSetSize int

	// ZipfS is the Zipf skew exponent over active users (defaults to 0.8 if <= 0).
	ZipfS float64

	// AllowSameUserConcurrency disables the <= 1 in-flight session/request per
	// user guard (strictly for the explicitly labeled adversarial same-user
	// concurrency micro-scenario).
	AllowSameUserConcurrency bool

	// ThinkSampler overrides the default lognormal think-time sampler
	// (median 6s, sigma 0.5, clamped [3s, 20s]).
	ThinkSampler *LognormalThinkSampler

	// DisableThink skips think-time pauses between requests within a session.
	DisableThink bool

	// MinUserInterval overrides the per-user minimum spacing between consecutive
	// requests (enforced across both intra-session steps and cross-session
	// user eligibility, even when DisableThink is true):
	//   - 0 (default): enforces MinPerUserInterval (2s) in ModeSession (unless
	//     AllowSameUserConcurrency is true); disabled in ModeClosed
	//   - > 0: enforces this custom per-user spacing in both ModeSession and ModeClosed
	//   - < 0: disables the per-user cap (intended only for fast synthetic tests)
	MinUserInterval time.Duration

	// IPPoolSize optionally caps the number of distinct RFC 2544 IPs used
	// (modulo IPPoolSize), enabling 1k vs 20k ipLimiter contention sweeps.
	// 0 uses full user-indexed / rotating RFC 2544 addresses.
	IPPoolSize int

	// Seed seeds the deterministic Poisson scheduler and per-VU PRNGs.
	Seed uint64

	// SkipCanary skips the pre-run GET /settings canary handshake ONLY when no
	// canary credentials are present in Corpus (intended strictly for anonymous
	// or synthetic unit tests without a seeded HashBooks corpus). When Corpus
	// carries canary credentials, the canary handshake is always mandatory.
	SkipCanary bool

	// Allow429 marks HTTP 429 responses as expected across the entire run so
	// they do not trigger the >0.5% unexpected-429 validity failure.
	Allow429 bool

	// Interval sets the periodic delta snapshot cadence (defaults to 1s if <= 0).
	Interval time.Duration

	// JSONLPath, if non-empty, writes 1s IntervalSnapshot lines ("kind":"interval")
	// and the final RunResult ("kind":"summary") to this file.
	JSONLPath string

	// OnInterval is an optional callback invoked after each periodic interval
	// snapshot is aggregated.
	OnInterval func(IntervalSnapshot)
}

// StatusCounts records exact HTTP outcome counts across a route or entire run.
type StatusCounts struct {
	Total          uint64 `json:"total"`
	Status2xx      uint64 `json:"status_2xx"`
	Status3xx      uint64 `json:"status_3xx"`
	Status4xx      uint64 `json:"status_4xx"`
	Status429      uint64 `json:"status_429"`
	Unexpected429  uint64 `json:"unexpected_429"`
	Status5xx      uint64 `json:"status_5xx"`
	ExpectMismatch uint64 `json:"expect_mismatch"`
	AppErrors      uint64 `json:"app_errors"`
	Errors         uint64 `json:"errors"`
	BytesRead      uint64 `json:"bytes_read"`
}

func (s *StatusCounts) add(other StatusCounts) {
	s.Total += other.Total
	s.Status2xx += other.Status2xx
	s.Status3xx += other.Status3xx
	s.Status4xx += other.Status4xx
	s.Status429 += other.Status429
	s.Unexpected429 += other.Unexpected429
	s.Status5xx += other.Status5xx
	s.ExpectMismatch += other.ExpectMismatch
	s.AppErrors += other.AppErrors
	s.Errors += other.Errors
	s.BytesRead += other.BytesRead
}

// RouteMetrics groups status counts and all three latency dimensions for one
// logical route.
type RouteMetrics struct {
	Status  StatusCounts   `json:"status"`
	Latency LatencySummary `json:"latency"`
}

// IntervalSnapshot is emitted once per DriverConfig.Interval to results.jsonl
// ("kind":"interval") for UTC timestamp alignment with telemetry.jsonl.
type IntervalSnapshot struct {
	Kind                string                  `json:"kind"`
	TS                  string                  `json:"ts"`
	ElapsedSec          float64                 `json:"elapsed_sec"`
	IntervalSec         float64                 `json:"interval_sec"`
	RPS                 float64                 `json:"rps"`
	InflightReqs        int64                   `json:"inflight_reqs"`
	ActiveSessions      int64                   `json:"active_sessions"`
	SkippedBusyUsers    uint64                  `json:"skipped_busy_users"`
	DroppedBusySessions uint64                  `json:"dropped_busy_sessions,omitempty"`
	DroppedMaxInflight  uint64                  `json:"dropped_max_inflight"`
	RequestsCanceled    uint64                  `json:"requests_canceled,omitempty"`
	Status              StatusCounts            `json:"status"`
	Overall             LatencySummary          `json:"overall"`
	ThinkLag            HistogramSummary        `json:"think_lag"`
	Routes              map[string]RouteMetrics `json:"routes,omitempty"`
}

// RunResult is the complete summary of a RunHTTP execution and is written as
// the final ("kind":"summary") line of results.jsonl.
//
// Latency definitions:
//   - Overall.Service / Routes[r].Latency.Service: actual HTTP round-trip from
//     request send until response body is fully drained and closed.
//   - Overall.Session / Routes[r].Latency.Session: per-request end-to-end
//     latency from scheduled dispatch origin to full response body drain/close
//     (includes dispatch lag + request preparation + HTTP round-trip). In
//     ModeClosed (no scheduler), Session equals Service.
//   - Overall.DispatchLag / Routes[r].Latency.DispatchLag: open-loop session
//     arrival dispatch lag (reqStart - scheduledStart, measured immediately
//     before client.Do so workload generation, CSRF signing, multipart encoding,
//     and request construction are included; checked against the exact >1ms p99
//     validity gate).
//   - ThinkLag: post-think wakeup dispatch lag for intra-session steps (kept
//     separate from DispatchLag so think-time wakeups never dilute open-loop
//     session arrival lag).
//   - SessionDuration: total wall-clock duration of completed multi-step
//     sessions in ModeSession (from scheduled session arrival to completion of
//     the final request in the session).
type RunResult struct {
	Kind                string                  `json:"kind"`
	TS                  string                  `json:"ts"`
	StartedAt           string                  `json:"started_at"`
	EndedAt             string                  `json:"ended_at"`
	Mode                DriverMode              `json:"mode"`
	BaseURL             string                  `json:"base_url"`
	DurationSec         float64                 `json:"duration_sec"`
	RPS                 float64                 `json:"rps"`
	Status              StatusCounts            `json:"status"`
	Overall             LatencySummary          `json:"overall"`
	ThinkLag            HistogramSummary        `json:"think_lag"`
	ArrivalLagTotal     uint64                  `json:"arrival_lag_total,omitempty"`
	ArrivalLagOver1ms   uint64                  `json:"arrival_lag_over_1ms,omitempty"`
	SessionDuration     HistogramSummary        `json:"session_duration"`
	Routes              map[string]RouteMetrics `json:"routes"`
	SessionsOffered     uint64                  `json:"sessions_offered"`
	SessionsAdmitted    uint64                  `json:"sessions_admitted"`
	SessionsStarted     uint64                  `json:"sessions_started"`
	SessionsCompleted   uint64                  `json:"sessions_completed"`
	RequestsDispatched  uint64                  `json:"requests_dispatched"`
	RequestsCompleted   uint64                  `json:"requests_completed"`
	RequestsCanceled    uint64                  `json:"requests_canceled"`
	SkippedBusyUsers    uint64                  `json:"skipped_busy_users"`
	DroppedBusySessions uint64                  `json:"dropped_busy_sessions"`
	DroppedMaxInflight  uint64                  `json:"dropped_max_inflight"`
	Unexpected429Pct    float64                 `json:"unexpected_429_pct"`
	Valid               bool                    `json:"valid"`
	InvalidReasons      []string                `json:"invalid_reasons,omitempty"`
}

// Gate429Result reports the outcome of the S0 rate-limit sanity gate
// (RunGate429).
type Gate429Result struct {
	BaseURL         string        `json:"base_url"`
	Path            string        `json:"path"`
	Phase1IP        string        `json:"phase1_ip"`
	Phase1Requests  int           `json:"phase1_requests"`
	First429At      int           `json:"first_429_at"`
	First429Elapsed time.Duration `json:"first_429_elapsed"`
	Phase1Elapsed   time.Duration `json:"phase1_elapsed"`
	Phase1Count429  int           `json:"phase1_count_429"`
	Phase1Count5xx  int           `json:"phase1_count_5xx"`
	Phase1Errors    int           `json:"phase1_errors"`
	Phase2Requests  int           `json:"phase2_requests"`
	Phase2Elapsed   time.Duration `json:"phase2_elapsed"`
	Phase2Count429  int           `json:"phase2_count_429"`
	Phase2Count5xx  int           `json:"phase2_count_5xx"`
	Phase2Errors    int           `json:"phase2_errors"`
	Passed          bool          `json:"passed"`
	FailureReasons  []string      `json:"failure_reasons,omitempty"`
}

// ValidateBaseURL parses and validates the target base URL, unconditionally
// refusing numeric port 443 (explicit ":443", zero-padded ":0443", or implicit
// default port on "https://") so hb-load can never accidentally target
// production HTTPS.
func ValidateBaseURL(rawURL string) (normalized string, isHTTPS bool, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false, errors.New("http_driver: BaseURL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false, fmt.Errorf("http_driver: invalid BaseURL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false, fmt.Errorf("http_driver: BaseURL %q must use http or https scheme", rawURL)
	}
	if u.Hostname() == "" {
		return "", false, fmt.Errorf("http_driver: BaseURL %q is missing a host", rawURL)
	}
	portStr := u.Port()
	var portNum int
	if portStr == "" {
		if scheme == "https" {
			portNum = 443
		} else {
			portNum = 80
		}
	} else {
		for i := range len(portStr) {
			if portStr[i] < '0' || portStr[i] > '9' {
				return "", false, fmt.Errorf("http_driver: invalid port %q in BaseURL %q", portStr, rawURL)
			}
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p <= 0 || p > 65535 {
			return "", false, fmt.Errorf("http_driver: invalid port %q in BaseURL %q", portStr, rawURL)
		}
		portNum = p
	}
	if portNum == 443 {
		return "", false, fmt.Errorf("http_driver: refusing BaseURL %q: port 443 is forbidden", rawURL)
	}
	normalized = strings.TrimRight(u.String(), "/")
	return normalized, scheme == "https", nil
}

// WriteRunResultJSONL encodes res as a single compact JSON line terminated by
// '\n'.
func WriteRunResultJSONL(w io.Writer, res *RunResult) error {
	if res == nil {
		return errors.New("http_driver: cannot write nil RunResult")
	}
	if res.Kind == "" {
		cp := *res
		cp.Kind = "summary"
		res = &cp
	}
	b, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("http_driver: marshal RunResult: %w", err)
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// ---------------------------------------------------------------------------
// TLS & HTTP Client Pool
// ---------------------------------------------------------------------------

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func loadRootCAs(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("http_driver: read --ca-file %q: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("http_driver: no valid PEM certificates found in %q", caFile)
	}
	return pool, nil
}

type clientPool struct {
	clients    []*http.Client
	transports []*http.Transport
}

func newClientPool(cfg DriverConfig, isHTTPS bool, singleClient bool) (*clientPool, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}

	rootPool, err := loadRootCAs(cfg.CAFile)
	if err != nil {
		return nil, err
	}

	sessionCache := tls.NewLRUClientSessionCache(defaultTLSSessionCache)
	var baseTLS *tls.Config
	if isHTTPS || rootPool != nil {
		baseTLS = &tls.Config{
			RootCAs:            rootPool,
			ClientSessionCache: sessionCache,
			MinVersion:         tls.VersionTLS12,
		}
		if cfg.DisableHTTP2 {
			baseTLS.NextProtos = []string{"http/1.1"}
		}
	}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	// Single-client fast path (used by canary check and S0 429 gate).
	if singleClient {
		tr := buildTransport(dialer, baseTLS, isHTTPS, cfg.DisableHTTP2, cfg.DisableCompression, 4)
		return &clientPool{
			clients:    []*http.Client{buildClient(tr, timeout)},
			transports: []*http.Transport{tr},
		}, nil
	}

	// Multi-conn HTTP/2 mode: allocate 1 independent http.Transport per conn
	// slot sharing the LRU TLS ClientSessionCache so Go does not collapse all
	// VUs onto a single TCP/TLS socket.
	multiH2 := isHTTPS && !cfg.DisableHTTP2 && (cfg.H2MultiConn || cfg.Conns > 1)
	if multiH2 {
		n := cfg.Conns
		if n <= 0 {
			if cfg.Mode == ModeClosed {
				n = max(cfg.Workers, 1)
			} else {
				n = max(cfg.MaxInflight, 64)
			}
		}
		clients := make([]*http.Client, n)
		transports := make([]*http.Transport, n)
		for i := range n {
			var tlsCfg *tls.Config
			if baseTLS != nil {
				tlsCfg = baseTLS.Clone()
			}
			tr := buildTransport(dialer, tlsCfg, true, false, cfg.DisableCompression, 2)
			transports[i] = tr
			clients[i] = buildClient(tr, timeout)
		}
		return &clientPool{
			clients:    clients,
			transports: transports,
		}, nil
	}

	// Shared transport mode (HTTP/1.1 or single-conn H2).
	poolSize := cfg.Conns
	if poolSize <= 0 {
		if cfg.Mode == ModeClosed {
			poolSize = max(cfg.Workers, 1)
		} else {
			poolSize = cfg.MaxInflight
			if poolSize <= 0 {
				poolSize = defaultMaxInflight
			}
		}
	}
	tr := buildTransport(dialer, baseTLS, isHTTPS, cfg.DisableHTTP2, cfg.DisableCompression, poolSize)
	return &clientPool{
		clients:    []*http.Client{buildClient(tr, timeout)},
		transports: []*http.Transport{tr},
	}, nil
}

func buildTransport(
	dialer *net.Dialer,
	tlsCfg *tls.Config,
	isHTTPS bool,
	disableHTTP2 bool,
	disableCompression bool,
	poolSize int,
) *http.Transport {
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     isHTTPS && !disableHTTP2,
		MaxIdleConns:          poolSize,
		MaxIdleConnsPerHost:   poolSize,
		MaxConnsPerHost:       poolSize,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    disableCompression,
	}
	if disableHTTP2 {
		// Non-nil empty TLSNextProto is the documented stdlib switch to
		// completely disable HTTP/2 ALPN upgrade.
		tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	}
	return tr
}

func buildClient(tr *http.Transport, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: noRedirect,
		Jar:           nil, // Manual Cookie header only; zero jar lock contention or cross-user leakage.
	}
}

func (p *clientPool) clientFor(slot uint64) *http.Client {
	if len(p.clients) == 1 {
		return p.clients[0]
	}
	return p.clients[slot%uint64(len(p.clients))]
}

func (p *clientPool) closeIdleConnections() {
	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}
}

// ---------------------------------------------------------------------------
// Pre-Flight Safety Gates: Canary Handshake & S0 429 Sanity Gate
// ---------------------------------------------------------------------------

// RunCanaryCheck verifies that GET <BaseURL>/settings authenticated with the
// corpus canary session cookie returns HTTP 200 and contains the canary handle.
// Refuses port 443 unconditionally.
func RunCanaryCheck(ctx context.Context, cfg DriverConfig) error {
	baseURL, isHTTPS, err := ValidateBaseURL(cfg.BaseURL)
	if err != nil {
		return err
	}
	if cfg.Corpus == nil {
		return errors.New("http_driver: canary check requires non-nil Corpus (or set SkipCanary for anonymous tests)")
	}
	if cfg.Corpus.Canary.SessionToken == "" || cfg.Corpus.Canary.Handle == "" {
		return errors.New("http_driver: corpus canary account is missing SessionToken or Handle")
	}

	pool, err := newClientPool(cfg, isHTTPS, true)
	if err != nil {
		return err
	}
	defer pool.closeIdleConnections()

	return runCanaryWithClient(ctx, pool.clients[0], baseURL, cfg.Corpus)
}

func runCanaryWithClient(ctx context.Context, client *http.Client, baseURL string, corpus *Corpus) error {
	if corpus == nil {
		return errors.New("http_driver: canary check requires non-nil Corpus (or set SkipCanary for anonymous tests)")
	}
	if corpus.Canary.SessionToken == "" || corpus.Canary.Handle == "" {
		return errors.New("http_driver: corpus canary account is missing SessionToken or Handle")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/settings", nil)
	if err != nil {
		return fmt.Errorf("http_driver: canary build request: %w", err)
	}
	req.Header.Set("Cookie", corpus.SessionCookieName()+"="+corpus.Canary.SessionToken)
	req.Header.Set("X-Forwarded-For", RFC2544IP(canaryIPIndex))

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("http_driver: canary GET /settings failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var bodyBuf []byte
	bodyBuf, _, readErr := readBoundedAndDrain(resp.Body, bodyBuf, 512<<10)
	if readErr != nil {
		return fmt.Errorf("http_driver: canary read response body: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		loc := resp.Header.Get("Location")
		if loc != "" {
			return fmt.Errorf("http_driver: canary GET /settings returned HTTP %d (Location: %q; check cookie name %q vs server -insecure-http)",
				resp.StatusCode, loc, corpus.SessionCookieName())
		}
		return fmt.Errorf("http_driver: canary GET /settings returned HTTP %d (expected 200)", resp.StatusCode)
	}
	if !bytes.Contains(bodyBuf, []byte(corpus.Canary.Handle)) {
		return fmt.Errorf("http_driver: canary GET /settings returned 200 but body did not contain canary handle %q", corpus.Canary.Handle)
	}
	return nil
}

func corpusHasCanary(corpus *Corpus) bool {
	return corpus != nil && (corpus.Canary.SessionToken != "" || corpus.Canary.Handle != "")
}

// RunGate429 executes the S0 rate-limit and X-Forwarded-For sanity gate:
//   - Phase 1: 100 sequential GET / requests from 1 RFC 2544 IP (198.18.0.1)
//     must hit HTTP 429 (first 429 expected around request #61, accounting for
//     20 req/s bucket refill during elapsed time) with zero 5xx/transport errors.
//   - Phase 2: 100 GET / requests from 100 distinct RFC 2544 IPs
//     (RFC2544IP(1000..1099)) must return 0 429s, 0 5xxs, and 0 errors.
//
// Refuses port 443 unconditionally and enforces the pre-flight canary check
// whenever cfg.Corpus is supplied (cannot be bypassed when corpus carries
// canary credentials). Returns both the populated Gate429Result and a non-nil
// error if the gate fails.
func RunGate429(ctx context.Context, cfg DriverConfig) (*Gate429Result, error) {
	baseURL, isHTTPS, err := ValidateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	pool, err := newClientPool(cfg, isHTTPS, true)
	if err != nil {
		return nil, err
	}
	defer pool.closeIdleConnections()

	client := pool.clients[0]

	// Run mandatory canary handshake whenever a corpus is supplied (never
	// bypassed when canary credentials are present).
	if cfg.Corpus != nil && (!cfg.SkipCanary || corpusHasCanary(cfg.Corpus)) {
		if err := runCanaryWithClient(ctx, client, baseURL, cfg.Corpus); err != nil {
			return nil, err
		}
	}
	const gatePath = "/"
	phase1IP := RFC2544IP(gate429Phase1IPIndex)

	res := &Gate429Result{
		BaseURL:        baseURL,
		Path:           gatePath,
		Phase1IP:       phase1IP,
		Phase1Requests: gate429Phase1Count,
		Phase2Requests: gate429Phase2Count,
		Passed:         true,
	}

	// Phase 1: 100 sequential requests from a single RFC 2544 IP.
	p1Start := time.Now()
	for i := 1; i <= gate429Phase1Count; i++ {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		status, reqErr := doSimpleDrainGet(ctx, client, baseURL+gatePath, phase1IP)
		if reqErr != nil {
			res.Phase1Errors++
			continue
		}
		if status == http.StatusTooManyRequests {
			res.Phase1Count429++
			if res.First429At == 0 {
				res.First429At = i
				res.First429Elapsed = time.Since(p1Start)
			}
		} else if status >= 500 && status <= 599 {
			res.Phase1Count5xx++
		}
	}
	res.Phase1Elapsed = time.Since(p1Start)

	// Phase 2: 100 requests from 100 distinct RFC 2544 IPs.
	p2Start := time.Now()
	for i := range gate429Phase2Count {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		ip := RFC2544IP(gate429Phase2IPStart + uint32(i))
		status, reqErr := doSimpleDrainGet(ctx, client, baseURL+gatePath, ip)
		if reqErr != nil {
			res.Phase2Errors++
			continue
		}
		if status == http.StatusTooManyRequests {
			res.Phase2Count429++
		} else if status >= 500 && status <= 599 {
			res.Phase2Count5xx++
		}
	}
	res.Phase2Elapsed = time.Since(p2Start)

	// Evaluate Phase 1 verdict.
	if res.Phase1Errors > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("phase1: %d transport errors", res.Phase1Errors))
	}
	if res.Phase1Count5xx > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("phase1: %d 5xx responses", res.Phase1Count5xx))
	}
	if res.Phase1Count429 == 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("phase1: observed 0 HTTP 429s across %d sequential requests from %s in %v (rate limiter disabled or RTT too high for 20/s refill)",
				res.Phase1Requests, phase1IP, res.Phase1Elapsed.Round(time.Millisecond)))
	} else {
		// Expected first 429 is around request #61 (burst 60 + ~20/s refill).
		refillSlack := int(math.Ceil(25.0 * res.First429Elapsed.Seconds()))
		maxExpected := gate429MaxFirstIdxBase + refillSlack
		if res.First429At < gate429MinFirstIdx || res.First429At > maxExpected {
			res.Passed = false
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("phase1: first 429 occurred at request #%d (elapsed %v), outside expected [%d, %d]",
					res.First429At, res.First429Elapsed.Round(time.Millisecond), gate429MinFirstIdx, maxExpected))
		}
	}

	// Evaluate Phase 2 verdict.
	if res.Phase2Errors > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("phase2: %d transport errors", res.Phase2Errors))
	}
	if res.Phase2Count429 > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("phase2: observed %d HTTP 429s across %d distinct RFC 2544 IPs (check -trust-proxy and X-Forwarded-For forwarding)",
				res.Phase2Count429, res.Phase2Requests))
	}
	if res.Phase2Count5xx > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("phase2: %d 5xx responses", res.Phase2Count5xx))
	}

	if !res.Passed {
		return res, fmt.Errorf("http_driver: S0 429 gate failed: %s", strings.Join(res.FailureReasons, "; "))
	}
	return res, nil
}

func doSimpleDrainGet(ctx context.Context, client *http.Client, targetURL, xff string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, drainErr := drainBody(resp.Body)
	if drainErr != nil {
		return resp.StatusCode, drainErr
	}
	return resp.StatusCode, nil
}

// ---------------------------------------------------------------------------
// Sharded Low-Contention Metrics Aggregation (O(1) Double-Buffer Swap)
// ---------------------------------------------------------------------------

type routeAgg struct {
	status StatusCounts
	lat    *LatencySet
}

func newRouteAgg() *routeAgg {
	return &routeAgg{lat: NewLatencySet()}
}

func (r *routeAgg) reset() {
	r.status = StatusCounts{}
	r.lat.Reset()
}

func (r *routeAgg) merge(other *routeAgg) {
	if other == nil || other.status.Total == 0 && other.lat.DispatchLag.Count() == 0 {
		return
	}
	r.status.add(other.status)
	_ = r.lat.Merge(other.lat)
}

type lagKind uint8

const (
	lagNone lagKind = iota
	lagArrival
	lagThink
)

func measureLag(scheduledStart time.Time, kind lagKind, actualStart time.Time) time.Duration {
	if kind == lagNone || scheduledStart.IsZero() {
		return 0
	}
	return max(actualStart.Sub(scheduledStart), 0)
}

type shardData struct {
	overall           routeAgg
	routes            map[string]*routeAgg
	thinkLag          *Histogram
	sessionDuration   *Histogram
	arrivalLagTotal   uint64
	arrivalLagOver1ms uint64
	sessionsStarted   uint64
	sessionsDone      uint64
}

func newShardData() *shardData {
	return &shardData{
		overall:         routeAgg{lat: NewLatencySet()},
		routes:          make(map[string]*routeAgg, 16),
		thinkLag:        NewHistogram(),
		sessionDuration: NewHistogram(),
	}
}

func (s *shardData) ensureRoute(route string) *routeAgg {
	ra, ok := s.routes[route]
	if !ok {
		ra = newRouteAgg()
		s.routes[route] = ra
	}
	return ra
}

func (s *shardData) reset() {
	s.overall.reset()
	for _, ra := range s.routes {
		ra.reset()
	}
	s.thinkLag.Reset()
	s.sessionDuration.Reset()
	s.arrivalLagTotal = 0
	s.arrivalLagOver1ms = 0
	s.sessionsStarted = 0
	s.sessionsDone = 0
}

func (s *shardData) mergeFrom(other *shardData) {
	s.overall.merge(&other.overall)
	for route, ra := range other.routes {
		if ra.status.Total == 0 && ra.lat.DispatchLag.Count() == 0 {
			continue
		}
		dst := s.ensureRoute(route)
		dst.merge(ra)
	}
	_ = s.thinkLag.Merge(other.thinkLag)
	_ = s.sessionDuration.Merge(other.sessionDuration)
	s.arrivalLagTotal += other.arrivalLagTotal
	s.arrivalLagOver1ms += other.arrivalLagOver1ms
	s.sessionsStarted += other.sessionsStarted
	s.sessionsDone += other.sessionsDone
}

type statsShard struct {
	mu     sync.Mutex
	active *shardData
	spare  *shardData
}

func newStatsShards(count int) []*statsShard {
	shards := make([]*statsShard, count)
	for i := range count {
		shards[i] = &statsShard{
			active: newShardData(),
			spare:  newShardData(),
		}
	}
	return shards
}

func (s *statsShard) recordRequest(
	route string,
	statusCode int,
	allow429 bool,
	expectStatus uint16,
	isErr bool,
	appErr bool,
	bytesRead uint64,
	serviceDur time.Duration,
	sessionDur time.Duration,
	dispatchLag time.Duration,
	kind lagKind,
) {
	s.mu.Lock()
	d := s.active
	ra := d.ensureRoute(route)
	isArrival := kind == lagArrival
	applyReqSample(&d.overall, statusCode, allow429, expectStatus, isErr, appErr, bytesRead, serviceDur, sessionDur, dispatchLag, isArrival)
	applyReqSample(ra, statusCode, allow429, expectStatus, isErr, appErr, bytesRead, serviceDur, sessionDur, dispatchLag, isArrival)
	switch kind {
	case lagArrival:
		d.arrivalLagTotal++
		if dispatchLag > maxDispatchLagP99 {
			d.arrivalLagOver1ms++
		}
	case lagThink:
		d.thinkLag.Record(dispatchLag)
	}
	s.mu.Unlock()
}

func applyReqSample(
	dst *routeAgg,
	statusCode int,
	allow429 bool,
	expectStatus uint16,
	isErr bool,
	appErr bool,
	bytesRead uint64,
	serviceDur time.Duration,
	sessionDur time.Duration,
	dispatchLag time.Duration,
	recordDispatchLag bool,
) {
	dst.status.Total++
	dst.status.BytesRead += bytesRead
	dst.lat.Service.Record(serviceDur)
	dst.lat.Session.Record(sessionDur)
	if recordDispatchLag {
		dst.lat.DispatchLag.Record(dispatchLag)
	}
	if isErr {
		dst.status.Errors++
		return
	}
	switch {
	case statusCode >= 200 && statusCode <= 299:
		dst.status.Status2xx++
	case statusCode >= 300 && statusCode <= 399:
		dst.status.Status3xx++
	case statusCode >= 400 && statusCode <= 499:
		dst.status.Status4xx++
		if statusCode == http.StatusTooManyRequests {
			dst.status.Status429++
			if !allow429 {
				dst.status.Unexpected429++
			}
		}
	case statusCode >= 500 && statusCode <= 599:
		dst.status.Status5xx++
	}
	if expectStatus != 0 && statusCode != int(expectStatus) {
		dst.status.ExpectMismatch++
	}
	if appErr {
		dst.status.AppErrors++
	}
}

func (s *statsShard) recordSessionStart() {
	s.mu.Lock()
	s.active.sessionsStarted++
	s.mu.Unlock()
}

func (s *statsShard) recordSessionComplete(dur time.Duration) {
	s.mu.Lock()
	s.active.sessionsDone++
	s.active.sessionDuration.Record(dur)
	s.mu.Unlock()
}

// swapAndDrain swaps active/spare under a ~5 ns lock, merges the drained data
// into intervalDst and totalDst, and resets the spare buffer for the next tick.
func (s *statsShard) swapAndDrain(intervalDst, totalDst *shardData) {
	s.mu.Lock()
	s.active, s.spare = s.spare, s.active
	drained := s.spare
	s.mu.Unlock()

	if intervalDst != nil {
		intervalDst.mergeFrom(drained)
	}
	if totalDst != nil {
		totalDst.mergeFrom(drained)
	}
	drained.reset()
}

// ---------------------------------------------------------------------------
// HTTP Load Driver Core
// ---------------------------------------------------------------------------

type httpDriver struct {
	cfg             DriverConfig
	mode            DriverMode
	baseURL         string
	workload        Workload
	respValidator   ResponseValidator
	clients         *clientPool
	shards          []*statsShard
	thinkSampler    *LognormalThinkSampler
	epoch           time.Time
	minUserInterval time.Duration

	// Cohort sampling & per-user guards indexed by Corpus.Users index
	// (nil when Anonymous or no active users).
	cohort       []uint32
	zipf         *ZipfSampler
	inWorkingSet []bool
	userBusy     []atomic.Bool
	nextEligible []atomic.Int64 // monotonic nanoseconds offset from epoch

	// Runtime counters.
	inflightReqs        atomic.Int64
	activeSessions      atomic.Int64
	sessionsOffered     atomic.Uint64
	sessionsAdmitted    atomic.Uint64
	requestsDispatched  atomic.Uint64
	requestsCompleted   atomic.Uint64
	requestsCanceled    atomic.Uint64
	skippedBusyUsers    atomic.Uint64
	droppedBusySessions atomic.Uint64
	droppedMaxInflight  atomic.Uint64

	vuPool sync.Pool
}

// RunHTTP executes an HTTP load test according to cfg and workload.
//
// Safety gates enforced automatically:
//   - Refuses numeric port 443 unconditionally.
//   - Runs the GET /settings canary handshake before starting load whenever
//     canary credentials are present in Corpus (or whenever SkipCanary is false).
//   - Marks RunResult.Valid = false if zero requests complete, if any 5xx,
//     transport/workload error, application error, status mismatch, or drain
//     cancellation occurs, if unexpected 429s exceed 0.5% (unless cfg.Allow429
//     is true), if dropped arrivals exceed 0.5% of offered sessions, or if
//     exact open-loop arrival dispatch lag exceeds 1 ms at p99.
func RunHTTP(ctx context.Context, cfg DriverConfig, workload Workload) (*RunResult, error) {
	if workload == nil {
		return nil, errors.New("http_driver: workload is required")
	}
	baseURL, isHTTPS, err := ValidateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	mode := cfg.Mode
	if mode == "" {
		mode = ModeSession
	}
	if mode != ModeSession && mode != ModeClosed {
		return nil, fmt.Errorf("http_driver: unsupported mode %q (expected %q or %q)", mode, ModeSession, ModeClosed)
	}
	if mode == ModeSession && (cfg.SessionRate <= 0 || math.IsNaN(cfg.SessionRate) || math.IsInf(cfg.SessionRate, 0)) {
		return nil, fmt.Errorf("http_driver: SessionRate must be finite and > 0 in session mode, got %v", cfg.SessionRate)
	}

	reqsPerSession := cfg.ReqsPerSession
	if reqsPerSession <= 0 {
		reqsPerSession = defaultReqsPerSession
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = 1
	}
	maxInflight := cfg.MaxInflight
	if maxInflight <= 0 {
		maxInflight = max(defaultMaxInflight, cfg.Conns)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = min(timeout, defaultDrainTimeout)
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultReportInterval
	}
	zipfS := cfg.ZipfS
	if zipfS <= 0 {
		zipfS = defaultZipfS
	}

	// Effective per-user minimum interval (enforced intra-session and across
	// session boundaries in ModeSession even when DisableThink is true; only
	// MinUserInterval < 0 disables it). In ModeClosed, respect it only when
	// MinUserInterval > 0 is explicitly requested so closed throughput sweeps
	// cannot deadlock or stall on small corpora.
	var minUserInterval time.Duration
	if mode == ModeSession {
		if cfg.MinUserInterval > 0 {
			minUserInterval = cfg.MinUserInterval
		} else if cfg.MinUserInterval == 0 && !cfg.AllowSameUserConcurrency {
			minUserInterval = MinPerUserInterval
		}
	} else if cfg.MinUserInterval > 0 {
		minUserInterval = cfg.MinUserInterval
	}

	// Build cohort, Zipf sampler, and per-user reservation/spacing arrays
	// indexed by actual Corpus.Users index (not cohort slot).
	var cohort []uint32
	var zipf *ZipfSampler
	var inWorkingSet []bool
	var userBusy []atomic.Bool
	var nextEligible []atomic.Int64
	if !cfg.Anonymous && cfg.Corpus != nil && len(cfg.Corpus.Users) > 0 {
		if len(cfg.Corpus.ActiveIndices) > 0 {
			cohort = cfg.Corpus.ActiveIndices
			if cfg.WorkingSetSize > 0 && cfg.WorkingSetSize < len(cohort) {
				cohort = cohort[:cfg.WorkingSetSize]
			}
			zipf, err = NewZipfSampler(len(cohort), zipfS)
			if err != nil {
				return nil, fmt.Errorf("http_driver: build Zipf sampler: %w", err)
			}
			inWorkingSet = make([]bool, len(cfg.Corpus.Users))
			for _, idx := range cohort {
				if int(idx) < len(inWorkingSet) {
					inWorkingSet[idx] = true
				}
			}
		}
		if !cfg.AllowSameUserConcurrency {
			userBusy = make([]atomic.Bool, len(cfg.Corpus.Users))
		}
		if minUserInterval > 0 {
			nextEligible = make([]atomic.Int64, len(cfg.Corpus.Users))
		}
	}

	thinkSampler := cfg.ThinkSampler
	if thinkSampler == nil && !cfg.DisableThink && mode == ModeSession && reqsPerSession > 1 {
		thinkSampler = NewDefaultThinkSampler()
	}

	// Build HTTP client pool (including --ca-file TLS pinning).
	effCfg := cfg
	effCfg.Mode = mode
	effCfg.ReqsPerSession = reqsPerSession
	effCfg.Workers = workers
	effCfg.MaxInflight = maxInflight
	effCfg.Timeout = timeout
	effCfg.DrainTimeout = drainTimeout
	effCfg.Interval = interval
	effCfg.ZipfS = zipfS

	pool, err := newClientPool(effCfg, isHTTPS, false)
	if err != nil {
		return nil, err
	}
	defer pool.closeIdleConnections()

	// Mandatory pre-flight canary handshake (aborts before starting any load).
	// Never bypassed when Corpus carries canary credentials.
	if !cfg.SkipCanary || corpusHasCanary(cfg.Corpus) {
		if cfg.Corpus == nil {
			return nil, errors.New("http_driver: canary check requires Corpus (set SkipCanary: true only for anonymous/synthetic runs)")
		}
		if err := runCanaryWithClient(ctx, pool.clients[0], baseURL, cfg.Corpus); err != nil {
			return nil, err
		}
	}

	// Open optional results.jsonl writer before starting load so permission/path
	// errors fail fast.
	var jsonlFile *os.File
	var jsonlBuf *bufio.Writer
	if cfg.JSONLPath != "" {
		jsonlFile, err = os.Create(cfg.JSONLPath)
		if err != nil {
			return nil, fmt.Errorf("http_driver: create JSONL %q: %w", cfg.JSONLPath, err)
		}
		jsonlBuf = bufio.NewWriterSize(jsonlFile, 32<<10)
		defer func() {
			if jsonlFile != nil {
				_ = jsonlBuf.Flush()
				_ = jsonlFile.Close()
			}
		}()
	}

	startWall := time.Now().UTC()
	epoch := time.Now()

	respValidator, _ := workload.(ResponseValidator)
	numShards := min(max(runtime.GOMAXPROCS(0)*2, 16), 64)
	d := &httpDriver{
		cfg:             effCfg,
		mode:            mode,
		baseURL:         baseURL,
		workload:        workload,
		respValidator:   respValidator,
		clients:         pool,
		shards:          newStatsShards(numShards),
		thinkSampler:    thinkSampler,
		epoch:           epoch,
		minUserInterval: minUserInterval,
		cohort:          cohort,
		zipf:            zipf,
		inWorkingSet:    inWorkingSet,
		userBusy:        userBusy,
		nextEligible:    nextEligible,
	}
	d.vuPool.New = func() any {
		vu := &VUState{
			Scratch:       make([]byte, 0, defaultScratchCap),
			RespScratch:   make([]byte, 0, 1024),
			extraReserved: make([]int, 0, 4),
		}
		vu.RNG = rand.New(&vu.pcg)
		return vu
	}

	// Strictly separate dispatchCtx (stops scheduling/starting new requests on
	// cfg.Duration deadline or caller ctx cancellation) from reqCtx (cancels
	// in-flight HTTP requests only after DrainTimeout once dispatch has stopped).
	var dispatchCtx context.Context
	var cancelDispatch context.CancelFunc
	var endTime time.Time
	hasDeadline := effCfg.Duration > 0
	if hasDeadline {
		endTime = epoch.Add(effCfg.Duration)
		dispatchCtx, cancelDispatch = context.WithDeadline(ctx, endTime)
	} else {
		dispatchCtx, cancelDispatch = context.WithCancel(ctx)
	}
	defer cancelDispatch()

	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	// Periodic interval reporter goroutine.
	totalAgg := newShardData()
	intervalAgg := newShardData()
	reporterDone := make(chan error, 1)
	stopReporter := make(chan struct{})
	go func() {
		reporterDone <- d.runReporter(epoch, interval, stopReporter, intervalAgg, totalAgg, jsonlBuf)
	}()

	// Execute load according to mode; both modes block until dispatch stops
	// (Duration expires or caller ctx is cancelled) before drain begins.
	var wg sync.WaitGroup
	if mode == ModeSession {
		d.runSessionScheduler(dispatchCtx, reqCtx, epoch, endTime, hasDeadline, &wg)
	} else {
		d.runClosedWorkers(dispatchCtx, reqCtx, &wg)
	}

	// Wait for in-flight requests to drain (bounded strictly by DrainTimeout
	// once dispatch stops).
	drainTimer := time.AfterFunc(drainTimeout, cancelReqs)
	wg.Wait()
	drainTimer.Stop()

	// Stop reporter (which emits one final partial IntervalSnapshot if any
	// requests were recorded since the last tick) and ensure totalAgg is fully
	// drained even if the reporter exited early on an I/O error.
	close(stopReporter)
	reportErr := <-reporterDone

	endWall := time.Now().UTC()
	elapsed := time.Since(epoch)
	for _, sh := range d.shards {
		sh.swapAndDrain(nil, totalAgg)
	}

	res := d.buildRunResult(startWall, endWall, elapsed, totalAgg)

	var writeErr error
	if jsonlBuf != nil {
		wErr := WriteRunResultJSONL(jsonlBuf, res)
		var fErr error
		if wErr == nil {
			fErr = jsonlBuf.Flush()
		}
		cErr := jsonlFile.Close()
		jsonlFile = nil
		writeErr = errors.Join(wErr, fErr, cErr)
	}

	return res, errors.Join(reportErr, writeErr)
}

func (d *httpDriver) runReporter(
	epoch time.Time,
	interval time.Duration,
	stop <-chan struct{},
	intervalAgg *shardData,
	totalAgg *shardData,
	jsonlBuf *bufio.Writer,
) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastTick := epoch
	var prevSkipped, prevDroppedMax, prevDroppedBusy, prevCanceled uint64

	drainAndEmit := func(now time.Time, onlyIfNonEmpty bool) error {
		intervalAgg.reset()
		for _, sh := range d.shards {
			sh.swapAndDrain(intervalAgg, totalAgg)
		}
		curSkipped := d.skippedBusyUsers.Load()
		curDroppedMax := d.droppedMaxInflight.Load()
		curDroppedBusy := d.droppedBusySessions.Load()
		curCanceled := d.requestsCanceled.Load()

		deltaSkipped := curSkipped - prevSkipped
		deltaDroppedMax := curDroppedMax - prevDroppedMax
		deltaDroppedBusy := curDroppedBusy - prevDroppedBusy
		deltaCanceled := curCanceled - prevCanceled

		prevSkipped = curSkipped
		prevDroppedMax = curDroppedMax
		prevDroppedBusy = curDroppedBusy
		prevCanceled = curCanceled

		if onlyIfNonEmpty && intervalAgg.overall.status.Total == 0 && deltaCanceled == 0 {
			return nil
		}

		dt := now.Sub(lastTick).Seconds()
		if dt <= 0 {
			if onlyIfNonEmpty {
				dt = 1e-9
			} else {
				dt = interval.Seconds()
			}
		}
		lastTick = now

		snap := IntervalSnapshot{
			Kind:                "interval",
			TS:                  now.UTC().Format(time.RFC3339Nano),
			ElapsedSec:          now.Sub(epoch).Seconds(),
			IntervalSec:         dt,
			RPS:                 float64(intervalAgg.overall.status.Total) / dt,
			InflightReqs:        d.inflightReqs.Load(),
			ActiveSessions:      d.activeSessions.Load(),
			SkippedBusyUsers:    deltaSkipped,
			DroppedBusySessions: deltaDroppedBusy,
			DroppedMaxInflight:  deltaDroppedMax,
			RequestsCanceled:    deltaCanceled,
			Status:              intervalAgg.overall.status,
			Overall:             intervalAgg.overall.lat.Summary(),
			ThinkLag:            intervalAgg.thinkLag.Summary(),
		}

		if len(intervalAgg.routes) > 0 {
			snap.Routes = make(map[string]RouteMetrics, len(intervalAgg.routes))
			for route, ra := range intervalAgg.routes {
				if ra.status.Total == 0 {
					continue
				}
				snap.Routes[route] = RouteMetrics{
					Status:  ra.status,
					Latency: ra.lat.Summary(),
				}
			}
		}

		if d.cfg.OnInterval != nil {
			d.cfg.OnInterval(snap)
		}
		if jsonlBuf != nil {
			b, err := json.Marshal(snap)
			if err != nil {
				return fmt.Errorf("http_driver: marshal interval snapshot: %w", err)
			}
			b = append(b, '\n')
			if _, err := jsonlBuf.Write(b); err != nil {
				return fmt.Errorf("http_driver: write interval snapshot: %w", err)
			}
			if err := jsonlBuf.Flush(); err != nil {
				return fmt.Errorf("http_driver: flush interval snapshot: %w", err)
			}
		}
		return nil
	}

	for {
		select {
		case <-stop:
			ticker.Stop()
			return drainAndEmit(time.Now(), true)
		case now := <-ticker.C:
			if err := drainAndEmit(now, false); err != nil {
				return err
			}
		}
	}
}

func (d *httpDriver) nowNS() int64 {
	return max(time.Since(d.epoch).Nanoseconds(), 0)
}

func (d *httpDriver) tryAcquireUser(userIdx int, nowNS int64) bool {
	if userIdx < 0 {
		return false
	}
	if len(d.nextEligible) > 0 && userIdx < len(d.nextEligible) {
		if nowNS < d.nextEligible[userIdx].Load() {
			return false
		}
	}
	if len(d.userBusy) > 0 {
		if userIdx >= len(d.userBusy) {
			return false
		}
		if !d.userBusy[userIdx].CompareAndSwap(false, true) {
			return false
		}
		// Re-check eligibility after acquiring userBusy to close the TOCTOU
		// window against a concurrent markUserEligibleAfter + releaseUser.
		if len(d.nextEligible) > 0 && userIdx < len(d.nextEligible) {
			if nowNS < d.nextEligible[userIdx].Load() {
				d.userBusy[userIdx].Store(false)
				return false
			}
		}
	}
	return true
}

func (d *httpDriver) releaseUser(userIdx int) {
	if userIdx >= 0 && userIdx < len(d.userBusy) {
		d.userBusy[userIdx].Store(false)
	}
}

func (d *httpDriver) markUserEligibleAfter(userIdx int, reqStart time.Time) {
	if d.minUserInterval <= 0 || len(d.nextEligible) == 0 || userIdx < 0 || userIdx >= len(d.nextEligible) {
		return
	}
	target := max(reqStart.Sub(d.epoch).Nanoseconds(), 0) + d.minUserInterval.Nanoseconds()
	slot := &d.nextEligible[userIdx]
	for {
		cur := slot.Load()
		if target <= cur {
			return
		}
		if slot.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (d *httpDriver) runSessionScheduler(
	dispatchCtx context.Context,
	reqCtx context.Context,
	epoch time.Time,
	endTime time.Time,
	hasDeadline bool,
	wg *sync.WaitGroup,
) {
	schedPCG := rand.NewPCG(d.cfg.Seed^0x9e3779b97f4a7c15, d.cfg.Seed+1)
	schedRNG := rand.New(schedPCG)

	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	var offset time.Duration
	var sessionSeq uint64
	maxInflight := int64(d.cfg.MaxInflight)

	for {
		// Cumulative Poisson process from fixed epoch — NEVER re-based on now.
		delta := NextExpInterval(d.cfg.SessionRate, schedRNG)
		offset += delta
		scheduled := epoch.Add(offset)
		if hasDeadline && !scheduled.Before(endTime) {
			// Wait until dispatch deadline (or caller cancel) so active
			// sessions finish their remaining scheduled steps before drain
			// begins.
			<-dispatchCtx.Done()
			return
		}

		if wait := time.Until(scheduled); wait > 0 {
			timer.Reset(wait)
			select {
			case <-timer.C:
			case <-dispatchCtx.Done():
				return
			}
		} else if dispatchCtx.Err() != nil {
			return
		}

		d.sessionsOffered.Add(1)

		// Enforce --max-inflight cap without blocking the Poisson scheduler.
		if cur := d.activeSessions.Add(1); cur > maxInflight {
			d.activeSessions.Add(-1)
			d.droppedMaxInflight.Add(1)
			continue
		}

		sessionSeq++

		slot := -1
		userIdx := -1
		var ip string
		if d.zipf != nil {
			var ok bool
			slot, userIdx, ok = d.acquireFreeUserSlot(schedRNG)
			if !ok {
				d.activeSessions.Add(-1)
				d.droppedBusySessions.Add(1)
				continue
			}
			ip = rfc2544ForIndex(uint32(userIdx), d.cfg.IPPoolSize)
		} else {
			ip = rfc2544ForIndex(uint32(sessionSeq), d.cfg.IPPoolSize)
		}

		d.sessionsAdmitted.Add(1)
		client := d.clients.clientFor(sessionSeq)
		wg.Add(1)
		go d.runSession(dispatchCtx, reqCtx, scheduled, endTime, hasDeadline, sessionSeq, slot, userIdx, ip, client, wg)
	}
}

func (d *httpDriver) acquireFreeUserSlot(rng *rand.Rand) (int, int, bool) {
	if len(d.userBusy) == 0 && len(d.nextEligible) == 0 {
		// Same-user concurrency explicitly allowed and no per-user spacing cap.
		slot := d.zipf.Next(rng)
		return slot, int(d.cohort[slot]), true
	}
	nowNS := d.nowNS()
	for range maxBusyUserRetries {
		slot := d.zipf.Next(rng)
		userIdx := int(d.cohort[slot])
		if d.tryAcquireUser(userIdx, nowNS) {
			return slot, userIdx, true
		}
		d.skippedBusyUsers.Add(1)
	}
	return -1, -1, false
}

func (d *httpDriver) runSession(
	dispatchCtx context.Context,
	reqCtx context.Context,
	sessionScheduled time.Time,
	endTime time.Time,
	hasDeadline bool,
	sessionSeq uint64,
	slot int,
	userIdx int,
	ip string,
	client *http.Client,
	wg *sync.WaitGroup,
) {
	defer wg.Done()
	defer d.activeSessions.Add(-1)
	defer d.releaseUser(userIdx)

	shard := d.shards[sessionSeq%uint64(len(d.shards))]
	shard.recordSessionStart()

	vu := d.borrowVU(int(sessionSeq%uint64(len(d.shards))), sessionSeq, slot, userIdx, d.cfg.ReqsPerSession, ip)
	defer d.returnVU(vu)

	stepScheduled := sessionScheduled
	var lastElapsed time.Duration
	completedAll := true

	for step := range d.cfg.ReqsPerSession {
		kind := lagNone
		if step == 0 {
			kind = lagArrival
		} else {
			if dispatchCtx.Err() != nil {
				completedAll = false
				break
			}
			wait := d.thinkWait(vu.RNG, lastElapsed)
			if wait > 0 {
				stepScheduled = time.Now().Add(wait)
				if hasDeadline && !stepScheduled.Before(endTime) {
					completedAll = false
					break
				}
				kind = lagThink
				if vu.timer == nil {
					vu.timer = time.NewTimer(wait)
				} else {
					vu.timer.Reset(wait)
				}
				select {
				case <-vu.timer.C:
				case <-dispatchCtx.Done():
					vu.timer.Stop()
					completedAll = false
				}
				if !completedAll {
					break
				}
			} else {
				stepScheduled = time.Now()
			}
		}

		vu.StepInSession = step

		elapsed, aborted := d.execRequest(reqCtx, client, shard, vu, stepScheduled, kind)
		lastElapsed = elapsed
		if aborted {
			completedAll = false
			break
		}
	}

	if completedAll {
		shard.recordSessionComplete(max(time.Since(sessionScheduled), 0))
	}
}

func (d *httpDriver) thinkWait(rng *rand.Rand, reqElapsed time.Duration) time.Duration {
	var think time.Duration
	if !d.cfg.DisableThink && d.thinkSampler != nil {
		think = d.thinkSampler.Next(rng)
	}
	if d.minUserInterval > 0 {
		return EnforcePerUserCap(think, reqElapsed, d.minUserInterval)
	}
	return think
}

func (d *httpDriver) runClosedWorkers(
	dispatchCtx context.Context,
	reqCtx context.Context,
	wg *sync.WaitGroup,
) {
	var seq atomic.Uint64
	for w := range d.cfg.Workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			shard := d.shards[workerID%len(d.shards)]
			client := d.clients.clientFor(uint64(workerID))
			vu := d.borrowVU(workerID, uint64(workerID+1), -1, -1, 1, "")
			defer d.returnVU(vu)

			for dispatchCtx.Err() == nil {
				curSeq := seq.Add(1)
				vu.SessionID = curSeq
				vu.StepInSession = 0
				vu.Vars = SessionVars{}

				userIdx := -1
				if d.zipf != nil {
					slot, idx, ok := d.acquireFreeUserSlot(vu.RNG)
					if !ok {
						d.droppedBusySessions.Add(1)
						if d.minUserInterval > 0 {
							wait := min(d.minUserInterval, 5*time.Millisecond)
							if vu.timer == nil {
								vu.timer = time.NewTimer(wait)
							} else {
								vu.timer.Reset(wait)
							}
							select {
							case <-vu.timer.C:
							case <-dispatchCtx.Done():
								vu.timer.Stop()
								return
							}
						} else {
							// Yield briefly if every sampled user is busy so
							// closed workers don't hot-spin when Workers > len(cohort).
							runtime.Gosched()
						}
						continue
					}
					userIdx = idx
					vu.CohortSlot = slot
					vu.UserIdx = userIdx
					vu.IP = rfc2544ForIndex(uint32(userIdx), d.cfg.IPPoolSize)
				} else {
					vu.CohortSlot = -1
					vu.UserIdx = -1
					vu.IP = rfc2544ForIndex(uint32(curSeq), d.cfg.IPPoolSize)
				}

				_, aborted := d.execRequest(reqCtx, client, shard, vu, time.Time{}, lagNone)
				d.releaseUser(userIdx)
				if aborted {
					return
				}
			}
		}(w)
	}

	// Wait for dispatch deadline (cfg.Duration) or caller ctx cancellation
	// before returning to RunHTTP's drain phase.
	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()
	select {
	case <-dispatchCtx.Done():
	case <-workersDone:
	}
}

func (d *httpDriver) execRequest(
	reqCtx context.Context,
	client *http.Client,
	shard *statsShard,
	vu *VUState,
	scheduledStart time.Time,
	kind lagKind,
) (elapsed time.Duration, aborted bool) {
	defer vu.releaseExtraUsers()

	spec := &vu.spec
	spec.Reset()

	if err := d.workload.NextRequest(vu, d.baseURL, spec); err != nil {
		if errors.Is(err, ErrSkipRequest) {
			return 0, false
		}
		route := spec.Route
		if route == "" {
			route = "workload_error"
		}
		lag := measureLag(scheduledStart, kind, time.Now())
		shard.recordRequest(route, 0, d.cfg.Allow429, 0, true, false, 0, 0, lag, lag, kind)
		return 0, false
	}

	method := spec.Method
	if method == "" {
		method = http.MethodGet
	}
	route := spec.Route
	if route == "" {
		route = method + " " + spec.Path
	}

	fullURL := joinBasePath(d.baseURL, spec.Path)

	var bodyReader io.Reader
	var bodyCloser io.Closer
	var contentLen int64 = -1
	if spec.BodyReader != nil {
		var err error
		var streamRC io.ReadCloser
		streamRC, contentLen, err = spec.BodyReader()
		if err != nil {
			lag := measureLag(scheduledStart, kind, time.Now())
			shard.recordRequest(route, 0, d.cfg.Allow429 || spec.Allow429, spec.ExpectStatus, true, false, 0, 0, lag, lag, kind)
			return 0, false
		}
		bodyReader = streamRC
		bodyCloser = streamRC
	} else if len(spec.Body) > 0 {
		// Copy spec.Body into a pooled close-aware buffer so net/http's async
		// transport goroutine never races with subsequent vu.Scratch reuse.
		pbr := newPooledBodyReader(spec.Body)
		bodyReader = pbr
		bodyCloser = pbr
		contentLen = int64(len(spec.Body))
	}

	req, err := http.NewRequestWithContext(reqCtx, method, fullURL, bodyReader)
	if err != nil {
		if bodyCloser != nil {
			_ = bodyCloser.Close()
		}
		lag := measureLag(scheduledStart, kind, time.Now())
		shard.recordRequest(route, 0, d.cfg.Allow429 || spec.Allow429, spec.ExpectStatus, true, false, 0, 0, lag, lag, kind)
		return 0, false
	}
	if contentLen >= 0 {
		req.ContentLength = contentLen
	}
	// Never allow net/http to transparently replay a load-test request body.
	req.GetBody = nil

	// Set headers explicitly; never use http.CookieJar.
	if spec.ContentType != "" {
		req.Header.Set("Content-Type", spec.ContentType)
	}
	if spec.Cookie != "" {
		req.Header.Set("Cookie", spec.Cookie)
	}
	if spec.Origin != "" {
		req.Header.Set("Origin", spec.Origin)
	}
	if spec.Referer != "" {
		req.Header.Set("Referer", spec.Referer)
	}
	if spec.Authorization != "" {
		req.Header.Set("Authorization", spec.Authorization)
	}
	if spec.XForwardedFor != "" {
		req.Header.Set("X-Forwarded-For", spec.XForwardedFor)
	} else if vu.IP != "" {
		req.Header.Set("X-Forwarded-For", vu.IP)
	}
	if spec.Accept != "" {
		req.Header.Set("Accept", spec.Accept)
	}
	if spec.AcceptEncoding != "" {
		req.Header.Set("Accept-Encoding", spec.AcceptEncoding)
	}
	if spec.IfNoneMatch != "" {
		req.Header.Set("If-None-Match", spec.IfNoneMatch)
	}
	if spec.SecFetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", spec.SecFetchSite)
	}
	if spec.Live {
		req.Header.Set("X-HB-Live", "1")
	}
	for _, kv := range spec.ExtraHeaders {
		req.Header.Set(kv[0], kv[1])
	}

	if reqCtx.Err() != nil {
		if bodyCloser != nil {
			_ = bodyCloser.Close()
		}
		return 0, true
	}

	// Measure dispatch lag immediately before client.Do so workload generation,
	// CSRF signing, multipart construction, and URL/header build are included.
	reqStart := time.Now()
	dispatchLag := measureLag(scheduledStart, kind, reqStart)

	d.markUserEligibleAfter(vu.UserIdx, reqStart)
	for _, extraIdx := range vu.extraReserved {
		d.markUserEligibleAfter(extraIdx, reqStart)
	}

	d.requestsDispatched.Add(1)
	d.inflightReqs.Add(1)
	resp, doErr := client.Do(req)

	var statusCode int
	var bytesRead uint64
	var bodyErr error
	var capturedBody []byte

	if doErr == nil {
		statusCode = resp.StatusCode
		if spec.ReadBody {
			maxBytes := spec.MaxBodyBytes
			if maxBytes <= 0 {
				maxBytes = defaultMaxReadBody
			}
			var n int64
			vu.RespScratch, n, bodyErr = readBoundedAndDrain(resp.Body, vu.RespScratch[:0], maxBytes)
			capturedBody = vu.RespScratch
			if n > 0 {
				bytesRead = uint64(n)
			}
		} else {
			n, err := drainBody(resp.Body)
			bodyErr = err
			if n > 0 {
				bytesRead = uint64(n)
			}
		}
		_ = resp.Body.Close()
	}
	reqEnd := time.Now()
	d.inflightReqs.Add(-1)

	serviceDur := max(reqEnd.Sub(reqStart), 0)
	sessionDur := serviceDur
	if !scheduledStart.IsZero() {
		sessionDur = max(reqEnd.Sub(scheduledStart), 0)
	}

	// Record requests aborted by the post-duration drain timeout instead of
	// silently dropping them.
	if doErr != nil {
		if reqCtx.Err() != nil {
			d.requestsCanceled.Add(1)
			return serviceDur, true
		}
		d.requestsCompleted.Add(1)
		shard.recordRequest(route, 0, d.cfg.Allow429 || spec.Allow429, spec.ExpectStatus, true, false, bytesRead, serviceDur, sessionDur, dispatchLag, kind)
		return serviceDur, false
	}

	if bodyErr != nil && reqCtx.Err() != nil {
		d.requestsCanceled.Add(1)
		return serviceDur, true
	}

	d.requestsCompleted.Add(1)

	var appErr bool
	if bodyErr == nil && d.respValidator != nil {
		appErr = d.respValidator.ValidateResponse(vu, spec, statusCode, resp.Header, capturedBody) != nil
	}

	allow429 := d.cfg.Allow429 || spec.Allow429
	shard.recordRequest(route, statusCode, allow429, spec.ExpectStatus, bodyErr != nil, appErr, bytesRead, serviceDur, sessionDur, dispatchLag, kind)

	if bodyErr == nil {
		d.workload.OnResponse(vu, spec, statusCode, resp.Header, capturedBody)
	}
	return serviceDur, false
}

func (d *httpDriver) borrowVU(workerID int, sessionSeq uint64, cohortSlot, userIdx, sessionLen int, ip string) *VUState {
	vu := d.vuPool.Get().(*VUState)
	vu.WorkerID = workerID
	vu.SessionID = sessionSeq
	vu.CohortSlot = cohortSlot
	vu.UserIdx = userIdx
	vu.WorkingSet = d.cohort
	vu.WorkingSetLen = len(d.cohort)
	vu.StepInSession = 0
	vu.SessionLen = sessionLen
	vu.IP = ip
	vu.Vars = SessionVars{}
	vu.driver = d
	vu.extraReserved = vu.extraReserved[:0]
	if cap(vu.Scratch) < defaultScratchCap {
		vu.Scratch = make([]byte, 0, defaultScratchCap)
	} else {
		vu.Scratch = vu.Scratch[:0]
	}
	vu.RespScratch = vu.RespScratch[:0]
	// Re-seed embedded PCG deterministically with zero allocations.
	vu.pcg.Seed(d.cfg.Seed^(sessionSeq*0x9e3779b97f4a7c15), sessionSeq+0xbf58476d1ce4e5b9)
	return vu
}

func (d *httpDriver) returnVU(vu *VUState) {
	if vu.timer != nil {
		vu.timer.Stop()
	}
	vu.releaseExtraUsers()
	vu.driver = nil
	vu.WorkingSet = nil
	vu.WorkingSetLen = 0
	vu.IP = ""
	vu.Vars = SessionVars{}
	vu.spec.Reset()
	// Prevent retaining oversized scratch buffers after an unusually large body.
	if cap(vu.Scratch) > 256<<10 {
		vu.Scratch = nil
	}
	if cap(vu.RespScratch) > 512<<10 {
		vu.RespScratch = nil
	}
	d.vuPool.Put(vu)
}

func (d *httpDriver) buildRunResult(startWall, endWall time.Time, elapsed time.Duration, total *shardData) *RunResult {
	durSec := elapsed.Seconds()
	var rps float64
	if durSec > 0 {
		rps = float64(total.overall.status.Total) / durSec
	}

	var unexpected429Pct float64
	if total.overall.status.Total > 0 {
		unexpected429Pct = float64(total.overall.status.Unexpected429) / float64(total.overall.status.Total) * 100.0
	}

	routes := make(map[string]RouteMetrics, len(total.routes))
	for route, ra := range total.routes {
		if ra.status.Total == 0 {
			continue
		}
		routes[route] = RouteMetrics{
			Status:  ra.status,
			Latency: ra.lat.Summary(),
		}
	}

	sessionsOffered := d.sessionsOffered.Load()
	sessionsAdmitted := d.sessionsAdmitted.Load()
	requestsDispatched := d.requestsDispatched.Load()
	requestsCompleted := d.requestsCompleted.Load()
	requestsCanceled := d.requestsCanceled.Load()
	droppedBusy := d.droppedBusySessions.Load()
	droppedMax := d.droppedMaxInflight.Load()

	valid := true
	var reasons []string
	if total.overall.status.Total == 0 {
		valid = false
		reasons = append(reasons, "zero completed requests")
	}
	if total.overall.status.Status5xx > 0 {
		valid = false
		reasons = append(reasons, fmt.Sprintf("%d HTTP 5xx responses", total.overall.status.Status5xx))
	}
	if total.overall.status.Errors > 0 {
		valid = false
		reasons = append(reasons, fmt.Sprintf("%d transport/workload errors", total.overall.status.Errors))
	}
	if total.overall.status.AppErrors > 0 {
		valid = false
		reasons = append(reasons, fmt.Sprintf("%d application-level errors", total.overall.status.AppErrors))
	}
	if total.overall.status.ExpectMismatch > 0 {
		valid = false
		reasons = append(reasons, fmt.Sprintf("%d unexpected HTTP status mismatches", total.overall.status.ExpectMismatch))
	}
	if requestsCanceled > 0 {
		valid = false
		reasons = append(reasons, fmt.Sprintf("%d in-flight requests canceled on drain timeout", requestsCanceled))
	}
	if !d.cfg.Allow429 && unexpected429Pct > maxUnexpected429Pct {
		valid = false
		reasons = append(reasons, fmt.Sprintf("unexpected 429 rate %.3f%% exceeds %.1f%% gate (%d/%d)",
			unexpected429Pct, maxUnexpected429Pct, total.overall.status.Unexpected429, total.overall.status.Total))
	}
	if d.mode == ModeSession && total.arrivalLagTotal > 0 {
		// Exact p99 > 1ms check (zero bucket-midpoint ambiguity): strictly more
		// than 1% of open-loop session arrivals exceeded 1_000_000 ns.
		if total.arrivalLagOver1ms > total.arrivalLagTotal/100 {
			valid = false
			overPct := float64(total.arrivalLagOver1ms) / float64(total.arrivalLagTotal) * 100.0
			reasons = append(reasons, fmt.Sprintf(
				"open-loop arrival dispatch lag p99 exceeds 1.0ms gate (%.3fms; %d/%d = %.2f%% > 1ms)",
				float64(total.overall.lat.DispatchLag.P99())/1e6,
				total.arrivalLagOver1ms, total.arrivalLagTotal, overPct))
		}
	}
	if d.mode == ModeSession && sessionsOffered > 0 {
		dropped := droppedMax + droppedBusy
		droppedPct := float64(dropped) / float64(sessionsOffered) * 100.0
		if droppedPct > maxDroppedArrivalPct {
			valid = false
			reasons = append(reasons, fmt.Sprintf(
				"dropped %.3f%% of offered sessions (%d/%d: max_inflight=%d busy=%d) exceeds %.1f%% gate",
				droppedPct, dropped, sessionsOffered, droppedMax, droppedBusy, maxDroppedArrivalPct))
		}
	}

	return &RunResult{
		Kind:                "summary",
		TS:                  endWall.Format(time.RFC3339Nano),
		StartedAt:           startWall.Format(time.RFC3339Nano),
		EndedAt:             endWall.Format(time.RFC3339Nano),
		Mode:                d.mode,
		BaseURL:             d.baseURL,
		DurationSec:         durSec,
		RPS:                 rps,
		Status:              total.overall.status,
		Overall:             total.overall.lat.Summary(),
		ThinkLag:            total.thinkLag.Summary(),
		ArrivalLagTotal:     total.arrivalLagTotal,
		ArrivalLagOver1ms:   total.arrivalLagOver1ms,
		SessionDuration:     total.sessionDuration.Summary(),
		Routes:              routes,
		SessionsOffered:     sessionsOffered,
		SessionsAdmitted:    sessionsAdmitted,
		SessionsStarted:     total.sessionsStarted,
		SessionsCompleted:   total.sessionsDone,
		RequestsDispatched:  requestsDispatched,
		RequestsCompleted:   requestsCompleted,
		RequestsCanceled:    requestsCanceled,
		SkippedBusyUsers:    d.skippedBusyUsers.Load(),
		DroppedBusySessions: droppedBusy,
		DroppedMaxInflight:  droppedMax,
		Unexpected429Pct:    unexpected429Pct,
		Valid:               valid,
		InvalidReasons:      reasons,
	}
}

// ---------------------------------------------------------------------------
// Zero-Alloc Body Drain & Helpers
// ---------------------------------------------------------------------------

func drainBody(r io.Reader) (int64, error) {
	return io.Copy(io.Discard, r)
}

// readBoundedAndDrain reads up to maxBytes into dst (reusing its backing array)
// and drains any remaining bytes from r so the underlying HTTP connection stays
// reusable.
func readBoundedAndDrain(r io.Reader, dst []byte, maxBytes int) ([]byte, int64, error) {
	if maxBytes <= 0 {
		n, err := drainBody(r)
		return dst[:0], n, err
	}
	dst = dst[:0]
	var total int64

	// Read into dst up to maxBytes.
	for len(dst) < maxBytes {
		if len(dst) == cap(dst) {
			nextCap := cap(dst) * 2
			if nextCap < 1024 {
				nextCap = 1024
			}
			if nextCap > maxBytes {
				nextCap = maxBytes
			}
			grown := make([]byte, len(dst), nextCap)
			copy(grown, dst)
			dst = grown
		}
		limit := min(cap(dst), maxBytes)
		n, err := r.Read(dst[len(dst):limit])
		if n > 0 {
			dst = dst[:len(dst)+n]
			total += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return dst, total, nil
			}
			return dst, total, err
		}
	}

	// Drain any remainder beyond maxBytes so keep-alive / H2 stream closes cleanly.
	rem, err := drainBody(r)
	total += rem
	return dst, total, err
}

func joinBasePath(baseURL, path string) string {
	if path == "" {
		return baseURL + "/"
	}
	if path[0] == '/' {
		return baseURL + path
	}
	return baseURL + "/" + path
}

func rfc2544ForIndex(idx uint32, poolSize int) string {
	if poolSize > 0 {
		idx %= uint32(poolSize)
	}
	return RFC2544IP(idx)
}
