package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	searchIdxMagic   = "PZX1"
	searchIdxVersion = uint32(1)
	searchIdxHeader  = 112
	searchIdxFile    = "search.idx"

	skipElemBytes       = 8
	vocabElemBytes      = 16
	eytzElemBytes       = 12
	highDFIdxElemBytes  = 12
	highDFElemBytes     = 4
	exactTitleElemBytes = 12
	idxIOBufSize        = 64 << 10
)

type searchIdxMeta struct {
	snapshotLSN     uint64
	workCount       uint32
	editionCount    uint32
	baseDocs        uint32
	snapshotCRC     uint32
	snapshotSize    uint64
	postingsLen     uint64
	skipsCount      uint64
	vocabCount      uint64
	vocabBytesLen   uint64
	eytzCount       uint64
	highDFIdxCount  uint64
	highDFCount     uint64
	exactTitleCount uint64
}

func (m searchIdxMeta) encode(dst *[searchIdxHeader]byte) {
	copy(dst[0:4], searchIdxMagic)
	byteOrder.PutUint32(dst[4:8], searchIdxVersion)
	byteOrder.PutUint64(dst[8:16], m.snapshotLSN)
	byteOrder.PutUint32(dst[16:20], m.workCount)
	byteOrder.PutUint32(dst[20:24], m.editionCount)
	byteOrder.PutUint32(dst[24:28], m.baseDocs)
	byteOrder.PutUint32(dst[28:32], m.snapshotCRC)
	byteOrder.PutUint64(dst[32:40], m.snapshotSize)
	byteOrder.PutUint64(dst[40:48], m.postingsLen)
	byteOrder.PutUint64(dst[48:56], m.skipsCount)
	byteOrder.PutUint64(dst[56:64], m.vocabCount)
	byteOrder.PutUint64(dst[64:72], m.vocabBytesLen)
	byteOrder.PutUint64(dst[72:80], m.eytzCount)
	byteOrder.PutUint64(dst[80:88], m.highDFIdxCount)
	byteOrder.PutUint64(dst[88:96], m.highDFCount)
	byteOrder.PutUint64(dst[96:104], m.exactTitleCount)
	byteOrder.PutUint64(dst[104:112], 0)
}

func decodeSearchIdxMeta(src *[searchIdxHeader]byte) (searchIdxMeta, bool) {
	if string(src[0:4]) != searchIdxMagic ||
		byteOrder.Uint32(src[4:8]) != searchIdxVersion ||
		byteOrder.Uint64(src[104:112]) != 0 {
		return searchIdxMeta{}, false
	}
	return searchIdxMeta{
		snapshotLSN:     byteOrder.Uint64(src[8:16]),
		workCount:       byteOrder.Uint32(src[16:20]),
		editionCount:    byteOrder.Uint32(src[20:24]),
		baseDocs:        byteOrder.Uint32(src[24:28]),
		snapshotCRC:     byteOrder.Uint32(src[28:32]),
		snapshotSize:    byteOrder.Uint64(src[32:40]),
		postingsLen:     byteOrder.Uint64(src[40:48]),
		skipsCount:      byteOrder.Uint64(src[48:56]),
		vocabCount:      byteOrder.Uint64(src[56:64]),
		vocabBytesLen:   byteOrder.Uint64(src[64:72]),
		eytzCount:       byteOrder.Uint64(src[72:80]),
		highDFIdxCount:  byteOrder.Uint64(src[80:88]),
		highDFCount:     byteOrder.Uint64(src[88:96]),
		exactTitleCount: byteOrder.Uint64(src[96:104]),
	}, true
}

func checkedSectionBytes(count, elemBytes uint64) (uint64, bool) {
	if count > uint64(math.MaxInt) || elemBytes == 0 {
		return 0, false
	}
	if count > uint64(math.MaxInt64)/elemBytes {
		return 0, false
	}
	return count * elemBytes, true
}

func (m searchIdxMeta) bodyBytes() (int64, bool) {
	if m.postingsLen > uint64(math.MaxUint32) || m.vocabBytesLen > uint64(math.MaxUint32) {
		return 0, false
	}
	parts := []struct{ count, elem uint64 }{
		{m.postingsLen, 1},
		{m.skipsCount, skipElemBytes},
		{m.vocabCount, vocabElemBytes},
		{m.vocabBytesLen, 1},
		{m.eytzCount, eytzElemBytes},
		{m.highDFIdxCount, highDFIdxElemBytes},
		{m.highDFCount, highDFElemBytes},
		{m.exactTitleCount, exactTitleElemBytes},
	}
	var total uint64
	for _, p := range parts {
		sz, ok := checkedSectionBytes(p.count, p.elem)
		if !ok || total > uint64(math.MaxInt64)-sz {
			return 0, false
		}
		total += sz
	}
	return int64(total), true
}

type idxWriter struct {
	bw  *bufio.Writer
	sum hash.Hash32
	buf []byte
	err error
}

func (w *idxWriter) write(p []byte) {
	if w.err != nil || len(p) == 0 {
		return
	}
	_, w.err = w.bw.Write(p)
	if w.err == nil {
		_, _ = w.sum.Write(p)
	}
}

func (w *idxWriter) flushBuf(n int) {
	w.write(w.buf[:n])
}

func cleanupSearchSidecarTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".search.idx-") && strings.HasSuffix(name, ".tmp") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// saveSearchSidecar atomically persists the immutable base search index bound to
// (snapshotLSN, snapshotSize, snapshotCRC, workCount, editionCount). Callers
// must pass a base index with baseDocs == workCount and deltaDocs == 0; it
// never acquires walMu, catalogMu, or searchMu so writers are never stalled.
func (s *Store) saveSearchSidecar(snapshotLSN, snapshotSize uint64, snapshotCRC, workCount, editionCount uint32, x searchIndex) error {
	if snapshotLSN == 0 || snapshotSize == 0 || x.baseDocs != workCount {
		return nil
	}
	s.searchIdxMu.Lock()
	defer s.searchIdxMu.Unlock()
	return writeSearchSidecar(s.dir, snapshotLSN, snapshotSize, snapshotCRC, workCount, editionCount, x)
}

func writeSearchSidecar(dir string, snapshotLSN, snapshotSize uint64, snapshotCRC, workCount, editionCount uint32, x searchIndex) error {
	tmpFile, err := os.CreateTemp(dir, ".search.idx-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		return err
	}

	w := idxWriter{
		bw:  bufio.NewWriterSize(tmpFile, idxIOBufSize),
		sum: crc32.NewIEEE(),
		buf: make([]byte, idxIOBufSize),
	}
	meta := searchIdxMeta{
		snapshotLSN:     snapshotLSN,
		workCount:       workCount,
		editionCount:    editionCount,
		baseDocs:        x.baseDocs,
		snapshotCRC:     snapshotCRC,
		snapshotSize:    snapshotSize,
		postingsLen:     uint64(len(x.basePostings)),
		skipsCount:      uint64(len(x.baseSkips)),
		vocabCount:      uint64(len(x.baseVocab)),
		vocabBytesLen:   uint64(len(x.baseVocabBytes)),
		eytzCount:       uint64(len(x.baseEytz)),
		highDFIdxCount:  uint64(len(x.baseHighDFIdx)),
		highDFCount:     uint64(len(x.baseHighDF)),
		exactTitleCount: uint64(len(x.baseExactTitle)),
	}
	var hdr [searchIdxHeader]byte
	meta.encode(&hdr)
	w.write(hdr[:])

	// 1. basePostings
	w.write(x.basePostings)

	// 2. baseSkips
	writeSlice(&w, x.baseSkips, skipElemBytes, func(dst []byte, v postSkip) {
		byteOrder.PutUint32(dst[0:4], v.off)
		byteOrder.PutUint32(dst[4:8], v.id)
	})

	// 3. baseVocab
	writeSlice(&w, x.baseVocab, vocabElemBytes, func(dst []byte, v vocabEntry) {
		byteOrder.PutUint32(dst[0:4], v.termOff)
		byteOrder.PutUint32(dst[4:8], v.postOff)
		byteOrder.PutUint32(dst[8:12], v.docCount)
		byteOrder.PutUint16(dst[12:14], v.termLen)
		byteOrder.PutUint16(dst[14:16], 0)
	})

	// 4. baseVocabBytes
	w.write(x.baseVocabBytes)

	// 5. baseEytz
	writeSlice(&w, x.baseEytz, eytzElemBytes, func(dst []byte, v eytzEntry) {
		byteOrder.PutUint32(dst[0:4], v.termOff)
		byteOrder.PutUint32(dst[4:8], v.baseIdx)
		byteOrder.PutUint16(dst[8:10], v.termLen)
		byteOrder.PutUint16(dst[10:12], 0)
	})

	// 6. baseHighDFIdx
	writeSlice(&w, x.baseHighDFIdx, highDFIdxElemBytes, func(dst []byte, v highDFEntry) {
		byteOrder.PutUint32(dst[0:4], v.vocabIdx)
		byteOrder.PutUint32(dst[4:8], v.off)
		byteOrder.PutUint16(dst[8:10], v.n)
		byteOrder.PutUint16(dst[10:12], 0)
	})

	// 7. baseHighDF
	writeSlice(&w, x.baseHighDF, highDFElemBytes, func(dst []byte, v uint32) {
		byteOrder.PutUint32(dst[0:4], v)
	})

	// 8. baseExactTitle
	writeSlice(&w, x.baseExactTitle, exactTitleElemBytes, func(dst []byte, v titleHashEntry) {
		byteOrder.PutUint64(dst[0:8], v.hash)
		byteOrder.PutUint32(dst[8:12], v.workID)
	})

	if w.err != nil {
		_ = tmpFile.Close()
		return w.err
	}
	var trailer [crcSize]byte
	binary.LittleEndian.PutUint32(trailer[:], w.sum.Sum32())
	if _, err := w.bw.Write(trailer[:]); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := w.bw.Flush(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := errors.Join(tmpFile.Sync(), tmpFile.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, searchIdxFile)); err != nil {
		return err
	}
	cleanup = false
	return syncDir(dir)
}

func writeSlice[T any](w *idxWriter, items []T, elemBytes int, enc func([]byte, T)) {
	if w.err != nil || len(items) == 0 {
		return
	}
	perChunk := len(w.buf) / elemBytes
	for i := 0; i < len(items) && w.err == nil; {
		n := min(perChunk, len(items)-i)
		for j := range n {
			enc(w.buf[j*elemBytes:(j+1)*elemBytes], items[i+j])
		}
		w.flushBuf(n * elemBytes)
		i += n
	}
}

func readSlice[T any](r io.Reader, scratch []byte, count uint64, elemBytes int, dec func([]byte) T) ([]T, error) {
	if count == 0 {
		return nil, nil
	}
	out := make([]T, int(count))
	perChunk := len(scratch) / elemBytes
	for i := 0; i < len(out); {
		n := min(perChunk, len(out)-i)
		chunk := scratch[:n*elemBytes]
		if _, err := io.ReadFull(r, chunk); err != nil {
			return nil, err
		}
		for j := range n {
			out[i+j] = dec(chunk[j*elemBytes : (j+1)*elemBytes])
		}
		i += n
	}
	return out, nil
}

func validateSidecarIntegrity(x *searchIndex) bool {
	if err := x.verify(); err != nil {
		return false
	}
	if len(x.baseVocab) == 0 {
		if len(x.basePostings) != 0 || len(x.baseSkips) != 0 || len(x.baseHighDFIdx) != 0 || len(x.baseHighDF) != 0 {
			return false
		}
	}
	// Validate every posting list's varints, docID bounds, docCount, and skip alignment.
	skipIdx := 0
	for i, ve := range x.baseVocab {
		if ve.docCount == 0 {
			return false
		}
		raw := x.posting(i)
		if len(raw) == 0 {
			return false
		}
		baseOff := ve.postOff
		pos := 0
		var prev, count uint32
		for pos < len(raw) {
			if count != 0 && count%postingSkipStride == 0 {
				if skipIdx >= len(x.baseSkips) {
					return false
				}
				sk := x.baseSkips[skipIdx]
				if sk.off != baseOff+uint32(pos) || sk.id != prev {
					return false
				}
				skipIdx++
			}
			delta, n := binary.Uvarint(raw[pos:])
			if n <= 0 || delta == 0 {
				return false
			}
			nextID := uint64(prev) + delta
			if nextID > uint64(x.baseDocs) {
				return false
			}
			prev = uint32(nextID)
			pos += n
			count++
		}
		if count != ve.docCount {
			return false
		}
	}
	if skipIdx != len(x.baseSkips) {
		return false
	}
	// Validate exact-title entries.
	for _, entry := range x.baseExactTitle {
		if entry.workID == 0 || entry.workID > x.baseDocs {
			return false
		}
	}
	// Validate high-DF cardinalities and docID bounds.
	for _, entry := range x.baseHighDFIdx {
		if entry.n == 0 || entry.n > highDFTopK {
			return false
		}
		if x.baseVocab[entry.vocabIdx].docCount <= highDFThreshold {
			return false
		}
		seenZero := false
		for _, id := range x.baseHighDF[entry.off : entry.off+uint32(entry.n)] {
			if id == 0 {
				seenZero = true
				continue
			}
			if seenZero || id > x.baseDocs {
				return false
			}
		}
	}
	return true
}

// loadSearchSidecar loads and strictly verifies the disposable search.idx
// sidecar bound to (snapshotLSN, snapshotSize, snapshotCRC, workCount, editionCount).
// Any missing, stale, or corrupt sidecar returns (searchIndex{}, false) so
// Store.Open falls back silently to rebuildSearch().
func loadSearchSidecar(dir string, snapshotLSN, snapshotSize uint64, snapshotCRC, workCount, editionCount uint32) (searchIndex, bool) {
	if snapshotLSN == 0 || snapshotSize == 0 {
		return searchIndex{}, false
	}
	f, err := os.Open(filepath.Join(dir, searchIdxFile))
	if err != nil {
		return searchIndex{}, false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < searchIdxHeader+crcSize {
		return searchIndex{}, false
	}

	br := bufio.NewReaderSize(f, idxIOBufSize)
	sum := crc32.NewIEEE()
	tr := io.TeeReader(br, sum)

	var hdr [searchIdxHeader]byte
	if _, err := io.ReadFull(tr, hdr[:]); err != nil {
		return searchIndex{}, false
	}
	meta, ok := decodeSearchIdxMeta(&hdr)
	if !ok {
		return searchIndex{}, false
	}
	if meta.snapshotLSN != snapshotLSN ||
		meta.snapshotSize != snapshotSize ||
		meta.snapshotCRC != snapshotCRC ||
		meta.workCount != workCount ||
		meta.editionCount != editionCount ||
		meta.baseDocs != workCount {
		return searchIndex{}, false
	}
	bodySize, ok := meta.bodyBytes()
	if !ok || bodySize != info.Size()-searchIdxHeader-crcSize {
		return searchIndex{}, false
	}

	scratch := make([]byte, idxIOBufSize)
	var x searchIndex
	x.baseDocs = meta.baseDocs

	// 1. basePostings
	if meta.postingsLen > 0 {
		x.basePostings = make([]byte, int(meta.postingsLen))
		if _, err := io.ReadFull(tr, x.basePostings); err != nil {
			return searchIndex{}, false
		}
	}

	// 2. baseSkips
	x.baseSkips, err = readSlice(tr, scratch, meta.skipsCount, skipElemBytes, func(b []byte) postSkip {
		return postSkip{off: byteOrder.Uint32(b[0:4]), id: byteOrder.Uint32(b[4:8])}
	})
	if err != nil {
		return searchIndex{}, false
	}

	// 3. baseVocab
	x.baseVocab, err = readSlice(tr, scratch, meta.vocabCount, vocabElemBytes, func(b []byte) vocabEntry {
		return vocabEntry{
			termOff:  byteOrder.Uint32(b[0:4]),
			postOff:  byteOrder.Uint32(b[4:8]),
			docCount: byteOrder.Uint32(b[8:12]),
			termLen:  byteOrder.Uint16(b[12:14]),
		}
	})
	if err != nil {
		return searchIndex{}, false
	}

	// 4. baseVocabBytes
	if meta.vocabBytesLen > 0 {
		x.baseVocabBytes = make([]byte, int(meta.vocabBytesLen))
		if _, err := io.ReadFull(tr, x.baseVocabBytes); err != nil {
			return searchIndex{}, false
		}
	}

	// 5. baseEytz
	x.baseEytz, err = readSlice(tr, scratch, meta.eytzCount, eytzElemBytes, func(b []byte) eytzEntry {
		return eytzEntry{
			termOff: byteOrder.Uint32(b[0:4]),
			baseIdx: byteOrder.Uint32(b[4:8]),
			termLen: byteOrder.Uint16(b[8:10]),
		}
	})
	if err != nil {
		return searchIndex{}, false
	}

	// 6. baseHighDFIdx
	x.baseHighDFIdx, err = readSlice(tr, scratch, meta.highDFIdxCount, highDFIdxElemBytes, func(b []byte) highDFEntry {
		return highDFEntry{
			vocabIdx: byteOrder.Uint32(b[0:4]),
			off:      byteOrder.Uint32(b[4:8]),
			n:        byteOrder.Uint16(b[8:10]),
		}
	})
	if err != nil {
		return searchIndex{}, false
	}

	// 7. baseHighDF
	x.baseHighDF, err = readSlice(tr, scratch, meta.highDFCount, highDFElemBytes, func(b []byte) uint32 {
		return byteOrder.Uint32(b[0:4])
	})
	if err != nil {
		return searchIndex{}, false
	}

	// 8. baseExactTitle
	x.baseExactTitle, err = readSlice(tr, scratch, meta.exactTitleCount, exactTitleElemBytes, func(b []byte) titleHashEntry {
		return titleHashEntry{
			hash:   byteOrder.Uint64(b[0:8]),
			workID: byteOrder.Uint32(b[8:12]),
		}
	})
	if err != nil {
		return searchIndex{}, false
	}

	var trailer [crcSize]byte
	if _, err := io.ReadFull(br, trailer[:]); err != nil {
		return searchIndex{}, false
	}
	if sum.Sum32() != byteOrder.Uint32(trailer[:]) {
		return searchIndex{}, false
	}

	if !validateSidecarIntegrity(&x) {
		return searchIndex{}, false
	}

	x.indexTitleHashes()
	x.deltaAdd = make(map[string][]uint32)
	x.deltaExactTitle = make(map[uint64][]uint32)
	x.overridden = make(map[uint32]struct{})
	return x, true
}

func (s *Store) markReplayDirty(id uint32) {
	if s.replayDirty == nil {
		return
	}
	if len(s.replayDirty) >= searchDeltaLimit {
		s.replayDirty = nil
		s.replayOverflow = true
		return
	}
	s.replayDirty[id] = struct{}{}
}

func (s *Store) applyReplaySearchDirty() {
	dirty := s.replayDirty
	s.replayDirty = nil
	if len(dirty) == 0 {
		return
	}
	ids := slices.Sorted(maps.Keys(dirty))
	x := &s.search
	for _, id := range ids {
		if !exists(id, len(s.works)) || s.works[id].isScrubbed() || s.workOwners[id] != 0 {
			continue
		}
		if id <= x.baseDocs {
			x.overridden[id] = struct{}{}
		}
		x.deltaDocs++
		doc := s.searchDoc(id)
		for _, h := range doc.titles {
			x.deltaExactTitle[h] = append(x.deltaExactTitle[h], id)
		}
		for _, term := range doc.terms {
			x.add(term, id)
		}
	}
}
