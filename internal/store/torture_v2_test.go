package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
)

const (
	tortureHelperEnv      = "HB_TORTURE_V2_SIGKILL_HELPER"
	tortureDirEnv         = "HB_TORTURE_V2_DIR"
	tortureMaxResEnv      = "HB_TORTURE_V2_MAX_RES"
	tortureDisableSyncEnv = "HB_TORTURE_V2_DISABLE_SYNC"
	tortureSeedEnv        = "HB_TORTURE_V2_SEED"
)

func waitForGoroutinesAtMost(t *testing.T, baseline int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		cur := runtime.NumGoroutine()
		if cur <= baseline {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutine leak: got %d goroutines, want <= %d after %v\n%s", cur, baseline, timeout, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForResidentAtMost(t *testing.T, s *Store, maxRes int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s.evictSweep()
		cur := s.residentUsersCount()
		if cur <= maxRes {
			return cur
		}
		if time.Now().After(deadline) {
			return cur
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func verifyExactRetentionOnDisk(t *testing.T, dir string) (referenced, onDisk int) {
	t.Helper()
	expected := make(map[string]struct{})
	for _, snapName := range []string{"snapshot.bin", "snapshot.prev.bin"} {
		snapPath := filepath.Join(dir, snapName)
		_, err := os.Lstat(snapPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		check(t, err)
		_, err = readSnapshotMeta(snapPath, snapshotReadOpts{
			onUserGen: func(desc userGenDesc) error {
				rel := filepath.Join(fmt.Sprintf("%d", desc.userID%256), fmt.Sprintf("%d.%016x.bin", desc.userID, desc.gen))
				expected[rel] = struct{}{}
				return nil
			},
		})
		check(t, err)
	}

	usersDir := filepath.Join(dir, "users")
	actual := make(map[string]struct{})
	shards, err := os.ReadDir(usersDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		check(t, err)
	}
	for _, se := range shards {
		if se.Type()&os.ModeSymlink != 0 {
			t.Fatalf("unexpected symlink inside users/: %s", se.Name())
		}
		if !se.IsDir() {
			t.Fatalf("unexpected non-directory inside users/: %s", se.Name())
		}
		files, err := os.ReadDir(filepath.Join(usersDir, se.Name()))
		check(t, err)
		for _, fe := range files {
			if fe.Type()&os.ModeSymlink != 0 || !fe.Type().IsRegular() {
				t.Fatalf("unexpected non-regular file inside users/%s/: %s", se.Name(), fe.Name())
			}
			rel := filepath.Join(se.Name(), fe.Name())
			if filepath.Ext(fe.Name()) == ".tmp" {
				t.Fatalf("stale temp file left on disk: users/%s", rel)
			}
			if _, ok := expected[rel]; !ok {
				t.Fatalf("orphaned user generation file on disk: users/%s", rel)
			}
			actual[rel] = struct{}{}
		}
	}
	for rel := range expected {
		if _, ok := actual[rel]; !ok {
			t.Fatalf("referenced user generation file missing on disk: users/%s", rel)
		}
	}
	return len(expected), len(actual)
}

func assertNoUserTempFiles(t *testing.T, dir string) {
	t.Helper()
	for _, rel := range listAllUserGenFiles(t, dir) {
		if filepath.Ext(rel) == ".tmp" {
			t.Fatalf("stale temp file found after Open: users/%s", rel)
		}
	}
}

func collectActiveImportUsersGroundTruth(t *testing.T, s *Store) []uint32 {
	t.Helper()
	s.libsMu.RLock()
	nUsers := len(s.libs) - 1
	s.libsMu.RUnlock()

	var want []uint32
	for uid := uint32(1); uid <= uint32(nUsers); uid++ {
		active := false
		check(t, s.ViewLibrary(uid, func(v LibraryView) error {
			v.ImportJobs(func(job model.ImportJob) bool {
				if job.Status == model.ImportPending || job.Status == model.ImportRunning {
					active = true
					return false
				}
				return true
			})
			return nil
		}))
		if active {
			want = append(want, uid)
		}
	}
	return want
}

func isBenignChaosErr(err error) bool {
	return errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound)
}

// runTortureWorkload launches 64 concurrent goroutines hammering every library mutation,
// reads with nested GetWork/GetUser calls, ActiveImportUsers, VerifyInvariants,
// Compact, and hot Backup until stopCh is closed.
func runTortureWorkload(
	s *Store,
	backupRoot string,
	seed uint64,
	initialWorks, initialUsers uint32,
	verifyBackups bool,
	stopCh <-chan struct{},
	onBackup func(dir string),
	fail func(error),
) *sync.WaitGroup {
	var (
		workCount atomic.Uint32
		userCount atomic.Uint32
		wg        sync.WaitGroup
	)
	workCount.Store(initialWorks)
	userCount.Store(initialUsers)

	// 36 writer goroutines covering all mutation kinds across random users.
	const writerCount = 36
	for id := range writerCount {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed^uint64(wid+1), 0x9e3779b97f4a7c15+uint64(wid)))
			// Per-goroutine shelf/job tracking reduces pointless NotFound noise while
			// still exercising concurrent races across the same users.
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				maxU := userCount.Load()
				maxW := workCount.Load()
				if maxU == 0 || maxW == 0 {
					continue
				}
				uid := uint32(r.IntN(int(maxU))) + 1
				workID := uint32(r.IntN(int(maxW))) + 1

				// Occasionally create catalog/user entities to grow IDs under chaos.
				if wid%12 == 0 && n%25 == 0 {
					w, err := s.PutWork(model.Work{
						Key:   fmt.Sprintf("tw:%d:%d", wid, n),
						Title: fmt.Sprintf("Torture Work %d-%d", wid, n),
					})
					if err != nil && !isBenignChaosErr(err) {
						fail(fmt.Errorf("writer %d PutWork: %w", wid, err))
						return
					}
					if err == nil {
						for {
							cur := workCount.Load()
							if w.ID <= cur || workCount.CompareAndSwap(cur, w.ID) {
								break
							}
						}
						if n%50 == 0 {
							if _, err := s.PutEdition(model.Edition{
								WorkID:    w.ID,
								Title:     fmt.Sprintf("Ed %d-%d", wid, n),
								PageCount: uint32(100 + n%400),
							}); err != nil && !isBenignChaosErr(err) {
								fail(fmt.Errorf("writer %d PutEdition: %w", wid, err))
								return
							}
						}
					}
				}
				if wid == 1 && n%40 == 0 && userCount.Load() < 64 {
					u, err := s.CreateUser(model.User{
						Key:    fmt.Sprintf("tu:%d", n),
						Handle: fmt.Sprintf("tuser%d", n),
					})
					if err != nil && !isBenignChaosErr(err) {
						fail(fmt.Errorf("writer %d CreateUser: %w", wid, err))
						return
					}
					if err == nil {
						for {
							cur := userCount.Load()
							if u.ID <= cur || userCount.CompareAndSwap(cur, u.ID) {
								break
							}
						}
					}
				}

				switch (n + wid) % 8 {
				case 0, 1:
					// PutUserBook + PutUserBookText + optional ReadThrough + Reason + Progress + Note.
					var existing model.UserBook
					var hasExisting bool
					if err := s.ViewLibrary(uid, func(v LibraryView) error {
						existing, hasExisting = v.GetBook(workID)
						return nil
					}); err != nil {
						fail(fmt.Errorf("writer %d ViewLibrary(book): %w", wid, err))
						return
					}
					if !hasExisting {
						existing = model.UserBook{
							UserID: uid,
							WorkID: workID,
							Status: model.Status(1 + r.IntN(4)),
							Rating: model.Rating(1 + r.IntN(20)),
						}
					} else {
						existing.Rating = model.Rating(1 + r.IntN(20))
						existing.UpdatedAt = int64(n)
					}
					b, err := s.PutUserBook(uid, existing)
					if err != nil {
						if isBenignChaosErr(err) {
							continue
						}
						fail(fmt.Errorf("writer %d PutUserBook(u=%d,w=%d): %w", wid, uid, workID, err))
						return
					}
					if err := s.PutUserBookText(uid, model.UserBookText{
						UserBookID:         b.ID,
						ReviewText:         fmt.Sprintf("rev-%d-%d", wid, n),
						PrivateNotes:       fmt.Sprintf("note-%d", n%7),
						ContentWarningNote: "",
					}); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
						fail(fmt.Errorf("writer %d PutUserBookText: %w", wid, err))
						return
					}
					if n%2 == 0 {
						rt, err := s.PutReadThrough(uid, model.ReadThrough{
							UserID:     uid,
							UserBookID: b.ID,
							WorkID:     b.WorkID,
							Outcome:    model.OutcomeDNF,
							DNFPages:   uint32(10 + n%200),
						})
						if err != nil {
							if isBenignChaosErr(err) || errors.Is(err, ErrForbidden) {
								continue
							}
							fail(fmt.Errorf("writer %d PutReadThrough: %w", wid, err))
							return
						}
						if err := s.PutReadThroughReason(uid, rt.ID, fmt.Sprintf("dnf-%d", n%11)); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d PutReadThroughReason: %w", wid, err))
							return
						}
						pl, err := s.AppendProgress(uid, model.ProgressLog{
							ReadThroughID: rt.ID,
							LoggedAt:      int64(n),
							Unit:          model.UnitPercent,
							Value:         uint32(n % 101),
						})
						if err != nil {
							if isBenignChaosErr(err) || errors.Is(err, ErrForbidden) {
								continue
							}
							fail(fmt.Errorf("writer %d AppendProgress: %w", wid, err))
							return
						}
						if err := s.PutProgressNote(uid, pl.ID, fmt.Sprintf("prog-%d", n%13)); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d PutProgressNote: %w", wid, err))
							return
						}
					}

				case 2:
					// PutUserShelf.
					slot := uint8(r.IntN(8))
					if err := s.PutUserShelf(uid, model.UserShelf{
						Slot: slot,
						Name: fmt.Sprintf("shelf-%d-%d", wid, n%5),
					}); err != nil && !isBenignChaosErr(err) {
						fail(fmt.Errorf("writer %d PutUserShelf: %w", wid, err))
						return
					}

				case 3:
					// DeleteUserShelf.
					slot := uint8(r.IntN(8))
					if err := s.DeleteUserShelf(uid, slot); err != nil && !isBenignChaosErr(err) {
						fail(fmt.Errorf("writer %d DeleteUserShelf: %w", wid, err))
						return
					}

				case 4:
					// PutSmartShelf (and occasionally delete an existing one).
					sh, err := s.PutSmartShelf(uid, model.SmartShelf{
						Name:      fmt.Sprintf("smart-%d-%d", wid, n%17),
						ShelfSlot: -1,
					})
					if err != nil {
						if isBenignChaosErr(err) {
							continue
						}
						fail(fmt.Errorf("writer %d PutSmartShelf: %w", wid, err))
						return
					}
					if n%3 == 0 {
						if err := s.DeleteSmartShelf(uid, sh.ID); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d DeleteSmartShelf: %w", wid, err))
							return
						}
					}

				case 5:
					// DeleteSmartShelf of any existing shelf found via ViewLibrary.
					var targetID uint32
					if err := s.ViewLibrary(uid, func(v LibraryView) error {
						list := v.SmartShelves()
						if len(list) > 0 {
							targetID = list[r.IntN(len(list))].ID
						}
						return nil
					}); err != nil {
						fail(fmt.Errorf("writer %d ViewLibrary(smart): %w", wid, err))
						return
					}
					if targetID != 0 {
						if err := s.DeleteSmartShelf(uid, targetID); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d DeleteSmartShelf(existing): %w", wid, err))
							return
						}
					}

				case 6:
					// PutImportJob toggling pending -> running -> completed, plus PutImportRow.
					job, err := s.PutImportJob(uid, model.ImportJob{
						UserID:    uid,
						Source:    model.ImportGoodreadsCSV,
						Status:    model.ImportPending,
						TotalRows: 2,
						CreatedAt: int64(n),
					})
					if err != nil {
						if isBenignChaosErr(err) {
							continue
						}
						fail(fmt.Errorf("writer %d PutImportJob(pending): %w", wid, err))
						return
					}
					if err := s.PutImportRow(uid, model.ImportRow{
						JobID:          job.ID,
						RowIndex:       0,
						UserID:         uid,
						Status:         model.ImportRowMatched,
						RawTitle:       fmt.Sprintf("raw-%d", n),
						ResolvedWorkID: workID,
					}); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
						fail(fmt.Errorf("writer %d PutImportRow: %w", wid, err))
						return
					}
					job.Status = model.ImportRunning
					if err := func() error {
						var err error
						job, err = s.PutImportJob(uid, job)
						return err
					}(); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
						fail(fmt.Errorf("writer %d PutImportJob(running): %w", wid, err))
						return
					}
					// Leave some jobs active until later toggles so ActiveImportUsers stays non-empty.
					if n%3 != 0 {
						job.Status = model.ImportCompleted
						job.MatchedRows = 1
						job.CompletedAt = int64(n + 1)
						if _, err := s.PutImportJob(uid, job); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d PutImportJob(done): %w", wid, err))
							return
						}
					}

				case 7:
					// Update an existing job's status (toggling pending/running/done) or add row.
					var job model.ImportJob
					var found bool
					if err := s.ViewLibrary(uid, func(v LibraryView) error {
						v.ImportJobs(func(j model.ImportJob) bool {
							job = j
							found = true
							return r.IntN(3) == 0
						})
						return nil
					}); err != nil {
						fail(fmt.Errorf("writer %d ViewLibrary(jobs): %w", wid, err))
						return
					}
					if found {
						switch n % 3 {
						case 0:
							job.Status = model.ImportPending
							job.CompletedAt = 0
						case 1:
							job.Status = model.ImportRunning
							job.CompletedAt = 0
						case 2:
							job.Status = model.ImportCompleted
							job.CompletedAt = int64(n)
						}
						if _, err := s.PutImportJob(uid, job); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d PutImportJob(toggle): %w", wid, err))
							return
						}
						if err := s.PutImportRow(uid, model.ImportRow{
							JobID:     job.ID,
							RowIndex:  1,
							UserID:    uid,
							Status:    model.ImportRowPending,
							RawTitle:  fmt.Sprintf("toggle-%d", n),
							RawAuthor: "Author",
						}); err != nil && !isBenignChaosErr(err) && !errors.Is(err, ErrForbidden) {
							fail(fmt.Errorf("writer %d PutImportRow(toggle): %w", wid, err))
							return
						}
					}
				}
			}
		}(id)
	}

	// 16 reader goroutines hammering ViewLibrary across all sub-views AND calling GetWork/GetUser inside.
	const readerCount = 16
	for id := range readerCount {
		wg.Add(1)
		go func(rid int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed^uint64(100+rid), 0xbf58476d1ce4e5b9))
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				maxU := userCount.Load()
				maxW := workCount.Load()
				if maxU == 0 || maxW == 0 {
					continue
				}
				uid := uint32(r.IntN(int(maxU))) + 1
				wid := uint32(r.IntN(int(maxW))) + 1
				if err := s.ViewLibrary(uid, func(v LibraryView) error {
					var firstBookID, firstReadID, firstJobID uint32
					v.Books(func(b model.UserBook) bool {
						if firstBookID == 0 {
							firstBookID = b.ID
						}
						return true
					})
					if firstBookID != 0 {
						_, _ = v.BookText(firstBookID)
						v.ReadThroughs(firstBookID, func(rt model.ReadThrough) bool {
							if firstReadID == 0 {
								firstReadID = rt.ID
							}
							_, _ = v.DNFReason(rt.ID)
							return true
						})
					}
					if firstReadID != 0 {
						v.ProgressLogs(firstReadID, func(pl model.ProgressLog) bool {
							_, _ = v.ProgressNote(pl.ID)
							return true
						})
					}
					_ = v.Shelves()
					_ = v.SmartShelves()
					v.ImportJobs(func(j model.ImportJob) bool {
						if firstJobID == 0 {
							firstJobID = j.ID
						}
						return true
					})
					if firstJobID != 0 {
						v.ImportRows(firstJobID, func(model.ImportRow) bool { return true })
					}
					// Stress lock hierarchy: catalogMu.RLock and accountsMu.RLock inside ViewLibrary.
					_, _ = s.GetWork(wid)
					_, _ = s.GetUser(uid)
					return nil
				}); err != nil {
					fail(fmt.Errorf("reader %d ViewLibrary(u=%d): %w", rid, uid, err))
					return
				}
			}
		}(id)
	}

	// 4 ActiveImportUsers() poller goroutines.
	const pollerCount = 4
	for id := range pollerCount {
		wg.Add(1)
		go func(pid int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				ids := s.ActiveImportUsers()
				if !slices.IsSorted(ids) {
					fail(fmt.Errorf("poller %d: ActiveImportUsers not sorted: %v", pid, ids))
					return
				}
				for i := 1; i < len(ids); i++ {
					if ids[i] == ids[i-1] {
						fail(fmt.Errorf("poller %d: ActiveImportUsers has duplicate %d: %v", pid, ids[i], ids))
						return
					}
				}
				maxU := userCount.Load()
				for _, uid := range ids {
					if uid == 0 || uid > maxU {
						// Re-read once in case CreateUser just committed before atomic store.
						s.libsMu.RLock()
						nLibs := uint32(len(s.libs) - 1)
						s.libsMu.RUnlock()
						if uid == 0 || uid > nLibs {
							fail(fmt.Errorf("poller %d: ActiveImportUsers out of range uid=%d (max=%d)", pid, uid, nLibs))
							return
						}
					}
				}
				runtime.Gosched()
			}
		}(id)
	}

	// 3 VerifyInvariants() verifier goroutines.
	const verifierCount = 3
	for id := range verifierCount {
		wg.Add(1)
		go func(vid int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				if err := s.VerifyInvariants(); err != nil {
					fail(fmt.Errorf("verifier %d VerifyInvariants: %w", vid, err))
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		}(id)
	}

	// 3 Compact() goroutines.
	const compactorCount = 3
	for id := range compactorCount {
		wg.Add(1)
		go func(cid int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				if err := s.Compact(); err != nil {
					fail(fmt.Errorf("compactor %d Compact: %w", cid, err))
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}(id)
	}

	// 2 Backup() goroutines writing hot backups to fresh temp subdirs.
	const backupCount = 2
	for id := range backupCount {
		wg.Add(1)
		go func(bid int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				dst := filepath.Join(backupRoot, fmt.Sprintf("b-%d-%d", bid, n))
				if err := s.Backup(dst); err != nil {
					fail(fmt.Errorf("backup %d iter %d: %w", bid, n, err))
					return
				}
				if onBackup != nil {
					onBackup(dst)
				}
				if verifyBackups && (n < 2 || n%3 == 0) {
					sLSN, err := VerifyBackupStructural(dst)
					if err != nil {
						fail(fmt.Errorf("backup %d iter %d structural verify: %w", bid, n, err))
						return
					}
					vLSN, err := VerifyBackup(dst)
					if err != nil {
						fail(fmt.Errorf("backup %d iter %d full verify: %w", bid, n, err))
						return
					}
					if sLSN != vLSN {
						fail(fmt.Errorf("backup %d iter %d LSN mismatch: structural=%d full=%d", bid, n, sLSN, vLSN))
						return
					}
				}
				time.Sleep(35 * time.Millisecond)
			}
		}(id)
	}

	return &wg
}

func seedTortureStore(t *testing.T, s *Store, numWorks, numUsers uint32) {
	t.Helper()
	for i := uint32(1); i <= numWorks; i++ {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("seed-w:%d", i),
			Title: fmt.Sprintf("Seed Work %d", i),
		})).must(t)
	}
	for i := uint32(1); i <= numUsers; i++ {
		u := capture(s.CreateUser(model.User{
			Key:    fmt.Sprintf("seed-u:%d", i),
			Handle: fmt.Sprintf("seeder%d", i),
		})).must(t)
		wid := (i-1)%numWorks + 1
		b := capture(s.PutUserBook(u.ID, model.UserBook{
			WorkID: wid,
			Status: model.StatusReading,
		})).must(t)
		rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{
			UserBookID: b.ID,
			WorkID:     wid,
		})).must(t)
		capture(s.AppendProgress(u.ID, model.ProgressLog{
			ReadThroughID: rt.ID,
			Unit:          model.UnitPercent,
			Value:         10,
		})).must(t)
	}
	check(t, s.Compact())
}

// TestTortureV2Chaos64Goroutines sweeps MaxResidentUsers 1..4 with 64 concurrent
// goroutines hammering all mutation kinds, reads, ActiveImportUsers, VerifyInvariants,
// Compact, and hot Backup under extreme eviction thrashing.
func TestTortureV2Chaos64Goroutines(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 64-goroutine torture chaos suite in -short mode")
	}

	for _, maxRes := range []int{1, 2, 3, 4} {
		t.Run(fmt.Sprintf("MaxRes=%d", maxRes), func(t *testing.T) {
			baselineGoroutines := runtime.NumGoroutine()
			dir := t.TempDir()
			backupRoot := t.TempDir()
			opts := Options{
				DisableSync:          true,
				MaxResidentUsers:     maxRes,
				UserIdleTTL:          15 * time.Millisecond,
				EvictInterval:        5 * time.Millisecond,
				MaxConcurrentFlushes: 2,
			}
			s := capture(Open(dir, opts)).must(t)
			const (
				seedWorks = 16
				seedUsers = 28
			)
			seedTortureStore(t, s, seedWorks, seedUsers)

			var (
				stopCh   = make(chan struct{})
				stopOnce sync.Once
				errCh    = make(chan error, 64)
				bCount   atomic.Int64
			)
			stop := func() { stopOnce.Do(func() { close(stopCh) }) }
			fail := func(err error) {
				select {
				case errCh <- err:
				default:
				}
				stop()
			}

			seedLSN := s.LSN()
			wg := runTortureWorkload(
				s,
				backupRoot,
				0x746f7274757265^uint64(maxRes),
				seedWorks,
				seedUsers,
				true,
				stopCh,
				func(string) { bCount.Add(1) },
				fail,
			)

			time.Sleep(450 * time.Millisecond)
			stop()
			wg.Wait()

			select {
			case err := <-errCh:
				_ = s.Close()
				t.Fatalf("torture failed (MaxRes=%d): %v", maxRes, err)
			default:
			}

			bgErrs, bgErr := s.BackgroundError()
			equal(t, bgErrs, uint64(0))
			equal(t, bgErr, nil)

			// Final Compact triggers generation GC and promotes all active gens.
			check(t, s.Compact())

			s.genMu.Lock()
			pins := len(s.genPins)
			s.genMu.Unlock()
			equal(t, pins, 0)

			// Allow quiescence / eviction sweep to enforce residency cap.
			resCount := waitForResidentAtMost(t, s, maxRes, 500*time.Millisecond)
			if resCount > maxRes {
				t.Fatalf("resident count after quiescence = %d, want <= %d", resCount, maxRes)
			}

			check(t, s.VerifyInvariants())
			wantActive := collectActiveImportUsersGroundTruth(t, s)
			gotActive := s.ActiveImportUsers()
			equal(t, gotActive, wantActive)
			lsn := s.LSN()
			if lsn <= seedLSN {
				t.Fatalf("torture chaos made no LSN progress: got %d, seedLSN=%d", lsn, seedLSN)
			}
			if bCount.Load() == 0 {
				t.Fatalf("torture chaos completed 0 hot backups")
			}

			check(t, s.Close())
			waitForGoroutinesAtMost(t, baselineGoroutines, 2*time.Second)

			refCount, diskCount := verifyExactRetentionOnDisk(t, dir)
			equal(t, diskCount, refCount)
			equal(t, capture(VerifyBackupStructural(dir)).must(t), lsn)
			equal(t, capture(VerifyBackup(dir)).must(t), lsn)
			rep := capture(InspectDir(dir)).must(t)
			equal(t, rep.SnapshotValid, true)
			equal(t, rep.WALCorruptOffset, int64(-1))

			// Clean reopen + VerifyInvariants + ActiveImportUsers match.
			reopened := capture(Open(dir, opts)).must(t)
			check(t, reopened.VerifyInvariants())
			equal(t, reopened.LSN(), lsn)
			equal(t, reopened.ActiveImportUsers(), wantActive)
			check(t, reopened.Close())
			waitForGoroutinesAtMost(t, baselineGoroutines, 2*time.Second)

			t.Logf("MaxRes=%d OK: lsn=%d backups=%d gens_on_disk=%d resident_after_quiesce=%d active_imports=%d goroutines=%d->%d",
				maxRes, lsn, bCount.Load(), diskCount, resCount, len(wantActive), baselineGoroutines, runtime.NumGoroutine())
		})
	}
}

func TestTortureV2RepeatedSIGKILLWavesHelper(t *testing.T) {
	if os.Getenv(tortureHelperEnv) != "1" {
		return
	}
	dir := os.Getenv(tortureDirEnv)
	var maxRes int
	var disableSyncInt int
	var seed uint64
	_, _ = fmt.Sscanf(os.Getenv(tortureMaxResEnv), "%d", &maxRes)
	_, _ = fmt.Sscanf(os.Getenv(tortureDisableSyncEnv), "%d", &disableSyncInt)
	_, _ = fmt.Sscanf(os.Getenv(tortureSeedEnv), "%d", &seed)
	if maxRes <= 0 {
		maxRes = 2
	}
	disableSync := disableSyncInt != 0

	s := capture(Open(dir, Options{
		DisableSync:          disableSync,
		MaxResidentUsers:     maxRes,
		UserIdleTTL:          15 * time.Millisecond,
		EvictInterval:        5 * time.Millisecond,
		MaxConcurrentFlushes: 2,
	})).must(t)

	s.catalogMu.RLock()
	numWorks := uint32(len(s.works) - 1)
	s.catalogMu.RUnlock()
	s.libsMu.RLock()
	numUsers := uint32(len(s.libs) - 1)
	s.libsMu.RUnlock()
	if numWorks == 0 || numUsers == 0 {
		seedTortureStore(t, s, 12, 20)
		numWorks, numUsers = 12, 20
	}

	backupRoot := filepath.Join(filepath.Dir(dir), fmt.Sprintf("child-backups-%x", seed))
	_ = os.RemoveAll(backupRoot)
	_ = os.MkdirAll(backupRoot, 0o700)

	stopCh := make(chan struct{})
	errCh := make(chan error, 64)
	_ = runTortureWorkload(
		s,
		backupRoot,
		seed,
		numWorks,
		numUsers,
		false,
		stopCh,
		nil,
		func(err error) {
			select {
			case errCh <- err:
			default:
			}
		},
	)

	// Wait briefly until all 64 goroutines are actively hammering before signaling ready.
	time.Sleep(25 * time.Millisecond)
	check(t, json.NewEncoder(os.Stdout).Encode(map[string]string{"state": "ready"}))

	// Run until killed by SIGKILL (or fail if any goroutine hits an unexpected error).
	err := <-errCh
	close(stopCh)
	t.Fatalf("child torture workload failed before SIGKILL: %v", err)
}

// TestTortureV2RepeatedSIGKILLWaves runs repeated SIGKILL crash/reopen/verify waves
// against a 64-goroutine torture child operating under MaxResidentUsers 1..4.
func TestTortureV2RepeatedSIGKILLWaves(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping repeated SIGKILL torture waves in -short mode")
	}
	exe := capture(os.Executable()).must(t)
	parentTemp := t.TempDir()
	dir := filepath.Join(parentTemp, "store")
	r := rand.New(rand.NewPCG(0x5349474b494c4c32, 0x20261226))

	// Seed initial v2 store.
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	seedTortureStore(t, s, 12, 24)
	check(t, s.Close())

	type waveSpec struct {
		maxRes      int
		disableSync bool
	}
	waves := []waveSpec{
		{maxRes: 1, disableSync: true},
		{maxRes: 2, disableSync: false},
		{maxRes: 3, disableSync: true},
		{maxRes: 4, disableSync: false},
	}

	var prevSyncedLSN uint64
	for i, w := range waves {
		waveNum := i + 1
		waveSeed := uint64(0xfeedface + waveNum)
		delay := time.Duration(80+r.IntN(120)) * time.Millisecond
		runTortureSIGKILLWave(t, exe, dir, w.maxRes, w.disableSync, waveSeed, delay)

		// 1. InspectDir must never panic.
		rep := capture(InspectDir(dir)).must(t)
		equal(t, rep.SnapshotValid, true)

		// 2. Reopen recovers WAL + v2 manifest, cleans stale .tmp and orphaned runtime gens.
		recovered := capture(Open(dir, Options{DisableSync: w.disableSync})).must(t)
		assertNoUserTempFiles(t, dir)
		check(t, recovered.VerifyInvariants())

		// 3. ActiveImportUsers must match exact ground truth across all users.
		wantActive := collectActiveImportUsersGroundTruth(t, recovered)
		gotActive := recovered.ActiveImportUsers()
		equal(t, gotActive, wantActive)
		lsn := recovered.LSN()
		if lsn < prevSyncedLSN {
			t.Fatalf("SIGKILL wave %d regressed LSN: got %d < prevSyncedLSN %d", waveNum, lsn, prevSyncedLSN)
		}
		if !w.disableSync {
			prevSyncedLSN = lsn
		}
		bgErrs, bgErr := recovered.BackgroundError()
		equal(t, bgErrs, uint64(0))
		equal(t, bgErr, nil)
		check(t, recovered.Close())

		// 4. Every child backup directory from the SIGKILLed wave must either be
		// 100% valid or fail closed with ErrCorrupt.
		childBackupRoot := filepath.Join(parentTemp, fmt.Sprintf("child-backups-%x", waveSeed))
		if entries, err := os.ReadDir(childBackupRoot); err == nil {
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				bdir := filepath.Join(childBackupRoot, ent.Name())
				sLSN, sErr := VerifyBackupStructural(bdir)
				vLSN, vErr := VerifyBackup(bdir)
				if sErr == nil && vErr == nil {
					equal(t, sLSN, vLSN)
				} else {
					if sErr == nil || !errors.Is(sErr, ErrCorrupt) {
						t.Fatalf("SIGKILL child backup %s VerifyBackupStructural = (%d, %v), want ErrCorrupt", bdir, sLSN, sErr)
					}
					if vErr == nil || !errors.Is(vErr, ErrCorrupt) {
						t.Fatalf("SIGKILL child backup %s VerifyBackup = (%d, %v), want ErrCorrupt", bdir, vLSN, vErr)
					}
				}
			}
		}

		t.Logf("SIGKILL wave %d (MaxRes=%d DisableSync=%t delay=%v): recovered lsn=%d active_imports=%d snap_valid=%t wal_corrupt_off=%d",
			waveNum, w.maxRes, w.disableSync, delay, lsn, len(wantActive), rep.SnapshotValid, rep.WALCorruptOffset)
	}

	// Final Compact + Close -> 0 orphans, 0 .tmp, VerifyBackupStructural + VerifyBackup pass.
	final := capture(Open(dir, Options{DisableSync: false})).must(t)
	check(t, final.Compact())
	finalLSN := final.LSN()
	check(t, final.VerifyInvariants())
	wantFinalActive := collectActiveImportUsersGroundTruth(t, final)
	equal(t, final.ActiveImportUsers(), wantFinalActive)
	check(t, final.Close())

	refCount, diskCount := verifyExactRetentionOnDisk(t, dir)
	equal(t, diskCount, refCount)
	equal(t, capture(VerifyBackupStructural(dir)).must(t), finalLSN)
	equal(t, capture(VerifyBackup(dir)).must(t), finalLSN)
}

func runTortureSIGKILLWave(t *testing.T, exe, dir string, maxRes int, disableSync bool, seed uint64, delay time.Duration) {
	t.Helper()
	cmd := exec.Command(exe, "-test.run=^TestTortureV2RepeatedSIGKILLWavesHelper$")
	ds := "0"
	if disableSync {
		ds = "1"
	}
	cmd.Env = append(os.Environ(),
		tortureHelperEnv+"=1",
		tortureDirEnv+"="+dir,
		fmt.Sprintf("%s=%d", tortureMaxResEnv, maxRes),
		tortureDisableSyncEnv+"="+ds,
		fmt.Sprintf("%s=%d", tortureSeedEnv, seed),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout := capture(cmd.StdoutPipe()).must(t)
	check(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	ready := make(chan struct{})
	var readyOnce sync.Once
	var helperOut bytes.Buffer
	var helperOutMu sync.Mutex
	drained := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Bytes()
			var msg map[string]string
			if err := json.Unmarshal(line, &msg); err != nil {
				helperOutMu.Lock()
				helperOut.Write(line)
				helperOut.WriteByte('\n')
				helperOutMu.Unlock()
				continue
			}
			if msg["state"] == "ready" {
				readyOnce.Do(func() { close(ready) })
			}
		}
		drained <- scanner.Err()
	}()
	helperLog := func() string {
		helperOutMu.Lock()
		defer helperOutMu.Unlock()
		return helperOut.String() + stderr.String()
	}

	select {
	case <-ready:
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("SIGKILL torture helper exited before ready: %v\n%s", err, helperLog())
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for SIGKILL torture helper readiness\n%s", helperLog())
	}

	select {
	case <-time.After(delay):
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("SIGKILL torture helper exited early: %v\n%s", err, helperLog())
	}

	check(t, syscall.Kill(cmd.Process.Pid, syscall.SIGKILL))
	check(t, <-drained)
	err := cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("helper did not exit via SIGKILL: %v\n%s", err, helperLog())
	}
}
