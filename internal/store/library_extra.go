package store

import (
	"encoding/binary"
	"maps"
	"slices"

	"pagezero/internal/model"
)

type bookTextRecord struct {
	user uint32
	model.UserBookText
}

type libraryNote struct {
	user, id uint32
	text     string
}

type shelfRecord struct {
	user uint32
	model.UserShelf
}

func (s *Store) PutUserBookText(userID uint32, text model.UserBookText) error {
	return s.put(opUserBookText, &bookTextRecord{userID, text})
}

func (s *Store) PutReadThroughReason(userID, readThroughID uint32, reason string) error {
	return s.put(opReadThroughReason, &libraryNote{userID, readThroughID, reason})
}

func (s *Store) PutProgressNote(userID, progressLogID uint32, note string) error {
	return s.put(opProgressNote, &libraryNote{userID, progressLogID, note})
}

func (s *Store) PutUserShelf(userID uint32, shelf model.UserShelf) error {
	return s.put(opUserShelf, &shelfRecord{userID, shelf})
}

func (s *Store) DeleteUserShelf(userID uint32, slot uint8) error {
	return s.put(opDeleteUserShelf, &shelfRecord{userID, model.UserShelf{Slot: slot}})
}

func (s *Store) PutImportJob(userID uint32, job model.ImportJob) (model.ImportJob, error) {
	if job.UserID != 0 && job.UserID != userID {
		return model.ImportJob{}, ErrForbidden
	}
	job.UserID = userID
	if err := s.put(opImportJob, &job); err != nil {
		return model.ImportJob{}, err
	}
	return job, nil
}

func (s *Store) PutImportRow(userID uint32, row model.ImportRow) error {
	if row.UserID != 0 && row.UserID != userID {
		return ErrForbidden
	}
	row.UserID = userID
	return s.put(opImportRow, &row)
}

func saveSparse[K comparable, V any](table *map[K]V, key K, v V, keep bool) {
	if !keep {
		delete(*table, key)
		if len(*table) == 0 {
			*table = nil
		}
		return
	}
	if *table == nil {
		*table = make(map[K]V)
	}
	(*table)[key] = v
}

func hasBookText(v model.UserBookText) bool {
	return v.ReviewText != "" || v.PrivateNotes != "" || v.ContentWarningNote != ""
}

func (s *Store) putBookText(v *bookTextRecord, m mutation) error {
	if _, err := owned(s.books, v.UserBookID, v.user); err != nil {
		return err
	}
	if err := s.commit(opUserBookText, v, m); err != nil || m.mode == staging {
		return err
	}
	lib := s.libs[v.user]
	lib.mu.Lock()
	defer lib.mu.Unlock()
	saveSparse(&lib.bookText, v.UserBookID, v.UserBookText, hasBookText(v.UserBookText))
	s.applied(m)
	return nil
}

func (s *Store) putLibraryNote(op byte, v *libraryNote, m mutation) error {
	routes := s.logs
	if op == opReadThroughReason {
		routes = s.reads
	}
	if _, err := owned(routes, v.id, v.user); err != nil {
		return err
	}
	if err := s.commit(op, v, m); err != nil || m.mode == staging {
		return err
	}
	lib := s.libs[v.user]
	lib.mu.Lock()
	defer lib.mu.Unlock()
	table := &lib.notes
	if op == opReadThroughReason {
		table = &lib.reasons
	}
	saveSparse(table, v.id, v.text, v.text != "")
	s.applied(m)
	return nil
}

func (lib *userLibrary) listShelves() []model.UserShelf {
	shelves := make([]model.UserShelf, 0, len(lib.shelves))
	for slot := range uint8(64) {
		if shelf, ok := lib.shelves[slot]; ok {
			shelves = append(shelves, shelf)
		}
	}
	return shelves
}

func (s *Store) putShelf(op byte, v *shelfRecord, m mutation) error {
	if !exists(v.user, len(s.libs)) {
		return ErrNotFound
	}
	if v.Slot >= 64 {
		return ErrInvalid
	}
	lib := s.libs[v.user]
	keep := op == opUserShelf
	if keep {
		if err := v.Validate(); err != nil {
			return invalid(err)
		}
		name := normalizeName(v.Name)
		for slot, shelf := range lib.shelves {
			if slot != v.Slot && name == normalizeName(shelf.Name) {
				return ErrConflict
			}
		}
	}
	if err := s.commit(op, v, m); err != nil || m.mode == staging {
		return err
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	saveSparse(&lib.shelves, v.Slot, v.UserShelf, keep)
	if !keep {
		mask := uint64(1) << v.Slot
		for i := range lib.books[1:] {
			lib.books[i+1].Shelves &^= mask
		}
	}
	s.applied(m)
	return nil
}

func (s *Store) putImportJob(v *model.ImportJob, m mutation) error {
	if !exists(v.UserID, len(s.libs)) {
		return ErrNotFound
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if err := m.assignID(&v.ID, len(s.jobs)); err != nil {
		return err
	}
	updating := exists(v.ID, len(s.jobs))
	var index uint32
	if updating {
		var err error
		index, err = owned(s.jobs, v.ID, v.UserID)
		if err != nil {
			return err
		}
	}
	if err := s.commit(opImportJob, v, m); err != nil || m.mode == staging {
		return err
	}
	lib := s.libs[v.UserID]
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if !updating {
		index = uint32(len(lib.jobs))
		s.jobs = append(s.jobs, location{v.UserID, index})
	}
	saveValue(&lib.jobs, index, *v)
	s.applied(m)
	return nil
}

func (lib *userLibrary) importRows(jobID uint32, fn func(model.ImportRow) bool) {
	rows := lib.rows[jobID]
	for _, index := range slices.Sorted(maps.Keys(rows)) {
		if !fn(rows[index]) {
			break
		}
	}
}

func (s *Store) putImportRow(v *model.ImportRow, m mutation) error {
	if _, err := owned(s.jobs, v.JobID, v.UserID); err != nil {
		return err
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if v.ResolvedWorkID != 0 {
		if err := s.checkWorkEdition(v.ResolvedWorkID, v.ResolvedEditionID); err != nil {
			return err
		}
	}
	lib := s.libs[v.UserID]
	rows := lib.rows[v.JobID]
	next := *v
	if old, ok := rows[v.RowIndex]; ok {
		if v.RawJSON != "" && v.RawJSON != old.RawJSON {
			return ErrConflict
		}
		if v.RawJSON == "" {
			next.RawJSON = old.RawJSON
			next.RawTitle = firstNonempty(v.RawTitle, old.RawTitle)
			next.RawAuthor = firstNonempty(v.RawAuthor, old.RawAuthor)
			next.RawISBN = firstNonempty(v.RawISBN, old.RawISBN)
			next.RawFormat = firstNonempty(v.RawFormat, old.RawFormat)
			next.RawStatus = firstNonempty(v.RawStatus, old.RawStatus)
		}
	}
	// A small delta can expand into a row larger than a snapshot record.
	if importRowSize(next) > maxPayload {
		return ErrInvalid
	}
	if err := s.commit(opImportRow, v, m); err != nil || m.mode == staging {
		return err
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if rows == nil {
		rows = make(map[uint32]model.ImportRow)
		saveSparse(&lib.rows, v.JobID, rows, true)
	}
	rows[v.RowIndex] = next
	s.applied(m)
	return nil
}

func firstNonempty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func importRowSize(row model.ImportRow) uint64 {
	var size uint64
	var buf [binary.MaxVarintLen64]byte
	for _, n := range []uint32{row.JobID, row.RowIndex, row.UserID, uint32(row.Status), row.ResolvedWorkID, row.ResolvedEditionID} {
		if n != 0 {
			size += uint64(2 + binary.PutUvarint(buf[:], uint64(n)))
		}
	}
	for _, field := range []string{row.RawTitle, row.RawAuthor, row.RawISBN, row.RawFormat, row.RawStatus, row.RawJSON} {
		if field != "" {
			n := uint64(len(field))
			size += 1 + uint64(binary.PutUvarint(buf[:], n)) + n
		}
	}
	return size
}
