package olarchive

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"
)

// Reader provides lock-free, read-only (O_RDONLY) access to an ol-archive.bin file.
// All lookup methods issue pread (os.File.ReadAt) calls directly and are safe for
// heavy concurrent use without external synchronization.
type Reader struct {
	f      *os.File
	header Header
	stats  Stats

	// Tiny in-RAM sparse fence pointers (first key of each 4 KiB index page).
	workFences    []uint32
	isbnFences    []uint64
	editionFences []uint32
	vocabFences   []string

	flatePool sync.Pool
}

// Open opens an archive read-only, validates the header, and scans only the first key
// of each 4 KiB index page to populate sparse in-RAM fence pointers.
func Open(path string) (*Reader, error) {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() < HeaderBytes {
		return nil, fmt.Errorf("%w: file too small (%d bytes)", ErrCorrupt, fi.Size())
	}

	var hdrBuf [HeaderBytes]byte
	if _, err := f.ReadAt(hdrBuf[:], 0); err != nil {
		return nil, err
	}
	h, err := decodeHeader(hdrBuf[:])
	if err != nil {
		return nil, err
	}
	if h.FileSize != uint64(fi.Size()) {
		return nil, fmt.Errorf("%w: file size mismatch (actual %d, header %d)", ErrCorrupt, fi.Size(), h.FileSize)
	}
	if err := validateSectionBounds(h); err != nil {
		return nil, err
	}

	r := &Reader{
		f:      f,
		header: h,
		stats: Stats{
			Header:            h,
			WorksIndexPages:   pageCount(h.WorksIndex.Length),
			ISBNIndexPages:    pageCount(h.ISBNIndex.Length),
			EditionIndexPages: pageCount(h.EditionIndex.Length),
			ColdVocabPages:    pageCount(h.ColdVocab.Length),
		},
	}

	if err := r.loadFences(); err != nil {
		return nil, err
	}

	ok = true
	return r, nil
}

// Close closes the underlying archive file descriptor.
func (r *Reader) Close() error {
	if r == nil || r.f == nil {
		return nil
	}
	return r.f.Close()
}

// Header returns the parsed archive header.
func (r *Reader) Header() Header {
	return r.header
}

// Stats returns the archive metadata and page counts.
func (r *Reader) Stats() Stats {
	return r.stats
}

func validateSectionBounds(h Header) error {
	sections := []struct {
		name  string
		s     SectionDesc
		paged bool
	}{
		{"WorksData", h.WorksData, false},
		{"WorksIndex", h.WorksIndex, true},
		{"ISBNIndex", h.ISBNIndex, true},
		{"EditionIndex", h.EditionIndex, true},
		{"ColdPostings", h.ColdPostings, false},
		{"ColdVocab", h.ColdVocab, true},
	}
	for _, sc := range sections {
		if sc.s.Offset%PageBytes != 0 {
			return fmt.Errorf("%w: section %s offset %d not 4K-aligned", ErrCorrupt, sc.name, sc.s.Offset)
		}
		if sc.s.Offset > h.FileSize || sc.s.Length > h.FileSize-sc.s.Offset {
			return fmt.Errorf("%w: section %s out of bounds", ErrCorrupt, sc.name)
		}
		if sc.paged && sc.s.Length%PageBytes != 0 {
			return fmt.Errorf("%w: paged section %s length %d not multiple of 4K", ErrCorrupt, sc.name, sc.s.Length)
		}
	}
	return nil
}

func (r *Reader) loadFences() error {
	const fenceBufBytes = 256 * 1024
	var page [PageBytes]byte

	// Works index: stream-verify every page CRC, entry count, and monotonic boundary keys.
	if n := pageCount(r.header.WorksIndex.Length); n > 0 {
		r.workFences = make([]uint32, n)
		br := bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.WorksIndex.Offset), int64(r.header.WorksIndex.Length)), fenceBufBytes)
		var prevLast uint32
		for i := range n {
			if _, err := io.ReadFull(br, page[:]); err != nil {
				return fmt.Errorf("%w: read works page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRC(&page); err != nil {
				return fmt.Errorf("works index page %d: %w", i, err)
			}
			cnt := int(binary.LittleEndian.Uint16(page[0:2]))
			if cnt <= 0 || cnt > worksPerPage {
				return fmt.Errorf("%w: invalid works index page %d count %d", ErrCorrupt, i, cnt)
			}
			firstKey := binary.LittleEndian.Uint32(page[pageHeaderBytes : pageHeaderBytes+4])
			lastOff := pageHeaderBytes + (cnt-1)*workIdxEntryBytes
			lastKey := binary.LittleEndian.Uint32(page[lastOff : lastOff+4])
			if i > 0 && firstKey <= prevLast {
				return fmt.Errorf("%w: works index page %d not strictly ascending (%d after %d)", ErrCorrupt, i, firstKey, prevLast)
			}
			if lastKey < firstKey {
				return fmt.Errorf("%w: works index page %d unsorted keys (%d < %d)", ErrCorrupt, i, lastKey, firstKey)
			}
			r.workFences[i] = firstKey
			prevLast = lastKey
		}
	}

	// ISBN index: stream-verify every page CRC, entry count, and monotonic boundary keys.
	if n := pageCount(r.header.ISBNIndex.Length); n > 0 {
		r.isbnFences = make([]uint64, n)
		br := bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.ISBNIndex.Offset), int64(r.header.ISBNIndex.Length)), fenceBufBytes)
		var prevLast uint64
		for i := range n {
			if _, err := io.ReadFull(br, page[:]); err != nil {
				return fmt.Errorf("%w: read isbn page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRC(&page); err != nil {
				return fmt.Errorf("isbn index page %d: %w", i, err)
			}
			cnt := int(binary.LittleEndian.Uint16(page[0:2]))
			if cnt <= 0 || cnt > isbnsPerPage {
				return fmt.Errorf("%w: invalid isbn index page %d count %d", ErrCorrupt, i, cnt)
			}
			firstKey := binary.LittleEndian.Uint64(page[pageHeaderBytes : pageHeaderBytes+8])
			lastOff := pageHeaderBytes + (cnt-1)*isbnIdxEntryBytes
			lastKey := binary.LittleEndian.Uint64(page[lastOff : lastOff+8])
			if i > 0 && firstKey <= prevLast {
				return fmt.Errorf("%w: isbn index page %d not strictly ascending", ErrCorrupt, i)
			}
			if lastKey < firstKey {
				return fmt.Errorf("%w: isbn index page %d unsorted keys", ErrCorrupt, i)
			}
			r.isbnFences[i] = firstKey
			prevLast = lastKey
		}
	}

	// Edition index: stream-verify every page CRC, entry count, and monotonic boundary keys.
	if n := pageCount(r.header.EditionIndex.Length); n > 0 {
		r.editionFences = make([]uint32, n)
		br := bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.EditionIndex.Offset), int64(r.header.EditionIndex.Length)), fenceBufBytes)
		var prevLast uint32
		for i := range n {
			if _, err := io.ReadFull(br, page[:]); err != nil {
				return fmt.Errorf("%w: read edition page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRC(&page); err != nil {
				return fmt.Errorf("edition index page %d: %w", i, err)
			}
			cnt := int(binary.LittleEndian.Uint16(page[0:2]))
			if cnt <= 0 || cnt > editionsPerPage {
				return fmt.Errorf("%w: invalid edition index page %d count %d", ErrCorrupt, i, cnt)
			}
			firstKey := binary.LittleEndian.Uint32(page[pageHeaderBytes : pageHeaderBytes+4])
			lastOff := pageHeaderBytes + (cnt-1)*editionIdxEntryBytes
			lastKey := binary.LittleEndian.Uint32(page[lastOff : lastOff+4])
			if i > 0 && firstKey <= prevLast {
				return fmt.Errorf("%w: edition index page %d not strictly ascending (%d after %d)", ErrCorrupt, i, firstKey, prevLast)
			}
			if lastKey < firstKey {
				return fmt.Errorf("%w: edition index page %d unsorted keys (%d < %d)", ErrCorrupt, i, lastKey, firstKey)
			}
			r.editionFences[i] = firstKey
			prevLast = lastKey
		}
	}

	// Cold vocab: stream-verify every page CRC, entry count, and monotonic boundary terms.
	if r.header.HasColdIndex() {
		if n := pageCount(r.header.ColdVocab.Length); n > 0 {
			r.vocabFences = make([]string, n)
			br := bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.ColdVocab.Offset), int64(r.header.ColdVocab.Length)), fenceBufBytes)
			var prevLast string
			for i := range n {
				if _, err := io.ReadFull(br, page[:]); err != nil {
					return fmt.Errorf("%w: read vocab page %d: %v", ErrCorrupt, i, err)
				}
				if err := verifyPageCRC(&page); err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				cnt := int(binary.LittleEndian.Uint16(page[0:2]))
				if cnt <= 0 {
					return fmt.Errorf("%w: empty vocab page %d", ErrCorrupt, i)
				}
				firstTerm, _, _, _, err := readVocabEntryAt(&page, 0)
				if err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				lastTerm, _, _, _, err := readVocabEntryAt(&page, cnt-1)
				if err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				ft := string(firstTerm)
				lt := string(lastTerm)
				if i > 0 && ft <= prevLast {
					return fmt.Errorf("%w: vocab page %d not strictly ascending (%q after %q)", ErrCorrupt, i, ft, prevLast)
				}
				if lt < ft {
					return fmt.Errorf("%w: vocab page %d unsorted terms (%q < %q)", ErrCorrupt, i, lt, ft)
				}
				r.vocabFences[i] = ft
				prevLast = lt
			}
		}
	}
	return nil
}

func (r *Reader) readVerifiedPage(secOffset uint64, pageIdx int, dst *[PageBytes]byte) error {
	off := int64(secOffset) + int64(pageIdx)*PageBytes
	if _, err := r.f.ReadAt(dst[:], off); err != nil {
		return fmt.Errorf("%w: read page %d: %v", ErrCorrupt, pageIdx, err)
	}
	return verifyPageCRC(dst)
}

func verifyPageCRC(page *[PageBytes]byte) error {
	want := binary.LittleEndian.Uint32(page[PageBytes-pageTrailerBytes:])
	got := crc32.ChecksumIEEE(page[:PageBytes-pageTrailerBytes])
	if want != got {
		return fmt.Errorf("%w: page CRC mismatch (got %08x, want %08x)", ErrCorrupt, got, want)
	}
	return nil
}

// LookupWork fetches a work and all of its editions by numeric Open Library work ID.
// Performs exactly 2 preads (1 index page + 1 compressed work block).
func (r *Reader) LookupWork(olWorkNum uint32) (WorkRecord, bool, error) {
	if olWorkNum == 0 || len(r.workFences) == 0 || olWorkNum < r.workFences[0] {
		return WorkRecord{}, false, nil
	}
	pageIdx := sort.Search(len(r.workFences), func(i int) bool {
		return r.workFences[i] > olWorkNum
	}) - 1

	var page [PageBytes]byte
	if err := r.readVerifiedPage(r.header.WorksIndex.Offset, pageIdx, &page); err != nil {
		return WorkRecord{}, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > worksPerPage {
		return WorkRecord{}, false, fmt.Errorf("%w: invalid works page entry count %d", ErrCorrupt, cnt)
	}

	idx := sort.Search(cnt, func(i int) bool {
		off := pageHeaderBytes + i*workIdxEntryBytes
		return binary.LittleEndian.Uint32(page[off:off+4]) >= olWorkNum
	})
	if idx >= cnt {
		return WorkRecord{}, false, nil
	}
	off := pageHeaderBytes + idx*workIdxEntryBytes
	foundKey := binary.LittleEndian.Uint32(page[off : off+4])
	if foundKey != olWorkNum {
		return WorkRecord{}, false, nil
	}
	inBlockIdx := binary.LittleEndian.Uint32(page[off+4 : off+8])
	blockOffset := binary.LittleEndian.Uint64(page[off+8 : off+16])
	blockLen := binary.LittleEndian.Uint32(page[off+16 : off+20])

	rec, err := r.readWorkFromBlock(blockOffset, blockLen, inBlockIdx)
	if err != nil {
		return WorkRecord{}, false, err
	}
	if rec.OLWorkNum != olWorkNum {
		return WorkRecord{}, false, fmt.Errorf("%w: work record key mismatch (got %d, want %d)", ErrCorrupt, rec.OLWorkNum, olWorkNum)
	}
	return rec, true, nil
}

func (r *Reader) readWorkFromBlock(blockOffset uint64, blockLen uint32, inBlockIdx uint32) (WorkRecord, error) {
	if blockLen < blockHeaderBytes+blockTrailerBytes {
		return WorkRecord{}, fmt.Errorf("%w: work block too short (%d bytes)", ErrCorrupt, blockLen)
	}
	ws := r.header.WorksData
	if blockOffset < ws.Offset || blockOffset > ws.Offset+ws.Length || uint64(blockLen) > ws.Offset+ws.Length-blockOffset {
		return WorkRecord{}, fmt.Errorf("%w: work block offset %d len %d out of bounds", ErrCorrupt, blockOffset, blockLen)
	}

	buf := make([]byte, blockLen)
	if _, err := r.f.ReadAt(buf, int64(blockOffset)); err != nil {
		return WorkRecord{}, fmt.Errorf("%w: read work block: %v", ErrCorrupt, err)
	}
	wantCRC := binary.LittleEndian.Uint32(buf[len(buf)-blockTrailerBytes:])
	body := buf[:len(buf)-blockTrailerBytes]
	gotCRC := crc32.ChecksumIEEE(body)
	if wantCRC != gotCRC {
		return WorkRecord{}, fmt.Errorf("%w: work block CRC mismatch (got %08x, want %08x)", ErrCorrupt, gotCRC, wantCRC)
	}

	uncompLen := binary.LittleEndian.Uint32(body[0:4])
	compLen := binary.LittleEndian.Uint32(body[4:8])
	flag := binary.LittleEndian.Uint32(body[8:12])
	payload := body[blockHeaderBytes:]
	if uint32(len(payload)) != compLen {
		return WorkRecord{}, fmt.Errorf("%w: work block length mismatch", ErrCorrupt)
	}

	var raw []byte
	switch flag {
	case blockFlagRaw:
		if uint32(len(payload)) != uncompLen {
			return WorkRecord{}, fmt.Errorf("%w: raw work block size mismatch", ErrCorrupt)
		}
		raw = payload
	case blockFlagFlate:
		var err error
		raw, err = r.inflateBlock(payload, uncompLen)
		if err != nil {
			return WorkRecord{}, err
		}
	default:
		return WorkRecord{}, fmt.Errorf("%w: unknown block compression flag %d", ErrCorrupt, flag)
	}

	recBytes, err := sliceBlockRecord(raw, inBlockIdx)
	if err != nil {
		return WorkRecord{}, err
	}
	return decodeWorkTLV(recBytes)
}

func (r *Reader) inflateBlock(payload []byte, uncompLen uint32) ([]byte, error) {
	var fr io.ReadCloser
	if pooled := r.flatePool.Get(); pooled != nil {
		fr = pooled.(io.ReadCloser)
		if err := fr.(flate.Resetter).Reset(bytes.NewReader(payload), nil); err != nil {
			_ = fr.Close()
			return nil, fmt.Errorf("%w: reset flate reader: %v", ErrCorrupt, err)
		}
	} else {
		fr = flate.NewReader(bytes.NewReader(payload))
	}
	defer r.flatePool.Put(fr)

	raw := make([]byte, uncompLen)
	if _, err := io.ReadFull(fr, raw); err != nil {
		return nil, fmt.Errorf("%w: inflate work block: %v", ErrCorrupt, err)
	}
	return raw, nil
}

func sliceBlockRecord(raw []byte, idx uint32) ([]byte, error) {
	if len(raw) < 8 {
		return nil, fmt.Errorf("%w: truncated block directory", ErrCorrupt)
	}
	recCount := binary.LittleEndian.Uint32(raw[0:4])
	if idx >= recCount {
		return nil, fmt.Errorf("%w: record index %d >= count %d", ErrCorrupt, idx, recCount)
	}
	dirEnd := uint64(4) + uint64(recCount+1)*4
	if dirEnd > uint64(len(raw)) {
		return nil, fmt.Errorf("%w: block directory out of bounds", ErrCorrupt)
	}
	start := binary.LittleEndian.Uint32(raw[4+idx*4 : 8+idx*4])
	end := binary.LittleEndian.Uint32(raw[8+idx*4 : 12+idx*4])
	if uint64(start) < dirEnd || end < start || uint64(end) > uint64(len(raw)) {
		return nil, fmt.Errorf("%w: invalid block record range [%d:%d]", ErrCorrupt, start, end)
	}
	return raw[start:end], nil
}

// ResolveISBN13 maps a canonical 13-digit ISBN to its owning (OLWorkNum, OLEditionNum)
// using a single 4 KiB pread.
func (r *Reader) ResolveISBN13(isbn13 uint64) (olWorkNum uint32, olEditionNum uint32, ok bool, err error) {
	if isbn13 == 0 || len(r.isbnFences) == 0 || isbn13 < r.isbnFences[0] {
		return 0, 0, false, nil
	}
	pageIdx := sort.Search(len(r.isbnFences), func(i int) bool {
		return r.isbnFences[i] > isbn13
	}) - 1

	var page [PageBytes]byte
	if err := r.readVerifiedPage(r.header.ISBNIndex.Offset, pageIdx, &page); err != nil {
		return 0, 0, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > isbnsPerPage {
		return 0, 0, false, fmt.Errorf("%w: invalid isbn page entry count %d", ErrCorrupt, cnt)
	}

	idx := sort.Search(cnt, func(i int) bool {
		off := pageHeaderBytes + i*isbnIdxEntryBytes
		return binary.LittleEndian.Uint64(page[off:off+8]) >= isbn13
	})
	if idx >= cnt {
		return 0, 0, false, nil
	}
	off := pageHeaderBytes + idx*isbnIdxEntryBytes
	if binary.LittleEndian.Uint64(page[off:off+8]) != isbn13 {
		return 0, 0, false, nil
	}
	return binary.LittleEndian.Uint32(page[off+8 : off+12]), binary.LittleEndian.Uint32(page[off+12 : off+16]), true, nil
}

// LookupISBN13 resolves an ISBN-13 and returns the owning WorkRecord and matched OLEditionNum.
// Performs 3 preads total (ISBN page + work index page + compressed work block).
func (r *Reader) LookupISBN13(isbn13 uint64) (WorkRecord, uint32, bool, error) {
	workNum, edNum, ok, err := r.ResolveISBN13(isbn13)
	if err != nil || !ok {
		return WorkRecord{}, 0, false, err
	}
	rec, found, err := r.LookupWork(workNum)
	if err != nil || !found {
		return WorkRecord{}, 0, false, err
	}
	return rec, edNum, true, nil
}

// ResolveEdition maps a numeric Open Library edition ID (/books/OL<N>M) to its owning OLWorkNum
// using a single 4 KiB pread.
func (r *Reader) ResolveEdition(olEditionNum uint32) (olWorkNum uint32, ok bool, err error) {
	if olEditionNum == 0 || len(r.editionFences) == 0 || olEditionNum < r.editionFences[0] {
		return 0, false, nil
	}
	pageIdx := sort.Search(len(r.editionFences), func(i int) bool {
		return r.editionFences[i] > olEditionNum
	}) - 1

	var page [PageBytes]byte
	if err := r.readVerifiedPage(r.header.EditionIndex.Offset, pageIdx, &page); err != nil {
		return 0, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > editionsPerPage {
		return 0, false, fmt.Errorf("%w: invalid edition page entry count %d", ErrCorrupt, cnt)
	}

	idx := sort.Search(cnt, func(i int) bool {
		off := pageHeaderBytes + i*editionIdxEntryBytes
		return binary.LittleEndian.Uint32(page[off:off+4]) >= olEditionNum
	})
	if idx >= cnt {
		return 0, false, nil
	}
	off := pageHeaderBytes + idx*editionIdxEntryBytes
	if binary.LittleEndian.Uint32(page[off:off+4]) != olEditionNum {
		return 0, false, nil
	}
	return binary.LittleEndian.Uint32(page[off+4 : off+8]), true, nil
}

// LookupEdition resolves an OLEditionNum and returns its owning WorkRecord.
// Performs 3 preads total (edition page + work index page + compressed work block).
func (r *Reader) LookupEdition(olEditionNum uint32) (WorkRecord, bool, error) {
	workNum, ok, err := r.ResolveEdition(olEditionNum)
	if err != nil || !ok {
		return WorkRecord{}, false, err
	}
	return r.LookupWork(workNum)
}

// Verify performs a complete streaming CRC32 and structural integrity check of an archive file.
func Verify(path string) (Stats, error) {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return Stats{}, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return Stats{}, err
	}
	if fi.Size() < HeaderBytes {
		return Stats{}, fmt.Errorf("%w: file too small", ErrCorrupt)
	}
	var hdrBuf [HeaderBytes]byte
	if _, err := f.ReadAt(hdrBuf[:], 0); err != nil {
		return Stats{}, err
	}
	h, err := decodeHeader(hdrBuf[:])
	if err != nil {
		return Stats{}, err
	}
	if h.FileSize != uint64(fi.Size()) {
		return Stats{}, fmt.Errorf("%w: file size mismatch", ErrCorrupt)
	}
	if err := validateSectionBounds(h); err != nil {
		return Stats{}, err
	}

	// Verify Section 1: WorksData blocks + section CRC32.
	blockRecCounts := make(map[uint64]uint32)
	var workBlocks uint64
	if h.WorksData.Length > 0 {
		h1 := crc32.NewIEEE()
		off := h.WorksData.Offset
		end := off + h.WorksData.Length
		var hdr [blockHeaderBytes]byte
		var tr [blockTrailerBytes]byte
		var countedWorks uint64
		for off < end {
			if end-off < blockHeaderBytes+blockTrailerBytes {
				return Stats{}, fmt.Errorf("%w: truncated block in WorksData", ErrCorrupt)
			}
			if _, err := f.ReadAt(hdr[:], int64(off)); err != nil {
				return Stats{}, err
			}
			uncompLen := binary.LittleEndian.Uint32(hdr[0:4])
			compLen := binary.LittleEndian.Uint32(hdr[4:8])
			flag := binary.LittleEndian.Uint32(hdr[8:12])
			blockLen := uint64(blockHeaderBytes) + uint64(compLen) + uint64(blockTrailerBytes)
			if blockLen > end-off {
				return Stats{}, fmt.Errorf("%w: work block extends past WorksData", ErrCorrupt)
			}
			payload := make([]byte, compLen)
			if _, err := f.ReadAt(payload, int64(off)+blockHeaderBytes); err != nil {
				return Stats{}, err
			}
			if _, err := f.ReadAt(tr[:], int64(off)+blockHeaderBytes+int64(compLen)); err != nil {
				return Stats{}, err
			}
			bcrc := crc32.NewIEEE()
			_, _ = bcrc.Write(hdr[:])
			_, _ = bcrc.Write(payload)
			if bcrc.Sum32() != binary.LittleEndian.Uint32(tr[:]) {
				return Stats{}, fmt.Errorf("%w: work block CRC mismatch at offset %d", ErrCorrupt, off)
			}
			var raw []byte
			switch flag {
			case blockFlagRaw:
				if uint32(len(payload)) != uncompLen {
					return Stats{}, fmt.Errorf("%w: raw block length mismatch at offset %d", ErrCorrupt, off)
				}
				raw = payload
			case blockFlagFlate:
				fr := flate.NewReader(bytes.NewReader(payload))
				raw = make([]byte, uncompLen)
				_, err := io.ReadFull(fr, raw)
				_ = fr.Close()
				if err != nil {
					return Stats{}, fmt.Errorf("%w: inflate block at offset %d: %v", ErrCorrupt, off, err)
				}
			default:
				return Stats{}, fmt.Errorf("%w: unknown block flag %d at offset %d", ErrCorrupt, flag, off)
			}
			if len(raw) < 8 {
				return Stats{}, fmt.Errorf("%w: short uncompressed block at offset %d", ErrCorrupt, off)
			}
			rc := binary.LittleEndian.Uint32(raw[0:4])
			blockRecCounts[off] = rc
			countedWorks += uint64(rc)
			workBlocks++

			_, _ = h1.Write(hdr[:])
			_, _ = h1.Write(payload)
			_, _ = h1.Write(tr[:])
			off += blockLen
		}
		if h1.Sum32() != h.WorksData.CRC32 {
			return Stats{}, fmt.Errorf("%w: WorksData section CRC mismatch", ErrCorrupt)
		}
		if countedWorks != h.WorkCount {
			return Stats{}, fmt.Errorf("%w: WorksData count %d != header %d", ErrCorrupt, countedWorks, h.WorkCount)
		}
	} else if h.WorkCount != 0 {
		return Stats{}, fmt.Errorf("%w: empty WorksData with nonzero WorkCount %d", ErrCorrupt, h.WorkCount)
	}

	if workBlocks != h.WorkBlockCount {
		return Stats{}, fmt.Errorf("%w: WorkBlockCount %d != header %d", ErrCorrupt, workBlocks, h.WorkBlockCount)
	}

	// Verify Section 2: WorksIndex.
	if err := verifyWorksIndex(f, h, blockRecCounts); err != nil {
		return Stats{}, err
	}
	// Verify Section 3: ISBNIndex.
	if err := verifyISBNIndex(f, h); err != nil {
		return Stats{}, err
	}
	// Verify Section 4: EditionIndex.
	if err := verifyEditionIndex(f, h); err != nil {
		return Stats{}, err
	}
	// Verify Section 5 (optional): ColdPostings + ColdVocab.
	if h.HasColdIndex() {
		if err := verifyColdSections(f, h); err != nil {
			return Stats{}, err
		}
	}

	return Stats{
		Header:            h,
		WorksIndexPages:   pageCount(h.WorksIndex.Length),
		ISBNIndexPages:    pageCount(h.ISBNIndex.Length),
		EditionIndexPages: pageCount(h.EditionIndex.Length),
		ColdVocabPages:    pageCount(h.ColdVocab.Length),
	}, nil
}

func verifyWorksIndex(f *os.File, h Header, blockRecCounts map[uint64]uint32) error {
	sec := h.WorksIndex
	if sec.Length == 0 {
		if h.WorkCount != 0 {
			return fmt.Errorf("%w: empty WorksIndex", ErrCorrupt)
		}
		return nil
	}
	pages := pageCount(sec.Length)
	sh := crc32.NewIEEE()
	var page [PageBytes]byte
	var prev uint32
	var total uint64
	for i := range pages {
		off := int64(sec.Offset) + int64(i)*PageBytes
		if _, err := f.ReadAt(page[:], off); err != nil {
			return err
		}
		if err := verifyPageCRC(&page); err != nil {
			return fmt.Errorf("WorksIndex page %d: %w", i, err)
		}
		_, _ = sh.Write(page[:])
		cnt := int(binary.LittleEndian.Uint16(page[0:2]))
		if cnt <= 0 || cnt > worksPerPage {
			return fmt.Errorf("%w: WorksIndex page %d bad count %d", ErrCorrupt, i, cnt)
		}
		for j := range cnt {
			eo := pageHeaderBytes + j*workIdxEntryBytes
			wk := binary.LittleEndian.Uint32(page[eo : eo+4])
			inIdx := binary.LittleEndian.Uint32(page[eo+4 : eo+8])
			bOff := binary.LittleEndian.Uint64(page[eo+8 : eo+16])
			if total > 0 && wk <= prev {
				return fmt.Errorf("%w: WorksIndex not strictly ascending (%d after %d)", ErrCorrupt, wk, prev)
			}
			rc, ok := blockRecCounts[bOff]
			if !ok || inIdx >= rc {
				return fmt.Errorf("%w: WorksIndex entry %d points to invalid block (%d, %d)", ErrCorrupt, wk, bOff, inIdx)
			}
			prev = wk
			total++
		}
	}
	if sh.Sum32() != sec.CRC32 {
		return fmt.Errorf("%w: WorksIndex section CRC mismatch", ErrCorrupt)
	}
	if total != h.WorkCount {
		return fmt.Errorf("%w: WorksIndex count %d != header %d", ErrCorrupt, total, h.WorkCount)
	}
	return nil
}

func verifyISBNIndex(f *os.File, h Header) error {
	sec := h.ISBNIndex
	if sec.Length == 0 {
		if h.ISBNCount != 0 {
			return fmt.Errorf("%w: empty ISBNIndex", ErrCorrupt)
		}
		return nil
	}
	pages := pageCount(sec.Length)
	sh := crc32.NewIEEE()
	var page [PageBytes]byte
	var prev uint64
	var total uint64
	for i := range pages {
		off := int64(sec.Offset) + int64(i)*PageBytes
		if _, err := f.ReadAt(page[:], off); err != nil {
			return err
		}
		if err := verifyPageCRC(&page); err != nil {
			return fmt.Errorf("ISBNIndex page %d: %w", i, err)
		}
		_, _ = sh.Write(page[:])
		cnt := int(binary.LittleEndian.Uint16(page[0:2]))
		if cnt <= 0 || cnt > isbnsPerPage {
			return fmt.Errorf("%w: ISBNIndex page %d bad count %d", ErrCorrupt, i, cnt)
		}
		for j := range cnt {
			eo := pageHeaderBytes + j*isbnIdxEntryBytes
			isbn := binary.LittleEndian.Uint64(page[eo : eo+8])
			if total > 0 && isbn <= prev {
				return fmt.Errorf("%w: ISBNIndex not strictly ascending", ErrCorrupt)
			}
			prev = isbn
			total++
		}
	}
	if sh.Sum32() != sec.CRC32 {
		return fmt.Errorf("%w: ISBNIndex section CRC mismatch", ErrCorrupt)
	}
	if total != h.ISBNCount {
		return fmt.Errorf("%w: ISBNIndex count %d != header %d", ErrCorrupt, total, h.ISBNCount)
	}
	return nil
}

func verifyEditionIndex(f *os.File, h Header) error {
	sec := h.EditionIndex
	if sec.Length == 0 {
		if h.EditionCount != 0 {
			return fmt.Errorf("%w: empty EditionIndex", ErrCorrupt)
		}
		return nil
	}
	pages := pageCount(sec.Length)
	sh := crc32.NewIEEE()
	var page [PageBytes]byte
	var prev uint32
	var total uint64
	for i := range pages {
		off := int64(sec.Offset) + int64(i)*PageBytes
		if _, err := f.ReadAt(page[:], off); err != nil {
			return err
		}
		if err := verifyPageCRC(&page); err != nil {
			return fmt.Errorf("EditionIndex page %d: %w", i, err)
		}
		_, _ = sh.Write(page[:])
		cnt := int(binary.LittleEndian.Uint16(page[0:2]))
		if cnt <= 0 || cnt > editionsPerPage {
			return fmt.Errorf("%w: EditionIndex page %d bad count %d", ErrCorrupt, i, cnt)
		}
		for j := range cnt {
			eo := pageHeaderBytes + j*editionIdxEntryBytes
			ed := binary.LittleEndian.Uint32(page[eo : eo+4])
			if total > 0 && ed <= prev {
				return fmt.Errorf("%w: EditionIndex not strictly ascending", ErrCorrupt)
			}
			prev = ed
			total++
		}
	}
	if sh.Sum32() != sec.CRC32 {
		return fmt.Errorf("%w: EditionIndex section CRC mismatch", ErrCorrupt)
	}
	if total != h.EditionCount {
		return fmt.Errorf("%w: EditionIndex count %d != header %d", ErrCorrupt, total, h.EditionCount)
	}
	return nil
}
