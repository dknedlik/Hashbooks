package store

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"hashbooks/internal/model"
)

const (
	walMagic  = "PZW1"
	walHeader = 20
	crcSize   = 4
	version   = 1
)

type walReader interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
}

type walFile interface {
	walReader
	io.WriterAt
	Sync() error
	Truncate(int64) error
	Close() error
}

const (
	maxGroupBatch = 256
	maxGroupBytes = 4 << 20
)

var errNoChange = errors.New("no WAL change")

const (
	linkNone uint8 = iota
	linkBookToRead
	linkReadToLog
	linkLogToNote
	linkBookToText
	linkReadToReason
	linkReadToTranslator
)

type batchSubOp struct {
	op                   byte
	record               any
	linkParent           uint8
	requireCommittedBook bool
	staged               bool
	allocated            bool
	linkedID             bool
}

type batchCommit struct {
	inline   [inlineBatchOps]batchSubOp
	inlineN  int
	overflow []batchSubOp
}

func (bc *batchCommit) init(ops []batchSubOp) {
	if len(ops) <= len(bc.inline) {
		bc.inlineN = copy(bc.inline[:], ops)
		return
	}
	bc.overflow = slices.Clone(ops)
}

func (bc *batchCommit) ops() []batchSubOp {
	if bc.overflow != nil {
		return bc.overflow
	}
	return bc.inline[:bc.inlineN]
}

type commitReq struct {
	op        byte
	record    any
	user      uint32
	slot      *userSlot
	done      chan bool // false = commit finished (read err); true = leadership baton handoff
	err       error
	staged    bool
	allocated bool
	batch     *batchCommit
}

type stagedShelf struct {
	slot uint8
	name string
	keep bool
}

type stagedRowKey struct {
	jobID    uint32
	rowIndex uint32
}

// batchStage tracks intra-batch staged entities during live M6 staging and
// opBatch recovery pre-validation so multi-op batches validate completely
// before any WAL append or in-memory mutation.
//
// Small inline backing arrays + counts keep 1-4 op live commits stack-allocated
// (zero self-referential slices) while overflow slices support up to
// maxBatchOps (256) without dropping any validation checks.
type batchStage struct {
	recoveryCheck bool

	booksInline   [4]model.UserBook
	booksInlineN  int
	booksOverflow []model.UserBook

	readsInline   [4]model.ReadThrough
	readsInlineN  int
	readsOverflow []model.ReadThrough

	logsInline   [4]logRecord
	logsInlineN  int
	logsOverflow []logRecord

	jobsInline   [2]model.ImportJob
	jobsInlineN  int
	jobsOverflow []model.ImportJob

	shelvesInline   [4]stagedShelf
	shelvesInlineN  int
	shelvesOverflow []stagedShelf

	smartInit    bool
	smartShelves []model.SmartShelf
	nextSmart    uint32
	rows         map[stagedRowKey]model.ImportRow
}

func (st *batchStage) addBook(b model.UserBook) {
	if st.booksInlineN < len(st.booksInline) {
		st.booksInline[st.booksInlineN] = b
		st.booksInlineN++
		return
	}
	st.booksOverflow = append(st.booksOverflow, b)
}

func (st *batchStage) bookCount() int {
	return st.booksInlineN + len(st.booksOverflow)
}

func (st *batchStage) bookAt(i int) model.UserBook {
	if i < st.booksInlineN {
		return st.booksInline[i]
	}
	return st.booksOverflow[i-st.booksInlineN]
}

func (st *batchStage) findBook(id uint32) (model.UserBook, bool) {
	for i := len(st.booksOverflow) - 1; i >= 0; i-- {
		if st.booksOverflow[i].ID == id {
			return st.booksOverflow[i], true
		}
	}
	for i := st.booksInlineN - 1; i >= 0; i-- {
		if st.booksInline[i].ID == id {
			return st.booksInline[i], true
		}
	}
	return model.UserBook{}, false
}

func (st *batchStage) bookWorkConflict(workID, selfID uint32, lib *userLibrary) bool {
	// Check latest staged version of every book in the batch across inline + overflow.
	total := st.bookCount()
	for i := total - 1; i >= 0; i-- {
		b := st.bookAt(i)
		id := b.ID
		// Only inspect the most recent staged entry for this book ID.
		latest := true
		for k := i + 1; k < total; k++ {
			if st.bookAt(k).ID == id {
				latest = false
				break
			}
		}
		if !latest {
			continue
		}
		if b.WorkID == workID && id != selfID {
			return true
		}
	}
	if otherIdx := lib.byWork[workID]; otherIdx != 0 {
		otherID := lib.books[otherIdx].ID
		if otherID != selfID {
			if sb, ok := st.findBook(otherID); ok {
				return sb.WorkID == workID
			}
			return true
		}
	}
	return false
}

func (st *batchStage) addRead(r model.ReadThrough) {
	if st.readsInlineN < len(st.readsInline) {
		st.readsInline[st.readsInlineN] = r
		st.readsInlineN++
		return
	}
	st.readsOverflow = append(st.readsOverflow, r)
}

func (st *batchStage) findRead(id uint32) (model.ReadThrough, bool) {
	for i := len(st.readsOverflow) - 1; i >= 0; i-- {
		if st.readsOverflow[i].ID == id {
			return st.readsOverflow[i], true
		}
	}
	for i := st.readsInlineN - 1; i >= 0; i-- {
		if st.readsInline[i].ID == id {
			return st.readsInline[i], true
		}
	}
	return model.ReadThrough{}, false
}

func (st *batchStage) hasReadForBook(bookID uint32) bool {
	for i := range st.readsInlineN {
		if st.readsInline[i].UserBookID == bookID {
			return true
		}
	}
	for i := range st.readsOverflow {
		if st.readsOverflow[i].UserBookID == bookID {
			return true
		}
	}
	return false
}

func (st *batchStage) addLog(l logRecord) {
	if st.logsInlineN < len(st.logsInline) {
		st.logsInline[st.logsInlineN] = l
		st.logsInlineN++
		return
	}
	st.logsOverflow = append(st.logsOverflow, l)
}

func (st *batchStage) findLog(id uint32) (logRecord, bool) {
	for i := len(st.logsOverflow) - 1; i >= 0; i-- {
		if st.logsOverflow[i].ID == id {
			return st.logsOverflow[i], true
		}
	}
	for i := st.logsInlineN - 1; i >= 0; i-- {
		if st.logsInline[i].ID == id {
			return st.logsInline[i], true
		}
	}
	return logRecord{}, false
}

func (st *batchStage) addJob(j model.ImportJob) {
	if st.jobsInlineN < len(st.jobsInline) {
		st.jobsInline[st.jobsInlineN] = j
		st.jobsInlineN++
		return
	}
	st.jobsOverflow = append(st.jobsOverflow, j)
}

func (st *batchStage) findJob(id uint32) (model.ImportJob, bool) {
	for i := len(st.jobsOverflow) - 1; i >= 0; i-- {
		if st.jobsOverflow[i].ID == id {
			return st.jobsOverflow[i], true
		}
	}
	for i := st.jobsInlineN - 1; i >= 0; i-- {
		if st.jobsInline[i].ID == id {
			return st.jobsInline[i], true
		}
	}
	return model.ImportJob{}, false
}

func (st *batchStage) addShelf(slot uint8, name string, keep bool) {
	sh := stagedShelf{slot: slot, name: name, keep: keep}
	if st.shelvesInlineN < len(st.shelvesInline) {
		st.shelvesInline[st.shelvesInlineN] = sh
		st.shelvesInlineN++
		return
	}
	st.shelvesOverflow = append(st.shelvesOverflow, sh)
}

func (st *batchStage) shelfCount() int {
	return st.shelvesInlineN + len(st.shelvesOverflow)
}

func (st *batchStage) shelfAt(i int) stagedShelf {
	if i < st.shelvesInlineN {
		return st.shelvesInline[i]
	}
	return st.shelvesOverflow[i-st.shelvesInlineN]
}

func (st *batchStage) shelfNameConflict(slot uint8, normName string, lib *userLibrary) bool {
	total := st.shelfCount()
	for i := total - 1; i >= 0; i-- {
		s := st.shelfAt(i)
		latest := true
		for k := i + 1; k < total; k++ {
			if st.shelfAt(k).slot == s.slot {
				latest = false
				break
			}
		}
		if !latest {
			continue
		}
		if s.slot != slot && s.keep && normalizeName(s.name) == normName {
			return true
		}
	}
	for sSlot, shelf := range lib.shelves {
		if sSlot == slot {
			continue
		}
		overridden := false
		for i := range total {
			if st.shelfAt(i).slot == sSlot {
				overridden = true
				break
			}
		}
		if !overridden && normalizeName(shelf.Name) == normName {
			return true
		}
	}
	return false
}

func (st *batchStage) initSmart(lib *userLibrary) {
	if st.smartInit {
		return
	}
	st.smartInit = true
	st.smartShelves = slices.Clone(lib.smartShelves)
	st.nextSmart = lib.nextSmartShelf
}

func (st *batchStage) applySmartShelf(lib *userLibrary, sh model.SmartShelf) {
	st.initSmart(lib)
	if sh.ID > st.nextSmart {
		st.nextSmart = sh.ID
	}
	for i := range st.smartShelves {
		if st.smartShelves[i].ID == sh.ID {
			st.smartShelves[i] = sh
			return
		}
	}
	st.smartShelves = append(st.smartShelves, sh)
}

func (st *batchStage) deleteSmartShelf(lib *userLibrary, id uint32) {
	st.initSmart(lib)
	for i := range st.smartShelves {
		if st.smartShelves[i].ID == id {
			st.smartShelves = slices.Delete(st.smartShelves, i, i+1)
			return
		}
	}
}

func (st *batchStage) applySmartShelfSeq(lib *userLibrary, next uint32) {
	st.initSmart(lib)
	if next > st.nextSmart {
		st.nextSmart = next
	}
}

func (st *batchStage) findRow(lib *userLibrary, jobID, rowIndex uint32) (model.ImportRow, bool) {
	if st.rows != nil {
		if row, ok := st.rows[stagedRowKey{jobID, rowIndex}]; ok {
			return row, true
		}
	}
	if lib != nil {
		if row, ok := lib.rows[jobID][rowIndex]; ok {
			return row, true
		}
	}
	return model.ImportRow{}, false
}

func (st *batchStage) addRow(lib *userLibrary, row model.ImportRow) {
	if st.rows == nil {
		st.rows = make(map[stagedRowKey]model.ImportRow)
	}
	next := row
	if old, ok := st.findRow(lib, row.JobID, row.RowIndex); ok && row.RawJSON == "" {
		next.RawJSON = old.RawJSON
		next.RawTitle = firstNonempty(row.RawTitle, old.RawTitle)
		next.RawAuthor = firstNonempty(row.RawAuthor, old.RawAuthor)
		next.RawISBN = firstNonempty(row.RawISBN, old.RawISBN)
		next.RawFormat = firstNonempty(row.RawFormat, old.RawFormat)
		next.RawStatus = firstNonempty(row.RawStatus, old.RawStatus)
	}
	st.rows[stagedRowKey{row.JobID, row.RowIndex}] = next
}

func (s *Store) groupCommit(op byte, record any, user uint32, slot *userSlot) error {
	req := &commitReq{op: op, record: record, user: user, slot: slot, done: make(chan bool, 1)}
	return s.submitGroupReq(req, slot)
}

func (s *Store) groupCommitBatch(user uint32, slot *userSlot, ops []batchSubOp) error {
	bc := new(batchCommit)
	bc.init(ops)
	req := &commitReq{user: user, slot: slot, done: make(chan bool, 1), batch: bc}
	return s.submitGroupReq(req, slot)
}

func (s *Store) directCommitBatch(user uint32, slot *userSlot, ops []batchSubOp) error {
	var bc batchCommit
	bc.init(ops)
	req := commitReq{user: user, slot: slot}
	batch := [1]*commitReq{&req}
	s.walMu.Lock()
	defer s.walMu.Unlock()
	s.flushGroupLocked(batch[:], &bc)
	return req.err
}

func (s *Store) submitGroupReq(req *commitReq, slot *userSlot) error {
	pinned := slot
	defer func() {
		if pinned != nil {
			s.unpinLibrary(pinned)
		}
	}()
	s.groupMu.Lock()
	s.pending = append(s.pending, req)
	if s.groupActive {
		s.groupMu.Unlock()
		if becameLeader := <-req.done; !becameLeader {
			return req.err
		}
		// Inherited leadership via baton handoff; groupActive remains true.
		s.groupMu.Lock()
	} else {
		s.groupActive = true
	}

	var batch [maxGroupBatch]*commitReq
	ownDone := false
	for {
		if len(s.pending) == 0 {
			s.groupActive = false
			s.groupMu.Unlock()
			break
		}
		n := copy(batch[:], s.pending)
		s.pending = slices.Delete(s.pending, 0, n)
		s.groupMu.Unlock()

		done := s.flushGroup(batch[:n])
		for _, r := range batch[:done] {
			if r == req {
				ownDone = true
				if pinned != nil {
					// Release the leader's own pin immediately so subsequent drained
					// batches do not keep earlier callers' libraries pinned.
					s.unpinLibrary(pinned)
					pinned = nil
				}
			} else {
				r.done <- false
			}
		}

		s.groupMu.Lock()
		if done < n {
			s.pending = slices.Insert(s.pending, 0, batch[done:n]...)
		}
		if len(s.pending) == 0 {
			s.groupActive = false
			s.groupMu.Unlock()
			break
		}
		if ownDone {
			// Bounded leader tenure (M5): hand leadership baton to the next queued
			// writer instead of remaining trapped draining unbounded subsequent batches.
			next := s.pending[0]
			next.done <- true
			s.groupMu.Unlock()
			break
		}
	}
	return req.err
}

func (s *Store) flushGroup(batch []*commitReq) int {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	return s.flushGroupLocked(batch, nil)
}

func unlinkSubOpParent(sub *batchSubOp) {
	switch sub.linkParent {
	case linkBookToRead:
		sub.record.(*model.ReadThrough).UserBookID = 0
	case linkReadToLog:
		sub.record.(*logRecord).ReadThroughID = 0
	case linkLogToNote:
		sub.record.(*progressNoteRecord).id = 0
	case linkReadToReason:
		sub.record.(*dnfReasonRecord).id = 0
	case linkReadToTranslator:
		sub.record.(*readTranslatorRecord).id = 0
	case linkBookToText:
		sub.record.(*bookTextRecord).UserBookID = 0
	}
}

func rollbackBatchReq(r *commitReq, bc *batchCommit) {
	if bc == nil {
		return
	}
	ops := bc.ops()
	for j := range ops {
		sub := &ops[j]
		if sub.allocated {
			if id := recordAllocationID(sub.op, sub.record); id != nil {
				*id = 0
			}
			sub.allocated = false
		}
		if sub.linkedID {
			unlinkSubOpParent(sub)
			sub.linkedID = false
		}
		sub.staged = false
	}
	r.staged = false
}

func batchSubRecord(sub *batchSubOp, user uint32) any {
	rec := sub.record
	if sub.op == opLog {
		if p, ok := sub.record.(*model.ProgressLog); ok {
			rec = &logRecord{ProgressLog: *p, user: user}
		}
	}
	return rec
}

func encodeBatchFrame(buf []byte, ops []batchSubOp, user uint32, lsn uint64) ([]byte, error) {
	stagedCount := 0
	for i := range ops {
		if ops[i].staged {
			stagedCount++
		}
	}
	if stagedCount < 1 || stagedCount > maxBatchOps {
		return buf, ErrInvalid
	}
	if lsn == ^uint64(0) {
		return buf, fmt.Errorf("%w: LSN space exhausted", ErrInvalid)
	}
	// If only 1 sub-op is live after errNoChange filtering, emit a single standard frame.
	if stagedCount == 1 {
		for i := range ops {
			if ops[i].staged {
				if !validBatchSubOp(ops[i].op) {
					return buf, ErrInvalid
				}
				rec := batchSubRecord(&ops[i], user)
				if u, isLib := recordUser(ops[i].op, rec, user); !isLib || u != user {
					return buf, ErrInvalid
				}
				return encodeFrame(buf, ops[i].op, rec, lsn)
			}
		}
	}
	start := len(buf)
	buf = append(buf, make([]byte, walHeader)...)
	buf = binary.AppendUvarint(buf, uint64(stagedCount))
	var subBuf []byte
	for i := range ops {
		if !ops[i].staged {
			continue
		}
		if !validBatchSubOp(ops[i].op) {
			return buf[:start], ErrInvalid
		}
		rec := batchSubRecord(&ops[i], user)
		if u, isLib := recordUser(ops[i].op, rec, user); !isLib || u != user {
			return buf[:start], ErrInvalid
		}
		var err error
		subBuf, err = encode(subBuf[:0], rec)
		if err != nil {
			return buf[:start], err
		}
		if len(subBuf) > maxPayload {
			return buf[:start], fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
		}
		buf = append(buf, ops[i].op)
		buf = binary.AppendUvarint(buf, uint64(len(subBuf)))
		buf = append(buf, subBuf...)
		if len(buf)-start-walHeader > maxPayload {
			return buf[:start], fmt.Errorf("%w: batch exceeds %d bytes", ErrInvalid, maxPayload)
		}
	}
	frame := buf[start:]
	size := len(frame) - walHeader
	if size > maxPayload {
		return buf[:start], fmt.Errorf("%w: batch exceeds %d bytes", ErrInvalid, maxPayload)
	}
	copy(frame, walMagic)
	frame[4], frame[5] = version, opBatch
	byteOrder.PutUint64(frame[8:16], lsn+1)
	byteOrder.PutUint32(frame[16:20], uint32(size))
	return byteOrder.AppendUint32(buf, crc32.ChecksumIEEE(frame)), nil
}

func (s *Store) flushGroupLocked(batch []*commitReq, directBatch *batchCommit) int {
	if err := s.writable(); err != nil {
		for _, r := range batch {
			r.err = err
		}
		return len(batch)
	}

	added := make(map[byte]int) // Library IDs are global; local positions are assigned on publication.
	n, done := 0, len(batch)
	buf, lsn := s.scratch[:0], s.lsn.Load()
	hasPrivate := false
	defer func() {
		if hasPrivate && cap(buf) > 0 {
			clear(buf[:cap(buf)])
		}
		s.keepScratch(buf)
	}()
	guard := make(map[groupKey]bool)
	type tempPin struct {
		idx  int
		slot *userSlot
	}
	var tempPinned []tempPin
	defer func() {
		for _, tp := range tempPinned {
			// Clear borrowed slot pointer BEFORE releasing the temporary pin so a
			// requeued request after a batch split can NEVER retain an unpinned slot (B2).
			batch[tp.idx].slot = nil
			s.unpinLibrary(tp.slot)
		}
	}()
	for i, r := range batch {
		if len(buf) >= maxGroupBytes {
			done = i
			break
		}
		reqBatch := r.batch
		if reqBatch == nil && i == 0 {
			reqBatch = directBatch
		}
		if reqBatch != nil {
			if r.user == 0 || s.userErased(r.user) {
				r.err = ErrNotFound
				continue
			}
			batchOps := reqBatch.ops()
			if len(batchOps) == 0 || len(batchOps) > maxBatchOps {
				r.err = ErrInvalid
				continue
			}
			if r.slot == nil && exists(r.user, len(s.libs)) {
				slot := s.libs[r.user]
				var erased bool
				slot.stateMu.Lock()
				if slot.erased {
					erased = true
				} else if slot.state == stateHot {
					slot.pins++
					slot.pinsAtomic.Store(slot.pins)
					r.slot = slot
					tempPinned = append(tempPinned, tempPin{idx: i, slot: slot})
				}
				slot.stateMu.Unlock()
				if erased {
					r.err = ErrNotFound
					continue
				}
				if r.slot == nil {
					r.err = errRetryPin
					continue
				}
			}
			invalidBatch := false
			var batchKeys [64]groupAccess
			accesses := batchKeys[:0]
			for j := range batchOps {
				sub := &batchOps[j]
				if !validBatchSubOp(sub.op) {
					r.err = ErrInvalid
					invalidBatch = true
					break
				}
				if u, isLib := recordUser(sub.op, sub.record, r.user); !isLib || u != r.user {
					r.err = ErrInvalid
					invalidBatch = true
					break
				}
				accesses = s.recordGroupAccesses(sub.op, sub.record, r.user, r.slot, accesses)
			}
			if invalidBatch {
				continue
			}
			if slices.ContainsFunc(accesses, func(a groupAccess) bool {
				write, seen := guard[a.key]
				return seen && (write || a.write)
			}) {
				done = i
				break
			}

			var (
				stagedBook    *model.UserBook
				stagedRead    *model.ReadThrough
				stagedLog     *logRecord
				stage         batchStage
				localAddedBuf [inlineBatchOps]byte
				localAdded    = localAddedBuf[:0]
				newKeysBuf    [inlineBatchOps]groupKey
				newKeys       = newKeysBuf[:0]
				stagedCount   int
			)
			localAddedCount := func(op byte) int {
				c := added[op]
				for _, aop := range localAdded {
					if aop == op {
						c++
					}
				}
				return c
			}

			for j := range batchOps {
				sub := &batchOps[j]
				m := mutation{
					mode:                 staging,
					user:                 r.user,
					added:                localAddedCount(sub.op),
					slot:                 r.slot,
					requireCommittedBook: sub.requireCommittedBook,
				}
				switch sub.linkParent {
				case linkBookToRead:
					if stagedBook != nil {
						rt := sub.record.(*model.ReadThrough)
						if rt.UserBookID == 0 {
							rt.UserBookID = stagedBook.ID
							sub.linkedID = true
						}
					}
				case linkReadToLog:
					if stagedRead != nil {
						lr := sub.record.(*logRecord)
						if lr.ReadThroughID == 0 {
							lr.ReadThroughID = stagedRead.ID
							sub.linkedID = true
						}
					}
				case linkLogToNote:
					if stagedLog != nil {
						pn := sub.record.(*progressNoteRecord)
						if pn.id == 0 {
							pn.id = stagedLog.ID
							sub.linkedID = true
						}
					}
				case linkBookToText:
					if stagedBook != nil {
						bt := sub.record.(*bookTextRecord)
						if bt.UserBookID == 0 {
							bt.UserBookID = stagedBook.ID
							sub.linkedID = true
						}
					}
				case linkReadToReason:
					if stagedRead != nil {
						dr := sub.record.(*dnfReasonRecord)
						if dr.id == 0 {
							dr.id = stagedRead.ID
							sub.linkedID = true
						}
					}
				case linkReadToTranslator:
					if stagedRead != nil {
						tr := sub.record.(*readTranslatorRecord)
						if tr.id == 0 {
							tr.id = stagedRead.ID
							sub.linkedID = true
						}
					}
				}

				id := recordAllocationID(sub.op, sub.record)
				newID := id != nil && *id == 0
				subErr := s.mutateStaged(sub.op, sub.record, m, &stage)
				if subErr == errNoChange {
					switch v := sub.record.(type) {
					case *model.UserBook:
						stagedBook = v
						stage.addBook(*v)
					case *model.ReadThrough:
						stagedRead = v
						stage.addRead(*v)
					case *logRecord:
						stagedLog = v
						stage.addLog(*v)
					}
					continue
				}
				if subErr != nil {
					if newID && *id != 0 {
						*id = 0
					}
					rollbackBatchReq(r, reqBatch)
					r.err = subErr
					break
				}
				if newID {
					sub.allocated = true
					if sub.op != opSmartShelf {
						localAdded = append(localAdded, sub.op)
						newKeys = append(newKeys, groupKey{op: sub.op, id: *id})
					}
				}
				sub.staged = true
				stagedCount++
				switch v := sub.record.(type) {
				case *model.UserBook:
					stagedBook = v
					stage.addBook(*v)
				case *model.ReadThrough:
					stagedRead = v
					stage.addRead(*v)
				case *logRecord:
					stagedLog = v
					stage.addLog(*v)
				case *model.ImportJob:
					stage.addJob(*v)
				case *shelfRecord:
					stage.addShelf(v.Slot, v.Name, sub.op == opUserShelf)
				case *smartShelfRecord:
					if r.slot != nil {
						stage.applySmartShelf(r.slot.lib, v.shelf)
					}
				case *smartShelfDelete:
					if r.slot != nil {
						stage.deleteSmartShelf(r.slot.lib, v.id)
					}
				case *smartShelfSeq:
					if r.slot != nil {
						stage.applySmartShelfSeq(r.slot.lib, v.next)
					}
				case *model.ImportRow:
					if r.slot != nil {
						stage.addRow(r.slot.lib, *v)
					}
				}
			}
			if r.err != nil {
				continue
			}
			if stagedCount == 0 {
				continue
			}

			// Encode all staged sub-ops into ONE single WAL frame with ONE LSN and ONE CRC32 (B1).
			next, encErr := encodeBatchFrame(buf, batchOps, r.user, lsn+uint64(n))
			if encErr == nil && n != 0 && len(next) > maxGroupBytes {
				rollbackBatchReq(r, reqBatch)
				done = i
				break
			}
			if encErr != nil {
				rollbackBatchReq(r, reqBatch)
				r.err = encErr
				continue
			}
			buf = next
			n++
			for _, aop := range localAdded {
				added[aop]++
			}
			for _, a := range accesses {
				guard[a.key] = guard[a.key] || a.write
			}
			for _, k := range newKeys {
				guard[k] = true
			}
			r.staged = true
			continue
		}

		var keys [24]groupAccess
		if !validOp(r.op) {
			r.err = ErrInvalid
			continue
		}
		id := allocationID(r)
		if u, isLib := recordUser(r.op, r.record, r.user); isLib {
			if r.user != 0 && u == 0 {
				r.err = ErrNotFound
				continue
			}
			r.user = u
			if r.user != 0 && s.userErased(r.user) {
				r.err = ErrNotFound
				continue
			}
			if r.user != 0 && r.slot == nil && exists(r.user, len(s.libs)) {
				slot := s.libs[r.user]
				var erased bool
				slot.stateMu.Lock()
				if slot.erased {
					erased = true
				} else if slot.state == stateHot {
					slot.pins++
					slot.pinsAtomic.Store(slot.pins)
					r.slot = slot
					tempPinned = append(tempPinned, tempPin{idx: i, slot: slot})
				}
				slot.stateMu.Unlock()
				if erased {
					r.err = ErrNotFound
					continue
				}
				if r.slot == nil {
					r.err = errRetryPin
					continue
				}
			}
		}
		accesses := s.groupAccesses(r, keys[:0])
		if slices.ContainsFunc(accesses, func(a groupAccess) bool {
			write, seen := guard[a.key]
			return seen && (write || a.write)
		}) {
			done = i
			break
		}
		newID := id != nil && *id == 0
		bucket := allocationBucket(r.op)
		r.err = s.mutate(r.op, r.record, mutation{mode: staging, user: r.user, added: added[bucket], slot: r.slot})
		if r.err == errNoChange {
			r.err = nil
			continue
		}
		if r.err == nil {
			rec := r.record
			switch v := r.record.(type) {
			case *model.ProgressLog:
				if r.op == opLog {
					rec = &logRecord{ProgressLog: *v, user: r.user}
				}
			case *shareLinkPut:
				rec = &v.link
			case *shareLinkRegenerate:
				rec = &v.result
			}
			priv := s.isPrivateWALRecord(r.op, rec)
			if priv {
				hasPrivate = true
			}
			next, err := encodeFrame(buf, r.op, rec, lsn+uint64(n))
			// Encoded frames bound the additions to catalog arenas. Near the
			// limit, publish the prefix before validating against exact sizes.
			arena := 0
			searchOverflow := false
			if r.op == opWork || r.op == opPrivateWork || r.op == opEdition || r.op == opPrivateEdition {
				if r.op == opWork || r.op == opPrivateWork {
					arena = max(len(s.workText), len(s.workAuthors), len(s.authorText), len(s.mergedAliasText), len(s.mergedAliases))
				} else {
					arena = len(s.editionText)
				}
				if r.op == opWork || r.op == opEdition {
					searchLimit := s.searchArenaMax()
					s.searchMu.RLock()
					searchVocab := uint64(len(s.search.baseVocabBytes)) + s.search.deltaVocabBytes
					searchPost := uint64(len(s.search.basePostings)) + s.search.deltaPostingEst
					s.searchMu.RUnlock()
					frameLen := uint64(len(next) - len(buf))
					searchOverflow = searchVocab+2*uint64(len(buf))+2*frameLen > searchLimit || searchPost+5*uint64(len(buf))+5*frameLen > searchLimit
				}
			}
			if err == nil && n != 0 && (len(next) > maxGroupBytes || uint64(arena)+uint64(len(next)) > math.MaxUint32 || searchOverflow) {
				if priv && cap(next) > 0 && (cap(buf) == 0 || &next[:1][0] != &buf[:1][0]) {
					clear(next[:cap(next)])
				}
				if newID {
					*id = 0
				}
				done = i
				break
			}
			if err != nil && priv && cap(next) > 0 {
				clear(next[len(buf):cap(next)])
			}
			buf, r.err = next, err
		}
		if r.err == nil {
			if newID {
				r.allocated = true
				if r.op != opSmartShelf {
					added[bucket]++
				}
			}
			for _, a := range accesses {
				guard[a.key] = guard[a.key] || a.write
			}
			if newID && r.op != opSmartShelf {
				guard[groupKey{op: bucket, id: *id}] = true
			}
			r.staged = true
			n++
		} else if newID && *id != 0 {
			*id = 0
		}
	}
	if n != 0 {
		err := s.flushWAL(buf)
		for i, r := range batch[:done] {
			if !r.staged {
				continue
			}
			reqBatch := r.batch
			if reqBatch == nil && i == 0 {
				reqBatch = directBatch
			}
			r.err = err
			if err != nil {
				// L1: roll back speculative IDs & parent links on flushWAL I/O failure.
				if reqBatch != nil {
					rollbackBatchReq(r, reqBatch)
				} else if r.allocated {
					if id := allocationID(r); id != nil {
						*id = 0
					}
					r.allocated = false
				}
				continue
			}
			if reqBatch != nil {
				// H1: hold slot.mu.Lock() ONCE across ALL sub-ops in the batch so
				// concurrent ViewLibrary readers never observe an intermediate state.
				slot := r.slot
				slot.mu.Lock()
				var totalActiveDelta int32
				publishedSubs := 0
				batchOps := reqBatch.ops()
				for j := range batchOps {
					sub := &batchOps[j]
					if !sub.staged {
						continue
					}
					if err := s.mutate(sub.op, sub.record, mutation{
						mode:        publishing,
						user:        r.user,
						slot:        slot,
						batchLocked: true,
						activeDelta: &totalActiveDelta,
					}); err != nil {
						slot.mu.Unlock()
						panic(fmt.Sprintf("validated WAL record failed to apply: %v", err))
					}
					publishedSubs++
					if publishedSubs == 1 && s.fault != nil {
						_ = s.fault("batch.publish_mid")
					}
				}
				s.appliedUser(slot, mutation{mode: publishing, user: r.user, slot: slot}, totalActiveDelta)
				slot.mu.Unlock()
			} else {
				if err := s.mutate(r.op, r.record, mutation{mode: publishing, user: r.user, slot: r.slot}); err != nil {
					panic(fmt.Sprintf("validated WAL record failed to apply: %v", err))
				}
			}
		}
	}
	return done
}

type groupKey struct {
	op            byte
	id, sub       uint32
	text, subject string
	hash          [32]byte
}

type groupAccess struct {
	key   groupKey
	write bool
}

// Only create-capable records allocate IDs. Conflict keys also include
// non-allocating updates, secondary indexes, and parent reads.
func allocationID(r *commitReq) *uint32 {
	return recordAllocationID(r.op, r.record)
}

func recordAllocationID(op byte, record any) *uint32 {
	switch v := record.(type) {
	case *model.Work:
		return &v.ID
	case *model.Edition:
		return &v.ID
	case *model.User:
		if op == opUser {
			return &v.ID
		}
	case *model.UserBook:
		return &v.ID
	case *model.ReadThrough:
		return &v.ID
	case *logRecord:
		return &v.ID
	case *model.ProgressLog:
		return &v.ID
	case *model.AccessToken:
		return &v.ID
	case *shareLinkPut:
		return &v.link.ID
	case *model.ShareLink:
		return &v.ID
	case *model.CatalogSubmission:
		return &v.ID
	case *model.ImportJob:
		return &v.ID
	case *smartShelfRecord:
		return &v.shelf.ID
	}
	return nil
}

// Track both sides of key changes, and order parent changes with child writes.
func (s *Store) groupAccesses(r *commitReq, keys []groupAccess) []groupAccess {
	return s.recordGroupAccesses(r.op, r.record, r.user, r.slot, keys)
}

func (s *Store) recordGroupAccesses(op byte, record any, user uint32, slot *userSlot, keys []groupAccess) []groupAccess {
	add := func(key groupKey, write bool) {
		keys = append(keys, groupAccess{key, write})
	}
	addID := func(op byte, id uint32, write bool) {
		if id != 0 {
			add(groupKey{op: op, id: id}, write)
		}
	}
	addKey := func(op byte, id uint32, key string) {
		if key != "" {
			add(groupKey{op: op, id: id, text: key}, true)
		}
	}
	addBookWork := func(user, work uint32) {
		add(groupKey{op: opBook, id: user, sub: work}, true)
	}
	switch v := record.(type) {
	case *model.Work:
		addID(opWork, v.ID, true)
		owner := v.OwnerUserID
		if owner == 0 && exists(v.ID, len(s.works)) {
			owner = s.workOwners[v.ID]
		}
		if owner != 0 {
			addID(opUser, owner, false)
		} else {
			addKey(opWork, 0, model.CanonicalWorkKey(v.Key))
			for _, alias := range v.MergedOLKeys {
				addKey(opWork, 0, model.CanonicalWorkKey(alias))
			}
			if exists(v.ID, len(s.works)) {
				addKey(opWork, 0, model.CanonicalWorkKey(string(s.workKeyBytes(v.ID))))
				for aid := s.workAliasHead[v.ID]; aid != 0; aid = s.mergedAliasNext[aid] {
					addKey(opWork, 0, model.CanonicalWorkKey(string(s.mergedAliasKeyBytes(aid))))
				}
			}
		}
	case *model.WorkMeta:
		addID(opWork, v.WorkID, true)
		if owner := s.workOwners[v.WorkID]; owner != 0 {
			addID(opUser, owner, false)
		}
	case *classificationRecord:
		addID(opWork, v.WorkID, true)
		if owner := s.workOwners[v.WorkID]; owner != 0 {
			addID(opUser, owner, false)
		}
	case *model.Edition:
		addID(opEdition, v.ID, true)
		addID(opWork, v.WorkID, false)
		update := exists(v.ID, len(s.editions))
		owner := v.OwnerUserID
		if owner == 0 && update {
			owner = s.editionOwners[v.ID]
		}
		if owner != 0 {
			addID(opUser, owner, false)
		}
		if wOwner := s.workOwners[v.WorkID]; wOwner != 0 && wOwner != owner {
			addID(opUser, wOwner, false)
		}
		if v.Flags&model.EditionFlagReference != 0 && v.WorkID != 0 {
			add(groupKey{op: opEdition, id: v.WorkID, sub: 1}, true)
		}
		if owner == 0 {
			values := editionStrings(v)
			for i, value := range values[:editionIDCount] {
				addKey(opEdition, uint32(i), value)
				if update {
					addKey(opEdition, uint32(i), string(s.editionBytes(v.ID, i)))
				}
			}
			// Canonical ISBN-13 conflict key serializes concurrent ISBN-10 vs ISBN-13
			// claims across different works. Because valid 978/979 ISBN-13 values have
			// upper 32 bits in 2277..2281, sub never collides with 0 (ID/string keys)
			// or 1 (EditionFlagReference).
			addCanonISBN := func(raw string) {
				if raw == "" {
					return
				}
				if canon13, ok := model.CanonicalISBN13Uint64(raw); ok {
					add(groupKey{op: opEdition, id: uint32(canon13), sub: uint32(canon13 >> 32)}, true)
				}
			}
			addCanonISBN(v.ISBN13)
			addCanonISBN(v.ISBN10)
			if update {
				addCanonISBN(string(s.editionBytes(v.ID, edISBN13)))
				addCanonISBN(string(s.editionBytes(v.ID, edISBN10)))
			}
		}
	case *model.User:
		addID(opUser, v.ID, true)
		addKey(opUser, 0, v.Key)
		addKey(opUser, 1, normalizeName(v.Handle))
		addKey(opUser, 2, normalizeName(v.Email))
		if exists(v.ID, len(s.users)) {
			old := s.users[v.ID]
			addKey(opUser, 0, old.Key)
			addKey(opUser, 1, normalizeName(old.Handle))
			addKey(opUser, 2, normalizeName(old.Email))
		}
	case *model.AuthIdentity:
		addID(opUser, v.UserID, false)
		add(groupKey{op: opAuthIdentity, text: v.Provider, subject: v.SubjectID}, true)
	case *authIdentityDelete:
		add(groupKey{op: opAuthIdentity, text: v.provider, subject: v.subject}, true)
		if old, ok := s.identities[identityKey{v.provider, v.subject}]; ok {
			addID(opUser, old.UserID, false)
		}
	case *model.Session:
		addID(opUser, v.UserID, false)
		addID(opDeleteUserSessions, v.UserID, false)
		add(groupKey{op: opSessionPut, hash: v.TokenHash}, true)
	case *sessionDelete:
		if op == opDeleteUserSessions {
			addID(opUser, v.user, false)
			addID(opDeleteUserSessions, v.user, true)
		} else {
			add(groupKey{op: opSessionPut, hash: v.hash}, true)
			if old, _, ok := s.session(v.hash); ok {
				addID(opUser, old.UserID, false)
				addID(opDeleteUserSessions, old.UserID, false)
			}
		}
	case *model.AccessToken:
		addID(opUser, v.UserID, false)
		addID(opAccessToken, v.ID, true)
		if v.TokenHash != [32]byte{} {
			add(groupKey{op: opAccessToken, hash: v.TokenHash}, true)
		}
		if exists(v.ID, len(s.tokens)) && s.tokens[v.ID] != nil && s.tokens[v.ID].TokenHash != [32]byte{} {
			add(groupKey{op: opAccessToken, hash: s.tokens[v.ID].TokenHash}, true)
		}
	case *tokenRevocation:
		addID(opUser, v.user, false)
		addID(opAccessToken, v.id, true)
	case *tokenScrub:
		addID(opUser, v.user, false)
		addID(opAccessToken, v.id, true)
		if exists(v.id, len(s.tokens)) && s.tokens[v.id] != nil && s.tokens[v.id].TokenHash != [32]byte{} {
			add(groupKey{op: opAccessToken, hash: s.tokens[v.id].TokenHash}, true)
		}
	case *shareLinkPut:
		link := &v.link
		addID(opUser, link.UserID, false)
		addID(opDeleteShareLink, link.UserID, false)
		add(groupKey{op: opShareLink, id: 0, sub: 1}, true) // global cap + shareLinkSeq sentinel
		add(groupKey{op: opShareLink, id: link.UserID, sub: 2}, true)
		addID(opShareLink, link.ID, true)
		if link.TokenHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: link.TokenHash}, true)
		}
		if oldHash, ok := s.shareLinksByID[link.ID]; ok && oldHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: oldHash}, true)
		}
	case *model.ShareLink:
		addID(opUser, v.UserID, false)
		addID(opDeleteShareLink, v.UserID, false)
		add(groupKey{op: opShareLink, id: 0, sub: 1}, true)
		add(groupKey{op: opShareLink, id: v.UserID, sub: 2}, true)
		addID(opShareLink, v.ID, true)
		if v.TokenHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: v.TokenHash}, true)
		}
		if oldHash, ok := s.shareLinksByID[v.ID]; ok && oldHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: oldHash}, true)
		}
	case *shareLinkRegenerate:
		addID(opUser, v.user, false)
		addID(opDeleteShareLink, v.user, false)
		add(groupKey{op: opShareLink, id: 0, sub: 1}, true)
		add(groupKey{op: opShareLink, id: v.user, sub: 2}, true)
		addID(opShareLink, v.id, true)
		if v.newHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: v.newHash}, true)
		}
		if oldHash, ok := s.shareLinksByID[v.id]; ok && oldHash != [32]byte{} {
			add(groupKey{op: opShareLink, hash: oldHash}, true)
		}
	case *shareLinkDelete:
		addID(opUser, v.user, false)
		add(groupKey{op: opShareLink, id: 0, sub: 1}, true)
		add(groupKey{op: opShareLink, id: v.user, sub: 2}, true)
		if v.id == 0 {
			addID(opDeleteShareLink, v.user, true)
		} else {
			addID(opShareLink, v.id, true)
			if oldHash, ok := s.shareLinksByID[v.id]; ok && oldHash != [32]byte{} {
				add(groupKey{op: opShareLink, hash: oldHash}, true)
			}
		}
	case *model.CatalogSubmission:
		addID(opUser, v.UserID, false)
		add(groupKey{op: opCatalogSubmission, id: v.UserID, sub: 1}, true)
		addID(opCatalogSubmission, v.ID, true)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
		if len(s.submissions)+maxGroupBatch >= s.maxTotalSubmissions() {
			add(groupKey{op: opCatalogSubmission, id: 0, sub: 2}, true)
		}
	case *catalogSubmissionStatusUpdate:
		addID(opCatalogSubmission, v.id, true)
		if sub, ok := s.submissions[v.id]; ok {
			addID(opUser, sub.UserID, false)
			add(groupKey{op: opCatalogSubmission, id: sub.UserID, sub: 1}, true)
		}
		if v.expectedUser != 0 {
			addID(opUser, v.expectedUser, false)
			add(groupKey{op: opCatalogSubmission, id: v.expectedUser, sub: 1}, true)
		}
	case *userErase:
		addID(opUser, v.user, true)
		addID(opDeleteUserSessions, v.user, true)
		addID(opDeleteShareLink, v.user, true)
		add(groupKey{op: opShareLink, id: 0, sub: 1}, true)
		add(groupKey{op: opShareLink, id: v.user, sub: 2}, true)
		add(groupKey{op: opCatalogSubmission, id: v.user, sub: 1}, true)
		if len(s.submissions)+maxGroupBatch >= s.maxTotalSubmissions() {
			add(groupKey{op: opCatalogSubmission, id: 0, sub: 2}, true)
		}
		if exists(v.user, len(s.users)) {
			old := s.users[v.user]
			addKey(opUser, 0, old.Key)
			addKey(opUser, 1, normalizeName(old.Handle))
			addKey(opUser, 2, normalizeName(old.Email))
		}
		for _, k := range s.identitiesByUser[v.user] {
			add(groupKey{op: opAuthIdentity, text: k.provider, subject: k.subject}, true)
		}
		for _, tid := range s.tokensByUser[v.user] {
			addID(opAccessToken, tid, true)
			if exists(tid, len(s.tokens)) && s.tokens[tid] != nil && s.tokens[tid].TokenHash != [32]byte{} {
				add(groupKey{op: opAccessToken, hash: s.tokens[tid].TokenHash}, true)
			}
		}
		for _, sid := range s.shareLinksByUser[v.user] {
			addID(opShareLink, sid, true)
			if hash, ok := s.shareLinksByID[sid]; ok && hash != [32]byte{} {
				add(groupKey{op: opShareLink, hash: hash}, true)
			}
		}
		for _, subID := range s.submissionsByUser[v.user] {
			addID(opCatalogSubmission, subID, true)
		}
		for _, wid := range s.userOwnedWorks[v.user] {
			addID(opWork, wid, true)
		}
		for _, eid := range s.userOwnedEditions[v.user] {
			addID(opEdition, eid, true)
		}
	case *model.UserBook:
		addID(opBook, v.ID, true)
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
		addID(opDeleteUserShelf, v.UserID, false)
		addBookWork(v.UserID, v.WorkID)
		if v.ID != 0 && v.ID <= s.maxBookID && slot != nil {
			if idx, found := slot.lib.bookIndex(v.ID); found {
				addBookWork(v.UserID, slot.lib.books[idx].WorkID)
			}
		}
	case *model.ReadThrough:
		addID(opRead, v.ID, true)
		addID(opBook, v.UserBookID, false)
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
	case *logRecord:
		addID(opLog, v.ID, true)
		addID(opRead, v.ReadThroughID, false)
		addID(opUser, v.user, false)
	case *model.ProgressLog:
		addID(opLog, v.ID, true)
		addID(opRead, v.ReadThroughID, false)
		addID(opUser, user, false)
	case *bookTextRecord:
		addID(opUser, v.user, false)
		addID(opBook, v.UserBookID, false)
		addID(opUserBookText, v.UserBookID, true)
	case *dnfReasonRecord:
		addID(opUser, v.user, false)
		addID(opRead, v.id, false)
		addID(opReadThroughReason, v.id, true)
	case *readTranslatorRecord:
		addID(opUser, v.user, false)
		addID(opRead, v.id, false)
		addID(opReadThroughTranslator, v.id, true)
	case *progressNoteRecord:
		addID(opUser, v.user, false)
		addID(opLog, v.id, false)
		addID(opProgressNote, v.id, true)
	case *shelfRecord:
		addID(opUser, v.user, false)
		if op == opDeleteUserShelf {
			addID(opDeleteUserShelf, v.user, true)
		}
		add(groupKey{op: opUserShelf, id: v.user, sub: uint32(v.Slot)}, true)
		addKey(opUserShelf, v.user, normalizeName(v.Name))
		if slot != nil {
			addKey(opUserShelf, v.user, normalizeName(slot.lib.shelves[v.Slot].Name))
		}
	case *smartShelfRecord:
		addID(opUser, v.user, false)
		addID(opSmartShelf, v.user, true)
	case *smartShelfDelete:
		addID(opUser, v.user, false)
		addID(opSmartShelf, v.user, true)
	case *smartShelfSeq:
		addID(opUser, v.user, false)
		addID(opSmartShelf, v.user, true)
	case *model.ImportJob:
		addID(opUser, v.UserID, false)
		addID(opImportJob, v.ID, true)
	case *model.ImportRow:
		addID(opUser, v.UserID, false)
		addID(opImportJob, v.JobID, false)
		addID(opWork, v.ResolvedWorkID, false)
		addID(opEdition, v.ResolvedEditionID, false)
		add(groupKey{op: opImportRow, id: v.JobID, sub: v.RowIndex}, true)
	}
	return keys
}

func allocationBucket(op byte) byte {
	switch op {
	case opPrivateWork:
		return opWork
	case opPrivateEdition:
		return opEdition
	default:
		return op
	}
}

func (s *Store) isPrivateWALRecord(op byte, record any) bool {
	switch op {
	case opPrivateWork, opPrivateEdition, opCatalogSubmission, opCatalogSubmissionStatus, opEraseUser:
		return true
	case opWorkMeta:
		if v, ok := record.(*model.WorkMeta); ok && s.workOwners[v.WorkID] != 0 {
			return true
		}
	case opClassification:
		if v, ok := record.(*classificationRecord); ok && s.workOwners[v.WorkID] != 0 {
			return true
		}
	}
	return false
}

func encodeFrame(buf []byte, op byte, record any, lsn uint64) ([]byte, error) {
	if !validOp(op) {
		return buf, ErrInvalid
	}
	if lsn == ^uint64(0) {
		return buf, fmt.Errorf("%w: LSN space exhausted", ErrInvalid)
	}
	start := len(buf)
	buf, err := encodeOp(append(buf, make([]byte, walHeader)...), op, record)
	if err != nil {
		return buf[:start], err
	}
	frame := buf[start:]
	size := len(frame) - walHeader
	if size > maxPayload {
		return buf[:start], fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
	}
	copy(frame, walMagic)
	frame[4], frame[5] = version, op
	byteOrder.PutUint64(frame[8:16], lsn+1)
	byteOrder.PutUint32(frame[16:20], uint32(size))
	return byteOrder.AppendUint32(buf, crc32.ChecksumIEEE(frame)), nil
}

func (s *Store) keepScratch(buf []byte) {
	s.scratch = nil
	if cap(buf) <= 1<<20 {
		s.scratch = buf[:0]
	}
}

func (s *Store) appendFrame(op byte, record any) error {
	priv := s.isPrivateWALRecord(op, record)
	frame, err := encodeFrame(s.scratch[:0], op, record, s.lsn.Load())
	if err != nil {
		if priv && cap(frame) > 0 {
			clear(frame[:cap(frame)])
		}
		s.keepScratch(frame)
		return err
	}
	flushErr := s.flushWAL(frame)
	if priv && cap(frame) > 0 {
		clear(frame[:cap(frame)])
	}
	s.keepScratch(frame)
	return flushErr
}

func (s *Store) flushWAL(frame []byte) error {
	var n int
	var err error
	if s.fault != nil {
		err = s.fault("wal.write")
	}
	if err == nil {
		n, err = s.wal.WriteAt(frame, s.walEnd)
		if err == nil && n != len(frame) {
			err = io.ErrShortWrite
		}
	}
	if err == nil && s.fault != nil {
		err = s.fault("wal.sync")
	}
	if err == nil && !s.opts.DisableSync {
		start := time.Now()
		err = s.wal.Sync()
		if err == nil {
			s.walSyncsTotal.Add(1)
			s.walSyncNsTotal.Add(uint64(max(time.Since(start).Nanoseconds(), 0)))
		}
	}
	if err != nil {
		// A failed sync can leave complete, replayable frames in the page
		// cache. Restore the committed prefix before releasing the store lock.
		if n != 0 {
			if rollback := truncateSync(s.wal, s.walEnd); rollback != nil {
				err = errors.Join(err, fmt.Errorf("WAL rollback: %w", rollback))
			}
		}
		s.failed = err
		return err
	}
	s.setWALEnd(s.walEnd + int64(len(frame)))
	return nil
}

func truncateSync(f walFile, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Sync()
}

func openWAL(dir string, syncExisting bool) (*os.File, error) {
	path := filepath.Join(dir, "wal.log")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	created := err == nil
	if errors.Is(err, os.ErrExist) {
		f, err = os.OpenFile(path, os.O_RDWR, 0600)
	}
	if err != nil {
		return nil, err
	}
	if created || syncExisting {
		if err := syncDir(dir); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

type walScan struct {
	end, offset      int64
	frames, applied  int
	last             uint64
	possibleTornTail bool
}

func (s *Store) replayWAL() error {
	scan, err := scanWAL(s.wal, s.lsn.Load(), s)
	s.setWALEnd(scan.offset)
	if !scan.possibleTornTail {
		return err
	}
	follows, scanErr := validFrameAfter(s.wal, scan.offset+1, scan.end)
	if scanErr != nil {
		return scanErr
	}
	if follows {
		return fmt.Errorf("%w before an intact frame", err)
	}
	return truncateSync(s.wal, scan.offset)
}

// scanWAL reads a stable-length prefix. A nil Store checks frames without replay.
func scanWAL(f walReader, base uint64, s *Store) (scan walScan, err error) {
	return scanWALHook(f, base, s, nil)
}

func scanWALHook(f walReader, base uint64, s *Store, onRecord func(op byte, payload []byte) error) (scan walScan, err error) {
	info, err := f.Stat()
	if err != nil {
		return scan, err
	}
	scan.end = info.Size()
	reader := bufio.NewReaderSize(io.NewSectionReader(f, 0, scan.end), 64<<10)
	var header [walHeader]byte
	var body []byte
	badFrame := func(reason string, torn bool) (walScan, error) {
		scan.possibleTornTail = torn
		return scan, fmt.Errorf("%w: %s at WAL byte %d", ErrCorrupt, reason, scan.offset)
	}
	for scan.offset < scan.end {
		remaining := scan.end - scan.offset
		if remaining < walHeader {
			return badFrame("short header", true)
		}
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return scan, err
		}
		if !validWALHeader(header[:]) {
			return badFrame("invalid header", false)
		}
		size := int64(byteOrder.Uint32(header[16:]))
		if size > maxPayload {
			return badFrame("invalid record length", false)
		}
		if size+walHeader+crcSize > remaining {
			return badFrame("truncated frame", true)
		}
		body = resize(body, int(size)+crcSize)
		if _, err := io.ReadFull(reader, body); err != nil {
			return scan, err
		}
		if !validCRC(header[:], body) {
			return badFrame("checksum mismatch", false)
		}
		lsn := byteOrder.Uint64(header[8:16])
		if lsn <= scan.last ||
			(scan.last != 0 && lsn != scan.last+1) ||
			(lsn > base && lsn != max(base, scan.last)+1) {
			return badFrame("invalid LSN", false)
		}
		payload := body[:len(body)-crcSize]
		if onRecord != nil {
			if err := onRecord(header[5], payload); err != nil {
				return badFrame(fmt.Sprintf("LSN %d: %v", lsn, err), false)
			}
		} else if header[5] == opBatch && (s == nil || lsn <= base) {
			if err := validateBatchPayloadTLV(payload); err != nil {
				return badFrame(fmt.Sprintf("LSN %d: %v", lsn, err), false)
			}
		}
		if lsn > base {
			if s != nil {
				if err := s.applyPayloadLSN(header[5], payload, false, nil, lsn); err != nil {
					return badFrame(fmt.Sprintf("LSN %d: %v", lsn, err), false)
				}
				s.lsn.Store(lsn)
			}
			scan.applied++
		}
		scan.last = lsn
		scan.frames++
		scan.offset += int64(walHeader + len(body))
	}
	return scan, nil
}

func validWALHeader(h []byte) bool {
	return string(h[:4]) == walMagic && h[4] == version && validOp(h[5]) && byteOrder.Uint16(h[6:8]) == 0
}

func validCRC(header, body []byte) bool {
	payload := body[:len(body)-crcSize]
	sum := crc32.Update(crc32.ChecksumIEEE(header), crc32.IEEETable, payload)
	return sum == byteOrder.Uint32(body[len(payload):])
}

// Scan only on the recovery error path. Check candidates independently of the
// damaged length field, including magic split across scan buffers.
func validFrameAfter(f io.ReaderAt, start, end int64) (bool, error) {
	var block [64 << 10]byte
	var header [walHeader]byte
	var body []byte
	for start <= end-walHeader-crcSize {
		window := block[:min(int64(len(block)), end-start)]
		if _, err := f.ReadAt(window, start); err != nil {
			return false, err
		}
		for base := 0; base <= len(window)-len(walMagic); {
			i := bytes.Index(window[base:], []byte(walMagic))
			if i < 0 {
				break
			}
			base += i
			at := start + int64(base)
			base++
			if at > end-walHeader-crcSize {
				break
			}
			if _, err := f.ReadAt(header[:], at); err != nil {
				return false, err
			}
			size := int64(byteOrder.Uint32(header[16:]))
			if size > maxPayload || size+walHeader+crcSize > end-at {
				continue
			}
			body = resize(body, int(size)+crcSize)
			if _, err := f.ReadAt(body, at+walHeader); err != nil {
				return false, err
			}
			if validCRC(header[:], body) {
				return true, nil
			}
		}
		start += int64(len(window) - len(walMagic) + 1)
	}
	return false, nil
}

func resize(buf []byte, size int) []byte {
	if size > cap(buf) {
		return make([]byte, size)
	}
	return buf[:size]
}
