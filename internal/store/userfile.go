package store

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"hashbooks/internal/model"
)

const (
	userFileMagic       = "PZU1"
	userFileVersion     = uint16(1)
	userFileHeader      = 64
	userFileMinSize     = userFileHeader + crcSize
	userFileMinRecBytes = recHeader + 3
)

var (
	bufioWriterPool = sync.Pool{
		New: func() any { return bufio.NewWriterSize(nil, 64<<10) },
	}
	bufioReaderPool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, 64<<10) },
	}
)

func getBufioWriter(dst io.Writer) *bufio.Writer {
	bw := bufioWriterPool.Get().(*bufio.Writer)
	bw.Reset(dst)
	return bw
}

func putBufioWriter(bw *bufio.Writer) {
	bw.Reset(nil)
	bufioWriterPool.Put(bw)
}

func getBufioReader(src io.Reader) *bufio.Reader {
	br := bufioReaderPool.Get().(*bufio.Reader)
	br.Reset(src)
	return br
}

func putBufioReader(br *bufio.Reader) {
	br.Reset(nil)
	bufioReaderPool.Put(br)
}

// checkRealDir verifies path via Lstat (never following symlinks).
// Returns (false, nil) if absent, (true, nil) if a real directory, or ErrCorrupt if symlink/non-dir.
func checkRealDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf("%w: %q is not a real directory", ErrCorrupt, path)
	}
	return true, nil
}

var errMissingUserGen = fmt.Errorf("%w: missing user generation file", ErrCorrupt)

// userGenKey uniquely identifies an immutable per-user generation file.
type userGenKey struct {
	userID uint32
	gen    uint64
}

// userGenDesc describes a persisted immutable PZU1 user generation file.
type userGenDesc struct {
	userID            uint32
	gen               uint64
	includedLSN       uint64
	byteLen           uint64
	crc32             uint32
	bookCount         uint32
	readCount         uint32
	logCount          uint32
	jobCount          uint32
	activeImportCount uint32
}

// userShardDir returns the shard bucket directory users/<id%256> for userID.
func userShardDir(dir string, userID uint32) string {
	return filepath.Join(dir, "users", strconv.FormatUint(uint64(userID%256), 10))
}

// userGenPath returns the canonical path users/<id%256>/<id>.<gen:016x>.bin.
func userGenPath(dir string, userID uint32, gen uint64) string {
	return filepath.Join(userShardDir(dir, userID), fmt.Sprintf("%d.%016x.bin", userID, gen))
}

// parseUserShardName validates a canonical decimal shard directory name ("0".."255").
func parseUserShardName(name string) (uint8, bool) {
	if name == "" || len(name) > 3 {
		return 0, false
	}
	if len(name) > 1 && name[0] == '0' {
		return 0, false
	}
	var v uint16
	for i := range len(name) {
		ch := name[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + uint16(ch-'0')
	}
	if v > 255 {
		return 0, false
	}
	return uint8(v), true
}

// parseUserGenFilename validates a canonical <id>.<gen:016x>.bin filename.
// Rejects path separators, leading zeros, zero ID/gen, uppercase or non-hex gen.
func parseUserGenFilename(name string) (userID uint32, gen uint64, ok bool) {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return 0, 0, false
	}
	stem, found := strings.CutSuffix(name, ".bin")
	if !found {
		return 0, 0, false
	}
	idStr, genStr, found := strings.Cut(stem, ".")
	if !found || strings.ContainsRune(genStr, '.') {
		return 0, 0, false
	}
	if idStr == "" || idStr[0] == '0' || len(idStr) > 10 {
		return 0, 0, false
	}
	var idVal uint64
	for i := range len(idStr) {
		ch := idStr[i]
		if ch < '0' || ch > '9' {
			return 0, 0, false
		}
		idVal = idVal*10 + uint64(ch-'0')
	}
	if idVal == 0 || idVal > math.MaxUint32 {
		return 0, 0, false
	}
	if len(genStr) != 16 {
		return 0, 0, false
	}
	var genVal uint64
	for i := range 16 {
		ch := genStr[i]
		var nib uint64
		switch {
		case ch >= '0' && ch <= '9':
			nib = uint64(ch - '0')
		case ch >= 'a' && ch <= 'f':
			nib = uint64(ch-'a') + 10
		default:
			return 0, 0, false
		}
		genVal = (genVal << 4) | nib
	}
	if genVal == 0 {
		return 0, 0, false
	}
	return uint32(idVal), genVal, true
}

// isUserGenTempFilename reports whether name matches a staged .u-<id>-*.tmp temp file.
func isUserGenTempFilename(name string) bool {
	return strings.HasPrefix(name, ".u-") && strings.HasSuffix(name, ".tmp")
}

// parseUserGenRelPath validates both shard directory name and filename, including
// confirming that shard == uint8(userID % 256).
func parseUserGenRelPath(shardName, fileName string) (userID uint32, gen uint64, ok bool) {
	shard, ok := parseUserShardName(shardName)
	if !ok {
		return 0, 0, false
	}
	userID, gen, ok = parseUserGenFilename(fileName)
	if !ok || uint8(userID%256) != shard {
		return 0, 0, false
	}
	return userID, gen, true
}

// Section order for PZU1 body records (strictly ascending; parents precede children).
func userFileSection(op byte) uint8 {
	switch op {
	case opBook:
		return 1
	case opRead:
		return 2
	case opLog:
		return 3
	case opUserBookText:
		return 4
	case opReadThroughReason:
		return 5
	case opProgressNote:
		return 6
	case opUserShelf:
		return 7
	case opSmartShelf:
		return 8
	case opImportJob:
		return 9
	case opImportRow:
		return 10
	case opReadThroughTranslator:
		return 11
	default:
		return 0
	}
}

type userFileWriter struct {
	bw      *bufio.Writer
	sum     hash.Hash32
	scratch []byte
	c       codec
	written uint64
	err     error
}

func (w *userFileWriter) beginRecord() {
	if cap(w.scratch) < recHeader {
		w.scratch = make([]byte, recHeader, 256)
	}
	w.c = codec{dst: w.scratch[:recHeader]}
}

func (w *userFileWriter) finishRecord(op byte) {
	if w.err != nil {
		return
	}
	if w.c.bad {
		w.err = fmt.Errorf("%w: unsupported TLV type in user file record %d", ErrInvalid, op)
		return
	}
	p := w.c.dst
	size := len(p) - recHeader
	if size > maxPayload {
		w.err = fmt.Errorf("%w: user file record exceeds %d bytes", ErrInvalid, maxPayload)
		return
	}
	p[0] = op
	byteOrder.PutUint32(p[1:recHeader], uint32(size))
	w.scratch = p[:0]
	w.write(p)
}

func (w *userFileWriter) write(p []byte) {
	if w.err != nil {
		return
	}
	n, err := w.bw.Write(p)
	w.written += uint64(n)
	w.sum.Write(p[:n])
	w.err = err
}

func sortedMapKeys[V any](m map[uint32]V, dst []uint32) []uint32 {
	dst = dst[:0]
	if cap(dst) < len(m) {
		dst = make([]uint32, 0, len(m))
	}
	for k := range m {
		dst = append(dst, k)
	}
	slices.Sort(dst)
	return dst
}

// encodeUserGenStream serializes lib into PZU1 format on dst and returns its descriptor.
// Callers must hold lib.mu.RLock() (or own lib exclusively).
func encodeUserGenStream(dst io.Writer, userID uint32, gen uint64, includedLSN uint64, lib *userLibrary) (userGenDesc, error) {
	if userID == 0 || gen == 0 || lib == nil {
		return userGenDesc{}, fmt.Errorf("%w: invalid user generation parameters", ErrInvalid)
	}
	if len(lib.books) < 1 || len(lib.reads) < 1 || len(lib.logs) < 1 {
		return userGenDesc{}, fmt.Errorf("%w: user library missing sentinels", ErrCorrupt)
	}
	bookCount := uint64(len(lib.books) - 1)
	readCount := uint64(len(lib.reads) - 1)
	logCount := uint64(len(lib.logs) - 1)
	jobCount := uint64(len(lib.jobs))
	if bookCount > math.MaxUint32 || readCount > math.MaxUint32 || logCount > math.MaxUint32 || jobCount > math.MaxUint32 {
		return userGenDesc{}, fmt.Errorf("%w: user library record count overflow", ErrInvalid)
	}

	var activeImports uint32
	for i := range lib.jobs {
		st := lib.jobs[i].Status
		if st == model.ImportPending || st == model.ImportRunning {
			activeImports++
		}
	}
	smartShelfNext := lib.nextSmartShelf
	for i := range lib.smartShelves {
		if lib.smartShelves[i].ID > smartShelfNext {
			smartShelfNext = lib.smartShelves[i].ID
		}
	}

	desc := userGenDesc{
		userID:            userID,
		gen:               gen,
		includedLSN:       includedLSN,
		bookCount:         uint32(bookCount),
		readCount:         uint32(readCount),
		logCount:          uint32(logCount),
		jobCount:          uint32(jobCount),
		activeImportCount: activeImports,
	}

	var hdr [userFileHeader]byte
	copy(hdr[0:4], userFileMagic)
	byteOrder.PutUint16(hdr[4:6], userFileVersion)
	byteOrder.PutUint16(hdr[6:8], 0)
	byteOrder.PutUint32(hdr[8:12], userID)
	byteOrder.PutUint64(hdr[12:20], gen)
	byteOrder.PutUint64(hdr[20:28], includedLSN)
	byteOrder.PutUint32(hdr[28:32], desc.bookCount)
	byteOrder.PutUint32(hdr[32:36], desc.readCount)
	byteOrder.PutUint32(hdr[36:40], desc.logCount)
	byteOrder.PutUint32(hdr[40:44], desc.jobCount)
	byteOrder.PutUint32(hdr[44:48], smartShelfNext)
	byteOrder.PutUint32(hdr[48:52], activeImports)

	bw := getBufioWriter(dst)
	defer putBufioWriter(bw)
	w := userFileWriter{
		bw:  bw,
		sum: crc32.NewIEEE(),
	}
	w.write(hdr[:])

	// 1. opBook (strictly ascending ID)
	var prevID uint32
	for i := 1; i < len(lib.books) && w.err == nil; i++ {
		b := &lib.books[i]
		if b.UserID != userID || b.ID <= prevID {
			return userGenDesc{}, fmt.Errorf("%w: invalid book %d for user %d", ErrCorrupt, b.ID, userID)
		}
		prevID = b.ID
		w.beginRecord()
		w.c.book(b)
		w.finishRecord(opBook)
	}

	// 2. opRead (strictly ascending ID)
	prevID = 0
	for i := 1; i < len(lib.reads) && w.err == nil; i++ {
		r := &lib.reads[i]
		if r.UserID != userID || r.ID <= prevID {
			return userGenDesc{}, fmt.Errorf("%w: invalid read %d for user %d", ErrCorrupt, r.ID, userID)
		}
		prevID = r.ID
		w.beginRecord()
		w.c.read(r)
		w.finishRecord(opRead)
	}

	// 3. opLog (strictly ascending ID, no tag 6 inside PZU1)
	prevID = 0
	for i := 1; i < len(lib.logs) && w.err == nil; i++ {
		l := &lib.logs[i]
		if l.ID <= prevID {
			return userGenDesc{}, fmt.Errorf("%w: invalid log %d for user %d", ErrCorrupt, l.ID, userID)
		}
		prevID = l.ID
		w.beginRecord()
		w.c.log(l)
		w.finishRecord(opLog)
	}

	var keyBuf [64]uint32
	keys := keyBuf[:0]

	// 4. opUserBookText (strictly ascending UserBookID)
	if len(lib.bookText) > 0 && w.err == nil {
		keys = sortedMapKeys(lib.bookText, keys)
		for _, id := range keys {
			if w.err != nil {
				break
			}
			t := lib.bookText[id]
			uid := userID
			w.beginRecord()
			w.c.fields(&uid, &t.UserBookID, &t.ReviewText, &t.PrivateNotes, &t.ContentWarningNote, &t.Translator)
			w.finishRecord(opUserBookText)
		}
	}

	// 5. opReadThroughReason (strictly ascending ReadThroughID)
	if len(lib.reasons) > 0 && w.err == nil {
		keys = sortedMapKeys(lib.reasons, keys)
		for _, id := range keys {
			if w.err != nil {
				break
			}
			txt := lib.reasons[id]
			uid := userID
			rid := id
			w.beginRecord()
			w.c.fields(&uid, &rid, &txt)
			w.finishRecord(opReadThroughReason)
		}
	}

	// 6. opProgressNote (strictly ascending ProgressLogID)
	if len(lib.notes) > 0 && w.err == nil {
		keys = sortedMapKeys(lib.notes, keys)
		for _, id := range keys {
			if w.err != nil {
				break
			}
			n := lib.notes[id]
			uid := userID
			lid := id
			w.beginRecord()
			w.c.fields(&uid, &lid, &n.Text, (*uint8)(&n.Kind), &n.Location, (*uint8)(&n.AnchorUnit))
			w.finishRecord(opProgressNote)
		}
	}

	// 7. opUserShelf (strictly ascending Slot)
	if len(lib.shelves) > 0 && w.err == nil {
		for slot := range uint8(64) {
			sh, ok := lib.shelves[slot]
			if !ok {
				continue
			}
			if w.err != nil {
				break
			}
			uid := userID
			w.beginRecord()
			w.c.fields(&uid, &sh.Slot, &sh.Name)
			w.finishRecord(opUserShelf)
		}
	}

	// 8. opSmartShelf (strictly ascending ID)
	if len(lib.smartShelves) > 0 && w.err == nil {
		var smartBuf [model.MaxSmartShelves]uint8
		smartOrder := smartBuf[:0]
		if len(lib.smartShelves) <= model.MaxSmartShelves {
			for i := range lib.smartShelves {
				smartOrder = append(smartOrder, uint8(i))
			}
			slices.SortFunc(smartOrder, func(a, b uint8) int {
				return cmp.Compare(lib.smartShelves[a].ID, lib.smartShelves[b].ID)
			})
			for _, idx := range smartOrder {
				if w.err != nil {
					break
				}
				sh := &lib.smartShelves[idx]
				uid := userID
				w.beginRecord()
				w.c.smartShelf(&uid, sh, false)
				w.finishRecord(opSmartShelf)
			}
		} else {
			return userGenDesc{}, fmt.Errorf("%w: too many smart shelves (%d)", ErrCorrupt, len(lib.smartShelves))
		}
	}

	// 9. opImportJob (strictly ascending ID)
	prevID = 0
	for i := range lib.jobs {
		if w.err != nil {
			break
		}
		j := &lib.jobs[i]
		if j.UserID != userID || j.ID <= prevID {
			return userGenDesc{}, fmt.Errorf("%w: invalid import job %d for user %d", ErrCorrupt, j.ID, userID)
		}
		prevID = j.ID
		w.beginRecord()
		w.c.fields(&j.ID, &j.UserID, (*uint8)(&j.Source), (*uint8)(&j.Status), &j.TotalRows, &j.MatchedRows,
			&j.NeedsReviewRows, &j.SkippedRows, &j.ErrorText, &j.CreatedAt, &j.CompletedAt, &j.SkippedLegacyCols)
		w.finishRecord(opImportJob)
	}

	// 10. opImportRow (strictly ascending (JobID, RowIndex))
	if len(lib.rows) > 0 && w.err == nil {
		for i := range lib.jobs {
			jobID := lib.jobs[i].ID
			rowMap := lib.rows[jobID]
			if len(rowMap) == 0 {
				continue
			}
			keys = sortedMapKeys(rowMap, keys)
			for _, rowIdx := range keys {
				if w.err != nil {
					break
				}
				r := rowMap[rowIdx]
				w.beginRecord()
				w.c.fields(&r.JobID, &r.RowIndex, &r.UserID, (*uint8)(&r.Status), &r.RawTitle, &r.RawAuthor, &r.RawISBN,
					&r.RawFormat, &r.RawStatus, &r.RawJSON, &r.ResolvedWorkID, &r.ResolvedEditionID)
				w.finishRecord(opImportRow)
			}
		}
	}

	// 11. opReadThroughTranslator (strictly ascending ReadThroughID)
	if len(lib.readTranslators) > 0 && w.err == nil {
		keys = sortedMapKeys(lib.readTranslators, keys)
		for _, id := range keys {
			if w.err != nil {
				break
			}
			txt := lib.readTranslators[id]
			if strings.TrimSpace(txt) == "" || len(txt) > model.MaxTranslatorBytes {
				return userGenDesc{}, fmt.Errorf("%w: invalid read translator for read %d", ErrCorrupt, id)
			}
			uid := userID
			rid := id
			w.beginRecord()
			w.c.fields(&uid, &rid, &txt)
			w.finishRecord(opReadThroughTranslator)
		}
	}

	if w.err != nil {
		return userGenDesc{}, w.err
	}
	crc := w.sum.Sum32()
	var trailer [crcSize]byte
	byteOrder.PutUint32(trailer[:], crc)
	if _, err := w.bw.Write(trailer[:]); err != nil {
		return userGenDesc{}, err
	}
	if err := w.bw.Flush(); err != nil {
		return userGenDesc{}, err
	}
	desc.crc32 = crc
	desc.byteLen = w.written + crcSize
	return desc, nil
}

func ensureUserDir(path string) (created bool, err error) {
	if err := os.Mkdir(path, 0700); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrExist) {
		return false, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf("%w: %q is not a real directory", ErrCorrupt, path)
	}
	return false, nil
}

// writeUserGenFile atomically writes an immutable PZU1 generation file for userID.
func writeUserGenFile(dir string, userID uint32, gen uint64, includedLSN uint64, lib *userLibrary, disableSync bool) error {
	_, err := writeUserGenFileDesc(dir, userID, gen, includedLSN, lib, disableSync)
	return err
}

// writeUserGenFileDesc atomically writes an immutable PZU1 generation file and
// returns its verified descriptor for manifest/retention tracking.
// When !disableSync, unconditionally syncs shard, users/, and root directories
// so retries after an interrupted shard creation never miss a parent dir sync.
func writeUserGenFileDesc(dir string, userID uint32, gen uint64, includedLSN uint64, lib *userLibrary, disableSync bool) (userGenDesc, error) {
	if userID == 0 || gen == 0 || lib == nil {
		return userGenDesc{}, fmt.Errorf("%w: invalid user generation parameters", ErrInvalid)
	}
	usersDir := filepath.Join(dir, "users")
	if _, err := ensureUserDir(usersDir); err != nil {
		return userGenDesc{}, err
	}
	shardDir := userShardDir(dir, userID)
	if _, err := ensureUserDir(shardDir); err != nil {
		return userGenDesc{}, err
	}

	tmp, err := os.CreateTemp(shardDir, fmt.Sprintf(".u-%d-*.tmp", userID))
	if err != nil {
		return userGenDesc{}, err
	}
	tmpName := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpName)
		}
	}()

	desc, err := encodeUserGenStream(tmp, userID, gen, includedLSN, lib)
	if err == nil && !disableSync {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return userGenDesc{}, err
	}

	finalPath := userGenPath(dir, userID, gen)
	if err := os.Rename(tmpName, finalPath); err != nil {
		return userGenDesc{}, err
	}
	keepTmp = true

	if !disableSync {
		if err := syncDir(shardDir); err != nil {
			return userGenDesc{}, err
		}
		if err := syncDir(usersDir); err != nil {
			return userGenDesc{}, err
		}
		if err := syncDir(dir); err != nil {
			return userGenDesc{}, err
		}
	}
	return desc, nil
}

// cleanupUserGenTemps removes stale .u-<id>-*.tmp temp files from users/*/.
// Refuses to traverse a symlinked users/ root or shard directory.
func cleanupUserGenTemps(dir string) error {
	usersDir := filepath.Join(dir, "users")
	ok, err := checkRealDir(usersDir)
	if err != nil || !ok {
		return err
	}
	shards, err := os.ReadDir(usersDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, se := range shards {
		if se.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q inside users/", ErrCorrupt, se.Name())
		}
		if !se.IsDir() {
			continue
		}
		if _, ok := parseUserShardName(se.Name()); !ok {
			continue
		}
		shardDir := filepath.Join(usersDir, se.Name())
		ok, err := checkRealDir(shardDir)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		entries, err := os.ReadDir(shardDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, fe := range entries {
			if !fe.Type().IsRegular() || !isUserGenTempFilename(fe.Name()) {
				continue
			}
			if err := os.Remove(filepath.Join(shardDir, fe.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// verifyUserGenFileStructural streams a PZU1 file in O(1) RAM, verifying exact
// header/descriptor match, section ordering, primary record counts, TLV framing,
// and IEEE CRC32 without allocating any userLibrary slices or maps.
func verifyUserGenFileStructural(path string, expected userGenDesc) error {
	shardOK, err := checkRealDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !shardOK {
		return fmt.Errorf("%w %q", errMissingUserGen, path)
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w %q", errMissingUserGen, path)
		}
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("%w: user generation path %q is not a regular file", ErrCorrupt, path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w %q", errMissingUserGen, path)
		}
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: user generation path %q is not a regular file", ErrCorrupt, path)
	}
	fileSize := fi.Size()
	if fileSize < userFileMinSize {
		return fmt.Errorf("%w: short PZU1 file (%d bytes)", ErrCorrupt, fileSize)
	}
	if uint64(fileSize) != expected.byteLen {
		return fmt.Errorf("%w: PZU1 size mismatch: got %d, want %d", ErrCorrupt, fileSize, expected.byteLen)
	}

	br := getBufioReader(f)
	defer putBufioReader(br)
	bodyEnd := fileSize - crcSize
	limited := &io.LimitedReader{R: br, N: bodyEnd}
	sum := crc32.NewIEEE()
	tr := io.TeeReader(limited, sum)

	var hdr [userFileHeader]byte
	if _, err := io.ReadFull(tr, hdr[:]); err != nil {
		return wrapReadCorrupt("PZU1 header", err)
	}
	if string(hdr[0:4]) != userFileMagic {
		return fmt.Errorf("%w: PZU1 bad magic", ErrCorrupt)
	}
	if byteOrder.Uint16(hdr[4:6]) != userFileVersion {
		return fmt.Errorf("%w: PZU1 unsupported version", ErrCorrupt)
	}
	if byteOrder.Uint16(hdr[6:8]) != 0 {
		return fmt.Errorf("%w: PZU1 nonzero flags", ErrCorrupt)
	}
	for i := 52; i < userFileHeader; i++ {
		if hdr[i] != 0 {
			return fmt.Errorf("%w: PZU1 nonzero reserved header", ErrCorrupt)
		}
	}

	got := userGenDesc{
		userID:            byteOrder.Uint32(hdr[8:12]),
		gen:               byteOrder.Uint64(hdr[12:20]),
		includedLSN:       byteOrder.Uint64(hdr[20:28]),
		byteLen:           uint64(fileSize),
		bookCount:         byteOrder.Uint32(hdr[28:32]),
		readCount:         byteOrder.Uint32(hdr[32:36]),
		logCount:          byteOrder.Uint32(hdr[36:40]),
		jobCount:          byteOrder.Uint32(hdr[40:44]),
		activeImportCount: byteOrder.Uint32(hdr[48:52]),
	}
	smartShelfNext := byteOrder.Uint32(hdr[44:48])
	want := expected
	want.crc32 = 0
	if got != want {
		return fmt.Errorf("%w: PZU1 header descriptor mismatch", ErrCorrupt)
	}
	if uint64(got.activeImportCount) > uint64(got.jobCount) {
		return fmt.Errorf("%w: PZU1 activeImportCount exceeds jobCount", ErrCorrupt)
	}

	var (
		recHdr            [recHeader]byte
		payload           []byte
		currentSection    uint8
		seenBooks         uint32
		seenReads         uint32
		seenLogs          uint32
		seenJobs          uint32
		seenActiveImports uint32
		lastSmartID       uint32
	)
	for limited.N != 0 {
		if _, err := io.ReadFull(tr, recHdr[:]); err != nil {
			return wrapReadCorrupt("PZU1 record header", err)
		}
		op := recHdr[0]
		sec := userFileSection(op)
		if sec == 0 || sec < currentSection {
			return fmt.Errorf("%w: PZU1 invalid or out-of-order record type %d", ErrCorrupt, op)
		}
		currentSection = sec
		size := int64(byteOrder.Uint32(recHdr[1:recHeader]))
		if size > limited.N || size > maxPayload {
			return fmt.Errorf("%w: PZU1 invalid record length %d", ErrCorrupt, size)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(tr, payload); err != nil {
			return wrapReadCorrupt("PZU1 record body", err)
		}
		if !validatePZU1RecordStructural(op, payload, smartShelfNext, &lastSmartID, &seenActiveImports) {
			return fmt.Errorf("%w: PZU1 record type %d structural TLV validation", ErrCorrupt, op)
		}
		switch op {
		case opBook:
			seenBooks++
			if seenBooks > got.bookCount {
				return fmt.Errorf("%w: PZU1 too many books", ErrCorrupt)
			}
		case opRead:
			seenReads++
			if seenReads > got.readCount {
				return fmt.Errorf("%w: PZU1 too many reads", ErrCorrupt)
			}
		case opLog:
			seenLogs++
			if seenLogs > got.logCount {
				return fmt.Errorf("%w: PZU1 too many logs", ErrCorrupt)
			}
		case opImportJob:
			seenJobs++
			if seenJobs > got.jobCount {
				return fmt.Errorf("%w: PZU1 too many jobs", ErrCorrupt)
			}
		}
	}
	if seenBooks != got.bookCount || seenReads != got.readCount || seenLogs != got.logCount || seenJobs != got.jobCount || seenActiveImports != got.activeImportCount {
		return fmt.Errorf("%w: PZU1 count mismatch", ErrCorrupt)
	}
	var trailer [crcSize]byte
	if _, err := io.ReadFull(br, trailer[:]); err != nil {
		return wrapReadCorrupt("PZU1 checksum trailer", err)
	}
	gotCRC := sum.Sum32()
	if gotCRC != byteOrder.Uint32(trailer[:]) || gotCRC != expected.crc32 {
		return fmt.Errorf("%w: PZU1 checksum mismatch", ErrCorrupt)
	}
	return nil
}

func pzu1KnownTagLimit(op byte) int {
	switch op {
	case opBook:
		return 26
	case opRead:
		return 14
	case opLog:
		return 5
	case opUserBookText:
		return 6
	case opReadThroughReason, opReadThroughTranslator, opUserShelf:
		return 3
	case opProgressNote:
		return 6
	case opSmartShelf:
		return 40
	case opImportJob:
		return 12
	case opImportRow:
		return 12
	default:
		return 0
	}
}

// validatePZU1RecordStructural validates TLV framing, rejects duplicate known tags
// (using a zero-allocation uint64 bitmask), rejects WAL-only opLog tag 6, checks
// enum/bounds constraints on Phase 2 trailing tags, checks smartShelf ID ordering
// against smartShelfNext, and tallies active import jobs — all in O(1) RAM with
// zero heap allocations.
func validatePZU1RecordStructural(op byte, src []byte, smartShelfNext uint32, lastSmartID, seenActiveImports *uint32) bool {
	knownMax := pzu1KnownTagLimit(op)
	if knownMax <= 0 || knownMax > 64 {
		return false
	}
	var (
		seen              uint64
		smartID           uint32
		jobStatus         model.ImportJobStatus
		profileMask       uint8
		profileOverride   model.ReadingProfile
		toneOverridden    bool
		toneOverride      model.ToneMask
		hasTranslatorText bool
	)
	for len(src) != 0 {
		tag := int(src[0])
		value, rest, ok := lengthValue(src[1:])
		if !ok || tag == 0 {
			return false
		}
		src = rest
		if op == opLog && tag == 6 {
			return false
		}
		if tag <= knownMax {
			bit := uint64(1) << (tag - 1)
			if seen&bit != 0 {
				return false
			}
			seen |= bit
		}
		switch op {
		case opBook:
			switch tag {
			case 19: // Favorite (bool)
				if len(value) != 1 || value[0] > 1 {
					return false
				}
			case 20: // DeletedAt (int64 >= 0)
				num, n := binary.Varint(value)
				if n <= 0 || n != len(value) || num < 0 {
					return false
				}
			case 21: // FavoriteRank (uint8 <= MaxPinnedFavorites)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.MaxPinnedFavorites) {
					return false
				}
			case 22: // ProfileOverrideMask (uint8 <= 0x0f)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.ProfileOverrideAllMask) {
					return false
				}
				profileMask = uint8(num)
			case 23: // ProfileOverride (uint8)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > 0xff {
					return false
				}
				profileOverride = model.ReadingProfile(num)
			case 24: // ToneOverridden (bool)
				if len(value) != 1 || value[0] > 1 {
					return false
				}
				toneOverridden = value[0] != 0
			case 25: // ToneOverride (uint8 <= 0x1f, <= 2 bits)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.AllTonesMask) || bits.OnesCount8(uint8(num)) > 2 {
					return false
				}
				toneOverride = model.ToneMask(num)
			case 26: // FormatOverride (uint8 <= FormatPaperback)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.FormatPaperback) {
					return false
				}
			}
		case opRead:
			switch tag {
			case 11: // DNFKind (uint8 <= DNFSoft)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.DNFSoft) {
					return false
				}
			case 12: // Rating (uint8 <= 20)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > 20 {
					return false
				}
			case 14: // FormatOverride (uint8 <= FormatPaperback)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.FormatPaperback) {
					return false
				}
			}
		case opUserBookText:
			if tag == 6 && len(value) > model.MaxTranslatorBytes {
				return false
			}
		case opReadThroughTranslator:
			if tag == 3 {
				if len(value) > model.MaxTranslatorBytes || len(bytes.TrimSpace(value)) == 0 {
					return false
				}
				hasTranslatorText = true
			}
		case opProgressNote:
			switch tag {
			case 4: // Kind (uint8 <= NoteQuote)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.NoteQuote) {
					return false
				}
			case 6: // AnchorUnit (uint8 <= UnitAudioSeconds)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.UnitAudioSeconds) {
					return false
				}
			}
		case opSmartShelf:
			switch tag {
			case 2:
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > math.MaxUint32 {
					return false
				}
				smartID = uint32(num)
			case 24, 28, 29: // FavoriteOnly, HasNotes, HasQuote (bool)
				if len(value) != 1 || value[0] > 1 {
					return false
				}
			case 25: // Contributor (string <= 128 bytes)
				if len(value) > 128 {
					return false
				}
			case 26: // DNFKind (uint8 <= DNFSoft)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.DNFSoft) {
					return false
				}
			case 30, 31: // GenreThemeInclude, GenreThemeExclude (uint32 <= 0x07ffffff)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.AllGenreThemesMask) {
					return false
				}
			case 32: // ProfileInclude (uint16 <= 0x0fff)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.ProfileFilterAllMask) {
					return false
				}
			case 33: // ProfileExclude (uint16 <= 0x0fff, unknown bits 0x0249 == 0)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.ProfileFilterAllMask) || num&uint64(model.ProfileExcludeUnknownBits) != 0 {
					return false
				}
			case 34, 35: // ToneInclude, ToneExclude (uint8 <= 0x1f)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.AllTonesMask) {
					return false
				}
			case 36: // TaxonomyFlags (uint8 <= 0x0f)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.TaxonomyFlagsAllMask) {
					return false
				}
			case 37: // AbridgedFilter (uint8 <= AbridgedFilterUnknown)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.AbridgedFilterUnknown) {
					return false
				}
			case 38: // Language (string <= 32 bytes)
				if len(value) > 32 {
					return false
				}
			case 39, 40: // MinAudioSeconds, MaxAudioSeconds (uint32)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > math.MaxUint32 {
					return false
				}
			}
		case opImportJob:
			switch tag {
			case 4:
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.ImportFailed) {
					return false
				}
				jobStatus = model.ImportJobStatus(num)
			case 12: // SkippedLegacyCols (uint8 <= 0x7f)
				num, n := binary.Uvarint(value)
				if n <= 0 || n != len(value) || num > uint64(model.SkipColAllMask) {
					return false
				}
			}
		}
	}
	switch op {
	case opBook:
		if !model.ValidProfileOverride(profileMask, profileOverride) || (!toneOverridden && toneOverride != 0) {
			return false
		}
	case opReadThroughTranslator:
		if !hasTranslatorText {
			return false
		}
	case opSmartShelf:
		if smartID == 0 || smartID <= *lastSmartID || smartID > smartShelfNext {
			return false
		}
		*lastSmartID = smartID
	case opImportJob:
		if jobStatus == model.ImportPending || jobStatus == model.ImportRunning {
			*seenActiveImports++
		}
	}
	return true
}

// readUserGenFile loads and strictly validates an immutable PZU1 generation file
// without mutating any Store state. Missing files return wrapped os.ErrNotExist.
func readUserGenFile(
	path string,
	expectedUserID uint32,
	expectedGen uint64,
	maxBookID, maxReadID, maxLogID, maxJobID uint32,
	checkCatalog func(workID, editionID uint32) error,
) (*userLibrary, uint64, error) {
	lib, desc, err := readUserGenFileInternal(path, expectedUserID, expectedGen, nil, false, maxBookID, maxReadID, maxLogID, maxJobID, checkCatalog)
	if err != nil {
		return nil, 0, err
	}
	return lib, desc.includedLSN, nil
}

// readUserGenFileDesc loads and validates a PZU1 generation file against a full
// manifest descriptor (userID, gen, includedLSN, byteLen, crc32, and record counts)
// and ALWAYS enforces authoritative upper bounds on all 4 global ID counters.
func readUserGenFileDesc(
	path string,
	desc userGenDesc,
	maxBookID, maxReadID, maxLogID, maxJobID uint32,
	checkCatalog func(workID, editionID uint32) error,
) (*userLibrary, error) {
	lib, _, err := readUserGenFileInternal(path, desc.userID, desc.gen, &desc, true, maxBookID, maxReadID, maxLogID, maxJobID, checkCatalog)
	return lib, err
}

func readUserGenFileInternal(
	path string,
	expectedUserID uint32,
	expectedGen uint64,
	expectedDesc *userGenDesc,
	enforceBounds bool,
	maxBookID, maxReadID, maxLogID, maxJobID uint32,
	checkCatalog func(workID, editionID uint32) error,
) (*userLibrary, userGenDesc, error) {
	shardOK, err := checkRealDir(filepath.Dir(path))
	if err != nil {
		return nil, userGenDesc{}, err
	}
	if !shardOK {
		return nil, userGenDesc{}, fmt.Errorf("user generation file %q: %w", path, os.ErrNotExist)
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, userGenDesc{}, fmt.Errorf("user generation file %q: %w", path, os.ErrNotExist)
		}
		return nil, userGenDesc{}, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, userGenDesc{}, fmt.Errorf("%w: user generation path %q is not a regular file", ErrCorrupt, path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, userGenDesc{}, fmt.Errorf("user generation file %q: %w", path, os.ErrNotExist)
		}
		return nil, userGenDesc{}, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, userGenDesc{}, err
	}
	if !fi.Mode().IsRegular() {
		return nil, userGenDesc{}, fmt.Errorf("%w: user generation path %q is not a regular file", ErrCorrupt, path)
	}
	return decodeUserGenReader(f, fi.Size(), expectedUserID, expectedGen, expectedDesc, enforceBounds, maxBookID, maxReadID, maxLogID, maxJobID, checkCatalog)
}

func decodeUserGenReader(
	r io.Reader,
	fileSize int64,
	expectedUserID uint32,
	expectedGen uint64,
	expectedDesc *userGenDesc,
	enforceBounds bool,
	maxBookID, maxReadID, maxLogID, maxJobID uint32,
	checkCatalog func(workID, editionID uint32) error,
) (*userLibrary, userGenDesc, error) {
	if expectedUserID == 0 || expectedGen == 0 {
		return nil, userGenDesc{}, fmt.Errorf("%w: invalid expected user/gen", ErrCorrupt)
	}
	if fileSize < userFileMinSize {
		return nil, userGenDesc{}, fmt.Errorf("%w: short PZU1 file (%d bytes)", ErrCorrupt, fileSize)
	}
	if expectedDesc != nil && uint64(fileSize) != expectedDesc.byteLen {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 size mismatch: got %d, want %d", ErrCorrupt, fileSize, expectedDesc.byteLen)
	}

	br := getBufioReader(r)
	defer putBufioReader(br)
	bodyEnd := fileSize - crcSize
	limited := &io.LimitedReader{R: br, N: bodyEnd}
	sum := crc32.NewIEEE()
	tr := io.TeeReader(limited, sum)

	var hdr [userFileHeader]byte
	if _, err := io.ReadFull(tr, hdr[:]); err != nil {
		return nil, userGenDesc{}, wrapReadCorrupt("PZU1 header", err)
	}
	if string(hdr[0:4]) != userFileMagic {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 bad magic", ErrCorrupt)
	}
	if byteOrder.Uint16(hdr[4:6]) != userFileVersion {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 unsupported version", ErrCorrupt)
	}
	if byteOrder.Uint16(hdr[6:8]) != 0 {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 nonzero flags", ErrCorrupt)
	}
	for i := 52; i < userFileHeader; i++ {
		if hdr[i] != 0 {
			return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 nonzero reserved header", ErrCorrupt)
		}
	}

	userID := byteOrder.Uint32(hdr[8:12])
	gen := byteOrder.Uint64(hdr[12:20])
	includedLSN := byteOrder.Uint64(hdr[20:28])
	bookCount := byteOrder.Uint32(hdr[28:32])
	readCount := byteOrder.Uint32(hdr[32:36])
	logCount := byteOrder.Uint32(hdr[36:40])
	jobCount := byteOrder.Uint32(hdr[40:44])
	smartShelfNext := byteOrder.Uint32(hdr[44:48])
	activeImportCount := byteOrder.Uint32(hdr[48:52])

	if userID != expectedUserID || gen != expectedGen {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 header identity mismatch", ErrCorrupt)
	}

	desc := userGenDesc{
		userID:            userID,
		gen:               gen,
		includedLSN:       includedLSN,
		byteLen:           uint64(fileSize),
		bookCount:         bookCount,
		readCount:         readCount,
		logCount:          logCount,
		jobCount:          jobCount,
		activeImportCount: activeImportCount,
	}
	if expectedDesc != nil {
		want := *expectedDesc
		want.crc32 = 0 // verified against trailer below
		if desc != want {
			return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 header descriptor mismatch", ErrCorrupt)
		}
	}

	// Pre-allocation OOM bounds check: every encoded primary record requires at least
	// recHeader (5) + 3 bytes of nonzero ID TLV field = 8 bytes.
	const minRecBytes = recHeader + 3
	maxRecords := uint64(limited.N) / minRecBytes
	totalPrimary := uint64(bookCount) + uint64(readCount) + uint64(logCount) + uint64(jobCount)
	if totalPrimary > maxRecords ||
		uint64(bookCount) >= uint64(math.MaxInt) ||
		uint64(readCount) >= uint64(math.MaxInt) ||
		uint64(logCount) >= uint64(math.MaxInt) ||
		uint64(jobCount) >= uint64(math.MaxInt) {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 counts exceed file size", ErrCorrupt)
	}
	if uint64(activeImportCount) > uint64(jobCount) {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 activeImportCount exceeds jobCount", ErrCorrupt)
	}

	bCap := capPrealloc(uint64(bookCount) + 1)
	rCap := capPrealloc(uint64(readCount) + 1)
	lCap := capPrealloc(uint64(logCount) + 1)
	lib := &userLibrary{
		books:          make([]model.UserBook, 1, bCap),
		reads:          make([]model.ReadThrough, 1, rCap),
		logs:           make([]model.ProgressLog, 1, lCap),
		byWork:         make(map[uint32]uint32, capPrealloc(uint64(bookCount))),
		nextSmartShelf: smartShelfNext,
		bookReads: children{
			ends: make([]childEnds, 1, bCap),
			next: make([]uint32, 1, rCap),
		},
		readLogs: children{
			ends: make([]childEnds, 1, rCap),
			next: make([]uint32, 1, lCap),
		},
	}
	if jobCount > 0 {
		lib.jobs = make([]model.ImportJob, 0, capPrealloc(uint64(jobCount)))
	}

	var (
		recHdr               [recHeader]byte
		payload              []byte
		currentSection       uint8
		seenBooks            uint32
		seenReads            uint32
		seenLogs             uint32
		seenJobs             uint32
		decodedActiveImports uint32
		lastBookID           uint32
		lastReadID           uint32
		lastLogID            uint32
		lastBookTextID       uint32
		lastReasonID         uint32
		lastNoteID           uint32
		lastShelfSlot        uint8
		hasShelf             bool
		shelfNames           [64]string
		lastSmartID          uint32
		lastJobID            uint32
		lastRowJobID         uint32
		lastRowIndex         uint32
		hasRow               bool
		lastTranslatorID     uint32
	)

	for limited.N != 0 {
		if _, err := io.ReadFull(tr, recHdr[:]); err != nil {
			return nil, userGenDesc{}, wrapReadCorrupt("PZU1 record header", err)
		}
		op := recHdr[0]
		sec := userFileSection(op)
		if sec == 0 || sec < currentSection {
			return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid or out-of-order record type %d", ErrCorrupt, op)
		}
		currentSection = sec

		size := int64(byteOrder.Uint32(recHdr[1:recHeader]))
		if size > limited.N || size > maxPayload {
			return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid record length %d", ErrCorrupt, size)
		}
		payload = resize(payload, int(size))
		if _, err := io.ReadFull(tr, payload); err != nil {
			return nil, userGenDesc{}, wrapReadCorrupt("PZU1 record body", err)
		}

		c := codec{src: payload, decoding: true}
		switch op {
		case opBook:
			if seenBooks >= bookCount {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 too many books", ErrCorrupt)
			}
			var v model.UserBook
			c.bookUnique(&v)
			if c.bad || len(c.src) != 0 || v.UserID != userID || v.ID == 0 || v.ID <= lastBookID || ((enforceBounds || maxBookID != 0) && v.ID > maxBookID) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid book record", ErrCorrupt)
			}
			if err := v.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid book: %v", ErrCorrupt, err)
			}
			if _, dup := lib.byWork[v.WorkID]; dup {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 duplicate work %d", ErrCorrupt, v.WorkID)
			}
			if checkCatalog != nil {
				if err := checkCatalog(v.WorkID, v.EditionID); err != nil {
					return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 book catalog ref: %v", ErrCorrupt, err)
				}
			}
			idx := uint32(len(lib.books))
			lib.books = append(lib.books, v)
			lib.byWork[v.WorkID] = idx
			lib.bookReads.addParent()
			lastBookID = v.ID
			seenBooks++

		case opRead:
			if seenReads >= readCount {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 too many reads", ErrCorrupt)
			}
			var v model.ReadThrough
			c.readUnique(&v)
			if c.bad || len(c.src) != 0 || v.UserID != userID || v.ID == 0 || v.ID <= lastReadID || ((enforceBounds || maxReadID != 0) && v.ID > maxReadID) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid read record", ErrCorrupt)
			}
			if err := v.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid read: %v", ErrCorrupt, err)
			}
			parentIdx, found := lib.bookIndex(v.UserBookID)
			if !found || lib.books[parentIdx].WorkID != v.WorkID {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan or mismatched read %d", ErrCorrupt, v.ID)
			}
			if checkCatalog != nil {
				if err := checkCatalog(v.WorkID, v.EditionID); err != nil {
					return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 read catalog ref: %v", ErrCorrupt, err)
				}
			}
			idx := uint32(len(lib.reads))
			lib.reads = append(lib.reads, v)
			lib.bookReads.append(parentIdx, idx)
			lib.readLogs.addParent()
			lastReadID = v.ID
			seenReads++

		case opLog:
			if seenLogs >= logCount {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 too many logs", ErrCorrupt)
			}
			lr, seenUser, err := decodeLogRecordStrict(payload)
			if err != nil || seenUser {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid log record", ErrCorrupt)
			}
			v := lr.ProgressLog
			if v.ID == 0 || v.ID <= lastLogID || ((enforceBounds || maxLogID != 0) && v.ID > maxLogID) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid log ID %d", ErrCorrupt, v.ID)
			}
			if err := v.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid log: %v", ErrCorrupt, err)
			}
			parentIdx, found := lib.readIndex(v.ReadThroughID)
			if !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan log %d", ErrCorrupt, v.ID)
			}
			idx := uint32(len(lib.logs))
			lib.logs = append(lib.logs, v)
			lib.readLogs.append(parentIdx, idx)
			lastLogID = v.ID
			seenLogs++

		case opUserBookText:
			var uid uint32
			var t model.UserBookText
			c.fieldsUnique(&uid, &t.UserBookID, &t.ReviewText, &t.PrivateNotes, &t.ContentWarningNote, &t.Translator)
			if c.bad || len(c.src) != 0 || uid != userID || t.UserBookID == 0 || t.UserBookID <= lastBookTextID || !hasBookText(t) || t.Validate() != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid book text", ErrCorrupt)
			}
			if _, found := lib.bookIndex(t.UserBookID); !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan book text %d", ErrCorrupt, t.UserBookID)
			}
			if lib.bookText == nil {
				lib.bookText = make(map[uint32]model.UserBookText)
			}
			lib.bookText[t.UserBookID] = t
			lastBookTextID = t.UserBookID

		case opReadThroughReason:
			var uid, id uint32
			var text string
			c.fieldsUnique(&uid, &id, &text)
			if c.bad || len(c.src) != 0 || uid != userID || id == 0 || id <= lastReasonID || text == "" {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid read reason", ErrCorrupt)
			}
			if _, found := lib.readIndex(id); !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan read reason %d", ErrCorrupt, id)
			}
			if lib.reasons == nil {
				lib.reasons = make(map[uint32]string)
			}
			lib.reasons[id] = text
			lastReasonID = id

		case opProgressNote:
			var uid, id uint32
			var note model.ProgressNote
			c.fieldsUnique(&uid, &id, &note.Text, (*uint8)(&note.Kind), &note.Location, (*uint8)(&note.AnchorUnit))
			if c.bad || len(c.src) != 0 || uid != userID || id == 0 || id <= lastNoteID || note.Validate() != nil || !hasProgressNote(note) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid progress note", ErrCorrupt)
			}
			if _, found := lib.logIndex(id); !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan progress note %d", ErrCorrupt, id)
			}
			if lib.notes == nil {
				lib.notes = make(map[uint32]model.ProgressNote)
			}
			lib.notes[id] = note
			lastNoteID = id

		case opUserShelf:
			var uid uint32
			var sh model.UserShelf
			c.fieldsUnique(&uid, &sh.Slot, &sh.Name)
			if c.bad || len(c.src) != 0 || uid != userID || sh.Slot >= 64 || (hasShelf && sh.Slot <= lastShelfSlot) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid shelf", ErrCorrupt)
			}
			if err := sh.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid shelf: %v", ErrCorrupt, err)
			}
			norm := normalizeName(sh.Name)
			for i := range int(sh.Slot) {
				if shelfNames[i] != "" && shelfNames[i] == norm {
					return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 duplicate shelf name", ErrCorrupt)
				}
			}
			shelfNames[sh.Slot] = norm
			if lib.shelves == nil {
				lib.shelves = make(map[uint8]model.UserShelf)
			}
			lib.shelves[sh.Slot] = sh
			lastShelfSlot = sh.Slot
			hasShelf = true

		case opSmartShelf:
			var uid uint32
			var sh model.SmartShelf
			c.smartShelf(&uid, &sh, true)
			if c.bad || len(c.src) != 0 || uid != userID || sh.ID == 0 || sh.ID <= lastSmartID || sh.ID > smartShelfNext {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid smart shelf", ErrCorrupt)
			}
			if len(lib.smartShelves) >= model.MaxSmartShelves {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 too many smart shelves", ErrCorrupt)
			}
			if err := sh.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid smart shelf: %v", ErrCorrupt, err)
			}
			norm := normalizeName(sh.Name)
			for i := range lib.smartShelves {
				if normalizeName(lib.smartShelves[i].Name) == norm {
					return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 duplicate smart shelf name", ErrCorrupt)
				}
			}
			lib.smartShelves = append(lib.smartShelves, sh)
			lastSmartID = sh.ID

		case opImportJob:
			if seenJobs >= jobCount {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 too many import jobs", ErrCorrupt)
			}
			var j model.ImportJob
			c.fieldsUnique(&j.ID, &j.UserID, (*uint8)(&j.Source), (*uint8)(&j.Status), &j.TotalRows, &j.MatchedRows,
				&j.NeedsReviewRows, &j.SkippedRows, &j.ErrorText, &j.CreatedAt, &j.CompletedAt, &j.SkippedLegacyCols)
			if c.bad || len(c.src) != 0 || j.UserID != userID || j.ID == 0 || j.ID <= lastJobID || ((enforceBounds || maxJobID != 0) && j.ID > maxJobID) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid import job", ErrCorrupt)
			}
			if err := j.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid import job: %v", ErrCorrupt, err)
			}
			lib.jobs = append(lib.jobs, j)
			if j.Status == model.ImportPending || j.Status == model.ImportRunning {
				decodedActiveImports++
			}
			lastJobID = j.ID
			seenJobs++

		case opImportRow:
			var row model.ImportRow
			c.fieldsUnique(&row.JobID, &row.RowIndex, &row.UserID, (*uint8)(&row.Status), &row.RawTitle, &row.RawAuthor, &row.RawISBN,
				&row.RawFormat, &row.RawStatus, &row.RawJSON, &row.ResolvedWorkID, &row.ResolvedEditionID)
			if c.bad || len(c.src) != 0 || row.UserID != userID {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid import row", ErrCorrupt)
			}
			if hasRow && (row.JobID < lastRowJobID || (row.JobID == lastRowJobID && row.RowIndex <= lastRowIndex)) {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 out-of-order or duplicate import row", ErrCorrupt)
			}
			if err := row.Validate(); err != nil {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid import row: %v", ErrCorrupt, err)
			}
			if _, found := lib.jobIndex(row.JobID); !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan import row job %d", ErrCorrupt, row.JobID)
			}
			if row.ResolvedWorkID != 0 && checkCatalog != nil {
				if err := checkCatalog(row.ResolvedWorkID, row.ResolvedEditionID); err != nil {
					return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 import row catalog ref: %v", ErrCorrupt, err)
				}
			}
			if lib.rows == nil {
				lib.rows = make(map[uint32]map[uint32]model.ImportRow)
			}
			rowMap := lib.rows[row.JobID]
			if rowMap == nil {
				rowMap = make(map[uint32]model.ImportRow)
				lib.rows[row.JobID] = rowMap
			}
			rowMap[row.RowIndex] = row
			lastRowJobID = row.JobID
			lastRowIndex = row.RowIndex
			hasRow = true

		case opReadThroughTranslator:
			var uid, id uint32
			var text string
			c.fieldsUnique(&uid, &id, &text)
			if c.bad || len(c.src) != 0 || uid != userID || id == 0 || id <= lastTranslatorID || strings.TrimSpace(text) == "" || len(text) > model.MaxTranslatorBytes {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 invalid read translator", ErrCorrupt)
			}
			if _, found := lib.readIndex(id); !found {
				return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 orphan read translator %d", ErrCorrupt, id)
			}
			if lib.readTranslators == nil {
				lib.readTranslators = make(map[uint32]string)
			}
			lib.readTranslators[id] = text
			lastTranslatorID = id

		default:
			return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 unexpected op %d", ErrCorrupt, op)
		}
	}

	if seenBooks != bookCount || seenReads != readCount || seenLogs != logCount || seenJobs != jobCount {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 count mismatch", ErrCorrupt)
	}
	if decodedActiveImports != activeImportCount {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 activeImportCount mismatch", ErrCorrupt)
	}

	var trailer [crcSize]byte
	if _, err := io.ReadFull(br, trailer[:]); err != nil {
		return nil, userGenDesc{}, wrapReadCorrupt("PZU1 checksum trailer", err)
	}
	gotCRC := sum.Sum32()
	wantCRC := byteOrder.Uint32(trailer[:])
	if gotCRC != wantCRC {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 checksum mismatch", ErrCorrupt)
	}
	if expectedDesc != nil && gotCRC != expectedDesc.crc32 {
		return nil, userGenDesc{}, fmt.Errorf("%w: PZU1 descriptor checksum mismatch", ErrCorrupt)
	}
	desc.crc32 = gotCRC
	return lib, desc, nil
}
