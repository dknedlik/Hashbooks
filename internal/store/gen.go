package store

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
)

// enterOp admits a filesystem- or state-touching Store operation under opWG.
// Returns false if Close() has begun; callers must return os.ErrClosed.
// Holding opMu.RLock guarantees opWG.Add(1) can never race with opWG.Wait().
func (s *Store) enterOp() bool {
	s.opMu.RLock()
	if s.closing.Load() {
		s.opMu.RUnlock()
		return false
	}
	s.opWG.Add(1)
	s.opMu.RUnlock()
	return true
}

func (s *Store) leaveOp() {
	s.opWG.Done()
}

// nextUserGen allocates a strictly monotonic store-wide generation ID (> 0),
// rejecting overflow before math.MaxUint64 without wrapping.
func (s *Store) nextUserGen() (uint64, error) {
	for {
		cur := s.lastGen.Load()
		if cur == math.MaxUint64 {
			return 0, fmt.Errorf("%w: generation ID space exhausted", ErrInvalid)
		}
		if s.lastGen.CompareAndSwap(cur, cur+1) {
			return cur + 1, nil
		}
	}
}

// pinGen increments the retention pin count for (userID, gen) under genMu.
// Must be called BEFORE creating or renaming the generation file on disk.
func (s *Store) pinGen(userID uint32, gen uint64) {
	if gen == 0 {
		return
	}
	key := userGenKey{userID: userID, gen: gen}
	s.genMu.Lock()
	if s.genPins == nil {
		s.genPins = make(map[userGenKey]uint32)
	}
	s.genPins[key]++
	s.genMu.Unlock()
}

// unpinGen decrements the retention pin count for (userID, gen) under genMu.
// Retains the backing map to avoid destroy/recreate churn (P11).
func (s *Store) unpinGen(userID uint32, gen uint64) {
	if gen == 0 {
		return
	}
	key := userGenKey{userID: userID, gen: gen}
	s.genMu.Lock()
	if s.genPins != nil {
		if n := s.genPins[key]; n <= 1 {
			delete(s.genPins, key)
		} else {
			s.genPins[key] = n - 1
		}
	}
	s.genMu.Unlock()
}

// publishActiveGen atomically updates activeGens[desc.userID] under genMu,
// optionally records unsynced status (for DisableSync runtime flushes), and
// optionally releases a pre-write pin for (desc.userID, desc.gen).
func (s *Store) publishActiveGen(desc userGenDesc, unpin bool) {
	s.publishActiveGenOpts(desc, unpin, false)
}

func (s *Store) publishActiveGenOpts(desc userGenDesc, unpin bool, unsynced bool) {
	s.genMu.Lock()
	// Never remove a replaced active generation from s.unsyncedGens here: a
	// concurrent Backup() may still hold a pin in s.genPins and rely on
	// ensureGenDurable() to fsync it before hardlinking (Astra B1). Entries in
	// s.unsyncedGens are cleared only when ensureGenDurable() syncs them or
	// when gcUserGenerations() removes the unreferenced, unpinned file.
	if desc.gen == 0 {
		delete(s.activeGens, desc.userID)
	} else {
		if s.activeGens == nil {
			s.activeGens = make(map[uint32]userGenDesc)
		}
		s.activeGens[desc.userID] = desc
		key := userGenKey{userID: desc.userID, gen: desc.gen}
		if unsynced {
			if s.unsyncedGens == nil {
				s.unsyncedGens = make(map[userGenKey]struct{})
			}
			s.unsyncedGens[key] = struct{}{}
		} else if s.unsyncedGens != nil {
			delete(s.unsyncedGens, key)
		}
		if unpin && s.genPins != nil {
			if n := s.genPins[key]; n <= 1 {
				delete(s.genPins, key)
			} else {
				s.genPins[key] = n - 1
			}
		}
	}
	s.genMu.Unlock()
}

func (s *Store) isGenUnsynced(userID uint32, gen uint64) bool {
	s.genMu.Lock()
	_, ok := s.unsyncedGens[userGenKey{userID: userID, gen: gen}]
	s.genMu.Unlock()
	return ok
}

func (s *Store) markGenSynced(userID uint32, gen uint64) {
	s.genMu.Lock()
	delete(s.unsyncedGens, userGenKey{userID: userID, gen: gen})
	s.genMu.Unlock()
}

// syncUserDirAncestry durably syncs shard dir (always), users/ (once per shard
// per process lifetime), and store root (once per process lifetime) — fixing B10.
func (s *Store) syncUserDirAncestry(userID uint32) error {
	shard := userID % 256
	shardDir := userShardDir(s.dir, userID)
	if err := syncDir(shardDir); err != nil {
		return err
	}
	if !s.syncedShards[shard].Load() {
		if err := syncDir(filepath.Join(s.dir, "users")); err != nil {
			return err
		}
		s.syncedShards[shard].Store(true)
	}
	if !s.syncedUsersDir.Load() {
		if err := syncDir(s.dir); err != nil {
			return err
		}
		s.syncedUsersDir.Store(true)
	}
	return nil
}

// ensureGenDurable ensures a generation file written with DisableSync: true is
// fsynced along with its directory ancestry before Compact() or Backup() promotes it (B3).
func (s *Store) ensureGenDurable(userID uint32, gen uint64) error {
	if gen == 0 || !s.isGenUnsynced(userID, gen) {
		return nil
	}
	path := userGenPath(s.dir, userID, gen)
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w %q", errMissingUserGen, path)
		}
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("%w: user generation path %q is not a regular file", ErrCorrupt, path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w %q", errMissingUserGen, path)
		}
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := s.syncUserDirAncestry(userID); err != nil {
		return err
	}
	s.markGenSynced(userID, gen)
	return nil
}

// advanceLastGen advances s.lastGen so it is at least minGen.
func (s *Store) advanceLastGen(minGen uint64) {
	for {
		cur := s.lastGen.Load()
		if cur >= minGen {
			return
		}
		if s.lastGen.CompareAndSwap(cur, minGen) {
			return
		}
	}
}

// unpinGens decrements retention pins for all nonzero descriptors in one genMu critical section.
func (s *Store) unpinGens(descs []userGenDesc) {
	if len(descs) == 0 {
		return
	}
	s.genMu.Lock()
	if s.genPins != nil {
		for i := range descs {
			if descs[i].gen == 0 {
				continue
			}
			key := userGenKey{userID: descs[i].userID, gen: descs[i].gen}
			if n := s.genPins[key]; n <= 1 {
				delete(s.genPins, key)
			} else {
				s.genPins[key] = n - 1
			}
		}
	}
	s.genMu.Unlock()
}

// snapshotActiveGenList copies all nonzero activeGens into a slice under genMu,
// optionally pinning every entry in genPins, then sorts OUTSIDE genMu (P7).
func (s *Store) snapshotActiveGenList(pin bool) []userGenDesc {
	s.genMu.Lock()
	n := len(s.activeGens)
	if n == 0 {
		s.genMu.Unlock()
		return nil
	}
	list := make([]userGenDesc, 0, n)
	if pin && s.genPins == nil {
		s.genPins = make(map[userGenKey]uint32, n)
	}
	for uid, desc := range s.activeGens {
		if desc.gen == 0 {
			continue
		}
		list = append(list, desc)
		if pin {
			s.genPins[userGenKey{userID: uid, gen: desc.gen}]++
		}
	}
	s.genMu.Unlock()

	slices.SortFunc(list, func(a, b userGenDesc) int {
		return cmp.Compare(a.userID, b.userID)
	})
	return list
}

// promoteCurrentGens updates currentGens (and optionally moves old currentGens
// into prevGens) atomically under genMu.
func (s *Store) promoteCurrentGens(next map[uint32]userGenDesc, preservePrev bool) {
	s.genMu.Lock()
	if preservePrev {
		s.prevGens = s.currentGens
	}
	s.currentGens = next
	s.genMu.Unlock()
}

// snapshotRetentionSet returns the atomic union of all retained generation keys
// ({currentGens} ∪ {prevGens} ∪ {activeGens} ∪ {genPins}) under the pure leaf genMu.
func (s *Store) snapshotRetentionSet() map[userGenKey]struct{} {
	s.genMu.Lock()
	defer s.genMu.Unlock()
	total := len(s.currentGens) + len(s.prevGens) + len(s.activeGens) + len(s.genPins)
	if total == 0 {
		return nil
	}
	keep := make(map[userGenKey]struct{}, total)
	for userID, desc := range s.currentGens {
		if desc.gen != 0 {
			keep[userGenKey{userID: userID, gen: desc.gen}] = struct{}{}
		}
	}
	for userID, desc := range s.prevGens {
		if desc.gen != 0 {
			keep[userGenKey{userID: userID, gen: desc.gen}] = struct{}{}
		}
	}
	for userID, desc := range s.activeGens {
		if desc.gen != 0 {
			keep[userGenKey{userID: userID, gen: desc.gen}] = struct{}{}
		}
	}
	for key, pins := range s.genPins {
		if key.gen != 0 && pins > 0 {
			keep[key] = struct{}{}
		}
	}
	return keep
}

// gcUserGenerations deletes unreferenced immutable PZU1 files under users/*/*.bin.
// Protocol (serialized under gcMu):
//  1. Verify users/ root (and each shard dir) is a real directory, never a symlink (B12).
//  2. Enumerate candidate regular files on disk FIRST.
//  3. Snapshot retention set atomically under genMu.
//  4. Delete only enumerated candidates absent from the retention snapshot, outside genMu.
func (s *Store) gcUserGenerations() (deleted int, err error) {
	s.gcMu.Lock()
	defer s.gcMu.Unlock()

	usersDir := filepath.Join(s.dir, "users")
	ok, err := checkRealDir(usersDir)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}

	shardEntries, readErr := os.ReadDir(usersDir)
	if errors.Is(readErr, os.ErrNotExist) {
		return 0, nil
	}
	if readErr != nil {
		return 0, readErr
	}

	type genCandidate struct {
		key      userGenKey
		shardDir string
		path     string
	}
	var candidates []genCandidate
	for _, se := range shardEntries {
		if se.Type()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("%w: symlink %q inside users/", ErrCorrupt, se.Name())
		}
		if !se.IsDir() {
			continue
		}
		if _, ok := parseUserShardName(se.Name()); !ok {
			continue
		}
		shardDir := filepath.Join(usersDir, se.Name())
		realShard, err := checkRealDir(shardDir)
		if err != nil {
			return 0, err
		}
		if !realShard {
			continue
		}
		files, err := os.ReadDir(shardDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		for _, fe := range files {
			if !fe.Type().IsRegular() {
				continue
			}
			userID, gen, ok := parseUserGenRelPath(se.Name(), fe.Name())
			if !ok {
				continue
			}
			candidates = append(candidates, genCandidate{
				key:      userGenKey{userID: userID, gen: gen},
				shardDir: shardDir,
				path:     filepath.Join(shardDir, fe.Name()),
			})
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	// Snapshot retention strictly AFTER filesystem enumeration completes.
	keep := s.snapshotRetentionSet()

	var touchedShards map[string]struct{}
	var delErr error
	for _, c := range candidates {
		if _, retained := keep[c.key]; retained {
			continue
		}
		if rmErr := os.Remove(c.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			delErr = errors.Join(delErr, rmErr)
			continue
		}
		deleted++
		s.markGenSynced(c.key.userID, c.key.gen)
		if !s.opts.DisableSync {
			if touchedShards == nil {
				touchedShards = make(map[string]struct{})
			}
			touchedShards[c.shardDir] = struct{}{}
		}
	}
	for shardDir := range touchedShards {
		if syncErr := syncDir(shardDir); syncErr != nil {
			delErr = errors.Join(delErr, syncErr)
		}
	}
	return deleted, delErr
}
