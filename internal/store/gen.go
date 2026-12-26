package store

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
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
func (s *Store) unpinGen(userID uint32, gen uint64) {
	if gen == 0 {
		return
	}
	key := userGenKey{userID: userID, gen: gen}
	s.genMu.Lock()
	if s.genPins != nil {
		if n := s.genPins[key]; n <= 1 {
			delete(s.genPins, key)
			if len(s.genPins) == 0 {
				s.genPins = nil
			}
		} else {
			s.genPins[key] = n - 1
		}
	}
	s.genMu.Unlock()
}

// publishActiveGen atomically updates activeGens[desc.userID] under genMu and
// optionally releases a pre-write pin for (desc.userID, desc.gen).
func (s *Store) publishActiveGen(desc userGenDesc, unpin bool) {
	s.genMu.Lock()
	if desc.gen == 0 {
		delete(s.activeGens, desc.userID)
	} else {
		if s.activeGens == nil {
			s.activeGens = make(map[uint32]userGenDesc)
		}
		s.activeGens[desc.userID] = desc
		if unpin && s.genPins != nil {
			key := userGenKey{userID: desc.userID, gen: desc.gen}
			if n := s.genPins[key]; n <= 1 {
				delete(s.genPins, key)
				if len(s.genPins) == 0 {
					s.genPins = nil
				}
			} else {
				s.genPins[key] = n - 1
			}
		}
	}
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
//  1. Enumerate candidate regular files on disk FIRST.
//  2. Snapshot retention set atomically under genMu.
//  3. Delete only enumerated candidates absent from the retention snapshot, outside genMu.
//
// Because writers pin (userID, gen) BEFORE creating files on disk, any file present
// during step 1 is either retained in step 2 or genuinely obsolete; any file created
// after step 1 is not in candidates and cannot be deleted.
func (s *Store) gcUserGenerations() (deleted int, err error) {
	s.gcMu.Lock()
	defer s.gcMu.Unlock()

	usersDir := filepath.Join(s.dir, "users")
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
		// Never follow symlinks or inspect non-directory entries.
		if !se.IsDir() || se.Type()&os.ModeSymlink != 0 {
			continue
		}
		if _, ok := parseUserShardName(se.Name()); !ok {
			continue
		}
		shardDir := filepath.Join(usersDir, se.Name())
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
