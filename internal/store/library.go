package store

import (
	"cmp"
	"slices"
	"sync"

	"pagezero/internal/model"
)

type userLibrary struct {
	mu     sync.RWMutex
	books  []model.UserBook
	reads  []model.ReadThrough
	logs   []model.ProgressLog
	byWork map[uint32]uint32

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
}

// ViewLibrary calls fn under the user's read lock. Its functions are valid only
// during fn. Callbacks may read catalog and accounts, and must not reenter
// ViewLibrary or call methods acquiring walMu.
func (s *Store) ViewLibrary(userID uint32, fn func(LibraryView) error) error {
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
			i, found := slices.BinarySearchFunc(lib.reads[1:], id, func(r model.ReadThrough, id uint32) int {
				return cmp.Compare(r.ID, id)
			})
			if found {
				for n := lib.readLogs.ends[i+1].first; n != 0 && fn(lib.logs[n]); n = lib.readLogs.next[n] {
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
	})
}

func (lib *userLibrary) bookIndex(id uint32) (int, bool) {
	i, found := slices.BinarySearchFunc(lib.books[1:], id, func(b model.UserBook, id uint32) int {
		return cmp.Compare(b.ID, id)
	})
	if !found {
		return 0, false
	}
	return i + 1, true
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
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return model.ProgressLog{}, err
	}
	if err := s.putLogForUser(&p, userID, false); err != nil {
		return model.ProgressLog{}, err
	}
	return p, nil
}

func owned(routes []location, id, user uint32) (uint32, error) {
	if !exists(id, len(routes)) {
		return 0, ErrNotFound
	}
	loc := routes[id]
	if loc.user != user {
		return 0, ErrForbidden
	}
	return loc.index, nil
}

func updateIndex(routes []location, id, user uint32) (uint32, error) {
	if uint64(id) == uint64(len(routes)) {
		return 0, nil
	}
	return owned(routes, id, user)
}

func (s *Store) checkWorkEdition(work, edition uint32) error {
	if !exists(work, len(s.works)) {
		return ErrNotFound
	}
	if edition != 0 {
		if !exists(edition, len(s.editions)) {
			return ErrNotFound
		}
		if s.editions[edition].WorkID != work {
			return ErrInvalid
		}
	}
	return nil
}

func (s *Store) putBook(op byte, b *model.UserBook, replay bool) error {
	if !exists(b.UserID, len(s.libs)) {
		return ErrNotFound
	}
	if err := assignID(&b.ID, len(s.books), replay); err != nil {
		return err
	}
	i, err := updateIndex(s.books, b.ID, b.UserID)
	if err != nil {
		return err
	}
	if err := b.Validate(); err != nil {
		return invalid(err)
	}
	if err := s.checkWorkEdition(b.WorkID, b.EditionID); err != nil {
		return err
	}
	lib := s.libs[b.UserID]
	if other := lib.byWork[b.WorkID]; other != 0 && other != i {
		return ErrConflict
	}
	if i != 0 && lib.books[i].WorkID != b.WorkID && lib.bookReads.ends[i].first != 0 {
		return ErrConflict
	}
	if err := s.commit(op, b, replay); err != nil {
		return err
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.books))
		s.books = append(s.books, location{b.UserID, i})
		lib.bookReads.addParent()
	} else {
		delete(lib.byWork, lib.books[i].WorkID)
	}
	saveValue(&lib.books, i, *b)
	lib.byWork[b.WorkID] = i
	s.applied(replay)
	return nil
}

func (s *Store) putRead(op byte, r *model.ReadThrough, replay bool) error {
	if !exists(r.UserID, len(s.libs)) {
		return ErrNotFound
	}
	if err := assignID(&r.ID, len(s.reads), replay); err != nil {
		return err
	}
	i, err := updateIndex(s.reads, r.ID, r.UserID)
	if err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return invalid(err)
	}
	lib := s.libs[r.UserID]
	if i != 0 && (lib.reads[i].UserBookID != r.UserBookID || lib.reads[i].WorkID != r.WorkID) {
		return ErrInvalid
	}
	parent, err := owned(s.books, r.UserBookID, r.UserID)
	if err != nil {
		return err
	}
	if lib.books[parent].WorkID != r.WorkID {
		return ErrInvalid
	}
	if err := s.checkWorkEdition(r.WorkID, r.EditionID); err != nil {
		return err
	}
	if err := s.commit(op, r, replay); err != nil {
		return err
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.reads))
		s.reads = append(s.reads, location{r.UserID, i})
		lib.bookReads.append(parent, i)
		lib.readLogs.addParent()
	}
	saveValue(&lib.reads, i, *r)
	s.applied(replay)
	return nil
}

func (s *Store) putLog(op byte, p *model.ProgressLog, replay bool) error {
	if !exists(p.ReadThroughID, len(s.reads)) {
		return ErrNotFound
	}
	return s.putLogForUser(p, s.reads[p.ReadThroughID].user, replay)
}

func (s *Store) putLogForUser(p *model.ProgressLog, user uint32, replay bool) error {
	if !exists(user, len(s.libs)) {
		return ErrNotFound
	}
	if err := assignID(&p.ID, len(s.logs), replay); err != nil {
		return err
	}
	i, err := updateIndex(s.logs, p.ID, user)
	if err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return invalid(err)
	}
	lib := s.libs[user]
	if i != 0 && lib.logs[i].ReadThroughID != p.ReadThroughID {
		return ErrInvalid
	}
	parent, err := owned(s.reads, p.ReadThroughID, user)
	if err != nil {
		return err
	}
	if err := s.commit(opLog, p, replay); err != nil {
		return err
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if i == 0 {
		i = uint32(len(lib.logs))
		s.logs = append(s.logs, location{user, i})
		lib.readLogs.append(parent, i)
	}
	saveValue(&lib.logs, i, *p)
	s.applied(replay)
	return nil
}
