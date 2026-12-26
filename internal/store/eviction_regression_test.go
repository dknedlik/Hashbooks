package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

// B1: Publishing activeGens MUST happen-before clearing dirtyUsers so Compact()/Backup()
// never snapshot a stale generation and truncate away a count-preserving mutation (e.g. Rating).
func TestB1DirtyEvictionPublishOrderNoLostRatingMutation(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Dune"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 10})).must(t)
	check(t, s.Compact())

	// Repeatedly race count-preserving Rating mutations + dirty eviction + Compact().
	for r := uint8(11); r <= 20; r++ {
		b.Rating = model.Rating(r)
		b = capture(s.PutUserBook(u.ID, b)).must(t)

		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
			check(t, err)
		})
		wg.Go(func() {
			check(t, s.Compact())
		})
		wg.Wait()

		// Re-check on disk via fresh VerifyBackup & in-process ViewLibrary.
		equal(t, capture(VerifyBackup(dir)).must(t), s.LSN())
		check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
			got, ok := v.GetBookByID(b.ID)
			equal(t, ok, true)
			equal(t, got.Rating, model.Rating(r))
			return nil
		}))
	}
	check(t, s.Close())

	// Reopen from v2 checkpoint (WAL empty!) and verify final rating 20 survived!
	reopened := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, reopened.Close()) })
	check(t, reopened.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b.ID)
		equal(t, ok, true)
		equal(t, got.Rating, model.Rating(20))
		return nil
	}))
}

// B2: Batch split in flushGroup MUST clear any temporarily borrowed r.slot before unpinning
// so a requeued request never accesses an unpinned (or evicted) slot.
func TestB2GroupCommitBatchSplitClearsTempPin(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	alice := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	check(t, s.Compact())
	// Hydrate alice so she starts stateHot and clean.
	check(t, s.ViewLibrary(alice.ID, func(LibraryView) error { return nil }))

	bigWork := model.Work{Title: "Big", Authors: []string{strings.Repeat("A", maxGroupBytes-64)}}
	smart := smartShelfRecord{user: alice.ID, shelf: model.SmartShelf{Name: "SplitShelf", ShelfSlot: -1}}
	reqs := []*commitReq{
		{op: opWork, record: &bigWork},
		{op: opSmartShelf, record: &smart}, // slot == nil -> temporarily pinned in flushGroup, then split!
	}

	done := s.flushGroup(reqs)
	equal(t, done, 1)
	check(t, reqs[0].err)
	// Crucial B2 check: borrowed slot must be cleared on requeued reqs[1], and pin count == 0!
	if reqs[1].slot != nil {
		t.Fatal("requeued commitReq retained unpinned borrowed slot")
	}
	equal(t, s.libs[alice.ID].pinsAtomic.Load(), int32(0))

	// Evict alice to stateCold before retrying reqs[1]: must return errRetryPin (never panic on nil lib)!
	equal(t, s.evictCleanSlot(s.libs[alice.ID]), true)
	done = s.flushGroup(reqs[1:])
	equal(t, done, 1)
	expect(t, reqs[1].err, errRetryPin)
}

// B3: Runtime generations written with DisableSync: true are tracked as unsynced
// and durably synced when promoted by Compact() or Backup().
func TestB3DisableSyncPromotionMarksSynced(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Sync Track"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)

	// Runtime eviction with DisableSync: true marks generation unsynced.
	desc, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
	check(t, err)
	equal(t, s.isGenUnsynced(u.ID, desc.gen), true)

	// Backup() must durably sync the unsynced runtime generation before completing.
	bdir := filepath.Join(t.TempDir(), "backup")
	check(t, s.Backup(bdir))
	equal(t, s.isGenUnsynced(u.ID, desc.gen), false)
	equal(t, capture(VerifyBackup(bdir)).must(t), s.LSN())

	// Mutate again, dirty-evict with DisableSync: true, then promote via Compact().
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 1, Name: "Shelf"}))
	desc2, err := s.flushSlot(s.libs[u.ID], false, true, true, false)
	check(t, err)
	equal(t, s.isGenUnsynced(u.ID, desc2.gen), true)
	check(t, s.Compact())
	equal(t, s.isGenUnsynced(u.ID, desc2.gen), false)
	equal(t, capture(VerifyBackup(dir)).must(t), s.LSN())
}

// B4: Failed backup after partial atomic rename MUST keep .backup.incomplete
// and must NOT delete users/ while leaving snapshot.bin exposed.
func TestB4BackupPartialPublishKeepsIncompleteMarker(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Partial Publish"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)

	for _, point := range []string{"backup.rename_snap", "backup.final_sync"} {
		t.Run(point, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "partial")
			injected := errors.New("injected " + point)
			s.fault = func(at string) error {
				if at == point {
					return injected
				}
				return nil
			}
			expect(t, s.Backup(dest), injected)
			s.fault = nil

			// .backup.incomplete MUST remain on disk!
			if _, err := os.Lstat(filepath.Join(dest, backupIncompleteMarker)); err != nil {
				t.Fatalf("expected %s retained after %s failure: %v", backupIncompleteMarker, point, err)
			}
			// users/ must NOT have been wiped after renames started!
			if point == "backup.final_sync" {
				if len(listAllUserGenFiles(t, dest)) == 0 {
					t.Fatal("users/ was deleted after snapshot.bin rename")
				}
			}
			expect(t, capture(Open(dest, Options{})).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dest)).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dest)).err, ErrCorrupt)
		})
	}
}

// B5: Concurrent backups targeting the same destination MUST serialize via exclusive
// .backup.incomplete creation; loser returns ErrConflict without harming winner.
func TestB5ConcurrentBackupSameDestinationNoDestruction(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Race Backup"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice", TOTPSecretEnc: []byte{1, 2, 3}})).must(t)
	capture(s.TOTPKey()).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())

	for range 8 {
		dest := filepath.Join(t.TempDir(), "shared-dest")
		start := make(chan struct{})
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				<-start
				errs[i] = s.Backup(dest)
			})
		}
		close(start)
		wg.Wait()

		okCount := 0
		conflictCount := 0
		for _, err := range errs {
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, ErrConflict):
				conflictCount++
			default:
				t.Fatalf("unexpected backup error: %v", err)
			}
		}
		equal(t, okCount, 1)
		equal(t, conflictCount, len(errs)-1)
		equal(t, capture(VerifyBackupStructural(dest)).must(t), s.LSN())
		equal(t, capture(VerifyBackup(dest)).must(t), s.LSN())
	}
}

// B6: Compact() and Backup() must structurally verify reused cold generations BEFORE
// overwriting snapshot.prev.bin, truncating WAL, or publishing a corrupt backup.
func TestB6CompactAndBackupRejectCorruptOrMissingSourceGen(t *testing.T) {
	for _, mode := range []string{"corrupt", "missing"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{})).must(t)
			t.Cleanup(func() { check(t, s.Close()) })
			w := capture(s.PutWork(model.Work{Title: "Source Check"})).must(t)
			u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
			capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
			check(t, s.Compact())
			genPath := userGenPath(dir, u.ID, s.currentGens[u.ID].gen)
			equal(t, s.evictCleanSlot(s.libs[u.ID]), true)

			// Write a catalog WAL record so WAL is non-empty and snapshot.bin is preserved.
			capture(s.PutWork(model.Work{Title: "Post-Compact Work"})).must(t)
			walBefore := s.WALBytes()
			snapBefore := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)

			if mode == "corrupt" {
				data := capture(os.ReadFile(genPath)).must(t)
				data[len(data)-1] ^= 0xff
				check(t, os.WriteFile(genPath, data, 0600))
			} else {
				check(t, os.Remove(genPath))
			}

			// Compact() MUST fail with ErrCorrupt without touching snapshot.bin, snapshot.prev.bin, or wal.log!
			expect(t, s.Compact(), ErrCorrupt)
			equal(t, s.WALBytes(), walBefore)
			equal(t, capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t), snapBefore)
			if _, err := os.Lstat(filepath.Join(dir, "snapshot.prev.bin")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Compact created snapshot.prev.bin despite corrupt source gen: err=%v", err)
			}

			// Backup() MUST fail with ErrCorrupt without publishing!
			bdir := filepath.Join(t.TempDir(), "bad-backup")
			expect(t, s.Backup(bdir), ErrCorrupt)
			if _, err := os.Lstat(filepath.Join(bdir, "snapshot.bin")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Backup published snapshot.bin despite corrupt source gen: err=%v", err)
			}
		})
	}
}

// B7: Live cold hydration MUST enforce authoritative global max*ID upper bounds.
func TestB7LiveHydrationEnforcesGlobalMaxIDBounds(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Bound Check"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	equal(t, s.maxBookID, uint32(1))

	// Evict alice to cold, then swap her activeGen with a CRC-valid PZU1 containing bookID = 2 > maxBookID(1).
	equal(t, s.evictCleanSlot(s.libs[u.ID]), true)
	forged := newUserLibrary()
	forged.books = append(forged.books, model.UserBook{ID: 2, UserID: u.ID, WorkID: w.ID, Status: model.StatusReading})
	forged.byWork[w.ID] = 1
	forged.bookReads.addParent()
	forgedGen, err := s.nextUserGen()
	check(t, err)
	forgedDesc, err := writeUserGenFileDesc(dir, u.ID, forgedGen, s.LSN(), forged, true)
	check(t, err)
	s.publishActiveGen(forgedDesc, false)

	expect(t, s.ViewLibrary(u.ID, func(LibraryView) error { return nil }), ErrCorrupt)
}

// B8: Operational I/O error reading snapshot.prev.bin MUST fail Open() closed
// without running startup GC and deleting prevGens files.
func TestB8UnreadablePrevSnapshotFailsClosedWithoutGC(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0000 does not restrict root")
	}
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Prev Guard"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	prevGen := s.currentGens[u.ID].gen

	b.Rating = 15
	capture(s.PutUserBook(u.ID, b)).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	prevPath := filepath.Join(dir, "snapshot.prev.bin")
	check(t, os.Chmod(prevPath, 0000))
	t.Cleanup(func() { _ = os.Chmod(prevPath, 0600) })

	// Open MUST fail closed (permission error) and MUST NOT delete prevGen file!
	_, openErr := Open(dir, Options{})
	if openErr == nil {
		t.Fatal("expected Open to fail on unreadable snapshot.prev.bin")
	}
	if _, err := os.Stat(userGenPath(dir, u.ID, prevGen)); err != nil {
		t.Fatalf("prevGen %d was deleted despite unreadable snapshot.prev.bin: %v", prevGen, err)
	}

	// Restoring permissions allows clean Open with prevGen still intact.
	check(t, os.Chmod(prevPath, 0600))
	reopened := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, reopened.Close()) })
	if _, err := os.Stat(userGenPath(dir, u.ID, prevGen)); err != nil {
		t.Fatalf("expected prevGen %d retained after valid Open: %v", prevGen, err)
	}
}

// B9: Missing snapshot.bin + empty/incomplete WAL + populated users/ MUST fail closed
// in BOTH Open() and SalvageDir() without deleting any user generation files.
func TestB9MissingSnapshotWithUsersDirFailsClosed(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Orphan Data"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	genPath := userGenPath(dir, u.ID, s.currentGens[u.ID].gen)
	check(t, s.Close())

	// Delete snapshot.bin while wal.log is empty (0 bytes) and users/ has alice's file.
	check(t, os.Remove(filepath.Join(dir, "snapshot.bin")))
	expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
	expect(t, capture(SalvageDir(dir, filepath.Join(t.TempDir(), "out"))).err, ErrCorrupt)
	// Alice's generation file MUST still exist on disk (never GC'd!).
	if _, err := os.Stat(genPath); err != nil {
		t.Fatalf("user generation file was destroyed when snapshot.bin was missing: %v", err)
	}
}

// B10: Parent dir syncs are tracked in-process and retried if a prior sync failed
// even though the shard directory already exists on disk.
func TestB10DirSyncRetryAfterFailedParentSync(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	// Pre-create users/<shard> as if a previous flush created the dir and crashed before syncing parents.
	check(t, os.MkdirAll(userShardDir(dir, u.ID), 0700))
	equal(t, s.syncedUsersDir.Load(), false)
	equal(t, s.syncedShards[u.ID%256].Load(), false)

	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "RetrySync"}))
	check(t, s.Compact())
	// Despite shard pre-existing, Compact must have synced both users/ and root!
	equal(t, s.syncedUsersDir.Load(), true)
	equal(t, s.syncedShards[u.ID%256].Load(), true)
}

// B11: TOTPKey() is gated by enterOp()/leaveOp() and safe under concurrent Close().
func TestB11TOTPKeyCloseRace(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				_, err := s.TOTPKey()
				if err != nil && !errors.Is(err, os.ErrClosed) {
					t.Errorf("unexpected TOTPKey error: %v", err)
					return
				}
			}
		})
	}
	time.Sleep(2 * time.Millisecond)
	check(t, s.Close())
	wg.Wait()
	expect(t, capture(s.TOTPKey()).err, os.ErrClosed)
}

// B12: Symlinked users/ root is rejected everywhere and GC never deletes files through it.
func TestB12SymlinkedUsersRootRejected(t *testing.T) {
	outside := t.TempDir()
	decoyDir := filepath.Join(outside, "1")
	check(t, os.MkdirAll(decoyDir, 0700))
	decoyFile := filepath.Join(decoyDir, "1.0000000000000001.bin")
	check(t, os.WriteFile(decoyFile, []byte("precious outside file"), 0600))

	dir := t.TempDir()
	check(t, os.Symlink(outside, filepath.Join(dir, "users")))

	expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
	s := newStore(dir)
	_, gcErr := s.gcUserGenerations()
	expect(t, gcErr, ErrCorrupt)
	_, ensErr := ensureUserDir(filepath.Join(dir, "users"))
	expect(t, ensErr, ErrCorrupt)
	_, hasErr := hasUsersDirFiles(dir)
	expect(t, hasErr, ErrCorrupt)
	// Outside decoy file MUST remain untouched!
	if _, err := os.Stat(decoyFile); err != nil {
		t.Fatalf("symlink traversal touched outside file: %v", err)
	}
}

// P4: Hot ViewLibrary must perform 0 heap allocations per call.
func TestP4ViewLibraryZeroAllocs(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	var count int
	allocs := testing.AllocsPerRun(50, func() {
		if err := s.ViewLibrary(f.user.ID, func(v LibraryView) error {
			v.Books(func(b model.UserBook) bool {
				count++
				return true
			})
			_, _ = v.GetBook(f.work.ID)
			_, _ = v.GetBookByID(f.book.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("hot ViewLibrary allocated %.1f times/run, want 0", allocs)
	}
}

// P9: Tiny forged v2 manifest with giant counts or giant byteLen must fail with ErrCorrupt without OOM.
func TestP9ForgedManifestCountsNoOOM(t *testing.T) {
	for _, tc := range []struct {
		name    string
		byteLen uint64
	}{
		{"small byteLen with huge counts", 100},
		{"forged huge byteLen without file", 10_000_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			snapPath := filepath.Join(dir, "snapshot.bin")
			f := capture(os.OpenFile(snapPath, os.O_CREATE|os.O_WRONLY, 0600)).must(t)
			w := snapshotWriter{buf: bufio.NewWriterSize(f, 64<<10), sum: crc32.NewIEEE()}
			var hdr [snapHeader]byte
			copy(hdr[:], snapMagic)
			byteOrder.PutUint32(hdr[4:8], snapVersionV2)
			byteOrder.PutUint64(hdr[8:], 10)
			w.write(hdr[:])
			const huge = 1_000_000_000
			tot := counts{0, 0, 1, huge, 0, 0}
			w.record(recCounts, &tot)
			gseq := globalSeqRecord{maxBookID: huge, lastGen: 1}
			w.record(recGlobalSeq, &gseq)
			w.record(opUser, &model.User{ID: 1, Key: "u1", Handle: "u1"})
			desc := userGenDesc{
				userID: 1, gen: 1, includedLSN: 10,
				byteLen: tc.byteLen, crc32: 1, bookCount: huge,
			}
			w.record(recUserGen, &desc)
			check(t, w.err)
			trailer := byteOrder.AppendUint32(nil, w.sum.Sum32())
			capture(w.buf.Write(trailer)).must(t)
			check(t, w.buf.Flush())
			check(t, f.Close())

			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		})
	}
}

// P10: Clean eviction must perform 0 heap allocations per call.
func TestP10CleanEvictionZeroAllocs(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	slot := s.libs[u.ID]
	lib := slot.lib

	allocs := testing.AllocsPerRun(50, func() {
		slot.stateMu.Lock()
		slot.lib = lib
		slot.state = stateHot
		slot.dirty = false
		s.lruAdd(slot)
		slot.stateMu.Unlock()
		if !s.evictCleanSlot(slot) {
			t.Fatal("evictCleanSlot returned false")
		}
	})
	if allocs != 0 {
		t.Fatalf("evictCleanSlot allocated %.1f times/run, want 0", allocs)
	}
}

// M1: Duplicate known TLV tags in recGlobalSeq, recUserGen, and PZU1 records are rejected.
func TestM1DuplicateTLVTagsRejected(t *testing.T) {
	// Duplicate tag 1 in globalSeqUnique:
	var raw []byte
	c1 := codec{}
	var v1 uint32 = 1
	c1.encodeField(1, &v1)
	c1.encodeField(1, &v1)
	raw = c1.dst
	var gseq globalSeqRecord
	dc := codec{src: raw, decoding: true}
	dc.globalSeqUnique(&gseq)
	equal(t, dc.bad, true)

	// Duplicate tag 1 in userGenDescUnique:
	var desc userGenDesc
	dc2 := codec{src: raw, decoding: true}
	dc2.userGenDescUnique(&desc)
	equal(t, dc2.bad, true)

	// Duplicate tag 1 in PZU1 book record:
	var buf bytes.Buffer
	var hdr [userFileHeader]byte
	copy(hdr[0:4], userFileMagic)
	byteOrder.PutUint16(hdr[4:6], userFileVersion)
	byteOrder.PutUint32(hdr[8:12], 1)
	byteOrder.PutUint64(hdr[12:20], 1)
	byteOrder.PutUint32(hdr[28:32], 1)
	buf.Write(hdr[:])
	// Book with duplicate tag 1 (ID) + tag 2 (UserID) + tag 3 (WorkID)
	bc := codec{}
	var id, uid, wid uint32 = 1, 1, 1
	bc.encodeField(1, &id)
	bc.encodeField(1, &id)
	bc.encodeField(2, &uid)
	bc.encodeField(3, &wid)
	var rec [recHeader]byte
	rec[0] = opBook
	byteOrder.PutUint32(rec[1:], uint32(len(bc.dst)))
	buf.Write(rec[:])
	buf.Write(bc.dst)
	crc := crc32.ChecksumIEEE(buf.Bytes())
	var tr [crcSize]byte
	byteOrder.PutUint32(tr[:], crc)
	buf.Write(tr[:])

	_, _, err := decodeUserGenReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()), 1, 1, nil, true, 10, 0, 0, 0, nil)
	expect(t, err, ErrCorrupt)
}

// M2: SalvageDir runs full VerifyInvariants() on snapshot.bin BEFORE accepting it,
// falling back to snapshot.prev.bin when snapshot.bin has cross-user duplicate global IDs.
func TestM2SalvageChecksSnapshotInvariantsBeforeAccepting(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Cross User Dup"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "u1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	b1 := capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 12})).must(t)
	b2 := capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 14})).must(t)
	// Good checkpoint #1 -> will become snapshot.prev.bin.
	check(t, s.Compact())

	// Checkpoint #2 -> will become snapshot.bin, then we forge u2's PZU1 with duplicate book ID 1!
	b1.Rating = 16
	capture(s.PutUserBook(u1.ID, b1)).must(t)
	check(t, s.Compact())
	u1Desc := s.currentGens[u1.ID]
	u2Desc := s.currentGens[u2.ID]
	check(t, s.Close())

	// Write a NEW CRC-valid PZU1 file for u2 with duplicate book ID = 1 (same as u1!),
	// keeping snapshot.prev.bin's original u2Desc.gen untouched on disk!
	forgedGen := u2Desc.gen + 10
	forgedLib := newUserLibrary()
	forgedLib.books = append(forgedLib.books, model.UserBook{ID: b1.ID, UserID: u2.ID, WorkID: w.ID, Status: model.StatusReading, Rating: 14})
	forgedLib.byWork[w.ID] = 1
	forgedLib.bookReads.addParent()
	forgedDesc, err := writeUserGenFileDesc(src, u2.ID, forgedGen, u2Desc.includedLSN, forgedLib, true)
	check(t, err)

	// Re-open raw catalog/accounts and emit forged snapshot.bin with u1Desc + forgedDesc (both valid PZU1s,
	// sum(books)==2==maxBookID, but duplicate global book ID 1 across u1 & u2!).
	snapPath := filepath.Join(src, "snapshot.bin")
	tmpStore := newStore(src)
	meta := capture(readSnapshotMeta(snapPath, snapshotReadOpts{store: tmpStore})).must(t)
	tmpStore.advanceLastGen(forgedGen)
	sf := capture(os.OpenFile(snapPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)).must(t)
	tmpStore.lsn.Store(meta.lsn)
	check(t, tmpStore.writeSnapshotV2(sf, time.Now().Unix(), []userGenDesc{u1Desc, forgedDesc}))
	check(t, sf.Close())

	// SalvageDir MUST reject snapshot.bin (duplicate cross-user book ID!) and fall back to snapshot.prev.bin!
	dest := filepath.Join(t.TempDir(), "salvaged")
	rep := capture(SalvageDir(src, dest)).must(t)
	equal(t, rep.UsedPrevSnapshot, true)
	equal(t, capture(VerifyBackup(dest)).must(t), rep.RecoveredLSN)
	restored := capture(Open(dest, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, restored.Close()) })
	check(t, restored.ViewLibrary(u1.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b1.ID)
		equal(t, ok, true)
		equal(t, got.Rating, model.Rating(12))
		return nil
	}))
	check(t, restored.ViewLibrary(u2.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b2.ID)
		equal(t, ok, true)
		equal(t, got.ID, b2.ID)
		return nil
	}))
}

// M3: Backup() and SalvageDir() validate required totp.key presence & 32-byte format before publishing.
func TestM3BackupAndSalvageValidateTOTPKey(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{DisableSync: true})).must(t)
	capture(s.CreateUser(model.User{Key: "alice", Handle: "alice", TOTPSecretEnc: []byte{1, 2, 3}})).must(t)
	check(t, s.Compact())

	// Missing totp.key -> Backup fails with ErrCorrupt!
	bdir := filepath.Join(t.TempDir(), "no-totp")
	expect(t, s.Backup(bdir), ErrCorrupt)

	// Corrupt 10-byte totp.key -> Backup fails with ErrCorrupt!
	keyPath := filepath.Join(src, "totp.key")
	check(t, os.WriteFile(keyPath, make([]byte, 10), 0600))
	expect(t, s.Backup(filepath.Join(t.TempDir(), "bad-totp")), ErrCorrupt)
	check(t, s.Close())

	// SalvageDir also rejects corrupt or missing totp.key!
	expect(t, capture(SalvageDir(src, filepath.Join(t.TempDir(), "salvage-bad"))).err, ErrCorrupt)
	check(t, os.Remove(keyPath))
	expect(t, capture(SalvageDir(src, filepath.Join(t.TempDir(), "salvage-missing"))).err, ErrCorrupt)
}

// M4: InspectDir enables checkTLV so malformed inline TLV with a repaired CRC is flagged invalid.
func TestM4InspectDirChecksInlineTLV(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "snapshot.bin")
	f := capture(os.OpenFile(snapPath, os.O_CREATE|os.O_WRONLY, 0600)).must(t)
	w := snapshotWriter{buf: bufio.NewWriterSize(f, 64<<10), sum: crc32.NewIEEE()}
	var hdr [snapHeader]byte
	copy(hdr[:], snapMagic)
	byteOrder.PutUint32(hdr[4:8], snapVersionV2)
	byteOrder.PutUint64(hdr[8:], 1)
	w.write(hdr[:])
	tot := counts{1, 0, 0, 0, 0, 0}
	w.record(recCounts, &tot)
	gseq := globalSeqRecord{}
	w.record(recGlobalSeq, &gseq)
	// Raw opWork with malformed TLV payload (tag 0).
	badRec := []byte{opWork, 2, 0, 0, 0, 0x00, 0xff}
	w.write(badRec)
	check(t, w.err)
	trailer := byteOrder.AppendUint32(nil, w.sum.Sum32())
	capture(w.buf.Write(trailer)).must(t)
	check(t, w.buf.Flush())
	check(t, f.Close())

	rep := capture(InspectDir(dir)).must(t)
	equal(t, rep.SnapshotExists, true)
	equal(t, rep.SnapshotValid, false)
}

// M5: Background eviction errors are tracked via BackgroundError().
func TestM5BackgroundErrorTracked(t *testing.T) {
	dir := t.TempDir()
	// Open without background goroutine so we can configure s.fault deterministically before evictSweep().
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "BG Err"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "u1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)

	injected := errors.New("injected bg flush failure")
	s.opts.MaxResidentUsers = 1
	s.fault = func(point string) error {
		if point == "user.flush" {
			return injected
		}
		return nil
	}
	s.evictSweep()
	s.fault = nil

	cnt, last := s.BackgroundError()
	if cnt == 0 {
		t.Fatal("expected BackgroundError count > 0")
	}
	expect(t, last, injected)
	_ = fmt.Sprintf("bg errors=%d last=%v", cnt, last)
}

// B5 (SalvageDir): Concurrent SalvageDir targeting the same destination MUST serialize via
// exclusive .backup.incomplete creation + post-marker emptiness check; losers return ErrConflict
// without destroying the winner's users/ or snapshot.
func TestB5ConcurrentSalvageSameDestinationNoDestruction(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Salvage Race"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	check(t, s.Compact())
	wantLSN := s.LSN()
	check(t, s.Close())

	for range 8 {
		dest := filepath.Join(t.TempDir(), "salvage-shared")
		start := make(chan struct{})
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				<-start
				_, errs[i] = SalvageDir(src, dest)
			})
		}
		close(start)
		wg.Wait()

		okCount, conflictCount := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, ErrConflict):
				conflictCount++
			default:
				t.Fatalf("unexpected SalvageDir error: %v", err)
			}
		}
		equal(t, okCount, 1)
		equal(t, conflictCount, len(errs)-1)
		equal(t, capture(VerifyBackupStructural(dest)).must(t), wantLSN)
		equal(t, capture(VerifyBackup(dest)).must(t), wantLSN)
	}
}

// Minor 1: Backup pre-checks existing artifacts before creating .backup.incomplete.
func TestBackupPreCheckDoesNotPoisonExistingStore(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.PutWork(model.Work{Title: "Existing"})).must(t)
	check(t, s.Compact())

	existing := filepath.Join(t.TempDir(), "already-valid")
	check(t, s.Backup(existing))
	expect(t, s.Backup(existing), ErrConflict)
	if _, err := os.Lstat(filepath.Join(existing, backupIncompleteMarker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-check should not leave %s in existing store: err=%v", backupIncompleteMarker, err)
	}
	equal(t, capture(VerifyBackup(existing)).must(t), s.LSN())
}

// Minor 2: WAL-only SalvageDir tolerates stale regular .u-<id>-*.tmp files left by mid-eviction crash.
func TestSalvageWALOnlyToleratesStaleUserGenTemp(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "WAL Only"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	wantLSN := s.LSN()
	check(t, s.Close())

	// Simulate a stale .u-1-*.tmp left inside users/1/ without snapshot.bin.
	shardDir := userShardDir(src, u.ID)
	check(t, os.MkdirAll(shardDir, 0700))
	check(t, os.WriteFile(filepath.Join(shardDir, ".u-1-crashed.tmp"), []byte("partial"), 0600))

	dest := filepath.Join(t.TempDir(), "salvaged-wal")
	rep := capture(SalvageDir(src, dest)).must(t)
	equal(t, rep.RecoveredLSN, wantLSN)
	equal(t, capture(VerifyBackup(dest)).must(t), wantLSN)
	restored := capture(Open(dest, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, restored.Close()) })
	check(t, restored.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.GetBookByID(b.ID)
		equal(t, ok, true)
		equal(t, got.WorkID, w.ID)
		return nil
	}))
}

// Minor 3 (B12 on v2 read/verify paths): VerifyBackup, VerifyBackupStructural, and InspectDir
// reject symlinked users/ root or symlinked shard directories on v2 snapshots with ErrCorrupt.
func TestB12SymlinkedUsersAndShardRejectedOnV2VerifyAndInspect(t *testing.T) {
	makeV2 := func(t *testing.T) (string, uint32) {
		t.Helper()
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		w := capture(s.PutWork(model.Work{Title: "Symlink V2"})).must(t)
		u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
		capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
		check(t, s.Compact())
		check(t, s.Close())
		return dir, u.ID
	}

	t.Run("symlinked users root on v2", func(t *testing.T) {
		dir, _ := makeV2(t)
		moved := filepath.Join(t.TempDir(), "real-users")
		check(t, os.Rename(filepath.Join(dir, "users"), moved))
		check(t, os.Symlink(moved, filepath.Join(dir, "users")))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(InspectDir(dir)).err, ErrCorrupt)
	})

	t.Run("symlinked shard dir on v2", func(t *testing.T) {
		dir, uid := makeV2(t)
		shard := userShardDir(dir, uid)
		moved := filepath.Join(t.TempDir(), "real-shard")
		check(t, os.Rename(shard, moved))
		check(t, os.Symlink(moved, shard))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		rep := capture(InspectDir(dir)).must(t)
		equal(t, rep.SnapshotValid, false)
		equal(t, rep.SnapshotCorruptUserFiles, 1)
	})
}

func TestUserLibraryVersionAndViewVersion(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	equal(t, s.UserLibraryVersion(0), uint64(0))
	equal(t, s.UserLibraryVersion(999), uint64(0))

	w := capture(s.PutWork(model.Work{Title: "Versioned Book"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "ver-u1", Handle: "veru1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "ver-u2", Handle: "veru2"})).must(t)

	equal(t, s.UserLibraryVersion(u1.ID), uint64(0))
	var viewVer uint64
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		viewVer = v.Version()
		return nil
	}))
	equal(t, viewVer, uint64(0))

	b1 := capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusTBR})).must(t)
	v1 := s.UserLibraryVersion(u1.ID)
	if v1 == 0 {
		t.Fatal("expected non-zero library version after mutation")
	}
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		viewVer = v.Version()
		return nil
	}))
	equal(t, viewVer, v1)
	equal(t, s.UserLibraryVersion(u2.ID), uint64(0))

	// Mutating u2 must not bump u1's library version.
	capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	equal(t, s.UserLibraryVersion(u1.ID), v1)
	v2u2 := s.UserLibraryVersion(u2.ID)
	if v2u2 <= v1 {
		t.Fatalf("expected u2 version %d > u1 version %d", v2u2, v1)
	}

	// Updating u1 bumps u1's version monotonically.
	b1.Status = model.StatusFinished
	capture(s.PutUserBook(u1.ID, b1)).must(t)
	v1After := s.UserLibraryVersion(u1.ID)
	if v1After <= v1 {
		t.Fatalf("expected u1 version %d > %d", v1After, v1)
	}

	// Verify UserLibraryVersion stays zero-alloc and matches LibraryView.Version.
	if allocs := testing.AllocsPerRun(50, func() {
		if s.UserLibraryVersion(u1.ID) != v1After {
			t.Fatal("unexpected version")
		}
	}); allocs != 0 {
		t.Fatalf("UserLibraryVersion allocated %.1f times/run, want 0", allocs)
	}

	// Reopen from v2 snapshot: cold slots expose persisted version without hydrating.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	before := s.Stats()
	equal(t, s.UserLibraryVersion(u1.ID), v1After)
	equal(t, s.UserLibraryVersion(u2.ID), v2u2)
	after := s.Stats()
	equal(t, after.ResidentUsers, before.ResidentUsers)
	equal(t, after.HydrationsTotal, before.HydrationsTotal)
}
