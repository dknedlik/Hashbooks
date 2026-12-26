package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
)

type goldenRecords struct {
	works    []model.Work
	meta     model.WorkMeta
	edition  model.Edition
	user     model.User
	identity model.AuthIdentity
	session  model.Session
	tokens   []model.AccessToken
	book     model.UserBook
	text     model.UserBookText
	reads    []model.ReadThrough
	logs     []model.ProgressLog
	shelves  []model.UserShelf
	job      model.ImportJob
	rows     []model.ImportRow
}

const (
	goldenDir    = "testdata/v1_golden"
	goldenTime   = 1767225600
	goldenReason = "Paused the read-through after the change in narrators."
	goldenNote   = "Chapter 4. Revisit the annotation on the next read."
	goldenLSN    = uint64(33)
)

func goldenV1() goldenRecords {
	return goldenRecords{
		works: []model.Work{
			{ID: 1, Key: "peloponnesian-war", Title: "History of the Peloponnesian War", Authors: []string{"Thucydides"},
				Year: -431, Moods: ^model.MoodMask(0), GenreThemes: ^model.GenreThemeMask(0), Pace: model.PaceSlow, Focus: model.FocusBalanced, MedianPages: 624},
			{ID: 2, Key: "children-of-the-alley", Title: "أولاد حارتنا", Authors: []string{"نجيب محفوظ"}, Year: 1959},
			{ID: 3, Key: "norwegian-wood", Title: "ノルウェイの森", Authors: []string{"村上春樹"}, Year: 1987},
			{ID: 4, Key: "shogun", Title: "Shōgun", Authors: []string{"James Clavell"}, Year: 1975},
			{ID: 5, Key: "salems-lot", Title: "'Salem's Lot", Authors: []string{"Stephen King"}, Year: 1975},
			{ID: 6, Key: "monte-cristo", Title: "Le Comte de Monte-Cristo", Authors: []string{"Alexandre Dumas", "Auguste Maquet"}, Year: 1844,
				Moods: model.MoodAdventurous | model.MoodTense, GenreThemes: model.GenreClassics | model.GenreAdventure, Pace: model.PaceMedium, Focus: model.FocusPlot},
		},
		meta: model.WorkMeta{WorkID: 6, Subtitle: "A novel in two volumes", SeriesName: "Classics in translation", SeriesPosition: "1a",
			Description: strings.Repeat("Compare the original French chapter headings with both English editions before recording cross-references.\n", 18),
			Subjects:    []string{"Revenge", "France", "Marseille", "traduction"},
			Classification: model.Classification{
				Moods: model.MoodAdventurous | model.MoodTense, GenreThemes: model.GenreClassics | model.GenreAdventure,
				Pace: model.PaceMedium, Focus: model.FocusPlot, Themes: []string{"justice", "identity"}, ContentWarnings: []string{"imprisonment"},
				Source: model.ClassificationCurated, TaxonomyVersion: 7, Model: "fixture-catalog", PromptVersion: "v1.3", ClassifiedAt: goldenTime,
			}},
		edition: model.Edition{ID: 1, WorkID: 6, Title: "The Count of Monte Cristo", Format: model.FormatPaperback,
			ISBN13: "9780140449266", ISBN10: "0140449264", ASIN: "B000000V1X", OpenLibraryKey: "OL12345M", GoodreadsID: "7126",
			PageCount: 1312, AudioSeconds: 169000, Publisher: "Fixture Classics", PublishYear: 2003, Language: "en-GB",
			CoverSHA256: [32]byte{0, 1, 2, 0x80, 0xff, 31: 42}, OpenLibraryCoverID: 75001,
			Contributors: []model.Contributor{{Name: "Robin Buss", Role: "translator"}, {Name: "Alexandre Dumas", Role: "author"}}},
		user: model.User{ID: 1, Key: "reader-v1", Handle: "reader", DisplayName: "Léa 読者", Email: "reader@example.invalid",
			EmailVerified: true, PasswordHash: []byte{0x50, 0, 0x80, 0xff}, TOTPSecretEnc: []byte{1, 2, 3, 0, 0xff}, CreatedAt: goldenTime,
			YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 42, Pages: 12000, AudioMinutes: 730}, {Year: 2027, Books: 50}}},
		identity: model.AuthIdentity{UserID: 1, Provider: "fixture-oidc", SubjectID: "subject-村", ProviderEmail: "oidc@example.invalid",
			CreatedAt: goldenTime, LastLoginAt: goldenTime + 9},
		session: model.Session{UserID: 1, TokenHash: [32]byte{1, 31: 0xff}, CSRFSecret: [32]byte{2, 31: 0x80},
			CreatedAt: goldenTime, ExpiresAt: 4102444800, LastSeenAt: goldenTime + 10}, // 2100-01-01 UTC
		tokens: []model.AccessToken{
			{ID: 1, UserID: 1, TokenHash: [32]byte{3}, Label: "Desktop", Scopes: model.ScopeRead | model.ScopeWrite, CreatedAt: goldenTime, LastUsedAt: goldenTime + 30},
			{ID: 2, UserID: 1, TokenHash: [32]byte{4}, Label: "Old tablet", Scopes: model.ScopeRead, CreatedAt: goldenTime + 1, RevokedAt: goldenTime + 40},
		},
		book: model.UserBook{ID: 1, UserID: 1, WorkID: 6, EditionID: 1, Status: model.StatusPaused, Rating: 15,
			Shelves: (1 << 63) | (1 << 3), OwnedFormats: model.OwnPaperback | model.OwnEbook | model.OwnAudiobook,
			MoodsOverridden: true, MoodOverrides: 0, PaceOverridden: true, PaceOverride: model.PaceSlow,
			FocusOverridden: true, FocusOverride: model.FocusCharacter,
			CharTraits:        model.CharTraits(0).Set(model.TraitFlawed, model.TriComplicated).Set(model.TraitStrongDev, model.TriYes),
			ReviewHasSpoilers: true, AddedAt: goldenTime + 3, UpdatedAt: goldenTime + 5},
		text: model.UserBookText{UserBookID: 1,
			ReviewText:         strings.Repeat("The translator's footnotes distinguish names and references that recur in the original chapters.\n", 11),
			PrivateNotes:       "Compare with the édition française.\nCheck the last chapter.",
			ContentWarningNote: "Includes imprisonment and revenge."},
		reads: []model.ReadThrough{
			{ID: 1, UserBookID: 1, UserID: 1, WorkID: 6, EditionID: 1, Outcome: model.OutcomeFinished, StartedDate: 20260102, EndedDate: 20260212},
			{ID: 2, UserBookID: 1, UserID: 1, WorkID: 6, Outcome: model.OutcomeFinished},
			{ID: 3, UserBookID: 1, UserID: 1, WorkID: 6, EditionID: 1, Outcome: model.OutcomeDNF, StartedDate: 20260308,
				EndedDate: 20260311, DNFPercent: 25, DNFPages: 328},
		},
		logs: []model.ProgressLog{
			{ID: 1, ReadThroughID: 3, LoggedAt: goldenTime + 71, Unit: model.UnitPages, Value: 128},
			{ID: 2, ReadThroughID: 3, LoggedAt: goldenTime + 82, Unit: model.UnitAudioSeconds, Value: 6200},
		},
		shelves: []model.UserShelf{{Slot: 3, Name: "À relire"}, {Slot: 63, Name: "翻訳"}},
		job: model.ImportJob{ID: 1, UserID: 1, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 2,
			MatchedRows: 1, NeedsReviewRows: 1, ErrorText: "One match needs review", CreatedAt: goldenTime + 8, CompletedAt: goldenTime + 18},
		rows: []model.ImportRow{
			{JobID: 1, UserID: 1, RowIndex: 0, Status: model.ImportRowMatched, RawTitle: "The Count of Monte Cristo", RawAuthor: "Alexandre Dumas",
				RawISBN: `="0140449264"`, RawFormat: "Paperback", RawStatus: "read", RawJSON: `{"shelf":"À relire","ISBN":"0140449264"}`,
				ResolvedWorkID: 6, ResolvedEditionID: 1},
			{JobID: 1, UserID: 1, RowIndex: 2, Status: model.ImportRowMatched, RawTitle: "ノルウェイの森",
				RawAuthor: "村上春樹", RawFormat: "ebook", RawStatus: "to-read", RawJSON: `{"notes":"旧版"}`, ResolvedWorkID: 3},
		},
	}
}

func regenGoldenV1(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	g := goldenV1()
	const user = 1
	for _, w := range g.works {
		id := w.ID
		w.ID = 0
		equal(t, capture(s.PutWork(w)).must(t).ID, id)
	}
	check(t, s.PutWorkMeta(g.meta))
	check(t, s.PutClassification(g.meta.WorkID, g.meta.Classification))
	edition := g.edition
	edition.ID, edition.OpenLibraryCoverID = 0, 0
	capture(s.PutEdition(edition)).must(t)
	account := g.user
	account.ID, account.DisplayName = 0, "Reader"
	capture(s.CreateUser(account)).must(t)
	check(t, s.PutAuthIdentity(g.identity))
	check(t, s.PutSession(g.session))
	for _, token := range g.tokens {
		token.ID, token.RevokedAt = 0, 0
		capture(s.PutAccessToken(token)).must(t)
	}
	book := g.book
	book.ID = 0
	capture(s.PutUserBook(user, book)).must(t)
	check(t, s.PutUserBookText(user, g.text))
	for _, read := range g.reads {
		read.ID = 0
		capture(s.PutReadThrough(user, read)).must(t)
	}
	check(t, s.PutReadThroughReason(user, 3, goldenReason))
	for _, entry := range g.logs {
		entry.ID = 0
		capture(s.AppendProgress(user, entry)).must(t)
	}
	check(t, s.PutProgressNote(user, 1, "Initial progress note"))
	for _, shelf := range g.shelves {
		check(t, s.PutUserShelf(user, shelf))
	}
	job := g.job
	job.ID = 0
	capture(s.PutImportJob(user, job)).must(t)
	check(t, s.PutImportRow(user, g.rows[0]))
	row := g.rows[1]
	row.Status, row.ResolvedWorkID = model.ImportRowAmbiguous, 0
	check(t, s.PutImportRow(user, row))
	// Explicitly pinned to PZS1 v1 so v1_golden can never be overwritten with v2.
	check(t, s.compactV1())
	meta := capture(readSnapshotMeta(filepath.Join(dir, "snapshot.bin"), snapshotReadOpts{})).must(t)
	equal(t, meta.version, uint32(snapVersionV1))

	capture(s.UpdateUser(g.user)).must(t)
	capture(s.PutEdition(g.edition)).must(t)
	check(t, s.RevokeAccessToken(user, g.tokens[1].ID, g.tokens[1].RevokedAt))
	check(t, s.PutProgressNote(user, 1, goldenNote))
	check(t, s.PutImportRow(user, model.ImportRow{JobID: row.JobID, RowIndex: row.RowIndex,
		Status: model.ImportRowMatched, ResolvedWorkID: g.rows[1].ResolvedWorkID}))
	equal(t, s.LSN(), goldenLSN)
	check(t, s.Close())

	check(t, os.MkdirAll(goldenDir, 0750))
	for _, name := range []string{"snapshot.bin", "wal.log"} {
		data := capture(os.ReadFile(filepath.Join(dir, name))).must(t)
		check(t, os.WriteFile(filepath.Join(goldenDir, name), data, 0600))
	}
}

func TestGoldenWireCompatibility(t *testing.T) {
	if os.Getenv("PZ_REGEN_GOLDEN") == "1" {
		regenGoldenV1(t)
	}
	dir := t.TempDir()
	for _, name := range []string{"snapshot.bin", "wal.log"} {
		check(t, copySyncedFile(filepath.Join(goldenDir, name), filepath.Join(dir, name)))
	}
	// The golden user's sealed secret is synthetic and only checked for wire compatibility.
	check(t, os.WriteFile(filepath.Join(dir, "totp.key"), make([]byte, 32), 0600))
	equal(t, capture(VerifyBackup(dir)).must(t), goldenLSN)
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	assertGoldenV1(t, s)
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	assertGoldenV1(t, s)
}

func assertGoldenV1(t *testing.T, s *Store) {
	t.Helper()
	g := goldenV1()
	check(t, s.VerifyInvariants())
	equal(t, s.LSN(), goldenLSN)
	equal(t, s.recordCounts(), counts{6, 1, 1, 1, 3, 2})
	equal(t, s.SearchWorks("", 0), g.works)
	equal(t, s.ListEditions(g.edition.WorkID), []model.Edition{g.edition})
	meta, ok := s.GetWorkMeta(g.meta.WorkID)
	equal(t, ok, true)
	equal(t, meta, g.meta)
	u, ok := s.GetUser(g.user.ID)
	equal(t, ok, true)
	equal(t, u, g.user)
	equal(t, s.ListAuthIdentities(u.ID), []model.AuthIdentity{g.identity})
	session, ok := s.GetSession(g.session.TokenHash, time.Now().Unix())
	equal(t, ok, true)
	equal(t, session, g.session)
	equal(t, s.ListAccessTokens(u.ID), g.tokens)
	for query, id := range map[string]int{
		"أولاد حارتنا": 2, "ノルウェイの森": 3, "村上春樹": 3,
		"Shogun": 4, "Salem's Lot": 5, "The Count of Monte Cristo": 6,
	} {
		equal(t, s.SearchWorks(query, 1), g.works[id-1:id])
	}
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		equal(t, collectGolden(v.Books), []model.UserBook{g.book})
		equal(t, collectGolden(func(fn func(model.ReadThrough) bool) { v.ReadThroughs(g.book.ID, fn) }), g.reads)
		equal(t, collectGolden(func(fn func(model.ProgressLog) bool) { v.ProgressLogs(3, fn) }), g.logs)
		text, ok := v.BookText(g.book.ID)
		equal(t, ok, true)
		equal(t, text, g.text)
		reason, ok := v.DNFReason(3)
		equal(t, ok, true)
		equal(t, reason, goldenReason)
		note, ok := v.ProgressNote(1)
		equal(t, ok, true)
		equal(t, note, goldenNote)
		_, ok = v.ProgressNote(2)
		equal(t, ok, false)
		equal(t, v.Shelves(), g.shelves)
		equal(t, collectGolden(v.ImportJobs), []model.ImportJob{g.job})
		equal(t, collectGolden(func(fn func(model.ImportRow) bool) { v.ImportRows(g.job.ID, fn) }), g.rows)
		return nil
	}))
}

func collectGolden[T any](iterate func(func(T) bool)) []T {
	var values []T
	iterate(func(value T) bool {
		values = append(values, value)
		return true
	})
	return values
}
