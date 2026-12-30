package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"hashbooks/internal/model"
)

const (
	stateCold uint8 = iota
	stateLoading
	stateHot
)

type loadAttempt struct {
	done chan struct{}
	err  error
}

// userSlot coordinates lazy cold hydration, pre-admission pinning, dirty tracking,
// bounded flushes, and intrusive resident-only LRU membership for a single user.
type userSlot struct {
	id uint32

	// stateMu is a leaf lock (may nest ONLY into pure leaf locks: genMu, dirtyMu,
	// lruMu, or activeImportsMu — never reversed, never nested among leaves, never across I/O).
	stateMu  sync.Mutex
	state    uint8
	loading  *loadAttempt
	pins     int32
	dirty    bool
	erased   bool
	flushSeq uint64

	// Lock-free atomic metadata readable without acquiring stateMu.
	erasedAtomic      atomic.Bool   // mirror of erased (mutated under stateMu)
	pinsAtomic        atomic.Int32  // mirror of pins (mutated under stateMu)
	lastMutLSN        atomic.Uint64 // updated monotonically under slot.mu + stateMu (or single-threaded restore)
	lastAccess        atomic.Int64  // monotonic nanoseconds since Store.startTime
	activeImportCount atomic.Uint32 // exact count of ImportPending + ImportRunning jobs

	// flushMu serializes disk flushes for this user. Never acquire walMu under flushMu.
	flushMu sync.Mutex

	// mu guards lib; lib is non-nil iff state == stateHot.
	mu  sync.RWMutex
	lib *userLibrary

	// Intrusive doubly-linked resident-only LRU pointers (owned exclusively by Store.lruMu).
	lruPrev *userSlot
	lruNext *userSlot
	lruIn   bool
}

func newUserLibrary() *userLibrary {
	return &userLibrary{
		books:  make([]model.UserBook, 1),
		reads:  make([]model.ReadThrough, 1),
		logs:   make([]model.ProgressLog, 1),
		byWork: make(map[uint32]uint32),
	}
}

func newHotUserSlot(id uint32, lib *userLibrary) *userSlot {
	return &userSlot{
		id:    id,
		state: stateHot,
		lib:   lib,
	}
}

func newColdUserSlot(id uint32) *userSlot {
	return &userSlot{
		id:    id,
		state: stateCold,
	}
}

func (lib *userLibrary) hasPersistedState() bool {
	if lib == nil {
		return false
	}
	return len(lib.books) > 1 ||
		len(lib.reads) > 1 ||
		len(lib.logs) > 1 ||
		len(lib.jobs) > 0 ||
		len(lib.shelves) > 0 ||
		len(lib.smartShelves) > 0 ||
		lib.nextSmartShelf > 0 ||
		len(lib.bookText) > 0 ||
		len(lib.reasons) > 0 ||
		len(lib.readTranslators) > 0 ||
		len(lib.notes) > 0 ||
		len(lib.rows) > 0
}

func (s *Store) nowMono() int64 {
	return time.Since(s.startTime).Nanoseconds()
}

func (s *Store) recordBgErr(err error) {
	if err == nil {
		return
	}
	s.bgErrMu.Lock()
	s.bgErrs++
	s.bgErrsAtomic.Store(s.bgErrs)
	s.lastBgErr = err
	s.bgErrMu.Unlock()
}

// BackgroundError reports the number of background eviction/GC errors and the most recent error.
func (s *Store) BackgroundError() (uint64, error) {
	s.bgErrMu.Lock()
	n, err := s.bgErrs, s.lastBgErr
	s.bgErrMu.Unlock()
	return n, err
}

// --- Intrusive Resident-Only LRU (head = MRU, tail = LRU) ---
// lruMu is a pure leaf lock (never acquires any other lock).

func (s *Store) lruAdd(slot *userSlot) {
	s.lruMu.Lock()
	if slot.lruIn {
		if s.lruHead != slot {
			s.lruMoveToFrontLocked(slot)
			s.lruHeadPtr.Store(slot)
		}
		s.lruMu.Unlock()
		return
	}
	slot.lruPrev = nil
	slot.lruNext = s.lruHead
	if s.lruHead != nil {
		s.lruHead.lruPrev = slot
	} else {
		s.lruTail = slot
	}
	s.lruHead = slot
	slot.lruIn = true
	s.residentCount++
	s.residentUsersAtomic.Store(int64(s.residentCount))
	s.lruHeadPtr.Store(slot)
	s.lruMu.Unlock()
}

func (s *Store) lruRemove(slot *userSlot) {
	s.lruMu.Lock()
	if !slot.lruIn {
		s.lruMu.Unlock()
		return
	}
	if s.lruCursor == slot {
		s.lruCursor = slot.lruPrev
	}
	if slot.lruPrev != nil {
		slot.lruPrev.lruNext = slot.lruNext
	} else {
		s.lruHead = slot.lruNext
	}
	if slot.lruNext != nil {
		slot.lruNext.lruPrev = slot.lruPrev
	} else {
		s.lruTail = slot.lruPrev
	}
	slot.lruPrev = nil
	slot.lruNext = nil
	slot.lruIn = false
	s.residentCount--
	s.residentUsersAtomic.Store(int64(s.residentCount))
	s.lruHeadPtr.Store(s.lruHead)
	s.lruMu.Unlock()
}

func (s *Store) lruTouch(slot *userSlot) {
	if s.lruHeadPtr.Load() == slot {
		return
	}
	s.lruMu.Lock()
	if slot.lruIn && s.lruHead != slot {
		s.lruMoveToFrontLocked(slot)
		s.lruHeadPtr.Store(slot)
	}
	s.lruMu.Unlock()
}

func (s *Store) lruMoveToFrontLocked(slot *userSlot) {
	if s.lruCursor == slot {
		s.lruCursor = slot.lruPrev
	}
	if slot.lruPrev != nil {
		slot.lruPrev.lruNext = slot.lruNext
	}
	if slot.lruNext != nil {
		slot.lruNext.lruPrev = slot.lruPrev
	} else {
		s.lruTail = slot.lruPrev
	}
	slot.lruPrev = nil
	slot.lruNext = s.lruHead
	if s.lruHead != nil {
		s.lruHead.lruPrev = slot
	} else {
		s.lruTail = slot
	}
	s.lruHead = slot
}

func (s *Store) residentUsersCount() int {
	return int(s.residentUsersAtomic.Load())
}

// --- Pre-Admission Pinning & Singleflight Cold Hydration ---

func (s *Store) pinHotLibrary(userID uint32) (*userSlot, error) {
	s.libsMu.RLock()
	if !exists(userID, len(s.libs)) {
		s.libsMu.RUnlock()
		return nil, ErrNotFound
	}
	slot := s.libs[userID]
	s.libsMu.RUnlock()

	for {
		slot.stateMu.Lock()
		if slot.erased {
			slot.stateMu.Unlock()
			return nil, ErrNotFound
		}
		switch slot.state {
		case stateHot:
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			if s.opts.UserIdleTTL > 0 {
				slot.lastAccess.Store(s.nowMono())
			}
			slot.stateMu.Unlock()
			s.lruTouch(slot)
			return slot, nil

		case stateLoading:
			attempt := slot.loading
			slot.stateMu.Unlock()
			<-attempt.done
			if attempt.err != nil {
				return nil, attempt.err
			}

		case stateCold:
			attempt := &loadAttempt{done: make(chan struct{})}
			slot.state = stateLoading
			slot.loading = attempt
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			slot.stateMu.Unlock()

			lib, err := s.hydrateUserFromDisk(userID)
			if err != nil {
				slot.stateMu.Lock()
				slot.state = stateCold
				slot.loading = nil
				slot.pins--
				slot.pinsAtomic.Store(slot.pins)
				slot.stateMu.Unlock()
				attempt.err = err
				close(attempt.done)
				return nil, err
			}

			slot.stateMu.Lock()
			if slot.erased {
				slot.state = stateCold
				slot.lib = nil
				slot.loading = nil
				slot.pins--
				slot.pinsAtomic.Store(slot.pins)
				slot.stateMu.Unlock()
				attempt.err = ErrNotFound
				close(attempt.done)
				return nil, ErrNotFound
			}
			slot.lib = lib
			slot.state = stateHot
			slot.loading = nil
			if s.opts.UserIdleTTL > 0 {
				slot.lastAccess.Store(s.nowMono())
			}
			s.lruAdd(slot)
			slot.stateMu.Unlock()

			close(attempt.done)
			s.maybeNudgeEvictor()
			return slot, nil
		}
	}
}

func (s *Store) unpinLibrary(slot *userSlot) {
	if slot == nil {
		return
	}
	slot.stateMu.Lock()
	slot.pins--
	slot.pinsAtomic.Store(slot.pins)
	if slot.erased {
		if slot.pins == 0 && slot.state == stateHot {
			s.lruRemove(slot)
			slot.lib = nil
			slot.state = stateCold
		}
		slot.stateMu.Unlock()
		return
	}
	touch := s.opts.UserIdleTTL > 0
	if touch {
		slot.lastAccess.Store(s.nowMono())
	}
	slot.stateMu.Unlock()
	if touch {
		s.lruTouch(slot)
	}
}

func (s *Store) hydrateUserFromDisk(userID uint32) (*userLibrary, error) {
	if s.fault != nil {
		if err := s.fault("user.hydrate"); err != nil {
			return nil, err
		}
	}
	// Read activeGens FIRST, THEN read atomic max*ID bounds so happens-before
	// guarantees max*ID >= all IDs in any legitimately published generation (B7).
	s.genMu.Lock()
	desc, ok := s.activeGens[userID]
	if ok && desc.gen != 0 {
		if s.genPins == nil {
			s.genPins = make(map[userGenKey]uint32)
		}
		s.genPins[userGenKey{userID: userID, gen: desc.gen}]++
	}
	s.genMu.Unlock()

	if !ok || desc.gen == 0 {
		return newUserLibrary(), nil
	}
	defer s.unpinGen(userID, desc.gen)

	maxBook := s.maxBookIDAtomic.Load()
	maxRead := s.maxReadIDAtomic.Load()
	maxLog := s.maxLogIDAtomic.Load()
	maxJob := s.maxJobIDAtomic.Load()

	path := userGenPath(s.dir, userID, desc.gen)
	lib, err := readUserGenFileDesc(path, desc, maxBook, maxRead, maxLog, maxJob, nil)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w %q", errMissingUserGen, path)
		}
		return nil, err
	}

	s.catalogMu.RLock()
	refErr := s.verifyLibraryCatalogRefsLocked(userID, lib)
	s.catalogMu.RUnlock()
	if refErr != nil {
		return nil, refErr
	}
	s.hydrationsTotal.Add(1)
	return lib, nil
}

// hydrateColdSlotForRecovery eagerly loads a cold user during single-threaded
// Open(), VerifyBackup(), or SalvageDir(). Missing referenced files return ErrCorrupt.
func (s *Store) hydrateColdSlotForRecovery(userID uint32) error {
	if !exists(userID, len(s.libs)) {
		return ErrNotFound
	}
	slot := s.libs[userID]
	if s.users[userID].Erased || slot.erased {
		return ErrCorrupt
	}
	if slot.state == stateHot {
		return nil
	}
	desc, ok := s.currentGens[userID]
	var lib *userLibrary
	if !ok || desc.gen == 0 {
		lib = newUserLibrary()
	} else {
		path := userGenPath(s.dir, userID, desc.gen)
		var err error
		lib, err = readUserGenFileDesc(path, desc, s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID, func(work, ed uint32) error {
			return s.checkWorkEditionForUser(userID, work, ed)
		})
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w %q", errMissingUserGen, path)
			}
			return err
		}
		s.hydrationsTotal.Add(1)
	}
	slot.lib = lib
	slot.state = stateHot
	if s.opts.UserIdleTTL > 0 {
		slot.lastAccess.Store(s.nowMono())
	}
	s.lruAdd(slot)
	return nil
}

func (s *Store) verifyLibraryCatalogRefsLocked(userID uint32, lib *userLibrary) error {
	for i := 1; i < len(lib.books); i++ {
		if err := s.checkWorkEditionForUser(userID, lib.books[i].WorkID, lib.books[i].EditionID); err != nil {
			return fmt.Errorf("%w: book %d catalog reference: %v", ErrCorrupt, lib.books[i].ID, err)
		}
	}
	for i := 1; i < len(lib.reads); i++ {
		if err := s.checkWorkEditionForUser(userID, lib.reads[i].WorkID, lib.reads[i].EditionID); err != nil {
			return fmt.Errorf("%w: read %d catalog reference: %v", ErrCorrupt, lib.reads[i].ID, err)
		}
	}
	for _, rowMap := range lib.rows {
		for _, row := range rowMap {
			if row.ResolvedWorkID != 0 {
				if err := s.checkWorkEditionForUser(userID, row.ResolvedWorkID, row.ResolvedEditionID); err != nil {
					return fmt.Errorf("%w: import row %d/%d catalog reference: %v", ErrCorrupt, row.JobID, row.RowIndex, err)
				}
			}
		}
	}
	return nil
}

func isActiveImportStatus(st model.ImportJobStatus) bool {
	return st == model.ImportPending || st == model.ImportRunning
}

func (s *Store) setActiveImportIndex(userID uint32, active bool) {
	s.activeImportsMu.Lock()
	if active {
		if s.activeImports == nil {
			s.activeImports = make(map[uint32]struct{})
		}
		s.activeImports[userID] = struct{}{}
	} else {
		delete(s.activeImports, userID)
	}
	s.activeImportUsersAtomic.Store(int64(len(s.activeImports)))
	s.activeImportsMu.Unlock()
}

// appliedUser advances the store LSN (when not recovering), updates per-slot
// mutation LSN / activeImportCount, and registers userID in dirtyUsers.
// Callers must hold slot.mu.Lock().
func (s *Store) appliedUser(slot *userSlot, m mutation, activeImportDelta int32) {
	var mutLSN uint64
	if m.mode == recovery {
		mutLSN = m.lsn
	} else {
		mutLSN = s.lsn.Add(1)
	}
	slot.stateMu.Lock()
	if mutLSN > slot.lastMutLSN.Load() {
		slot.lastMutLSN.Store(mutLSN)
	}
	if activeImportDelta != 0 {
		prev := slot.activeImportCount.Load()
		next := int64(prev) + int64(activeImportDelta)
		if next < 0 {
			next = 0
		}
		slot.activeImportCount.Store(uint32(next))
		if prev == 0 && next > 0 {
			s.setActiveImportIndex(slot.id, true)
		} else if prev > 0 && next == 0 {
			s.setActiveImportIndex(slot.id, false)
		}
	}
	if !slot.dirty {
		slot.dirty = true
		s.dirtyMu.Lock()
		if s.dirtyUsers == nil {
			s.dirtyUsers = make(map[uint32]struct{})
		}
		s.dirtyUsers[slot.id] = struct{}{}
		s.dirtyUsersAtomic.Store(int64(len(s.dirtyUsers)))
		s.dirtyMu.Unlock()
	}
	slot.stateMu.Unlock()
}

func (s *Store) snapshotDirtyUserIDs() []uint32 {
	s.dirtyMu.Lock()
	if len(s.dirtyUsers) == 0 {
		s.dirtyMu.Unlock()
		return nil
	}
	ids := make([]uint32, 0, len(s.dirtyUsers))
	for uid := range s.dirtyUsers {
		ids = append(ids, uid)
	}
	s.dirtyMu.Unlock()
	slices.Sort(ids)
	return ids
}

// ActiveImportUsers returns a sorted slice of user IDs with at least one
// pending or running import job in O(active) time without hydrating cold users (P6).
func (s *Store) ActiveImportUsers() []uint32 {
	if !s.enterOp() {
		return nil
	}
	defer s.leaveOp()
	s.activeImportsMu.Lock()
	if len(s.activeImports) == 0 {
		s.activeImportsMu.Unlock()
		return nil
	}
	out := make([]uint32, 0, len(s.activeImports))
	for uid := range s.activeImports {
		out = append(out, uid)
	}
	s.activeImportsMu.Unlock()
	if len(out) > 1 {
		slices.Sort(out)
	}
	return out
}

// --- Flushing & Eviction ---

func (s *Store) maxConcurrentFlushes() int {
	if s.opts.MaxConcurrentFlushes > 0 {
		return s.opts.MaxConcurrentFlushes
	}
	return max(2, runtime.NumCPU()/2)
}

func (s *Store) preflushDirtyUsers(forceSync bool) (map[userGenKey]struct{}, error) {
	ids := s.snapshotDirtyUserIDs()
	if len(ids) == 0 {
		return nil, nil
	}
	workers := min(len(ids), s.maxConcurrentFlushes())
	if workers <= 1 {
		var flushed map[userGenKey]struct{}
		for _, uid := range ids {
			s.libsMu.RLock()
			var slot *userSlot
			if exists(uid, len(s.libs)) {
				slot = s.libs[uid]
			}
			s.libsMu.RUnlock()
			if slot == nil {
				continue
			}
			desc, err := s.flushSlot(slot, false, false, true, forceSync)
			if err != nil {
				return nil, err
			}
			if desc.gen != 0 {
				if flushed == nil {
					flushed = make(map[userGenKey]struct{}, len(ids))
				}
				flushed[userGenKey{userID: desc.userID, gen: desc.gen}] = struct{}{}
			}
		}
		return flushed, nil
	}

	var (
		nextIdx  atomic.Int64
		failed   atomic.Bool
		mu       sync.Mutex
		firstErr error
		flushed  map[userGenKey]struct{}
		wg       sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if failed.Load() {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(ids) {
					return
				}
				uid := ids[i]
				s.libsMu.RLock()
				var slot *userSlot
				if exists(uid, len(s.libs)) {
					slot = s.libs[uid]
				}
				s.libsMu.RUnlock()
				if slot == nil {
					continue
				}
				desc, err := s.flushSlot(slot, false, false, true, forceSync)
				if err != nil {
					failed.Store(true)
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				if desc.gen != 0 {
					mu.Lock()
					if flushed == nil {
						flushed = make(map[userGenKey]struct{}, len(ids))
					}
					flushed[userGenKey{userID: desc.userID, gen: desc.gen}] = struct{}{}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return flushed, nil
}

// flushSlotLocked flushes a dirty user while the caller holds s.walMu.
// Always writes durably synced PZU1 files for checkpoints/backups (B3).
func (s *Store) flushSlotLocked(slot *userSlot) (userGenDesc, error) {
	return s.flushSlot(slot, false, false, false, true)
}

// flushDirtySlotsLocked flushes all given dirty user IDs while the caller holds s.walMu,
// using bounded parallel workers when more than one user needs flushing.
func (s *Store) flushDirtySlotsLocked(ids []uint32, verified map[userGenKey]struct{}) error {
	if len(ids) == 0 {
		return nil
	}
	workers := min(len(ids), s.maxConcurrentFlushes())
	if workers <= 1 {
		for _, uid := range ids {
			if !exists(uid, len(s.libs)) {
				continue
			}
			desc, err := s.flushSlotLocked(s.libs[uid])
			if err != nil {
				return err
			}
			if desc.gen != 0 && verified != nil {
				verified[userGenKey{userID: desc.userID, gen: desc.gen}] = struct{}{}
			}
		}
		return nil
	}

	var (
		nextIdx  atomic.Int64
		failed   atomic.Bool
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if failed.Load() {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(ids) {
					return
				}
				uid := ids[i]
				if !exists(uid, len(s.libs)) {
					continue
				}
				desc, err := s.flushSlotLocked(s.libs[uid])
				if err != nil {
					failed.Store(true)
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				if desc.gen != 0 && verified != nil {
					mu.Lock()
					verified[userGenKey{userID: desc.userID, gen: desc.gen}] = struct{}{}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// flushSlot streams an immutable PZU1 generation for slot if dirty using O(64 KiB)
// pooled bufio.Writer memory (P3/P5), publishes activeGens BEFORE clearing dirtyUsers (B1),
// tracks unsynced status when written with DisableSync (B3), and drops to stateCold
// with zero allocations when evictIfClean && pins == 0 (P10).
func (s *Store) flushSlot(slot *userSlot, prePinned bool, evictIfClean bool, useSem bool, forceSync bool) (userGenDesc, error) {
	pinned := prePinned
	defer func() {
		if pinned {
			s.unpinLibrary(slot)
		}
	}()

	if useSem && s.flushSem != nil {
		s.flushSem <- struct{}{}
		defer func() { <-s.flushSem }()
	}

	slot.flushMu.Lock()
	defer slot.flushMu.Unlock()

	slot.stateMu.Lock()
	if slot.erased {
		if pinned {
			slot.pins--
			slot.pinsAtomic.Store(slot.pins)
			pinned = false
			if slot.pins == 0 && slot.state == stateHot {
				s.lruRemove(slot)
				slot.lib = nil
				slot.state = stateCold
			}
		}
		slot.stateMu.Unlock()
		return userGenDesc{}, nil
	}
	if !pinned {
		if slot.state != stateHot || !slot.dirty {
			slot.stateMu.Unlock()
			return userGenDesc{}, nil
		}
		slot.pins++
		slot.pinsAtomic.Store(slot.pins)
		pinned = true
	} else if slot.state != stateHot {
		slot.stateMu.Unlock()
		return userGenDesc{}, nil
	} else if !slot.dirty {
		if evictIfClean && slot.pins == 1 {
			slot.pins = 0
			slot.pinsAtomic.Store(0)
			pinned = false
			s.lruRemove(slot)
			slot.lib = nil
			slot.state = stateCold
			s.cleanEvictionsTotal.Add(1)
		}
		slot.stateMu.Unlock()
		return userGenDesc{}, nil
	}
	slot.stateMu.Unlock()

	// Ensure users/ and shard dir exist (rejecting symlinks via Lstat — B12)
	// before taking slot.mu.RLock().
	usersDir := filepath.Join(s.dir, "users")
	shardDir := userShardDir(s.dir, slot.id)

	// Check emptiness first under slot.mu.RLock() so empty libraries do zero disk I/O.
	var (
		snapLSN       uint64
		startFlushSeq uint64
		erased        bool
		empty         bool
		gen           uint64
		desc          userGenDesc
		tmp           *os.File
		tmpName       string
		keepTmp       bool
		err           error
	)
	slot.mu.RLock()
	slot.stateMu.Lock()
	snapLSN = slot.lastMutLSN.Load()
	startFlushSeq = slot.flushSeq
	erased = slot.erased
	slot.stateMu.Unlock()
	empty = erased || !slot.lib.hasPersistedState()
	slot.mu.RUnlock()
	if erased {
		return userGenDesc{}, nil
	}

	if !empty {
		if _, err = ensureUserDir(usersDir); err != nil {
			return userGenDesc{}, err
		}
		if _, err = ensureUserDir(shardDir); err != nil {
			return userGenDesc{}, err
		}
		gen, err = s.nextUserGen()
		if err != nil {
			return userGenDesc{}, err
		}
		s.pinGen(slot.id, gen)

		tmp, err = os.CreateTemp(shardDir, fmt.Sprintf(".u-%d-*.tmp", slot.id))
		if err != nil {
			s.unpinGen(slot.id, gen)
			return userGenDesc{}, err
		}
		tmpName = tmp.Name()
		defer func() {
			if !keepTmp && tmpName != "" {
				_ = os.Remove(tmpName)
			}
		}()

		// Stream directly through pooled 64 KiB bufio.Writer under slot.mu.RLock() (P3/P5),
		// re-reading snapLSN & emptiness under the same read lock so bytes match snapLSN exactly.
		slot.mu.RLock()
		slot.stateMu.Lock()
		snapLSN = slot.lastMutLSN.Load()
		startFlushSeq = slot.flushSeq
		erased = slot.erased
		slot.stateMu.Unlock()
		empty = erased || !slot.lib.hasPersistedState()
		if !empty {
			desc, err = encodeUserGenStream(tmp, slot.id, gen, snapLSN, slot.lib)
		}
		slot.mu.RUnlock()

		if err != nil || empty {
			_ = tmp.Close()
			s.unpinGen(slot.id, gen)
			if err != nil {
				return userGenDesc{}, err
			}
			if erased {
				return userGenDesc{}, nil
			}
			// Became empty between checks; proceed with empty publish below.
			gen = 0
		}
	}

	// Perform Sync, Close, Rename, and dir-sync OUTSIDE every lock.
	durable := forceSync || !s.opts.DisableSync
	var verifiedStamp userGenFileStamp
	if !empty {
		finalPath := userGenPath(s.dir, slot.id, gen)
		if s.fault != nil {
			err = s.fault("user.flush")
		}
		var tmpStamp userGenFileStamp
		if err == nil && durable {
			err = tmp.Sync()
			if err == nil {
				if fi, serr := tmp.Stat(); serr == nil {
					tmpStamp = extractUserGenStamp(fi)
				}
			}
		}
		if err = errors.Join(err, tmp.Close()); err != nil {
			s.unpinGen(slot.id, gen)
			return userGenDesc{}, err
		}
		if err = os.Rename(tmpName, finalPath); err != nil {
			s.unpinGen(slot.id, gen)
			return userGenDesc{}, err
		}
		keepTmp = true
		if durable {
			if err = s.syncUserDirAncestry(slot.id); err != nil {
				s.unpinGen(slot.id, gen)
				return userGenDesc{}, err
			}
			if tmpStamp.valid {
				if stamp, ok, lerr := lstatUserGenStamp(finalPath); lerr == nil && ok &&
					uint64(stamp.size) == desc.byteLen &&
					stamp.sameInodeAndMtime(tmpStamp) &&
					stamp.nlink == tmpStamp.nlink {
					verifiedStamp = stamp
				}
			}
		}
	}

	// Publish generation to activeGens BEFORE clearing dirtyUsers (B1)!
	// Both happen atomically under slot.stateMu (nesting sequentially into pure leaf
	// genMu then pure leaf dirtyMu, then optionally pure leaf lruMu for zero-alloc eviction P10).
	raced := false
	var publishedDesc userGenDesc
	slot.stateMu.Lock()
	slot.pins--
	slot.pinsAtomic.Store(slot.pins)
	pinned = false
	if !slot.erased && slot.flushSeq == startFlushSeq && slot.lastMutLSN.Load() == snapLSN {
		if empty {
			s.publishActiveGenOpts(userGenDesc{userID: slot.id, gen: 0}, false, false)
		} else {
			s.publishActiveGenOpts(desc, true, !durable)
			publishedDesc = desc
		}
		if slot.dirty {
			slot.dirty = false
			s.dirtyMu.Lock()
			delete(s.dirtyUsers, slot.id)
			s.dirtyUsersAtomic.Store(int64(len(s.dirtyUsers)))
			s.dirtyMu.Unlock()
		}
		if evictIfClean && slot.pins == 0 && slot.state == stateHot {
			s.lruRemove(slot)
			slot.lib = nil
			slot.state = stateCold
			s.dirtyEvictionsTotal.Add(1)
		}
	} else {
		raced = true
		if slot.erased && slot.pins == 0 && slot.state == stateHot {
			s.lruRemove(slot)
			slot.lib = nil
			slot.state = stateCold
		}
	}
	slot.stateMu.Unlock()

	if raced && !empty {
		// Concurrent mutation or erasure raced with flush: unpin and remove orphan runtime file.
		s.unpinGen(slot.id, gen)
		_ = os.Remove(userGenPath(s.dir, slot.id, gen))
		return userGenDesc{}, nil
	}
	if !empty && verifiedStamp.valid {
		s.recordVerifiedGen(slot.id, gen, verifiedStamp)
	}
	return publishedDesc, nil
}

// evictCleanSlot drops an unpinned clean hot slot directly to stateCold with 0 allocations (P10).
func (s *Store) evictCleanSlot(slot *userSlot) bool {
	slot.stateMu.Lock()
	if slot.state != stateHot || slot.pins != 0 || slot.dirty {
		slot.stateMu.Unlock()
		return false
	}
	s.lruRemove(slot)
	slot.lib = nil
	slot.state = stateCold
	slot.stateMu.Unlock()
	s.cleanEvictionsTotal.Add(1)
	return true
}

func (s *Store) evictSweep() {
	if !s.enterOp() {
		return
	}
	defer s.leaveOp()

	ttl := s.opts.UserIdleTTL
	maxRes := s.opts.MaxResidentUsers
	if ttl <= 0 && maxRes <= 0 {
		return
	}

	const (
		candBatchCap = 64
		maxTailScan  = 256
	)
	var candBuf [candBatchCap]*userSlot
	var dirtyBuf [candBatchCap]*userSlot

	for range 16 {
		if s.closing.Load() {
			return
		}
		now := s.nowMono()
		idleCutoff := now - int64(ttl)

		// Bounded-lock-hold O(1)-memory LRU scan starting from s.lruTail on every pass
		// (P2 + P12 + Astra M3 + M-A). s.lruCursor is used ONLY transiently between
		// 256-hop lock chunks within the same pass when skipping pinned tail entries,
		// and is always cleared before evicting or returning so strict LRU order is
		// preserved across sweeps.
		candidates := candBuf[:0]
		var excess int
		scanBudget := max(s.residentUsersCount(), maxTailScan) + maxTailScan
		firstChunk := true
		for len(candidates) < candBatchCap && scanBudget > 0 {
			if s.closing.Load() {
				s.lruMu.Lock()
				s.lruCursor = nil
				s.lruMu.Unlock()
				return
			}
			s.lruMu.Lock()
			excess = 0
			if maxRes > 0 && s.residentCount > maxRes {
				excess = s.residentCount - maxRes
			}
			var cur *userSlot
			if firstChunk {
				cur = s.lruTail
				firstChunk = false
			} else {
				cur = s.lruCursor
			}
			target := candBatchCap
			if ttl <= 0 {
				if excess <= 0 {
					target = 0
				} else if excess+8 < target {
					target = excess + 8
				}
			}
			scanned := 0
			stopEarly := false
			for cur != nil && len(candidates) < target && scanned < maxTailScan {
				scanned++
				needForCap := excess > 0
				needForTTL := ttl > 0 && cur.lastAccess.Load() <= idleCutoff
				if !needForCap && !needForTTL {
					stopEarly = true
					break
				}
				next := cur.lruPrev
				// Skip pinned slots without counting them against the candidate cap (P12).
				if cur.pinsAtomic.Load() == 0 {
					candidates = append(candidates, cur)
				}
				cur = next
			}
			scanBudget -= scanned
			continuePass := cur != nil && !stopEarly && len(candidates) < target && scanBudget > 0 && scanned == maxTailScan
			if continuePass {
				s.lruCursor = cur
			} else {
				s.lruCursor = nil
			}
			s.lruMu.Unlock()

			if !continuePass {
				break
			}
		}

		if len(candidates) == 0 {
			return
		}

		dirtyBatch := dirtyBuf[:0]
		cleanEvicted := 0
		remainingExcess := excess
		for _, slot := range candidates {
			if s.closing.Load() {
				break
			}
			needCap := maxRes > 0 && remainingExcess > 0
			if !needCap && ttl <= 0 {
				break
			}

			slot.stateMu.Lock()
			// Drop erased unpinned slots directly without flushing.
			if slot.erased {
				if slot.pins == 0 && slot.state == stateHot {
					s.lruRemove(slot)
					slot.lib = nil
					slot.state = stateCold
				}
				slot.stateMu.Unlock()
				continue
			}
			// Re-verify eligibility (state, pins, and fresh lastAccess) under stateMu (P12).
			if slot.state != stateHot || slot.pins != 0 {
				slot.stateMu.Unlock()
				continue
			}
			isIdle := ttl > 0 && slot.lastAccess.Load() <= idleCutoff
			if !needCap && !isIdle {
				slot.stateMu.Unlock()
				continue
			}
			if !slot.dirty {
				s.lruRemove(slot)
				slot.lib = nil
				slot.state = stateCold
				slot.stateMu.Unlock()
				s.cleanEvictionsTotal.Add(1)
				cleanEvicted++
				if remainingExcess > 0 {
					remainingExcess--
				}
				continue
			}
			// Dirty candidate: pre-pin before dispatching to bounded worker pool.
			slot.pins++
			slot.pinsAtomic.Store(slot.pins)
			slot.stateMu.Unlock()
			dirtyBatch = append(dirtyBatch, slot)
			if remainingExcess > 0 {
				remainingExcess--
			}
		}

		if len(dirtyBatch) > 0 {
			// Fixed worker pool bounded by MaxConcurrentFlushes (P1).
			workers := min(len(dirtyBatch), s.maxConcurrentFlushes())
			if workers == 1 {
				for _, slot := range dirtyBatch {
					if s.closing.Load() {
						s.unpinLibrary(slot)
						continue
					}
					if _, err := s.flushSlot(slot, true, true, true, false); err != nil {
						s.recordBgErr(err)
					}
				}
			} else {
				var nextIdx atomic.Int32
				var wg sync.WaitGroup
				for range workers {
					wg.Go(func() {
						for {
							i := int(nextIdx.Add(1) - 1)
							if i >= len(dirtyBatch) {
								return
							}
							slot := dirtyBatch[i]
							if s.closing.Load() {
								s.unpinLibrary(slot)
								continue
							}
							if _, err := s.flushSlot(slot, true, true, true, false); err != nil {
								s.recordBgErr(err)
							}
						}
					})
				}
				wg.Wait()
			}
		}

		if cleanEvicted == 0 && len(dirtyBatch) == 0 {
			return
		}
		if (maxRes <= 0 || s.residentUsersCount() <= maxRes) && ttl <= 0 {
			return
		}
	}
}

func (s *Store) startEvictor() {
	if s.opts.UserIdleTTL <= 0 && s.opts.MaxResidentUsers <= 0 {
		return
	}
	interval := s.opts.EvictInterval
	if interval <= 0 {
		if s.opts.UserIdleTTL > 0 {
			interval = min(max(s.opts.UserIdleTTL/4, 100*time.Millisecond), 30*time.Second)
		} else {
			interval = time.Second
		}
	}
	s.evictStop = make(chan struct{})
	s.evictNudge = make(chan struct{}, 1)
	s.evictWG.Add(1)
	go func() {
		defer s.evictWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.evictStop:
				return
			case <-ticker.C:
				s.evictSweep()
			case <-s.evictNudge:
				s.evictSweep()
			}
		}
	}()
}

func (s *Store) maybeNudgeEvictor() {
	if s.evictNudge == nil || s.opts.MaxResidentUsers <= 0 {
		return
	}
	if s.residentUsersCount() <= s.opts.MaxResidentUsers {
		return
	}
	select {
	case s.evictNudge <- struct{}{}:
	default:
	}
}
