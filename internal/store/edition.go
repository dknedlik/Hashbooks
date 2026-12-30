package store

import (
	"math"
	"slices"
	"unsafe"

	"hashbooks/internal/model"
)

const (
	edISBN13 = iota
	edISBN10
	edASIN
	edOpenLibrary
	edGoodreads
	editionIDCount

	edTitle          = editionIDCount
	edPublisher      = edTitle + 1
	edLanguage       = edTitle + 2
	editionTextCount = edTitle + 3
)

type editionSlot struct {
	text                                                [editionTextCount]textSpan
	workID, pageCount, audioSeconds, openLibraryCoverID uint32
	publishYear                                         int16
	format                                              model.Format
	abridged                                            model.AbridgedState
	flags                                               uint8
}

var _ [88]byte = [unsafe.Sizeof(editionSlot{})]byte{}
var _ [4]byte = [unsafe.Alignof(editionSlot{})]byte{}

func (e editionSlot) isScrubbed() bool { return e.workID == 0 }

func isScrubbedEditionRecord(e *model.Edition) bool {
	return e.WorkID == 0 && e.Title == "" && e.Format == 0 && e.Abridged == 0 &&
		e.ISBN13 == "" && e.ISBN10 == "" && e.ASIN == "" &&
		e.OpenLibraryKey == "" && e.GoodreadsID == "" &&
		e.PageCount == 0 && e.AudioSeconds == 0 &&
		e.Publisher == "" && e.PublishYear == 0 && e.Language == "" &&
		e.CoverSHA256 == [32]byte{} && e.OpenLibraryCoverID == 0 &&
		e.Contributors == nil && e.Flags == 0 && e.OwnerUserID == 0
}

func editionStrings(e *model.Edition) [editionTextCount]string {
	return [...]string{e.ISBN13, e.ISBN10, e.ASIN, e.OpenLibraryKey, e.GoodreadsID, e.Title, e.Publisher, e.Language}
}

func (s *Store) editionBytes(id uint32, field int) []byte {
	return s.editions[id].text[field].bytes(s.editionText)
}

func (s *Store) editionKey(field int) func(uint32) []byte {
	return func(id uint32) []byte { return s.editionBytes(id, field) }
}

func (s *Store) globalEditionKey(field int) func(uint32) []byte {
	return func(id uint32) []byte {
		if s.editions[id].isScrubbed() || s.editionOwners[id] != 0 {
			return nil
		}
		return s.editionBytes(id, field)
	}
}

func (s *Store) PutEdition(e model.Edition) (model.Edition, error) {
	e.ISBN13, e.ISBN10 = model.CleanISBN(e.ISBN13), model.CleanISBN(e.ISBN10)
	e.Contributors = append([]model.Contributor(nil), e.Contributors...)
	op := opEdition
	if e.OwnerUserID != 0 {
		op = opPrivateEdition
	}
	if err := s.put(op, &e); err != nil {
		return model.Edition{}, err
	}
	e.Contributors = slices.Clone(e.Contributors)
	return e, nil
}

func (s *Store) putEdition(op byte, e *model.Edition, m mutation) error {
	if err := m.assignID(&e.ID, len(s.editions)); err != nil {
		return err
	}
	update := exists(e.ID, len(s.editions))
	if op == opPrivateEdition && !update && m.mode == recovery && m.fromSnapshotV2 && isScrubbedEditionRecord(e) {
		s.catalogMu.Lock()
		saveValue(&s.editions, e.ID, editionSlot{})
		s.editionsCount.Store(int64(len(s.editions) - 1))
		s.edNext = append(s.edNext, 0)
		s.applied(m)
		s.catalogMu.Unlock()
		return nil
	}
	switch op {
	case opEdition:
		if e.OwnerUserID != 0 {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
	case opPrivateEdition:
		if e.OwnerUserID == 0 {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	if err := e.Validate(); err != nil {
		return invalid(err)
	}
	if !exists(e.WorkID, len(s.works)) || s.works[e.WorkID].isScrubbed() {
		return ErrNotFound
	}

	var slot editionSlot
	if update {
		slot = s.editions[e.ID]
		if slot.isScrubbed() {
			return erasedOwnerErr(m)
		}
		if slot.workID != e.WorkID {
			return ErrInvalid
		}
		if e.OwnerUserID != s.editionOwners[e.ID] {
			return ErrInvalid
		}
	}
	isLocal := e.OwnerUserID != 0
	if isLocal {
		if m.fromSnapshot && !m.fromSnapshotV2 {
			return ErrCorrupt
		}
		if !m.fromSnapshot {
			if !exists(e.OwnerUserID, len(s.users)) {
				return ErrNotFound
			}
			if s.users[e.OwnerUserID].Erased {
				return erasedOwnerErr(m)
			}
		}
	}
	workOwner := s.workOwners[e.WorkID]
	if workOwner != 0 {
		// User-local work may ONLY have editions owned by the same user.
		if e.OwnerUserID != workOwner {
			return ErrInvalid
		}
	} else if isLocal && e.Flags&model.EditionFlagReference != 0 {
		// User-local edition on a global work must NEVER be a reference edition.
		return ErrInvalid
	}
	if e.Flags&model.EditionFlagReference != 0 {
		if existingRef := s.referenceEditionID[e.WorkID]; existingRef != 0 && existingRef != e.ID {
			return ErrConflict
		}
	}
	if update {
		if slot.flags != e.Flags {
			return ErrInvalid
		}
		if slot.flags&model.EditionFlagReference != 0 && s.works[e.WorkID].coverLocked() {
			oldCover := s.editionCovers[e.ID]
			if (oldCover != [32]byte{} || slot.openLibraryCoverID != 0) &&
				(e.CoverSHA256 != oldCover || e.OpenLibraryCoverID != slot.openLibraryCoverID) {
				return ErrCoverLocked
			}
		}
	}
	values := editionStrings(e)
	var changed [editionTextCount]bool
	size := uint64(len(s.editionText))
	for i, value := range values {
		changed[i] = value != string(slot.text[i].bytes(s.editionText))
		if !changed[i] {
			continue
		}
		size += uint64(len(value))
		if !isLocal && i < editionIDCount && value != "" && s.editionIDs[i].find(value, s.editionKey(i)) != 0 {
			return ErrConflict
		}
	}
	// Unified canonical ISBN-13 ownership invariant (global L1 editions only;
	// user-local editions are private and never blocked by global aliases/ISBNs).
	if !isLocal && changed[edISBN13] && e.ISBN13 != "" {
		if _, _, conflict := s.checkISBNStringAliasConflictLocked(e.WorkID, e.ISBN13); conflict {
			return ErrConflict
		}
		if m.mode != recovery {
			if alt10, ok := model.ISBN13To10(e.ISBN13); ok {
				if otherID := s.editionIDs[edISBN10].find(alt10, s.editionKey(edISBN10)); otherID != 0 && otherID != e.ID && s.editions[otherID].workID != e.WorkID {
					return ErrConflict
				}
			}
		}
	}
	if !isLocal && changed[edISBN10] && e.ISBN10 != "" {
		if _, _, conflict := s.checkISBNStringAliasConflictLocked(e.WorkID, e.ISBN10); conflict {
			return ErrConflict
		}
		if m.mode != recovery {
			if alt13, ok := model.ISBN10To13(e.ISBN10); ok {
				if otherID := s.editionIDs[edISBN13].find(alt13, s.editionKey(edISBN13)); otherID != 0 && otherID != e.ID && s.editions[otherID].workID != e.WorkID {
					return ErrConflict
				}
			}
		}
	}
	if size > math.MaxUint32 {
		return ErrInvalid
	}
	if !isLocal && m.mode != recovery && m.mode != publishing && changed[edTitle] {
		if err := s.checkSearchAdmission(uint64(len(e.Title))); err != nil {
			return err
		}
	}
	if err := s.commit(op, e, m); err != nil || m.mode == staging {
		return err
	}

	var previous searchDoc
	searchChanged := !isLocal && m.mode != recovery && changed[edTitle]
	if searchChanged {
		s.searchMu.Lock()
		previous = s.previousSearchDoc(e.WorkID)
	}
	s.catalogMu.Lock()
	for i, value := range values {
		if !changed[i] {
			continue
		}
		old := slot.text[i]
		if !isLocal && i < editionIDCount && old.len != 0 {
			s.editionIDs[i].remove(string(old.bytes(s.editionText)), s.editionKey(i))
			s.editionIDCounts[i]--
		} else if isLocal && old.len != 0 {
			clear(s.editionText[old.off : old.off+old.len])
		}
		s.deadEditionText += int(old.len)
		slot.text[i] = textSpan{uint32(len(s.editionText)), uint32(len(value))}
		s.editionText = append(s.editionText, value...)
	}
	slot.workID, slot.format, slot.abridged, slot.publishYear = e.WorkID, e.Format, e.Abridged, e.PublishYear
	slot.pageCount, slot.audioSeconds, slot.openLibraryCoverID = e.PageCount, e.AudioSeconds, e.OpenLibraryCoverID
	slot.flags = e.Flags
	saveValue(&s.editions, e.ID, slot)
	s.editionsCount.Store(int64(len(s.editions) - 1))
	if !update {
		s.edNext = append(s.edNext, s.workEdHead[e.WorkID])
		s.workEdHead[e.WorkID] = e.ID
		if e.Flags&model.EditionFlagReference != 0 {
			s.referenceEditionID[e.WorkID] = e.ID
		}
		if isLocal {
			if s.editionOwners == nil {
				s.editionOwners = make(map[uint32]uint32)
			}
			if s.userOwnedEditions == nil {
				s.userOwnedEditions = make(map[uint32][]uint32)
			}
			s.editionOwners[e.ID] = e.OwnerUserID
			s.userOwnedEditions[e.OwnerUserID] = append(s.userOwnedEditions[e.OwnerUserID], e.ID)
		}
	}
	if !isLocal {
		for i, value := range values[:editionIDCount] {
			if changed[i] && value != "" {
				s.editionIDCounts[i]++
				s.editionIDs[i] = s.editionIDs[i].insert(e.ID, value, s.editionIDCounts[i], s.editionKey(i))
			}
		}
	}
	if e.CoverSHA256 == [32]byte{} {
		delete(s.editionCovers, e.ID)
	} else {
		if s.editionCovers == nil {
			s.editionCovers = make(map[uint32][32]byte)
		}
		s.editionCovers[e.ID] = e.CoverSHA256
	}
	if len(e.Contributors) == 0 {
		delete(s.editionContribs, e.ID)
	} else {
		if s.editionContribs == nil {
			s.editionContribs = make(map[uint32][]model.Contributor)
		}
		s.editionContribs[e.ID] = e.Contributors
	}
	s.catalogRev.Add(1)
	s.applied(m)
	s.catalogMu.Unlock()
	if searchChanged {
		repack := s.updateSearch(e.WorkID, previous)
		s.searchMu.Unlock()
		if repack {
			s.triggerSearchRepack()
		}
	} else if !isLocal && m.mode == recovery && changed[edTitle] {
		s.markReplayDirty(e.WorkID)
	}
	return nil
}

// GetEdition returns global L1 edition id (fail-closed: returns false for
// private user-local editions and scrubbed slots).
func (s *Store) GetEdition(id uint32) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEditionForUserLocked(id, 0)
}

// GetEditionForUser returns edition id if both the edition and its parent work
// are visible to viewerID (viewerID == 0 sees global L1 only).
func (s *Store) GetEditionForUser(id, viewerID uint32) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEditionForUserLocked(id, viewerID)
}

func (s *Store) FindEditionByISBN(isbn string) (model.Edition, bool) {
	isbn = model.CleanISBN(isbn)
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	id := s.editionIDs[edISBN13].find(isbn, s.editionKey(edISBN13))
	if id == 0 {
		if converted, ok := model.ISBN10To13(isbn); ok {
			id = s.editionIDs[edISBN13].find(converted, s.editionKey(edISBN13))
		}
	}
	if id == 0 {
		id = s.editionIDs[edISBN10].find(isbn, s.editionKey(edISBN10))
	}
	if id == 0 {
		if converted, ok := model.ISBN13To10(isbn); ok {
			id = s.editionIDs[edISBN10].find(converted, s.editionKey(edISBN10))
		}
	}
	return s.getEditionForUserLocked(id, 0)
}

func (s *Store) FindEditionByASIN(asin string) (model.Edition, bool) {
	return s.findEdition(edASIN, asin)
}

func (s *Store) FindEditionByOpenLibraryKey(key string) (model.Edition, bool) {
	return s.findEdition(edOpenLibrary, key)
}

func (s *Store) FindEditionByGoodreadsID(id string) (model.Edition, bool) {
	return s.findEdition(edGoodreads, id)
}

func (s *Store) findEdition(field int, key string) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEditionForUserLocked(s.editionIDs[field].find(key, s.editionKey(field)), 0)
}

func (s *Store) getEditionForUserLocked(id, viewerID uint32) (model.Edition, bool) {
	if !exists(id, len(s.editions)) || s.editions[id].isScrubbed() {
		return model.Edition{}, false
	}
	e := s.editions[id]
	if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() {
		return model.Edition{}, false
	}
	if wOwner := s.workOwners[e.workID]; wOwner != 0 && (viewerID == 0 || wOwner != viewerID) {
		return model.Edition{}, false
	}
	if eOwner := s.editionOwners[id]; eOwner != 0 && (viewerID == 0 || eOwner != viewerID) {
		return model.Edition{}, false
	}
	return s.getEditionLocked(id)
}

// getEditionLocked is unrestricted and internal-only (used for snapshots/WAL/verify
// and behind visibility checks in getEditionForUserLocked).
func (s *Store) getEditionLocked(id uint32) (model.Edition, bool) {
	if !exists(id, len(s.editions)) {
		return model.Edition{}, false
	}
	e := s.editions[id]
	if e.isScrubbed() {
		return model.Edition{}, false
	}
	text := func(field int) string { return string(e.text[field].bytes(s.editionText)) }
	return model.Edition{ID: id, WorkID: e.workID, Title: text(edTitle), Format: e.format, Abridged: e.abridged,
		ISBN13: text(edISBN13), ISBN10: text(edISBN10), ASIN: text(edASIN),
		OpenLibraryKey: text(edOpenLibrary), GoodreadsID: text(edGoodreads),
		Publisher: text(edPublisher), PublishYear: e.publishYear, Language: text(edLanguage),
		PageCount: e.pageCount, AudioSeconds: e.audioSeconds, OpenLibraryCoverID: e.openLibraryCoverID,
		CoverSHA256: s.editionCovers[id], Contributors: slices.Clone(s.editionContribs[id]), Flags: e.flags,
		OwnerUserID: s.editionOwners[id]}, true
}

// ListEditions returns global L1 editions of global L1 work workID (fail-closed:
// returns nil for user-local works and omits private user-local editions).
func (s *Store) ListEditions(workID uint32) []model.Edition {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.listEditionsForUserLocked(workID, 0)
}

// ListEditionsForUser returns editions of workID visible to viewerID
// (viewerID == 0 sees global L1 only).
func (s *Store) ListEditionsForUser(workID, viewerID uint32) []model.Edition {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.listEditionsForUserLocked(workID, viewerID)
}

func (s *Store) listEditionsForUserLocked(workID, viewerID uint32) []model.Edition {
	if !exists(workID, len(s.works)) || s.works[workID].isScrubbed() {
		return nil
	}
	if wOwner := s.workOwners[workID]; wOwner != 0 && (viewerID == 0 || wOwner != viewerID) {
		return nil
	}
	var found []model.Edition
	for id := s.workEdHead[workID]; id != 0; id = s.edNext[id] {
		if !exists(id, len(s.editions)) || s.editions[id].isScrubbed() {
			continue
		}
		if eOwner := s.editionOwners[id]; eOwner != 0 && (viewerID == 0 || eOwner != viewerID) {
			continue
		}
		edition, ok := s.getEditionLocked(id)
		if !ok {
			continue
		}
		found = append(found, edition)
	}
	slices.Reverse(found)
	return found
}

// scrubUserCatalogLocked atomically scrubs all user-local works and editions
// owned by uid during opEraseUser in O(owned + affected parent edition chains).
// Caller MUST hold walMu (or recovery), slot.mu.Lock(), catalogMu.Lock(), and
// accountsMu.Lock().
func (s *Store) scrubUserCatalogLocked(uid uint32) {
	mutated := false
	if eids := s.userOwnedEditions[uid]; len(eids) > 0 {
		scrubbedSet := make(map[uint32]struct{}, len(eids))
		affectedParents := make(map[uint32]struct{})
		for _, eid := range eids {
			if !exists(eid, len(s.editions)) || s.editions[eid].isScrubbed() {
				continue
			}
			scrubbedSet[eid] = struct{}{}
			parentWorkID := s.editions[eid].workID
			if exists(parentWorkID, len(s.works)) {
				affectedParents[parentWorkID] = struct{}{}
				if s.referenceEditionID[parentWorkID] == eid {
					s.referenceEditionID[parentWorkID] = 0
				}
			}
		}
		// Single O(N) linear filter per affected parent work chain.
		for parentWorkID := range affectedParents {
			var prev uint32
			for cur := s.workEdHead[parentWorkID]; cur != 0; {
				next := s.edNext[cur]
				if _, drop := scrubbedSet[cur]; drop {
					if prev == 0 {
						s.workEdHead[parentWorkID] = next
					} else {
						s.edNext[prev] = next
					}
					s.edNext[cur] = 0
				} else {
					prev = cur
				}
				cur = next
			}
		}
		for eid := range scrubbedSet {
			ed := s.editions[eid]
			for _, span := range ed.text {
				if span.len != 0 {
					clear(s.editionText[span.off : span.off+span.len])
					s.deadEditionText += int(span.len)
				}
			}
			s.editions[eid] = editionSlot{}
			s.edNext[eid] = 0
			delete(s.editionCovers, eid)
			delete(s.editionContribs, eid)
			delete(s.editionOwners, eid)
			mutated = true
		}
		delete(s.userOwnedEditions, uid)
	}
	if wids := s.userOwnedWorks[uid]; len(wids) > 0 {
		for _, wid := range wids {
			if !exists(wid, len(s.works)) || s.works[wid].isScrubbed() {
				continue
			}
			w := s.works[wid]
			if w.keyLen != 0 {
				clear(s.workText[w.keyOff : w.keyOff+w.keyLen])
				s.deadWorkText += int(w.keyLen)
			}
			if w.titleLen != 0 {
				clear(s.workText[w.titleOff : w.titleOff+w.titleLen])
				s.deadWorkText += int(w.titleLen)
			}
			s.works[wid] = workSlot{}
			s.workEdHead[wid] = 0
			s.workAliasHead[wid] = 0
			s.referenceEditionID[wid] = 0
			delete(s.workMeta, wid)
			delete(s.workOwners, wid)
			delete(s.privateWorkAuthors, wid)
			mutated = true
		}
		delete(s.userOwnedWorks, uid)
	}
	if mutated {
		s.catalogRev.Add(1)
	}
}

func (s *Store) repackEditionText() {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	text := make([]byte, 0, len(s.editionText)-s.deadEditionText)
	for i := range s.editions {
		if i > 0 && s.editions[i].isScrubbed() {
			continue
		}
		for j, span := range s.editions[i].text {
			s.editions[i].text[j].off = uint32(len(text))
			text = append(text, span.bytes(s.editionText)...)
		}
	}
	s.editionText, s.deadEditionText = text, 0
}
