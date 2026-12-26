package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"hashbooks/internal/model"
)

func TestHotBackup(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.PutWork(model.Work{Title: "Snapshot work"})).must(t)
	check(t, s.Compact())
	capture(s.PutWork(model.Work{Title: "WAL work"})).must(t)
	key := capture(s.TOTPKey()).must(t)
	before := storeFiles(t, src)
	walEnd := s.walEnd
	equal(t, s.WALBytes(), walEnd)
	if walEnd <= 0 {
		t.Fatalf("expected non-zero WALBytes after write, got %d", walEnd)
	}

	dest := filepath.Join(t.TempDir(), "nested", "backup")
	check(t, s.Backup(dest))
	equal(t, storeFiles(t, src), before)
	equal(t, s.walEnd, walEnd)
	equal(t, s.WALBytes(), walEnd)
	equal(t, capture(VerifyBackup(dest)).must(t), uint64(2))
	equal(t, capture(os.ReadFile(filepath.Join(dest, "totp.key"))).must(t), key[:])
	info := capture(os.Stat(filepath.Join(dest, "totp.key"))).must(t)
	equal(t, info.Mode().Perm(), os.FileMode(0600))
	equal(t, capture(os.Stat(filepath.Join(dest, "wal.log"))).must(t).Size(), int64(0))
	expect(t, s.Backup(dest), ErrConflict)
	alias := filepath.Join(t.TempDir(), "alias")
	check(t, os.Symlink(src, alias))
	expect(t, s.Backup(alias), ErrConflict)

	restored := capture(Open(dest, Options{})).must(t)
	equal(t, restored.WALBytes(), int64(0))
	equal(t, restored.SearchWorks("", 0), s.SearchWorks("", 0))
	check(t, restored.Close())

	done := make(chan error, 1)
	go func() {
		for id := 3; id <= 42; id++ {
			if _, err := s.PutWork(model.Work{Title: fmt.Sprintf("Concurrent work %d", id)}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	concurrent := filepath.Join(t.TempDir(), "concurrent")
	backupErr := s.Backup(concurrent)
	check(t, <-done)
	check(t, backupErr)
	restored = capture(Open(concurrent, Options{})).must(t)
	t.Cleanup(func() { check(t, restored.Close()) })
	check(t, restored.VerifyInvariants())
	equal(t, uint64(len(restored.SearchWorks("", 0))), restored.LSN())
	if restored.LSN() < 2 || restored.LSN() > 42 {
		t.Fatalf("unexpected backup LSN %d", restored.LSN())
	}
	equal(t, s.LSN(), uint64(42))
	failure := errors.New("injected WAL failure")
	s.fault = func(string) error { return failure }
	expect(t, capture(s.PutWork(model.Work{Title: "Failed"})).err, failure)
	expect(t, s.Backup(filepath.Join(t.TempDir(), "failed")), failure)
	check(t, s.Close())
	expect(t, s.Backup(filepath.Join(t.TempDir(), "closed")), os.ErrClosed)
}

func TestSnapshotPrev(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.PutWork(model.Work{Title: "One"})).must(t)
	check(t, s.Compact())
	first := storeFiles(t, dir)["snapshot.bin"]
	capture(s.PutWork(model.Work{Title: "Two"})).must(t)

	before := storeFiles(t, dir)
	s.fault = func(point string) error {
		if point == "compact.verify" {
			path := filepath.Join(dir, "snapshot.tmp")
			data := capture(os.ReadFile(path)).must(t)
			data[len(data)-1] ^= 1
			return os.WriteFile(path, data, 0600)
		}
		return nil
	}
	expect(t, s.Compact(), ErrCorrupt)
	equal(t, storeFiles(t, dir), before)
	s.fault = nil

	check(t, s.Compact())
	equal(t, storeFiles(t, dir)["snapshot.prev.bin"], first)
	second := storeFiles(t, dir)["snapshot.bin"]
	capture(s.PutWork(model.Work{Title: "Three"})).must(t)
	check(t, s.Compact())
	equal(t, storeFiles(t, dir)["snapshot.prev.bin"], second)
	check(t, s.Close())
	stale := filepath.Join(dir, "snapshot.prev.tmp")
	check(t, os.WriteFile(stale, []byte("interrupted copy"), 0600))
	s = capture(Open(dir, Options{})).must(t)
	_, err := os.Stat(stale)
	expect(t, err, os.ErrNotExist)
	equal(t, s.LSN(), uint64(3))
	check(t, s.Close())

	check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), []byte("corrupt"), 0600))
	expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
	check(t, os.Remove(filepath.Join(dir, "snapshot.bin")))
	check(t, os.Remove(filepath.Join(dir, "wal.log")))
	expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
	_, err = os.Stat(filepath.Join(dir, "wal.log"))
	expect(t, err, os.ErrNotExist)
	equal(t, storeFiles(t, dir)["snapshot.prev.bin"], second)
}

func TestVerifyBackupRequiredFiles(t *testing.T) {
	dir := t.TempDir()
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	capture(s.CreateUser(model.User{Key: "alice", Handle: "alice", TOTPSecretEnc: []byte{1}})).must(t)
	keyPath := filepath.Join(dir, "totp.key")
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	for _, size := range []int{31, 33} {
		check(t, os.WriteFile(keyPath, make([]byte, size), 0600))
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	}
	check(t, os.WriteFile(keyPath, make([]byte, 32), 0600))
	equal(t, capture(VerifyBackup(dir)).must(t), uint64(1))

	check(t, s.Compact())
	check(t, s.Close())
	snapshot := filepath.Join(dir, "snapshot.bin")
	wal := filepath.Join(dir, "wal.log")
	check(t, os.Remove(wal))
	equal(t, capture(VerifyBackup(dir)).must(t), uint64(1))
	check(t, os.Remove(keyPath))
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	check(t, os.Rename(snapshot, filepath.Join(dir, "snapshot.prev.bin")))
	check(t, os.Remove(filepath.Join(dir, "LOCK")))
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	check(t, os.WriteFile(wal, nil, 0600))
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
}

func TestBackupDestinationConflicts(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "source")
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	for _, name := range []string{"snapshot.prev.bin", "totp.key"} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			check(t, os.WriteFile(filepath.Join(dest, name), []byte("existing"), 0600))
			expect(t, s.Backup(dest), ErrConflict)
			expect(t, capture(SalvageDir(src, dest)).err, ErrConflict)
			equal(t, storeFiles(t, dest), map[string]string{name: "existing"})
		})
	}
	alias := filepath.Join(root, "alias")
	check(t, os.Symlink(src, alias))
	for _, path := range []string{src, alias} {
		dest := filepath.Join(path, "nested", "backup")
		expect(t, s.Backup(dest), ErrConflict)
		expect(t, capture(SalvageDir(src, dest)).err, ErrConflict)
	}
	t.Run("case-insensitive ancestor", func(t *testing.T) {
		upper := filepath.Join(root, "SOURCE")
		if _, err := os.Stat(upper); errors.Is(err, os.ErrNotExist) {
			t.Skip("case-sensitive filesystem")
		} else {
			check(t, err)
		}
		dest := filepath.Join(upper, "nested", "backup")
		expect(t, s.Backup(dest), ErrConflict)
		expect(t, capture(SalvageDir(src, dest)).err, ErrConflict)
	})
	_, err := os.Stat(filepath.Join(src, "nested"))
	expect(t, err, os.ErrNotExist)
}

func TestInspectAndSalvage(t *testing.T) {
	src := t.TempDir()
	s := capture(Open(src, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	first := capture(s.PutWork(model.Work{Title: "One"})).must(t)
	fr1 := []byte(storeFiles(t, src)["wal.log"])
	check(t, s.Compact())
	second := capture(s.PutWork(model.Work{Title: "Two"})).must(t)
	fr2 := []byte(storeFiles(t, src)["wal.log"])
	check(t, s.Compact())
	third := capture(s.PutWork(model.Work{Title: "Three"})).must(t)
	fr3 := []byte(storeFiles(t, src)["wal.log"])
	key := capture(s.TOTPKey()).must(t)
	check(t, s.Close())

	valid := append(append(fr1, fr2...), fr3...)
	path := filepath.Join(src, "wal.log")
	snapshot := filepath.Join(src, "snapshot.bin")
	check(t, os.WriteFile(path, valid, 0600))
	equal(t, capture(VerifyBackup(src)).must(t), uint64(3))
	check(t, os.Remove(filepath.Join(src, "LOCK")))
	check(t, os.WriteFile(snapshot, []byte("damaged snapshot"), 0600))
	expect(t, capture(VerifyBackup(src)).err, ErrCorrupt)
	bad := capture(encodeFrame(nil, opWork, &model.Work{ID: 4, Title: "Broken"}, 3)).must(t)
	bad[len(bad)-1] ^= 1
	after := capture(encodeFrame(nil, opWork, &model.Work{ID: 5, Title: "After damage"}, 4)).must(t)
	check(t, os.WriteFile(path, append(append(valid, bad...), after...), 0600))
	before := storeFiles(t, src)
	report := capture(InspectDir(src)).must(t)
	dropped := int64(len(bad) + len(after))
	equal(t, report, DirReport{SnapshotExists: true, PrevSnapshotExists: true, PrevSnapshotValid: true,
		PrevSnapshotVersion: snapVersionV2, PrevSnapshotLSN: 1, WALBytes: int64(len(valid)) + dropped, WALValidFrames: 3, WALValidLSN: 3,
		WALCorruptOffset: int64(len(valid)), WALTrailingBytes: dropped, HasTOTPKey: true})

	dest := filepath.Join(t.TempDir(), "nested", "salvage")
	recovered := capture(SalvageDir(src, dest)).must(t)
	equal(t, recovered, SalvageReport{UsedPrevSnapshot: true, RecoveredFrames: 2,
		RecoveredLSN: 3, StoppedAtOffset: int64(len(valid)), DroppedBytes: dropped})
	equal(t, storeFiles(t, src), before)
	equal(t, capture(VerifyBackup(dest)).must(t), uint64(3))
	restored := capture(Open(dest, Options{})).must(t)
	t.Cleanup(func() { check(t, restored.Close()) })
	equal(t, restored.SearchWorks("", 0), []model.Work{first, second, third})
	equal(t, capture(restored.TOTPKey()).must(t), key)
	expect(t, capture(SalvageDir(src, dest)).err, ErrConflict)
	expect(t, capture(SalvageDir(src, filepath.Join(src, "child"))).err, ErrConflict)
	equal(t, storeFiles(t, src), before)

	check(t, os.WriteFile(filepath.Join(src, "snapshot.prev.bin"), []byte("damaged previous snapshot"), 0600))
	expect(t, capture(SalvageDir(src, filepath.Join(t.TempDir(), "both-corrupt"))).err, ErrCorrupt)

	for _, tt := range []struct {
		name string
		tail []byte
	}{
		{"torn tail", fr2[:len(fr2)-1]},
		{"LSN gap", fr3},
		{"bad CRC", bad},
	} {
		t.Run("WAL only with "+tt.name, func(t *testing.T) {
			src := t.TempDir()
			data := append(fr1, tt.tail...)
			check(t, os.WriteFile(filepath.Join(src, "wal.log"), data, 0600))
			before := storeFiles(t, src)
			expect(t, capture(VerifyBackup(src)).err, ErrCorrupt)
			dest := filepath.Join(t.TempDir(), "wal-only")
			recovered := capture(SalvageDir(src, dest)).must(t)
			equal(t, recovered, SalvageReport{RecoveredFrames: 1, RecoveredLSN: 1,
				StoppedAtOffset: int64(len(fr1)), DroppedBytes: int64(len(tt.tail))})
			equal(t, capture(VerifyBackup(dest)).must(t), uint64(1))
			equal(t, storeFiles(t, src), before)
		})
	}
}

func storeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	for _, entry := range capture(os.ReadDir(dir)).must(t) {
		files[entry.Name()] = string(capture(os.ReadFile(filepath.Join(dir, entry.Name()))).must(t))
	}
	return files
}

func TestVerifyBackupStructural(t *testing.T) {
	// Empty dir fails.
	empty := t.TempDir()
	expect(t, capture(VerifyBackupStructural(empty)).err, ErrCorrupt)

	// Valid snapshot + WAL + TOTP key passes and returns highest LSN.
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	capture(s.CreateUser(model.User{Key: "alice", Handle: "alice", TOTPSecretEnc: []byte{1, 2, 3}})).must(t)
	capture(s.PutWork(model.Work{Key: "w:1", Title: "Snap Work"})).must(t)
	check(t, s.Compact())
	capture(s.PutWork(model.Work{Key: "w:2", Title: "WAL Work"})).must(t)
	check(t, s.Close())

	keyPath := filepath.Join(dir, "totp.key")
	// Missing required totp.key fails.
	expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
	// Invalid totp.key length fails.
	check(t, os.WriteFile(keyPath, make([]byte, 31), 0600))
	expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
	// Valid 32-byte totp.key passes.
	check(t, os.WriteFile(keyPath, make([]byte, 32), 0600))
	equal(t, capture(VerifyBackupStructural(dir)).must(t), uint64(3))

	// Snapshot-only passes.
	snapOnly := t.TempDir()
	s2 := capture(Open(snapOnly, Options{DisableSync: true})).must(t)
	capture(s2.PutWork(model.Work{Key: "w:1", Title: "Only Snap"})).must(t)
	check(t, s2.Compact())
	check(t, s2.Close())
	check(t, os.Remove(filepath.Join(snapOnly, "wal.log")))
	equal(t, capture(VerifyBackupStructural(snapOnly)).must(t), uint64(1))
	// Unexpected corrupt totp.key even without TOTP user fails.
	check(t, os.WriteFile(filepath.Join(snapOnly, "totp.key"), []byte("short"), 0600))
	expect(t, capture(VerifyBackupStructural(snapOnly)).err, ErrCorrupt)
	check(t, os.Remove(filepath.Join(snapOnly, "totp.key")))

	// Missing snapshot.bin while snapshot.prev.bin exists fails.
	prevOnly := t.TempDir()
	check(t, os.WriteFile(filepath.Join(prevOnly, "snapshot.prev.bin"), []byte("x"), 0600))
	expect(t, capture(VerifyBackupStructural(prevOnly)).err, ErrCorrupt)

	// Corrupted snapshot CRC fails.
	snapCorrupt := t.TempDir()
	origSnap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	badSnap := append([]byte(nil), origSnap...)
	badSnap[len(badSnap)-1] ^= 1
	check(t, os.WriteFile(filepath.Join(snapCorrupt, "snapshot.bin"), badSnap, 0600))
	expect(t, capture(VerifyBackupStructural(snapCorrupt)).err, ErrCorrupt)

	// Corrupted WAL CRC fails.
	walCorrupt := t.TempDir()
	check(t, os.WriteFile(filepath.Join(walCorrupt, "snapshot.bin"), origSnap, 0600))
	check(t, os.WriteFile(filepath.Join(walCorrupt, "totp.key"), make([]byte, 32), 0600))
	origWAL := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(t)
	badWAL := append([]byte(nil), origWAL...)
	badWAL[len(badWAL)-1] ^= 1
	check(t, os.WriteFile(filepath.Join(walCorrupt, "wal.log"), badWAL, 0600))
	expect(t, capture(VerifyBackupStructural(walCorrupt)).err, ErrCorrupt)

	// Corrupted WAL LSN gap fails.
	walGap := t.TempDir()
	gapFrame := capture(encodeFrame(nil, opWork, &model.Work{ID: 9, Title: "Gap"}, 10)).must(t)
	check(t, os.WriteFile(filepath.Join(walGap, "snapshot.bin"), origSnap, 0600))
	check(t, os.WriteFile(filepath.Join(walGap, "totp.key"), make([]byte, 32), 0600))
	check(t, os.WriteFile(filepath.Join(walGap, "wal.log"), gapFrame, 0600))
	expect(t, capture(VerifyBackupStructural(walGap)).err, ErrCorrupt)

	// Valid frame CRC with corrupt TLV framing inside payload fails.
	walBadTLV := t.TempDir()
	hdr := make([]byte, walHeader)
	copy(hdr, walMagic)
	hdr[4], hdr[5] = version, opWork
	byteOrder.PutUint64(hdr[8:16], 1)
	badPayload := []byte{0x00, 0xff} // invalid tag 0
	byteOrder.PutUint32(hdr[16:20], uint32(len(badPayload)))
	frame := append(hdr, badPayload...)
	frame = byteOrder.AppendUint32(frame, crc32Checksum(frame))
	check(t, os.WriteFile(filepath.Join(walBadTLV, "wal.log"), frame, 0600))
	expect(t, capture(VerifyBackupStructural(walBadTLV)).err, ErrCorrupt)
}

func crc32Checksum(b []byte) uint32 {
	return crc32.ChecksumIEEE(b)
}
