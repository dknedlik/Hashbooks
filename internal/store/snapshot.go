package store

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"hashbooks/internal/model"
)

const (
	snapMagic     = "PZS1"
	snapHeader    = 16
	recHeader     = 5
	snapVersionV1 = 1
	snapVersionV2 = 2
)

type snapshotMeta struct {
	version    uint32
	lsn        uint64
	size       uint64
	crc        uint32
	globalSeq  globalSeqRecord
	userGenCnt int
}

type snapshotReadOpts struct {
	store     *Store
	checkTLV  bool
	needsTOTP *bool
	onUserGen func(userGenDesc) error
}

func (s *Store) Compact() error {
	return s.compact(false)
}

// CompactForce runs a full v2 compaction unconditionally (even on an idle WAL),
// removes any pre-erasure snapshot.prev.bin invalidated by erasure.barrier, and
// returns any generation GC error directly to the caller.
func (s *Store) CompactForce() error {
	return s.compact(true)
}

func (s *Store) compact(returnGCErr bool) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()

	// Reject poisoned or closed stores before waiting on compactMu or Phase A flushes.
	s.walMu.Lock()
	err := s.writable()
	s.walMu.Unlock()
	if err != nil {
		return err
	}

	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	s.compacting.Store(true)
	defer s.compacting.Store(false)

	now := time.Now().Unix()

	// Phase A (outside walMu): durably pre-flush currently dirty users and
	// structurally verify + durably sync reused clean generations before entering walMu (B3, B6).
	verified, err := s.preflushDirtyUsers(true)
	if err != nil {
		return err
	}
	if verified == nil {
		verified = make(map[userGenKey]struct{})
	}
	preCheck := s.snapshotActiveGenList(true)
	if len(preCheck) > 0 {
		verifyErr := func() error {
			defer s.unpinGens(preCheck)
			for _, d := range preCheck {
				key := userGenKey{userID: d.userID, gen: d.gen}
				if _, ok := verified[key]; ok {
					continue
				}
				if err := s.ensureGenDurable(d.userID, d.gen); err != nil {
					return err
				}
				if err := s.verifyUserGenFastOrFull(userGenPath(s.dir, d.userID, d.gen), d); err != nil {
					return err
				}
				verified[key] = struct{}{}
			}
			return nil
		}()
		if verifyErr != nil {
			return verifyErr
		}
	}

	// Phase B (M3/M2 non-blocking split):
	//  - B1 (metaSnapMu.Lock + brief walMu): flush residual dirty users, validate & pin manifest, capture cut metadata, release walMu.
	//  - B2 (metaSnapMu.Lock, outside walMu): stream snapshot.tmp (and record cut-expired sessions/shares), release metaSnapMu BEFORE f.Sync()/f.Close()/readSnapshotMeta.
	//  - B3 (brief walMu): preserve prev, rename snapshot.bin, remove pre-erasure prev if barrier crossed, promote gens, crash-safely trim WAL, delete unchanged cut-expired sessions/shares.
	snapLSN, snapSize, snapCRC, snapWorks, snapEditions, deltaDocs, baseSearch, saveSidecar, err := s.compactLocked(now, verified)
	if err != nil {
		return err
	}

	// Phase C (outside walMu, still under opWG): refresh search sidecar & GC old gens.
	if saveSidecar {
		defer s.sidecarWG.Done()
		_ = s.saveSearchSidecar(snapLSN, snapSize, snapCRC, snapWorks, snapEditions, baseSearch)
	} else if deltaDocs >= searchDeltaLimit {
		if err := s.maybeRepackSearchOutsideWAL(); err != nil {
			return err
		}
	}
	if _, gcErr := s.gcUserGenerations(); gcErr != nil {
		s.recordBgErr(gcErr)
		if returnGCErr {
			return gcErr
		}
	}
	return nil
}

func (s *Store) compactLocked(now int64, verified map[userGenKey]struct{}) (snapLSN, snapSize uint64, snapCRC, snapWorks, snapEditions uint32, deltaDocs int, baseSearch searchIndex, saveSidecar bool, err error) {
	// Phase B1 (metaSnapMu.Lock -> brief walMu): freeze catalog/account writers
	// BEFORE they touch walMu so unrelated user-library writes never stall behind
	// queued catalog/account writers during Phase B2 (M2).
	var (
		walCutOffset       int64
		gseq               globalSeqRecord
		manifestList       []userGenDesc
		manifestMap        map[uint32]userGenDesc
		faultFn            func(string) error
		expiredAtCut       map[[32]byte]*sessionState
		expiredSharesAtCut map[[32]byte]model.ShareLink
		metaLocked         bool
	)
	defer func() {
		if metaLocked {
			s.metaSnapMu.Unlock()
		}
		if len(manifestList) > 0 {
			s.unpinGens(manifestList)
		}
	}()

	s.metaSnapMu.Lock()
	metaLocked = true

	err = func() error {
		s.walMu.Lock()
		defer s.walMu.Unlock()
		if err := s.writable(); err != nil {
			return err
		}

		// Flush any users dirtied since Phase A so every user is clean and durable at snapLSN.
		// B1 happens-before: snapshotDirtyUserIDs() runs FIRST; any concurrent flush publishes
		// activeGens BEFORE clearing dirtyUsers, so reading activeGens next is guaranteed fresh.
		if err := s.flushDirtySlotsLocked(s.snapshotDirtyUserIDs(), verified); err != nil {
			return err
		}

		manifestList = s.snapshotActiveGenList(true)
		snapLSN = s.lsn.Load()
		if err := s.validateManifestForPublish(manifestList, snapLSN); err != nil {
			return err
		}
		// Ensure every generation referenced by the new checkpoint is durable (B3)
		// and structurally intact on disk (B6) BEFORE overwriting snapshot.prev.bin or trimming WAL.
		for _, d := range manifestList {
			key := userGenKey{userID: d.userID, gen: d.gen}
			if _, ok := verified[key]; ok {
				continue
			}
			if err := s.ensureGenDurable(d.userID, d.gen); err != nil {
				return err
			}
			if err := s.verifyUserGenFastOrFull(userGenPath(s.dir, d.userID, d.gen), d); err != nil {
				return err
			}
		}

		if len(manifestList) > 0 {
			manifestMap = make(map[uint32]userGenDesc, len(manifestList))
			for _, d := range manifestList {
				manifestMap[d.userID] = d
			}
		}

		walCutOffset = s.walEnd
		var nextSubID uint32
		if s.nextSubmissionID > 1 {
			nextSubID = s.nextSubmissionID
		}
		gseq = globalSeqRecord{
			maxBookID:        s.maxBookID,
			maxReadID:        s.maxReadID,
			maxLogID:         s.maxLogID,
			maxJobID:         s.maxJobID,
			lastGen:          s.lastGen.Load(),
			erasedBooks:      s.erasedBooks,
			erasedReads:      s.erasedReads,
			erasedLogs:       s.erasedLogs,
			erasedJobs:       s.erasedJobs,
			shareLinkSeq:     s.shareLinkSeq,
			nextSubmissionID: nextSubID,
		}
		snapWorks = uint32(len(s.works) - 1)
		snapEditions = uint32(len(s.editions) - 1)
		faultFn = s.fault
		return nil
	}()
	if err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}

	releaseMetaSnap := func() {
		if metaLocked {
			metaLocked = false
			s.metaSnapMu.Unlock()
		}
	}

	// Phase B2 (OUTSIDE walMu): stream snapshot.tmp while metaSnapMu.Lock() holds
	// catalog & account state immutable at snapLSN (without blocking library writers
	// or catalog/account readers), then immediately release metaSnapMu BEFORE
	// f.Sync(), f.Close(), and readSnapshotMeta().
	tmp := filepath.Join(s.dir, "snapshot.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	defer func() { _ = os.Remove(tmp) }()
	if faultFn != nil {
		err = faultFn("compact.write")
	}
	if err == nil {
		err = s.writeSnapshotV2WithState(f, now, snapLSN, gseq, manifestList, &expiredAtCut, &expiredSharesAtCut)
	}
	releaseMetaSnap()

	if err == nil && faultFn != nil {
		err = faultFn("compact.sync")
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if faultFn != nil {
		if err := faultFn("compact.verify"); err != nil {
			return 0, 0, 0, 0, 0, 0, searchIndex{}, false, fmt.Errorf("%w: snapshot verification: %v", ErrCorrupt, err)
		}
	}
	meta, err := readSnapshotMeta(tmp, snapshotReadOpts{})
	if err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, fmt.Errorf("%w: snapshot verification: %v", ErrCorrupt, err)
	}
	snapSize, snapCRC = meta.size, meta.crc

	// Phase B3 (brief walMu): publish snapshot.bin, promote gens, crash-safely trim WAL.
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err = s.writable(); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if s.fault != nil {
		if err := s.fault("compact.rename"); err != nil {
			return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
		}
	}
	preservedPrev, err := preserveSnapshot(s.dir)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, "snapshot.bin")); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if err := syncDir(s.dir); err != nil {
		s.failed = err
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	clearPrev := false
	if barrierLSN := s.lastErasureLSN.Load(); barrierLSN > 0 && snapLSN >= barrierLSN {
		if err := s.syncErasureBarrier(barrierLSN); err != nil {
			s.failed = err
			return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
		}
		prevPath := filepath.Join(s.dir, "snapshot.prev.bin")
		prevLSN, prevExists, prevErr := readSnapshotHeaderLSN(prevPath)
		if prevExists && (prevErr != nil || prevLSN < barrierLSN) {
			if err := os.Remove(prevPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.failed = err
				return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
			}
			if err := syncDir(s.dir); err != nil {
				s.failed = err
				return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
			}
			clearPrev = true
		}
	}
	// Promote manifest generations under genMu immediately upon snapshot publication.
	s.promoteCurrentGens(manifestMap, preservedPrev, clearPrev)
	s.lastSnapshotLSN = snapLSN
	if err := s.trimWALSuffixLocked(walCutOffset); err != nil {
		s.failed = err
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	// H2: delete ONLY sessions and share links that were expired & omitted at the
	// snapshot cut AND remain unchanged (never deleting entries created or
	// recreated in the retained WAL suffix!).
	if len(expiredAtCut) > 0 || len(expiredSharesAtCut) > 0 {
		s.accountsMu.Lock()
		for hash, cutSession := range expiredAtCut {
			if s.sessions[hash] == cutSession {
				delete(s.sessions, hash)
			}
		}
		for hash, cutShare := range expiredSharesAtCut {
			if cur, ok := s.shareLinks[hash]; ok && cur.ID == cutShare.ID && cur.Rev == cutShare.Rev && cur.ExpiresAt == cutShare.ExpiresAt {
				s.deleteShareLinkByIDLocked(cur.ID)
			}
		}
		s.accountsMu.Unlock()
	}
	if s.deadWorkText > len(s.workText)/4 || s.deadWorkAuthors > len(s.workAuthors)/4 {
		s.repackWorkArenas()
	}
	if s.deadMergedAliasText > len(s.mergedAliasText)/4 || s.deadMergedAliases > len(s.mergedAliases)/4 {
		s.repackMergedAliases()
	}
	if s.deadEditionText > len(s.editionText)/4 {
		s.repackEditionText()
	}
	s.searchMu.RLock()
	deltaDocs = s.search.deltaDocs
	if s.lsn.Load() == snapLSN && deltaDocs == 0 && snapLSN > 0 && snapSize > 0 && s.search.baseDocs == snapWorks {
		baseSearch = s.search
		saveSidecar = true
		s.sidecarWG.Add(1)
	}
	s.searchMu.RUnlock()
	return snapLSN, snapSize, snapCRC, snapWorks, snapEditions, deltaDocs, baseSearch, saveSidecar, nil
}

// trimWALSuffixLocked truncates the WAL to 0 when no concurrent writes arrived
// during Phase B2, or crash-safely preserves wal.log[walCutOffset:s.walEnd] via
// wal.compact.tmp + atomic rename when concurrent writes arrived while walMu was released.
func (s *Store) trimWALSuffixLocked(walCutOffset int64) error {
	if s.walEnd < walCutOffset {
		return fmt.Errorf("%w: WAL shrank during compaction (%d < %d)", ErrCorrupt, s.walEnd, walCutOffset)
	}
	if s.walEnd == walCutOffset {
		var err error
		if s.fault != nil {
			err = s.fault("compact.truncate")
		}
		if err == nil {
			err = s.wal.Truncate(0)
		}
		if err == nil && s.fault != nil {
			err = s.fault("compact.wal_sync")
		}
		if err == nil {
			err = s.wal.Sync()
		}
		if err != nil {
			return err
		}
		s.setWALEnd(0)
		return nil
	}

	suffixLen := s.walEnd - walCutOffset
	if s.fault != nil {
		if err := s.fault("compact.truncate"); err != nil {
			return err
		}
	}
	if realWAL, ok := s.wal.(*os.File); ok {
		walTmp := filepath.Join(s.dir, "wal.compact.tmp")
		if err := os.Remove(walTmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tf, err := os.OpenFile(walTmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		renamed := false
		defer func() {
			if !renamed {
				_ = os.Remove(walTmp)
			}
		}()
		n, err := io.Copy(tf, io.NewSectionReader(realWAL, walCutOffset, suffixLen))
		if err == nil && n != suffixLen {
			err = io.ErrShortWrite
		}
		if err == nil && s.fault != nil {
			err = s.fault("compact.wal_sync")
		}
		if err == nil {
			err = tf.Sync()
		}
		if err = errors.Join(err, tf.Close()); err != nil {
			return err
		}
		walPath := filepath.Join(s.dir, "wal.log")
		if err := os.Rename(walTmp, walPath); err != nil {
			return err
		}
		renamed = true
		if err := syncDir(s.dir); err != nil {
			return err
		}
		newWAL, err := os.OpenFile(walPath, os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		old := s.wal
		s.wal = newWAL
		_ = old.Close()
		s.setWALEnd(suffixLen)
		return nil
	}

	// M4: Non-*os.File wrapped WAL (e.g. countedWAL) cannot be atomically renamed
	// in place. Retain the existing WAL untouched instead of overwriting offset 0
	// in place; replayWAL() already skips frames with LSN <= snapshot.LSN.
	return nil
}

// compactV1 writes a legacy monolithic PZS1 v1 snapshot (used only by regenGoldenV1).
func (s *Store) compactV1() error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "snapshot.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	err = s.writeSnapshotV1(f, time.Now().Unix())
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if _, err := readSnapshot(tmp, nil); err != nil {
		return fmt.Errorf("%w: snapshot verification: %v", ErrCorrupt, err)
	}
	if _, err := preserveSnapshot(s.dir); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, "snapshot.bin")); err != nil {
		return err
	}
	if err := syncDir(s.dir); err != nil {
		s.failed = err
		return err
	}
	if err := errors.Join(s.wal.Truncate(0), s.wal.Sync()); err != nil {
		s.failed = err
		return err
	}
	s.setWALEnd(0)
	return nil
}

func validUserGenByteBounds(d userGenDesc) bool {
	if d.byteLen < userFileMinSize {
		return false
	}
	totalPrimary := uint64(d.bookCount) + uint64(d.readCount) + uint64(d.logCount) + uint64(d.jobCount)
	return totalPrimary <= (d.byteLen-userFileMinSize)/userFileMinRecBytes
}

func (s *Store) validateManifestForPublish(manifest []userGenDesc, snapLSN uint64) error {
	var sumBooks, sumReads, sumLogs, sumJobs uint64
	lastGen := s.lastGen.Load()
	var prevUser uint32
	for _, d := range manifest {
		if d.userID == 0 || !exists(d.userID, len(s.users)) || d.userID <= prevUser {
			return fmt.Errorf("%w: invalid manifest user %d", ErrCorrupt, d.userID)
		}
		if s.users[d.userID].Erased {
			return fmt.Errorf("%w: manifest includes erased user %d", ErrCorrupt, d.userID)
		}
		if d.gen == 0 || d.gen > lastGen || d.includedLSN > snapLSN || !validUserGenByteBounds(d) {
			return fmt.Errorf("%w: invalid manifest descriptor for user %d", ErrCorrupt, d.userID)
		}
		if d.activeImportCount > d.jobCount {
			return fmt.Errorf("%w: invalid activeImportCount for user %d", ErrCorrupt, d.userID)
		}
		prevUser = d.userID
		sumBooks += uint64(d.bookCount)
		sumReads += uint64(d.readCount)
		sumLogs += uint64(d.logCount)
		sumJobs += uint64(d.jobCount)
	}
	if s.erasedBooks > uint64(s.maxBookID) || s.erasedReads > uint64(s.maxReadID) ||
		s.erasedLogs > uint64(s.maxLogID) || s.erasedJobs > uint64(s.maxJobID) {
		return fmt.Errorf("%w: erased counts exceed global high-water counters", ErrCorrupt)
	}
	if sumBooks+s.erasedBooks != uint64(s.maxBookID) || sumReads+s.erasedReads != uint64(s.maxReadID) ||
		sumLogs+s.erasedLogs != uint64(s.maxLogID) || sumJobs+s.erasedJobs != uint64(s.maxJobID) {
		return fmt.Errorf("%w: manifest count totals mismatch global high-water counters", ErrCorrupt)
	}
	return nil
}

func preserveSnapshot(dir string) (bool, error) {
	snap := filepath.Join(dir, "snapshot.bin")
	if _, err := os.Stat(snap); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	tmp := filepath.Join(dir, "snapshot.prev.tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Link(snap, tmp); err != nil {
		if err := copySyncedFile(snap, tmp); err != nil {
			return false, err
		}
	}
	if err := os.Rename(tmp, filepath.Join(dir, "snapshot.prev.bin")); err != nil {
		return false, err
	}
	// Renaming two hard links to the same inode can leave tmp in place.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (s *Store) recordCounts() counts {
	return counts{uint32(len(s.works) - 1), uint32(len(s.editions) - 1), uint32(len(s.users) - 1),
		s.maxBookID, s.maxReadID, s.maxLogID}
}

type mergeCursor struct {
	libIdx, itemIdx, id uint32
}

func mergeHeapInit(h []mergeCursor) {
	for i := len(h)/2 - 1; i >= 0; i-- {
		mergeHeapFixDown(h, i)
	}
}

func mergeHeapFixDown(h []mergeCursor, i int) {
	n := len(h)
	for {
		child := 2*i + 1
		if child >= n {
			break
		}
		if child+1 < n && h[child+1].id < h[child].id {
			child++
		}
		if h[i].id <= h[child].id {
			break
		}
		h[i], h[child] = h[child], h[i]
		i = child
	}
}

func (s *Store) writeOrderedBooks(w *snapshotWriter) error {
	var total uint64
	var cursors []mergeCursor
	for i := 1; i < len(s.libs); i++ {
		lib := s.libs[i].lib
		if lib == nil || len(lib.books) <= 1 {
			continue
		}
		total += uint64(len(lib.books) - 1)
		cursors = append(cursors, mergeCursor{libIdx: uint32(i), itemIdx: 1, id: lib.books[1].ID})
	}
	if total != uint64(s.maxBookID) {
		return ErrCorrupt
	}
	if len(cursors) == 0 {
		return nil
	}
	mergeHeapInit(cursors)
	var expected uint32 = 1
	for len(cursors) > 0 {
		c := &cursors[0]
		if c.id != expected {
			return ErrCorrupt
		}
		books := s.libs[c.libIdx].lib.books
		w.record(opBook, &books[c.itemIdx])
		if w.err != nil {
			return w.err
		}
		expected++
		if uint64(c.itemIdx)+1 < uint64(len(books)) {
			c.itemIdx++
			nextID := books[c.itemIdx].ID
			if nextID <= c.id {
				return ErrCorrupt
			}
			c.id = nextID
			mergeHeapFixDown(cursors, 0)
		} else {
			last := len(cursors) - 1
			cursors[0] = cursors[last]
			cursors = cursors[:last]
			if len(cursors) > 0 {
				mergeHeapFixDown(cursors, 0)
			}
		}
	}
	return nil
}

func (s *Store) writeOrderedReads(w *snapshotWriter) error {
	var total uint64
	var cursors []mergeCursor
	for i := 1; i < len(s.libs); i++ {
		lib := s.libs[i].lib
		if lib == nil || len(lib.reads) <= 1 {
			continue
		}
		total += uint64(len(lib.reads) - 1)
		cursors = append(cursors, mergeCursor{libIdx: uint32(i), itemIdx: 1, id: lib.reads[1].ID})
	}
	if total != uint64(s.maxReadID) {
		return ErrCorrupt
	}
	if len(cursors) == 0 {
		return nil
	}
	mergeHeapInit(cursors)
	var expected uint32 = 1
	for len(cursors) > 0 {
		c := &cursors[0]
		if c.id != expected {
			return ErrCorrupt
		}
		reads := s.libs[c.libIdx].lib.reads
		w.record(opRead, &reads[c.itemIdx])
		if w.err != nil {
			return w.err
		}
		expected++
		if uint64(c.itemIdx)+1 < uint64(len(reads)) {
			c.itemIdx++
			nextID := reads[c.itemIdx].ID
			if nextID <= c.id {
				return ErrCorrupt
			}
			c.id = nextID
			mergeHeapFixDown(cursors, 0)
		} else {
			last := len(cursors) - 1
			cursors[0] = cursors[last]
			cursors = cursors[:last]
			if len(cursors) > 0 {
				mergeHeapFixDown(cursors, 0)
			}
		}
	}
	return nil
}

func (s *Store) writeOrderedLogs(w *snapshotWriter) error {
	var total uint64
	var cursors []mergeCursor
	for i := 1; i < len(s.libs); i++ {
		lib := s.libs[i].lib
		if lib == nil || len(lib.logs) <= 1 {
			continue
		}
		total += uint64(len(lib.logs) - 1)
		cursors = append(cursors, mergeCursor{libIdx: uint32(i), itemIdx: 1, id: lib.logs[1].ID})
	}
	if total != uint64(s.maxLogID) {
		return ErrCorrupt
	}
	if len(cursors) == 0 {
		return nil
	}
	mergeHeapInit(cursors)
	var expected uint32 = 1
	for len(cursors) > 0 {
		c := &cursors[0]
		if c.id != expected {
			return ErrCorrupt
		}
		logs := s.libs[c.libIdx].lib.logs
		// Keep v1 snapshot logs as *model.ProgressLog (no tag 6) for golden/v1 compatibility.
		w.record(opLog, &logs[c.itemIdx])
		if w.err != nil {
			return w.err
		}
		expected++
		if uint64(c.itemIdx)+1 < uint64(len(logs)) {
			c.itemIdx++
			nextID := logs[c.itemIdx].ID
			if nextID <= c.id {
				return ErrCorrupt
			}
			c.id = nextID
			mergeHeapFixDown(cursors, 0)
		} else {
			last := len(cursors) - 1
			cursors[0] = cursors[last]
			cursors = cursors[:last]
			if len(cursors) > 0 {
				mergeHeapFixDown(cursors, 0)
			}
		}
	}
	return nil
}

func (s *Store) writeOrderedJobs(w *snapshotWriter) error {
	var total uint64
	var cursors []mergeCursor
	for i := 1; i < len(s.libs); i++ {
		lib := s.libs[i].lib
		if lib == nil || len(lib.jobs) == 0 {
			continue
		}
		total += uint64(len(lib.jobs))
		cursors = append(cursors, mergeCursor{libIdx: uint32(i), itemIdx: 0, id: lib.jobs[0].ID})
	}
	if total != uint64(s.maxJobID) {
		return ErrCorrupt
	}
	if len(cursors) == 0 {
		return nil
	}
	mergeHeapInit(cursors)
	var expected uint32 = 1
	for len(cursors) > 0 {
		c := &cursors[0]
		if c.id != expected {
			return ErrCorrupt
		}
		lib := s.libs[c.libIdx].lib
		job := &lib.jobs[c.itemIdx]
		w.record(opImportJob, job)
		if w.err != nil {
			return w.err
		}
		lib.importRows(job.ID, func(row model.ImportRow) bool {
			w.record(opImportRow, &row)
			return w.err == nil
		})
		if w.err != nil {
			return w.err
		}
		expected++
		if uint64(c.itemIdx)+1 < uint64(len(lib.jobs)) {
			c.itemIdx++
			nextID := lib.jobs[c.itemIdx].ID
			if nextID <= c.id {
				return ErrCorrupt
			}
			c.id = nextID
			mergeHeapFixDown(cursors, 0)
		} else {
			last := len(cursors) - 1
			cursors[0] = cursors[last]
			cursors = cursors[:last]
			if len(cursors) > 0 {
				mergeHeapFixDown(cursors, 0)
			}
		}
	}
	return nil
}

type snapshotWriter struct {
	buf          *bufio.Writer
	sum          hash.Hash32
	scratch      []byte
	err          error
	clearNext    bool
	wrotePrivate bool
}

func (w *snapshotWriter) record(kind byte, value any) {
	priv := w.clearNext || kind == opPrivateWork || kind == opPrivateEdition || kind == opCatalogSubmission
	w.clearNext = false
	if w.err != nil {
		return
	}
	if priv {
		w.wrotePrivate = true
	}
	p, err := encodeOp(append(w.scratch[:0], make([]byte, recHeader)...), kind, value)
	if err != nil {
		if priv && cap(p) > 0 {
			clear(p[:cap(p)])
		}
		w.scratch = p[:0]
		w.err = err
		return
	}
	if len(p)-recHeader > maxPayload {
		if priv && cap(p) > 0 {
			clear(p[:cap(p)])
		}
		w.scratch = p[:0]
		w.err = ErrInvalid
		return
	}
	p[0] = kind
	byteOrder.PutUint32(p[1:recHeader], uint32(len(p)-recHeader))
	w.write(p)
	if priv && cap(p) > 0 {
		clear(p[:cap(p)])
	}
	w.scratch = p[:0]
}

func (w *snapshotWriter) rawRecord(kind byte, payload []byte) {
	if w.err != nil {
		return
	}
	if len(payload) > maxPayload {
		w.err = ErrInvalid
		return
	}
	var hdr [recHeader]byte
	hdr[0] = kind
	byteOrder.PutUint32(hdr[1:], uint32(len(payload)))
	w.write(hdr[:])
	w.write(payload)
}

func (w *snapshotWriter) write(p []byte) {
	if w.err != nil {
		return
	}
	_, w.err = w.buf.Write(p)
	w.sum.Write(p)
}

// writeSnapshotV2 emits a versioned PZS1 v2 snapshot manifest referencing
// immutable per-user PZU1 generation files via recUserGen descriptors.
// Callers must hold walMu (or own Store exclusively) and must NOT hold catalogMu or accountsMu.
func (s *Store) writeSnapshotV2(f *os.File, now int64, manifest []userGenDesc) error {
	snapLSN := s.lsn.Load()
	if err := s.validateManifestForPublish(manifest, snapLSN); err != nil {
		return err
	}
	var nextSubID uint32
	if s.nextSubmissionID > 1 {
		nextSubID = s.nextSubmissionID
	}
	gseq := globalSeqRecord{
		maxBookID:        s.maxBookID,
		maxReadID:        s.maxReadID,
		maxLogID:         s.maxLogID,
		maxJobID:         s.maxJobID,
		lastGen:          s.lastGen.Load(),
		erasedBooks:      s.erasedBooks,
		erasedReads:      s.erasedReads,
		erasedLogs:       s.erasedLogs,
		erasedJobs:       s.erasedJobs,
		shareLinkSeq:     s.shareLinkSeq,
		nextSubmissionID: nextSubID,
	}
	s.catalogMu.RLock()
	s.accountsMu.RLock()
	defer func() {
		s.accountsMu.RUnlock()
		s.catalogMu.RUnlock()
	}()
	return s.writeSnapshotV2WithState(f, now, snapLSN, gseq, manifest, nil, nil)
}

// writeSnapshotV2WithState streams a PZS1 v2 snapshot manifest using pre-captured
// snapLSN, gseq, and manifest. Callers MUST hold either metaSnapMu.Lock() or
// (walMu + catalogMu.RLock() + accountsMu.RLock()) so catalog & account state is
// immutable during streaming. If expiredOut / expiredSharesOut are non-nil, entries
// omitted due to ExpiresAt <= now are recorded for safe Phase B3 pruning (H2).
func (s *Store) writeSnapshotV2WithState(f *os.File, now int64, snapLSN uint64, gseq globalSeqRecord, manifest []userGenDesc, expiredOut *map[[32]byte]*sessionState, expiredSharesOut *map[[32]byte]model.ShareLink) error {
	bw := getBufioWriter(f)
	w := snapshotWriter{buf: bw, sum: crc32.NewIEEE()}
	defer func() {
		pooled := !w.wrotePrivate
		if pooled {
			putBufioWriter(bw)
		}
		if s.onSnapshotWriterRelease != nil {
			s.onSnapshotWriterRelease(pooled)
		}
	}()
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	byteOrder.PutUint32(header[4:8], snapVersionV2)
	byteOrder.PutUint64(header[8:], snapLSN)
	w.write(header[:])

	total := counts{
		uint32(len(s.works) - 1),
		uint32(len(s.editions) - 1),
		uint32(len(s.users) - 1),
		gseq.maxBookID,
		gseq.maxReadID,
		gseq.maxLogID,
	}
	w.record(recCounts, &total)
	w.record(recGlobalSeq, &gseq)

	for i := 1; i < len(s.works) && w.err == nil; i++ {
		id := uint32(i)
		if s.works[i].isScrubbed() {
			tombstone := model.Work{ID: id}
			w.record(opPrivateWork, &tombstone)
			continue
		}
		work, _ := s.getWorkLocked(id)
		if work.OwnerUserID != 0 {
			w.record(opPrivateWork, &work)
		} else {
			w.record(opWork, &work)
		}
	}
	for i := 1; i < len(s.editions) && w.err == nil; i++ {
		id := uint32(i)
		if s.editions[i].isScrubbed() {
			tombstone := model.Edition{ID: id}
			w.record(opPrivateEdition, &tombstone)
			continue
		}
		edition, _ := s.getEditionLocked(id)
		if edition.OwnerUserID != 0 {
			w.record(opPrivateEdition, &edition)
		} else {
			w.record(opEdition, &edition)
		}
	}
	for i := 1; i < len(s.works) && w.err == nil; i++ {
		if s.works[i].isScrubbed() {
			continue
		}
		id := uint32(i)
		privWork := s.workOwners[id] != 0
		meta := s.workMeta[id]
		if hasWorkMeta(meta) {
			plain := meta
			plain.Classification = model.Classification{}
			w.clearNext = privWork
			w.record(opWorkMeta, &plain)
		}
		if s.works[i].classified() {
			w.clearNext = privWork
			w.record(opClassification, &classificationRecord{id, meta.Classification})
		}
	}
	chunkCap := s.aliasChunkMaxBytes()
	if len(s.isbnAliases) > 0 && w.err == nil {
		writeISBNAliasChunks(&w, s.isbnAliases, chunkCap)
	}
	if len(s.titleAliases) > 1 && w.err == nil {
		writeTitleAliasChunks(&w, s.titleAliasArena, s.titleAliases, chunkCap)
	}
	if len(s.keyOverrides) > 0 && w.err == nil {
		writeKeyOverrides(&w, s.keyOverrides)
	}
	for i := 1; i < len(s.users) && w.err == nil; i++ {
		w.record(opUser, &s.users[i])
	}
	s.writeAccountSnapshotLocked(&w, now, true, expiredOut, expiredSharesOut)
	for i := range manifest {
		if w.err != nil {
			break
		}
		desc := manifest[i]
		w.record(recUserGen, &desc)
	}
	if w.err != nil {
		return w.err
	}
	trailer := byteOrder.AppendUint32(w.scratch[:0], w.sum.Sum32())
	if _, err := w.buf.Write(trailer); err != nil {
		return err
	}
	return w.buf.Flush()
}

// writeSnapshotV1 emits the legacy monolithic PZS1 v1 snapshot (used only for golden v1).
func (s *Store) writeSnapshotV1(f *os.File, now int64) error {
	if len(s.isbnAliases) > 0 || len(s.titleAliases) > 1 || len(s.keyOverrides) > 0 ||
		len(s.workOwners) > 0 || len(s.editionOwners) > 0 || len(s.submissions) > 0 {
		return fmt.Errorf("%w: PZS1 v1 snapshot cannot serialize v2-only catalog or submission state", ErrInvalid)
	}
	for i := 1; i < len(s.works); i++ {
		if s.works[i].isScrubbed() {
			return fmt.Errorf("%w: PZS1 v1 snapshot cannot serialize scrubbed works", ErrInvalid)
		}
	}
	for i := 1; i < len(s.editions); i++ {
		if s.editions[i].isScrubbed() {
			return fmt.Errorf("%w: PZS1 v1 snapshot cannot serialize scrubbed editions", ErrInvalid)
		}
	}
	bw := getBufioWriter(f)
	defer putBufioWriter(bw)
	w := snapshotWriter{buf: bw, sum: crc32.NewIEEE()}
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	byteOrder.PutUint32(header[4:8], snapVersionV1)
	byteOrder.PutUint64(header[8:], s.lsn.Load())
	w.write(header[:])
	total := s.recordCounts()
	w.record(recCounts, &total)

	// walMu freezes writes while the snapshot streams records in dense ID order.
	for i := 1; i < len(s.works) && w.err == nil; i++ {
		work, _ := s.getWorkLocked(uint32(i))
		w.record(opWork, &work)
	}
	for i := 1; i < len(s.editions) && w.err == nil; i++ {
		edition, _ := s.getEditionLocked(uint32(i))
		w.record(opEdition, &edition)
	}
	for i := 1; i < len(s.works) && w.err == nil; i++ {
		id := uint32(i)
		meta := s.workMeta[id]
		if hasWorkMeta(meta) {
			plain := meta
			plain.Classification = model.Classification{}
			w.record(opWorkMeta, &plain)
		}
		if s.works[i].classified() {
			w.record(opClassification, &classificationRecord{id, meta.Classification})
		}
	}
	for i := 1; i < len(s.users) && w.err == nil; i++ {
		w.record(opUser, &s.users[i])
		lib := s.libs[i].lib
		var sizes [12]byte
		byteOrder.PutUint32(sizes[:4], uint32(len(lib.books)-1))
		byteOrder.PutUint32(sizes[4:8], uint32(len(lib.reads)-1))
		byteOrder.PutUint32(sizes[8:], uint32(len(lib.logs)-1))
		w.write(sizes[:])
	}
	if err := s.writeOrderedBooks(&w); err != nil {
		return err
	}
	if err := s.writeOrderedReads(&w); err != nil {
		return err
	}
	if err := s.writeOrderedLogs(&w); err != nil {
		return err
	}
	s.writeAccountSnapshot(&w, now)
	s.writeLibrarySnapshot(&w)
	if w.err != nil {
		return w.err
	}
	trailer := byteOrder.AppendUint32(w.scratch[:0], w.sum.Sum32())
	if _, err := w.buf.Write(trailer); err != nil {
		return err
	}
	return w.buf.Flush()
}

// Touches can race with compaction even though walMu freezes durable writes.
func (s *Store) writeAccountSnapshot(w *snapshotWriter, now int64) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	s.writeAccountSnapshotLocked(w, now, false, nil, nil)
}

// writeAccountSnapshotLocked writes account records while caller holds either
// metaSnapMu.Lock() or accountsMu.RLock().
func (s *Store) writeAccountSnapshotLocked(w *snapshotWriter, now int64, v2 bool, expiredOut *map[[32]byte]*sessionState, expiredSharesOut *map[[32]byte]model.ShareLink) {
	keys := slices.SortedFunc(maps.Keys(s.identities), func(a, b identityKey) int {
		if order := cmp.Compare(a.provider, b.provider); order != 0 {
			return order
		}
		return cmp.Compare(a.subject, b.subject)
	})
	for _, key := range keys {
		if w.err != nil {
			return
		}
		id := s.identities[key]
		w.record(opAuthIdentity, &id)
	}
	hashes := slices.SortedFunc(maps.Keys(s.sessions), func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	for _, hash := range hashes {
		if w.err != nil {
			return
		}
		session := s.sessions[hash]
		if session.ExpiresAt > now {
			sess := session.Session
			w.record(opSessionPut, &sess)
		} else if expiredOut != nil {
			if *expiredOut == nil {
				*expiredOut = make(map[[32]byte]*sessionState)
			}
			(*expiredOut)[hash] = session
		}
	}
	for i := 1; i < len(s.tokens) && w.err == nil; i++ {
		tok := s.tokens[i].AccessToken
		w.record(opAccessToken, &tok)
	}
	if v2 && len(s.shareLinksByID) > 0 && w.err == nil {
		ids := slices.Sorted(maps.Keys(s.shareLinksByID))
		for _, id := range ids {
			if w.err != nil {
				return
			}
			hash := s.shareLinksByID[id]
			link := s.shareLinks[hash]
			if link.ExpiresAt != 0 && link.ExpiresAt <= now {
				if expiredSharesOut != nil {
					if *expiredSharesOut == nil {
						*expiredSharesOut = make(map[[32]byte]model.ShareLink)
					}
					(*expiredSharesOut)[hash] = link
				}
				continue
			}
			w.record(opShareLink, &link)
		}
	}
	if v2 && len(s.submissions) > 0 && w.err == nil {
		ids := slices.Sorted(maps.Keys(s.submissions))
		for _, id := range ids {
			if w.err != nil {
				return
			}
			sub := s.submissions[id]
			w.record(opCatalogSubmission, &sub)
		}
	}
}

func (s *Store) writeLibrarySnapshot(w *snapshotWriter) {
	for user, slot := range s.libs[1:] {
		if w.err != nil {
			return
		}
		lib := slot.lib
		if lib == nil {
			continue
		}
		id := uint32(user + 1)
		for _, key := range slices.Sorted(maps.Keys(lib.bookText)) {
			w.record(opUserBookText, &bookTextRecord{id, lib.bookText[key]})
		}
		for _, key := range slices.Sorted(maps.Keys(lib.reasons)) {
			w.record(opReadThroughReason, &dnfReasonRecord{user: id, id: key, text: lib.reasons[key]})
		}
		for _, key := range slices.Sorted(maps.Keys(lib.readTranslators)) {
			w.record(opReadThroughTranslator, &readTranslatorRecord{user: id, id: key, text: lib.readTranslators[key]})
		}
		for _, key := range slices.Sorted(maps.Keys(lib.notes)) {
			w.record(opProgressNote, &progressNoteRecord{user: id, id: key, note: lib.notes[key]})
		}
		for _, shelf := range lib.listShelves() {
			w.record(opUserShelf, &shelfRecord{id, shelf})
		}
		var maxSmartID uint32
		for _, smart := range lib.listSmartShelves() {
			if smart.ID > maxSmartID {
				maxSmartID = smart.ID
			}
			w.record(opSmartShelf, &smartShelfRecord{user: id, shelf: smart})
		}
		if lib.nextSmartShelf > maxSmartID {
			w.record(opSmartShelfSeq, &smartShelfSeq{user: id, next: lib.nextSmartShelf})
		}
	}
	if err := s.writeOrderedJobs(w); err != nil {
		w.err = err
		return
	}
}

func (s *Store) readCurrentSnapshotInfo() (size uint64, crc uint32, err error) {
	meta, err := s.readCurrentSnapshotMeta()
	return meta.size, meta.crc, err
}

func (s *Store) readCurrentSnapshotMeta() (snapshotMeta, error) {
	meta, err := readSnapshotMeta(filepath.Join(s.dir, "snapshot.bin"), snapshotReadOpts{store: s})
	if !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrCorrupt) {
		return meta, err
	}
	_, prevErr := os.Lstat(filepath.Join(s.dir, "snapshot.prev.bin"))
	if prevErr == nil {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot.bin is missing while snapshot.prev.bin exists", ErrCorrupt)
	}
	if !errors.Is(prevErr, os.ErrNotExist) {
		return snapshotMeta{}, prevErr
	}
	return snapshotMeta{}, err
}

var openPrevSnapshot = func(path string) (io.ReadCloser, int64, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, true, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, true, err
	}
	return f, info.Size(), true, nil
}

// wrapReadCorrupt converts framing/truncation EOF errors into ErrCorrupt while
// preserving operational OS/I/O errors (e.g. EIO, EACCES) unwrapped so callers
// like loadPrevSnapshotGens fail closed instead of misclassifying them as
// corrupt (Astra B2).
func wrapReadCorrupt(what string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %s: %v", ErrCorrupt, what, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// loadPrevSnapshotGens reads snapshot.prev.bin (if it exists and is a valid v2 manifest)
// to populate s.prevGens for Generation GC and advance s.lastGen past preserved gens.
// Operational I/O errors fail closed (returning err) so GC never deletes prevGens (B8, Astra B2).
func (s *Store) loadPrevSnapshotGens() error {
	prevPath := filepath.Join(s.dir, "snapshot.prev.bin")
	rc, size, existed, err := openPrevSnapshot(prevPath)
	if err != nil {
		return fmt.Errorf("read snapshot.prev.bin: %w", err)
	}
	if !existed {
		return nil
	}
	defer func() { _ = rc.Close() }()

	var prevGens map[uint32]userGenDesc
	var maxGen uint64
	meta, err := readSnapshotMetaFromReader(rc, size, snapshotReadOpts{
		onUserGen: func(desc userGenDesc) error {
			if prevGens == nil {
				prevGens = make(map[uint32]userGenDesc)
			}
			prevGens[desc.userID] = desc
			if desc.gen > maxGen {
				maxGen = desc.gen
			}
			return nil
		},
	})
	if err != nil {
		if errors.Is(err, ErrCorrupt) {
			return nil
		}
		return fmt.Errorf("read snapshot.prev.bin: %w", err)
	}
	// If snapshot.bin already reflects a durable erasure barrier and snapshot.prev.bin
	// predates it (e.g. crash between snapshot.bin rename and prev unlink), remove
	// snapshot.prev.bin now (whether v1 or v2) so pre-erasure data and generations
	// are eligible for cleanup.
	if barrierLSN := s.lastErasureLSN.Load(); barrierLSN > 0 && s.lastSnapshotLSN >= barrierLSN && meta.lsn < barrierLSN {
		_ = rc.Close()
		if rmErr := os.Remove(prevPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove pre-erasure snapshot.prev.bin: %w", rmErr)
		}
		if !s.opts.DisableSync {
			if syncErr := syncDir(s.dir); syncErr != nil {
				return fmt.Errorf("sync after removing snapshot.prev.bin: %w", syncErr)
			}
		}
		return nil
	}
	if meta.version != snapVersionV2 {
		return nil
	}
	if meta.globalSeq.lastGen > maxGen {
		maxGen = meta.globalSeq.lastGen
	}
	s.advanceLastGen(maxGen)
	s.genMu.Lock()
	s.prevGens = prevGens
	s.genMu.Unlock()
	return nil
}

// With no destination, verify the framing, counts and checksum without loading records.
func readSnapshot(path string, s *Store) (uint64, error) {
	meta, err := readSnapshotMeta(path, snapshotReadOpts{store: s})
	return meta.lsn, err
}

func readSnapshotInfo(path string, s *Store, checkTLV bool, needsTOTP *bool) (uint64, uint64, uint32, error) {
	meta, err := readSnapshotMeta(path, snapshotReadOpts{store: s, checkTLV: checkTLV, needsTOTP: needsTOTP})
	return meta.lsn, meta.size, meta.crc, err
}

func readSnapshotMeta(path string, opts snapshotReadOpts) (snapshotMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return snapshotMeta{}, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return snapshotMeta{}, err
	}
	return readSnapshotMetaFromReader(f, info.Size(), opts)
}

func readSnapshotMetaFromReader(r io.Reader, fileSize int64, opts snapshotReadOpts) (snapshotMeta, error) {
	end := fileSize - crcSize
	if end < snapHeader {
		return snapshotMeta{}, fmt.Errorf("%w: short snapshot", ErrCorrupt)
	}
	buf := getBufioReader(r)
	defer putBufioReader(buf)
	body := &io.LimitedReader{R: buf, N: end}
	sum := crc32.NewIEEE()
	reader := io.TeeReader(body, sum)
	var header [snapHeader]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return snapshotMeta{}, wrapReadCorrupt("snapshot header", err)
	}
	if string(header[:4]) != snapMagic {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot header", ErrCorrupt)
	}
	format := byteOrder.Uint32(header[4:8])
	lsn := byteOrder.Uint64(header[8:])
	switch format {
	case snapVersionV1:
		return readSnapshotBodyV1(reader, body, buf, sum, uint64(fileSize), lsn, opts)
	case snapVersionV2:
		return readSnapshotBodyV2(reader, body, buf, sum, uint64(fileSize), lsn, opts)
	default:
		return snapshotMeta{}, fmt.Errorf("%w: snapshot version %d", ErrCorrupt, format)
	}
}

func readSnapshotBodyV1(
	reader io.Reader,
	body *io.LimitedReader,
	buf *bufio.Reader,
	sum hash.Hash32,
	fileSize uint64,
	lsn uint64,
	opts snapshotReadOpts,
) (snapshotMeta, error) {
	s := opts.store
	var total, seen counts
	var sparseLast [2]uint32
	var libraryRemaining [3]uint32
	haveCounts := false
	var entry [recHeader]byte
	var sizes [12]byte
	var payload []byte
	for body.N != 0 {
		if _, err := io.ReadFull(reader, entry[:]); err != nil {
			return snapshotMeta{}, wrapReadCorrupt("snapshot record header", err)
		}
		size := int64(byteOrder.Uint32(entry[1:]))
		if size > body.N || size > maxPayload {
			return snapshotMeta{}, fmt.Errorf("%w: snapshot record length", ErrCorrupt)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(reader, payload); err != nil {
			return snapshotMeta{}, wrapReadCorrupt("snapshot record", err)
		}
		if entry[0] == recCounts {
			c := codec{src: payload, decoding: true}
			c.counts(&total)
			if haveCounts || c.bad {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
			}
			haveCounts = true
			if err := checkSnapshotCounts(total, body.N); err != nil {
				return snapshotMeta{}, err
			}
			if s != nil {
				s.reserveSnapshot(total)
			}
			copy(libraryRemaining[:], total[3:])
			continue
		}
		op := entry[0]
		if !haveCounts || !validSnapshotOp(op) {
			return snapshotMeta{}, fmt.Errorf("%w: snapshot record type %d", ErrCorrupt, op)
		}
		switch op {
		case opWork, opEdition, opUser, opBook, opRead, opLog:
			i := op - opWork
			if seen[i] >= total[i] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
			}
			seen[i]++
		}
		if s != nil {
			if err := s.applyPayloadLSN(op, payload, true, &sparseLast, lsn); err != nil {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot record type %d: %v", ErrCorrupt, op, err)
			}
		} else if opts.checkTLV {
			if op == opUser && opts.needsTOTP != nil {
				hasTOTP, ok := hasNonEmptyTag(payload, 8)
				if !ok {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot record type %d TLV framing", ErrCorrupt, op)
				}
				if hasTOTP {
					*opts.needsTOTP = true
				}
			} else if !validateTLVFraming(payload) {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot record type %d TLV framing", ErrCorrupt, op)
			}
		}
		if op == opUser {
			if _, err := io.ReadFull(reader, sizes[:]); err != nil {
				return snapshotMeta{}, wrapReadCorrupt("snapshot library counts", err)
			}
			var n [3]int
			for i := range n {
				count := byteOrder.Uint32(sizes[i*4:])
				if count > libraryRemaining[i] {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot library counts", ErrCorrupt)
				}
				libraryRemaining[i] -= count
				n[i] = int(count) + 1
			}
			if s != nil {
				s.libs[len(s.libs)-1].lib.reserveSnapshot(n)
			}
		}
	}
	if !haveCounts || total != seen || libraryRemaining != [3]uint32{} {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
	}
	var trailer [crcSize]byte
	crc := sum.Sum32()
	if _, err := io.ReadFull(buf, trailer[:]); err != nil {
		return snapshotMeta{}, wrapReadCorrupt("snapshot checksum", err)
	}
	if crc != byteOrder.Uint32(trailer[:]) {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot checksum", ErrCorrupt)
	}
	if s != nil {
		s.lsn.Store(lsn)
		// Legacy v1 users have no PZU1 generation yet; mark populated libraries dirty
		// so subsequent Compact()/Backup()/eviction persist them as immutable PZU1 files.
		for _, slot := range s.libs[1:] {
			if slot.lib != nil && slot.lib.hasPersistedState() {
				slot.lastMutLSN.Store(lsn)
				if !slot.dirty {
					slot.dirty = true
					if s.dirtyUsers == nil {
						s.dirtyUsers = make(map[uint32]struct{})
					}
					s.dirtyUsers[slot.id] = struct{}{}
					s.dirtyUsersAtomic.Store(int64(len(s.dirtyUsers)))
				}
			}
		}
	}
	return snapshotMeta{
		version: snapVersionV1,
		lsn:     lsn,
		size:    fileSize,
		crc:     crc,
	}, nil
}

func readSnapshotBodyV2(
	reader io.Reader,
	body *io.LimitedReader,
	buf *bufio.Reader,
	sum hash.Hash32,
	fileSize uint64,
	lsn uint64,
	opts snapshotReadOpts,
) (snapshotMeta, error) {
	s := opts.store
	if s != nil {
		s.loadingSnapshotV2 = true
		defer func() {
			s.loadingSnapshotV2 = false
			s.snapNextSubIDBound = 0
		}()
	}

	var (
		total           counts
		seen            [3]uint32
		gseq            globalSeqRecord
		sparseLast      [2]uint32
		haveCounts      bool
		haveGlobalSeq   bool
		seenUserGen     bool
		lastUserGenID   uint32
		userGenCnt      int
		sumBooks        uint64
		sumReads        uint64
		sumLogs         uint64
		sumJobs         uint64
		erasedUsers     []uint64
		erasedUserCount uint32
		lastISBNAlias   uint64
		entry           [recHeader]byte
		payload         []byte
	)

	markErasedUser := func(uid uint32) {
		w := int(uid >> 6)
		if w >= len(erasedUsers) {
			maxWords := int((uint64(total[2]) + 64) / 64)
			need := w + 1
			newLen := min(max(len(erasedUsers)*2, need, 1), maxWords)
			grown := make([]uint64, newLen)
			copy(grown, erasedUsers)
			erasedUsers = grown
		}
		bit := uint64(1) << (uid & 63)
		if erasedUsers[w]&bit == 0 {
			erasedUsers[w] |= bit
			erasedUserCount++
		}
	}
	isErasedUser := func(uid uint32) bool {
		w := int(uid >> 6)
		if w >= len(erasedUsers) {
			return false
		}
		return erasedUsers[w]&(uint64(1)<<(uid&63)) != 0
	}

	for body.N != 0 {
		if _, err := io.ReadFull(reader, entry[:]); err != nil {
			return snapshotMeta{}, wrapReadCorrupt("snapshot record header", err)
		}
		op := entry[0]
		size := int64(byteOrder.Uint32(entry[1:]))
		if size > body.N || size > maxPayload {
			return snapshotMeta{}, fmt.Errorf("%w: snapshot record length", ErrCorrupt)
		}
		if (op == opISBNAliasChunk || op == opTitleAliasChunk) && size > defaultAliasChunkMaxBytes {
			return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 alias chunk length %d exceeds %d", ErrCorrupt, size, defaultAliasChunkMaxBytes)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(reader, payload); err != nil {
			return snapshotMeta{}, wrapReadCorrupt("snapshot record", err)
		}
		switch op {
		case recCounts:
			c := codec{src: payload, decoding: true}
			c.counts(&total)
			if haveCounts || c.bad {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
			}
			haveCounts = true
			if err := checkSnapshotCountsV2(total, body.N); err != nil {
				return snapshotMeta{}, err
			}
			if s != nil {
				s.reserveSnapshotV2(total)
			}
			continue

		case recGlobalSeq:
			if !haveCounts || haveGlobalSeq || seenUserGen {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 unexpected globalSeq", ErrCorrupt)
			}
			c := codec{src: payload, decoding: true}
			c.globalSeqUnique(&gseq)
			if c.bad {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 globalSeq", ErrCorrupt)
			}
			if gseq.maxBookID != total[3] || gseq.maxReadID != total[4] || gseq.maxLogID != total[5] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 globalSeq mismatch with counts", ErrCorrupt)
			}
			if gseq.erasedBooks > uint64(gseq.maxBookID) || gseq.erasedReads > uint64(gseq.maxReadID) ||
				gseq.erasedLogs > uint64(gseq.maxLogID) || gseq.erasedJobs > uint64(gseq.maxJobID) {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 erased counts exceed global max", ErrCorrupt)
			}
			haveGlobalSeq = true
			if s != nil {
				s.setMaxBookID(gseq.maxBookID)
				s.setMaxReadID(gseq.maxReadID)
				s.setMaxLogID(gseq.maxLogID)
				s.setMaxJobID(gseq.maxJobID)
				s.advanceLastGen(gseq.lastGen)
				s.erasedBooks = gseq.erasedBooks
				s.erasedReads = gseq.erasedReads
				s.erasedLogs = gseq.erasedLogs
				s.erasedJobs = gseq.erasedJobs
				s.shareLinkSeq = gseq.shareLinkSeq
				s.nextSubmissionID = gseq.nextSubmissionID
				s.snapNextSubIDBound = gseq.nextSubmissionID
			}
			continue

		case recUserGen:
			if !haveCounts || !haveGlobalSeq || seen[2] != total[2] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 unexpected userGen", ErrCorrupt)
			}
			var desc userGenDesc
			c := codec{src: payload, decoding: true}
			c.userGenDescUnique(&desc)
			if c.bad {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 userGen", ErrCorrupt)
			}
			if desc.userID == 0 || desc.userID > total[2] || desc.userID <= lastUserGenID {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 invalid or out-of-order userGen user %d", ErrCorrupt, desc.userID)
			}
			if isErasedUser(desc.userID) {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 userGen for erased user %d", ErrCorrupt, desc.userID)
			}
			if desc.gen == 0 || desc.gen > gseq.lastGen {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 invalid generation %d for user %d", ErrCorrupt, desc.gen, desc.userID)
			}
			if desc.includedLSN > lsn {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 user %d includedLSN %d exceeds snapshotLSN %d", ErrCorrupt, desc.userID, desc.includedLSN, lsn)
			}
			if !validUserGenByteBounds(desc) || desc.activeImportCount > desc.jobCount {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 invalid userGen descriptor for user %d", ErrCorrupt, desc.userID)
			}
			lastUserGenID = desc.userID
			seenUserGen = true
			userGenCnt++
			sumBooks += uint64(desc.bookCount)
			sumReads += uint64(desc.readCount)
			sumLogs += uint64(desc.logCount)
			sumJobs += uint64(desc.jobCount)

			if s != nil {
				if s.currentGens == nil {
					s.currentGens = make(map[uint32]userGenDesc)
				}
				if s.activeGens == nil {
					s.activeGens = make(map[uint32]userGenDesc)
				}
				s.currentGens[desc.userID] = desc
				s.activeGens[desc.userID] = desc
				slot := s.libs[desc.userID]
				slot.activeImportCount.Store(desc.activeImportCount)
				if desc.activeImportCount > 0 {
					s.setActiveImportIndex(desc.userID, true)
				}
				slot.lastMutLSN.Store(desc.includedLSN)
			}
			if opts.onUserGen != nil {
				if err := opts.onUserGen(desc); err != nil {
					return snapshotMeta{}, err
				}
			}
			continue
		case opISBNAliasChunk:
			if !haveCounts || !haveGlobalSeq || seenUserGen || seen[0] != total[0] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 unexpected isbn alias chunk", ErrCorrupt)
			}
			var dst *[]isbnAliasEntry
			if s != nil {
				dst = &s.isbnAliases
			}
			if err := decodeISBNAliasChunk(payload, total[0], &lastISBNAlias, dst); err != nil {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d: %v", ErrCorrupt, op, err)
			}
			continue

		case opTitleAliasChunk:
			if !haveCounts || !haveGlobalSeq || seenUserGen || seen[0] != total[0] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 unexpected title alias chunk", ErrCorrupt)
			}
			var dstArena *[]byte
			var dstEntries *[]titleAliasEntry
			if s != nil {
				dstArena = &s.titleAliasArena
				dstEntries = &s.titleAliases
			}
			if err := decodeTitleAliasChunk(payload, total[0], dstArena, dstEntries); err != nil {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d: %v", ErrCorrupt, op, err)
			}
			continue

		case opKeyOverride:
			if !haveCounts || !haveGlobalSeq || seenUserGen || seen[0] != total[0] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 unexpected key override", ErrCorrupt)
			}
			ov, err := decodeKeyOverrideRecord(payload)
			if err != nil {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d: %v", ErrCorrupt, op, err)
			}
			if s != nil {
				if err := s.addKeyOverrideRecovery(ov); err != nil {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d: %v", ErrCorrupt, op, err)
				}
			}
			continue
		}

		if !haveCounts || !haveGlobalSeq || seenUserGen || !validSnapshotOpV2(op) {
			return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d", ErrCorrupt, op)
		}
		switch op {
		case opWork, opPrivateWork:
			if seen[0] >= total[0] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
			}
			seen[0]++
		case opEdition, opPrivateEdition:
			if seen[1] >= total[1] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
			}
			seen[1]++
		case opUser:
			if seen[2] >= total[2] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
			}
			seen[2]++
		case opCatalogSubmission:
			if seen[2] != total[2] {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 submission before all users loaded", ErrCorrupt)
			}
		}
		if s != nil {
			if err := s.applyPayloadLSN(op, payload, true, &sparseLast, lsn); err != nil {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d: %v", ErrCorrupt, op, err)
			}
			if op == opUser && s.users[seen[2]].Erased {
				markErasedUser(seen[2])
			}
		} else {
			switch op {
			case opWork, opEdition:
				if opts.checkTLV && !validateLegacyGlobalPayload(op, payload) {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
				}
			case opPrivateWork:
				if opts.checkTLV {
					var w model.Work
					c := codec{src: payload, decoding: true}
					c.privateWorkUnique(&w)
					if c.bad || w.ID != seen[0] {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
					}
					if !isScrubbedWorkRecord(&w) && (w.OwnerUserID == 0 || w.OwnerUserID > total[2] || w.Validate() != nil) {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d invalid private work", ErrCorrupt, op)
					}
				}
			case opPrivateEdition:
				if opts.checkTLV {
					var e model.Edition
					c := codec{src: payload, decoding: true}
					c.privateEditionUnique(&e)
					if c.bad || e.ID != seen[1] {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
					}
					if !isScrubbedEditionRecord(&e) && (e.OwnerUserID == 0 || e.OwnerUserID > total[2] || e.Validate() != nil) {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d invalid private edition", ErrCorrupt, op)
					}
				}
			case opUser:
				hasTOTP, isErased, ok := scanSnapshotV2UserFlags(payload)
				if !ok {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
				}
				if opts.needsTOTP != nil && hasTOTP {
					*opts.needsTOTP = true
				}
				if isErased {
					markErasedUser(seen[2])
				}
			case opShareLink:
				if opts.checkTLV {
					var link model.ShareLink
					c := codec{src: payload, decoding: true}
					c.shareLinkUnique(&link)
					if c.bad || link.ID == 0 || link.Validate() != nil || link.UserID > total[2] || isErasedUser(link.UserID) {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
					}
					if gseq.shareLinkSeq > 0 && link.ID > gseq.shareLinkSeq {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 share link ID %d exceeds seq %d", ErrCorrupt, link.ID, gseq.shareLinkSeq)
					}
				}
			case opCatalogSubmission:
				if opts.checkTLV {
					var sub model.CatalogSubmission
					c := codec{src: payload, decoding: true}
					c.catalogSubmissionUnique(&sub)
					if c.bad || sub.ID == 0 || sub.ID == math.MaxUint32 || sub.Validate() != nil || sub.UserID > total[2] || isErasedUser(sub.UserID) {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
					}
					if gseq.nextSubmissionID > 0 && sub.ID >= gseq.nextSubmissionID {
						return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 submission ID %d >= nextSubmissionID %d", ErrCorrupt, sub.ID, gseq.nextSubmissionID)
					}
				}
			default:
				if opts.checkTLV && !validateTLVFraming(payload) {
					return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record type %d TLV framing", ErrCorrupt, op)
				}
			}
		}
	}

	if !haveCounts || !haveGlobalSeq ||
		seen[0] != total[0] || seen[1] != total[1] || seen[2] != total[2] {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
	}
	if erasedUserCount == 0 && (gseq.erasedBooks|gseq.erasedReads|gseq.erasedLogs|gseq.erasedJobs) != 0 {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 nonzero erased counts with zero erased users", ErrCorrupt)
	}
	if sumBooks+gseq.erasedBooks != uint64(gseq.maxBookID) ||
		sumReads+gseq.erasedReads != uint64(gseq.maxReadID) ||
		sumLogs+gseq.erasedLogs != uint64(gseq.maxLogID) ||
		sumJobs+gseq.erasedJobs != uint64(gseq.maxJobID) {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
	}
	var trailer [crcSize]byte
	crc := sum.Sum32()
	if _, err := io.ReadFull(buf, trailer[:]); err != nil {
		return snapshotMeta{}, wrapReadCorrupt("snapshot checksum", err)
	}
	if crc != byteOrder.Uint32(trailer[:]) {
		return snapshotMeta{}, fmt.Errorf("%w: snapshot checksum", ErrCorrupt)
	}
	if s != nil {
		for wid, owner := range s.workOwners {
			if !exists(owner, len(s.users)) || s.users[owner].Erased {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 user-local work %d references unknown or erased user %d", ErrCorrupt, wid, owner)
			}
		}
		for eid, owner := range s.editionOwners {
			if !exists(owner, len(s.users)) || s.users[owner].Erased {
				return snapshotMeta{}, fmt.Errorf("%w: snapshot v2 user-local edition %d references unknown or erased user %d", ErrCorrupt, eid, owner)
			}
		}
		if s.nextSubmissionID == 0 {
			s.nextSubmissionID = 1
		}
		s.rebuildTitleAliasIndex()
		if err := s.verifyAliasAndOverrideTargetsLocked(); err != nil {
			return snapshotMeta{}, err
		}
		if err := s.verifyISBNAliasEditionOwnershipLocked(); err != nil {
			return snapshotMeta{}, err
		}
		s.lsn.Store(lsn)
	}
	return snapshotMeta{
		version:    snapVersionV2,
		lsn:        lsn,
		size:       fileSize,
		crc:        crc,
		globalSeq:  gseq,
		userGenCnt: userGenCnt,
	}, nil
}

func scanSnapshotV2UserFlags(src []byte) (hasTOTP, erased, ok bool) {
	var seen uint16
	for len(src) != 0 {
		tag := src[0]
		value, rest, valid := lengthValue(src[1:])
		if !valid || tag == 0 {
			return false, false, false
		}
		if tag <= 12 {
			bit := uint16(1) << (tag - 1)
			if seen&bit != 0 {
				return false, false, false
			}
			seen |= bit
		}
		switch tag {
		case 8:
			if len(value) > 0 {
				hasTOTP = true
			}
		case 11:
			if len(value) != 1 || value[0] > 1 {
				return false, false, false
			}
			erased = value[0] != 0
		}
		src = rest
	}
	return hasTOTP, erased, true
}

func validSnapshotOp(op byte) bool {
	switch op {
	case opUpdateUser, opSessionDelete, opDeleteUserSessions, opRevokeAccessToken, opDeleteUserShelf, opDeleteSmartShelf, opBatch,
		opDeleteAuthIdentity, opScrubAccessToken, opShareLink, opDeleteShareLink, opEraseUser,
		opISBNAliasChunk, opTitleAliasChunk, opKeyOverride,
		opCatalogSubmission, opCatalogSubmissionStatus, opPrivateWork, opPrivateEdition:
		return false
	default:
		return validOp(op)
	}
}

func validSnapshotOpV2(op byte) bool {
	switch op {
	case opWork, opPrivateWork, opEdition, opPrivateEdition, opWorkMeta, opClassification,
		opISBNAliasChunk, opTitleAliasChunk, opKeyOverride,
		opUser, opAuthIdentity, opSessionPut, opAccessToken, opShareLink,
		opCatalogSubmission:
		return true
	default:
		return false
	}
}

func checkSnapshotCounts(total counts, remaining int64) error {
	// Each encoded record includes a record header and a nonzero ID field.
	minSize := int64(total[2]) * 12
	for _, n := range total {
		if uint64(n) >= uint64(math.MaxInt) {
			return fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
		}
		minSize += int64(n) * (recHeader + 3)
	}
	if minSize > remaining {
		return fmt.Errorf("%w: snapshot record counts exceed file size", ErrCorrupt)
	}
	return nil
}

func checkSnapshotCountsV2(total counts, remaining int64) error {
	// Only works, editions, and users are stored inline in v2 manifests.
	var minSize int64
	for i := range 3 {
		n := total[i]
		if uint64(n) >= uint64(math.MaxInt) {
			return fmt.Errorf("%w: snapshot v2 record counts", ErrCorrupt)
		}
		minSize += int64(n) * (recHeader + 3)
	}
	if minSize > remaining {
		return fmt.Errorf("%w: snapshot v2 record counts exceed file size", ErrCorrupt)
	}
	return nil
}

// Cap initial slice/map preallocation capacities driven by untrusted header
// counts so sparse files with huge logical sizes cannot trigger OOM before
// real records and CRCs are read (Astra M1). Go grows slices as records arrive.
const maxInitPrealloc = 4096

func capPrealloc(n uint64) int {
	if n > maxInitPrealloc {
		return maxInitPrealloc
	}
	return int(n)
}

func (s *Store) reserveSnapshot(total counts) {
	wCap := capPrealloc(uint64(total[0]) + 1)
	eCap := capPrealloc(uint64(total[1]) + 1)
	uCap := capPrealloc(uint64(total[2]) + 1)
	rCap := capPrealloc(uint64(total[4]) + 1)
	s.works = make([]workSlot, 1, wCap)
	s.editions = make([]editionSlot, 1, eCap)
	s.workEdHead = make([]uint32, 1, wCap)
	s.referenceEditionID = make([]uint32, 1, wCap)
	s.workAliasHead = make([]uint32, 1, wCap)
	s.mergedAliases = make([]mergedAlias, 1)
	s.mergedAliasNext = make([]uint32, 1)
	s.mergedAliasText = nil
	s.mergedAliasHash = nil
	s.mergedAliasCount = 0
	s.deadMergedAliasText = 0
	s.deadMergedAliases = 0
	s.isbnAliases = nil
	s.titleAliasArena = nil
	s.titleAliases = nil
	s.titleAliasBuckets = nil
	s.keyOverrides = nil
	s.keyOverrideByFrom = nil
	s.workOwners = nil
	s.userOwnedWorks = nil
	s.privateWorkAuthors = nil
	s.editionOwners = nil
	s.userOwnedEditions = nil
	s.submissions = nil
	s.submissionsByUser = nil
	s.nextSubmissionID = 1
	s.snapNextSubIDBound = 0
	s.edNext = make([]uint32, 1, eCap)
	s.users = make([]model.User, 1, uCap)
	s.libs = make([]*userSlot, 1, uCap)
	s.legacyReadOwner = make([]uint32, 1, rCap)
	s.worksCount.Store(0)
	s.editionsCount.Store(0)
	s.usersCount.Store(0)
}

func (s *Store) reserveSnapshotV2(total counts) {
	wCap := capPrealloc(uint64(total[0]) + 1)
	eCap := capPrealloc(uint64(total[1]) + 1)
	uCap := capPrealloc(uint64(total[2]) + 1)
	s.works = make([]workSlot, 1, wCap)
	s.editions = make([]editionSlot, 1, eCap)
	s.workEdHead = make([]uint32, 1, wCap)
	s.referenceEditionID = make([]uint32, 1, wCap)
	s.workAliasHead = make([]uint32, 1, wCap)
	s.mergedAliases = make([]mergedAlias, 1)
	s.mergedAliasNext = make([]uint32, 1)
	s.mergedAliasText = nil
	s.mergedAliasHash = nil
	s.mergedAliasCount = 0
	s.deadMergedAliasText = 0
	s.deadMergedAliases = 0
	s.isbnAliases = nil
	s.titleAliasArena = nil
	s.titleAliases = nil
	s.titleAliasBuckets = nil
	s.keyOverrides = nil
	s.keyOverrideByFrom = nil
	s.workOwners = nil
	s.userOwnedWorks = nil
	s.privateWorkAuthors = nil
	s.editionOwners = nil
	s.userOwnedEditions = nil
	s.submissions = nil
	s.submissionsByUser = nil
	s.nextSubmissionID = 1
	s.snapNextSubIDBound = 0
	s.edNext = make([]uint32, 1, eCap)
	s.users = make([]model.User, 1, uCap)
	s.libs = make([]*userSlot, 1, uCap)
	s.legacyReadOwner = nil
	s.worksCount.Store(0)
	s.editionsCount.Store(0)
	s.usersCount.Store(0)
}

func (lib *userLibrary) reserveSnapshot(n [3]int) {
	bCap := capPrealloc(uint64(max(n[0], 1)))
	rCap := capPrealloc(uint64(max(n[1], 1)))
	lCap := capPrealloc(uint64(max(n[2], 1)))
	lib.books = make([]model.UserBook, 1, bCap)
	lib.reads = make([]model.ReadThrough, 1, rCap)
	lib.logs = make([]model.ProgressLog, 1, lCap)
	lib.bookReads = children{ends: make([]childEnds, 1, bCap), next: make([]uint32, 1, rCap)}
	lib.readLogs = children{ends: make([]childEnds, 1, rCap), next: make([]uint32, 1, lCap)}
}
