package store

import (
	"math"
	"strings"

	"pagezero/internal/model"
)

// The catalog accepts 16 mood bits today. A uint32 leaves room for expansion
// while keeping the slot at 32 bytes on both 32- and 64-bit platforms.
type workSlot struct {
	keyOff, keyLen     uint32
	titleOff, titleLen uint32
	authOff            uint32
	moods              uint32
	authLen, year      uint16
	pace               model.Pace
	hasAuthors         bool
}

type textSpan struct{ off, len uint32 }

func (t textSpan) bytes(arena []byte) []byte { return arena[t.off : t.off+t.len] }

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
	if err := s.put(opWork, &w); err != nil {
		return model.Work{}, err
	}
	return w, nil
}

func (s *Store) putWork(op byte, w *model.Work, m mutation) error {
	if err := m.assignID(&w.ID, len(s.works)); err != nil {
		return err
	}
	if err := w.Validate(); err != nil {
		return invalid(err)
	}
	if id := s.workKeyHash.find(w.Key, s.workKeyBytes); id != 0 && id != w.ID {
		return ErrConflict
	}

	var old workSlot
	if exists(w.ID, len(s.works)) {
		old = s.works[w.ID]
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
	oldAuthors := s.authorIDs(old)
	authorsChanged := len(w.Authors) != len(oldAuthors)
	if !authorsChanged {
		for i, id := range oldAuthors {
			if w.Authors[i] != string(s.workAuthorBytes(id)) {
				authorsChanged = true
				break
			}
		}
	}
	if textLen > math.MaxUint32 || w.Moods > math.MaxUint32 {
		return ErrInvalid
	}
	if authorsChanged {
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
	if err := s.commit(op, w, m); err != nil || m.mode == staging {
		return err
	}

	var previous model.Work
	searchChanged := m.mode != recovery && (titleChanged || authorsChanged)
	if searchChanged {
		s.searchMu.Lock()
		previous, _ = s.getWork(w.ID)
	}
	s.catalogMu.Lock()
	slot := old
	slot.year, slot.moods, slot.pace = w.Year, uint32(w.Moods), w.Pace
	slot.hasAuthors = w.Authors != nil
	if keyChanged {
		if old.keyLen != 0 {
			s.workKeyHash.remove(string(s.workKeyBytes(w.ID)), s.workKeyBytes)
			s.workKeyCount--
		}
		s.deadWorkText += int(old.keyLen)
		slot.keyOff, slot.keyLen = uint32(len(s.workText)), uint32(len(w.Key))
		s.workText = append(s.workText, w.Key...)
	}
	if titleChanged {
		s.deadWorkText += int(old.titleLen)
		slot.titleOff, slot.titleLen = uint32(len(s.workText)), uint32(len(w.Title))
		s.workText = append(s.workText, w.Title...)
	}
	if authorsChanged {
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
	saveValue(&s.works, w.ID, slot)
	if keyChanged && w.Key != "" {
		s.workKeyCount++
		s.workKeyHash = s.workKeyHash.insert(w.ID, w.Key, s.workKeyCount, s.workKeyBytes)
	}
	s.applied(m)
	s.catalogMu.Unlock()
	if searchChanged {
		repack := s.updateSearch(previous, *w)
		s.searchMu.Unlock()
		if repack {
			s.repackSearch()
		}
	}
	return nil
}

func (w workSlot) keySpan() textSpan   { return textSpan{w.keyOff, w.keyLen} }
func (w workSlot) titleSpan() textSpan { return textSpan{w.titleOff, w.titleLen} }

func (s *Store) workKeyBytes(id uint32) []byte {
	return s.works[id].keySpan().bytes(s.workText)
}

func (s *Store) workTitleBytes(id uint32) []byte {
	return s.works[id].titleSpan().bytes(s.workText)
}

func (s *Store) workAuthorBytes(id uint32) []byte { return s.authors[id].bytes(s.authorText) }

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

func (s *Store) GetWork(id uint32) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWork(id)
}

func (s *Store) FindWorkByKey(key string) (model.Work, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.getWork(s.workKeyHash.find(key, s.workKeyBytes))
}

func (s *Store) getWork(id uint32) (model.Work, bool) {
	if !exists(id, len(s.works)) {
		return model.Work{}, false
	}
	slot := s.works[id]
	w := model.Work{ID: id, Key: string(s.workKeyBytes(id)), Title: string(s.workTitleBytes(id)),
		Year: slot.year, Moods: model.MoodMask(slot.moods), Pace: slot.pace}
	if slot.hasAuthors {
		ids := s.authorIDs(slot)
		w.Authors = make([]string, len(ids))
		for i, id := range ids {
			w.Authors[i] = string(s.workAuthorBytes(id))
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
		key, title := s.workKeyBytes(uint32(i)), s.workTitleBytes(uint32(i))
		slot.keyOff = uint32(len(text))
		text = append(text, key...)
		slot.titleOff = uint32(len(text))
		text = append(text, title...)
		off, size := slot.authOff, authorSpanSize(len(s.authorIDs(*slot)))
		slot.authOff = uint32(len(authors))
		authors = append(authors, s.workAuthors[off:off+uint32(size)]...)
	}
	s.workText, s.workAuthors = text, authors
	s.deadWorkText, s.deadWorkAuthors = 0, 0
}

func (s *Store) PutEdition(e model.Edition) (model.Edition, error) {
	if err := s.put(opEdition, &e); err != nil {
		return model.Edition{}, err
	}
	return e, nil
}

func (s *Store) putEdition(op byte, e *model.Edition, m mutation) error {
	if err := m.assignID(&e.ID, len(s.editions)); err != nil {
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
	if err := s.commit(op, e, m); err != nil || m.mode == staging {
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
	s.applied(m)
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

func (s *Store) putUser(op byte, u *model.User, m mutation) error {
	if err := m.assignID(&u.ID, len(s.users)); err != nil {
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
	if err := s.commit(op, u, m); err != nil || m.mode == staging {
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
	s.applied(m)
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
