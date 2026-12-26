package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
)

const (
	scale25kUsers  = 25_000
	scale25kWorks  = 128
	scale25kMaxRes = 256
)

func isRaceBuild() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

// seed25kUsersStore populates a canonical PZS1 v2 store with 25,000 users using
// the production writeUserGenFileDesc and writeSnapshotV2 encoders in parallel
// (without 50,000 serialized APFS fsyncs during test fixture setup).
func seed25kUsersStore(tb testing.TB, dir string) time.Duration {
	tb.Helper()
	start := time.Now()
	s := capture(Open(dir, Options{DisableSync: true})).must(tb)
	for i := range scale25kWorks {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("w:%d", i),
			Title: fmt.Sprintf("Scale25k Work %d", i),
		})).must(tb)
	}
	for i := range scale25kUsers {
		capture(s.CreateUser(model.User{
			Key:    fmt.Sprintf("u:%d", i),
			Handle: fmt.Sprintf("r%d", i),
		})).must(tb)
	}

	// Pre-create all 256 shard directories once before parallel PZU1 generation writes.
	for shard := range 256 {
		check(tb, os.MkdirAll(filepath.Join(dir, "users", fmt.Sprintf("%d", shard)), 0o700))
	}

	const numReadLogUsers = (scale25kUsers + 19) / 20
	snapLSN := s.LSN() + uint64(scale25kUsers) + uint64(2*numReadLogUsers)
	manifest := make([]userGenDesc, scale25kUsers)

	workers := min(16, max(4, runtime.NumCPU()))
	var nextIdx atomic.Int32
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(nextIdx.Add(1) - 1)
				if i >= scale25kUsers {
					return
				}
				uid := uint32(i + 1)
				wid := uint32(i%scale25kWorks + 1)
				lib := newUserLibrary()
				book := model.UserBook{
					ID:     uid,
					UserID: uid,
					WorkID: wid,
					Status: model.StatusTBR,
				}
				lib.books = append(lib.books, book)
				lib.byWork[wid] = 1
				lib.bookReads.addParent()
				if i%20 == 0 {
					rlID := uint32(i/20 + 1)
					rt := model.ReadThrough{
						ID:         rlID,
						UserBookID: uid,
						UserID:     uid,
						WorkID:     wid,
					}
					lib.reads = append(lib.reads, rt)
					lib.bookReads.append(1, 1)
					lib.readLogs.addParent()
					pl := model.ProgressLog{
						ID:            rlID,
						ReadThroughID: rlID,
						Unit:          model.UnitPercent,
						Value:         uint32(i % 101),
					}
					lib.logs = append(lib.logs, pl)
					lib.readLogs.append(1, 1)
				}
				desc, err := writeUserGenFileDesc(dir, uid, uint64(uid), snapLSN, lib, true)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				manifest[i] = desc
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errCh:
		tb.Fatalf("seed25kUsersStore writeUserGenFileDesc: %v", err)
	default:
	}

	s.setMaxBookID(scale25kUsers)
	s.setMaxReadID(uint32(numReadLogUsers))
	s.setMaxLogID(uint32(numReadLogUsers))
	s.advanceLastGen(scale25kUsers)
	s.lsn.Store(snapLSN)

	snapPath := filepath.Join(dir, "snapshot.bin")
	f := capture(os.OpenFile(snapPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)).must(tb)
	check(tb, s.writeSnapshotV2(f, time.Now().Unix(), manifest))
	check(tb, f.Close())
	check(tb, s.Close())
	check(tb, os.Truncate(filepath.Join(dir, "wal.log"), 0))
	return time.Since(start)
}

func maxGCPause(ms *runtime.MemStats) time.Duration {
	var worst uint64
	for _, p := range ms.PauseNs {
		if p > worst {
			worst = p
		}
	}
	return time.Duration(worst)
}

func TestScale25kUsersUnderTightResidencyAndGC(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 25k-user scale & GC proof in -short mode")
	}
	race := isRaceBuild()
	dir := t.TempDir()
	seedDur := seed25kUsersStore(t, dir)

	runtime.GC()
	var before, afterOpen, afterChurn runtime.MemStats
	runtime.ReadMemStats(&before)

	opts := Options{
		DisableSync:      true,
		MaxResidentUsers: scale25kMaxRes,
		UserIdleTTL:      5 * time.Second,
		EvictInterval:    25 * time.Millisecond,
	}
	openStart := time.Now()
	s := capture(Open(dir, opts)).must(t)
	openDur := time.Since(openStart)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()

	runtime.GC()
	runtime.ReadMemStats(&afterOpen)

	// Cold open MUST leave 0 resident users.
	equal(t, s.residentUsersCount(), 0)
	openHeapMiB := float64(afterOpen.HeapAlloc) / (1 << 20)
	var openDeltaAlloc int64
	if afterOpen.HeapAlloc >= before.HeapAlloc {
		openDeltaAlloc = int64(afterOpen.HeapAlloc - before.HeapAlloc)
	}
	openDeltaMiB := float64(openDeltaAlloc) / (1 << 20)
	var openDeltaObjs int64
	if afterOpen.HeapObjects >= before.HeapObjects {
		openDeltaObjs = int64(afterOpen.HeapObjects - before.HeapObjects)
	}
	objsPerUser := float64(afterOpen.HeapObjects) / float64(scale25kUsers)

	// Generous ceiling to avoid flakes while still catching real eager-load blowups.
	// Under -race, runtime tracking multiplies live heap substantially.
	maxOpenDeltaMiB := 48.0
	if race {
		maxOpenDeltaMiB = 192.0
	}
	if openDeltaMiB > maxOpenDeltaMiB {
		t.Fatalf("25k cold open heap delta %.2f MiB exceeds ceiling %.2f MiB (race=%t)", openDeltaMiB, maxOpenDeltaMiB, race)
	}

	// Verify 0 allocs/op on hot ViewLibrary.
	const hotUID = uint32(12500)
	const hotWorkID = uint32((hotUID-1)%scale25kWorks + 1)
	check(t, s.ViewLibrary(hotUID, func(v LibraryView) error {
		b, ok := v.GetBook(hotWorkID)
		equal(t, ok, true)
		equal(t, b.WorkID, hotWorkID)
		return nil
	}))
	hotAllocs := testing.AllocsPerRun(200, func() {
		if err := s.ViewLibrary(hotUID, func(v LibraryView) error {
			_, ok := v.GetBook(hotWorkID)
			if !ok {
				return ErrNotFound
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	if hotAllocs != 0 {
		t.Fatalf("hot ViewLibrary allocs = %.1f, want 0", hotAllocs)
	}

	// Verify 0 allocs/op on empty ActiveImportUsers.
	emptyActiveAllocs := testing.AllocsPerRun(200, func() {
		if ids := s.ActiveImportUsers(); len(ids) != 0 {
			t.Fatalf("expected 0 active import users, got %v", ids)
		}
	})
	if emptyActiveAllocs != 0 {
		t.Fatalf("empty ActiveImportUsers allocs = %.1f, want 0", emptyActiveAllocs)
	}

	// Sustained GC & eviction pressure across all 25,000 users under MaxResidentUsers=256 (~1%).
	const (
		workers      = 8
		opsPerWorker = 400 // 3,200 total cold/warm ops (~12.5x residency cap)
	)
	var (
		wg            sync.WaitGroup
		errCh         = make(chan error, workers)
		maxResSeen    atomic.Int64
		writesDone    atomic.Int64
		activeJobMu   sync.Mutex
		activeJobList = make(map[uint32]struct{})
	)
	churnStart := time.Now()
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(0x25000+uint64(id), 0xfeedbeef))
			for i := range opsPerWorker {
				uid := uint32(r.IntN(scale25kUsers)) + 1
				wid := uint32((uid-1)%scale25kWorks + 1)
				if err := s.ViewLibrary(uid, func(v LibraryView) error {
					b, ok := v.GetBook(wid)
					if !ok || b.WorkID != wid {
						return fmt.Errorf("uid=%d missing expected work %d (ok=%t)", uid, wid, ok)
					}
					return nil
				}); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if i%16 == 0 {
					var b model.UserBook
					var ok bool
					if err := s.ViewLibrary(uid, func(v LibraryView) error {
						b, ok = v.GetBook(wid)
						return nil
					}); err != nil {
						select {
						case errCh <- err:
						default:
						}
						return
					}
					if ok {
						b.Rating = model.Rating(1 + i%20)
						if _, err := s.PutUserBook(uid, b); err != nil {
							select {
							case errCh <- err:
							default:
							}
							return
						}
						writesDone.Add(1)
					}
				}
				if i%80 == 0 && id < 2 {
					// Use disjoint user IDs per worker so ground truth has zero overlap.
					jobUID := uint32(1000 + id*1000 + i)
					job, err := s.PutImportJob(jobUID, model.ImportJob{
						UserID: jobUID,
						Source: model.ImportGoodreadsCSV,
						Status: model.ImportPending,
					})
					if err != nil {
						select {
						case errCh <- err:
						default:
						}
						return
					}
					activeJobMu.Lock()
					activeJobList[jobUID] = struct{}{}
					activeJobMu.Unlock()
					// Complete half of them to verify removal too.
					if i%160 == 0 {
						job.Status = model.ImportCompleted
						if _, err := s.PutImportJob(jobUID, job); err != nil {
							select {
							case errCh <- err:
							default:
							}
							return
						}
						activeJobMu.Lock()
						delete(activeJobList, jobUID)
						activeJobMu.Unlock()
					}
				}
				curRes := int64(s.residentUsersCount())
				for {
					prev := maxResSeen.Load()
					if curRes <= prev || maxResSeen.CompareAndSwap(prev, curRes) {
						break
					}
				}
			}
		}(w)
	}
	wg.Wait()
	churnDur := time.Since(churnStart)
	select {
	case err := <-errCh:
		t.Fatalf("25k churn error: %v", err)
	default:
	}

	// Verify ActiveImportUsers accuracy without hydrating cold users.
	gotActive := s.ActiveImportUsers()
	activeJobMu.Lock()
	equal(t, len(gotActive), len(activeJobList))
	for _, uid := range gotActive {
		if _, ok := activeJobList[uid]; !ok {
			activeJobMu.Unlock()
			t.Fatalf("unexpected active import user %d in %v", uid, gotActive)
		}
	}
	activeJobMu.Unlock()

	// Wait for evictor quiescence so resident count returns <= MaxResidentUsers.
	resAfterQuiesce := waitForResidentAtMost(t, s, scale25kMaxRes, 3*time.Second)
	if resAfterQuiesce > scale25kMaxRes {
		t.Fatalf("resident users after quiescence = %d, want <= %d", resAfterQuiesce, scale25kMaxRes)
	}

	runtime.GC()
	runtime.ReadMemStats(&afterChurn)
	churnHeapMiB := float64(afterChurn.HeapAlloc) / (1 << 20)
	maxChurnHeapMiB := 96.0
	if race {
		maxChurnHeapMiB = 256.0
	}
	if maxResSeen.Load() > int64(scale25kMaxRes*4) {
		t.Fatalf("max resident users during 25k churn = %d, want <= %d (cap=%d)", maxResSeen.Load(), scale25kMaxRes*4, scale25kMaxRes)
	}

	if churnHeapMiB > maxChurnHeapMiB {
		t.Fatalf("post-churn heap %.2f MiB exceeds ceiling %.2f MiB (race=%t)", churnHeapMiB, maxChurnHeapMiB, race)
	}

	bgErrs, bgErr := s.BackgroundError()
	equal(t, bgErrs, uint64(0))
	equal(t, bgErr, nil)

	s.genMu.Lock()
	pins := len(s.genPins)
	s.genMu.Unlock()
	equal(t, pins, 0)

	// Confirm ActiveImportUsers does not hydrate cold users on a fresh cold reopen.
	check(t, s.Compact())
	lsn := s.LSN()
	check(t, s.Close())
	s = nil

	equal(t, capture(VerifyBackupStructural(dir)).must(t), lsn)
	equal(t, capture(VerifyBackup(dir)).must(t), lsn)

	reopened := capture(Open(dir, opts)).must(t)
	equal(t, reopened.residentUsersCount(), 0)
	reopenActive := reopened.ActiveImportUsers()
	equal(t, len(reopenActive), len(gotActive))
	equal(t, reopened.residentUsersCount(), 0)
	check(t, reopened.Close())

	t.Logf("25k scale (race=%t): seed=%v cold_open=%v open_heap=%.2fMiB open_delta=%.2fMiB heap_objs=%d obj_delta=%d objs_per_user=%.2f next_gc=%.2fMiB num_gc_open=%d | churn=%v ops=%d writes=%d max_res_seen=%d res_after=%d active_imports=%d post_churn_heap=%.2fMiB post_churn_objs=%d num_gc=%d max_gc_pause=%v hot_view_allocs=%.1f empty_active_allocs=%.1f",
		race,
		seedDur,
		openDur,
		openHeapMiB,
		openDeltaMiB,
		afterOpen.HeapObjects,
		openDeltaObjs,
		objsPerUser,
		float64(afterOpen.NextGC)/(1<<20),
		afterOpen.NumGC,
		churnDur,
		workers*opsPerWorker,
		writesDone.Load(),
		maxResSeen.Load(),
		resAfterQuiesce,
		len(gotActive),
		churnHeapMiB,
		afterChurn.HeapObjects,
		afterChurn.NumGC,
		maxGCPause(&afterChurn),
		hotAllocs,
		emptyActiveAllocs,
	)
}

func BenchmarkScale25kUsersColdOpen(b *testing.B) {
	dir := b.TempDir()
	seed25kUsersStore(b, dir)
	opts := Options{DisableSync: true, MaxResidentUsers: scale25kMaxRes}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := Open(dir, opts)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScale25kUsersHotViewLibrary(b *testing.B) {
	dir := b.TempDir()
	seed25kUsersStore(b, dir)
	s, err := Open(dir, Options{DisableSync: true, MaxResidentUsers: scale25kMaxRes})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	const uid = uint32(12500)
	const wid = uint32((uid-1)%scale25kWorks + 1)
	if err := s.ViewLibrary(uid, func(v LibraryView) error {
		if _, ok := v.GetBook(wid); !ok {
			return ErrNotFound
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.ViewLibrary(uid, func(v LibraryView) error {
			if _, ok := v.GetBook(wid); !ok {
				return ErrNotFound
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScale25kUsersChurnMaxRes256(b *testing.B) {
	dir := b.TempDir()
	seed25kUsersStore(b, dir)
	s, err := Open(dir, Options{
		DisableSync:      true,
		MaxResidentUsers: scale25kMaxRes,
		UserIdleTTL:      5 * time.Second,
		EvictInterval:    25 * time.Millisecond,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Run 512 mixed cold/warm ops per benchmark iteration so -benchtime=1x exercises real eviction churn.
	const opsPerIter = 512
	r := rand.New(rand.NewPCG(0x25000b, 0xcafebabe))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for range opsPerIter {
			uid := uint32(r.IntN(scale25kUsers)) + 1
			wid := uint32((uid-1)%scale25kWorks + 1)
			if err := s.ViewLibrary(uid, func(v LibraryView) error {
				if _, ok := v.GetBook(wid); !ok {
					return ErrNotFound
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
	}
}
