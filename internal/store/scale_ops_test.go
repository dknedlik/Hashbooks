package store

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func TestM3CompactDoesNotBlockUserWritesAndPreservesWALSuffix(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	var works []model.Work
	for i := range 25 {
		w := capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("m3-work-%d", i),
			Title: fmt.Sprintf("Compaction Title %d", i),
		})).must(t)
		works = append(works, w)
	}
	u1 := capture(s.CreateUser(model.User{Key: "m3-u1", Handle: "m3u1", DisplayName: "User One"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "m3-u2", Handle: "m3u2", DisplayName: "User Two"})).must(t)

	// Seed initial library state and compact once so snapshot.prev.bin path is exercised too.
	capture(s.PutUserBook(u1.ID, model.UserBook{
		WorkID: works[0].ID,
		Status: model.StatusReading,
	})).must(t)
	check(t, s.Compact())

	// Dirty u1 again before the paused compaction so Phase A/B1 flushes a dirty user.
	capture(s.PutUserBook(u1.ID, model.UserBook{
		WorkID: works[1].ID,
		Status: model.StatusTBR,
	})).must(t)

	inSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSync) }) }
	// Registered AFTER defer s.Close() so LIFO order always unblocks Compact() before Close() (L5).
	defer release()
	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "compact.sync" {
			syncOnce.Do(func() { close(inSync) })
			<-releaseSync
		}
		return nil
	}
	s.walMu.Unlock()

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact()
	}()

	select {
	case <-inSync:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Compact() to reach compact.sync")
	}

	// Compacting flag must be visible lock-free while paused in Phase B2.
	if !s.Stats().Compacting {
		t.Fatal("expected Stats().Compacting == true during compact.sync")
	}

	// Commit 20 user-library writes concurrently WHILE Compact() is paused in compact.sync!
	// Also commit a catalog write to prove metaSnapMu.Lock() was released BEFORE f.Sync().
	writesDone := make(chan error, 1)
	var postBookIDs [20]uint32
	var postWork model.Work
	go func() {
		var wg sync.WaitGroup
		errCh := make(chan error, 21)
		for i := range 20 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				uid := u1.ID
				if idx%2 == 1 {
					uid = u2.ID
				}
				workID := works[2+idx].ID
				res, err := s.CommitUserProgress(uid, UserProgressCommit{
					Book: &model.UserBook{
						WorkID: workID,
						Status: model.StatusReading,
					},
					Read: &model.ReadThrough{
						WorkID:  workID,
						Outcome: model.OutcomeInProgress,
					},
					Log: model.ProgressLog{
						LoggedAt: 1700000000 + int64(idx),
						Unit:     model.UnitPages,
						Value:    uint32(10 + idx),
					},
					Note: fmt.Sprintf("post-cut note %d", idx),
				})
				if err != nil {
					errCh <- fmt.Errorf("write %d: %w", idx, err)
					return
				}
				postBookIDs[idx] = res.Book.ID
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := s.PutWork(model.Work{Key: "m3-post-cut-work", Title: "Concurrent Catalog Work"})
			if err != nil {
				errCh <- fmt.Errorf("PutWork: %w", err)
				return
			}
			postWork = w
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			writesDone <- err
			return
		}
		writesDone <- nil
	}()

	select {
	case err := <-writesDone:
		if err != nil {
			t.Fatalf("concurrent writes failed during paused Compact: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("user/catalog writes stalled while Compact() was paused in compact.sync")
	}

	// Release Compact() and verify clean completion.
	release()
	select {
	case err := <-compactErr:
		check(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Compact() to finish")
	}

	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	if s.Stats().Compacting {
		t.Fatal("expected Stats().Compacting == false after Compact()")
	}
	if s.WALBytes() <= 0 {
		t.Fatalf("expected non-empty WAL suffix after concurrent writes during Compact, got %d bytes", s.WALBytes())
	}
	if _, err := os.Stat(filepath.Join(dir, "wal.compact.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wal.compact.tmp to be cleaned up, stat err=%v", err)
	}
	s.genMu.Lock()
	pinCount := len(s.genPins)
	s.genMu.Unlock()
	if pinCount != 0 {
		t.Fatalf("expected 0 genPins after Compact, got %d", pinCount)
	}
	check(t, s.VerifyInvariants())

	lsnBeforeClose := s.LSN()
	check(t, s.Close())
	s = nil

	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup failed after suffix-retaining Compact: %v", err)
	}

	// Reopen and assert ALL 20 post-cut user writes and the concurrent work survived.
	s = capture(Open(dir, Options{})).must(t)
	equal(t, s.LSN(), lsnBeforeClose)
	check(t, s.VerifyInvariants())

	gotWork, ok := s.GetWork(postWork.ID)
	equal(t, ok, true)
	equal(t, gotWork.Title, "Concurrent Catalog Work")

	for i := range 20 {
		uid := u1.ID
		if i%2 == 1 {
			uid = u2.ID
		}
		workID := works[2+i].ID
		check(t, s.ViewLibrary(uid, func(v LibraryView) error {
			b, ok := v.GetBook(workID)
			if !ok {
				return fmt.Errorf("missing post-cut book %d (work %d) for user %d", i, workID, uid)
			}
			if b.ID != postBookIDs[i] {
				return fmt.Errorf("book ID mismatch for write %d: got %d, want %d", i, b.ID, postBookIDs[i])
			}
			var logCount int
			v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
				v.ProgressLogs(rt.ID, func(pl model.ProgressLog) bool {
					logCount++
					note, ok := v.ProgressNote(pl.ID)
					if !ok || note != fmt.Sprintf("post-cut note %d", i) {
						t.Errorf("missing/wrong note for write %d: ok=%v note=%q", i, ok, note)
					}
					return true
				})
				return true
			})
			if logCount != 1 {
				return fmt.Errorf("expected 1 progress log for write %d, got %d", i, logCount)
			}
			return nil
		}))
	}

	// A follow-up quiet Compact should truncate WAL cleanly to 0 and pass VerifyBackup.
	check(t, s.Compact())
	equal(t, s.WALBytes(), int64(0))
	check(t, s.Close())
	s = nil
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup failed after second Compact: %v", err)
	}
}

func TestM7RepackSearchRunsOutsideWALMu(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	closed := false
	defer func() {
		if !closed {
			check(t, s.Close())
		}
	}()

	totalWorks := searchDeltaLimit + 64
	var maxPutDur time.Duration
	for i := range totalWorks {
		start := time.Now()
		_, err := s.PutWork(model.Work{
			Key:     fmt.Sprintf("m7-w-%d", i),
			Title:   fmt.Sprintf("Async Search Volume %05d CommonToken", i),
			Authors: []string{fmt.Sprintf("Author %d", i%32)},
		})
		check(t, err)
		if d := time.Since(start); d > maxPutDur {
			maxPutDur = d
		}
	}

	// Wait for the background search repack triggered at searchDeltaLimit.
	s.sidecarWG.Wait()

	s.searchMu.RLock()
	deltaDocs := s.search.deltaDocs
	baseDocs := s.search.baseDocs
	s.searchMu.RUnlock()
	if deltaDocs >= searchDeltaLimit {
		t.Fatalf("expected background repack to reduce deltaDocs below %d, got %d", searchDeltaLimit, deltaDocs)
	}
	if baseDocs < uint32(searchDeltaLimit) {
		t.Fatalf("expected baseDocs >= %d after background repack, got %d", searchDeltaLimit, baseDocs)
	}

	// Search must return accurate results across both base and post-repack delta works.
	for _, idx := range []int{0, 123, searchDeltaLimit - 1, searchDeltaLimit, totalWorks - 1} {
		q := fmt.Sprintf("volume %05d", idx)
		hits := s.SearchWorks(q, 5)
		if len(hits) != 1 || hits[0].Key != fmt.Sprintf("m7-w-%d", idx) {
			t.Fatalf("SearchWorks(%q) = %+v, want key m7-w-%d", q, hits, idx)
		}
	}

	equal(t, s.Stats().BackgroundErrors, uint64(0))
	check(t, s.Close())
	closed = true

	// Confirm 0 goroutines leaked by background search repack.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseGoroutines+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseGoroutines+2 {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, got)
	}
}

func TestM6AtomicUserBatchSingleFsync(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	w1 := capture(s.PutWork(model.Work{Key: "m6-w1", Title: "Batch Book One"})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "m6-w2", Title: "Batch Book Two"})).must(t)
	w3 := capture(s.PutWork(model.Work{Key: "m6-w3", Title: "Batch Book Three"})).must(t)
	w4 := capture(s.PutWork(model.Work{Key: "m6-w4", Title: "Batch Book Four"})).must(t)
	w5 := capture(s.PutWork(model.Work{Key: "m6-w5", Title: "Batch Book Five"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "m6-u1", Handle: "m6u1", DisplayName: "Batch User 1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "m6-u2", Handle: "m6u2", DisplayName: "Batch User 2"})).must(t)

	wal := &countedWAL{walFile: s.wal}
	s.walMu.Lock()
	s.wal = wal
	s.walMu.Unlock()

	resetCounts := func() {
		s.walMu.Lock()
		wal.writes, wal.syncs = 0, 0
		s.walMu.Unlock()
	}
	assertWALCounts := func(wantWrites, wantSyncs int) {
		t.Helper()
		s.walMu.Lock()
		w, sy := wal.writes, wal.syncs
		s.walMu.Unlock()
		equal(t, w, wantWrites)
		equal(t, sy, wantSyncs)
	}

	// 1. CommitUserProgress: new book + new read + progress log + note in 1 WAL write & 1 fsync.
	resetCounts()
	res1, err := s.CommitUserProgress(u1.ID, UserProgressCommit{
		Book: &model.UserBook{
			WorkID: w1.ID,
			Status: model.StatusFinished,
		},
		Read: &model.ReadThrough{
			WorkID:      w1.ID,
			Outcome:     model.OutcomeFinished,
			StartedDate: 20260101,
			EndedDate:   20260102,
		},
		Log: model.ProgressLog{
			LoggedAt: 1700000200,
			Unit:     model.UnitPercent,
			Value:    100,
		},
		Note: "Finished in one sitting!",
	})
	check(t, err)
	assertWALCounts(1, 1)
	if res1.Book.ID == 0 || res1.Read.ID == 0 || res1.Log.ID == 0 {
		t.Fatalf("expected nonzero IDs, got %+v", res1)
	}
	equal(t, res1.Read.UserBookID, res1.Book.ID)
	equal(t, res1.Log.ReadThroughID, res1.Read.ID)

	// 2. CommitUserBookAndText: update existing book rating + review text in 1 WAL write & 1 fsync.
	resetCounts()
	ratedBook := res1.Book
	ratedBook.Rating = 10
	gotRated, err := s.CommitUserBookAndText(u1.ID, ratedBook, model.UserBookText{
		ReviewText:   "Masterpiece",
		PrivateNotes: "Reread next year",
	})
	check(t, err)
	assertWALCounts(1, 1)
	equal(t, gotRated.ID, res1.Book.ID)
	equal(t, gotRated.Rating, model.Rating(10))

	// 3. CommitUserBookAndText: brand-new book + review text (auto-linking UserBookID) in 1 WAL write & 1 fsync.
	resetCounts()
	newRatedBook, err := s.CommitUserBookAndText(u1.ID, model.UserBook{
		WorkID: w2.ID,
		Status: model.StatusFinished,
		Rating: 8,
	}, model.UserBookText{
		ReviewText: "Great sequel",
	})
	check(t, err)
	assertWALCounts(1, 1)
	if newRatedBook.ID == 0 {
		t.Fatal("expected nonzero book ID")
	}

	// 4. CommitUserBookAndRead: brand-new book + read-through in 1 WAL write & 1 fsync.
	resetCounts()
	b3, r3, err := s.CommitUserBookAndRead(u1.ID, model.UserBook{
		WorkID: w3.ID,
		Status: model.StatusDNF,
	}, model.ReadThrough{
		WorkID:      w3.ID,
		Outcome:     model.OutcomeDNF,
		StartedDate: 20260103,
	})
	check(t, err)
	assertWALCounts(1, 1)
	equal(t, r3.UserBookID, b3.ID)

	// 5. Rollback test: CommitUserProgress with valid new Book + Read, invalid Log -> 0 WAL writes, 0 mutations!
	lsnBefore := s.LSN()
	maxBookBefore := s.maxBookIDAtomic.Load()
	maxReadBefore := s.maxReadIDAtomic.Load()
	maxLogBefore := s.maxLogIDAtomic.Load()
	resetCounts()
	_, err = s.CommitUserProgress(u1.ID, UserProgressCommit{
		Book: &model.UserBook{
			WorkID: w4.ID,
			Status: model.StatusReading,
		},
		Read: &model.ReadThrough{
			WorkID:  w4.ID,
			Outcome: model.OutcomeInProgress,
		},
		Log: model.ProgressLog{
			LoggedAt: 1700000400,
			Unit:     model.UnitPercent,
			Value:    101, // > 100 is invalid
		},
		Note: "should roll back",
	})
	expect(t, err, ErrInvalid)
	assertWALCounts(0, 0)
	equal(t, s.LSN(), lsnBefore)
	equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)
	equal(t, s.maxReadIDAtomic.Load(), maxReadBefore)
	equal(t, s.maxLogIDAtomic.Load(), maxLogBefore)
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		if _, found := v.GetBook(w4.ID); found {
			t.Fatal("partial book mutation leaked after failed CommitUserProgress")
		}
		return nil
	}))

	// 6. Rollback test: CommitUserBookAndRead with mismatched Read.WorkID -> 0 WAL writes, 0 mutations!
	resetCounts()
	_, _, err = s.CommitUserBookAndRead(u1.ID, model.UserBook{
		WorkID: w4.ID,
		Status: model.StatusReading,
	}, model.ReadThrough{
		WorkID:  w5.ID, // mismatches w4.ID
		Outcome: model.OutcomeInProgress,
	})
	expect(t, err, ErrInvalid)
	assertWALCounts(0, 0)
	equal(t, s.LSN(), lsnBefore)
	equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)

	// 7. Rollback test: CommitUserBookAndText with unowned UserBookID -> 0 WAL writes, 0 mutations!
	resetCounts()
	_, err = s.CommitUserBookAndText(u2.ID, model.UserBook{
		WorkID: w4.ID,
		Status: model.StatusReading,
	}, model.UserBookText{
		UserBookID: res1.Book.ID, // belongs to u1, not u2!
		ReviewText: "forbidden",
	})
	expect(t, err, ErrForbidden)
	assertWALCounts(0, 0)
	equal(t, s.LSN(), lsnBefore)
	check(t, s.ViewLibrary(u2.ID, func(v LibraryView) error {
		if _, found := v.GetBook(w4.ID); found {
			t.Fatal("partial book mutation leaked after failed CommitUserBookAndText")
		}
		return nil
	}))

	// 8. Close and reopen: verify full durability and invariants.
	check(t, s.VerifyInvariants())
	check(t, s.Close())
	s = nil

	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		b, ok := v.GetBook(w1.ID)
		equal(t, ok, true)
		equal(t, b.ID, res1.Book.ID)
		equal(t, b.Rating, model.Rating(10))
		bt, ok := v.BookText(b.ID)
		equal(t, ok, true)
		equal(t, bt.ReviewText, "Masterpiece")
		equal(t, bt.PrivateNotes, "Reread next year")
		note, ok := v.ProgressNote(res1.Log.ID)
		equal(t, ok, true)
		equal(t, note, "Finished in one sitting!")

		b2, ok := v.GetBook(w2.ID)
		equal(t, ok, true)
		equal(t, b2.ID, newRatedBook.ID)
		bt2, ok := v.BookText(b2.ID)
		equal(t, ok, true)
		equal(t, bt2.ReviewText, "Great sequel")

		gotB3, ok := v.GetBook(w3.ID)
		equal(t, ok, true)
		equal(t, gotB3.ID, b3.ID)
		var reads []model.ReadThrough
		v.ReadThroughs(b3.ID, func(rt model.ReadThrough) bool {
			reads = append(reads, rt)
			return true
		})
		equal(t, len(reads), 1)
		equal(t, reads[0].ID, r3.ID)

		_, ok = v.GetBook(w4.ID)
		equal(t, ok, false)
		return nil
	}))
}

func TestM12StoreStatsStrictlyLockFree(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	w1 := capture(s.PutWork(model.Work{Key: "m12-w1", Title: "Stats Work 1"})).must(t)
	_ = capture(s.PutWork(model.Work{Key: "m12-w2", Title: "Stats Work 2"})).must(t)
	_ = capture(s.PutEdition(model.Edition{WorkID: w1.ID, Title: "Stats Ed 1", Format: model.FormatPaperback})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "m12-u1", Handle: "m12u1", DisplayName: "Stats User 1"})).must(t)
	_ = capture(s.CreateUser(model.User{Key: "m12-u2", Handle: "m12u2", DisplayName: "Stats User 2"})).must(t)

	capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w1.ID, Status: model.StatusReading})).must(t)
	capture(s.PutImportJob(u1.ID, model.ImportJob{
		UserID:    u1.ID,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportRunning,
		CreatedAt: 1700000000,
	})).must(t)
	s.recordBgErr(errors.New("synthetic background error"))

	// Hold ALL store mutexes simultaneously in canonical order while calling s.Stats()
	// from another goroutine with a strict 1-second timeout.
	s.walMu.Lock()
	s.catalogMu.Lock()
	s.accountsMu.Lock()
	s.lruMu.Lock()
	s.dirtyMu.Lock()
	s.activeImportsMu.Lock()
	s.bgErrMu.Lock()

	statsCh := make(chan StoreStats, 1)
	go func() {
		statsCh <- s.Stats()
	}()

	var st StoreStats
	select {
	case st = <-statsCh:
	case <-time.After(time.Second):
		s.bgErrMu.Unlock()
		s.activeImportsMu.Unlock()
		s.dirtyMu.Unlock()
		s.lruMu.Unlock()
		s.accountsMu.Unlock()
		s.catalogMu.Unlock()
		s.walMu.Unlock()
		t.Fatal("Store.Stats() blocked while store mutexes were held")
	}

	s.bgErrMu.Unlock()
	s.activeImportsMu.Unlock()
	s.dirtyMu.Unlock()
	s.lruMu.Unlock()
	s.accountsMu.Unlock()
	s.catalogMu.Unlock()
	s.walMu.Unlock()

	equal(t, st.LSN, s.LSN())
	equal(t, st.WALBytes, s.WALBytes())
	equal(t, st.Works, int64(2))
	equal(t, st.Editions, int64(1))
	equal(t, st.Users, int64(2))
	equal(t, st.ResidentUsers, int64(2))
	equal(t, st.DirtyUsers, int64(1))
	equal(t, st.ActiveImportUsers, int64(1))
	equal(t, st.BackgroundErrors, uint64(1))
	equal(t, st.Compacting, false)
	equal(t, st.SearchRepacking, false)

	// After Compact(), DirtyUsers drops to 0 and WALBytes drops to 0.
	check(t, s.Compact())
	stAfterCompact := s.Stats()
	equal(t, stAfterCompact.DirtyUsers, int64(0))
	equal(t, stAfterCompact.WALBytes, int64(0))
	equal(t, stAfterCompact.ActiveImportUsers, int64(1))

	// After Close() + Open(), recovered Stats() must reflect exact persisted counts
	// (with cold users from v2 snapshot having ResidentUsers == 0).
	check(t, s.Close())
	s = nil

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	stRecovered := s.Stats()
	equal(t, stRecovered.Works, int64(2))
	equal(t, stRecovered.Editions, int64(1))
	equal(t, stRecovered.Users, int64(2))
	equal(t, stRecovered.ResidentUsers, int64(0))
	equal(t, stRecovered.DirtyUsers, int64(0))
	equal(t, stRecovered.ActiveImportUsers, int64(1))
	equal(t, stRecovered.LSN, stAfterCompact.LSN)
}

func TestM12StoreStatsCumulativeCounters(t *testing.T) {
	waitForStats := func(t *testing.T, s *Store, pred func(StoreStats) bool, desc string) StoreStats {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st := s.Stats()
			if pred(st) {
				return st
			}
			time.Sleep(5 * time.Millisecond)
		}
		st := s.Stats()
		t.Fatalf("timed out waiting for %s; last stats=%+v", desc, st)
		return st
	}

	// With DisableSync: true, writes never record WAL syncs or sync time, and
	// new user creation never counts as a disk hydration.
	noSyncDir := t.TempDir()
	sNoSync := capture(Open(noSyncDir, Options{DisableSync: true})).must(t)
	w0 := capture(sNoSync.PutWork(model.Work{Key: "m12c-ns-w1", Title: "NoSync Work"})).must(t)
	u0 := capture(sNoSync.CreateUser(model.User{Key: "m12c-ns-u1", Handle: "m12cnsu1", DisplayName: "NoSync User"})).must(t)
	capture(sNoSync.PutUserBook(u0.ID, model.UserBook{WorkID: w0.ID, Status: model.StatusReading})).must(t)
	stNoSync := sNoSync.Stats()
	equal(t, stNoSync.WALSyncsTotal, uint64(0))
	equal(t, stNoSync.WALSyncNsTotal, uint64(0))
	equal(t, stNoSync.HydrationsTotal, uint64(0))
	check(t, sNoSync.Close())

	// With DisableSync: false and MaxResidentUsers: 1, exercise WAL syncs,
	// dirty eviction, disk hydration, clean eviction, and resident cache hits.
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:      false,
		MaxResidentUsers: 1,
		EvictInterval:    time.Hour,
	})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	st0 := s.Stats()
	equal(t, st0.WALSyncsTotal, uint64(0))
	equal(t, st0.WALSyncNsTotal, uint64(0))
	equal(t, st0.HydrationsTotal, uint64(0))
	equal(t, st0.CleanEvictionsTotal, uint64(0))
	equal(t, st0.DirtyEvictionsTotal, uint64(0))

	w1 := capture(s.PutWork(model.Work{Key: "m12c-w1", Title: "Cumulative Stats Work"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "m12c-u1", Handle: "m12cu1", DisplayName: "User 1"})).must(t)
	capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w1.ID, Status: model.StatusReading})).must(t)

	stAfterWrite := s.Stats()
	if stAfterWrite.WALSyncsTotal == 0 {
		t.Fatalf("expected WALSyncsTotal > 0 after synced writes, got %d", stAfterWrite.WALSyncsTotal)
	}
	if stAfterWrite.WALSyncNsTotal == 0 {
		t.Fatalf("expected WALSyncNsTotal > 0 after synced writes, got %d", stAfterWrite.WALSyncNsTotal)
	}
	equal(t, stAfterWrite.HydrationsTotal, uint64(0))
	equal(t, stAfterWrite.CleanEvictionsTotal, uint64(0))
	equal(t, stAfterWrite.DirtyEvictionsTotal, uint64(0))
	equal(t, stAfterWrite.ResidentUsers, int64(1))
	equal(t, stAfterWrite.DirtyUsers, int64(1))

	// Creating u2 exceeds MaxResidentUsers (1) and triggers a dirty eviction of u1.
	_ = capture(s.CreateUser(model.User{Key: "m12c-u2", Handle: "m12cu2", DisplayName: "User 2"})).must(t)
	stAfterDirtyEvict := waitForStats(t, s, func(st StoreStats) bool {
		return st.ResidentUsers == 1 && st.DirtyUsers == 0
	}, "dirty eviction of u1")
	if stAfterDirtyEvict.WALSyncsTotal <= stAfterWrite.WALSyncsTotal {
		t.Fatalf("expected WALSyncsTotal to increase after CreateUser: before=%d after=%d",
			stAfterWrite.WALSyncsTotal, stAfterDirtyEvict.WALSyncsTotal)
	}
	if stAfterDirtyEvict.WALSyncNsTotal < stAfterWrite.WALSyncNsTotal {
		t.Fatalf("expected WALSyncNsTotal to be monotonic: before=%d after=%d",
			stAfterWrite.WALSyncNsTotal, stAfterDirtyEvict.WALSyncNsTotal)
	}
	equal(t, stAfterDirtyEvict.DirtyEvictionsTotal, uint64(1))
	equal(t, stAfterDirtyEvict.CleanEvictionsTotal, uint64(0))
	equal(t, stAfterDirtyEvict.HydrationsTotal, uint64(0))

	// Re-reading evicted u1 hydrates it from its PZU1 file on disk and then
	// triggers a clean eviction of u2.
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		if _, ok := v.GetBook(w1.ID); !ok {
			t.Fatalf("expected book for work %d after re-hydrating u1", w1.ID)
		}
		return nil
	}))
	stAfterHydrate := waitForStats(t, s, func(st StoreStats) bool {
		return st.ResidentUsers == 1
	}, "clean eviction of u2")
	equal(t, stAfterHydrate.HydrationsTotal, uint64(1))
	equal(t, stAfterHydrate.CleanEvictionsTotal, uint64(1))
	equal(t, stAfterHydrate.DirtyEvictionsTotal, uint64(1))

	// Repeated reads of already-resident u1 must NOT increment HydrationsTotal.
	for range 5 {
		check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
			if _, ok := v.GetBook(w1.ID); !ok {
				t.Fatalf("expected book for work %d on resident read", w1.ID)
			}
			return nil
		}))
	}
	stAfterCacheHits := s.Stats()
	equal(t, stAfterCacheHits.HydrationsTotal, uint64(1))
	equal(t, stAfterCacheHits.CleanEvictionsTotal, uint64(1))
	equal(t, stAfterCacheHits.DirtyEvictionsTotal, uint64(1))
}

func makeRawWALFrame(op byte, lsn uint64, payload []byte) []byte {
	frame := make([]byte, walHeader+len(payload)+crcSize)
	copy(frame[:4], walMagic)
	frame[4] = version
	frame[5] = op
	byteOrder.PutUint64(frame[8:16], lsn)
	byteOrder.PutUint32(frame[16:20], uint32(len(payload)))
	copy(frame[walHeader:], payload)
	crc := crc32.ChecksumIEEE(frame[:walHeader+len(payload)])
	byteOrder.PutUint32(frame[walHeader+len(payload):], crc)
	return frame
}

func copyStoreFiles(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if d.Name() == "LOCK" {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	check(t, err)
}

func TestB1OpBatchCrashAtomicByteByByte(t *testing.T) {
	// 1. Test CommitUserProgress (4 sub-ops) + CommitUserBookReading (FinishBook & MarkDNF)
	// byte-by-byte crash truncation at EVERY SINGLE byte offset inside the opBatch WAL frame.
	cases := []struct {
		name      string
		commitFn  func(t *testing.T, s *Store, uid, wid uint32)
		assertOld func(t *testing.T, s *Store, uid, wid uint32)
		assertNew func(t *testing.T, s *Store, uid, wid uint32)
	}{
		{
			name: "CommitUserProgress_4ops",
			commitFn: func(t *testing.T, s *Store, uid, wid uint32) {
				res, err := s.CommitUserProgress(uid, UserProgressCommit{
					Book: &model.UserBook{WorkID: wid, Status: model.StatusReading},
					Read: &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeInProgress, StartedDate: 20260110},
					Log:  model.ProgressLog{LoggedAt: 1700001000, Unit: model.UnitPages, Value: 42},
					Note: "Chapter 3 cliffhanger",
				})
				check(t, err)
				if res.Book.ID == 0 || res.Read.ID == 0 || res.Log.ID == 0 {
					t.Fatalf("unexpected zero IDs: %+v", res)
				}
			},
			assertOld: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					if _, ok := v.GetBook(wid); ok {
						t.Fatal("partial book leaked after mid-opBatch crash")
					}
					return nil
				}))
			},
			assertNew: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					b, ok := v.GetBook(wid)
					equal(t, ok, true)
					equal(t, b.Status, model.StatusReading)
					var reads int
					var logs int
					v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
						reads++
						v.ProgressLogs(rt.ID, func(pl model.ProgressLog) bool {
							logs++
							note, ok := v.ProgressNote(pl.ID)
							equal(t, ok, true)
							equal(t, note, "Chapter 3 cliffhanger")
							return true
						})
						return true
					})
					equal(t, reads, 1)
					equal(t, logs, 1)
					return nil
				}))
			},
		},
		{
			name: "CommitUserBookReading_FinishBook",
			commitFn: func(t *testing.T, s *Store, uid, wid uint32) {
				b, r, err := s.CommitUserBookReading(uid, UserBookReadingCommit{
					Book: model.UserBook{WorkID: wid, Status: model.StatusFinished, Rating: 9},
					Read: &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeFinished, StartedDate: 20260101, EndedDate: 20260115},
					Text: &model.UserBookText{ReviewText: "Brilliant ending", PrivateNotes: "Keep forever"},
				})
				check(t, err)
				equal(t, r.UserBookID, b.ID)
			},
			assertOld: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					if _, ok := v.GetBook(wid); ok {
						t.Fatal("partial FinishBook leaked after mid-opBatch crash")
					}
					return nil
				}))
			},
			assertNew: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					b, ok := v.GetBook(wid)
					equal(t, ok, true)
					equal(t, b.Status, model.StatusFinished)
					equal(t, b.Rating, model.Rating(9))
					bt, ok := v.BookText(b.ID)
					equal(t, ok, true)
					equal(t, bt.ReviewText, "Brilliant ending")
					equal(t, bt.PrivateNotes, "Keep forever")
					var reads []model.ReadThrough
					v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
						reads = append(reads, rt)
						return true
					})
					equal(t, len(reads), 1)
					equal(t, reads[0].Outcome, model.OutcomeFinished)
					return nil
				}))
			},
		},
		{
			name: "CommitUserBookReading_MarkDNF",
			commitFn: func(t *testing.T, s *Store, uid, wid uint32) {
				reason := "Too slow in act two"
				b, r, err := s.CommitUserBookReading(uid, UserBookReadingCommit{
					Book:      model.UserBook{WorkID: wid, Status: model.StatusDNF},
					Read:      &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeDNF, StartedDate: 20260101, DNFPercent: 35},
					DNFReason: &reason,
				})
				check(t, err)
				equal(t, r.UserBookID, b.ID)
			},
			assertOld: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					if _, ok := v.GetBook(wid); ok {
						t.Fatal("partial MarkDNF leaked after mid-opBatch crash")
					}
					return nil
				}))
			},
			assertNew: func(t *testing.T, s *Store, uid, wid uint32) {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					b, ok := v.GetBook(wid)
					equal(t, ok, true)
					equal(t, b.Status, model.StatusDNF)
					var reads []model.ReadThrough
					v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
						reads = append(reads, rt)
						return true
					})
					equal(t, len(reads), 1)
					equal(t, reads[0].Outcome, model.OutcomeDNF)
					reason, ok := v.DNFReason(reads[0].ID)
					equal(t, ok, true)
					equal(t, reason, "Too slow in act two")
					return nil
				}))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			s := capture(Open(srcDir, Options{})).must(t)
			w := capture(s.PutWork(model.Work{Key: "b1-w", Title: "Atomic Batch Work"})).must(t)
			u := capture(s.CreateUser(model.User{Key: "b1-u", Handle: "b1u", DisplayName: "Batch User"})).must(t)
			check(t, s.Compact())

			lsnBefore := s.LSN()
			walBefore := s.WALBytes()
			equal(t, walBefore, int64(0))

			tc.commitFn(t, s, u.ID, w.ID)
			// Strictly 1 WAL frame -> LSN advances by exactly 1!
			equal(t, s.LSN(), lsnBefore+1)
			fullLen := s.WALBytes()
			if fullLen <= walHeader+crcSize {
				t.Fatalf("unexpected short opBatch WAL length %d", fullLen)
			}
			check(t, s.Close())

			// Verify full intact opBatch passes all verifiers and inspection tools.
			if _, err := VerifyBackup(srcDir); err != nil {
				t.Fatalf("VerifyBackup failed: %v", err)
			}
			if _, err := VerifyBackupStructural(srcDir); err != nil {
				t.Fatalf("VerifyBackupStructural failed: %v", err)
			}
			rep, err := InspectDir(srcDir)
			check(t, err)
			equal(t, rep.WALValidFrames, 1)
			equal(t, rep.WALCorruptOffset, int64(-1))
			salvDest := filepath.Join(t.TempDir(), "salvaged")
			srep, err := SalvageDir(srcDir, salvDest)
			check(t, err)
			equal(t, srep.RecoveredFrames, 1)
			equal(t, srep.RecoveredLSN, lsnBefore+1)

			// Byte-by-byte truncation at EVERY SINGLE byte offset inside the opBatch frame!
			fullWAL, err := os.ReadFile(filepath.Join(srcDir, "wal.log"))
			check(t, err)
			equal(t, fullWAL[5], opBatch)

			for cut := 1; cut < len(fullWAL); cut++ {
				crashDir := t.TempDir()
				copyStoreFiles(t, srcDir, crashDir)
				check(t, os.WriteFile(filepath.Join(crashDir, "wal.log"), fullWAL[:cut], 0o600))

				rs, err := Open(crashDir, Options{DisableSync: true})
				if err != nil {
					t.Fatalf("cut=%d/%d: Open failed: %v", cut, len(fullWAL), err)
				}
				equal(t, rs.LSN(), lsnBefore)
				tc.assertOld(t, rs, u.ID, w.ID)
				check(t, rs.VerifyInvariants())
				check(t, rs.Close())
			}

			// Full frame recovers complete post-batch state.
			fullDir := t.TempDir()
			copyStoreFiles(t, srcDir, fullDir)
			rs := capture(Open(fullDir, Options{DisableSync: true})).must(t)
			equal(t, rs.LSN(), lsnBefore+1)
			tc.assertNew(t, rs, u.ID, w.ID)
			check(t, rs.VerifyInvariants())
			check(t, rs.Close())
		})
	}

	// 2. Oversized review text and oversized combined batch payload MUST fail BEFORE WAL write.
	t.Run("OversizedPayloadRejectedBeforeWAL", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		defer func() { check(t, s.Close()) }()
		w := capture(s.PutWork(model.Work{Key: "big-w", Title: "Big Work"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "big-u", Handle: "bigu", DisplayName: "Big User"})).must(t)

		lsnBefore := s.LSN()
		walBefore := s.WALBytes()
		// Individual review text > maxPayload
		_, _, err := s.CommitUserBookReading(u.ID, UserBookReadingCommit{
			Book: model.UserBook{WorkID: w.ID, Status: model.StatusFinished},
			Read: &model.ReadThrough{WorkID: w.ID, Outcome: model.OutcomeFinished},
			Text: &model.UserBookText{ReviewText: strings.Repeat("x", maxPayload+1)},
		})
		expect(t, err, ErrInvalid)
		equal(t, s.LSN(), lsnBefore)
		equal(t, s.WALBytes(), walBefore)

		// Combined batch > maxPayload even though each sub-op is < maxPayload
		halfBig := strings.Repeat("y", (maxPayload/2)+1024)
		_, _, err = s.CommitUserBookReading(u.ID, UserBookReadingCommit{
			Book:      model.UserBook{WorkID: w.ID, Status: model.StatusDNF},
			Read:      &model.ReadThrough{WorkID: w.ID, Outcome: model.OutcomeDNF},
			Text:      &model.UserBookText{ReviewText: halfBig},
			DNFReason: &halfBig,
		})
		expect(t, err, ErrInvalid)
		equal(t, s.LSN(), lsnBefore)
		equal(t, s.WALBytes(), walBefore)
		check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
			if _, ok := v.GetBook(w.ID); ok {
				t.Fatal("book leaked after oversized batch rejection")
			}
			return nil
		}))
	})

	// 3. Corrupt opBatch frames (valid CRC32) rejected atomically by Open, VerifyBackup,
	// VerifyBackupStructural, InspectDir, and SalvageDir (leaving ZERO partial sub-op state).
	t.Run("CorruptOpBatchFramesRejectedAtomically", func(t *testing.T) {
		baseDir := t.TempDir()
		s := capture(Open(baseDir, Options{DisableSync: true})).must(t)
		w1 := capture(s.PutWork(model.Work{Key: "cb-w1", Title: "Corrupt Batch Work 1"})).must(t)
		w2 := capture(s.PutWork(model.Work{Key: "cb-w2", Title: "Corrupt Batch Work 2"})).must(t)
		u1 := capture(s.CreateUser(model.User{Key: "cb-u1", Handle: "cbu1", DisplayName: "CB User 1"})).must(t)
		u2 := capture(s.CreateUser(model.User{Key: "cb-u2", Handle: "cbu2", DisplayName: "CB User 2"})).must(t)
		check(t, s.Compact())
		baseLSN := s.LSN()
		check(t, s.Close())

		encBook := func(id, uid, wid uint32) []byte {
			b, err := encode(nil, &model.UserBook{ID: id, UserID: uid, WorkID: wid, Status: model.StatusReading})
			check(t, err)
			return b
		}
		encRead := func(id, bid, uid, wid uint32) []byte {
			b, err := encode(nil, &model.ReadThrough{ID: id, UserBookID: bid, UserID: uid, WorkID: wid, Outcome: model.OutcomeInProgress})
			check(t, err)
			return b
		}
		packBatch := func(entries ...rawBatchSubOp) []byte {
			out := binary.AppendUvarint(nil, uint64(len(entries)))
			for _, e := range entries {
				out = append(out, e.op)
				out = binary.AppendUvarint(out, uint64(len(e.payload)))
				out = append(out, e.payload...)
			}
			return out
		}

		badBatches := []struct {
			name       string
			payload    []byte
			structural bool // whether VerifyBackupStructural & InspectDir must also reject it
		}{
			{"count_zero", binary.AppendUvarint(nil, 0), true},
			{"count_gt_max", binary.AppendUvarint(nil, maxBatchOps+1), true},
			{"nested_opBatch", packBatch(rawBatchSubOp{op: opBatch, payload: packBatch(rawBatchSubOp{op: opBook, payload: encBook(1, u1.ID, w1.ID)})}), true},
			{"non_library_subop", packBatch(rawBatchSubOp{op: opWork, payload: []byte{1, 1, 1}}), true},
			{"trailing_bytes", append(packBatch(rawBatchSubOp{op: opBook, payload: encBook(1, u1.ID, w1.ID)}), 0xff), true},
			{"bad_sub_tlv", packBatch(rawBatchSubOp{op: opBook, payload: []byte{0x00, 0x01}}), true},
			{"cross_user_subops", packBatch(
				rawBatchSubOp{op: opBook, payload: encBook(1, u1.ID, w1.ID)},
				rawBatchSubOp{op: opBook, payload: encBook(2, u2.ID, w2.ID)},
			), false},
			{"second_subop_semantic_fail", packBatch(
				rawBatchSubOp{op: opBook, payload: encBook(1, u1.ID, w1.ID)},
				rawBatchSubOp{op: opRead, payload: encRead(1, 1, u1.ID, w2.ID)}, // mismatched WorkID!
			), false},
		}

		for _, bc := range badBatches {
			t.Run(bc.name, func(t *testing.T) {
				dir := t.TempDir()
				copyStoreFiles(t, baseDir, dir)
				frame := makeRawWALFrame(opBatch, baseLSN+1, bc.payload)
				check(t, os.WriteFile(filepath.Join(dir, "wal.log"), frame, 0o600))

				if _, err := Open(dir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("Open: got %v, want ErrCorrupt", err)
				}
				if _, err := VerifyBackup(dir); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("VerifyBackup: got %v, want ErrCorrupt", err)
				}
				if bc.structural {
					if _, err := VerifyBackupStructural(dir); !errors.Is(err, ErrCorrupt) {
						t.Fatalf("VerifyBackupStructural: got %v, want ErrCorrupt", err)
					}
					rep, err := InspectDir(dir)
					check(t, err)
					if rep.WALCorruptOffset != 0 {
						t.Fatalf("InspectDir: got WALCorruptOffset=%d, want 0", rep.WALCorruptOffset)
					}
				}
				// SalvageDir must stop cleanly BEFORE the corrupt opBatch with ZERO partial book!
				salvDir := filepath.Join(t.TempDir(), "salv")
				srep, err := SalvageDir(dir, salvDir)
				check(t, err)
				equal(t, srep.RecoveredLSN, baseLSN)
				equal(t, srep.StoppedAtOffset, int64(0))
				rs := capture(Open(salvDir, Options{DisableSync: true})).must(t)
				defer func() { check(t, rs.Close()) }()
				check(t, rs.ViewLibrary(u1.ID, func(v LibraryView) error {
					if _, ok := v.GetBook(w1.ID); ok {
						t.Fatal("partial sub-op 0 leaked into salvaged store")
					}
					return nil
				}))
			})
		}
	})
}

func TestH1BatchLivePublicationNoTornReads(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	w := capture(s.PutWork(model.Work{Key: "h1-w", Title: "Atomic Publication Book"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "h1-u", Handle: "h1u", DisplayName: "H1 User"})).must(t)
	b0, r0, err := s.CommitUserBookAndRead(u.ID, model.UserBook{
		WorkID: w.ID,
		Status: model.StatusReading,
		Rating: 2,
	}, model.ReadThrough{
		WorkID:      w.ID,
		Outcome:     model.OutcomeInProgress,
		StartedDate: 20260101,
	})
	check(t, err)

	// Part A: Deterministically pause right between sub-op 0 and sub-op 1 inside batch publication.
	midHit := make(chan struct{})
	releaseMid := make(chan struct{})
	var hitOnce, relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseMid) }) }
	defer release()

	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "batch.publish_mid" {
			hitOnce.Do(func() { close(midHit) })
			<-releaseMid
		}
		return nil
	}
	s.walMu.Unlock()

	commitDone := make(chan error, 1)
	go func() {
		updBook := b0
		updBook.Status = model.StatusFinished
		updBook.Rating = 10
		updRead := r0
		updRead.Outcome = model.OutcomeFinished
		updRead.EndedDate = 20260120
		_, _, err := s.CommitUserBookReading(u.ID, UserBookReadingCommit{
			Book: updBook,
			Read: &updRead,
			Text: &model.UserBookText{UserBookID: b0.ID, ReviewText: "Atomic review"},
		})
		commitDone <- err
	}()

	select {
	case <-midHit:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for batch.publish_mid")
	}

	// Launch concurrent ViewLibrary readers while batch is paused mid-publish:
	// none may observe the intermediate state (finished book with in-progress read / missing review)!
	var enteredWhilePaused atomic.Bool
	var tornErr atomic.Pointer[string]
	var wg sync.WaitGroup
	var paused atomic.Bool
	paused.Store(true)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.ViewLibrary(u.ID, func(v LibraryView) error {
				if paused.Load() {
					enteredWhilePaused.Store(true)
				}
				b, ok := v.GetBookByID(b0.ID)
				if !ok {
					msg := "missing book"
					tornErr.Store(&msg)
					return nil
				}
				var outcome model.Outcome
				v.ReadThroughs(b0.ID, func(rt model.ReadThrough) bool {
					if rt.ID == r0.ID {
						outcome = rt.Outcome
					}
					return true
				})
				bt, hasText := v.BookText(b0.ID)
				if b.Status == model.StatusFinished {
					if outcome != model.OutcomeFinished || !hasText || bt.ReviewText != "Atomic review" {
						msg := fmt.Sprintf("torn observation: book=%v outcome=%v hasText=%v review=%q", b.Status, outcome, hasText, bt.ReviewText)
						tornErr.Store(&msg)
					}
				}
				return nil
			})
		}()
	}
	time.Sleep(40 * time.Millisecond)
	if enteredWhilePaused.Load() {
		t.Fatal("ViewLibrary entered callback while batch publication was paused mid-batch!")
	}
	paused.Store(false)
	release()

	select {
	case err := <-commitDone:
		check(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CommitUserBookReading")
	}
	wg.Wait()
	if p := tornErr.Load(); p != nil {
		t.Fatal(*p)
	}

	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	// Part B: Tight concurrent reader/writer race checking cross-entity consistency.
	stop := make(chan struct{})
	var readersWG sync.WaitGroup
	var raceTorn atomic.Pointer[string]
	for range 6 {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = s.ViewLibrary(u.ID, func(v LibraryView) error {
					b, ok := v.GetBookByID(b0.ID)
					if !ok {
						return nil
					}
					var rt model.ReadThrough
					v.ReadThroughs(b0.ID, func(r model.ReadThrough) bool {
						if r.ID == r0.ID {
							rt = r
						}
						return true
					})
					bt, _ := v.BookText(b0.ID)
					if b.Rating > 0 && b.Rating <= 10 && rt.DNFPages != 0 {
						wantText := fmt.Sprintf("rev-%d", rt.DNFPages)
						if uint32(b.Rating) != rt.DNFPages || bt.ReviewText != wantText {
							msg := fmt.Sprintf("torn batch read: rating=%d dnfPages=%d review=%q", b.Rating, rt.DNFPages, bt.ReviewText)
							raceTorn.Store(&msg)
						}
					}
					return nil
				})
			}
		}()
	}
	for i := range 200 {
		val := uint32((i % 10) + 1)
		updBook := b0
		updBook.Status = model.StatusDNF
		updBook.Rating = model.Rating(val)
		updRead := r0
		updRead.Outcome = model.OutcomeDNF
		updRead.DNFPages = val
		_, _, err := s.CommitUserBookReading(u.ID, UserBookReadingCommit{
			Book: updBook,
			Read: &updRead,
			Text: &model.UserBookText{UserBookID: b0.ID, ReviewText: fmt.Sprintf("rev-%d", val)},
		})
		check(t, err)
	}
	close(stop)
	readersWG.Wait()
	if p := raceTorn.Load(); p != nil {
		t.Fatal(*p)
	}
}

func TestH2ExpiredSessionWALSuffixReplay(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	u1 := capture(s.CreateUser(model.User{Key: "h2-u1", Handle: "h2u1", DisplayName: "H2 User 1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "h2-u2", Handle: "h2u2", DisplayName: "H2 User 2"})).must(t)

	now := time.Now().Unix()
	csrf := sha256.Sum256([]byte("h2-csrf-secret"))
	hashPre := sha256.Sum256([]byte("h2-pre-cut-expired"))
	hashRecreated := sha256.Sum256([]byte("h2-recreated-expired"))
	hashPost := sha256.Sum256([]byte("h2-post-cut-expired"))

	// Two already-expired sessions exist BEFORE the snapshot cut.
	check(t, s.PutSession(model.Session{
		TokenHash: hashPre, UserID: u1.ID, CSRFSecret: csrf, CreatedAt: now - 300, ExpiresAt: now - 100,
	}))
	check(t, s.PutSession(model.Session{
		TokenHash: hashRecreated, UserID: u1.ID, CSRFSecret: csrf, CreatedAt: now - 300, ExpiresAt: now - 100,
	}))

	inSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncOnce, relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseSync) }) }
	defer release()

	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "compact.sync" {
			syncOnce.Do(func() { close(inSync) })
			<-releaseSync
		}
		return nil
	}
	s.walMu.Unlock()

	compactErr := make(chan error, 1)
	go func() { compactErr <- s.Compact() }()

	select {
	case <-inSync:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compact.sync")
	}

	// During B2/sync (after cut, inside retained WAL suffix):
	// 1. Create already-expired session A with hashPost for u1.
	check(t, s.PutSession(model.Session{
		TokenHash: hashPost, UserID: u1.ID, CSRFSecret: csrf, CreatedAt: now - 200, ExpiresAt: now - 50,
	}))
	// 2. Recreate hashRecreated for u1 (still expired, but new entry in WAL suffix).
	check(t, s.PutSession(model.Session{
		TokenHash: hashRecreated, UserID: u1.ID, CSRFSecret: csrf, CreatedAt: now - 150, ExpiresAt: now - 25,
	}))

	release()
	select {
	case err := <-compactErr:
		check(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Compact")
	}
	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	// hashPost and hashRecreated are in the retained WAL suffix, so they MUST NOT
	// have been deleted from live s.sessions: reusing either hash for u2 MUST fail with ErrConflict!
	expect(t, s.PutSession(model.Session{
		TokenHash: hashPost, UserID: u2.ID, CSRFSecret: csrf, CreatedAt: now, ExpiresAt: now + 3600,
	}), ErrConflict)
	expect(t, s.PutSession(model.Session{
		TokenHash: hashRecreated, UserID: u2.ID, CSRFSecret: csrf, CreatedAt: now, ExpiresAt: now + 3600,
	}), ErrConflict)

	// hashPre was omitted at cut and untouched in WAL suffix, so u2 CAN reuse it cleanly!
	check(t, s.PutSession(model.Session{
		TokenHash: hashPre, UserID: u2.ID, CSRFSecret: csrf, CreatedAt: now, ExpiresAt: now + 3600,
	}))
	// Same-user refresh of hashPost works cleanly too.
	check(t, s.PutSession(model.Session{
		TokenHash: hashPost, UserID: u1.ID, CSRFSecret: csrf, CreatedAt: now, ExpiresAt: now + 3600,
	}))

	check(t, s.VerifyInvariants())
	check(t, s.Close())
	s = nil

	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup failed: %v", err)
	}
	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())

	sessPre, ok := s.GetSession(hashPre, now)
	equal(t, ok, true)
	equal(t, sessPre.UserID, u2.ID)
	sessPost, ok := s.GetSession(hashPost, now)
	equal(t, ok, true)
	equal(t, sessPost.UserID, u1.ID)
}

func TestM2CompactWriteWithQueuedMetaWritersDoesNotStallLibraryWrites(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	var works []model.Work
	for i := range 12 {
		w := capture(s.PutWork(model.Work{Key: fmt.Sprintf("m2-w-%d", i), Title: fmt.Sprintf("M2 Work %d", i)})).must(t)
		works = append(works, w)
	}
	u1 := capture(s.CreateUser(model.User{Key: "m2-u1", Handle: "m2u1", DisplayName: "M2 User 1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "m2-u2", Handle: "m2u2", DisplayName: "M2 User 2"})).must(t)

	inWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	var writeOnce, relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseWrite) }) }
	defer release()

	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "compact.write" {
			writeOnce.Do(func() { close(inWrite) })
			<-releaseWrite
		}
		return nil
	}
	s.walMu.Unlock()

	compactErr := make(chan error, 1)
	go func() { compactErr <- s.Compact() }()

	select {
	case <-inWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compact.write")
	}

	// Queue a catalog writer (PutWork) AND an account writer (PutSession) while
	// Compact() holds metaSnapMu.Lock() in Phase B2.
	workDone := make(chan error, 1)
	var queuedWork model.Work
	go func() {
		w, err := s.PutWork(model.Work{Key: "m2-queued-work", Title: "Queued Catalog Work"})
		queuedWork = w
		workDone <- err
	}()
	sessHash := sha256.Sum256([]byte("m2-queued-session"))
	sessCSRF := sha256.Sum256([]byte("m2-queued-csrf"))
	now := time.Now().Unix()
	sessDone := make(chan error, 1)
	go func() {
		sessDone <- s.PutSession(model.Session{
			TokenHash: sessHash, UserID: u1.ID, CSRFSecret: sessCSRF, CreatedAt: now, ExpiresAt: now + 3600,
		})
	}()

	// Give PutWork & PutSession time to block on metaSnapMu.RLock().
	time.Sleep(40 * time.Millisecond)

	// Verify metadata readers do NOT block while metaSnapMu.Lock() is held.
	readDone := make(chan struct{})
	go func() {
		_, ok := s.GetWork(works[0].ID)
		if !ok {
			t.Errorf("GetWork failed during compact.write")
		}
		_ = s.SearchWorks("M2 Work", 5)
		_, _ = s.GetSession(sessHash, now)
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("catalog/account readers stalled during compact.write")
	}

	// CRITICAL M2 ASSERTION: Unrelated user-library writes MUST complete durably
	// while Compact() is paused in compact.write AND PutWork/PutSession are queued!
	libDone := make(chan error, 1)
	go func() {
		for i := range 10 {
			uid := u1.ID
			if i%2 == 1 {
				uid = u2.ID
			}
			_, err := s.CommitUserProgress(uid, UserProgressCommit{
				Book: &model.UserBook{WorkID: works[i].ID, Status: model.StatusReading},
				Read: &model.ReadThrough{WorkID: works[i].ID, Outcome: model.OutcomeInProgress},
				Log:  model.ProgressLog{LoggedAt: now + int64(i), Unit: model.UnitPages, Value: uint32(10 + i)},
				Note: fmt.Sprintf("m2-note-%d", i),
			})
			if err != nil {
				libDone <- err
				return
			}
		}
		libDone <- nil
	}()
	select {
	case err := <-libDone:
		check(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("user-library writes stalled behind queued catalog/account writers during compact.write")
	}

	// PutWork and PutSession should still be queued until compact.write releases metaSnapMu.
	release()

	for _, ch := range []struct {
		name string
		c    chan error
	}{
		{"Compact", compactErr},
		{"PutWork", workDone},
		{"PutSession", sessDone},
	} {
		select {
		case err := <-ch.c:
			check(t, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s after releasing compact.write", ch.name)
		}
	}

	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	check(t, s.VerifyInvariants())
	check(t, s.Close())
	s = nil

	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup failed: %v", err)
	}
	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())

	gotW, ok := s.GetWork(queuedWork.ID)
	equal(t, ok, true)
	equal(t, gotW.Title, "Queued Catalog Work")
	gotS, ok := s.GetSession(sessHash, now)
	equal(t, ok, true)
	equal(t, gotS.UserID, u1.ID)
	for i := range 10 {
		uid := u1.ID
		if i%2 == 1 {
			uid = u2.ID
		}
		check(t, s.ViewLibrary(uid, func(v LibraryView) error {
			if _, ok := v.GetBook(works[i].ID); !ok {
				return fmt.Errorf("missing library write %d after reopen", i)
			}
			return nil
		}))
	}
}

func TestM1BackgroundRepackPausedDoesNotStallLibraryOrCatalogWriters(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	u := capture(s.CreateUser(model.User{Key: "m1-u", Handle: "m1u", DisplayName: "M1 User"})).must(t)
	var firstWork, secondWork model.Work
	// Seed searchDeltaLimit - 1 works (shared token exercises buildHighDF too once >4096).
	for i := range searchDeltaLimit - 1 {
		w := capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("m1-w-%d", i),
			Title: fmt.Sprintf("RepackSeed %05d SharedHighDFToken", i),
		})).must(t)
		if i == 0 {
			firstWork = w
		}
		if i == 1 {
			secondWork = w
		}
	}

	inBuild := make(chan struct{})
	releaseBuild := make(chan struct{})
	var hitOnce, relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseBuild) }) }
	defer release()

	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "repack.build" {
			hitOnce.Do(func() { close(inBuild) })
			<-releaseBuild
		}
		return nil
	}
	s.walMu.Unlock()

	// Trigger background repack at searchDeltaLimit.
	_ = capture(s.PutWork(model.Work{
		Key:   "m1-trigger",
		Title: "RepackTrigger SharedHighDFToken",
	})).must(t)

	select {
	case <-inBuild:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background repack.build")
	}
	if !s.Stats().SearchRepacking {
		t.Fatal("expected Stats().SearchRepacking == true during repack.build")
	}

	// WHILE background repack is paused in Phase 2:
	// BOTH unrelated user-library writes AND concurrent catalog writes MUST complete without stalling!
	concurrentDone := make(chan error, 1)
	var newWork model.Work
	go func() {
		// 1. User-library write
		if _, err := s.CommitUserProgress(u.ID, UserProgressCommit{
			Book: &model.UserBook{WorkID: firstWork.ID, Status: model.StatusReading},
			Read: &model.ReadThrough{WorkID: firstWork.ID, Outcome: model.OutcomeInProgress},
			Log:  model.ProgressLog{LoggedAt: 1700002000, Unit: model.UnitPages, Value: 25},
			Note: "during repack",
		}); err != nil {
			concurrentDone <- fmt.Errorf("CommitUserProgress: %w", err)
			return
		}
		// 2. New catalog work during rebuild
		var err error
		newWork, err = s.PutWork(model.Work{
			Key:   "m1-concurrent-new",
			Title: "BrandNewDuringRepack UniqueZebraToken SharedHighDFToken",
		})
		if err != nil {
			concurrentDone <- fmt.Errorf("PutWork(new): %w", err)
			return
		}
		// 3. Update existing work title during rebuild
		upd := firstWork
		upd.Title = "UpdatedDuringRepack UniquePhoenixToken"
		if _, err := s.PutWork(upd); err != nil {
			concurrentDone <- fmt.Errorf("PutWork(update): %w", err)
			return
		}
		// 4. Add edition with distinct title during rebuild
		if _, err := s.PutEdition(model.Edition{
			WorkID: secondWork.ID,
			Title:  "EditionDuringRepack UniqueGriffinToken",
			Format: model.FormatHardcover,
		}); err != nil {
			concurrentDone <- fmt.Errorf("PutEdition: %w", err)
			return
		}
		concurrentDone <- nil
	}()

	select {
	case err := <-concurrentDone:
		check(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("library or catalog writes stalled while background repackSearch was paused in repack.build")
	}

	// Release repack and wait for it to finish cleanly.
	release()
	s.sidecarWG.Wait()

	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	equal(t, s.Stats().BackgroundErrors, uint64(0))
	check(t, s.VerifyInvariants())

	// Verify ALL concurrent edits during rebuild were reconciled into the repacked search index!
	hitsNew := s.SearchWorks("UniqueZebraToken", 5)
	if len(hitsNew) != 1 || hitsNew[0].ID != newWork.ID {
		t.Fatalf("SearchWorks(UniqueZebraToken) = %+v, want work %d", hitsNew, newWork.ID)
	}
	hitsUpd := s.SearchWorks("UniquePhoenixToken", 5)
	if len(hitsUpd) != 1 || hitsUpd[0].ID != firstWork.ID {
		t.Fatalf("SearchWorks(UniquePhoenixToken) = %+v, want work %d", hitsUpd, firstWork.ID)
	}
	hitsOld := s.SearchWorks("RepackSeed 00000", 5)
	if len(hitsOld) != 0 {
		t.Fatalf("SearchWorks(stale title RepackSeed 00000) = %+v, want 0 hits", hitsOld)
	}
	hitsEd := s.SearchWorks("UniqueGriffinToken", 5)
	if len(hitsEd) != 1 || hitsEd[0].ID != secondWork.ID {
		t.Fatalf("SearchWorks(UniqueGriffinToken) = %+v, want work %d", hitsEd, secondWork.ID)
	}
	hitsHighDF := s.SearchWorks("SharedHighDFToken", 10)
	if len(hitsHighDF) != 10 {
		t.Fatalf("SearchWorks(SharedHighDFToken, 10) returned %d hits, want 10", len(hitsHighDF))
	}
}

type shortWriteWAL struct {
	walFile
	shortOnce atomic.Bool
}

func (w *shortWriteWAL) WriteAt(p []byte, off int64) (int, error) {
	if w.shortOnce.CompareAndSwap(true, false) && len(p) > 4 {
		n, _ := w.walFile.WriteAt(p[:len(p)/2], off)
		return n, nil
	}
	return w.walFile.WriteAt(p, off)
}

func TestFaultInjectionBatchRollbackWrappedWALAndConcurrentBackupLink(t *testing.T) {
	t.Run("L1_BatchWALFailureRollback", func(t *testing.T) {
		for _, mode := range []string{"wal.write", "wal.sync", "short_write"} {
			t.Run(mode, func(t *testing.T) {
				dir := t.TempDir()
				s := capture(Open(dir, Options{})).must(t)
				w := capture(s.PutWork(model.Work{Key: "l1-w", Title: "L1 Rollback Work"})).must(t)
				u := capture(s.CreateUser(model.User{Key: "l1-u", Handle: "l1u", DisplayName: "L1 User"})).must(t)
				lsnBefore := s.LSN()
				maxBookBefore := s.maxBookIDAtomic.Load()
				maxReadBefore := s.maxReadIDAtomic.Load()
				maxLogBefore := s.maxLogIDAtomic.Load()

				if mode == "short_write" {
					sw := &shortWriteWAL{walFile: s.wal}
					sw.shortOnce.Store(true)
					s.walMu.Lock()
					s.wal = sw
					s.walMu.Unlock()
				} else {
					s.walMu.Lock()
					s.fault = func(point string) error {
						if point == mode {
							return errors.New("injected " + mode)
						}
						return nil
					}
					s.walMu.Unlock()
				}

				// Use direct batch structs through CommitUserProgress AND internal batchCommit to verify zero leaked IDs.
				book := model.UserBook{UserID: u.ID, WorkID: w.ID, Status: model.StatusReading}
				read := model.ReadThrough{UserID: u.ID, WorkID: w.ID, Outcome: model.OutcomeInProgress}
				logRec := logRecord{ProgressLog: model.ProgressLog{LoggedAt: 1700003000, Unit: model.UnitPages, Value: 10}, user: u.ID}
				noteRec := progressNoteRecord{user: u.ID, note: model.ProgressNote{Text: "should roll back"}}
				ops := []batchSubOp{
					{op: opBook, record: &book},
					{op: opRead, record: &read, linkParent: linkBookToRead},
					{op: opLog, record: &logRec, linkParent: linkReadToLog},
					{op: opProgressNote, record: &noteRec, linkParent: linkLogToNote},
				}
				err := s.putBatchForUser(u.ID, ops)
				if err == nil {
					t.Fatalf("expected error on %s, got nil", mode)
				}
				if mode == "short_write" && !errors.Is(err, io.ErrShortWrite) {
					t.Fatalf("expected io.ErrShortWrite, got %v", err)
				}
				// L1: speculative IDs and parent links MUST be rolled back to 0!
				equal(t, book.ID, uint32(0))
				equal(t, read.ID, uint32(0))
				equal(t, read.UserBookID, uint32(0))
				equal(t, logRec.ID, uint32(0))
				equal(t, logRec.ReadThroughID, uint32(0))
				equal(t, noteRec.id, uint32(0))
				equal(t, s.LSN(), lsnBefore)
				equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)
				equal(t, s.maxReadIDAtomic.Load(), maxReadBefore)
				equal(t, s.maxLogIDAtomic.Load(), maxLogBefore)
				check(t, s.Close())

				// Reopen MUST recover clean pre-failure state with zero leaked records.
				rs := capture(Open(dir, Options{})).must(t)
				defer func() { check(t, rs.Close()) }()
				equal(t, rs.LSN(), lsnBefore)
				check(t, rs.ViewLibrary(u.ID, func(v LibraryView) error {
					if _, ok := v.GetBook(w.ID); ok {
						t.Fatal("book leaked on disk after WAL failure")
					}
					return nil
				}))
				check(t, rs.VerifyInvariants())
			})
		}
	})

	t.Run("M4_WrappedWALRetainsSuffixUntouched", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		defer func() {
			if s != nil {
				check(t, s.Close())
			}
		}()

		w1 := capture(s.PutWork(model.Work{Key: "m4-w1", Title: "M4 Work 1"})).must(t)
		w2 := capture(s.PutWork(model.Work{Key: "m4-w2", Title: "M4 Work 2"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "m4-u", Handle: "m4u", DisplayName: "M4 User"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w1.ID, Status: model.StatusReading})).must(t)

		// Wrap s.wal with countedWAL (non-*os.File).
		cw := &countedWAL{walFile: s.wal}
		inSync := make(chan struct{})
		releaseSync := make(chan struct{})
		var hitOnce, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseSync) }) }
		defer release()

		s.walMu.Lock()
		s.wal = cw
		s.fault = func(point string) error {
			if point == "compact.sync" {
				hitOnce.Do(func() { close(inSync) })
				<-releaseSync
			}
			return nil
		}
		s.walMu.Unlock()

		compactErr := make(chan error, 1)
		go func() { compactErr <- s.Compact() }()

		select {
		case <-inSync:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for compact.sync")
		}

		// Commit post-cut write so s.walEnd > walCutOffset when Phase B3 runs.
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w2.ID, Status: model.StatusFinished})).must(t)
		s.walMu.Lock()
		walLenBeforeB3 := s.walEnd
		writesBeforeB3 := cw.writes
		s.walMu.Unlock()

		release()
		select {
		case err := <-compactErr:
			check(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Compact")
		}

		// M4: wrapped WAL MUST NOT have been rewritten in place!
		s.walMu.Lock()
		walLenAfterB3 := s.walEnd
		writesAfterB3 := cw.writes
		s.fault = nil
		s.walMu.Unlock()
		equal(t, walLenAfterB3, walLenBeforeB3)
		equal(t, writesAfterB3, writesBeforeB3)

		check(t, s.Close())
		s = nil

		// Reopen skips LSN <= snapshot.LSN and replays post-cut w2 cleanly!
		s = capture(Open(dir, Options{})).must(t)
		check(t, s.VerifyInvariants())
		check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
			if _, ok := v.GetBook(w1.ID); !ok {
				t.Fatal("missing w1")
			}
			if _, ok := v.GetBook(w2.ID); !ok {
				t.Fatal("missing post-cut w2")
			}
			return nil
		}))
	})

	t.Run("M6_ConcurrentBackupHardlinkDuringFullVerify", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		defer func() { check(t, s.Close()) }()

		w := capture(s.PutWork(model.Work{Key: "m6-w", Title: "M6 Hardlink Work"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "m6-u", Handle: "m6u", DisplayName: "M6 User"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
		check(t, s.Compact())

		s.genMu.Lock()
		desc := s.activeGens[u.ID]
		// Clear verified cache so verifyUserGenFastOrFull performs full verification.
		delete(s.verifiedGens, userGenKey{userID: u.ID, gen: desc.gen})
		s.genMu.Unlock()

		srcPath := userGenPath(dir, u.ID, desc.gen)
		linkDst := filepath.Join(t.TempDir(), "concurrent-backup-hardlink.bin")

		// 1. Concurrent os.Link changes only nlink/ctime -> MUST retry cleanly and succeed!
		var calls int
		s.onFullUserGenVerify = func(userID uint32, gen uint64) {
			calls++
			if calls == 1 {
				check(t, os.Link(srcPath, linkDst))
			}
		}
		check(t, s.verifyUserGenFastOrFull(srcPath, desc))
		equal(t, calls, 2)

		// 2. Genuine mtime change during full verification -> MUST still fail closed with ErrCorrupt!
		s.genMu.Lock()
		delete(s.verifiedGens, userGenKey{userID: u.ID, gen: desc.gen})
		s.genMu.Unlock()
		s.onFullUserGenVerify = func(userID uint32, gen uint64) {
			future := time.Now().Add(2 * time.Hour)
			check(t, os.Chtimes(srcPath, future, future))
		}
		expect(t, s.verifyUserGenFastOrFull(srcPath, desc), ErrCorrupt)
		s.onFullUserGenVerify = nil
	})
}

func TestConcurrentStressCompactBackupEvictBatchRepackStatsClose(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:      true,
		UserIdleTTL:      20 * time.Millisecond,
		MaxResidentUsers: 4,
		EvictInterval:    10 * time.Millisecond,
	})).must(t)

	const numUsers = 8
	const initWorks = 24
	works := make([]model.Work, initWorks)
	for i := range initWorks {
		works[i] = capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("stress-w-%d", i),
			Title: fmt.Sprintf("Stress Catalog Volume %d", i),
		})).must(t)
	}
	users := make([]model.User, numUsers)
	for i := range numUsers {
		users[i] = capture(s.CreateUser(model.User{
			Key:         fmt.Sprintf("stress-u-%d", i),
			Handle:      fmt.Sprintf("stressu%d", i),
			DisplayName: fmt.Sprintf("Stress User %d", i),
		})).must(t)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	recordErr := func(err error) {
		if err != nil && !errors.Is(err, os.ErrClosed) {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// 1. M6 batch writers (CommitUserProgress, CommitUserBookReading, CommitUserBookAndText, CommitUserBookAndRead).
	for uIdx := range numUsers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := users[idx].ID
			for step := 0; ; step++ {
				select {
				case <-stop:
					return
				default:
				}
				wid := works[step%initWorks].ID
				var existing model.UserBook
				var found bool
				_ = s.ViewLibrary(uid, func(v LibraryView) error {
					existing, found = v.GetBook(wid)
					return nil
				})
				switch step % 4 {
				case 0:
					b := model.UserBook{WorkID: wid, Status: model.StatusReading}
					if found {
						b = existing
						b.Status = model.StatusReading
					}
					_, err := s.CommitUserProgress(uid, UserProgressCommit{
						Book: &b,
						Read: &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeInProgress},
						Log:  model.ProgressLog{LoggedAt: int64(1700010000 + step), Unit: model.UnitPages, Value: uint32(step%100 + 1)},
						Note: fmt.Sprintf("stress-note-%d-%d", idx, step),
					})
					recordErr(err)
				case 1:
					b := model.UserBook{WorkID: wid, Status: model.StatusFinished, Rating: model.Rating(step%10 + 1)}
					if found {
						b = existing
						b.Status = model.StatusFinished
						b.Rating = model.Rating(step%10 + 1)
					}
					_, _, err := s.CommitUserBookReading(uid, UserBookReadingCommit{
						Book: b,
						Read: &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeFinished},
						Text: &model.UserBookText{UserBookID: b.ID, ReviewText: fmt.Sprintf("stress-rev-%d", step)},
					})
					recordErr(err)
				case 2:
					b := model.UserBook{WorkID: wid, Status: model.StatusDNF}
					if found {
						b = existing
						b.Status = model.StatusDNF
					}
					reason := fmt.Sprintf("stress-dnf-%d", step)
					_, _, err := s.CommitUserBookReading(uid, UserBookReadingCommit{
						Book:      b,
						Read:      &model.ReadThrough{WorkID: wid, Outcome: model.OutcomeDNF},
						DNFReason: &reason,
					})
					recordErr(err)
				case 3:
					b := model.UserBook{WorkID: wid, Status: model.StatusTBR}
					if found {
						b = existing
						b.Status = model.StatusTBR
					}
					_, err := s.CommitUserBookAndText(uid, b, model.UserBookText{
						UserBookID: b.ID, PrivateNotes: fmt.Sprintf("note-%d", step),
					})
					recordErr(err)
				}
			}
		}(uIdx)
	}

	// 2. Catalog & search repack worker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			w, err := s.PutWork(model.Work{
				Key:   fmt.Sprintf("stress-dyn-%d", i),
				Title: fmt.Sprintf("Dynamic Stress Volume %d", i),
			})
			recordErr(err)
			if err == nil && i%5 == 0 {
				_, edErr := s.PutEdition(model.Edition{
					WorkID: w.ID, Title: fmt.Sprintf("Edition %d", i), Format: model.FormatPaperback,
				})
				recordErr(edErr)
			}
			if i%15 == 14 {
				recordErr(s.repackSearch())
			}
			_ = s.SearchWorks("Dynamic Stress", 5)
		}
	}()

	// 3. Compactor.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			recordErr(s.Compact())
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// 4. Backup worker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			bdir := filepath.Join(t.TempDir(), fmt.Sprintf("bak-%d", i))
			recordErr(s.Backup(bdir))
			time.Sleep(25 * time.Millisecond)
		}
	}()

	// 5. Concurrent readers + lock-free Stats() poller.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = s.Stats()
			uid := users[i%numUsers].ID
			_ = s.ViewLibrary(uid, func(v LibraryView) error {
				v.Books(func(b model.UserBook) bool { return true })
				return nil
			})
		}
	}()

	time.Sleep(500 * time.Millisecond)
	close(stop)
	// Exercise concurrent Close() racing with draining workers.
	closeErr := s.Close()
	wg.Wait()
	check(t, closeErr)

	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent stress error: %v", err)
	}

	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup failed after concurrent stress: %v", err)
	}
	rs := capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, rs.VerifyInvariants())
	check(t, rs.Close())
}

func TestRM1ConcurrentRepackHighDFInvalidation(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	// 1. Seed > highDFThreshold (4096) works sharing "commonword" and repack so
	// baseHighDFIdx/baseHighDF is populated with 64 cached winner IDs.
	const commonCount = highDFThreshold + 104 // 4200 works
	for i := range commonCount {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("rm1-common-%d", i),
			Title: fmt.Sprintf("Commonword Chronicle %05d", i),
		})).must(t)
	}
	s.sidecarWG.Wait()
	check(t, s.repackSearch())

	// Verify highDF is populated for "commonword" with 64 non-zero winners and
	// zero overridden docs before the append-only repack.
	s.searchMu.RLock()
	at, found := s.search.findVocab("commonword")
	if !found {
		s.searchMu.RUnlock()
		t.Fatal("expected 'commonword' in baseVocab after repack")
	}
	if len(s.search.overridden) != 0 {
		s.searchMu.RUnlock()
		t.Fatalf("expected 0 overridden docs after clean repack, got %d", len(s.search.overridden))
	}
	cached := append([]uint32(nil), s.search.highDFPosting(at)...)
	s.searchMu.RUnlock()
	if len(cached) != highDFTopK {
		t.Fatalf("expected %d cached highDF winners for 'commonword', got %d", highDFTopK, len(cached))
	}
	renamedSet := make(map[uint32]struct{}, len(cached))
	for _, id := range cached {
		if id == 0 {
			t.Fatal("unexpected zero workID in initial highDF cache")
		}
		renamedSet[id] = struct{}{}
	}

	// Verify defensive zero-ID filtering in cachedCandidates directly.
	var zeros [highDFTopK]uint32
	zeros[0] = cached[0]
	s.searchMu.RLock()
	if got := s.search.cachedCandidates(zeros[:], "commonword", 2); got != nil {
		s.searchMu.RUnlock()
		t.Fatalf("expected cachedCandidates to ignore zero IDs and fall back (nil), got %v", got)
	}
	s.searchMu.RUnlock()

	// 2. Arm fault hook at repack.build, then add searchDeltaLimit unrelated works
	// to trigger an append-only background repack (len(overridden) == 0 at capture).
	inBuild := make(chan struct{})
	releaseBuild := make(chan struct{})
	var hitOnce, relOnce sync.Once
	release := func() { relOnce.Do(func() { close(releaseBuild) }) }
	defer release()

	s.walMu.Lock()
	s.searchMu.Lock()
	s.fault = func(point string) error {
		if point == "repack.build" {
			hitOnce.Do(func() { close(inBuild) })
			<-releaseBuild
		}
		return nil
	}
	s.searchMu.Unlock()
	s.walMu.Unlock()

	for i := range searchDeltaLimit {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("rm1-unrelated-%d", i),
			Title: fmt.Sprintf("Unrelated Catalog Entry %05d", i),
		})).must(t)
	}

	select {
	case <-inBuild:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for append-only background repack to reach repack.build")
	}

	// 3. While Phase 2 is paused, rename ALL 64 cached winner works to remove "commonword".
	for _, id := range cached {
		w, ok := s.GetWork(id)
		if !ok {
			t.Fatalf("cached winner work %d not found", id)
		}
		w.Title = fmt.Sprintf("Renamed Winner Work %05d", id)
		capture(s.PutWork(w)).must(t)
	}

	// Verify buildHighDF directly takes the append-only fast path (len(prev.overridden) == 0)
	// and falls back to full scan (never emits zeros) when all previous cached winners no
	// longer match the live catalog.
	s.searchMu.RLock()
	probeSnap := searchIndex{
		basePostings:    s.search.basePostings,
		baseSkips:       s.search.baseSkips,
		baseVocab:       s.search.baseVocab,
		baseVocabBytes:  s.search.baseVocabBytes,
		baseEytz:        s.search.baseEytz,
		baseHighDFIdx:   s.search.baseHighDFIdx,
		baseHighDF:      s.search.baseHighDF,
		baseExactTitle:  s.search.baseExactTitle,
		baseTitleHeads:  s.search.baseTitleHeads,
		baseDocs:        s.search.baseDocs,
		deltaAdd:        map[string][]uint32{},
		deltaExactTitle: map[uint64][]uint32{},
		overridden:      map[uint32]struct{}{},
	}
	s.searchMu.RUnlock()
	probeNext, err := s.buildRepackedSearchFromSnapshot(&probeSnap, probeSnap.baseDocs, true)
	check(t, err)
	probeAt, probeFound := probeNext.findVocab("commonword")
	if !probeFound {
		t.Fatal("expected 'commonword' in probeNext baseVocab")
	}
	probeTop := probeNext.highDFPosting(probeAt)
	if len(probeTop) != highDFTopK {
		t.Fatalf("expected buildHighDF fallback to populate %d replacement winners, got %d", highDFTopK, len(probeTop))
	}
	for _, id := range probeTop {
		if id == 0 {
			t.Fatal("buildHighDF stored zero workID after fast-path fallback")
		}
		if _, wasRenamed := renamedSet[id]; wasRenamed {
			t.Fatalf("buildHighDF retained renamed winner workID %d", id)
		}
	}

	// 4. Resume Phase 2 and wait for background repack completion.
	release()
	s.sidecarWG.Wait()

	s.walMu.Lock()
	s.searchMu.Lock()
	s.fault = nil
	s.searchMu.Unlock()
	s.walMu.Unlock()

	equal(t, s.Stats().BackgroundErrors, uint64(0))
	check(t, s.VerifyInvariants())

	// 5. SearchWorks("commonword", 20) MUST return 20 valid non-zero matches and
	// NONE of the 64 renamed winner IDs.
	hits := s.SearchWorks("commonword", 20)
	if len(hits) != 20 {
		t.Fatalf("SearchWorks(commonword, 20) returned %d hits, want 20", len(hits))
	}
	for i, h := range hits {
		if h.ID == 0 {
			t.Fatalf("hit %d has zero workID", i)
		}
		if _, wasRenamed := renamedSet[h.ID]; wasRenamed {
			t.Fatalf("hit %d returned renamed winner workID %d (%q)", i, h.ID, h.Title)
		}
		if !strings.Contains(strings.ToLower(h.Title), "commonword") {
			t.Fatalf("hit %d (%d) title %q does not contain 'commonword'", i, h.ID, h.Title)
		}
	}

	// Follow-up clean repack must repopulate highDF cleanly with 64 valid replacement winners.
	check(t, s.repackSearch())
	s.searchMu.RLock()
	at2, found2 := s.search.findVocab("commonword")
	var top2 []uint32
	if found2 {
		top2 = append([]uint32(nil), s.search.highDFPosting(at2)...)
	}
	s.searchMu.RUnlock()
	if len(top2) != highDFTopK {
		t.Fatalf("expected %d highDF winners after follow-up repack, got %d", highDFTopK, len(top2))
	}
	for _, id := range top2 {
		if id == 0 {
			t.Fatal("zero workID in highDF cache after follow-up repack")
		}
		if _, wasRenamed := renamedSet[id]; wasRenamed {
			t.Fatalf("renamed winner %d reappeared in highDF cache after follow-up repack", id)
		}
	}
}

func TestRL1BatchEngineEnforcesSingleUserOwnership(t *testing.T) {
	for _, disableSync := range []bool{false, true} {
		name := "groupCommit"
		if disableSync {
			name = "directCommit"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{DisableSync: disableSync})).must(t)
			defer func() { check(t, s.Close()) }()

			w1 := capture(s.PutWork(model.Work{Key: "rl1-w1", Title: "Ownership Work One"})).must(t)
			w2 := capture(s.PutWork(model.Work{Key: "rl1-w2", Title: "Ownership Work Two"})).must(t)
			u1 := capture(s.CreateUser(model.User{Key: "rl1-u1", Handle: "rl1u1", DisplayName: "User 1"})).must(t)
			u2 := capture(s.CreateUser(model.User{Key: "rl1-u2", Handle: "rl1u2", DisplayName: "User 2"})).must(t)

			wal := &countedWAL{walFile: s.wal}
			s.walMu.Lock()
			s.wal = wal
			s.walMu.Unlock()

			cases := []struct {
				name string
				ops  func() []batchSubOp
			}{
				{
					name: "mixed_book_and_other_user_book",
					ops: func() []batchSubOp {
						b1 := model.UserBook{UserID: u1.ID, WorkID: w1.ID, Status: model.StatusReading}
						b2 := model.UserBook{UserID: u2.ID, WorkID: w2.ID, Status: model.StatusReading}
						return []batchSubOp{
							{op: opBook, record: &b1},
							{op: opBook, record: &b2},
						}
					},
				},
				{
					name: "mixed_book_and_other_user_read",
					ops: func() []batchSubOp {
						b1 := model.UserBook{UserID: u1.ID, WorkID: w1.ID, Status: model.StatusReading}
						r2 := model.ReadThrough{UserID: u2.ID, WorkID: w1.ID, Outcome: model.OutcomeInProgress}
						return []batchSubOp{
							{op: opBook, record: &b1},
							{op: opRead, record: &r2, linkParent: linkBookToRead},
						}
					},
				},
				{
					name: "mixed_book_and_other_user_log",
					ops: func() []batchSubOp {
						b1 := model.UserBook{UserID: u1.ID, WorkID: w1.ID, Status: model.StatusReading}
						r1 := model.ReadThrough{UserID: u1.ID, WorkID: w1.ID, Outcome: model.OutcomeInProgress}
						l2 := logRecord{ProgressLog: model.ProgressLog{LoggedAt: 1700005000, Unit: model.UnitPages, Value: 15}, user: u2.ID}
						return []batchSubOp{
							{op: opBook, record: &b1},
							{op: opRead, record: &r1, linkParent: linkBookToRead},
							{op: opLog, record: &l2, linkParent: linkReadToLog},
						}
					},
				},
				{
					name: "mixed_book_and_other_user_text",
					ops: func() []batchSubOp {
						b1 := model.UserBook{UserID: u1.ID, WorkID: w1.ID, Status: model.StatusReading}
						t2 := bookTextRecord{user: u2.ID, UserBookText: model.UserBookText{ReviewText: "cross-user"}}
						return []batchSubOp{
							{op: opBook, record: &b1},
							{op: opUserBookText, record: &t2, linkParent: linkBookToText},
						}
					},
				},
				{
					name: "zero_user_id_subop",
					ops: func() []batchSubOp {
						b0 := model.UserBook{UserID: 0, WorkID: w1.ID, Status: model.StatusReading}
						return []batchSubOp{
							{op: opBook, record: &b0},
						}
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					lsnBefore := s.LSN()
					walBytesBefore := s.WALBytes()
					s.walMu.Lock()
					wal.writes, wal.syncs = 0, 0
					s.walMu.Unlock()

					err := s.putBatchForUser(u1.ID, tc.ops())
					expect(t, err, ErrInvalid)

					s.walMu.Lock()
					writes, syncs := wal.writes, wal.syncs
					s.walMu.Unlock()
					equal(t, writes, 0)
					equal(t, syncs, 0)
					equal(t, s.LSN(), lsnBefore)
					equal(t, s.WALBytes(), walBytesBefore)
				})
			}

			// Neither user's library may have been mutated.
			for _, uid := range []uint32{u1.ID, u2.ID} {
				check(t, s.ViewLibrary(uid, func(v LibraryView) error {
					var count int
					v.Books(func(b model.UserBook) bool {
						count++
						return true
					})
					equal(t, count, 0)
					return nil
				}))
			}
			check(t, s.VerifyInvariants())
		})
	}
}
