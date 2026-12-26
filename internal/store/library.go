package store

import (
	"cmp"
	"os"
	"slices"
	"sync"

	"hashbooks/internal/model"
)

type userLibrary struct {
	mu     sync.RWMutex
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

type LibraryView struct {
	UserID       uint32
	Books        func(fn func(model.UserBook) bool)
	ReadThroughs func(userBookID uint32, fn func(model.ReadThrough) bool)
	ProgressLogs func(readThroughID uint32, fn func(model.ProgressLog) bool)
	GetBook      func(workID uint32) (model.UserBook, bool)
	GetBookByID  func(userBookID uint32) (model.UserBook, bool)
	BookText     func(userBookID uint32) (model.UserBookText, bool)
	DNFReason    func(readThroughID uint32) (string, bool)
	ProgressNote func(progressLogID uint32) (string, bool)
	Shelves      func() []model.UserShelf
	SmartShelves func() []model.SmartShelf
	ImportJobs   func(fn func(model.ImportJob) bool)
	ImportRows   func(jobID uint32, fn func(model.ImportRow) bool)
}

// ViewLibrary calls fn under the user's read lock. Its functions are valid only
// during fn. Callbacks may read catalog and accounts, and must not reenter
// ViewLibrary or call methods acquiring walMu.
func (s *Store) ViewLibrary(userID uint32, fn func(LibraryView) error) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	s.libsMu.RLock()
	if !exists(userID, len(s.libs)) {
		s.libsMu.RUnlock()
		return ErrNotFound
	}
	lib := s.libs[userID]
	s.libsMu.RUnlock()

	lib.mu.RLock()
	defer lib.mu.RUnlock()
	return fn(LibraryView{
		UserID: userID,
		Books: func(fn func(model.UserBook) bool) {
			for _, b := range lib.books[1:] {
				if !fn(b) {
					break
				}
			}
		},
		ReadThroughs: func(id uint32, fn func(model.ReadThrough) bool) {
			i, found := lib.bookIndex(id)
			if found {
				for n := lib.bookReads.ends[i].first; n != 0 && fn(lib.reads[n]); n = lib.bookReads.next[n] {
				}
			}
		},
		ProgressLogs: func(id uint32, fn func(model.ProgressLog) bool) {
			i, found := lib.readIndex(id)
			if found {
				for n := lib.readLogs.ends[i].first; n != 0 && fn(lib.logs[n]); n = lib.readLogs.next[n] {
				}
			}
		},
		GetBook: func(workID uint32) (model.UserBook, bool) {
			i := lib.byWork[workID]
			return lib.books[i], i != 0
		},
		GetBookByID: func(id uint32) (model.UserBook, bool) {
			i, found := lib.bookIndex(id)
			return lib.books[i], found
		},
		BookText: func(id uint32) (model.UserBookText, bool) {
			v, ok := lib.bookText[id]
			return v, ok
		},
		DNFReason: func(id uint32) (string, bool) {
			v, ok := lib.reasons[id]
			return v, ok
		},
		ProgressNote: func(id uint32) (string, bool) {
			v, ok := lib.notes[id]
			return v, ok
		},
		Shelves:      lib.listShelves,
		SmartShelves: lib.listSmartShelves,
		ImportJobs: func(fn func(model.ImportJob) bool) {
			for _, job := range lib.jobs {
				if !fn(job) {
					break
				}
			}
		},
		ImportRows: lib.importRows,
	})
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

// checkOwned preserves exact ErrNotFound vs ErrForbidden precedence:
// an ID outside 1..maxID returns ErrNotFound, while an existing ID absent from
// the caller's library (including nonexistent callers) returns ErrForbidden.
func (s *Store) checkOwned(user, id, maxID uint32, find func(*userLibrary, uint32) (uint32, bool)) (uint32, error) {
	if id == 0 || id > maxID {
		return 0, ErrNotFound
	}
	if !exists(user, len(s.libs)) {
		return 0, ErrForbidden
	}
	i, found := find(s.libs[user], id)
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
	if !exists(b.UserID, len(s.libs)) {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&b.ID, s.maxBookID); err != nil {
		return err
	}
	lib := s.libs[b.UserID]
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
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.books))
		if b.ID > s.maxBookID {
			s.maxBookID = b.ID
		}
		lib.bookReads.addParent()
	} else {
		delete(lib.byWork, lib.books[i].WorkID)
	}
	saveValue(&lib.books, i, *b)
	lib.byWork[b.WorkID] = i
	s.applied(m)
	return nil
}

func (s *Store) putRead(op byte, r *model.ReadThrough, m mutation) error {
	if !exists(r.UserID, len(s.libs)) {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&r.ID, s.maxReadID); err != nil {
		return err
	}
	lib := s.libs[r.UserID]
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
	parent, err := s.checkOwned(r.UserID, r.UserBookID, s.maxBookID, (*userLibrary).bookIndex)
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
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.reads))
		if r.ID > s.maxReadID {
			s.maxReadID = r.ID
		}
		if m.mode == recovery && s.legacyReadOwner != nil {
			saveValue(&s.legacyReadOwner, r.ID, r.UserID)
		}
		lib.bookReads.append(parent, i)
		lib.readLogs.addParent()
	}
	saveValue(&lib.reads, i, *r)
	s.applied(m)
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
	if !exists(user, len(s.libs)) {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&p.ID, s.maxLogID); err != nil {
		return err
	}
	lib := s.libs[user]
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
	parent, err := s.checkOwned(user, p.ReadThroughID, s.maxReadID, (*userLibrary).readIndex)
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
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.logs))
		if p.ID > s.maxLogID {
			s.maxLogID = p.ID
		}
		lib.readLogs.append(parent, i)
	}
	saveValue(&lib.logs, i, *p)
	s.applied(m)
	return nil
}
