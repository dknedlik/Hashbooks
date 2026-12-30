package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func must[T any](t *testing.T, v T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func checked[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		return must(t, v, err)
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func installDeterministicAppleMiss(c *Catalog) {
	c.setAppleBooksConfig(appleBooksConfig{
		httpClient: &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if strings.EqualFold(r.URL.Hostname(), "itunes.apple.com") {
					return mockJSON(http.StatusOK, `{"resultCount":0,"results":[]}`), nil
				}
				return nil, fmt.Errorf("unexpected outbound Apple Books request in test: %s", r.URL.String())
			}),
		},
		ratePerSec:  1000,
		rateBurst:   100,
		subDeadline: defaultAppleSubDeadline,
		minScore:    defaultAppleMinScore,
	})
}

func setup(t *testing.T, opts Options) (*Catalog, *store.Store, *service.Service, uint32, uint32) {
	t.Helper()
	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	alice := checked(svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "long password"}))(t)
	bob := checked(svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.test", Password: "long password"}))(t)
	opts.CoverDir = t.TempDir()
	c := New(st, svc, opts)
	installDeterministicAppleMiss(c)
	return c, st, svc, alice.ID, bob.ID
}

type testServer struct {
	*httptest.Server
	listener *pipeListener
}

func mock(t *testing.T, handler http.HandlerFunc) *testServer {
	t.Helper()
	// Some test runners deny TCP bind. Exercise the same HTTP server and
	// transport over net.Pipe in those environments.
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		ok(t, probe.Close())
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return &testServer{Server: server}
	}
	listener := &pipeListener{
		name:  pipeAddr(fmt.Sprintf("catalog-%d.test", mockID.Add(1))),
		conns: make(chan net.Conn), done: make(chan struct{}),
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	return &testServer{Server: server, listener: listener}
}

var mockID atomic.Uint64

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	name  pipeAddr
	conns chan net.Conn
	done  chan struct{}
	close sync.Once
}

func (l *pipeListener) Addr() net.Addr { return l.name }

func (l *pipeListener) Close() error {
	l.close.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func testClient(t *testing.T, servers ...*testServer) *http.Client {
	t.Helper()
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		for _, server := range servers {
			if l := server.listener; l != nil && addr == net.JoinHostPort(l.name.String(), "80") {
				client, peer := net.Pipe()
				select {
				case l.conns <- peer:
					return client, nil
				case <-ctx.Done():
				case <-l.done:
				}
				_ = client.Close()
				_ = peer.Close()
				return nil, net.ErrClosed
			}
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func respond(w http.ResponseWriter, value string) { _, _ = io.WriteString(w, value) }

func TestSearchAndMaterialize(t *testing.T) {
	const isbn = "9780140449136"
	var searches, isbnCalls, editions atomic.Int32
	server := mock(t, func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "HashBooks/0.1 (+https://hashbooks.org)" {
			t.Errorf("user agent = %q", r.UserAgent())
		}
		switch r.URL.Path {
		case "/search.json":
			searches.Add(1)
			if r.URL.Query().Get("q") != "The Republic" {
				t.Errorf("query = %q", r.URL.RawQuery)
			}
			respond(w, `{"docs":[
				{"key":"OL1W","title":"The Republic","author_name":["Plato"],"edition_key":["OL3M"],"cover_i":-1},
				{"key":"/works/OL2W","title":"A Different Book","author_name":["Somebody"],"number_of_pages_median":300},
				{"key":"/works/OL4W","title":" a different book ","author_name":["somebody"]}]}`)
		case "/isbn/" + isbn + ".json", "/books/OL3M.json":
			if strings.HasPrefix(r.URL.Path, "/isbn/") {
				isbnCalls.Add(1)
			}
			respond(w, `{"key":"/books/OL3M","title":"La République [sound recording]",
				"works":[{"key":"/works/OL1W"}],"isbn_10":["0140449132"],
				"identifiers":{"goodreads":["123"]},"contributors":[{"name":"Narrator","role":"Reader"}],
				"languages":[{"key":"/languages/fre"}],"covers":[-1,42],"number_of_pages":17,
				"pagination":"17 CDs (22 hrs.)","publish_date":"January 2004"}`)
		case "/works/OL1W.json":
			respond(w, `{"key":"/works/OL1W","title":"The Republic","number_of_pages_median":416,
				"authors":[{"author":{"key":"/authors/OL5A"}}],"description":{"type":"/type/text","value":"Political philosophy."},
				"subjects":["Philosophy","Classics","Science Fiction","American fiction"],"first_publish_date":"-375"}`)
		case "/authors/OL5A.json":
			respond(w, `{"name":"Plato"}`)
		case "/works/OL1W/editions.json":
			editions.Add(1)
			if r.URL.Query().Get("limit") != "25" {
				t.Error("default edition limit missing")
			}
			respond(w, `{"entries":[{"key":"/books/OL7M","title":"Republic","pagination":"14h30m"}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	c, st, svc, alice, bob := setup(t, Options{HTTPClient: testClient(t, server), OpenLibraryBaseURL: server.URL})
	ctx := t.Context()
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			got, err := c.SearchCombined(ctx, 0, "The Republic", SearchOptions{})
			if err != nil || len(got.Hits) != 2 || got.Hits[1].Work.MedianPages != 300 {
				t.Errorf("remote search = %+v, %v", got, err)
				return
			}
			got.Hits[0].Work.Authors[0] = "mutated"
		})
	}
	wg.Wait()
	if searches.Load() != 1 || len(st.SearchWorks("Republic", 10)) != 0 {
		t.Fatal("search cache missed or persisted an ephemeral candidate")
	}
	preview := checked(c.SearchCombined(ctx, alice, "978-0-140-44913-6", SearchOptions{}))(t)
	if len(preview.Hits) != 1 || preview.Hits[0].Edition.ID != 0 || preview.Hits[0].Work.Authors[0] != "Plato" {
		t.Fatalf("ISBN preview = %+v", preview)
	}
	var work model.Work
	var ed model.Edition
	work, ed, err := c.MaterializeOpenLibrary(ctx, "/works/OL1W", "/books/OL3M", "")
	ok(t, err)
	if work.Title != "The Republic" || work.MedianPages != 416 || work.Year != -375 ||
		work.GenreThemes != model.GenrePhilosophy|model.GenreSciFi|model.GenreFiction {
		t.Fatalf("work = %+v", work)
	}
	if ed.Title != "La République" || ed.Format != model.FormatAudiobook || ed.PageCount != 0 ||
		ed.ISBN13 != isbn || ed.ISBN10 != "0140449132" || ed.Language != "fre" || ed.PublishYear != 2004 ||
		ed.AudioSeconds != 22*3600 || ed.OpenLibraryCoverID != 42 || ed.GoodreadsID != "123" ||
		!reflect.DeepEqual(ed.Contributors, []model.Contributor{{Name: "Narrator", Role: "Reader"}}) {
		t.Fatalf("edition = %+v", ed)
	}
	if meta, ok := st.GetWorkMeta(work.ID); !ok || meta.Description != "Political philosophy." || len(meta.Subjects) != 4 {
		t.Fatalf("metadata = %+v", meta)
	}
	_ = checked(svc.AddBook(alice, service.AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusFinished}))(t)
	local := checked(c.SearchCombined(ctx, alice, "0140449132", SearchOptions{IncludeRemote: true}))(t)
	combined := checked(c.SearchCombined(ctx, alice, "The Republic", SearchOptions{IncludeRemote: true}))(t)
	other := checked(c.SearchCombined(ctx, bob, "The Republic", SearchOptions{IncludeRemote: true}))(t)
	if len(local.Hits) != 1 || local.Hits[0].Edition.ID != ed.ID || !local.Hits[0].InLibrary ||
		len(combined.Hits) != 2 || !combined.Hits[0].InLibrary || combined.Hits[0].UserStatus != model.StatusFinished ||
		other.Hits[0].InLibrary || isbnCalls.Load() != 1 || searches.Load() != 1 || editions.Load() != 0 {
		t.Fatalf("search isolation and fast path: %+v / %+v / %+v", local, combined, other)
	}
	more := checked(c.ListRemoteEditions(ctx, "OL1W", 0))(t)
	if len(more) != 1 || more[0].AudioSeconds != 14*3600+30*60 || len(st.ListEditions(work.ID)) != 1 {
		t.Fatalf("remote editions = %+v", more)
	}
}

func TestSearchPolicyAndCacheBounds(t *testing.T) {
	var now = time.Unix(200, 0)
	var requests atomic.Int32
	server := mock(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		respond(w, `{"docs":[{"key":"/works/OL999W","title":"The Night Watch","author_name":["Sergei Lukyanenko"]}]}`)
	})
	c, st, _, _, _ := setup(t, Options{HTTPClient: testClient(t, server), OpenLibraryBaseURL: server.URL, Now: func() time.Time { return now }})
	for i := range 5 {
		_ = checked(st.PutWork(model.Work{Title: "The Night " + strconv.Itoa(i)}))(t)
	}
	_ = checked(c.SearchCombined(t.Context(), 0, "Night", SearchOptions{}))(t)
	if requests.Load() != 0 {
		t.Fatal("five local matches should satisfy default search")
	}
	for _, query := range []string{"Night", " NIGHT "} {
		_ = checked(c.SearchCombined(t.Context(), 0, query, SearchOptions{IncludeRemote: true}))(t)
	}
	if requests.Load() != 1 {
		t.Fatal("cache did not normalize query")
	}
	now = now.Add(cacheTTL)
	_ = checked(c.SearchCombined(t.Context(), 0, "Night", SearchOptions{IncludeRemote: true}))(t)
	for i := range cacheSize {
		c.remember(strconv.Itoa(i), nil)
	}
	if _, present := c.cached("20:night"); present || c.lru.Len() != cacheSize || requests.Load() != 2 {
		t.Fatal("cache age or capacity exceeded")
	}
}

func TestHTTPGuards(t *testing.T) {
	var outside atomic.Int32
	target := mock(t, func(w http.ResponseWriter, _ *http.Request) {
		outside.Add(1)
		respond(w, `{"docs":[]}`)
	})
	origin := mock(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("q") {
		case "outside":
			http.Redirect(w, r, target.URL, http.StatusFound)
		case "loop":
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound)
		case "three":
			hop, _ := strconv.Atoi(r.URL.Query().Get("hop"))
			if hop == 3 {
				respond(w, `{"docs":[]}`)
			} else {
				http.Redirect(w, r, fmt.Sprintf("/search.json?q=three&hop=%d", hop+1), http.StatusFound)
			}
		case "oversize":
			respond(w, strings.Repeat(" ", maxJSON)+`{"docs":[]}`)
		case "timeout":
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	})
	c, st, svc, _, _ := setup(t, Options{HTTPClient: testClient(t, origin, target), OpenLibraryBaseURL: origin.URL, SearchTimeout: 150 * time.Millisecond, RemoteRatePerSec: 1000})
	for _, query := range []string{"outside", "loop", "oversize", "timeout"} {
		if _, err := c.SearchCombined(t.Context(), 0, query, SearchOptions{}); err == nil {
			t.Fatalf("%s passed HTTP guard", query)
		}
	}
	_ = checked(c.SearchCombined(t.Context(), 0, "three", SearchOptions{}))(t)
	if outside.Load() != 0 {
		t.Fatal("unapproved redirect was requested")
	}
	allow := New(st, svc, Options{HTTPClient: testClient(t, origin, target), OpenLibraryBaseURL: origin.URL, AllowedHosts: []string{strings.TrimPrefix(target.URL, "http://")}})
	_ = checked(allow.SearchCombined(t.Context(), 0, "outside", SearchOptions{}))(t)
	if outside.Load() != 1 {
		t.Fatal("explicit allowed host was not used")
	}
}

func TestCoverCacheAndFallback(t *testing.T) {
	var downloads atomic.Int32
	img := image.NewRGBA(image.Rect(0, 0, 720, 1000))
	img.SetRGBA(0, 0, color.RGBA{R: 150, A: 255})
	var imgBytes bytes.Buffer
	ok(t, png.Encode(&imgBytes, img))
	pixelBomb := func(width, height uint32) []byte {
		p := bytes.Clone(imgBytes.Bytes())
		binary.BigEndian.PutUint32(p[16:20], width)
		binary.BigEndian.PutUint32(p[20:24], height)
		binary.BigEndian.PutUint32(p[29:33], crc32.ChecksumIEEE(p[12:29]))
		return p
	}
	server := mock(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("default") != "false" {
			t.Error("cover placeholder not disabled")
		}
		switch r.URL.Path {
		case "/b/id/101-M.jpg":
			downloads.Add(1)
			_, _ = w.Write(imgBytes.Bytes())
		case "/b/id/102-M.jpg":
			_, _ = w.Write(pixelBomb(4097, 10))
		case "/b/id/103-M.jpg":
			_, _ = w.Write(pixelBomb(4096, 4096))
		case "/b/id/104-M.jpg":
			_, _ = w.Write(bytes.Repeat([]byte{'x'}, maxCover+1))
		default:
			http.NotFound(w, r)
		}
	})
	c, st, svc, _, _ := setup(t, Options{HTTPClient: testClient(t, server), CoversBaseURL: server.URL})
	work := checked(st.PutWork(model.Work{Title: `<Title> & "quotes"`, Authors: []string{"Author & Co."}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: 101}))(t)
	audio := checked(st.PutEdition(model.Edition{WorkID: work.ID, Format: model.FormatAudiobook, ASIN: "B012345678"}))(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			got, err := c.ResolveCover(t.Context(), ed.ID)
			if err != nil || got.ContentType != "image/jpeg" {
				t.Errorf("cover = %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	cover := checked(c.ResolveCover(t.Context(), ed.ID))(t)
	sibling := checked(c.ResolveCover(t.Context(), audio.ID))(t)
	cached, _ := st.GetEdition(ed.ID)
	data := checked(os.ReadFile(cover.FilePath))(t)
	cfg := checked(jpeg.DecodeConfig(bytes.NewReader(data)))(t)
	digest := sha256.Sum256(data)
	if cfg.Width != 360 || cfg.Height != 500 || sibling.FilePath != cover.FilePath ||
		digest != cached.CoverSHA256 || downloads.Load() != 1 || cover.SHA256Hex != hex.EncodeToString(digest[:]) ||
		cover.FilePath != filepath.Join(c.opts.CoverDir, cover.SHA256Hex[:2], cover.SHA256Hex+".jpg") {
		t.Fatalf("invalid cached cover: %+v, %+v, downloads=%d", cfg, cover, downloads.Load())
	}
	for _, bad := range []string{"../secret", strings.Repeat("A", 64), cover.SHA256Hex + "/"} {
		if _, ok := c.CoverFilePath(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	badWork := checked(st.PutWork(model.Work{Title: `<Title> & "quotes"`, Authors: []string{"Author & Co."}}))(t)
	for _, id := range []uint32{102, 103, 104, 105} {
		edition := checked(st.PutEdition(model.Edition{WorkID: badWork.ID, Format: model.FormatAudiobook, OpenLibraryCoverID: id}))(t)
		got := checked(c.ResolveCover(t.Context(), edition.ID))(t)
		want := RenderFallbackSVG(badWork.Title, badWork.Authors, badWork.ID, model.FormatAudiobook)
		if !bytes.Equal(got.SVGFallback, want) || !bytes.Contains(want, []byte("AUDIOBOOK")) ||
			!bytes.Contains(want, []byte("&lt;Title&gt;")) || xml.Unmarshal(want, &struct{}{}) != nil {
			t.Fatalf("fallback for %d = %s", id, got.SVGFallback)
		}
	}
	offline := New(st, svc, Options{CoverDir: c.opts.CoverDir, DisableRemote: true})
	if got := checked(offline.ResolveCover(t.Context(), audio.ID))(t); got.FilePath != cover.FilePath {
		t.Fatal("offline sibling could not use cached file")
	}
}

func csvFixture(t *testing.T, rows ...[]string) string {
	t.Helper()
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	ok(t, w.WriteAll(rows))
	return "\ufeff" + buf.String()
}

func jobRows(t *testing.T, st *store.Store, userID, jobID uint32) (model.ImportJob, []model.ImportRow) {
	t.Helper()
	var job model.ImportJob
	var rows []model.ImportRow
	ok(t, st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
			}
			return j.ID != jobID
		})
		v.ImportRows(jobID, func(r model.ImportRow) bool {
			rows = append(rows, r)
			return true
		})
		return nil
	}))
	return job, rows
}

func TestGoodreadsImportReviewAndReplay(t *testing.T) {
	c, st, svc, alice, bob := setup(t, Options{DisableRemote: true})
	ctx := t.Context()
	csv := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "My Rating", "Binding", "Number of Pages",
			"Original Publication Year", "Date Read", "Date Added", "Bookshelves", "Exclusive Shelf", "My Review",
			"Spoiler", "Private Notes", "Read Count", "Owned Copies"},
		[]string{"123", "The History (First Series, #2; Second Series, #3/3)", "Dan    Brown", `="0140449132"`, `=""`, "4",
			"Audio CD", "17", "-431", "", "2025/02/01", "read, favorites, history", "read", "First<br/><br/>Second &amp; more",
			"true", "private", "2", "1"},
		[]string{"124", "Skip this", "Nobody", "", "", "", "", "", "", "", "", "", "to-read"},
	)
	var progress []ImportProgress
	job := checked(c.RunImport(ctx, alice, 0, strings.NewReader(csv), func(p ImportProgress) { progress = append(progress, p) }))(t)
	seenRows := make(map[uint32]bool)
	for _, p := range progress {
		if p.RowIndex != 0 {
			seenRows[p.RowIndex] = true
		}
	}
	if job.Status != model.ImportNeedsReview || job.NeedsReviewRows != 2 || len(progress) != 3 ||
		progress[0].RowIndex != 0 || progress[0].TotalRows != 2 || !seenRows[1] || !seenRows[2] {
		t.Fatalf("import job = %+v, progress = %+v", job, progress)
	}
	if err := c.ResolveImportRow(ctx, bob, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-user resolve = %v", err)
	}
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 2, ResolveAction{Kind: ResolveSkip}))
	job, rows := jobRows(t, st, alice, job.ID)
	if job.Status != model.ImportCompleted || job.MatchedRows != 1 || job.SkippedRows != 1 ||
		rows[0].RawAuthor != "Dan Brown" || !strings.Contains(rows[0].RawJSON, "private") {
		t.Fatalf("resolution = %+v, %+v", job, rows)
	}
	workID, editionID := rows[0].ResolvedWorkID, rows[0].ResolvedEditionID
	book := checked(svc.GetBookDetail(alice, workID))(t)
	if book.Work.Title != "The History" || book.Work.Year != -431 || book.WorkMeta.SeriesName != "First Series; Second Series" ||
		book.WorkMeta.SeriesPosition != "2; 3/3" || book.Editions[0].PageCount != 0 || book.Editions[0].ISBN13 != "9780140449136" ||
		book.UserBook.OwnedFormats != model.OwnAudiobook || book.UserBook.Rating != 16 || !book.UserBook.ReviewHasSpoilers ||
		book.UserBookText.ReviewText != "First\n\nSecond & more" || len(book.Shelves) != 2 || len(book.ReadThroughs) != 2 {
		t.Fatalf("Goodreads book = %+v", book)
	}
	for _, read := range book.ReadThroughs {
		if read.Outcome != model.OutcomeFinished || read.EndedDate != 0 || read.EditionID != editionID {
			t.Fatalf("undated finish = %+v", read)
		}
	}
	_ = checked(svc.RateAndReview(alice, workID, service.RateReviewInput{
		Rating: 19, ReviewText: "my edited review", PrivateNotes: "my edited notes",
	}))(t)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, err := c.RunImport(ctx, alice, model.ImportGoodreadsCSV, strings.NewReader(csv), nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	book = checked(svc.GetBookDetail(alice, workID))(t)
	other := checked(svc.GetBookDetail(bob, workID))(t)
	if book.UserBook.Rating != 19 || book.UserBookText.ReviewText != "my edited review" ||
		book.UserBookText.PrivateNotes != "my edited notes" || len(book.ReadThroughs) != 2 ||
		other.HasUserBook || len(other.ReadThroughs) != 0 {
		t.Fatalf("replay or isolation failed: %+v / %+v", book, other)
	}
}

func TestStoryGraphImport(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
	ctx := t.Context()
	csv := csvFixture(t,
		[]string{"Title", "Authors", "Contributors", "ISBN/UID", "Format", "Read Status", "Date Added", "Dates Read",
			"Star Rating", "Review", "Moods", "Pace", "Character- or Plot-Driven?", "Strong Character Development?",
			"Loveable Characters?", "Diverse Characters?", "Flaws of Characters a Main Focus?", "Content Warning Description", "Tags", "Owned?"},
		[]string{"Audio Book    ", "", "Voice One (Narrator), Voice Two (Translator)", "B000000000", "audio", "paused",
			"2025/02/01", "2020/01/01-2020/01/31, 2022/04/05, 2022/04/05, 2024/06/01-",
			"3.75", "<div>First&nbsp; part</div><div>Second<br>line</div>", "dark, tense", "medium", "A mix",
			"Yes", "No", "It's complicated", "Yes", "<p>violence &amp; peril</p>", "a tag, second tag", "Yes"},
		[]string{"Pick a Book", "Example", "", "", "digital", "read", "", "2024/01/01", "4.25"},
	)
	job := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(csv), nil))(t)
	if job.NeedsReviewRows != 2 || job.SkippedLegacyCols != model.SkipColAllMask {
		t.Fatalf("StoryGraph job = %+v, want NeedsReviewRows=2 SkippedLegacyCols=0x%x", job, model.SkipColAllMask)
	}
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	pick := checked(st.PutWork(model.Work{Title: "Different title"}))(t)
	pickEd := checked(st.PutEdition(model.Edition{WorkID: pick.ID, Format: model.FormatEbook}))(t)
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 2, ResolveAction{Kind: ResolvePickWork, WorkID: pick.ID, EditionID: pickEd.ID}))
	job, rows := jobRows(t, st, alice, job.ID)
	detail := checked(svc.GetBookDetail(alice, rows[0].ResolvedWorkID))(t)
	ed := detail.Editions[0]
	b := detail.UserBook
	if job.Status != model.ImportCompleted || job.SkippedLegacyCols != model.SkipColAllMask ||
		ed.Title != "Audio Book" || ed.ASIN != "B000000000" ||
		ed.Format != model.FormatAudiobook || len(ed.Contributors) != 2 || len(detail.Work.Authors) != 0 ||
		b.Status != model.StatusPaused || b.Rating != 15 || b.OwnedFormats != model.OwnAudiobook ||
		b.AddedAt != time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC).Unix() ||
		b.ProfileOverrideMask != 0 || b.ProfileOverride != 0 || b.ToneOverridden || b.ToneOverride != 0 ||
		detail.UserBookText.ReviewText != "First part\nSecond\nline" ||
		detail.UserBookText.ContentWarningNote != "violence & peril" || len(detail.Shelves) != 2 || len(detail.ReadThroughs) != 3 {
		t.Fatalf("StoryGraph book = %+v (job=%+v)", detail, job)
	}
	if reads := detail.ReadThroughs; reads[0].StartedDate != 20200101 || reads[0].EndedDate != 20200131 ||
		reads[1].EndedDate != 20220405 || reads[2].StartedDate != 20240601 || reads[2].Outcome != model.OutcomeInProgress {
		t.Fatalf("reads = %+v", reads)
	}
	selected := checked(svc.GetBookDetail(alice, pick.ID))(t)
	if selected.UserBook.EditionID != pickEd.ID || selected.UserBook.Rating != 17 || len(selected.ReadThroughs) != 1 {
		t.Fatalf("picked work = %+v", selected)
	}
	replay := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(csv), nil))(t)
	_, replayRows := jobRows(t, st, alice, replay.ID)
	if replayRows[0].ResolvedEditionID != ed.ID || replayRows[0].Status != model.ImportRowMatched {
		t.Fatalf("ASIN match = %+v", replayRows[0])
	}
}

func TestImportRemoteMatchAndPrivacy(t *testing.T) {
	var pathsMu sync.Mutex
	var paths []string
	server := mock(t, func(w http.ResponseWriter, r *http.Request) {
		pathsMu.Lock()
		paths = append(paths, r.URL.String())
		pathsMu.Unlock()
		switch r.URL.Path {
		case "/isbn/9780140449136.json", "/isbn/0140449132.json":
			http.NotFound(w, r)
		case "/search.json":
			title, author := r.URL.Query().Get("title"), r.URL.Query().Get("author")
			q := r.URL.Query().Get("q")
			switch {
			case (title == "Unique" && author == "Writer") || q == "Unique Writer":
				respond(w, `{"docs":[{"key":"OL13W","title":"Unique","author_name":["Writer"],"edition_key":["OL14M"]}]}`)
			case (title == "Ambiguous" && author == "Writer") || q == "Ambiguous Writer":
				respond(w, `{"docs":[{"key":"OL15W","title":"Ambiguous","author_name":["Writer"],"edition_key":["OL16M"]},
					{"key":"OL17W","title":"Ambiguous","author_name":["Writer"],"edition_key":["OL18M"]}]}`)
			default:
				t.Errorf("unexpected import query %s", r.URL.RawQuery)
				http.NotFound(w, r)
			}
		case "/books/OL14M.json":
			respond(w, `{"key":"/books/OL14M","title":"Unique","works":[{"key":"/works/OL13W"}]}`)
		case "/works/OL13W.json":
			respond(w, `{"title":"Unique","description":"Public blurb"}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	c, st, svc, alice, _ := setup(t, Options{HTTPClient: testClient(t, server), OpenLibraryBaseURL: server.URL, RemoteRatePerSec: 1000})
	csv := csvFixture(t, []string{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf", "My Review", "Private Notes", "Date Read", "Bookshelves"},
		[]string{"1", "Unique", "Writer", "9780140449136", "read", "private review", "secret notes", "2024/02/01", "private shelf"},
		[]string{"2", "Ambiguous", "Writer", "", "to-read"})
	job := checked(c.RunImport(t.Context(), alice, 0, strings.NewReader(csv), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if job.MatchedRows != 1 || job.NeedsReviewRows != 1 || rows[1].Status != model.ImportRowAmbiguous {
		t.Fatalf("remote import = %+v %+v", job, rows)
	}
	book := checked(svc.GetBookDetail(alice, rows[0].ResolvedWorkID))(t)
	if book.Work.Authors[0] != "Writer" || book.WorkMeta.Description != "Public blurb" ||
		book.UserBookText.PrivateNotes != "secret notes" || book.Editions[0].ISBN13 != "" {
		t.Fatalf("incorrect remote merge = %+v", book)
	}
	pathsMu.Lock()
	defer pathsMu.Unlock()
	for _, path := range paths {
		for _, private := range []string{"review", "secret", "2024", "shelf", "alice"} {
			if strings.Contains(path, private) {
				t.Fatalf("private input leaked to %s", path)
			}
		}
	}
}

type classifierFunc func(context.Context, PublicWorkInput) (RawClassification, error)

func (f classifierFunc) Classify(ctx context.Context, input PublicWorkInput) (RawClassification, error) {
	return f(ctx, input)
}

func TestClassifierPublicInputAndDeduplication(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
	work := checked(st.PutWork(model.Work{Title: "Public title", Authors: []string{"Writer"}, Year: 2020}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: work.ID, Description: "Blurb", Subjects: []string{"History"}}))
	_ = checked(svc.AddBook(alice, service.AddBookInput{WorkID: work.ID, Status: model.StatusFinished}))(t)
	_ = checked(svc.RateAndReview(alice, work.ID, service.RateReviewInput{ReviewText: "private review", PrivateNotes: "private note"}))(t)

	bad := classifierFunc(func(context.Context, PublicWorkInput) (RawClassification, error) {
		return RawClassification{Tones: []string{"unsupported"}}, nil
	})
	if _, err := c.ClassifyWork(t.Context(), work.ID, 1, bad); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("invalid label = %v", err)
	}
	tooManyTones := classifierFunc(func(context.Context, PublicWorkInput) (RawClassification, error) {
		return RawClassification{Tones: []string{"atmospheric", "reflective", "tense"}}, nil
	})
	if _, err := c.ClassifyWork(t.Context(), work.ID, 1, tooManyTones); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("3 tones should fail ErrInvalid, got %v", err)
	}
	var calls atomic.Int32
	cl := classifierFunc(func(_ context.Context, got PublicWorkInput) (RawClassification, error) {
		calls.Add(1)
		want := PublicWorkInput{work.ID, "Public title", []string{"Writer"}, 2020, "Blurb", []string{"History"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("classifier input = %+v", got)
		}
		return RawClassification{
			ReadingProfile:  model.DemandDemanding | model.PaceUnhurried,
			Tones:           []string{"atmospheric", "reflective"},
			GenreThemes:     []string{"history"},
			Themes:          []string{"Empire"},
			ContentWarnings: []string{"War"},
			Model:           "operator model",
			PromptVersion:   "1",
		}, nil
	})
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(func() {
			got, err := c.ClassifyWork(t.Context(), work.ID, 1, cl)
			if err != nil || got.ToneMask != model.ToneAtmospheric|model.ToneReflective ||
				got.ReadingProfile != model.DemandDemanding|model.PaceUnhurried || got.TaxonomyVersion != 1 {
				t.Errorf("classification = %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	_ = checked(c.ClassifyWork(t.Context(), work.ID, 1, nil))(t)
	_ = checked(c.ClassifyWork(t.Context(), work.ID, 2, cl))(t)
	got := checked(c.ClassifyWork(t.Context(), work.ID, 1, nil))(t)
	if calls.Load() != 2 || got.TaxonomyVersion != 2 || got.GenreThemes != model.GenreHistory ||
		got.ReadingProfile != model.DemandDemanding|model.PaceUnhurried ||
		got.ToneMask != model.ToneAtmospheric|model.ToneReflective {
		t.Fatalf("classified %d times, got %+v", calls.Load(), got)
	}
}

func TestImportLimitAndInterruptedReview(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
	ctx := t.Context()
	header := "Book Id,Title,Author,Exclusive Shelf\n"
	input := io.MultiReader(strings.NewReader(header), strings.NewReader(strings.Repeat("\n", maxCSV)))
	oversize, err := c.RunImport(ctx, alice, 0, input, nil)
	if err == nil || oversize.Status != model.ImportFailed || oversize.TotalRows != 0 {
		t.Fatalf("oversize CSV = %+v, %v", oversize, err)
	}

	job := checked(st.PutImportJob(alice, model.ImportJob{
		UserID: alice, Source: model.ImportGoodreadsCSV, Status: model.ImportRunning,
	}))(t)
	data := normalizeImport(model.ImportGoodreadsCSV, mapGetter(map[string]string{
		"title": "Interrupted book", "author": "Writer", "exclusive shelf": "read", "read count": "2",
	}))
	raw := checked(json.Marshal(data))(t)
	ok(t, st.PutImportRow(alice, model.ImportRow{UserID: alice, JobID: job.ID, RowIndex: 1, RawJSON: string(raw)}))
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	job, rows := jobRows(t, st, alice, job.ID)
	book := checked(svc.GetBookDetail(alice, rows[0].ResolvedWorkID))(t)
	if job.Status != model.ImportCompleted || job.TotalRows != 1 || job.MatchedRows != 1 || len(book.ReadThroughs) != 2 {
		t.Fatalf("interrupted job = %+v, %+v", job, book)
	}
}

func mapGetter(fields map[string]string) func(string) string {
	return func(key string) string { return fields[key] }
}

func TestImportReadCountCapAndCSVGuards(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
	ctx := t.Context()

	// Extreme Read Count must be capped at 100 finishes.
	extremeCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "Exclusive Shelf", "Read Count"},
		[]string{"999", "Endless Book", "Author", "read", "4294967295"},
	)
	job := checked(c.RunImport(ctx, alice, 0, strings.NewReader(extremeCSV), nil))(t)
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	_, rows := jobRows(t, st, alice, job.ID)
	book := checked(svc.GetBookDetail(alice, rows[0].ResolvedWorkID))(t)
	if len(book.ReadThroughs) != maxImportedReads {
		t.Fatalf("read count = %d, want %d", len(book.ReadThroughs), maxImportedReads)
	}

	// Reject CSV headers with > 128 columns.
	wideHeaders := make([]string, maxCSVColumns+1)
	wideHeaders[0], wideHeaders[1] = "Book Id", "Exclusive Shelf"
	for i := 2; i < len(wideHeaders); i++ {
		wideHeaders[i] = fmt.Sprintf("Col%d", i)
	}
	if _, err := c.RunImport(ctx, alice, 0, strings.NewReader(csvFixture(t, wideHeaders)), nil); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("wide header err = %v, want ErrInvalid", err)
	}

	// Reject oversized individual CSV record (> 256 KiB).
	hugeReview := strings.Repeat("a", maxCSVRecordBytes+1024)
	oversizeRowCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "Exclusive Shelf", "My Review"},
		[]string{"1000", "Big Row", "Author", "read", hugeReview},
	)
	oversizeJob, err := c.RunImport(ctx, alice, 0, strings.NewReader(oversizeRowCSV), nil)
	if !errors.Is(err, store.ErrInvalid) || oversizeJob.Status != model.ImportFailed {
		t.Fatalf("oversized record = %+v, %v", oversizeJob, err)
	}
}

func TestTitleSeriesLinearParsing(t *testing.T) {
	// Nested parentheses should terminate quickly without stripping.
	nested := strings.Repeat("(", 5000) + "Nested Title" + strings.Repeat(")", 5000)
	gotTitle, names, positions := titleSeries(nested)
	if gotTitle != nested || len(names) != 0 || len(positions) != 0 {
		t.Fatalf("nested parens = %q, %v, %v", gotTitle, names, positions)
	}

	// Thousands of repeated series suffixes should parse in linear time.
	const count = 3000
	repeated := "Base Title" + strings.Repeat(" (Saga, #1)", count)
	start := time.Now()
	gotTitle, names, positions = titleSeries(repeated)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("titleSeries took %v on %d suffixes", elapsed, count)
	}
	if gotTitle != "Base Title" || len(names) != count || len(positions) != count || names[0] != "Saga" || positions[count-1] != "1" {
		t.Fatalf("repeated parens = %q, len=%d/%d", gotTitle, len(names), len(positions))
	}

	// Trailing number + multiple series groups preserve left-to-right order.
	gotTitle, names, positions = titleSeries("Volume #0 (First, #1; Second, #2.5) (Third, #3/4)")
	if gotTitle != "Volume" || !reflect.DeepEqual(names, []string{"", "First", "Second", "Third"}) ||
		!reflect.DeepEqual(positions, []string{"0", "1", "2.5", "3/4"}) {
		t.Fatalf("ordered series = %q, %v, %v", gotTitle, names, positions)
	}
}

func TestSingleflightPanicAndContextIsolation(t *testing.T) {
	// 1. Leader panic propagates a non-nil error to followers and re-panics in leader.
	var fl flight[string]
	entered := make(chan struct{})
	release := make(chan struct{})
	var leaderPanicked atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				leaderPanicked.Store(true)
			}
		}()
		_, _ = fl.do(t.Context(), "panic-key", func(context.Context) (string, error) {
			close(entered)
			<-release
			panic("boom")
		})
	})
	<-entered
	followerErr := make(chan error, 1)
	wg.Go(func() {
		_, err := fl.do(t.Context(), "panic-key", func(context.Context) (string, error) {
			return "unexpected", nil
		})
		followerErr <- err
	})
	// Give follower a moment to register on existing.done.
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()
	if !leaderPanicked.Load() {
		t.Fatal("leader did not re-panic")
	}
	if err := <-followerErr; err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("follower err = %v, want panic error", err)
	}
	// Key must be cleaned up after panic.
	if val, err := fl.do(t.Context(), "panic-key", func(context.Context) (string, error) { return "ok", nil }); err != nil || val != "ok" {
		t.Fatalf("post-panic call = %q, %v", val, err)
	}

	// 2. Follower timeout cancels only the follower without aborting the leader.
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	leaderRes := make(chan string, 1)
	leaderErr := make(chan error, 1)
	wg.Go(func() {
		v, err := fl.do(t.Context(), "slow-key", func(flightCtx context.Context) (string, error) {
			close(entered2)
			select {
			case <-release2:
				return "done", nil
			case <-flightCtx.Done():
				return "", flightCtx.Err()
			}
		})
		leaderRes <- v
		leaderErr <- err
	})
	<-entered2
	shortCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := fl.do(shortCtx, "slow-key", func(context.Context) (string, error) {
		return "unexpected", nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("follower timeout err = %v, want DeadlineExceeded", err)
	}
	close(release2)
	wg.Wait()
	if err := <-leaderErr; err != nil {
		t.Fatalf("leader aborted by follower timeout: %v", err)
	}
	if got := <-leaderRes; got != "done" {
		t.Fatalf("leader result = %q, want done", got)
	}

	// 3. Cancelling leader context does not poison a healthy follower.
	entered3 := make(chan struct{})
	release3 := make(chan struct{})
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	wg.Go(func() {
		_, _ = fl.do(leaderCtx, "cancel-leader", func(flightCtx context.Context) (string, error) {
			close(entered3)
			select {
			case <-release3:
				return "healthy", nil
			case <-flightCtx.Done():
				return "", flightCtx.Err()
			}
		})
	})
	<-entered3
	followerVal := make(chan string, 1)
	followerErr3 := make(chan error, 1)
	wg.Go(func() {
		v, err := fl.do(t.Context(), "cancel-leader", func(context.Context) (string, error) {
			return "unexpected", nil
		})
		followerVal <- v
		followerErr3 <- err
	})
	time.Sleep(15 * time.Millisecond)
	cancelLeader()
	close(release3)
	wg.Wait()
	if err := <-followerErr3; err != nil || <-followerVal != "healthy" {
		t.Fatalf("follower poisoned by leader cancel: err=%v", err)
	}

	// 4. Interactive SearchCombined applies SearchTimeout before joining a slower flight.
	c, _, _, _, _ := setup(t, Options{SearchTimeout: 60 * time.Millisecond})
	searchStarted := make(chan struct{})
	searchRelease := make(chan struct{})
	leaderSearchErr := make(chan error, 1)
	wg.Go(func() {
		_, err := c.searches.do(t.Context(), "20:slow book", func(flightCtx context.Context) ([]SearchHit, error) {
			close(searchStarted)
			select {
			case <-searchRelease:
				return []SearchHit{{Work: model.Work{Key: "/works/OL99W", Title: "Slow Book", Authors: []string{"Author"}}}}, nil
			case <-flightCtx.Done():
				return nil, flightCtx.Err()
			}
		})
		leaderSearchErr <- err
	})
	<-searchStarted
	start := time.Now()
	_, err := c.SearchCombined(t.Context(), 0, "Slow Book", SearchOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interactive search joining slow flight = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("interactive search did not respect SearchTimeout")
	}
	close(searchRelease)
	wg.Wait()
	if err := <-leaderSearchErr; err != nil {
		t.Fatalf("leader flight failed after interactive follower timeout: %v", err)
	}
}

func TestResolveImportRowPreservesImportFailed(t *testing.T) {
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
	ctx := t.Context()
	const errMsg = "CSV failed mid-stream"
	job := checked(st.PutImportJob(alice, model.ImportJob{
		UserID:    alice,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportFailed,
		ErrorText: errMsg,
	}))(t)
	data := normalizeImport(model.ImportGoodreadsCSV, mapGetter(map[string]string{
		"title": "Partial Row", "author": "Writer", "exclusive shelf": "read",
	}))
	raw := checked(json.Marshal(data))(t)
	ok(t, st.PutImportRow(alice, model.ImportRow{
		UserID: alice, JobID: job.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawJSON: string(raw),
	}))
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	got, _ := jobRows(t, st, alice, job.ID)
	if got.Status != model.ImportFailed || got.ErrorText != errMsg || got.TotalRows != 1 || got.MatchedRows != 1 || got.NeedsReviewRows != 0 {
		t.Fatalf("failed job after resolve = %+v", got)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockResp(status int, contentType string, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func mockJSON(status int, body string) *http.Response {
	return mockResp(status, "application/json", []byte(body))
}

func TestFoldedTitleAndAuthorMatching(t *testing.T) {
	foldCases := [][2]string{
		{"Shōgun", "shogun"},
		{"'Salem's Lot", "salems lot"},
		{"Moby-Dick", "moby dick"},
		{"Café Façade", "cafe facade"},
		{"Señor Résumé", "senor resume"},
		{"Über Naïve", "uber naive"},
		{"J.R.R. Tolkien", "j r r tolkien"},
		{"J. R. R. Tolkien", "j r r tolkien"},
	}
	for _, tc := range foldCases {
		if got := foldMatch(tc[0]); got != tc[1] {
			t.Errorf("foldMatch(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	mainCases := [][2]string{
		{"The Orthodox Church: An Introduction to Eastern Christianity", "The Orthodox Church"},
		{"Blood Meridian, or, the Evening Redness in the West", "Blood Meridian"},
		{"Moby-Dick or, The Whale", "Moby-Dick"},
		{"Frankenstein; or, The Modern Prometheus", "Frankenstein"},
		{"Dune", "Dune"},
		// Width-changing Unicode lowercase mappings (U+0130 'İ' -> 3 UTF-8 bytes, U+023A 'Ⱥ' -> 3 UTF-8 bytes)
		// must never mis-index or corrupt the original UTF-8 title.
		{"\u0130: Subtitle", "\u0130"},
		{"\u0130STANBUL, OR, The City", "\u0130STANBUL"},
		{"\u0130\u0130\u0130\u0130\u0130: After", "\u0130\u0130\u0130\u0130\u0130"},
		{"\u023a: Width Test", "\u023a"},
	}
	for _, tc := range mainCases {
		if got := mainTitle(tc[0]); got != tc[1] {
			t.Errorf("mainTitle(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	if !authorsMatch([]string{"Miguel de Cervantes Saavedra"}, []string{"Miguel de Cervantes"}) {
		t.Error("expected Cervantes variant to match")
	}
	if !authorsMatch([]string{"J.R.R. Tolkien"}, []string{"J. R. R. Tolkien"}) {
		t.Error("expected Tolkien initials spacing variant to match")
	}
	if !authorsMatch([]string{"J.K. Rowling"}, []string{"J. K. Rowling"}) {
		t.Error("expected Rowling initials spacing variant to match")
	}
	if !authorsMatch([]string{"C.S. Lewis"}, []string{"Clive Staples Lewis"}) {
		t.Error("expected Lewis initial+surname variant to match")
	}
	if authorsMatch([]string{"Stephen King"}, []string{"Joe King"}) {
		t.Error("did not expect different first initials with same surname to match")
	}
}

func TestSmartImportEditionCountAndTranslatedClassics(t *testing.T) {
	var sawISBN10 atomic.Bool
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/isbn/9780140449266.json":
				return mockJSON(http.StatusNotFound, `{}`), nil
			case "/isbn/0140449264.json", "/books/OL50M.json":
				if strings.HasPrefix(r.URL.Path, "/isbn/") {
					sawISBN10.Store(true)
				}
				return mockJSON(http.StatusOK, `{"key":"/books/OL50M","title":"The Odyssey","works":[{"key":"/works/OL50W"}],"isbn_10":["0140449264"]}`), nil
			case "/works/OL50W.json":
				return mockJSON(http.StatusOK, `{"title":"The Odyssey","authors":[{"author":{"key":"/authors/OL50A"}}]}`), nil
			case "/authors/OL50A.json":
				return mockJSON(http.StatusOK, `{"name":"Homer"}`), nil
			case "/search.json":
				title := r.URL.Query().Get("title")
				switch title {
				case "Shōgun":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"OL101W","title":"Shogun","author_name":["James Clavell"],"edition_key":["OL101M"],"edition_count":42},
						{"key":"OL102W","title":"Shogun","author_name":["James Clavell"],"edition_key":["OL102M"],"edition_count":1}
					]}`), nil
				case "The Count of Monte Cristo":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"OL201W","title":"Le Comte de Monte-Cristo","author_name":["Alexandre Dumas"],"edition_key":["OL201M"],"edition_count":742},
						{"key":"OL202W","title":"Minor Essay","author_name":["Alexandre Dumas"],"edition_count":2}
					]}`), nil
				case "The Orthodox Church":
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"OL301W","title":"The Orthodox Church","author_name":["Timothy Ware"],"edition_count":18}
					]}`), nil
				default:
					return mockJSON(http.StatusOK, `{"docs":[]}`), nil
				}
			case "/books/OL101M.json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL101M","title":"Shogun","works":[{"key":"/works/OL101W"}]}`), nil
			case "/works/OL101W.json":
				return mockJSON(http.StatusOK, `{"title":"Shogun","authors":[{"author":{"key":"/authors/OL101A"}}]}`), nil
			case "/authors/OL101A.json":
				return mockJSON(http.StatusOK, `{"name":"James Clavell"}`), nil
			case "/books/OL201M.json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL201M","title":"Le Comte de Monte-Cristo","works":[{"key":"/works/OL201W"}]}`), nil
			case "/works/OL201W.json":
				return mockJSON(http.StatusOK, `{"title":"Le Comte de Monte-Cristo","authors":[{"author":{"key":"/authors/OL201A"}}]}`), nil
			case "/authors/OL201A.json":
				return mockJSON(http.StatusOK, `{"name":"Alexandre Dumas"}`), nil
			case "/works/OL301W.json":
				return mockJSON(http.StatusOK, `{"title":"The Orthodox Church","authors":[{"author":{"key":"/authors/OL301A"}}]}`), nil
			case "/authors/OL301A.json":
				return mockJSON(http.StatusOK, `{"name":"Timothy Ware"}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}
	c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	csvData := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf"},
		[]string{"1", "The Odyssey", "Homer", "9780140449266", "read"},
		[]string{"2", "Shōgun", "James Clavell", "", "read"},
		[]string{"3", "The Count of Monte Cristo", "Alexandre Dumas", "", "read"},
		[]string{"4", "The Orthodox Church: An Introduction to Eastern Christianity", "Timothy Ware", "", "to-read"},
	)
	job := checked(c.RunImport(t.Context(), alice, 0, strings.NewReader(csvData), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if job.Status != model.ImportCompleted || job.MatchedRows != 4 || job.NeedsReviewRows != 0 {
		t.Fatalf("smart import = %+v, rows = %+v", job, rows)
	}
	if !sawISBN10.Load() {
		t.Fatal("expected ISBN-13 404 to fall back to ISBN-10 lookup")
	}
	if rows[3].ResolvedWorkID == 0 || rows[3].ResolvedEditionID == 0 {
		t.Fatalf("expected work-only hit (no cover_edition_key) to materialize work and edition: %+v", rows[3])
	}
}

func TestReRunImportReviewAndCrossUserIsolation(t *testing.T) {
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/search.json":
				if r.URL.Query().Get("title") == "Moby-Dick" {
					return mockJSON(http.StatusOK, `{"docs":[
						{"key":"OL401W","title":"Moby-Dick","author_name":["Herman Melville"],"edition_key":["OL401M"],"edition_count":500},
						{"key":"OL402W","title":"Moby-Dick","author_name":["Herman Melville"],"edition_key":["OL402M"],"edition_count":1}
					]}`), nil
				}
				return mockJSON(http.StatusOK, `{"docs":[]}`), nil
			case "/books/OL401M.json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL401M","title":"Moby-Dick","works":[{"key":"/works/OL401W"}]}`), nil
			case "/works/OL401W.json":
				return mockJSON(http.StatusOK, `{"title":"Moby-Dick","authors":[{"author":{"key":"/authors/OL401A"}}]}`), nil
			case "/authors/OL401A.json":
				return mockJSON(http.StatusOK, `{"name":"Herman Melville"}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}
	c, st, _, alice, bob := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	job := checked(st.PutImportJob(alice, model.ImportJob{
		UserID: alice, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 2, NeedsReviewRows: 2,
	}))(t)
	d1 := normalizeImport(model.ImportGoodreadsCSV, mapGetter(map[string]string{
		"title": "Moby-Dick, or, The Whale", "author": "Herman Melville", "exclusive shelf": "read",
	}))
	raw1 := checked(json.Marshal(d1))(t)
	ok(t, st.PutImportRow(alice, model.ImportRow{
		UserID: alice, JobID: job.ID, RowIndex: 1, Status: model.ImportRowAmbiguous,
		RawTitle: d1.Work.Title, RawAuthor: "Herman Melville", RawJSON: string(raw1),
	}))
	d2 := normalizeImport(model.ImportGoodreadsCSV, mapGetter(map[string]string{
		"title": "Mystery Unknown", "author": "Anon", "exclusive shelf": "to-read",
	}))
	raw2 := checked(json.Marshal(d2))(t)
	ok(t, st.PutImportRow(alice, model.ImportRow{
		UserID: alice, JobID: job.ID, RowIndex: 2, Status: model.ImportRowUnmatched,
		RawTitle: d2.Work.Title, RawAuthor: "Anon", RawJSON: string(raw2),
	}))

	if _, err := c.ReRunImportReview(t.Context(), bob, job.ID, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-user rematch err = %v, want ErrNotFound", err)
	}
	updated, err := c.ReRunImportReview(t.Context(), alice, job.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.MatchedRows != 1 || updated.NeedsReviewRows != 1 || updated.Status != model.ImportNeedsReview {
		t.Fatalf("rematched job = %+v", updated)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	if rows[0].Status != model.ImportRowMatched || rows[1].Status != model.ImportRowUnmatched {
		t.Fatalf("rematched rows = %+v", rows)
	}
}

func TestConcurrentImportFourWorkers(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/search.json" {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				inFlight.Add(-1)
				title := r.URL.Query().Get("title")
				idx := strings.TrimPrefix(title, "Book ")
				return mockJSON(http.StatusOK, fmt.Sprintf(
					`{"docs":[{"key":"OL%sW","title":%q,"author_name":["Author"],"edition_count":10}]}`,
					idx, title,
				)), nil
			}
			if strings.HasPrefix(r.URL.Path, "/works/OL") {
				return mockJSON(http.StatusOK, `{"title":"Concurrent Book","authors":[]}`), nil
			}
			return mockJSON(http.StatusNotFound, `{}`), nil
		}),
	}
	c, _, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	rows := [][]string{{"Book Id", "Title", "Author", "Exclusive Shelf"}}
	for i := 1; i <= 8; i++ {
		rows = append(rows, []string{strconv.Itoa(i), fmt.Sprintf("Book %d", i), "Author", "read"})
	}
	csvData := csvFixture(t, rows...)
	var progressCount atomic.Int32
	var sawInitial atomic.Bool
	job := checked(c.RunImport(t.Context(), alice, 0, strings.NewReader(csvData), func(p ImportProgress) {
		if p.RowIndex == 0 {
			if p.TotalRows == 8 {
				sawInitial.Store(true)
			}
			return
		}
		progressCount.Add(1)
	}))(t)
	if job.MatchedRows != 8 || !sawInitial.Load() || progressCount.Load() != 8 {
		t.Fatalf("concurrent import = %+v, sawInitial = %v, progress = %d", job, sawInitial.Load(), progressCount.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent worker overlap (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
}

func TestCoverArchiveRedirectAndMultiPathFallback(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	img.SetRGBA(10, 10, color.RGBA{R: 60, G: 120, B: 180, A: 255})
	var jpgBuf bytes.Buffer
	ok(t, jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85}))

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host + r.URL.Path {
			case "covers.openlibrary.org/b/isbn/9780140449266-M.jpg":
				resp := mockResp(http.StatusFound, "text/plain", nil)
				resp.Header.Set("Location", "https://archive.org/download/m_covers_0014/cover.jpg")
				return resp, nil
			case "archive.org/download/m_covers_0014/cover.jpg":
				resp := mockResp(http.StatusFound, "text/plain", nil)
				resp.Header.Set("Location", "https://ia601601.us.archive.org/view_archive.php?file=cover.jpg")
				return resp, nil
			case "ia601601.us.archive.org/view_archive.php":
				return mockResp(http.StatusOK, "image/jpeg", jpgBuf.Bytes()), nil
			case "covers.openlibrary.org/b/id/999-M.jpg":
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			case "covers.openlibrary.org/b/isbn/9780140449136-M.jpg":
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			case "covers.openlibrary.org/b/isbn/0140449132-M.jpg":
				return mockResp(http.StatusOK, "image/jpeg", jpgBuf.Bytes()), nil
			case "openlibrary.org/works/OL777W.json":
				return mockJSON(http.StatusOK, `{"title":"Lazy Work","covers":[77701]}`), nil
			case "covers.openlibrary.org/b/id/77701-M.jpg":
				return mockResp(http.StatusOK, "image/jpeg", jpgBuf.Bytes()), nil
			case "covers.openlibrary.org/b/id/666-M.jpg":
				resp := mockResp(http.StatusFound, "text/plain", nil)
				resp.Header.Set("Location", "https://evilarchive.org/steal.jpg")
				return resp, nil
			default:
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}
		}),
	}

	c, st, _, _, _ := setup(t, Options{HTTPClient: client})
	// 1. Validate URL allowlist strictly permits archive.org / *.archive.org over HTTPS without port.
	for _, allowed := range []string{
		"https://covers.openlibrary.org/b/isbn/1-M.jpg",
		"https://archive.org/download/x/y.jpg",
		"https://ia601601.us.archive.org/view_archive.php?x=1",
	} {
		u, err := http.NewRequest(http.MethodGet, allowed, nil)
		ok(t, err)
		if err := validateURL(u.URL, nil); err != nil {
			t.Errorf("expected %s to be allowed, got %v", allowed, err)
		}
	}
	for _, blocked := range []string{
		"https://evilarchive.org/cover.jpg",
		"https://example.com/cover.jpg",
		"http://archive.org/cover.jpg",
		"https://archive.org:8443/cover.jpg",
	} {
		u, err := http.NewRequest(http.MethodGet, blocked, nil)
		ok(t, err)
		if err := validateURL(u.URL, nil); err == nil {
			t.Errorf("expected %s to be blocked", blocked)
		}
	}

	// 2. Open Library -> archive.org -> ia601601.us.archive.org redirect chain succeeds.
	w1 := checked(st.PutWork(model.Work{Title: "Odyssey", Authors: []string{"Homer"}}))(t)
	e1 := checked(st.PutEdition(model.Edition{WorkID: w1.ID, ISBN13: "9780140449266"}))(t)
	res1 := checked(c.ResolveCover(t.Context(), e1.ID))(t)
	if res1.FilePath == "" || res1.ContentType != "image/jpeg" {
		t.Fatalf("archive redirect cover failed: %+v", res1)
	}

	// 3. Blocked redirect host does not leak.
	wBlocked := checked(st.PutWork(model.Work{Title: "Blocked", Authors: []string{"Writer"}}))(t)
	eBlocked := checked(st.PutEdition(model.Edition{WorkID: wBlocked.ID, OpenLibraryCoverID: 666}))(t)
	resBlocked := checked(c.ResolveCover(t.Context(), eBlocked.ID))(t)
	if resBlocked.ContentType != "image/svg+xml" {
		t.Fatalf("blocked host should fall back to SVG, got %+v", resBlocked)
	}

	// 4. Multi-path fallback: cover ID 404 -> ISBN13 404 -> ISBN10 200.
	w2 := checked(st.PutWork(model.Work{Title: "Crime", Authors: []string{"Dostoevsky"}}))(t)
	e2 := checked(st.PutEdition(model.Edition{WorkID: w2.ID, OpenLibraryCoverID: 999, ISBN13: "9780140449136", ISBN10: "0140449132"}))(t)
	res2 := checked(c.ResolveCover(t.Context(), e2.ID))(t)
	if res2.FilePath == "" || res2.ContentType != "image/jpeg" {
		t.Fatalf("multi-path ISBN-10 fallback failed: %+v", res2)
	}

	// 5. Lazy Work cover recovery persists OpenLibraryCoverID and downloads cover.
	w3 := checked(st.PutWork(model.Work{Key: "/works/OL777W", Title: "Lazy Work", Authors: []string{"Writer"}}))(t)
	e3 := checked(st.PutEdition(model.Edition{WorkID: w3.ID, Title: "Lazy Work"}))(t)
	res3 := checked(c.ResolveCover(t.Context(), e3.ID))(t)
	if res3.FilePath == "" || res3.ContentType != "image/jpeg" {
		t.Fatalf("lazy work cover recovery failed: %+v", res3)
	}
	e3Reload, _ := st.GetEdition(e3.ID)
	if e3Reload.OpenLibraryCoverID != 77701 {
		t.Fatalf("expected persisted OpenLibraryCoverID 77701, got %d", e3Reload.OpenLibraryCoverID)
	}
}

type previewRTFunc func(*http.Request) (*http.Response, error)

func (f previewRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPreviewCoverByIDAndLRU(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wide := image.NewRGBA(image.Rect(0, 0, 320, 480))
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, wide); err != nil {
		t.Fatal(err)
	}
	rawPNG := pngBuf.Bytes()

	var hits atomic.Int32
	client := &http.Client{
		Transport: previewRTFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			if r.URL.Host == "covers.openlibrary.org" && r.URL.Path == "/b/id/999-S.jpg" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://ia800001.us.archive.org/covers/999-S.jpg"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			if r.URL.Path == "/b/id/404-S.jpg" {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"image/png"}},
				Body:       io.NopCloser(bytes.NewReader(rawPNG)),
			}, nil
		}),
	}
	coverDir := filepath.Join(dir, "covers")
	cat := New(st, nil, Options{
		CoverDir:         coverDir,
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
	})

	if _, err := cat.PreviewCoverByID(context.Background(), 0); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("coverID 0 error = %v, want ErrInvalid", err)
	}
	if _, err := cat.PreviewCoverByID(context.Background(), 404); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("coverID 404 error = %v, want ErrNotFound", err)
	}

	got, err := cat.PreviewCoverByID(context.Background(), 999)
	if err != nil {
		t.Fatalf("PreviewCoverByID(999): %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(got))
	if err != nil || format != "jpeg" || cfg.Width != 160 || cfg.Height != 240 {
		t.Fatalf("unexpected decoded preview: format=%q %dx%d err=%v", format, cfg.Width, cfg.Height, err)
	}
	if entries, _ := os.ReadDir(coverDir); len(entries) != 0 {
		t.Fatalf("expected zero disk writes for preview covers, found %d entries", len(entries))
	}

	hitsAfterFirst := hits.Load()
	got2, err := cat.PreviewCoverByID(context.Background(), 999)
	if err != nil || !bytes.Equal(got, got2) {
		t.Fatalf("cached preview mismatch: err=%v", err)
	}
	if hits.Load() != hitsAfterFirst {
		t.Fatalf("expected LRU cache hit with no extra remote calls: got %d vs %d", hits.Load(), hitsAfterFirst)
	}

	for i := range previewCacheSize + 10 {
		if _, err := cat.PreviewCoverByID(context.Background(), uint32(1000+i)); err != nil {
			t.Fatalf("fill preview %d: %v", i, err)
		}
	}
	cat.previewMu.Lock()
	cacheLen := len(cat.previewCache)
	lruLen := cat.previewLRU.Len()
	cat.previewMu.Unlock()
	if cacheLen != previewCacheSize || lruLen != previewCacheSize {
		t.Fatalf("preview LRU not bounded: map=%d list=%d want=%d", cacheLen, lruLen, previewCacheSize)
	}
}

func TestUnresolvedRawJSONPreservedAndFallbackResolve(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := service.New(st, service.Options{PBKDF2Iterations: 1000})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	cat := New(st, svc, Options{CoverDir: filepath.Join(dir, "covers"), DisableRemote: true})

	csvData := "Book Id,Title,Author,ISBN,ISBN13,My Rating,My Review,Bookshelves,Exclusive Shelf\n" +
		"1,Mystery Unresolved,Unknown Author,,,4,Private review text,favorites,read\n"
	job, err := cat.RunImport(context.Background(), u.ID, model.ImportGoodreadsCSV, strings.NewReader(csvData), nil)
	if err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if job.NeedsReviewRows != 1 {
		t.Fatalf("NeedsReviewRows = %d, want 1", job.NeedsReviewRows)
	}

	readRow := func() model.ImportRow {
		var out model.ImportRow
		_ = st.ViewLibrary(u.ID, func(v store.LibraryView) error {
			v.ImportRows(job.ID, func(r model.ImportRow) bool {
				out = r
				return false
			})
			return nil
		})
		return out
	}

	r1 := readRow()
	if r1.RawJSON == "" || !strings.Contains(r1.RawJSON, "Private review text") {
		t.Fatalf("RawJSON lost after RunImport: %q", r1.RawJSON)
	}

	// ReRunImportReview leaving it unresolved must still preserve RawJSON.
	if _, err := cat.ReRunImportReview(context.Background(), u.ID, job.ID, nil); err != nil {
		t.Fatalf("ReRunImportReview: %v", err)
	}
	r2 := readRow()
	if r2.RawJSON == "" || !strings.Contains(r2.RawJSON, "Private review text") {
		t.Fatalf("RawJSON lost after ReRunImportReview: %q", r2.RawJSON)
	}

	// Resolving via ResolvePickWork preserves rating & review.
	targetWork, err := st.PutWork(model.Work{Key: "/works/OL999W", Title: "Mystery Unresolved", Authors: []string{"Unknown Author"}})
	if err != nil {
		t.Fatal(err)
	}
	targetEd, err := st.PutEdition(model.Edition{WorkID: targetWork.ID, Title: "Mystery Unresolved", Format: model.FormatPaperback})
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.ResolveImportRow(context.Background(), u.ID, job.ID, r2.RowIndex, ResolveAction{
		Kind: ResolvePickWork, WorkID: targetWork.ID, EditionID: targetEd.ID,
	}); err != nil {
		t.Fatalf("ResolveImportRow pick_work: %v", err)
	}
	detail, err := svc.GetBookDetail(u.ID, targetWork.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.UserBook.Rating != 16 || detail.UserBookText.ReviewText != "Private review text" {
		t.Fatalf("lost rating/review on resolve: rating=%v review=%q", detail.UserBook.Rating, detail.UserBookText.ReviewText)
	}
	// Note: store.PutImportRow intentionally retains old.RawJSON when an update omits it.
	if readRow().Status != model.ImportRowMatched {
		t.Fatalf("expected row status Matched, got %v", readRow().Status)
	}

	// Legacy wiped row (empty RawJSON) still resolves cleanly via fallbackImportData.
	legacyJob, err := st.PutImportJob(u.ID, model.ImportJob{UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u.ID, model.ImportRow{
		UserID: u.ID, JobID: legacyJob.ID, RowIndex: 1, Status: model.ImportRowUnmatched,
		RawTitle: "Legacy Book", RawAuthor: "Old Author", RawFormat: "Paperback", RawStatus: "to-read", RawJSON: "",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cat.ResolveImportRow(context.Background(), u.ID, legacyJob.ID, 1, ResolveAction{Kind: ResolveCreateLocal}); err != nil {
		t.Fatalf("legacy empty RawJSON ResolveCreateLocal failed: %v", err)
	}
}

func TestConcurrentImportDeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := service.New(st, service.Options{PBKDF2Iterations: 1000})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}

	// Force row 1's lookup to wait until row 2's lookup has completed.
	row2Done := make(chan struct{})
	var closeOnce sync.Once
	client := &http.Client{
		Transport: previewRTFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/search.json" {
				isbn := r.URL.Query().Get("q")
				if strings.Contains(isbn, "9780441172719") {
					select {
					case <-row2Done:
					case <-time.After(2 * time.Second):
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"docs":[{"key":"OL1W","title":"Dune","author_name":["Frank Herbert"],"edition_key":["OL1M"],"edition_count":10}]}`)),
					}, nil
				}
				closeOnce.Do(func() { close(row2Done) })
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"docs":[{"key":"OL1W","title":"Dune","author_name":["Frank Herbert"],"edition_key":["OL1M"],"edition_count":10}]}`)),
				}, nil
			}
			switch r.URL.Path {
			case "/books/OL1M.json":
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"key":"/books/OL1M","title":"Dune","works":[{"key":"/works/OL1W"}]}`))}, nil
			case "/works/OL1W.json":
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"title":"Dune","authors":[{"author":{"key":"/authors/OL1A"}}]}`))}, nil
			case "/authors/OL1A.json":
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"name":"Frank Herbert"}`))}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		}),
	}
	cat := New(st, svc, Options{CoverDir: filepath.Join(dir, "covers"), HTTPClient: client, RemoteRatePerSec: 1000})

	csvData := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Exclusive Shelf\n" +
		"1,Dune,Frank Herbert,,9780441172719,2,read\n" +
		"2,Dune,Frank Herbert,,9780593099322,5,read\n"
	var progress []ImportProgress
	_, err = cat.RunImport(context.Background(), u.ID, model.ImportGoodreadsCSV, strings.NewReader(csvData), func(p ImportProgress) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if len(progress) != 3 || progress[0].RowIndex != 0 || progress[0].TotalRows != 2 {
		t.Fatalf("progress events = %+v, want initial TotalRows=2 plus 2 row completions", progress)
	}
	seenRows := map[uint32]bool{progress[1].RowIndex: true, progress[2].RowIndex: true}
	if !seenRows[1] || !seenRows[2] {
		t.Fatalf("progress rows = %+v, want rows 1 and 2", progress)
	}
	w, ok := st.FindWorkByKey("/works/OL1W")
	if !ok {
		t.Fatal("missing materialized work")
	}
	detail, err := svc.GetBookDetail(u.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	// MergeImportedBook keeps the first non-zero rating: row 1 (rating 2 = 8 quarter-stars)
	// must win even though row 2 (rating 5 = 20) completed its Open Library lookup first.
	if detail.UserBook.Rating != 8 {
		t.Fatalf("deterministic rating = %v, want 2.0 / 8 (row 1 committed before row 2)", detail.UserBook.Rating)
	}
}

func TestImportMaxRowsLimit(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := service.New(st, service.Options{PBKDF2Iterations: 1000})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.test", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	cat := New(st, svc, Options{CoverDir: filepath.Join(dir, "covers"), DisableRemote: true})

	var b strings.Builder
	b.WriteString("Book Id,Title,Author,Exclusive Shelf\n")
	for i := range maxImportRows + 2 {
		fmt.Fprintf(&b, "%d,T%d,A,to-read\n", i+1, i+1)
	}
	_, err = cat.RunImport(context.Background(), u.ID, model.ImportGoodreadsCSV, strings.NewReader(b.String()), nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected maxImportRows error, got %v", err)
	}
}

func makeTestISBN13(n int) string {
	body := fmt.Sprintf("978000000%03d", n)
	sum := 0
	for i := range 12 {
		sum += int(body[i]-'0') * (1 + 2*(i%2))
	}
	check := (10 - sum%10) % 10
	return body + strconv.Itoa(check)
}

func TestCrossImportGoodreadsAndStoryGraphRoundTrip(t *testing.T) {
	var remoteCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			remoteCalls.Add(1)
			return mockJSON(http.StatusNotFound, `{}`), nil
		}),
	}
	c, st, svc, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	ctx := t.Context()

	isbn1 := makeTestISBN13(1)
	isbn2 := makeTestISBN13(2)
	isbn3 := makeTestISBN13(3)

	// Seed 3 local works (simulating an already-matched Goodreads catalog).
	w1 := checked(st.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	_ = checked(st.PutEdition(model.Edition{WorkID: w1.ID, Title: "Dune", ISBN13: isbn1, Format: model.FormatPaperback}))(t)
	w2 := checked(st.PutWork(model.Work{Key: "/works/OL2W", Title: "Project Hail Mary", Authors: []string{"Andy Weir"}}))(t)
	_ = checked(st.PutEdition(model.Edition{WorkID: w2.ID, Title: "Project Hail Mary", ISBN13: isbn2, Format: model.FormatHardcover}))(t)
	w3 := checked(st.PutWork(model.Work{Key: "/works/OL3W", Title: "The Hobbit", Authors: []string{"J. R. R. Tolkien"}}))(t)
	_ = checked(st.PutEdition(model.Edition{WorkID: w3.ID, Title: "The Hobbit", ISBN13: isbn3, Format: model.FormatPaperback}))(t)

	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN13", "Binding", "My Rating", "Date Read", "Date Added", "Bookshelves", "Exclusive Shelf", "Private Notes", "Read Count", "Owned Copies"},
		[]string{"1", "Dune", "Frank Herbert", isbn1, "Paperback", "4", "2024/05/10", "2024/01/15", "sci-fi-favs", "read", "GR note 1", "1", "1"},
		[]string{"2", "Project Hail Mary", "Andy Weir", isbn2, "Hardcover", "5", "", "2023/11/01", "favorites", "read", "GR note 2", "1", "0"},
		[]string{"3", "The Hobbit", "J. R. R. Tolkien", isbn3, "Paperback", "3", "", "2024/02/01", "", "currently-reading", "", "0", "0"},
	)
	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Date Added", "Dates Read", "Star Rating", "Review", "Moods", "Pace", "Character- or Plot-Driven?", "Strong Character Development?", "Content Warning Description", "Tags", "Owned?"},
		// Matches w1 by ISBN-13: enriches StartedDate, upgrades 4.0 -> 4.25, preserves Finished & earlier AddedAt, cleans HTML review.
		[]string{"Dune", "Frank Herbert", isbn1, "paperback", "to-read", "2023/06/01", "2024/05/01-2024/05/10", "4.25", "<div>Read this book.&nbsp;<br><br>Line 2</div>", "adventurous, reflective", "medium", "A mix", "Yes", "desert heat", "classics", "Yes"},
		// Matches w2 locally by title+author with an Audible ASIN (no ISBN): upgrades undated finish, preserves 5.0 vs 3.25!
		[]string{"Project Hail Mary", "Andy Weir", "B08G9PRS1K", "audio", "read", "2025/01/01", "2024/03/01-2024/03/12", "3.25", "<p>Loved it</p>", "funny", "fast", "plot", "Yes", "", "audiobooks", "Yes"},
		// Matches w3 locally with blank ISBN: upgrades Reading -> Paused!
		[]string{"The Hobbit", "J. R. R. Tolkien", "", "ebook", "paused", "2024/02/01", "", "3.5", "", "", "", "", "", "", "re-read-later", "No"},
	)

	// Goodreads -> StoryGraph
	j1 := checked(c.RunImport(ctx, alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	j2 := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if j1.MatchedRows != 3 || j2.MatchedRows != 3 || remoteCalls.Load() != 0 {
		t.Fatalf("GR->SG matched=%d/%d remoteCalls=%d (want 3/3 and 0)", j1.MatchedRows, j2.MatchedRows, remoteCalls.Load())
	}
	page := checked(svc.ListBooks(alice, service.BooksFilter{ShelfSlot: -1}))(t)
	if page.Total != 3 {
		t.Fatalf("total books = %d, want 3 (zero duplicates)", page.Total)
	}
	wantSkip := model.SkipColMoods | model.SkipColPace | model.SkipColFocus | model.SkipColStrongDev
	if j2.SkippedLegacyCols != wantSkip {
		t.Fatalf("j2.SkippedLegacyCols = 0x%x, want 0x%x", j2.SkippedLegacyCols, wantSkip)
	}
	d1 := checked(svc.GetBookDetail(alice, w1.ID))(t)
	if len(d1.ReadThroughs) != 1 || d1.ReadThroughs[0].StartedDate != 20240501 || d1.ReadThroughs[0].EndedDate != 20240510 ||
		d1.UserBook.Rating != 17 || d1.UserBook.Status != model.StatusFinished ||
		d1.UserBook.AddedAt != time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC).Unix() ||
		d1.UserBookText.ReviewText != "Read this book.\n\nLine 2" ||
		d1.UserBookText.PrivateNotes != "GR note 1" ||
		d1.UserBookText.ContentWarningNote != "desert heat" ||
		len(d1.Shelves) != 2 || d1.UserBook.ProfileOverrideMask != 0 || d1.UserBook.ProfileOverride != 0 ||
		d1.UserBook.ToneOverridden || d1.UserBook.ToneOverride != 0 {
		t.Fatalf("GR->SG Dune = %+v, text=%+v, reads=%+v, shelves=%+v", d1.UserBook, d1.UserBookText, d1.ReadThroughs, d1.Shelves)
	}
	d2 := checked(svc.GetBookDetail(alice, w2.ID))(t)
	if len(d2.ReadThroughs) != 1 || d2.ReadThroughs[0].StartedDate != 20240301 || d2.ReadThroughs[0].EndedDate != 20240312 ||
		d2.UserBook.Rating != 20 || d2.UserBook.OwnedFormats != model.OwnAudiobook || d2.UserBookText.PrivateNotes != "GR note 2" {
		t.Fatalf("GR->SG PHM = %+v, reads=%+v", d2.UserBook, d2.ReadThroughs)
	}
	d3 := checked(svc.GetBookDetail(alice, w3.ID))(t)
	if d3.UserBook.Status != model.StatusPaused || d3.UserBook.Rating != 14 {
		t.Fatalf("GR->SG Hobbit = %+v", d3.UserBook)
	}

	// StoryGraph -> Goodreads on a fresh user (bob)
	_, _, _, _, bob := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	// Use bob in the same store:
	bobUser := checked(svc.RegisterLocal(service.RegisterInput{Handle: "carol", Email: "carol@example.test", Password: "long password"}))(t)
	_ = bob
	j3 := checked(c.RunImport(ctx, bobUser.ID, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	j4 := checked(c.RunImport(ctx, bobUser.ID, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	if j3.MatchedRows != 3 || j4.MatchedRows != 3 || remoteCalls.Load() != 0 {
		t.Fatalf("SG->GR matched=%d/%d remoteCalls=%d (want 3/3 and 0)", j3.MatchedRows, j4.MatchedRows, remoteCalls.Load())
	}
	dc1 := checked(svc.GetBookDetail(bobUser.ID, w1.ID))(t)
	if len(dc1.ReadThroughs) != 1 || dc1.ReadThroughs[0].StartedDate != 20240501 || dc1.ReadThroughs[0].EndedDate != 20240510 ||
		dc1.UserBook.Rating != 17 || dc1.UserBook.Status != model.StatusFinished ||
		dc1.UserBookText.PrivateNotes != "GR note 1" || dc1.UserBookText.ReviewText != "Read this book.\n\nLine 2" {
		t.Fatalf("SG->GR Dune = %+v, text=%+v, reads=%+v", dc1.UserBook, dc1.UserBookText, dc1.ReadThroughs)
	}
	dc3 := checked(svc.GetBookDetail(bobUser.ID, w3.ID))(t)
	if dc3.UserBook.Status != model.StatusPaused || dc3.UserBook.Rating != 14 {
		t.Fatalf("SG->GR Hobbit = %+v", dc3.UserBook)
	}
}

func TestBatchISBNPrefetchCachesAndFallback(t *testing.T) {
	t.Run("30 ISBNs use 2 batch requests and zero isbn/author calls", func(t *testing.T) {
		var batchCalls, isbnCalls, authorCalls, workCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/api/books":
					batchCalls.Add(1)
					bibs := strings.Split(r.URL.Query().Get("bibkeys"), ",")
					out := make(map[string]map[string]any, len(bibs))
					for _, bib := range bibs {
						isbn := strings.TrimPrefix(bib, "ISBN:")
						num := strings.TrimPrefix(isbn[:12], "978000000")
						n, _ := strconv.Atoi(num)
						out[bib] = map[string]any{
							"bib_key": bib,
							"details": map[string]any{
								"key":     fmt.Sprintf("/books/OL%dM", 100+n),
								"title":   fmt.Sprintf("Batch Book %d", n),
								"works":   []map[string]string{{"key": fmt.Sprintf("/works/OL%dW", 100+n)}},
								"authors": []map[string]string{{"key": fmt.Sprintf("/authors/OL%dA", 100+n), "name": fmt.Sprintf("Author %d", n)}},
								"isbn_13": []string{isbn},
							},
						}
					}
					b, _ := json.Marshal(out)
					return mockJSON(http.StatusOK, string(b)), nil
				case strings.HasPrefix(r.URL.Path, "/isbn/"):
					isbnCalls.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				case strings.HasPrefix(r.URL.Path, "/authors/"):
					authorCalls.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				case strings.HasPrefix(r.URL.Path, "/works/"):
					workCalls.Add(1)
					return mockJSON(http.StatusOK, `{"title":"Work Title","description":"Blurb"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, _, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		rows := [][]string{{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf"}}
		for i := 1; i <= 30; i++ {
			rows = append(rows, []string{strconv.Itoa(i), fmt.Sprintf("Batch Book %d", i), fmt.Sprintf("Author %d", i), makeTestISBN13(i), "read"})
		}
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvFixture(t, rows...)), nil))(t)
		if job.MatchedRows != 30 {
			t.Fatalf("batch matched = %d, want 30", job.MatchedRows)
		}
		if batchCalls.Load() != 2 {
			t.Fatalf("batchCalls = %d, want 2 (25 + 5)", batchCalls.Load())
		}
		if isbnCalls.Load() != 0 || authorCalls.Load() != 0 {
			t.Fatalf("unexpected isbnCalls=%d authorCalls=%d (want 0, 0)", isbnCalls.Load(), authorCalls.Load())
		}
		if workCalls.Load() != 30 {
			t.Fatalf("workCalls = %d, want 30", workCalls.Load())
		}
	})

	t.Run("batch 404 falls back gracefully to /isbn/*.json and caches author", func(t *testing.T) {
		var batchCalls, isbnCalls, authorCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					batchCalls.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				case "/isbn/" + makeTestISBN13(1) + ".json":
					isbnCalls.Add(1)
					return mockJSON(http.StatusOK, `{"key":"/books/OL201M","title":"One","works":[{"key":"/works/OL201W"}]}`), nil
				case "/isbn/" + makeTestISBN13(2) + ".json":
					isbnCalls.Add(1)
					return mockJSON(http.StatusOK, `{"key":"/books/OL202M","title":"Two","works":[{"key":"/works/OL202W"}]}`), nil
				case "/isbn/" + makeTestISBN13(3) + ".json":
					isbnCalls.Add(1)
					return mockJSON(http.StatusOK, `{"key":"/books/OL203M","title":"Three","works":[{"key":"/works/OL203W"}]}`), nil
				case "/works/OL201W.json", "/works/OL202W.json", "/works/OL203W.json":
					return mockJSON(http.StatusOK, `{"title":"Shared Author Work","authors":[{"author":{"key":"/authors/OL999A"}}]}`), nil
				case "/authors/OL999A.json":
					authorCalls.Add(1)
					return mockJSON(http.StatusOK, `{"name":"Shared Author"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, _, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		csvData := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "One", "Shared Author", makeTestISBN13(1), "read"},
			[]string{"2", "Two", "Shared Author", makeTestISBN13(2), "read"},
			[]string{"3", "Three", "Shared Author", makeTestISBN13(3), "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvData), nil))(t)
		if job.MatchedRows != 3 {
			t.Fatalf("fallback matched = %d, want 3", job.MatchedRows)
		}
		if batchCalls.Load() != 1 || isbnCalls.Load() != 3 || authorCalls.Load() != 1 {
			t.Fatalf("batch=%d isbn=%d author=%d, want 1/3/1", batchCalls.Load(), isbnCalls.Load(), authorCalls.Load())
		}
	})

	t.Run("incomplete /api/books batch entry falls back to /isbn/*.json", func(t *testing.T) {
		var batchCalls, isbnFallbackCalls atomic.Int32
		isbn1 := makeTestISBN13(51)
		isbn2 := makeTestISBN13(52)
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					batchCalls.Add(1)
					// First entry has valid key in details but empty title & no works/authors (triggers Work.Validate() plain error).
					body := fmt.Sprintf(`{"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL501M"}},"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL502M","title":"Good Two","works":[{"key":"/works/OL502W"}],"authors":[{"key":"/authors/OL502A","name":"Author Two"}],"isbn_13":["%s"]}}}`, isbn1, isbn1, isbn2, isbn2, isbn2)
					return mockJSON(http.StatusOK, body), nil
				case "/isbn/" + isbn1 + ".json":
					isbnFallbackCalls.Add(1)
					return mockJSON(http.StatusOK, `{"key":"/books/OL501M","title":"Recovered One","works":[{"key":"/works/OL501W"}]}`), nil
				case "/works/OL501W.json":
					return mockJSON(http.StatusOK, `{"title":"Recovered One","authors":[{"author":{"key":"/authors/OL501A"}}]}`), nil
				case "/authors/OL501A.json":
					return mockJSON(http.StatusOK, `{"name":"Author One"}`), nil
				case "/works/OL502W.json":
					return mockJSON(http.StatusOK, `{"title":"Good Two","authors":[{"author":{"key":"/authors/OL502A"}}]}`), nil
				case "/authors/OL502A.json":
					return mockJSON(http.StatusOK, `{"name":"Author Two"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, _, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		csvData := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Recovered One", "Author One", isbn1, "read"},
			[]string{"2", "Good Two", "Author Two", isbn2, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvData), nil))(t)
		if job.MatchedRows != 2 || batchCalls.Load() != 1 || isbnFallbackCalls.Load() != 1 {
			t.Fatalf("incomplete batch fallback: matched=%d batch=%d fallback=%d (want 2/1/1)", job.MatchedRows, batchCalls.Load(), isbnFallbackCalls.Load())
		}
	})

	t.Run("single ISBN import fetches /isbn/*.json once not twice", func(t *testing.T) {
		var batchCalls, isbnCalls atomic.Int32
		isbn := makeTestISBN13(42)
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					batchCalls.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				case "/isbn/" + isbn + ".json":
					isbnCalls.Add(1)
					return mockJSON(http.StatusOK, `{"key":"/books/OL342M","title":"Solo Book","works":[{"key":"/works/OL342W"}]}`), nil
				case "/works/OL342W.json":
					return mockJSON(http.StatusOK, `{"title":"Solo Book","authors":[{"author":{"key":"/authors/OL342A"}}]}`), nil
				case "/authors/OL342A.json":
					return mockJSON(http.StatusOK, `{"name":"Solo Author"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, _, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		csvData := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Solo Book", "Solo Author", isbn, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvData), nil))(t)
		if job.MatchedRows != 1 || batchCalls.Load() != 0 || isbnCalls.Load() != 1 {
			t.Fatalf("solo import: matched=%d batch=%d isbn=%d (want 1/0/1)", job.MatchedRows, batchCalls.Load(), isbnCalls.Load())
		}
	})

	t.Run("work cache avoids refetching shared work across editions", func(t *testing.T) {
		var workCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/works/OL555W.json":
					workCalls.Add(1)
					return mockJSON(http.StatusOK, `{"title":"Cached Work","authors":[{"author":{"key":"/authors/OL555A"}}]}`), nil
				case "/authors/OL555A.json":
					return mockJSON(http.StatusOK, `{"name":"Cache Author"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}
		c, _, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		if _, err := c.getWorkJSON(t.Context(), "/works/OL555W"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.getWorkJSON(t.Context(), "/works/OL555W"); err != nil {
			t.Fatal(err)
		}
		if workCalls.Load() != 1 {
			t.Fatalf("workCalls = %d, want 1", workCalls.Load())
		}
	})
}

func TestGoodreadsNonExclusiveStatusShelves(t *testing.T) {
	// Test end-to-end CSV parsing via RunImport (DisableRemote leaves rows unmatched with RawStatus + RawJSON preserved).
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
	csvData := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "Exclusive Shelf", "Bookshelves"},
		[]string{"101", "Dropped Book", "Author A", "to-read", "dnf, sci-fi"},
		[]string{"102", "Abandoned Book", "Author B", "currently-reading", "abandoned, fantasy"},
		[]string{"103", "Paused Book", "Author C", "to-read", "paused, classics"},
		[]string{"104", "Paused Reading", "Author D", "currently-reading", "paused, history"},
		[]string{"105", "Finished Book", "Author E", "read", "dnf, paused, favorites"},
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvData), nil))(t)
	if job.TotalRows != 5 {
		t.Fatalf("TotalRows = %d, want 5", job.TotalRows)
	}
	wantByTitle := map[string]struct {
		rawStatus string
		shelves   []string
	}{
		"Dropped Book":   {"dnf", []string{"sci-fi"}},
		"Abandoned Book": {"dnf", []string{"fantasy"}},
		"Paused Book":    {"paused", []string{"classics"}},
		"Paused Reading": {"paused", []string{"history"}},
		"Finished Book":  {"read", []string{"favorites"}},
	}
	seen := 0
	if err := st.ViewLibrary(alice, func(v store.LibraryView) error {
		v.ImportRows(job.ID, func(row model.ImportRow) bool {
			exp, ok := wantByTitle[row.RawTitle]
			if !ok {
				t.Errorf("unexpected row title %q", row.RawTitle)
				return true
			}
			seen++
			if row.RawStatus != exp.rawStatus {
				t.Errorf("%s: RawStatus = %q, want %q", row.RawTitle, row.RawStatus, exp.rawStatus)
			}
			var decoded importData
			if err := json.Unmarshal([]byte(row.RawJSON), &decoded); err != nil {
				t.Errorf("%s: unmarshal RawJSON: %v", row.RawTitle, err)
				return true
			}
			if !slices.Equal(decoded.Reading.Shelves, exp.shelves) {
				t.Errorf("%s: shelves = %v, want %v", row.RawTitle, decoded.Reading.Shelves, exp.shelves)
			}
			return true
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen != len(wantByTitle) {
		t.Fatalf("seen %d rows, want %d", seen, len(wantByTitle))
	}

	// Verify normalizeImport directly including "did-not-finish" and resulting Status values.
	for _, tc := range []struct {
		title     string
		exclusive string
		shelves   string
		status    model.Status
		custom    []string
	}{
		{"Dropped Book", "to-read", "dnf, sci-fi", model.StatusDNF, []string{"sci-fi"}},
		{"Did Not Finish", "to-read", "did-not-finish, mystery", model.StatusDNF, []string{"mystery"}},
		{"Abandoned Book", "currently-reading", "abandoned, fantasy", model.StatusDNF, []string{"fantasy"}},
		{"Paused Book", "to-read", "paused, classics", model.StatusPaused, []string{"classics"}},
		{"Paused Reading", "currently-reading", "paused, history", model.StatusPaused, []string{"history"}},
		{"Finished Book", "read", "dnf, paused, favorites", model.StatusFinished, []string{"favorites"}},
	} {
		row := map[string]string{
			"title":           tc.title,
			"author":          "Test Author",
			"exclusive shelf": tc.exclusive,
			"bookshelves":     tc.shelves,
		}
		data := normalizeImport(model.ImportGoodreadsCSV, func(k string) string { return row[k] })
		if data.Reading.Book.Status != tc.status {
			t.Errorf("%s: status = %v, want %v", tc.title, data.Reading.Book.Status, tc.status)
		}
		if !slices.Equal(data.Reading.Shelves, tc.custom) {
			t.Errorf("%s: shelves = %v, want %v", tc.title, data.Reading.Shelves, tc.custom)
		}
	}
}

func TestUnknownIdentifierDoesNotAttachConflictingEdition(t *testing.T) {
	ctx := t.Context()

	t.Run("offline strongly corroborated unresolved ISBN and ASIN match work-only without attaching conflicting edition", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		w := checked(st.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
		paper := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: "9780441172719", Format: model.FormatPaperback}))(t)

		// Strongly corroborated rows (full author + exact title) match work-only (EditionID=0, RawJSON preserved);
		// weak author (initial-only or missing) stays unmatched for manual review.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read", "Review"},
			[]string{"Dune", "Frank Herbert", "9780140449136", "hardcover", "read", "", "isbn note"},
			[]string{"Dune", "Frank Herbert", "B08G9PRS1K", "audio", "read", "", "asin note"},
			[]string{"Dune", "F. Herbert", "B08G9PRS1K", "audio", "read", "", "initial-only author"},
			[]string{"Dune", "", "9780140449136", "hardcover", "read", "", "missing author"},
		)
		job := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		if job.MatchedRows != 2 || job.NeedsReviewRows != 2 {
			t.Fatalf("offline unknown IDs = %+v, want 2 matched / 2 needs review", job)
		}
		_, rows := jobRows(t, st, alice, job.ID)
		for i := range 2 {
			r := rows[i]
			if r.Status != model.ImportRowMatched || r.ResolvedWorkID != w.ID || r.ResolvedEditionID != 0 ||
				r.ResolvedEditionID == paper.ID || r.RawJSON == "" || !strings.Contains(r.RawJSON, r.RawISBN) {
				t.Fatalf("row %d attached conflicting edition or lost RawJSON: %+v", i, r)
			}
		}
		for i := 2; i < 4; i++ {
			r := rows[i]
			if r.Status != model.ImportRowUnmatched || r.ResolvedEditionID != 0 || r.ResolvedWorkID != 0 || r.RawJSON == "" {
				t.Fatalf("weak row %d silently matched or lost RawJSON: %+v", i, r)
			}
		}
	})

	t.Run("online unresolved ISBN and ASIN match work with EditionID 0 and preserve RawJSON", func(t *testing.T) {
		var remoteCalls atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				remoteCalls.Add(1)
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		w := checked(st.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
		paper := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: "9780441172719", Format: model.FormatPaperback}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read", "Review"},
			[]string{"Dune", "Frank Herbert", "9780140449136", "hardcover", "read", "", "isbn note"},
			[]string{"Dune", "Frank Herbert", "B08G9PRS1K", "audio", "read", "", "asin note"},
		)
		job := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		if job.MatchedRows != 2 || remoteCalls.Load() == 0 {
			t.Fatalf("online job = %+v remoteCalls=%d, want 2 matched and ISBN lookup attempted", job, remoteCalls.Load())
		}
		_, rows := jobRows(t, st, alice, job.ID)
		for _, r := range rows {
			if r.ResolvedWorkID != w.ID || r.ResolvedEditionID != 0 {
				t.Fatalf("row attached conflicting edition %d (paper=%d): %+v", r.ResolvedEditionID, paper.ID, r)
			}
			if r.RawJSON == "" || !strings.Contains(r.RawJSON, r.RawISBN) {
				t.Fatalf("unresolved identifier evidence discarded from RawJSON: %+v", r)
			}
		}
	})

	t.Run("shelved paperback plus unknown audiobook ASIN keeps ReadThrough.EditionID 0", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, svc, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		w := checked(st.PutWork(model.Work{Key: "/works/OL2W", Title: "Project Hail Mary", Authors: []string{"Andy Weir"}}))(t)
		paper := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Project Hail Mary", ISBN13: "9780593135204", Format: model.FormatPaperback}))(t)
		_ = checked(svc.AddBook(alice, service.AddBookInput{WorkID: w.ID, EditionID: paper.ID, Status: model.StatusTBR}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read", "Review"},
			[]string{"Project Hail Mary", "Andy Weir", "B08G9PRS1K", "audio", "read", "2024/03/01-2024/03/12", "great audio"},
		)
		job := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].ResolvedWorkID != w.ID || rows[0].ResolvedEditionID != 0 {
			t.Fatalf("row = %+v, want work %d and edition 0", rows[0], w.ID)
		}
		detail := checked(svc.GetBookDetail(alice, w.ID))(t)
		if detail.UserBook.EditionID != paper.ID {
			t.Fatalf("UserBook.EditionID = %d, want existing paperback %d", detail.UserBook.EditionID, paper.ID)
		}
		if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].EditionID != 0 {
			t.Fatalf("ReadThroughs = %+v, want single read with EditionID=0", detail.ReadThroughs)
		}
	})

	t.Run("identity lookup resolves ambiguity, trailing surname, and edition titles offline", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		_ = checked(st.PutWork(model.Work{Key: "/works/OL10W", Title: "Chronicle", Authors: []string{"Ada Author"}}))(t)
		_ = checked(st.PutWork(model.Work{Key: "/works/OL11W", Title: "Chronicle: Part One", Authors: []string{"Ada Author"}}))(t)
		dq := checked(st.PutWork(model.Work{Key: "/works/OL12W", Title: "Don Quixote", Authors: []string{"Miguel de Cervantes"}}))(t)
		mc := checked(st.PutWork(model.Work{Key: "/works/OL13W", Title: "Le Comte de Monte-Cristo", Authors: []string{"Alexandre Dumas"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: mc.ID, Title: "The Count of Monte Cristo", Format: model.FormatPaperback}))(t)

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Chronicle: Part Two", "Ada Author", "", "ebook", "to-read", ""},
			[]string{"Don Quixote", "Miguel de Cervantes Saavedra", "", "ebook", "to-read", ""},
			[]string{"The Count of Monte Cristo", "Alexandre Dumas", "", "paperback", "to-read", ""},
		)
		job := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous {
			t.Fatalf("Chronicle: Part Two = %+v, want ImportRowAmbiguous", rows[0])
		}
		if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != dq.ID {
			t.Fatalf("Don Quixote = %+v, want matched to %d", rows[1], dq.ID)
		}
		if rows[2].Status != model.ImportRowMatched || rows[2].ResolvedWorkID != mc.ID {
			t.Fatalf("The Count of Monte Cristo = %+v, want matched to %d", rows[2], mc.ID)
		}
	})
}

func buildTestArchive(t *testing.T, works []olarchive.WorkRecord, opts olarchive.WriterOptions) *olarchive.Reader {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ol-archive.bin")
	if _, err := olarchive.Build(path, works, opts); err != nil {
		t.Fatalf("olarchive.Build: %v", err)
	}
	r, err := olarchive.Open(path)
	if err != nil {
		t.Fatalf("olarchive.Open: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestOLArchiveOfflineCatalogOperations(t *testing.T) {
	duneISBN13, ok13 := olarchive.ParseISBN13("9780441172719")
	if !ok13 {
		t.Fatal("failed to parse dune ISBN-13")
	}
	duneISBN10 := "0441172717"
	audioISBN13, okAudio := olarchive.ParseISBN13("9781427201447")
	if !okAudio {
		t.Fatal("failed to parse audio ISBN-13")
	}
	works := []olarchive.WorkRecord{
		{
			OLWorkNum:        101,
			Title:            "Dune",
			Subtitle:         "Desert Planet",
			Authors:          []string{"Frank Herbert"},
			FirstPublishYear: 1965,
			SeedPopularity:   950,
			CoverID:          777,
			SeriesName:       "Dune Saga",
			SeriesPosition:   "1",
			Description:      "Arrakis, the desert planet.",
			Subjects:         []string{"Science fiction", "Politics", "Ecology"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 201,
					Title:        "Dune",
					ISBN13:       duneISBN13,
					ISBN10:       duneISBN10,
					Format:       olarchive.FormatPrint,
					Pages:        658,
					PublishYear:  1990,
					Publisher:    "Ace Books",
					Language:     "/languages/eng",
					CoverID:      888,
					Contributors: []olarchive.Contributor{{Name: "John Schoenherr", Role: "Illustrator"}},
				},
				{
					OLEditionNum: 202,
					Title:        "Dune (Unabridged)",
					ISBN13:       audioISBN13,
					Format:       olarchive.FormatAudiobook,
					Pages:        999, // audiobooks must normalize PageCount to 0
					PublishYear:  2007,
					Publisher:    "Macmillan Audio",
					Language:     "eng",
					Contributors: []olarchive.Contributor{{Name: "Scott Brick", Role: "Narrator"}},
				},
			},
		},
		{
			OLWorkNum:        305,
			Title:            "A Wizard of Earthsea",
			Authors:          []string{"Ursula K. Le Guin"},
			FirstPublishYear: 1968,
			SeedPopularity:   820,
			CoverID:          555,
			SeriesName:       "Earthsea Cycle",
			SeriesPosition:   "1",
			Description:      "Ged learns the art of magic.",
			Subjects:         []string{"Fantasy fiction", "Classic literature"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 405,
					Title:        "A Wizard of Earthsea",
					Format:       olarchive.FormatEbook,
					PublishYear:  2012,
					Language:     "eng",
				},
			},
		},
	}

	arch := buildTestArchive(t, works, olarchive.WriterOptions{})
	c, st, _, alice, _ := setup(t, Options{
		DisableRemote: true,
		OLArchive:     arch,
	})
	ctx := t.Context()

	// 1. LocalOnly search (no L3 HTTP) falls back to local L2 archive when L1 has <8 hits.
	localOnlyRes := checked(c.SearchCombined(ctx, alice, "Earthsea", SearchOptions{LocalOnly: true}))(t)
	if len(localOnlyRes.Hits) != 1 || localOnlyRes.Hits[0].Work.Key != "/works/OL305W" ||
		localOnlyRes.Hits[0].Edition.OpenLibraryKey != "/books/OL405M" ||
		localOnlyRes.Hits[0].Work.SeedPopularity != 820 || localOnlyRes.Hits[0].Work.ID != 0 {
		t.Fatalf("local-only search hit = %+v", localOnlyRes.Hits)
	}

	// 2. IncludeRemote=true search also finds L2 works cleanly with materializable keys.
	coldRes := checked(c.SearchCombined(ctx, alice, "Earthsea", SearchOptions{IncludeRemote: true}))(t)
	if len(coldRes.Hits) != 1 || coldRes.Hits[0].Work.Key != "/works/OL305W" ||
		coldRes.Hits[0].Edition.OpenLibraryKey != "/books/OL405M" ||
		coldRes.Hits[0].Work.SeedPopularity != 820 || coldRes.Hits[0].Work.ID != 0 {
		t.Fatalf("cold search hit = %+v", coldRes.Hits)
	}

	// 3. ISBN-13 and ISBN-10 lookup resolve directly via L2 with zero HTTP calls.
	isbn13Res := checked(c.SearchCombined(ctx, alice, "978-0-441-17271-9", SearchOptions{}))(t)
	if len(isbn13Res.Hits) != 1 || isbn13Res.Hits[0].Work.Key != "/works/OL101W" ||
		isbn13Res.Hits[0].Edition.OpenLibraryKey != "/books/OL201M" ||
		isbn13Res.Hits[0].Edition.PageCount != 658 || isbn13Res.Hits[0].Edition.ISBN13 != "9780441172719" {
		t.Fatalf("ISBN-13 lookup = %+v", isbn13Res.Hits)
	}
	isbn10Res := checked(c.SearchCombined(ctx, alice, "0441172717", SearchOptions{}))(t)
	if len(isbn10Res.Hits) != 1 || isbn10Res.Hits[0].Work.Key != "/works/OL101W" ||
		isbn10Res.Hits[0].Edition.OpenLibraryKey != "/books/OL201M" {
		t.Fatalf("ISBN-10 lookup = %+v", isbn10Res.Hits)
	}

	// 4. Edition picker returns L2 editions with zero HTTP calls.
	eds := checked(c.ListRemoteEditions(ctx, "/works/OL101W", 10))(t)
	if len(eds) != 2 || eds[0].OpenLibraryKey != "/books/OL201M" ||
		eds[1].OpenLibraryKey != "/books/OL202M" || eds[1].Format != model.FormatAudiobook ||
		eds[1].PageCount != 0 || eds[1].OpenLibraryCoverID != 777 {
		t.Fatalf("ListRemoteEditions = %+v", eds)
	}

	// 5. MaterializeOpenLibrary persists Work, Edition, and WorkMeta (description/subjects/series) into L1.
	w, ed, err := c.MaterializeOpenLibrary(ctx, "/works/OL101W", "/books/OL201M", "")
	ok(t, err)
	if w.ID == 0 || w.Key != "/works/OL101W" || w.SeedPopularity != 950 || w.Year != 1965 ||
		w.MedianPages != 658 || w.GenreThemes&model.GenreSciFi == 0 {
		t.Fatalf("materialized work = %+v", w)
	}
	if ed.ID == 0 || ed.WorkID != w.ID || ed.OpenLibraryKey != "/books/OL201M" ||
		ed.ISBN13 != "9780441172719" || ed.ISBN10 != "0441172717" || ed.OpenLibraryCoverID != 888 ||
		ed.Language != "eng" || ed.Publisher != "Ace Books" {
		t.Fatalf("materialized edition = %+v", ed)
	}
	meta, hasMeta := st.GetWorkMeta(w.ID)
	if !hasMeta || meta.Description != "Arrakis, the desert planet." || meta.Subtitle != "Desert Planet" ||
		meta.SeriesName != "Dune Saga" || meta.SeriesPosition != "1" || len(meta.Subjects) != 3 {
		t.Fatalf("materialized WorkMeta = %+v (ok=%v)", meta, hasMeta)
	}

	// Materializing mismatched work/edition keys must fail with ErrConflict.
	if _, _, err := c.MaterializeOpenLibrary(ctx, "/works/OL305W", "/books/OL201M", ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("mismatched archive keys err = %v, want ErrConflict", err)
	}

	// 6. EnsureWorkMeta hydrates an L1 work that lacks description/subjects from L2 without HTTP.
	bareWork := checked(st.PutWork(model.Work{Key: "/works/OL305W", Title: "A Wizard of Earthsea", Authors: []string{"Ursula K. Le Guin"}}))(t)
	hydrated := checked(c.EnsureWorkMeta(ctx, bareWork.ID))(t)
	if hydrated.Description != "Ged learns the art of magic." || hydrated.SeriesName != "Earthsea Cycle" ||
		hydrated.SeriesPosition != "1" || len(hydrated.Subjects) != 2 {
		t.Fatalf("EnsureWorkMeta = %+v", hydrated)
	}
}

func TestOLArchiveImporterOffline(t *testing.T) {
	duneISBN13, _ := olarchive.ParseISBN13("9780441172719")
	hobbitISBN13, _ := olarchive.ParseISBN13("9780547928227")
	works := []olarchive.WorkRecord{
		{
			OLWorkNum:        101,
			Title:            "Dune",
			Authors:          []string{"Frank Herbert"},
			FirstPublishYear: 1965,
			SeedPopularity:   950,
			SeriesName:       "Dune",
			SeriesPosition:   "1",
			Description:      "Desert saga.",
			Subjects:         []string{"Science fiction"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 201,
					Title:        "Dune",
					ISBN13:       duneISBN13,
					ISBN10:       "0441172717",
					Format:       olarchive.FormatPrint,
					Pages:        658,
					PublishYear:  1990,
				},
			},
		},
		{
			OLWorkNum:        102,
			Title:            "The Hobbit",
			Authors:          []string{"J.R.R. Tolkien"},
			FirstPublishYear: 1937,
			SeedPopularity:   980,
			Description:      "There and back again.",
			Subjects:         []string{"Fantasy"},
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 202,
					Title:        "The Hobbit",
					ISBN13:       hobbitISBN13,
					Format:       olarchive.FormatPrint,
					Pages:        300,
					PublishYear:  2012,
				},
			},
		},
		{
			OLWorkNum:        103,
			Title:            "Left Hand of Darkness",
			Authors:          []string{"Ursula K. Le Guin"},
			FirstPublishYear: 1969,
			SeedPopularity:   900,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 203,
					Title:        "Left Hand of Darkness",
					Format:       olarchive.FormatPrint,
					Pages:        304,
				},
			},
		},
	}

	arch := buildTestArchive(t, works, olarchive.WriterOptions{})
	c, st, _, alice, _ := setup(t, Options{
		DisableRemote: true,
		OLArchive:     arch,
	})
	ctx := t.Context()

	// Goodreads CSV: known ISBN-13, known ISBN-10, unknown ISBN-13 (must stay unmatched with RawJSON!).
	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf", "My Rating"},
		[]string{"1", "Dune", "Frank Herbert", "", "9780441172719", "read", "5"},
		[]string{"2", "Dune", "Frank Herbert", "0441172717", "", "read", "4"},
		[]string{"3", "Mystery Novel", "Unknown Author", "", "9780306406157", "to-read", "0"},
	)
	grJob := checked(c.RunImport(ctx, alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	if grJob.MatchedRows != 2 || grJob.NeedsReviewRows != 1 {
		t.Fatalf("Goodreads job = %+v, want 2 matched / 1 needs review", grJob)
	}
	_, grRows := jobRows(t, st, alice, grJob.ID)
	if grRows[0].Status != model.ImportRowMatched || grRows[0].ResolvedWorkID == 0 || grRows[0].ResolvedEditionID == 0 {
		t.Fatalf("gr row 0 = %+v", grRows[0])
	}
	if grRows[1].Status != model.ImportRowMatched || grRows[1].ResolvedWorkID != grRows[0].ResolvedWorkID || grRows[1].ResolvedEditionID != grRows[0].ResolvedEditionID {
		t.Fatalf("gr row 1 did not deduplicate to same L2 work/ed: %+v vs %+v", grRows[1], grRows[0])
	}
	if grRows[2].Status != model.ImportRowUnmatched || grRows[2].RawJSON == "" || !strings.Contains(grRows[2].RawJSON, "9780306406157") {
		t.Fatalf("unknown ISBN row lost RawJSON evidence: %+v", grRows[2])
	}

	// StoryGraph CSV: known ISBN, no-identifier title+author resolved via cold index,
	// strongly corroborated unknown ASIN (matches work-only with EditionID=0 and RawJSON preserved),
	// and uncorroborated unknown ASIN (stays unmatched with RawJSON preserved).
	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"The Hobbit", "J.R.R. Tolkien", "9780547928227", "print", "read", "2024/01/10"},
		[]string{"Left Hand of Darkness", "Ursula K. Le Guin", "", "print", "to-read", ""},
		[]string{"The Hobbit", "J.R.R. Tolkien", "B08G9PRS1K", "audio", "read", "2024/02/01"},
		[]string{"Unknown Audiobook", "Nobody Known", "B09ZZZ1234", "audio", "read", "2024/02/02"},
	)
	sgJob := checked(c.RunImport(ctx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
	if sgJob.MatchedRows != 3 || sgJob.NeedsReviewRows != 1 {
		t.Fatalf("StoryGraph job = %+v, want 3 matched / 1 needs review", sgJob)
	}
	_, sgRows := jobRows(t, st, alice, sgJob.ID)
	if sgRows[0].Status != model.ImportRowMatched || sgRows[0].ResolvedEditionID == 0 {
		t.Fatalf("sg row 0 (Hobbit ISBN) = %+v", sgRows[0])
	}
	if sgRows[1].Status != model.ImportRowMatched || sgRows[1].ResolvedWorkID == 0 {
		t.Fatalf("sg row 1 (cold title+author) = %+v", sgRows[1])
	}
	if sgRows[2].Status != model.ImportRowMatched || sgRows[2].ResolvedWorkID != sgRows[0].ResolvedWorkID ||
		sgRows[2].ResolvedEditionID != 0 || !strings.Contains(sgRows[2].RawJSON, "B08G9PRS1K") {
		t.Fatalf("sg row 2 (corroborated ASIN) must match work-only with EditionID=0 and RawJSON preserved: %+v", sgRows[2])
	}
	if sgRows[3].Status != model.ImportRowUnmatched || sgRows[3].ResolvedWorkID != 0 ||
		sgRows[3].ResolvedEditionID != 0 || !strings.Contains(sgRows[3].RawJSON, "B09ZZZ1234") {
		t.Fatalf("sg row 3 (unknown ASIN) must remain unmatched with RawJSON preserved: %+v", sgRows[3])
	}
}

func TestOLArchiveFallbackToL3(t *testing.T) {
	l2ISBN, _ := olarchive.ParseISBN13("9780441172719")
	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum: 101,
			Title:     "Dune",
			Authors:   []string{"Frank Herbert"},
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 201, Title: "Dune", ISBN13: l2ISBN, Format: olarchive.FormatPrint},
			},
		},
	}, olarchive.WriterOptions{DisableColdIndex: true})

	var httpCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			switch r.URL.Path {
			case "/isbn/9780306406157.json":
				return mockJSON(http.StatusOK, `{"key":"/books/OL999M","title":"New Release","isbn_13":["9780306406157"],"works":[{"key":"/works/OL999W"}]}`), nil
			case "/works/OL999W.json":
				return mockJSON(http.StatusOK, `{"key":"/works/OL999W","title":"New Release","description":"Fresh off the press.","authors":[{"author":{"key":"/authors/OL9A"}}]}`), nil
			case "/authors/OL9A.json":
				return mockJSON(http.StatusOK, `{"name":"Fresh Author"}`), nil
			case "/search.json":
				return mockJSON(http.StatusOK, `{"docs":[{"key":"/works/OL999W","title":"New Release","author_name":["Fresh Author"],"edition_key":["OL999M"],"edition_count":1}]}`), nil
			case "/works/OL999W/editions.json":
				return mockJSON(http.StatusOK, `{"entries":[{"key":"/books/OL999M","title":"New Release","isbn_13":["9780306406157"]}]}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	c, st, _, alice, _ := setup(t, Options{
		HTTPClient: client,
		OLArchive:  arch,
	})
	ctx := t.Context()

	// L2 hit MUST make zero HTTP calls.
	hit := checked(c.SearchCombined(ctx, alice, "9780441172719", SearchOptions{}))(t)
	if len(hit.Hits) != 1 || hit.Hits[0].Work.Key != "/works/OL101W" || httpCalls.Load() != 0 {
		t.Fatalf("L2 hit triggered HTTP (%d calls) or wrong hit: %+v", httpCalls.Load(), hit.Hits)
	}
	_ = checked(c.ListRemoteEditions(ctx, "/works/OL101W", 5))(t)
	if httpCalls.Load() != 0 {
		t.Fatalf("L2 ListRemoteEditions triggered HTTP (%d calls)", httpCalls.Load())
	}

	// L2 miss falls back cleanly to L3 HTTP for search, editions, and materialize.
	missSearch := checked(c.SearchCombined(ctx, alice, "New Release", SearchOptions{IncludeRemote: true}))(t)
	if len(missSearch.Hits) != 1 || missSearch.Hits[0].Work.Key != "/works/OL999W" || httpCalls.Load() == 0 {
		t.Fatalf("L2 miss cold search did not fall back to L3: %+v (calls=%d)", missSearch.Hits, httpCalls.Load())
	}
	w, ed, err := c.MaterializeOpenLibrary(ctx, "", "", "9780306406157")
	ok(t, err)
	if w.Key != "/works/OL999W" || ed.OpenLibraryKey != "/books/OL999M" {
		t.Fatalf("L3 fallback materialize = %+v / %+v", w, ed)
	}
	if meta, ok := st.GetWorkMeta(w.ID); !ok || meta.Description != "Fresh off the press." {
		t.Fatalf("L3 fallback WorkMeta = %+v", meta)
	}
	remoteEds := checked(c.ListRemoteEditions(ctx, "/works/OL999W", 5))(t)
	if len(remoteEds) != 1 || remoteEds[0].OpenLibraryKey != "/books/OL999M" {
		t.Fatalf("L3 fallback ListRemoteEditions = %+v", remoteEds)
	}

	// Cold index with >= 5 L2 hits satisfies Enter-key search without touching L3 HTTP.
	var many []olarchive.WorkRecord
	for i := 1; i <= 5; i++ {
		many = append(many, olarchive.WorkRecord{
			OLWorkNum: uint32(500 + i),
			Title:     fmt.Sprintf("Starlight Volume %d", i),
			Authors:   []string{"Author"},
			Editions:  []olarchive.EditionRecord{{OLEditionNum: uint32(600 + i), Title: fmt.Sprintf("Starlight Volume %d", i)}},
		})
	}
	richArch := buildTestArchive(t, many, olarchive.WriterOptions{})
	var richCalls atomic.Int32
	richClient := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			richCalls.Add(1)
			return mockJSON(http.StatusOK, `{"docs":[]}`), nil
		}),
	}
	cRich, _, _, aliceRich, _ := setup(t, Options{
		HTTPClient: richClient,
		OLArchive:  richArch,
	})
	richRes := checked(cRich.SearchCombined(ctx, aliceRich, "Starlight", SearchOptions{IncludeRemote: true}))(t)
	if len(richRes.Hits) != 5 || richCalls.Load() != 0 {
		t.Fatalf("expected 5 L2 hits with 0 L3 calls, got %d hits and %d calls", len(richRes.Hits), richCalls.Load())
	}
}

func TestOLArchiveReviewRegressions(t *testing.T) {
	t.Run("rejects unverified caller ISBN on ISBN-less archive edition", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 305,
				Title:     "A Wizard of Earthsea",
				Authors:   []string{"Ursula K. Le Guin"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 405, Title: "A Wizard of Earthsea", Format: olarchive.FormatEbook},
				},
			},
		}, olarchive.WriterOptions{})
		c, st, _, _, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

		// Caller supplies an unrelated ISBN alongside an ISBN-less archive edition key.
		if _, _, err := c.MaterializeOpenLibrary(t.Context(), "/works/OL305W", "/books/OL405M", "9780306406157"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("expected ErrConflict for unverified caller ISBN on archive edition, got %v", err)
		}
		if _, found := st.FindEditionByISBN("9780306406157"); found {
			t.Fatal("unrelated ISBN must not be persisted or indexed")
		}
		if _, found := st.FindEditionByOpenLibraryKey("/books/OL405M"); found {
			t.Fatal("edition must not be materialized on ISBN conflict")
		}

		// Materializing without the unverified ISBN succeeds cleanly with empty ISBN fields.
		_, ed, err := c.MaterializeOpenLibrary(t.Context(), "/works/OL305W", "/books/OL405M", "")
		ok(t, err)
		if ed.ISBN13 != "" || ed.ISBN10 != "" {
			t.Fatalf("expected empty ISBNs, got %+v", ed)
		}
	})

	t.Run("cold-index import requires title match and never falls back to author-only", func(t *testing.T) {
		// Archive has ONLY "Dune Messiah" with 5 editions — no "Dune".
		var messiahEds []olarchive.EditionRecord
		for i := range 5 {
			messiahEds = append(messiahEds, olarchive.EditionRecord{
				OLEditionNum: uint32(700 + i),
				Title:        "Dune Messiah",
				Format:       olarchive.FormatPrint,
			})
		}
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      102,
				Title:          "Dune Messiah",
				Authors:        []string{"Frank Herbert"},
				SeedPopularity: 900,
				Editions:       messiahEds,
			},
		}, olarchive.WriterOptions{})
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune", "Frank Herbert", "", "print", "read", "2024/01/05"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowUnmatched || rows[0].ResolvedWorkID != 0 || rows[0].RawJSON == "" {
			t.Fatalf("Dune must not auto-match Dune Messiah: %+v", rows[0])
		}
	})

	t.Run("cold-index import respects format and avoids attaching wrong edition", func(t *testing.T) {
		printISBN, _ := olarchive.ParseISBN13("9780441172719")
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 101,
				Title:     "Dune",
				Authors:   []string{"Frank Herbert"},
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 201,
						Title:        "Dune",
						ISBN13:       printISBN,
						Format:       olarchive.FormatPrint,
						Pages:        658,
						CoverID:      888,
					},
				},
			},
			{
				OLWorkNum: 102,
				Title:     "The Martian",
				Authors:   []string{"Andy Weir"},
				Editions: []olarchive.EditionRecord{
					{
						OLEditionNum: 202,
						Title:        "The Martian",
						Format:       olarchive.FormatPrint,
						Pages:        369,
						CoverID:      555,
					},
					{
						OLEditionNum: 203,
						Title:        "The Martian",
						Format:       olarchive.FormatAudiobook,
					},
				},
			},
		}, olarchive.WriterOptions{})
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})

		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Dune", "Frank Herbert", "", "audio", "read", "2024/01/10"},
			[]string{"The Martian", "Andy Weir", "", "audio", "read", "2024/02/10"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID == 0 || rows[0].ResolvedEditionID != 0 {
			t.Fatalf("Dune audiobook row attached wrong edition: %+v", rows[0])
		}
		if duneEds := st.ListEditions(rows[0].ResolvedWorkID); len(duneEds) != 0 {
			t.Fatalf("expected 0 editions materialized for mismatched format work, got %+v", duneEds)
		}
		if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedEditionID == 0 {
			t.Fatalf("The Martian audiobook row did not attach audiobook edition: %+v", rows[1])
		}
		ed, ok := st.GetEdition(rows[1].ResolvedEditionID)
		if !ok || ed.Format != model.FormatAudiobook || ed.OpenLibraryKey != "/books/OL203M" {
			t.Fatalf("The Martian resolved edition = %+v (ok=%v), want audiobook /books/OL203M", ed, ok)
		}
	})

	t.Run("OverlayWorkMeta fills missing fields without WAL writes or L1 mutation", func(t *testing.T) {
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum:      901,
				Title:          "Foundation",
				Subtitle:       "Galactic Empire",
				Authors:        []string{"Isaac Asimov"},
				Description:    "Psychohistory predicts the fall.",
				SeriesName:     "Foundation",
				SeriesPosition: "1",
				Subjects:       []string{"Science fiction", "Empire"},
			},
		}, olarchive.WriterOptions{})
		c, st, _, _, _ := setup(t, Options{DisableRemote: true, OLArchive: arch})
		w := checked(st.PutWork(model.Work{Key: "/works/OL901W", Title: "Foundation", Authors: []string{"Isaac Asimov"}}))(t)
		lsnBefore := st.LSN()

		meta := c.OverlayWorkMeta(w, model.WorkMeta{WorkID: w.ID})
		if meta.Subtitle != "Galactic Empire" || meta.Description != "Psychohistory predicts the fall." ||
			meta.SeriesName != "Foundation" || meta.SeriesPosition != "1" || len(meta.Subjects) != 2 {
			t.Fatalf("OverlayWorkMeta = %+v", meta)
		}
		if st.LSN() != lsnBefore {
			t.Fatalf("OverlayWorkMeta wrote to WAL: LSN %d -> %d", lsnBefore, st.LSN())
		}
		if stored, ok := st.GetWorkMeta(w.ID); ok && (stored.Description != "" || stored.Subtitle != "" || len(stored.Subjects) != 0) {
			t.Fatalf("OverlayWorkMeta mutated L1 WorkMeta: %+v", stored)
		}
	})
}

func TestAnnotateExcludesSoftDeletedBooks(t *testing.T) {
	c, st, svc, alice, _ := setup(t, Options{DisableRemote: true})
	live := checked(st.PutWork(model.Work{Title: "Signal Live", Authors: []string{"Alice Author"}}))(t)
	trashed := checked(st.PutWork(model.Work{Title: "Signal Trashed", Authors: []string{"Alice Author"}}))(t)
	trashedEd := checked(st.PutEdition(model.Edition{WorkID: trashed.ID, Title: "Signal Trashed", ISBN13: "9780140449136"}))(t)

	_ = checked(svc.AddBook(alice, service.AddBookInput{WorkID: live.ID, Status: model.StatusReading}))(t)
	_ = checked(svc.AddBook(alice, service.AddBookInput{WorkID: trashed.ID, EditionID: trashedEd.ID, Status: model.StatusFinished}))(t)
	ok(t, svc.RemoveBook(alice, trashed.ID, false))

	var deletedAt int64
	ok(t, st.ViewLibrary(alice, func(v store.LibraryView) error {
		b, found := v.GetBook(trashed.ID)
		if !found {
			t.Fatalf("expected trashed book %d to remain soft-deleted in store", trashed.ID)
		}
		deletedAt = b.DeletedAt
		return nil
	}))
	if deletedAt == 0 {
		t.Fatal("expected soft-deleted book DeletedAt > 0")
	}

	got := checked(c.SearchCombined(t.Context(), alice, "Signal", SearchOptions{LocalOnly: true}))(t)
	byID := make(map[uint32]SearchHit, len(got.Hits))
	for _, h := range got.Hits {
		byID[h.Work.ID] = h
	}
	if len(byID) != 2 {
		t.Fatalf("expected 2 search hits, got %+v", got.Hits)
	}
	if h := byID[live.ID]; !h.InLibrary || h.UserStatus != model.StatusReading {
		t.Fatalf("live book hit = %+v, want InLibrary=true Status=%v", h, model.StatusReading)
	}
	if h := byID[trashed.ID]; h.InLibrary || h.UserStatus != 0 {
		t.Fatalf("trashed book hit = %+v, want InLibrary=false Status=0", h)
	}

	isbnGot := checked(c.SearchCombined(t.Context(), alice, trashedEd.ISBN13, SearchOptions{LocalOnly: true}))(t)
	if len(isbnGot.Hits) != 1 || isbnGot.Hits[0].InLibrary || isbnGot.Hits[0].UserStatus != 0 {
		t.Fatalf("trashed ISBN hit = %+v, want single hit with InLibrary=false Status=0", isbnGot.Hits)
	}

	ann := checked(c.annotate(alice, []SearchHit{{Work: live}, {Work: trashed}}))(t)
	if !ann.Hits[0].InLibrary || ann.Hits[0].UserStatus != model.StatusReading {
		t.Fatalf("annotate live hit = %+v, want InLibrary=true Status=%v", ann.Hits[0], model.StatusReading)
	}
	if ann.Hits[1].InLibrary || ann.Hits[1].UserStatus != 0 {
		t.Fatalf("annotate trashed hit = %+v, want InLibrary=false Status=0", ann.Hits[1])
	}

	ok(t, svc.RestoreBook(alice, trashed.ID))
	restored := checked(c.SearchCombined(t.Context(), alice, trashedEd.ISBN13, SearchOptions{LocalOnly: true}))(t)
	if len(restored.Hits) != 1 || !restored.Hits[0].InLibrary || restored.Hits[0].UserStatus != model.StatusFinished {
		t.Fatalf("restored ISBN hit = %+v, want InLibrary=true Status=%v", restored.Hits, model.StatusFinished)
	}
}
