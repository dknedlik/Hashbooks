package store

import (
	"slices"
	"strings"

	"pagezero/internal/model"
)

func (s *Store) PutWork(w model.Work) (model.Work, error) {
	if err := s.put(opWork, &w); err != nil {
		return model.Work{}, err
	}
	return w, nil
}

func (s *Store) putWork(op byte, w *model.Work, replay bool) error {
	if err := assignID(&w.ID, len(s.works), replay); err != nil {
		return err
	}
	if err := w.Validate(); err != nil {
		return invalid(err)
	}
	if id := s.workKeys[w.Key]; id != 0 && id != w.ID {
		return ErrConflict
	}
	if err := s.commit(op, w, replay); err != nil {
		return err
	}
	stored := cloneWork(*w)
	var old model.Work
	s.catalogMu.Lock()
	if exists(w.ID, len(s.works)) {
		old = s.works[w.ID]
		delete(s.workKeys, old.Key)
	}
	saveValue(&s.works, w.ID, stored)
	if w.Key != "" {
		s.workKeys[w.Key] = w.ID
	}
	s.applied(replay)
	s.catalogMu.Unlock()
	if !replay {
		s.updateSearch(old, stored)
	}
	return nil
}

func cloneWork(w model.Work) model.Work {
	w.Authors = slices.Clone(w.Authors)
	return w
}

func (s *Store) GetWork(id uint32) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWork(id)
}

func (s *Store) FindWorkByKey(key string) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWork(s.workKeys[key])
}

func (s *Store) getWork(id uint32) (model.Work, bool) {
	if !exists(id, len(s.works)) {
		return model.Work{}, false
	}
	return cloneWork(s.works[id]), true
}

func (s *Store) PutEdition(e model.Edition) (model.Edition, error) {
	if err := s.put(opEdition, &e); err != nil {
		return model.Edition{}, err
	}
	return e, nil
}

func (s *Store) putEdition(op byte, e *model.Edition, replay bool) error {
	if err := assignID(&e.ID, len(s.editions), replay); err != nil {
		return err
	}
	update := exists(e.ID, len(s.editions))
	if update && s.editions[e.ID].WorkID != e.WorkID {
		return ErrInvalid
	}
	if err := e.Validate(); err != nil {
		return invalid(err)
	}
	if !exists(e.WorkID, len(s.works)) {
		return ErrNotFound
	}
	if id := s.isbns[e.ISBN13]; id != 0 && id != e.ID {
		return ErrConflict
	}
	if err := s.commit(op, e, replay); err != nil {
		return err
	}
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if update {
		delete(s.isbns, s.editions[e.ID].ISBN13)
	} else {
		s.editionsByWork[e.WorkID] = append(s.editionsByWork[e.WorkID], e.ID)
	}
	saveValue(&s.editions, e.ID, *e)
	if e.ISBN13 != "" {
		s.isbns[e.ISBN13] = e.ID
	}
	s.applied(replay)
	return nil
}

func (s *Store) GetEdition(id uint32) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEdition(id)
}

func (s *Store) FindEditionByISBN(isbn13 string) (model.Edition, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getEdition(s.isbns[isbn13])
}

func (s *Store) getEdition(id uint32) (model.Edition, bool) {
	if !exists(id, len(s.editions)) {
		return model.Edition{}, false
	}
	return s.editions[id], true
}

func (s *Store) ListEditions(workID uint32) []model.Edition {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	var found []model.Edition
	for _, id := range s.editionsByWork[workID] {
		found = append(found, s.editions[id])
	}
	return found
}

func normalizeHandle(handle string) string {
	return strings.ToLower(strings.TrimSpace(handle))
}

func (s *Store) CreateUser(u model.User) (model.User, error) {
	if u.ID != 0 {
		return model.User{}, ErrInvalid
	}
	if err := s.put(opUser, &u); err != nil {
		return model.User{}, err
	}
	return u, nil
}

func (s *Store) putUser(op byte, u *model.User, replay bool) error {
	if err := assignID(&u.ID, len(s.users), replay); err != nil {
		return err
	}
	if err := u.Validate(); err != nil {
		return invalid(err)
	}
	handle := normalizeHandle(u.Handle)
	if id := s.userKeys[u.Key]; id != 0 && id != u.ID {
		return ErrConflict
	}
	if id := s.handles[handle]; id != 0 && id != u.ID {
		return ErrConflict
	}
	if err := s.commit(op, u, replay); err != nil {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	// Publish the new library and account together.
	if uint64(u.ID) == uint64(len(s.users)) {
		lib := &userLibrary{
			books: make([]model.UserBook, 1), reads: make([]model.ReadThrough, 1),
			logs: make([]model.ProgressLog, 1), byWork: make(map[uint32]uint32),
		}
		s.libsMu.Lock()
		defer s.libsMu.Unlock()
		s.libs = append(s.libs, lib)
	}
	if exists(u.ID, len(s.users)) {
		old := s.users[u.ID]
		delete(s.userKeys, old.Key)
		delete(s.handles, normalizeHandle(old.Handle))
	}
	saveValue(&s.users, u.ID, *u)
	s.userKeys[u.Key], s.handles[handle] = u.ID, u.ID
	s.applied(replay)
	return nil
}

func (s *Store) GetUser(id uint32) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(id)
}

func (s *Store) FindUserByKey(key string) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(s.userKeys[key])
}

func (s *Store) FindUserByHandle(handle string) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(s.handles[normalizeHandle(handle)])
}

func (s *Store) getUser(id uint32) (model.User, bool) {
	if !exists(id, len(s.users)) {
		return model.User{}, false
	}
	return s.users[id], true
}
