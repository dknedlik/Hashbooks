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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pagezero/internal/model"
	"pagezero/internal/service"
	"pagezero/internal/store"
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

func setup(t *testing.T, opts Options) (*Catalog, *store.Store, *service.Service, uint32, uint32) {
	t.Helper()
	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	alice := checked(svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.test", Password: "long password"}))(t)
	bob := checked(svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.test", Password: "long password"}))(t)
	opts.CoverDir = t.TempDir()
	return New(st, svc, opts), st, svc, alice.ID, bob.ID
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
		if r.UserAgent() != "PageZero/0.1 (+https://hashbooks.org)" {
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
		work.GenreThemes != model.GenrePhilosophy|model.GenreClassics|model.GenreSciFi|model.GenreFiction {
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
		respond(w, `{"docs":[]}`)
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
	c, st, svc, _, _ := setup(t, Options{HTTPClient: testClient(t, origin, target), OpenLibraryBaseURL: origin.URL, SearchTimeout: 150 * time.Millisecond})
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
	for _, id := range []uint32{102, 103, 104, 105} {
		edition := checked(st.PutEdition(model.Edition{WorkID: work.ID, Format: model.FormatAudiobook, OpenLibraryCoverID: id}))(t)
		got := checked(c.ResolveCover(t.Context(), edition.ID))(t)
		want := RenderFallbackSVG(work.Title, work.Authors, work.ID, model.FormatAudiobook)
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
	if job.Status != model.ImportNeedsReview || job.NeedsReviewRows != 2 || len(progress) != 2 || progress[1].RowIndex != 2 {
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
	if job.NeedsReviewRows != 2 {
		t.Fatalf("StoryGraph job = %+v", job)
	}
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 1, ResolveAction{Kind: ResolveCreateLocal}))
	pick := checked(st.PutWork(model.Work{Title: "Different title"}))(t)
	pickEd := checked(st.PutEdition(model.Edition{WorkID: pick.ID, Format: model.FormatEbook}))(t)
	ok(t, c.ResolveImportRow(ctx, alice, job.ID, 2, ResolveAction{Kind: ResolvePickWork, WorkID: pick.ID, EditionID: pickEd.ID}))
	job, rows := jobRows(t, st, alice, job.ID)
	detail := checked(svc.GetBookDetail(alice, rows[0].ResolvedWorkID))(t)
	ed := detail.Editions[0]
	b := detail.UserBook
	if job.Status != model.ImportCompleted || ed.Title != "Audio Book" || ed.ASIN != "B000000000" ||
		ed.Format != model.FormatAudiobook || len(ed.Contributors) != 2 || len(detail.Work.Authors) != 0 ||
		b.Status != model.StatusPaused || b.Rating != 15 || b.OwnedFormats != model.OwnAudiobook ||
		b.AddedAt != time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC).Unix() ||
		detail.EffectiveMoods != model.MoodDark|model.MoodTense || detail.EffectivePace != model.PaceMedium ||
		detail.EffectiveFocus != model.FocusBalanced || b.CharTraits.Get(model.TraitStrongDev) != model.TriYes ||
		b.CharTraits.Get(model.TraitLoveable) != model.TriNo || b.CharTraits.Get(model.TraitDiverse) != model.TriComplicated ||
		b.CharTraits.Get(model.TraitFlawed) != model.TriYes || detail.UserBookText.ReviewText != "First part\nSecond\nline" ||
		detail.UserBookText.ContentWarningNote != "violence & peril" || len(detail.Shelves) != 2 || len(detail.ReadThroughs) != 3 {
		t.Fatalf("StoryGraph book = %+v", detail)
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
		case "/isbn/9780140449136.json":
			http.NotFound(w, r)
		case "/search.json":
			switch r.URL.Query().Get("q") {
			case "Unique Writer":
				respond(w, `{"docs":[{"key":"OL13W","title":"Unique","author_name":["Writer"],"edition_key":["OL14M"]}]}`)
			case "Ambiguous Writer":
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
		return RawClassification{Moods: []string{"unsupported"}}, nil
	})
	if _, err := c.ClassifyWork(t.Context(), work.ID, 1, bad); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("invalid label = %v", err)
	}
	var calls atomic.Int32
	cl := classifierFunc(func(_ context.Context, got PublicWorkInput) (RawClassification, error) {
		calls.Add(1)
		want := PublicWorkInput{work.ID, "Public title", []string{"Writer"}, 2020, "Blurb", []string{"History"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("classifier input = %+v", got)
		}
		return RawClassification{Moods: []string{"dark", "reflective"}, GenreThemes: []string{"history"},
			Pace: model.PaceSlow, Focus: model.FocusCharacter, Model: "operator model", PromptVersion: "1"}, nil
	})
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(func() {
			got, err := c.ClassifyWork(t.Context(), work.ID, 1, cl)
			if err != nil || got.Moods != model.MoodDark|model.MoodReflective || got.TaxonomyVersion != 1 {
				t.Errorf("classification = %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	_ = checked(c.ClassifyWork(t.Context(), work.ID, 1, nil))(t)
	_ = checked(c.ClassifyWork(t.Context(), work.ID, 2, cl))(t)
	got := checked(c.ClassifyWork(t.Context(), work.ID, 1, nil))(t)
	if calls.Load() != 2 || got.TaxonomyVersion != 2 || got.GenreThemes != model.GenreHistory {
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
