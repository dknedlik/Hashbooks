package store

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func TestAccountUpdates(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	first := model.User{Key: "a", Handle: "Alice", Email: " Alice@Example.test ", CreatedAt: 17,
		YearlyGoals: []model.YearlyGoal{{Year: 2027}, {Year: 2026}}}
	alice := capture(s.CreateUser(first)).must(t)
	equal(t, alice.YearlyGoals, []model.YearlyGoal{{Year: 2026}, {Year: 2027}})
	equal(t, first.YearlyGoals[0].Year, uint16(2027))
	expect(t, capture(s.CreateUser(model.User{Key: "b", Handle: "Bob", Email: "alice@example.TEST"})).err, ErrConflict)
	bob := capture(s.CreateUser(model.User{Key: "b", Handle: "Bob", Email: "bob@example.test"})).must(t)
	expect(t, capture(s.CreateUser(alice)).err, ErrInvalid)
	expect(t, capture(s.UpdateUser(model.User{})).err, ErrInvalid)
	expect(t, capture(s.UpdateUser(model.User{ID: bob.ID + 1})).err, ErrNotFound)
	expect(t, capture(s.UpdateUser(model.User{ID: alice.ID, Key: bob.Key, Handle: alice.Handle})).err, ErrInvalid)
	expect(t, capture(s.UpdateUser(model.User{ID: alice.ID, Handle: " BOB "})).err, ErrConflict)
	expect(t, capture(s.UpdateUser(model.User{ID: alice.ID, Handle: alice.Handle, Email: " BOB@example.test "})).err, ErrConflict)
	got, ok := s.FindUserByEmail(" alice@EXAMPLE.test")
	equal(t, ok, true)
	equal(t, got, alice)

	update := model.User{ID: alice.ID, Handle: "new", DisplayName: "Alice Example", Email: "new@example.test", EmailVerified: true,
		PasswordHash: []byte{1}, TOTPSecretEnc: []byte{2}, YearlyGoals: []model.YearlyGoal{{Year: 2027, Books: 3}, {Year: 2026}}}
	updated := capture(s.UpdateUser(update)).must(t)
	want := cloneUser(updated)
	equal(t, updated.Key, alice.Key)
	equal(t, updated.CreatedAt, alice.CreatedAt)
	equal(t, updated.YearlyGoals[0].Year, uint16(2026))
	update.PasswordHash[0], update.TOTPSecretEnc[0], update.YearlyGoals[0].Books = 4, 5, 6
	updated.PasswordHash[0], updated.TOTPSecretEnc[0], updated.YearlyGoals[0].Books = 7, 8, 9
	for _, lookup := range []func() (model.User, bool){
		func() (model.User, bool) { return s.GetUser(alice.ID) },
		func() (model.User, bool) { return s.FindUserByKey(alice.Key) },
		func() (model.User, bool) { return s.FindUserByHandle(" NEW ") },
		func() (model.User, bool) { return s.FindUserByEmail(" NEW@EXAMPLE.TEST ") },
	} {
		got, ok := lookup()
		equal(t, ok, true)
		equal(t, got, want)
		got.PasswordHash[0], got.TOTPSecretEnc[0], got.YearlyGoals[0].Books = 10, 11, 12
	}
	_, ok = s.FindUserByHandle(alice.Handle)
	equal(t, ok, false)
	_, ok = s.FindUserByEmail(alice.Email)
	equal(t, ok, false)
	first.Key = "c"
	capture(s.CreateUser(first)).must(t)
	capture(s.CreateUser(model.User{Key: "d", Handle: "D", Email: " "})).must(t)
	_, ok = s.FindUserByEmail("")
	equal(t, ok, false)
}

func TestTOTPKeyRetriesDirectorySync(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	defer func() { check(t, os.Chmod(dir, 0700)) }()
	// Allow creation and lookup by name while preventing syncDir from opening the directory.
	check(t, os.Chmod(dir, 0300))
	if err := syncDir(dir); err == nil {
		t.Skip("process can open a directory without read permission")
	} else {
		expect(t, err, os.ErrPermission)
	}

	_, err := s.TOTPKey()
	expect(t, err, os.ErrPermission)
	path := filepath.Join(dir, "totp.key")
	key := capture(os.ReadFile(path)).must(t)
	expect(t, capture(s.TOTPKey()).err, os.ErrPermission)
	check(t, os.Chmod(dir, 0700))
	reloaded := capture(s.TOTPKey()).must(t)
	equal(t, reloaded[:], key)
	equal(t, s.totpKeySynced, true)
}

func TestAuthSessionsAndAccessTokens(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	alice := capture(s.CreateUser(model.User{Key: "a", Handle: "A"})).must(t)
	bob := capture(s.CreateUser(model.User{Key: "b", Handle: "B"})).must(t)
	id := model.AuthIdentity{Provider: "oidc", SubjectID: "same", UserID: alice.ID, CreatedAt: 21}
	check(t, s.PutAuthIdentity(id))
	id.LastLoginAt, id.ProviderEmail = 42, "new@example.test"
	check(t, s.PutAuthIdentity(id))
	other := id
	other.UserID = bob.ID
	expect(t, s.PutAuthIdentity(other), ErrConflict)
	other.SubjectID = "other"
	check(t, s.PutAuthIdentity(other))
	missing := other
	missing.UserID++
	expect(t, s.PutAuthIdentity(missing), ErrNotFound)
	got, ok := s.FindAuthIdentity(id.Provider, id.SubjectID)
	equal(t, ok, true)
	equal(t, got, id)
	equal(t, s.ListAuthIdentities(alice.ID), []model.AuthIdentity{id})
	equal(t, s.ListAuthIdentities(bob.ID), []model.AuthIdentity{other})

	now := time.Now().Unix()
	session := model.Session{TokenHash: [32]byte{1}, CSRFSecret: [32]byte{2}, UserID: alice.ID,
		CreatedAt: now - 1, ExpiresAt: now + 3600}
	check(t, s.PutSession(session))
	bad := session
	bad.ExpiresAt = 0
	expect(t, s.PutSession(bad), ErrInvalid)
	bad = session
	bad.UserID = bob.ID + 1
	expect(t, s.PutSession(bad), ErrNotFound)
	bad.UserID = bob.ID
	expect(t, s.PutSession(bad), ErrConflict)
	gotSession, ok := s.GetSession(session.TokenHash, session.ExpiresAt-1)
	equal(t, ok, true)
	equal(t, gotSession, session)
	_, ok = s.GetSession(session.TokenHash, session.ExpiresAt)
	equal(t, ok, false)
	expired := session
	expired.TokenHash[0], expired.CreatedAt, expired.ExpiresAt = 3, now-2, now-1
	check(t, s.PutSession(expired))
	bobSession := session
	bobSession.TokenHash[0], bobSession.UserID = 4, bob.ID
	check(t, s.PutSession(bobSession))

	token := capture(s.PutAccessToken(model.AccessToken{TokenHash: [32]byte{1}, UserID: alice.ID,
		Label: "reader", Scopes: model.ScopeRead, CreatedAt: now})).must(t)
	equal(t, token.ID, uint32(1))
	otherToken := token
	otherToken.ID, otherToken.UserID = 0, bob.ID
	expect(t, capture(s.PutAccessToken(otherToken)).err, ErrConflict)
	otherToken.TokenHash[0]++
	otherToken = capture(s.PutAccessToken(otherToken)).must(t)
	equal(t, otherToken.ID, uint32(2))
	foreignToken := token
	foreignToken.UserID = bob.ID
	expect(t, capture(s.PutAccessToken(foreignToken)).err, ErrForbidden)
	expect(t, s.RevokeAccessToken(bob.ID, token.ID, now+1), ErrForbidden)
	expect(t, s.RevokeAccessToken(alice.ID, 99, now+1), ErrNotFound)

	wal := &countedWAL{walFile: s.wal}
	s.wal = wal
	lsn := s.LSN()
	s.TouchSession(session.TokenHash, now)
	s.TouchAccessToken(token.TokenHash, now+2)
	check(t, s.DeleteSession([32]byte{99}))
	equal(t, s.LSN(), lsn)
	equal(t, wal.writes, 0)
	equal(t, wal.syncs, 0)
	session.LastSeenAt = now
	token.LastUsedAt = now + 2
	gotSession, ok = s.GetSession(session.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSession, session)
	gotToken, ok := s.GetAccessToken(token.TokenHash)
	equal(t, ok, true)
	equal(t, gotToken, token)
	token.RevokedAt = now + 3
	check(t, s.RevokeAccessToken(alice.ID, token.ID, token.RevokedAt))
	equal(t, s.ListAccessTokens(alice.ID), []model.AccessToken{token})
	equal(t, s.ListAccessTokens(bob.ID), []model.AccessToken{otherToken})
	check(t, s.DeleteSession(session.TokenHash))
	_, ok = s.GetSession(session.TokenHash, now)
	equal(t, ok, false)
	// Leave one expired session owned by Bob so only snapshot pruning removes it.
	check(t, s.DeleteSession(expired.TokenHash))
	expired.UserID = bob.ID
	check(t, s.PutSession(expired))
	check(t, s.PutSession(session))
	check(t, s.DeleteUserSessions(alice.ID))
	equal(t, len(s.sessions), 2)
	s.TouchSession(bobSession.TokenHash, now)
	check(t, s.Compact())
	equal(t, len(s.sessions), 1)
	_, ok = s.sessions[expired.TokenHash]
	equal(t, ok, false)
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	equal(t, len(s.sessions), 1)
	gotSession, ok = s.GetSession(bobSession.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSession, bobSession)
	gotToken, ok = s.GetAccessToken(token.TokenHash)
	equal(t, ok, true)
	token.LastUsedAt = 0
	equal(t, gotToken, token)
}

func TestLibrarySideTablesAndImports(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	a := f.user.ID
	b := capture(s.CreateUser(model.User{Key: "b", Handle: "B"})).must(t).ID
	lib := s.libs[a].lib
	text := model.UserBookText{UserBookID: f.book.ID}
	check(t, s.PutUserBookText(a, text))
	check(t, s.PutReadThroughReason(a, f.read.ID, ""))
	check(t, s.PutProgressNote(a, f.log.ID, ""))
	assertSparseEmpty := func() {
		t.Helper()
		equal(t, lib.bookText, map[uint32]model.UserBookText(nil))
		equal(t, lib.reasons, map[uint32]string(nil))
		equal(t, lib.notes, map[uint32]model.ProgressNote(nil))
	}
	assertSparseEmpty()
	text.ReviewText, text.PrivateNotes, text.ContentWarningNote = "review", "private", "warning"
	check(t, s.PutUserBookText(a, text))
	check(t, s.PutReadThroughReason(a, f.read.ID, "reason"))
	check(t, s.PutProgressNote(a, f.log.ID, "note"))
	expect(t, s.PutUserBookText(b, text), ErrForbidden)
	expect(t, s.PutReadThroughReason(b, f.read.ID, "other"), ErrForbidden)
	expect(t, s.PutProgressNote(b, f.log.ID, "other"), ErrForbidden)
	expect(t, s.PutProgressNote(a, 999, "note"), ErrNotFound)
	verifyText := func(user uint32, found bool) {
		t.Helper()
		check(t, s.ViewLibrary(user, func(v LibraryView) error {
			got, ok := v.BookText(f.book.ID)
			equal(t, ok, found)
			if found {
				equal(t, got, text)
			}
			reason, ok := v.DNFReason(f.read.ID)
			equal(t, ok, found)
			if found {
				equal(t, reason, "reason")
			}
			note, ok := v.ProgressNote(f.log.ID)
			equal(t, ok, found)
			if found {
				equal(t, note, "note")
			}
			return nil
		}))
	}
	verifyText(a, true)
	verifyText(b, false)
	check(t, s.PutUserBookText(a, model.UserBookText{UserBookID: text.UserBookID}))
	check(t, s.PutReadThroughReason(a, f.read.ID, ""))
	check(t, s.PutProgressNote(a, f.log.ID, ""))
	verifyText(a, false)
	assertSparseEmpty()

	firstShelf, lastShelf := model.UserShelf{Slot: 0, Name: "Favorites"}, model.UserShelf{Slot: 63, Name: "Queue"}
	check(t, s.PutUserShelf(a, lastShelf))
	check(t, s.PutUserShelf(a, firstShelf))
	check(t, s.PutUserShelf(b, lastShelf))
	expect(t, s.PutUserShelf(a, model.UserShelf{Slot: 1, Name: " quEUE "}), ErrConflict)
	expect(t, s.PutUserShelf(a, model.UserShelf{Slot: 64, Name: "invalid"}), ErrInvalid)
	expect(t, s.PutUserShelf(a, model.UserShelf{Slot: 1, Name: "  "}), ErrInvalid)
	expect(t, s.DeleteUserShelf(a, 64), ErrInvalid)
	expect(t, s.DeleteUserShelf(b+1, 63), ErrNotFound)
	check(t, s.ViewLibrary(a, func(v LibraryView) error {
		got := v.Shelves()
		equal(t, got, []model.UserShelf{firstShelf, lastShelf})
		got[0].Name = "changed"
		equal(t, v.Shelves()[0], firstShelf)
		return nil
	}))
	work := capture(s.PutWork(model.Work{Title: "second work"})).must(t)
	capture(s.PutUserBook(a, model.UserBook{WorkID: work.ID, Shelves: 1<<63 | 1})).must(t)
	bobBook := capture(s.PutUserBook(b, model.UserBook{WorkID: work.ID, Shelves: 1 << 63})).must(t)
	check(t, s.DeleteUserShelf(a, 63))
	lastShelf.Name = "Reused"
	check(t, s.PutUserShelf(a, lastShelf))
	check(t, s.ViewLibrary(a, func(v LibraryView) error {
		equal(t, v.Shelves(), []model.UserShelf{firstShelf, lastShelf})
		v.Books(func(book model.UserBook) bool {
			want := uint64(0)
			if book.WorkID == work.ID {
				want = 1
			}
			equal(t, book.Shelves, want)
			return true
		})
		return nil
	}))
	check(t, s.ViewLibrary(b, func(v LibraryView) error {
		got, _ := v.GetBookByID(bobBook.ID)
		equal(t, got, bobBook)
		return nil
	}))

	job := capture(s.PutImportJob(a, model.ImportJob{Source: model.ImportGoodreadsCSV, TotalRows: 2})).must(t)
	bobJob := capture(s.PutImportJob(b, model.ImportJob{Source: model.ImportStoryGraphCSV})).must(t)
	equal(t, bobJob.ID, job.ID+1)
	forged := job
	forged.UserID = 0
	expect(t, capture(s.PutImportJob(b, forged)).err, ErrForbidden)
	job.Status, job.MatchedRows = model.ImportNeedsReview, 1
	job = capture(s.PutImportJob(a, job)).must(t)
	raw := strings.Repeat("raw-import-data", 128)
	row := model.ImportRow{JobID: job.ID, RowIndex: 1, UserID: a, Status: model.ImportRowAmbiguous,
		RawTitle: "original", RawAuthor: "author", RawISBN: "isbn", RawFormat: "format", RawStatus: "status", RawJSON: raw}
	check(t, s.PutImportRow(a, row))
	check(t, s.PutImportRow(a, model.ImportRow{JobID: job.ID, RowIndex: 0}))
	delta := model.ImportRow{JobID: job.ID, RowIndex: 1, Status: model.ImportRowMatched, ResolvedWorkID: f.work.ID, ResolvedEditionID: f.edition.ID}
	expect(t, s.PutImportRow(b, delta), ErrForbidden)
	bad := delta
	bad.JobID += 99
	expect(t, s.PutImportRow(a, bad), ErrNotFound)
	bad = delta
	bad.ResolvedWorkID = work.ID
	expect(t, s.PutImportRow(a, bad), ErrInvalid)
	bad.ResolvedWorkID = 0
	expect(t, s.PutImportRow(a, bad), ErrInvalid)
	bad.ResolvedWorkID = work.ID + 1
	expect(t, s.PutImportRow(a, bad), ErrNotFound)
	bad = delta
	bad.ResolvedEditionID += 99
	expect(t, s.PutImportRow(a, bad), ErrNotFound)
	bad = delta
	bad.RawJSON = "replacement"
	expect(t, s.PutImportRow(a, bad), ErrConflict)
	start := s.walEnd
	check(t, s.PutImportRow(a, delta))
	wal := capture(os.ReadFile(filepath.Join(s.dir, "wal.log"))).must(t)
	if frame := wal[start:]; len(frame) >= 128 || bytes.Contains(frame, []byte("raw-import-data")) {
		t.Fatalf("resolution WAL frame was %d bytes", len(frame))
	}
	row.Status, row.ResolvedWorkID, row.ResolvedEditionID = delta.Status, delta.ResolvedWorkID, delta.ResolvedEditionID
	check(t, s.ViewLibrary(a, func(v LibraryView) error {
		var jobs []model.ImportJob
		v.ImportJobs(func(job model.ImportJob) bool { jobs = append(jobs, job); return true })
		equal(t, jobs, []model.ImportJob{job})
		var rows []model.ImportRow
		v.ImportRows(job.ID, func(row model.ImportRow) bool { rows = append(rows, row); return true })
		equal(t, rows, []model.ImportRow{{JobID: job.ID, UserID: a}, row})
		return nil
	}))
	check(t, s.ViewLibrary(b, func(v LibraryView) error {
		v.ImportJobs(func(job model.ImportJob) bool { equal(t, job, bobJob); return true })
		v.ImportRows(job.ID, func(model.ImportRow) bool { t.Fatal("foreign row visible"); return false })
		return nil
	}))
}

type layer2Fixture struct {
	fixture
	meta    model.WorkMeta
	auth    model.AuthIdentity
	session model.Session
	token   model.AccessToken
	text    model.UserBookText
	reason  string
	note    string
	shelf   model.UserShelf
	job     model.ImportJob
	row     model.ImportRow
}

func seedLayer2(t testing.TB, s *Store) layer2Fixture {
	t.Helper()
	f := layer2Fixture{fixture: seedFixture(t, s)}
	f.meta = model.WorkMeta{WorkID: f.work.ID, Subtitle: "subtitle", Description: "description", SeriesName: "series",
		SeriesPosition: "2.5", Subjects: []string{"history"},
		Classification: model.Classification{ReadingProfile: model.DemandAccessible | model.PaceUnhurried, ToneMask: model.ToneHopeful, GenreThemes: model.GenreHistory,
			Themes: []string{"family"}, ContentWarnings: []string{"grief"}, Source: model.ClassificationCurated}}
	check(t, s.PutWorkMeta(f.meta))
	check(t, s.PutClassification(f.work.ID, f.meta.Classification))
	f.work.ReadingProfile, f.work.ToneMask, f.work.GenreThemes = f.meta.Classification.ReadingProfile, f.meta.Classification.ToneMask, f.meta.Classification.GenreThemes
	now := time.Now().Unix()
	f.auth = model.AuthIdentity{Provider: "oidc", SubjectID: "alice", UserID: f.user.ID, ProviderEmail: f.user.Email,
		CreatedAt: now - 2, LastLoginAt: now - 1}
	f.session = model.Session{TokenHash: [32]byte{11}, CSRFSecret: [32]byte{12}, UserID: f.user.ID,
		CreatedAt: now - 1, ExpiresAt: now + 3600, LastSeenAt: now}
	f.token = model.AccessToken{TokenHash: [32]byte{21}, UserID: f.user.ID, Label: "app",
		Scopes: model.ScopeRead | model.ScopeWrite, CreatedAt: now - 1, LastUsedAt: now}
	f.text = model.UserBookText{UserBookID: f.book.ID, ReviewText: "review", PrivateNotes: "private", ContentWarningNote: "warning"}
	f.reason, f.note = "reason", "note"
	f.shelf = model.UserShelf{Slot: 63, Name: "Read later"}
	check(t, s.PutAuthIdentity(f.auth))
	check(t, s.PutSession(f.session))
	f.token = capture(s.PutAccessToken(f.token)).must(t)
	check(t, s.PutUserBookText(f.user.ID, f.text))
	check(t, s.PutReadThroughReason(f.user.ID, f.read.ID, f.reason))
	check(t, s.PutProgressNote(f.user.ID, f.log.ID, f.note))
	check(t, s.PutUserShelf(f.user.ID, f.shelf))
	f.job = capture(s.PutImportJob(f.user.ID, model.ImportJob{Source: model.ImportGoodreadsCSV,
		Status: model.ImportRunning, TotalRows: 1, CreatedAt: now - 300})).must(t)
	f.row = model.ImportRow{JobID: f.job.ID, UserID: f.user.ID, RawTitle: "title", RawAuthor: "author", RawISBN: "isbn",
		RawFormat: "format", RawStatus: "status", RawJSON: `{"row":0}`}
	check(t, s.PutImportRow(f.user.ID, f.row))
	return f
}

func (f layer2Fixture) verify(t *testing.T, s *Store) {
	t.Helper()
	verifyFixture(t, s, f.fixture)
	meta, ok := s.GetWorkMeta(f.work.ID)
	equal(t, ok, true)
	equal(t, meta, f.meta)
	identity, ok := s.FindAuthIdentity(f.auth.Provider, f.auth.SubjectID)
	equal(t, ok, true)
	equal(t, identity, f.auth)
	session, ok := s.GetSession(f.session.TokenHash, f.session.ExpiresAt-1)
	equal(t, ok, true)
	equal(t, session, f.session)
	token, ok := s.GetAccessToken(f.token.TokenHash)
	equal(t, ok, true)
	equal(t, token, f.token)
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		text, ok := v.BookText(f.book.ID)
		equal(t, ok, f.text != (model.UserBookText{}))
		equal(t, text, f.text)
		reason, ok := v.DNFReason(f.read.ID)
		equal(t, ok, f.reason != "")
		equal(t, reason, f.reason)
		note, ok := v.ProgressNote(f.log.ID)
		equal(t, ok, f.note != "")
		equal(t, note, f.note)
		equal(t, v.Shelves(), []model.UserShelf{f.shelf})
		var jobs []model.ImportJob
		v.ImportJobs(func(job model.ImportJob) bool { jobs = append(jobs, job); return true })
		equal(t, jobs, []model.ImportJob{f.job})
		var rows []model.ImportRow
		v.ImportRows(f.job.ID, func(row model.ImportRow) bool { rows = append(rows, row); return true })
		equal(t, rows, []model.ImportRow{f.row})
		return nil
	}))
}

func TestLayer2WireRecovery(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedLayer2(t, s)
	lsn := s.LSN()
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	equal(t, s.LSN(), lsn)
	f.verify(t, s)
	check(t, s.Compact())
	equal(t, s.walEnd, int64(0))

	f.user.Handle, f.user.Email = "renamed", "renamed@example.test"
	f.user = capture(s.UpdateUser(f.user)).must(t)
	f.auth.LastLoginAt++
	check(t, s.PutAuthIdentity(f.auth))
	oldSession := f.session.TokenHash
	check(t, s.DeleteSession(oldSession))
	f.session.TokenHash[0]++
	check(t, s.PutSession(f.session))
	f.token.RevokedAt = f.token.CreatedAt + 1
	check(t, s.RevokeAccessToken(f.user.ID, f.token.ID, f.token.RevokedAt))
	check(t, s.PutUserBookText(f.user.ID, model.UserBookText{UserBookID: f.book.ID}))
	f.text = model.UserBookText{}
	f.reason, f.note = "", "later note"
	check(t, s.PutReadThroughReason(f.user.ID, f.read.ID, f.reason))
	check(t, s.PutProgressNote(f.user.ID, f.log.ID, f.note))
	check(t, s.DeleteUserShelf(f.user.ID, f.shelf.Slot))
	f.shelf.Name, f.book.Shelves = "Reused", 0
	check(t, s.PutUserShelf(f.user.ID, f.shelf))
	f.job.Status, f.job.MatchedRows = model.ImportCompleted, 1
	f.job = capture(s.PutImportJob(f.user.ID, f.job)).must(t)
	f.row.Status, f.row.ResolvedWorkID, f.row.ResolvedEditionID = model.ImportRowMatched, f.work.ID, f.edition.ID
	check(t, s.PutImportRow(f.user.ID, model.ImportRow{JobID: f.job.ID, Status: f.row.Status,
		ResolvedWorkID: f.row.ResolvedWorkID, ResolvedEditionID: f.row.ResolvedEditionID}))
	f.meta.Description = "revised"
	check(t, s.PutWorkMeta(f.meta))
	f.meta.Classification.ReadingProfile = model.DemandDemanding | model.PacePropulsive
	f.work.ReadingProfile = f.meta.Classification.ReadingProfile
	check(t, s.PutClassification(f.work.ID, f.meta.Classification))
	lsn = s.LSN()
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	equal(t, s.LSN(), lsn)
	f.verify(t, s)
	_, ok := s.GetSession(oldSession, f.session.CreatedAt)
	equal(t, ok, false)
	_, ok = s.FindUserByEmail("alice@example.test")
	equal(t, ok, false)
}

func TestGroupCommitByteLimit(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedLayer2(t, s)
	wal := &countedWAL{walFile: s.wal}
	s.wal = wal
	large := strings.Repeat("x", maxGroupBytes/2+1)
	row := func(index uint32, raw string) *commitReq {
		return &commitReq{op: opImportRow, record: &model.ImportRow{UserID: f.user.ID, JobID: f.job.ID, RowIndex: index, RawJSON: raw}}
	}
	second := &model.User{Key: "new", Handle: "new", DisplayName: large}
	reqs := []*commitReq{row(1, large), {op: opUser, record: second}, row(2, strings.Repeat("y", maxGroupBytes)), row(3, "small")}
	lsn := s.LSN()
	for i := range reqs {
		start := s.walEnd
		equal(t, s.flushGroup(reqs[i:]), 1)
		check(t, reqs[i].err)
		if i == 0 {
			equal(t, second.ID, uint32(0))
		}
		if size := s.walEnd - start; (size > maxGroupBytes) != (i == 2) {
			t.Fatalf("batch %d has %d bytes", i, size)
		}
	}
	equal(t, second.ID, f.user.ID+1)
	equal(t, wal.writes, len(reqs))
	equal(t, wal.syncs, len(reqs))
	equal(t, s.LSN(), lsn+uint64(len(reqs)))
}

func TestGroupCommitColdDependencies(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedLayer2(t, s)
	// Each second write depends on the staged first write. Validate it again
	// after the prefix has reached disk and been published.
	applyPair := func(first, second commitReq) {
		t.Helper()
		reqs := []*commitReq{&first, &second}
		equal(t, s.flushGroup(reqs), 1)
		check(t, first.err)
		equal(t, s.flushGroup(reqs[1:]), 1)
		check(t, second.err)
	}
	newUser := f.user
	newUser.Email = "updated@example.test"
	applyPair(commitReq{op: opUpdateUser, record: &newUser},
		commitReq{op: opUser, record: &model.User{Key: "other", Handle: "other", Email: f.user.Email}})
	applyPair(commitReq{op: opDeleteUserSessions, record: &sessionDelete{user: f.user.ID}},
		commitReq{op: opSessionPut, record: &f.session})
	_, ok := s.GetSession(f.session.TokenHash, f.session.CreatedAt)
	equal(t, ok, true)
	updatedBook := f.book
	updatedBook.Rating = 1
	applyPair(commitReq{op: opBook, record: &updatedBook},
		commitReq{op: opDeleteUserShelf, record: &shelfRecord{f.user.ID, f.shelf}})
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		b, _ := v.GetBookByID(f.book.ID)
		equal(t, b.Shelves, uint64(0))
		equal(t, b.Rating, updatedBook.Rating)
		return nil
	}))
	job := model.ImportJob{UserID: f.user.ID, Source: model.ImportStoryGraphCSV}
	row := model.ImportRow{JobID: f.job.ID + 1, UserID: f.user.ID, RawJSON: "{}"}
	applyPair(commitReq{op: opImportJob, record: &job}, commitReq{op: opImportRow, record: &row})
	rowDelta := model.ImportRow{JobID: row.JobID, UserID: row.UserID, RowIndex: 1, Status: model.ImportRowSkipped}
	original := row
	original.RowIndex = rowDelta.RowIndex
	applyPair(commitReq{op: opImportRow, record: &original}, commitReq{op: opImportRow, record: &rowDelta})
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		v.ImportRows(row.JobID, func(got model.ImportRow) bool {
			if got.RowIndex == 1 {
				equal(t, got.RawJSON, row.RawJSON)
				equal(t, got.Status, rowDelta.Status)
			}
			return true
		})
		return nil
	}))

	// Moving a book to another work must serialize against allocating a new book on the released work.
	work2 := capture(s.PutWork(model.Work{Key: "work-2", Title: "Second Work"})).must(t)
	work3 := capture(s.PutWork(model.Work{Key: "work-3", Title: "Third Work"})).must(t)
	movable := capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: work2.ID})).must(t)
	movedBook := movable
	movedBook.WorkID = work3.ID
	reclaimedBook := model.UserBook{UserID: f.user.ID, WorkID: work2.ID}
	applyPair(commitReq{op: opBook, record: &movedBook},
		commitReq{op: opBook, record: &reclaimedBook})
	equal(t, reclaimedBook.ID, movable.ID+1)

	// A staged read must serialize before a tagged progress log referencing its allocated ID.
	newRead := model.ReadThrough{UserID: f.user.ID, UserBookID: reclaimedBook.ID, WorkID: reclaimedBook.WorkID}
	nextReadID := f.read.ID + 1
	taggedLog := logRecord{
		ProgressLog: model.ProgressLog{ReadThroughID: nextReadID, LoggedAt: 100, Unit: model.UnitPages, Value: 12},
		user:        f.user.ID,
	}
	applyPair(commitReq{op: opRead, record: &newRead},
		commitReq{op: opLog, record: &taggedLog})
	equal(t, newRead.ID, nextReadID)
	equal(t, taggedLog.ReadThroughID, nextReadID)

	// Two different users simultaneously allocating local smart-shelf ID 1 must batch together.
	bob := capture(s.CreateUser(model.User{Key: "smart-bob", Handle: "smart-bob"})).must(t)
	sAlice := smartShelfRecord{user: f.user.ID, shelf: model.SmartShelf{Name: "Alice First", ShelfSlot: -1}}
	sBob := smartShelfRecord{user: bob.ID, shelf: model.SmartShelf{Name: "Bob First", ShelfSlot: -1}}
	pair := []*commitReq{
		{op: opSmartShelf, record: &sAlice},
		{op: opSmartShelf, record: &sBob},
	}
	equal(t, s.flushGroup(pair), 2)
	check(t, pair[0].err)
	check(t, pair[1].err)
	equal(t, sAlice.shelf.ID, uint32(1))
	equal(t, sBob.shelf.ID, uint32(1))
}

func TestConcurrentColdGroupCommitAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedLayer2(t, s)
	b := capture(s.CreateUser(model.User{Key: "bob", Handle: "Bob"})).must(t).ID
	const writers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, writers*9+2)
	conflicts := make(chan error, 6)
	run := func(fn func()) {
		wg.Go(func() { <-start; fn() })
	}
	for i := 1; i <= writers; i++ {
		run(func() {
			name := fmt.Sprintf("name%d", i)
			session := f.session
			session.TokenHash[1] = byte(i)
			errs <- s.PutSession(session)
			s.TouchSession(session.TokenHash, session.LastSeenAt+1)
			s.TouchAccessToken(f.token.TokenHash, f.token.LastUsedAt+1)
			errs <- s.ViewLibrary(f.user.ID, func(v LibraryView) error {
				if _, ok := v.GetBookByID(f.book.ID); !ok {
					return ErrNotFound
				}
				if _, ok := s.GetAccessToken(f.token.TokenHash); !ok {
					return ErrNotFound
				}
				if _, ok := s.GetWork(f.work.ID); !ok {
					return ErrNotFound
				}
				return nil
			})
			errs <- s.PutAuthIdentity(model.AuthIdentity{Provider: "oidc", SubjectID: name, UserID: f.user.ID})
			errs <- s.PutUserShelf(f.user.ID, model.UserShelf{Slot: uint8(i), Name: name})
			errs <- s.PutUserBookText(f.user.ID, model.UserBookText{UserBookID: f.book.ID, ReviewText: name})
			errs <- s.PutImportRow(f.user.ID, model.ImportRow{JobID: f.job.ID, RowIndex: uint32(i), RawJSON: name})
			work, err := s.PutWork(model.Work{Title: name, Key: name})
			errs <- err
			if err == nil {
				errs <- s.PutWorkMeta(model.WorkMeta{WorkID: work.ID, Description: name})
				errs <- s.PutClassification(work.ID, f.meta.Classification)
			}
		})
	}
	for i, user := range []uint32{f.user.ID, b} {
		run(func() {
			conflicts <- s.PutAuthIdentity(model.AuthIdentity{UserID: user, Provider: "oidc", SubjectID: "contested"})
			slot := uint8(61 + i)
			conflicts <- s.PutUserShelf(f.user.ID, model.UserShelf{Slot: slot, Name: "Contested"})
			_, err := s.PutAccessToken(model.AccessToken{UserID: user, TokenHash: [32]byte{99}, Scopes: model.ScopeRead})
			conflicts <- err
		})
	}
	run(func() {
		for range 2 {
			errs <- s.Compact()
		}
	})
	close(start)
	wg.Wait()
	close(errs)
	close(conflicts)
	for err := range errs {
		check(t, err)
	}
	count := 0
	for err := range conflicts {
		if err != nil {
			expect(t, err, ErrConflict)
			count++
		}
	}
	equal(t, count, 3)
	lsn := s.LSN()
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	equal(t, s.LSN(), lsn)
	equal(t, len(s.sessions), writers+1)
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		equal(t, len(v.Shelves()), writers+2)
		var n uint32
		v.ImportRows(f.job.ID, func(got model.ImportRow) bool {
			equal(t, got.RowIndex, n)
			n++
			return true
		})
		equal(t, n, uint32(writers+1))
		_, ok := v.BookText(f.book.ID)
		equal(t, ok, true)
		return nil
	}))
}
