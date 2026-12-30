package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func testHash32(tag string) [32]byte {
	return sha256.Sum256([]byte(tag))
}

func TestPhase4CatalogRevisionAndBootID(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	boot1 := s.ServerBootID()
	if boot1 == [16]byte{} {
		t.Fatal("ServerBootID is zero")
	}
	equal(t, s.CatalogRevision(), uint64(0))

	w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	rev1 := s.CatalogRevision()
	if rev1 != 1 {
		t.Fatalf("CatalogRevision after PutWork = %d, want 1", rev1)
	}
	_ = capture(s.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatPrint, ISBN13: "9780441172719"})).must(t)
	if got := s.CatalogRevision(); got != 2 {
		t.Fatalf("CatalogRevision after PutEdition = %d, want 2", got)
	}
	check(t, s.PutWorkMeta(model.WorkMeta{WorkID: w.ID, Subtitle: "Book One"}))
	if got := s.CatalogRevision(); got != 3 {
		t.Fatalf("CatalogRevision after PutWorkMeta = %d, want 3", got)
	}
	check(t, s.PutClassification(w.ID, model.Classification{
		ReadingProfile: model.DemandAccessible | model.PaceUnhurried,
		ToneMask:       model.ToneAtmospheric,
		Source:         model.ClassificationCurated,
	}))
	if got := s.CatalogRevision(); got != 4 {
		t.Fatalf("CatalogRevision after PutClassification = %d, want 4", got)
	}
	check(t, s.Close())

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	boot2 := s2.ServerBootID()
	if boot2 == [16]byte{} || boot2 == boot1 {
		t.Fatalf("ServerBootID did not rotate across Open: %x vs %x", boot1, boot2)
	}
}

func TestPhase4ReservedHandleRejection(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	for _, bad := range []string{"~deleted-1", "~DELETED-99", "  ~deleted-abc "} {
		_, err := s.CreateUser(model.User{Key: "k_" + bad, Handle: bad, CreatedAt: 100})
		expect(t, err, ErrInvalid)
	}

	u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: 100})).must(t)
	for _, bad := range []string{"~deleted-1", "~DELETED-2", " ~deleted-0 "} {
		upd := u
		upd.Handle = bad
		_, err := s.UpdateUser(upd)
		expect(t, err, ErrInvalid)
	}
	// Ordinary UpdateUser must reject setting Erased/ErasedAt.
	upd := u
	upd.Erased = true
	upd.ErasedAt = 200
	upd.Handle = model.ErasedHandle(u.ID)
	_, err := s.UpdateUser(upd)
	expect(t, err, ErrInvalid)
	check(t, s.VerifyInvariants())
}

func TestPhase4DeleteAuthIdentityAndScrubAccessToken(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", Email: "alice@example.com", CreatedAt: 100})).must(t)

	// AuthIdentity delete.
	id1 := model.AuthIdentity{Provider: "github", SubjectID: "gh-1", UserID: u.ID, ProviderEmail: "a@gh", CreatedAt: 101}
	id2 := model.AuthIdentity{Provider: "google", SubjectID: "go-1", UserID: u.ID, ProviderEmail: "a@go", CreatedAt: 102}
	check(t, s.PutAuthIdentity(id1))
	check(t, s.PutAuthIdentity(id2))
	check(t, s.DeleteAuthIdentity("github", "gh-1"))
	if _, ok := s.FindAuthIdentity("github", "gh-1"); ok {
		t.Fatal("deleted identity still present")
	}
	if _, ok := s.FindAuthIdentity("google", "go-1"); !ok {
		t.Fatal("surviving identity missing")
	}
	expect(t, s.DeleteAuthIdentity("github", "gh-1"), ErrNotFound)

	// AccessToken with ScopeShare + Touch + Scrub preserving dense slot.
	h1 := testHash32("tok-1")
	h2 := testHash32("tok-2")
	t1 := capture(s.PutAccessToken(model.AccessToken{
		TokenHash: h1,
		UserID:    u.ID,
		Label:     "share-cli",
		Scopes:    model.ScopeRead | model.ScopeShare,
		CreatedAt: 110,
	})).must(t)
	t2 := capture(s.PutAccessToken(model.AccessToken{
		TokenHash: h2,
		UserID:    u.ID,
		Label:     "write-cli",
		Scopes:    model.ScopeWrite,
		CreatedAt: 111,
	})).must(t)
	equal(t, t1.ID, uint32(1))
	equal(t, t2.ID, uint32(2))

	s.TouchAccessToken(h1, 500)
	got1, ok := s.GetAccessToken(h1)
	if !ok || got1.LastUsedAt != 500 || got1.Scopes != (model.ScopeRead|model.ScopeShare) {
		t.Fatalf("unexpected token 1 before scrub: %+v ok=%v", got1, ok)
	}

	// Scrub token 1.
	check(t, s.ScrubAccessToken(u.ID, t1.ID, 600))
	if _, ok := s.GetAccessToken(h1); ok {
		t.Fatal("scrubbed token still resolvable by old hash")
	}
	if _, ok := s.GetAccessToken([32]byte{}); ok {
		t.Fatal("zero hash resolved to scrubbed token")
	}
	list := s.ListAccessTokens(u.ID)
	equal(t, len(list), 2)
	if !list[0].IsScrubbed() || list[0].RevokedAt != 600 || list[0].LastUsedAt != 0 || list[0].Label != "" {
		t.Fatalf("token 1 not properly scrubbed: %+v", list[0])
	}
	// Reject ordinary updates / revocations against scrubbed tombstone.
	_, err := s.PutAccessToken(model.AccessToken{
		ID:        t1.ID,
		TokenHash: testHash32("tok-1-resurrect"),
		UserID:    u.ID,
		Label:     "resurrect",
		Scopes:    model.ScopeRead,
		CreatedAt: 110,
	})
	expect(t, err, ErrInvalid)
	expect(t, s.RevokeAccessToken(u.ID, t1.ID, 700), ErrInvalid)

	// Surviving token 2 remains intact and dense IDs continue at 3.
	if _, ok := s.GetAccessToken(h2); !ok {
		t.Fatal("token 2 lost after scrubbing token 1")
	}
	t3 := capture(s.PutAccessToken(model.AccessToken{
		TokenHash: testHash32("tok-3"),
		UserID:    u.ID,
		Label:     "third",
		Scopes:    model.ScopeShare,
		CreatedAt: 120,
	})).must(t)
	equal(t, t3.ID, uint32(3))

	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// Verify WAL replay before compact.
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, s2.VerifyInvariants())
	if _, ok := s2.FindAuthIdentity("github", "gh-1"); ok {
		t.Fatal("deleted identity resurrected after WAL replay")
	}
	if _, ok := s2.GetAccessToken(h1); ok {
		t.Fatal("scrubbed token resurrected after WAL replay")
	}
	check(t, s2.Compact())
	check(t, s2.VerifyInvariants())
	check(t, s2.Close())

	// Verify after compact + reopen.
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
	s3 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s3.Close()) }()
	check(t, s3.VerifyInvariants())
	list3 := s3.ListAccessTokens(u.ID)
	equal(t, len(list3), 3)
	if !list3[0].IsScrubbed() || list3[0].ID != 1 {
		t.Fatalf("scrubbed dense slot lost after compact: %+v", list3[0])
	}
}

func TestPhase4ShareLinkCRUDRegenerateExpiryAndQuotas(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: 100})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", CreatedAt: 100})).must(t)

	now := time.Now().Unix()
	h1 := testHash32("share-1")
	l1 := capture(s.PutShareLink(model.ShareLink{
		TokenHash:  h1,
		UserID:     u1.ID,
		Kind:       model.ShareKindWrapYear,
		Year:       2025,
		Title:      "My 2025 Wrap",
		ShowHandle: true,
		CreatedAt:  now,
		ExpiresAt:  now + 3600,
	}, now)).must(t)
	equal(t, l1.ID, uint32(1))
	equal(t, l1.Rev, uint32(1))

	got, ok := s.LookupShareLink(h1, now+10)
	if !ok || got.ID != l1.ID || got.Title != "My 2025 Wrap" {
		t.Fatalf("LookupShareLink failed: %+v ok=%v", got, ok)
	}
	if _, ok := s.LookupShareLink(h1, now+3600); ok {
		t.Fatal("expired share link should not be returned by LookupShareLink")
	}

	// Atomic RegenerateShareLink: single LSN bump, old hash gone, new hash valid, Rev == 2.
	lsnBefore := s.LSN()
	h1New := testHash32("share-1-regen")
	regen := capture(s.RegenerateShareLink(u1.ID, l1.ID, h1New, now+10)).must(t)
	equal(t, s.LSN(), lsnBefore+1)
	equal(t, regen.Rev, uint32(2))
	equal(t, regen.TokenHash, h1New)
	if _, ok := s.LookupShareLink(h1, now+10); ok {
		t.Fatal("old share hash still valid after regenerate")
	}
	if got, ok := s.LookupShareLink(h1New, now+10); !ok || got.Rev != 2 {
		t.Fatalf("new share hash invalid after regenerate: %+v ok=%v", got, ok)
	}
	// Wrong owner forbidden.
	expect(t, capture(s.RegenerateShareLink(u2.ID, l1.ID, testHash32("steal"), now+10)).err, ErrForbidden)
	expect(t, s.DeleteShareLink(u2.ID, l1.ID), ErrForbidden)
	// Management API rejects id == 0.
	expect(t, s.DeleteShareLink(u1.ID, 0), ErrInvalid)

	// Fill remaining 15 slots for u1 (total 16), with one expiring soon.
	for i := 2; i <= model.MaxUserShareLinks; i++ {
		exp := int64(0)
		if i == 2 {
			exp = now + 50
		}
		_ = capture(s.PutShareLink(model.ShareLink{
			TokenHash: testHash32(fmt.Sprintf("u1-link-%d", i)),
			UserID:    u1.ID,
			Kind:      model.ShareKindFavorites,
			CreatedAt: now,
			ExpiresAt: exp,
		}, now)).must(t)
	}
	// 17th link at `now` rejected by MaxUserShareLinks.
	_, err := s.PutShareLink(model.ShareLink{
		TokenHash: testHash32("u1-link-17"),
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: now,
	}, now)
	expect(t, err, ErrConflict)

	// Advancing clock past link 2's expiry prunes it and admits link 17 atomically!
	l17 := capture(s.PutShareLink(model.ShareLink{
		TokenHash: testHash32("u1-link-17"),
		UserID:    u1.ID,
		Kind:      model.ShareKindWrapMonth,
		Year:      2025,
		Month:     6,
		CreatedAt: now + 60,
	}, now+60)).must(t)
	equal(t, l17.ID, uint32(17))
	equal(t, len(s.ListShareLinks(u1.ID, now+60)), model.MaxUserShareLinks)

	// Delete one link, compact, verify persistence & monotonic shareLinkSeq across restart.
	check(t, s.DeleteShareLink(u1.ID, l1.ID))
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	check(t, s2.VerifyInvariants())
	if _, ok := s2.LookupShareLink(h1New, now+60); ok {
		t.Fatal("deleted share link resurrected after reopen")
	}
	l18 := capture(s2.PutShareLink(model.ShareLink{
		TokenHash: testHash32("u1-link-18"),
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: now + 70,
	}, now+70)).must(t)
	equal(t, l18.ID, uint32(18))
	check(t, s2.VerifyInvariants())
}

func TestPhase4ShareLinkConcurrentUserAndGlobalCapRaces(t *testing.T) {
	// 1. Concurrent per-user cap race with sync groupCommit enabled.
	t.Run("user_cap_race", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: false})).must(t)
		defer func() { check(t, s.Close()) }()
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: 100})).must(t)
		now := time.Now().Unix()

		const workers = 32
		var okCount atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, err := s.PutShareLink(model.ShareLink{
					TokenHash: testHash32(fmt.Sprintf("race-u-%d", idx)),
					UserID:    u.ID,
					Kind:      model.ShareKindFavorites,
					CreatedAt: now,
				}, now)
				if err == nil {
					okCount.Add(1)
				} else if !errors.Is(err, ErrConflict) {
					t.Errorf("unexpected error: %v", err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		equal(t, int(okCount.Load()), model.MaxUserShareLinks)
		equal(t, len(s.ListShareLinks(u.ID, now)), model.MaxUserShareLinks)
		check(t, s.VerifyInvariants())
	})

	// 2. Concurrent global 10,000 cap race (9,990 seeded + 32 goroutines racing for last 10 slots).
	t.Run("global_cap_race", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		now := time.Now().Unix()
		const preSeed = model.MaxGlobalShareLinks - 10
		const numUsers = (preSeed / model.MaxUserShareLinks) + 5
		users := make([]uint32, 0, numUsers)
		for i := range numUsers {
			u := capture(s.CreateUser(model.User{
				Key:       fmt.Sprintf("u-%d", i),
				Handle:    fmt.Sprintf("user_%d", i),
				CreatedAt: now,
			})).must(t)
			users = append(users, u.ID)
		}
		seeded := 0
		for _, uid := range users {
			for j := 0; j < model.MaxUserShareLinks && seeded < preSeed; j++ {
				var h [32]byte
				binary.LittleEndian.PutUint64(h[:8], uint64(seeded+1))
				_ = capture(s.PutShareLink(model.ShareLink{
					TokenHash: h,
					UserID:    uid,
					Kind:      model.ShareKindFavorites,
					CreatedAt: now,
				}, now)).must(t)
				seeded++
			}
		}
		check(t, s.Compact())
		check(t, s.Close())

		// Reopen with groupCommit enabled (DisableSync: false) and race 32 goroutines for the final 10 slots.
		s2 := capture(Open(dir, Options{DisableSync: false})).must(t)
		defer func() { check(t, s2.Close()) }()
		const racers = 32
		raceUsers := users[len(users)-4:] // fresh users with 0 links each
		var okCount atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range racers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				uid := raceUsers[idx%len(raceUsers)]
				var h [32]byte
				binary.LittleEndian.PutUint64(h[:8], uint64(1_000_000+idx))
				_, err := s2.PutShareLink(model.ShareLink{
					TokenHash: h,
					UserID:    uid,
					Kind:      model.ShareKindFavorites,
					CreatedAt: now,
				}, now)
				if err == nil {
					okCount.Add(1)
				} else if !errors.Is(err, ErrConflict) {
					t.Errorf("unexpected error in global cap race: %v", err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		equal(t, int(okCount.Load()), 10)
		s2.accountsMu.RLock()
		totalLinks := len(s2.shareLinks)
		s2.accountsMu.RUnlock()
		equal(t, totalLinks, model.MaxGlobalShareLinks)
		check(t, s2.VerifyInvariants())
	})
}

func populateUserFullState(t *testing.T, s *Store, w model.Work, key, handle, email string, now int64) (model.User, model.UserBook, model.ReadThrough, model.ProgressLog, model.ImportJob, [32]byte, [32]byte, [32]byte) {
	t.Helper()
	_, err := s.TOTPKey()
	check(t, err)
	u := capture(s.CreateUser(model.User{
		Key:           key,
		Handle:        handle,
		DisplayName:   "Display " + handle,
		Email:         email,
		EmailVerified: true,
		PasswordHash:  []byte("hashed-pw"),
		TOTPSecretEnc: []byte("sealed-totp"),
		YearlyGoals:   []model.YearlyGoal{{Year: 2025, Books: 24}},
		CreatedAt:     now,
	})).must(t)
	check(t, s.PutAuthIdentity(model.AuthIdentity{
		Provider: "github", SubjectID: "sub-" + handle, UserID: u.ID, ProviderEmail: email, CreatedAt: now,
	}))
	sessHash := testHash32("sess-" + handle)
	check(t, s.PutSession(model.Session{
		TokenHash: sessHash, UserID: u.ID, CSRFSecret: testHash32("csrf-" + handle), CreatedAt: now, ExpiresAt: now + 86400,
	}))
	tokHash := testHash32("tok-" + handle)
	_ = capture(s.PutAccessToken(model.AccessToken{
		TokenHash: tokHash, UserID: u.ID, Label: "cli-" + handle, Scopes: model.ScopeRead | model.ScopeShare, CreatedAt: now,
	})).must(t)
	s.TouchAccessToken(tokHash, now+5)
	shareHash := testHash32("share-" + handle)
	_ = capture(s.PutShareLink(model.ShareLink{
		TokenHash: shareHash, UserID: u.ID, Kind: model.ShareKindFavorites, Title: "Favs", CreatedAt: now,
	}, now)).must(t)

	b := capture(s.PutUserBook(u.ID, model.UserBook{
		UserID: u.ID, WorkID: w.ID, Status: model.StatusReading, AddedAt: now, UpdatedAt: now,
	})).must(t)
	check(t, s.PutUserBookText(u.ID, model.UserBookText{UserBookID: b.ID, ReviewText: "great", PrivateNotes: "secret"}))
	r := capture(s.PutReadThrough(u.ID, model.ReadThrough{
		UserBookID: b.ID, UserID: u.ID, WorkID: w.ID, Outcome: model.OutcomeInProgress,
	})).must(t)
	l := capture(s.AppendProgress(u.ID, model.ProgressLog{
		ReadThroughID: r.ID, LoggedAt: now, Unit: model.UnitPages, Value: 42,
	})).must(t)
	check(t, s.PutProgressNoteRecord(u.ID, l.ID, model.ProgressNote{Text: "note", Kind: model.NoteThought}))
	j := capture(s.PutImportJob(u.ID, model.ImportJob{
		UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now,
	})).must(t)
	check(t, s.PutImportRow(u.ID, model.ImportRow{
		JobID: j.ID, RowIndex: 1, UserID: u.ID, Status: model.ImportRowMatched, RawTitle: "Dune", ResolvedWorkID: w.ID,
	}))
	return u, b, r, l, j, sessHash, tokHash, shareHash
}

func TestPhase4EraseUserAtomicityConservationPhysicalUnlinkAndBarrier(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	_, err := s.TOTPKey()
	check(t, err)

	now := time.Now().Unix()
	w1 := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "w2", Title: "Hyperion", Authors: []string{"Dan Simmons"}})).must(t)

	// Create 4 users across distinct states:
	// u1: compacted & cold before erasure
	// u2: hot-dirty (written after compact) before erasure
	// u3: evicted dirty to activeGens (never compacted) before erasure
	// u4: surviving live user
	u1, b1, r1, l1, j1, sess1, tok1, share1 := populateUserFullState(t, s, w1, "k1", "alice", "alice@example.com", now)
	u2, _, _, _, _, _, _, _ := populateUserFullState(t, s, w1, "k2", "bob", "bob@example.com", now)
	u4, _, _, _, _, sess4, tok4, share4 := populateUserFullState(t, s, w1, "k4", "dave", "dave@example.com", now)

	// Compact #1 -> writes PZU1 for u1, u2, u4.
	check(t, s.Compact())
	u1Gen := s.currentGens[u1.ID].gen
	if u1Gen == 0 {
		t.Fatal("expected PZU1 gen for u1 after compact")
	}
	u1GenPath := userGenPath(dir, u1.ID, u1Gen)
	if _, err := os.Stat(u1GenPath); err != nil {
		t.Fatalf("u1 PZU1 file missing before erasure: %v", err)
	}

	// Reopen so u1 is cold!
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: false})).must(t)
	equal(t, s.libs[u1.ID].state, stateCold)

	// Make u2 hot-dirty with an additional book/read/log/job.
	b2Extra := capture(s.PutUserBook(u2.ID, model.UserBook{
		UserID: u2.ID, WorkID: w2.ID, Status: model.StatusFinished, AddedAt: now, UpdatedAt: now,
	})).must(t)
	_ = b2Extra

	// Create u3 and flush+evict it cleanly to activeGens WITHOUT compacting!
	u3, _, _, _, _, _, _, _ := populateUserFullState(t, s, w2, "k3", "carol", "carol@example.com", now)
	_, err = s.flushSlot(s.libs[u3.ID], false, true, false, true)
	check(t, err)
	equal(t, s.libs[u3.ID].state, stateCold)

	// Erase u1 (cold) in ONE atomic WAL frame!
	lsnBefore := s.LSN()
	check(t, s.EraseUser(u1.ID, now+100))
	equal(t, s.LSN(), lsnBefore+1)

	// Verify erasure.barrier was durably persisted.
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	check(t, err)
	if !hasBarrier || barrierLSN != lsnBefore+1 {
		t.Fatalf("erasure.barrier = (%d, %v), want (%d, true)", barrierLSN, hasBarrier, lsnBefore+1)
	}

	// Verify u1 tombstone and zero leaked auth/session/share/library state.
	gotU1, ok := s.GetUser(u1.ID)
	if !ok || !gotU1.Erased || gotU1.ErasedAt != now+100 || gotU1.Handle != model.ErasedHandle(u1.ID) || gotU1.Key != "k1" ||
		gotU1.Email != "" || gotU1.DisplayName != "" || len(gotU1.PasswordHash) != 0 || len(gotU1.TOTPSecretEnc) != 0 || len(gotU1.YearlyGoals) != 0 {
		t.Fatalf("unexpected u1 tombstone: %+v", gotU1)
	}
	if _, ok := s.FindUserByHandle("alice"); ok {
		t.Fatal("erased handle still resolvable")
	}
	if _, ok := s.FindUserByHandle(model.ErasedHandle(u1.ID)); ok {
		t.Fatal("reserved erased handle should not resolve in live handle lookup")
	}
	if _, ok := s.FindUserByEmail("alice@example.com"); ok {
		t.Fatal("erased email still resolvable")
	}
	if _, ok := s.FindAuthIdentity("github", "sub-alice"); ok {
		t.Fatal("erased OAuth identity still present")
	}
	if _, ok := s.GetSession(sess1, now+100); ok {
		t.Fatal("erased session still active")
	}
	if _, ok := s.GetAccessToken(tok1); ok {
		t.Fatal("erased access token still active")
	}
	if _, ok := s.LookupShareLink(share1, now+100); ok {
		t.Fatal("erased share link still active")
	}
	if s.UserLibraryVersion(u1.ID) != 0 {
		t.Fatal("erased user library version should be 0")
	}

	// Terminal erased-owner rejection across ALL write & read methods (must NOT hang/retry!).
	expect(t, s.ViewLibrary(u1.ID, func(LibraryView) error { return nil }), ErrNotFound)
	expect(t, capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w2.ID, Status: model.StatusTBR})).err, ErrNotFound)
	expect(t, capture(s.PutUserBooks(u1.ID, []model.UserBook{{WorkID: w2.ID, Status: model.StatusTBR}})).err, ErrNotFound)
	expect(t, capture(s.CommitUserBookBundle(u1.ID, UserBookBundle{Books: []model.UserBook{{WorkID: w2.ID, Status: model.StatusTBR}}})).err, ErrNotFound)
	expect(t, capture(s.PutReadThrough(u1.ID, model.ReadThrough{UserBookID: b1.ID, WorkID: w1.ID})).err, ErrNotFound)
	expect(t, capture(s.AppendProgress(u1.ID, model.ProgressLog{ReadThroughID: r1.ID, Unit: model.UnitPages, Value: 1})).err, ErrNotFound)
	expect(t, s.PutUserBookText(u1.ID, model.UserBookText{UserBookID: b1.ID, ReviewText: "x"}), ErrNotFound)
	expect(t, s.PutReadThroughReason(u1.ID, r1.ID, "x"), ErrNotFound)
	expect(t, s.PutProgressNoteRecord(u1.ID, l1.ID, model.ProgressNote{Text: "x"}), ErrNotFound)
	expect(t, s.PutUserShelf(u1.ID, model.UserShelf{Slot: 0, Name: "s"}), ErrNotFound)
	expect(t, capture(s.PutSmartShelf(u1.ID, model.SmartShelf{Name: "s", ShelfSlot: -1})).err, ErrNotFound)
	expect(t, capture(s.PutImportJob(u1.ID, model.ImportJob{Source: model.ImportGoodreadsCSV, Status: model.ImportPending})).err, ErrNotFound)
	expect(t, s.PutImportRow(u1.ID, model.ImportRow{JobID: j1.ID, RowIndex: 2, Status: model.ImportRowMatched, ResolvedWorkID: w1.ID}), ErrNotFound)
	expect(t, s.PutAuthIdentity(model.AuthIdentity{Provider: "github", SubjectID: "new", UserID: u1.ID}), ErrNotFound)
	expect(t, s.PutSession(model.Session{TokenHash: testHash32("s-new"), UserID: u1.ID, CSRFSecret: testHash32("c-new"), CreatedAt: now, ExpiresAt: now + 100}), ErrNotFound)
	expect(t, capture(s.PutAccessToken(model.AccessToken{TokenHash: testHash32("t-new"), UserID: u1.ID, Scopes: model.ScopeRead})).err, ErrNotFound)
	expect(t, s.RevokeAccessToken(u1.ID, 1, now+200), ErrNotFound)
	expect(t, s.ScrubAccessToken(u1.ID, 1, now+200), ErrNotFound)
	expect(t, capture(s.PutShareLink(model.ShareLink{TokenHash: testHash32("sh-new"), UserID: u1.ID, Kind: model.ShareKindFavorites, CreatedAt: now}, now)).err, ErrNotFound)
	expect(t, capture(s.UpdateUser(model.User{ID: u1.ID, Handle: "alice2", Erased: false})).err, ErrNotFound)
	expect(t, s.EraseUser(u1.ID, now+200), ErrNotFound)

	// Erase u2 (hot-dirty) and u3 (evicted to activeGens without compact)!
	check(t, s.EraseUser(u2.ID, now+101))
	check(t, s.EraseUser(u3.ID, now+102))

	// Verify active import users no longer includes erased users (only u4 remains).
	equal(t, s.ActiveImportUsers(), []uint32{u4.ID})

	// VerifyInvariants() with erased users at first, middle, and second-to-last slots (must NOT infinite loop!).
	check(t, s.VerifyInvariants())

	// VerifyBackup BEFORE Compact (snapshot.bin still has pre-erasure currentGens for u1 & u2, WAL has opEraseUser!).
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)

	// Verify reopen replays opEraseUser deterministically with exact sum + erased == max.
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: false})).must(t)
	check(t, s.VerifyInvariants())

	// 2x CompactForce() (2nd on idle WAL!) must remove pre-erasure snapshot.prev.bin AND physically unlink u1's PZU1 file!
	check(t, s.CompactForce())
	if _, err := os.Stat(filepath.Join(dir, "snapshot.prev.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-erasure snapshot.prev.bin should have been removed by CompactForce, err=%v", err)
	}
	check(t, s.CompactForce()) // 2nd forced compaction on idle WAL
	if _, err := os.Stat(u1GenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("erased user PZU1 file %q was not physically unlinked, err=%v", u1GenPath, err)
	}
	equal(t, s.WALBytes(), int64(0))

	// Surviving u4 must remain completely intact!
	if _, ok := s.GetSession(sess4, now+200); !ok {
		t.Fatal("surviving user session lost")
	}
	if _, ok := s.GetAccessToken(tok4); !ok {
		t.Fatal("surviving user token lost")
	}
	if _, ok := s.LookupShareLink(share4, now+200); !ok {
		t.Fatal("surviving user share link lost")
	}
	check(t, s.ViewLibrary(u4.ID, func(v LibraryView) error {
		if _, ok := v.GetBook(w1.ID); !ok {
			t.Fatal("surviving user book lost")
		}
		return nil
	}))
	check(t, s.VerifyInvariants())

	// Hot Backup + VerifyBackup + VerifyBackupStructural after erasure & compact!
	bakDir := filepath.Join(t.TempDir(), "backup")
	check(t, s.Backup(bakDir))
	check(t, s.Close())

	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
	check(t, capture(VerifyBackup(bakDir)).err)
	check(t, capture(VerifyBackupStructural(bakDir)).err)
}

func TestPhase4ErasureBarrierDefeatsSnapshotPrevSalvageResurrection(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	now := time.Now().Unix()
	w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	u1, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k1", "alice", "alice@example.com", now)
	check(t, s.Compact()) // snapshot #1 (LSN A, has u1)

	// Write a second checkpoint so snapshot.prev.bin (LSN A) and snapshot.bin (LSN B) both exist pre-erasure.
	_ = capture(s.CreateUser(model.User{Key: "k2", Handle: "bob", CreatedAt: now})).must(t)
	check(t, s.Compact()) // snapshot.prev.bin = LSN A, snapshot.bin = LSN B

	// Now erase u1 at LSN C -> writes erasure.barrier with LSN C.
	check(t, s.EraseUser(u1.ID, now+10))
	eraseLSN := s.LSN()
	check(t, s.Close())

	// Case A: Corrupt snapshot.bin AND truncate WAL so only pre-erasure snapshot.prev.bin (LSN A < C) remains!
	// SalvageDir MUST REFUSE to fall back to snapshot.prev.bin (no resurrection!).
	corruptDir := t.TempDir()
	copyStoreDir(t, dir, corruptDir)
	check(t, os.WriteFile(filepath.Join(corruptDir, "snapshot.bin"), []byte("corrupt-snap"), 0600))
	check(t, os.Truncate(filepath.Join(corruptDir, "wal.log"), 0))
	_, err := SalvageDir(corruptDir, filepath.Join(t.TempDir(), "salvaged"))
	expect(t, err, ErrCorrupt)

	// Case B: Keep intact pre-erasure snapshot.bin (LSN B < C), truncate WAL so erasure is dropped ->
	// Open, VerifyBackup, VerifyBackupStructural, and SalvageDir MUST ALL fail closed!
	truncWALDir := t.TempDir()
	copyStoreDir(t, dir, truncWALDir)
	check(t, os.Truncate(filepath.Join(truncWALDir, "wal.log"), 0))
	expect(t, capture(Open(truncWALDir, Options{DisableSync: true})).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(truncWALDir)).err, ErrCorrupt)
	expect(t, capture(VerifyBackupStructural(truncWALDir)).err, ErrCorrupt)
	_, err = SalvageDir(truncWALDir, filepath.Join(t.TempDir(), "salvaged-trunc"))
	expect(t, err, ErrCorrupt)

	// Case C: Corrupt erasure.barrier itself -> fails closed with ErrCorrupt.
	badBarrierDir := t.TempDir()
	copyStoreDir(t, dir, badBarrierDir)
	check(t, os.WriteFile(filepath.Join(badBarrierDir, erasureBarrierFile), []byte("bad"), 0600))
	expect(t, capture(Open(badBarrierDir, Options{DisableSync: true})).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(badBarrierDir)).err, ErrCorrupt)
	expect(t, capture(VerifyBackupStructural(badBarrierDir)).err, ErrCorrupt)
	_, err = SalvageDir(badBarrierDir, filepath.Join(t.TempDir(), "salvaged-badbar"))
	expect(t, err, ErrCorrupt)

	// Case D: After 2 post-erasure compactions (both snapshot.bin and snapshot.prev.bin have LSN >= eraseLSN),
	// corrupting snapshot.bin allows safe fallback to post-erasure snapshot.prev.bin!
	s2 := capture(Open(dir, Options{DisableSync: false})).must(t)
	check(t, s2.CompactForce()) // snap #1 post-erasure (removes pre-erasure prev)
	_ = capture(s2.CreateUser(model.User{Key: "k3", Handle: "carol", CreatedAt: now})).must(t)
	check(t, s2.CompactForce()) // prev = post-erasure #1 (>= eraseLSN), current = post-erasure #2
	check(t, s2.Close())

	safeFallbackDir := t.TempDir()
	copyStoreDir(t, dir, safeFallbackDir)
	check(t, os.WriteFile(filepath.Join(safeFallbackDir, "snapshot.bin"), []byte("corrupt-cur"), 0600))
	salvagedDest := filepath.Join(t.TempDir(), "salvaged-safe")
	rep, err := SalvageDir(safeFallbackDir, salvagedDest)
	check(t, err)
	if !rep.UsedPrevSnapshot || rep.RecoveredLSN < eraseLSN {
		t.Fatalf("unexpected salvage report: %+v (eraseLSN=%d)", rep, eraseLSN)
	}
	s3 := capture(Open(salvagedDest, Options{DisableSync: true})).must(t)
	defer func() { check(t, s3.Close()) }()
	gotU1, ok := s3.GetUser(u1.ID)
	if !ok || !gotU1.Erased {
		t.Fatalf("u1 was resurrected on post-erasure fallback: %+v", gotU1)
	}
	check(t, s3.VerifyInvariants())
}

func TestPhase4EraseUserByteByByteWALCrashAtomicityAndReplayRejection(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	now := time.Now().Unix()
	w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	u1, _, _, _, _, sess1, tok1, share1 := populateUserFullState(t, s, w, "k1", "alice", "alice@example.com", now)
	check(t, s.Compact()) // WAL now 0 bytes

	check(t, s.EraseUser(u1.ID, now+10))
	eraseLSN := s.LSN()
	check(t, s.Close())

	walBytes := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(t)
	if len(walBytes) < walHeader+crcSize || walBytes[5] != opEraseUser {
		t.Fatalf("expected single opEraseUser WAL frame, len=%d op=%d", len(walBytes), walBytes[5])
	}

	// Byte-by-byte truncation of the opEraseUser frame (removing erasure.barrier to simulate crash before barrier write):
	// Every strict prefix must leave u1 100% intact (zero partial erasure!).
	for cut := 1; cut < len(walBytes); cut++ {
		sub := t.TempDir()
		copyStoreDir(t, dir, sub)
		check(t, os.Remove(filepath.Join(sub, erasureBarrierFile)))
		check(t, os.WriteFile(filepath.Join(sub, "wal.log"), walBytes[:cut], 0600))
		rs := capture(Open(sub, Options{DisableSync: true})).must(t)
		gotU, ok := rs.GetUser(u1.ID)
		if !ok || gotU.Erased {
			t.Fatalf("cut=%d/%d: partial or unexpected erasure: %+v", cut, len(walBytes), gotU)
		}
		if _, ok := rs.GetSession(sess1, now+10); !ok {
			t.Fatalf("cut=%d: session lost on torn opEraseUser", cut)
		}
		if _, ok := rs.GetAccessToken(tok1); !ok {
			t.Fatalf("cut=%d: token lost on torn opEraseUser", cut)
		}
		if _, ok := rs.LookupShareLink(share1, now+10); !ok {
			t.Fatalf("cut=%d: share link lost on torn opEraseUser", cut)
		}
		check(t, rs.VerifyInvariants())
		check(t, rs.Close())
	}

	// Forged post-erasure WAL frame targeting erased u1 MUST be rejected with ErrCorrupt on Open & VerifyBackup!
	forgedDir := t.TempDir()
	copyStoreDir(t, dir, forgedDir)
	forgedBook := model.UserBook{ID: 2, UserID: u1.ID, WorkID: w.ID, Status: model.StatusTBR, AddedAt: now + 20, UpdatedAt: now + 20}
	forgedFrame, err := encodeFrame(nil, opBook, &forgedBook, eraseLSN)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(forgedDir, "wal.log"), append(walBytes, forgedFrame...), 0600))
	expect(t, capture(Open(forgedDir, Options{DisableSync: true})).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(forgedDir)).err, ErrCorrupt)
}

func TestPhase4SnapshotV2RejectsForgedErasedManifestInvariants(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	now := time.Now().Unix()
	w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	u1, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k1", "alice", "alice@example.com", now)
	u2, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k2", "bob", "bob@example.com", now)
	check(t, s.Compact())
	u1Gen := s.currentGens[u1.ID]

	// 1. Snapshot with 0 erased users but nonzero erasedBooks in recGlobalSeq must fail BOTH structural and full verify.
	baseSnap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	hdr, recs, _ := parseSnapshotV2Raw(t, baseSnap)
	forged1Dir := t.TempDir()
	copyStoreDir(t, dir, forged1Dir)
	recs1 := cloneRecs(recs)
	gi := findFirstRec(recs1, recGlobalSeq)
	gseq := decodeGlobalSeqRaw(t, recs1[gi].payload)
	gseq.erasedBooks = 1
	gseq.maxBookID++
	recs1[gi].payload = capture(encode(nil, &gseq)).must(t)
	// Also bump recCounts[3] so globalSeq matches counts.
	ci := findFirstRec(recs1, recCounts)
	var cnt counts
	c := codec{src: recs1[ci].payload, decoding: true}
	c.counts(&cnt)
	cnt[3]++
	recs1[ci].payload = capture(encode(nil, &cnt)).must(t)
	check(t, os.WriteFile(filepath.Join(forged1Dir, "snapshot.bin"), buildSnapshotV2Raw(hdr, recs1), 0600))
	expect(t, capture(VerifyBackupStructural(forged1Dir)).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(forged1Dir)).err, ErrCorrupt)
	expect(t, capture(Open(forged1Dir, Options{DisableSync: true})).err, ErrCorrupt)

	// 2. Snapshot with erased u1 AND a forged recUserGen for u1 must fail BOTH structural (bitset) and full verify.
	check(t, s.EraseUser(u1.ID, now+10))
	check(t, s.CompactForce())
	_ = u2
	check(t, s.Close())

	erasedSnap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	ehdr, erecs, _ := parseSnapshotV2Raw(t, erasedSnap)
	forged2Dir := t.TempDir()
	copyStoreDir(t, dir, forged2Dir)
	recs2 := cloneRecs(erecs)
	// Insert forged recUserGen for erased u1 right before u2's recUserGen.
	ugi := findFirstRec(recs2, recUserGen)
	forgedDesc := u1Gen
	forgedDesc.includedLSN = 1
	recs2 = append(recs2[:ugi], append([]rawRecord{{op: recUserGen, payload: encodeUserGenDescRaw(t, forgedDesc)}}, recs2[ugi:]...)...)
	check(t, os.WriteFile(filepath.Join(forged2Dir, "snapshot.bin"), buildSnapshotV2Raw(ehdr, recs2), 0600))
	expect(t, capture(VerifyBackupStructural(forged2Dir)).err, ErrCorrupt)
	expect(t, capture(VerifyBackup(forged2Dir)).err, ErrCorrupt)
	expect(t, capture(Open(forged2Dir, Options{DisableSync: true})).err, ErrCorrupt)
}

func TestPhase4ConcurrentEraseRacesViewFlushHydrateEvict(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:          false,
		MaxResidentUsers:     3,
		UserIdleTTL:          20 * time.Millisecond,
		EvictInterval:        10 * time.Millisecond,
		MaxConcurrentFlushes: 4,
	})).must(t)
	now := time.Now().Unix()

	works := make([]model.Work, 8)
	for i := range works {
		works[i] = capture(s.PutWork(model.Work{
			Key:     fmt.Sprintf("w-%d", i),
			Title:   fmt.Sprintf("Book %d", i),
			Authors: []string{"Author"},
		})).must(t)
	}

	const totalUsers = 12
	users := make([]uint32, totalUsers)
	for i := range totalUsers {
		u, _, _, _, _, _, _, _ := populateUserFullState(
			t, s, works[0],
			fmt.Sprintf("k-%d", i), fmt.Sprintf("user%d", i), fmt.Sprintf("u%d@example.com", i),
			now,
		)
		users[i] = u.ID
	}
	check(t, s.Compact())

	// Erase half the users concurrently while readers, writers, manual flushes, and evictions hammer all users!
	eraseSet := users[:totalUsers/2]
	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent ViewLibrary readers (exercises cold hydration + pinned ViewLibrary vs EraseUser).
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				uid := users[(id+i)%len(users)]
				err := s.ViewLibrary(uid, func(v LibraryView) error {
					v.Books(func(model.UserBook) bool { return true })
					_, _ = s.GetUser(uid) // verify lock order slot.mu.RLock -> accountsMu.RLock
					return nil
				})
				if err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("unexpected ViewLibrary error for user %d: %v", uid, err)
					return
				}
			}
		}(r)
	}

	// Concurrent library writers (exercises pinHotLibrary + groupCommit vs EraseUser).
	for w := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				uid := users[(id+i)%len(users)]
				wk := works[1+((id+i)%(len(works)-1))]
				_, err := s.PutUserBook(uid, model.UserBook{
					WorkID: wk.ID, Status: model.StatusTBR, AddedAt: now, UpdatedAt: now,
				})
				if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrConflict) {
					t.Errorf("unexpected PutUserBook error for user %d: %v", uid, err)
					return
				}
			}
		}(w)
	}

	// Concurrent manual flush + evictSweep trigger.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			uid := users[i%len(users)]
			s.libsMu.RLock()
			slot := s.libs[uid]
			s.libsMu.RUnlock()
			_, _ = s.flushSlot(slot, false, true, true, false)
			s.evictSweep()
		}
	}()

	// Execute erasures under live contention.
	for i, uid := range eraseSet {
		time.Sleep(5 * time.Millisecond)
		check(t, s.EraseUser(uid, now+100+int64(i)))
	}
	time.Sleep(30 * time.Millisecond)
	close(stop)
	wg.Wait()

	check(t, s.VerifyInvariants())
	check(t, s.CompactForce())
	check(t, s.CompactForce())
	check(t, s.VerifyInvariants())

	// Confirm every erased user has ZERO PZU1 files left under users/.
	for _, uid := range eraseSet {
		shardDir := userShardDir(dir, uid)
		entries, err := os.ReadDir(shardDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		check(t, err)
		prefix := fmt.Sprintf("%d.", uid)
		for _, e := range entries {
			if len(e.Name()) >= len(prefix) && e.Name()[:len(prefix)] == prefix {
				t.Fatalf("orphan PZU1 file %q survived 2x CompactForce for erased user %d", e.Name(), uid)
			}
		}
	}

	check(t, s.Close())
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
}

func TestPhase4EraseUserWALOnlyAndV1SnapshotConservation(t *testing.T) {
	// 1. WAL-only store (no snapshot.bin ever written).
	t.Run("wal_only", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		now := time.Now().Unix()
		w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
		u1, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k1", "alice", "alice@example.com", now)
		u2, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k2", "bob", "bob@example.com", now)
		check(t, s.EraseUser(u1.ID, now+10))
		check(t, s.VerifyInvariants())
		check(t, s.Close())

		check(t, capture(VerifyBackup(dir)).err)
		check(t, capture(VerifyBackupStructural(dir)).err)

		s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s2.VerifyInvariants())
		equal(t, s2.erasedBooks, uint64(1))
		equal(t, s2.erasedReads, uint64(1))
		equal(t, s2.erasedLogs, uint64(1))
		equal(t, s2.erasedJobs, uint64(1))
		_ = u2
		check(t, s2.CompactForce())
		check(t, s2.VerifyInvariants())
		check(t, s2.Close())
	})

	// 2. Upgraded from legacy PZS1 v1 snapshot (from frozen v1_golden copy).
	t.Run("v1_snapshot_upgrade", func(t *testing.T) {
		dir := t.TempDir()
		copyStoreDir(t, goldenDir, dir)
		check(t, os.WriteFile(filepath.Join(dir, "totp.key"), make([]byte, 32), 0600))
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s.EraseUser(1, time.Now().Unix()))
		check(t, s.VerifyInvariants())
		check(t, s.Close())

		check(t, capture(VerifyBackup(dir)).err)
		s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s2.VerifyInvariants())
		check(t, s2.CompactForce())
		check(t, s2.CompactForce())
		check(t, s2.VerifyInvariants())
		check(t, s2.Close())
		check(t, capture(VerifyBackup(dir)).err)
		check(t, capture(VerifyBackupStructural(dir)).err)
	})
}

func TestPhase4GoldenV1AndV2UnchangedCompat(t *testing.T) {
	for _, tc := range []struct {
		name     string
		src      string
		needTOTP bool
	}{
		{"v1_golden", goldenDir, true},
		{"v2_golden", goldenV2Dir, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			copyStoreDir(t, tc.src, dir)
			if tc.needTOTP {
				check(t, os.WriteFile(filepath.Join(dir, "totp.key"), make([]byte, 32), 0600))
			}
			check(t, capture(VerifyBackup(dir)).err)
			check(t, capture(VerifyBackupStructural(dir)).err)
			s := capture(Open(dir, Options{DisableSync: true})).must(t)
			check(t, s.VerifyInvariants())
			check(t, s.Close())
		})
	}
}

// Regression test for P1 #1: revoking an expired share link after compaction's
// Phase B2 releaseMetaSnap() appends opDeleteShareLink to the retained WAL
// suffix even though snapshot.bin omitted the expired link. Reopen must treat
// the absent link as a replay-safe no-op while preserving ErrNotFound on live
// API calls and still rejecting bogus/erased/out-of-range WAL deletes.
func TestPhase4ExpiredShareLinkDeleteAcrossCompactionReplay(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	now := time.Now().Unix()
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: now - 300})).must(t)

	// Create one already-expired link (created at now-120, expired at now-60) and one active link.
	hExp := testHash32("share-exp-compact")
	lExp := capture(s.PutShareLink(model.ShareLink{
		TokenHash: hExp,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		Title:     "Expired Before Compact",
		CreatedAt: now - 120,
		ExpiresAt: now - 60,
	}, now-120)).must(t)

	hAct := testHash32("share-act-compact")
	lAct := capture(s.PutShareLink(model.ShareLink{
		TokenHash: hAct,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		Title:     "Active Across Compact",
		CreatedAt: now - 120,
	}, now-120)).must(t)

	// Hook compact.sync (runs AFTER writeSnapshotV2WithState omits lExp and AFTER
	// releaseMetaSnap(), BEFORE Phase B3 trims WAL) to revoke lExp live.
	var deleteCalled atomic.Bool
	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "compact.sync" && !deleteCalled.Swap(true) {
			if err := s.DeleteShareLink(u1.ID, lExp.ID); err != nil {
				return fmt.Errorf("concurrent DeleteShareLink during compact: %w", err)
			}
		}
		return nil
	}
	s.walMu.Unlock()

	check(t, s.CompactForce())
	s.walMu.Lock()
	s.fault = nil
	s.walMu.Unlock()

	if !deleteCalled.Load() {
		t.Fatal("compact.sync hook did not fire")
	}
	if s.WALBytes() == 0 {
		t.Fatal("expected retained WAL suffix containing opDeleteShareLink")
	}
	// Live API must still return ErrNotFound for an already-deleted link.
	expect(t, s.DeleteShareLink(u1.ID, lExp.ID), ErrNotFound)
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// Both backup verifiers and full reopen must replay opDeleteShareLink cleanly.
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	check(t, s2.VerifyInvariants())
	if _, ok := s2.LookupShareLink(hExp, now-90); ok {
		t.Fatal("deleted expired link resurrected after reopen")
	}
	if got, ok := s2.LookupShareLink(hAct, now); !ok || got.ID != lAct.ID {
		t.Fatalf("active link lost after reopen: %+v ok=%v", got, ok)
	}
	// Live API still returns ErrNotFound on reopened store.
	expect(t, s2.DeleteShareLink(u1.ID, lExp.ID), ErrNotFound)

	// Recovery must still reject out-of-range IDs (> shareLinkSeq), unknown users, and erased users.
	outOfRangePayload, err := encode(nil, &shareLinkDelete{user: u1.ID, id: s2.shareLinkSeq + 1})
	check(t, err)
	if err := s2.applyPayloadLSN(opDeleteShareLink, outOfRangePayload, false, nil, s2.LSN()+1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-range recovery opDeleteShareLink = %v, want ErrNotFound", err)
	}
	badUserPayload, err := encode(nil, &shareLinkDelete{user: 999, id: lExp.ID})
	check(t, err)
	if err := s2.applyPayloadLSN(opDeleteShareLink, badUserPayload, false, nil, s2.LSN()+1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown-user recovery opDeleteShareLink = %v, want ErrNotFound", err)
	}
	check(t, s2.EraseUser(u1.ID, now+10))
	erasedUserPayload, err := encode(nil, &shareLinkDelete{user: u1.ID, id: lExp.ID})
	check(t, err)
	if err := s2.applyPayloadLSN(opDeleteShareLink, erasedUserPayload, false, nil, s2.LSN()+1); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("erased-user recovery opDeleteShareLink = %v, want ErrCorrupt", err)
	}
}

// Regression test for P1 #2: regenerateShareLink must write-guard the global
// share sentinel in recordGroupAccesses so cross-user share operations never
// batch together and panic during flushGroupLocked publication.
func TestPhase4RegenerateShareLinkGlobalSentinelGroupCommit(t *testing.T) {
	t.Run("direct_batch_split", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: false})).must(t)
		defer func() { check(t, s.Close()) }()

		t0 := time.Now().Unix() - 200
		u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: t0})).must(t)
		u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", CreatedAt: t0})).must(t)

		l1 := capture(s.PutShareLink(model.ShareLink{
			TokenHash: testHash32("u1-active"),
			UserID:    u1.ID,
			Kind:      model.ShareKindFavorites,
			CreatedAt: t0,
		}, t0)).must(t)
		l2 := capture(s.PutShareLink(model.ShareLink{
			TokenHash: testHash32("u2-expired"),
			UserID:    u2.ID,
			Kind:      model.ShareKindFavorites,
			CreatedAt: t0,
			ExpiresAt: t0 + 10,
		}, t0)).must(t)

		r0 := &commitReq{
			op: opShareLink,
			record: &shareLinkRegenerate{
				user:    u1.ID,
				id:      l1.ID,
				newHash: testHash32("u1-active-regen"),
				now:     t0 + 100,
			},
		}
		r1 := &commitReq{
			op:     opDeleteShareLink,
			record: &shareLinkDelete{user: u2.ID, id: l2.ID},
		}
		batch := []*commitReq{r0, r1}

		done := s.flushGroup(batch)
		if done != 1 {
			t.Fatalf("flushGroup(regenerate + cross-user delete) processed %d reqs together, want 1 (must split on global share sentinel)", done)
		}
		check(t, r0.err)

		done2 := s.flushGroup(batch[done:])
		equal(t, done2, 1)
		check(t, r1.err)
		check(t, s.VerifyInvariants())
	})

	t.Run("concurrent_group_commit_race", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: false})).must(t)
		t0 := time.Now().Unix() - 500
		u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: t0})).must(t)
		u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", CreatedAt: t0})).must(t)

		l1 := capture(s.PutShareLink(model.ShareLink{
			TokenHash: testHash32("race-u1-init"),
			UserID:    u1.ID,
			Kind:      model.ShareKindFavorites,
			CreatedAt: t0,
		}, t0)).must(t)

		const nExp = 12
		expIDs := make([]uint32, 0, nExp)
		for i := range nExp {
			l := capture(s.PutShareLink(model.ShareLink{
				TokenHash: testHash32(fmt.Sprintf("race-u2-exp-%d", i)),
				UserID:    u2.ID,
				Kind:      model.ShareKindFavorites,
				CreatedAt: t0,
				ExpiresAt: t0 + 10,
			}, t0)).must(t)
			expIDs = append(expIDs, l.ID)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, nExp+16)

		for i := range 12 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if _, err := s.RegenerateShareLink(u1.ID, l1.ID, testHash32(fmt.Sprintf("race-u1-regen-%d", idx)), t0+100); err != nil {
					errCh <- fmt.Errorf("RegenerateShareLink %d: %w", idx, err)
				}
			}(i)
		}
		for _, eid := range expIDs {
			wg.Add(1)
			go func(id uint32) {
				defer wg.Done()
				<-start
				if err := s.DeleteShareLink(u2.ID, id); err != nil {
					errCh <- fmt.Errorf("DeleteShareLink %d: %w", id, err)
				}
			}(eid)
		}

		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		check(t, s.VerifyInvariants())
		check(t, s.Close())
		s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s2.VerifyInvariants())
		check(t, s2.Close())
	})
}

// Regression test for P1 #5: syncErasureBarrier must execute inside the
// admitted s.opWG lifecycle gate so concurrent Close() cannot drain opWG or
// release the directory LOCK while erasure.barrier is still being persisted.
func TestPhase4EraseUserBarrierSyncInsideOpWG(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	now := time.Now().Unix()
	w := capture(s.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	u1, _, _, _, _, _, _, _ := populateUserFullState(t, s, w, "k1", "alice", "alice@example.com", now)

	enteredBarrier := make(chan struct{})
	releaseBarrier := make(chan struct{})
	s.walMu.Lock()
	s.fault = func(point string) error {
		if point == "erasure.barrier" {
			close(enteredBarrier)
			<-releaseBarrier
		}
		return nil
	}
	s.walMu.Unlock()

	eraseErrCh := make(chan error, 1)
	go func() {
		eraseErrCh <- s.EraseUser(u1.ID, now+10)
	}()

	<-enteredBarrier

	// Trigger Close() while EraseUser is paused inside syncErasureBarrier.
	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- s.Close()
	}()

	select {
	case err := <-closeErrCh:
		t.Fatalf("Close() returned (%v) before EraseUser completed syncErasureBarrier", err)
	case <-time.After(60 * time.Millisecond):
	}

	// The directory LOCK must still be held while barrier persistence is in flight.
	if _, err := Open(dir, Options{DisableSync: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("Open while EraseUser barrier in flight = %v, want ErrConflict (LOCK held)", err)
	}

	close(releaseBarrier)
	check(t, <-eraseErrCh)
	check(t, <-closeErrCh)

	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	check(t, err)
	if !hasBarrier || barrierLSN == 0 {
		t.Fatalf("erasure.barrier = (%d, %v), want valid persisted barrier", barrierLSN, hasBarrier)
	}

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	if got, ok := s2.GetUser(u1.ID); !ok || !got.Erased {
		t.Fatalf("expected erased user after reopen, got %+v ok=%v", got, ok)
	}
	check(t, s2.VerifyInvariants())
}

// Regression test for P2 #6: EraseUser must distinguish post-commit
// erasure.barrier sync failures (wrapping ErrBarrierSync) from pre-commit
// rejections and WAL write failures.
func TestPhase4EraseUserErrBarrierSyncDistinction(t *testing.T) {
	now := time.Now().Unix()

	// Pre-commit failures must NOT wrap ErrBarrierSync.
	t.Run("pre_commit_failures", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: false})).must(t)
		defer func() { check(t, s.Close()) }()
		u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: now})).must(t)

		err := s.EraseUser(999, now+10)
		if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrBarrierSync) {
			t.Fatalf("EraseUser(missing) = %v, want ErrNotFound without ErrBarrierSync", err)
		}
		err = s.EraseUser(u1.ID, 0)
		if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrBarrierSync) {
			t.Fatalf("EraseUser(invalid ts) = %v, want ErrInvalid without ErrBarrierSync", err)
		}

		walFault := errors.New("injected wal write error")
		s.walMu.Lock()
		s.fault = func(point string) error {
			if point == "wal.write" {
				return walFault
			}
			return nil
		}
		s.walMu.Unlock()

		err = s.EraseUser(u1.ID, now+10)
		if !errors.Is(err, walFault) || errors.Is(err, ErrBarrierSync) {
			t.Fatalf("EraseUser(wal.write fault) = %v, want walFault without ErrBarrierSync", err)
		}
		if got, ok := s.GetUser(u1.ID); !ok || got.Erased {
			t.Fatalf("user should not be erased after pre-commit WAL failure: %+v ok=%v", got, ok)
		}
	})

	// Post-commit barrier failure MUST wrap ErrBarrierSync and underlying error.
	t.Run("post_commit_barrier_failure", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: false})).must(t)
		u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: now})).must(t)

		barrierFault := errors.New("injected barrier io error")
		s.walMu.Lock()
		s.fault = func(point string) error {
			if point == "erasure.barrier" {
				return barrierFault
			}
			return nil
		}
		s.walMu.Unlock()

		err := s.EraseUser(u1.ID, now+10)
		if !errors.Is(err, ErrBarrierSync) || !errors.Is(err, barrierFault) {
			t.Fatalf("EraseUser(barrier fault) = %v, want wrapped ErrBarrierSync + barrierFault", err)
		}
		if got, ok := s.GetUser(u1.ID); !ok || !got.Erased {
			t.Fatalf("expected user tombstoned after WAL commit despite barrier error: %+v ok=%v", got, ok)
		}
		eraseLSN := s.LSN()
		s.walMu.Lock()
		s.fault = nil
		s.walMu.Unlock()
		check(t, s.Close())

		// Reopen heals pending barrier cleanly from replayed opEraseUser.
		s2 := capture(Open(dir, Options{DisableSync: false})).must(t)
		defer func() { check(t, s2.Close()) }()
		barrierLSN, hasBarrier, berr := readErasureBarrier(dir)
		check(t, berr)
		if !hasBarrier || barrierLSN != eraseLSN {
			t.Fatalf("reopened erasure.barrier = (%d, %v), want (%d, true)", barrierLSN, hasBarrier, eraseLSN)
		}
		check(t, s2.VerifyInvariants())
	})
}

// Regression test for P2 #7: legacy PZS1 v1 snapshots containing an erased user
// tombstone record must be rejected cleanly with ErrCorrupt instead of creating
// a nil-library cold slot and panicking in readSnapshotBodyV1.
func TestPhase4V1SnapshotErasedUserRejectedWithoutPanic(t *testing.T) {
	dir := t.TempDir()

	var body bytes.Buffer
	var hdr [snapHeader]byte
	copy(hdr[:4], snapMagic)
	byteOrder.PutUint32(hdr[4:8], snapVersionV1)
	byteOrder.PutUint64(hdr[8:16], 1)
	body.Write(hdr[:])

	// Counts record: 0 works, 0 editions, 1 user, 0 books, 0 reads, 0 logs.
	var c counts
	c[2] = 1
	cntPayload, err := encode(nil, &c)
	check(t, err)
	var recHdr [recHeader]byte
	recHdr[0] = recCounts
	byteOrder.PutUint32(recHdr[1:], uint32(len(cntPayload)))
	body.Write(recHdr[:])
	body.Write(cntPayload)

	// Valid tombstone user record inside a v1 snapshot.
	tombstone := model.User{
		ID:        1,
		Key:       "u1",
		Handle:    model.ErasedHandle(1),
		CreatedAt: 100,
		Erased:    true,
		ErasedAt:  200,
	}
	userPayload, err := encode(nil, &tombstone)
	check(t, err)
	recHdr[0] = opUser
	byteOrder.PutUint32(recHdr[1:], uint32(len(userPayload)))
	body.Write(recHdr[:])
	body.Write(userPayload)

	// V1 per-user library sizes (books=0, reads=0, logs=0).
	body.Write(make([]byte, 12))

	// Valid CRC32 trailer.
	sum := crc32.ChecksumIEEE(body.Bytes())
	var trailer [crcSize]byte
	byteOrder.PutUint32(trailer[:], sum)
	body.Write(trailer[:])

	check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), body.Bytes(), 0600))

	if _, err := Open(dir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open(v1 snapshot with erased user) = %v, want ErrCorrupt", err)
	}
	if _, err := VerifyBackup(dir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("VerifyBackup(v1 snapshot with erased user) = %v, want ErrCorrupt", err)
	}
}

// Regression test for P2 #8: reusing an expired share link's token hash before
// compaction must be rejected consistently on both PutShareLink and
// RegenerateShareLink (even after other share-link mutations) so WAL replay is
// 100% deterministic; after compaction omits the expired link, reuse succeeds.
func TestPhase4ExpiredShareHashReuseDeterministicOnReplay(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	now := time.Now().Unix()
	t0 := now - 200
	t1 := now - 50

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", CreatedAt: t0})).must(t)
	hExp := testHash32("reuse-expired-hash")
	hAct := testHash32("reuse-active-hash")

	// Create link 1 expiring at t0+10 (expired before t1 and before wall-clock now).
	_ = capture(s.PutShareLink(model.ShareLink{
		TokenHash: hExp,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: t0,
		ExpiresAt: t0 + 10,
	}, t0)).must(t)
	lAct := capture(s.PutShareLink(model.ShareLink{
		TokenHash: hAct,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: t0,
	}, t0)).must(t)

	// Before compaction, reusing hExp must return ErrConflict for both Put and Regenerate.
	_, err := s.PutShareLink(model.ShareLink{
		TokenHash: hExp,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: t1,
	}, t1)
	expect(t, err, ErrConflict)
	_, err = s.RegenerateShareLink(u1.ID, lAct.ID, hExp, t1)
	expect(t, err, ErrConflict)

	// An unrelated PutShareLink at t1 must NOT silently prune hExp out of memory
	// without a WAL record and re-expose the replay divergence.
	_ = capture(s.PutShareLink(model.ShareLink{
		TokenHash: testHash32("unrelated-fresh-hash"),
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: t1,
	}, t1)).must(t)

	_, err = s.PutShareLink(model.ShareLink{
		TokenHash: hExp,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		CreatedAt: t1 + 1,
	}, t1+1)
	expect(t, err, ErrConflict)
	_, err = s.RegenerateShareLink(u1.ID, lAct.ID, hExp, t1+1)
	expect(t, err, ErrConflict)

	// Reopen before compaction must replay cleanly.
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, s2.VerifyInvariants())

	// After compaction omits the expired link, reusing hExp succeeds and replays cleanly.
	check(t, s2.CompactForce())
	reused := capture(s2.PutShareLink(model.ShareLink{
		TokenHash: hExp,
		UserID:    u1.ID,
		Kind:      model.ShareKindFavorites,
		Title:     "Reused After Compact",
		CreatedAt: now,
	}, now)).must(t)
	check(t, s2.VerifyInvariants())
	check(t, s2.Close())

	s3 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s3.Close()) }()
	got, ok := s3.LookupShareLink(hExp, now)
	if !ok || got.ID != reused.ID || got.Title != "Reused After Compact" {
		t.Fatalf("reused link after compact+reopen = (%+v, %v), want ID=%d", got, ok, reused.ID)
	}
	check(t, s3.VerifyInvariants())
}

// Regression test for P2 #11: crash recovery on Open() must remove a
// pre-erasure v1 snapshot.prev.bin when snapshot.bin already reflects a
// durable erasure barrier, instead of returning early on non-v2 snapshots.
func TestPhase4V1PrevSnapshotCleanedByErasureBarrierOnReopen(t *testing.T) {
	dir := t.TempDir()
	copyStoreDir(t, goldenDir, dir)
	check(t, os.WriteFile(filepath.Join(dir, "totp.key"), make([]byte, 32), 0600))

	v1SnapPath := filepath.Join(dir, "snapshot.bin")
	v1Meta := capture(readSnapshotMeta(v1SnapPath, snapshotReadOpts{})).must(t)
	equal(t, v1Meta.version, uint32(snapVersionV1))
	v1Bytes, err := os.ReadFile(v1SnapPath)
	check(t, err)

	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	check(t, s.EraseUser(1, time.Now().Unix()))
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	check(t, err)
	if !hasBarrier || barrierLSN <= v1Meta.lsn {
		t.Fatalf("erasure.barrier = (%d, %v), want > v1 LSN %d", barrierLSN, hasBarrier, v1Meta.lsn)
	}
	// Compact upgrades snapshot.bin to v2 at LSN >= barrierLSN.
	check(t, s.CompactForce())
	check(t, s.Close())

	// Simulate crash between snapshot.bin rename and snapshot.prev.bin unlink
	// by restoring the pre-erasure v1 snapshot at snapshot.prev.bin.
	prevPath := filepath.Join(dir, "snapshot.prev.bin")
	check(t, os.WriteFile(prevPath, v1Bytes, 0600))

	s2 := capture(Open(dir, Options{DisableSync: false})).must(t)
	if _, err := os.Lstat(prevPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-erasure v1 snapshot.prev.bin survived Open() barrier cleanup: stat err = %v", err)
	}
	check(t, s2.VerifyInvariants())
	check(t, s2.Close())
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
}
