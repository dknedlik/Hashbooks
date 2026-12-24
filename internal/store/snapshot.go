package store

import (
	"bufio"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"

	"pagezero/internal/model"
)

const (
	snapMagic   = "PZS1"
	snapHeader  = 16
	recHeader   = 5
	snapVersion = 2
)

func (s *Store) Compact() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "snapshot.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = s.writeSnapshot(f)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, "snapshot.bin")); err != nil {
		return err
	}
	if err := syncDir(s.dir); err != nil {
		s.failed = err
		return err
	}
	if err := truncateSync(s.wal, 0); err != nil {
		s.failed = err
		return err
	}
	s.walEnd = 0
	if s.deadWorkText > len(s.workText)/4 || s.deadWorkAuthors > len(s.workAuthors)/4 {
		s.repackWorkArenas()
	}
	if s.search.deltaDocs != 0 {
		s.rebuildSearch()
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (s *Store) recordCounts() counts {
	return counts{uint32(len(s.works) - 1), uint32(len(s.editions) - 1), uint32(len(s.users) - 1),
		uint32(len(s.books) - 1), uint32(len(s.reads) - 1), uint32(len(s.logs) - 1)}
}

type snapshotWriter struct {
	buf     *bufio.Writer
	sum     hash.Hash32
	scratch []byte
	err     error
}

func (w *snapshotWriter) record(kind byte, value any) {
	if w.err != nil {
		return
	}
	p := encode(append(w.scratch[:0], make([]byte, recHeader)...), value)
	w.scratch = p[:0]
	p[0] = kind
	byteOrder.PutUint32(p[1:recHeader], uint32(len(p)-recHeader))
	w.write(p)
}

func (w *snapshotWriter) write(p []byte) {
	if w.err != nil {
		return
	}
	_, w.err = w.buf.Write(p)
	w.sum.Write(p)
}

func (s *Store) writeSnapshot(f *os.File) error {
	w := snapshotWriter{buf: bufio.NewWriterSize(f, 64<<10), sum: crc32.NewIEEE(), scratch: s.scratch}
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	header[4] = snapVersion
	byteOrder.PutUint64(header[8:], s.lsn.Load())
	w.write(header[:])
	total := s.recordCounts()
	w.record(recCounts, &total)

	// walMu freezes writes while the snapshot streams records in dense ID order.
	for i := 1; i < len(s.works) && w.err == nil; i++ {
		work, _ := s.getWork(uint32(i))
		w.record(opWork, &work)
	}
	for i := 1; i < len(s.editions) && w.err == nil; i++ {
		w.record(opEdition, &s.editions[i])
	}
	for i := 1; i < len(s.users) && w.err == nil; i++ {
		w.record(opUser, &s.users[i])
		lib := s.libs[i]
		var sizes [12]byte
		byteOrder.PutUint32(sizes[:4], uint32(len(lib.books)-1))
		byteOrder.PutUint32(sizes[4:8], uint32(len(lib.reads)-1))
		byteOrder.PutUint32(sizes[8:], uint32(len(lib.logs)-1))
		w.write(sizes[:])
	}
	for _, loc := range s.books[1:] {
		if w.err != nil {
			break
		}
		w.record(opBook, &s.libs[loc.user].books[loc.index])
	}
	for _, loc := range s.reads[1:] {
		if w.err != nil {
			break
		}
		w.record(opRead, &s.libs[loc.user].reads[loc.index])
	}
	for _, loc := range s.logs[1:] {
		if w.err != nil {
			break
		}
		w.record(opLog, &s.libs[loc.user].logs[loc.index])
	}
	if cap(w.scratch) <= 1<<20 {
		s.scratch = w.scratch
	}
	if w.err != nil {
		return w.err
	}
	trailer := byteOrder.AppendUint32(w.scratch[:0], w.sum.Sum32())
	if _, err := w.buf.Write(trailer); err != nil {
		return err
	}
	return w.buf.Flush()
}

func (s *Store) loadSnapshot() error {
	f, err := os.Open(filepath.Join(s.dir, "snapshot.bin"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	end := info.Size() - crcSize
	if end < snapHeader {
		return fmt.Errorf("%w: short snapshot", ErrCorrupt)
	}
	buf := bufio.NewReaderSize(f, 64<<10)
	body := &io.LimitedReader{R: buf, N: end}
	sum := crc32.NewIEEE()
	reader := io.TeeReader(body, sum)
	var header [snapHeader]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil ||
		string(header[:4]) != snapMagic {
		return fmt.Errorf("%w: snapshot header", ErrCorrupt)
	}
	format := byteOrder.Uint32(header[4:8])
	if format != version && format != snapVersion {
		return fmt.Errorf("%w: snapshot version", ErrCorrupt)
	}
	s.lsn.Store(byteOrder.Uint64(header[8:]))
	var total counts
	var libraryRemaining [3]uint32
	haveCounts := false
	var entry [recHeader]byte
	var sizes [12]byte
	var payload []byte
	for body.N != 0 {
		if _, err := io.ReadFull(reader, entry[:]); err != nil {
			return fmt.Errorf("%w: snapshot record header: %v", ErrCorrupt, err)
		}
		size := int64(byteOrder.Uint32(entry[1:]))
		if size > body.N || size > maxPayload {
			return fmt.Errorf("%w: snapshot record length", ErrCorrupt)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(reader, payload); err != nil {
			return fmt.Errorf("%w: snapshot record: %v", ErrCorrupt, err)
		}
		if entry[0] == recCounts {
			c := codec{src: payload, decoding: true}
			c.counts(&total)
			if haveCounts || c.bad || (format == version && body.N != 0) {
				return fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
			}
			haveCounts = true
			if format == snapVersion {
				if err := s.reserveSnapshot(total, body.N); err != nil {
					return err
				}
				copy(libraryRemaining[:], total[3:])
			}
			continue
		}
		if format == snapVersion && (!haveCounts || entry[0] < opWork || entry[0] > opLog ||
			s.recordCounts()[entry[0]-opWork] >= total[entry[0]-opWork]) {
			return fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
		}
		if err := s.applyPayload(entry[0], payload, true); err != nil {
			return fmt.Errorf("%w: snapshot record type %d: %v", ErrCorrupt, entry[0], err)
		}
		if format == snapVersion && entry[0] == opUser {
			if _, err := io.ReadFull(reader, sizes[:]); err != nil {
				return fmt.Errorf("%w: snapshot library counts: %v", ErrCorrupt, err)
			}
			if err := s.libs[len(s.libs)-1].reserveSnapshot(sizes, &libraryRemaining); err != nil {
				return err
			}
		}
	}
	if !haveCounts || total != s.recordCounts() || libraryRemaining != [3]uint32{} {
		return fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
	}
	var trailer [crcSize]byte
	if _, err := io.ReadFull(buf, trailer[:]); err != nil || sum.Sum32() != byteOrder.Uint32(trailer[:]) {
		return fmt.Errorf("%w: snapshot checksum", ErrCorrupt)
	}
	return nil
}

func (s *Store) reserveSnapshot(total counts, remaining int64) error {
	// Each encoded record includes a record header and a nonzero ID field.
	minSize := int64(total[2]) * 12
	for _, n := range total {
		if uint64(n) >= uint64(math.MaxInt) {
			return fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
		}
		minSize += int64(n) * (recHeader + 3)
	}
	if minSize > remaining {
		return fmt.Errorf("%w: snapshot record counts exceed file size", ErrCorrupt)
	}
	s.works = make([]workSlot, 1, int(total[0])+1)
	s.editions = make([]model.Edition, 1, int(total[1])+1)
	s.users = make([]model.User, 1, int(total[2])+1)
	s.libs = make([]*userLibrary, 1, int(total[2])+1)
	s.books = make([]location, 1, int(total[3])+1)
	s.reads = make([]location, 1, int(total[4])+1)
	s.logs = make([]location, 1, int(total[5])+1)
	return nil
}

func (lib *userLibrary) reserveSnapshot(sizes [12]byte, remaining *[3]uint32) error {
	var n [3]int
	for i := range n {
		count := byteOrder.Uint32(sizes[i*4:])
		if count > remaining[i] {
			return fmt.Errorf("%w: snapshot library counts", ErrCorrupt)
		}
		remaining[i] -= count
		n[i] = int(count) + 1
	}
	lib.books = make([]model.UserBook, 1, n[0])
	lib.reads = make([]model.ReadThrough, 1, n[1])
	lib.logs = make([]model.ProgressLog, 1, n[2])
	lib.bookReads = children{ends: make([]childEnds, 1, n[0]), next: make([]uint32, 1, n[1])}
	lib.readLogs = children{ends: make([]childEnds, 1, n[1]), next: make([]uint32, 1, n[2])}
	return nil
}
