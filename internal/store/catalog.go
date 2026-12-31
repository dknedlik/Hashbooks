package store

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"hashbooks/internal/model"
)

const (
	workFlagHasAuthors  uint8 = 1 << 0
	workFlagClassified  uint8 = 1 << 1
	workFlagCoverLocked uint8 = 1 << 2
	workSlotFlagsMask   uint8 = workFlagHasAuthors | workFlagClassified | workFlagCoverLocked
)

type workSlot struct {
	genreThemes          model.GenreThemeMask
	keyOff, keyLen       uint32
	titleOff, titleLen   uint32
	authOff, medianPages uint32
	authLen              uint16
	popularity           uint16
	year                 int16
	readingProfile       model.ReadingProfile
	toneMask             model.ToneMask
	flags                uint8
}

var _ [40]byte = [unsafe.Sizeof(workSlot{})]byte{}
var _ [4]byte = [unsafe.Alignof(workSlot{})]byte{}

type mergedAlias struct {
	keyOff       uint32
	keyLen       uint32
	targetWorkID uint32
}

var _ [12]byte = [unsafe.Sizeof(mergedAlias{})]byte{}

func (w workSlot) hasAuthors() bool  { return w.flags&workFlagHasAuthors != 0 }
func (w workSlot) classified() bool  { return w.flags&workFlagClassified != 0 }
func (w workSlot) coverLocked() bool { return w.flags&workFlagCoverLocked != 0 }
func (w workSlot) isScrubbed() bool  { return w.titleLen == 0 }

func isScrubbedWorkRecord(w *model.Work) bool {
	return w.Key == "" && w.Title == "" && w.Authors == nil && w.Year == 0 &&
		w.ReadingProfile == 0 && w.ToneMask == 0 && w.GenreThemes == 0 &&
		w.MedianPages == 0 && w.SeedPopularity == 0 && w.MergedOLKeys == nil &&
		w.Flags == 0 && w.OwnerUserID == 0
}

func (w workSlot) modelFlags() uint8 {
	if w.coverLocked() {
		return model.WorkFlagCoverLocked
	}
	return 0
}

func (w *workSlot) setHasAuthors(v bool) {
	if v {
		w.flags |= workFlagHasAuthors
	} else {
		w.flags &^= workFlagHasAuthors
	}
}

func (w *workSlot) setClassified(v bool) {
	if v {
		w.flags |= workFlagClassified
	} else {
		w.flags &^= workFlagClassified
	}
}

func (w *workSlot) setCoverLocked(v bool) {
	if v {
		w.flags |= workFlagCoverLocked
	} else {
		w.flags &^= workFlagCoverLocked
	}
}

type textSpan struct{ off, len uint32 }

func (t textSpan) bytes(arena []byte) []byte { return arena[t.off : t.off+t.len : t.off+t.len] }

const fnvOffset = 14695981039346656037
const fnvPrime = 1099511628211

func fnv64a[T ~string | ~[]byte](value T) uint64 {
	h := uint64(fnvOffset)
	for i := 0; i < len(value); i++ {
		h = (h ^ uint64(value[i])) * fnvPrime
	}
	return h
}

// The table stores only IDs. Callers supply the key bytes from their arena.
type idHash []uint32

func (h idHash) probe(key string, bytesFor func(uint32) []byte) int {
	mask := len(h) - 1
	for i := int(fnv64a(key)) & mask; ; i = (i + 1) & mask {
		if id := h[i]; id == 0 || string(bytesFor(id)) == key {
			return i
		}
	}
}

func (h idHash) find(key string, bytesFor func(uint32) []byte) uint32 {
	if len(h) == 0 {
		return 0
	}
	return h[h.probe(key, bytesFor)]
}

func (h idHash) insert(id uint32, key string, count int, bytesFor func(uint32) []byte) idHash {
	if count > len(h)/2 {
		grown := make(idHash, max(16, 2*len(h)))
		for _, stored := range h {
			if stored != 0 {
				mask := len(grown) - 1
				i := int(fnv64a(bytesFor(stored))) & mask
				for grown[i] != 0 {
					i = (i + 1) & mask
				}
				grown[i] = stored
			}
		}
		h = grown
	}
	h[h.probe(key, bytesFor)] = id
	return h
}

func (h idHash) remove(key string, bytesFor func(uint32) []byte) {
	hole := h.probe(key, bytesFor)
	mask := len(h) - 1
	for i := (hole + 1) & mask; h[i] != 0; i = (i + 1) & mask {
		home := int(fnv64a(bytesFor(h[i]))) & mask
		if (hole-home)&mask < (i-home)&mask {
			h[hole], hole = h[i], i
		}
	}
	h[hole] = 0
}

func (s *Store) PutWork(w model.Work) (model.Work, error) {
	w.Key = model.CanonicalWorkKey(w.Key)
	w.Authors = slices.Clone(w.Authors)
	w.MergedOLKeys = slices.Clone(w.MergedOLKeys)
	op := opWork
	if w.OwnerUserID != 0 {
		op = opPrivateWork
	}
	if err := s.put(op, &w); err != nil {
		return model.Work{}, err
	}
	return w, nil
}

func (s *Store) putWork(op byte, w *model.Work, m mutation) error {
	if err := m.assignID(&w.ID, len(s.works)); err != nil {
		return err
	}
	w.Key = model.CanonicalWorkKey(w.Key)
	var old workSlot
	updating := exists(w.ID, len(s.works))
	if op == opPrivateWork && !updating && m.mode == recovery && m.fromSnapshotV2 && isScrubbedWorkRecord(w) {
		s.catalogMu.Lock()
		s.workEdHead = append(s.workEdHead, 0)
		s.workAliasHead = append(s.workAliasHead, 0)
		s.referenceEditionID = append(s.referenceEditionID, 0)
		saveValue(&s.works, w.ID, workSlot{})
		s.worksCount.Store(int64(len(s.works) - 1))
		s.applied(m)
		s.catalogMu.Unlock()
		return nil
	}
	switch op {
	case opWork:
		if w.OwnerUserID != 0 {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
	case opPrivateWork:
		if w.OwnerUserID == 0 {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	if updating {
		old = s.works[w.ID]
		if old.isScrubbed() {
			return erasedOwnerErr(m)
		}
		if w.OwnerUserID != s.workOwners[w.ID] {
			return ErrInvalid
		}
		// Updating an existing work via PutWork preserves existing taxonomy fields;
		// taxonomy mutations on existing works go strictly through PutClassification.
		w.ReadingProfile, w.ToneMask, w.GenreThemes = old.readingProfile, old.toneMask, old.genreThemes
		// WorkFlagCoverLocked is immutable once set; preserve it unconditionally
		// so no update path can accidentally or intentionally unlock a locked work.
		if old.coverLocked() {
			w.Flags |= model.WorkFlagCoverLocked
		}
	}
	isLocal := w.OwnerUserID != 0
	if isLocal {
		if m.fromSnapshot && !m.fromSnapshotV2 {
			return ErrCorrupt
		}
		if !m.fromSnapshot {
			if !exists(w.OwnerUserID, len(s.users)) {
				return ErrNotFound
			}
			if s.users[w.OwnerUserID].Erased {
				return erasedOwnerErr(m)
			}
		}
	}
	if err := w.Validate(); err != nil {
		return invalid(err)
	}
	// Unified uniqueness namespace: canonical Work.Key + all merged aliases
	// (strictly global L1 works only; user-local works are completely isolated).
	if !isLocal {
		if w.Key != "" {
			if id := s.workKeyHash.find(w.Key, s.workKeyBytes); id != 0 && id != w.ID {
				return ErrConflict
			}
			if aid := s.mergedAliasHash.find(w.Key, s.mergedAliasKeyBytes); aid != 0 {
				owner := s.mergedAliases[aid].targetWorkID
				if owner != w.ID || w.MergedOLKeys == nil {
					return ErrConflict
				}
			}
		}
		if w.MergedOLKeys != nil {
			for _, alias := range w.MergedOLKeys {
				if id := s.workKeyHash.find(alias, s.workKeyBytes); id != 0 && id != w.ID {
					return ErrConflict
				}
				if aid := s.mergedAliasHash.find(alias, s.mergedAliasKeyBytes); aid != 0 && s.mergedAliases[aid].targetWorkID != w.ID {
					return ErrConflict
				}
			}
		}
	}

	keyChanged := w.Key != string(old.keySpan().bytes(s.workText))
	titleChanged := w.Title != string(old.titleSpan().bytes(s.workText))
	textLen := uint64(len(s.workText))
	if keyChanged {
		textLen += uint64(len(w.Key))
	}
	if titleChanged {
		textLen += uint64(len(w.Title))
	}
	var oldAuthors []uint32
	var authorsChanged bool
	if isLocal {
		authorsChanged = !slices.Equal(w.Authors, s.privateWorkAuthors[w.ID])
	} else {
		oldAuthors = s.authorIDs(old)
		authorsChanged = len(w.Authors) != len(oldAuthors)
		if !authorsChanged {
			for i, id := range oldAuthors {
				if w.Authors[i] != string(s.workAuthorBytes(id)) {
					authorsChanged = true
					break
				}
			}
		}
	}

	aliasesChanged := false
	if w.MergedOLKeys != nil {
		if !updating {
			aliasesChanged = len(w.MergedOLKeys) > 0
		} else {
			aliasesChanged = !s.workAliasesEqual(w.ID, w.MergedOLKeys)
		}
	}
	// Preserve immutable KeyOverride.ToKey referential integrity across work updates.
	if !isLocal && updating && len(s.keyOverrides) > 0 && (keyChanged || aliasesChanged) {
		keyRetained := func(k string) bool {
			if k == w.Key {
				return true
			}
			if w.MergedOLKeys != nil {
				return slices.Contains(w.MergedOLKeys, k)
			}
			for aid := s.workAliasHead[w.ID]; aid != 0; aid = s.mergedAliasNext[aid] {
				if string(s.mergedAliasKeyBytes(aid)) == k {
					return true
				}
			}
			return false
		}
		if keyChanged && old.keyLen != 0 {
			oldKey := string(old.keySpan().bytes(s.workText))
			if s.isKeyOverrideTargetLocked(oldKey) && !keyRetained(oldKey) {
				return ErrConflict
			}
		}
		if aliasesChanged {
			for aid := s.workAliasHead[w.ID]; aid != 0; aid = s.mergedAliasNext[aid] {
				oldAlias := string(s.mergedAliasKeyBytes(aid))
				if s.isKeyOverrideTargetLocked(oldAlias) && !keyRetained(oldAlias) {
					return ErrConflict
				}
			}
		}
	}

	if textLen > math.MaxUint32 {
		return ErrInvalid
	}
	if aliasesChanged {
		if uint64(len(s.mergedAliases))+uint64(len(w.MergedOLKeys)) > math.MaxUint32 {
			return ErrInvalid
		}
		aliasTextLen := uint64(len(s.mergedAliasText))
		for _, alias := range w.MergedOLKeys {
			aliasTextLen += uint64(len(alias))
		}
		if aliasTextLen > math.MaxUint32 {
			return ErrInvalid
		}
	}
	if !isLocal && authorsChanged {
		if uint64(len(s.workAuthors))+uint64(authorSpanSize(len(w.Authors))) > math.MaxUint32 {
			return ErrInvalid
		}
		// Only do the extra lookup near the arena limit. Duplicate new names
		// within a work share one allocation.
		maxText := uint64(len(s.authorText))
		for _, name := range w.Authors {
			maxText += uint64(len(name))
		}
		if maxText > math.MaxUint32 {
			added := make(map[string]struct{})
			maxText = uint64(len(s.authorText))
			for _, name := range w.Authors {
				if _, seen := added[name]; !seen && s.authorHash.find(name, s.workAuthorBytes) == 0 {
					added[name] = struct{}{}
					maxText += uint64(len(name))
				}
			}
			if maxText > math.MaxUint32 {
				return ErrInvalid
			}
		}
	}
	if m.mode != recovery && m.mode != publishing {
		// Validate the resulting complete materialized work (including preserved aliases
		// when MergedOLKeys == nil) against maxPayload BEFORE WAL admission so a committed
		// WAL record can never make subsequent snapshot compaction fail.
		if s.encodedMaterializedWorkSize(w, updating) > maxPayload {
			return fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
		}
		if !isLocal && (titleChanged || authorsChanged) {
			var extra uint64
			if titleChanged {
				extra += uint64(len(w.Title))
			}
			if authorsChanged {
				for _, name := range w.Authors {
					extra += uint64(len(name))
				}
			}
			if err := s.checkSearchAdmission(extra); err != nil {
				return err
			}
		}
	}
	if err := s.commit(op, w, m); err != nil || m.mode == staging {
		return err
	}

	var previous searchDoc
	popularityChanged := w.SeedPopularity != old.popularity
	searchChanged := !isLocal && m.mode != recovery && (titleChanged || authorsChanged || popularityChanged)
	if searchChanged {
		s.searchMu.Lock()
		previous = s.previousSearchDoc(w.ID)
	}
	s.catalogMu.Lock()
	slot := old
	slot.year, slot.medianPages, slot.popularity = w.Year, w.MedianPages, w.SeedPopularity
	slot.readingProfile, slot.toneMask, slot.genreThemes = w.ReadingProfile, w.ToneMask, w.GenreThemes
	slot.setHasAuthors(w.Authors != nil)
	slot.setCoverLocked(w.Flags&model.WorkFlagCoverLocked != 0)
	if keyChanged {
		if !isLocal && old.keyLen != 0 {
			s.workKeyHash.remove(string(s.workKeyBytes(w.ID)), s.workKeyBytes)
			s.workKeyCount--
		} else if isLocal && old.keyLen != 0 {
			clear(s.workText[old.keyOff : old.keyOff+old.keyLen])
		}
		s.deadWorkText += int(old.keyLen)
		slot.keyOff, slot.keyLen = uint32(len(s.workText)), uint32(len(w.Key))
		s.workText = append(s.workText, w.Key...)
	}
	if titleChanged {
		if isLocal && old.titleLen != 0 {
			clear(s.workText[old.titleOff : old.titleOff+old.titleLen])
		}
		s.deadWorkText += int(old.titleLen)
		slot.titleOff, slot.titleLen = uint32(len(s.workText)), uint32(len(w.Title))
		s.workText = append(s.workText, w.Title...)
	}
	if isLocal {
		slot.authOff, slot.authLen = 0, 0
		if len(w.Authors) == 0 {
			delete(s.privateWorkAuthors, w.ID)
		} else {
			if s.privateWorkAuthors == nil {
				s.privateWorkAuthors = make(map[uint32][]string)
			}
			s.privateWorkAuthors[w.ID] = slices.Clone(w.Authors)
		}
	} else if authorsChanged {
		s.deadWorkAuthors += authorSpanSize(len(oldAuthors))
		slot.authOff, slot.authLen = uint32(len(s.workAuthors)), uint16(min(len(w.Authors), math.MaxUint16))
		if slot.authLen == math.MaxUint16 {
			s.workAuthors = append(s.workAuthors, uint32(len(w.Authors)))
		}
		for _, name := range w.Authors {
			id := s.authorHash.find(name, s.workAuthorBytes)
			if id == 0 {
				id = uint32(len(s.authors))
				s.authors = append(s.authors, textSpan{uint32(len(s.authorText)), uint32(len(name))})
				s.authorText = append(s.authorText, name...)
				s.authorHash = s.authorHash.insert(id, name, len(s.authors)-1, s.workAuthorBytes)
			}
			s.workAuthors = append(s.workAuthors, id)
		}
	}
	if !updating {
		s.workEdHead = append(s.workEdHead, 0)
		s.workAliasHead = append(s.workAliasHead, 0)
		s.referenceEditionID = append(s.referenceEditionID, 0)
		if isLocal {
			if s.workOwners == nil {
				s.workOwners = make(map[uint32]uint32)
			}
			if s.userOwnedWorks == nil {
				s.userOwnedWorks = make(map[uint32][]uint32)
			}
			s.workOwners[w.ID] = w.OwnerUserID
			s.userOwnedWorks[w.OwnerUserID] = append(s.userOwnedWorks[w.OwnerUserID], w.ID)
		}
	}
	saveValue(&s.works, w.ID, slot)
	s.worksCount.Store(int64(len(s.works) - 1))
	if !isLocal && keyChanged && w.Key != "" {
		s.workKeyCount++
		s.workKeyHash = s.workKeyHash.insert(w.ID, w.Key, s.workKeyCount, s.workKeyBytes)
	}
	if !isLocal && aliasesChanged {
		// Backward-shift remove from mergedAliasHash and unlink before invalidating alias slots/arena.
		for aid := s.workAliasHead[w.ID]; aid != 0; {
			next := s.mergedAliasNext[aid]
			oldAlias := s.mergedAliases[aid]
			if oldAlias.keyLen != 0 {
				s.mergedAliasHash.remove(string(s.mergedAliasKeyBytes(aid)), s.mergedAliasKeyBytes)
				s.mergedAliasCount--
				s.deadMergedAliasText += int(oldAlias.keyLen)
			}
			s.mergedAliases[aid] = mergedAlias{}
			s.mergedAliasNext[aid] = 0
			s.deadMergedAliases++
			aid = next
		}
		s.workAliasHead[w.ID] = 0
		for i := len(w.MergedOLKeys) - 1; i >= 0; i-- {
			alias := w.MergedOLKeys[i]
			aid := uint32(len(s.mergedAliases))
			off := uint32(len(s.mergedAliasText))
			s.mergedAliasText = append(s.mergedAliasText, alias...)
			s.mergedAliases = append(s.mergedAliases, mergedAlias{
				keyOff:       off,
				keyLen:       uint32(len(alias)),
				targetWorkID: w.ID,
			})
			s.mergedAliasNext = append(s.mergedAliasNext, s.workAliasHead[w.ID])
			s.workAliasHead[w.ID] = aid
			s.mergedAliasCount++
			s.mergedAliasHash = s.mergedAliasHash.insert(aid, alias, s.mergedAliasCount, s.mergedAliasKeyBytes)
		}
	} else if m.mode != recovery && w.MergedOLKeys == nil && s.workAliasHead[w.ID] != 0 {
		w.MergedOLKeys = s.workAliasStrings(w.ID)
	}
	s.catalogRev.Add(1)
	s.applied(m)
	s.catalogMu.Unlock()
	if searchChanged {
		repack := s.updateSearch(w.ID, previous)
		s.searchMu.Unlock()
		if repack {
			s.triggerSearchRepack()
		}
	} else if !isLocal && m.mode == recovery && (titleChanged || authorsChanged || popularityChanged) {
		s.markReplayDirty(w.ID)
	}
	return nil
}

func (w workSlot) keySpan() textSpan   { return textSpan{w.keyOff, w.keyLen} }
func (w workSlot) titleSpan() textSpan { return textSpan{w.titleOff, w.titleLen} }

func (s *Store) workKeyBytes(id uint32) []byte {
	return s.works[id].keySpan().bytes(s.workText)
}

func (s *Store) globalWorkKeyBytes(id uint32) []byte {
	if s.works[id].isScrubbed() || s.workOwners[id] != 0 {
		return nil
	}
	return s.works[id].keySpan().bytes(s.workText)
}

func (s *Store) workTitleBytes(id uint32) []byte {
	return s.works[id].titleSpan().bytes(s.workText)
}

func (s *Store) workAuthorBytes(id uint32) []byte { return s.authors[id].bytes(s.authorText) }

func (s *Store) mergedAliasKeyBytes(aid uint32) []byte {
	a := s.mergedAliases[aid]
	return s.mergedAliasText[a.keyOff : a.keyOff+a.keyLen]
}

func (s *Store) workAliasesEqual(workID uint32, want []string) bool {
	idx := 0
	for aid := s.workAliasHead[workID]; aid != 0; aid = s.mergedAliasNext[aid] {
		if idx >= len(want) || string(s.mergedAliasKeyBytes(aid)) != want[idx] {
			return false
		}
		idx++
	}
	return idx == len(want)
}

func (s *Store) workAliasStrings(workID uint32) []string {
	head := s.workAliasHead[workID]
	if head == 0 {
		return nil
	}
	n := 0
	for aid := head; aid != 0; aid = s.mergedAliasNext[aid] {
		n++
	}
	out := make([]string, 0, n)
	for aid := head; aid != 0; aid = s.mergedAliasNext[aid] {
		out = append(out, string(s.mergedAliasKeyBytes(aid)))
	}
	return out
}

func authorSpanSize(count int) int {
	if count >= math.MaxUint16 {
		return count + 1
	}
	return count
}

func (s *Store) authorIDs(w workSlot) []uint32 {
	off, n := w.authOff, uint32(w.authLen)
	if n == math.MaxUint16 {
		n = s.workAuthors[off]
		off++
	}
	return s.workAuthors[off : off+n]
}

// GetWork returns global L1 work id (fail-closed: returns false for private
// user-local works and scrubbed slots).
func (s *Store) GetWork(id uint32) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWorkForUserLocked(id, 0)
}

// GetWorkForUser returns work id if it is a global L1 work or owned by viewerID
// (viewerID == 0 sees global L1 works only).
func (s *Store) GetWorkForUser(id, viewerID uint32) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWorkForUserLocked(id, viewerID)
}

func (s *Store) FindWorkByKey(key string) (model.Work, bool) {
	key = model.CanonicalWorkKey(key)
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWorkForUserLocked(s.workKeyHash.find(key, s.workKeyBytes), 0)
}

func (s *Store) FindWorkByKeyOrAlias(key string) (model.Work, bool) {
	if key == "" {
		return model.Work{}, false
	}
	key = model.CanonicalWorkKey(key)
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	if id := s.workKeyHash.find(key, s.workKeyBytes); id != 0 {
		return s.getWorkForUserLocked(id, 0)
	}
	if aid := s.mergedAliasHash.find(key, s.mergedAliasKeyBytes); aid != 0 {
		return s.getWorkForUserLocked(s.mergedAliases[aid].targetWorkID, 0)
	}
	return model.Work{}, false
}

// FindUserWorkByKey returns the private user-local work owned by userID with
// canonical work key (O(user's private works), retry-safe even before any
// UserBook references the work). Returns false when userID == 0 or key == "".
func (s *Store) FindUserWorkByKey(userID uint32, key string) (model.Work, bool) {
	if userID == 0 || key == "" {
		return model.Work{}, false
	}
	key = model.CanonicalWorkKey(key)
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	for _, wid := range s.userOwnedWorks[userID] {
		if !exists(wid, len(s.works)) || s.works[wid].isScrubbed() || s.workOwners[wid] != userID {
			continue
		}
		if string(s.workKeyBytes(wid)) == key {
			return s.getWorkLocked(wid)
		}
	}
	return model.Work{}, false
}

// FindUserEditionsByIdentifier returns all private user-local editions owned by
// userID matching any supplied non-empty identifier (O(user's private editions)).
func (s *Store) FindUserEditionsByIdentifier(userID uint32, isbn13, isbn10, asin, goodreadsID string) []model.Edition {
	if userID == 0 || (isbn13 == "" && isbn10 == "" && asin == "" && goodreadsID == "") {
		return nil
	}
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	eids := s.userOwnedEditions[userID]
	if len(eids) == 0 {
		return nil
	}
	var out []model.Edition
	for _, eid := range eids {
		if !exists(eid, len(s.editions)) || s.editions[eid].isScrubbed() || s.editionOwners[eid] != userID {
			continue
		}
		hit := (isbn13 != "" && string(s.editionBytes(eid, edISBN13)) == isbn13) ||
			(isbn10 != "" && string(s.editionBytes(eid, edISBN10)) == isbn10) ||
			(asin != "" && string(s.editionBytes(eid, edASIN)) == asin) ||
			(goodreadsID != "" && string(s.editionBytes(eid, edGoodreads)) == goodreadsID)
		if !hit {
			continue
		}
		if ed, ok := s.getEditionLocked(eid); ok {
			out = append(out, ed)
		}
	}
	return out
}

func (s *Store) getWorkForUserLocked(id, viewerID uint32) (model.Work, bool) {
	if !exists(id, len(s.works)) || s.works[id].isScrubbed() {
		return model.Work{}, false
	}
	if owner := s.workOwners[id]; owner != 0 && (viewerID == 0 || owner != viewerID) {
		return model.Work{}, false
	}
	return s.getWorkLocked(id)
}

// getWorkLocked is unrestricted and internal-only (used for snapshots/WAL/verify
// and behind visibility checks in getWorkForUserLocked).
func (s *Store) getWorkLocked(id uint32) (model.Work, bool) {
	if !exists(id, len(s.works)) {
		return model.Work{}, false
	}
	slot := s.works[id]
	if slot.isScrubbed() {
		return model.Work{}, false
	}
	owner := s.workOwners[id]
	w := model.Work{
		ID:             id,
		Key:            string(s.workKeyBytes(id)),
		Title:          string(s.workTitleBytes(id)),
		Year:           slot.year,
		ReadingProfile: slot.readingProfile,
		ToneMask:       slot.toneMask,
		GenreThemes:    slot.genreThemes,
		MedianPages:    slot.medianPages,
		SeedPopularity: slot.popularity,
		MergedOLKeys:   s.workAliasStrings(id),
		Flags:          slot.modelFlags(),
		OwnerUserID:    owner,
	}
	if slot.hasAuthors() {
		if owner != 0 {
			if priv := s.privateWorkAuthors[id]; len(priv) > 0 {
				w.Authors = slices.Clone(priv)
			} else {
				w.Authors = []string{}
			}
		} else {
			ids := s.authorIDs(slot)
			w.Authors = make([]string, len(ids))
			for i, aid := range ids {
				w.Authors[i] = string(s.workAuthorBytes(aid))
			}
		}
	}
	return w, true
}

// walMu excludes writers. catalogMu protects readers while the offsets move.
func (s *Store) repackWorkArenas() {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	text := make([]byte, 0, len(s.workText)-s.deadWorkText)
	authors := make([]uint32, 0, len(s.workAuthors)-s.deadWorkAuthors)
	for i := 1; i < len(s.works); i++ {
		slot := &s.works[i]
		if slot.isScrubbed() {
			continue
		}
		key, title := s.workKeyBytes(uint32(i)), s.workTitleBytes(uint32(i))
		slot.keyOff = uint32(len(text))
		text = append(text, key...)
		slot.titleOff = uint32(len(text))
		text = append(text, title...)
		if s.workOwners[uint32(i)] != 0 {
			slot.authOff, slot.authLen = 0, 0
			continue
		}
		off, size := slot.authOff, authorSpanSize(len(s.authorIDs(*slot)))
		slot.authOff = uint32(len(authors))
		authors = append(authors, s.workAuthors[off:off+uint32(size)]...)
	}
	s.workText, s.workAuthors = text, authors
	s.deadWorkText, s.deadWorkAuthors = 0, 0
}

// walMu excludes writers. catalogMu protects readers while merged alias arenas repack.
func (s *Store) repackMergedAliases() {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	live := s.mergedAliasCount
	if live == 0 {
		s.mergedAliasText = nil
		s.mergedAliases = make([]mergedAlias, 1)
		s.mergedAliasNext = make([]uint32, 1)
		s.mergedAliasHash = nil
		for i := range s.workAliasHead {
			s.workAliasHead[i] = 0
		}
		s.deadMergedAliasText = 0
		s.deadMergedAliases = 0
		return
	}
	text := make([]byte, 0, len(s.mergedAliasText)-s.deadMergedAliasText)
	aliases := make([]mergedAlias, 1, live+1)
	next := make([]uint32, 1, live+1)
	newHead := make([]uint32, len(s.workAliasHead))
	for wid := 1; wid < len(s.works); wid++ {
		var first, last uint32
		for aid := s.workAliasHead[wid]; aid != 0; aid = s.mergedAliasNext[aid] {
			old := s.mergedAliases[aid]
			kb := s.mergedAliasText[old.keyOff : old.keyOff+old.keyLen]
			newID := uint32(len(aliases))
			off := uint32(len(text))
			text = append(text, kb...)
			aliases = append(aliases, mergedAlias{
				keyOff:       off,
				keyLen:       old.keyLen,
				targetWorkID: uint32(wid),
			})
			next = append(next, 0)
			if first == 0 {
				first = newID
			} else {
				next[last] = newID
			}
			last = newID
		}
		newHead[wid] = first
	}
	s.mergedAliasText = text
	s.mergedAliases = aliases
	s.mergedAliasNext = next
	s.workAliasHead = newHead
	s.mergedAliasCount = len(aliases) - 1
	s.deadMergedAliasText = 0
	s.deadMergedAliases = 0
	capHash := 16
	for capHash < 2*s.mergedAliasCount {
		capHash *= 2
	}
	newHash := make(idHash, capHash)
	for aid := 1; aid < len(aliases); aid++ {
		newHash = newHash.insert(uint32(aid), string(s.mergedAliasKeyBytes(uint32(aid))), aid, s.mergedAliasKeyBytes)
	}
	s.mergedAliasHash = newHash
}
