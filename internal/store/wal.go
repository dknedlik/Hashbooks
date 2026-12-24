package store

import (
	"bufio"
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"

	"os"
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

const maxGroupBatch = 256

type commitReq struct {
	op     byte
	record any
	user   uint32
	done   chan error
	err    error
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

	var added [opLog + 1]int // Library IDs are global; local positions are assigned on publication.
	n, done := 0, len(batch)
	buf, lsn := s.scratch[:0], s.lsn.Load()
	guard := make(map[groupKey]bool)
	for i, r := range batch {
		var keys [8]groupAccess
		id, accesses := s.groupAccesses(r, keys[:0])
		if slices.ContainsFunc(accesses, func(a groupAccess) bool {
			write, seen := guard[a.key]
			return seen && (write || a.write)
		}) {
			done = i
			break
		}
		newID := *id == 0
		r.err = s.mutate(r.op, r.record, mutation{mode: staging, user: r.user, added: added[r.op]})
		if r.err == nil {
			next, err := encodeFrame(buf, r.op, r.record, lsn+uint64(n))
			// A frame bounds its additions to each work arena. Near the limit,
			// publish the prefix before validating this work against exact sizes.
			if err == nil && n != 0 && r.op == opWork &&
				uint64(max(len(s.workText), len(s.workAuthors), len(s.authorText)))+uint64(len(next)) > math.MaxUint32 {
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
			guard[groupKey{op: r.op, id: *id}] = true
			n++
		}
	}
	s.keepScratch(buf)
	if n != 0 {
		err := s.flushWAL(buf)
		for _, r := range batch[:done] {
			if r.err != nil {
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
	op       byte
	id, work uint32
	text     string
}

type groupAccess struct {
	key   groupKey
	write bool
}

// Track both sides of key changes, and order parent changes with child writes.
func (s *Store) groupAccesses(r *commitReq, keys []groupAccess) (*uint32, []groupAccess) {
	addID := func(op byte, id uint32, write bool) {
		if id != 0 {
			keys = append(keys, groupAccess{groupKey{op: op, id: id}, write})
		}
	}
	addKey := func(op byte, id uint32, key string) {
		if key != "" {
			keys = append(keys, groupAccess{groupKey{op: op, id: id, text: key}, true})
		}
	}
	var id *uint32
	switch v := r.record.(type) {
	case *model.Work:
		id = &v.ID
		addKey(opWork, 0, v.Key)
		if exists(v.ID, len(s.works)) {
			addKey(opWork, 0, string(s.workKeyBytes(v.ID)))
		}
	case *model.Edition:
		id = &v.ID
		addID(opWork, v.WorkID, false)
		addKey(opEdition, 0, v.ISBN13)
		if exists(v.ID, len(s.editions)) {
			addKey(opEdition, 0, s.editions[v.ID].ISBN13)
		}
	case *model.User:
		id = &v.ID
		addKey(opUser, 0, v.Key)
		addKey(opUser, 1, normalizeHandle(v.Handle))
		if exists(v.ID, len(s.users)) {
			addKey(opUser, 0, s.users[v.ID].Key)
			addKey(opUser, 1, normalizeHandle(s.users[v.ID].Handle))
		}
	case *model.UserBook:
		id = &v.ID
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
		keys = append(keys, groupAccess{groupKey{op: opBook, id: v.UserID, work: v.WorkID}, true})
		if exists(v.ID, len(s.books)) {
			loc := s.books[v.ID]
			keys = append(keys, groupAccess{groupKey{op: opBook, id: loc.user, work: s.libs[loc.user].books[loc.index].WorkID}, true})
		}
	case *model.ReadThrough:
		id = &v.ID
		addID(opBook, v.UserBookID, false)
		addID(opUser, v.UserID, false)
		addID(opWork, v.WorkID, false)
		addID(opEdition, v.EditionID, false)
	case *model.ProgressLog:
		id = &v.ID
		addID(opRead, v.ReadThroughID, false)
		addID(opUser, r.user, false)
	}
	addID(r.op, *id, true)
	return id, keys
}

func encodeFrame(buf []byte, op byte, record any, lsn uint64) ([]byte, error) {
	if lsn == ^uint64(0) {
		return buf, fmt.Errorf("%w: LSN space exhausted", ErrInvalid)
	}
	start := len(buf)
	buf = encode(append(buf, make([]byte, walHeader)...), record)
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
	_, err := s.wal.WriteAt(frame, s.walEnd)
	if err == nil && !s.opts.DisableSync {
		err = s.wal.Sync()
	}
	if err != nil {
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
			if err := s.applyPayload(header[5], body[:len(body)-crcSize], false); err != nil {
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
	return h[4] == version && h[5] >= opWork && h[5] <= opLog && byteOrder.Uint16(h[6:8]) == 0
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
