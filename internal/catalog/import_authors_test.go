package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
)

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
	t.Run("persistResolvedBook backfills authorless L1 work from authoritative metadata only and preserves classification", func(t *testing.T) {
		c, st, _, _, _ := setup(t, Options{DisableRemote: true})

		// Pre-existing authorless L1 work with classification fields.
		existing := checked(st.PutWork(model.Work{
			Key:            "/works/OL922W",
			Title:          "Mythos",
			Authors:        nil,
			ReadingProfile: model.DemandAccessible | model.PacePropulsive,
			ToneMask:       model.ToneWitty | model.ToneHopeful,
			GenreThemes:    model.GenreHistory,
		}))(t)
		ok(t, st.PutClassification(existing.ID, model.Classification{
			ReadingProfile: model.DemandAccessible | model.PacePropulsive,
			ToneMask:       model.ToneWitty | model.ToneHopeful,
			GenreThemes:    model.GenreHistory,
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
			stored.ReadingProfile != (model.DemandAccessible|model.PacePropulsive) ||
			stored.ToneMask != (model.ToneWitty|model.ToneHopeful) ||
			stored.GenreThemes != model.GenreHistory {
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
