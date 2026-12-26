package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
)

// Astra B1: Replacing an active unsynced generation in DisableSync mode must NOT
// clear unsynced tracking for an older generation still pinned by Backup(), so
// ensureGenDurable() still fsyncs the pinned file before hardlinking.
func TestAstraB1BackupPinnedUnsyncedGenStaysDurable(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Title: "Durability Race"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "b1-user", Handle: "b1user"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)

	// Flush user 1 non-durably (DisableSync: true) -> creates unsynced gen1.
	desc1 := capture(s.flushSlot(s.libs[u.ID], false, false, true, false)).must(t)
	if desc1.gen == 0 {
		t.Fatalf("expected nonzero generation from flushSlot")
	}
	equal(t, s.isGenUnsynced(u.ID, desc1.gen), true)

	// Simulate Backup() Phase B pinning gen1 and releasing walMu.
	s.pinGen(u.ID, desc1.gen)
	pinnedGen1 := true
	defer func() {
		if pinnedGen1 {
			s.unpinGen(u.ID, desc1.gen)
		}
	}()

	// Concurrent mutation + runtime eviction publishes replacement gen2.
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "Mutated"}))
	desc2 := capture(s.flushSlot(s.libs[u.ID], false, false, true, false)).must(t)
	if desc2.gen == 0 || desc2.gen == desc1.gen {
		t.Fatalf("expected distinct replacement gen, got gen1=%d gen2=%d", desc1.gen, desc2.gen)
	}

	// gen1 MUST still be tracked as unsynced so Backup's ensureGenDurable fsyncs it!
	equal(t, s.isGenUnsynced(u.ID, desc1.gen), true)
	equal(t, s.isGenUnsynced(u.ID, desc2.gen), true)

	// Backup Phase C calls ensureGenDurable on pinned gen1 -> syncs and clears tracking.
	check(t, s.ensureGenDurable(u.ID, desc1.gen))
	equal(t, s.isGenUnsynced(u.ID, desc1.gen), false)

	// Release gen1 pin, publish gen3 replacing unsynced gen2, then run GC:
	// GC must clean up unreferenced gen1 & gen2 and clear gen2 from unsyncedGens
	// so unsyncedGens never grows unbounded.
	s.unpinGen(u.ID, desc1.gen)
	pinnedGen1 = false
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 1, Name: "Third"}))
	desc3 := capture(s.flushSlot(s.libs[u.ID], false, false, true, false)).must(t)
	if desc3.gen == 0 || desc3.gen == desc2.gen {
		t.Fatalf("expected distinct third gen, got gen2=%d gen3=%d", desc2.gen, desc3.gen)
	}
	equal(t, s.isGenUnsynced(u.ID, desc2.gen), true)
	deleted := capture(s.gcUserGenerations()).must(t)
	if deleted < 2 {
		t.Fatalf("expected GC to delete replaced gens 1 and 2, deleted=%d", deleted)
	}
	equal(t, s.isGenUnsynced(u.ID, desc2.gen), false)
	equal(t, s.isGenUnsynced(u.ID, desc3.gen), true)
}

type failAfterNReader struct {
	r      io.ReadCloser
	remain int
	err    error
}

func (f *failAfterNReader) Read(p []byte) (int, error) {
	if f.remain <= 0 {
		return 0, f.err
	}
	if len(p) > f.remain {
		p = p[:f.remain]
	}
	n, err := f.r.Read(p)
	f.remain -= n
	return n, err
}

func (f *failAfterNReader) Close() error {
	return f.r.Close()
}

// Astra B2: Operational I/O errors while reading snapshot.prev.bin after opening
// MUST NOT be misclassified as ErrCorrupt, and Open() MUST fail closed without
// running startup GC that would delete generations unique to snapshot.prev.bin.
func TestAstraB2PrevSnapshotReadIOErrorSkipsGC(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Prev Checkpoint"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "b2-user", Handle: "b2user"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	prevGen := s.currentGens[u.ID].gen
	prevGenPath := userGenPath(dir, u.ID, prevGen)

	// Mutate and compact again so prevGen is referenced ONLY by snapshot.prev.bin.
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "Gen2"}))
	check(t, s.Compact())
	curGen := s.currentGens[u.ID].gen
	if curGen == prevGen {
		t.Fatalf("expected new generation on second Compact, got same gen %d", curGen)
	}
	check(t, s.Close())

	// Direct check: operational read errors (EIO, ENOENT after open, ErrClosedPipe)
	// must NOT wrap ErrCorrupt.
	prevSnapPath := filepath.Join(dir, "snapshot.prev.bin")
	prevBytes := capture(os.ReadFile(prevSnapPath)).must(t)
	for _, injected := range []error{syscall.EIO, syscall.ENOENT, io.ErrClosedPipe} {
		for _, failAt := range []int{0, snapHeader, snapHeader + 8} {
			r := &failAfterNReader{
				r:      io.NopCloser(bytes.NewReader(prevBytes)),
				remain: failAt,
				err:    injected,
			}
			_, err := readSnapshotMetaFromReader(r, int64(len(prevBytes)), snapshotReadOpts{})
			if !errors.Is(err, injected) {
				t.Fatalf("failAt=%d: expected wrapped %v, got %v", failAt, injected, err)
			}
			if errors.Is(err, ErrCorrupt) {
				t.Fatalf("failAt=%d: operational read error %v was misclassified as ErrCorrupt: %v", failAt, injected, err)
			}
		}
	}

	// End-to-end check: inject post-open syscall.EIO, post-open read syscall.ENOENT,
	// and post-open Stat syscall.ENOENT during Open()'s loadPrevSnapshotGens;
	// none may be suppressed as missing or corrupt (Astra B2 + H-B).
	origOpenPrev := openPrevSnapshot
	for _, tc := range []struct {
		name     string
		injected error
		onStat   bool
	}{
		{"read_EIO", syscall.EIO, false},
		{"read_ENOENT", syscall.ENOENT, false},
		{"stat_ENOENT", syscall.ENOENT, true},
	} {
		openPrevSnapshot = func(path string) (io.ReadCloser, int64, bool, error) {
			f, err := os.Open(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, 0, false, nil
				}
				return nil, 0, true, err
			}
			if tc.onStat {
				_ = f.Close()
				return nil, 0, true, tc.injected
			}
			info, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return nil, 0, true, err
			}
			return &failAfterNReader{r: f, remain: snapHeader, err: tc.injected}, info.Size(), true, nil
		}
		_, openErr := Open(dir, Options{})
		openPrevSnapshot = origOpenPrev

		if !errors.Is(openErr, tc.injected) {
			t.Fatalf("%s: expected Open to fail with %v, got %v", tc.name, tc.injected, openErr)
		}
		if errors.Is(openErr, ErrCorrupt) {
			t.Fatalf("%s: Open misclassified snapshot.prev.bin %v as ErrCorrupt: %v", tc.name, tc.injected, openErr)
		}
		// Crucial: startup GC must NOT have run — prevGenPath must still exist!
		if _, err := os.Stat(prevGenPath); err != nil {
			t.Fatalf("%s: prev-snapshot generation %q was deleted after %v: %v", tc.name, prevGenPath, tc.injected, err)
		}
	}

	// Once I/O recovers, Open succeeds and preserves prevGen in s.prevGens.
	reopened := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, reopened.Close()) })
	equal(t, reopened.prevGens[u.ID].gen, prevGen)
	if _, err := os.Stat(prevGenPath); err != nil {
		t.Fatalf("prev-snapshot generation %q missing after clean Open: %v", prevGenPath, err)
	}
}

// Astra H1: When snapshot.bin is missing and users/ has generation files, a WAL
// starting at LSN 1 that was truncated after CreateUser (missing later library
// mutations recorded in the PZU1 header's includedLSN) MUST fail closed in both
// Open() and SalvageDir() without deleting the user generation files.
func TestAstraH1TruncatedWALWithUsersDirFailsClosed(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	w := capture(s.PutWork(model.Work{Title: "WAL Only Book"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "h1-user", Handle: "h1user"})).must(t)
	walAfterCreateUser := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(t)

	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	desc := capture(s.flushSlot(s.libs[u.ID], false, false, true, false)).must(t)
	if desc.gen == 0 || desc.includedLSN <= 2 {
		t.Fatalf("expected flushed gen with includedLSN > 2, got %+v", desc)
	}
	genPath := userGenPath(dir, u.ID, desc.gen)
	check(t, s.Close())

	// Confirm no snapshot.bin exists and genPath is on disk.
	if _, err := os.Stat(filepath.Join(dir, "snapshot.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no snapshot.bin, err=%v", err)
	}
	if _, err := os.Stat(genPath); err != nil {
		t.Fatalf("expected %q to exist: %v", genPath, err)
	}

	// Case 1: Truncate wal.log back to just after CreateUser (valid WAL starting at LSN 1,
	// user account exists, but user book mutation at LSN 3 is missing).
	truncDir := t.TempDir()
	fuzzV2CopyTree(t, dir, truncDir)
	check(t, os.WriteFile(filepath.Join(truncDir, "wal.log"), walAfterCreateUser, 0600))
	truncGenPath := userGenPath(truncDir, u.ID, desc.gen)

	expect(t, capture(Open(truncDir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(truncDir, filepath.Join(t.TempDir(), "out1"))).err, ErrCorrupt)
	if _, err := os.Stat(truncGenPath); err != nil {
		t.Fatalf("user gen %q was deleted despite truncated WAL: %v", truncGenPath, err)
	}

	// Case 2: WAL reaches LSN 3 via an unrelated PutWork frame (so store LSN == includedLSN,
	// user exists, WAL starts at LSN 1, yet slot.lastMutLSN == 0 < includedLSN).
	divergentDir := t.TempDir()
	fuzzV2CopyTree(t, truncDir, divergentDir)
	extraWorkFrame := capture(encodeFrame(nil, opWork, &model.Work{ID: 2, Title: "Divergent"}, 2)).must(t)
	check(t, os.WriteFile(filepath.Join(divergentDir, "wal.log"), append(append([]byte(nil), walAfterCreateUser...), extraWorkFrame...), 0600))
	divGenPath := userGenPath(divergentDir, u.ID, desc.gen)

	expect(t, capture(Open(divergentDir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(divergentDir, filepath.Join(t.TempDir(), "out2"))).err, ErrCorrupt)
	if _, err := os.Stat(divGenPath); err != nil {
		t.Fatalf("user gen %q was deleted despite divergent WAL: %v", divGenPath, err)
	}

	// Case 3: Corrupt PZU1 header in users/ must also fail closed without GC.
	corruptHdrDir := t.TempDir()
	fuzzV2CopyTree(t, dir, corruptHdrDir)
	corruptGenPath := userGenPath(corruptHdrDir, u.ID, desc.gen)
	rawGen := capture(os.ReadFile(corruptGenPath)).must(t)
	rawGen[0] ^= 0xff // break PZU1 magic
	check(t, os.WriteFile(corruptGenPath, rawGen, 0600))

	expect(t, capture(Open(corruptHdrDir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(corruptHdrDir, filepath.Join(t.TempDir(), "out3"))).err, ErrCorrupt)
	if _, err := os.Stat(corruptGenPath); err != nil {
		t.Fatalf("corrupt-header gen %q was deleted: %v", corruptGenPath, err)
	}

	// Case 4: Intact WAL covering LSN 1..3 succeeds cleanly and recovers the book.
	okDir := t.TempDir()
	fuzzV2CopyTree(t, dir, okDir)
	recovered := capture(Open(okDir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, recovered.Close()) })
	check(t, recovered.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b.ID)
		equal(t, ok, true)
		equal(t, got.WorkID, w.ID)
		return nil
	}))
}

// Astra H-C + L-A: Lowering includedLSN in a PZU1 header without recomputing its
// trailing IEEE CRC32 MUST fail closed with ErrCorrupt in both Open() and
// SalvageDir() while preserving the user generation file; and a nil slot in
// verifyUserGenFileCovered must return ErrCorrupt without nil-dereference panic.
func TestAstraH1CorruptIncludedLSNRejectedByCRC(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	w := capture(s.PutWork(model.Work{Title: "CRC Guard Book"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "hc-user", Handle: "hcuser"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	walAtBook := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(t)

	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "Later Mutation"}))
	desc := capture(s.flushSlot(s.libs[u.ID], false, false, true, false)).must(t)
	if desc.gen == 0 || desc.includedLSN <= 3 {
		t.Fatalf("expected flushed gen with includedLSN > 3, got %+v", desc)
	}
	genPath := userGenPath(dir, u.ID, desc.gen)
	check(t, s.Close())

	// Case 1: Intact WAL, but header includedLSN lowered without updating CRC32.
	loweredDir := t.TempDir()
	fuzzV2CopyTree(t, dir, loweredDir)
	loweredGenPath := userGenPath(loweredDir, u.ID, desc.gen)
	raw := capture(os.ReadFile(loweredGenPath)).must(t)
	byteOrder.PutUint64(raw[20:28], 1) // lower includedLSN without updating CRC
	check(t, os.WriteFile(loweredGenPath, raw, 0600))

	expect(t, capture(Open(loweredDir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(loweredDir, filepath.Join(t.TempDir(), "out1"))).err, ErrCorrupt)
	if _, err := os.Stat(loweredGenPath); err != nil {
		t.Fatalf("user gen %q was deleted despite corrupt CRC: %v", loweredGenPath, err)
	}

	// Case 2: Truncated WAL (missing shelf mutation) + header includedLSN lowered
	// to match truncated WAL's lastMutLSN without updating CRC32.
	truncDir := t.TempDir()
	fuzzV2CopyTree(t, dir, truncDir)
	check(t, os.WriteFile(filepath.Join(truncDir, "wal.log"), walAtBook, 0600))
	truncGenPath := userGenPath(truncDir, u.ID, desc.gen)
	rawTrunc := capture(os.ReadFile(truncGenPath)).must(t)
	byteOrder.PutUint64(rawTrunc[20:28], 3) // matches truncated WAL lastMutLSN, stale CRC
	check(t, os.WriteFile(truncGenPath, rawTrunc, 0600))

	expect(t, capture(Open(truncDir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(truncDir, filepath.Join(t.TempDir(), "out2"))).err, ErrCorrupt)
	if _, err := os.Stat(truncGenPath); err != nil {
		t.Fatalf("user gen %q was deleted despite truncated WAL + bad CRC: %v", truncGenPath, err)
	}

	// Case 3 (Astra L-A): verifyUserGenFileCovered with nil slot must return
	// ErrCorrupt cleanly without nil-pointer dereference.
	nilSlotStore := newStore(dir)
	nilSlotStore.lsn.Store(desc.includedLSN)
	nilSlotStore.libs = make([]*userSlot, u.ID+1) // s.libs[u.ID] == nil
	expect(t, nilSlotStore.verifyUserGenFileCovered(genPath, u.ID, desc.gen), ErrCorrupt)
}

// Astra H4: Backup() and SalvageDir() must share LOCK mutual exclusion with Open()
// on the destination directory so concurrent Open(dest) and Backup/SalvageDir(dest)
// can never race or clobber wal.log.
func TestAstraH4ConcurrentOpenAndBackupDestinationExcluded(t *testing.T) {
	srcDir := t.TempDir()
	s := capture(Open(srcDir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.PutWork(model.Work{Title: "Source Book"})).must(t)
	check(t, s.Compact())

	// 1. Holding LOCK on destDir immediately rejects both Backup and SalvageDir.
	lockedDest := t.TempDir()
	lock := capture(acquireDirLock(lockedDest)).must(t)
	expect(t, s.Backup(lockedDest), ErrConflict)
	expect(t, capture(SalvageDir(srcDir, lockedDest)).err, ErrConflict)
	// Neither Backup nor SalvageDir may have created .backup.incomplete or wal.log.
	for _, forbidden := range []string{backupIncompleteMarker, "wal.log", "snapshot.bin"} {
		if _, err := os.Lstat(filepath.Join(lockedDest, forbidden)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("locked dest must not contain %q, err=%v", forbidden, err)
		}
	}
	check(t, lock.Close())

	// 2. While Backup() is in-flight holding dest LOCK, Open(dest) fails immediately with ErrConflict.
	inFlightDest := filepath.Join(t.TempDir(), "inflight-backup")
	var openErrWhileBackup error
	s.fault = func(point string) error {
		if point == "backup.rename_snap" {
			_, openErrWhileBackup = Open(inFlightDest, Options{})
		}
		return nil
	}
	check(t, s.Backup(inFlightDest))
	s.fault = nil
	expect(t, openErrWhileBackup, ErrConflict)
	equal(t, capture(VerifyBackup(inFlightDest)).must(t), s.LSN())
	// Backup cleans up LOCK upon completion so read-only verification sees no LOCK.
	if _, err := os.Lstat(filepath.Join(inFlightDest, "LOCK")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected LOCK removed after Backup completion, err=%v", err)
	}

	// 3. Concurrent race between Open(dest) and Backup(dest) on a fresh directory:
	// mutual exclusion guarantees no corruption or interleaved wal.log writes.
	for i := range 12 {
		raceDest := filepath.Join(t.TempDir(), fmt.Sprintf("race-%d", i))
		check(t, os.MkdirAll(raceDest, 0700))

		start := make(chan struct{})
		var (
			wg        sync.WaitGroup
			openStore *Store
			openErr   error
			backupErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			openStore, openErr = Open(raceDest, Options{DisableSync: true})
		}()
		go func() {
			defer wg.Done()
			<-start
			backupErr = s.Backup(raceDest)
		}()
		close(start)
		wg.Wait()

		switch {
		case openErr == nil && backupErr == nil:
			// Only valid if Backup finished completely before Open acquired LOCK,
			// in which case Open opened the published backup store!
			equal(t, openStore.LSN(), s.LSN())
			check(t, openStore.VerifyInvariants())
			check(t, openStore.Close())
		case openErr == nil:
			expect(t, backupErr, ErrConflict)
			check(t, openStore.VerifyInvariants())
			check(t, openStore.Close())
		case backupErr == nil:
			if !errors.Is(openErr, ErrConflict) && !errors.Is(openErr, ErrCorrupt) {
				t.Fatalf("iter %d: unexpected Open error while Backup succeeded: %v", i, openErr)
			}
			equal(t, capture(VerifyBackup(raceDest)).must(t), s.LSN())
		default:
			t.Fatalf("iter %d: both Open (%v) and Backup (%v) failed", i, openErr, backupErr)
		}
	}
}

// Astra M1: Sparse files with huge declared logical size and forged record counts
// MUST be rejected with ErrCorrupt without huge preallocation / OOM.
func TestAstraM1SparseFileForgedCountsNoOOM(t *testing.T) {
	const (
		sparseSize  = int64(1 << 30) // 1 GiB logical size (~4 KiB physical)
		forgedCount = uint32(50_000_000)
	)

	// 1. Sparse v2 snapshot.bin with forged recCounts = 50,000,000.
	t.Run("sparse_snapshot_v2", func(t *testing.T) {
		dir := t.TempDir()
		snapPath := filepath.Join(dir, "snapshot.bin")
		f := capture(os.OpenFile(snapPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)).must(t)
		var hdr [snapHeader]byte
		copy(hdr[0:4], snapMagic)
		byteOrder.PutUint32(hdr[4:8], snapVersionV2)
		byteOrder.PutUint64(hdr[8:16], 1)

		c := codec{dst: make([]byte, 0, 64)}
		forged := counts{forgedCount, forgedCount, forgedCount, 0, 0, 0}
		c.counts(&forged)
		var recHdr [recHeader]byte
		recHdr[0] = recCounts
		byteOrder.PutUint32(recHdr[1:], uint32(len(c.dst)))

		_, err := f.Write(hdr[:])
		check(t, err)
		_, err = f.Write(recHdr[:])
		check(t, err)
		_, err = f.Write(c.dst)
		check(t, err)
		check(t, f.Truncate(sparseSize))
		check(t, f.Close())

		var mBefore, mAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&mBefore)

		expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)

		runtime.ReadMemStats(&mAfter)
		if delta := mAfter.TotalAlloc - mBefore.TotalAlloc; delta > 64<<20 {
			t.Fatalf("sparse snapshot v2 triggered excessive allocations: %d bytes", delta)
		}
	})

	// 2. Sparse v1 snapshot.bin with forged recCounts = 50,000,000.
	t.Run("sparse_snapshot_v1", func(t *testing.T) {
		dir := t.TempDir()
		snapPath := filepath.Join(dir, "snapshot.bin")
		f := capture(os.OpenFile(snapPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)).must(t)
		var hdr [snapHeader]byte
		copy(hdr[0:4], snapMagic)
		byteOrder.PutUint32(hdr[4:8], snapVersionV1)
		byteOrder.PutUint64(hdr[8:16], 1)

		c := codec{dst: make([]byte, 0, 64)}
		forged := counts{forgedCount, 0, 0, 0, forgedCount, 0}
		c.counts(&forged)
		var recHdr [recHeader]byte
		recHdr[0] = recCounts
		byteOrder.PutUint32(recHdr[1:], uint32(len(c.dst)))

		_, err := f.Write(hdr[:])
		check(t, err)
		_, err = f.Write(recHdr[:])
		check(t, err)
		_, err = f.Write(c.dst)
		check(t, err)
		check(t, f.Truncate(sparseSize))
		check(t, f.Close())

		var mBefore, mAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&mBefore)

		expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)

		runtime.ReadMemStats(&mAfter)
		if delta := mAfter.TotalAlloc - mBefore.TotalAlloc; delta > 64<<20 {
			t.Fatalf("sparse snapshot v1 triggered excessive allocations: %d bytes", delta)
		}
	})

	// 3. Sparse PZU1 user file (1 GiB logical) with forged 50M book/read/log counts
	// + valid v2 manifest referencing it (also exercising verifyLibrariesStreaming's idBitset).
	t.Run("sparse_pzu1_and_verify_streaming", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		u := capture(s.CreateUser(model.User{Key: "sparse", Handle: "sparse"})).must(t)
		check(t, s.Compact())
		check(t, s.Close())

		// Write 1 GiB sparse PZU1 file for user 1 with forged counts = 50_000_000.
		const gen uint64 = 1
		pzuPath := userGenPath(dir, u.ID, gen)
		check(t, os.MkdirAll(filepath.Dir(pzuPath), 0700))
		f := capture(os.OpenFile(pzuPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)).must(t)
		var phdr [userFileHeader]byte
		copy(phdr[0:4], userFileMagic)
		byteOrder.PutUint16(phdr[4:6], userFileVersion)
		byteOrder.PutUint32(phdr[8:12], u.ID)
		byteOrder.PutUint64(phdr[12:20], gen)
		byteOrder.PutUint64(phdr[20:28], 1)
		byteOrder.PutUint32(phdr[28:32], forgedCount) // bookCount
		byteOrder.PutUint32(phdr[32:36], forgedCount) // readCount
		byteOrder.PutUint32(phdr[36:40], 10_000_000)  // logCount
		byteOrder.PutUint32(phdr[40:44], 10_000_000)  // jobCount
		_, err := f.Write(phdr[:])
		check(t, err)
		check(t, f.Truncate(sparseSize))
		check(t, f.Close())

		// Direct decodeUserGenReader test on sparse PZU1.
		var mBefore, mAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&mBefore)

		rf := capture(os.Open(pzuPath)).must(t)
		_, _, decErr := decodeUserGenReader(rf, sparseSize, u.ID, gen, nil, false, 0, 0, 0, 0, nil)
		check(t, rf.Close())
		expect(t, decErr, ErrCorrupt)

		// Also craft a valid-CRC v2 snapshot.bin whose recGlobalSeq & recUserGen
		// match the 1 GiB sparse PZU1 file so VerifyBackup enters verifyLibrariesStreaming().
		baseSnap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
		shdr, srecs, _ := parseSnapshotV2Raw(t, baseSnap)
		var outRecs []rawRecord
		for _, r := range srecs {
			switch r.op {
			case recCounts:
				var cnt counts
				c := codec{src: r.payload, decoding: true}
				c.counts(&cnt)
				cnt[3] = forgedCount
				cnt[4] = forgedCount
				cnt[5] = 10_000_000
				enc := codec{}
				enc.counts(&cnt)
				outRecs = append(outRecs, rawRecord{op: recCounts, payload: enc.dst})
			case recGlobalSeq:
				gseq := globalSeqRecord{
					maxBookID: forgedCount,
					maxReadID: forgedCount,
					maxLogID:  10_000_000,
					maxJobID:  10_000_000,
					lastGen:   gen,
				}
				encPayload := capture(encode(nil, &gseq)).must(t)
				outRecs = append(outRecs, rawRecord{op: recGlobalSeq, payload: encPayload})
			default:
				outRecs = append(outRecs, r)
			}
		}
		desc := userGenDesc{
			userID:      u.ID,
			gen:         gen,
			includedLSN: 1,
			byteLen:     uint64(sparseSize),
			crc32:       crc32.ChecksumIEEE(phdr[:]),
			bookCount:   forgedCount,
			readCount:   forgedCount,
			logCount:    10_000_000,
			jobCount:    10_000_000,
		}
		descPayload := capture(encode(nil, &desc)).must(t)
		outRecs = append(outRecs, rawRecord{op: recUserGen, payload: descPayload})

		// Rebuild snapshot with valid CRC32.
		var buf bytes.Buffer
		buf.Write(shdr[:])
		var rh [recHeader]byte
		for _, r := range outRecs {
			rh[0] = r.op
			binary.LittleEndian.PutUint32(rh[1:], uint32(len(r.payload)))
			buf.Write(rh[:])
			buf.Write(r.payload)
		}
		var trailer [crcSize]byte
		binary.LittleEndian.PutUint32(trailer[:], crc32.ChecksumIEEE(buf.Bytes()))
		buf.Write(trailer[:])
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buf.Bytes(), 0600))

		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)

		runtime.ReadMemStats(&mAfter)
		if delta := mAfter.TotalAlloc - mBefore.TotalAlloc; delta > 64<<20 {
			t.Fatalf("sparse PZU1 / VerifyBackup triggered excessive allocations: %d bytes", delta)
		}
	})

	// 4. Unit-test chunked idBitset mode (maxID > idBitsetDenseLimit).
	t.Run("chunked_idBitset", func(t *testing.T) {
		bs := newIDBitset(50_000_000)
		equal(t, bs.add(0), false)
		equal(t, bs.add(50_000_001), false)
		equal(t, bs.add(1), true)
		equal(t, bs.add(1), false)
		equal(t, bs.add(50_000_000), true)
		equal(t, bs.add(50_000_000), false)
		equal(t, bs.count, uint64(2))
		equal(t, bs.complete(), false)
		if len(bs.chunks) != 2 {
			t.Fatalf("expected exactly 2 on-demand chunks, got %d", len(bs.chunks))
		}
	})
}

// Astra M2: SalvageDir must unconditionally reject .backup.incomplete and wal.tmp
// even when snapshot.bin and snapshot.prev.bin are otherwise valid.
func TestAstraM2SalvageRejectsIncompleteMarkersWithValidSnapshot(t *testing.T) {
	baseDir := t.TempDir()
	s := capture(Open(baseDir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Valid Snapshot"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "m2-user", Handle: "m2user"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusFinished})).must(t)
	check(t, s.Compact())
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "Second"}))
	check(t, s.Compact()) // produces both valid snapshot.bin and valid snapshot.prev.bin
	check(t, s.Close())

	for _, marker := range []string{backupIncompleteMarker, "wal.tmp"} {
		t.Run(marker, func(t *testing.T) {
			src := t.TempDir()
			fuzzV2CopyTree(t, baseDir, src)
			check(t, os.WriteFile(filepath.Join(src, marker), []byte("interrupted"), 0600))

			expect(t, capture(Open(src, Options{})).err, ErrCorrupt)
			rep := capture(InspectDir(src)).must(t)
			equal(t, rep.IncompleteBackup, true)

			dest := filepath.Join(t.TempDir(), "salvaged")
			expect(t, capture(SalvageDir(src, dest)).err, ErrCorrupt)
		})
	}
}

// Astra M3: Pinning >= 256 tail entries in the resident LRU must NEVER starve
// eviction of unpinned eligible residents farther forward in the list.
func TestAstraM3PinnedTailDoesNotStarveEviction(t *testing.T) {
	t.Run("max_resident_cap", func(t *testing.T) {
		dir := t.TempDir()
		// Open without background evictor goroutine so setup is 100% deterministic
		// before invoking evictSweep() explicitly.
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })

		const (
			pinnedCount   = 300
			unpinnedCount = 10
			totalUsers    = pinnedCount + unpinnedCount
		)
		uids := make([]uint32, totalUsers)
		for i := range totalUsers {
			u := capture(s.CreateUser(model.User{
				Key:    fmt.Sprintf("m3-cap-%d", i),
				Handle: fmt.Sprintf("m3cap%d", i),
			})).must(t)
			uids[i] = u.ID
		}
		equal(t, s.residentUsersCount(), totalUsers)

		// Pin the 300 oldest (tail) users directly without moving them to MRU head.
		pinnedSlots := make([]*userSlot, pinnedCount)
		for i := range pinnedCount {
			slot := s.libs[uids[i]]
			slot.stateMu.Lock()
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			slot.stateMu.Unlock()
			pinnedSlots[i] = slot
		}
		defer func() {
			for _, slot := range pinnedSlots {
				s.unpinLibrary(slot)
			}
		}()

		s.opts.MaxResidentUsers = pinnedCount
		// Single evictSweep() must skip all 300 pinned tail entries and evict the 10 unpinned users.
		s.evictSweep()
		equal(t, s.residentUsersCount(), pinnedCount)
		for i := pinnedCount; i < totalUsers; i++ {
			slot := s.libs[uids[i]]
			slot.stateMu.Lock()
			st := slot.state
			slot.stateMu.Unlock()
			if st != stateCold {
				t.Fatalf("expected unpinned user %d (pos %d beyond pinned tail) to be evicted to stateCold, got state %d", uids[i], i, st)
			}
		}
	})

	t.Run("idle_ttl_with_pinned_tail", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })

		const (
			pinnedCount   = 300
			unpinnedCount = 10
			totalUsers    = pinnedCount + unpinnedCount
		)
		uids := make([]uint32, totalUsers)
		for i := range totalUsers {
			u := capture(s.CreateUser(model.User{
				Key:    fmt.Sprintf("m3-ttl-%d", i),
				Handle: fmt.Sprintf("m3ttl%d", i),
			})).must(t)
			uids[i] = u.ID
		}
		pinnedSlots := make([]*userSlot, pinnedCount)
		for i := range pinnedCount {
			slot := s.libs[uids[i]]
			slot.stateMu.Lock()
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			slot.stateMu.Unlock()
			pinnedSlots[i] = slot
		}
		defer func() {
			for _, slot := range pinnedSlots {
				s.unpinLibrary(slot)
			}
		}()

		s.opts.UserIdleTTL = 25 * time.Millisecond
		time.Sleep(40 * time.Millisecond)
		s.evictSweep()
		equal(t, s.residentUsersCount(), pinnedCount)
		for i := pinnedCount; i < totalUsers; i++ {
			slot := s.libs[uids[i]]
			slot.stateMu.Lock()
			st := slot.state
			slot.stateMu.Unlock()
			if st != stateCold {
				t.Fatalf("expected idle unpinned user %d to be evicted, got state %d", uids[i], st)
			}
		}
	})

	t.Run("all_pinned_terminates", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })

		const totalUsers = 310
		slots := make([]*userSlot, totalUsers)
		for i := range totalUsers {
			u := capture(s.CreateUser(model.User{
				Key:    fmt.Sprintf("m3-all-%d", i),
				Handle: fmt.Sprintf("m3all%d", i),
			})).must(t)
			slot := s.libs[u.ID]
			slot.stateMu.Lock()
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			slot.stateMu.Unlock()
			slots[i] = slot
		}
		defer func() {
			for _, slot := range slots {
				s.unpinLibrary(slot)
			}
		}()

		s.opts.MaxResidentUsers = 100
		s.evictSweep()
		equal(t, s.residentUsersCount(), totalUsers)
	})
}

// Astra M-A: Consecutive eviction sweeps with MaxResidentUsers must evict the
// oldest unpinned residents in strict LRU order (never carrying lruCursor past
// unpinned candidates to evict recently used entries on the next sweep).
func TestAstraMAEvictSweepPreservesLRUOrder(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	const maxRes = 64
	uids := make([]uint32, 0, maxRes+2)
	for i := range maxRes + 1 { // 65 unpinned residents: uids[0] oldest .. uids[64] newest
		u := capture(s.CreateUser(model.User{
			Key:    fmt.Sprintf("ma-lru-%d", i),
			Handle: fmt.Sprintf("malru%d", i),
		})).must(t)
		uids = append(uids, u.ID)
	}
	equal(t, s.residentUsersCount(), maxRes+1)

	slotState := func(uid uint32) uint8 {
		slot := s.libs[uid]
		slot.stateMu.Lock()
		defer slot.stateMu.Unlock()
		return slot.state
	}

	// Sweep 1: 65 residents, cap 64 -> must evict ONLY the oldest (uids[0]).
	s.opts.MaxResidentUsers = maxRes
	s.evictSweep()
	equal(t, s.residentUsersCount(), maxRes)
	equal(t, slotState(uids[0]), stateCold)
	for i := 1; i < len(uids); i++ {
		if st := slotState(uids[i]); st != stateHot {
			t.Fatalf("after sweep 1: expected uids[%d] (id=%d) hot, got state %d", i, uids[i], st)
		}
	}

	// Add 1 new resident (now 65 residents: uids[1] oldest .. uids[65] newest).
	uNext := capture(s.CreateUser(model.User{Key: "ma-lru-next", Handle: "malrunext"})).must(t)
	uids = append(uids, uNext.ID)
	equal(t, s.residentUsersCount(), maxRes+1)

	// Sweep 2: must evict the second oldest (uids[1]), NOT the newest (uids[64] or uids[65])!
	s.evictSweep()
	equal(t, s.residentUsersCount(), maxRes)
	equal(t, slotState(uids[0]), stateCold)
	equal(t, slotState(uids[1]), stateCold)
	for i := 2; i < len(uids); i++ {
		if st := slotState(uids[i]); st != stateHot {
			t.Fatalf("after sweep 2: expected uids[%d] (id=%d) hot, got state %d", i, uids[i], st)
		}
	}
}

// Astra M-B: Backup() and SalvageDir() must atomically reject any destination
// containing a pre-existing LOCK file (even unlocked) with ErrConflict and never
// delete or take over that LOCK file.
func TestAstraMBBackupAndSalvageRejectPreExistingLock(t *testing.T) {
	srcDir := t.TempDir()
	s := capture(Open(srcDir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.PutWork(model.Work{Title: "Lock Guard"})).must(t)
	check(t, s.Compact())

	destDir := t.TempDir()
	lockPath := filepath.Join(destDir, "LOCK")
	sentinel := []byte("preexisting-store-lock")
	check(t, os.WriteFile(lockPath, sentinel, 0600))

	expect(t, s.Backup(destDir), ErrConflict)
	expect(t, capture(SalvageDir(srcDir, destDir)).err, ErrConflict)

	got := capture(os.ReadFile(lockPath)).must(t)
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("pre-existing LOCK was modified or replaced: got %q, want %q", got, sentinel)
	}
	for _, forbidden := range []string{backupIncompleteMarker, "wal.log", "snapshot.bin"} {
		if _, err := os.Lstat(filepath.Join(destDir, forbidden)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dest with pre-existing LOCK must not contain %q, err=%v", forbidden, err)
		}
	}
}
