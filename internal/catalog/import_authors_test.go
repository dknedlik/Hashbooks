package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
)

func TestImportPrefetchEmptyWorksFallsBackToISBNAndHydratesWork(t *testing.T) {
	t.Run("prefetched /api/books without details.works falls back to /isbn/<isbn>.json with no keyless stub", func(t *testing.T) {
		mythosISBN := makeTestISBN13(901)
		otherISBN := makeTestISBN13(902)
		var batchCalls, mythosISBNCalls, otherISBNCalls atomic.Int32

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					batchCalls.Add(1)
					// Mythos has valid edition key + title, but empty works & no authors.
					body := fmt.Sprintf(
						`{"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL901M","title":"Mythos","isbn_13":["%s"]}},`+
							`"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL902M","title":"Heroes","works":[{"key":"/works/OL902W"}],"authors":[{"key":"/authors/OL902A","name":"Stephen Fry"}],"isbn_13":["%s"]}}}`,
						mythosISBN, mythosISBN, mythosISBN,
						otherISBN, otherISBN, otherISBN,
					)
					return mockJSON(http.StatusOK, body), nil
				case "/isbn/" + mythosISBN + ".json":
					mythosISBNCalls.Add(1)
					return mockJSON(http.StatusOK, fmt.Sprintf(`{"key":"/books/OL901M","title":"Mythos","works":[{"key":"/works/OL901W"}],"isbn_13":["%s"]}`, mythosISBN)), nil
				case "/isbn/" + otherISBN + ".json":
					otherISBNCalls.Add(1)
					return mockJSON(http.StatusNotFound, `{}`), nil
				case "/works/OL901W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL901W","title":"Mythos","description":"Greek myths retold.","subjects":["Mythology","History"],"authors":[{"author":{"key":"/authors/OL901A"}}]}`), nil
				case "/authors/OL901A.json":
					return mockJSON(http.StatusOK, `{"name":"Stephen Fry"}`), nil
				case "/works/OL902W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL902W","title":"Heroes","description":"Greek heroes.","subjects":["Mythology"]}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Mythos", "Stephen Fry", mythosISBN, "hardcover", "read", ""},
			[]string{"Heroes", "Stephen Fry", otherISBN, "hardcover", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.MatchedRows != 2 || len(rows) != 2 {
			t.Fatalf("import job = %+v rows = %+v, want 2 matched", job, rows)
		}
		if batchCalls.Load() != 1 || mythosISBNCalls.Load() != 1 || otherISBNCalls.Load() != 0 {
			t.Fatalf("calls batch=%d mythosISBN=%d otherISBN=%d, want 1/1/0", batchCalls.Load(), mythosISBNCalls.Load(), otherISBNCalls.Load())
		}

		w, ok := st.GetWork(rows[0].ResolvedWorkID)
		if !ok {
			t.Fatal("resolved Mythos work not found")
		}
		if w.Key != "/works/OL901W" {
			t.Fatalf("Mythos work.Key = %q, want /works/OL901W", w.Key)
		}
		if !slices.Equal(w.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("Mythos work.Authors = %v, want [Stephen Fry]", w.Authors)
		}
		meta, hasMeta := st.GetWorkMeta(w.ID)
		if !hasMeta || meta.Description != "Greek myths retold." || len(meta.Subjects) != 2 {
			t.Fatalf("Mythos WorkMeta = %+v (ok=%v)", meta, hasMeta)
		}

		// Ensure no keyless stub work was left behind in L1.
		for id := uint32(1); id <= 10; id++ {
			work, exists := st.GetWork(id)
			if !exists {
				continue
			}
			if work.Key == "" {
				t.Fatalf("unexpected keyless stub work left in L1: %+v", work)
			}
		}
	})

	t.Run("prefetched /api/books with work link but empty authors falls back to /isbn/<isbn>.json", func(t *testing.T) {
		isbn1 := makeTestISBN13(903)
		isbn2 := makeTestISBN13(904)
		var isbn1FallbackCalls atomic.Int32

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					body := fmt.Sprintf(
						`{"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL903M","title":"Authorless Prefetch","works":[{"key":"/works/OL903W"}],"isbn_13":["%s"]}},`+
							`"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL904M","title":"Second Book","works":[{"key":"/works/OL904W"}],"authors":[{"key":"/authors/OL904A","name":"Second Author"}],"isbn_13":["%s"]}}}`,
						isbn1, isbn1, isbn1,
						isbn2, isbn2, isbn2,
					)
					return mockJSON(http.StatusOK, body), nil
				case "/isbn/" + isbn1 + ".json":
					isbn1FallbackCalls.Add(1)
					return mockJSON(http.StatusOK, fmt.Sprintf(`{"key":"/books/OL903M","title":"Authorless Prefetch","works":[{"key":"/works/OL903W"}],"authors":[{"key":"/authors/OL903A"}],"isbn_13":["%s"]}`, isbn1)), nil
				case "/works/OL903W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL903W","title":"Authorless Prefetch","description":"Desc."}`), nil
				case "/authors/OL903A.json":
					return mockJSON(http.StatusOK, `{"name":"Recovered Edition Author"}`), nil
				case "/works/OL904W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL904W","title":"Second Book"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		// Row 1 has empty CSV author so only /isbn/<isbn>.json can supply the author.
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Authorless Prefetch", "", isbn1, "paperback", "read", ""},
			[]string{"Second Book", "Second Author", isbn2, "paperback", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.MatchedRows != 2 {
			t.Fatalf("matched = %d, want 2", job.MatchedRows)
		}
		if isbn1FallbackCalls.Load() != 1 {
			t.Fatalf("isbn1FallbackCalls = %d, want 1", isbn1FallbackCalls.Load())
		}
		w, _ := st.GetWork(rows[0].ResolvedWorkID)
		if w.Key != "/works/OL903W" || !slices.Equal(w.Authors, []string{"Recovered Edition Author"}) {
			t.Fatalf("work = %+v, want key /works/OL903W and authors [Recovered Edition Author]", w)
		}
	})
}

func TestRemoteBookAuthorsFallbackFromWorkToEdition(t *testing.T) {
	isbn := makeTestISBN13(911)
	var deadAuthorCalls, edAuthorCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/isbn/" + isbn + ".json":
				return mockJSON(http.StatusOK, fmt.Sprintf(`{"key":"/books/OL911M","title":"Mythos","works":[{"key":"/works/OL911W"}],"authors":[{"key":"/authors/OL911A"}],"isbn_13":["%s"]}`, isbn)), nil
			case "/works/OL911W.json":
				// Non-empty work.Authors pointing to a 404 author record.
				return mockJSON(http.StatusOK, `{"key":"/works/OL911W","title":"Mythos","authors":[{"author":{"key":"/authors/OL404911A"}}]}`), nil
			case "/authors/OL404911A.json":
				deadAuthorCalls.Add(1)
				return mockJSON(http.StatusNotFound, `{}`), nil
			case "/authors/OL911A.json":
				edAuthorCalls.Add(1)
				return mockJSON(http.StatusOK, `{"name":"Stephen Fry"}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	c, _, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	hit, _, err := c.remoteBookWith(t.Context(), "", "", isbn, nil, nil)
	if err != nil {
		t.Fatalf("remoteBookWith err = %v", err)
	}
	if deadAuthorCalls.Load() != 1 || edAuthorCalls.Load() != 1 {
		t.Fatalf("author calls dead=%d ed=%d, want 1/1", deadAuthorCalls.Load(), edAuthorCalls.Load())
	}
	if !slices.Equal(hit.Work.Authors, []string{"Stephen Fry"}) {
		t.Fatalf("hit.Work.Authors = %v, want [Stephen Fry]", hit.Work.Authors)
	}
}

func TestImportCSVAuthorFallbackAndPersistBackfill(t *testing.T) {
	t.Run("ISBN match with empty OL authors does NOT persist CSV authors and allows authoritative backfill", func(t *testing.T) {
		isbn := makeTestISBN13(921)
		var serveAuthor atomic.Bool
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/isbn/" + isbn + ".json":
					return mockJSON(http.StatusOK, fmt.Sprintf(`{"key":"/books/OL921M","title":"Mythos","works":[{"key":"/works/OL921W"}],"isbn_13":["%s"]}`, isbn)), nil
				case "/works/OL921W.json":
					if serveAuthor.Load() {
						return mockJSON(http.StatusOK, `{"key":"/works/OL921W","title":"Mythos","description":"Greek myths.","authors":[{"author":{"key":"/authors/OL921A"}}]}`), nil
					}
					return mockJSON(http.StatusOK, `{"key":"/works/OL921W","title":"Mythos","description":"Greek myths."}`), nil
				case "/authors/OL921A.json":
					return mockJSON(http.StatusOK, `{"name":"Stephen Fry"}`), nil
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Mythos", "Untrusted CSV Typo Author", isbn, "hardcover", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.MatchedRows != 1 || len(rows) != 1 {
			t.Fatalf("job = %+v rows = %+v", job, rows)
		}
		w, _ := st.GetWork(rows[0].ResolvedWorkID)
		if w.Key != "/works/OL921W" || len(w.Authors) != 0 {
			t.Fatalf("CSV author contaminated shared work: %+v, want key /works/OL921W and empty Authors", w)
		}

		// Authoritative L3 metadata can now backfill Work.Authors cleanly.
		serveAuthor.Store(true)
		c.workMu.Lock()
		clear(c.workCache)
		c.workLRU.Init()
		c.workMu.Unlock()
		if _, err := c.EnsureWorkMeta(t.Context(), w.ID); err != nil {
			t.Fatalf("EnsureWorkMeta err = %v", err)
		}
		after, _ := st.GetWork(w.ID)
		if !slices.Equal(after.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("authoritative backfill Authors = %v, want [Stephen Fry]", after.Authors)
		}
	})

	t.Run("persistResolvedBook backfills authorless L1 work from authoritative metadata only and preserves classification", func(t *testing.T) {
		c, st, _, _, _ := setup(t, Options{DisableRemote: true})

		// Pre-existing authorless L1 work with classification fields.
		existing := checked(st.PutWork(model.Work{
			Key:         "/works/OL922W",
			Title:       "Mythos",
			Authors:     nil,
			Moods:       model.MoodFunny | model.MoodLighthearted,
			GenreThemes: model.GenreHistory,
			Pace:        model.PaceMedium,
			Focus:       model.FocusBalanced,
		}))(t)
		ok(t, st.PutClassification(existing.ID, model.Classification{
			Moods:       model.MoodFunny | model.MoodLighthearted,
			GenreThemes: model.GenreHistory,
			Pace:        model.PaceMedium,
			Focus:       model.FocusBalanced,
		}))

		// Unkeyed CSV preview must NOT contaminate an authorless shared L1 work.
		csvPreview := SearchHit{Work: model.Work{Title: "Mythos", Authors: []string{"User CSV Typo"}}}
		authorlessHit := SearchHit{
			Work:    model.Work{Key: "/works/OL922W", Title: "Mythos"},
			Edition: model.Edition{Title: "Mythos", OpenLibraryKey: "/books/OL922M", ISBN13: makeTestISBN13(922)},
		}
		wUnkeyed, _, err := c.persistResolvedBook(t.Context(), authorlessHit, model.WorkMeta{}, csvPreview)
		if err != nil {
			t.Fatalf("persistResolvedBook (unkeyed preview) err = %v", err)
		}
		if len(wUnkeyed.Authors) != 0 {
			t.Fatalf("unkeyed CSV preview contaminated shared work authors: %v", wUnkeyed.Authors)
		}

		// Authoritative OL metadata DOES backfill the authorless L1 work while preserving classification.
		authHit := SearchHit{
			Work:    model.Work{Key: "/works/OL922W", Title: "Mythos", Authors: []string{"Stephen Fry"}},
			Edition: model.Edition{Title: "Mythos", OpenLibraryKey: "/books/OL922M", ISBN13: makeTestISBN13(922)},
		}
		w, _, err := c.persistResolvedBook(t.Context(), authHit, model.WorkMeta{}, SearchHit{})
		if err != nil {
			t.Fatalf("persistResolvedBook err = %v", err)
		}
		if w.ID != existing.ID {
			t.Fatalf("work ID = %d, want %d", w.ID, existing.ID)
		}
		if !slices.Equal(w.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("backfilled Authors = %v, want [Stephen Fry]", w.Authors)
		}
		stored, _ := st.GetWork(existing.ID)
		if !slices.Equal(stored.Authors, []string{"Stephen Fry"}) ||
			stored.Moods != (model.MoodFunny|model.MoodLighthearted) ||
			stored.GenreThemes != model.GenreHistory ||
			stored.Pace != model.PaceMedium ||
			stored.Focus != model.FocusBalanced {
			t.Fatalf("stored work after backfill = %+v", stored)
		}

		// Subsequent persist with different authors must NOT overwrite valid non-empty authors.
		hit2 := SearchHit{
			Work:    model.Work{Key: "/works/OL922W", Title: "Mythos", Authors: []string{"Other Author"}},
			Edition: model.Edition{Title: "Mythos PB", OpenLibraryKey: "/books/OL923M", ISBN13: makeTestISBN13(923)},
		}
		w2, _, err := c.persistResolvedBook(t.Context(), hit2, model.WorkMeta{}, SearchHit{Work: model.Work{Key: "/works/OL922W", Authors: []string{"Wrong Author"}}})
		if err != nil {
			t.Fatalf("second persistResolvedBook err = %v", err)
		}
		if !slices.Equal(w2.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("existing valid authors overwritten: got %v, want [Stephen Fry]", w2.Authors)
		}

		// persistResolvedWorkOnly also backfills an authorless L1 work without overwriting non-empty authors.
		authorlessWork := checked(st.PutWork(model.Work{Key: "/works/OL924W", Title: "Troy"}))(t)
		wOnly, err := c.persistResolvedWorkOnly(t.Context(), SearchHit{Work: model.Work{Key: "/works/OL924W", Title: "Troy", Authors: []string{"Stephen Fry"}}}, model.WorkMeta{})
		if err != nil {
			t.Fatalf("persistResolvedWorkOnly err = %v", err)
		}
		if wOnly.ID != authorlessWork.ID || !slices.Equal(wOnly.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("persistResolvedWorkOnly work = %+v, want [Stephen Fry]", wOnly)
		}
		wOnly2, err := c.persistResolvedWorkOnly(t.Context(), SearchHit{Work: model.Work{Key: "/works/OL924W", Title: "Troy", Authors: []string{"Other"}}}, model.WorkMeta{})
		if err != nil {
			t.Fatalf("second persistResolvedWorkOnly err = %v", err)
		}
		if !slices.Equal(wOnly2.Authors, []string{"Stephen Fry"}) {
			t.Fatalf("persistResolvedWorkOnly overwrote authors: %v", wOnly2.Authors)
		}
	})
}

func TestEnsureWorkMetaBackfillsAuthorsFromL2AndL3(t *testing.T) {
	var nowMu sync.Mutex
	fakeNow := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}

	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:   610,
			Title:       "Mythos",
			Authors:     []string{"Stephen Fry"},
			Description: "L2 description.",
			Subjects:    []string{"Mythology"},
		},
	}, olarchive.WriterOptions{DisableColdIndex: true})

	var l3WorkCalls, l3AuthorCalls, emptyOLCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/works/OL620W.json":
				l3WorkCalls.Add(1)
				return mockJSON(http.StatusOK, `{"key":"/works/OL620W","title":"Heroes","description":"L3 desc.","subjects":["Mythology"],"authors":[{"author":{"key":"/authors/OL620A"}}]}`), nil
			case "/authors/OL620A.json":
				l3AuthorCalls.Add(1)
				return mockJSON(http.StatusOK, `{"name":"Stephen Fry"}`), nil
			case "/works/OL630W.json":
				emptyOLCalls.Add(1)
				return mockJSON(http.StatusOK, `{"key":"/works/OL630W","title":"No Authors Anywhere","description":"Existing.","subjects":["Fiction"]}`), nil
			default:
				return mockJSON(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	c, st, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		OLArchive:        arch,
		RemoteRatePerSec: 1000,
		Now:              nowFn,
	})
	defer func() { _ = c.Close() }()

	// 1. L2 backfill even when WorkMeta Description & Subjects are already present.
	wL2 := checked(st.PutWork(model.Work{Key: "/works/OL610W", Title: "Mythos", Authors: nil}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: wL2.ID, Description: "Already here.", Subjects: []string{"Mythology"}}))
	if _, err := c.EnsureWorkMeta(t.Context(), wL2.ID); err != nil {
		t.Fatalf("EnsureWorkMeta L2 err = %v", err)
	}
	gotL2, _ := st.GetWork(wL2.ID)
	if !slices.Equal(gotL2.Authors, []string{"Stephen Fry"}) {
		t.Fatalf("L2 backfilled Authors = %v, want [Stephen Fry]", gotL2.Authors)
	}

	// 2. L3 backfill even when WorkMeta Description & Subjects are already present.
	wL3 := checked(st.PutWork(model.Work{Key: "/works/OL620W", Title: "Heroes", Authors: nil}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: wL3.ID, Description: "Already here.", Subjects: []string{"Mythology"}}))
	if _, err := c.EnsureWorkMeta(t.Context(), wL3.ID); err != nil {
		t.Fatalf("EnsureWorkMeta L3 err = %v", err)
	}
	gotL3, _ := st.GetWork(wL3.ID)
	if !slices.Equal(gotL3.Authors, []string{"Stephen Fry"}) {
		t.Fatalf("L3 backfilled Authors = %v, want [Stephen Fry]", gotL3.Authors)
	}
	if l3WorkCalls.Load() != 1 || l3AuthorCalls.Load() != 1 {
		t.Fatalf("L3 calls work=%d author=%d, want 1/1", l3WorkCalls.Load(), l3AuthorCalls.Load())
	}

	// Calling EnsureWorkMeta again after authors+meta are populated must early-return with zero HTTP calls.
	if _, err := c.EnsureWorkMeta(t.Context(), wL3.ID); err != nil {
		t.Fatalf("second EnsureWorkMeta L3 err = %v", err)
	}
	if l3WorkCalls.Load() != 1 || l3AuthorCalls.Load() != 1 {
		t.Fatalf("expected early return after hydration, calls work=%d author=%d", l3WorkCalls.Load(), l3AuthorCalls.Load())
	}

	// 3. Work with genuinely missing OL authors stays bounded by workMetaCooldownMissing.
	wEmpty := checked(st.PutWork(model.Work{Key: "/works/OL630W", Title: "No Authors Anywhere", Authors: nil}))(t)
	ok(t, st.PutWorkMeta(model.WorkMeta{WorkID: wEmpty.ID, Description: "Existing.", Subjects: []string{"Fiction"}}))
	if !c.ScheduleEnsureWorkMeta(wEmpty.ID) {
		t.Fatal("expected authorless work to enqueue")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return emptyOLCalls.Load() == 1
	})
	// Wait briefly for finishWorkMetaJob to record cooldown.
	waitForCondition(t, 2*time.Second, func() bool {
		return !c.ScheduleEnsureWorkMeta(wEmpty.ID)
	})
	nowMu.Lock()
	fakeNow = fakeNow.Add(1 * time.Hour)
	nowMu.Unlock()
	if c.ScheduleEnsureWorkMeta(wEmpty.ID) {
		t.Fatal("expected authorless work to stay in 24h missing cooldown after 1h")
	}
}

func TestImportPrefetchEnrichmentTimeoutPreservesMatch(t *testing.T) {
	t.Run("per-row deadline during optional /isbn/ enrichment keeps valid prefetched match", func(t *testing.T) {
		isbn1 := makeTestISBN13(931)
		isbn2 := makeTestISBN13(932)
		var enrichCalls atomic.Int32

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					body := fmt.Sprintf(
						`{"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL931M","title":"Slow Enrich","works":[{"key":"/works/OL931W"}],"isbn_13":["%s"]}},`+
							`"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL932M","title":"Fast Book","works":[{"key":"/works/OL932W"}],"authors":[{"key":"/authors/OL932A","name":"Fast Author"}],"isbn_13":["%s"]}}}`,
						isbn1, isbn1, isbn1,
						isbn2, isbn2, isbn2,
					)
					return mockJSON(http.StatusOK, body), nil
				case "/works/OL931W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL931W","title":"Slow Enrich"}`), nil
				case "/works/OL932W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL932W","title":"Fast Book"}`), nil
				case "/isbn/" + isbn1 + ".json":
					enrichCalls.Add(1)
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, st, _, alice, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
			importRowTimeout: 60 * time.Millisecond,
		})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Slow Enrich", "Some Author", isbn1, "hardcover", "read", ""},
			[]string{"Fast Book", "Fast Author", isbn2, "hardcover", "read", ""},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if job.MatchedRows != 2 || len(rows) != 2 {
			t.Fatalf("job = %+v rows = %+v, want 2 matched (enrichment timeout must not downgrade match)", job, rows)
		}
		if enrichCalls.Load() != 1 {
			t.Fatalf("enrichCalls = %d, want 1", enrichCalls.Load())
		}
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID == 0 || rows[0].ResolvedEditionID == 0 {
			t.Fatalf("row 0 = %+v, want matched with valid work & edition IDs", rows[0])
		}
		w, ok := st.GetWork(rows[0].ResolvedWorkID)
		if !ok || w.Key != "/works/OL931W" {
			t.Fatalf("resolved work = %+v (ok=%v), want /works/OL931W", w, ok)
		}
	})

	t.Run("parent cancel during optional /isbn/ enrichment aborts import with context.Canceled", func(t *testing.T) {
		isbn1 := makeTestISBN13(933)
		isbn2 := makeTestISBN13(934)
		enteredEnrich := make(chan struct{})

		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/books":
					body := fmt.Sprintf(
						`{"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL933M","title":"Cancel Enrich","works":[{"key":"/works/OL933W"}],"isbn_13":["%s"]}},`+
							`"ISBN:%s":{"bib_key":"ISBN:%s","details":{"key":"/books/OL934M","title":"Second","works":[{"key":"/works/OL934W"}],"authors":[{"key":"/authors/OL934A","name":"Author"}],"isbn_13":["%s"]}}}`,
						isbn1, isbn1, isbn1,
						isbn2, isbn2, isbn2,
					)
					return mockJSON(http.StatusOK, body), nil
				case "/works/OL933W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL933W","title":"Cancel Enrich"}`), nil
				case "/works/OL934W.json":
					return mockJSON(http.StatusOK, `{"key":"/works/OL934W","title":"Second"}`), nil
				case "/isbn/" + isbn1 + ".json":
					select {
					case <-enteredEnrich:
					default:
						close(enteredEnrich)
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return mockJSON(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		c, _, _, alice, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
			importRowTimeout: 5 * time.Second,
		})
		sgCSV := csvFixture(t,
			[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
			[]string{"Cancel Enrich", "", isbn1, "hardcover", "read", ""},
			[]string{"Second", "Author", isbn2, "hardcover", "read", ""},
		)
		parentCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			<-enteredEnrich
			cancel()
		}()
		_, err := c.RunImport(parentCtx, alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunImport err = %v, want context.Canceled", err)
		}
	})
}

func TestFlightWaiterRefcountCancelAndCatalogCloseDrain(t *testing.T) {
	t.Run("sole waiter cancel aborts flightCtx immediately and allows fresh retry", func(t *testing.T) {
		var fl flight[string]
		started := make(chan struct{})
		aborted := make(chan struct{})

		callerCtx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, err := fl.do(callerCtx, "k1", func(flightCtx context.Context) (string, error) {
				close(started)
				<-flightCtx.Done()
				close(aborted)
				return "", flightCtx.Err()
			})
			errCh <- err
		}()
		<-started
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("sole waiter err = %v, want context.Canceled", err)
		}
		select {
		case <-aborted:
		case <-time.After(time.Second):
			t.Fatal("detached flightCtx was not canceled immediately after sole waiter left")
		}

		// Subsequent caller starts a fresh flight cleanly.
		val, err := fl.do(t.Context(), "k1", func(flightCtx context.Context) (string, error) {
			if flightCtx.Err() != nil {
				return "", flightCtx.Err()
			}
			return "fresh", nil
		})
		if err != nil || val != "fresh" {
			t.Fatalf("fresh retry = (%q, %v), want (fresh, nil)", val, err)
		}
	})

	t.Run("canceling last of two waiters aborts flightCtx immediately", func(t *testing.T) {
		var fl flight[string]
		started := make(chan struct{})
		aborted := make(chan struct{})

		ctx1, cancel1 := context.WithCancel(t.Context())
		ctx2, cancel2 := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			_, _ = fl.do(ctx1, "k2", func(flightCtx context.Context) (string, error) {
				close(started)
				<-flightCtx.Done()
				close(aborted)
				return "", flightCtx.Err()
			})
		})
		<-started
		wg.Go(func() {
			_, _ = fl.do(ctx2, "k2", func(context.Context) (string, error) {
				return "unexpected", nil
			})
		})
		time.Sleep(15 * time.Millisecond)

		// Cancel waiter 1: waiter 2 is still active, so flight must stay alive.
		cancel1()
		select {
		case <-aborted:
			t.Fatal("flight aborted while second waiter was still active")
		case <-time.After(25 * time.Millisecond):
		}

		// Cancel waiter 2: last waiter gone -> flight must abort immediately.
		cancel2()
		select {
		case <-aborted:
		case <-time.After(time.Second):
			t.Fatal("flight did not abort after last waiter canceled")
		}
		wg.Wait()
	})

	t.Run("Catalog.Close cancels and drains active flight goroutines", func(t *testing.T) {
		c, _, _, _, _ := setup(t, Options{})
		started := make(chan struct{})
		exiting := make(chan struct{})
		allowFinish := make(chan struct{})

		var callWG sync.WaitGroup
		callWG.Go(func() {
			_, _ = c.searches.do(t.Context(), "close-drain", func(flightCtx context.Context) ([]SearchHit, error) {
				close(started)
				<-flightCtx.Done()
				close(exiting)
				<-allowFinish
				return nil, flightCtx.Err()
			})
		})
		<-started

		closed := make(chan error, 1)
		go func() {
			closed <- c.Close()
		}()

		// Close() must cancel flightCtx promptly.
		select {
		case <-exiting:
		case <-time.After(time.Second):
			t.Fatal("Catalog.Close did not cancel active flightCtx")
		}

		// Close() must NOT return while the flight goroutine is still unwinding.
		select {
		case err := <-closed:
			t.Fatalf("Catalog.Close returned before flight goroutine drained: %v", err)
		case <-time.After(25 * time.Millisecond):
		}

		close(allowFinish)
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Catalog.Close err = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Catalog.Close did not return after flight goroutine exited")
		}
		callWG.Wait()
	})
}
