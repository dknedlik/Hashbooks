package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func fuzzV2RepairSnapshotCRC(data []byte) []byte {
	out := slices.Clone(data)
	if len(out) >= snapHeader+crcSize {
		end := len(out) - crcSize
		byteOrder.PutUint32(out[end:], crc32.ChecksumIEEE(out[:end]))
	}
	return out
}

func fuzzV2SnapshotDirState(t testing.TB, dir string) map[string]string {
	t.Helper()
	state := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			state[rel] = "symlink:" + target
			return nil
		}
		if info.IsDir() {
			state[rel] = "dir"
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		state[rel] = "file:" + strconv.FormatInt(info.Size(), 10) + ":" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot dir state %q: %v", dir, err)
	}
	return state
}

func fuzzV2AssertDirStateEqual(t testing.TB, what string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s mutated dir entry count: got %d (%v), want %d (%v)", what, len(got), got, len(want), want)
	}
	for k, wv := range want {
		if gv, ok := got[k]; !ok || gv != wv {
			t.Fatalf("%s mutated entry %q: got %q (ok=%v), want %q", what, k, gv, ok, wv)
		}
	}
}

func fuzzV2CopyTree(t testing.TB, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0700)
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	})
	if err != nil {
		t.Fatalf("copy tree %q -> %q: %v", src, dst, err)
	}
}

func fuzzV2WriteTOTPKey(t testing.TB, dir string) {
	t.Helper()
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	check(t, os.WriteFile(filepath.Join(dir, "totp.key"), key[:], 0600))
}

type fuzzV2Baseline struct {
	dir  string
	snap []byte
	prev []byte
}

// fuzzV2PopulateStore seeds a multi-user v2 store with catalog works (incl. BC),
// workMeta, classifications, editions, accounts/identities/sessions/tokens/TOTP,
// active imports, deleted manual/smart shelves, and a sequence-only user.
func fuzzV2PopulateStore(t testing.TB, dir string, withPrevAndWAL bool) fuzzV2Baseline {
	t.Helper()
	fuzzV2WriteTOTPKey(t, dir)
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	now := time.Now().Unix()

	w1 := capture(s.PutWork(model.Work{
		Key: "/works/OL1", Title: "The Iliad", Authors: []string{"Homer"},
		Year: -750, ReadingProfile: model.DemandDemanding | model.PaceUnhurried,
		ToneMask: model.ToneAtmospheric, GenreThemes: model.GenreFiction | model.GenreWar, MedianPages: 560,
	})).must(t)
	w2 := capture(s.PutWork(model.Work{
		Key: "/works/OL2", Title: "Dune 三体", Authors: []string{"Frank Herbert", "Émile"},
		Year: 1965, ReadingProfile: model.PacePropulsive,
		ToneMask: model.ToneTense, GenreThemes: model.GenreSciFi, MedianPages: 412,
	})).must(t)
	check(t, s.PutWorkMeta(model.WorkMeta{
		WorkID: w1.ID, Subtitle: "Trojan War", Description: "Ancient epic",
		SeriesName: "Epic Cycle", SeriesPosition: "1", Subjects: []string{"war", "myth"},
		Classification: model.Classification{
			ReadingProfile: model.DemandDemanding | model.PaceUnhurried, ToneMask: model.ToneAtmospheric,
			GenreThemes: model.GenreFiction | model.GenreWar, Themes: []string{"honor"}, ContentWarnings: []string{"battle"},
			Source: model.ClassificationCurated,
		},
	}))
	check(t, s.PutClassification(w1.ID, model.Classification{
		ReadingProfile: model.DemandDemanding | model.PaceUnhurried, ToneMask: model.ToneAtmospheric,
		GenreThemes: model.GenreFiction | model.GenreWar, Themes: []string{"honor"}, Source: model.ClassificationCurated,
	}))
	e1 := capture(s.PutEdition(model.Edition{
		WorkID: w1.ID, Title: "Iliad Hardcover", ISBN13: "9780140445923", ISBN10: "0140445927",
		ASIN: "B00ILIAD", OpenLibraryKey: "/books/OL1M", GoodreadsID: "1001",
		Format: model.FormatHardcover, PageCount: 683, PublishYear: 1990, Language: "en",
	})).must(t)
	e2 := capture(s.PutEdition(model.Edition{
		WorkID: w2.ID, Title: "Dune Audio", ISBN13: "9780441172719",
		Format: model.FormatAudiobook, AudioSeconds: 75600, PublishYear: 1965, Language: "en",
	})).must(t)

	// User 1: Alice with TOTP, identity, session, token, shelves (incl. deleted), smart shelves, active import.
	alice := capture(s.CreateUser(model.User{
		Key: "alice-key", Handle: "alice", DisplayName: "Alice",
		Email: "alice@example.test", EmailVerified: true,
		PasswordHash: []byte{1, 2, 3, 4}, TOTPSecretEnc: []byte{9, 8, 7, 6},
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 24, Pages: 8000}}, CreatedAt: now - 100,
	})).must(t)
	check(t, s.PutAuthIdentity(model.AuthIdentity{
		Provider: "oidc", SubjectID: "sub-alice", UserID: alice.ID,
		ProviderEmail: alice.Email, CreatedAt: now - 90, LastLoginAt: now - 10,
	}))
	check(t, s.PutSession(model.Session{
		TokenHash: [32]byte{10}, CSRFSecret: [32]byte{11}, UserID: alice.ID,
		CreatedAt: now - 60, ExpiresAt: now + 86400*365, LastSeenAt: now,
	}))
	capture(s.PutAccessToken(model.AccessToken{
		TokenHash: [32]byte{20}, UserID: alice.ID, Label: "cli",
		Scopes: model.ScopeRead | model.ScopeWrite, CreatedAt: now - 50, LastUsedAt: now,
	})).must(t)
	ab1 := capture(s.PutUserBook(alice.ID, model.UserBook{
		WorkID: w1.ID, EditionID: e1.ID, Status: model.StatusReading, Rating: 18,
		Shelves: (1 << 0) | (1 << 63), OwnedFormats: model.OwnHardcover,
		ToneOverridden: true, ToneOverride: model.ToneAtmospheric, ReviewHasSpoilers: true,
		AddedAt: -5, UpdatedAt: now,
	})).must(t)
	ar1 := capture(s.PutReadThrough(alice.ID, model.ReadThrough{
		UserBookID: ab1.ID, WorkID: w1.ID, EditionID: e1.ID,
		Outcome: model.OutcomeDNF, StartedDate: 20250101, EndedDate: 20250105, DNFPercent: 30, DNFPages: 120,
	})).must(t)
	al1 := capture(s.AppendProgress(alice.ID, model.ProgressLog{
		ReadThroughID: ar1.ID, LoggedAt: now - 30, Unit: model.UnitPages, Value: 120,
	})).must(t)
	check(t, s.PutUserBookText(alice.ID, model.UserBookText{
		UserBookID: ab1.ID, ReviewText: "Timeless", PrivateNotes: "Book IX", ContentWarningNote: "violence",
	}))
	check(t, s.PutReadThroughReason(alice.ID, ar1.ID, "paused for exams"))
	check(t, s.PutProgressNote(alice.ID, al1.ID, "great translation"))
	check(t, s.PutUserShelf(alice.ID, model.UserShelf{Slot: 0, Name: "Favorites"}))
	check(t, s.PutUserShelf(alice.ID, model.UserShelf{Slot: 1, Name: "Temp"}))
	check(t, s.DeleteUserShelf(alice.ID, 1))
	check(t, s.PutUserShelf(alice.ID, model.UserShelf{Slot: 63, Name: "Queue"}))
	sSh1 := capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Delete Me", ShelfSlot: -1})).must(t)
	check(t, s.DeleteSmartShelf(alice.ID, sSh1.ID))
	capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Epic Reads", ShelfSlot: 0, ProfileInclude: model.ProfileFilterPaceUnhurried})).must(t)
	aj1 := capture(s.PutImportJob(alice.ID, model.ImportJob{
		Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 2, CreatedAt: now - 40,
	})).must(t)
	check(t, s.PutImportRow(alice.ID, model.ImportRow{
		JobID: aj1.ID, RowIndex: 0, UserID: alice.ID, Status: model.ImportRowMatched,
		RawTitle: "The Iliad", RawJSON: `{"title":"The Iliad"}`, ResolvedWorkID: w1.ID, ResolvedEditionID: e1.ID,
	}))

	// User 2: Bob is a sequence-only user (smartShelfNext > 0, zero shelves/books/reads/logs/jobs).
	bob := capture(s.CreateUser(model.User{
		Key: "bob-key", Handle: "bob", DisplayName: "Bob", CreatedAt: now - 80,
	})).must(t)
	bSh := capture(s.PutSmartShelf(bob.ID, model.SmartShelf{Name: "Ephemeral", ShelfSlot: -1})).must(t)
	check(t, s.DeleteSmartShelf(bob.ID, bSh.ID))

	// User 3: Carol has books, finished read, and a running import job.
	carol := capture(s.CreateUser(model.User{
		Key: "carol-key", Handle: "carol", DisplayName: "Carol", CreatedAt: now - 70,
	})).must(t)
	cb1 := capture(s.PutUserBook(carol.ID, model.UserBook{
		WorkID: w2.ID, EditionID: e2.ID, Status: model.StatusFinished, Rating: 20, AddedAt: now - 20, UpdatedAt: now - 10,
	})).must(t)
	cr1 := capture(s.PutReadThrough(carol.ID, model.ReadThrough{
		UserBookID: cb1.ID, WorkID: w2.ID, EditionID: e2.ID,
		Outcome: model.OutcomeFinished, StartedDate: 20250201, EndedDate: 20250214,
	})).must(t)
	capture(s.AppendProgress(carol.ID, model.ProgressLog{
		ReadThroughID: cr1.ID, LoggedAt: now - 15, Unit: model.UnitAudioSeconds, Value: 75600,
	})).must(t)
	capture(s.PutImportJob(carol.ID, model.ImportJob{
		Source: model.ImportStoryGraphCSV, Status: model.ImportRunning, TotalRows: 1, CreatedAt: now - 12,
	})).must(t)

	check(t, s.Compact())

	if withPrevAndWAL {
		// Trigger a second Compact() so snapshot.prev.bin exists with valid v2 prevGens.
		w3 := capture(s.PutWork(model.Work{Key: "/works/OL3", Title: "Odyssey", Authors: []string{"Homer"}, Year: -720})).must(t)
		capture(s.PutUserBook(carol.ID, model.UserBook{WorkID: w3.ID, Status: model.StatusTBR, AddedAt: now - 5, UpdatedAt: now - 5})).must(t)
		check(t, s.Compact())

		// Append post-compact WAL frames so salvage exercises snapshot+WAL replay.
		w4 := capture(s.PutWork(model.Work{Key: "/works/OL4", Title: "Aeneid", Authors: []string{"Virgil"}, Year: -19})).must(t)
		capture(s.PutUserBook(alice.ID, model.UserBook{WorkID: w4.ID, Status: model.StatusReading, AddedAt: now, UpdatedAt: now})).must(t)
		capture(s.AppendProgress(carol.ID, model.ProgressLog{
			ReadThroughID: cr1.ID, LoggedAt: now, Unit: model.UnitPercent, Value: 100,
		})).must(t)
	}

	check(t, s.Close())
	snap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	var prev []byte
	if b, err := os.ReadFile(filepath.Join(dir, "snapshot.prev.bin")); err == nil {
		prev = b
	}
	return fuzzV2Baseline{dir: dir, snap: snap, prev: prev}
}

// fuzzV2ListUserFiles returns sorted relative paths of canonical PZU1 files under dir/users/.
func fuzzV2ListUserFiles(t testing.TB, dir string) []string {
	t.Helper()
	var out []string
	usersDir := filepath.Join(dir, "users")
	_ = filepath.WalkDir(usersDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".bin") {
			if rel, rerr := filepath.Rel(dir, path); rerr == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// fuzzV2BuildSyntheticSnap builds a PZS1 v2 byte stream from raw (op, payload) records.
func fuzzV2BuildSyntheticSnap(lsn uint64, version uint32, recs []struct {
	op      byte
	payload []byte
}) []byte {
	var buf []byte
	var hdr [snapHeader]byte
	copy(hdr[0:4], snapMagic)
	byteOrder.PutUint32(hdr[4:8], version)
	byteOrder.PutUint64(hdr[8:16], lsn)
	buf = append(buf, hdr[:]...)
	for _, r := range recs {
		var rh [recHeader]byte
		rh[0] = r.op
		byteOrder.PutUint32(rh[1:5], uint32(len(r.payload)))
		buf = append(buf, rh[:]...)
		buf = append(buf, r.payload...)
	}
	crc := crc32.ChecksumIEEE(buf)
	buf = byteOrder.AppendUint32(buf, crc)
	return buf
}

func FuzzSnapshotV2Manifest(f *testing.F) {
	base := fuzzV2PopulateStore(f, f.TempDir(), false)
	// Remove runtime LOCK/wal.log/search.idx so snapshot-only baseline is pure.
	snapOnlyDir := f.TempDir()
	check(f, os.WriteFile(filepath.Join(snapOnlyDir, "snapshot.bin"), base.snap, 0600))
	if b, err := os.ReadFile(filepath.Join(base.dir, "totp.key")); err == nil {
		check(f, os.WriteFile(filepath.Join(snapOnlyDir, "totp.key"), b, 0600))
	}
	fuzzV2CopyTree(f, filepath.Join(base.dir, "users"), filepath.Join(snapOnlyDir, "users"))
	userFiles := fuzzV2ListUserFiles(f, snapOnlyDir)

	type rec = struct {
		op      byte
		payload []byte
	}
	mustEnc := func(v any) []byte { return capture(encode(nil, v)).must(f) }

	// Valid baseline seeds across userModes.
	f.Add(base.snap, false, uint8(0))
	f.Add(base.snap, false, uint8(1))
	f.Add(base.snap, false, uint8(2))
	f.Add(base.snap, false, uint8(3))

	// Boundary & framing seeds.
	f.Add([]byte{}, false, uint8(0))
	f.Add(base.snap[:snapHeader-1], false, uint8(0))
	f.Add(base.snap[:len(base.snap)-1], false, uint8(0))
	f.Add(append(slices.Clone(base.snap), 0x42), false, uint8(0))
	badCRC := slices.Clone(base.snap)
	badCRC[len(badCRC)-1] ^= 1
	f.Add(badCRC, false, uint8(0))
	badMagic := slices.Clone(base.snap)
	badMagic[0] = 'X'
	f.Add(fuzzV2RepairSnapshotCRC(badMagic), true, uint8(0))
	badVer := slices.Clone(base.snap)
	byteOrder.PutUint32(badVer[4:8], 99)
	f.Add(fuzzV2RepairSnapshotCRC(badVer), true, uint8(0))
	v1Hdr := slices.Clone(base.snap)
	byteOrder.PutUint32(v1Hdr[4:8], snapVersionV1)
	f.Add(fuzzV2RepairSnapshotCRC(v1Hdr), true, uint8(0))

	// Forged huge counts in recCounts (must fail fast without OOM).
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{math.MaxUint32, 0, 0, 0, 0, 0})},
	}), true, uint8(0))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, math.MaxUint32, math.MaxUint32, 0, 0, 0})},
	}), true, uint8(0))

	// recGlobalSeq & recUserGen structural/semantic violations.
	zeroCounts := mustEnc(&counts{})
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, zeroCounts},
		// Missing recGlobalSeq.
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, zeroCounts},
		{recGlobalSeq, mustEnc(&globalSeqRecord{maxBookID: 1, lastGen: 1})}, // mismatch with counts
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, zeroCounts},
		{recGlobalSeq, mustEnc(&globalSeqRecord{})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{})}, // duplicate recGlobalSeq
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 1, 0, 0, 0})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{lastGen: 5})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{recUserGen, mustEnc(&userGenDesc{userID: 1, gen: 6, includedLSN: 10, byteLen: 68})}, // gen > lastGen
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 1, 0, 0, 0})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{lastGen: 5})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{recUserGen, mustEnc(&userGenDesc{userID: 1, gen: 1, includedLSN: 11, byteLen: 68})}, // includedLSN > snapLSN
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 1, 0, 0, 0})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{lastGen: 5})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{recUserGen, mustEnc(&userGenDesc{userID: 1, gen: 1, includedLSN: 10, byteLen: 68, bookCount: math.MaxUint32})},
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 1, 0, 0, 1})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{maxLogID: 1, lastGen: 5})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{recUserGen, mustEnc(&userGenDesc{userID: 1, gen: 1, includedLSN: 10, byteLen: 100, jobCount: 0, activeImportCount: 1})},
	}), true, uint8(1))
	// Out-of-order recUserGen entries.
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 2, 0, 0, 0})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{lastGen: 5})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{opUser, mustEnc(&model.User{ID: 2, Key: "u2", Handle: "u2"})},
		{recUserGen, mustEnc(&userGenDesc{userID: 2, gen: 2, includedLSN: 10, byteLen: 68})},
		{recUserGen, mustEnc(&userGenDesc{userID: 1, gen: 1, includedLSN: 10, byteLen: 68})},
	}), true, uint8(1))
	// Disallowed inline opcodes in v2 snapshot.
	for _, badOp := range []byte{opBook, opRead, opLog, opSmartShelfSeq, opUpdateUser, opSessionDelete} {
		f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
			{recCounts, zeroCounts},
			{recGlobalSeq, mustEnc(&globalSeqRecord{})},
			{badOp, []byte{1, 1, 1}},
		}), true, uint8(1))
	}
	// Duplicate TLV tag inside recGlobalSeq & truncated varint inside recUserGen.
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, zeroCounts},
		{recGlobalSeq, []byte{1, 1, 0, 1, 1, 0}},
	}), true, uint8(1))
	f.Add(fuzzV2BuildSyntheticSnap(10, snapVersionV2, []rec{
		{recCounts, mustEnc(&counts{0, 0, 1, 0, 0, 0})},
		{recGlobalSeq, mustEnc(&globalSeqRecord{lastGen: 1})},
		{opUser, mustEnc(&model.User{ID: 1, Key: "u1", Handle: "u1"})},
		{recUserGen, []byte{1, 0x80}},
	}), true, uint8(1))

	f.Fuzz(func(t *testing.T, data []byte, repairCRC bool, userMode uint8) {
		if repairCRC && len(data) >= snapHeader+crcSize {
			data = fuzzV2RepairSnapshotCRC(data)
		}
		dir := t.TempDir()
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), data, 0600))
		if b, err := os.ReadFile(filepath.Join(snapOnlyDir, "totp.key")); err == nil {
			check(t, os.WriteFile(filepath.Join(dir, "totp.key"), b, 0600))
		}
		switch userMode % 4 {
		case 0:
			fuzzV2CopyTree(t, filepath.Join(snapOnlyDir, "users"), filepath.Join(dir, "users"))
		case 1:
			// Omit users/ completely.
		case 2:
			fuzzV2CopyTree(t, filepath.Join(snapOnlyDir, "users"), filepath.Join(dir, "users"))
			if len(userFiles) > 0 {
				p := filepath.Join(dir, userFiles[0])
				if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
					b[len(b)/2] ^= 0xff
					check(t, os.WriteFile(p, b, 0600))
				}
			}
		case 3:
			shardDir := userShardDir(dir, 1)
			check(t, os.MkdirAll(shardDir, 0700))
			check(t, os.WriteFile(filepath.Join(shardDir, ".u-1-stray.tmp"), []byte("tmp"), 0600))
		}

		// Verify all read-only inspection/verification paths never mutate dir.
		before := fuzzV2SnapshotDirState(t, dir)
		_, errStruct := VerifyBackupStructural(dir)
		_, errVerify := VerifyBackup(dir)
		rep, errInspect := InspectDir(dir)
		after := fuzzV2SnapshotDirState(t, dir)
		fuzzV2AssertDirStateEqual(t, "read-only verify/inspect", after, before)

		if errStruct != nil {
			expect(t, errStruct, ErrCorrupt)
		}
		if errVerify != nil {
			expect(t, errVerify, ErrCorrupt)
		}
		if errInspect != nil {
			expect(t, errInspect, ErrCorrupt)
		}
		if errVerify == nil {
			if errStruct != nil {
				t.Fatalf("VerifyBackup succeeded but VerifyBackupStructural failed: %v", errStruct)
			}
			if errInspect != nil || !rep.SnapshotExists || !rep.SnapshotValid ||
				rep.SnapshotMissingUserFiles != 0 || rep.SnapshotCorruptUserFiles != 0 {
				t.Fatalf("VerifyBackup succeeded but InspectDir disagreed: err=%v rep=%+v", errInspect, rep)
			}
		}

		s, errOpen := Open(dir, Options{DisableSync: true})
		if errOpen != nil {
			if errVerify == nil {
				t.Fatalf("VerifyBackup succeeded but Open failed: %v", errOpen)
			}
			expect(t, errOpen, ErrCorrupt)
			return
		}
		errInv := s.VerifyInvariants()
		check(t, s.Close())
		if errInv != nil {
			if errVerify == nil {
				t.Fatalf("VerifyBackup succeeded but VerifyInvariants failed: %v", errInv)
			}
			expect(t, errInv, ErrCorrupt)
			return
		}
		// Once Open + VerifyInvariants succeeded on a snapshot-only dir, both offline verifiers must pass.
		if _, err := VerifyBackupStructural(dir); err != nil {
			t.Fatalf("Open+VerifyInvariants succeeded but post-Close VerifyBackupStructural failed: %v", err)
		}
		if _, err := VerifyBackup(dir); err != nil {
			t.Fatalf("Open+VerifyInvariants succeeded but post-Close VerifyBackup failed: %v", err)
		}
	})
}

func FuzzUserGenPathAndFilename(f *testing.F) {
	seeds := []struct{ shard, name string }{
		{"1", "1.0000000000000001.bin"},
		{"255", "4294967295.fffffffffffffffe.bin"},
		{"0", "256.ffffffffffffffff.bin"},
		{"1", "257.00000000000000ab.bin"},
		{"1", "01.0000000000000001.bin"},
		{"01", "1.0000000000000001.bin"},
		{"00", "256.0000000000000001.bin"},
		{"1", "1.000000000000000A.bin"},
		{"1", "1.FFFFFFFFFFFFFFFF.bin"},
		{"1", "1.000000000000001.bin"},
		{"1", "1.00000000000000001.bin"},
		{"0", "0.0000000000000001.bin"},
		{"1", "1.0000000000000000.bin"},
		{"0", "4294967296.0000000000000001.bin"},
		{"0", "99999999999999999999.0000000000000001.bin"},
		{"..", "../1.0000000000000001.bin"},
		{"1", "1/1.0000000000000001.bin"},
		{"1", `1\1.0000000000000001.bin`},
		{"1", "1.0000000000000001.bin\x00"},
		{"1", "\x00"},
		{"1", ".u-1-123456.tmp"},
		{"1", "1.0000000000000001.bin.tmp"},
		{"1", "1.0000000000000001.bak"},
		{"1", "1.0000000000000001"},
		{"1", "1.0000000000000001.extra.bin"},
		{"256", "256.0000000000000001.bin"},
		{"-1", "1.0000000000000001.bin"},
		{"abc", "1.0000000000000001.bin"},
		{"", ""},
	}
	for _, s := range seeds {
		f.Add(s.shard, s.name)
	}

	f.Fuzz(func(t *testing.T, shard, name string) {
		isTemp := isUserGenTempFilename(name)

		if sh, ok := parseUserShardName(shard); ok {
			if strconv.FormatUint(uint64(sh), 10) != shard {
				t.Fatalf("non-canonical shard %q accepted as %d", shard, sh)
			}
		}

		if uid, gen, ok := parseUserGenFilename(name); ok {
			if isTemp {
				t.Fatalf("filename %q accepted by both isUserGenTempFilename and parseUserGenFilename", name)
			}
			if uid == 0 || gen == 0 {
				t.Fatalf("parseUserGenFilename(%q) returned zero uid=%d gen=%d", name, uid, gen)
			}
			canon := fmt.Sprintf("%d.%016x.bin", uid, gen)
			if canon != name {
				t.Fatalf("parseUserGenFilename(%q) non-canonical round-trip %q", name, canon)
			}
			bucket := strconv.FormatUint(uint64(uid%256), 10)
			wantPath := filepath.Join("/root", "users", bucket, name)
			if got := userGenPath("/root", uid, gen); got != wantPath {
				t.Fatalf("userGenPath mismatch: got %q, want %q", got, wantPath)
			}
			if gotUID, gotGen, ok := parseUserGenRelPath(bucket, name); !ok || gotUID != uid || gotGen != gen {
				t.Fatalf("parseUserGenRelPath(%q, %q) failed: (%d,%d,%v)", bucket, name, gotUID, gotGen, ok)
			}
			wrongBucket := strconv.FormatUint(uint64((uid+1)%256), 10)
			if _, _, ok := parseUserGenRelPath(wrongBucket, name); ok {
				t.Fatalf("parseUserGenRelPath(%q, %q) accepted wrong shard", wrongBucket, name)
			}
		}

		if uid, gen, ok := parseUserGenRelPath(shard, name); ok {
			if uid == 0 || gen == 0 {
				t.Fatalf("parseUserGenRelPath(%q,%q) returned zero uid/gen", shard, name)
			}
			sh, sok := parseUserShardName(shard)
			if !sok || uint8(uid%256) != sh {
				t.Fatalf("parseUserGenRelPath(%q,%q) shard mismatch: uid=%d sh=%d ok=%v", shard, name, uid, sh, sok)
			}
			if fuid, fgen, fok := parseUserGenFilename(name); !fok || fuid != uid || fgen != gen {
				t.Fatalf("parseUserGenRelPath(%q,%q) disagreed with parseUserGenFilename", shard, name)
			}
			rel := filepath.Join("users", shard, name)
			if filepath.Clean(rel) != rel || strings.Contains(rel, "..") {
				t.Fatalf("path traversal accepted: %q", rel)
			}
		}
	})
}

func fuzzV2MutateFile(t testing.TB, path string, action uint8, offsetSeed uint32, inject []byte) {
	t.Helper()
	switch action % 4 {
	case 0: // delete
		_ = os.Remove(path)
	case 1: // truncate
		b, err := os.ReadFile(path)
		if err != nil {
			return
		}
		cut := int(uint64(offsetSeed) % uint64(len(b)+1))
		check(t, os.WriteFile(path, b[:cut], 0600))
	case 2: // flip or splice bytes
		b, err := os.ReadFile(path)
		if err != nil || len(b) == 0 {
			return
		}
		off := int(uint64(offsetSeed) % uint64(len(b)))
		if len(inject) > 0 {
			copy(b[off:], inject)
		} else {
			b[off] ^= 0xff
		}
		check(t, os.WriteFile(path, b, 0600))
	case 3: // replace entirely
		check(t, os.WriteFile(path, inject, 0600))
	}
}

func FuzzSalvageV2CorruptStore(f *testing.F) {
	base := fuzzV2PopulateStore(f, f.TempDir(), true)
	userFiles := fuzzV2ListUserFiles(f, base.dir)

	f.Add(uint16(0), uint8(0), uint32(0), []byte{})
	f.Add(uint16(1<<0), uint8(0), uint32(0), []byte{})
	f.Add(uint16(1<<0), uint8(1), uint32(10), []byte{})
	f.Add(uint16(1<<0|1<<1), uint8(0), uint32(0), []byte{})
	f.Add(uint16(1<<2), uint8(1), uint32(25), []byte{})
	f.Add(uint16(1<<2), uint8(2), uint32(10), []byte{0xff, 0xaa})
	f.Add(uint16(1<<3), uint8(0), uint32(0), []byte{})
	f.Add(uint16(1<<3), uint8(3), uint32(0), []byte("short"))
	f.Add(uint16(1<<4), uint8(0), uint32(0), []byte{})
	f.Add(uint16(1<<4), uint8(2), uint32(20), []byte{0x01})
	f.Add(uint16(1<<8), uint8(3), uint32(0), []byte("tmp"))
	f.Add(uint16(1<<9), uint8(3), uint32(0), []byte("garbage"))
	f.Add(uint16(1<<0|1<<2), uint8(3), uint32(0), []byte("garbage"))

	f.Fuzz(func(t *testing.T, selector uint16, action uint8, offsetSeed uint32, inject []byte) {
		src := t.TempDir()
		fuzzV2CopyTree(t, base.dir, src)

		if selector&(1<<0) != 0 {
			fuzzV2MutateFile(t, filepath.Join(src, "snapshot.bin"), action, offsetSeed, inject)
		}
		if selector&(1<<1) != 0 {
			fuzzV2MutateFile(t, filepath.Join(src, "snapshot.prev.bin"), action>>2, offsetSeed^0x5555, inject)
		}
		if selector&(1<<2) != 0 {
			fuzzV2MutateFile(t, filepath.Join(src, "wal.log"), action+1, offsetSeed^0xaaaa, inject)
		}
		if selector&(1<<3) != 0 {
			fuzzV2MutateFile(t, filepath.Join(src, "totp.key"), action+2, offsetSeed^0x3333, inject)
		}
		for i := range min(4, len(userFiles)) {
			if selector&(1<<(4+i)) != 0 {
				fuzzV2MutateFile(t, filepath.Join(src, userFiles[i]), action+uint8(i), offsetSeed+uint32(i*7), inject)
			}
		}
		if selector&(1<<8) != 0 {
			shardDir := userShardDir(src, 1)
			check(t, os.MkdirAll(shardDir, 0700))
			check(t, os.WriteFile(filepath.Join(shardDir, ".u-1-stray.tmp"), inject, 0600))
			check(t, os.WriteFile(filepath.Join(src, "snapshot.tmp"), inject, 0600))
		}
		if selector&(1<<9) != 0 {
			check(t, os.WriteFile(filepath.Join(src, backupIncompleteMarker), inject, 0600))
			check(t, os.WriteFile(filepath.Join(src, "unknown.dat"), inject, 0600))
		}

		before := fuzzV2SnapshotDirState(t, src)
		dst := filepath.Join(t.TempDir(), "salvaged")
		_, err := SalvageDir(src, dst)
		after := fuzzV2SnapshotDirState(t, src)
		fuzzV2AssertDirStateEqual(t, "SalvageDir(src)", after, before)

		if err != nil {
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("SalvageDir unexpected error: %v", err)
			}
			return
		}

		if _, err := VerifyBackupStructural(dst); err != nil {
			t.Fatalf("SalvageDir succeeded but VerifyBackupStructural(dst) failed: %v", err)
		}
		if _, err := VerifyBackup(dst); err != nil {
			t.Fatalf("SalvageDir succeeded but VerifyBackup(dst) failed: %v", err)
		}
		rep, err := InspectDir(dst)
		if err != nil || !rep.SnapshotExists || !rep.SnapshotValid ||
			rep.SnapshotMissingUserFiles != 0 || rep.SnapshotCorruptUserFiles != 0 ||
			rep.WALCorruptOffset != -1 || rep.IncompleteBackup {
			t.Fatalf("SalvageDir succeeded but InspectDir(dst) failed: err=%v rep=%+v", err, rep)
		}
		s, err := Open(dst, Options{DisableSync: true})
		if err != nil {
			t.Fatalf("SalvageDir succeeded but Open(dst) failed: %v", err)
		}
		if err := s.VerifyInvariants(); err != nil {
			_ = s.Close()
			t.Fatalf("SalvageDir succeeded but VerifyInvariants() failed: %v", err)
		}
		check(t, s.Close())
	})
}
