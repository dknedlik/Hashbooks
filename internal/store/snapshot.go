package store

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"hashbooks/internal/model"
)

const (
	snapMagic   = "PZS1"
	snapHeader  = 16
	recHeader   = 5
	snapVersion = 1
)

func (s *Store) Compact() error {
	now := time.Now().Unix()
	snapLSN, snapSize, snapCRC, snapWorks, snapEditions, deltaDocs, baseSearch, saveSidecar, err := s.compactLocked(now)
	if err != nil {
		return err
	}
	if saveSidecar {
		defer s.sidecarWG.Done()
		_ = s.saveSearchSidecar(snapLSN, snapSize, snapCRC, snapWorks, snapEditions, baseSearch)
	} else if deltaDocs >= searchDeltaLimit {
		if err := s.maybeRepackSearchOutsideWAL(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) compactLocked(now int64) (snapLSN, snapSize uint64, snapCRC, snapWorks, snapEditions uint32, deltaDocs int, baseSearch searchIndex, saveSidecar bool, err error) {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err = s.writable(); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	tmp := filepath.Join(s.dir, "snapshot.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	defer func() { _ = os.Remove(tmp) }()
	if s.fault != nil {
		err = s.fault("compact.write")
	}
	if err == nil {
		err = s.writeSnapshot(f, now)
	}
	if err == nil && s.fault != nil {
		err = s.fault("compact.sync")
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if s.fault != nil {
		if err := s.fault("compact.verify"); err != nil {
			return 0, 0, 0, 0, 0, 0, searchIndex{}, false, fmt.Errorf("%w: snapshot verification: %v", ErrCorrupt, err)
		}
	}
	if _, snapSize, snapCRC, err = readSnapshotInfo(tmp, nil, false, nil); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, fmt.Errorf("%w: snapshot verification: %v", ErrCorrupt, err)
	}
	if s.fault != nil {
		if err := s.fault("compact.rename"); err != nil {
			return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
		}
	}
	if err := preserveSnapshot(s.dir); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, "snapshot.bin")); err != nil {
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if err := syncDir(s.dir); err != nil {
		s.failed = err
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	if s.fault != nil {
		err = s.fault("compact.truncate")
	}
	if err == nil {
		err = s.wal.Truncate(0)
	}
	if err == nil && s.fault != nil {
		err = s.fault("compact.wal_sync")
	}
	if err == nil {
		err = s.wal.Sync()
	}
	if err != nil {
		s.failed = err
		return 0, 0, 0, 0, 0, 0, searchIndex{}, false, err
	}
	s.accountsMu.Lock()
	for hash, session := range s.sessions {
		if session.ExpiresAt <= now {
			delete(s.sessions, hash)
		}
	}
	s.accountsMu.Unlock()
	s.setWALEnd(0)
	if s.deadWorkText > len(s.workText)/4 || s.deadWorkAuthors > len(s.workAuthors)/4 {
		s.repackWorkArenas()
	}
	if s.deadEditionText > len(s.editionText)/4 {
		s.repackEditionText()
	}
	snapLSN = s.lsn.Load()
	snapWorks = uint32(len(s.works) - 1)
	snapEditions = uint32(len(s.editions) - 1)
	s.searchMu.RLock()
	deltaDocs = s.search.deltaDocs
	if deltaDocs == 0 && snapLSN > 0 && snapSize > 0 && s.search.baseDocs == snapWorks {
		baseSearch = s.search
		saveSidecar = true
		s.sidecarWG.Add(1)
	}
	s.searchMu.RUnlock()
	return snapLSN, snapSize, snapCRC, snapWorks, snapEditions, deltaDocs, baseSearch, saveSidecar, nil
}

func preserveSnapshot(dir string) error {
	snap := filepath.Join(dir, "snapshot.bin")
	if _, err := os.Stat(snap); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "snapshot.prev.tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Link(snap, tmp); err != nil {
		if err := copySyncedFile(snap, tmp); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, filepath.Join(dir, "snapshot.prev.bin")); err != nil {
		return err
	}
	// Renaming two hard links to the same inode can leave tmp in place.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(dir)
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
	p, err := encode(append(w.scratch[:0], make([]byte, recHeader)...), value)
	if err != nil {
		w.err = err
		return
	}
	if len(p)-recHeader > maxPayload {
		w.err = ErrInvalid
		return
	}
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

func (s *Store) writeSnapshot(f *os.File, now int64) error {
	w := snapshotWriter{buf: bufio.NewWriterSize(f, 64<<10), sum: crc32.NewIEEE()}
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
		edition, _ := s.getEdition(uint32(i))
		w.record(opEdition, &edition)
	}
	for i := 1; i < len(s.works) && w.err == nil; i++ {
		id := uint32(i)
		meta := s.workMeta[id]
		if hasWorkMeta(meta) {
			plain := meta
			plain.Classification = model.Classification{}
			w.record(opWorkMeta, &plain)
		}
		if s.works[i].classified() {
			w.record(opClassification, &classificationRecord{id, meta.Classification})
		}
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
	s.writeAccountSnapshot(&w, now)
	s.writeLibrarySnapshot(&w)
	if w.err != nil {
		return w.err
	}
	trailer := byteOrder.AppendUint32(w.scratch[:0], w.sum.Sum32())
	if _, err := w.buf.Write(trailer); err != nil {
		return err
	}
	return w.buf.Flush()
}

// Touches can race with compaction even though walMu freezes durable writes.
func (s *Store) writeAccountSnapshot(w *snapshotWriter, now int64) {
	s.accountsMu.RLock()
	keys := slices.SortedFunc(maps.Keys(s.identities), func(a, b identityKey) int {
		if order := cmp.Compare(a.provider, b.provider); order != 0 {
			return order
		}
		return cmp.Compare(a.subject, b.subject)
	})
	identities := make([]model.AuthIdentity, 0, len(keys))
	for _, key := range keys {
		identities = append(identities, s.identities[key])
	}
	hashes := slices.SortedFunc(maps.Keys(s.sessions), func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	sessions := make([]model.Session, 0, len(hashes))
	for _, hash := range hashes {
		session := s.sessions[hash]
		if session.ExpiresAt > now {
			sessions = append(sessions, session.Session)
		}
	}
	tokens := make([]model.AccessToken, 0, len(s.tokens)-1)
	for i := 1; i < len(s.tokens) && w.err == nil; i++ {
		tokens = append(tokens, s.tokens[i].AccessToken)
	}
	s.accountsMu.RUnlock()
	for i := range identities {
		w.record(opAuthIdentity, &identities[i])
	}
	for i := range sessions {
		w.record(opSessionPut, &sessions[i])
	}
	for i := range tokens {
		w.record(opAccessToken, &tokens[i])
	}
}

func (s *Store) writeLibrarySnapshot(w *snapshotWriter) {
	for user, lib := range s.libs[1:] {
		if w.err != nil {
			return
		}
		id := uint32(user + 1)
		for _, key := range slices.Sorted(maps.Keys(lib.bookText)) {
			w.record(opUserBookText, &bookTextRecord{id, lib.bookText[key]})
		}
		for _, key := range slices.Sorted(maps.Keys(lib.reasons)) {
			w.record(opReadThroughReason, &libraryNote{id, key, lib.reasons[key]})
		}
		for _, key := range slices.Sorted(maps.Keys(lib.notes)) {
			w.record(opProgressNote, &libraryNote{id, key, lib.notes[key]})
		}
		for _, shelf := range lib.listShelves() {
			w.record(opUserShelf, &shelfRecord{id, shelf})
		}
		var maxSmartID uint32
		for _, smart := range lib.listSmartShelves() {
			if smart.ID > maxSmartID {
				maxSmartID = smart.ID
			}
			w.record(opSmartShelf, &smartShelfRecord{user: id, shelf: smart})
		}
		if lib.nextSmartShelf > maxSmartID {
			w.record(opSmartShelfSeq, &smartShelfSeq{user: id, next: lib.nextSmartShelf})
		}
	}
	for _, loc := range s.jobs[1:] {
		if w.err != nil {
			return
		}
		lib := s.libs[loc.user]
		job := &lib.jobs[loc.index]
		w.record(opImportJob, job)
		lib.importRows(job.ID, func(row model.ImportRow) bool {
			w.record(opImportRow, &row)
			return w.err == nil
		})
	}
}

func (s *Store) readCurrentSnapshot() error {
	_, _, err := s.readCurrentSnapshotInfo()
	return err
}

func (s *Store) readCurrentSnapshotInfo() (size uint64, crc uint32, err error) {
	_, size, crc, err = readSnapshotInfo(filepath.Join(s.dir, "snapshot.bin"), s, false, nil)
	if !errors.Is(err, os.ErrNotExist) {
		return size, crc, err
	}
	_, prevErr := os.Lstat(filepath.Join(s.dir, "snapshot.prev.bin"))
	if prevErr == nil {
		return 0, 0, fmt.Errorf("%w: snapshot.bin is missing while snapshot.prev.bin exists", ErrCorrupt)
	}
	if !errors.Is(prevErr, os.ErrNotExist) {
		return 0, 0, prevErr
	}
	return 0, 0, err
}

// With no destination, verify the framing, counts and checksum without loading records.
func readSnapshot(path string, s *Store) (uint64, error) {
	lsn, _, _, err := readSnapshotInfo(path, s, false, nil)
	return lsn, err
}

func readSnapshotCore(path string, s *Store, checkTLV bool, needsTOTP *bool) (uint64, error) {
	lsn, _, _, err := readSnapshotInfo(path, s, checkTLV, needsTOTP)
	return lsn, err
}

func readSnapshotInfo(path string, s *Store, checkTLV bool, needsTOTP *bool) (uint64, uint64, uint32, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return 0, 0, 0, err
	}
	end := info.Size() - crcSize
	if end < snapHeader {
		return 0, 0, 0, fmt.Errorf("%w: short snapshot", ErrCorrupt)
	}
	buf := bufio.NewReaderSize(f, 64<<10)
	body := &io.LimitedReader{R: buf, N: end}
	sum := crc32.NewIEEE()
	reader := io.TeeReader(body, sum)
	var header [snapHeader]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil ||
		string(header[:4]) != snapMagic {
		return 0, 0, 0, fmt.Errorf("%w: snapshot header", ErrCorrupt)
	}
	format := byteOrder.Uint32(header[4:8])
	if format != snapVersion {
		return 0, 0, 0, fmt.Errorf("%w: snapshot version", ErrCorrupt)
	}
	lsn := byteOrder.Uint64(header[8:])
	var total, seen counts
	var sparseLast [2]uint32
	var libraryRemaining [3]uint32
	haveCounts := false
	var entry [recHeader]byte
	var sizes [12]byte
	var payload []byte
	for body.N != 0 {
		if _, err := io.ReadFull(reader, entry[:]); err != nil {
			return 0, 0, 0, fmt.Errorf("%w: snapshot record header: %v", ErrCorrupt, err)
		}
		size := int64(byteOrder.Uint32(entry[1:]))
		if size > body.N || size > maxPayload {
			return 0, 0, 0, fmt.Errorf("%w: snapshot record length", ErrCorrupt)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(reader, payload); err != nil {
			return 0, 0, 0, fmt.Errorf("%w: snapshot record: %v", ErrCorrupt, err)
		}
		if entry[0] == recCounts {
			c := codec{src: payload, decoding: true}
			c.counts(&total)
			if haveCounts || c.bad {
				return 0, 0, 0, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
			}
			haveCounts = true
			if err := checkSnapshotCounts(total, body.N); err != nil {
				return 0, 0, 0, err
			}
			if s != nil {
				s.reserveSnapshot(total)
			}
			copy(libraryRemaining[:], total[3:])
			continue
		}
		op := entry[0]
		if !haveCounts || !validSnapshotOp(op) {
			return 0, 0, 0, fmt.Errorf("%w: snapshot record type %d", ErrCorrupt, op)
		}
		switch op {
		case opWork, opEdition, opUser, opBook, opRead, opLog:
			i := op - opWork
			if seen[i] >= total[i] {
				return 0, 0, 0, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
			}
			seen[i]++
		}
		if s != nil {
			if err := s.applyPayload(op, payload, true, &sparseLast); err != nil {
				return 0, 0, 0, fmt.Errorf("%w: snapshot record type %d: %v", ErrCorrupt, op, err)
			}
		} else if checkTLV {
			if op == opUser && needsTOTP != nil {
				hasTOTP, ok := hasNonEmptyTag(payload, 8)
				if !ok {
					return 0, 0, 0, fmt.Errorf("%w: snapshot record type %d TLV framing", ErrCorrupt, op)
				}
				if hasTOTP {
					*needsTOTP = true
				}
			} else if !validateTLVFraming(payload) {
				return 0, 0, 0, fmt.Errorf("%w: snapshot record type %d TLV framing", ErrCorrupt, op)
			}
		}
		if op == opUser {
			if _, err := io.ReadFull(reader, sizes[:]); err != nil {
				return 0, 0, 0, fmt.Errorf("%w: snapshot library counts: %v", ErrCorrupt, err)
			}
			var n [3]int
			for i := range n {
				count := byteOrder.Uint32(sizes[i*4:])
				if count > libraryRemaining[i] {
					return 0, 0, 0, fmt.Errorf("%w: snapshot library counts", ErrCorrupt)
				}
				libraryRemaining[i] -= count
				n[i] = int(count) + 1
			}
			if s != nil {
				s.libs[len(s.libs)-1].reserveSnapshot(n)
			}
		}
	}
	if !haveCounts || total != seen || libraryRemaining != [3]uint32{} {
		return 0, 0, 0, fmt.Errorf("%w: snapshot record counts", ErrCorrupt)
	}
	var trailer [crcSize]byte
	crc := sum.Sum32()
	if _, err := io.ReadFull(buf, trailer[:]); err != nil || crc != byteOrder.Uint32(trailer[:]) {
		return 0, 0, 0, fmt.Errorf("%w: snapshot checksum", ErrCorrupt)
	}
	if s != nil {
		s.lsn.Store(lsn)
	}
	return lsn, uint64(info.Size()), crc, nil
}

func validSnapshotOp(op byte) bool {
	switch op {
	case opUpdateUser, opSessionDelete, opDeleteUserSessions, opRevokeAccessToken, opDeleteUserShelf, opDeleteSmartShelf:
		return false
	default:
		return validOp(op)
	}
}

func checkSnapshotCounts(total counts, remaining int64) error {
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
	return nil
}

func (s *Store) reserveSnapshot(total counts) {
	s.works = make([]workSlot, 1, int(total[0])+1)
	s.editions = make([]editionSlot, 1, int(total[1])+1)
	s.workEdHead = make([]uint32, 1, int(total[0])+1)
	s.edNext = make([]uint32, 1, int(total[1])+1)
	s.users = make([]model.User, 1, int(total[2])+1)
	s.libs = make([]*userLibrary, 1, int(total[2])+1)
	s.books = make([]location, 1, int(total[3])+1)
	s.reads = make([]location, 1, int(total[4])+1)
	s.logs = make([]location, 1, int(total[5])+1)
}

func (lib *userLibrary) reserveSnapshot(n [3]int) {
	lib.books = make([]model.UserBook, 1, n[0])
	lib.reads = make([]model.ReadThrough, 1, n[1])
	lib.logs = make([]model.ProgressLog, 1, n[2])
	lib.bookReads = children{ends: make([]childEnds, 1, n[0]), next: make([]uint32, 1, n[1])}
	lib.readLogs = children{ends: make([]childEnds, 1, n[1]), next: make([]uint32, 1, n[2])}
}
