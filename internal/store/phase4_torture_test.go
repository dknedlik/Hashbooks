package store

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func isPhase4TortureBenignErr(err error) bool {
	return errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrConflict) ||
		errors.Is(err, ErrForbidden) ||
		errors.Is(err, ErrInvalid)
}

func assertNoUserPZU1Files(t testing.TB, dir string, uid uint32) {
	t.Helper()
	shardDir := userShardDir(dir, uid)
	entries, err := os.ReadDir(shardDir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	check(t, err)
	prefix := fmt.Sprintf("%d.", uid)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			t.Fatalf("erased user %d still has PZU1 file on disk: users/%d/%s", uid, uid%256, e.Name())
		}
	}
}

func assertExactIDConservation(t testing.TB, s *Store) (liveBooks, liveReads, liveLogs, liveJobs uint64) {
	t.Helper()
	s.libsMu.RLock()
	n := len(s.libs)
	s.libsMu.RUnlock()

	for uid := uint32(1); int(uid) < n; uid++ {
		if s.isUserErased(uid) {
			continue
		}
		err := s.ViewLibrary(uid, func(v LibraryView) error {
			v.Books(func(model.UserBook) bool { liveBooks++; return true })
			v.Books(func(b model.UserBook) bool {
				v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
					liveReads++
					v.ProgressLogs(rt.ID, func(model.ProgressLog) bool { liveLogs++; return true })
					return true
				})
				return true
			})
			v.ImportJobs(func(model.ImportJob) bool { liveJobs++; return true })
			return nil
		})
		check(t, err)
	}

	s.walMu.Lock()
	erasedB, erasedR, erasedL, erasedJ := s.erasedBooks, s.erasedReads, s.erasedLogs, s.erasedJobs
	maxB, maxR, maxL, maxJ := uint64(s.maxBookID), uint64(s.maxReadID), uint64(s.maxLogID), uint64(s.maxJobID)
	s.walMu.Unlock()

	if liveBooks+erasedB != maxB {
		t.Fatalf("book conservation mismatch: live(%d) + erased(%d) != max(%d)", liveBooks, erasedB, maxB)
	}
	if liveReads+erasedR != maxR {
		t.Fatalf("read conservation mismatch: live(%d) + erased(%d) != max(%d)", liveReads, erasedR, maxR)
	}
	if liveLogs+erasedL != maxL {
		t.Fatalf("log conservation mismatch: live(%d) + erased(%d) != max(%d)", liveLogs, erasedL, maxL)
	}
	if liveJobs+erasedJ != maxJ {
		t.Fatalf("job conservation mismatch: live(%d) + erased(%d) != max(%d)", liveJobs, erasedJ, maxJ)
	}
	return liveBooks, liveReads, liveLogs, liveJobs
}

// TestPhase4Torture64Goroutines runs a 64-goroutine combined torture workload
// exercising Phase 2/3/4 features (CommitUserBookBundle favorites/ranks/soft-delete/
// multi-chunk wipe_text, ProgressNote AnchorUnit, SmartShelf tags 24-29, ShareLink
// per-user + global 10,000 cap contention, and concurrent EraseUser racing
// ViewLibrary, flushSlot, hydrateUserFromDisk, evictSweep, CompactForce, and Backup).
func TestPhase4Torture64Goroutines(t *testing.T) {
	dir := t.TempDir()
	backupRoot := t.TempDir()
	s := capture(Open(dir, Options{
		DisableSync:          true,
		MaxResidentUsers:     8,
		UserIdleTTL:          15 * time.Millisecond,
		EvictInterval:        8 * time.Millisecond,
		MaxConcurrentFlushes: 4,
	})).must(t)
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()

	now := time.Now().Unix()

	// Seed 24 works + editions.
	const numWorks = 24
	works := make([]model.Work, numWorks)
	for i := range numWorks {
		w := capture(s.PutWork(model.Work{
			Key:         fmt.Sprintf("p4t:w:%d", i+1),
			Title:       fmt.Sprintf("Phase 4 Torture Work %d", i+1),
			Authors:     []string{fmt.Sprintf("Author %d", (i%6)+1)},
			Year:        int16(1980 + i),
			MedianPages: uint32(200 + i*15),
		})).must(t)
		works[i] = w
		_ = capture(s.PutEdition(model.Edition{
			WorkID:    w.ID,
			Title:     fmt.Sprintf("Edition %d", i+1),
			Format:    model.FormatHardcover,
			PageCount: w.MedianPages,
			Abridged:  model.AbridgedState(i % 3),
			Contributors: []model.Contributor{
				{Name: fmt.Sprintf("Translator %d", i%5), Role: "translator"},
			},
		})).must(t)
	}

	// Seed 36 active library users (IDs 1..36):
	//   - users 1..18: live survivors
	//   - users 19..36: scheduled for concurrent EraseUser under full load
	const (
		activeUsers  = 36
		erasedStart  = 19
		erasedEnd    = 36
		capPoolUsers = 625 // 625 * 16 = 10,000 capacity; pre-seed 9,984 links so global cap = 10,000 is contested live!
	)
	for i := range activeUsers {
		u, _, _, _, _, _, _, _ := populateUserFullState(
			t, s, works[i%numWorks],
			fmt.Sprintf("active-k-%d", i+1),
			fmt.Sprintf("active_%d", i+1),
			fmt.Sprintf("active_%d@example.test", i+1),
			now,
		)
		// Give each active user a second book with multiple reads/logs/notes for bundle & wipe_text torture.
		b2 := capture(s.PutUserBook(u.ID, model.UserBook{
			WorkID:       works[(i+1)%numWorks].ID,
			Status:       model.StatusReading,
			Favorite:     true,
			FavoriteRank: 1,
			AddedAt:      now,
			UpdatedAt:    now,
		})).must(t)
		check(t, s.PutUserBookText(u.ID, model.UserBookText{
			UserBookID:         b2.ID,
			ReviewText:         "initial review",
			PrivateNotes:       "initial private",
			ContentWarningNote: "initial cw",
		}))
		rt2 := capture(s.PutReadThrough(u.ID, model.ReadThrough{
			UserBookID: b2.ID,
			WorkID:     b2.WorkID,
			Outcome:    model.OutcomeInProgress,
			Reflection: "initial reflection",
		})).must(t)
		check(t, s.PutReadThroughReason(u.ID, rt2.ID, "initial reason"))
		lg2 := capture(s.AppendProgress(u.ID, model.ProgressLog{
			ReadThroughID: rt2.ID,
			LoggedAt:      now,
			Unit:          model.UnitPages,
			Value:         25,
		})).must(t)
		check(t, s.PutProgressNoteRecord(u.ID, lg2.ID, model.ProgressNote{
			Text:       "seed note",
			Kind:       model.NoteQuote,
			Location:   "p. 25",
			AnchorUnit: model.UnitPages,
		}))
	}

	// Pre-seed user 2 to MaxUserShareLinks (16) and fill pool users up to MaxGlobalShareLinks (10,000)
	// so concurrent PutShareLink immediately contends on BOTH MaxUserShareLinks and MaxGlobalShareLinks!
	for j := 1; j < model.MaxUserShareLinks; j++ {
		var h [32]byte
		binary.LittleEndian.PutUint64(h[:8], uint64(0x88000000+j))
		_ = capture(s.PutShareLink(model.ShareLink{
			TokenHash: h,
			UserID:    2,
			Kind:      model.ShareKindFavorites,
			CreatedAt: now,
		}, now)).must(t)
	}
	seededLinks := activeUsers + (model.MaxUserShareLinks - 1)
	for i := range capPoolUsers {
		u := capture(s.CreateUser(model.User{
			Key:       fmt.Sprintf("pool-k-%d", i+1),
			Handle:    fmt.Sprintf("pool_%d", i+1),
			CreatedAt: now,
		})).must(t)
		for j := 0; j < model.MaxUserShareLinks && seededLinks < model.MaxGlobalShareLinks; j++ {
			var h [32]byte
			binary.LittleEndian.PutUint64(h[:8], uint64(0x90000000+seededLinks))
			_ = capture(s.PutShareLink(model.ShareLink{
				TokenHash: h,
				UserID:    u.ID,
				Kind:      model.ShareKindFavorites,
				CreatedAt: now,
			}, now)).must(t)
			seededLinks++
		}
	}

	// Initial Compact so every active user has a real PZU1 file on disk before torture starts.
	check(t, s.CompactForce())

	// Also seed one big-book user (user 1) with >260 progress notes to exercise resumable multi-chunk wipe_text!
	bigBook := capture(s.PutUserBook(1, model.UserBook{
		WorkID:    works[numWorks-1].ID,
		Status:    model.StatusReading,
		AddedAt:   now,
		UpdatedAt: now,
	})).must(t)
	check(t, s.PutUserBookText(1, model.UserBookText{
		UserBookID:   bigBook.ID,
		ReviewText:   "big review",
		PrivateNotes: "big private",
	}))
	bigRT := capture(s.PutReadThrough(1, model.ReadThrough{
		UserBookID: bigBook.ID,
		WorkID:     bigBook.WorkID,
		Outcome:    model.OutcomeDNF,
		DNFKind:    model.DNFSoft,
		Reflection: "big reflection",
	})).must(t)
	check(t, s.PutReadThroughReason(1, bigRT.ID, "big dnf reason"))
	bigLogIDs := make([]uint32, 0, ImportBatchMaxOps+12)
	for i := range ImportBatchMaxOps + 12 {
		lg := capture(s.AppendProgress(1, model.ProgressLog{
			ReadThroughID: bigRT.ID,
			LoggedAt:      now + int64(i),
			Unit:          model.UnitAnnotation,
			Value:         uint32(i + 1),
		})).must(t)
		check(t, s.PutProgressNoteRecord(1, lg.ID, model.ProgressNote{
			Text:       fmt.Sprintf("wipe-note-%d", i),
			Kind:       model.NoteKind(i % 2),
			Location:   fmt.Sprintf("loc %d", i),
			AnchorUnit: model.ProgressUnit(i % 3),
		}))
		bigLogIDs = append(bigLogIDs, lg.ID)
	}

	var (
		totalOps     atomic.Int64
		erasedOK     atomic.Int64
		shareCapHits atomic.Int64
		backupsOK    atomic.Int64
		compactsOK   atomic.Int64
		flushesOK    atomic.Int64
		verifyOK     atomic.Int64
		firstErrMu   sync.Mutex
		firstErr     error
		stopCh       = make(chan struct{})
		stopOnce     sync.Once
		wg           sync.WaitGroup
	)
	stopAll := func() { stopOnce.Do(func() { close(stopCh) }) }
	recordErr := func(err error) {
		if err == nil {
			return
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
		stopAll()
	}

	// Track erased user IDs that actually completed EraseUser.
	var (
		erasedIDsMu sync.Mutex
		erasedIDs   []uint32
		lastBakMu   sync.Mutex
		lastBakDir  string
	)

	// ---- 20 Library / Bundle / ProgressNote / SmartShelf Writers ----
	for wid := range 20 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(0x4d01+id), 0x9e3779b97f4a7c15))
			anchorUnits := [...]model.ProgressUnit{model.UnitPages, model.UnitPercent, model.UnitAudioSeconds}
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				uid := uint32(1 + r.IntN(activeUsers))
				wk := works[r.IntN(numWorks)]

				switch (id + n) % 6 {
				case 0:
					// CommitUserBookBundle: favorites + FavoriteRank + soft-delete/restore + text + read.
					var existing model.UserBook
					var haveBook bool
					err := s.ViewLibrary(uid, func(v LibraryView) error {
						existing, haveBook = v.GetBook(wk.ID)
						return nil
					})
					if err != nil {
						if !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d view: %w", id, err))
							return
						}
						continue
					}
					if !haveBook {
						_, err = s.CommitUserBookBundle(uid, UserBookBundle{
							Books: []model.UserBook{{
								WorkID:       wk.ID,
								Status:       model.StatusReading,
								Favorite:     n%2 == 0,
								FavoriteRank: uint8((n % 2) * (1 + r.IntN(int(model.MaxPinnedFavorites)))),
								AddedAt:      now,
								UpdatedAt:    now + int64(n),
							}},
							Texts: []model.UserBookText{{
								ReviewText:   fmt.Sprintf("bundle-rev-%d-%d", id, n),
								PrivateNotes: fmt.Sprintf("bundle-priv-%d-%d", id, n),
							}},
							Reads: []model.ReadThrough{{
								WorkID:     wk.ID,
								Outcome:    model.OutcomeInProgress,
								Reflection: fmt.Sprintf("refl-%d-%d", id, n),
							}},
						})
					} else {
						upd := existing
						upd.UpdatedAt = now + int64(n)
						if n%3 == 0 {
							// Soft-delete clears FavoriteRank.
							upd.DeletedAt = now + int64(n)
							upd.FavoriteRank = 0
						} else {
							upd.DeletedAt = 0
							upd.Favorite = true
							upd.FavoriteRank = uint8(1 + r.IntN(int(model.MaxPinnedFavorites)))
						}
						_, err = s.CommitUserBookBundle(uid, UserBookBundle{
							Books: []model.UserBook{upd},
							Texts: []model.UserBookText{{
								UserBookID:   upd.ID,
								ReviewText:   fmt.Sprintf("upd-rev-%d", n),
								PrivateNotes: fmt.Sprintf("upd-priv-%d", n),
							}},
						})
					}
					if err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d CommitUserBookBundle: %w", id, err))
						return
					}
					totalOps.Add(1)

				case 1:
					// Resumable multi-chunk wipe_text via CommitUserBookBundle on user 1's bigBook
					// (single designated writer id == 0 avoids cross-goroutine conflict on bigBook).
					if id == 0 && n < 2 {
						// Chunk 1..k: wipe all >256 ProgressNotes in <= 250-op CommitUserBookBundle chunks,
						// then final chunk clears UserBookText, ReadThrough.Reflection, DNFReason, and sets DeletedAt.
						for start := 0; start < len(bigLogIDs); start += 240 {
							end := min(start+240, len(bigLogIDs))
							notes := make([]ProgressNoteUpdate, 0, end-start)
							for _, lid := range bigLogIDs[start:end] {
								notes = append(notes, ProgressNoteUpdate{
									ProgressLogID: lid,
									Note:          model.ProgressNote{}, // zero note clears
								})
							}
							_, err := s.CommitUserBookBundle(1, UserBookBundle{Notes: notes})
							if err != nil && !isPhase4TortureBenignErr(err) {
								recordErr(fmt.Errorf("writer 0 multi-chunk wipe notes: %w", err))
								return
							}
							totalOps.Add(1)
						}
						var curBook model.UserBook
						var okBook bool
						if err := s.ViewLibrary(1, func(v LibraryView) error {
							curBook, okBook = v.GetBook(bigBook.WorkID)
							return nil
						}); err == nil && okBook {
							curBook.DeletedAt = now + 500
							curBook.FavoriteRank = 0
							wipedRT := bigRT
							wipedRT.Reflection = ""
							_, err = s.CommitUserBookBundle(1, UserBookBundle{
								Books:      []model.UserBook{curBook},
								Texts:      []model.UserBookText{{UserBookID: curBook.ID}},
								Reads:      []model.ReadThrough{wipedRT},
								DNFReasons: []ReadReasonUpdate{{ReadThroughID: bigRT.ID, Text: ""}},
							})
							if err != nil && !isPhase4TortureBenignErr(err) {
								recordErr(fmt.Errorf("writer 0 multi-chunk wipe finalize: %w", err))
								return
							}
							totalOps.Add(1)
						}
						continue
					}
					// Otherwise: AppendProgress + PutProgressNoteRecord with AnchorUnit (tag 6).
					var rtID uint32
					if err := s.ViewLibrary(uid, func(v LibraryView) error {
						v.Books(func(b model.UserBook) bool {
							v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
								rtID = rt.ID
								return false
							})
							return rtID == 0
						})
						return nil
					}); err != nil {
						if !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d view rt: %w", id, err))
							return
						}
						continue
					}
					if rtID == 0 {
						continue
					}
					lg, err := s.AppendProgress(uid, model.ProgressLog{
						ReadThroughID: rtID,
						LoggedAt:      now + int64(n),
						Unit:          model.UnitAnnotation,
						Value:         uint32(1 + n%100),
					})
					if err != nil {
						if !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d AppendProgress: %w", id, err))
							return
						}
						continue
					}
					err = s.PutProgressNoteRecord(uid, lg.ID, model.ProgressNote{
						Text:       fmt.Sprintf("note-%d-%d", id, n),
						Kind:       model.NoteKind(n % 2),
						Location:   fmt.Sprintf("p.%d", 1+n%500),
						AnchorUnit: anchorUnits[n%len(anchorUnits)],
					})
					if err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d PutProgressNoteRecord: %w", id, err))
						return
					}
					totalOps.Add(2)

				case 2:
					// SmartShelf with tags 24..29 (FavoriteOnly, Contributor, DNFKind, Abridged, HasNotes, HasQuote).
					sh, err := s.PutSmartShelf(uid, model.SmartShelf{
						Name:         fmt.Sprintf("smart-%d-%d", id, n%8),
						ShelfSlot:    -1,
						FavoriteOnly: n%2 == 0,
						Contributor:  fmt.Sprintf("Translator %d", n%5),
						DNFKind:      model.DNFKind(n % 3),
						Abridged:     model.AbridgedState(n % 3),
						HasNotes:     n%2 == 1,
						HasQuote:     n%3 == 0,
						Sort:         "pages_desc",
					})
					if err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d PutSmartShelf: %w", id, err))
						return
					}
					totalOps.Add(1)
					if err == nil && n%4 == 0 {
						if derr := s.DeleteSmartShelf(uid, sh.ID); derr != nil && !isPhase4TortureBenignErr(derr) {
							recordErr(fmt.Errorf("writer %d DeleteSmartShelf: %w", id, derr))
							return
						}
						totalOps.Add(1)
					}

				case 3:
					// Shelves + ImportJob toggle (exercises activeImportCount vs EraseUser).
					if err := s.PutUserShelf(uid, model.UserShelf{Slot: uint8(n % 4), Name: fmt.Sprintf("S%d", n%4)}); err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d PutUserShelf: %w", id, err))
						return
					}
					job, err := s.PutImportJob(uid, model.ImportJob{
						UserID:    uid,
						Source:    model.ImportGoodreadsCSV,
						Status:    model.ImportPending,
						TotalRows: 1,
						CreatedAt: now,
					})
					if err == nil {
						job.Status = model.ImportCompleted
						job.CompletedAt = now + 1
						_, err = s.PutImportJob(uid, job)
					}
					if err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d PutImportJob: %w", id, err))
						return
					}
					totalOps.Add(2)

				case 4:
					// PutUserBookText + PutReadThroughReason.
					var bid, rid uint32
					_ = s.ViewLibrary(uid, func(v LibraryView) error {
						v.Books(func(b model.UserBook) bool {
							bid = b.ID
							v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
								rid = rt.ID
								return false
							})
							return false
						})
						return nil
					})
					if bid != 0 {
						if err := s.PutUserBookText(uid, model.UserBookText{
							UserBookID: bid, ReviewText: fmt.Sprintf("r-%d", n),
						}); err != nil && !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d PutUserBookText: %w", id, err))
							return
						}
						totalOps.Add(1)
					}
					if rid != 0 {
						if err := s.PutReadThroughReason(uid, rid, fmt.Sprintf("dnf-%d", n)); err != nil && !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d PutReadThroughReason: %w", id, err))
							return
						}
						totalOps.Add(1)
					}

				case 5:
					// Single-op PutUserBook / PutReadThrough.
					b, err := s.PutUserBook(uid, model.UserBook{
						WorkID:    wk.ID,
						Status:    model.StatusTBR,
						AddedAt:   now,
						UpdatedAt: now + int64(n),
					})
					if err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("writer %d PutUserBook: %w", id, err))
						return
					}
					if err == nil {
						_, err = s.PutReadThrough(uid, model.ReadThrough{
							UserBookID: b.ID,
							WorkID:     b.WorkID,
							Outcome:    model.OutcomeFinished,
							EndedDate:  20260401,
						})
						if err != nil && !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("writer %d PutReadThrough: %w", id, err))
							return
						}
					}
					totalOps.Add(1)
				}
			}
		}(wid)
	}

	// ---- 10 ShareLink + Account (AuthIdentity / AccessToken / Session) Writers ----
	for sid := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(0x5a01+id), 0xbf58476d1ce4e5b9))
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				uid := uint32(1 + r.IntN(activeUsers))
				// Dedicated cap-contention goroutines (id 0..2) focus PutShareLink on user 2 & global cap.
				opCase := (id + n) % 5
				if id < 3 {
					opCase = 0
					if id == 0 {
						uid = 2
					}
				}
				switch opCase {
				case 0:
					// PutShareLink contending on MaxUserShareLinks (16) + MaxGlobalShareLinks (10,000).
					var h [32]byte
					binary.LittleEndian.PutUint64(h[:8], uint64(id+1))
					binary.LittleEndian.PutUint64(h[8:16], uint64(n+1))
					binary.LittleEndian.PutUint64(h[16:24], uint64(uid))
					link, err := s.PutShareLink(model.ShareLink{
						TokenHash:  h,
						UserID:     uid,
						Kind:       model.ShareKindWrapYear,
						Year:       2026,
						Title:      fmt.Sprintf("Wrap %d-%d", id, n),
						ShowHandle: n%2 == 0,
						CreatedAt:  now,
						ExpiresAt:  now + 3600,
					}, now)
					if err != nil {
						if errors.Is(err, ErrConflict) {
							shareCapHits.Add(1)
						} else if !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("share writer %d PutShareLink: %w", id, err))
							return
						}
					} else {
						totalOps.Add(1)
						// Immediately exercise RegenerateShareLink or DeleteShareLink.
						if n%2 == 0 {
							var h2 [32]byte
							copy(h2[:], h[:])
							h2[31] ^= 0xA5
							if _, rerr := s.RegenerateShareLink(uid, link.ID, h2, now+1); rerr != nil && !isPhase4TortureBenignErr(rerr) {
								recordErr(fmt.Errorf("share writer %d RegenerateShareLink: %w", id, rerr))
								return
							}
							totalOps.Add(1)
						}
						if id >= 3 && n%3 == 0 {
							if derr := s.DeleteShareLink(uid, link.ID); derr != nil && !isPhase4TortureBenignErr(derr) {
								recordErr(fmt.Errorf("share writer %d DeleteShareLink: %w", id, derr))
								return
							}
							totalOps.Add(1)
						}
					}

				case 1:
					// Regenerate or delete an existing share link for uid.
					links := s.ListShareLinks(uid, now)
					if len(links) > 0 {
						pick := links[r.IntN(len(links))]
						if n%2 == 0 {
							var h [32]byte
							binary.LittleEndian.PutUint64(h[:8], uint64(0x77000000+id*100000+n))
							if _, err := s.RegenerateShareLink(uid, pick.ID, h, now+1); err != nil && !isPhase4TortureBenignErr(err) {
								recordErr(fmt.Errorf("share writer %d regen existing: %w", id, err))
								return
							}
						} else {
							if err := s.DeleteShareLink(uid, pick.ID); err != nil && !isPhase4TortureBenignErr(err) {
								recordErr(fmt.Errorf("share writer %d delete existing: %w", id, err))
								return
							}
						}
						totalOps.Add(1)
					}

				case 2:
					// AuthIdentity Put + Delete.
					sub := fmt.Sprintf("sub-%d-%d", id, n%16)
					if err := s.PutAuthIdentity(model.AuthIdentity{
						Provider:  "github",
						SubjectID: sub,
						UserID:    uid,
						CreatedAt: now,
					}); err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("account writer %d PutAuthIdentity: %w", id, err))
						return
					}
					if err := s.DeleteAuthIdentity("github", sub); err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("account writer %d DeleteAuthIdentity: %w", id, err))
						return
					}
					totalOps.Add(2)

				case 3:
					// AccessToken Put + Touch + Scrub.
					var h [32]byte
					binary.LittleEndian.PutUint64(h[:8], uint64(0x66000000+id*100000+n))
					tok, err := s.PutAccessToken(model.AccessToken{
						TokenHash: h,
						UserID:    uid,
						Label:     fmt.Sprintf("tok-%d", n%8),
						Scopes:    model.ScopeRead | model.ScopeShare,
						CreatedAt: now,
					})
					if err != nil {
						if !isPhase4TortureBenignErr(err) {
							recordErr(fmt.Errorf("account writer %d PutAccessToken: %w", id, err))
							return
						}
						continue
					}
					s.TouchAccessToken(h, now+10)
					if err := s.ScrubAccessToken(uid, tok.ID, now+20); err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("account writer %d ScrubAccessToken: %w", id, err))
						return
					}
					totalOps.Add(2)

				case 4:
					// Session Put + Get + Delete.
					var h [32]byte
					binary.LittleEndian.PutUint64(h[:8], uint64(0x55000000+id*100000+n))
					if err := s.PutSession(model.Session{
						TokenHash:  h,
						UserID:     uid,
						CSRFSecret: testHash32("csrf"),
						CreatedAt:  now,
						ExpiresAt:  now + 3600,
					}); err != nil && !isPhase4TortureBenignErr(err) {
						recordErr(fmt.Errorf("account writer %d PutSession: %w", id, err))
						return
					}
					_, _ = s.GetSession(h, now+1)
					_ = s.DeleteSession(h)
					totalOps.Add(2)
				}
			}
		}(sid)
	}

	// ---- 14 ViewLibrary Readers (exercising hydration + lock hierarchy vs EraseUser) ----
	for rid := range 14 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(0x6c01+id), 0x94d049bb133111eb))
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				uid := uint32(1 + r.IntN(activeUsers))
				wk := works[r.IntN(numWorks)]
				err := s.ViewLibrary(uid, func(v LibraryView) error {
					v.Books(func(b model.UserBook) bool {
						_, _ = v.BookText(b.ID)
						v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
							_, _ = v.DNFReason(rt.ID)
							v.ProgressLogs(rt.ID, func(pl model.ProgressLog) bool {
								if pn, ok := v.ProgressNoteRecord(pl.ID); ok {
									if pn.AnchorUnit > model.UnitAudioSeconds {
										return false
									}
								}
								return true
							})
							return true
						})
						return true
					})
					for _, sh := range v.SmartShelves() {
						if !sh.DNFKind.Valid() || !sh.Abridged.Valid() {
							return fmt.Errorf("invalid smart shelf read: %+v", sh)
						}
					}
					_ = v.Shelves()
					v.ImportJobs(func(j model.ImportJob) bool {
						v.ImportRows(j.ID, func(model.ImportRow) bool { return true })
						return true
					})
					// Verify lock order slot.mu.RLock -> catalogMu.RLock / accountsMu.RLock.
					_, _ = s.GetWork(wk.ID)
					_, _ = s.GetUser(uid)
					_ = s.ListShareLinks(uid, now)
					return nil
				})
				if err != nil && !errors.Is(err, ErrNotFound) {
					recordErr(fmt.Errorf("reader %d ViewLibrary(%d): %w", id, uid, err))
					return
				}
				totalOps.Add(1)
			}
		}(rid)
	}

	// ---- 6 Flush / Hydrate / Evict Racers ----
	for fid := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(0x7e01+id), 0x517cc1b727220a95))
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				uid := uint32(1 + r.IntN(activeUsers))
				s.libsMu.RLock()
				slot := s.libs[uid]
				s.libsMu.RUnlock()
				switch n % 3 {
				case 0:
					_, _ = s.flushSlot(slot, false, true, true, false)
					flushesOK.Add(1)
				case 1:
					// Direct cold-path hydration race via pinHotLibrary/unpinLibrary -> hydrateUserFromDisk.
					if pinned, err := s.pinHotLibrary(uid); err == nil {
						s.unpinLibrary(pinned)
					} else if !errors.Is(err, ErrNotFound) {
						recordErr(fmt.Errorf("hydrator %d pinHotLibrary(%d): %w", id, uid, err))
						return
					}
				default:
					s.evictSweep()
				}
				totalOps.Add(1)
			}
		}(fid)
	}

	// ---- 4 Concurrent Erasers (racing every other goroutine on users 19..36 + 2 pool users) ----
	eraseTargets := make([]uint32, 0, (erasedEnd-erasedStart+1)+2)
	for uid := uint32(erasedStart); uid <= uint32(erasedEnd); uid++ {
		eraseTargets = append(eraseTargets, uid)
	}
	for k := range 2 {
		eraseTargets = append(eraseTargets, uint32(activeUsers+1+k))
	}
	var nextEraseIdx atomic.Int32
	for eid := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				idx := int(nextEraseIdx.Add(1) - 1)
				if idx >= len(eraseTargets) {
					return
				}
				uid := eraseTargets[idx]
				time.Sleep(time.Duration(20+id*7) * time.Millisecond)
				if err := s.EraseUser(uid, now+1000+int64(idx)); err != nil {
					recordErr(fmt.Errorf("eraser %d EraseUser(%d): %w", id, uid, err))
					return
				}
				erasedIDsMu.Lock()
				erasedIDs = append(erasedIDs, uid)
				erasedIDsMu.Unlock()
				erasedOK.Add(1)
				totalOps.Add(1)
			}
		}(eid)
	}

	// ---- 4 Verifiers / ActiveImportUsers Pollers ----
	for vid := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				if id < 2 {
					if err := s.VerifyInvariants(); err != nil {
						recordErr(fmt.Errorf("verifier %d VerifyInvariants: %w", id, err))
						return
					}
					verifyOK.Add(1)
					time.Sleep(40 * time.Millisecond)
				} else {
					ids := s.ActiveImportUsers()
					for _, uid := range ids {
						if uid == 0 {
							recordErr(fmt.Errorf("poller %d saw zero userID in ActiveImportUsers", id))
							return
						}
					}
					time.Sleep(5 * time.Millisecond)
				}
				totalOps.Add(1)
			}
		}(vid)
	}

	// ---- 4 Compactors (Compact + CompactForce concurrently with erasures!) ----
	for cid := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				var err error
				if (id+n)%2 == 0 {
					err = s.CompactForce()
				} else {
					err = s.Compact()
				}
				if err != nil {
					recordErr(fmt.Errorf("compactor %d: %w", id, err))
					return
				}
				compactsOK.Add(1)
				totalOps.Add(1)
				time.Sleep(25 * time.Millisecond)
			}
		}(cid)
	}

	// ---- 2 Hot Backup Goroutines ----
	for bid := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stopCh:
					return
				default:
				}
				dst := filepath.Join(backupRoot, fmt.Sprintf("bak-%d-%d", id, n))
				if err := s.Backup(dst); err != nil {
					recordErr(fmt.Errorf("backup %d iter %d: %w", id, n, err))
					return
				}
				lastBakMu.Lock()
				lastBakDir = dst
				lastBakMu.Unlock()
				backupsOK.Add(1)
				totalOps.Add(1)
				time.Sleep(40 * time.Millisecond)
			}
		}(bid)
	}

	// Wait until all scheduled erasures finish AND at least 1.5s of chaos has elapsed.
	deadline := time.Now().Add(15 * time.Second)
	minEnd := time.Now().Add(1500 * time.Millisecond)
	for {
		firstErrMu.Lock()
		fe := firstErr
		firstErrMu.Unlock()
		if fe != nil {
			break
		}
		if int(erasedOK.Load()) >= len(eraseTargets) && time.Now().After(minEnd) {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopAll()
	wg.Wait()

	if firstErr != nil {
		t.Fatalf("64-goroutine torture failed: %v", firstErr)
	}
	if int(erasedOK.Load()) != len(eraseTargets) {
		t.Fatalf("expected %d erasures to complete, got %d", len(eraseTargets), erasedOK.Load())
	}
	if shareCapHits.Load() == 0 {
		t.Fatalf("expected share link cap contention (MaxUserShareLinks/MaxGlobalShareLinks), got 0 hits")
	}

	// 1. VerifyInvariants() must finish cleanly (no infinite loop with erased slots!).
	verifyDone := make(chan error, 1)
	go func() { verifyDone <- s.VerifyInvariants() }()
	select {
	case err := <-verifyDone:
		check(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("VerifyInvariants hung (possible infinite loop on erased users)")
	}

	// 2. 2x CompactForce() must unlink every erased user's PZU1 file from users/.
	check(t, s.CompactForce())
	check(t, s.CompactForce())
	check(t, s.VerifyInvariants())

	for _, uid := range erasedIDs {
		assertNoUserPZU1Files(t, dir, uid)
		u, ok := s.GetUser(uid)
		if !ok || !u.Erased {
			t.Fatalf("erased user %d missing tombstone: ok=%v u=%+v", uid, ok, u)
		}
		expect(t, s.ViewLibrary(uid, func(LibraryView) error { return nil }), ErrNotFound)
	}

	// 3. Exact sum + erased == max conservation.
	liveB, liveR, liveL, liveJ := assertExactIDConservation(t, s)
	stStats := s.Stats()

	// 4. Final hot backup after 2x CompactForce.
	finalBak := filepath.Join(backupRoot, "final-backup")
	check(t, s.Backup(finalBak))
	check(t, s.Close())
	s = nil

	// 5. VerifyBackup, VerifyBackupStructural, InspectDir on live dir AND backups!
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
	rep := capture(InspectDir(dir)).must(t)
	if !rep.SnapshotValid || rep.WALCorruptOffset != -1 || rep.SnapshotCorruptUserFiles != 0 || rep.SnapshotMissingUserFiles != 0 || rep.IncompleteBackup {
		t.Fatalf("InspectDir(dir) reported issues: %+v", rep)
	}

	check(t, capture(VerifyBackup(finalBak)).err)
	check(t, capture(VerifyBackupStructural(finalBak)).err)
	bakRep := capture(InspectDir(finalBak)).must(t)
	if !bakRep.SnapshotValid || bakRep.WALCorruptOffset != -1 || bakRep.SnapshotCorruptUserFiles != 0 || bakRep.SnapshotMissingUserFiles != 0 || bakRep.IncompleteBackup {
		t.Fatalf("InspectDir(finalBak) reported issues: %+v", bakRep)
	}
	if lastBakDir != "" {
		check(t, capture(VerifyBackup(lastBakDir)).err)
		check(t, capture(VerifyBackupStructural(lastBakDir)).err)
	}

	// Reopen and verify invariants once more from clean cold boot.
	reopened := capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, reopened.VerifyInvariants())
	_, _, _, _ = assertExactIDConservation(t, reopened)
	check(t, reopened.Close())

	t.Logf("Phase4Torture64Goroutines: ops=%d erased=%d unlinked_checked=%d hydrations=%d flushes=%d compacts=%d backups=%d verifications=%d shareCapHits=%d live(B=%d,R=%d,L=%d,J=%d)",
		totalOps.Load(), erasedOK.Load(), len(erasedIDs), stStats.HydrationsTotal,
		flushesOK.Load(), compactsOK.Load(), backupsOK.Load(), verifyOK.Load(), shareCapHits.Load(),
		liveB, liveR, liveL, liveJ)
}

// ---------- Subprocess SIGKILL + Erasure Barrier Test ----------

const (
	p4SigkillEnv = "HB_PHASE4_SIGKILL_HELPER"
	p4SigkillDir = "HB_PHASE4_SIGKILL_DIR"
)

type p4SigkillReceipt struct {
	Kind   string `json:"kind"`
	UserID uint32 `json:"user_id,omitempty"`
	BookID uint32 `json:"book_id,omitempty"`
	WorkID uint32 `json:"work_id,omitempty"`
	LSN    uint64 `json:"lsn,omitempty"`
}

func TestPhase4SIGKILLHelper(t *testing.T) {
	if os.Getenv(p4SigkillEnv) != "1" {
		return
	}
	dir := os.Getenv(p4SigkillDir)
	s := capture(Open(dir, Options{
		DisableSync:          false,
		MaxResidentUsers:     4,
		UserIdleTTL:          20 * time.Millisecond,
		EvictInterval:        10 * time.Millisecond,
		MaxConcurrentFlushes: 2,
	})).must(t)

	var outMu sync.Mutex
	emit := func(r p4SigkillReceipt) error {
		outMu.Lock()
		defer outMu.Unlock()
		return json.NewEncoder(os.Stdout).Encode(r)
	}

	now := time.Now().Unix()
	errCh := make(chan error, 8)

	// Background writers hammering live users 1..6.
	for wid := range 3 {
		go func(id int) {
			for n := 0; ; n++ {
				uid := uint32(1 + (id+n)%6)
				workID := uint32(2 + ((id + n) % 7))
				b, err := s.PutUserBook(uid, model.UserBook{
					WorkID:    workID,
					Status:    model.StatusReading,
					AddedAt:   now,
					UpdatedAt: now + int64(n),
				})
				if err != nil {
					if errors.Is(err, ErrConflict) {
						continue
					}
					errCh <- fmt.Errorf("live writer %d uid=%d: %w", id, uid, err)
					return
				}
				if err := emit(p4SigkillReceipt{Kind: "book", UserID: uid, BookID: b.ID, WorkID: b.WorkID, LSN: s.LSN()}); err != nil {
					errCh <- err
					return
				}
			}
		}(wid)
	}

	// Background compactor racing erasures & writes.
	go func() {
		ticker := time.NewTicker(35 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if err := s.Compact(); err != nil {
				errCh <- fmt.Errorf("compact: %w", err)
				return
			}
		}
	}()

	// Erase users 7..10 first, emit receipts, then signal ready so parent SIGKILLs while 11..12 & compacts race!
	for uid := uint32(7); uid <= 10; uid++ {
		if err := s.EraseUser(uid, now+int64(uid)); err != nil {
			t.Fatalf("EraseUser(%d): %v", uid, err)
		}
		if err := emit(p4SigkillReceipt{Kind: "erased", UserID: uid, LSN: s.lastErasureLSN.Load()}); err != nil {
			t.Fatalf("emit erased %d: %v", uid, err)
		}
	}
	if err := emit(p4SigkillReceipt{Kind: "ready", LSN: s.LSN()}); err != nil {
		t.Fatalf("emit ready: %v", err)
	}

	// Continue erasing remaining targets (11..12) and compacting until SIGKILL hits.
	go func() {
		for uid := uint32(11); uid <= 12; uid++ {
			time.Sleep(15 * time.Millisecond)
			if err := s.EraseUser(uid, now+int64(uid)); err != nil {
				errCh <- fmt.Errorf("EraseUser(%d): %w", uid, err)
				return
			}
			if err := emit(p4SigkillReceipt{Kind: "erased", UserID: uid, LSN: s.lastErasureLSN.Load()}); err != nil {
				errCh <- err
				return
			}
		}
		for {
			time.Sleep(20 * time.Millisecond)
			if err := s.CompactForce(); err != nil {
				errCh <- fmt.Errorf("CompactForce: %w", err)
				return
			}
		}
	}()

	t.Fatal(<-errCh)
}

func TestPhase4SubprocessSIGKILLAndBarrier(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	now := time.Now().Unix()

	// Seed 8 works and 12 users (1..6 live survivors, 7..12 erasure targets).
	works := make([]model.Work, 8)
	for i := range works {
		works[i] = capture(s.PutWork(model.Work{
			Key:     fmt.Sprintf("sig-w-%d", i+1),
			Title:   fmt.Sprintf("SIGKILL Work %d", i+1),
			Authors: []string{"Author"},
		})).must(t)
	}
	type seededInfo struct {
		uid   uint32
		sess  [32]byte
		tok   [32]byte
		share [32]byte
	}
	seeded := make([]seededInfo, 12)
	for i := range 12 {
		u, _, _, _, _, sess, tok, share := populateUserFullState(
			t, s, works[0],
			fmt.Sprintf("sig-k-%d", i+1),
			fmt.Sprintf("siguser_%d", i+1),
			fmt.Sprintf("siguser_%d@example.test", i+1),
			now,
		)
		seeded[i] = seededInfo{uid: u.ID, sess: sess, tok: tok, share: share}
	}
	// Compact to establish a clean pre-erasure snapshot.bin containing ALL 12 users.
	check(t, s.CompactForce())
	preErasureSnap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	check(t, s.Close())

	// Spawn real child subprocess and SIGKILL it mid-flight!
	exe := capture(os.Executable()).must(t)
	cmd := exec.Command(exe, "-test.run=^TestPhase4SIGKILLHelper$")
	cmd.Env = append(os.Environ(), p4SigkillEnv+"=1", p4SigkillDir+"="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout := capture(cmd.StdoutPipe()).must(t)
	check(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	ready := make(chan struct{})
	drained := make(chan error, 1)
	var (
		receiptMu     sync.Mutex
		ackErased     = make(map[uint32]uint64)
		ackLiveBooks  = make(map[uint32]map[uint32]uint32) // uid -> workID -> bookID
		maxErasedLSN  uint64
		totalReceipts int
	)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var rec p4SigkillReceipt
			if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
				drained <- fmt.Errorf("bad receipt %q: %w", scanner.Bytes(), err)
				return
			}
			receiptMu.Lock()
			totalReceipts++
			switch rec.Kind {
			case "ready":
				close(ready)
			case "erased":
				ackErased[rec.UserID] = rec.LSN
				if rec.LSN > maxErasedLSN {
					maxErasedLSN = rec.LSN
				}
			case "book":
				if ackLiveBooks[rec.UserID] == nil {
					ackLiveBooks[rec.UserID] = make(map[uint32]uint32)
				}
				ackLiveBooks[rec.UserID][rec.WorkID] = rec.BookID
			}
			receiptMu.Unlock()
		}
		drained <- scanner.Err()
	}()

	select {
	case <-ready:
	case err := <-drained:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("SIGKILL helper exited before ready: %v\nstderr:\n%s", err, stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for SIGKILL helper readiness")
	}

	// Let child race erasures (11..12), writes, and compactions briefly before sending SIGKILL!
	time.Sleep(55 * time.Millisecond)
	check(t, syscall.Kill(cmd.Process.Pid, syscall.SIGKILL))
	check(t, <-drained)
	waitErr := cmd.Wait()
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if waitErr == nil || !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("expected child termination by SIGKILL, got err=%v status=%v\nstderr:\n%s", waitErr, ws, stderr.String())
	}

	// Reopen recovered store after SIGKILL!
	recovered := capture(Open(dir, Options{DisableSync: false})).must(t)
	check(t, recovered.VerifyInvariants())
	_, _, _, _ = assertExactIDConservation(t, recovered)

	// Verify erasure.barrier is present and covers maxErasedLSN!
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	check(t, err)
	if !hasBarrier || barrierLSN < maxErasedLSN {
		t.Fatalf("erasure.barrier = (%d, %v), want >= %d", barrierLSN, hasBarrier, maxErasedLSN)
	}

	// Verify every acknowledged erased user is durably erased with zero leaked state.
	for uid := range ackErased {
		u, found := recovered.GetUser(uid)
		if !found || !u.Erased {
			t.Fatalf("acknowledged erased user %d was NOT erased after SIGKILL: found=%v u=%+v", uid, found, u)
		}
		info := seeded[uid-1]
		if _, ok := recovered.GetSession(info.sess, now+10); ok {
			t.Fatalf("erased user %d session survived SIGKILL", uid)
		}
		if _, ok := recovered.GetAccessToken(info.tok); ok {
			t.Fatalf("erased user %d token survived SIGKILL", uid)
		}
		if _, ok := recovered.LookupShareLink(info.share, now+10); ok {
			t.Fatalf("erased user %d share link survived SIGKILL", uid)
		}
		expect(t, recovered.ViewLibrary(uid, func(LibraryView) error { return nil }), ErrNotFound)
	}

	// Verify all 6 live users (1..6) and their seeded + acknowledged books survived SIGKILL intact!
	for uid := uint32(1); uid <= 6; uid++ {
		u, found := recovered.GetUser(uid)
		if !found || u.Erased {
			t.Fatalf("live user %d missing or erased after SIGKILL: found=%v u=%+v", uid, found, u)
		}
		info := seeded[uid-1]
		if _, ok := recovered.GetSession(info.sess, now+10); !ok {
			t.Fatalf("live user %d session lost after SIGKILL", uid)
		}
		if _, ok := recovered.GetAccessToken(info.tok); !ok {
			t.Fatalf("live user %d token lost after SIGKILL", uid)
		}
		if _, ok := recovered.LookupShareLink(info.share, now+10); !ok {
			t.Fatalf("live user %d share link lost after SIGKILL", uid)
		}
		check(t, recovered.ViewLibrary(uid, func(v LibraryView) error {
			if _, ok := v.GetBook(works[0].ID); !ok {
				return fmt.Errorf("live user %d seeded book lost", uid)
			}
			for wid, bid := range ackLiveBooks[uid] {
				got, ok := v.GetBook(wid)
				if !ok || got.ID != bid {
					return fmt.Errorf("live user %d ack book (work=%d id=%d) missing/mismatch: ok=%v got=%+v", uid, wid, bid, ok, got)
				}
			}
			return nil
		}))
	}

	// 2x CompactForce() after SIGKILL recovery must unlink every erased user's PZU1 file.
	check(t, recovered.CompactForce())
	check(t, recovered.CompactForce())
	check(t, recovered.VerifyInvariants())
	for uid := uint32(7); uid <= 12; uid++ {
		u, _ := recovered.GetUser(uid)
		if u.Erased {
			assertNoUserPZU1Files(t, dir, uid)
		}
	}
	check(t, recovered.Close())

	// Verify recovered dir passes VerifyBackup, VerifyBackupStructural, InspectDir.
	check(t, capture(VerifyBackup(dir)).err)
	check(t, capture(VerifyBackupStructural(dir)).err)
	rep := capture(InspectDir(dir)).must(t)
	if !rep.SnapshotValid || rep.WALCorruptOffset != -1 || rep.SnapshotCorruptUserFiles != 0 || rep.SnapshotMissingUserFiles != 0 || rep.IncompleteBackup {
		t.Fatalf("InspectDir after SIGKILL recovery reported issues: %+v", rep)
	}

	// Plant the saved pre-erasure snapshot as snapshot.prev.bin alongside a corrupted snapshot.bin
	// and empty WAL: erasure.barrier MUST block SalvageDir from falling back to snapshot.prev.bin!
	salvageSrc := t.TempDir()
	copyStoreDir(t, dir, salvageSrc)
	check(t, os.WriteFile(filepath.Join(salvageSrc, "snapshot.bin"), []byte("corrupt-snapshot-after-sigkill"), 0600))
	check(t, os.WriteFile(filepath.Join(salvageSrc, "snapshot.prev.bin"), preErasureSnap, 0600))
	check(t, os.Truncate(filepath.Join(salvageSrc, "wal.log"), 0))

	_, err = SalvageDir(salvageSrc, filepath.Join(t.TempDir(), "salvage-out"))
	expect(t, err, ErrCorrupt)

	t.Logf("Phase4SubprocessSIGKILLAndBarrier: receipts=%d ackErased=%d barrierLSN=%d liveUsersIntact=6 preErasureFallbackBlocked=true",
		totalReceipts, len(ackErased), barrierLSN)
}

// ---------- Fuzz Target: FuzzPhase4StoreRecords ----------

func newFuzzInMemStore() *Store {
	now := int64(1700000000)
	s := newStore("")
	var sparse [2]uint32
	pWork, _ := encode(nil, &model.Work{ID: 1, Key: "w1", Title: "Dune"})
	_ = s.applyPayloadLSN(opWork, pWork, false, &sparse, 1)
	pU1, _ := encode(nil, &model.User{ID: 1, Key: "k1", Handle: "alice", Email: "a@e.test", CreatedAt: now})
	_ = s.applyPayloadLSN(opUser, pU1, false, &sparse, 2)
	pU2, _ := encode(nil, &model.User{ID: 2, Key: "k2", Handle: "bob", Email: "b@e.test", CreatedAt: now})
	_ = s.applyPayloadLSN(opUser, pU2, false, &sparse, 3)
	pBook, _ := encode(nil, &model.UserBook{ID: 1, UserID: 1, WorkID: 1, Status: model.StatusReading, AddedAt: now, UpdatedAt: now})
	_ = s.applyPayloadLSN(opBook, pBook, false, &sparse, 4)
	pRead, _ := encode(nil, &model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 1, Outcome: model.OutcomeInProgress})
	_ = s.applyPayloadLSN(opRead, pRead, false, &sparse, 5)
	pLog, _ := encode(nil, &logRecord{ProgressLog: model.ProgressLog{ID: 1, ReadThroughID: 1, LoggedAt: now, Unit: model.UnitPages, Value: 10}, user: 1})
	_ = s.applyPayloadLSN(opLog, pLog, false, &sparse, 6)
	pID, _ := encode(nil, &model.AuthIdentity{Provider: "github", SubjectID: "sub1", UserID: 1, CreatedAt: now})
	_ = s.applyPayloadLSN(opAuthIdentity, pID, false, &sparse, 7)
	pTok, _ := encode(nil, &model.AccessToken{ID: 1, TokenHash: testHash32("fuzz-tok-1"), UserID: 1, Label: "cli", Scopes: model.ScopeRead, CreatedAt: now})
	_ = s.applyPayloadLSN(opAccessToken, pTok, false, &sparse, 8)
	pSh, _ := encode(nil, &model.ShareLink{ID: 1, TokenHash: testHash32("fuzz-sh-1"), UserID: 1, Kind: model.ShareKindFavorites, CreatedAt: now, Rev: 1})
	_ = s.applyPayloadLSN(opShareLink, pSh, false, &sparse, 9)
	pErase2, _ := encode(nil, &userErase{user: 2, at: now + 1})
	_ = s.applyPayloadLSN(opEraseUser, pErase2, false, &sparse, 10)
	return s
}

func appendSnapRec(dst []byte, op byte, payload []byte) []byte {
	dst = append(dst, op)
	dst = byteOrder.AppendUint32(dst, uint32(len(payload)))
	return append(dst, payload...)
}

func buildValidFuzzSnapV2Body(withErased bool) []byte {
	var body []byte
	cnt := counts{1, 0, 2, 1, 1, 1}
	gseq := globalSeqRecord{
		maxBookID:    1,
		maxReadID:    1,
		maxLogID:     1,
		maxJobID:     0,
		lastGen:      1,
		shareLinkSeq: 1,
	}
	if withErased {
		gseq.erasedBooks = 1
		gseq.erasedReads = 1
		gseq.erasedLogs = 1
	}
	pCounts, _ := encode(nil, &cnt)
	pGSeq, _ := encode(nil, &gseq)
	w1 := model.Work{ID: 1, Key: "w1", Title: "Dune"}
	pWork, _ := encode(nil, &w1)
	u1 := model.User{ID: 1, Key: "k1", Handle: "alice", CreatedAt: 100}
	if withErased {
		u1.Handle = model.ErasedHandle(1)
		u1.Erased = true
		u1.ErasedAt = 200
	}
	u2 := model.User{ID: 2, Key: "k2", Handle: "bob", CreatedAt: 100}
	pU1, _ := encode(nil, &u1)
	pU2, _ := encode(nil, &u2)
	sh := model.ShareLink{ID: 1, TokenHash: testHash32("sh"), UserID: 2, Kind: model.ShareKindFavorites, CreatedAt: 100, Rev: 1}
	pSh, _ := encode(nil, &sh)

	body = appendSnapRec(body, recCounts, pCounts)
	body = appendSnapRec(body, recGlobalSeq, pGSeq)
	body = appendSnapRec(body, opWork, pWork)
	body = appendSnapRec(body, opUser, pU1)
	body = appendSnapRec(body, opUser, pU2)
	body = appendSnapRec(body, opShareLink, pSh)
	if !withErased {
		desc := userGenDesc{
			userID: 1, gen: 1, includedLSN: 5, byteLen: userFileHeader + crcSize,
			crc32: 1, bookCount: 1, readCount: 1, logCount: 1,
		}
		pDesc, _ := encode(nil, &desc)
		body = appendSnapRec(body, recUserGen, pDesc)
	}
	return body
}

// FuzzPhase4StoreRecords fuzzes TLV payloads for Phase 4 opcodes 30..34,
// opProgressNote (including tag 6 AnchorUnit), opSmartShelf (including tags 24..29),
// and readSnapshotBodyV2 with Erased users + erasedCounts, asserting zero panics
// and fail-closed invariants on corruption.
func FuzzPhase4StoreRecords(f *testing.F) {
	// Seed valid and edge-case payloads for opcodes 30..34, opProgressNote tag 6, opSmartShelf tags 24..29.
	pDelID, _ := encode(nil, &authIdentityDelete{provider: "github", subject: "sub1"})
	pScrub, _ := encode(nil, &tokenScrub{user: 1, id: 1, at: 500})
	pShare, _ := encode(nil, &model.ShareLink{
		ID: 1, TokenHash: testHash32("seed-sh"), UserID: 1, Kind: model.ShareKindWrapMonth,
		Year: 2026, Month: 6, Title: "June Wrap", ShowHandle: true, CreatedAt: 100, ExpiresAt: 999999, Rev: 2,
	})
	pDelShare, _ := encode(nil, &shareLinkDelete{user: 1, id: 1})
	pErase, _ := encode(nil, &userErase{user: 1, at: 500})
	pNotePages, _ := encode(nil, &progressNoteRecord{user: 1, id: 1, note: model.ProgressNote{Text: "hello", Kind: model.NoteQuote, Location: "p.10", AnchorUnit: model.UnitPages}})
	pNoteAudio, _ := encode(nil, &progressNoteRecord{user: 1, id: 1, note: model.ProgressNote{Text: "audio", Kind: model.NoteThought, Location: "01:02", AnchorUnit: model.UnitAudioSeconds}})
	pNoteBadAnchor := append(append([]byte(nil), pNotePages...), 6, 1, byte(model.UnitAnnotation))
	pSmart, _ := encode(nil, &smartShelfRecord{user: 1, shelf: model.SmartShelf{
		ID: 1, Name: "Phase3", ShelfSlot: -1, FavoriteOnly: true, Contributor: "Translator",
		DNFKind: model.DNFSoft, Abridged: model.AbridgedUnabridged, HasNotes: true, HasQuote: true, Sort: "pages_desc",
	}})
	pSmartBadDNF := append(append([]byte(nil), pSmart...), 26, 1, 9)
	pSmartBadAbridged := append(append([]byte(nil), pSmart...), 27, 1, 9)
	snapValidErased := buildValidFuzzSnapV2Body(true)
	snapValidLive := buildValidFuzzSnapV2Body(false)

	f.Add(opDeleteAuthIdentity, pDelID, snapValidErased)
	f.Add(opScrubAccessToken, pScrub, snapValidErased)
	f.Add(opShareLink, pShare, snapValidLive)
	f.Add(opDeleteShareLink, pDelShare, snapValidErased)
	f.Add(opEraseUser, pErase, snapValidErased)
	f.Add(opProgressNote, pNotePages, snapValidLive)
	f.Add(opProgressNote, pNoteAudio, snapValidLive)
	f.Add(opProgressNote, pNoteBadAnchor, snapValidErased)
	f.Add(opSmartShelf, pSmart, snapValidLive)
	f.Add(opSmartShelf, pSmartBadDNF, snapValidErased)
	f.Add(opSmartShelf, pSmartBadAbridged, snapValidErased)
	f.Add(opEraseUser, []byte{0x01, 0xff, 0xff}, []byte{recCounts, 0, 0, 0, 0})

	targetOps := [...]byte{
		opDeleteAuthIdentity,
		opScrubAccessToken,
		opShareLink,
		opDeleteShareLink,
		opEraseUser,
		opProgressNote,
		opSmartShelf,
	}

	f.Fuzz(func(t *testing.T, opSel byte, payload []byte, snapBody []byte) {
		if len(payload) > 4096 || len(snapBody) > 16384 {
			return
		}
		op := targetOps[int(opSel)%len(targetOps)]

		// 1. TLV framing & codec decode must never panic and must reject malformed records.
		_ = validateTLVFraming(payload)
		c := codec{src: payload, decoding: true}
		switch op {
		case opDeleteAuthIdentity:
			var v authIdentityDelete
			c.record(&v)
		case opScrubAccessToken:
			var v tokenScrub
			c.record(&v)
		case opShareLink:
			var v model.ShareLink
			c.record(&v)
			if !c.bad {
				_ = v.Validate()
			}
		case opDeleteShareLink:
			var v shareLinkDelete
			c.record(&v)
		case opEraseUser:
			var v userErase
			c.record(&v)
		case opProgressNote:
			var v progressNoteRecord
			c.record(&v)
			if !c.bad {
				if err := v.note.Validate(); err != nil {
					t.Fatalf("opProgressNote decoded with c.bad==false but note.Validate failed: %v (%+v)", err, v.note)
				}
				if v.note.AnchorUnit > model.UnitAudioSeconds {
					t.Fatalf("opProgressNote accepted invalid AnchorUnit %d", v.note.AnchorUnit)
				}
			}
		case opSmartShelf:
			var v smartShelfRecord
			c.record(&v)
			if !c.bad {
				if !v.shelf.DNFKind.Valid() || !v.shelf.Abridged.Valid() || len(v.shelf.Contributor) > 128 {
					t.Fatalf("opSmartShelf decoded invalid Phase 3 fields with c.bad==false: %+v", v.shelf)
				}
			}
		}

		// 2. applyPayloadLSN on a fresh in-memory store (WAL mode & snapshot mode) must never panic
		// and if accepted, store invariants must remain intact!
		for _, snapMode := range []bool{false, true} {
			ms := newFuzzInMemStore()
			var sparse [2]uint32
			err := ms.applyPayloadLSN(op, payload, snapMode, &sparse, 10)
			if err == nil {
				if snapMode && (op == opDeleteAuthIdentity || op == opScrubAccessToken || op == opDeleteShareLink || op == opEraseUser) {
					t.Fatalf("WAL-only op %d was unexpectedly accepted in snapshot mode", op)
				}
				if ierr := ms.verifyAccounts(); ierr != nil {
					t.Fatalf("op=%d snap=%v broke verifyAccounts: %v", op, snapMode, ierr)
				}
				if ierr := ms.verifyLibraries(); ierr != nil {
					t.Fatalf("op=%d snap=%v broke verifyLibraries: %v", op, snapMode, ierr)
				}
			}
		}

		// 3. Fuzz readSnapshotBodyV2 directly (both structural opts.store==nil AND full store load).
		// Construct a synthetic header + snapBody + valid CRC so we reach deep manifest validation!
		fullSize := uint64(snapHeader + len(snapBody) + crcSize)
		var hdr [snapHeader]byte
		copy(hdr[:4], snapMagic)
		byteOrder.PutUint32(hdr[4:8], snapVersionV2)
		byteOrder.PutUint64(hdr[8:16], 100)

		runReadSnap := func(target *Store) {
			sum := crc32.NewIEEE()
			_, _ = sum.Write(hdr[:])
			// Append valid CRC trailer so body parsing runs end-to-end.
			sumCopy := crc32.NewIEEE()
			_, _ = sumCopy.Write(hdr[:])
			_, _ = sumCopy.Write(snapBody)
			trailer := byteOrder.AppendUint32(nil, sumCopy.Sum32())

			raw := make([]byte, 0, len(snapBody)+crcSize)
			raw = append(raw, snapBody...)
			raw = append(raw, trailer...)
			br := bufio.NewReader(bytes.NewReader(raw))
			limited := &io.LimitedReader{R: br, N: int64(len(snapBody))}
			tee := io.TeeReader(limited, sum)

			_, err := readSnapshotBodyV2(tee, limited, br, sum, fullSize, 100, snapshotReadOpts{store: target})
			if err == nil && target != nil {
				// Fail-closed post-conditions on any accepted snapshot body:
				if target.erasedBooks > uint64(target.maxBookID) ||
					target.erasedReads > uint64(target.maxReadID) ||
					target.erasedLogs > uint64(target.maxLogID) ||
					target.erasedJobs > uint64(target.maxJobID) {
					t.Fatalf("readSnapshotBodyV2 accepted erasedCounts > maxID")
				}
				for uid, desc := range target.currentGens {
					if int(uid) < len(target.users) && target.users[uid].Erased {
						t.Fatalf("readSnapshotBodyV2 accepted recUserGen %+v for erased user %d", desc, uid)
					}
				}
				if ierr := target.verifyAccounts(); ierr != nil {
					t.Fatalf("readSnapshotBodyV2 accepted snapshot breaking verifyAccounts: %v", ierr)
				}
			}
		}

		// Structural check (store == nil).
		runReadSnap(nil)

		// Full load into fresh Store instance.
		runReadSnap(newStore(""))
	})
}

// ---------- Benchmark: BenchmarkEraseAndCompact ----------

func BenchmarkEraseAndCompact(b *testing.B) {
	dir := b.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(b)
	defer func() { _ = s.Close() }()

	now := time.Now().Unix()
	works := make([]model.Work, 20)
	for i := range works {
		works[i] = capture(s.PutWork(model.Work{
			Key:         fmt.Sprintf("be-w-%d", i+1),
			Title:       fmt.Sprintf("Bench Work %d", i+1),
			Authors:     []string{"Bench Author"},
			MedianPages: 300,
		})).must(b)
	}
	// Create one surviving anchor user with 10 books.
	anchor := capture(s.CreateUser(model.User{Key: "anchor", Handle: "anchor", CreatedAt: now})).must(b)
	for i := range 10 {
		_ = capture(s.PutUserBook(anchor.ID, model.UserBook{
			WorkID: works[i].ID, Status: model.StatusFinished, AddedAt: now, UpdatedAt: now,
		})).must(b)
	}
	check(b, s.CompactForce())

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		tag := fmt.Sprintf("v-%d", i)
		u := capture(s.CreateUser(model.User{
			Key:         "key-" + tag,
			Handle:      "user_" + tag,
			DisplayName: "Victim " + tag,
			Email:       tag + "@example.test",
			CreatedAt:   now,
		})).must(b)
		check(b, s.PutAuthIdentity(model.AuthIdentity{
			Provider: "github", SubjectID: "sub-" + tag, UserID: u.ID, CreatedAt: now,
		}))
		check(b, s.PutSession(model.Session{
			TokenHash: testHash32("sess-" + tag), UserID: u.ID, CSRFSecret: testHash32("csrf-" + tag),
			CreatedAt: now, ExpiresAt: now + 3600,
		}))
		_ = capture(s.PutAccessToken(model.AccessToken{
			TokenHash: testHash32("tok-" + tag), UserID: u.ID, Label: "cli", Scopes: model.ScopeRead | model.ScopeShare, CreatedAt: now,
		})).must(b)
		for k := range 4 {
			_ = capture(s.PutShareLink(model.ShareLink{
				TokenHash: testHash32(fmt.Sprintf("sh-%s-%d", tag, k)),
				UserID:    u.ID,
				Kind:      model.ShareKindFavorites,
				CreatedAt: now,
			}, now)).must(b)
		}
		for j := range 20 {
			bk := capture(s.PutUserBook(u.ID, model.UserBook{
				WorkID: works[j].ID, Status: model.StatusFinished, Favorite: j < 3, AddedAt: now, UpdatedAt: now,
			})).must(b)
			rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{
				UserBookID: bk.ID, WorkID: works[j].ID, Outcome: model.OutcomeFinished, EndedDate: 20260401,
			})).must(b)
			lg := capture(s.AppendProgress(u.ID, model.ProgressLog{
				ReadThroughID: rt.ID, LoggedAt: now, Unit: model.UnitPages, Value: 150,
			})).must(b)
			check(b, s.PutProgressNoteRecord(u.ID, lg.ID, model.ProgressNote{
				Text: "bench note", Kind: model.NoteQuote, Location: "p. 150", AnchorUnit: model.UnitPages,
			}))
		}
		// Materialize victim's PZU1 file on disk before timing EraseUser + 2x CompactForce().
		check(b, s.CompactForce())

		b.StartTimer()
		check(b, s.EraseUser(u.ID, now+100+int64(i)))
		check(b, s.CompactForce())
		check(b, s.CompactForce())
	}
}
