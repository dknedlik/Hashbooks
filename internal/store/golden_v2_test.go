package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
)

const (
	goldenV2Dir    = "testdata/v2_golden"
	goldenV2Time   = 1767225600
	goldenV2Reason = "Paused the read-through after the change in narrators."
	goldenV2Note   = "Chapter 4. Revisit the annotation on the next read."
)

type goldenV2Fixture struct {
	works           []model.Work
	meta            model.WorkMeta
	editions        []model.Edition
	totpKey         []byte
	users           []model.User
	identity        model.AuthIdentity
	session         model.Session
	tokens          []model.AccessToken
	u1Books         []model.UserBook
	u1Text          model.UserBookText
	u1Reads         []model.ReadThrough
	u1Logs          []model.ProgressLog
	u1Shelves       []model.UserShelf
	u1SmartShelves  []model.SmartShelf
	u1Job           model.ImportJob
	u1Rows          []model.ImportRow
	u2Jobs          []model.ImportJob
	u2Rows          []model.ImportRow
	u3SmartShelfSeq uint32
}

func makeGoldenV2Fixture() goldenV2Fixture {
	totpKey := make([]byte, 32)
	for i := range totpKey {
		totpKey[i] = byte(0x10 + i)
	}
	works := []model.Work{
		{
			ID: 1, Key: "peloponnesian-war", Title: "History of the Peloponnesian War",
			Authors: []string{"Thucydides"}, Year: -431,
			Moods: ^model.MoodMask(0), GenreThemes: ^model.GenreThemeMask(0),
			Pace: model.PaceSlow, Focus: model.FocusBalanced, MedianPages: 624, SeedPopularity: 850,
		},
		{ID: 2, Key: "children-of-the-alley", Title: "أولاد حارتنا", Authors: []string{"نجيب محفوظ"}, Year: 1959},
		{ID: 3, Key: "norwegian-wood", Title: "ノルウェイの森", Authors: []string{"村上春樹"}, Year: 1987},
		{ID: 4, Key: "shogun", Title: "Shōgun", Authors: []string{"James Clavell"}, Year: 1975},
		{ID: 5, Key: "salems-lot", Title: "'Salem's Lot", Authors: []string{"Stephen King"}, Year: 1975},
		{
			ID: 6, Key: "monte-cristo", Title: "Le Comte de Monte-Cristo",
			Authors: []string{"Alexandre Dumas", "Auguste Maquet"}, Year: 1844,
			Moods: model.MoodAdventurous | model.MoodTense, GenreThemes: model.GenreClassics | model.GenreAdventure,
			Pace: model.PaceMedium, Focus: model.FocusPlot, MedianPages: 1276, SeedPopularity: 1234,
		},
	}
	meta := model.WorkMeta{
		WorkID: 6, Subtitle: "A novel in two volumes", SeriesName: "Classics in translation", SeriesPosition: "1a",
		Description: strings.Repeat("Compare the original French chapter headings with both English editions before recording cross-references.\n", 18),
		Subjects:    []string{"Revenge", "France", "Marseille", "traduction"},
		Classification: model.Classification{
			Moods: model.MoodAdventurous | model.MoodTense, GenreThemes: model.GenreClassics | model.GenreAdventure,
			Pace: model.PaceMedium, Focus: model.FocusPlot, Themes: []string{"justice", "identity"},
			ContentWarnings: []string{"imprisonment"}, Source: model.ClassificationCurated,
			TaxonomyVersion: 7, Model: "fixture-catalog", PromptVersion: "v2.0", ClassifiedAt: goldenV2Time,
		},
	}
	editions := []model.Edition{
		{
			ID: 1, WorkID: 6, Title: "The Count of Monte Cristo", Format: model.FormatPaperback,
			ISBN13: "9780140449266", ISBN10: "0140449264", ASIN: "B000000V2X",
			OpenLibraryKey: "OL12345M", GoodreadsID: "7126",
			PageCount: 1312, AudioSeconds: 169000, Publisher: "Fixture Classics",
			PublishYear: 2003, Language: "en-GB",
			CoverSHA256:        [32]byte{0, 1, 2, 0x80, 0xff, 31: 42},
			OpenLibraryCoverID: 75001,
			Contributors:       []model.Contributor{{Name: "Robin Buss", Role: "translator"}, {Name: "Alexandre Dumas", Role: "author"}},
		},
		{
			ID: 2, WorkID: 1, Title: "History of the Peloponnesian War (Ancient Edition)", Format: model.FormatHardcover,
			ISBN13: "9780140440393", ISBN10: "0140440399", ASIN: "B000000BCE",
			OpenLibraryKey: "OL54321M", GoodreadsID: "261243",
			PageCount: 648, AudioSeconds: 98000, Publisher: "Antique Press",
			PublishYear: -10, Language: "grc",
			CoverSHA256:        [32]byte{9, 8, 7, 31: 0xaa},
			OpenLibraryCoverID: 75002,
			Contributors:       []model.Contributor{{Name: "Rex Warner", Role: "translator"}},
		},
	}
	users := []model.User{
		{
			ID: 1, Key: "reader-v2", Handle: "reader", DisplayName: "Léa 読者", Email: "reader@example.invalid",
			EmailVerified: true, PasswordHash: []byte{0x50, 0, 0x80, 0xff}, TOTPSecretEnc: []byte{1, 2, 3, 0, 0xff},
			CreatedAt: goldenV2Time,
			YearlyGoals: []model.YearlyGoal{
				{Year: 2026, Books: 42, Pages: 12000, AudioMinutes: 730},
				{Year: 2027, Books: 50},
			},
		},
		{
			ID: 2, Key: "importer-v2", Handle: "importer", DisplayName: "Import User", Email: "importer@example.invalid",
			EmailVerified: true, CreatedAt: goldenV2Time + 100,
		},
		{
			ID: 3, Key: "seq-only-v2", Handle: "seqonly", DisplayName: "Seq Only", Email: "seq@example.invalid",
			EmailVerified: false, CreatedAt: goldenV2Time + 200,
		},
		{
			ID: 4, Key: "empty-v2", Handle: "empty", DisplayName: "Empty User", Email: "empty@example.invalid",
			EmailVerified: false, CreatedAt: goldenV2Time + 300,
		},
	}
	identity := model.AuthIdentity{
		UserID: 1, Provider: "fixture-oidc", SubjectID: "subject-村",
		ProviderEmail: "oidc@example.invalid", CreatedAt: goldenV2Time, LastLoginAt: goldenV2Time + 9,
	}
	session := model.Session{
		UserID: 1, TokenHash: [32]byte{1, 31: 0xff}, CSRFSecret: [32]byte{2, 31: 0x80},
		CreatedAt: goldenV2Time, ExpiresAt: 4102444800, LastSeenAt: goldenV2Time + 10, // 2100-01-01 UTC
	}
	tokens := []model.AccessToken{
		{ID: 1, UserID: 1, TokenHash: [32]byte{3}, Label: "Desktop", Scopes: model.ScopeRead | model.ScopeWrite, CreatedAt: goldenV2Time, LastUsedAt: goldenV2Time + 30},
		{ID: 2, UserID: 1, TokenHash: [32]byte{4}, Label: "Old tablet", Scopes: model.ScopeRead, CreatedAt: goldenV2Time + 1, RevokedAt: goldenV2Time + 40},
	}
	u1Books := []model.UserBook{
		{
			ID: 1, UserID: 1, WorkID: 6, EditionID: 1, Status: model.StatusPaused, Rating: 15,
			Shelves: (1 << 63) | (1 << 3), OwnedFormats: model.OwnPaperback | model.OwnEbook | model.OwnAudiobook,
			MoodsOverridden: true, MoodOverrides: 0, PaceOverridden: true, PaceOverride: model.PaceSlow,
			FocusOverridden: true, FocusOverride: model.FocusCharacter,
			CharTraits:        model.CharTraits(0).Set(model.TraitFlawed, model.TriComplicated).Set(model.TraitStrongDev, model.TriYes),
			ReviewHasSpoilers: true, AddedAt: goldenV2Time + 3, UpdatedAt: goldenV2Time + 5,
		},
		{
			ID: 2, UserID: 1, WorkID: 3, Status: model.StatusReading, Rating: 19,
			Shelves: 1 << 3, OwnedFormats: model.OwnHardcover,
			MoodsOverridden: true, MoodOverrides: model.MoodAtmospheric | model.MoodReflective,
			AddedAt: goldenV2Time + 6, UpdatedAt: goldenV2Time + 7,
		},
	}
	u1Text := model.UserBookText{
		UserBookID:         1,
		ReviewText:         strings.Repeat("The translator's footnotes distinguish names and references that recur in the original chapters.\n", 11),
		PrivateNotes:       "Compare with the édition française.\nCheck the last chapter.",
		ContentWarningNote: "Includes imprisonment and revenge.",
	}
	u1Reads := []model.ReadThrough{
		{ID: 1, UserBookID: 1, UserID: 1, WorkID: 6, EditionID: 1, Outcome: model.OutcomeFinished, StartedDate: 20260102, EndedDate: 20260212},
		{ID: 2, UserBookID: 1, UserID: 1, WorkID: 6, Outcome: model.OutcomeFinished},
		{ID: 3, UserBookID: 1, UserID: 1, WorkID: 6, EditionID: 1, Outcome: model.OutcomeDNF, StartedDate: 20260308, EndedDate: 20260311, DNFPercent: 25, DNFPages: 328},
		{ID: 4, UserBookID: 2, UserID: 1, WorkID: 3, Outcome: model.OutcomeInProgress, StartedDate: 20260401},
	}
	u1Logs := []model.ProgressLog{
		{ID: 1, ReadThroughID: 3, LoggedAt: goldenV2Time + 71, Unit: model.UnitPages, Value: 128},
		{ID: 2, ReadThroughID: 3, LoggedAt: goldenV2Time + 82, Unit: model.UnitAudioSeconds, Value: 6200},
		{ID: 3, ReadThroughID: 4, LoggedAt: goldenV2Time + 93, Unit: model.UnitPercent, Value: 42},
	}
	u1Shelves := []model.UserShelf{{Slot: 3, Name: "À relire"}, {Slot: 63, Name: "翻訳"}}
	u1SmartShelves := []model.SmartShelf{
		{
			ID: 1, Name: "Long Classics", HasStatus: true, Status: model.StatusPaused, ShelfSlot: 3,
			Format: model.FormatPaperback, YearFinished: 2026,
			Mood: model.MoodAdventurous, Pace: model.PaceMedium, Focus: model.FocusPlot,
			GenreTheme: model.GenreClassics, MinRating: 12, MaxRating: 20, OwnedOnly: true,
			MinPages: 400, MaxPages: 1500, MinPubYear: -500, MaxPubYear: 2000,
			Author: "Dumas", Series: "Classics", Query: "Monte", Sort: "rating_desc",
		},
		{
			ID: 3, Name: "Japanese Reads", HasStatus: false, ShelfSlot: -1,
			MinRating: 16, Query: "ノルウェイ", Sort: "added_desc",
		},
	}
	u1Job := model.ImportJob{
		ID: 1, UserID: 1, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview,
		TotalRows: 2, MatchedRows: 1, NeedsReviewRows: 1, ErrorText: "One match needs review",
		CreatedAt: goldenV2Time + 8, CompletedAt: goldenV2Time + 18,
	}
	u1Rows := []model.ImportRow{
		{
			JobID: 1, UserID: 1, RowIndex: 0, Status: model.ImportRowMatched,
			RawTitle: "The Count of Monte Cristo", RawAuthor: "Alexandre Dumas",
			RawISBN: `="0140449264"`, RawFormat: "Paperback", RawStatus: "read",
			RawJSON: `{"shelf":"À relire","ISBN":"0140449264"}`, ResolvedWorkID: 6, ResolvedEditionID: 1,
		},
		{
			JobID: 1, UserID: 1, RowIndex: 2, Status: model.ImportRowMatched,
			RawTitle: "ノルウェイの森", RawAuthor: "村上春樹", RawFormat: "ebook", RawStatus: "to-read",
			RawJSON: `{"notes":"旧版"}`, ResolvedWorkID: 3,
		},
	}
	u2Jobs := []model.ImportJob{
		{ID: 2, UserID: 2, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 1, CreatedAt: goldenV2Time + 110},
		{ID: 3, UserID: 2, Source: model.ImportStoryGraphCSV, Status: model.ImportRunning, TotalRows: 1, NeedsReviewRows: 1, CreatedAt: goldenV2Time + 120},
	}
	u2Rows := []model.ImportRow{
		{
			JobID: 2, UserID: 2, RowIndex: 0, Status: model.ImportRowPending,
			RawTitle: "Shōgun", RawAuthor: "James Clavell", RawJSON: `{"source":"pending"}`,
		},
		{
			JobID: 3, UserID: 2, RowIndex: 0, Status: model.ImportRowAmbiguous,
			RawTitle: "أولاد حارتنا", RawAuthor: "نجيب محفوظ", RawJSON: `{"source":"running"}`,
		},
	}
	return goldenV2Fixture{
		works: works, meta: meta, editions: editions, totpKey: totpKey,
		users: users, identity: identity, session: session, tokens: tokens,
		u1Books: u1Books, u1Text: u1Text, u1Reads: u1Reads, u1Logs: u1Logs,
		u1Shelves: u1Shelves, u1SmartShelves: u1SmartShelves,
		u1Job: u1Job, u1Rows: u1Rows, u2Jobs: u2Jobs, u2Rows: u2Rows,
		u3SmartShelfSeq: 2,
	}
}

func regenGoldenV2(t *testing.T) {
	t.Helper()
	g := makeGoldenV2Fixture()
	dir := t.TempDir()
	check(t, os.WriteFile(filepath.Join(dir, "totp.key"), g.totpKey, 0600))
	s := capture(Open(dir, Options{})).must(t)

	for _, w := range g.works {
		id := w.ID
		w.ID = 0
		equal(t, capture(s.PutWork(w)).must(t).ID, id)
	}
	check(t, s.PutWorkMeta(g.meta))
	check(t, s.PutClassification(g.meta.WorkID, g.meta.Classification))
	for _, ed := range g.editions {
		id := ed.ID
		ed.ID = 0
		equal(t, capture(s.PutEdition(ed)).must(t).ID, id)
	}
	for _, u := range g.users {
		id := u.ID
		u.ID = 0
		equal(t, capture(s.CreateUser(u)).must(t).ID, id)
	}
	check(t, s.PutAuthIdentity(g.identity))
	check(t, s.PutSession(g.session))
	for _, tok := range g.tokens {
		id := tok.ID
		revoked := tok.RevokedAt
		tok.ID, tok.RevokedAt = 0, 0
		got := capture(s.PutAccessToken(tok)).must(t)
		equal(t, got.ID, id)
		if revoked != 0 {
			check(t, s.RevokeAccessToken(tok.UserID, id, revoked))
		}
	}

	// User 1: rich library with tombstones before compaction.
	for _, b := range g.u1Books {
		id := b.ID
		b.ID = 0
		equal(t, capture(s.PutUserBook(1, b)).must(t).ID, id)
	}
	check(t, s.PutUserBookText(1, g.u1Text))
	for _, r := range g.u1Reads {
		id := r.ID
		r.ID = 0
		equal(t, capture(s.PutReadThrough(1, r)).must(t).ID, id)
	}
	check(t, s.PutReadThroughReason(1, 3, goldenV2Reason))
	for _, l := range g.u1Logs {
		id := l.ID
		l.ID = 0
		equal(t, capture(s.AppendProgress(1, l)).must(t).ID, id)
	}
	check(t, s.PutProgressNote(1, 1, goldenV2Note))
	check(t, s.PutUserShelf(1, model.UserShelf{Slot: 3, Name: "À relire"}))
	check(t, s.PutUserShelf(1, model.UserShelf{Slot: 7, Name: "Deleted Tombstone"}))
	check(t, s.DeleteUserShelf(1, 7))
	check(t, s.PutUserShelf(1, model.UserShelf{Slot: 63, Name: "翻訳"}))

	sh1 := g.u1SmartShelves[0]
	sh1.ID = 0
	equal(t, capture(s.PutSmartShelf(1, sh1)).must(t).ID, uint32(1))
	shTmp := capture(s.PutSmartShelf(1, model.SmartShelf{Name: "Deleted Smart", ShelfSlot: -1})).must(t)
	equal(t, shTmp.ID, uint32(2))
	check(t, s.DeleteSmartShelf(1, shTmp.ID))
	sh3 := g.u1SmartShelves[1]
	sh3.ID = 0
	equal(t, capture(s.PutSmartShelf(1, sh3)).must(t).ID, uint32(3))

	job1 := g.u1Job
	job1.ID = 0
	equal(t, capture(s.PutImportJob(1, job1)).must(t).ID, uint32(1))
	for _, row := range g.u1Rows {
		check(t, s.PutImportRow(1, row))
	}

	// User 2: active imports (ImportPending + ImportRunning -> activeImportCount == 2).
	for i, j := range g.u2Jobs {
		id := j.ID
		j.ID = 0
		equal(t, capture(s.PutImportJob(2, j)).must(t).ID, id)
		check(t, s.PutImportRow(2, g.u2Rows[i]))
	}

	// User 3: sequence-only persisted state (smartShelfNext == 2, zero remaining records).
	for i := uint32(1); i <= g.u3SmartShelfSeq; i++ {
		sh := capture(s.PutSmartShelf(3, model.SmartShelf{Name: fmt.Sprintf("Temp %d", i), ShelfSlot: -1})).must(t)
		equal(t, sh.ID, i)
		check(t, s.DeleteSmartShelf(3, sh.ID))
	}

	// User 4: intentionally untouched (gen == 0, no recUserGen, no PZU1 file).

	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// Replace goldenV2Dir atomically with only canonical store files (no LOCK/prev/search.idx).
	check(t, os.RemoveAll(goldenV2Dir))
	check(t, os.MkdirAll(goldenV2Dir, 0750))
	for _, name := range []string{"snapshot.bin", "wal.log", "totp.key"} {
		data := capture(os.ReadFile(filepath.Join(dir, name))).must(t)
		check(t, os.WriteFile(filepath.Join(goldenV2Dir, name), data, 0600))
	}
	userFiles := listAllUserGenFiles(t, dir)
	equal(t, len(userFiles), 3)
	for _, rel := range userFiles {
		dst := filepath.Join(goldenV2Dir, "users", rel)
		check(t, os.MkdirAll(filepath.Dir(dst), 0750))
		data := capture(os.ReadFile(filepath.Join(dir, "users", rel))).must(t)
		check(t, os.WriteFile(dst, data, 0600))
	}
}

type dirSnapshotEntry struct {
	mode  fs.FileMode
	size  int64
	mtime int64
	hash  string
}

func snapshotDirInventory(t *testing.T, root string) map[string]dirSnapshotEntry {
	t.Helper()
	out := make(map[string]dirSnapshotEntry)
	check(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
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
		entry := dirSnapshotEntry{
			mode:  info.Mode(),
			size:  info.Size(),
			mtime: info.ModTime().UnixNano(),
		}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry.hash = hex.EncodeToString(sum[:])
		}
		out[rel] = entry
		return nil
	}))
	return out
}

func copyStoreDir(t *testing.T, src, dst string) {
	t.Helper()
	check(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." || rel == "LOCK" {
			return nil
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
	}))
}

func TestGoldenV2WireCompatibility(t *testing.T) {
	if os.Getenv("HASHBOOKS_REGEN_GOLDEN_V2") == "1" {
		regenGoldenV2(t)
	}

	g := makeGoldenV2Fixture()

	// 1. Verify fixture files and raw PZS1 v2 / PZU1 v1 headers on disk.
	snapBytes := capture(os.ReadFile(filepath.Join(goldenV2Dir, "snapshot.bin"))).must(t)
	if len(snapBytes) < snapHeader+crcSize {
		t.Fatalf("golden v2 snapshot too short: %d", len(snapBytes))
	}
	equal(t, string(snapBytes[0:4]), snapMagic)
	equal(t, byteOrder.Uint32(snapBytes[4:8]), uint32(snapVersionV2))
	snapLSN := byteOrder.Uint64(snapBytes[8:16])

	walInfo := capture(os.Stat(filepath.Join(goldenV2Dir, "wal.log"))).must(t)
	equal(t, walInfo.Size(), int64(0))
	totpBytes := capture(os.ReadFile(filepath.Join(goldenV2Dir, "totp.key"))).must(t)
	equal(t, totpBytes, g.totpKey)

	var seenGens []userGenDesc
	meta := capture(readSnapshotMeta(filepath.Join(goldenV2Dir, "snapshot.bin"), snapshotReadOpts{
		checkTLV: true,
		onUserGen: func(d userGenDesc) error {
			seenGens = append(seenGens, d)
			return nil
		},
	})).must(t)
	equal(t, meta.version, uint32(snapVersionV2))
	equal(t, meta.lsn, snapLSN)
	equal(t, meta.userGenCnt, 3)
	equal(t, len(seenGens), 3)
	equal(t, []uint32{seenGens[0].userID, seenGens[1].userID, seenGens[2].userID}, []uint32{1, 2, 3})
	equal(t, seenGens[0].activeImportCount, uint32(0))
	equal(t, seenGens[1].activeImportCount, uint32(2))
	equal(t, seenGens[2].bookCount, uint32(0))
	equal(t, seenGens[2].readCount, uint32(0))
	equal(t, seenGens[2].logCount, uint32(0))
	equal(t, seenGens[2].jobCount, uint32(0))
	equal(t, seenGens[2].activeImportCount, uint32(0))

	userFiles := listAllUserGenFiles(t, goldenV2Dir)
	equal(t, len(userFiles), 3)
	for i, d := range seenGens {
		p := userGenPath(goldenV2Dir, d.userID, d.gen)
		raw := capture(os.ReadFile(p)).must(t)
		equal(t, string(raw[0:4]), userFileMagic)
		equal(t, byteOrder.Uint16(raw[4:6]), userFileVersion)
		equal(t, byteOrder.Uint16(raw[6:8]), uint16(0))
		equal(t, byteOrder.Uint32(raw[8:12]), d.userID)
		equal(t, byteOrder.Uint64(raw[12:20]), d.gen)
		equal(t, byteOrder.Uint64(raw[20:28]), d.includedLSN)
		equal(t, byteOrder.Uint32(raw[48:52]), d.activeImportCount)
		for idx := 52; idx < userFileHeader; idx++ {
			equal(t, raw[idx], byte(0))
		}
		if i == 2 {
			equal(t, byteOrder.Uint32(raw[44:48]), g.u3SmartShelfSeq)
		}
	}

	// 2. Run read-only entrypoints directly on testdata/v2_golden with zero mutations.
	beforeInv := snapshotDirInventory(t, goldenV2Dir)
	equal(t, capture(VerifyBackupStructural(goldenV2Dir)).must(t), snapLSN)
	equal(t, capture(VerifyBackup(goldenV2Dir)).must(t), snapLSN)
	rep := capture(InspectDir(goldenV2Dir)).must(t)
	equal(t, rep, DirReport{
		SnapshotExists:           true,
		SnapshotValid:            true,
		SnapshotVersion:          snapVersionV2,
		SnapshotLSN:              snapLSN,
		SnapshotUserFiles:        3,
		SnapshotMissingUserFiles: 0,
		SnapshotCorruptUserFiles: 0,
		WALBytes:                 0,
		WALValidFrames:           0,
		WALValidLSN:              0,
		WALCorruptOffset:         -1,
		WALTrailingBytes:         0,
		HasTOTPKey:               true,
		IncompleteBackup:         false,
	})
	afterInv := snapshotDirInventory(t, goldenV2Dir)
	equal(t, afterInv, beforeInv)

	// 3. Copy to TempDir, open with lazy eviction enabled, verify cold start & ActiveImportUsers.
	workDir := t.TempDir()
	copyStoreDir(t, goldenV2Dir, workDir)
	s := capture(Open(workDir, Options{
		UserIdleTTL:      time.Minute,
		MaxResidentUsers: 1,
		EvictInterval:    time.Hour,
	})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	equal(t, s.residentUsersCount(), 0)
	for uid := uint32(1); uid <= 4; uid++ {
		equal(t, s.libs[uid].state, stateCold)
	}
	_, hasU4 := s.currentGens[4]
	equal(t, hasU4, false)

	// ActiveImportUsers must return [2] WITHOUT hydrating any cold user.
	equal(t, s.ActiveImportUsers(), []uint32{2})
	equal(t, s.residentUsersCount(), 0)
	for uid := uint32(1); uid <= 4; uid++ {
		equal(t, s.libs[uid].state, stateCold)
	}

	assertGoldenV2(t, s, g, snapLSN)

	// 4. Compact round-trip, reopen, assert, Backup, VerifyBackup.
	check(t, s.Compact())
	check(t, s.Close())

	s = capture(Open(workDir, Options{
		UserIdleTTL:      time.Minute,
		MaxResidentUsers: 2,
		EvictInterval:    time.Hour,
	})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.residentUsersCount(), 0)
	equal(t, s.ActiveImportUsers(), []uint32{2})
	equal(t, s.residentUsersCount(), 0)
	assertGoldenV2(t, s, g, snapLSN)

	backupDir := filepath.Join(t.TempDir(), "backup-v2")
	check(t, s.Backup(backupDir))
	equal(t, capture(VerifyBackupStructural(backupDir)).must(t), snapLSN)
	equal(t, capture(VerifyBackup(backupDir)).must(t), snapLSN)
	if _, err := os.Stat(filepath.Join(backupDir, "users", "4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no PZU1 shard dir for empty user 4, err=%v", err)
	}
}

func assertGoldenV2(t *testing.T, s *Store, g goldenV2Fixture, wantLSN uint64) {
	t.Helper()
	equal(t, s.LSN(), wantLSN)
	equal(t, s.SearchWorks("", 0), g.works)
	meta, ok := s.GetWorkMeta(g.meta.WorkID)
	equal(t, ok, true)
	equal(t, meta, g.meta)
	equal(t, s.ListEditions(g.editions[0].WorkID), []model.Edition{g.editions[0]})
	equal(t, s.ListEditions(g.editions[1].WorkID), []model.Edition{g.editions[1]})

	for _, wantUser := range g.users {
		gotUser, ok := s.GetUser(wantUser.ID)
		equal(t, ok, true)
		equal(t, gotUser, wantUser)
	}
	equal(t, s.ListAuthIdentities(1), []model.AuthIdentity{g.identity})
	sess, ok := s.GetSession(g.session.TokenHash, time.Now().Unix())
	equal(t, ok, true)
	equal(t, sess, g.session)
	equal(t, s.ListAccessTokens(1), g.tokens)

	for query, id := range map[string]int{
		"أولاد حارتنا": 2, "ノルウェイの森": 3, "村上春樹": 3,
		"Shogun": 4, "Salem's Lot": 5, "The Count of Monte Cristo": 6,
	} {
		equal(t, s.SearchWorks(query, 1), g.works[id-1:id])
	}

	// User 1
	check(t, s.ViewLibrary(1, func(v LibraryView) error {
		equal(t, collectGolden(v.Books), g.u1Books)
		var reads []model.ReadThrough
		for _, b := range g.u1Books {
			reads = append(reads, collectGolden(func(fn func(model.ReadThrough) bool) { v.ReadThroughs(b.ID, fn) })...)
		}
		equal(t, reads, g.u1Reads)
		var logs []model.ProgressLog
		for _, r := range g.u1Reads {
			logs = append(logs, collectGolden(func(fn func(model.ProgressLog) bool) { v.ProgressLogs(r.ID, fn) })...)
		}
		equal(t, logs, g.u1Logs)
		txt, ok := v.BookText(1)
		equal(t, ok, true)
		equal(t, txt, g.u1Text)
		reason, ok := v.DNFReason(3)
		equal(t, ok, true)
		equal(t, reason, goldenV2Reason)
		note, ok := v.ProgressNote(1)
		equal(t, ok, true)
		equal(t, note, goldenV2Note)
		_, ok = v.ProgressNote(2)
		equal(t, ok, false)
		equal(t, v.Shelves(), g.u1Shelves)
		equal(t, v.SmartShelves(), g.u1SmartShelves)
		equal(t, collectGolden(v.ImportJobs), []model.ImportJob{g.u1Job})
		equal(t, collectGolden(func(fn func(model.ImportRow) bool) { v.ImportRows(g.u1Job.ID, fn) }), g.u1Rows)
		return nil
	}))

	// User 2
	check(t, s.ViewLibrary(2, func(v LibraryView) error {
		equal(t, collectGolden(v.Books), []model.UserBook(nil))
		equal(t, collectGolden(v.ImportJobs), g.u2Jobs)
		for i, j := range g.u2Jobs {
			equal(t, collectGolden(func(fn func(model.ImportRow) bool) { v.ImportRows(j.ID, fn) }), []model.ImportRow{g.u2Rows[i]})
		}
		return nil
	}))

	// User 3: sequence-only persisted state (smartShelfNext == 2).
	check(t, s.ViewLibrary(3, func(v LibraryView) error {
		equal(t, collectGolden(v.Books), []model.UserBook(nil))
		equal(t, v.Shelves(), []model.UserShelf{})
		equal(t, v.SmartShelves(), []model.SmartShelf(nil))
		equal(t, collectGolden(v.ImportJobs), []model.ImportJob(nil))
		return nil
	}))
	slot3 := capture(s.pinHotLibrary(3)).must(t)
	slot3.mu.RLock()
	equal(t, slot3.lib.nextSmartShelf, g.u3SmartShelfSeq)
	slot3.mu.RUnlock()
	s.unpinLibrary(slot3)

	// User 4: genuinely empty user.
	check(t, s.ViewLibrary(4, func(v LibraryView) error {
		equal(t, collectGolden(v.Books), []model.UserBook(nil))
		equal(t, v.Shelves(), []model.UserShelf{})
		equal(t, v.SmartShelves(), []model.SmartShelf(nil))
		equal(t, collectGolden(v.ImportJobs), []model.ImportJob(nil))
		return nil
	}))
	slot4 := capture(s.pinHotLibrary(4)).must(t)
	slot4.mu.RLock()
	equal(t, slot4.lib.nextSmartShelf, uint32(0))
	slot4.mu.RUnlock()
	s.unpinLibrary(slot4)

	check(t, s.VerifyInvariants())

	// Sort sanity check: ensure slice ordering helper stays used.
	if !slices.IsSortedFunc(g.u1Books, func(a, b model.UserBook) int { return int(a.ID) - int(b.ID) }) {
		t.Fatal("fixture books not sorted")
	}
}
