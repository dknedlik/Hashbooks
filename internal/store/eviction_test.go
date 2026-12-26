package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func listAllUserGenFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	usersDir := filepath.Join(dir, "users")
	shards, err := os.ReadDir(usersDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	check(t, err)
	for _, se := range shards {
		if !se.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(usersDir, se.Name()))
		check(t, err)
		for _, fe := range files {
			out = append(out, filepath.Join(se.Name(), fe.Name()))
		}
	}
	slices.Sort(out)
	return out
}

func TestSnapshotV2RoundTripAndV1Upgrade(t *testing.T) {
	// 1. Copy golden v1 snapshot + WAL, verify v1 -> v2 upgrade on Compact().
	dir := t.TempDir()
	for _, name := range []string{"snapshot.bin", "wal.log"} {
		check(t, copySyncedFile(filepath.Join(goldenDir, name), filepath.Join(dir, name)))
	}
	check(t, os.WriteFile(filepath.Join(dir, "totp.key"), make([]byte, 32), 0600))
	metaBefore := capture(readSnapshotMeta(filepath.Join(dir, "snapshot.bin"), snapshotReadOpts{})).must(t)
	equal(t, metaBefore.version, uint32(snapVersionV1))

	s := capture(Open(dir, Options{})).must(t)
	// Add a second user with sequence-only smartShelfNext > 0 (created + deleted smart shelf)
	// and a third completely empty user (gen == 0, omitted from recUserGen).
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	u3 := capture(s.CreateUser(model.User{Key: "u3", Handle: "u3"})).must(t)
	sh := capture(s.PutSmartShelf(u2.ID, model.SmartShelf{Name: "Temp Smart", ShelfSlot: -1})).must(t)
	equal(t, sh.ID, uint32(1))
	check(t, s.DeleteSmartShelf(u2.ID, sh.ID))

	check(t, s.Compact())
	metaV2 := capture(readSnapshotMeta(filepath.Join(dir, "snapshot.bin"), snapshotReadOpts{})).must(t)
	equal(t, metaV2.version, uint32(snapVersionV2))
	// User 1 (golden data) and User 2 (smartShelfNext == 1) have PZU1 files; User 3 (empty) does not.
	equal(t, metaV2.userGenCnt, 2)
	u1Gen1 := s.currentGens[1].gen
	u2Gen1 := s.currentGens[u2.ID].gen
	if u1Gen1 == 0 || u2Gen1 == 0 {
		t.Fatalf("expected nonzero gens for u1 (%d) and u2 (%d)", u1Gen1, u2Gen1)
	}
	_, hasU3 := s.currentGens[u3.ID]
	equal(t, hasU3, false)
	check(t, s.Close())

	// 2. Reopen cold: verify smartShelfNext preserved for u2, u3 empty, u1 intact,
	// and subsequent Compact() reuses unchanged cold generations without hydrating them.
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.libs[1].state, stateCold)
	equal(t, s.libs[u2.ID].state, stateCold)
	equal(t, s.libs[u3.ID].state, stateCold)

	// Mutate only a work (no user library mutations) and compact again.
	capture(s.PutWork(model.Work{Title: "Extra Work"})).must(t)
	check(t, s.Compact())
	// Cold unchanged users MUST stay cold and reuse exact same generations!
	equal(t, s.libs[1].state, stateCold)
	equal(t, s.libs[u2.ID].state, stateCold)
	equal(t, s.currentGens[1].gen, u1Gen1)
	equal(t, s.currentGens[u2.ID].gen, u2Gen1)

	// Mutating u2's smart shelves allocates ID 2 (proving smartShelfNext == 1 survived PZU1 round-trip).
	sh2 := capture(s.PutSmartShelf(u2.ID, model.SmartShelf{Name: "Second Smart", ShelfSlot: -1})).must(t)
	equal(t, sh2.ID, uint32(2))
	check(t, s.Compact())
	u2Gen2 := s.currentGens[u2.ID].gen
	if u2Gen2 <= u2Gen1 {
		t.Fatalf("expected strictly monotonic gen for u2: got %d after %d", u2Gen2, u2Gen1)
	}
	// snapshot.prev.bin still references u2Gen1, so GC must retain BOTH u2Gen1 and u2Gen2!
	if _, err := os.Stat(userGenPath(dir, u2.ID, u2Gen1)); err != nil {
		t.Fatalf("expected prevGen %d retained for snapshot.prev.bin: %v", u2Gen1, err)
	}
	// One more mutation + Compact rotates prevGens to u2Gen2 -> GC deletes u2Gen1!
	check(t, s.DeleteSmartShelf(u2.ID, sh2.ID))
	check(t, s.Compact())
	if _, err := os.Stat(userGenPath(dir, u2.ID, u2Gen1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected obsolete gen %d deleted by GC, got err=%v", u2Gen1, err)
	}
	check(t, s.VerifyInvariants())
	equal(t, capture(VerifyBackupStructural(dir)).must(t), s.LSN())
	equal(t, capture(VerifyBackup(dir)).must(t), s.LSN())
}

func TestColdOpenAndTargetedWALHydration(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Dune"})).must(t)
	const nUsers = 10
	for i := range nUsers {
		u := capture(s.CreateUser(model.User{Key: fmt.Sprintf("u%d", i), Handle: fmt.Sprintf("user%d", i)})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())

	// Cold open after Compact(): every single user starts stateCold with lib == nil.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	equal(t, s.residentUsersCount(), 0)
	for uid := uint32(1); uid <= nUsers; uid++ {
		equal(t, s.libs[uid].state, stateCold)
		if s.libs[uid].lib != nil {
			t.Fatalf("user %d should have nil lib when cold", uid)
		}
	}

	// Mutate ONLY users 3 and 7, close WITHOUT compacting.
	check(t, s.PutUserShelf(3, model.UserShelf{Slot: 1, Name: "Favorites"}))
	check(t, s.PutUserShelf(7, model.UserShelf{Slot: 2, Name: "Sci-Fi"}))
	check(t, s.Close())

	// Reopen: ONLY WAL-touched users 3 and 7 should hydrate; all other 8 remain cold!
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.residentUsersCount(), 2)
	for uid := uint32(1); uid <= nUsers; uid++ {
		if uid == 3 || uid == 7 {
			equal(t, s.libs[uid].state, stateHot)
			if s.libs[uid].lib == nil {
				t.Fatalf("WAL-touched user %d should be hot", uid)
			}
		} else {
			equal(t, s.libs[uid].state, stateCold)
			if s.libs[uid].lib != nil {
				t.Fatalf("untouched user %d should remain cold (lib == nil)", uid)
			}
		}
	}
	check(t, s.VerifyInvariants())
}

func TestMissingAndCorruptUserGenReturnsErrCorrupt(t *testing.T) {
	setup := func(t *testing.T) (dir string, u1 uint32, gen uint64) {
		t.Helper()
		dir = t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		w := capture(s.PutWork(model.Work{Title: "Foundation"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusFinished})).must(t)
		check(t, s.Compact())
		gen = s.currentGens[u.ID].gen
		check(t, s.Close())
		return dir, u.ID, gen
	}

	t.Run("missing referenced PZU1", func(t *testing.T) {
		dir, uid, gen := setup(t)
		check(t, os.Remove(userGenPath(dir, uid, gen)))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		rep := capture(InspectDir(dir)).must(t)
		equal(t, rep.SnapshotExists, true)
		equal(t, rep.SnapshotValid, false)
		equal(t, rep.SnapshotMissingUserFiles, 1)

		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })
		expect(t, s.ViewLibrary(uid, func(LibraryView) error { return nil }), ErrCorrupt)
		expect(t, capture(s.PutUserBook(uid, model.UserBook{WorkID: 1})).err, ErrCorrupt)
		expect(t, s.VerifyInvariants(), ErrCorrupt)
	})

	t.Run("corrupted referenced PZU1 bytes", func(t *testing.T) {
		dir, uid, gen := setup(t)
		p := userGenPath(dir, uid, gen)
		data := capture(os.ReadFile(p)).must(t)
		data[len(data)-1] ^= 0xff
		check(t, os.WriteFile(p, data, 0600))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		rep := capture(InspectDir(dir)).must(t)
		equal(t, rep.SnapshotExists, true)
		equal(t, rep.SnapshotValid, false)
		equal(t, rep.SnapshotCorruptUserFiles, 1)

		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })
		expect(t, s.ViewLibrary(uid, func(LibraryView) error { return nil }), ErrCorrupt)
	})
}

func slotStateSnapshot(slot *userSlot) (state uint8, hasLib bool, dirty bool) {
	slot.stateMu.Lock()
	state = slot.state
	hasLib = slot.lib != nil
	dirty = slot.dirty
	slot.stateMu.Unlock()
	return state, hasLib, dirty
}

func copyDirRaw(t *testing.T, src, dst string) {
	t.Helper()
	check(t, filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "LOCK" {
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	}))
}

func TestSingleflightColdHydrationAndRetry(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Hyperion"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	// 1. Transient error propagation across 32 concurrent goroutines + concurrent retry
	// while previous-attempt waiters are still observing attempt 1's immutable error (M9).
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	var hydrateCalls atomic.Int32
	injectedErr := errors.New("transient disk read error")
	inAttempt1 := make(chan struct{})
	releaseAttempt1 := make(chan struct{})
	inAttempt2 := make(chan struct{})
	releaseAttempt2 := make(chan struct{})
	s.fault = func(point string) error {
		if point == "user.hydrate" {
			n := hydrateCalls.Add(1)
			if n == 1 {
				close(inAttempt1)
				<-releaseAttempt1
				return injectedErr
			}
			if n == 2 {
				close(inAttempt2)
				<-releaseAttempt2
				return nil
			}
		}
		return nil
	}

	const goroutines = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	for i := range goroutines {
		wg.Go(func() {
			<-start
			errs[i] = s.ViewLibrary(u.ID, func(LibraryView) error { return nil })
		})
	}
	close(start)
	<-inAttempt1
	// Give all waiters a moment to attach to attempt 1, then release attempt 1 to fail
	// and immediately trigger attempt 2 while attempt 1 waiters are draining.
	time.Sleep(10 * time.Millisecond)
	close(releaseAttempt1)

	retryErr := make(chan error, 1)
	go func() {
		// Wait until slot returns to cold after attempt 1 fails, then start attempt 2.
		for {
			st, _, _ := slotStateSnapshot(s.libs[u.ID])
			if st == stateCold {
				break
			}
			time.Sleep(time.Millisecond)
		}
		retryErr <- s.ViewLibrary(u.ID, func(v LibraryView) error {
			got, ok := v.GetBookByID(b.ID)
			if !ok || got.WorkID != w.ID {
				return fmt.Errorf("unexpected book %+v ok=%t", got, ok)
			}
			return nil
		})
	}()
	<-inAttempt2
	// All 32 attempt-1 waiters must finish with injectedErr even while attempt 2 is active!
	wg.Wait()
	for _, err := range errs {
		expect(t, err, injectedErr)
	}
	close(releaseAttempt2)
	check(t, <-retryErr)
	equal(t, hydrateCalls.Load(), int32(2))
	st, hasLib, _ := slotStateSnapshot(s.libs[u.ID])
	equal(t, st, stateHot)
	equal(t, hasLib, true)

	// 2. Evict back to cold, then 32 concurrent goroutines share a single successful hydration.
	equal(t, s.evictCleanSlot(s.libs[u.ID]), true)
	hydrateCalls.Store(0)
	s.fault = func(point string) error {
		if point == "user.hydrate" {
			hydrateCalls.Add(1)
			time.Sleep(15 * time.Millisecond)
		}
		return nil
	}
	start = make(chan struct{})
	var gotBooks atomic.Int32
	for i := range goroutines {
		wg.Go(func() {
			<-start
			errs[i] = s.ViewLibrary(u.ID, func(v LibraryView) error {
				got, ok := v.GetBookByID(b.ID)
				if !ok || got.WorkID != w.ID {
					return fmt.Errorf("unexpected book %+v ok=%t", got, ok)
				}
				gotBooks.Add(1)
				return nil
			})
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		check(t, err)
	}
	equal(t, hydrateCalls.Load(), int32(1))
	equal(t, gotBooks.Load(), int32(goroutines))
	st, _, _ = slotStateSnapshot(s.libs[u.ID])
	equal(t, st, stateHot)
}

func TestCleanDirtyEvictionMutationRaceAndCrashRecovery(t *testing.T) {
	t.Run("clean and dirty eviction + mutation race", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })
		w := capture(s.PutWork(model.Work{Title: "Solaris"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
		b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
		check(t, s.Compact())

		// Clean eviction: zero new PZU1 files written.
		beforeFiles := listAllUserGenFiles(t, dir)
		equal(t, s.evictCleanSlot(s.libs[u.ID]), true)
		equal(t, s.libs[u.ID].state, stateCold)
		if s.libs[u.ID].lib != nil {
			t.Fatal("expected nil lib after clean eviction")
		}
		equal(t, listAllUserGenFiles(t, dir), beforeFiles)

		// Dirty eviction: mutate, then flush+evict -> writes runtime PZU1 and transitions to stateCold.
		check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "DirtyShelf"}))
		_, _, isDirty := slotStateSnapshot(s.libs[u.ID])
		equal(t, isDirty, true)
		_, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
		check(t, err)
		st, hasLib, _ := slotStateSnapshot(s.libs[u.ID])
		equal(t, st, stateCold)
		equal(t, hasLib, false)
		// Re-hydrate in-process: must see DirtyShelf!
		check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
			equal(t, v.Shelves(), []model.UserShelf{{Slot: 0, Name: "DirtyShelf"}})
			return nil
		}))

		// Mutation racing with dirty eviction: pause inside user.flush, mutate concurrently.
		check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 1, Name: "BeforeRace"}))
		inFlush := make(chan struct{})
		releaseFlush := make(chan struct{})
		s.fault = func(point string) error {
			if point == "user.flush" {
				close(inFlush)
				<-releaseFlush
			}
			return nil
		}
		evictErr := make(chan error, 1)
		go func() {
			_, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
			evictErr <- err
		}()
		<-inFlush
		// Mutate while dirty flush is in flight!
		b.Rating = 18
		capture(s.PutUserBook(u.ID, b)).must(t)
		close(releaseFlush)
		check(t, <-evictErr)
		s.fault = nil

		// Eviction must have aborted cleanly: slot stays stateHot + dirty, with Rating == 18 intact!
		st, _, isDirty = slotStateSnapshot(s.libs[u.ID])
		equal(t, st, stateHot)
		equal(t, isDirty, true)
		check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
			got, ok := v.GetBookByID(b.ID)
			equal(t, ok, true)
			equal(t, got.Rating, model.Rating(18))
			return nil
		}))
		// Ensure no genPins leaked.
		s.genMu.Lock()
		pinCount := len(s.genPins)
		s.genMu.Unlock()
		equal(t, pinCount, 0)
	})

	for _, disableSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("abrupt crash recovery after dirty eviction DisableSync=%t", disableSync), func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{DisableSync: disableSync}
			s := capture(Open(dir, opts)).must(t)
			w := capture(s.PutWork(model.Work{Title: "Neuromancer"})).must(t)
			u := capture(s.CreateUser(model.User{Key: "case", Handle: "case"})).must(t)
			b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
			check(t, s.Compact())
			ckptGen := s.currentGens[u.ID].gen

			// Mutate after checkpoint and dirty-evict WITHOUT Compact().
			b.Rating = 20
			capture(s.PutUserBook(u.ID, b)).must(t)
			check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 5, Name: "Cyberpunk"}))
			_, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
			check(t, err)
			st, _, _ := slotStateSnapshot(s.libs[u.ID])
			equal(t, st, stateCold)
			runtimeGen := s.activeGens[u.ID].gen
			if runtimeGen <= ckptGen {
				t.Fatalf("expected runtime gen > ckpt gen (%d <= %d)", runtimeGen, ckptGen)
			}

			// Simulate abrupt crash (M6): snapshot raw on-disk directory BEFORE Close()
			// so WAL is NOT gracefully synced/closed!
			crashDir := t.TempDir()
			copyDirRaw(t, dir, crashDir)
			check(t, s.Close())

			// Recover from crashed directory: runtime eviction gen is disposable;
			// WAL replays on top of ckptGen, recovers all writes, and GC removes the orphaned runtime gen!
			recovered := capture(Open(crashDir, opts)).must(t)
			t.Cleanup(func() { check(t, recovered.Close()) })
			check(t, recovered.VerifyInvariants())
			check(t, recovered.ViewLibrary(u.ID, func(v LibraryView) error {
				got, ok := v.GetBookByID(b.ID)
				equal(t, ok, true)
				equal(t, got.Rating, model.Rating(20))
				equal(t, v.Shelves(), []model.UserShelf{{Slot: 5, Name: "Cyberpunk"}})
				return nil
			}))
			if _, err := os.Stat(userGenPath(crashDir, u.ID, runtimeGen)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected orphaned runtime gen %d removed on Open GC, err=%v", runtimeGen, err)
			}
		})
	}
}

func TestBackupIncompleteMarkerAndReadOnlyVerifyAndEXDEV(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Dune"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "u1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusFinished})).must(t)
	check(t, s.Compact())

	// 1. Test EXDEV fallback in Store.Backup!
	origLink := linkUserGenFile
	linkUserGenFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	backupDir := filepath.Join(t.TempDir(), "exdev-backup")
	backupErr := s.Backup(backupDir)
	linkUserGenFile = origLink
	check(t, backupErr)

	// 2. Assert VerifyBackup & VerifyBackupStructural are 100% read-only (zero mtime/file mutations).
	snapshotDirState := func(root string) map[string]time.Time {
		state := make(map[string]time.Time)
		check(t, filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			state[rel] = info.ModTime()
			return nil
		}))
		return state
	}
	beforeState := snapshotDirState(backupDir)
	equal(t, capture(VerifyBackupStructural(backupDir)).must(t), s.LSN())
	equal(t, capture(VerifyBackup(backupDir)).must(t), s.LSN())
	afterState := snapshotDirState(backupDir)
	equal(t, afterState, beforeState)
	if _, err := os.Stat(filepath.Join(backupDir, "LOCK")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VerifyBackup must not create LOCK, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(backupDir, "search.idx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("VerifyBackup must not create search.idx, err=%v", err)
	}

	// 3. .backup.incomplete rejection in Open() (BEFORE temp cleanup!), VerifyBackupStructural, VerifyBackup.
	incDir := filepath.Join(t.TempDir(), "incomplete")
	check(t, s.Backup(incDir))
	check(t, os.WriteFile(filepath.Join(incDir, backupIncompleteMarker), nil, 0600))
	staleTmp := filepath.Join(incDir, "snapshot.tmp")
	check(t, os.WriteFile(staleTmp, []byte("staged"), 0600))
	expect(t, capture(Open(incDir, Options{})).err, ErrCorrupt)
	// Prove Open() rejected .backup.incomplete BEFORE cleaning snapshot.tmp!
	if _, err := os.Stat(staleTmp); err != nil {
		t.Fatalf("expected snapshot.tmp untouched when .backup.incomplete rejected: %v", err)
	}
	expect(t, capture(VerifyBackupStructural(incDir)).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(incDir)).err, ErrCorrupt)
	rep := capture(InspectDir(incDir)).must(t)
	equal(t, rep.IncompleteBackup, true)

	// 4. Reject users/ files without v2 snapshot in VerifyBackupStructural and VerifyBackup.
	walOnlyWithUsers := t.TempDir()
	s2 := capture(Open(walOnlyWithUsers, Options{DisableSync: true})).must(t)
	capture(s2.PutWork(model.Work{Title: "Only WAL"})).must(t)
	check(t, s2.Close())
	check(t, os.MkdirAll(filepath.Join(walOnlyWithUsers, "users", "1"), 0700))
	check(t, os.WriteFile(filepath.Join(walOnlyWithUsers, "users", "1", "1.0000000000000001.bin"), []byte("x"), 0600))
	expect(t, capture(VerifyBackupStructural(walOnlyWithUsers)).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(walOnlyWithUsers)).err, ErrCorrupt)
}

func TestNonBlockingHotBackupChaosWithWritesCompactEvict(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		UserIdleTTL:          15 * time.Millisecond,
		MaxResidentUsers:     3,
		EvictInterval:        5 * time.Millisecond,
		MaxConcurrentFlushes: 2,
	})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	works := make([]uint32, 10)
	for i := range works {
		works[i] = capture(s.PutWork(model.Work{Title: fmt.Sprintf("Work %d", i)})).must(t).ID
	}
	const nUsers = 8
	for i := range nUsers {
		capture(s.CreateUser(model.User{Key: fmt.Sprintf("u%d", i), Handle: fmt.Sprintf("u%d", i)})).must(t)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	reportErr := func(err error) {
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// Concurrent writers across all users.
	for u := uint32(1); u <= nUsers; u++ {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				wID := works[i%len(works)]
				if _, err := s.PutUserBook(u, model.UserBook{WorkID: wID, Status: model.StatusReading}); err != nil && !errors.Is(err, ErrConflict) {
					reportErr(err)
					return
				}
				if err := s.PutUserShelf(u, model.UserShelf{Slot: uint8(i % 4), Name: fmt.Sprintf("S-%d-%d", u, i%4)}); err != nil {
					reportErr(err)
					return
				}
			}
		})
	}

	// Concurrent compactor.
	wg.Go(func() {
		for range 5 {
			if err := s.Compact(); err != nil {
				reportErr(err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	// Repeated non-blocking hot backups racing with writes, compaction, and eviction!
	var backups []string
	for i := range 6 {
		dest := filepath.Join(t.TempDir(), fmt.Sprintf("hot-backup-%d", i))
		check(t, s.Backup(dest))
		backups = append(backups, dest)
		time.Sleep(8 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}

	// Every backup must pass both structural and full read-only verification and open cleanly.
	for _, bdir := range backups {
		lsn1 := capture(VerifyBackupStructural(bdir)).must(t)
		lsn2 := capture(VerifyBackup(bdir)).must(t)
		equal(t, lsn1, lsn2)
		restored := capture(Open(bdir, Options{DisableSync: true})).must(t)
		check(t, restored.VerifyInvariants())
		check(t, restored.Close())
	}
	check(t, s.VerifyInvariants())
}

func TestVerifyInvariantsMixedHotColdAndViewLibraryNoDeadlock(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:      true,
		MaxResidentUsers: 2,
		EvictInterval:    5 * time.Millisecond,
	})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Title: "Deadlock Test"})).must(t)
	const nUsers = 8
	var sessHash, csrfSecret [32]byte
	sessHash[0] = 42
	csrfSecret[0] = 7
	for i := range nUsers {
		u := capture(s.CreateUser(model.User{Key: fmt.Sprintf("u%d", i), Handle: fmt.Sprintf("u%d", i)})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	}
	check(t, s.PutSession(model.Session{TokenHash: sessHash, CSRFSecret: csrfSecret, UserID: 1, ExpiresAt: time.Now().Unix() + 3600}))
	check(t, s.Compact())

	// Evict several users so we start with mixed hot/cold state.
	for uid := uint32(1); uid <= 5; uid++ {
		s.evictCleanSlot(s.libs[uid])
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// ViewLibrary callbacks acquiring catalogMu.RLock (GetWork) and accountsMu.RLock (GetUser).
	for g := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				uid := uint32((g+i)%nUsers + 1)
				err := s.ViewLibrary(uid, func(v LibraryView) error {
					if _, ok := s.GetWork(w.ID); !ok {
						return errors.New("missing work")
					}
					if _, ok := s.GetUser(uid); !ok {
						return errors.New("missing user")
					}
					v.Books(func(model.UserBook) bool { return true })
					return nil
				})
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		})
	}

	// TouchSession acquiring accountsMu.Lock concurrently without walMu.
	wg.Go(func() {
		for ts := int64(1); ; ts++ {
			select {
			case <-stop:
				return
			default:
			}
			s.TouchSession(sessHash, ts)
		}
	})

	// Concurrent CreateUser goroutine racing with VerifyInvariants() (M8).
	wg.Go(func() {
		for i := 0; i < 12; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := s.CreateUser(model.User{Key: fmt.Sprintf("late%d", i), Handle: fmt.Sprintf("late%d", i)}); err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
			time.Sleep(time.Millisecond)
		}
	})

	for range 20 {
		check(t, s.VerifyInvariants())
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

func TestActiveImportUsersDoesNotHydrateColdUsers(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	const nUsers = 10
	for i := range nUsers {
		capture(s.CreateUser(model.User{Key: fmt.Sprintf("u%d", i), Handle: fmt.Sprintf("u%d", i)})).must(t)
	}
	capture(s.PutImportJob(2, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportPending})).must(t)
	job5 := capture(s.PutImportJob(5, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportRunning})).must(t)
	capture(s.PutImportJob(4, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportCompleted})).must(t)
	capture(s.PutImportJob(9, model.ImportJob{Source: model.ImportStoryGraphCSV, Status: model.ImportPending})).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.residentUsersCount(), 0)

	// ActiveImportUsers must return exact sorted user IDs WITHOUT hydrating any cold user!
	equal(t, s.ActiveImportUsers(), []uint32{2, 5, 9})
	equal(t, s.residentUsersCount(), 0)
	for uid := uint32(1); uid <= nUsers; uid++ {
		equal(t, s.libs[uid].state, stateCold)
		if s.libs[uid].lib != nil {
			t.Fatalf("ActiveImportUsers hydrated cold user %d", uid)
		}
	}

	// Completing user 5's job removes user 5 from ActiveImportUsers.
	job5.Status = model.ImportCompleted
	capture(s.PutImportJob(5, job5)).must(t)
	equal(t, s.ActiveImportUsers(), []uint32{2, 9})
	check(t, s.VerifyInvariants())
}

func TestInspectAndSalvageV2CoherentFallback(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Salvage Work"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "u1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	b1 := capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 12})).must(t)
	b2 := capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 14})).must(t)
	// First v2 checkpoint (will become snapshot.prev.bin).
	check(t, s.Compact())

	// Second v2 checkpoint: mutate both users and compact.
	b1.Rating = 16
	b2.Rating = 18
	capture(s.PutUserBook(u1.ID, b1)).must(t)
	capture(s.PutUserBook(u2.ID, b2)).must(t)
	check(t, s.Compact())
	u2LatestGen := s.currentGens[u2.ID].gen
	check(t, s.Close())

	// Delete u2's latest PZU1 file so snapshot.bin is broken while snapshot.prev.bin is 100% intact.
	check(t, os.Remove(userGenPath(src, u2.ID, u2LatestGen)))

	rep := capture(InspectDir(src)).must(t)
	equal(t, rep.SnapshotExists, true)
	equal(t, rep.SnapshotValid, false)
	equal(t, rep.SnapshotVersion, uint32(snapVersionV2))
	equal(t, rep.SnapshotUserFiles, 2)
	equal(t, rep.SnapshotMissingUserFiles, 1)
	equal(t, rep.PrevSnapshotExists, true)
	equal(t, rep.PrevSnapshotValid, true)
	equal(t, rep.PrevSnapshotVersion, uint32(snapVersionV2))
	equal(t, rep.PrevSnapshotUserFiles, 2)

	// SalvageDir must NOT mix histories or substitute an empty library for u2;
	// it must fall back coherently to snapshot.prev.bin!
	dest := filepath.Join(t.TempDir(), "salvaged-v2")
	srep := capture(SalvageDir(src, dest)).must(t)
	equal(t, srep.UsedPrevSnapshot, true)
	equal(t, capture(VerifyBackupStructural(dest)).must(t), srep.RecoveredLSN)
	equal(t, capture(VerifyBackup(dest)).must(t), srep.RecoveredLSN)

	restored := capture(Open(dest, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, restored.Close()) })
	check(t, restored.VerifyInvariants())
	check(t, restored.ViewLibrary(u1.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b1.ID)
		equal(t, ok, true)
		equal(t, got.Rating, model.Rating(12))
		return nil
	}))
	check(t, restored.ViewLibrary(u2.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b2.ID)
		equal(t, ok, true)
		equal(t, got.Rating, model.Rating(14))
		return nil
	}))
}

func TestBackgroundEvictorTTLMaxResidentAndCloseDrain(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:          true,
		UserIdleTTL:          40 * time.Millisecond,
		MaxResidentUsers:     3,
		EvictInterval:        5 * time.Millisecond,
		MaxConcurrentFlushes: 2,
	})).must(t)

	w := capture(s.PutWork(model.Work{Title: "Evictor Book"})).must(t)
	const nUsers = 12
	for i := range nUsers {
		u := capture(s.CreateUser(model.User{Key: fmt.Sprintf("u%d", i), Handle: fmt.Sprintf("u%d", i)})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	}

	// Wait for background evictor to trim resident count down to 0 after TTL.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && s.residentUsersCount() > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	equal(t, s.residentUsersCount(), 0)
	// Synchronized state/lib checks under slot.stateMu (M7).
	for uid := uint32(1); uid <= nUsers; uid++ {
		st, hasLib, _ := slotStateSnapshot(s.libs[uid])
		equal(t, st, stateCold)
		equal(t, hasLib, false)
	}

	// Re-verify all 12 users hydrate back with exact data.
	for uid := uint32(1); uid <= nUsers; uid++ {
		check(t, s.ViewLibrary(uid, func(v LibraryView) error {
			got, ok := v.GetBook(w.ID)
			equal(t, ok, true)
			equal(t, got.UserID, uid)
			return nil
		}))
	}

	// Concurrent Close() draining hydration, eviction, compaction, and backup cleanly under -race.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 20 {
				uid := uint32((g+i)%nUsers + 1)
				err := s.ViewLibrary(uid, func(v LibraryView) error {
					v.Books(func(model.UserBook) bool { return true })
					return nil
				})
				if err != nil && !errors.Is(err, os.ErrClosed) {
					t.Errorf("ViewLibrary: %v", err)
					return
				}
				if i%7 == 0 {
					if err := s.Compact(); err != nil && !errors.Is(err, os.ErrClosed) {
						t.Errorf("Compact: %v", err)
						return
					}
				}
			}
		})
	}
	// Concurrent double Close() while goroutines are active.
	time.Sleep(5 * time.Millisecond)
	var closeWG sync.WaitGroup
	for range 2 {
		closeWG.Go(func() {
			check(t, s.Close())
		})
	}
	closeWG.Wait()
	wg.Wait()

	// Reopen after clean shutdown and verify all data intact.
	reopened := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, reopened.Close()) })
	check(t, reopened.VerifyInvariants())
}
