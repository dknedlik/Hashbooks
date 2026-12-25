package olarchive

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sync"
)

type pooledFlate struct {
	br bytes.Reader
	fr io.ReadCloser
}

type scratchBuf struct {
	b []byte
}

type pageBuf struct {
	b [PageBytes]byte
}

// Reader provides concurrent, read-only (O_RDONLY) access to an ol-archive.bin file.
// It uses read-only mmap when available (falling back to pread), pointer-free (noscan)
// in-RAM fence arenas and blocked Bloom filter, and a 16-shard contiguous slab cache
// for decompressed WorksData blocks.
type Reader struct {
	closeMu sync.RWMutex
	closed  bool
	f       *os.File
	mmap    []byte
	header  Header
	stats   Stats

	// Pointer-free (noscan) in-RAM sparse fence arrays (first key of each 4 KiB index page).
	workFences    []uint32
	isbnFences    []uint64
	editionFences []uint32
	vocabArena    []byte   // concatenated fence term bytes
	vocabOff      []uint32 // len == numPages + 1

	// Optional pointer-free 512-bit blocked ISBN-13 Bloom filter (noscan).
	isbnBloom isbnBloom

	// Pointer-free 16-shard contiguous slab cache for uncompressed WorksData blocks.
	blockCache blockCache

	flatePool      sync.Pool // *pooledFlate
	pagePool       sync.Pool // *pageBuf (for ReadAt fallback)
	rawScratchPool sync.Pool // *scratchBuf
	blkScratchPool sync.Pool // *scratchBuf (for ReadAt fallback)
}

// Open opens an archive read-only, validates the header, and scans only the first key
// of each 4 KiB index page to populate sparse in-RAM fence pointers.
func Open(path string) (*Reader, error) {
	return openInternal(path, false)
}

func openInternal(path string, disableMmap bool) (*Reader, error) {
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

	if !disableMmap {
		if mapped, merr := mmapFileReadOnly(f, fi.Size()); merr == nil && mapped != nil {
			r.mmap = mapped
		}
	}
	defer func() {
		if !ok && r.mmap != nil {
			_ = munmapFile(r.mmap)
			r.mmap = nil
		}
	}()

	if err := r.loadFences(); err != nil {
		return nil, err
	}
	if h.HasISBNFilter() {
		bf, err := loadISBNBloom(f, r.mmap, h.ISBNFilter)
		if err != nil {
			return nil, err
		}
		r.isbnBloom = bf
	}
	r.blockCache.init()

	ok = true
	return r, nil
}

// Close unmaps the archive (if mapped) and closes the underlying file descriptor.
// Concurrent readers holding RLock finish safely before unmapping; subsequent reads return ErrClosed.
func (r *Reader) Close() error {
	if r == nil {
		return nil
	}
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true

	var err error
	if r.mmap != nil {
		if merr := munmapFile(r.mmap); merr != nil {
			err = merr
		}
		r.mmap = nil
	}
	if r.f != nil {
		if ferr := r.f.Close(); ferr != nil && err == nil {
			err = ferr
		}
		r.f = nil
	}
	return err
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
		{"ISBNFilter", h.ISBNFilter, false},
	}
	for _, sc := range sections {
		if sc.s.Offset%PageBytes != 0 {
			return fmt.Errorf("%w: section %s offset %d not 4K-aligned", ErrCorrupt, sc.name, sc.s.Offset)
		}
		if sc.s.Length > 0 && sc.s.Offset < PageBytes {
			return fmt.Errorf("%w: section %s overlaps header page", ErrCorrupt, sc.name)
		}
		if sc.s.Offset > h.FileSize || sc.s.Length > h.FileSize-sc.s.Offset {
			return fmt.Errorf("%w: section %s out of bounds", ErrCorrupt, sc.name)
		}
		if sc.paged && sc.s.Length%PageBytes != 0 {
			return fmt.Errorf("%w: paged section %s length %d not multiple of 4K", ErrCorrupt, sc.name, sc.s.Length)
		}
	}
	if h.HasISBNFilter() && h.ISBNFilter.Length%isbnBloomBlockBytes != 0 {
		return fmt.Errorf("%w: ISBNFilter length %d not multiple of %d", ErrCorrupt, h.ISBNFilter.Length, isbnBloomBlockBytes)
	}
	return nil
}

func (r *Reader) scanSectionPage(sec SectionDesc, br *bufio.Reader, i int, scratch *[PageBytes]byte) ([]byte, error) {
	if r.mmap != nil {
		off := sec.Offset + uint64(i)*PageBytes
		return r.mmap[off : off+PageBytes], nil
	}
	if _, err := io.ReadFull(br, scratch[:]); err != nil {
		return nil, err
	}
	return scratch[:], nil
}

func (r *Reader) loadFences() error {
	const fenceBufBytes = 256 * 1024
	var pageBuf [PageBytes]byte

	// Works index: stream-verify every page CRC, entry count, and monotonic boundary keys.
	if n := pageCount(r.header.WorksIndex.Length); n > 0 {
		r.workFences = make([]uint32, n)
		var br *bufio.Reader
		if r.mmap == nil {
			br = bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.WorksIndex.Offset), int64(r.header.WorksIndex.Length)), fenceBufBytes)
		}
		var prevLast uint32
		for i := range n {
			page, err := r.scanSectionPage(r.header.WorksIndex, br, i, &pageBuf)
			if err != nil {
				return fmt.Errorf("%w: read works page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRCBytes(page); err != nil {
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
		var br *bufio.Reader
		if r.mmap == nil {
			br = bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.ISBNIndex.Offset), int64(r.header.ISBNIndex.Length)), fenceBufBytes)
		}
		var prevLast uint64
		for i := range n {
			page, err := r.scanSectionPage(r.header.ISBNIndex, br, i, &pageBuf)
			if err != nil {
				return fmt.Errorf("%w: read isbn page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRCBytes(page); err != nil {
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
		var br *bufio.Reader
		if r.mmap == nil {
			br = bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.EditionIndex.Offset), int64(r.header.EditionIndex.Length)), fenceBufBytes)
		}
		var prevLast uint32
		for i := range n {
			page, err := r.scanSectionPage(r.header.EditionIndex, br, i, &pageBuf)
			if err != nil {
				return fmt.Errorf("%w: read edition page %d: %v", ErrCorrupt, i, err)
			}
			if err := verifyPageCRCBytes(page); err != nil {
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

	// Cold vocab: stream-verify every page CRC, entry count, and monotonic boundary terms
	// into a flat, pointer-free byte arena (vocabArena + vocabOff).
	if r.header.HasColdIndex() {
		if n := pageCount(r.header.ColdVocab.Length); n > 0 {
			r.vocabOff = make([]uint32, n+1)
			r.vocabArena = make([]byte, 0, n*16)
			var br *bufio.Reader
			if r.mmap == nil {
				br = bufio.NewReaderSize(io.NewSectionReader(r.f, int64(r.header.ColdVocab.Offset), int64(r.header.ColdVocab.Length)), fenceBufBytes)
			}
			var prevLast []byte
			for i := range n {
				page, err := r.scanSectionPage(r.header.ColdVocab, br, i, &pageBuf)
				if err != nil {
					return fmt.Errorf("%w: read vocab page %d: %v", ErrCorrupt, i, err)
				}
				if err := verifyPageCRCBytes(page); err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				cnt := int(binary.LittleEndian.Uint16(page[0:2]))
				if cnt <= 0 {
					return fmt.Errorf("%w: empty vocab page %d", ErrCorrupt, i)
				}
				firstTerm, _, _, _, err := readVocabEntryAtBytes(page, 0)
				if err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				lastTerm, _, _, _, err := readVocabEntryAtBytes(page, cnt-1)
				if err != nil {
					return fmt.Errorf("vocab page %d: %w", i, err)
				}
				if i > 0 && bytes.Compare(firstTerm, prevLast) <= 0 {
					return fmt.Errorf("%w: vocab page %d not strictly ascending (%q after %q)", ErrCorrupt, i, firstTerm, prevLast)
				}
				if bytes.Compare(lastTerm, firstTerm) < 0 {
					return fmt.Errorf("%w: vocab page %d unsorted terms (%q < %q)", ErrCorrupt, i, lastTerm, firstTerm)
				}
				if uint64(len(r.vocabArena))+uint64(len(firstTerm)) > math.MaxUint32 {
					return fmt.Errorf("%w: vocab fence arena overflow", ErrCorrupt)
				}
				r.vocabOff[i] = uint32(len(r.vocabArena))
				r.vocabArena = append(r.vocabArena, firstTerm...)
				prevLast = append(prevLast[:0], lastTerm...)
			}
			r.vocabOff[n] = uint32(len(r.vocabArena))
		}
	}
	return nil
}

func (r *Reader) vocabFence(i int) []byte {
	return r.vocabArena[r.vocabOff[i]:r.vocabOff[i+1]]
}

func (r *Reader) getPageBuf() *pageBuf {
	if v := r.pagePool.Get(); v != nil {
		return v.(*pageBuf)
	}
	return &pageBuf{}
}

func (r *Reader) readPageAtLocked(secOffset uint64, pageIdx int) ([]byte, *pageBuf, error) {
	if r.closed {
		return nil, nil, ErrClosed
	}
	off := secOffset + uint64(pageIdx)*PageBytes
	if r.mmap != nil {
		if off > uint64(len(r.mmap)) || uint64(len(r.mmap))-off < PageBytes {
			return nil, nil, fmt.Errorf("%w: page %d out of bounds", ErrCorrupt, pageIdx)
		}
		page := r.mmap[off : off+PageBytes]
		if err := verifyPageCRCBytes(page); err != nil {
			return nil, nil, err
		}
		return page, nil, nil
	}
	pb := r.getPageBuf()
	if _, err := r.f.ReadAt(pb.b[:], int64(off)); err != nil {
		r.pagePool.Put(pb)
		return nil, nil, fmt.Errorf("%w: read page %d: %v", ErrCorrupt, pageIdx, err)
	}
	if err := verifyPageCRCBytes(pb.b[:]); err != nil {
		r.pagePool.Put(pb)
		return nil, nil, err
	}
	return pb.b[:], pb, nil
}

func verifyPageCRCBytes(page []byte) error {
	want := binary.LittleEndian.Uint32(page[PageBytes-pageTrailerBytes:])
	got := crc32.ChecksumIEEE(page[:PageBytes-pageTrailerBytes])
	if want != got {
		return fmt.Errorf("%w: page CRC mismatch (got %08x, want %08x)", ErrCorrupt, got, want)
	}
	return nil
}

func verifyPageCRC(page *[PageBytes]byte) error {
	return verifyPageCRCBytes(page[:])
}

// maxPooledScratchBytes, maxWorkBlockUncompressedBytes, maxWorkBlockCompressedBytes,
// and maxWorkBlockFrameBytes are defined in format.go and shared with Writer.

// LookupWork fetches a work and all of its editions by numeric Open Library work ID.
// Holds a single closeMu.RLock across both the index page and block lookup.
func (r *Reader) LookupWork(olWorkNum uint32) (WorkRecord, bool, error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return WorkRecord{}, false, ErrClosed
	}
	rec, ok, err := r.lookupWorkLocked(olWorkNum)
	r.closeMu.RUnlock()
	return rec, ok, err
}

func (r *Reader) lookupWorkLocked(olWorkNum uint32) (WorkRecord, bool, error) {
	if olWorkNum == 0 || len(r.workFences) == 0 || olWorkNum < r.workFences[0] {
		return WorkRecord{}, false, nil
	}
	lo, hi := 0, len(r.workFences)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r.workFences[mid] <= olWorkNum {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pageIdx := lo - 1

	page, pb, err := r.readPageAtLocked(r.header.WorksIndex.Offset, pageIdx)
	if err != nil {
		return WorkRecord{}, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > worksPerPage {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return WorkRecord{}, false, fmt.Errorf("%w: invalid works page entry count %d", ErrCorrupt, cnt)
	}

	lo, hi = 0, cnt
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off := pageHeaderBytes + mid*workIdxEntryBytes
		if binary.LittleEndian.Uint32(page[off:off+4]) < olWorkNum {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= cnt {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return WorkRecord{}, false, nil
	}
	off := pageHeaderBytes + lo*workIdxEntryBytes
	foundKey := binary.LittleEndian.Uint32(page[off : off+4])
	if foundKey != olWorkNum {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return WorkRecord{}, false, nil
	}
	inBlockIdx := binary.LittleEndian.Uint32(page[off+4 : off+8])
	blockOffset := binary.LittleEndian.Uint64(page[off+8 : off+16])
	blockLen := binary.LittleEndian.Uint32(page[off+16 : off+20])
	if pb != nil {
		r.pagePool.Put(pb)
	}

	rec, err := r.readWorkFromBlockLocked(blockOffset, blockLen, inBlockIdx)
	if err != nil {
		return WorkRecord{}, false, err
	}
	if rec.OLWorkNum != olWorkNum {
		return WorkRecord{}, false, fmt.Errorf("%w: work record key mismatch (got %d, want %d)", ErrCorrupt, rec.OLWorkNum, olWorkNum)
	}
	return rec, true, nil
}

func (r *Reader) getScratch(pool *sync.Pool, size int) *scratchBuf {
	if v := pool.Get(); v != nil {
		sb := v.(*scratchBuf)
		if cap(sb.b) < size {
			sb.b = make([]byte, size)
		} else {
			sb.b = sb.b[:size]
		}
		return sb
	}
	return &scratchBuf{b: make([]byte, size)}
}

func shouldPoolScratch(sb *scratchBuf) bool {
	return sb != nil && cap(sb.b) <= maxPooledScratchBytes
}

func (r *Reader) putScratch(pool *sync.Pool, sb *scratchBuf) {
	if !shouldPoolScratch(sb) {
		return
	}
	pool.Put(sb)
}

func (r *Reader) readWorkFromBlockLocked(blockOffset uint64, blockLen uint32, inBlockIdx uint32) (WorkRecord, error) {
	if blockLen < blockHeaderBytes+blockTrailerBytes {
		return WorkRecord{}, fmt.Errorf("%w: work block too short (%d bytes)", ErrCorrupt, blockLen)
	}
	if uint64(blockLen) > maxWorkBlockFrameBytes {
		return WorkRecord{}, fmt.Errorf("%w: work block frame size %d exceeds limit", ErrCorrupt, blockLen)
	}
	ws := r.header.WorksData
	if blockOffset < ws.Offset || blockOffset > ws.Offset+ws.Length || uint64(blockLen) > ws.Offset+ws.Length-blockOffset {
		return WorkRecord{}, fmt.Errorf("%w: work block offset %d len %d out of bounds", ErrCorrupt, blockOffset, blockLen)
	}

	// Fast path: 16-shard contiguous slab cache hit (zero CRC32, zero inflate).
	if rec, hit, err := r.blockCache.getWork(blockOffset, inBlockIdx); err != nil {
		return WorkRecord{}, err
	} else if hit {
		return rec, nil
	}

	var buf []byte
	var blkSB *scratchBuf
	if r.mmap != nil {
		buf = r.mmap[blockOffset : blockOffset+uint64(blockLen)]
	} else {
		blkSB = r.getScratch(&r.blkScratchPool, int(blockLen))
		defer r.putScratch(&r.blkScratchPool, blkSB)
		buf = blkSB.b
		if _, err := r.f.ReadAt(buf, int64(blockOffset)); err != nil {
			return WorkRecord{}, fmt.Errorf("%w: read work block: %v", ErrCorrupt, err)
		}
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
	rec, raw, cacheable, cleanup, err := r.decodeWorkBlockPayload(uncompLen, compLen, flag, payload, inBlockIdx)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return WorkRecord{}, err
	}
	if cacheable {
		r.blockCache.put(blockOffset, raw)
	}
	return rec, nil
}

func (r *Reader) decodeWorkBlockPayload(uncompLen, compLen, flag uint32, payload []byte, inBlockIdx uint32) (WorkRecord, []byte, bool, func(), error) {
	if compLen > maxWorkBlockCompressedBytes || uint32(len(payload)) != compLen {
		return WorkRecord{}, nil, false, nil, fmt.Errorf("%w: work block compressed size %d invalid", ErrCorrupt, compLen)
	}
	if uncompLen > maxWorkBlockUncompressedBytes {
		return WorkRecord{}, nil, false, nil, fmt.Errorf("%w: work block uncompressed size %d exceeds limit", ErrCorrupt, uncompLen)
	}

	var raw []byte
	var cleanup func()
	switch flag {
	case blockFlagRaw:
		if uint32(len(payload)) != uncompLen {
			return WorkRecord{}, nil, false, nil, fmt.Errorf("%w: raw work block size mismatch", ErrCorrupt)
		}
		raw = payload
	case blockFlagFlate:
		if uncompLen <= maxPooledScratchBytes {
			rawSB := r.getScratch(&r.rawScratchPool, int(uncompLen))
			cleanup = func() { r.putScratch(&r.rawScratchPool, rawSB) }
			if err := r.inflateBlockInto(payload, rawSB.b); err != nil {
				return WorkRecord{}, nil, false, cleanup, err
			}
			raw = rawSB.b
		} else {
			var err error
			raw, err = r.inflateBlockBounded(payload, uncompLen)
			if err != nil {
				return WorkRecord{}, nil, false, nil, err
			}
		}
	default:
		return WorkRecord{}, nil, false, nil, fmt.Errorf("%w: unknown block compression flag %d", ErrCorrupt, flag)
	}

	recBytes, err := sliceBlockRecord(raw, inBlockIdx)
	if err != nil {
		return WorkRecord{}, nil, false, cleanup, err
	}
	rec, err := decodeWorkTLV(recBytes)
	if err != nil {
		return WorkRecord{}, nil, false, cleanup, err
	}
	return rec, raw, len(raw) <= cacheSlotBytes, cleanup, nil
}

func (r *Reader) acquireFlate(payload []byte) (*pooledFlate, error) {
	if pooled := r.flatePool.Get(); pooled != nil {
		pf := pooled.(*pooledFlate)
		pf.br.Reset(payload)
		if err := pf.fr.(flate.Resetter).Reset(&pf.br, nil); err != nil {
			pf.br.Reset(nil)
			_ = pf.fr.Close()
			return nil, fmt.Errorf("%w: reset flate reader: %v", ErrCorrupt, err)
		}
		return pf, nil
	}
	pf := &pooledFlate{}
	pf.br.Reset(payload)
	pf.fr = flate.NewReader(&pf.br)
	return pf, nil
}

func (r *Reader) releaseFlate(pf *pooledFlate) {
	pf.br.Reset(nil)
	r.flatePool.Put(pf)
}

func (r *Reader) inflateBlockInto(payload, dst []byte) error {
	pf, err := r.acquireFlate(payload)
	if err != nil {
		return err
	}
	defer r.releaseFlate(pf)

	if _, err := io.ReadFull(pf.fr, dst); err != nil {
		return fmt.Errorf("%w: inflate work block: %v", ErrCorrupt, err)
	}
	var extra [1]byte
	n, err := pf.fr.Read(extra[:])
	if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return fmt.Errorf("%w: inflated work block has trailing data", ErrCorrupt)
	}
	if err := pf.fr.Close(); err != nil {
		return fmt.Errorf("%w: close flate reader: %v", ErrCorrupt, err)
	}
	return nil
}

// inflateBlockBounded incrementally inflates oversized (>256 KiB) blocks without
// trusting the header's uncompLen for upfront allocation.
func (r *Reader) inflateBlockBounded(payload []byte, uncompLen uint32) ([]byte, error) {
	pf, err := r.acquireFlate(payload)
	if err != nil {
		return nil, err
	}
	defer r.releaseFlate(pf)

	return readBoundedFlate(pf.fr, uncompLen, len(payload))
}

func readBoundedFlate(fr io.Reader, uncompLen uint32, compLen int) ([]byte, error) {
	if uncompLen > maxWorkBlockUncompressedBytes {
		return nil, fmt.Errorf("%w: work block uncompressed size %d exceeds limit", ErrCorrupt, uncompLen)
	}
	target := int(uncompLen)
	initCap := compLen * 2
	if initCap < 4096 {
		initCap = 4096
	}
	if initCap > 64<<10 {
		initCap = 64 << 10
	}
	if initCap > target {
		initCap = target
	}
	out := make([]byte, 0, initCap)
	for len(out) < target {
		if len(out) == cap(out) {
			nextCap := cap(out) * 2
			if nextCap <= cap(out) || nextCap > target {
				nextCap = target
			}
			grown := make([]byte, len(out), nextCap)
			copy(grown, out)
			out = grown
		}
		n, err := fr.Read(out[len(out):cap(out)])
		out = out[:len(out)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("%w: inflate work block: %v", ErrCorrupt, err)
		}
	}
	if len(out) != target {
		return nil, fmt.Errorf("%w: inflated work block size %d != header %d", ErrCorrupt, len(out), uncompLen)
	}
	var extra [1]byte
	n, err := fr.Read(extra[:])
	if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, fmt.Errorf("%w: inflated work block exceeds declared size %d", ErrCorrupt, uncompLen)
	}
	if closer, ok := fr.(io.Closer); ok {
		if cerr := closer.Close(); cerr != nil {
			return nil, fmt.Errorf("%w: close flate reader: %v", ErrCorrupt, cerr)
		}
	}
	return out, nil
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

// ResolveISBN13 maps a canonical 13-digit ISBN to its owning (OLWorkNum, OLEditionNum).
// Probes the pointer-free blocked Bloom filter first to reject ~99% of misses with zero page I/O.
func (r *Reader) ResolveISBN13(isbn13 uint64) (olWorkNum uint32, olEditionNum uint32, ok bool, err error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return 0, 0, false, ErrClosed
	}
	wn, en, found, lerr := r.resolveISBN13Locked(isbn13)
	r.closeMu.RUnlock()
	return wn, en, found, lerr
}

func (r *Reader) resolveISBN13Locked(isbn13 uint64) (olWorkNum uint32, olEditionNum uint32, ok bool, err error) {
	if isbn13 == 0 || len(r.isbnFences) == 0 || isbn13 < r.isbnFences[0] {
		return 0, 0, false, nil
	}
	if !r.isbnBloom.mayContain(isbn13) {
		return 0, 0, false, nil
	}
	lo, hi := 0, len(r.isbnFences)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r.isbnFences[mid] <= isbn13 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pageIdx := lo - 1

	page, pb, err := r.readPageAtLocked(r.header.ISBNIndex.Offset, pageIdx)
	if err != nil {
		return 0, 0, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > isbnsPerPage {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, false, fmt.Errorf("%w: invalid isbn page entry count %d", ErrCorrupt, cnt)
	}

	lo, hi = 0, cnt
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off := pageHeaderBytes + mid*isbnIdxEntryBytes
		if binary.LittleEndian.Uint64(page[off:off+8]) < isbn13 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= cnt {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, false, nil
	}
	off := pageHeaderBytes + lo*isbnIdxEntryBytes
	if binary.LittleEndian.Uint64(page[off:off+8]) != isbn13 {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, false, nil
	}
	wn := binary.LittleEndian.Uint32(page[off+8 : off+12])
	en := binary.LittleEndian.Uint32(page[off+12 : off+16])
	if pb != nil {
		r.pagePool.Put(pb)
	}
	return wn, en, true, nil
}

// LookupISBN13 resolves an ISBN-13 and returns the owning WorkRecord and matched OLEditionNum.
// Holds a single closeMu.RLock across the ISBN, work index, and block lookups.
func (r *Reader) LookupISBN13(isbn13 uint64) (WorkRecord, uint32, bool, error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return WorkRecord{}, 0, false, ErrClosed
	}
	workNum, edNum, ok, err := r.resolveISBN13Locked(isbn13)
	if err != nil || !ok {
		r.closeMu.RUnlock()
		return WorkRecord{}, 0, false, err
	}
	rec, found, err := r.lookupWorkLocked(workNum)
	r.closeMu.RUnlock()
	if err != nil || !found {
		return WorkRecord{}, 0, false, err
	}
	return rec, edNum, true, nil
}

// ResolveEdition maps a numeric Open Library edition ID (/books/OL<N>M) to its owning OLWorkNum.
func (r *Reader) ResolveEdition(olEditionNum uint32) (olWorkNum uint32, ok bool, err error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return 0, false, ErrClosed
	}
	wn, found, lerr := r.resolveEditionLocked(olEditionNum)
	r.closeMu.RUnlock()
	return wn, found, lerr
}

func (r *Reader) resolveEditionLocked(olEditionNum uint32) (olWorkNum uint32, ok bool, err error) {
	if olEditionNum == 0 || len(r.editionFences) == 0 || olEditionNum < r.editionFences[0] {
		return 0, false, nil
	}
	lo, hi := 0, len(r.editionFences)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r.editionFences[mid] <= olEditionNum {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pageIdx := lo - 1

	page, pb, err := r.readPageAtLocked(r.header.EditionIndex.Offset, pageIdx)
	if err != nil {
		return 0, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 || cnt > editionsPerPage {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, false, fmt.Errorf("%w: invalid edition page entry count %d", ErrCorrupt, cnt)
	}

	lo, hi = 0, cnt
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off := pageHeaderBytes + mid*editionIdxEntryBytes
		if binary.LittleEndian.Uint32(page[off:off+4]) < olEditionNum {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= cnt {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, false, nil
	}
	off := pageHeaderBytes + lo*editionIdxEntryBytes
	if binary.LittleEndian.Uint32(page[off:off+4]) != olEditionNum {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, false, nil
	}
	wn := binary.LittleEndian.Uint32(page[off+4 : off+8])
	if pb != nil {
		r.pagePool.Put(pb)
	}
	return wn, true, nil
}

// LookupEdition resolves an OLEditionNum and returns its owning WorkRecord.
// Holds a single closeMu.RLock across the edition, work index, and block lookups.
func (r *Reader) LookupEdition(olEditionNum uint32) (WorkRecord, bool, error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return WorkRecord{}, false, ErrClosed
	}
	workNum, ok, err := r.resolveEditionLocked(olEditionNum)
	if err != nil || !ok {
		r.closeMu.RUnlock()
		return WorkRecord{}, false, err
	}
	rec, found, err := r.lookupWorkLocked(workNum)
	r.closeMu.RUnlock()
	return rec, found, err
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
	blockMeta := make(map[uint64]verifiedBlockMeta)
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
			if compLen > maxWorkBlockCompressedBytes {
				return Stats{}, fmt.Errorf("%w: work block compressed size %d exceeds limit at offset %d", ErrCorrupt, compLen, off)
			}
			if uncompLen > maxWorkBlockUncompressedBytes {
				return Stats{}, fmt.Errorf("%w: work block uncompressed size %d exceeds limit at offset %d", ErrCorrupt, uncompLen, off)
			}
			blockLen := uint64(blockHeaderBytes) + uint64(compLen) + uint64(blockTrailerBytes)
			if blockLen > end-off || blockLen > math.MaxUint32 {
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
				var rerr error
				raw, rerr = readBoundedFlate(fr, uncompLen, len(payload))
				if rerr != nil {
					_ = fr.Close()
					return Stats{}, fmt.Errorf("inflate block at offset %d: %w", off, rerr)
				}
			default:
				return Stats{}, fmt.Errorf("%w: unknown block flag %d at offset %d", ErrCorrupt, flag, off)
			}
			if len(raw) < 8 {
				return Stats{}, fmt.Errorf("%w: short uncompressed block at offset %d", ErrCorrupt, off)
			}
			rc := binary.LittleEndian.Uint32(raw[0:4])
			dirEnd := uint64(4) + (uint64(rc)+1)*4
			if dirEnd > uint64(len(raw)) {
				return Stats{}, fmt.Errorf("%w: block directory out of bounds at offset %d", ErrCorrupt, off)
			}
			prevEnd := uint32(dirEnd)
			for idx := range rc {
				startOff := binary.LittleEndian.Uint32(raw[4+idx*4 : 8+idx*4])
				endOff := binary.LittleEndian.Uint32(raw[8+idx*4 : 12+idx*4])
				if startOff < prevEnd || endOff < startOff || uint64(endOff) > uint64(len(raw)) {
					return Stats{}, fmt.Errorf("%w: invalid block record range [%d:%d] at offset %d", ErrCorrupt, startOff, endOff, off)
				}
				prevEnd = endOff
			}
			blockMeta[off] = verifiedBlockMeta{recCount: rc, blockLen: uint32(blockLen)}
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
	if err := verifyWorksIndex(f, h, blockMeta); err != nil {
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
	// Verify Section 7 (optional): ISBNFilter blocked Bloom filter.
	if h.HasISBNFilter() {
		if err := verifyISBNFilter(f, h); err != nil {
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

type verifiedBlockMeta struct {
	recCount uint32
	blockLen uint32
}

func verifyWorksIndex(f *os.File, h Header, blockMeta map[uint64]verifiedBlockMeta) error {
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
			bLen := binary.LittleEndian.Uint32(page[eo+16 : eo+20])
			if total > 0 && wk <= prev {
				return fmt.Errorf("%w: WorksIndex not strictly ascending (%d after %d)", ErrCorrupt, wk, prev)
			}
			bm, ok := blockMeta[bOff]
			if !ok {
				return fmt.Errorf("%w: WorksIndex entry %d points to invalid block (%d, %d)", ErrCorrupt, wk, bOff, inIdx)
			}
			if inIdx >= bm.recCount || bLen != bm.blockLen {
				return fmt.Errorf("%w: WorksIndex entry %d block mismatch (%d, idx=%d, len=%d)", ErrCorrupt, wk, bOff, inIdx, bLen)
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
