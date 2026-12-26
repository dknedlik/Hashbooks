package store

import (
	"cmp"
	"encoding/binary"
	"os"
	"slices"

	"hashbooks/internal/model"
)

const (
	// ImportBatchMaxOps is the maximum number of sub-operations accepted in a
	// single atomic PutImportRows or CommitImportBatch WAL opBatch frame.
	ImportBatchMaxOps = maxBatchOps

	// ImportBatchMaxPayload is the maximum encoded payload size (in bytes) of a
	// single atomic WAL opBatch frame.
	ImportBatchMaxPayload = maxPayload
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
	UserID  uint32
	lib     *userLibrary
	version uint64
}

// Version returns the user's library version (last mutation LSN) captured when
// the ViewLibrary read lock was acquired.
func (v LibraryView) Version() uint64 {
	return v.version
}

// UserLibraryVersion returns the last mutation LSN recorded for userID without
// forcing cold hydration. It returns 0 if userID has no slot or no mutations.
func (s *Store) UserLibraryVersion(userID uint32) uint64 {
	s.libsMu.RLock()
	var slot *userSlot
	if exists(userID, len(s.libs)) {
		slot = s.libs[userID]
	}
	s.libsMu.RUnlock()
	if slot == nil {
		return 0
	}
	return slot.lastMutLSN.Load()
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
	return fn(LibraryView{UserID: userID, lib: slot.lib, version: slot.lastMutLSN.Load()})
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

// UserProgressCommit describes a single-fsync atomic user progress write (M6).
type UserProgressCommit struct {
	Book *model.UserBook
	Read *model.ReadThrough
	Log  model.ProgressLog
	Note string
}

// UserProgressResult returns the persisted records from CommitUserProgress.
type UserProgressResult struct {
	Book model.UserBook
	Read model.ReadThrough
	Log  model.ProgressLog
}

// CommitUserProgress atomically commits an optional book update/create, optional
// read-through update/create, required progress log, and optional progress note
// in a single WAL write & fsync (batched with concurrent writers in groupCommit).
func (s *Store) CommitUserProgress(userID uint32, in UserProgressCommit) (UserProgressResult, error) {
	var (
		book    model.UserBook
		read    model.ReadThrough
		logRec  = logRecord{ProgressLog: in.Log, user: userID}
		noteRec libraryNote
		opsBuf  [4]batchSubOp
		nOps    int
	)
	if in.Book != nil {
		if in.Book.UserID != 0 && in.Book.UserID != userID {
			return UserProgressResult{}, ErrForbidden
		}
		book = *in.Book
		book.UserID = userID
		opsBuf[nOps] = batchSubOp{op: opBook, record: &book}
		nOps++
	}
	if in.Read != nil {
		if in.Read.UserID != 0 && in.Read.UserID != userID {
			return UserProgressResult{}, ErrForbidden
		}
		read = *in.Read
		read.UserID = userID
		link := linkNone
		if in.Book != nil {
			link = linkBookToRead
		}
		opsBuf[nOps] = batchSubOp{op: opRead, record: &read, linkParent: link}
		nOps++
	}
	logLink := linkNone
	if in.Read != nil {
		logLink = linkReadToLog
	}
	opsBuf[nOps] = batchSubOp{op: opLog, record: &logRec, linkParent: logLink}
	nOps++
	if in.Note != "" {
		noteRec = libraryNote{user: userID, text: in.Note}
		opsBuf[nOps] = batchSubOp{op: opProgressNote, record: &noteRec, linkParent: linkLogToNote}
		nOps++
	}
	if err := s.putBatchForUser(userID, opsBuf[:nOps]); err != nil {
		return UserProgressResult{}, err
	}
	return UserProgressResult{Book: book, Read: read, Log: logRec.ProgressLog}, nil
}

// CommitUserBookAndText atomically commits a UserBook and its UserBookText in a
// single WAL write & fsync (M6). If text.UserBookID is 0, it links to book.ID.
func (s *Store) CommitUserBookAndText(userID uint32, book model.UserBook, text model.UserBookText) (model.UserBook, error) {
	if book.UserID != 0 && book.UserID != userID {
		return model.UserBook{}, ErrForbidden
	}
	book.UserID = userID
	textRec := bookTextRecord{user: userID, UserBookText: text}
	ops := [2]batchSubOp{
		{op: opBook, record: &book},
		{op: opUserBookText, record: &textRec, linkParent: linkBookToText},
	}
	if err := s.putBatchForUser(userID, ops[:]); err != nil {
		return model.UserBook{}, err
	}
	return book, nil
}

// CommitUserBookAndRead atomically commits a UserBook and a ReadThrough in a
// single WAL write & fsync (M6). If read.UserBookID is 0, it links to book.ID.
func (s *Store) CommitUserBookAndRead(userID uint32, book model.UserBook, read model.ReadThrough) (model.UserBook, model.ReadThrough, error) {
	if (book.UserID != 0 && book.UserID != userID) || (read.UserID != 0 && read.UserID != userID) {
		return model.UserBook{}, model.ReadThrough{}, ErrForbidden
	}
	book.UserID = userID
	read.UserID = userID
	ops := [2]batchSubOp{
		{op: opBook, record: &book},
		{op: opRead, record: &read, linkParent: linkBookToRead},
	}
	if err := s.putBatchForUser(userID, ops[:]); err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	return book, read, nil
}

// UserBookReadingCommit describes a single-WAL-frame, single-fsync atomic
// commit of a UserBook with optional ReadThrough, UserBookText, and DNFReason (M3/M6).
type UserBookReadingCommit struct {
	Book      model.UserBook
	Read      *model.ReadThrough
	Text      *model.UserBookText
	DNFReason *string
}

// CommitUserBookReading atomically commits a UserBook together with an optional
// ReadThrough, optional UserBookText, and optional DNFReason in one crash-atomic
// opBatch WAL frame, one fsync, and one slot.mu write lock hold (M3/B1/H1).
// Zero child parent IDs are linked intra-batch: book.ID -> read.UserBookID,
// book.ID -> text.UserBookID, and read.ID -> reason.ReadThroughID.
func (s *Store) CommitUserBookReading(userID uint32, in UserBookReadingCommit) (model.UserBook, model.ReadThrough, error) {
	if in.Book.UserID != 0 && in.Book.UserID != userID {
		return model.UserBook{}, model.ReadThrough{}, ErrForbidden
	}
	if in.DNFReason != nil && in.Read == nil {
		return model.UserBook{}, model.ReadThrough{}, ErrInvalid
	}
	var (
		book      = in.Book
		read      model.ReadThrough
		textRec   bookTextRecord
		reasonRec libraryNote
		opsBuf    [4]batchSubOp
		nOps      int
	)
	book.UserID = userID
	opsBuf[nOps] = batchSubOp{op: opBook, record: &book}
	nOps++
	if in.Read != nil {
		if in.Read.UserID != 0 && in.Read.UserID != userID {
			return model.UserBook{}, model.ReadThrough{}, ErrForbidden
		}
		read = *in.Read
		read.UserID = userID
		opsBuf[nOps] = batchSubOp{op: opRead, record: &read, linkParent: linkBookToRead}
		nOps++
	}
	if in.Text != nil {
		textRec = bookTextRecord{user: userID, UserBookText: *in.Text}
		opsBuf[nOps] = batchSubOp{op: opUserBookText, record: &textRec, linkParent: linkBookToText}
		nOps++
	}
	if in.DNFReason != nil {
		reasonRec = libraryNote{user: userID, text: *in.DNFReason}
		opsBuf[nOps] = batchSubOp{op: opReadThroughReason, record: &reasonRec, linkParent: linkReadToReason}
		nOps++
	}
	if err := s.putBatchForUser(userID, opsBuf[:nOps]); err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	return book, read, nil
}

// ImportBookCommit groups one book's optional library writes in an opBatch.
// If Book != nil && Book.ID == 0, Text and Reads with UserBookID == 0 link
// to the newly allocated Book.ID. If Book == nil, every Text and Read must
// carry its explicit existing UserBookID (> 0).
type ImportBookCommit struct {
	Book  *model.UserBook
	Text  *model.UserBookText
	Reads []model.ReadThrough
}

// ImportBatchCommit groups shelves, per-book library updates, and import rows
// to commit atomically in a single opBatch WAL frame.
type ImportBatchCommit struct {
	Shelves []model.UserShelf
	Books   []ImportBookCommit
	Rows    []model.ImportRow
}

// OpCount returns the total number of WAL sub-operations represented by c.
func (c ImportBatchCommit) OpCount() int {
	n := len(c.Shelves) + len(c.Rows)
	for _, g := range c.Books {
		if g.Book != nil {
			n++
		}
		if g.Text != nil {
			n++
		}
		n += len(g.Reads)
	}
	return n
}

// EstimateImportBatchWALBytes returns a conservative upper bound (in bytes) on
// the encoded WAL opBatch payload size for in, allowing callers to chunk large
// imports below ImportBatchMaxPayload before calling CommitImportBatch.
func EstimateImportBatchWALBytes(in ImportBatchCommit) uint64 {
	// Outer opBatch sub-op count varint.
	size := uint64(binary.MaxVarintLen64)
	for _, sh := range in.Shelves {
		// subOp + lenVarint + user/slot overhead + name tag/len/bytes.
		size += 1 + binary.MaxVarintLen64 + 32 + uint64(len(sh.Name)) + 1 + binary.MaxVarintLen64
	}
	for _, g := range in.Books {
		if g.Book != nil {
			// UserBook contains only scalar/bitmask fields (<= 128 bytes encoded).
			size += 1 + binary.MaxVarintLen64 + 256
		}
		if g.Text != nil {
			size += 1 + binary.MaxVarintLen64 + 32 +
				uint64(len(g.Text.ReviewText)) + 1 + binary.MaxVarintLen64 +
				uint64(len(g.Text.PrivateNotes)) + 1 + binary.MaxVarintLen64 +
				uint64(len(g.Text.ContentWarningNote)) + 1 + binary.MaxVarintLen64
		}
		if len(g.Reads) > 0 {
			// ReadThrough contains only scalar fields (<= 64 bytes encoded).
			size += uint64(len(g.Reads)) * (1 + binary.MaxVarintLen64 + 128)
		}
	}
	for _, row := range in.Rows {
		size += EstimateImportRowWALBytes(row)
	}
	return size
}

// CommitImportBatch atomically commits shelves, per-book library updates (books,
// book text, read-throughs), and import row updates in a single opBatch WAL
// frame, single fsync, and single slot.mu write lock hold. It rejects empty
// batches, batches exceeding ImportBatchMaxOps or ImportBatchMaxPayload, and
// any parent-linking mismatch without mutating store state or caller inputs.
func (s *Store) CommitImportBatch(userID uint32, in ImportBatchCommit) error {
	if userID == 0 {
		return ErrNotFound
	}
	var bookCount, textCount, readCount int
	totalOps := len(in.Shelves) + len(in.Rows)
	if totalOps > maxBatchOps {
		return ErrInvalid
	}
	for _, g := range in.Books {
		if g.Book != nil {
			bookCount++
			totalOps++
		}
		if g.Text != nil {
			textCount++
			totalOps++
		}
		readCount += len(g.Reads)
		totalOps += len(g.Reads)
		if totalOps > maxBatchOps {
			return ErrInvalid
		}
	}
	if totalOps == 0 || totalOps > maxBatchOps {
		return ErrInvalid
	}

	shelves := make([]shelfRecord, 0, len(in.Shelves))
	books := make([]model.UserBook, 0, bookCount)
	texts := make([]bookTextRecord, 0, textCount)
	reads := make([]model.ReadThrough, 0, readCount)
	rows := make([]model.ImportRow, 0, len(in.Rows))
	ops := make([]batchSubOp, 0, totalOps)

	// 1. Emit shelves first so new books in the same batch can reference them.
	for _, sh := range in.Shelves {
		if err := sh.Validate(); err != nil {
			return invalid(err)
		}
		shelves = append(shelves, shelfRecord{user: userID, UserShelf: sh})
		ops = append(ops, batchSubOp{op: opUserShelf, record: &shelves[len(shelves)-1]})
	}

	// 2. Emit per-book groups with strict H2 parent-linking enforcement.
	for _, g := range in.Books {
		if g.Book != nil {
			if g.Book.UserID != 0 && g.Book.UserID != userID {
				return ErrForbidden
			}
			book := *g.Book
			book.UserID = userID
			books = append(books, book)
			ops = append(ops, batchSubOp{op: opBook, record: &books[len(books)-1]})

			if book.ID == 0 {
				// Creating a new book: all child Text/Reads must have UserBookID == 0
				// and explicitly link to this book's allocated ID.
				if g.Text != nil {
					if g.Text.UserBookID != 0 {
						return ErrInvalid
					}
					texts = append(texts, bookTextRecord{user: userID, UserBookText: *g.Text})
					ops = append(ops, batchSubOp{op: opUserBookText, record: &texts[len(texts)-1], linkParent: linkBookToText})
				}
				for _, rd := range g.Reads {
					if rd.UserID != 0 && rd.UserID != userID {
						return ErrForbidden
					}
					if rd.UserBookID != 0 || rd.WorkID != book.WorkID {
						return ErrInvalid
					}
					rd.UserID = userID
					reads = append(reads, rd)
					ops = append(ops, batchSubOp{op: opRead, record: &reads[len(reads)-1], linkParent: linkBookToRead})
				}
			} else {
				// Updating an existing book: all child Text/Reads must carry the exact
				// matching existing Book.ID and never consult stagedBook (linkNone).
				if g.Text != nil {
					if g.Text.UserBookID != book.ID {
						return ErrInvalid
					}
					texts = append(texts, bookTextRecord{user: userID, UserBookText: *g.Text})
					ops = append(ops, batchSubOp{op: opUserBookText, record: &texts[len(texts)-1], linkParent: linkNone})
				}
				for _, rd := range g.Reads {
					if rd.UserID != 0 && rd.UserID != userID {
						return ErrForbidden
					}
					if rd.UserBookID != book.ID || rd.WorkID != book.WorkID {
						return ErrInvalid
					}
					rd.UserID = userID
					reads = append(reads, rd)
					ops = append(ops, batchSubOp{op: opRead, record: &reads[len(reads)-1], linkParent: linkNone})
				}
			}
			continue
		}

		// g.Book == nil: every Text and Read MUST carry an explicit existing
		// UserBookID > 0, use linkNone, and require the parent book to exist in
		// committed library state so a prior newly staged book can never be
		// targeted implicitly (H1/H2).
		var expectedBookID uint32
		if g.Text != nil {
			if g.Text.UserBookID == 0 {
				return ErrInvalid
			}
			expectedBookID = g.Text.UserBookID
			texts = append(texts, bookTextRecord{user: userID, UserBookText: *g.Text})
			ops = append(ops, batchSubOp{
				op:                   opUserBookText,
				record:               &texts[len(texts)-1],
				linkParent:           linkNone,
				requireCommittedBook: true,
			})
		}
		for _, rd := range g.Reads {
			if rd.UserID != 0 && rd.UserID != userID {
				return ErrForbidden
			}
			if rd.UserBookID == 0 {
				return ErrInvalid
			}
			if expectedBookID == 0 {
				expectedBookID = rd.UserBookID
			} else if rd.UserBookID != expectedBookID {
				return ErrInvalid
			}
			rd.UserID = userID
			reads = append(reads, rd)
			ops = append(ops, batchSubOp{
				op:                   opRead,
				record:               &reads[len(reads)-1],
				linkParent:           linkNone,
				requireCommittedBook: true,
			})
		}
	}

	// 3. Emit import row updates last.
	for _, row := range in.Rows {
		if row.UserID != 0 && row.UserID != userID {
			return ErrForbidden
		}
		row.UserID = userID
		if err := row.Validate(); err != nil {
			return invalid(err)
		}
		rows = append(rows, row)
		ops = append(ops, batchSubOp{op: opImportRow, record: &rows[len(rows)-1]})
	}

	return s.putBatchForUser(userID, ops)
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

func (s *Store) putBook(op byte, b *model.UserBook, m mutation, stage *batchStage) error {
	slot := s.slotFor(b.UserID, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&b.ID, s.maxBookID, stage != nil && stage.recoveryCheck); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	var oldWorkID uint32
	var existingInStage bool
	if b.ID <= s.maxBookID {
		var found bool
		i, found = lib.bookIndex(b.ID)
		if !found {
			return ErrForbidden
		}
		oldWorkID = lib.books[i].WorkID
		if m.mode == staging && stage != nil {
			if sb, ok := stage.findBook(b.ID); ok {
				oldWorkID = sb.WorkID
			}
		}
	} else if m.mode == staging && stage != nil {
		if sb, ok := stage.findBook(b.ID); ok {
			if sb.UserID != b.UserID {
				return ErrForbidden
			}
			existingInStage = true
			oldWorkID = sb.WorkID
		} else if stage.recoveryCheck && uint64(b.ID) != uint64(s.maxBookID)+uint64(m.added)+1 {
			return ErrInvalid
		}
	}
	if err := b.Validate(); err != nil {
		return invalid(err)
	}
	if err := s.checkWorkEdition(b.WorkID, b.EditionID); err != nil {
		return err
	}
	if m.mode == staging && stage != nil {
		if stage.bookWorkConflict(b.WorkID, b.ID, lib) {
			return ErrConflict
		}
	} else if other := lib.byWork[b.WorkID]; other != 0 && other != i {
		return ErrConflict
	}
	if i != 0 && oldWorkID != b.WorkID && (lib.bookReads.ends[i].first != 0 || (stage != nil && stage.hasReadForBook(b.ID))) {
		return ErrConflict
	}
	if existingInStage && oldWorkID != b.WorkID && stage.hasReadForBook(b.ID) {
		return ErrConflict
	}
	if err := s.commit(op, b, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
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
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putRead(op byte, r *model.ReadThrough, m mutation, stage *batchStage) error {
	slot := s.slotFor(r.UserID, m)
	if slot == nil {
		return ErrNotFound
	}
	if err := m.assignGlobalID(&r.ID, s.maxReadID, stage != nil && stage.recoveryCheck); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	var existingInStage bool
	var prevUserBookID, prevWorkID uint32
	if r.ID <= s.maxReadID {
		var found bool
		i, found = lib.readIndex(r.ID)
		if !found {
			return ErrForbidden
		}
		prevUserBookID, prevWorkID = lib.reads[i].UserBookID, lib.reads[i].WorkID
		if m.mode == staging && stage != nil {
			if sr, ok := stage.findRead(r.ID); ok {
				prevUserBookID, prevWorkID = sr.UserBookID, sr.WorkID
			}
		}
	} else if m.mode == staging && stage != nil {
		if sr, ok := stage.findRead(r.ID); ok {
			if sr.UserID != r.UserID {
				return ErrForbidden
			}
			existingInStage = true
			prevUserBookID, prevWorkID = sr.UserBookID, sr.WorkID
		} else if stage.recoveryCheck && uint64(r.ID) != uint64(s.maxReadID)+uint64(m.added)+1 {
			return ErrInvalid
		}
	}
	if err := r.Validate(); err != nil {
		return invalid(err)
	}
	if (i != 0 || existingInStage) && (prevUserBookID != r.UserBookID || prevWorkID != r.WorkID) {
		return ErrInvalid
	}
	var parent uint32
	var parentWorkID uint32
	if m.mode == staging && stage != nil && !m.requireCommittedBook {
		if sb, ok := stage.findBook(r.UserBookID); ok {
			if r.UserID != sb.UserID {
				return ErrForbidden
			}
			parentWorkID = sb.WorkID
		} else {
			var err error
			parent, err = s.checkOwned(r.UserID, r.UserBookID, s.maxBookID, m, (*userLibrary).bookIndex)
			if err != nil {
				return err
			}
			parentWorkID = lib.books[parent].WorkID
		}
	} else {
		var err error
		parent, err = s.checkOwned(r.UserID, r.UserBookID, s.maxBookID, m, (*userLibrary).bookIndex)
		if err != nil {
			return err
		}
		parentWorkID = lib.books[parent].WorkID
		if m.mode == staging && stage != nil {
			if sb, ok := stage.findBook(r.UserBookID); ok {
				parentWorkID = sb.WorkID
			}
		}
	}
	if parentWorkID != r.WorkID {
		return ErrInvalid
	}
	if err := s.checkWorkEdition(r.WorkID, r.EditionID); err != nil {
		return err
	}
	if err := s.commit(op, r, m); err != nil || m.mode == staging {
		return err
	}
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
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
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}

func (s *Store) putLogValue(p *model.ProgressLog, user uint32, hasUser bool, existing *logRecord, m mutation, stage *batchStage) error {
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
	if err := m.assignGlobalID(&p.ID, s.maxLogID, stage != nil && stage.recoveryCheck); err != nil {
		return err
	}
	lib := slot.lib
	var i uint32
	var existingInStage bool
	var prevReadID uint32
	if p.ID <= s.maxLogID {
		var found bool
		i, found = lib.logIndex(p.ID)
		if !found {
			return ErrForbidden
		}
		prevReadID = lib.logs[i].ReadThroughID
		if m.mode == staging && stage != nil {
			if sl, ok := stage.findLog(p.ID); ok {
				prevReadID = sl.ReadThroughID
			}
		}
	} else if m.mode == staging && stage != nil {
		if sl, ok := stage.findLog(p.ID); ok {
			if sl.user != user {
				return ErrForbidden
			}
			existingInStage = true
			prevReadID = sl.ReadThroughID
		} else if stage.recoveryCheck && uint64(p.ID) != uint64(s.maxLogID)+uint64(m.added)+1 {
			return ErrInvalid
		}
	}
	if err := p.Validate(); err != nil {
		return invalid(err)
	}
	if (i != 0 || existingInStage) && prevReadID != p.ReadThroughID {
		return ErrInvalid
	}
	var parent uint32
	if m.mode == staging && stage != nil {
		if sr, ok := stage.findRead(p.ReadThroughID); ok {
			if sr.UserID != user {
				return ErrForbidden
			}
		} else {
			var err error
			parent, err = s.checkOwned(user, p.ReadThroughID, s.maxReadID, m, (*userLibrary).readIndex)
			if err != nil {
				return err
			}
		}
	} else {
		var err error
		parent, err = s.checkOwned(user, p.ReadThroughID, s.maxReadID, m, (*userLibrary).readIndex)
		if err != nil {
			return err
		}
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
	if !m.batchLocked {
		slot.mu.Lock()
		defer slot.mu.Unlock()
	}
	if i == 0 {
		i = uint32(len(lib.logs))
		if p.ID > s.maxLogID {
			s.setMaxLogID(p.ID)
		}
		lib.readLogs.append(parent, i)
	}
	saveValue(&lib.logs, i, *p)
	if !m.batchLocked {
		s.appliedUser(slot, m, 0)
	}
	return nil
}
