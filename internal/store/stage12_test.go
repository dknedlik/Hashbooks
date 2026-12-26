package store

import (
	"bufio"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"hashbooks/internal/model"
)

func hasTag(payload []byte, want byte) (val uint64, found bool, ok bool) {
	for len(payload) != 0 {
		tag := payload[0]
		value, rest, valid := lengthValue(payload[1:])
		if !valid || tag == 0 {
			return 0, false, false
		}
		if tag == want {
			num, n := binary.Uvarint(value)
			if n <= 0 || n != len(value) {
				return 0, true, false
			}
			return num, true, true
		}
		payload = rest
	}
	return 0, false, true
}

func TestLogRecordTag6AndModelSize(t *testing.T) {
	// model.ProgressLog must not grow (no UserID field added).
	equal(t, unsafe.Sizeof(model.ProgressLog{}), uintptr(24))

	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	f := seedFixture(t, s)
	bob := capture(s.CreateUser(model.User{Key: "bob", Handle: "bob"})).must(t)
	equal(t, s.legacyReadOwner, ([]uint32)(nil))

	// Encode a logRecord directly and verify tag 6 carries userID.
	rec := logRecord{ProgressLog: model.ProgressLog{ID: 1, ReadThroughID: f.read.ID, LoggedAt: 100, Unit: model.UnitPages, Value: 42}, user: f.user.ID}
	wire := capture(encode(nil, &rec)).must(t)
	gotUser, found, ok := hasTag(wire, 6)
	equal(t, ok, true)
	equal(t, found, true)
	equal(t, gotUser, uint64(f.user.ID))

	// Snapshot v1 model.ProgressLog wire form must NOT include tag 6.
	plainWire := capture(encode(nil, &rec.ProgressLog)).must(t)
	_, found, ok = hasTag(plainWire, 6)
	equal(t, ok, true)
	equal(t, found, false)

	// Append via store API and verify the actual WAL frame contains tag 6.
	log2 := capture(s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: f.read.ID, LoggedAt: 200, Unit: model.UnitPercent, Value: 50})).must(t)
	check(t, s.Close())

	walPath := filepath.Join(dir, "wal.log")
	wf := capture(os.Open(walPath)).must(t)
	var seenTag6 uint64
	var seenLog2 bool
	_, err := scanWALHook(wf, 0, nil, func(op byte, payload []byte) error {
		if op != opLog {
			return nil
		}
		id, hasID, ok := hasTag(payload, 1)
		equal(t, ok && hasID, true)
		u, hasU, ok := hasTag(payload, 6)
		equal(t, ok && hasU, true)
		if uint32(id) == log2.ID {
			seenTag6 = u
			seenLog2 = true
		}
		return nil
	})
	check(t, wf.Close())
	check(t, err)
	equal(t, seenLog2, true)
	equal(t, seenTag6, uint64(f.user.ID))

	// Reopen and verify normal replay + freed legacyReadOwner.
	s = capture(Open(dir, Options{})).must(t)
	equal(t, s.legacyReadOwner, ([]uint32)(nil))
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// Append a WAL frame with mismatched tag 6 (bob owning alice's read) -> ErrCorrupt.
	badDir := t.TempDir()
	check(t, copySyncedFile(walPath, filepath.Join(badDir, "wal.log")))
	badRec := logRecord{ProgressLog: model.ProgressLog{ID: log2.ID + 1, ReadThroughID: f.read.ID, LoggedAt: 300, Unit: model.UnitPercent, Value: 60}, user: bob.ID}
	badFrame := capture(encodeFrame(nil, opLog, &badRec, s.LSN())).must(t)
	bf := capture(os.OpenFile(filepath.Join(badDir, "wal.log"), os.O_WRONLY|os.O_APPEND, 0600)).must(t)
	capture(bf.Write(badFrame)).must(t)
	check(t, bf.Close())
	_, err = Open(badDir, Options{})
	expect(t, err, ErrCorrupt)

	// B1: duplicate tag 6 ([2,0], [2,1]) and explicit tag 6 == 0 must all be rejected
	// with ErrCorrupt even with valid frame checksums, without advancing maxLogID.
	buildCustomLogFrame := func(lsn uint64, id, readID uint32, tag6Vals ...uint64) []byte {
		base := capture(encode(nil, &model.ProgressLog{ID: id, ReadThroughID: readID, LoggedAt: 400, Unit: model.UnitPages, Value: 10})).must(t)
		var buf [binary.MaxVarintLen64]byte
		for _, u := range tag6Vals {
			n := binary.PutUvarint(buf[:], u)
			base = append(base, 6, byte(n))
			base = append(base, buf[:n]...)
		}
		frame := make([]byte, walHeader, walHeader+len(base)+crcSize)
		copy(frame, walMagic)
		frame[4], frame[5] = version, opLog
		byteOrder.PutUint64(frame[8:16], lsn+1)
		byteOrder.PutUint32(frame[16:20], uint32(len(base)))
		frame = append(frame, base...)
		return byteOrder.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	}
	for _, tc := range []struct {
		name string
		tags []uint64
	}{
		{"duplicate [2,0]", []uint64{2, 0}},
		{"duplicate [2,1]", []uint64{2, 1}},
		{"explicit [0]", []uint64{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dupDir := t.TempDir()
			check(t, copySyncedFile(walPath, filepath.Join(dupDir, "wal.log")))
			frame := buildCustomLogFrame(s.LSN(), log2.ID+1, f.read.ID, tc.tags...)
			df := capture(os.OpenFile(filepath.Join(dupDir, "wal.log"), os.O_WRONLY|os.O_APPEND, 0600)).must(t)
			capture(df.Write(frame)).must(t)
			check(t, df.Close())
			_, err := Open(dupDir, Options{})
			expect(t, err, ErrCorrupt)

			// Direct applyPayload must reject without advancing maxLogID.
			direct := capture(Open(dir, Options{})).must(t)
			beforeMax := direct.maxLogID
			payload := frame[walHeader : len(frame)-crcSize]
			expect(t, direct.applyPayload(opLog, payload, false, nil), ErrCorrupt)
			equal(t, direct.maxLogID, beforeMax)
			check(t, direct.Close())
		})
	}
}

func TestLegacyUntaggedOpLogWALRecovery(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	f := seedFixture(t, s)
	capture(s.TOTPKey()).must(t)
	baseLSN := s.LSN()
	check(t, s.Close())

	// Append an untagged (legacy, no tag 6) opLog frame directly to the WAL.
	walPath := filepath.Join(dir, "wal.log")
	untagged := model.ProgressLog{ID: f.log.ID + 1, ReadThroughID: f.read.ID, LoggedAt: 500, Unit: model.UnitPages, Value: 77}
	frame := capture(encodeFrame(nil, opLog, &untagged, baseLSN)).must(t)
	// Confirm no tag 6 in payload.
	payload := frame[walHeader : len(frame)-crcSize]
	_, hasU, ok := hasTag(payload, 6)
	equal(t, ok, true)
	equal(t, hasU, false)

	wf := capture(os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0600)).must(t)
	capture(wf.Write(frame)).must(t)
	// Also append a new tagged opLog frame right after (mixed legacy + new WAL).
	tagged := logRecord{ProgressLog: model.ProgressLog{ID: untagged.ID + 1, ReadThroughID: f.read.ID, LoggedAt: 600, Unit: model.UnitPages, Value: 99}, user: f.user.ID}
	taggedFrame := capture(encodeFrame(nil, opLog, &tagged, baseLSN+1)).must(t)
	capture(wf.Write(taggedFrame)).must(t)
	check(t, wf.Close())

	// VerifyBackup and SalvageDir must both handle untagged + mixed WALs cleanly.
	equal(t, capture(VerifyBackup(dir)).must(t), baseLSN+2)
	salvageDir := t.TempDir()
	rep := capture(SalvageDir(dir, salvageDir)).must(t)
	equal(t, rep.RecoveredLSN, baseLSN+2)

	// Open must recover both logs and immediately free legacyReadOwner.
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.legacyReadOwner, ([]uint32)(nil))
	check(t, s.VerifyInvariants())
	var gotLogs []model.ProgressLog
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		v.ProgressLogs(f.read.ID, func(p model.ProgressLog) bool {
			gotLogs = append(gotLogs, p)
			return true
		})
		return nil
	}))
	equal(t, gotLogs, []model.ProgressLog{f.log, untagged, tagged.ProgressLog})
}

func TestLegacyDataDirCopyRecovery(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "..", "data", "snapshot.bin")); err == nil {
		t.Skip("local ./data/ is compacted; WAL-only check skipped")
	}
	srcWAL := filepath.Join("..", "..", "data", "wal.log")
	if _, err := os.Stat(srcWAL); err != nil {
		t.Skipf("no local ./data/wal.log present: %v", err)
	}
	// Copy only into a temp directory — NEVER touch ./data/.
	dir := t.TempDir()
	check(t, copySyncedFile(srcWAL, filepath.Join(dir, "wal.log")))

	s := capture(Open(dir, Options{})).must(t)
	equal(t, s.legacyReadOwner, ([]uint32)(nil))
	check(t, s.VerifyInvariants())
	lsn := s.LSN()
	countsBefore := s.recordCounts()

	check(t, s.Compact())
	check(t, s.Close())

	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.legacyReadOwner, ([]uint32)(nil))
	check(t, s.VerifyInvariants())
	equal(t, s.LSN(), lsn)
	equal(t, s.recordCounts(), countsBefore)
}

func TestSmartShelfStagingBatchSplitRollback(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	alice := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	bob := capture(s.CreateUser(model.User{Key: "bob", Handle: "bob"})).must(t)

	// Build a large Work record that pushes buf close to maxGroupBytes so the
	// following smartShelfRecord triggers the byte-limit batch split.
	bigMeta := model.Work{Title: "Big Work", Authors: []string{strings.Repeat("A", maxGroupBytes-64)}}
	smart := smartShelfRecord{user: alice.ID, shelf: model.SmartShelf{Name: "Split Test", ShelfSlot: -1}}
	reqs := []*commitReq{
		{op: opWork, record: &bigMeta},
		{op: opSmartShelf, record: &smart},
	}

	done := s.flushGroup(reqs)
	equal(t, done, 1)
	check(t, reqs[0].err)
	// Crucial regression check: speculative ID assigned during staging must be rolled back to 0.
	equal(t, smart.shelf.ID, uint32(0))

	// Retrying the split request must succeed and assign ID 1 (not fail with ErrNotFound).
	done = s.flushGroup(reqs[1:])
	equal(t, done, 1)
	check(t, reqs[1].err)
	equal(t, smart.shelf.ID, uint32(1))

	// Two different users creating smart shelves (Alice gets ID 2, Bob gets ID 1) commit together.
	sAlice := smartShelfRecord{user: alice.ID, shelf: model.SmartShelf{Name: "Alice Two", ShelfSlot: -1}}
	sBob := smartShelfRecord{user: bob.ID, shelf: model.SmartShelf{Name: "Bob One", ShelfSlot: -1}}
	pair := []*commitReq{
		{op: opSmartShelf, record: &sAlice},
		{op: opSmartShelf, record: &sBob},
	}
	equal(t, s.flushGroup(pair), 2)
	check(t, pair[0].err)
	check(t, pair[1].err)
	equal(t, sAlice.shelf.ID, uint32(2))
	equal(t, sBob.shelf.ID, uint32(1))
	check(t, s.VerifyInvariants())
}

func TestGlobalIDRoutingAndErrorPrecedence(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedLayer2(t, s)
	bob := capture(s.CreateUser(model.User{Key: "bob", Handle: "bob"})).must(t)
	const missingUser = uint32(999)

	// Out-of-range IDs return ErrNotFound even for a nonexistent user.
	expect(t, s.PutUserBookText(missingUser, model.UserBookText{UserBookID: 99, ReviewText: "x"}), ErrNotFound)
	expect(t, s.PutReadThroughReason(missingUser, 99, "x"), ErrNotFound)
	expect(t, s.PutProgressNote(missingUser, 99, "x"), ErrNotFound)
	expect(t, s.PutImportRow(missingUser, model.ImportRow{JobID: 99, RawJSON: "{}"}), ErrNotFound)

	// Existing foreign IDs return ErrForbidden even when the caller user does not exist.
	expect(t, s.PutUserBookText(missingUser, model.UserBookText{UserBookID: f.book.ID, ReviewText: "x"}), ErrForbidden)
	expect(t, s.PutReadThroughReason(missingUser, f.read.ID, "x"), ErrForbidden)
	expect(t, s.PutProgressNote(missingUser, f.log.ID, "x"), ErrForbidden)
	expect(t, s.PutImportRow(missingUser, model.ImportRow{JobID: f.job.ID, RawJSON: "{}"}), ErrForbidden)

	// Existing foreign IDs return ErrForbidden for another real user.
	expect(t, s.PutUserBookText(bob.ID, model.UserBookText{UserBookID: f.book.ID, ReviewText: "x"}), ErrForbidden)
	expect(t, s.PutReadThroughReason(bob.ID, f.read.ID, "x"), ErrForbidden)
	expect(t, s.PutProgressNote(bob.ID, f.log.ID, "x"), ErrForbidden)
	expect(t, s.PutImportRow(bob.ID, model.ImportRow{JobID: f.job.ID, RawJSON: "{}"}), ErrForbidden)

	// Explicit update with ID > maxID returns ErrNotFound.
	b := f.book
	b.ID = 99
	expect(t, capture(s.PutUserBook(f.user.ID, b)).err, ErrNotFound)
	r := f.read
	r.ID = 99
	expect(t, capture(s.PutReadThrough(f.user.ID, r)).err, ErrNotFound)
	p := f.log
	p.ID = 99
	expect(t, capture(s.AppendProgress(f.user.ID, p)).err, ErrNotFound)
	j := f.job
	j.ID = 99
	expect(t, capture(s.PutImportJob(f.user.ID, j)).err, ErrNotFound)

	// Explicit foreign ID on update returns ErrForbidden.
	b = f.book
	b.UserID = bob.ID
	expect(t, capture(s.PutUserBook(bob.ID, b)).err, ErrForbidden)
	j = f.job
	j.UserID = bob.ID
	expect(t, capture(s.PutImportJob(bob.ID, j)).err, ErrForbidden)

	// Overflow past math.MaxUint32 is rejected cleanly.
	var zero uint32
	expect(t, (mutation{mode: direct}).assignGlobalID(&zero, math.MaxUint32, false), ErrInvalid)
	equal(t, zero, uint32(0))
	expect(t, (mutation{mode: staging, added: 1}).assignGlobalID(&zero, math.MaxUint32-1, false), ErrInvalid)

	// Recovery rejects encoded ID > maxID + 1.
	badBook := model.UserBook{ID: s.maxBookID + 2, UserID: f.user.ID, WorkID: f.work.ID}
	expect(t, s.putBook(opBook, &badBook, mutation{mode: recovery}, nil), ErrInvalid)
	badRead := model.ReadThrough{ID: s.maxReadID + 2, UserID: f.user.ID, UserBookID: f.book.ID, WorkID: f.work.ID}
	expect(t, s.putRead(opRead, &badRead, mutation{mode: recovery}, nil), ErrInvalid)
	badLog := logRecord{ProgressLog: model.ProgressLog{ID: s.maxLogID + 2, ReadThroughID: f.read.ID}, user: f.user.ID}
	expect(t, s.putLogValue(&badLog.ProgressLog, badLog.user, true, nil, mutation{mode: recovery}, nil), ErrInvalid)

	// Mismatched explicit user vs logRecord.user must fail closed (never fall back to v.user).
	mismatch := logRecord{ProgressLog: model.ProgressLog{ReadThroughID: f.read.ID, LoggedAt: 1, Unit: model.UnitPages, Value: 5}, user: f.user.ID}
	expect(t, s.putForUser(opLog, &mismatch, bob.ID), ErrNotFound)
	req := commitReq{op: opLog, record: &mismatch, user: bob.ID}
	equal(t, s.flushGroup([]*commitReq{&req}), 1)
	expect(t, req.err, ErrNotFound)
	expect(t, s.mutate(opLog, &mismatch, mutation{mode: direct, user: bob.ID}), ErrNotFound)
	badJob := model.ImportJob{ID: s.maxJobID + 2, UserID: f.user.ID, Source: model.ImportGoodreadsCSV}
	expect(t, s.putImportJob(&badJob, mutation{mode: recovery}, nil), ErrInvalid)
}

func TestRecordUserExhaustive(t *testing.T) {
	cases := []struct {
		op       byte
		rec      any
		explicit uint32
		wantUser uint32
		wantOK   bool
	}{
		{opBook, &model.UserBook{UserID: 7}, 0, 7, true},
		{opRead, &model.ReadThrough{UserID: 8}, 0, 8, true},
		{opLog, &logRecord{user: 9}, 0, 9, true},
		{opLog, &logRecord{user: 9}, 9, 9, true},
		{opLog, &logRecord{}, 10, 0, true},
		{opLog, &logRecord{user: 2}, 1, 0, true},
		{opLog, &model.ProgressLog{}, 11, 11, true},
		{opUserBookText, &bookTextRecord{user: 12}, 0, 12, true},
		{opReadThroughReason, &dnfReasonRecord{user: 13}, 0, 13, true},
		{opProgressNote, &progressNoteRecord{user: 14}, 0, 14, true},
		{opUserShelf, &shelfRecord{user: 15}, 0, 15, true},
		{opDeleteUserShelf, &shelfRecord{user: 16}, 0, 16, true},
		{opSmartShelf, &smartShelfRecord{user: 17}, 0, 17, true},
		{opDeleteSmartShelf, &smartShelfDelete{user: 18}, 0, 18, true},
		{opSmartShelfSeq, &smartShelfSeq{user: 19}, 0, 19, true},
		{opImportJob, &model.ImportJob{UserID: 20}, 0, 20, true},
		{opImportRow, &model.ImportRow{UserID: 21}, 0, 21, true},
		// Non-library ops return (0, false).
		{opWork, &model.Work{}, 0, 0, false},
		{opEdition, &model.Edition{}, 0, 0, false},
		{opUser, &model.User{ID: 1}, 0, 0, false},
		{opAuthIdentity, &model.AuthIdentity{UserID: 1}, 0, 0, false},
		{opSessionPut, &model.Session{UserID: 1}, 0, 0, false},
		{opAccessToken, &model.AccessToken{UserID: 1}, 0, 0, false},
	}
	for _, tc := range cases {
		gotUser, gotOK := recordUser(tc.op, tc.rec, tc.explicit)
		equal(t, gotOK, tc.wantOK)
		equal(t, gotUser, tc.wantUser)
	}
}

func TestBinarySearchHelpers(t *testing.T) {
	lib := &userLibrary{
		books: []model.UserBook{{}, {ID: 2}, {ID: 5}, {ID: 10}},
		reads: []model.ReadThrough{{}, {ID: 1}, {ID: 7}},
		logs:  []model.ProgressLog{{}, {ID: 3}, {ID: 8}, {ID: 12}},
		jobs:  []model.ImportJob{{ID: 4}, {ID: 9}}, // 0-based, no sentinel!
	}
	idx, found := lib.bookIndex(2)
	equal(t, found, true)
	equal(t, idx, uint32(1))
	idx, found = lib.bookIndex(10)
	equal(t, found, true)
	equal(t, idx, uint32(3))
	_, found = lib.bookIndex(0)
	equal(t, found, false)
	_, found = lib.bookIndex(6)
	equal(t, found, false)

	idx, found = lib.readIndex(7)
	equal(t, found, true)
	equal(t, idx, uint32(2))
	_, found = lib.readIndex(2)
	equal(t, found, false)

	idx, found = lib.logIndex(3)
	equal(t, found, true)
	equal(t, idx, uint32(1))
	_, found = lib.logIndex(4)
	equal(t, found, false)

	// 0-based jobs must distinguish index 0 found from not-found.
	idx, found = lib.jobIndex(4)
	equal(t, found, true)
	equal(t, idx, uint32(0))
	idx, found = lib.jobIndex(9)
	equal(t, found, true)
	equal(t, idx, uint32(1))
	_, found = lib.jobIndex(0)
	equal(t, found, false)
	_, found = lib.jobIndex(5)
	equal(t, found, false)
}

func TestVerifyInvariantsBitsets(t *testing.T) {
	bs := newIDBitset(128)
	for _, id := range []uint32{1, 63, 64, 65, 127, 128} {
		equal(t, bs.add(id), true)
		equal(t, bs.add(id), false)
	}
	equal(t, bs.add(0), false)
	equal(t, bs.add(129), false)
	equal(t, bs.complete(), false)

	for _, tc := range []struct {
		name string
		bad  func(*Store)
	}{
		{"duplicate book ID across users", func(s *Store) {
			s.libs[2].lib.books[1].ID = s.libs[1].lib.books[1].ID
		}},
		{"book ID gap", func(s *Store) {
			s.libs[2].lib.books[1].ID = 99
		}},
		{"book ID out of order", func(s *Store) {
			s.libs[1].lib.books = append(s.libs[1].lib.books, model.UserBook{ID: 1, UserID: 1, WorkID: 2})
			s.maxBookID++
		}},
		{"huge corrupt maxBookID does not OOM", func(s *Store) {
			s.maxBookID = math.MaxUint32
		}},
		{"foreign import row bucket", func(s *Store) {
			s.libs[2].lib.rows = map[uint32]map[uint32]model.ImportRow{
				1: {0: {JobID: 1, UserID: 2, RowIndex: 0}},
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
			t.Cleanup(func() { check(t, s.Close()) })
			f := seedLayer2(t, s)
			bob := capture(s.CreateUser(model.User{Key: "bob", Handle: "bob"})).must(t)
			capture(s.PutUserBook(bob.ID, model.UserBook{WorkID: f.work.ID})).must(t)
			check(t, s.VerifyInvariants())
			tc.bad(s)
			expect(t, s.VerifyInvariants(), ErrCorrupt)
		})
	}
}

func TestCompactFailsClosedOnZeroMaxJobID(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	seedLayer2(t, s)
	walBefore := s.WALBytes()
	if walBefore == 0 {
		t.Fatal("expected non-empty WAL before compaction")
	}
	// Corrupt maxJobID to 0 while resident job + import row exist.
	s.maxJobID = 0
	expect(t, s.Compact(), ErrCorrupt)
	// snapshot.bin must not be created and wal.log must not be truncated.
	if _, err := os.Stat(filepath.Join(dir, "snapshot.bin")); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot.bin absent after failed compact, err=%v", err)
	}
	equal(t, s.WALBytes(), walBefore)
}

func TestSnapshotMergeAndLogRecoveryAllocs(t *testing.T) {
	// P1+P2: k-way merge over 1,000 libraries with 1 book each must use O(log K)
	// allocations (no per-library closure allocs).
	const users = 1000
	s := newStore("")
	s.libs = make([]*userSlot, users+1)
	s.maxBookID = users
	for i := 1; i <= users; i++ {
		s.libs[i] = newHotUserSlot(uint32(i), &userLibrary{
			books: []model.UserBook{{}, {ID: uint32(i), UserID: uint32(i), WorkID: 1}},
		})
	}
	w := snapshotWriter{buf: bufio.NewWriterSize(io.Discard, 64<<10), sum: crc32.NewIEEE(), scratch: make([]byte, 0, 256)}
	allocs := testing.AllocsPerRun(5, func() {
		w.err = nil
		w.buf.Reset(io.Discard)
		if err := s.writeOrderedBooks(&w); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 32 {
		t.Fatalf("writeOrderedBooks over %d libraries allocated %.1f times/run, want <= 32", users, allocs)
	}

	// P4: recovering an opLog update must do 0 heap allocations when capacity exists.
	live := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, live.Close()) })
	f := seedFixture(t, live)
	rec := logRecord{ProgressLog: f.log, user: f.user.ID}
	rec.Value = 42
	payload := capture(encode(nil, &rec)).must(t)
	logAllocs := testing.AllocsPerRun(50, func() {
		if err := live.applyPayload(opLog, payload, false, nil); err != nil {
			t.Fatal(err)
		}
	})
	if logAllocs != 0 {
		t.Fatalf("applyPayload(opLog update) allocated %.1f times/run, want 0", logAllocs)
	}
}

func TestSnapshotV1DuplicateOpLogIDRejected(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "snapshot.bin")
	f := capture(os.OpenFile(snapPath, os.O_CREATE|os.O_WRONLY, 0600)).must(t)
	w := snapshotWriter{buf: bufio.NewWriterSize(f, 64<<10), sum: crc32.NewIEEE()}
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	header[4] = snapVersionV1
	byteOrder.PutUint64(header[8:], 6)
	w.write(header[:])
	total := counts{1, 1, 1, 1, 1, 2} // 2 opLog records expected
	w.record(recCounts, &total)
	w.record(opWork, &model.Work{ID: 1, Key: "w1", Title: "Work 1"})
	w.record(opEdition, &model.Edition{ID: 1, WorkID: 1, Title: "Ed 1"})
	w.record(opUser, &model.User{ID: 1, Key: "u1", Handle: "u1"})
	var sizes [12]byte
	byteOrder.PutUint32(sizes[:4], 1)  // 1 book
	byteOrder.PutUint32(sizes[4:8], 1) // 1 read
	byteOrder.PutUint32(sizes[8:], 2)  // 2 logs
	w.write(sizes[:])
	w.record(opBook, &model.UserBook{ID: 1, UserID: 1, WorkID: 1, EditionID: 1})
	w.record(opRead, &model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 1, EditionID: 1})
	// Two opLog records both claiming ID 1 (same parent ReadThroughID 1).
	w.record(opLog, &model.ProgressLog{ID: 1, ReadThroughID: 1, LoggedAt: 10, Unit: model.UnitPages, Value: 5})
	w.record(opLog, &model.ProgressLog{ID: 1, ReadThroughID: 1, LoggedAt: 20, Unit: model.UnitPages, Value: 6})
	check(t, w.err)
	trailer := byteOrder.AppendUint32(nil, w.sum.Sum32())
	capture(w.buf.Write(trailer)).must(t)
	check(t, w.buf.Flush())
	check(t, f.Close())

	_, err := Open(dir, Options{})
	expect(t, err, ErrCorrupt)
}
