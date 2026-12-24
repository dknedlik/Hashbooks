package store

import (
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"pagezero/internal/model"
)

func FuzzWALRecovery(f *testing.F) {
	dir := f.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(f)
	seedRecoveryCorpus(f, s)
	check(f, s.Close())
	wal := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(f)
	f.Add(wal)
	f.Add([]byte{})
	f.Add(wal[:walHeader-1])
	f.Add(wal[:len(wal)-1])

	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), data, 0600))
		s, err := Open(dir, opts)
		if err != nil {
			expect(t, err, ErrCorrupt)
			return
		}
		lsn, totals, works := s.LSN(), s.recordCounts(), s.SearchWorks("", 0)
		check(t, s.Close())

		s = capture(Open(dir, opts)).must(t)
		defer s.Close()
		equal(t, s.LSN(), lsn)
		equal(t, s.recordCounts(), totals)
		equal(t, s.SearchWorks("", 0), works)
		w := capture(s.PutWork(model.Work{Title: "After recovery"})).must(t)
		equal(t, w.ID, totals[0]+1)
		check(t, s.Compact())
		check(t, s.Close())

		s = capture(Open(dir, opts)).must(t)
		defer s.Close()
		totals[0]++
		equal(t, s.LSN(), lsn+1)
		equal(t, s.recordCounts(), totals)
		equal(t, s.SearchWorks("", 0), append(works, w))
		check(t, s.Close())
	})
}

func FuzzSnapshotRecovery(f *testing.F) {
	dir := f.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(f)
	seedRecoveryCorpus(f, s)
	check(f, s.Compact())
	check(f, s.Close())
	snapshot := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(f)
	f.Add(snapshot, false)
	f.Add(snapshot, true)
	f.Add(snapshot[:len(snapshot)-1], false)
	f.Add([]byte{}, false)
	badCRC := slices.Clone(snapshot)
	badCRC[len(badCRC)-1] ^= 1
	f.Add(badCRC, false)

	f.Fuzz(func(t *testing.T, data []byte, repairCRC bool) {
		// A repaired checksum lets mutations exercise record decoding as well.
		validCRC := false
		if end := len(data) - crcSize; end >= 0 {
			sum := crc32.ChecksumIEEE(data[:end])
			if repairCRC {
				data = slices.Clone(data)
				byteOrder.PutUint32(data[end:], sum)
			}
			validCRC = byteOrder.Uint32(data[end:]) == sum
		}
		dir := t.TempDir()
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), data, 0600))
		s, err := Open(dir, opts)
		if !validCRC || err != nil {
			if s != nil {
				check(t, s.Close())
			}
			expect(t, err, ErrCorrupt)
			return
		}
		check(t, s.Close())
	})
}

func seedRecoveryCorpus(t testing.TB, s *Store) {
	t.Helper()
	f := seedLayer2(t, s)
	check(t, s.PutImportRow(f.user.ID, model.ImportRow{JobID: f.job.ID, Status: model.ImportRowMatched,
		ResolvedWorkID: f.work.ID, ResolvedEditionID: f.edition.ID}))
}
