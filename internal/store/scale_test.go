package store

import (
	"bytes"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

type scale struct {
	works, editions, users, booksPerUser, logsPerBook int
}

func scaleSetting(t testing.TB, name string, fallback int) int {
	t.Helper()
	raw, set := os.LookupEnv(name)
	if !set {
		return fallback
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || uint64(int(n)) != n {
		t.Fatalf("%s must be a nonnegative count: %q", name, raw)
	}
	return int(n)
}

const searchScaleWorks = 500_000

func scaleWork(i int) model.Work {
	adjectives := [...]string{"Silent", "Lost", "Hidden", "Forgotten", "Last"}
	nouns := [...]string{"Harbor", "Garden", "Tower", "Valley", "Library", "Forest", "Island"}
	places := [...]string{"North", "West", "Old Town", "Silver Coast"}
	given := [...]string{"Ada", "Mara", "Jonas", "Elena", "Idris", "Nina"}
	syllables := [...]string{"al", "bar", "cor", "den", "el", "far", "gan", "hal", "il", "jor", "kel", "lin",
		"mor", "nel", "or", "par", "quin", "ren", "sel", "tor", "ul", "val", "wen", "yor", "zen", "dra", "tre", "bra"}
	// Four syllables give each work a distinct surname through 28^4 works.
	var name strings.Builder
	n := i
	for range 4 {
		name.WriteString(syllables[n%len(syllables)])
		n /= len(syllables)
	}
	title := fmt.Sprintf("The %s %s of the %s %d", adjectives[i%len(adjectives)], nouns[i%len(nouns)], places[i%len(places)], i)
	surname := name.String()
	author := given[i%len(given)] + " " + strings.ToUpper(surname[:1]) + surname[1:]
	return model.Work{Key: "work-" + strconv.Itoa(i), Title: title, Authors: []string{author},
		ReadingProfile: model.PaceUnhurried, ToneMask: model.ToneAtmospheric}
}

var scaleSearches = []struct {
	op    string
	query func(model.Work) string
}{
	{"SearchTitleAuthor", func(w model.Work) string {
		title, author := strings.Fields(w.Title), strings.Fields(w.Authors[0])
		// Use a title word plus a surname prefix shared with nearby works.
		surname := author[1]
		return title[2] + " " + surname[:len(surname)-2]
	}},
	{"SearchExactTitle", func(w model.Work) string { return w.Title }},
	{"SearchStopword", func(model.Work) string { return "the" }},
}

func seedScale(t testing.TB, s *Store, cfg scale) {
	t.Helper()
	for i := range cfg.works {
		capture(s.PutWork(scaleWork(i))).must(t)
	}
	for i := range cfg.editions {
		edition := model.Edition{WorkID: uint32(i%cfg.works + 1),
			ISBN13: fmt.Sprintf("%013d", i), Format: model.FormatPrint, PageCount: 320}
		if i%4 == 0 {
			edition.Title = fmt.Sprintf("Alternate title %d", i)
		}
		capture(s.PutEdition(edition)).must(t)
	}
	for i := range cfg.users {
		user := capture(s.CreateUser(model.User{Key: fmt.Sprintf("key-%d", i), Handle: fmt.Sprintf("reader-%d", i)})).must(t)
		for j := range cfg.booksPerUser {
			workID := uint32((i*17+j)%cfg.works + 1)
			book := capture(s.PutUserBook(user.ID, model.UserBook{WorkID: workID, Status: model.StatusReading})).must(t)
			read := capture(s.PutReadThrough(user.ID, model.ReadThrough{UserBookID: book.ID,
				WorkID: workID, StartedDate: 20261201})).must(t)
			for k := range cfg.logsPerBook {
				capture(s.AppendProgress(user.ID, model.ProgressLog{ReadThroughID: read.ID,
					LoggedAt: int64(k), Value: uint32(k)})).must(t)
			}
		}
	}
}

func TestScaleProfile(t *testing.T) {
	cfg := scale{
		works:        scaleSetting(t, "PZ_SCALE_WORKS", 2000),
		editions:     scaleSetting(t, "PZ_SCALE_EDITIONS", 3000),
		users:        scaleSetting(t, "PZ_SCALE_USERS", 200),
		booksPerUser: scaleSetting(t, "PZ_SCALE_BOOKS_PER_USER", 50),
		logsPerBook:  scaleSetting(t, "PZ_SCALE_LOGS_PER_BOOK", 4),
	}
	books := uint64(cfg.users) * uint64(cfg.booksPerUser)
	if cfg.booksPerUser > cfg.works || (cfg.editions > 0 && cfg.works == 0) {
		t.Fatal("scale needs at least one work for editions and enough distinct works per library")
	}
	if books > uint64(^uint32(0)) || books*uint64(cfg.logsPerBook) > uint64(^uint32(0)) {
		t.Fatal("scale exceeds dense ID capacity")
	}

	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() {
		if s != nil {
			check(t, s.Close())
		}
	})
	seedScale(t, s, cfg)
	want := counts{uint32(cfg.works), uint32(cfg.editions), uint32(cfg.users), uint32(books),
		uint32(books), uint32(books * uint64(cfg.logsPerBook))}
	equal(t, s.recordCounts(), want)
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	t.Logf("scale works=%d editions=%d users=%d books=%d read_throughs=%d logs=%d HeapAlloc=%d HeapInuse=%d Sys=%d",
		want[0], want[1], want[2], want[3], want[4], want[5], mem.HeapAlloc, mem.HeapInuse, mem.Sys)

	start := time.Now()
	check(t, s.Compact())
	compaction := time.Since(start)
	size := capture(os.Stat(filepath.Join(dir, "snapshot.bin"))).must(t).Size()
	t.Logf("compaction duration=%s snapshot_bytes=%d", compaction, size)
	check(t, s.Close())
	s = nil
	runtime.GC()
	start = time.Now()
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Logf("cold_open duration=%s", time.Since(start))
	equal(t, s.recordCounts(), want)

	runtime.GC()
	runtime.ReadMemStats(&mem)
	x := &s.search
	t.Logf("catalog_text_bytes=%d edition_text_bytes=%d author_text_bytes=%d unique_authors=%d",
		len(s.workText), len(s.editionText), len(s.authorText), len(s.authors)-1)
	t.Logf("search_index terms=%d vocab_bytes=%d term_bytes=%d postings_bytes=%d exact_title_bytes=%d high_df_terms=%d high_df_bytes=%d eytz_bytes=%d gc_num=%d gc_pause_ms=%.3f cold_heap_alloc=%d cold_heap_inuse=%d cold_sys=%d",
		len(x.baseVocab), len(x.baseVocab)*16, len(x.baseVocabBytes), len(x.basePostings),
		len(x.baseExactTitle)*16+len(x.baseTitleHeads)*4, len(x.baseHighDFIdx), len(x.baseHighDFIdx)*12+len(x.baseHighDF)*4,
		len(x.baseEytz)*12, mem.NumGC, float64(mem.PauseTotalNs)/float64(time.Millisecond), mem.HeapAlloc, mem.HeapInuse, mem.Sys)

	const samples = 256
	if cfg.users > 0 {
		profileLatency(t, "ViewLibrary", samples, func(i int) {
			visitLibrary(t, s, uint32(i%cfg.users+1))
		})
	}
	if cfg.works > 0 {
		profileLatency(t, "GetWork", samples, func(i int) {
			if _, ok := s.GetWork(uint32(i%cfg.works + 1)); !ok {
				t.Fatal("seeded work missing")
			}
		})
		for _, tc := range scaleSearches {
			queries := scaleQueries(s, cfg.works, tc.query)
			profileLatency(t, tc.op, len(queries), func(i int) {
				if len(s.SearchWorks(queries[i], 20)) == 0 {
					t.Fatal("seeded search returned no results")
				}
			})
		}
	}

	if books > 0 {
		profileLatency(t, "AppendProgressNoSync", samples, func(i int) {
			capture(s.AppendProgress(1, model.ProgressLog{ReadThroughID: 1, Value: uint32(i)})).must(t)
		})
		check(t, s.Close())
		// Reopen with durable commits and replay the no-sync samples first.
		s = nil
		runtime.GC()
		s = capture(Open(dir, Options{})).must(t)
		profileLatency(t, "AppendProgressSync", 64, func(i int) {
			capture(s.AppendProgress(1, model.ProgressLog{ReadThroughID: 1, Value: uint32(i)})).must(t)
		})
	}
}

func profileLatency(t *testing.T, op string, n int, fn func(int)) {
	durations := make([]time.Duration, n)
	for i := range durations {
		start := time.Now()
		fn(i)
		durations[i] = time.Since(start)
	}
	slices.Sort(durations)
	at := func(p int) time.Duration { return durations[(n*p+99)/100-1] }
	t.Logf("latency op=%s samples=%d p50=%s p95=%s p99=%s", op, n, at(50), at(95), at(99))
}

func visitLibrary(t testing.TB, s *Store, userID uint32) {
	t.Helper()
	check(t, s.ViewLibrary(userID, func(v LibraryView) error {
		v.Books(func(model.UserBook) bool { return true })
		return nil
	}))
}

func benchmarkStore(b *testing.B, opts Options) *Store {
	b.Helper()
	s := capture(Open(b.TempDir(), opts)).must(b)
	b.Cleanup(func() { check(b, s.Close()) })
	b.ReportAllocs()
	return s
}

func BenchmarkPutWorkNoSync(b *testing.B) {
	s := benchmarkStore(b, Options{DisableSync: true})
	w := model.Work{Title: "Benchmark work", Authors: []string{"Author"}}
	for b.Loop() {
		capture(s.PutWork(w)).must(b)
	}
}

func BenchmarkAppendProgressNoSync(b *testing.B) { benchmarkProgress(b, Options{DisableSync: true}) }
func BenchmarkAppendProgressSync(b *testing.B)   { benchmarkProgress(b, Options{}) }

func benchmarkProgress(b *testing.B, opts Options) {
	s := benchmarkStore(b, opts)
	f := seedFixture(b, s)
	p := model.ProgressLog{ReadThroughID: f.read.ID, Value: 60}
	for b.Loop() {
		capture(s.AppendProgress(f.user.ID, p)).must(b)
	}
}

func TestGroupCommitThroughput(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	wal := &countedWAL{walFile: s.wal}
	s.wal = wal
	const writes = 4096
	latencies := make([]time.Duration, writes)
	start := time.Now()
	appendProgressParallel(t, s, f, latencies)
	elapsed := time.Since(start)
	p50, p95, p99 := progressPercentiles(latencies)
	if wal.syncs >= writes || wal.writes != wal.syncs {
		t.Fatalf("%d writes used %d WriteAt calls and %d syncs", writes, wal.writes, wal.syncs)
	}
	t.Logf("%.0f durable writes/s, p50=%s p95=%s p99=%s, %.2f writes/batch",
		writes/elapsed.Seconds(), p50, p95, p99, float64(writes)/float64(wal.syncs))
}

func BenchmarkAppendProgressSyncParallel(b *testing.B) {
	s := benchmarkStore(b, Options{})
	f := seedFixture(b, s)
	wal := &countedWAL{walFile: s.wal}
	s.wal = wal
	latencies := make([]time.Duration, b.N)
	b.ResetTimer()
	appendProgressParallel(b, s, f, latencies)
	b.StopTimer()
	p50, p95, p99 := progressPercentiles(latencies)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
	b.ReportMetric(float64(p50.Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(p95.Nanoseconds()), "p95-ns")
	b.ReportMetric(float64(p99.Nanoseconds()), "p99-ns")
	b.ReportMetric(float64(b.N)/float64(wal.syncs), "writes/batch")
}

func appendProgressParallel(t testing.TB, s *Store, f fixture, latencies []time.Duration) {
	t.Helper()
	const workers = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := range workers {
		wg.Go(func() {
			<-start
			p := model.ProgressLog{ReadThroughID: f.read.ID, Value: 60}
			for i := worker; i < len(latencies); i += workers {
				start := time.Now()
				_, err := s.AppendProgress(f.user.ID, p)
				latencies[i] = time.Since(start)
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func progressPercentiles(latencies []time.Duration) (p50, p95, p99 time.Duration) {
	slices.Sort(latencies)
	at := func(p int) time.Duration { return latencies[(len(latencies)*p+99)/100-1] }
	return at(50), at(95), at(99)
}

func BenchmarkViewLibrary(b *testing.B) {
	s := benchmarkStore(b, Options{DisableSync: true})
	seedScale(b, s, scale{works: 200, editions: 300, users: 20, booksPerUser: 50, logsPerBook: 4})
	for b.Loop() {
		visitLibrary(b, s, 1)
	}
}

func BenchmarkCompact(b *testing.B) {
	s := benchmarkStore(b, Options{DisableSync: true})
	seedScale(b, s, scale{works: 200, editions: 300, users: 20, booksPerUser: 50, logsPerBook: 4})
	for b.Loop() {
		check(b, s.Compact())
	}
}

func BenchmarkColdLoad(b *testing.B) {
	s := benchmarkStore(b, Options{DisableSync: true})
	seedScale(b, s, scale{works: 200, editions: 300, users: 20, booksPerUser: 50, logsPerBook: 4})
	check(b, s.Compact())
	dir := s.dir
	check(b, s.Close())
	for b.Loop() {
		loaded := capture(Open(dir, Options{DisableSync: true})).must(b)
		check(b, loaded.Close())
	}
}

func scaleQueries(s *Store, works int, query func(model.Work) string) []string {
	queries := make([]string, 256)
	for i := range queries {
		w, _ := s.GetWork(uint32(1 + i*1789%works))
		queries[i] = query(w)
	}
	return queries
}

func BenchmarkSearchWorks(b *testing.B) {
	works := scaleSetting(b, "PZ_SCALE_WORKS", searchScaleWorks)
	if works == 0 {
		b.Skip("search benchmark requires works")
	}
	s := benchmarkStore(b, Options{DisableSync: true})
	seedScale(b, s, scale{works: works, editions: scaleSetting(b, "PZ_SCALE_EDITIONS", 0)})
	check(b, s.Compact())
	for _, tc := range scaleSearches {
		queries := scaleQueries(s, works, tc.query)
		b.Run(tc.op, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if len(s.SearchWorks(queries[i%len(queries)], 20)) == 0 {
					b.Fatal("seeded search returned no results")
				}
				i++
			}
		})
	}
}

func BenchmarkHTMLCardRender(b *testing.B) {
	card := template.Must(template.New("book-card").Parse(`
<article class="book-card">
  <h2><a href="/works/{{.WorkID}}">{{.Title}}</a></h2>
  <p>{{range $i, $author := .Authors}}{{if $i}}, {{end}}{{$author}}{{end}}</p>
  <p>{{.Year}} · {{.Format}} <span class="rating-badge">{{.Rating}} / 5</span></p>
  <form method="post" action="/library/books">
    <input type="hidden" name="work_id" value="{{.WorkID}}">
    <button type="submit">Add to library</button>
  </form>
</article>`))
	book := struct {
		Title   string
		Authors []string
		Year    int
		Format  string
		WorkID  uint32
		Rating  string
	}{"The Harbor & the Sea", []string{"Mara O’Neill", "Ada Rivera"}, 2024, "Paperback", 17891, "4.5"}
	var out bytes.Buffer
	check(b, card.Execute(&out, book))
	b.ReportAllocs()
	for b.Loop() {
		out.Reset()
		check(b, card.Execute(&out, book))
	}
}
