package store

import (
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hashbooks/internal/model"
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
		t.Cleanup(func() { check(t, s.Close()) })
		equal(t, s.LSN(), lsn)
		equal(t, s.recordCounts(), totals)
		equal(t, s.SearchWorks("", 0), works)
		w := capture(s.PutWork(model.Work{Title: "After recovery"})).must(t)
		equal(t, w.ID, totals[0]+1)
		check(t, s.Compact())
		check(t, s.Close())

		s = capture(Open(dir, opts)).must(t)
		t.Cleanup(func() { check(t, s.Close()) })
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

func FuzzCodecRoundTrip(f *testing.F) {
	f.Add("Shōgun\xff", int16(-431), ^uint64(0), []byte{0, 0xff}, []byte{1, 0x80})
	f.Add("", int16(0), uint64(0), []byte{}, []byte{0, 0})
	f.Add("村上春樹", int16(32767), uint64(1)<<63, []byte{0x80}, []byte{250, 1, 0xff})
	f.Fuzz(func(t *testing.T, raw string, year int16, mask uint64, data, arbitrary []byte) {
		records := []struct {
			op        byte
			want, got any
		}{
			{opWork, &model.Work{Title: raw, Authors: []string{"", raw}, Year: year,
				ReadingProfile: model.ReadingProfile(mask), ToneMask: model.ToneMask(mask) & model.AllTonesMask,
				GenreThemes: model.GenreThemeMask(^mask) & model.AllGenreThemesMask}, &model.Work{}},
			{opEdition, &model.Edition{Title: raw, PublishYear: year,
				Contributors: []model.Contributor{{Name: raw, Role: string(data)}, {}}}, &model.Edition{}},
			{opUser, &model.User{Handle: raw, PasswordHash: data, TOTPSecretEnc: []byte{},
				YearlyGoals: []model.YearlyGoal{{Year: uint16(year), Books: uint16(mask), Pages: uint32(mask >> 16)}, {}}}, &model.User{}},
			{opBook, &model.UserBook{Shelves: mask, ToneOverridden: true, ToneOverride: model.ToneHopeful}, &model.UserBook{}},
		}
		s := newStore("")
		for _, tc := range records {
			wire := capture(encode(nil, tc.want)).must(t)
			decoded := codec{src: wire, decoding: true}
			decoded.record(tc.got)
			equal(t, decoded.bad, false)
			equal(t, tc.got, tc.want)

			// An unterminated length varint must reject the whole record.
			broken := append(wire, 255, 0x80)
			expect(t, s.applyPayload(tc.op, broken, false, nil), ErrCorrupt)

			// Arbitrary records may contain valid unknown tags, which are skipped.
			decoded = codec{src: arbitrary, decoding: true}
			decoded.record(tc.got)
			if decoded.bad {
				expect(t, s.applyPayload(tc.op, arbitrary, false, nil), ErrCorrupt)
			}
		}
		equal(t, s.recordCounts(), counts{})
	})
}

func FuzzSearchTokenizer(f *testing.F) {
	f.Add([]byte("أولاد حارتنا ノルウェイの森 村上春樹 e\u0301\x00\x1f"), []byte("'Salem's Lot Shōgun"))
	f.Add([]byte{0xff, 0x80, 0xc0, 0xaf}, []byte{0xed, 0xa0, 0x80, 0})
	f.Add([]byte(strings.Repeat("A", 65536)), []byte(strings.Repeat("é", 32769)))
	f.Fuzz(func(t *testing.T, rawTitle, rawEdition []byte) {
		s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
		defer func() { check(t, s.Close()) }()
		w := capture(s.PutWork(model.Work{Title: "Work " + string(rawTitle), Authors: []string{string(rawEdition)}})).must(t)
		capture(s.PutEdition(model.Edition{WorkID: w.ID, Title: string(rawEdition)})).must(t)
		for _, rebuild := range []bool{false, true} {
			if rebuild {
				check(t, s.rebuildSearch())
			}
			s.SearchWorks(string(rawTitle), 10)
			s.SearchWorks(string(rawEdition), 10)
			s.SearchWorks(w.Title, 10)
			check(t, s.VerifyInvariants())
		}
	})
}
