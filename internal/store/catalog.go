package store

import (
	"math"
	"slices"
	"unsafe"

	"hashbooks/internal/model"
)

const (
	workFlagPaceMask   uint8 = 0b0000_0011
	workFlagFocusShift       = 2
	workFlagFocusMask  uint8 = 0b0000_1100
	workFlagHasAuthors uint8 = 1 << 4
	workFlagClassified uint8 = 1 << 5
)

type workSlot struct {
	moods                model.MoodMask
	genreThemes          model.GenreThemeMask
	keyOff, keyLen       uint32
	titleOff, titleLen   uint32
	authOff, medianPages uint32
	authLen              uint16
	popularity           uint16
	year                 int16
	flags                uint8
}

var _ [48]byte = [unsafe.Sizeof(workSlot{})]byte{}

func (w workSlot) pace() model.Pace { return model.Pace(w.flags & workFlagPaceMask) }
func (w workSlot) focus() model.Focus {
	return model.Focus((w.flags & workFlagFocusMask) >> workFlagFocusShift)
}
func (w workSlot) hasAuthors() bool { return w.flags&workFlagHasAuthors != 0 }
func (w workSlot) classified() bool { return w.flags&workFlagClassified != 0 }

func (w *workSlot) setPace(p model.Pace) {
	w.flags = w.flags&^workFlagPaceMask | uint8(p)&workFlagPaceMask
}

func (w *workSlot) setFocus(f model.Focus) {
	w.flags = w.flags&^workFlagFocusMask | (uint8(f)<<workFlagFocusShift)&workFlagFocusMask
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
	w.Authors = slices.Clone(w.Authors)
	if err := s.put(opWork, &w); err != nil {
		return model.Work{}, err
	}
	return w, nil
}

func (s *Store) putWork(op byte, w *model.Work, m mutation) error {
	if err := m.assignID(&w.ID, len(s.works)); err != nil {
		return err
	}
	var old workSlot
	if exists(w.ID, len(s.works)) {
		old = s.works[w.ID]
		if old.classified() {
			w.Moods, w.GenreThemes, w.Pace, w.Focus = old.moods, old.genreThemes, old.pace(), old.focus()
		}
	}
	if err := w.Validate(); err != nil {
		return invalid(err)
	}
	if id := s.workKeyHash.find(w.Key, s.workKeyBytes); id != 0 && id != w.ID {
		return ErrConflict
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
	if textLen > math.MaxUint32 {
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
	if m.mode != recovery && m.mode != publishing && (titleChanged || authorsChanged) {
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
	if err := s.commit(op, w, m); err != nil || m.mode == staging {
		return err
	}

	var previous searchDoc
	popularityChanged := w.SeedPopularity != old.popularity
	searchChanged := m.mode != recovery && (titleChanged || authorsChanged || popularityChanged)
	if searchChanged {
		s.searchMu.Lock()
		previous = s.previousSearchDoc(w.ID)
	}
	s.catalogMu.Lock()
	slot := old
	slot.year, slot.medianPages, slot.popularity = w.Year, w.MedianPages, w.SeedPopularity
	slot.moods, slot.genreThemes = w.Moods, w.GenreThemes
	slot.setPace(w.Pace)
	slot.setFocus(w.Focus)
	slot.setHasAuthors(w.Authors != nil)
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
	if !exists(w.ID, len(s.works)) {
		s.workEdHead = append(s.workEdHead, 0)
	}
	saveValue(&s.works, w.ID, slot)
	s.worksCount.Store(int64(len(s.works) - 1))
	if keyChanged && w.Key != "" {
		s.workKeyCount++
		s.workKeyHash = s.workKeyHash.insert(w.ID, w.Key, s.workKeyCount, s.workKeyBytes)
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
	} else if m.mode == recovery && (titleChanged || authorsChanged || popularityChanged) {
		s.markReplayDirty(w.ID)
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
		Year: slot.year, Moods: slot.moods, GenreThemes: slot.genreThemes, Pace: slot.pace(), Focus: slot.focus(),
		MedianPages: slot.medianPages, SeedPopularity: slot.popularity}
	if slot.hasAuthors() {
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
