package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hashbooks/internal/model"
)

// M4: TouchSession and TouchAccessToken must acquire accountsMu.RLock only (never
// accountsMu.Lock), update monotonic atomic timestamps visible immediately via reads,
// and remain race-free under concurrent readers, writers, and Compact().
func TestM4TouchSessionAndTokenDoNotTakeWriteLock(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() {
		if s != nil {
			check(t, s.Close())
		}
	})

	u := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	now := time.Now().Unix()
	sess := model.Session{
		TokenHash:  [32]byte{1, 2, 3},
		CSRFSecret: [32]byte{4, 5, 6},
		UserID:     u.ID,
		CreatedAt:  now - 200,
		LastSeenAt: now - 100,
		ExpiresAt:  now + 3600,
	}
	check(t, s.PutSession(sess))
	tok := capture(s.PutAccessToken(model.AccessToken{
		TokenHash:  [32]byte{7, 8, 9},
		UserID:     u.ID,
		Label:      "mcp",
		Scopes:     model.ScopeRead,
		CreatedAt:  now - 200,
		LastUsedAt: now - 100,
	})).must(t)

	// Hold accountsMu.RLock() in this goroutine while TouchSession & TouchAccessToken
	// execute in another goroutine. If either tried accountsMu.Lock(), this would deadlock.
	s.accountsMu.RLock()
	done := make(chan struct{})
	go func() {
		s.TouchSession(sess.TokenHash, now)
		s.TouchAccessToken(tok.TokenHash, now+5)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		s.accountsMu.RUnlock()
		t.Fatal("TouchSession/TouchAccessToken blocked while accountsMu.RLock was held (took write lock)")
	}
	s.accountsMu.RUnlock()

	gotSess, ok := s.GetSession(sess.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSess.LastSeenAt, now)

	gotTok, ok := s.GetAccessToken(tok.TokenHash)
	equal(t, ok, true)
	equal(t, gotTok.LastUsedAt, now+5)
	equal(t, s.ListAccessTokens(u.ID)[0].LastUsedAt, now+5)

	// Monotonicity: older timestamps and expired touches must not overwrite.
	s.TouchSession(sess.TokenHash, now-50)
	s.TouchSession(sess.TokenHash, sess.ExpiresAt+10)
	s.TouchAccessToken(tok.TokenHash, now-50)
	gotSess, ok = s.GetSession(sess.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSess.LastSeenAt, now)
	gotTok, ok = s.GetAccessToken(tok.TokenHash)
	equal(t, ok, true)
	equal(t, gotTok.LastUsedAt, now+5)

	// Missing token lookup must return false without panicking on nil sentinel s.tokens[0].
	_, ok = s.GetAccessToken([32]byte{0xff})
	equal(t, ok, false)
	s.TouchAccessToken([32]byte{0xff}, now+100)
	s.TouchSession([32]byte{0xff}, now+100)

	// Persist durable timestamps, verify Compact() keeps live atomic touch values
	// and reopen preserves durable values.
	sess.LastSeenAt = now + 10
	check(t, s.PutSession(sess))
	tok.LastUsedAt = now + 15
	tok = capture(s.PutAccessToken(tok)).must(t)
	s.TouchSession(sess.TokenHash, now+20)
	s.TouchAccessToken(tok.TokenHash, now+25)
	check(t, s.Compact())

	gotSess, ok = s.GetSession(sess.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSess.LastSeenAt, now+20)
	gotTok, ok = s.GetAccessToken(tok.TokenHash)
	equal(t, ok, true)
	equal(t, gotTok.LastUsedAt, now+25)

	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	gotSess, ok = s.GetSession(sess.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSess.LastSeenAt, now+10)
	gotTok, ok = s.GetAccessToken(tok.TokenHash)
	equal(t, ok, true)
	equal(t, gotTok.LastUsedAt, now+15)

	// Concurrent -race hammer: readers, touchers, updaters, and Compact().
	const workers = 12
	const iters = 200
	var wg sync.WaitGroup
	for g := range workers {
		wg.Go(func() {
			for i := range iters {
				ts := now + 100 + int64(i*workers+g)
				s.TouchSession(sess.TokenHash, ts)
				s.TouchAccessToken(tok.TokenHash, ts)
				if _, ok := s.GetSession(sess.TokenHash, now); !ok {
					t.Errorf("GetSession unexpectedly returned false")
					return
				}
				if _, ok := s.GetAccessToken(tok.TokenHash); !ok {
					t.Errorf("GetAccessToken unexpectedly returned false")
					return
				}
				_ = s.ListAccessTokens(u.ID)
			}
		})
	}
	wg.Go(func() {
		for i := range 20 {
			updated := sess
			updated.LastSeenAt = now + 50 + int64(i)
			check(t, s.PutSession(updated))
			updTok := tok
			updTok.Label = fmt.Sprintf("mcp-%d", i)
			_, err := s.PutAccessToken(updTok)
			check(t, err)
			if i%5 == 0 {
				check(t, s.Compact())
			}
		}
	})
	wg.Wait()

	wantMax := now + 100 + int64((iters-1)*workers+(workers-1))
	gotSess, ok = s.GetSession(sess.TokenHash, now)
	equal(t, ok, true)
	equal(t, gotSess.LastSeenAt, wantMax)
	gotTok, ok = s.GetAccessToken(tok.TokenHash)
	equal(t, ok, true)
	equal(t, gotTok.LastUsedAt, wantMax)
	check(t, s.VerifyInvariants())
}

// M5: WAL group-commit leader tenure must be bounded via baton handoff so the
// initial leader returns as soon as its own batch completes while queued writers
// inherit leadership smoothly without losing commits or deadlocking.
func TestM5WALGroupCommitBoundedLeaderTenure(t *testing.T) {
	t.Run("BatonHandoffImmediateReturn", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })

		inSync := [3]chan struct{}{
			make(chan struct{}),
			make(chan struct{}),
			make(chan struct{}),
		}
		releaseSync := [3]chan struct{}{
			make(chan struct{}),
			make(chan struct{}),
			make(chan struct{}),
		}
		var syncCalls atomic.Int32
		s.fault = func(point string) error {
			if point != "wal.sync" {
				return nil
			}
			idx := int(syncCalls.Add(1) - 1)
			if idx < len(inSync) {
				close(inSync[idx])
				<-releaseSync[idx]
			}
			return nil
		}

		waitPending := func(want int) {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				s.groupMu.Lock()
				n := len(s.pending)
				s.groupMu.Unlock()
				if n >= want {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatalf("timed out waiting for %d pending WAL requests", want)
		}

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		err3 := make(chan error, 1)

		// Writer 1 becomes initial leader and blocks in batch 1's wal.sync.
		go func() {
			_, err := s.PutWork(model.Work{Title: "Batch-1"})
			err1 <- err
		}()
		<-inSync[0]

		// Queue Writer 2 while Batch 1 is in flight.
		go func() {
			_, err := s.PutWork(model.Work{Title: "Batch-2"})
			err2 <- err
		}()
		waitPending(1)

		// Release Batch 1; Batch 2 starts and blocks in wal.sync.
		close(releaseSync[0])
		<-inSync[1]

		// PROOF OF BOUNDED LEADER TENURE: Writer 1 MUST return right now even
		// though Batch 2 is still blocked inside wal.sync!
		select {
		case err := <-err1:
			check(t, err)
		case <-time.After(time.Second):
			close(releaseSync[1])
			close(releaseSync[2])
			t.Fatal("leader 1 stayed trapped draining batch 2 instead of handing off baton")
		}

		// Queue Writer 3 while Batch 2 is in flight, then release Batch 2 and block Batch 3.
		go func() {
			_, err := s.PutWork(model.Work{Title: "Batch-3"})
			err3 <- err
		}()
		waitPending(1)
		close(releaseSync[1])
		<-inSync[2]

		// Writer 2 (which inherited leadership via baton) MUST also return while Batch 3 is blocked!
		select {
		case err := <-err2:
			check(t, err)
		case <-time.After(time.Second):
			close(releaseSync[2])
			t.Fatal("leader 2 stayed trapped draining batch 3 instead of handing off baton")
		}

		close(releaseSync[2])
		select {
		case err := <-err3:
			check(t, err)
		case <-time.After(time.Second):
			t.Fatal("leader 3 did not complete")
		}

		s.walMu.Lock()
		s.fault = nil
		s.walMu.Unlock()

		equal(t, s.LSN(), uint64(3))
		check(t, s.VerifyInvariants())
	})

	t.Run("ConcurrentWriterStorm", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		u := capture(s.CreateUser(model.User{Key: "storm", Handle: "storm"})).must(t)
		baseLSN := s.LSN()

		const writers = 16
		const perWriter = 10
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				for i := range perWriter {
					work, err := s.PutWork(model.Work{Title: fmt.Sprintf("W-%d-%d", w, i)})
					check(t, err)
					if i%2 == 0 {
						_, err = s.PutUserBook(u.ID, model.UserBook{
							WorkID: work.ID,
							Status: model.StatusReading,
						})
						check(t, err)
					}
				}
			})
		}
		wg.Wait()

		wantCommits := uint64(writers * (perWriter + perWriter/2))
		equal(t, s.LSN(), baseLSN+wantCommits)
		check(t, s.VerifyInvariants())
		check(t, s.Close())

		reopened := capture(Open(dir, Options{})).must(t)
		t.Cleanup(func() { check(t, reopened.Close()) })
		equal(t, reopened.LSN(), baseLSN+wantCommits)
		check(t, reopened.VerifyInvariants())
	})

	t.Run("ErrorPropagationNoDeadlock", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{})).must(t)
		t.Cleanup(func() { check(t, s.Close()) })

		inSync := make(chan struct{})
		release := make(chan struct{})
		injected := errors.New("injected wal.sync failure")
		var once sync.Once
		s.fault = func(point string) error {
			if point == "wal.sync" {
				once.Do(func() {
					close(inSync)
					<-release
				})
				return injected
			}
			return nil
		}

		const n = 6
		errs := make(chan error, n)
		go func() {
			_, err := s.PutWork(model.Work{Title: "Fail-0"})
			errs <- err
		}()
		<-inSync

		for i := 1; i < n; i++ {
			go func() {
				_, err := s.PutWork(model.Work{Title: fmt.Sprintf("Fail-%d", i)})
				errs <- err
			}()
		}
		// Wait until all follower writers are queued in s.pending.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.groupMu.Lock()
			queued := len(s.pending)
			s.groupMu.Unlock()
			if queued == n-1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		close(release)
		for range n {
			select {
			case err := <-errs:
				expect(t, err, injected)
			case <-time.After(2 * time.Second):
				t.Fatal("queued writer deadlocked after WAL sync failure")
			}
		}
	})
}

// M2: Compact() and Backup() must skip full PZU1 file re-reads once a generation's
// Lstat identity/timestamp stamp has been verified or durably flushed, prune stamps
// on GC, and still fail closed with ErrCorrupt when a file is modified or removed.
func TestM2CompactAndBackupSkipReReadingVerifiedPZU1(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Cache Target"})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "u1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "u2"})).must(t)
	capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w.ID, Status: model.StatusFinished})).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	// Reopen so s.verifiedGens starts empty (cold cache after restart).
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	var fullVerifies atomic.Int64
	s.onFullUserGenVerify = func(uint32, uint64) {
		fullVerifies.Add(1)
	}

	// 1st Compact after reopen must verify both untouched users once and record stamps.
	capture(s.PutWork(model.Work{Title: "Catalog-1"})).must(t)
	check(t, s.Compact())
	equal(t, fullVerifies.Load(), int64(2))

	// 2nd Compact and Backup must hit the verified-gen file-stamp cache (0 full re-reads!).
	capture(s.PutWork(model.Work{Title: "Catalog-2"})).must(t)
	check(t, s.Compact())
	equal(t, fullVerifies.Load(), int64(2))

	bdir1 := filepath.Join(t.TempDir(), "backup-1")
	check(t, s.Backup(bdir1))
	equal(t, fullVerifies.Load(), int64(2))
	equal(t, capture(VerifyBackupStructural(bdir1)).must(t), s.LSN())
	equal(t, capture(VerifyBackup(bdir1)).must(t), s.LSN())

	// Newly durably flushed user records its stamp in flushSlot -> subsequent Compact & Backup
	// do 0 full re-reads even for the newly created user.
	u3 := capture(s.CreateUser(model.User{Key: "u3", Handle: "u3"})).must(t)
	b3 := capture(s.PutUserBook(u3.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading, Rating: 10})).must(t)
	check(t, s.Compact())
	equal(t, fullVerifies.Load(), int64(2))
	u3OldGen := s.currentGens[u3.ID].gen

	capture(s.PutWork(model.Work{Title: "Catalog-3"})).must(t)
	check(t, s.Compact())
	equal(t, fullVerifies.Load(), int64(2))
	bdir2 := filepath.Join(t.TempDir(), "backup-2")
	check(t, s.Backup(bdir2))
	equal(t, fullVerifies.Load(), int64(2))
	equal(t, capture(VerifyBackup(bdir2)).must(t), s.LSN())

	// Mutating u3 twice advances snapshot.prev.bin past u3OldGen so GC deletes u3OldGen
	// and prunes its entry from s.verifiedGens.
	b3.Rating = 15
	b3 = capture(s.PutUserBook(u3.ID, b3)).must(t)
	check(t, s.Compact())
	b3.Rating = 20
	capture(s.PutUserBook(u3.ID, b3)).must(t)
	check(t, s.Compact())
	s.genMu.Lock()
	_, oldStillCached := s.verifiedGens[userGenKey{userID: u3.ID, gen: u3OldGen}]
	s.genMu.Unlock()
	equal(t, oldStillCached, false)

	// Tampering with u1's PZU1 file on disk changes its Lstat stamp, triggering a full
	// structural verification that MUST fail closed with ErrCorrupt!
	u1Path := userGenPath(dir, u1.ID, s.currentGens[u1.ID].gen)
	data := capture(os.ReadFile(u1Path)).must(t)
	data[len(data)-1] ^= 0xff
	check(t, os.WriteFile(u1Path, data, 0600))

	beforeTamper := fullVerifies.Load()
	expect(t, s.Compact(), ErrCorrupt)
	if fullVerifies.Load() <= beforeTamper {
		t.Fatalf("expected full PZU1 verification after tamper: before=%d after=%d", beforeTamper, fullVerifies.Load())
	}
	expect(t, s.Backup(filepath.Join(t.TempDir(), "bad-backup-corrupt")), ErrCorrupt)

	// Restoring u1 and deleting u2's file MUST also fail closed with ErrCorrupt.
	data[len(data)-1] ^= 0xff
	check(t, os.WriteFile(u1Path, data, 0600))
	u2Path := userGenPath(dir, u2.ID, s.currentGens[u2.ID].gen)
	check(t, os.Remove(u2Path))
	expect(t, s.Compact(), ErrCorrupt)
	expect(t, s.Backup(filepath.Join(t.TempDir(), "bad-backup-missing")), ErrCorrupt)
}
