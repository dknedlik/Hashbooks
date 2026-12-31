package catalog

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
	"weak"

	"hashbooks/internal/model"
)

const (
	defaultAppleBooksAPIURL = "https://itunes.apple.com/search"
	defaultAppleRatePerSec  = 1.0
	defaultAppleRateBurst   = 2
	defaultAppleSubDeadline = 4 * time.Second
	defaultAppleMinScore    = 20
	appleMaxRedirects       = 3
	appleMaxJSON            = 1 << 20 // 1 MiB
	appleMaxCover           = 8 << 20 // 8 MiB
	appleDefaultCooldown    = 10 * time.Second
	appleMaxCooldown        = 30 * time.Second
	appleMaxCandidates      = 3
	appleSearchLimit        = 25
	appleCountryUS          = "US"
)

var (
	errOutsideAppleAPIAllowlist     = errors.New("remote URL is outside the Apple Books API allowlist")
	errOutsideAppleArtworkAllowlist = errors.New("remote URL is outside the Apple Books artwork allowlist")
	errAppleNonPublicAddress        = errors.New("remote Apple Books host resolved to a non-public IP address")
	errAppleCooldown                = errors.New("remote Apple Books provider is in HTTP 429 cooldown")
	errAppleJSONTooLarge            = errors.New("remote Apple Books response exceeds 1 MiB limit")
	errAppleCoverTooLarge           = errors.New("remote Apple Books cover exceeds 8 MiB limit")
	errAppleInvalidImage            = errors.New("remote Apple Books cover is not a valid JPEG or PNG image")
)

type appleStatus int

func (s appleStatus) Error() string { return fmt.Sprintf("Apple Books returned HTTP %d", s) }

type appleURLValidator func(u *url.URL, extraHosts map[string]bool) error

type appleGuardedTransport struct {
	http.RoundTripper
	hosts    map[string]bool
	validate appleURLValidator
}

func (t appleGuardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.validate(req.URL, t.hosts); err != nil {
		return nil, err
	}
	return t.RoundTripper.RoundTrip(req)
}

func isPublicNetIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		switch {
		case b[0] == 0:
			return false
		case b[0] == 100 && b[1] >= 64 && b[1] <= 127: // RFC 6598 CGNAT
			return false
		case b[0] == 192 && b[1] == 0 && (b[2] == 0 || b[2] == 2): // IETF / TEST-NET-1
			return false
		case b[0] == 198 && (b[1] == 18 || b[1] == 19): // Benchmarking
			return false
		case b[0] == 198 && b[1] == 51 && b[2] == 100: // TEST-NET-2
			return false
		case b[0] == 203 && b[1] == 0 && b[2] == 113: // TEST-NET-3
			return false
		case b[0] >= 240: // Reserved / broadcast
			return false
		}
	} else if addr.Is6() {
		b := addr.As16()
		if b[0] == 0x20 && b[1] == 0x01 && b[2] == 0x0d && b[3] == 0xb8 { // Documentation 2001:db8::/32
			return false
		}
		if b[0] == 0x01 && b[1] == 0x00 && b[2] == 0 && b[3] == 0 &&
			b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 { // Discard-only 100::/64
			return false
		}
	}
	return true
}

func applePublicDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !isPublicNetIP(ap.Addr()) {
		return errAppleNonPublicAddress
	}
	return nil
}

func wrapAppleTransportForPublicDial(baseTransport http.RoundTripper, extraHosts map[string]bool) http.RoundTripper {
	if len(extraHosts) > 0 {
		if baseTransport == nil {
			return http.DefaultTransport
		}
		return baseTransport
	}
	var tr *http.Transport
	switch t := baseTransport.(type) {
	case nil:
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
	case *http.Transport:
		tr = t.Clone()
	default:
		return baseTransport
	}
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   applePublicDialControl,
	}
	tr.DialContext = dialer.DialContext
	return tr
}

func newAppleClient(
	base *http.Client,
	baseTransport http.RoundTripper,
	baseCheckRedirect func(*http.Request, []*http.Request) error,
	extraHosts map[string]bool,
	validate appleURLValidator,
) http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > appleMaxRedirects {
			return errors.New("too many Apple Books redirects")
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
	client.Transport = appleGuardedTransport{
		RoundTripper: wrapAppleTransportForPublicDial(baseTransport, extraHosts),
		hosts:        extraHosts,
		validate:     validate,
	}
	return client
}

func isASCIIString(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isAppleArtworkHost(hostname string) bool {
	switch hostname {
	case "is1-ssl.mzstatic.com",
		"is2-ssl.mzstatic.com",
		"is3-ssl.mzstatic.com",
		"is4-ssl.mzstatic.com",
		"is5-ssl.mzstatic.com":
		return true
	default:
		return false
	}
}

func validateAppleURLBase(u *url.URL, extraHosts map[string]bool, hostCheck func(string) bool, errOutside error) error {
	if u == nil || u.User != nil || u.Opaque != "" || u.Host == "" {
		return errOutside
	}
	// Reject non-ASCII authorities before lowercasing/folding so Unicode
	// case-folding (e.g. Kelvin sign / long s) can never spoof an allowed host.
	if !isASCIIString(u.Host) {
		return errOutside
	}
	rawHost := strings.ToLower(u.Host)
	if len(extraHosts) > 0 && extraHosts[rawHost] && (u.Scheme == "http" || u.Scheme == "https") {
		return nil
	}
	if u.Scheme != "https" {
		return errOutside
	}
	if port := u.Port(); port != "" && port != "443" {
		return errOutside
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" || strings.HasSuffix(hostname, ".") {
		return errOutside
	}
	if _, err := netip.ParseAddr(hostname); err == nil {
		return errOutside
	}
	if !hostCheck(hostname) {
		return errOutside
	}
	return nil
}

func validateAppleAPIURL(u *url.URL, extraHosts map[string]bool) error {
	return validateAppleURLBase(u, extraHosts, func(hostname string) bool {
		return hostname == "itunes.apple.com"
	}, errOutsideAppleAPIAllowlist)
}

func validateAppleArtworkURL(u *url.URL, extraHosts map[string]bool) error {
	return validateAppleURLBase(u, extraHosts, isAppleArtworkHost, errOutsideAppleArtworkAllowlist)
}

// appleRateLimiter implements a token-bucket limiter (~1 req/s, burst 2) that
// fails fast when the caller's remaining context budget cannot cover queue wait.
type appleRateLimiter struct {
	mu         sync.Mutex
	tokens     float64
	lastRefill time.Time
	inited     bool
}

func (rl *appleRateLimiter) wait(ctx context.Context, nowFn func() time.Time, ratePerSec float64, burst int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ratePerSec <= 0 {
		ratePerSec = defaultAppleRatePerSec
	}
	if burst <= 0 {
		burst = defaultAppleRateBurst
	}
	maxTokens := float64(burst)
	now := nowFn()

	rl.mu.Lock()
	if !rl.inited {
		rl.tokens = maxTokens
		rl.lastRefill = now
		rl.inited = true
	} else if elapsed := now.Sub(rl.lastRefill); elapsed > 0 {
		rl.tokens = min(maxTokens, rl.tokens+elapsed.Seconds()*ratePerSec)
		rl.lastRefill = now
	}
	if rl.tokens >= 1.0 {
		rl.tokens -= 1.0
		rl.mu.Unlock()
		return nil
	}
	deficit := 1.0 - rl.tokens
	waitDur := time.Duration((deficit / ratePerSec) * float64(time.Second))
	if waitDur < time.Millisecond {
		waitDur = time.Millisecond
	}
	if deadline, ok := ctx.Deadline(); ok && waitDur > time.Until(deadline) {
		rl.mu.Unlock()
		return rateWaitError{err: context.DeadlineExceeded}
	}
	rl.tokens -= 1.0
	rl.mu.Unlock()

	timer := time.NewTimer(waitDur)
	select {
	case <-ctx.Done():
		timer.Stop()
		rl.mu.Lock()
		rl.tokens = min(maxTokens, rl.tokens+1.0)
		rl.mu.Unlock()
		return rateWaitError{err: ctx.Err()}
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			rl.mu.Lock()
			rl.tokens = min(maxTokens, rl.tokens+1.0)
			rl.mu.Unlock()
			return rateWaitError{err: err}
		}
		return nil
	}
}

type appleCooldown struct {
	mu    sync.Mutex
	until time.Time
}

func (cd *appleCooldown) active(now time.Time) bool {
	cd.mu.Lock()
	defer cd.mu.Unlock()
	return !cd.until.IsZero() && now.Before(cd.until)
}

func (cd *appleCooldown) trigger(now time.Time, retryAfter string) time.Duration {
	d := parseAppleRetryAfter(retryAfter, now)
	target := now.Add(d)
	cd.mu.Lock()
	if target.After(cd.until) {
		cd.until = target
	}
	cd.mu.Unlock()
	return d
}

func parseAppleRetryAfter(header string, now time.Time) time.Duration {
	s := strings.TrimSpace(header)
	if s == "" {
		return appleDefaultCooldown
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		if secs <= 0 {
			return appleDefaultCooldown
		}
		maxSecs := int64(appleMaxCooldown / time.Second)
		if secs > maxSecs {
			return appleMaxCooldown
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(s, "-") {
			return appleDefaultCooldown
		}
		return appleMaxCooldown
	}
	if t, err := http.ParseTime(s); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return appleDefaultCooldown
		}
		if d > appleMaxCooldown {
			return appleMaxCooldown
		}
		return d
	}
	return appleDefaultCooldown
}

type appleBooksConfig struct {
	apiBaseURL        string
	apiAllowHosts     map[string]bool
	artworkAllowHosts map[string]bool
	httpClient        *http.Client
	ratePerSec        float64
	rateBurst         int
	subDeadline       time.Duration
	minScore          int
}

type appleBooksState struct {
	mu         sync.RWMutex
	cfg        appleBooksConfig
	baseClient *http.Client
	apiHTTP    http.Client
	artHTTP    http.Client
	covers     flight[appleQueryOutcome]
	rate       appleRateLimiter
	cooldown   appleCooldown
	now        func() time.Time
}

var appleStates sync.Map // map[weak.Pointer[Catalog]]*appleBooksState

func defaultAppleBooksConfig() appleBooksConfig {
	return appleBooksConfig{
		apiBaseURL:  defaultAppleBooksAPIURL,
		ratePerSec:  defaultAppleRatePerSec,
		rateBurst:   defaultAppleRateBurst,
		subDeadline: defaultAppleSubDeadline,
		minScore:    defaultAppleMinScore,
	}
}

func buildAppleClients(baseClient *http.Client, cfg appleBooksConfig) (http.Client, http.Client) {
	chosen := baseClient
	if cfg.httpClient != nil {
		chosen = cfg.httpClient
	}
	var baseTransport http.RoundTripper
	var baseCheckRedirect func(*http.Request, []*http.Request) error
	if chosen != nil {
		baseTransport = chosen.Transport
		baseCheckRedirect = chosen.CheckRedirect
	}
	apiClient := newAppleClient(chosen, baseTransport, baseCheckRedirect, cfg.apiAllowHosts, validateAppleAPIURL)
	artClient := newAppleClient(chosen, baseTransport, baseCheckRedirect, cfg.artworkAllowHosts, validateAppleArtworkURL)
	return apiClient, artClient
}

func newAppleBooksState(c *Catalog) *appleBooksState {
	cfg := defaultAppleBooksConfig()
	apiHTTP, artHTTP := buildAppleClients(c.opts.HTTPClient, cfg)
	nowFn := c.opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &appleBooksState{
		cfg:        cfg,
		baseClient: c.opts.HTTPClient,
		apiHTTP:    apiHTTP,
		artHTTP:    artHTTP,
		covers:     flight[appleQueryOutcome]{tracker: c.flights},
		now:        nowFn,
	}
}

// appleState returns the per-Catalog Apple Books state without adding fields to
// Catalog or retaining a strong reference to c.
func (c *Catalog) appleState() *appleBooksState {
	wp := weak.Make(c)
	if v, ok := appleStates.Load(wp); ok {
		return v.(*appleBooksState)
	}
	st := newAppleBooksState(c)
	actual, loaded := appleStates.LoadOrStore(wp, st)
	if loaded {
		return actual.(*appleBooksState)
	}
	runtime.AddCleanup(c, func(w weak.Pointer[Catalog]) {
		appleStates.Delete(w)
	}, wp)
	return st
}

// setAppleBooksConfig overrides Apple Books settings for package tests without
// weakening production allowlists.
func (c *Catalog) setAppleBooksConfig(cfg appleBooksConfig) {
	st := c.appleState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if cfg.apiBaseURL == "" {
		cfg.apiBaseURL = defaultAppleBooksAPIURL
	}
	if cfg.ratePerSec <= 0 {
		cfg.ratePerSec = defaultAppleRatePerSec
	}
	if cfg.rateBurst <= 0 {
		cfg.rateBurst = defaultAppleRateBurst
	}
	if cfg.subDeadline <= 0 {
		cfg.subDeadline = defaultAppleSubDeadline
	}
	if cfg.minScore == 0 {
		cfg.minScore = defaultAppleMinScore
	}
	st.cfg = cfg
	st.apiHTTP, st.artHTTP = buildAppleClients(st.baseClient, cfg)
}

func (st *appleBooksState) snapshot() (appleBooksConfig, http.Client, http.Client) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.cfg, st.apiHTTP, st.artHTTP
}

type appleITunesResponse struct {
	ResultCount int          `json:"resultCount"`
	Results     []appleEntry `json:"results"`
}

type appleEntry struct {
	TrackID           int64    `json:"trackId"`
	TrackName         string   `json:"trackName"`
	ArtistName        string   `json:"artistName"`
	SellerName        string   `json:"sellerName"`
	ArtworkURL100     string   `json:"artworkUrl100"`
	ArtworkURL60      string   `json:"artworkUrl60"`
	TrackViewURL      string   `json:"trackViewUrl"`
	Description       string   `json:"description"`
	Genres            []string `json:"genres"`
	ReleaseDate       string   `json:"releaseDate"`
	FormattedPrice    string   `json:"formattedPrice"`
	Price             float64  `json:"price"`
	AverageUserRating float64  `json:"averageUserRating"`
	UserRatingCount   int      `json:"userRatingCount"`
	Kind              string   `json:"kind"`
	ISBN              string   `json:"isbn"`
}

type applePubRule struct {
	name     string
	patterns []string
	isbnPref []string
	tier     string
	bonus    int
}

var appleMajorPublishers = []applePubRule{
	{
		name:     "Penguin",
		patterns: []string{"penguin classics", "penguin english library", "penguin books", "penguin group", "penguin random", "penguin modern", "penguin edition", "penguin press", "signet classic", "signet classics", "plume", "viking press", "dutton", "berkley", "putnam", "riverhead", "ace books"},
		isbnPref: []string{"978014", "9780451", "9780425", "9780399", "9780525", "9780670", "9780593"},
		tier:     "major",
		bonus:    100,
	},
	{
		name:     "Oxford University Press",
		patterns: []string{"oxford world's classics", "oxford worlds classics", "oxford university press", "oxford edition", "oxford classics"},
		isbnPref: []string{"978019"},
		tier:     "major",
		bonus:    100,
	},
	{
		name:     "Random House / Vintage / Knopf / Modern Library",
		patterns: []string{"vintage books", "vintage classics", "vintage international", "random house", "alfred a. knopf", "knopf", "modern library", "bantam", "del rey", "ballantine", "anchor books", "doubleday", "everyman's library", "everymans library", "crown publishing", "pantheon"},
		isbnPref: []string{"9780307", "9780679", "9780394", "9780345", "9780553", "9780385", "97808041", "97814000", "9780375", "9781101", "97807352", "97808129", "9780449", "97807679"},
		tier:     "major",
		bonus:    95,
	},
	{
		name:     "HarperCollins",
		patterns: []string{"harpercollins", "harper perennial", "harper classics", "harper torch", "harper voyager", "harper & row", "harperpress", "william morrow", "avon books", "ecco press", "harper"},
		isbnPref: []string{"978006", "9780380"},
		tier:     "major",
		bonus:    95,
	},
	{
		name:     "Simon & Schuster / Scribner",
		patterns: []string{"simon & schuster", "simon and schuster", "scribner", "pocket books", "gallery books", "atria", "washington square press", "touchstone", "free press", "folgershakespeare", "folger shakespeare"},
		isbnPref: []string{"97807432", "9780684", "97814165", "97814516", "97814767", "97815011", "9780671", "97814391", "97819821", "97816680"},
		tier:     "major",
		bonus:    95,
	},
	{
		name:     "W. W. Norton",
		patterns: []string{"w. w. norton", "w.w. norton", "norton critical", "norton anthology", "norton edition", "liveright"},
		isbnPref: []string{"9780393"},
		tier:     "major",
		bonus:    95,
	},
	{
		name:     "Macmillan / Picador / Grove",
		patterns: []string{"macmillan", "picador", "st. martin's", "st. martins", "farrar, straus", "henry holt", "tor books", "pan macmillan", "pan books", "grove press", "grove atlantic", "atlantic monthly"},
		isbnPref: []string{"9780312", "9781250", "97808050", "9780374", "97808021", "97807653"},
		tier:     "major",
		bonus:    90,
	},
	{
		name:     "Hachette / Little, Brown",
		patterns: []string{"hachette", "little, brown", "grand central", "orbit books", "mulholland", "twelve", "warner books"},
		isbnPref: []string{"9780316", "9780446", "9780356", "97807595", "97815387"},
		tier:     "major",
		bonus:    90,
	},
	{
		name:     "Open Road Media",
		patterns: []string{"open road", "open road integrated media", "open road media"},
		isbnPref: []string{"97814804", "97814532", "97815040", "97814976"},
		tier:     "major",
		bonus:    80,
	},
	{
		name:     "RosettaBooks / Bloomsbury / Faber",
		patterns: []string{"rosettabooks", "rosetta books", "bloomsbury", "faber & faber", "faber and faber", "sourcebooks", "chicago press", "yale university press", "cambridge university press", "harper academic", "arlo", "plough"},
		isbnPref: []string{"97807953", "978159995", "978160819", "9780571", "97814022", "97814926", "97817282"},
		tier:     "mid_trade",
		bonus:    60,
	},
	{
		name:     "Barnes & Noble / Wordsworth / Canterbury",
		patterns: []string{"barnes & noble classics", "barnes and noble classics", "canterbury classics", "wordsworth classics", "alma classics", "broadview", "hackett", "duke classics"},
		isbnPref: []string{"978159308", "978185326", "978162686", "978184749", "978155481"},
		tier:     "mid_trade",
		bonus:    45,
	},
}

var applePDMillRules = []struct {
	name     string
	patterns []string
	isbnPref []string
	penalty  int
}{
	{"Dover", []string{"dover thrift", "dover publications", "dover edition"}, []string{"9780486"}, -70},
	{"Musaicum", []string{"musaicum"}, nil, -120},
	{"DigiCat", []string{"digicat"}, nil, -120},
	{"e-artnow", []string{"e-artnow", "eartnow"}, nil, -120},
	{"Good Press", []string{"good press"}, nil, -120},
	{"Standard Ebooks", []string{"standard ebooks"}, nil, -80},
	{"Public Domain", []string{"public domain"}, nil, -90},
	{"Lulu", []string{"lulu.com", "lulu press"}, nil, -110},
	{"Smashwords", []string{"smashwords"}, nil, -110},
	{"Independently Published", []string{"independently published", "kindle direct"}, nil, -110},
	{"BoD / Tredition", []string{"bod - books on demand", "books on demand", "tredition", "outlook verlag", "hansebooks"}, nil, -120},
	{"Delphi Classics", []string{"delphi classics", "delphi parts", "delphi ancient"}, nil, -120},
	{"Generic PD Mill", []string{
		"global grey", "feedbooks", "floating press", "double 9", "fingerprint!",
		"xist classics", "xist publishing", "classics to go", "forgotten books",
		"kessinger", "jazzybee", "readhowyouwant", "aeterna press", "sapere books",
		"createspace", "oregan publishing", "alpha editions", "nabu press",
		"palala press", "wentworth press", "arkose press", "maple press",
		"om books", "rupa publications", "sristhi", "grapevine india",
		"strelbytskyy", "multimedia publishing", "anboco", "epublib",
		"mobile reference", "mobilereference",
	}, nil, -110},
}

var appleRejectTitlePatterns = []string{
	"study guide", "summary", "summaries", "sparknotes", "spark notes",
	"cliffsnotes", "cliffs notes", "coles notes", "bookcaps", "brightsummaries",
	"bright summaries", "instaread", "blinkist", "quickread", "bookrags",
	"supersummary", "litcharts", "shmoop", "gradesaver", "enotes", "course hero",
	"reading guide", "reader's guide", "readers guide", "teacher's guide",
	"teachers guide", "teaching guide", "workbook", "quiz", "trivia",
	"no fear shakespeare", "manga classics", "graphic novel", "comic",
	"coloring book", "companion to", "analysis of", "critical essays",
	"essays on", "casebook", "handbook", "cliff notes",
	"box set", "boxed set", "complete works", "collected works", "omnibus",
	"collection", "trilogy", "anthology", "3-in-1", "2-in-1", "4-in-1", "5-in-1",
	"10-in-1", "series bundle", "bundle", "abridged", "abridgment", "retold",
	"adapted for", "adaptation", "easy reader", "young readers", "step-into-reading",
	"bilingual", "parallel text", "side by side", "annotated bibliography",
	"spanish edition", "french edition", "german edition", "italian edition",
	"portuguese edition", "russian edition", "polish edition", "dutch edition",
	"edicion", "edition espagnole", "ausgabe", "traduccion",
	"traduction", "ubersetzung", "en espanol", "en francais", "auf deutsch",
	"opera in", "libretto", "screenplay", "film tie-in guide",
	"york notes", "x-kit", "brodie's notes", "monarch notes", "novel unit",
	"literature circle", "lesson plan", "curriculum", "exam prep",
	"book club questions", "discussion guide", "critical edition guide",
	"biography of", "the making of", "unauthorized guide", "how to read",
	"words and phrases", "vocabulary", "flash cards", "flashcards",
	"audiobook companion", "listening guide", "podcast",
}

var appleRejectDescPatterns = []string{
	"sparknotes", "cliffsnotes", "coles notes", "bookcaps", "brightsummaries",
	"instaread", "supersummary", "litcharts", "gradesaver", "quickread",
	"complete study guide", "this study guide", "this summary", "note: this is a summary",
	"not the original book", "chapter-by-chapter summary", "no fear shakespeare",
	"bilingual edition", "parallel text", "abridged edition", "abridged version",
	"adapted version", "retold for children",
}

var appleEnglishStopwords = map[string]bool{
	"the": true, "and": true, "of": true, "to": true, "in": true,
	"is": true, "with": true, "for": true, "that": true, "his": true,
	"her": true, "from": true, "this": true, "by": true,
}

var appleForeignStopwords = map[string]bool{
	"der": true, "die": true, "das": true, "und": true, "ein": true, "eine": true, "ist": true,
	"les": true, "des": true, "une": true, "dans": true, "pour": true, "que": true,
	"las": true, "los": true, "una": true, "del": true, "por": true, "con": true, "para": true,
	"che": true, "gli": true, "della": true,
}

func appleFoldASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if rep, ok := foldRune(r); ok {
			b.WriteString(rep)
			continue
		}
		switch r {
		case '\u2019', '\u2018', '\u02bc':
			b.WriteByte('\'')
		case '\u201c', '\u201d':
			b.WriteByte('"')
		case '\u2013', '\u2014':
			b.WriteByte('-')
		case '\u00a0':
			b.WriteByte(' ')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func appleStripHTML(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for i := 0; i < len(s); {
		if s[i] == '<' {
			inTag = true
			b.WriteByte(' ')
			i++
			continue
		}
		if inTag {
			if s[i] == '>' {
				inTag = false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return model.NormalizeWhitespace(html.UnescapeString(b.String()))
}

func applePrefixRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) == 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func appleHasNonLatinScript(s string) bool {
	total := 0
	nonLatin := 0
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		total++
		if r > 0x024F {
			nonLatin++
		}
	}
	return total > 0 && float64(nonLatin)/float64(total) > 0.25
}

func appleIsForeignHint(targetTitle, candTitle, candArtist, cleanDesc string) bool {
	// If the target work itself is non-Latin script, do not reject non-Latin editions.
	if appleHasNonLatinScript(targetTitle) {
		return false
	}
	if appleHasNonLatinScript(candTitle) || appleHasNonLatinScript(candArtist) {
		return true
	}
	descHead := applePrefixRunes(cleanDesc, 250)
	if len(descHead) > 80 && appleHasNonLatinScript(descHead) {
		return true
	}
	if len(cleanDesc) >= 120 {
		sample := applePrefixRunes(cleanDesc, 600)
		words := strings.Fields(foldMatch(sample))
		eng, foreign := 0, 0
		for _, w := range words {
			if appleEnglishStopwords[w] {
				eng++
			}
			if appleForeignStopwords[w] {
				foreign++
			}
		}
		if foreign >= 6 && foreign > eng*2 {
			return true
		}
	}
	return false
}

// appleStrongAuthorMatch requires a full name or strong multi-token author match
// against artistName. It never accepts a surname-only match for multi-token
// author names, and never inspects trackName to rescue a missing artistName.
func appleStrongAuthorMatch(workAuthors []string, candidateArtist string) bool {
	if len(workAuthors) == 0 || strings.TrimSpace(candidateArtist) == "" {
		return false
	}
	candidates := splitAppleAuthors(candidateArtist)
	if len(candidates) == 0 {
		return false
	}
	for _, want := range workAuthors {
		for _, got := range candidates {
			if appleStrongAuthorPair(want, got) {
				return true
			}
		}
	}
	return false
}

func splitAppleAuthors(raw string) []string {
	var out []string
	add := func(s string) {
		s = model.NormalizeWhitespace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(raw)
	// Handle "Last, First" inversion when there is exactly one comma and no "and"/"&".
	if strings.Count(raw, ",") == 1 && !strings.Contains(raw, "&") && !strings.Contains(raw, ";") {
		left, right, _ := strings.Cut(raw, ",")
		left = strings.TrimSpace(left)
		right = strings.TrimSpace(right)
		if left != "" && right != "" {
			add(right + " " + left)
		}
	}
	// Split multi-author strings on common delimiters.
	norm := strings.NewReplacer(
		" & ", "\x00",
		" and ", "\x00",
		" AND ", "\x00",
		"; ", "\x00",
		" / ", "\x00",
		", ", "\x00",
	).Replace(raw)
	for part := range strings.SplitSeq(norm, "\x00") {
		add(part)
	}
	return out
}

func appleStrongAuthorPair(want, got string) bool {
	fw := foldMatch(want)
	fg := foldMatch(got)
	if fw == "" || fg == "" {
		return false
	}
	if fw == fg {
		return true
	}
	tw := strings.Fields(fw)
	tg := strings.Fields(fg)
	if len(tw) == 0 || len(tg) == 0 {
		return false
	}
	// If the work author is truly mononymous (e.g. "Homer"), exact folded match
	// above is required; never accept a multi-token name containing it loosely.
	if len(tw) == 1 || len(tg) == 1 {
		return false
	}
	// Do not match across generational suffixes (e.g. "Alexandre Dumas fils" vs "Alexandre Dumas").
	if authorGenerationalSuffix(tw) != authorGenerationalSuffix(tg) {
		return false
	}
	// Multi-token prefix match (e.g. "Miguel de Cervantes" vs "Miguel de Cervantes Saavedra").
	short, long := tw, tg
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) >= 2 && slices.Equal(short, long[:len(short)]) {
		return true
	}
	// Same full first name (not a bare 1-letter initial) and same surname
	// tolerates middle names/initials (e.g. "Walter Scott" vs "Walter L. Scott").
	if tw[len(tw)-1] == tg[len(tg)-1] &&
		len(tw[0]) >= 2 && len(tg[0]) >= 2 &&
		tw[0] == tg[0] {
		return true
	}
	// Same surname with matching non-first middle token and first initial
	// (e.g. "W. Somerset Maugham" vs "William Somerset Maugham").
	if len(tw) >= 3 && len(tg) >= 3 &&
		tw[len(tw)-1] == tg[len(tg)-1] &&
		tw[1] == tg[1] &&
		len(tw[0]) > 0 && len(tg[0]) > 0 && tw[0][0] == tg[0][0] {
		return true
	}
	return false
}

var appleBenignSubtitles = map[string]bool{
	"a novel": true, "novel": true, "a memoir": true, "memoir": true,
	"a biography": true, "biography": true, "stories": true, "short stories": true,
	"poems": true, "selected poems": true, "complete poems": true,
	"essays": true, "a play": true, "play": true, "tragedy": true,
	"comedy": true, "a romance": true, "a fable": true, "a tale": true,
	"an epic": true, "a thriller": true, "a mystery": true,
}

func appleSplitTitleAndSubtitle(cleaned string) (base, subtitle string) {
	cleaned = strings.TrimSpace(cleaned)
	cutIdx := len(cleaned)
	cutSep := ""
	for _, sep := range []string{":", " (", " [", " - ", " — ", " – ", " / ", " | "} {
		if idx := strings.Index(cleaned, sep); idx > 0 && idx < cutIdx {
			cutIdx = idx
			cutSep = sep
		}
	}
	if cutSep == "" {
		return cleaned, ""
	}
	base = strings.TrimSpace(cleaned[:cutIdx])
	subtitle = strings.TrimSpace(cleaned[cutIdx+len(cutSep):])
	switch cutSep {
	case " (":
		subtitle = strings.TrimSpace(strings.TrimSuffix(subtitle, ")"))
	case " [":
		subtitle = strings.TrimSpace(strings.TrimSuffix(subtitle, "]"))
	}
	return base, subtitle
}

func appleExtractBaseTitle(s string) string {
	cleaned, _ := parseTitleAndSeries(s)
	base, _ := appleSplitTitleAndSubtitle(cleaned)
	return base
}

func appleStripLeadingArticle(s string) string {
	for _, prefix := range []string{"the ", "a ", "an "} {
		if rest, ok := strings.CutPrefix(s, prefix); ok && rest != "" {
			return rest
		}
	}
	return s
}

func appleTitleHasPattern(targetFold, candFold, pat string) bool {
	if !strings.Contains(candFold, pat) {
		return false
	}
	// Do not reject a legitimate work whose own title contains the phrase.
	return !strings.Contains(targetFold, pat)
}

// appleRejectReason returns a non-empty rejection reason if entry must be
// disqualified before scoring.
func appleRejectReason(targetTitle string, workAuthors []string, workSeries []normalizedSeriesPair, entry appleEntry, cleanDesc string) string {
	return appleRejectReasonWithISBN(targetTitle, workAuthors, workSeries, "", entry, cleanDesc)
}

func appleRejectReasonWithISBN(targetTitle string, workAuthors []string, workSeries []normalizedSeriesPair, edISBN13 string, entry appleEntry, cleanDesc string) string {
	if strings.TrimSpace(entry.ArtworkURL100) == "" {
		return "no_artwork"
	}
	if !appleStrongAuthorMatch(workAuthors, entry.ArtistName) {
		return "author_mismatch"
	}
	if appleIsForeignHint(targetTitle, entry.TrackName, entry.ArtistName, cleanDesc) {
		return "foreign_language"
	}

	targetFold := appleFoldASCII(targetTitle)
	titleFold := appleFoldASCII(entry.TrackName)
	descFold := appleFoldASCII(applePrefixRunes(cleanDesc, 400))

	if !isDerivativeTitle(targetTitle) && isDerivativeTitle(entry.TrackName) {
		return "title_reject:derivative"
	}
	for _, pat := range appleRejectTitlePatterns {
		if appleTitleHasPattern(targetFold, titleFold, pat) {
			return "title_reject:" + pat
		}
	}
	for _, pat := range appleRejectDescPatterns {
		if strings.Contains(descFold, pat) && !strings.Contains(targetFold, pat) {
			return "desc_reject:" + pat
		}
	}

	targetCleaned, targetRefs := parseTitleAndSeries(targetTitle)
	candCleaned, candRefs := parseTitleAndSeries(entry.TrackName)
	targetSeries := mergeSeriesPairs(workSeries, collectSeriesPairs(nil, nil, targetRefs))
	candSeries := collectSeriesPairs(nil, nil, candRefs)
	if seriesPairsConflict(targetSeries, candSeries) {
		return "series_mismatch"
	}

	wantFull := appleStripLeadingArticle(foldMatch(targetCleaned))
	if wantFull == "" {
		return "empty_target_title"
	}
	targetBase, targetSub := appleSplitTitleAndSubtitle(targetCleaned)
	wantBase := appleStripLeadingArticle(foldMatch(targetBase))
	targetHasSubtitle := wantBase != "" && wantBase != wantFull

	gotFull := appleStripLeadingArticle(foldMatch(candCleaned))
	candBase, candSub := appleSplitTitleAndSubtitle(candCleaned)
	gotBase := appleStripLeadingArticle(foldMatch(candBase))
	candHasSubtitle := gotBase != "" && gotBase != gotFull

	if rest, ok := strings.CutPrefix(gotFull, wantFull+" "); ok {
		for _, multi := range []string{
			"and ", "plus ", "with other", "other stories", "other works",
			"other novels", "volume ", "vol ", "part ", "book ", "act ", "workbook",
		} {
			if strings.HasPrefix(rest, multi) {
				return "multi_or_part"
			}
		}
	}

	// Only structured entry.ISBN (never URL/description substrings) may corroborate
	// a missing non-benign subtitle against its bare base title.
	exactISBNMatch := edISBN13 != "" && canonicalISBN13(entry.ISBN) == edISBN13
	titleEquivalent := gotFull == wantFull ||
		(targetHasSubtitle && !candHasSubtitle && gotFull == wantBase && (appleBenignSubtitles[foldMatch(targetSub)] || exactISBNMatch)) ||
		(!targetHasSubtitle && candHasSubtitle && gotBase == wantFull && (appleBenignSubtitles[foldMatch(candSub)] || exactISBNMatch))
	if !titleEquivalent {
		return "title_mismatch"
	}

	if (strings.Contains(titleFold, "sequel") && !strings.Contains(targetFold, "sequel")) ||
		(strings.Contains(titleFold, "companion") && !strings.Contains(targetFold, "companion")) {
		return "title_spinoff"
	}
	return ""
}

// extractFirstISBN13 scans s in linear time for a checksum-valid ISBN-13
// beginning with 978 or 979 bounded by non-digits.
func extractFirstISBN13(s string) string {
	for i := 0; i+13 <= len(s); i++ {
		if s[i] != '9' || s[i+1] != '7' || (s[i+2] != '8' && s[i+2] != '9') {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		if i+13 < len(s) && s[i+13] >= '0' && s[i+13] <= '9' {
			continue
		}
		cand := s[i : i+13]
		allDigits := true
		for j := 3; j < 13; j++ {
			if cand[j] < '0' || cand[j] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			continue
		}
		if isbn13, ok := model.NormalizeISBN13(cand); ok {
			return isbn13
		}
	}
	return ""
}

func extractAppleISBN13(entry appleEntry, cleanDesc string) string {
	if isbn13 := canonicalISBN13(entry.ISBN); isbn13 != "" {
		return isbn13
	}
	if isbn13 := extractFirstISBN13(cleanDesc); isbn13 != "" {
		return isbn13
	}
	if isbn13 := extractFirstISBN13(entry.TrackViewURL); isbn13 != "" {
		return isbn13
	}
	return extractFirstISBN13(entry.ArtworkURL100)
}

func detectApplePublisher(entry appleEntry, isbn13, cleanDesc string) (name, tier string, bonus int, reasons []string) {
	// Score publisher text from title, seller, and description only (never from
	// raw CDN URL path fragments).
	haystack := appleFoldASCII(entry.TrackName + " " + entry.SellerName + " " + cleanDesc)
	titleFold := appleFoldASCII(entry.TrackName)
	sellerFold := appleFoldASCII(entry.SellerName)

	var bestMajor applePubRule
	bestMajorHit := false
	majorReason := ""
	majorByISBN := false

	// Prefer ISBN-13 prefix matches over incidental description text.
	if isbn13 != "" {
		for _, pr := range appleMajorPublishers {
			for _, pref := range pr.isbnPref {
				if strings.HasPrefix(isbn13, pref) {
					if !bestMajorHit || pr.bonus > bestMajor.bonus {
						bestMajor = pr
						bestMajorHit = true
						majorByISBN = true
						majorReason = "isbn:" + pref + "->" + pr.name
					}
				}
			}
		}
	}
	if !bestMajorHit {
		for _, pr := range appleMajorPublishers {
			for _, pat := range pr.patterns {
				if strings.Contains(haystack, pat) {
					if !bestMajorHit || pr.bonus > bestMajor.bonus {
						bestMajor = pr
						bestMajorHit = true
						majorReason = "text:" + pat
					}
				}
			}
		}
	}

	explicitMillHit := false
	explicitMillName := ""
	explicitMillPenalty := 0
	explicitMillReason := ""

	millHit := false
	millName := ""
	millPenalty := 0
	millReason := ""
	for _, mr := range applePDMillRules {
		if isbn13 != "" {
			for _, pref := range mr.isbnPref {
				if strings.HasPrefix(isbn13, pref) {
					if !explicitMillHit || mr.penalty < explicitMillPenalty {
						explicitMillHit = true
						explicitMillName = mr.name
						explicitMillPenalty = mr.penalty
						explicitMillReason = "isbn:" + pref + "->" + mr.name
					}
				}
			}
		}
		for _, pat := range mr.patterns {
			if strings.Contains(sellerFold, pat) || strings.Contains(titleFold, pat) {
				if !explicitMillHit || mr.penalty < explicitMillPenalty {
					explicitMillHit = true
					explicitMillName = mr.name
					explicitMillPenalty = mr.penalty
					explicitMillReason = "mill:" + pat
				}
			}
			if strings.Contains(haystack, pat) {
				if !millHit || mr.penalty < millPenalty {
					millHit = true
					millName = mr.name
					millPenalty = mr.penalty
					millReason = "mill:" + pat
				}
			}
		}
	}

	// Explicit PD-mill seller, title, or ISBN blacklist always takes strict
	// precedence over ISBN-derived major-publisher hints (e.g. from artwork URLs).
	if explicitMillHit {
		return explicitMillName, "pd_mill", explicitMillPenalty, []string{explicitMillReason}
	}
	if bestMajorHit && majorByISBN {
		return bestMajor.name, bestMajor.tier, bestMajor.bonus, []string{majorReason}
	}
	if millHit {
		return millName, "pd_mill", millPenalty, []string{millReason}
	}
	if bestMajorHit {
		return bestMajor.name, bestMajor.tier, bestMajor.bonus, []string{majorReason}
	}
	if entry.SellerName != "" {
		return entry.SellerName, "unknown", 0, []string{"seller:" + entry.SellerName}
	}
	if isbn13 != "" {
		return "Unknown (ISBN " + isbn13 + ")", "unknown", 10, []string{"has_isbn"}
	}
	return "Unknown / Indie", "unknown", -10, nil
}

// appleScoreEntry ranks a pre-validated candidate entry. Callers must run
// appleRejectReason first so ISBN substrings can never establish identity.
func appleScoreEntry(targetTitle, editionISBN13 string, entry appleEntry, cleanDesc, isbn13 string) (score int, pubName, pubTier string, reasons []string) {
	pubName, pubTier, pubBonus, pubReasons := detectApplePublisher(entry, isbn13, cleanDesc)
	score += pubBonus
	reasons = append(reasons, pubReasons...)

	wantClean, _ := parseTitleAndSeries(targetTitle)
	gotClean, _ := parseTitleAndSeries(entry.TrackName)
	want := appleStripLeadingArticle(foldMatch(wantClean))
	gotFull := appleStripLeadingArticle(foldMatch(gotClean))
	if want != "" && gotFull == want {
		score += 20
		reasons = append(reasons, "exact_title")
	}

	if isbn13 != "" && pubTier != "pd_mill" {
		score += 15
		reasons = append(reasons, "isbn13")
		if editionISBN13 != "" && isbn13 == editionISBN13 {
			score += 25
			reasons = append(reasons, "edition_isbn_match")
		}
	}

	if entry.Price > 0 {
		if entry.Price >= 1.99 {
			score += 12
			reasons = append(reasons, fmt.Sprintf("paid:$%.2f", entry.Price))
		} else {
			score += 5
		}
	} else if pubTier == "unknown" || pubTier == "pd_mill" {
		score -= 25
		reasons = append(reasons, "free_unverified")
	}

	if entry.UserRatingCount >= 50 {
		score += 15
		reasons = append(reasons, fmt.Sprintf("ratings:%d", entry.UserRatingCount))
	} else if entry.UserRatingCount >= 10 {
		score += 8
		reasons = append(reasons, fmt.Sprintf("ratings:%d", entry.UserRatingCount))
	} else if entry.UserRatingCount >= 1 {
		score += 3
	}
	if entry.UserRatingCount >= 10 {
		if entry.AverageUserRating >= 4.0 {
			score += 5
			reasons = append(reasons, "rating>=4.0")
		} else if entry.AverageUserRating >= 3.5 {
			score += 2
		}
	}

	if len(entry.ReleaseDate) >= 4 {
		if yr, err := strconv.Atoi(entry.ReleaseDate[:4]); err == nil {
			if yr >= 2010 {
				score += 10
				reasons = append(reasons, fmt.Sprintf("year:%d", yr))
			} else if yr >= 2000 {
				score += 6
			} else if yr < 1970 && pubTier != "major" {
				score -= 20
				reasons = append(reasons, fmt.Sprintf("old_pd_date:%d", yr))
			}
		}
	}

	if strings.Contains(appleFoldASCII(entry.TrackName), "annotated") && pubTier == "unknown" {
		score -= 10
		reasons = append(reasons, "unverified_annotated")
	}

	return score, pubName, pubTier, reasons
}

// upgradeAppleArtworkURL rewrites the final filename segment of raw to
// "<size>bb.jpg" only if both the input and resulting URLs satisfy the artwork
// allowlist.
func upgradeAppleArtworkURL(raw, size string, extraHosts map[string]bool) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	if err := validateAppleArtworkURL(u, extraHosts); err != nil {
		return "", false
	}
	idx := strings.LastIndex(u.Path, "/")
	if idx < 0 {
		return "", false
	}
	u.Path = u.Path[:idx+1] + size + "bb.jpg"
	if err := validateAppleArtworkURL(u, extraHosts); err != nil {
		return "", false
	}
	return u.String(), true
}

func appleArtworkCandidateURLs(raw string, extraHosts map[string]bool) []string {
	var urls []string
	for _, size := range []string{"1200x1800", "600x900"} {
		if upgraded, ok := upgradeAppleArtworkURL(raw, size, extraHosts); ok && !slices.Contains(urls, upgraded) {
			urls = append(urls, upgraded)
		}
	}
	return urls
}

func validateAppleImageMIME(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	ct := http.DetectContentType(raw)
	return ct == "image/jpeg" || ct == "image/png"
}

type appleCoverQuery struct {
	term   string
	negKey string
}

func appleSeriesKey(pairs []normalizedSeriesPair) string {
	if len(pairs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		if p.pos == "" {
			continue
		}
		parts = append(parts, p.name+"="+p.pos)
	}
	slices.Sort(parts)
	parts = slices.Compact(parts)
	return strings.Join(parts, "\x1f")
}

func appleBooksCacheKey(rawTitle string, workAuthors []string, workSeries []normalizedSeriesPair, edISBN string) appleCoverQuery {
	cleaned, titleRefs := parseTitleAndSeries(rawTitle)
	fullTitleFold := foldMatch(cleaned)
	author := primaryAuthor(workAuthors)
	seriesKey := appleSeriesKey(mergeSeriesPairs(workSeries, collectSeriesPairs(nil, nil, titleRefs)))
	edISBN = canonicalISBN13(edISBN)
	if fullTitleFold != "" && author != "" {
		fa := foldMatch(author)
		if fa != "" {
			deriv := "0"
			if isDerivativeTitle(rawTitle) {
				deriv = "1"
			}
			var authors []string
			for _, a := range workAuthors {
				if af := foldMatch(a); af != "" && !slices.Contains(authors, af) {
					authors = append(authors, af)
				}
			}
			slices.Sort(authors)
			termTitle := strings.TrimSpace(cleaned)
			if termTitle == "" {
				termTitle = appleExtractBaseTitle(rawTitle)
			}
			return appleCoverQuery{
				term: termTitle + " " + author,
				negKey: "apple:ta:" + fullTitleFold +
					"\x00" + deriv +
					"\x00" + fa +
					"\x00" + strings.Join(authors, "\x1f") +
					"\x00" + seriesKey +
					"\x00" + edISBN,
			}
		}
	}
	if edISBN != "" {
		return appleCoverQuery{
			term:   edISBN,
			negKey: "apple:isbn:" + edISBN + "\x00" + fullTitleFold + "\x00" + seriesKey,
		}
	}
	return appleCoverQuery{}
}

type appleRankedCandidate struct {
	entry appleEntry
	score int
}

func rankAppleCandidates(targetTitle string, workAuthors []string, workSeries []normalizedSeriesPair, edISBN13 string, entries []appleEntry, minScore int) []appleRankedCandidate {
	var ranked []appleRankedCandidate
	for _, entry := range entries {
		cleanDesc := appleStripHTML(entry.Description)
		if reason := appleRejectReasonWithISBN(targetTitle, workAuthors, workSeries, edISBN13, entry, cleanDesc); reason != "" {
			continue
		}
		isbn13 := extractAppleISBN13(entry, cleanDesc)
		score, _, _, _ := appleScoreEntry(targetTitle, edISBN13, entry, cleanDesc, isbn13)
		if score < minScore {
			continue
		}
		ranked = append(ranked, appleRankedCandidate{entry: entry, score: score})
	}
	slices.SortFunc(ranked, func(a, b appleRankedCandidate) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return b.entry.UserRatingCount - a.entry.UserRatingCount
	})
	if len(ranked) > appleMaxCandidates {
		ranked = ranked[:appleMaxCandidates]
	}
	return ranked
}

func appleErrorNegTTL(err error) (time.Duration, bool) {
	if err == nil || errors.Is(err, errOffline) || errors.Is(err, ErrRemoteCoversDisabled) || errors.Is(err, context.Canceled) || errors.Is(err, errAppleCooldown) {
		return 0, false
	}
	var rw rateWaitError
	if errors.As(err, &rw) {
		return 0, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return coverNegTTLTransient, true
	}
	if errors.Is(err, errOutsideAppleAPIAllowlist) ||
		errors.Is(err, errOutsideAppleArtworkAllowlist) ||
		errors.Is(err, errAppleNonPublicAddress) ||
		errors.Is(err, errAppleJSONTooLarge) ||
		errors.Is(err, errAppleCoverTooLarge) ||
		errors.Is(err, errAppleInvalidImage) {
		return coverNegTTLNotFound, true
	}
	var st appleStatus
	if errors.As(err, &st) {
		if st == http.StatusTooManyRequests {
			return 0, false
		}
		if st == http.StatusNotFound || st == http.StatusGone {
			return coverNegTTLNotFound, true
		}
		return coverNegTTLTransient, true
	}
	return coverNegTTLTransient, true
}

func isAppleTransientErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errAppleCooldown) {
		return true
	}
	var rw rateWaitError
	if errors.As(err, &rw) {
		return true
	}
	var st appleStatus
	if errors.As(err, &st) {
		return st == http.StatusTooManyRequests || st >= 500
	}
	return !errors.Is(err, errOutsideAppleAPIAllowlist) &&
		!errors.Is(err, errOutsideAppleArtworkAllowlist) &&
		!errors.Is(err, errAppleNonPublicAddress) &&
		!errors.Is(err, errAppleJSONTooLarge) &&
		!errors.Is(err, errAppleCoverTooLarge) &&
		!errors.Is(err, errAppleInvalidImage)
}

func (c *Catalog) fetchAppleBooksEntries(ctx context.Context, term string) ([]appleEntry, error) {
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	st := c.appleState()
	cfg, apiHTTP, _ := st.snapshot()
	if st.cooldown.active(st.now()) {
		return nil, errAppleCooldown
	}
	if err := st.rate.wait(ctx, st.now, cfg.ratePerSec, cfg.rateBurst); err != nil {
		return nil, err
	}
	if st.cooldown.active(st.now()) {
		return nil, errAppleCooldown
	}

	baseURL := strings.TrimRight(cfg.apiBaseURL, "/")
	u, err := url.Parse(baseURL)
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errOutsideAppleAPIAllowlist
	}
	if err := validateAppleAPIURL(u, cfg.apiAllowHosts); err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("term", term)
	params.Set("media", "ebook")
	params.Set("entity", "ebook")
	params.Set("limit", strconv.Itoa(appleSearchLimit))
	params.Set("country", appleCountryUS)
	u.RawQuery = params.Encode()

	reqTimeout := cfg.subDeadline
	if c.opts.SearchTimeout > 0 && c.opts.SearchTimeout < reqTimeout {
		reqTimeout = c.opts.SearchTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	req.Header.Set("Accept", "application/json")

	res, err := apiHTTP.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode == http.StatusTooManyRequests {
		st.cooldown.trigger(st.now(), res.Header.Get("Retry-After"))
		return nil, appleStatus(http.StatusTooManyRequests)
	}
	if res.StatusCode != http.StatusOK {
		return nil, appleStatus(res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, appleMaxJSON+1))
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	if int64(len(body)) > appleMaxJSON {
		return nil, errAppleJSONTooLarge
	}
	var parsed appleITunesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	return parsed.Results, nil
}

func (c *Catalog) fetchAppleArtwork(ctx context.Context, rawURL string) ([]byte, error) {
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	st := c.appleState()
	cfg, _, artHTTP := st.snapshot()
	if st.cooldown.active(st.now()) {
		return nil, errAppleCooldown
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errOutsideAppleArtworkAllowlist
	}
	if err := validateAppleArtworkURL(u, cfg.artworkAllowHosts); err != nil {
		return nil, err
	}

	release, err := c.acquireCoverSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := st.rate.wait(ctx, st.now, cfg.ratePerSec, cfg.rateBurst); err != nil {
		return nil, err
	}
	if st.cooldown.active(st.now()) {
		return nil, errAppleCooldown
	}

	reqTimeout := cfg.subDeadline
	if c.opts.CoverTimeout > 0 && c.opts.CoverTimeout < reqTimeout {
		reqTimeout = c.opts.CoverTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	req.Header.Set("Accept", "image/jpeg,image/png")

	res, err := artHTTP.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode == http.StatusTooManyRequests {
		st.cooldown.trigger(st.now(), res.Header.Get("Retry-After"))
		return nil, appleStatus(http.StatusTooManyRequests)
	}
	if res.StatusCode != http.StatusOK {
		return nil, appleStatus(res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, appleMaxCover+1))
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	if int64(len(body)) > appleMaxCover {
		return nil, errAppleCoverTooLarge
	}
	if !validateAppleImageMIME(body) {
		return nil, errAppleInvalidImage
	}
	return body, nil
}

type appleQueryOutcome struct {
	digest    [32]byte
	transient bool
	negTTL    time.Duration
	recordNeg bool
}

func (c *Catalog) executeAppleCoverQuery(ctx context.Context, q appleCoverQuery, targetTitle string, workAuthors []string, workSeries []normalizedSeriesPair, edISBN13 string) (appleQueryOutcome, error) {
	if err := c.coverOfflineErr(); err != nil {
		return appleQueryOutcome{}, err
	}
	st := c.appleState()
	cfg, _, _ := st.snapshot()

	entries, err := c.fetchAppleBooksEntries(ctx, q.term)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return appleQueryOutcome{}, err
		}
		ttl, record := appleErrorNegTTL(err)
		return appleQueryOutcome{
			transient: isAppleTransientErr(err),
			negTTL:    ttl,
			recordNeg: record && ctx.Err() == nil,
		}, nil
	}

	ranked := rankAppleCandidates(targetTitle, workAuthors, workSeries, edISBN13, entries, cfg.minScore)
	if len(ranked) == 0 {
		return appleQueryOutcome{negTTL: coverNegTTLNotFound, recordNeg: true}, nil
	}

	for _, cand := range ranked {
		urls := appleArtworkCandidateURLs(cand.entry.ArtworkURL100, cfg.artworkAllowHosts)
		for _, artURL := range urls {
			if ctx.Err() != nil {
				return appleQueryOutcome{transient: true}, nil
			}
			raw, err := c.fetchAppleArtwork(ctx, artURL)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return appleQueryOutcome{}, err
				}
				var rw rateWaitError
				if errors.As(err, &rw) || errors.Is(err, errAppleCooldown) {
					return appleQueryOutcome{transient: true}, nil
				}
				var status appleStatus
				if errors.As(err, &status) && status == http.StatusTooManyRequests {
					return appleQueryOutcome{transient: true}, nil
				}
				if isAppleTransientErr(err) {
					return appleQueryOutcome{
						transient: true,
						negTTL:    coverNegTTLTransient,
						recordNeg: ctx.Err() == nil,
					}, nil
				}
				continue
			}
			digest, ok, err := c.saveCoverBytes(raw)
			if err != nil {
				return appleQueryOutcome{}, err
			}
			if ok {
				return appleQueryOutcome{digest: digest}, nil
			}
		}
	}

	return appleQueryOutcome{negTTL: coverNegTTLNotFound, recordNeg: ctx.Err() == nil}, nil
}

// resolveAppleBooksCover searches Apple Books for a verified cover matching ed/work,
// bounded to at most the Apple Books sub-deadline (default 4s) within resolveCtx.
// It matches resolveGoogleBooksCover's (result, found, transient, err) contract.
func (c *Catalog) resolveAppleBooksCover(
	callerCtx, resolveCtx context.Context,
	resolveDeadline time.Time,
	ed model.Edition,
	work model.Work,
) (CoverResult, bool, bool, error) {
	if c.DisableRemoteCovers() {
		return CoverResult{}, false, false, nil
	}
	targetTitle := first(ed.Title, work.Title)
	edISBN13 := canonicalISBN13(first(ed.ISBN13, ed.ISBN10))
	workSeries := c.workSeriesPairs(work.ID)
	q := appleBooksCacheKey(targetTitle, work.Authors, workSeries, edISBN13)
	if q.negKey == "" {
		return CoverResult{}, false, false, nil
	}
	if c.isCoverNegative(q.negKey) {
		return CoverResult{}, false, false, nil
	}

	st := c.appleState()
	cfg, _, _ := st.snapshot()
	if st.cooldown.active(st.now()) {
		return CoverResult{}, false, true, nil
	}

	appleDeadline := time.Now().Add(cfg.subDeadline)
	if !resolveDeadline.IsZero() && resolveDeadline.Before(appleDeadline) {
		appleDeadline = resolveDeadline
	}
	appleCtx, cancelApple := context.WithDeadline(resolveCtx, appleDeadline)
	defer cancelApple()

	outcome, err := st.covers.do(appleCtx, q.negKey, func(flightCtx context.Context) (appleQueryOutcome, error) {
		// flight.do strips caller cancellation; always bind a fresh sub-deadline.
		var cancelFlight context.CancelFunc
		flightCtx, cancelFlight = context.WithTimeout(flightCtx, cfg.subDeadline)
		defer cancelFlight()
		if !appleDeadline.IsZero() {
			var cancelBound context.CancelFunc
			flightCtx, cancelBound = context.WithDeadline(flightCtx, appleDeadline)
			defer cancelBound()
		}

		if current, ok := c.st.GetEdition(ed.ID); ok {
			if _, cached := c.cachedCover(current.CoverSHA256); cached {
				return appleQueryOutcome{digest: current.CoverSHA256}, nil
			}
		}
		if c.isCoverNegative(q.negKey) {
			return appleQueryOutcome{}, nil
		}
		out, err := c.executeAppleCoverQuery(flightCtx, q, targetTitle, work.Authors, workSeries, edISBN13)
		if err != nil {
			return appleQueryOutcome{}, err
		}
		if out.digest != ([32]byte{}) {
			c.clearCoverNegative(q.negKey)
			recorded, recErr := c.recordCoverDigest(ed.ID, out.digest, false)
			if recErr != nil {
				return appleQueryOutcome{}, recErr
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
	if outcome.digest != ([32]byte{}) {
		digest, err := c.recordCoverDigest(ed.ID, outcome.digest, false)
		if err != nil {
			return CoverResult{}, false, false, err
		}
		result, ok := c.cachedCover(digest)
		return result, ok, false, nil
	}
	return CoverResult{}, false, outcome.transient, nil
}

// refetchAppleBooksCover bypasses local and negative caches to fetch a fresh
// cover from Apple Books for RefetchCover wire-up in Stage 4B.
func (c *Catalog) refetchAppleBooksCover(ctx context.Context, ed model.Edition, work model.Work) (string, bool, error) {
	if err := c.coverOfflineErr(); err != nil {
		return "", false, err
	}
	targetTitle := first(ed.Title, work.Title)
	edISBN13 := canonicalISBN13(first(ed.ISBN13, ed.ISBN10))
	workSeries := c.workSeriesPairs(work.ID)
	q := appleBooksCacheKey(targetTitle, work.Authors, workSeries, edISBN13)
	if q.negKey == "" {
		return "", false, nil
	}
	st := c.appleState()
	cfg, _, _ := st.snapshot()
	if st.cooldown.active(st.now()) {
		return "", true, nil
	}
	c.clearCoverNegative(q.negKey)

	appleCtx, cancel := context.WithTimeout(ctx, cfg.subDeadline)
	defer cancel()

	outcome, err := c.executeAppleCoverQuery(appleCtx, q, targetTitle, work.Authors, workSeries, edISBN13)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, err
		}
		return "", isAppleTransientErr(err), nil
	}
	if outcome.digest != ([32]byte{}) {
		c.clearCoverNegative(q.negKey)
		digest, err := c.recordCoverDigest(ed.ID, outcome.digest, true)
		if err != nil {
			return "", false, err
		}
		return hex.EncodeToString(digest[:]), false, nil
	}
	if outcome.recordNeg {
		c.rememberCoverNegative(q.negKey, outcome.negTTL)
	}
	return "", outcome.transient, nil
}
