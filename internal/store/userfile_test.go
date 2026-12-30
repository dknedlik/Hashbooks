package store

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"hashbooks/internal/model"
)

func buildRichUserLibrary(userID uint32) *userLibrary {
	lib := &userLibrary{
		books:          make([]model.UserBook, 1),
		reads:          make([]model.ReadThrough, 1),
		logs:           make([]model.ProgressLog, 1),
		byWork:         make(map[uint32]uint32),
		bookText:       make(map[uint32]model.UserBookText),
		reasons:        make(map[uint32]string),
		notes:          make(map[uint32]model.ProgressNote),
		shelves:        make(map[uint8]model.UserShelf),
		nextSmartShelf: 7, // intentionally higher than max surviving smart shelf ID (5)
		rows:           make(map[uint32]map[uint32]model.ImportRow),
		bookReads:      children{ends: make([]childEnds, 1), next: make([]uint32, 1)},
		readLogs:       children{ends: make([]childEnds, 1), next: make([]uint32, 1)},
	}

	b1 := model.UserBook{
		ID: 7, UserID: userID, WorkID: 101, EditionID: 201, Status: model.StatusReading, Rating: 16,
		ProfileOverrideMask: model.ProfileOverrideDemand | model.ProfileOverridePace,
		ProfileOverride:     model.DemandDemanding | model.PacePropulsive,
		ToneOverridden:      true, ToneOverride: model.ToneTense | model.ToneAtmospheric,
		Shelves: (1 << 0) | (1 << 63), OwnedFormats: model.OwnPaperback | model.OwnEbook,
		ReviewHasSpoilers: true, AddedAt: 1700000001, UpdatedAt: 1700000100,
	}
	b2 := model.UserBook{
		ID: 42, UserID: userID, WorkID: 202, EditionID: 0, Status: model.StatusDNF,
		AddedAt: 1700000002, UpdatedAt: 1700000200,
	}
	lib.books = append(lib.books, b1, b2)
	lib.byWork[b1.WorkID] = 1
	lib.byWork[b2.WorkID] = 2
	lib.bookReads.addParent()
	lib.bookReads.addParent()

	r1 := model.ReadThrough{
		ID: 3, UserBookID: 7, UserID: userID, WorkID: 101, EditionID: 201,
		Outcome: model.OutcomeFinished, StartedDate: 20250101, EndedDate: 20250115,
	}
	r2 := model.ReadThrough{
		ID: 99, UserBookID: 42, UserID: userID, WorkID: 202, EditionID: 0,
		Outcome: model.OutcomeDNF, StartedDate: 20250201, EndedDate: 20250203, DNFPercent: 25, DNFPages: 110,
	}
	lib.reads = append(lib.reads, r1, r2)
	lib.bookReads.append(1, 1)
	lib.bookReads.append(2, 2)
	lib.readLogs.addParent()
	lib.readLogs.addParent()

	l1 := model.ProgressLog{ID: 5, ReadThroughID: 3, LoggedAt: 1700000300, Unit: model.UnitPages, Value: 150}
	l2 := model.ProgressLog{ID: 500, ReadThroughID: 99, LoggedAt: 1700000400, Unit: model.UnitAudioSeconds, Value: 7200}
	lib.logs = append(lib.logs, l1, l2)
	lib.readLogs.append(1, 1)
	lib.readLogs.append(2, 2)

	lib.bookText[7] = model.UserBookText{
		UserBookID: 7, ReviewText: "Sharp pacing.", PrivateNotes: "Re-read ch. 3", ContentWarningNote: "Spoilers",
	}
	lib.reasons[99] = "Narrator mismatch"
	lib.notes[500] = model.ProgressNote{Kind: model.NoteQuote, Location: "p. 112", Text: "Stopped near part two"}

	lib.shelves[0] = model.UserShelf{Slot: 0, Name: "Favorites"}
	lib.shelves[63] = model.UserShelf{Slot: 63, Name: "翻訳"}

	lib.smartShelves = []model.SmartShelf{
		{ID: 2, Name: "Owned Fast", HasStatus: true, Status: model.StatusReading, ShelfSlot: 0, OwnedOnly: true, ProfileInclude: model.ProfileFilterPacePropulsive, Sort: "rating_desc"},
		{ID: 5, Name: "Long Classics", ShelfSlot: -1, MinPages: 500, GenreThemeInclude: uint32(model.GenreFiction | model.GenreHistorical), Query: "monte cristo"},
	}

	lib.jobs = []model.ImportJob{
		{ID: 2, UserID: userID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 5, CreatedAt: 1700000500},
		{ID: 11, UserID: userID, Source: model.ImportStoryGraphCSV, Status: model.ImportRunning, TotalRows: 3, MatchedRows: 1, CreatedAt: 1700000600},
		{ID: 17, UserID: userID, Source: model.ImportGoodreadsCSV, Status: model.ImportCompleted, TotalRows: 2, MatchedRows: 2, CreatedAt: 1700000700, CompletedAt: 1700000710},
	}
	lib.rows[2] = map[uint32]model.ImportRow{
		0: {JobID: 2, RowIndex: 0, UserID: userID, Status: model.ImportRowPending, RawTitle: "Dune", RawJSON: `{"title":"Dune"}`},
		4: {JobID: 2, RowIndex: 4, UserID: userID, Status: model.ImportRowMatched, RawTitle: "Foundation", ResolvedWorkID: 101, ResolvedEditionID: 201},
	}
	lib.rows[17] = map[uint32]model.ImportRow{
		1: {JobID: 17, RowIndex: 1, UserID: userID, Status: model.ImportRowSkipped, RawTitle: "Dup"},
	}
	return lib
}

func buildLargeUserLibrary(userID uint32, nBooks int) *userLibrary {
	lib := &userLibrary{
		books:     make([]model.UserBook, 1, nBooks+1),
		reads:     make([]model.ReadThrough, 1, nBooks*2+1),
		logs:      make([]model.ProgressLog, 1, nBooks*4+1),
		byWork:    make(map[uint32]uint32, nBooks),
		bookText:  make(map[uint32]model.UserBookText, nBooks/5+1),
		reasons:   make(map[uint32]string, nBooks/5+1),
		notes:     make(map[uint32]model.ProgressNote, nBooks/5+1),
		shelves:   make(map[uint8]model.UserShelf, 8),
		rows:      make(map[uint32]map[uint32]model.ImportRow, 4),
		bookReads: children{ends: make([]childEnds, 1, nBooks+1), next: make([]uint32, 1, nBooks*2+1)},
		readLogs:  children{ends: make([]childEnds, 1, nBooks*2+1), next: make([]uint32, 1, nBooks*4+1)},
	}
	var readID, logID uint32
	for i := 1; i <= nBooks; i++ {
		bid := uint32(i * 3)
		wid := uint32(i + 1000)
		lib.books = append(lib.books, model.UserBook{
			ID: bid, UserID: userID, WorkID: wid, Status: model.StatusFinished, Rating: model.Rating((i % 20) + 1),
			AddedAt: 1700000000 + int64(i), UpdatedAt: 1700000000 + int64(i*2),
		})
		bIdx := uint32(i)
		lib.byWork[wid] = bIdx
		lib.bookReads.addParent()
		if i%5 == 0 {
			lib.bookText[bid] = model.UserBookText{UserBookID: bid, ReviewText: "Solid read.", PrivateNotes: "Note"}
		}
		for range 2 {
			readID += 2
			lib.reads = append(lib.reads, model.ReadThrough{
				ID: readID, UserBookID: bid, UserID: userID, WorkID: wid, Outcome: model.OutcomeFinished,
				StartedDate: 20240101, EndedDate: 20240110,
			})
			rIdx := uint32(len(lib.reads) - 1)
			lib.bookReads.append(bIdx, rIdx)
			lib.readLogs.addParent()
			if readID%10 == 0 {
				lib.reasons[readID] = "Re-read break"
			}
			for range 2 {
				logID += 3
				lib.logs = append(lib.logs, model.ProgressLog{
					ID: logID, ReadThroughID: readID, LoggedAt: 1700000000 + int64(logID), Unit: model.UnitPages, Value: 100,
				})
				lIdx := uint32(len(lib.logs) - 1)
				lib.readLogs.append(rIdx, lIdx)
				if logID%15 == 0 {
					lib.notes[logID] = model.ProgressNote{Text: "Good chapter"}
				}
			}
		}
	}
	for s := range uint8(8) {
		lib.shelves[s] = model.UserShelf{Slot: s, Name: fmt.Sprintf("Shelf %d", s)}
	}
	lib.nextSmartShelf = 10
	for i := range 4 {
		lib.smartShelves = append(lib.smartShelves, model.SmartShelf{
			ID: uint32(i*2 + 1), Name: fmt.Sprintf("Smart %d", i), ShelfSlot: int8(i),
		})
	}
	for j := 1; j <= 4; j++ {
		jid := uint32(j * 5)
		st := model.ImportCompleted
		if j == 1 {
			st = model.ImportPending
		}
		lib.jobs = append(lib.jobs, model.ImportJob{
			ID: jid, UserID: userID, Source: model.ImportGoodreadsCSV, Status: st, TotalRows: 5, CreatedAt: 1700001000,
		})
		rm := make(map[uint32]model.ImportRow, 5)
		for ri := range uint32(5) {
			rm[ri] = model.ImportRow{
				JobID: jid, RowIndex: ri, UserID: userID, Status: model.ImportRowUnmatched,
				RawTitle: fmt.Sprintf("Title %d-%d", j, ri), RawJSON: `{"k":"v"}`,
			}
		}
		lib.rows[jid] = rm
	}
	return lib
}

func assertUserLibsEqual(t *testing.T, got, want *userLibrary) {
	t.Helper()
	equal(t, got.books, want.books)
	equal(t, got.reads, want.reads)
	equal(t, got.logs, want.logs)
	equal(t, got.byWork, want.byWork)
	equal(t, got.bookReads, want.bookReads)
	equal(t, got.readLogs, want.readLogs)
	equal(t, got.nextSmartShelf, want.nextSmartShelf)
	equal(t, got.smartShelves, want.smartShelves)
	equal(t, got.jobs, want.jobs)
	if len(got.bookText) != len(want.bookText) {
		t.Fatalf("bookText len: got %d, want %d", len(got.bookText), len(want.bookText))
	}
	for k, v := range want.bookText {
		equal(t, got.bookText[k], v)
	}
	if len(got.reasons) != len(want.reasons) {
		t.Fatalf("reasons len: got %d, want %d", len(got.reasons), len(want.reasons))
	}
	for k, v := range want.reasons {
		equal(t, got.reasons[k], v)
	}
	if len(got.notes) != len(want.notes) {
		t.Fatalf("notes len: got %d, want %d", len(got.notes), len(want.notes))
	}
	for k, v := range want.notes {
		equal(t, got.notes[k], v)
	}
	if len(got.shelves) != len(want.shelves) {
		t.Fatalf("shelves len: got %d, want %d", len(got.shelves), len(want.shelves))
	}
	for k, v := range want.shelves {
		equal(t, got.shelves[k], v)
	}
	if len(got.rows) != len(want.rows) {
		t.Fatalf("rows map len: got %d, want %d", len(got.rows), len(want.rows))
	}
	for jid, wm := range want.rows {
		gm := got.rows[jid]
		equal(t, len(gm), len(wm))
		for ri, wr := range wm {
			equal(t, gm[ri], wr)
		}
	}
}

func repairUserFileCRC(data []byte) []byte {
	out := slices.Clone(data)
	if len(out) >= crcSize {
		end := len(out) - crcSize
		byteOrder.PutUint32(out[end:], crc32.ChecksumIEEE(out[:end]))
	}
	return out
}

func buildPZU1Bytes(t *testing.T, userID uint32, gen, lsn uint64, smartNext, activeImports uint32, books, reads, logs, jobs uint32, recs []struct {
	op  byte
	val any
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	var hdr [userFileHeader]byte
	copy(hdr[0:4], userFileMagic)
	byteOrder.PutUint16(hdr[4:6], userFileVersion)
	byteOrder.PutUint32(hdr[8:12], userID)
	byteOrder.PutUint64(hdr[12:20], gen)
	byteOrder.PutUint64(hdr[20:28], lsn)
	byteOrder.PutUint32(hdr[28:32], books)
	byteOrder.PutUint32(hdr[32:36], reads)
	byteOrder.PutUint32(hdr[36:40], logs)
	byteOrder.PutUint32(hdr[40:44], jobs)
	byteOrder.PutUint32(hdr[44:48], smartNext)
	byteOrder.PutUint32(hdr[48:52], activeImports)
	buf.Write(hdr[:])
	for _, r := range recs {
		p := capture(encode(nil, r.val)).must(t)
		var rh [recHeader]byte
		rh[0] = r.op
		byteOrder.PutUint32(rh[1:], uint32(len(p)))
		buf.Write(rh[:])
		buf.Write(p)
	}
	crc := crc32.ChecksumIEEE(buf.Bytes())
	var tr [crcSize]byte
	byteOrder.PutUint32(tr[:], crc)
	buf.Write(tr[:])
	return buf.Bytes()
}

func TestUserGenPathHelpers(t *testing.T) {
	dir := "/tmp/hb"
	equal(t, userShardDir(dir, 1), filepath.Join(dir, "users", "1"))
	equal(t, userShardDir(dir, 256), filepath.Join(dir, "users", "0"))
	equal(t, userShardDir(dir, 257), filepath.Join(dir, "users", "1"))
	equal(t, userGenPath(dir, 257, 0x1a), filepath.Join(dir, "users", "1", "257.000000000000001a.bin"))

	uid, gen, ok := parseUserGenFilename("42.00000000000000ab.bin")
	equal(t, ok, true)
	equal(t, uid, uint32(42))
	equal(t, gen, uint64(0xab))

	uid, gen, ok = parseUserGenRelPath("42", "42.ffffffffffffffff.bin")
	equal(t, ok, true)
	equal(t, uid, uint32(42))
	equal(t, gen, uint64(math.MaxUint64))

	// Invalid filenames.
	for _, bad := range []string{
		"",
		"42.0000000000000001",
		"42.0000000000000001.tmp",
		"0.0000000000000001.bin",
		"042.0000000000000001.bin",
		"42.0000000000000000.bin",
		"42.000000000000000A.bin",
		"42.000000000000001.bin",
		"42.00000000000000001.bin",
		"42.000000000000000g.bin",
		"4294967296.0000000000000001.bin",
		"1/42.0000000000000001.bin",
		`1\42.0000000000000001.bin`,
		"42.0000000000000001.extra.bin",
		".u-42-1234.tmp",
	} {
		if _, _, ok := parseUserGenFilename(bad); ok {
			t.Errorf("parseUserGenFilename(%q) unexpectedly accepted", bad)
		}
	}

	// Wrong shard / invalid shard names.
	for _, tc := range [][2]string{
		{"0", "1.0000000000000001.bin"},
		{"01", "1.0000000000000001.bin"},
		{"256", "256.0000000000000001.bin"},
		{"-1", "1.0000000000000001.bin"},
		{"abc", "1.0000000000000001.bin"},
		{"", "1.0000000000000001.bin"},
	} {
		if _, _, ok := parseUserGenRelPath(tc[0], tc[1]); ok {
			t.Errorf("parseUserGenRelPath(%q, %q) unexpectedly accepted", tc[0], tc[1])
		}
	}

	equal(t, isUserGenTempFilename(".u-42-123456.tmp"), true)
	equal(t, isUserGenTempFilename("42.0000000000000001.bin"), false)
}

func TestUserGenRoundTrip(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		lib := &userLibrary{
			books: make([]model.UserBook, 1),
			reads: make([]model.ReadThrough, 1),
			logs:  make([]model.ProgressLog, 1),
		}
		check(t, writeUserGenFile(dir, 5, 1, 99, lib, false))
		got, lsn, err := readUserGenFile(userGenPath(dir, 5, 1), 5, 1, 0, 0, 0, 0, nil)
		check(t, err)
		equal(t, lsn, uint64(99))
		equal(t, len(got.books), 1)
		equal(t, len(got.reads), 1)
		equal(t, len(got.logs), 1)
		equal(t, len(got.jobs), 0)
		equal(t, got.nextSmartShelf, uint32(0))
	})

	t.Run("sequence_only_smart_shelf_next", func(t *testing.T) {
		dir := t.TempDir()
		lib := &userLibrary{
			books:          make([]model.UserBook, 1),
			reads:          make([]model.ReadThrough, 1),
			logs:           make([]model.ProgressLog, 1),
			nextSmartShelf: 42,
		}
		check(t, writeUserGenFile(dir, 9, 3, 123, lib, true))
		got, lsn, err := readUserGenFile(userGenPath(dir, 9, 3), 9, 3, 0, 0, 0, 0, nil)
		check(t, err)
		equal(t, lsn, uint64(123))
		equal(t, got.nextSmartShelf, uint32(42))
		equal(t, len(got.smartShelves), 0)
	})

	t.Run("rich_all_record_types", func(t *testing.T) {
		for _, disableSync := range []bool{false, true} {
			dir := t.TempDir()
			const uid, gen, lsn = uint32(257), uint64(99), uint64(4567)
			want := buildRichUserLibrary(uid)
			desc, err := writeUserGenFileDesc(dir, uid, gen, lsn, want, disableSync)
			check(t, err)
			equal(t, desc.activeImportCount, uint32(2))
			equal(t, desc.bookCount, uint32(2))
			equal(t, desc.readCount, uint32(2))
			equal(t, desc.logCount, uint32(2))
			equal(t, desc.jobCount, uint32(3))

			path := userGenPath(dir, uid, gen)
			got, gotLSN, err := readUserGenFile(path, uid, gen, 42, 99, 500, 17, func(workID, editionID uint32) error {
				return nil
			})
			check(t, err)
			equal(t, gotLSN, lsn)
			assertUserLibsEqual(t, got, want)

			// Full descriptor match.
			got2, err := readUserGenFileDesc(path, desc, 42, 99, 500, 17, nil)
			check(t, err)
			assertUserLibsEqual(t, got2, want)

			// Descriptor mismatch checks.
			badDesc := desc
			badDesc.byteLen++
			expect(t, capture2(readUserGenFileDesc(path, badDesc, 42, 99, 500, 17, nil)).err, ErrCorrupt)
			badDesc = desc
			badDesc.crc32 ^= 1
			expect(t, capture2(readUserGenFileDesc(path, badDesc, 42, 99, 500, 17, nil)).err, ErrCorrupt)
			badDesc = desc
			badDesc.includedLSN++
			expect(t, capture2(readUserGenFileDesc(path, badDesc, 42, 99, 500, 17, nil)).err, ErrCorrupt)

			// No leftover temp files.
			entries := capture(os.ReadDir(userShardDir(dir, uid))).must(t)
			equal(t, len(entries), 1)
		}
	})

	t.Run("large_library", func(t *testing.T) {
		dir := t.TempDir()
		want := buildLargeUserLibrary(7, 250)
		check(t, writeUserGenFile(dir, 7, 1, 9999, want, true))
		got, lsn, err := readUserGenFile(userGenPath(dir, 7, 1), 7, 1, 0, 0, 0, 0, nil)
		check(t, err)
		equal(t, lsn, uint64(9999))
		assertUserLibsEqual(t, got, want)
	})
}

func capture2[T any](v T, err error) struct {
	v   T
	err error
} {
	return struct {
		v   T
		err error
	}{v: v, err: err}
}

func TestUserGenMissingAndNonRegular(t *testing.T) {
	dir := t.TempDir()
	missing := userGenPath(dir, 1, 1)
	_, _, err := readUserGenFile(missing, 1, 1, 0, 0, 0, 0, nil)
	expect(t, err, os.ErrNotExist)

	// Directory at target path.
	dirPath := filepath.Join(dir, "adir")
	check(t, os.Mkdir(dirPath, 0700))
	_, _, err = readUserGenFile(dirPath, 1, 1, 0, 0, 0, 0, nil)
	expect(t, err, ErrCorrupt)

	// Symlink to a valid file must be rejected.
	lib := buildRichUserLibrary(1)
	check(t, writeUserGenFile(dir, 1, 1, 10, lib, true))
	linkPath := filepath.Join(dir, "link.bin")
	check(t, os.Symlink(userGenPath(dir, 1, 1), linkPath))
	_, _, err = readUserGenFile(linkPath, 1, 1, 0, 0, 0, 0, nil)
	expect(t, err, ErrCorrupt)
}

func TestUserGenCorruptionMatrix(t *testing.T) {
	dir := t.TempDir()
	const uid, gen, lsn = uint32(1), uint64(5), uint64(100)
	validLib := buildRichUserLibrary(uid)
	check(t, writeUserGenFile(dir, uid, gen, lsn, validLib, true))
	validData := capture(os.ReadFile(userGenPath(dir, uid, gen))).must(t)

	checkCorrupt := func(name string, data []byte, expUID uint32, expGen uint64, maxB, maxR, maxL, maxJ uint32, cat func(uint32, uint32) error) {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "u.bin")
			check(t, os.WriteFile(p, data, 0600))
			_, _, err := readUserGenFile(p, expUID, expGen, maxB, maxR, maxL, maxJ, cat)
			expect(t, err, ErrCorrupt)
		})
	}

	// Header & framing corruptions.
	checkCorrupt("empty", []byte{}, uid, gen, 0, 0, 0, 0, nil)
	checkCorrupt("short_header", validData[:userFileHeader-1], uid, gen, 0, 0, 0, 0, nil)
	checkCorrupt("missing_crc", validData[:len(validData)-1], uid, gen, 0, 0, 0, 0, nil)
	checkCorrupt("trailing_byte", append(slices.Clone(validData), 0x42), uid, gen, 0, 0, 0, 0, nil)

	badMagic := slices.Clone(validData)
	badMagic[0] = 'X'
	checkCorrupt("bad_magic", repairUserFileCRC(badMagic), uid, gen, 0, 0, 0, 0, nil)

	badVer := slices.Clone(validData)
	byteOrder.PutUint16(badVer[4:6], 2)
	checkCorrupt("bad_version", repairUserFileCRC(badVer), uid, gen, 0, 0, 0, 0, nil)

	badFlags := slices.Clone(validData)
	byteOrder.PutUint16(badFlags[6:8], 1)
	checkCorrupt("nonzero_flags", repairUserFileCRC(badFlags), uid, gen, 0, 0, 0, 0, nil)

	badReserved := slices.Clone(validData)
	badReserved[63] = 1
	checkCorrupt("nonzero_reserved", repairUserFileCRC(badReserved), uid, gen, 0, 0, 0, 0, nil)

	checkCorrupt("wrong_expected_user", validData, uid+1, gen, 0, 0, 0, 0, nil)
	checkCorrupt("wrong_expected_gen", validData, uid, gen+1, 0, 0, 0, 0, nil)

	badCRCHdr := slices.Clone(validData)
	badCRCHdr[10] ^= 0xff
	checkCorrupt("bad_crc_header", badCRCHdr, uid, gen, 0, 0, 0, 0, nil)

	badCRCBody := slices.Clone(validData)
	badCRCBody[userFileHeader+2] ^= 1
	checkCorrupt("bad_crc_body", badCRCBody, uid, gen, 0, 0, 0, 0, nil)

	badCRCTrailer := slices.Clone(validData)
	badCRCTrailer[len(badCRCTrailer)-1] ^= 1
	checkCorrupt("bad_crc_trailer", badCRCTrailer, uid, gen, 0, 0, 0, 0, nil)

	// Forged huge counts (must reject before allocating).
	forgedBooks := slices.Clone(validData)
	byteOrder.PutUint32(forgedBooks[28:32], math.MaxUint32)
	checkCorrupt("forged_huge_book_count", repairUserFileCRC(forgedBooks), uid, gen, 0, 0, 0, 0, nil)

	forgedJobs := slices.Clone(validData)
	byteOrder.PutUint32(forgedJobs[40:44], 1_000_000)
	checkCorrupt("forged_huge_job_count", repairUserFileCRC(forgedJobs), uid, gen, 0, 0, 0, 0, nil)

	badActive := slices.Clone(validData)
	byteOrder.PutUint32(badActive[48:52], 3) // actual is 2
	checkCorrupt("mismatched_active_imports", repairUserFileCRC(badActive), uid, gen, 0, 0, 0, 0, nil)

	// Max ID bounds checks.
	checkCorrupt("exceeds_maxBookID", validData, uid, gen, 41, 0, 0, 0, nil)
	checkCorrupt("exceeds_maxReadID", validData, uid, gen, 0, 98, 0, 0, nil)
	checkCorrupt("exceeds_maxLogID", validData, uid, gen, 0, 0, 499, 0, nil)
	checkCorrupt("exceeds_maxJobID", validData, uid, gen, 0, 0, 0, 16, nil)

	// Catalog check hook error.
	catErr := errors.New("missing work")
	checkCorrupt("checkCatalog_error", validData, uid, gen, 0, 0, 0, 0, func(w, e uint32) error {
		return catErr
	})

	// Semantic / structural corruptions constructed via PZU1 builder.
	b1 := model.UserBook{ID: 1, UserID: 1, WorkID: 10, Status: model.StatusReading}
	b2 := model.UserBook{ID: 2, UserID: 1, WorkID: 20, Status: model.StatusReading}
	r1 := model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 10, Outcome: model.OutcomeFinished}
	l1 := model.ProgressLog{ID: 1, ReadThroughID: 1, Unit: model.UnitPages, Value: 10}
	j1 := model.ImportJob{ID: 1, UserID: 1, Source: model.ImportGoodreadsCSV, Status: model.ImportCompleted, TotalRows: 1}

	type rec = struct {
		op  byte
		val any
	}

	// Out-of-order section.
	checkCorrupt("section_out_of_order", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 1, 1, 0, 0, []rec{
		{opRead, &r1}, {opBook, &b1},
	}), 1, 1, 0, 0, 0, 0, nil)

	// Disallowed opcodes.
	checkCorrupt("disallowed_op_work", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opWork, &model.Work{ID: 1, Title: "x"}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("disallowed_op_smart_seq", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opSmartShelfSeq, &smartShelfSeq{user: 1, next: 5}},
	}), 1, 1, 0, 0, 0, 0, nil)

	// Unsorted & duplicate IDs.
	checkCorrupt("unsorted_books", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 2, 0, 0, 0, []rec{
		{opBook, &b2}, {opBook, &b1},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("duplicate_book_id", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 2, 0, 0, 0, []rec{
		{opBook, &b1}, {opBook, &model.UserBook{ID: 1, UserID: 1, WorkID: 20, Status: model.StatusReading}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("duplicate_book_work", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 2, 0, 0, 0, []rec{
		{opBook, &b1}, {opBook, &model.UserBook{ID: 2, UserID: 1, WorkID: 10, Status: model.StatusReading}},
	}), 1, 1, 0, 0, 0, 0, nil)

	// Foreign UserID.
	foreignBook := b1
	foreignBook.UserID = 2
	checkCorrupt("foreign_book_user", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 1, 0, 0, 0, []rec{
		{opBook, &foreignBook},
	}), 1, 1, 0, 0, 0, 0, nil)

	// opLog with forbidden tag 6 inside PZU1.
	checkCorrupt("log_with_tag6", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 1, 1, 1, 0, []rec{
		{opBook, &b1}, {opRead, &r1}, {opLog, &logRecord{ProgressLog: l1, user: 1}},
	}), 1, 1, 0, 0, 0, 0, nil)

	// Orphan children.
	checkCorrupt("orphan_read", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 1, 0, 0, []rec{
		{opRead, &r1},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("read_wrong_work", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 1, 1, 0, 0, []rec{
		{opBook, &b1}, {opRead, &model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 99, Outcome: model.OutcomeFinished}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("orphan_log", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 1, 0, 1, 0, []rec{
		{opBook, &b1}, {opLog, &l1},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("orphan_book_text", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opUserBookText, &bookTextRecord{user: 1, UserBookText: model.UserBookText{UserBookID: 1, ReviewText: "x"}}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("orphan_reason", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opReadThroughReason, &dnfReasonRecord{user: 1, id: 1, text: "why"}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("orphan_note", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opProgressNote, &progressNoteRecord{user: 1, id: 1, note: model.ProgressNote{Text: "note"}}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("orphan_import_row", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opImportRow, &model.ImportRow{JobID: 1, RowIndex: 0, UserID: 1, Status: model.ImportRowPending}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("duplicate_import_row", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 1, []rec{
		{opImportJob, &j1},
		{opImportRow, &model.ImportRow{JobID: 1, RowIndex: 0, UserID: 1, Status: model.ImportRowPending}},
		{opImportRow, &model.ImportRow{JobID: 1, RowIndex: 0, UserID: 1, Status: model.ImportRowPending}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("duplicate_shelf_name", buildPZU1Bytes(t, 1, 1, 1, 0, 0, 0, 0, 0, 0, []rec{
		{opUserShelf, &shelfRecord{user: 1, UserShelf: model.UserShelf{Slot: 0, Name: "Fav"}}},
		{opUserShelf, &shelfRecord{user: 1, UserShelf: model.UserShelf{Slot: 1, Name: " fav "}}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("smart_shelf_above_next", buildPZU1Bytes(t, 1, 1, 1, 1, 0, 0, 0, 0, 0, []rec{
		{opSmartShelf, &smartShelfRecord{user: 1, shelf: model.SmartShelf{ID: 2, Name: "S", ShelfSlot: -1}}},
	}), 1, 1, 0, 0, 0, 0, nil)
	checkCorrupt("duplicate_smart_shelf_name", buildPZU1Bytes(t, 1, 1, 1, 5, 0, 0, 0, 0, 0, []rec{
		{opSmartShelf, &smartShelfRecord{user: 1, shelf: model.SmartShelf{ID: 1, Name: "Top", ShelfSlot: -1}}},
		{opSmartShelf, &smartShelfRecord{user: 1, shelf: model.SmartShelf{ID: 2, Name: "top", ShelfSlot: -1}}},
	}), 1, 1, 0, 0, 0, 0, nil)
}

func assertDecodedUserLibConsistent(t *testing.T, lib *userLibrary, desc userGenDesc, expUser uint32, expGen uint64, fileSize uint64) {
	t.Helper()
	if lib == nil || len(lib.books) < 1 || len(lib.reads) < 1 || len(lib.logs) < 1 {
		t.Fatalf("decoded invalid library sentinels")
	}
	if desc.userID != expUser || desc.gen != expGen || desc.byteLen != fileSize {
		t.Fatalf("descriptor mismatch: got (%d,%d,%d), want (%d,%d,%d)",
			desc.userID, desc.gen, desc.byteLen, expUser, expGen, fileSize)
	}
	if desc.bookCount != uint32(len(lib.books)-1) ||
		desc.readCount != uint32(len(lib.reads)-1) ||
		desc.logCount != uint32(len(lib.logs)-1) ||
		desc.jobCount != uint32(len(lib.jobs)) {
		t.Fatalf("descriptor counts mismatch library slices: desc=%+v books=%d reads=%d logs=%d jobs=%d",
			desc, len(lib.books)-1, len(lib.reads)-1, len(lib.logs)-1, len(lib.jobs))
	}

	var prevID uint32
	seenWork := make(map[uint32]uint32, len(lib.books)-1)
	for i := 1; i < len(lib.books); i++ {
		b := lib.books[i]
		if b.UserID != expUser || b.ID == 0 || b.ID <= prevID {
			t.Fatalf("book slot %d invalid user/ID order: %+v (prev=%d)", i, b, prevID)
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("book %d failed Validate: %v", b.ID, err)
		}
		if _, dup := seenWork[b.WorkID]; dup {
			t.Fatalf("duplicate WorkID %d in books", b.WorkID)
		}
		seenWork[b.WorkID] = uint32(i)
		prevID = b.ID
	}
	if len(lib.byWork) != len(seenWork) {
		t.Fatalf("byWork len %d != books %d", len(lib.byWork), len(seenWork))
	}
	for w, idx := range seenWork {
		if lib.byWork[w] != idx {
			t.Fatalf("byWork[%d]=%d, want %d", w, lib.byWork[w], idx)
		}
	}

	prevID = 0
	for i := 1; i < len(lib.reads); i++ {
		r := lib.reads[i]
		if r.UserID != expUser || r.ID == 0 || r.ID <= prevID {
			t.Fatalf("read slot %d invalid user/ID order: %+v (prev=%d)", i, r, prevID)
		}
		if err := r.Validate(); err != nil {
			t.Fatalf("read %d failed Validate: %v", r.ID, err)
		}
		pIdx, ok := lib.bookIndex(r.UserBookID)
		if !ok || lib.books[pIdx].WorkID != r.WorkID {
			t.Fatalf("orphan or mismatched read %d -> book %d", r.ID, r.UserBookID)
		}
		prevID = r.ID
	}
	if err := lib.bookReads.verify("book reads", len(lib.books), len(lib.reads), func(p, c uint32) bool {
		return lib.reads[c].UserBookID == lib.books[p].ID
	}); err != nil {
		t.Fatalf("bookReads link error: %v", err)
	}

	prevID = 0
	for i := 1; i < len(lib.logs); i++ {
		l := lib.logs[i]
		if l.ID == 0 || l.ID <= prevID {
			t.Fatalf("log slot %d invalid ID order: %+v (prev=%d)", i, l, prevID)
		}
		if err := l.Validate(); err != nil {
			t.Fatalf("log %d failed Validate: %v", l.ID, err)
		}
		if _, ok := lib.readIndex(l.ReadThroughID); !ok {
			t.Fatalf("orphan log %d -> read %d", l.ID, l.ReadThroughID)
		}
		prevID = l.ID
	}
	if err := lib.readLogs.verify("read logs", len(lib.reads), len(lib.logs), func(p, c uint32) bool {
		return lib.logs[c].ReadThroughID == lib.reads[p].ID
	}); err != nil {
		t.Fatalf("readLogs link error: %v", err)
	}

	for id, txt := range lib.bookText {
		if txt.UserBookID != id || !hasBookText(txt) {
			t.Fatalf("invalid bookText[%d]=%+v", id, txt)
		}
		if _, ok := lib.bookIndex(id); !ok {
			t.Fatalf("orphan bookText %d", id)
		}
	}
	for id, txt := range lib.reasons {
		if txt == "" {
			t.Fatalf("empty reason[%d]", id)
		}
		if _, ok := lib.readIndex(id); !ok {
			t.Fatalf("orphan reason %d", id)
		}
	}
	for id, note := range lib.notes {
		if !hasProgressNote(note) {
			t.Fatalf("empty note[%d]", id)
		}
		if err := note.Validate(); err != nil {
			t.Fatalf("invalid note[%d]: %v", id, err)
		}
		if _, ok := lib.logIndex(id); !ok {
			t.Fatalf("orphan note %d", id)
		}
	}

	seenShelfNames := make(map[string]bool, len(lib.shelves))
	for slot, sh := range lib.shelves {
		if sh.Slot != slot || slot >= 64 {
			t.Fatalf("invalid shelf slot %d: %+v", slot, sh)
		}
		if err := sh.Validate(); err != nil {
			t.Fatalf("shelf %d failed Validate: %v", slot, err)
		}
		norm := normalizeName(sh.Name)
		if seenShelfNames[norm] {
			t.Fatalf("duplicate shelf name %q", sh.Name)
		}
		seenShelfNames[norm] = true
	}

	if len(lib.smartShelves) > model.MaxSmartShelves {
		t.Fatalf("too many smart shelves: %d", len(lib.smartShelves))
	}
	prevID = 0
	seenSmartNames := make(map[string]bool, len(lib.smartShelves))
	for _, sh := range lib.smartShelves {
		if sh.ID == 0 || sh.ID <= prevID || sh.ID > lib.nextSmartShelf {
			t.Fatalf("invalid smart shelf ID order %+v (prev=%d next=%d)", sh, prevID, lib.nextSmartShelf)
		}
		if err := sh.Validate(); err != nil {
			t.Fatalf("smart shelf %d failed Validate: %v", sh.ID, err)
		}
		norm := normalizeName(sh.Name)
		if seenSmartNames[norm] {
			t.Fatalf("duplicate smart shelf name %q", sh.Name)
		}
		seenSmartNames[norm] = true
		prevID = sh.ID
	}

	prevID = 0
	var activeImports uint32
	for i := range lib.jobs {
		j := lib.jobs[i]
		if j.UserID != expUser || j.ID == 0 || j.ID <= prevID {
			t.Fatalf("job slot %d invalid user/ID order: %+v (prev=%d)", i, j, prevID)
		}
		if err := j.Validate(); err != nil {
			t.Fatalf("job %d failed Validate: %v", j.ID, err)
		}
		if isActiveImportStatus(j.Status) {
			activeImports++
		}
		prevID = j.ID
	}
	if activeImports != desc.activeImportCount {
		t.Fatalf("activeImportCount mismatch: got %d, desc %d", activeImports, desc.activeImportCount)
	}

	for jid, rm := range lib.rows {
		if _, ok := lib.jobIndex(jid); !ok || len(rm) == 0 {
			t.Fatalf("orphan or empty import row map for job %d", jid)
		}
		for ri, row := range rm {
			if row.JobID != jid || row.RowIndex != ri || row.UserID != expUser {
				t.Fatalf("import row key mismatch: jid=%d ri=%d row=%+v", jid, ri, row)
			}
			if err := row.Validate(); err != nil {
				t.Fatalf("import row (%d,%d) failed Validate: %v", jid, ri, err)
			}
		}
	}
}

func FuzzUserLibraryFileLoad(f *testing.F) {
	seedDir := f.TempDir()
	rich := buildRichUserLibrary(1)
	check(f, writeUserGenFile(seedDir, 1, 1, 10, rich, true))
	valid := capture(os.ReadFile(userGenPath(seedDir, 1, 1))).must(f)

	emptyLib := &userLibrary{
		books: make([]model.UserBook, 1),
		reads: make([]model.ReadThrough, 1),
		logs:  make([]model.ProgressLog, 1),
	}
	check(f, writeUserGenFile(seedDir, 1, 2, 0, emptyLib, true))
	emptyData := capture(os.ReadFile(userGenPath(seedDir, 1, 2))).must(f)

	seqOnly := &userLibrary{
		books:          make([]model.UserBook, 1),
		reads:          make([]model.ReadThrough, 1),
		logs:           make([]model.ProgressLog, 1),
		nextSmartShelf: 42,
	}
	check(f, writeUserGenFile(seedDir, 1, 3, 7, seqOnly, true))
	seqOnlyData := capture(os.ReadFile(userGenPath(seedDir, 1, 3))).must(f)

	largeLib := buildLargeUserLibrary(7, 20)
	check(f, writeUserGenFile(seedDir, 7, 4, 100, largeLib, true))
	largeData := capture(os.ReadFile(userGenPath(seedDir, 7, 4))).must(f)

	// Real Store -> deleted manual/smart shelves (tombstone gaps) + BC work + active imports -> Compact().
	realDir := f.TempDir()
	rs := capture(Open(realDir, Options{DisableSync: true})).must(f)
	rw := capture(rs.PutWork(model.Work{Title: "Odyssey", Year: -720, ReadingProfile: model.DemandDemanding | model.PaceUnhurried, ToneMask: model.ToneAtmospheric})).must(f)
	ru := capture(rs.CreateUser(model.User{Key: "fuzz-u", Handle: "fuzzu"})).must(f)
	rb := capture(rs.PutUserBook(ru.ID, model.UserBook{WorkID: rw.ID, Status: model.StatusReading, Rating: 19, Shelves: 1 << 2, AddedAt: -10, UpdatedAt: 10})).must(f)
	rr := capture(rs.PutReadThrough(ru.ID, model.ReadThrough{UserBookID: rb.ID, WorkID: rw.ID, Outcome: model.OutcomeDNF, StartedDate: 20240101, EndedDate: 20240102, DNFPercent: 15, DNFPages: 50})).must(f)
	rl := capture(rs.AppendProgress(ru.ID, model.ProgressLog{ReadThroughID: rr.ID, LoggedAt: 100, Unit: model.UnitPages, Value: 50})).must(f)
	check(f, rs.PutUserBookText(ru.ID, model.UserBookText{UserBookID: rb.ID, ReviewText: "r", PrivateNotes: "p", ContentWarningNote: "c"}))
	check(f, rs.PutReadThroughReason(ru.ID, rr.ID, "why"))
	check(f, rs.PutProgressNote(ru.ID, rl.ID, "n"))
	check(f, rs.PutUserShelf(ru.ID, model.UserShelf{Slot: 1, Name: "Gone"}))
	check(f, rs.DeleteUserShelf(ru.ID, 1))
	check(f, rs.PutUserShelf(ru.ID, model.UserShelf{Slot: 2, Name: "Kept"}))
	rsh := capture(rs.PutSmartShelf(ru.ID, model.SmartShelf{Name: "GoneSmart", ShelfSlot: -1})).must(f)
	check(f, rs.DeleteSmartShelf(ru.ID, rsh.ID))
	capture(rs.PutSmartShelf(ru.ID, model.SmartShelf{Name: "KeptSmart", ShelfSlot: 2})).must(f)
	rj := capture(rs.PutImportJob(ru.ID, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 1, CreatedAt: 1})).must(f)
	check(f, rs.PutImportRow(ru.ID, model.ImportRow{JobID: rj.ID, RowIndex: 0, UserID: ru.ID, Status: model.ImportRowPending, RawTitle: "Odyssey", RawJSON: `{"a":1}`}))
	check(f, rs.Compact())
	rs.genMu.Lock()
	rDesc := rs.currentGens[ru.ID]
	rs.genMu.Unlock()
	check(f, rs.Close())
	realUserData := capture(os.ReadFile(userGenPath(realDir, rDesc.userID, rDesc.gen))).must(f)

	// Valid multi-entity seeds.
	f.Add(valid, false)
	f.Add(valid, true)
	f.Add(emptyData, false)
	f.Add(seqOnlyData, false)
	f.Add(largeData, false)
	f.Add(realUserData, false)

	// Boundary & hostile header/framing seeds.
	f.Add([]byte{}, false)
	f.Add(valid[:userFileHeader-1], false)
	f.Add(valid[:len(valid)-1], false)
	f.Add(append(slices.Clone(valid), 0x42), false)

	badMagic := slices.Clone(valid)
	copy(badMagic[0:4], "BAD!")
	f.Add(repairUserFileCRC(badMagic), true)

	badVer := slices.Clone(valid)
	byteOrder.PutUint16(badVer[4:6], 2)
	f.Add(repairUserFileCRC(badVer), true)

	badFlags := slices.Clone(valid)
	byteOrder.PutUint16(badFlags[6:8], 1)
	f.Add(repairUserFileCRC(badFlags), true)

	badReserved := slices.Clone(valid)
	badReserved[52] = 1
	badReserved[63] = 0x80
	f.Add(repairUserFileCRC(badReserved), true)

	for _, off := range []int{28, 32, 36, 40} {
		forged := slices.Clone(valid)
		byteOrder.PutUint32(forged[off:off+4], math.MaxUint32)
		f.Add(repairUserFileCRC(forged), true)
	}

	badActive := slices.Clone(valid)
	byteOrder.PutUint32(badActive[48:52], 99)
	f.Add(repairUserFileCRC(badActive), true)

	// Semantic & TLV hostility seeds.
	rawPZU := func(books, reads, logs, jobs, smartNext, active uint32, recs []struct {
		op      byte
		payload []byte
	}) []byte {
		var buf bytes.Buffer
		var hdr [userFileHeader]byte
		copy(hdr[0:4], userFileMagic)
		byteOrder.PutUint16(hdr[4:6], userFileVersion)
		byteOrder.PutUint32(hdr[8:12], 1)
		byteOrder.PutUint64(hdr[12:20], 1)
		byteOrder.PutUint64(hdr[20:28], 10)
		byteOrder.PutUint32(hdr[28:32], books)
		byteOrder.PutUint32(hdr[32:36], reads)
		byteOrder.PutUint32(hdr[36:40], logs)
		byteOrder.PutUint32(hdr[40:44], jobs)
		byteOrder.PutUint32(hdr[44:48], smartNext)
		byteOrder.PutUint32(hdr[48:52], active)
		buf.Write(hdr[:])
		for _, r := range recs {
			var rh [recHeader]byte
			rh[0] = r.op
			byteOrder.PutUint32(rh[1:], uint32(len(r.payload)))
			buf.Write(rh[:])
			buf.Write(r.payload)
		}
		var tr [crcSize]byte
		byteOrder.PutUint32(tr[:], crc32.ChecksumIEEE(buf.Bytes()))
		buf.Write(tr[:])
		return buf.Bytes()
	}
	type rawRec = struct {
		op      byte
		payload []byte
	}
	mustEnc := func(v any) []byte { return capture(encode(nil, v)).must(f) }
	b1 := model.UserBook{ID: 1, UserID: 1, WorkID: 10, Status: model.StatusReading}
	b2 := model.UserBook{ID: 2, UserID: 1, WorkID: 20, Status: model.StatusReading}
	r1 := model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 10, Outcome: model.OutcomeFinished}
	l1 := model.ProgressLog{ID: 1, ReadThroughID: 1, Unit: model.UnitPages, Value: 10}

	// Duplicate TLV tag, unknown TLV tag, truncated varint.
	dupBook := append(mustEnc(&b1), 1, 1, 1)
	f.Add(rawPZU(1, 0, 0, 0, 0, 0, []rawRec{{opBook, dupBook}}), true)
	unkBook := append(mustEnc(&b1), 200, 1, 0x7f)
	f.Add(rawPZU(1, 0, 0, 0, 0, 0, []rawRec{{opBook, unkBook}}), true)
	f.Add(rawPZU(1, 0, 0, 0, 0, 0, []rawRec{{opBook, []byte{1, 0x80}}}), true)
	// Invalid opcodes (catalog/account/snapshot-only/tombstone).
	for _, badOp := range []byte{opWork, opAuthIdentity, opSmartShelfSeq, opDeleteUserShelf, opDeleteSmartShelf, recGlobalSeq, recUserGen} {
		f.Add(rawPZU(0, 0, 0, 0, 0, 0, []rawRec{{badOp, []byte{1, 1, 1}}}), true)
	}
	// Unsorted IDs & missing parent refs & opLog tag 6.
	f.Add(rawPZU(2, 0, 0, 0, 0, 0, []rawRec{{opBook, mustEnc(&b2)}, {opBook, mustEnc(&b1)}}), true)
	f.Add(rawPZU(0, 1, 0, 0, 0, 0, []rawRec{{opRead, mustEnc(&r1)}}), true)
	f.Add(rawPZU(1, 1, 1, 0, 0, 0, []rawRec{
		{opBook, mustEnc(&b1)}, {opRead, mustEnc(&r1)},
		{opLog, mustEnc(&logRecord{ProgressLog: l1, user: 1})},
	}), true)
	f.Add(rawPZU(0, 0, 0, 0, 0, 0, []rawRec{{opUserBookText, mustEnc(&bookTextRecord{user: 1, UserBookText: model.UserBookText{UserBookID: 99, ReviewText: "orphan"}})}}), true)
	f.Add(rawPZU(0, 0, 0, 0, 0, 0, []rawRec{{opReadThroughReason, mustEnc(&dnfReasonRecord{user: 1, id: 99, text: "orphan"})}}), true)
	f.Add(rawPZU(0, 0, 0, 0, 0, 0, []rawRec{{opProgressNote, mustEnc(&progressNoteRecord{user: 1, id: 99, note: model.ProgressNote{Text: "orphan"}})}}), true)

	f.Fuzz(func(t *testing.T, data []byte, repairCRC bool) {
		var expUser uint32 = 1
		var expGen uint64 = 1
		if len(data) >= 20 {
			if u := byteOrder.Uint32(data[8:12]); u != 0 {
				expUser = u
			}
			if g := byteOrder.Uint64(data[12:20]); g != 0 {
				expGen = g
			}
		}
		if repairCRC && len(data) >= userFileMinSize {
			data = repairUserFileCRC(data)
		}
		validCRC := false
		if end := len(data) - crcSize; end >= userFileHeader {
			validCRC = byteOrder.Uint32(data[end:]) == crc32.ChecksumIEEE(data[:end])
		}
		lib, desc, err := decodeUserGenReader(bytes.NewReader(data), int64(len(data)), expUser, expGen, nil, false, 0, 0, 0, 0, nil)
		if !validCRC || err != nil {
			expect(t, err, ErrCorrupt)
			return
		}
		assertDecodedUserLibConsistent(t, lib, desc, expUser, expGen, uint64(len(data)))

		// Descriptor mismatch checks must reject any tampered identity/size/CRC/count.
		for _, bad := range []userGenDesc{
			func() userGenDesc { d := desc; d.byteLen++; return d }(),
			func() userGenDesc { d := desc; d.crc32 ^= 1; return d }(),
			func() userGenDesc { d := desc; d.includedLSN++; return d }(),
			func() userGenDesc { d := desc; d.activeImportCount++; return d }(),
		} {
			if _, _, derr := decodeUserGenReader(bytes.NewReader(data), int64(len(data)), expUser, expGen, &bad, false, 0, 0, 0, 0, nil); !errors.Is(derr, ErrCorrupt) {
				t.Fatalf("expected ErrCorrupt for mismatched descriptor %+v, got %v", bad, derr)
			}
		}

		// Any accepted library must re-encode cleanly and round-trip identically.
		var out bytes.Buffer
		reDesc, err := encodeUserGenStream(&out, expUser, expGen, desc.includedLSN, lib)
		if err != nil {
			t.Fatalf("re-encoding decoded fuzzed library failed: %v", err)
		}
		if reDesc.bookCount != desc.bookCount || reDesc.readCount != desc.readCount ||
			reDesc.logCount != desc.logCount || reDesc.jobCount != desc.jobCount ||
			reDesc.activeImportCount != desc.activeImportCount {
			t.Fatalf("re-encoded descriptor counts mismatch: got %+v, want %+v", reDesc, desc)
		}
		reBytes := out.Bytes()
		lib2, _, err := decodeUserGenReader(bytes.NewReader(reBytes), int64(len(reBytes)), expUser, expGen, &reDesc, false, 0, 0, 0, 0, nil)
		if err != nil {
			t.Fatalf("re-decoding re-encoded library failed: %v", err)
		}
		assertUserLibsEqual(t, lib2, lib)
	})
}

func BenchmarkUserGenWriteRead(b *testing.B) {
	lib := buildLargeUserLibrary(7, 100)
	dir := b.TempDir()
	path := userGenPath(dir, 7, 1)
	if err := writeUserGenFile(dir, 7, 1, 1000, lib, true); err != nil {
		b.Fatal(err)
	}
	var sink bytes.Buffer
	sink.Grow(64 << 10)

	b.Run("encode_stream", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sink.Reset()
			if _, err := encodeUserGenStream(&sink, 7, 1, 1000, lib); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("write_file_nosync", func(b *testing.B) {
		b.ReportAllocs()
		for i := range b.N {
			if err := writeUserGenFile(dir, 7, uint64(i+2), 1000, lib, true); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("read_file", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, _, err := readUserGenFile(path, 7, 1, 0, 0, 0, 0, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestLifecycleDrainRace(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Dune"})).must(t)

	var active atomic.Int64
	var maxAfterClose atomic.Bool
	var closed atomic.Bool
	var wg sync.WaitGroup

	// Writers, readers, compactors, and raw enterOp/leaveOp callers racing with Close().
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if !s.enterOp() {
					return
				}
				active.Add(1)
				if closed.Load() {
					maxAfterClose.Store(true)
				}
				active.Add(-1)
				s.leaveOp()
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				err := s.ViewLibrary(u.ID, func(v LibraryView) error {
					_, _ = v.GetBook(w.ID)
					return nil
				})
				if errors.Is(err, os.ErrClosed) {
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				_, err := s.PutWork(model.Work{Title: "Book"})
				if errors.Is(err, os.ErrClosed) {
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if err := s.Compact(); errors.Is(err, os.ErrClosed) {
				return
			}
		}
	}()

	// Concurrent Close() calls must all wait for draining and never panic.
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			check(t, s.Close())
		}()
	}
	closeWG.Wait()
	closed.Store(true)
	equal(t, active.Load(), int64(0))
	equal(t, s.enterOp(), false)
	wg.Wait()
	equal(t, maxAfterClose.Load(), false)
	expect(t, s.Compact(), os.ErrClosed)
	expect(t, s.Backup(filepath.Join(t.TempDir(), "b")), os.ErrClosed)
	expect(t, s.ViewLibrary(u.ID, func(LibraryView) error { return nil }), os.ErrClosed)
}

func TestGenRetentionAndGCRace(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	lib := &userLibrary{
		books: make([]model.UserBook, 1),
		reads: make([]model.ReadThrough, 1),
		logs:  make([]model.ProgressLog, 1),
	}

	// Seed retained current/prev/active/pinned generations and unreferenced garbage.
	gCurr := capture(s.nextUserGen()).must(t)
	dCurr, err := writeUserGenFileDesc(dir, 1, gCurr, 1, lib, true)
	check(t, err)
	gPrev := capture(s.nextUserGen()).must(t)
	dPrev, err := writeUserGenFileDesc(dir, 1, gPrev, 0, lib, true)
	check(t, err)
	gAct := capture(s.nextUserGen()).must(t)
	dAct, err := writeUserGenFileDesc(dir, 1, gAct, 2, lib, true)
	check(t, err)
	gPin := capture(s.nextUserGen()).must(t)
	check(t, writeUserGenFile(dir, 1, gPin, 3, lib, true))
	s.pinGen(1, gPin)

	s.genMu.Lock()
	s.currentGens = map[uint32]userGenDesc{1: dCurr}
	s.prevGens = map[uint32]userGenDesc{1: dPrev}
	s.activeGens = map[uint32]userGenDesc{1: dAct}
	s.genMu.Unlock()

	gGarbage := capture(s.nextUserGen()).must(t)
	check(t, writeUserGenFile(dir, 1, gGarbage, 0, lib, true))

	// Wrong-shard, malformed, and symlink files must not be deleted or followed.
	wrongShardDir := userShardDir(dir, 2)
	check(t, os.MkdirAll(wrongShardDir, 0700))
	wrongShardPath := filepath.Join(wrongShardDir, fmt.Sprintf("1.%016x.bin", 999))
	check(t, os.WriteFile(wrongShardPath, []byte("keep"), 0600))
	badNamePath := filepath.Join(userShardDir(dir, 1), "not-a-gen.bin")
	check(t, os.WriteFile(badNamePath, []byte("keep"), 0600))
	symlinkPath := filepath.Join(userShardDir(dir, 1), fmt.Sprintf("1.%016x.bin", 888))
	check(t, os.Symlink(wrongShardPath, symlinkPath))

	deleted, err := s.gcUserGenerations()
	check(t, err)
	equal(t, deleted, 1)

	for _, g := range []uint64{gCurr, gPrev, gAct, gPin} {
		if _, err := os.Stat(userGenPath(dir, 1, g)); err != nil {
			t.Fatalf("retained gen %d was deleted: %v", g, err)
		}
	}
	if _, err := os.Stat(userGenPath(dir, 1, gGarbage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("garbage gen %d should have been deleted, err=%v", gGarbage, err)
	}
	for _, untouched := range []string{wrongShardPath, badNamePath, symlinkPath} {
		if _, err := os.Lstat(untouched); err != nil {
			t.Fatalf("non-candidate path %q should not be deleted: %v", untouched, err)
		}
	}

	// Concurrent pin->write->publish->unpin racing with continuous gcUserGenerations().
	var stop atomic.Bool
	var wg sync.WaitGroup
	var gcDeleted atomic.Int64
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				n, err := s.gcUserGenerations()
				if err != nil {
					t.Errorf("gcUserGenerations: %v", err)
					return
				}
				gcDeleted.Add(int64(n))
			}
		}()
	}

	var publishWG sync.WaitGroup
	for u := uint32(2); u <= 17; u++ {
		publishWG.Add(1)
		go func(userID uint32) {
			defer publishWG.Done()
			for i := range 20 {
				gen, err := s.nextUserGen()
				if err != nil {
					t.Errorf("nextUserGen: %v", err)
					return
				}
				s.pinGen(userID, gen)
				desc, err := writeUserGenFileDesc(dir, userID, gen, uint64(i+1), lib, true)
				if err != nil {
					s.unpinGen(userID, gen)
					t.Errorf("writeUserGenFileDesc: %v", err)
					return
				}
				// Verify file survives GC while pinned.
				if _, err := os.Stat(userGenPath(dir, userID, gen)); err != nil {
					s.unpinGen(userID, gen)
					t.Errorf("pinned gen (%d,%d) deleted during GC: %v", userID, gen, err)
					return
				}
				s.publishActiveGen(desc, true)
				// Verify newly published active gen survives GC.
				if _, err := os.Stat(userGenPath(dir, userID, gen)); err != nil {
					t.Errorf("active gen (%d,%d) deleted during GC: %v", userID, gen, err)
					return
				}
			}
		}(u)
	}
	publishWG.Wait()
	stop.Store(true)
	wg.Wait()

	// Final check: every user's active gen still exists and decodes cleanly.
	for u := uint32(2); u <= 17; u++ {
		s.genMu.Lock()
		desc := s.activeGens[u]
		s.genMu.Unlock()
		if _, err := readUserGenFileDesc(userGenPath(dir, u, desc.gen), desc, 0, 0, 0, 0, nil); err != nil {
			t.Fatalf("active gen (%d,%d) missing or corrupt after GC race: %v", u, desc.gen, err)
		}
	}
}

func TestNextUserGenOverflow(t *testing.T) {
	s := newStore("")
	s.lastGen.Store(math.MaxUint64 - 1)
	g, err := s.nextUserGen()
	check(t, err)
	equal(t, g, uint64(math.MaxUint64))
	_, err = s.nextUserGen()
	expect(t, err, ErrInvalid)
	equal(t, s.lastGen.Load(), uint64(math.MaxUint64))
}
