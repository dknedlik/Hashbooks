package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"

	"pagezero/internal/model"
)

const (
	walMagic  = "PZW1"
	walHeader = 20
	crcSize   = 4
	version   = 1
)

type walFile interface {
	io.ReaderAt
	io.WriterAt
	Stat() (os.FileInfo, error)
	Sync() error
	Truncate(int64) error
	Close() error
}

const (
	maxGroupBatch = 256
	maxGroupBytes = 4 << 20
)

var errNoChange = errors.New("no WAL change")

type commitReq struct {
	op     byte
	record any
	user   uint32
	done   chan error
	err    error
	staged bool
}

func (s *Store) groupCommit(op byte, record any, user uint32) error {
	req := &commitReq{op: op, record: record, user: user, done: make(chan error, 1)}
	s.groupMu.Lock()
	s.pending = append(s.pending, req)
	if s.groupActive {
		s.groupMu.Unlock()
		return <-req.done
	}
	s.groupActive = true
	var batch [maxGroupBatch]*commitReq
	for len(s.pending) != 0 {
		n := copy(batch[:], s.pending)
		s.pending = slices.Delete(s.pending, 0, n)
		s.groupMu.Unlock()
		done := s.flushGroup(batch[:n])
		for _, r := range batch[:done] {
			r.done <- r.err
		}
		s.groupMu.Lock()
		s.pending = slices.Insert(s.pending, 0, batch[done:n]...)
	}
	s.groupActive = false
	s.groupMu.Unlock()
	return <-req.done
}

func (s *Store) flushGroup(batch []*commitReq) int {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		for _, r := range batch {
			r.err = err
		}
		return len(batch)
	}

	added := make(map[byte]int) // Library IDs are global; local positions are assigned on publication.
	n, done := 0, len(batch)
	buf, lsn := s.scratch[:0], s.lsn.Load()
	guard := make(map[groupKey]bool)
	for i, r := range batch {
		if len(buf) >= maxGroupBytes {
			done = i
			break
		}
		var keys [16]groupAccess
		if !validOp(r.op) {
			r.err = ErrInvalid
			continue
		}
		id := allocationID(r)
		accesses := s.groupAccesses(r, keys[:0])
		if slices.ContainsFunc(accesses, func(a groupAccess) bool {
			write, seen := guard[a.key]
			return seen && (write || a.write)
		}) {
			done = i
			break
		}
		newID := id != nil && *id == 0
		r.err = s.mutate(r.op, r.record, mutation{mode: staging, user: r.user, added: added[r.op]})
		if r.err == errNoChange {
			r.err = nil
			continue
		}
		if r.err == nil {
			next, err := encodeFrame(buf, r.op, r.record, lsn+uint64(n))
			// Encoded frames bound the additions to catalog arenas. Near the
			// limit, publish the prefix before validating against exact sizes.
			arena := 0
			switch r.op {
			case opWork:
				arena = max(len(s.workText), len(s.workAuthors), len(s.authorText))
			case opEdition:
				arena = len(s.editionText)
			}
			if err == nil && n != 0 && (len(next) > maxGroupBytes || uint64(arena)+uint64(len(next)) > math.MaxUint32) {
				if newID {
					*id = 0
				}
				done = i
				break
			}
			buf, r.err = next, err
		}
		if r.err == nil {
			if newID {
				added[r.op]++
			}
			for _, a := range accesses {
				guard[a.key] = a.write
			}
			if newID {
				guard[groupKey{op: r.op, id: *id}] = true
			}
			r.staged = true
			n++
		}
	}
	s.keepScratch(buf)
	if n != 0 {
		err := s.flushWAL(buf)
		for _, r := range batch[:done] {
			if !r.staged {
				continue
			}
			r.err = err
			if err == nil {
				if err := s.mutate(r.op, r.record, mutation{mode: publishing, user: r.user}); err != nil {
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
	switch v := r.record.(type) {
	case *model.Work:
		return &v.ID
	case *model.Edition:
		return &v.ID
	case *model.User:
		if r.op == opUser {
			return &v.ID
		}
	case *model.UserBook:
		return &v.ID
	case *model.ReadThrough:
		return &v.ID
	case *model.ProgressLog:
		return &v.ID
	case *model.AccessToken:
		return &v.ID
	case *model.ImportJob:
		return &v.ID
	}
	return nil
}

// Track both sides of key changes, and order parent changes with child writes.
func (s *Store) groupAccesses(r *commitReq, keys []groupAccess) []groupAccess {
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
	switch v := r.record.(type) {
	case *model.Work:
		addID(opWork, v.ID, true)
		addKey(opWork, 0, v.Key)
		if exists(v.ID, len(s.works)) {
			addKey(opWork, 0, string(s.workKeyBytes(v.ID)))
		}
	case *model.WorkMeta:
		addID(opWork, v.WorkID, true)
	case *classificationRecord:
		addID(opWork, v.WorkID, true)
	case *model.Edition:
		addID(opEdition, v.ID, true)
		addID(opWork, v.WorkID, false)
		values := editionStrings(v)
		update := exists(v.ID, len(s.editions))
		for i, value := range values[:editionIDCount] {
			addKey(opEdition, uint32(i), value)
			if update {
				addKey(opEdition, uint32(i), string(s.editionBytes(v.ID, i)))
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
	case *model.Session:
		addID(opUser, v.UserID, false)
		addID(opDeleteUserSessions, v.UserID, false)
		add(groupKey{op: opSessionPut, hash: v.TokenHash}, true)
	case *sessionDelete:
		if r.op == opDeleteUserSessions {
			addID(opUser, v.user, false)
			addID(opDeleteUserSessions, v.user, true)
		} else {
			add(groupKey{op: opSessionPut, hash: v.hash}, true)
			if old, ok := s.session(v.hash); ok {
				addID(opDeleteUserSessions, old.UserID, false)
			}
		}
	case *model.AccessToken:
		addID(opUser, v.UserID, false)
		addID(opAccessToken, v.ID, true)
		add(groupKey{op: opAccessToken, hash: v.TokenHash}, true)
		if exists(v.ID, len(s.tokens)) {
			add(groupKey{op: opAccessToken, hash: s.tokens[v.ID].TokenHash}, true)
		}
	case *tokenRevocation:
		addID(opAccessToken, v.id, true)
	case *model.UserBook:
		addID(opBook, v.ID, true)
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
		addID(opDeleteUserShelf, v.UserID, false)
		addBookWork(v.UserID, v.WorkID)
		if exists(v.ID, len(s.books)) {
			loc := s.books[v.ID]
			addBookWork(loc.user, s.libs[loc.user].books[loc.index].WorkID)
		}
	case *model.ReadThrough:
		addID(opRead, v.ID, true)
		addID(opBook, v.UserBookID, false)
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
	case *model.ProgressLog:
		addID(opLog, v.ID, true)
		addID(opRead, v.ReadThroughID, false)
		addID(opUser, r.user, false)
	case *bookTextRecord:
		addID(opBook, v.UserBookID, false)
		addID(opUserBookText, v.UserBookID, true)
	case *libraryNote:
		parent := opLog
		if r.op == opReadThroughReason {
			parent = opRead
		}
		addID(parent, v.id, false)
		addID(r.op, v.id, true)
	case *shelfRecord:
		addID(opUser, v.user, false)
		if r.op == opDeleteUserShelf {
			addID(opDeleteUserShelf, v.user, true)
		}
		add(groupKey{op: opUserShelf, id: v.user, sub: uint32(v.Slot)}, true)
		addKey(opUserShelf, v.user, normalizeName(v.Name))
		if exists(v.user, len(s.libs)) {
			addKey(opUserShelf, v.user, normalizeName(s.libs[v.user].shelves[v.Slot].Name))
		}
	case *model.ImportJob:
		addID(opUser, v.UserID, false)
		addID(opImportJob, v.ID, true)
	case *model.ImportRow:
		addID(opImportJob, v.JobID, false)
		addID(opWork, v.ResolvedWorkID, false)
		addID(opEdition, v.ResolvedEditionID, false)
		add(groupKey{op: opImportRow, id: v.JobID, sub: v.RowIndex}, true)
	}
	return keys
}

func encodeFrame(buf []byte, op byte, record any, lsn uint64) ([]byte, error) {
	if !validOp(op) {
		return buf, ErrInvalid
	}
	if lsn == ^uint64(0) {
		return buf, fmt.Errorf("%w: LSN space exhausted", ErrInvalid)
	}
	start := len(buf)
	buf, err := encode(append(buf, make([]byte, walHeader)...), record)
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
	frame, err := encodeFrame(s.scratch[:0], op, record, s.lsn.Load())
	s.keepScratch(frame)
	if err != nil {
		return err
	}
	return s.flushWAL(frame)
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
		err = s.wal.Sync()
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
	s.walEnd += int64(len(frame))
	return nil
}

func truncateSync(f walFile, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Sync()
}

func (s *Store) replayWAL() error {
	info, err := s.wal.Stat()
	if err != nil {
		return err
	}
	end := info.Size()
	reader := bufio.NewReaderSize(io.NewSectionReader(s.wal, 0, end), 64<<10)
	snapshotLSN := s.lsn.Load()
	var previous uint64
	var header [walHeader]byte
	var body []byte
	for s.walEnd < end {
		offset := s.walEnd
		bad := end-offset < walHeader
		if !bad {
			if _, err := io.ReadFull(reader, header[:]); err != nil {
				return err
			}
			size := int64(byteOrder.Uint32(header[16:]))
			bad = string(header[:4]) != walMagic || size+walHeader+crcSize > end-offset
			if !bad {
				if size > maxPayload {
					return fmt.Errorf("%w: WAL record length at byte %d", ErrCorrupt, offset)
				}
				body = resize(body, int(size)+crcSize)
				if _, err := io.ReadFull(reader, body); err != nil {
					return err
				}
				bad = !validCRC(header[:], body)
				if bad && header[4] == version {
					return fmt.Errorf("%w: WAL checksum at byte %d", ErrCorrupt, offset)
				}
			}
		}
		if bad {
			follows, err := validFrameAfter(s.wal, offset+1, end)
			if err != nil {
				return err
			}
			if follows {
				return fmt.Errorf("%w: damaged WAL frame at byte %d before an intact frame", ErrCorrupt, offset)
			}
			return truncateSync(s.wal, offset)
		}
		lsn := byteOrder.Uint64(header[8:16])
		if !validWALHeader(header[:]) || lsn <= previous ||
			(previous != 0 && lsn != previous+1) || (lsn > snapshotLSN && lsn != s.lsn.Load()+1) {
			return fmt.Errorf("%w: invalid WAL header or LSN %d at byte %d", ErrCorrupt, lsn, offset)
		}
		if lsn > snapshotLSN {
			if err := s.applyPayload(header[5], body[:len(body)-crcSize], false, nil); err != nil {
				return fmt.Errorf("%w: WAL LSN %d: %v", ErrCorrupt, lsn, err)
			}
			s.lsn.Store(lsn)
		}
		previous = lsn
		s.walEnd += int64(walHeader + len(body))
	}
	return nil
}

func validWALHeader(h []byte) bool {
	return h[4] == version && validOp(h[5]) && byteOrder.Uint16(h[6:8]) == 0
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
