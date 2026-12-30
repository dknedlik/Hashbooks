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

func editionStrings(e *model.Edition) [editionTextCount]string {
	return [...]string{e.ISBN13, e.ISBN10, e.ASIN, e.OpenLibraryKey, e.GoodreadsID, e.Title, e.Publisher, e.Language}
}

func (s *Store) editionBytes(id uint32, field int) []byte {
	return s.editions[id].text[field].bytes(s.editionText)
}

func (s *Store) editionKey(field int) func(uint32) []byte {
	return func(id uint32) []byte { return s.editionBytes(id, field) }
}

func (s *Store) PutEdition(e model.Edition) (model.Edition, error) {
	e.ISBN13, e.ISBN10 = model.CleanISBN(e.ISBN13), model.CleanISBN(e.ISBN10)
	e.Contributors = append([]model.Contributor(nil), e.Contributors...)
	if err := s.put(opEdition, &e); err != nil {
		return model.Edition{}, err
	}
	e.Contributors = slices.Clone(e.Contributors)
	return e, nil
}

func (s *Store) putEdition(op byte, e *model.Edition, m mutation) error {
	if err := m.assignID(&e.ID, len(s.editions)); err != nil {
		return err
	}
	if err := e.Validate(); err != nil {
		return invalid(err)
	}
	if !exists(e.WorkID, len(s.works)) {
		return ErrNotFound
	}

	var slot editionSlot
	update := exists(e.ID, len(s.editions))
	if update {
		slot = s.editions[e.ID]
		if slot.workID != e.WorkID {
			return ErrInvalid
		}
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
		if i < editionIDCount && value != "" && s.editionIDs[i].find(value, s.editionKey(i)) != 0 {
			return ErrConflict
		}
	}
	// Unified canonical ISBN-13 ownership invariant:
	//  - Always reject claiming an ISBN-13 (via ISBN13 or equivalent ISBN10) owned by
	//    a different work in immutable isbn_aliases (allowed when aliasWorkID == e.WorkID).
	//  - On live mutations (m.mode != recovery), also reject cross-format concrete
	//    edition conflicts across different works (ISBN10 <-> ISBN13); recovery tolerates
	//    pre-existing legacy concrete pairs so older snapshots/WALs upgrade cleanly.
	if changed[edISBN13] && e.ISBN13 != "" {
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
	if changed[edISBN10] && e.ISBN10 != "" {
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
	if m.mode != recovery && m.mode != publishing && changed[edTitle] {
		if err := s.checkSearchAdmission(uint64(len(e.Title))); err != nil {
			return err
		}
	}
	if err := s.commit(op, e, m); err != nil || m.mode == staging {
		return err
	}

	var previous searchDoc
	searchChanged := m.mode != recovery && changed[edTitle]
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
		if i < editionIDCount && old.len != 0 {
			s.editionIDs[i].remove(string(old.bytes(s.editionText)), s.editionKey(i))
			s.editionIDCounts[i]--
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
	}
	for i, value := range values[:editionIDCount] {
		if changed[i] && value != "" {
			s.editionIDCounts[i]++
			s.editionIDs[i] = s.editionIDs[i].insert(e.ID, value, s.editionIDCounts[i], s.editionKey(i))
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
	} else if m.mode == recovery && changed[edTitle] {
		s.markReplayDirty(e.WorkID)
	}
	return nil
}

func (s *Store) GetEdition(id uint32) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEdition(id)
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
	return s.getEdition(id)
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
	return s.getEdition(s.editionIDs[field].find(key, s.editionKey(field)))
}

func (s *Store) getEdition(id uint32) (model.Edition, bool) {
	if !exists(id, len(s.editions)) {
		return model.Edition{}, false
	}
	e := s.editions[id]
	text := func(field int) string { return string(e.text[field].bytes(s.editionText)) }
	return model.Edition{ID: id, WorkID: e.workID, Title: text(edTitle), Format: e.format, Abridged: e.abridged,
		ISBN13: text(edISBN13), ISBN10: text(edISBN10), ASIN: text(edASIN),
		OpenLibraryKey: text(edOpenLibrary), GoodreadsID: text(edGoodreads),
		Publisher: text(edPublisher), PublishYear: e.publishYear, Language: text(edLanguage),
		PageCount: e.pageCount, AudioSeconds: e.audioSeconds, OpenLibraryCoverID: e.openLibraryCoverID,
		CoverSHA256: s.editionCovers[id], Contributors: slices.Clone(s.editionContribs[id]), Flags: e.flags}, true
}

func (s *Store) ListEditions(workID uint32) []model.Edition {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.listEditions(workID)
}

func (s *Store) listEditions(workID uint32) []model.Edition {
	if !exists(workID, len(s.works)) {
		return nil
	}
	var found []model.Edition
	for id := s.workEdHead[workID]; id != 0; id = s.edNext[id] {
		edition, _ := s.getEdition(id)
		found = append(found, edition)
	}
	slices.Reverse(found)
	return found
}

func (s *Store) repackEditionText() {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	text := make([]byte, 0, len(s.editionText)-s.deadEditionText)
	for i := range s.editions {
		for j, span := range s.editions[i].text {
			s.editions[i].text[j].off = uint32(len(text))
			text = append(text, span.bytes(s.editionText)...)
		}
	}
	s.editionText, s.deadEditionText = text, 0
}
