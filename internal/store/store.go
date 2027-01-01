// Package store implements HashBooks's in-process catalog, accounts, and libraries.
package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"hashbooks/internal/model"
)

type Options struct {
	DisableSync          bool
	UserIdleTTL          time.Duration
	MaxResidentUsers     int
	EvictInterval        time.Duration
	MaxConcurrentFlushes int
}

var (
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrInvalid         = errors.New("invalid record")
	ErrForbidden       = errors.New("forbidden")
	ErrCoverLocked     = errors.New("cover locked")
	ErrSubmissionLimit = errors.New("submission limit reached")
	ErrCorrupt         = errors.New("corrupt store")
	ErrBarrierSync     = errors.New("store: erasure barrier sync failed")
)

// A directory is owned by one open Store. Canonical lock hierarchy:
// compactMu -> metaSnapMu -> walMu -> {searchMu -> catalogMu, accountsMu -> libsMu, slot.mu -> stateMu -> leaf locks}.
// repackMu precedes searchMu (and is never acquired under walMu).
// Account creation takes accountsMu before libsMu. View callbacks may hold a
// library read lock while reading catalog or accounts; writers never wait on a
// library under those locks.
type Store struct {
	catalogMu           sync.RWMutex
	works               []workSlot
	workText            []byte
	workAuthors         []uint32
	authors             []textSpan
	authorText          []byte
	workKeyHash         idHash
	authorHash          idHash
	workKeyCount        int
	deadWorkText        int
	deadWorkAuthors     int
	mergedAliasText     []byte
	mergedAliases       []mergedAlias
	mergedAliasNext     []uint32
	workAliasHead       []uint32
	mergedAliasHash     idHash
	mergedAliasCount    int
	deadMergedAliasText int
	deadMergedAliases   int
	workMeta            map[uint32]model.WorkMeta
	editions            []editionSlot
	editionText         []byte
	deadEditionText     int
	workEdHead, edNext  []uint32
	referenceEditionID  []uint32
	editionIDs          [editionIDCount]idHash
	editionIDCounts     [editionIDCount]int
	editionCovers       map[uint32][32]byte
	editionContribs     map[uint32][]model.Contributor

	// Sparse user-local work/edition ownership and private work authors
	// (omitted for global L1 records so workSlot stays 40 B, editionSlot stays
	// 88 B, and private authors never enter the shared global authorText arena).
	workOwners         map[uint32]uint32
	userOwnedWorks     map[uint32][]uint32
	privateWorkAuthors map[uint32][]string
	editionOwners      map[uint32]uint32
	userOwnedEditions  map[uint32][]uint32

	// Stage 4 immutable seed-time catalog lookup tables (loaded from PZS1 v2
	// snapshots, preserved across Compact/Backup/Salvage, never mutated via WAL).
	isbnAliases       []isbnAliasEntry
	titleAliasArena   []byte
	titleAliases      []titleAliasEntry
	titleAliasBuckets []uint32
	keyOverrides      []model.KeyOverride
	keyOverrideByFrom map[string]uint32
	aliasChunkLimit   int // Test override; 0 means defaultAliasChunkMaxBytes (2 MiB).

	searchMu         sync.RWMutex
	search           searchIndex
	searchIdxMu      sync.Mutex
	repackMu         sync.Mutex // Serializes search repacks (acquired BEFORE searchMu, never inside walMu).
	repackCapturing  bool       // Protected by searchMu.
	repackTouched    map[uint32]struct{}
	sidecarWG        sync.WaitGroup
	repackRunning    atomic.Bool
	replayDirty      map[uint32]struct{}
	replayOverflow   bool
	searchArenaLimit uint64 // Test override; 0 means math.MaxUint32.

	// Lock-free atomic telemetry counters read by Store.Stats() (M12).
	worksCount              atomic.Int64
	editionsCount           atomic.Int64
	usersCount              atomic.Int64
	residentUsersAtomic     atomic.Int64
	dirtyUsersAtomic        atomic.Int64
	activeImportUsersAtomic atomic.Int64
	bgErrsAtomic            atomic.Uint64
	hydrationsTotal         atomic.Uint64
	cleanEvictionsTotal     atomic.Uint64
	dirtyEvictionsTotal     atomic.Uint64
	walSyncsTotal           atomic.Uint64
	walSyncNsTotal          atomic.Uint64

	// Share-card cache invalidation & process boot identity.
	catalogRev   atomic.Uint64
	serverBootID [16]byte

	totpMu                sync.Mutex
	totpKeySynced         bool
	accountsMu            sync.RWMutex
	users                 []model.User
	userKeys              map[string]uint32
	handles               map[string]uint32
	emails                map[string]uint32
	identities            map[identityKey]model.AuthIdentity
	identitiesByUser      map[uint32][]identityKey
	sessions              map[[32]byte]*sessionState
	tokens                []*accessTokenState
	tokensByUser          map[uint32][]uint32
	tokenIDs              map[[32]byte]uint32
	shareLinks            map[[32]byte]model.ShareLink
	shareLinksByID        map[uint32][32]byte
	shareLinksByUser      map[uint32][]uint32
	shareLinkSeq          uint32
	submissions           map[uint32]model.CatalogSubmission
	submissionsByUser     map[uint32][]uint32
	nextSubmissionID      uint32
	snapNextSubIDBound    uint32 // Transient upper bound enforced only while loading PZS1 v2 snapshot.
	submissionGlobalLimit int    // Test override; 0 means MaxTotalCatalogSubmissions.

	libsMu sync.RWMutex
	libs   []*userSlot

	// dirtyMu is a pure leaf lock owning the set of dirty user IDs.
	dirtyMu    sync.Mutex
	dirtyUsers map[uint32]struct{}

	// activeImportsMu is a pure leaf lock owning the O(active) set of user IDs
	// with activeImportCount > 0 (P6).
	activeImportsMu sync.Mutex
	activeImports   map[uint32]struct{}

	// Intrusive doubly-linked resident-only LRU (head = MRU, tail = LRU).
	// lruMu is a pure leaf lock (never nests into any other lock).
	lruMu         sync.Mutex
	lruHead       *userSlot
	lruTail       *userSlot
	lruCursor     *userSlot
	residentCount int
	lruHeadPtr    atomic.Pointer[userSlot]

	// Background idle evictor, bounded flush semaphore, and background error tracking (M5).
	startTime  time.Time
	evictStop  chan struct{}
	evictNudge chan struct{}
	evictWG    sync.WaitGroup
	flushSem   chan struct{}
	bgErrMu    sync.Mutex
	bgErrs     uint64
	lastBgErr  error

	// In-process durable dir-sync cache for users/ and shard parents (B10).
	syncedUsersDir atomic.Bool
	syncedShards   [256]atomic.Bool

	// True only while decoding opUser records inside a PZS1 v2 snapshot manifest
	// (single-threaded Open/VerifyBackup/SalvageDir) so slots initialize in stateCold.
	loadingSnapshotV2 bool

	// compactMu serializes Compact() outside walMu (acquired BEFORE metaSnapMu and walMu).
	compactMu  sync.Mutex
	compacting atomic.Bool

	// metaSnapMu freezes catalog/account writers during Compact() Phase B1+B2
	// BEFORE they touch walMu so unrelated user-library writes never stall behind
	// queued catalog/account writers. Strict order: compactMu -> metaSnapMu -> walMu.
	metaSnapMu sync.RWMutex

	walMu                   sync.Mutex
	dir                     string
	wal                     walFile
	lock                    *os.File
	opts                    Options
	walEnd                  int64
	walBytes                atomic.Int64
	lsn                     atomic.Uint64
	failed                  error
	fault                   func(point string) error // Test hook, configured under walMu.
	onSnapshotWriterRelease func(pooled bool)        // Test hook; nil in production.
	scratch                 []byte

	groupMu     sync.Mutex
	groupActive bool
	pending     []*commitReq

	// Committed global high-water IDs (mutated only on publication or recovery),
	// with atomic mirrors for lock-free upper-bound checks during live hydration (B7).
	maxBookID       uint32
	maxReadID       uint32
	maxLogID        uint32
	maxJobID        uint32
	maxBookIDAtomic atomic.Uint32
	maxReadIDAtomic atomic.Uint32
	maxLogIDAtomic  atomic.Uint32
	maxJobIDAtomic  atomic.Uint32

	// Retired primary ID counts for erased users (sum(live) + erased == max).
	erasedBooks uint64
	erasedReads uint64
	erasedLogs  uint64
	erasedJobs  uint64

	// Durable erasure barrier state defeating pre-erasure snapshot.prev.bin resurrection.
	barrierMu           sync.Mutex
	lastErasureLSN      atomic.Uint64
	persistedBarrierLSN atomic.Uint64
	lastSnapshotLSN     uint64

	// Lifecycle gate: enterOp takes opMu.RLock to check closing + opWG.Add(1);
	// Close takes opMu.Lock briefly to set closing before draining opWG.
	opMu      sync.RWMutex
	closing   atomic.Bool
	opWG      sync.WaitGroup
	closeDone chan struct{}

	// Monotonic generation counter for immutable PZU1 per-user files (0 = none).
	lastGen atomic.Uint64

	// genMu is a pure leaf lock owning generation descriptors, unsynced flags,
	// verified file stamps, and retention pins.
	// Never acquire any other lock or perform I/O while holding genMu.
	genMu               sync.Mutex
	currentGens         map[uint32]userGenDesc
	prevGens            map[uint32]userGenDesc
	activeGens          map[uint32]userGenDesc
	unsyncedGens        map[userGenKey]struct{}
	verifiedGens        map[userGenKey]userGenFileStamp
	genPins             map[userGenKey]uint32
	onFullUserGenVerify func(userID uint32, gen uint64) // Test hook; nil in production.

	// gcMu serializes generation GC sweeps.
	gcMu sync.Mutex

	// Temporary dense readID->userID map used only during Open/VerifyBackup/SalvageDir
	// to route legacy untagged opLog records from v1 snapshots or WAL-only stores.
	// Always set to nil once recovery completes.
	legacyReadOwner []uint32
}

func acquireDirLock(dir string) (*os.File, error) {
	lockPath := filepath.Join(dir, "LOCK")
	for range 8 {
		lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = lock.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("%w: store directory %q is locked", ErrConflict, dir)
			}
			return nil, err
		}
		// Verify the locked descriptor still refers to the live LOCK inode
		// (guards against Backup/SalvageDir unlinking LOCK upon completion — Astra H4).
		fdInfo, err := lock.Stat()
		if err != nil {
			_ = lock.Close()
			return nil, err
		}
		pathInfo, err := os.Lstat(lockPath)
		if err == nil && os.SameFile(fdInfo, pathInfo) {
			return lock, nil
		}
		_ = lock.Close()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: store directory %q is locked", ErrConflict, dir)
}

func releaseBackupDirLock(dir string, lock *os.File, remove bool) error {
	if lock == nil {
		return nil
	}
	var rmErr error
	if remove {
		// Unlink LOCK while still holding flock so no concurrent locker can
		// validate SameFile on our inode; any new locker creates a fresh inode
		// strictly after this unlink.
		if err := os.Remove(filepath.Join(dir, "LOCK")); err != nil && !errors.Is(err, os.ErrNotExist) {
			rmErr = err
		}
	}
	closeErr := lock.Close()
	if remove && rmErr == nil {
		rmErr = syncDir(dir)
	}
	return errors.Join(rmErr, closeErr)
}

func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := acquireDirLock(dir)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			_ = lock.Close()
		}
	}()
	// Reject interrupted backups BEFORE any temp cleanup.
	for _, name := range []string{backupIncompleteMarker, "wal.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return nil, fmt.Errorf("%w: incomplete backup marker %q present", ErrCorrupt, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	// Reject symlinked users/ root BEFORE any cleanup or traversal (B12).
	if _, err := checkRealDir(filepath.Join(dir, "users")); err != nil {
		return nil, err
	}
	for _, name := range []string{"snapshot.tmp", "snapshot.prev.tmp", "wal.compact.tmp", erasureBarrierTmp} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := cleanupSearchSidecarTemps(dir); err != nil {
		return nil, err
	}
	if err := cleanupUserGenTemps(dir); err != nil {
		return nil, err
	}
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	if err != nil {
		return nil, err
	}
	s := newStore(dir)
	if _, err := rand.Read(s.serverBootID[:]); err != nil {
		return nil, err
	}
	if hasBarrier {
		s.lastErasureLSN.Store(barrierLSN)
		s.persistedBarrierLSN.Store(barrierLSN)
	}
	s.opts, s.lock = opts, lock
	s.flushSem = make(chan struct{}, s.maxConcurrentFlushes())
	s.legacyReadOwner = make([]uint32, 1)
	defer func() { s.legacyReadOwner = nil }()
	snapMeta, err := s.readCurrentSnapshotMeta()
	snapMissing := errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrCorrupt)
	if err != nil && !snapMissing {
		return nil, err
	}
	s.lastSnapshotLSN = snapMeta.lsn
	var usersPresentWithoutSnap bool
	if snapMissing {
		// Fail closed BEFORE WAL creation or GC if snapshot.bin is missing while
		// users/ contains generation files without a complete WAL starting at LSN 1 (B9).
		hasUsers, uerr := hasUsersDirFiles(dir)
		if uerr != nil {
			return nil, uerr
		}
		if hasUsers {
			usersPresentWithoutSnap = true
			if err := verifyWALStartsAtLSN1(filepath.Join(dir, "wal.log")); err != nil {
				return nil, err
			}
		}
	}
	if snapMeta.version == snapVersionV2 {
		// V2 snapshots use tagged opLog; legacyReadOwner is only for v1/WAL-only stores.
		s.legacyReadOwner = nil
	}
	// Inspect snapshot.prev.bin (if valid v2) so prevGens are preserved by GC and
	// s.lastGen advances past any preserved generations. Fail closed on operational I/O errors (B8).
	// If snapshot.bin already reflects a durable erasure barrier and snapshot.prev.bin predates
	// it, remove snapshot.prev.bin now so pre-erasure generations can be unlinked.
	if err := s.loadPrevSnapshotGens(); err != nil {
		return nil, err
	}
	snapshotLSN := s.lsn.Load()
	snapshotSize := snapMeta.size
	snapshotCRC := snapMeta.crc
	snapshotWorks := uint32(len(s.works) - 1)
	snapshotEditions := uint32(len(s.editions) - 1)
	loadedSidecar := false
	if snapshotLSN > 0 && snapshotSize > 0 {
		if idx, ok := loadSearchSidecar(dir, snapshotLSN, snapshotSize, snapshotCRC, snapshotWorks, snapshotEditions); ok {
			s.search = idx
			s.replayDirty = make(map[uint32]struct{})
			loadedSidecar = true
		}
	}
	f, err := openWAL(dir, !opts.DisableSync)
	if err != nil {
		return nil, err
	}
	s.wal = f
	s.closeDone = make(chan struct{})
	if err := s.replayWAL(); err != nil {
		s.replayDirty = nil
		s.replayOverflow = false
		_ = f.Close()
		return nil, err
	}
	s.legacyReadOwner = nil
	if err := s.verifyCatalogSubmissionsLocked(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if hasBarrier && s.lsn.Load() < barrierLSN {
		_ = f.Close()
		return nil, fmt.Errorf("%w: recovered LSN %d predates erasure barrier LSN %d", ErrCorrupt, s.lsn.Load(), barrierLSN)
	}
	if pendingBarrier := s.lastErasureLSN.Load(); pendingBarrier > s.persistedBarrierLSN.Load() {
		if err := s.syncErasureBarrier(pendingBarrier); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if usersPresentWithoutSnap {
		// Ensure every user present in users/ was actually reconstructed by the WAL
		// before allowing startup GC to delete disposable runtime generations (B9).
		if err := s.verifyUsersDirCoveredByStore(dir); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if s.deadWorkText != 0 || s.deadWorkAuthors != 0 {
		s.repackWorkArenas()
	}
	if s.deadMergedAliasText != 0 || s.deadMergedAliases != 0 {
		s.repackMergedAliases()
	}
	if s.deadEditionText != 0 {
		s.repackEditionText()
	}
	if loadedSidecar {
		if s.replayOverflow || len(s.replayDirty) >= searchDeltaLimit {
			s.replayDirty = nil
			s.replayOverflow = false
			s.search = searchIndex{}
			loadedSidecar = false
		} else {
			s.applyReplaySearchDirty()
		}
	}
	if !loadedSidecar {
		if err := s.rebuildSearch(); err != nil {
			_ = f.Close()
			return nil, err
		}
		if snapshotLSN > 0 && snapshotSize > 0 && s.lsn.Load() == snapshotLSN && s.search.deltaDocs == 0 && s.search.baseDocs == snapshotWorks {
			_ = s.saveSearchSidecar(snapshotLSN, snapshotSize, snapshotCRC, snapshotWorks, snapshotEditions, s.search)
		}
	}
	// Clean any unreferenced disposable PZU1 files left by a prior crash.
	if _, gcErr := s.gcUserGenerations(); gcErr != nil {
		s.recordBgErr(gcErr)
	}
	s.startEvictor()
	opened = true
	return s, nil
}

func newStore(dir string) *Store {
	return &Store{
		dir:       dir,
		startTime: time.Now(),
		works:     make([]workSlot, 1), authors: make([]textSpan, 1), editions: make([]editionSlot, 1),
		workEdHead: make([]uint32, 1), edNext: make([]uint32, 1), referenceEditionID: make([]uint32, 1),
		mergedAliases: make([]mergedAlias, 1), mergedAliasNext: make([]uint32, 1), workAliasHead: make([]uint32, 1),
		users: make([]model.User, 1), libs: make([]*userSlot, 1),
		tokens: make([]*accessTokenState, 1),
		emails: make(map[string]uint32), identities: make(map[identityKey]model.AuthIdentity), identitiesByUser: make(map[uint32][]identityKey),
		sessions: make(map[[32]byte]*sessionState), tokenIDs: make(map[[32]byte]uint32),
		tokensByUser:     make(map[uint32][]uint32),
		shareLinks:       make(map[[32]byte]model.ShareLink),
		shareLinksByID:   make(map[uint32][32]byte),
		shareLinksByUser: make(map[uint32][]uint32),
		nextSubmissionID: 1,
		userKeys:         make(map[string]uint32), handles: make(map[string]uint32),
	}
}

func (s *Store) Close() error {
	s.opMu.Lock()
	firstClose := !s.closing.Swap(true)
	evictStop := s.evictStop
	s.opMu.Unlock()
	if firstClose && evictStop != nil {
		close(evictStop)
	}

	s.walMu.Lock()
	if s.wal == nil {
		done := s.closeDone
		s.walMu.Unlock()
		s.evictWG.Wait()
		s.opWG.Wait()
		s.sidecarWG.Wait()
		if done != nil {
			<-done
		}
		return nil
	}
	var err error
	if s.failed == nil {
		err = s.wal.Sync()
	}
	wal := s.wal
	lock := s.lock
	done := s.closeDone
	// Clearing s.wal under walMu prevents new Compact() calls from registering sidecarWG.Add(1).
	s.wal = nil
	s.lock = nil
	s.walMu.Unlock()

	// Wait for background evictor, all admitted ops, and any in-flight sidecar write before releasing LOCK.
	s.evictWG.Wait()
	s.opWG.Wait()
	s.sidecarWG.Wait()
	closeErr := errors.Join(err, wal.Close(), lock.Close())
	if done != nil {
		close(done)
	}
	return closeErr
}

// LSN reports the last applied commit.
func (s *Store) LSN() uint64 {
	return s.lsn.Load()
}

// CatalogRevision reports a monotonic revision counter incremented whenever
// catalog works, editions, work metadata, or classifications are mutated.
func (s *Store) CatalogRevision() uint64 {
	return s.catalogRev.Load()
}

// ServerBootID returns the unique 16-byte CSPRNG identity generated for this
// open Store instance.
func (s *Store) ServerBootID() [16]byte {
	return s.serverBootID
}

// WALBytes reports the committed byte length of the active WAL.
func (s *Store) WALBytes() int64 {
	return s.walBytes.Load()
}

func (s *Store) setWALEnd(n int64) {
	s.walEnd = n
	s.walBytes.Store(n)
}

func (s *Store) writable() error {
	if s.wal == nil {
		return os.ErrClosed
	}
	return s.failed
}

func (s *Store) put(op byte, record any) error {
	return s.putForUser(op, record, 0)
}

var errRetryPin = errors.New("retry pin")

func (s *Store) putForUser(op byte, record any, user uint32) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	return s.putForUserAdmitted(op, record, user)
}

func (s *Store) putForUserAdmitted(op byte, record any, user uint32) error {
	u, isLib := recordUser(op, record, user)
	if isLib {
		if user != 0 && u == 0 {
			return ErrNotFound
		}
		user = u
	} else {
		// Non-library mutations modify catalog or account state serialized into
		// snapshot.bin. Acquire metaSnapMu.RLock() BEFORE entering groupCommit/walMu
		// so Compact() Phase B2 freezes metadata writers without stalling library writes (M2).
		s.metaSnapMu.RLock()
		defer s.metaSnapMu.RUnlock()
	}
	for {
		var slot *userSlot
		if isLib && user != 0 {
			var err error
			slot, err = s.pinHotLibrary(user)
			if err != nil {
				if !errors.Is(err, ErrNotFound) {
					return err
				}
				if s.isUserErased(user) {
					return ErrNotFound
				}
				slot = nil
			}
		}
		var err error
		if !s.opts.DisableSync {
			err = s.groupCommit(op, record, user, slot)
		} else {
			err = s.directCommit(op, record, user, isLib, slot)
			if slot != nil {
				s.unpinLibrary(slot)
			}
		}
		if errors.Is(err, errRetryPin) {
			continue
		}
		return err
	}
}

func (s *Store) putBatchForUser(user uint32, ops []batchSubOp) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	if user == 0 {
		return ErrNotFound
	}
	if len(ops) == 0 || len(ops) > maxBatchOps {
		return ErrInvalid
	}
	for {
		slot, err := s.pinHotLibrary(user)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			if s.isUserErased(user) {
				return ErrNotFound
			}
			slot = nil
		}
		if !s.opts.DisableSync {
			err = s.groupCommitBatch(user, slot, ops)
		} else {
			err = s.directCommitBatch(user, slot, ops)
			if slot != nil {
				s.unpinLibrary(slot)
			}
		}
		if errors.Is(err, errRetryPin) {
			continue
		}
		return err
	}
}

func (s *Store) directCommit(op byte, record any, user uint32, isLib bool, slot *userSlot) error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	if isLib && user != 0 {
		if s.userErased(user) {
			return ErrNotFound
		}
		if slot == nil && exists(user, len(s.libs)) {
			if s.libs[user].erasedAtomic.Load() {
				return ErrNotFound
			}
			return errRetryPin
		}
	}
	return s.mutate(op, record, mutation{user: user, slot: slot})
}

type mutationMode uint8

const (
	direct mutationMode = iota
	staging
	publishing
	recovery
)

type mutation struct {
	mode                 mutationMode
	user                 uint32
	added                int
	slot                 *userSlot
	lsn                  uint64
	fromSnapshot         bool
	fromSnapshotV2       bool
	requireCommittedBook bool
	batchLocked          bool
	activeDelta          *int32
}

func (s *Store) mutate(op byte, record any, m mutation) error {
	return s.mutateStaged(op, record, m, nil)
}

func (s *Store) mutateStaged(op byte, record any, m mutation, stage *batchStage) error {
	switch v := record.(type) {
	case *model.Work:
		return s.putWork(op, v, m)
	case *model.WorkMeta:
		return s.putWorkMeta(v, m)
	case *classificationRecord:
		return s.putClassification(v, m)
	case *model.Edition:
		return s.putEdition(op, v, m)
	case *model.User:
		return s.putUser(op, v, m)
	case *model.AuthIdentity:
		return s.putIdentity(v, m)
	case *authIdentityDelete:
		return s.deleteAuthIdentity(v, m)
	case *model.Session:
		return s.putSession(v, m)
	case *sessionDelete:
		return s.deleteSessions(op, v, m)
	case *model.AccessToken:
		return s.putToken(v, m)
	case *tokenRevocation:
		return s.revokeToken(v, m)
	case *tokenScrub:
		return s.scrubToken(v, m)
	case *model.ShareLink:
		return s.putShareLink(v, 0, m)
	case *shareLinkPut:
		return s.putShareLink(&v.link, v.now, m)
	case *shareLinkRegenerate:
		return s.regenerateShareLink(v, m)
	case *shareLinkDelete:
		return s.deleteShareLink(v, m)
	case *model.CatalogSubmission:
		return s.putCatalogSubmission(v, m)
	case *catalogSubmissionStatusUpdate:
		return s.updateCatalogSubmissionStatus(v, m)
	case *userErase:
		return s.eraseUser(v, m)
	case *bookTextRecord:
		return s.putBookText(v, m, stage)
	case *dnfReasonRecord:
		return s.putDNFReason(v, m, stage)
	case *readTranslatorRecord:
		return s.putReadTranslator(v, m, stage)
	case *progressNoteRecord:
		return s.putProgressNote(v, m, stage)
	case *shelfRecord:
		return s.putShelf(op, v, m, stage)
	case *smartShelfRecord:
		return s.putSmartShelf(v, m, stage)
	case *smartShelfDelete:
		return s.deleteSmartShelf(v, m, stage)
	case *smartShelfSeq:
		return s.putSmartShelfSeq(v, m)
	case *model.ImportJob:
		return s.putImportJob(v, m, stage)
	case *model.ImportRow:
		return s.putImportRow(v, m, stage)
	case *model.UserBook:
		return s.putBook(op, v, m, stage)
	case *model.ReadThrough:
		return s.putRead(op, v, m, stage)
	case *logRecord:
		u, _ := recordUser(op, v, m.user)
		return s.putLogValue(&v.ProgressLog, u, u != 0, v, m, stage)
	case *model.ProgressLog:
		return s.putLogValue(v, m.user, m.user != 0, nil, m, stage)
	default:
		return ErrInvalid
	}
}

// recordUser returns the owning user ID for any per-user library mutation.
// For *logRecord, v.user is authoritative; a zero or conflicting v.user yields 0.
func recordUser(op byte, rec any, explicitUser uint32) (uint32, bool) {
	switch v := rec.(type) {
	case *model.UserBook:
		return v.UserID, true
	case *model.ReadThrough:
		return v.UserID, true
	case *logRecord:
		if v.user != 0 && explicitUser != 0 && v.user != explicitUser {
			return 0, true
		}
		return v.user, true
	case *model.ProgressLog:
		return explicitUser, true
	case *bookTextRecord:
		return v.user, true
	case *dnfReasonRecord:
		return v.user, true
	case *readTranslatorRecord:
		return v.user, true
	case *progressNoteRecord:
		return v.user, true
	case *shelfRecord:
		return v.user, true
	case *smartShelfRecord:
		return v.user, true
	case *smartShelfDelete:
		return v.user, true
	case *smartShelfSeq:
		return v.user, true
	case *model.ImportJob:
		return v.UserID, true
	case *model.ImportRow:
		return v.UserID, true
	default:
		return 0, false
	}
}

func (s *Store) commit(op byte, record any, m mutation) error {
	if m.mode != direct {
		return nil
	}
	return s.appendFrame(op, record)
}

// Publish the commit before releasing the domain lock that exposes the record.
func (s *Store) applied(m mutation) {
	if m.mode != recovery {
		s.lsn.Add(1)
	}
}

func exists(id uint32, n int) bool { return id != 0 && uint64(id) < uint64(n) }

func (m mutation) assignID(id *uint32, n int) error {
	if m.mode == recovery || m.mode == publishing {
		if *id == 0 || uint64(*id) > uint64(n) {
			return ErrInvalid
		}
		return nil
	}
	if *id != 0 {
		if !exists(*id, n) {
			return ErrNotFound
		}
		return nil
	}
	n += m.added
	if uint64(n) > uint64(^uint32(0)) {
		return fmt.Errorf("%w: ID space exhausted", ErrInvalid)
	}
	*id = uint32(n)
	return nil
}

func (m mutation) assignGlobalID(id *uint32, committedMax uint32, recoveryCheck bool) error {
	if m.mode == recovery || m.mode == publishing {
		if *id == 0 || uint64(*id) > uint64(committedMax)+1 {
			return ErrInvalid
		}
		return nil
	}
	if m.mode == staging && recoveryCheck {
		if *id == 0 {
			return ErrInvalid
		}
		next := uint64(committedMax) + uint64(m.added) + 1
		if uint64(*id) > next {
			return ErrInvalid
		}
		return nil
	}
	if *id != 0 {
		if uint64(*id) > uint64(committedMax) {
			return ErrNotFound
		}
		return nil
	}
	next := uint64(committedMax) + uint64(m.added) + 1
	if next > uint64(^uint32(0)) {
		return fmt.Errorf("%w: ID space exhausted", ErrInvalid)
	}
	*id = uint32(next)
	return nil
}

func invalid(err error) error { return fmt.Errorf("%w: %v", ErrInvalid, err) }

func (s *Store) setMaxBookID(id uint32) {
	s.maxBookID = id
	s.maxBookIDAtomic.Store(id)
}

func (s *Store) setMaxReadID(id uint32) {
	s.maxReadID = id
	s.maxReadIDAtomic.Store(id)
}

func (s *Store) setMaxLogID(id uint32) {
	s.maxLogID = id
	s.maxLogIDAtomic.Store(id)
}

func (s *Store) setMaxJobID(id uint32) {
	s.maxJobID = id
	s.maxJobIDAtomic.Store(id)
}

// Dir returns the store's backing data directory path.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

func saveValue[T any](values *[]T, id uint32, value T) {
	if uint64(id) == uint64(len(*values)) {
		*values = append(*values, value)
	} else {
		(*values)[id] = value
	}
}
