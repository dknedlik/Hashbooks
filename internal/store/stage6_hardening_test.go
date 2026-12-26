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

func runOracleWithEviction(t *testing.T, disableSync bool, steps, compactEvery, verifyEvery, tailEvery uint64, seed uint64) {
	t.Helper()
	t.Logf("disableSync=%t seed=%#x steps=%d", disableSync, seed, steps)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	dir := t.TempDir()
	opts := Options{
		DisableSync:      disableSync,
		UserIdleTTL:      5 * time.Millisecond,
		MaxResidentUsers: 2,
		EvictInterval:    5 * time.Millisecond,
	}
	s := capture(Open(dir, opts)).must(t)
	defer func() {
		if s != nil {
			check(t, s.Close())
		}
	}()
	o := newOracle()
	f := seedFixture(t, s)
	o.works[1], o.editions[1], o.users[1] = f.work, f.edition, f.user
	o.books[1], o.reads[1], o.logs[1] = f.book, f.read, f.log
	u := model.User{ID: 2, Key: "second", Handle: "second"}
	create := u
	create.ID = 0
	equal(t, capture(s.CreateUser(create)).must(t), u)
	o.users[2] = u

	for i := uint64(1); i <= steps; i++ {
		op := r.IntN(26)
		func() {
			defer func() {
				if t.Failed() {
					t.Logf("oracle eviction step %d, op %d", i, op)
				}
			}()
			o.step(t, s, r, i, op)
		}()
		if verifyEvery > 0 && i%verifyEvery == 0 {
			o.search(t, s, r, i)
			check(t, s.VerifyInvariants())
		}
		if tailEvery > 0 && i%tailEvery == 0 {
			lsn := s.LSN()
			if i%(tailEvery*2) != 0 {
				s = oracleAppendTail(t, s, dir, r)
			} else {
				check(t, s.Close())
				s = capture(Open(dir, opts)).must(t)
			}
			equal(t, s.LSN(), lsn)
			o.verify(t, s)
		}
		if compactEvery > 0 && i%compactEvery == 0 {
			check(t, s.Compact())
		}
	}

	o.verify(t, s)
	lsn := s.LSN()
	// Ensure totp.key exists because oracle steps populate TOTPSecretEnc on users.
	capture(s.TOTPKey()).must(t)
	check(t, s.Compact())

	// Exercise hot backup + structural + full read-only verification on evicted v2 store.
	backupDir := filepath.Join(t.TempDir(), "backup")
	check(t, s.Backup(backupDir))
	bLSN, err := VerifyBackupStructural(backupDir)
	check(t, err)
	equal(t, bLSN, lsn)
	bLSN, err = VerifyBackup(backupDir)
	check(t, err)
	equal(t, bLSN, lsn)

	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	equal(t, s.LSN(), lsn)
	o.verify(t, s)
	o.search(t, s, r, steps)
	bgErrs, bgErr := s.BackgroundError()
	equal(t, bgErrs, uint64(0))
	equal(t, bgErr, nil)
}

func TestOracleEvictionDisableSync50k(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 50k-step oracle in -short mode")
	}
	steps := oracleEnv(t, "HB_ORACLE_EVICT_STEPS", 50_000)
	seed := oracleEnv(t, "HB_ORACLE_EVICT_SEED", 0x5349583635304b)
	runOracleWithEviction(t, true, steps, 4000, 5000, 10000, seed)
}

func TestOracleEvictionSynced(t *testing.T) {
	steps := oracleEnv(t, "HB_ORACLE_SYNC_STEPS", 600)
	seed := oracleEnv(t, "HB_ORACLE_SYNC_SEED", 0x53594e4345564943)
	runOracleWithEviction(t, false, steps, 150, 200, 300, seed)
}

func TestSIGKILLCrashRecoveryDirtyEvictionHelper(t *testing.T) {
	if os.Getenv("HB_SIGKILL_EVICT_HELPER") != "1" {
		return
	}
	var seeds [crashWriters]crashValues
	check(t, json.Unmarshal([]byte(os.Getenv("HB_SIGKILL_EVICT_SEEDS")), &seeds))
	disableSync := os.Getenv("HB_SIGKILL_EVICT_DISABLE_SYNC") == "1"
	s := capture(Open(os.Getenv("HB_SIGKILL_EVICT_DIR"), Options{
		DisableSync:      disableSync,
		UserIdleTTL:      10 * time.Millisecond,
		MaxResidentUsers: 2,
		EvictInterval:    10 * time.Millisecond,
	})).must(t)
	var out sync.Mutex
	ack := func(kind string, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		out.Lock()
		defer out.Unlock()
		return json.NewEncoder(os.Stdout).Encode(crashReceipt{kind, payload})
	}
	errs := make(chan error, crashWriters+1)
	ready := make(chan struct{}, crashWriters)
	for _, seed := range seeds {
		go func() {
			if _, err := crashWrite(s, seed, seed.Work.Key+"-updated", ack); err != nil {
				errs <- err
				return
			}
			ready <- struct{}{}
			for n := 0; ; n++ {
				if _, err := crashWrite(s, crashValues{}, fmt.Sprintf("%s-%d", seed.Work.Key, n), ack); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	go func() {
		ticker := time.NewTicker(35 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Compact(); err != nil {
				errs <- err
				return
			}
		}
	}()
	for range seeds {
		select {
		case <-ready:
		case err := <-errs:
			t.Fatal(err)
		}
	}
	check(t, ack("ready", nil))
	t.Fatal(<-errs)
}

func TestSIGKILLCrashRecoveryDirtyEviction(t *testing.T) {
	exe := capture(os.Executable()).must(t)
	for _, disableSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableSync=%t", disableSync), func(t *testing.T) {
			dir := t.TempDir()
			r := rand.New(rand.NewPCG(0x44495254594556, uint64(map[bool]int{false: 1, true: 2}[disableSync])))
			ledger := newOracle()
			s := capture(Open(dir, Options{DisableSync: disableSync})).must(t)
			cycles := 4
			if disableSync {
				cycles = 3
			}
			for cycle := 1; cycle <= cycles; cycle++ {
				var seeds [crashWriters]crashValues
				for i := range seeds {
					seed, err := crashWrite(s, crashValues{}, fmt.Sprintf("ev%d-w%d", cycle, i),
						func(string, any) error { return nil })
					check(t, err)
					seeds[i] = seed
				}
				check(t, s.Close())
				before := crashCount(ledger)
				crashEvictCycle(t, exe, dir, disableSync, seeds, time.Duration(40+r.IntN(61))*time.Millisecond, ledger)
				s = capture(Open(dir, Options{DisableSync: disableSync})).must(t)
				check(t, s.VerifyInvariants())
				if !disableSync {
					verifyCrashReceipts(t, s, ledger)
					t.Logf("sync cycle %d recovered %d newly acked mutations (%d total)", cycle, crashCount(ledger)-before, crashCount(ledger))
				}
			}
			lsn := s.LSN()
			check(t, s.Compact())
			backupDir := filepath.Join(t.TempDir(), "backup")
			check(t, s.Backup(backupDir))
			check(t, s.Close())

			gotLSN, err := VerifyBackupStructural(backupDir)
			check(t, err)
			equal(t, gotLSN, lsn)
			gotLSN, err = VerifyBackup(backupDir)
			check(t, err)
			equal(t, gotLSN, lsn)
		})
	}
}

func crashEvictCycle(t *testing.T, exe, dir string, disableSync bool, seeds [crashWriters]crashValues, delay time.Duration, ledger oracleState) {
	t.Helper()
	cmd := exec.Command(exe, "-test.run=^TestSIGKILLCrashRecoveryDirtyEvictionHelper$")
	seedsJSON := capture(json.Marshal(seeds)).must(t)
	ds := "0"
	if disableSync {
		ds = "1"
	}
	cmd.Env = append(os.Environ(),
		"HB_SIGKILL_EVICT_HELPER=1",
		"HB_SIGKILL_EVICT_DIR="+dir,
		"HB_SIGKILL_EVICT_DISABLE_SYNC="+ds,
		"HB_SIGKILL_EVICT_SEEDS="+string(seedsJSON),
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
	drained := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var receipt crashReceipt
			if err := json.Unmarshal(scanner.Bytes(), &receipt); err != nil {
				drained <- fmt.Errorf("invalid helper receipt %q: %w", scanner.Bytes(), err)
				return
			}
			if receipt.Kind == "ready" {
				close(ready)
			} else if !disableSync {
				if err := recordCrashReceipt(ledger, receipt); err != nil {
					drained <- err
					return
				}
			}
		}
		drained <- scanner.Err()
	}()
	select {
	case <-ready:
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper exited before readiness: %v\n%s", err, stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for evict crash helper")
	}
	select {
	case <-time.After(delay):
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper exited before SIGKILL: %v\n%s", err, stderr.String())
	}
	check(t, syscall.Kill(cmd.Process.Pid, syscall.SIGKILL))
	check(t, <-drained)
	err := cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("helper did not exit via SIGKILL: %v\n%s", err, stderr.String())
	}
}

func TestStage6FaultInjectionUserFilesBackupGC(t *testing.T) {
	t.Run("read-only shard dir fails closed and leaves zero leaked genPins", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root bypasses directory write permissions")
		}
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })
		w := capture(s.PutWork(model.Work{Title: "Dune"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "paul"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
		check(t, s.Compact())

		// Make shard dir read-only so writing a new generation fails.
		shard := filepath.Join(dir, "users", fmt.Sprintf("%d", u.ID%256))
		check(t, os.Chmod(shard, 0o500))
		t.Cleanup(func() { _ = os.Chmod(shard, 0o700) })

		check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "ReadOnlyFail"}))
		_, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
		if err == nil {
			t.Fatal("expected flushSlot to fail on read-only shard dir")
		}
		// Slot must remain hot + dirty, genPins empty, data intact.
		st, hasLib, isDirty := slotStateSnapshot(s.libs[u.ID])
		equal(t, st, stateHot)
		equal(t, hasLib, true)
		equal(t, isDirty, true)
		s.genMu.Lock()
		pins := len(s.genPins)
		s.genMu.Unlock()
		equal(t, pins, 0)

		// Restore write permissions: flush/evict and Compact must succeed cleanly.
		check(t, os.Chmod(shard, 0o700))
		_, err = s.flushSlot(s.libs[u.ID], false, true, true, false)
		check(t, err)
		check(t, s.Compact())
		check(t, s.VerifyInvariants())
	})

	t.Run("corrupt temp files cleaned on open and GC preserves pinned generations", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		w := capture(s.PutWork(model.Work{Title: "Foundation"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "hari"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusTBR})).must(t)
		check(t, s.Compact())

		shard := filepath.Join(dir, "users", fmt.Sprintf("%d", u.ID%256))
		staleTmp := filepath.Join(shard, ".u-1-corrupt.tmp")
		check(t, os.WriteFile(staleTmp, []byte("partial-garbage"), 0o600))

		// Plant an unreferenced orphan generation AND a pinned orphan generation.
		orphanPath := userGenPath(dir, u.ID, 99999)
		pinnedPath := userGenPath(dir, u.ID, 99998)
		check(t, os.WriteFile(orphanPath, []byte("orphan"), 0o600))
		check(t, os.WriteFile(pinnedPath, []byte("pinned"), 0o600))

		s.genMu.Lock()
		s.genPins[userGenKey{userID: u.ID, gen: 99998}] = 1
		s.genMu.Unlock()
		deleted, err := s.gcUserGenerations()
		check(t, err)
		if deleted != 1 {
			t.Fatalf("gcUserGenerations deleted %d, want 1", deleted)
		}
		if _, err := os.Stat(orphanPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan file still exists: %v", err)
		}
		if _, err := os.Stat(pinnedPath); err != nil {
			t.Fatalf("pinned file was prematurely GC'd: %v", err)
		}
		s.genMu.Lock()
		delete(s.genPins, userGenKey{userID: u.ID, gen: 99998})
		s.genMu.Unlock()

		check(t, s.Close())
		// Reopen must clean stale .u-*.tmp and GC the now-unpinned orphan.
		s = capture(Open(dir, Options{DisableSync: true})).must(t)
		defer func() { check(t, s.Close()) }()
		if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale tmp file not cleaned on Open: %v", err)
		}
		if _, err := os.Stat(pinnedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unpinned orphan not GC'd on Open: %v", err)
		}
		check(t, s.VerifyInvariants())
	})

	t.Run("missing source gen, symlinked shard, incomplete marker, and unwritable backup fail closed", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		w := capture(s.PutWork(model.Work{Title: "Hyperion"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "martin"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusTBR})).must(t)
		check(t, s.Compact())

		// Unwritable backup destination must not poison live store.
		if os.Geteuid() != 0 {
			roParent := filepath.Join(t.TempDir(), "ro")
			check(t, os.Mkdir(roParent, 0o500))
			t.Cleanup(func() { _ = os.Chmod(roParent, 0o700) })
			if err := s.Backup(filepath.Join(roParent, "dest")); err == nil {
				t.Fatal("expected Backup into unwritable parent to fail")
			}
			equal(t, s.failed, nil)
		}

		// Delete source generation file -> Compact and Backup fail closed with ErrCorrupt.
		s.genMu.Lock()
		desc := s.currentGens[u.ID]
		s.genMu.Unlock()
		genFile := userGenPath(dir, u.ID, desc.gen)
		savedBytes := capture(os.ReadFile(genFile)).must(t)
		check(t, os.Remove(genFile))
		expect(t, s.Compact(), ErrCorrupt)
		expect(t, s.Backup(filepath.Join(t.TempDir(), "b")), ErrCorrupt)
		// Restore gen file.
		check(t, os.WriteFile(genFile, savedBytes, 0o600))
		check(t, s.Close())

		// Symlinked shard directory rejected across Open, VerifyBackup, VerifyBackupStructural, InspectDir.
		symDir := filepath.Join(t.TempDir(), "symstore")
		s = capture(Open(symDir, Options{DisableSync: true})).must(t)
		w2 := capture(s.PutWork(model.Work{Title: "Ilium"})).must(t)
		u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "thomas"})).must(t)
		capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w2.ID, Status: model.StatusTBR})).must(t)
		check(t, s.Compact())
		check(t, s.Close())

		realShard := filepath.Join(symDir, "users", fmt.Sprintf("%d", u2.ID%256))
		movedShard := filepath.Join(t.TempDir(), "moved-shard")
		check(t, os.Rename(realShard, movedShard))
		check(t, os.Symlink(movedShard, realShard))
		if _, err := Open(symDir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open on symlinked shard = %v, want ErrCorrupt", err)
		}
		if _, err := VerifyBackup(symDir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("VerifyBackup on symlinked shard = %v, want ErrCorrupt", err)
		}
		if _, err := VerifyBackupStructural(symDir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("VerifyBackupStructural on symlinked shard = %v, want ErrCorrupt", err)
		}
		rep, err := InspectDir(symDir)
		check(t, err)
		equal(t, rep.SnapshotValid, false)
		equal(t, rep.SnapshotCorruptUserFiles, 1)

		// Partial backup marker rejected by Open, VerifyBackup, VerifyBackupStructural.
		check(t, os.Remove(realShard))
		check(t, os.Rename(movedShard, realShard))
		marker := filepath.Join(symDir, backupIncompleteMarker)
		check(t, os.WriteFile(marker, nil, 0o600))
		if _, err := Open(symDir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open with .backup.incomplete = %v, want ErrCorrupt", err)
		}
		if _, err := VerifyBackup(symDir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("VerifyBackup with .backup.incomplete = %v, want ErrCorrupt", err)
		}
		if _, err := VerifyBackupStructural(symDir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("VerifyBackupStructural with .backup.incomplete = %v, want ErrCorrupt", err)
		}
	})
}

func TestStage6ConcurrentChaosEvictBackupCompactClose(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:      true,
		UserIdleTTL:      10 * time.Millisecond,
		MaxResidentUsers: 3,
		EvictInterval:    10 * time.Millisecond,
	})).must(t)

	const seedWorks = 20
	for i := range seedWorks {
		capture(s.PutWork(model.Work{Key: fmt.Sprintf("w:%d", i), Title: fmt.Sprintf("Chaos Book %d", i)})).must(t)
	}
	const seedUsers = 8
	for i := range seedUsers {
		u := capture(s.CreateUser(model.User{Key: fmt.Sprintf("u:%d", i), Handle: fmt.Sprintf("chaos%d", i)})).must(t)
		b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: uint32(i%seedWorks + 1), Status: model.StatusReading})).must(t)
		capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: b.WorkID})).must(t)
	}
	check(t, s.Compact())

	var (
		userCount atomic.Uint32
		stopCh    = make(chan struct{})
		stopOnce  sync.Once
		wg        sync.WaitGroup
		errCh     = make(chan error, 32)
		backupMu  sync.Mutex
		backups   []string
	)
	userCount.Store(seedUsers)
	stop := func() { stopOnce.Do(func() { close(stopCh) }) }
	fail := func(err error) {
		if err == nil || errors.Is(err, os.ErrClosed) {
			return
		}
		select {
		case errCh <- err:
		default:
		}
		stop()
	}

	// Writers (books, progress, import jobs).
	for w := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				maxU := userCount.Load()
				uid := uint32((n+id)%int(maxU)) + 1
				workID := uint32(id*5 + n%5 + 1)
				var existing model.UserBook
				if err := s.ViewLibrary(uid, func(v LibraryView) error {
					existing, _ = v.GetBook(workID)
					return nil
				}); err != nil {
					fail(err)
					return
				}
				existing.WorkID = workID
				existing.Status = model.StatusReading
				existing.Rating = model.Rating((n % 20) + 1)
				b, err := s.PutUserBook(uid, existing)
				if err != nil {
					fail(err)
					return
				}
				if n%3 == 0 {
					rt, err := s.PutReadThrough(uid, model.ReadThrough{UserBookID: b.ID, WorkID: workID})
					if err != nil {
						fail(err)
						return
					}
					if _, err := s.AppendProgress(uid, model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitPercent, Value: uint32(n % 101)}); err != nil {
						fail(err)
						return
					}
				}
				if n%7 == 0 {
					job, err := s.PutImportJob(uid, model.ImportJob{UserID: uid, Source: model.ImportGoodreadsCSV, Status: model.ImportPending})
					if err != nil {
						fail(err)
						return
					}
					job.Status = model.ImportCompleted
					if _, err := s.PutImportJob(uid, job); err != nil {
						fail(err)
						return
					}
				}
			}
		}(w)
	}

	// Concurrent user creator.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 20; n++ {
			select {
			case <-stopCh:
				return
			default:
			}
			u, err := s.CreateUser(model.User{Key: fmt.Sprintf("new:%d", n), Handle: fmt.Sprintf("newchaos%d", n)})
			if err != nil {
				fail(err)
				return
			}
			if u.ID > userCount.Load() {
				userCount.Store(u.ID)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// Readers hammering ViewLibrary + ActiveImportUsers.
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				uid := uint32((n+id)%int(userCount.Load())) + 1
				if err := s.ViewLibrary(uid, func(v LibraryView) error {
					v.Books(func(model.UserBook) bool { return true })
					_, _ = s.GetWork(1)
					_, _ = s.GetUser(uid)
					return nil
				}); err != nil {
					fail(err)
					return
				}
				if n%5 == 0 {
					ids := s.ActiveImportUsers()
					if !slices.IsSorted(ids) {
						fail(fmt.Errorf("ActiveImportUsers not sorted: %v", ids))
						return
					}
				}
			}
		}(r)
	}

	// Compactor + VerifyInvariants.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; ; n++ {
			select {
			case <-stopCh:
				return
			default:
			}
			if err := s.Compact(); err != nil {
				fail(err)
				return
			}
			if n%2 == 0 {
				if err := s.VerifyInvariants(); err != nil {
					fail(err)
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Hot backup runner.
	backupRoot := t.TempDir()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; ; n++ {
			select {
			case <-stopCh:
				return
			default:
			}
			dst := filepath.Join(backupRoot, fmt.Sprintf("b-%d", n))
			if err := s.Backup(dst); err != nil {
				fail(err)
				return
			}
			backupMu.Lock()
			backups = append(backups, dst)
			backupMu.Unlock()
			time.Sleep(30 * time.Millisecond)
		}
	}()

	time.Sleep(400 * time.Millisecond)
	check(t, s.Close())
	stop()
	wg.Wait()

	select {
	case err := <-errCh:
		t.Fatalf("chaos failed: %v", err)
	default:
	}

	s.genMu.Lock()
	pins := len(s.genPins)
	s.genMu.Unlock()
	equal(t, pins, 0)
	bgErrs, bgErr := s.BackgroundError()
	equal(t, bgErrs, uint64(0))
	equal(t, bgErr, nil)

	backupMu.Lock()
	made := slices.Clone(backups)
	backupMu.Unlock()
	if len(made) == 0 {
		t.Fatal("expected at least one chaos backup")
	}
	for _, bdir := range made {
		if _, err := VerifyBackupStructural(bdir); err != nil {
			t.Fatalf("chaos backup %s structural verify failed: %v", bdir, err)
		}
		if _, err := VerifyBackup(bdir); err != nil {
			t.Fatalf("chaos backup %s semantic verify failed: %v", bdir, err)
		}
	}

	reopened := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, reopened.Close()) }()
	check(t, reopened.VerifyInvariants())
}

func seed10kUsersStore(t testing.TB, dir string) {
	t.Helper()
	const (
		numWorks = 100
		numUsers = 10_000
	)
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	for i := range numWorks {
		capture(s.PutWork(model.Work{Key: fmt.Sprintf("w:%d", i), Title: fmt.Sprintf("Scale Work %d", i)})).must(t)
	}
	for i := range numUsers {
		u := capture(s.CreateUser(model.User{Key: fmt.Sprintf("u:%d", i), Handle: fmt.Sprintf("reader%d", i)})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: uint32(i%numWorks + 1), Status: model.StatusTBR})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())
}

func TestScale10kUsersMemoryAndGC(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 10k-user scale test in -short mode")
	}
	dir := t.TempDir()
	seed10kUsersStore(t, dir)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	openStart := time.Now()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	openDur := time.Since(openStart)
	defer func() { check(t, s.Close()) }()

	runtime.GC()
	runtime.ReadMemStats(&after)

	coldStart := time.Now()
	check(t, s.ViewLibrary(5000, func(v LibraryView) error {
		var count int
		v.Books(func(model.UserBook) bool { count++; return true })
		equal(t, count, 1)
		return nil
	}))
	coldDur := time.Since(coldStart)

	hotAllocs := testing.AllocsPerRun(200, func() {
		if err := s.ViewLibrary(5000, func(v LibraryView) error {
			_, ok := v.GetBook(uint32(4999%100 + 1))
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

	activeStart := time.Now()
	activeAllocs := testing.AllocsPerRun(200, func() {
		if ids := s.ActiveImportUsers(); len(ids) != 0 {
			t.Fatalf("expected 0 active import users, got %v", ids)
		}
	})
	activeDur := time.Since(activeStart) / 200
	if activeAllocs != 0 {
		t.Fatalf("empty ActiveImportUsers allocs = %.1f, want 0", activeAllocs)
	}

	var deltaAlloc int64
	if after.HeapAlloc >= before.HeapAlloc {
		deltaAlloc = int64(after.HeapAlloc - before.HeapAlloc)
	}
	var deltaObjs int64
	if after.HeapObjects >= before.HeapObjects {
		deltaObjs = int64(after.HeapObjects - before.HeapObjects)
	}
	t.Logf("10k users cold open=%v heap_alloc=%.2fMiB heap_delta=%.2fMiB heap_objs=%d obj_delta=%d cold_view=%v hot_view_allocs=%.1f active_imports=%v active_imports_allocs=%.1f",
		openDur,
		float64(after.HeapAlloc)/(1<<20),
		float64(deltaAlloc)/(1<<20),
		after.HeapObjects,
		deltaObjs,
		coldDur,
		hotAllocs,
		activeDur,
		activeAllocs,
	)
}

func BenchmarkScale10kUsersColdOpen(b *testing.B) {
	dir := b.TempDir()
	seed10kUsersStore(b, dir)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := Open(dir, Options{DisableSync: true})
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
