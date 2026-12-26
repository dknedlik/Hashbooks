package store

import (
	"cmp"
	"os"
	"slices"

	"hashbooks/internal/model"
)

type userLibrary struct {
	books  []model.UserBook
	reads  []model.ReadThrough
	logs   []model.ProgressLog
	byWork map[uint32]uint32

	bookText       map[uint32]model.UserBookText
	reasons        map[uint32]string
	notes          map[uint32]string
	shelves        map[uint8]model.UserShelf
	smartShelves   []model.SmartShelf
	nextSmartShelf uint32
	jobs           []model.ImportJob
	rows           map[uint32]map[uint32]model.ImportRow

	bookReads children
	readLogs  children
}

// Child lists use local slice positions in ascending ID order. A single
// pointer-free link per child keeps scans proportional to the parent's history.
type children struct {
	ends []childEnds
	next []uint32
}

type childEnds struct{ first, last uint32 }

func (c *children) addParent() {
	if len(c.ends) == 0 {
		c.ends = append(c.ends, childEnds{})
	}
	c.ends = append(c.ends, childEnds{})
}

func (c *children) append(parent, child uint32) {
	if len(c.next) == 0 {
		c.next = append(c.next, 0)
	}
	c.next = append(c.next, 0)
	ends := &c.ends[parent]
	if ends.first == 0 {
		ends.first = child
	} else {
		c.next[ends.last] = child
	}
	ends.last = child
}

// LibraryView provides read-only access to a user's library while the caller
// holds the user's library read lock inside Store.ViewLibrary.
// Methods replace escaping closure fields for zero-allocation hot views (P4).
type LibraryView struct {
	UserID uint32
	lib    *userLibrary
}

func (v LibraryView) Books(fn func(model.UserBook) bool) {
	for _, b := range v.lib.books[1:] {
		if !fn(b) {
			break
		}
	}
}

func (v LibraryView) ReadThroughs(userBookID uint32, fn func(model.ReadThrough) bool) {
	i, found := v.lib.bookIndex(userBookID)
	if found {
		for n := v.lib.bookReads.ends[i].first; n != 0 && fn(v.lib.reads[n]); n = v.lib.bookReads.next[n] {
		}
	}
}

func (v LibraryView) ProgressLogs(readThroughID uint32, fn func(model.ProgressLog) bool) {
	i, found := v.lib.readIndex(readThroughID)
	if found {
		for n := v.lib.readLogs.ends[i].first; n != 0 && fn(v.lib.logs[n]); n = v.lib.readLogs.next[n] {
		}
	}
}

func (v LibraryView) GetBook(workID uint32) (model.UserBook, bool) {
	i := v.lib.byWork[workID]
	return v.lib.books[i], i != 0
}

func (v LibraryView) GetBookByID(userBookID uint32) (model.UserBook, bool) {
	i, found := v.lib.bookIndex(userBookID)
	return v.lib.books[i], found
}

func (v LibraryView) BookText(userBookID uint32) (model.UserBookText, bool) {
	t, ok := v.lib.bookText[userBookID]
	return t, ok
}

func (v LibraryView) DNFReason(readThroughID uint32) (string, bool) {
	r, ok := v.lib.reasons[readThroughID]
	return r, ok
}

func (v LibraryView) ProgressNote(progressLogID uint32) (string, bool) {
	n, ok := v.lib.notes[progressLogID]
	return n, ok
}

func (v LibraryView) Shelves() []model.UserShelf {
	return v.lib.listShelves()
}

func (v LibraryView) SmartShelves() []model.SmartShelf {
	return v.lib.listSmartShelves()
}

func (v LibraryView) ImportJobs(fn func(model.ImportJob) bool) {
	for _, job := range v.lib.jobs {
		if !fn(job) {
			break
		}
	}
}

func (v LibraryView) ImportRows(jobID uint32, fn func(model.ImportRow) bool) {
	v.lib.importRows(jobID, fn)
}

// ViewLibrary calls fn under the user's read lock. Its methods are valid only
// during fn. Callbacks may read catalog and accounts, and must not reenter
// ViewLibrary or call methods acquiring walMu.
func (s *Store) ViewLibrary(userID uint32, fn func(LibraryView) error) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	slot, err := s.pinHotLibrary(userID)
	if err != nil {
		return err
	}
	defer s.unpinLibrary(slot)

	slot.mu.RLock()
	defer slot.mu.RUnlock()
	return fn(LibraryView{UserID: userID, lib: slot.lib})
}

func (lib *userLibrary) bookIndex(id uint32) (uint32, bool) {
	if len(lib.books) <= 1 || id == 0 {
		return 0, false
	}
	i, found := slices.BinarySearchFunc(lib.books[1:], id, func(b model.UserBook, id uint32) int {
		return cmp.Compare(b.ID, id)
	})
	if !found {
		return 0, false
	}
	return uint32(i + 1), true
}

func (lib *userLibrary) readIndex(id uint32) (uint32, bool) {
	if len(lib.reads) <= 1 || id == 0 {
		return 0, false
	}
	i, found := slices.BinarySearchFunc(lib.reads[1:], id, func(r model.ReadThrough, id uint32) int {
		return cmp.Compare(r.ID, id)
	})
	if !found {
		return 0, false
	}
	return uint32(i + 1), true
}

func (lib *userLibrary) logIndex(id uint32) (uint32, bool) {
	if len(lib.logs) <= 1 || id == 0 {
		return 0, false
	}
	i, found := slices.BinarySearchFunc(lib.logs[1:], id, func(p model.ProgressLog, id uint32) int {
		return cmp.Compare(p.ID, id)
	})
	if !found {
		return 0, false
	}
	return uint32(i + 1), true
}

func (lib *userLibrary) jobIndex(id uint32) (uint32, bool) {
	if len(lib.jobs) == 0 || id == 0 {
		return 0, false
	}
	i, found := slices.BinarySearchFunc(lib.jobs, id, func(j model.ImportJob, id uint32) int {
		return cmp.Compare(j.ID, id)
	})
	if !found {
		return 0, false
	}
	return uint32(i), true
}

func (s *Store) PutUserBook(userID uint32, b model.UserBook) (model.UserBook, error) {
	if b.UserID != 0 && b.UserID != userID {
		return model.UserBook{}, ErrForbidden
	}
	b.UserID = userID
	if err := s.put(opBook, &b); err != nil {
		return model.UserBook{}, err
	}
	return b, nil
}

func (s *Store) PutReadThrough(userID uint32, r model.ReadThrough) (model.ReadThrough, error) {
	if r.UserID != 0 && r.UserID != userID {
		return model.ReadThrough{}, ErrForbidden
	}
	r.UserID = userID
	if err := s.put(opRead, &r); err != nil {
		return model.ReadThrough{}, err
	}
	return r, nil
}

func (s *Store) AppendProgress(userID uint32, p model.ProgressLog) (model.ProgressLog, error) {
	rec := logRecord{ProgressLog: p, user: userID}
	if err := s.putForUser(opLog, &rec, userID); err != nil {
		return model.ProgressLog{}, err
	}
	return rec.ProgressLog, nil
}

func (s *Store) slotFor(user uint32, m mutation) *userSlot {
	if m.slot != nil {
		return m.slot
	}
	if !exists(user, len(s.libs)) {
		return nil
	}
	return s.libs[user]
}

// checkOwned preserves exact ErrNotFound vs ErrForbidden precedence:
// an ID outside 1..maxID returns ErrNotFound, while an existing ID absent from
// the caller's library (including nonexistent callers) returns ErrForbidden.
func (s *Store) checkOwned(user, id, maxID uint32, m mutation, find func(*userLibrary, uint32) (uint32, bool)) (uint32, error) {
	if id == 0 || id > maxID {
		return 0, ErrNotFound
	}
	slot := s.slotFor(user, m)
	if slot == nil || slot.lib == nil {
		return 0, ErrForbidden
	}
	i, found := find(slot.lib, id)
	if !found {
		return 0, ErrForbidden
	}
	return i, nil
}

func (s *Store) checkWorkEdition(work, edition uint32) error {
	if !exists(work, len(s.works)) {
		return ErrNotFound
	}
	if edition != 0 {
		if !exists(edition, len(s.editions)) {
			return ErrNotFound
		}
		if s.editions[edition].workID != work {
			return ErrInvalid
		}
	}
	return nil
}

func (s *Store) putBook(op byte, b *model.UserBook, m mutation) error {
	slot := s.slotFor(b.UserID, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&b.ID, s.maxBookID); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	if b.ID <= s.maxBookID {
		var found bool
		i, found = lib.bookIndex(b.ID)
		if !found {
			return ErrForbidden
		}
	}
	if err := b.Validate(); err != nil {
		return invalid(err)
	}
	if err := s.checkWorkEdition(b.WorkID, b.EditionID); err != nil {
		return err
	}
	if other := lib.byWork[b.WorkID]; other != 0 && other != i {
		return ErrConflict
	}
	if i != 0 && lib.books[i].WorkID != b.WorkID && lib.bookReads.ends[i].first != 0 {
		return ErrConflict
	}
	if err := s.commit(op, b, m); err != nil || m.mode == staging {
		return err
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.books))
		if b.ID > s.maxBookID {
			s.setMaxBookID(b.ID)
		}
		lib.bookReads.addParent()
	} else {
		delete(lib.byWork, lib.books[i].WorkID)
	}
	saveValue(&lib.books, i, *b)
	lib.byWork[b.WorkID] = i
	s.appliedUser(slot, m, 0)
	return nil
}

func (s *Store) putRead(op byte, r *model.ReadThrough, m mutation) error {
	slot := s.slotFor(r.UserID, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&r.ID, s.maxReadID); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	if r.ID <= s.maxReadID {
		var found bool
		i, found = lib.readIndex(r.ID)
		if !found {
			return ErrForbidden
		}
	}
	if err := r.Validate(); err != nil {
		return invalid(err)
	}
	if i != 0 && (lib.reads[i].UserBookID != r.UserBookID || lib.reads[i].WorkID != r.WorkID) {
		return ErrInvalid
	}
	parent, err := s.checkOwned(r.UserID, r.UserBookID, s.maxBookID, m, (*userLibrary).bookIndex)
	if err != nil {
		return err
	}
	if lib.books[parent].WorkID != r.WorkID {
		return ErrInvalid
	}
	if err := s.checkWorkEdition(r.WorkID, r.EditionID); err != nil {
		return err
	}
	if err := s.commit(op, r, m); err != nil || m.mode == staging {
		return err
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.reads))
		if r.ID > s.maxReadID {
			s.setMaxReadID(r.ID)
		}
		if m.mode == recovery && s.legacyReadOwner != nil {
			saveValue(&s.legacyReadOwner, r.ID, r.UserID)
		}
		lib.bookReads.append(parent, i)
		lib.readLogs.addParent()
	}
	saveValue(&lib.reads, i, *r)
	s.appliedUser(slot, m, 0)
	return nil
}

func (s *Store) putLogValue(p *model.ProgressLog, user uint32, hasUser bool, existing *logRecord, m mutation) error {
	if m.mode == recovery {
		if hasUser {
			if user == 0 {
				return ErrCorrupt
			}
			if s.legacyReadOwner != nil && (!exists(p.ReadThroughID, len(s.legacyReadOwner)) || s.legacyReadOwner[p.ReadThroughID] != user) {
				return ErrCorrupt
			}
		} else {
			if s.legacyReadOwner == nil || !exists(p.ReadThroughID, len(s.legacyReadOwner)) || s.legacyReadOwner[p.ReadThroughID] == 0 {
				return ErrNotFound
			}
			user = s.legacyReadOwner[p.ReadThroughID]
		}
	} else if !hasUser {
		return ErrNotFound
	}
	slot := s.slotFor(user, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&p.ID, s.maxLogID); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	if p.ID <= s.maxLogID {
		var found bool
		i, found = lib.logIndex(p.ID)
		if !found {
			return ErrForbidden
		}
	}
	if err := p.Validate(); err != nil {
		return invalid(err)
	}
	if i != 0 && lib.logs[i].ReadThroughID != p.ReadThroughID {
		return ErrInvalid
	}
	parent, err := s.checkOwned(user, p.ReadThroughID, s.maxReadID, m, (*userLibrary).readIndex)
	if err != nil {
		return err
	}
	switch m.mode {
	case direct:
		rec := existing
		if rec == nil {
			r := logRecord{ProgressLog: *p, user: user}
			rec = &r
		} else {
			rec.ProgressLog = *p
			rec.user = user
		}
		if err := s.appendFrame(opLog, rec); err != nil {
			return err
		}
	case staging:
		return nil
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.logs))
		if p.ID > s.maxLogID {
			s.setMaxLogID(p.ID)
		}
		lib.readLogs.append(parent, i)
	}
	saveValue(&lib.logs, i, *p)
	s.appliedUser(slot, m, 0)
	return nil
}
