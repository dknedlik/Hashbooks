package store

import (
	"cmp"
	"encoding/binary"
	"maps"
	"slices"
	"strings"

	"hashbooks/internal/model"
)

type bookTextRecord struct {
	user uint32
	model.UserBookText
}

type dnfReasonRecord struct {
	user, id uint32
	text     string
}

type readTranslatorRecord struct {
	user, id uint32
	text     string
}

type progressNoteRecord struct {
	user, id uint32
	note     model.ProgressNote
}

type shelfRecord struct {
	user uint32
	model.UserShelf
}

type smartShelfRecord struct {
	user  uint32
	shelf model.SmartShelf
}

type smartShelfDelete struct {
	user, id uint32
}

type smartShelfSeq struct {
	user, next uint32
}

func (s *Store) PutUserBookText(userID uint32, text model.UserBookText) error {
	return s.put(opUserBookText, &bookTextRecord{userID, text})
}

func (s *Store) PutReadThroughReason(userID, readThroughID uint32, reason string) error {
	return s.put(opReadThroughReason, &dnfReasonRecord{user: userID, id: readThroughID, text: reason})
}

func (s *Store) PutReadThroughTranslator(userID, readThroughID uint32, translator string) error {
	return s.put(opReadThroughTranslator, &readTranslatorRecord{user: userID, id: readThroughID, text: translator})
}

func (s *Store) PutProgressNote(userID, progressLogID uint32, note string) error {
	return s.PutProgressNoteRecord(userID, progressLogID, model.ProgressNote{Text: note})
}

func (s *Store) PutProgressNoteRecord(userID, progressLogID uint32, note model.ProgressNote) error {
	return s.put(opProgressNote, &progressNoteRecord{user: userID, id: progressLogID, note: note})
}

func (s *Store) PutUserShelf(userID uint32, shelf model.UserShelf) error {
	return s.put(opUserShelf, &shelfRecord{userID, shelf})
}

func (s *Store) DeleteUserShelf(userID uint32, slot uint8) error {
	return s.put(opDeleteUserShelf, &shelfRecord{userID, model.UserShelf{Slot: slot}})
}

func (s *Store) PutSmartShelf(userID uint32, shelf model.SmartShelf) (model.SmartShelf, error) {
	rec := smartShelfRecord{user: userID, shelf: shelf}
	if err := s.put(opSmartShelf, &rec); err != nil {
		return model.SmartShelf{}, err
	}
	return rec.shelf, nil
}

func (s *Store) DeleteSmartShelf(userID, smartShelfID uint32) error {
	return s.put(opDeleteSmartShelf, &smartShelfDelete{user: userID, id: smartShelfID})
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

// PutImportRows atomically commits 1..ImportBatchMaxOps import rows for userID
// in a single WAL frame (opBatch when len(rows) > 1). It rejects empty slices,
// slices larger than ImportBatchMaxOps, and batches exceeding ImportBatchMaxPayload
// cleanly without splitting or mutating state.
func (s *Store) PutImportRows(userID uint32, rows []model.ImportRow) error {
	if userID == 0 {
		return ErrNotFound
	}
	if len(rows) == 0 || len(rows) > maxBatchOps {
		return ErrInvalid
	}
	copied := make([]model.ImportRow, len(rows))
	ops := make([]batchSubOp, len(rows))
	for i, row := range rows {
		if row.UserID != 0 && row.UserID != userID {
			return ErrForbidden
		}
		row.UserID = userID
		if err := row.Validate(); err != nil {
			return invalid(err)
		}
		copied[i] = row
		ops[i] = batchSubOp{op: opImportRow, record: &copied[i]}
	}
	return s.putBatchForUser(userID, ops)
}

// EstimateImportRowWALBytes returns a conservative upper bound (in bytes) on
// the space one ImportRow sub-op occupies inside a WAL opBatch payload.
func EstimateImportRowWALBytes(row model.ImportRow) uint64 {
	body := importRowSize(row)
	if row.UserID == 0 {
		// Account for UserID populated by PutImportRows/CommitImportBatch.
		body += 2 + binary.MaxVarintLen32
	}
	var buf [binary.MaxVarintLen64]byte
	// 1-byte sub-op tag + length uvarint + encoded TLV body.
	return 1 + uint64(binary.PutUvarint(buf[:], body)) + body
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
	return v.ReviewText != "" || v.PrivateNotes != "" || v.ContentWarningNote != "" || v.Translator != ""
}

func hasProgressNote(v model.ProgressNote) bool {
	return v.Text != "" || v.Location != "" || v.Kind != model.NoteThought || v.AnchorUnit != model.UnitPages
}

func (s *Store) putBookText(v *bookTextRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	if m.mode == staging && stage != nil && !m.requireCommittedBook {
		if sb, ok := stage.findBook(v.UserBookID); ok {
			if sb.UserID != v.user {
				return ErrForbidden
			}
		} else if _, err := s.checkOwned(v.user, v.UserBookID, s.maxBookID, m, (*userLibrary).bookIndex); err != nil {
			return err
		}
	} else if _, err := s.checkOwned(v.user, v.UserBookID, s.maxBookID, m, (*userLibrary).bookIndex); err != nil {
		return err
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if err := s.commit(opUserBookText, v, m); err != nil || m.mode == staging {
		return err
	}
	slot := s.slotFor(v.user, m)
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	saveSparse(&slot.lib.bookText, v.UserBookID, v.UserBookText, hasBookText(v.UserBookText))
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putDNFReason(v *dnfReasonRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	if m.mode == staging && stage != nil {
		if sr, ok := stage.findRead(v.id); ok {
			if sr.UserID != v.user {
				return ErrForbidden
			}
		} else if _, err := s.checkOwned(v.user, v.id, s.maxReadID, m, (*userLibrary).readIndex); err != nil {
			return err
		}
	} else if _, err := s.checkOwned(v.user, v.id, s.maxReadID, m, (*userLibrary).readIndex); err != nil {
		return err
	}
	if err := s.commit(opReadThroughReason, v, m); err != nil || m.mode == staging {
		return err
	}
	slot := s.slotFor(v.user, m)
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	saveSparse(&slot.lib.reasons, v.id, v.text, v.text != "")
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putReadTranslator(v *readTranslatorRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	if len(v.text) > model.MaxTranslatorBytes {
		return ErrInvalid
	}
	if m.mode != recovery && strings.TrimSpace(v.text) == "" {
		v.text = ""
	}
	if m.mode == staging && stage != nil {
		if sr, ok := stage.findRead(v.id); ok {
			if sr.UserID != v.user {
				return ErrForbidden
			}
		} else if _, err := s.checkOwned(v.user, v.id, s.maxReadID, m, (*userLibrary).readIndex); err != nil {
			return err
		}
	} else if _, err := s.checkOwned(v.user, v.id, s.maxReadID, m, (*userLibrary).readIndex); err != nil {
		return err
	}
	if err := s.commit(opReadThroughTranslator, v, m); err != nil || m.mode == staging {
		return err
	}
	slot := s.slotFor(v.user, m)
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	saveSparse(&slot.lib.readTranslators, v.id, v.text, strings.TrimSpace(v.text) != "")
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putProgressNote(v *progressNoteRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	if err := v.note.Validate(); err != nil {
		return invalid(err)
	}
	if m.mode == staging && stage != nil {
		if sl, ok := stage.findLog(v.id); ok {
			if sl.user != v.user {
				return ErrForbidden
			}
		} else if _, err := s.checkOwned(v.user, v.id, s.maxLogID, m, (*userLibrary).logIndex); err != nil {
			return err
		}
	} else if _, err := s.checkOwned(v.user, v.id, s.maxLogID, m, (*userLibrary).logIndex); err != nil {
		return err
	}
	if err := s.commit(opProgressNote, v, m); err != nil || m.mode == staging {
		return err
	}
	slot := s.slotFor(v.user, m)
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	saveSparse(&slot.lib.notes, v.id, v.note, hasProgressNote(v.note))
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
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

func (lib *userLibrary) listSmartShelves() []model.SmartShelf {
	if len(lib.smartShelves) == 0 {
		return nil
	}
	out := slices.Clone(lib.smartShelves)
	slices.SortFunc(out, func(a, b model.SmartShelf) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func (s *Store) putSmartShelf(v *smartShelfRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	slot := s.slotFor(v.user, m)
	if slot == nil {
		return ErrNotFound
	}
	v.shelf.Name = model.NormalizeWhitespace(v.shelf.Name)
	if err := v.shelf.Validate(); err != nil {
		return invalid(err)
	}
	lib := slot.lib
	shelves := lib.smartShelves
	nextSmart := lib.nextSmartShelf
	if m.mode == staging && stage != nil && stage.smartInit {
		shelves = stage.smartShelves
		nextSmart = stage.nextSmart
	}
	name := normalizeName(v.shelf.Name)
	if m.mode == recovery || m.mode == publishing || (m.mode == staging && stage != nil && stage.recoveryCheck) {
		if v.shelf.ID == 0 {
			return ErrInvalid
		}
		if m.mode == staging && stage != nil && stage.recoveryCheck {
			found := false
			for _, sh := range shelves {
				if sh.ID == v.shelf.ID {
					found = true
					break
				}
			}
			if !found && len(shelves) >= model.MaxSmartShelves {
				return ErrConflict
			}
		}
	} else if v.shelf.ID == 0 {
		if len(shelves) >= model.MaxSmartShelves {
			return ErrConflict
		}
		if nextSmart == ^uint32(0) {
			return ErrInvalid
		}
		v.shelf.ID = nextSmart + 1
	} else {
		found := false
		for _, sh := range shelves {
			if sh.ID == v.shelf.ID {
				found = true
				break
			}
		}
		if !found {
			return ErrNotFound
		}
	}
	for _, sh := range shelves {
		if sh.ID != v.shelf.ID && normalizeName(sh.Name) == name {
			return ErrConflict
		}
	}
	if err := s.commit(opSmartShelf, v, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	if v.shelf.ID > lib.nextSmartShelf {
		lib.nextSmartShelf = v.shelf.ID
	}
	replaced := false
	for i := range lib.smartShelves {
		if lib.smartShelves[i].ID == v.shelf.ID {
			lib.smartShelves[i] = v.shelf
			replaced = true
			break
		}
	}
	if !replaced {
		lib.smartShelves = append(lib.smartShelves, v.shelf)
	}
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) deleteSmartShelf(v *smartShelfDelete, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	slot := s.slotFor(v.user, m)
	if slot == nil {
		return ErrNotFound
	}
	lib := slot.lib
	shelves := lib.smartShelves
	if m.mode == staging && stage != nil && stage.smartInit {
		shelves = stage.smartShelves
	}
	idx := -1
	for i := range shelves {
		if shelves[i].ID == v.id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrNotFound
	}
	if err := s.commit(opDeleteSmartShelf, v, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	for i := range lib.smartShelves {
		if lib.smartShelves[i].ID == v.id {
			lib.smartShelves = slices.Delete(lib.smartShelves, i, i+1)
			break
		}
	}
	if len(lib.smartShelves) == 0 {
		lib.smartShelves = nil
	}
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putSmartShelfSeq(v *smartShelfSeq, m mutation) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	slot := s.slotFor(v.user, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := s.commit(opSmartShelfSeq, v, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	if v.next > slot.lib.nextSmartShelf {
		slot.lib.nextSmartShelf = v.next
	}
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putShelf(op byte, v *shelfRecord, m mutation, stage *batchStage) error {
	if s.userErased(v.user) {
		return erasedOwnerErr(m)
	}
	slot := s.slotFor(v.user, m)
	if slot == nil {
		return ErrNotFound
	}
	if v.Slot >= 64 {
		return ErrInvalid
	}
	lib := slot.lib
	keep := op == opUserShelf
	if keep {
		if err := v.Validate(); err != nil {
			return invalid(err)
		}
		name := normalizeName(v.Name)
		if m.mode == staging && stage != nil {
			if stage.shelfNameConflict(v.Slot, name, lib) {
				return ErrConflict
			}
		} else {
			for sSlot, shelf := range lib.shelves {
				if sSlot != v.Slot && name == normalizeName(shelf.Name) {
					return ErrConflict
				}
			}
		}
	}
	if err := s.commit(op, v, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	saveSparse(&lib.shelves, v.Slot, v.UserShelf, keep)
	if !keep {
		mask := uint64(1) << v.Slot
		for i := range lib.books[1:] {
			lib.books[i+1].Shelves &^= mask
		}
		for i := range lib.smartShelves {
			if lib.smartShelves[i].ShelfSlot == int8(v.Slot) {
				lib.smartShelves[i].ShelfSlot = -1
			}
		}
	}
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putImportJob(v *model.ImportJob, m mutation, stage *batchStage) error {
	if s.userErased(v.UserID) {
		return erasedOwnerErr(m)
	}
	slot := s.slotFor(v.UserID, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if err := m.assignGlobalID(&v.ID, s.maxJobID, stage != nil && stage.recoveryCheck); err != nil {
		return err
	}
	lib := slot.lib
	var index uint32
	updating := v.ID <= s.maxJobID
	if updating {
		var found bool
		index, found = lib.jobIndex(v.ID)
		if !found {
			return ErrForbidden
		}
	} else if m.mode == staging && stage != nil {
		if sj, ok := stage.findJob(v.ID); ok {
			if sj.UserID != v.UserID {
				return ErrForbidden
			}
		} else if stage.recoveryCheck && uint64(v.ID) != uint64(s.maxJobID)+uint64(m.added)+1 {
			return ErrInvalid
		}
	}
	if err := s.commit(opImportJob, v, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	var activeDelta int32
	if !updating {
		index = uint32(len(lib.jobs))
		if v.ID > s.maxJobID {
			s.setMaxJobID(v.ID)
		}
		if isActiveImportStatus(v.Status) {
			activeDelta = 1
		}
	} else {
		wasActive := isActiveImportStatus(lib.jobs[index].Status)
		nowActive := isActiveImportStatus(v.Status)
		if !wasActive && nowActive {
			activeDelta = 1
		} else if wasActive && !nowActive {
			activeDelta = -1
		}
	}
	saveValue(&lib.jobs, index, *v)
	if m.batchLocked {
		if m.activeDelta != nil {
			*m.activeDelta += activeDelta
		}
	} else {
		s.appliedUser(slot, m, activeDelta)
	}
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

func (s *Store) putImportRow(v *model.ImportRow, m mutation, stage *batchStage) error {
	if s.userErased(v.UserID) {
		return erasedOwnerErr(m)
	}
	if m.mode == staging && stage != nil {
		if sj, ok := stage.findJob(v.JobID); ok {
			if sj.UserID != v.UserID {
				return ErrForbidden
			}
		} else if _, err := s.checkOwned(v.UserID, v.JobID, s.maxJobID, m, (*userLibrary).jobIndex); err != nil {
			return err
		}
	} else if _, err := s.checkOwned(v.UserID, v.JobID, s.maxJobID, m, (*userLibrary).jobIndex); err != nil {
		return err
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if v.ResolvedWorkID != 0 {
		if err := s.checkWorkEditionForUser(v.UserID, v.ResolvedWorkID, v.ResolvedEditionID); err != nil {
			return err
		}
	}
	slot := s.slotFor(v.UserID, m)
	lib := slot.lib
	rows := lib.rows[v.JobID]
	next := *v
	var old model.ImportRow
	var hasOld bool
	if m.mode == staging && stage != nil {
		old, hasOld = stage.findRow(lib, v.JobID, v.RowIndex)
	} else {
		old, hasOld = rows[v.RowIndex]
	}
	if hasOld {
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
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	if rows == nil {
		rows = make(map[uint32]model.ImportRow)
		saveSparse(&lib.rows, v.JobID, rows, true)
	}
	rows[v.RowIndex] = next
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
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
