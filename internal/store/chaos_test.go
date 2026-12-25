package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func assertNoSearchSidecarTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".search.idx-") && strings.HasSuffix(name, ".tmp") {
			t.Fatalf("leftover sidecar temp file after Close: %s", name)
		}
	}
}

func TestCompactSidecarBackupCloseChaos(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)

	// Seed an initial base catalog so Compact writes real search.idx sidecars.
	const seedWorks = 250
	for i := 1; i <= seedWorks; i++ {
		capture(s.PutWork(model.Work{
			Key:            fmt.Sprintf("seed:%d", i),
			Title:          fmt.Sprintf("Seed Chronicle %d", i),
			Authors:        []string{fmt.Sprintf("Author %d", i%25)},
			SeedPopularity: uint16(i * 5),
		})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())

	// Reopen cleanly so search.idx is written and deltaDocs == 0.
	s = capture(Open(dir, opts)).must(t)

	var (
		ackMu        sync.Mutex
		ackWorks     = make(map[uint32]model.Work)
		ackEds       = make(map[uint32]model.Edition)
		committedCnt atomic.Int64
		compactCnt   atomic.Int64
		backupMu     sync.Mutex
		backupDirs   []string
		backupSeq    atomic.Int64
		stopCh       = make(chan struct{})
		stopOnce     sync.Once
		failCh       = make(chan struct{})
		failOnce     sync.Once
		wg           sync.WaitGroup
		errCh        = make(chan error, 32)
	)
	stopWorkers := func() {
		stopOnce.Do(func() { close(stopCh) })
	}
	recordErr := func(err error) {
		if err == nil || errors.Is(err, os.ErrClosed) {
			return
		}
		select {
		case errCh <- err:
		default:
		}
		failOnce.Do(func() { close(failCh) })
		stopWorkers()
	}

	// Writers hammering PutWork (titles + SeedPopularity) and PutEdition.
	for w := range 3 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				key := fmt.Sprintf("chaos:%d:%d", worker, i)
				created, err := s.PutWork(model.Work{
					Key:            key,
					Title:          fmt.Sprintf("Chaos Novel %d %d", worker, i),
					Authors:        []string{fmt.Sprintf("ChaosAuthor%d", worker)},
					SeedPopularity: uint16((i*37 + worker*13) % 60000),
				})
				if err != nil {
					recordErr(err)
					return
				}
				ackMu.Lock()
				ackWorks[created.ID] = created
				ackMu.Unlock()
				committedCnt.Add(1)

				if i%2 == 0 {
					ed, err := s.PutEdition(model.Edition{
						WorkID: created.ID,
						Title:  fmt.Sprintf("Chaos Alt %d %d", worker, i),
						Format: model.FormatPrint,
					})
					if err != nil {
						recordErr(err)
						return
					}
					ackMu.Lock()
					ackEds[ed.ID] = ed
					ackMu.Unlock()
				}
				if i%3 == 0 {
					updated := created
					updated.SeedPopularity = uint16((int(updated.SeedPopularity) + 500) % 65000)
					saved, err := s.PutWork(updated)
					if err != nil {
						recordErr(err)
						return
					}
					ackMu.Lock()
					ackWorks[saved.ID] = saved
					ackMu.Unlock()
				}
			}
		}(w)
	}

	// Readers hammering SearchWorks concurrently.
	for r := range 2 {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			queries := []string{"seed chronicle", "chaos novel", "chaos alt", "author 5", "chaosauthor0", "nonexistentxyz"}
			for i := 0; ; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				_ = s.SearchWorks(queries[(i+reader)%len(queries)], 15)
			}
		}(r)
	}

	// Compactors calling Compact() (which writes search.idx outside walMu).
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				if err := s.Compact(); err != nil {
					recordErr(err)
					return
				}
				compactCnt.Add(1)
			}
		}()
	}

	// Backup + VerifyBackupStructural goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			seq := backupSeq.Add(1)
			bdir := filepath.Join(t.TempDir(), fmt.Sprintf("backup-%d", seq))
			err := s.Backup(bdir)
			if err != nil {
				recordErr(err)
				return
			}
			if _, err := VerifyBackupStructural(bdir); err != nil {
				recordErr(fmt.Errorf("VerifyBackupStructural(%s): %w", bdir, err))
				return
			}
			backupMu.Lock()
			backupDirs = append(backupDirs, bdir)
			backupMu.Unlock()
			if seq >= 5 {
				return
			}
		}
	}()

	// Wait until writers, compactors, and backups make real progress, aborting
	// promptly on any worker error or deadline/iteration cap.
	deadline := time.Now().Add(15 * time.Second)
	var waitTimedOut bool
	var workerFailed bool
	const maxDriverOps = 5000
	for d := 0; backupSeq.Load() < 2 || committedCnt.Load() < 20 || compactCnt.Load() < 2; d++ {
		select {
		case <-failCh:
			workerFailed = true
		default:
		}
		if workerFailed {
			break
		}
		if d >= maxDriverOps || time.Now().After(deadline) {
			waitTimedOut = true
			break
		}
		saved, err := s.PutWork(model.Work{
			Key:   fmt.Sprintf("driver:%d", d),
			Title: "Driver Check",
		})
		if err != nil {
			recordErr(err)
			break
		}
		ackMu.Lock()
		ackWorks[saved.ID] = saved
		ackMu.Unlock()
	}

	// Trigger concurrent Close() calls while chaos goroutines are still active.
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			recordErr(s.Close())
		}()
	}
	stopWorkers()
	closeWG.Wait()
	wg.Wait()

	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected chaos error: %v", err)
	}
	if waitTimedOut {
		t.Fatalf("timed out waiting for chaos progress (backups=%d committed=%d compacts=%d)",
			backupSeq.Load(), committedCnt.Load(), compactCnt.Load())
	}

	assertNoSearchSidecarTemps(t, dir)

	// Full VerifyBackup on the main dir and on every created backup dir.
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup(main): %v", err)
	}
	backupMu.Lock()
	dirs := append([]string(nil), backupDirs...)
	backupMu.Unlock()
	for _, bdir := range dirs {
		if _, err := VerifyBackup(bdir); err != nil {
			t.Fatalf("VerifyBackup(%s): %v", bdir, err)
		}
	}

	// Reopen and verify zero lost committed writes (works + SeedPopularity + editions).
	reopened := capture(Open(dir, opts)).must(t)
	defer func() { check(t, reopened.Close()) }()
	check(t, reopened.VerifyInvariants())

	ackMu.Lock()
	if len(ackWorks) == 0 {
		ackMu.Unlock()
		t.Fatal("expected at least one acknowledged work write")
	}
	if len(ackEds) == 0 {
		ackMu.Unlock()
		t.Fatal("expected at least one acknowledged edition write")
	}
	for id, want := range ackWorks {
		got, ok := reopened.GetWork(id)
		if !ok || got.Key != want.Key || got.Title != want.Title || got.SeedPopularity != want.SeedPopularity {
			ackMu.Unlock()
			t.Fatalf("lost or mismatched acknowledged work id=%d want=(key=%q title=%q pop=%d) got=(ok=%v key=%q title=%q pop=%d)",
				id, want.Key, want.Title, want.SeedPopularity, ok, got.Key, got.Title, got.SeedPopularity)
		}
	}
	for id, want := range ackEds {
		got, ok := reopened.GetEdition(id)
		if !ok || got.WorkID != want.WorkID || got.Title != want.Title || got.Format != want.Format {
			ackMu.Unlock()
			t.Fatalf("lost or mismatched acknowledged edition id=%d want=(work=%d title=%q fmt=%d) got=(ok=%v work=%d title=%q fmt=%d)",
				id, want.WorkID, want.Title, want.Format, ok, got.WorkID, got.Title, got.Format)
		}
	}
	ackMu.Unlock()

	// Verify search results match a full rebuildSearch().
	queries := []string{"seed chronicle", "chaos novel", "chaos alt", "author 5", "chaosauthor0", "chaosauthor1", "driver check", "nonexistentxyz"}
	want := make(map[string][]uint32, len(queries))
	for _, q := range queries {
		want[q] = searchIDs(reopened, q, 20)
	}
	check(t, reopened.rebuildSearch())
	for _, q := range queries {
		equal(t, searchIDs(reopened, q, 20), want[q])
	}
}

func TestCleanCompactSidecarVsCloseRace(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}

	// Build a clean snapshot via SeedBuilder so search.idx write work is nontrivial.
	const numWorks = 2500
	sb, err := NewSeedBuilder(dir)
	if err != nil {
		t.Fatalf("NewSeedBuilder: %v", err)
	}
	for i := 1; i <= numWorks; i++ {
		if _, err := sb.AddWork(model.Work{
			Key:            fmt.Sprintf("race:%d", i),
			Title:          fmt.Sprintf("Sidecar Race Volume %d", i),
			Authors:        []string{fmt.Sprintf("RaceAuthor%d", i%50)},
			SeedPopularity: uint16((i * 19) % 65000),
		}); err != nil {
			t.Fatalf("AddWork(%d): %v", i, err)
		}
	}
	if _, err := sb.Close(); err != nil {
		t.Fatalf("SeedBuilder.Close: %v", err)
	}

	idxPath := filepath.Join(dir, searchIdxFile)
	sidecarPublished := 0
	for iter := range 10 {
		_ = os.Remove(idxPath)
		s := capture(Open(dir, opts)).must(t)
		equal(t, s.search.deltaDocs, 0)
		equal(t, s.search.baseDocs, uint32(numWorks))

		// Remove search.idx after Open so any search.idx present after Close
		// proves Compact's outside-walMu sidecar write executed and drained.
		check(t, os.Remove(idxPath))

		// Signal as soon as Compact is inside walMu (at compact.rename) so the
		// concurrent Close calls contend on walMu behind Compact and then block
		// on sidecarWG.Wait() while saveSearchSidecar writes search.idx outside walMu.
		inCompact := make(chan struct{})
		var inCompactOnce sync.Once
		s.walMu.Lock()
		s.fault = func(point string) error {
			if point == "compact.rename" {
				inCompactOnce.Do(func() { close(inCompact) })
			}
			return nil
		}
		s.walMu.Unlock()

		var wg sync.WaitGroup
		errCh := make(chan error, 5)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Compact(); err != nil {
				errCh <- fmt.Errorf("iter %d Compact: %w", iter, err)
			}
		}()
		<-inCompact
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.Close(); err != nil {
					errCh <- fmt.Errorf("iter %d Close: %w", iter, err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// Close must have waited on sidecarWG before releasing LOCK and returning.
		assertNoSearchSidecarTemps(t, dir)
		if info, err := os.Stat(idxPath); err == nil && info.Size() > 0 {
			sidecarPublished++
		}
		if _, err := VerifyBackup(dir); err != nil {
			t.Fatalf("iter %d VerifyBackup: %v", iter, err)
		}
	}

	if sidecarPublished != 10 {
		t.Fatalf("expected all 10 concurrent Compact-vs-Close iterations to publish search.idx, got %d/10", sidecarPublished)
	}

	// Reopen and verify search hits match a full rebuildSearch().
	reopened := capture(Open(dir, opts)).must(t)
	defer func() { check(t, reopened.Close()) }()
	check(t, reopened.VerifyInvariants())
	queries := []string{"sidecar race", "volume 1234", "raceauthor7", "nonexistentxyz"}
	want := make(map[string][]uint32, len(queries))
	for _, q := range queries {
		want[q] = searchIDs(reopened, q, 20)
	}
	check(t, reopened.rebuildSearch())
	for _, q := range queries {
		equal(t, searchIDs(reopened, q, 20), want[q])
	}
	t.Logf("clean Compact vs Close race: %d/10 concurrent iterations published search.idx cleanly", sidecarPublished)
}
