package main

import (
	"bufio"
	"cmp"
	"container/heap"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"hashbooks/internal/olarchive"
)

const (
	defaultBucketWorkSpan   uint64 = 64_000_000
	bucketIOBufBytes               = 64 * 1024
	bucketChunkTargetBytes         = 16 * 1024 * 1024
	maxRetainedChunkCap            = 64 * 1024 * 1024
	maxEditionsPerWork             = 2000
	arenaSlabCap                   = 4096
	maxPlausiblePublishYear int16  = 2028

	edRefHasISBN10 uint8 = 1 << 0
)

func bucketForWork(olWorkNum uint32, numBuckets int, workSpan uint64) int {
	if numBuckets <= 1 {
		return 0
	}
	if workSpan == 0 {
		workSpan = defaultBucketWorkSpan
	}
	span := (workSpan + uint64(numBuckets-1) - 1) / uint64(numBuckets-1)
	if span == 0 {
		return 0
	}
	b := int(uint64(olWorkNum) / span)
	if b >= numBuckets {
		return numBuckets - 1
	}
	return b
}

// bucketWriters manages numBuckets temp files with independent per-bucket locks
// so parallel Pass 3 workers flush staged batches with near-zero contention.
type bucketWriters struct {
	locks []sync.Mutex
	files []*os.File
	bws   []*bufio.Writer
	paths []string
}

func openBucketWriters(dir, prefix string, numBuckets int) (*bucketWriters, error) {
	bw := &bucketWriters{
		locks: make([]sync.Mutex, numBuckets),
		files: make([]*os.File, numBuckets),
		bws:   make([]*bufio.Writer, numBuckets),
		paths: make([]string, numBuckets),
	}
	for i := range numBuckets {
		path := filepath.Join(dir, fmt.Sprintf("%s_bucket_%03d.tmp", prefix, i))
		f, err := os.Create(path)
		if err != nil {
			_ = bw.close()
			return nil, err
		}
		bw.files[i] = f
		bw.bws[i] = bufio.NewWriterSize(f, bucketIOBufBytes)
		bw.paths[i] = path
	}
	return bw, nil
}

func (bw *bucketWriters) writeRaw(bucket int, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	bw.locks[bucket].Lock()
	_, err := bw.bws[bucket].Write(data)
	bw.locks[bucket].Unlock()
	return err
}

func (bw *bucketWriters) close() error {
	var firstErr error
	for i := range bw.files {
		bw.locks[i].Lock()
		if bw.bws[i] != nil {
			if err := bw.bws[i].Flush(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if bw.files[i] != nil {
			if err := bw.files[i].Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		bw.locks[i].Unlock()
	}
	return firstErr
}

// strSlab allocates []string subslices out of fixed-capacity chunks that never
// reallocate or pin superseded prefixes.
type strSlab struct {
	chunks [][]string
	cur    int
}

func (s *strSlab) alloc(n int) []string {
	if n == 0 {
		return nil
	}
	if n > arenaSlabCap {
		return make([]string, n)
	}
	if s.cur >= len(s.chunks) {
		s.chunks = append(s.chunks, make([]string, 0, arenaSlabCap))
	}
	c := s.chunks[s.cur]
	if cap(c)-len(c) < n {
		s.cur++
		if s.cur >= len(s.chunks) {
			s.chunks = append(s.chunks, make([]string, 0, arenaSlabCap))
		}
		c = s.chunks[s.cur]
	}
	start := len(c)
	end := start + n
	s.chunks[s.cur] = c[:end]
	return c[start:end:end]
}

func (s *strSlab) reset() {
	for i := range s.chunks {
		if len(s.chunks[i]) > 0 {
			clear(s.chunks[i])
			s.chunks[i] = s.chunks[i][:0]
		}
	}
	s.cur = 0
}

// contribSlab allocates []olarchive.Contributor subslices out of fixed-capacity
// chunks that never reallocate or pin superseded prefixes.
type contribSlab struct {
	chunks [][]olarchive.Contributor
	cur    int
}

func (s *contribSlab) alloc(n int) []olarchive.Contributor {
	if n == 0 {
		return nil
	}
	if n > arenaSlabCap {
		return make([]olarchive.Contributor, n)
	}
	if s.cur >= len(s.chunks) {
		s.chunks = append(s.chunks, make([]olarchive.Contributor, 0, arenaSlabCap))
	}
	c := s.chunks[s.cur]
	if cap(c)-len(c) < n {
		s.cur++
		if s.cur >= len(s.chunks) {
			s.chunks = append(s.chunks, make([]olarchive.Contributor, 0, arenaSlabCap))
		}
		c = s.chunks[s.cur]
	}
	start := len(c)
	end := start + n
	s.chunks[s.cur] = c[:end]
	return c[start:end:end]
}

func (s *contribSlab) reset() {
	for i := range s.chunks {
		if len(s.chunks[i]) > 0 {
			clear(s.chunks[i])
			s.chunks[i] = s.chunks[i][:0]
		}
	}
	s.cur = 0
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readStrFromString(src string) (string, string, error) {
	n, read := uvarintString(src)
	if read <= 0 || n > uint64(len(src)-read) {
		return "", "", fmt.Errorf("corrupt bucket string")
	}
	end := read + int(n)
	return src[read:end], src[end:], nil
}

func uvarintString(s string) (uint64, int) {
	var x uint64
	var shift uint
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x80 {
			if i == 9 && b > 1 {
				return 0, -(i + 1)
			}
			return x | uint64(b)<<shift, i + 1
		}
		x |= uint64(b&0x7f) << shift
		shift += 7
		if i == 9 {
			return 0, -10
		}
	}
	return 0, 0
}

func leUint16String(s string) uint16 {
	return uint16(s[0]) | uint16(s[1])<<8
}

func leUint32String(s string) uint32 {
	return uint32(s[0]) | uint32(s[1])<<8 | uint32(s[2])<<16 | uint32(s[3])<<24
}

func leUint64String(s string) uint64 {
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

func appendStrSlice(dst []byte, list []string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(list)))
	for _, s := range list {
		dst = appendStr(dst, s)
	}
	return dst
}

func readStrSliceInto(src string, slab *strSlab) ([]string, string, error) {
	cnt, read := uvarintString(src)
	if read <= 0 {
		return nil, "", fmt.Errorf("corrupt bucket string slice count")
	}
	src = src[read:]
	if cnt == 0 {
		return nil, src, nil
	}
	if cnt > uint64(len(src)) {
		return nil, "", fmt.Errorf("corrupt bucket string slice length %d", cnt)
	}
	out := slab.alloc(int(cnt))
	for i := range out {
		s, rest, err := readStrFromString(src)
		if err != nil {
			return nil, "", err
		}
		out[i] = s
		src = rest
	}
	return out, src, nil
}

// appendFramedTempWork appends a length-prefixed binary tempWork record directly to dst.
func appendFramedTempWork(dst []byte, tw tempWork) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0) // frame length placeholder
	r := tw.rec
	var hdr [18]byte
	binary.LittleEndian.PutUint32(hdr[0:4], r.OLWorkNum)
	binary.LittleEndian.PutUint32(hdr[4:8], tw.rev)
	binary.LittleEndian.PutUint16(hdr[8:10], uint16(r.FirstPublishYear))
	binary.LittleEndian.PutUint32(hdr[10:14], r.CoverID)
	binary.LittleEndian.PutUint32(hdr[14:18], 0) // reserved
	dst = append(dst, hdr[:]...)
	dst = appendStr(dst, r.Title)
	dst = appendStr(dst, r.Subtitle)
	dst = appendStrSlice(dst, r.Authors)
	dst = appendStr(dst, r.SeriesName)
	dst = appendStr(dst, r.Description)
	dst = appendStrSlice(dst, r.Subjects)
	binary.LittleEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start-4))
	return dst
}

func decodeTempWorkFromString(src string, arena *bucketArena) (tempWork, error) {
	if len(src) < 18 {
		return tempWork{}, fmt.Errorf("truncated temp work record")
	}
	tw := tempWork{
		rev: leUint32String(src[4:8]),
		rec: olarchive.WorkRecord{
			OLWorkNum:        leUint32String(src[0:4]),
			FirstPublishYear: int16(leUint16String(src[8:10])),
			CoverID:          leUint32String(src[10:14]),
		},
	}
	rest := src[18:]
	var err error
	if tw.rec.Title, rest, err = readStrFromString(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Subtitle, rest, err = readStrFromString(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Authors, rest, err = readStrSliceInto(rest, &arena.strSlab); err != nil {
		return tempWork{}, err
	}
	if tw.rec.SeriesName, rest, err = readStrFromString(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Description, rest, err = readStrFromString(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Subjects, rest, err = readStrSliceInto(rest, &arena.strSlab); err != nil {
		return tempWork{}, err
	}
	if len(rest) != 0 {
		return tempWork{}, fmt.Errorf("trailing bytes in temp work record")
	}
	return tw, nil
}

// appendFramedTempEdition appends a length-prefixed binary tempEdition record directly to dst.
func appendFramedTempEdition(dst []byte, te tempEdition) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0) // frame length placeholder
	ed := te.rec
	var hdr [28]byte
	binary.LittleEndian.PutUint32(hdr[0:4], te.olWorkNum)
	binary.LittleEndian.PutUint32(hdr[4:8], ed.OLEditionNum)
	binary.LittleEndian.PutUint64(hdr[8:16], ed.ISBN13)
	binary.LittleEndian.PutUint32(hdr[16:20], ed.Pages)
	binary.LittleEndian.PutUint32(hdr[20:24], ed.CoverID)
	binary.LittleEndian.PutUint16(hdr[24:26], uint16(ed.PublishYear))
	hdr[26] = ed.Format
	if ed.Abridged {
		hdr[27] = 1
	}
	dst = append(dst, hdr[:]...)
	dst = appendStr(dst, ed.Title)
	dst = appendStr(dst, ed.ISBN10)
	dst = appendStr(dst, ed.Publisher)
	dst = appendStr(dst, ed.Language)
	dst = binary.AppendUvarint(dst, uint64(len(ed.Contributors)))
	for _, c := range ed.Contributors {
		dst = appendStr(dst, c.Name)
		dst = appendStr(dst, c.Role)
	}
	binary.LittleEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start-4))
	return dst
}

func decodeTempEditionFromString(src string, arena *bucketArena) (tempEdition, error) {
	if len(src) < 28 {
		return tempEdition{}, fmt.Errorf("truncated temp edition record")
	}
	te := tempEdition{
		olWorkNum: leUint32String(src[0:4]),
		rec: olarchive.EditionRecord{
			OLEditionNum: leUint32String(src[4:8]),
			ISBN13:       leUint64String(src[8:16]),
			Pages:        leUint32String(src[16:20]),
			CoverID:      leUint32String(src[20:24]),
			PublishYear:  int16(leUint16String(src[24:26])),
			Format:       src[26],
			Abridged:     src[27] != 0,
		},
	}
	rest := src[28:]
	var err error
	if te.rec.Title, rest, err = readStrFromString(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.ISBN10, rest, err = readStrFromString(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.Publisher, rest, err = readStrFromString(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.Language, rest, err = readStrFromString(rest); err != nil {
		return tempEdition{}, err
	}
	cnt, read := uvarintString(rest)
	if read <= 0 {
		return tempEdition{}, fmt.Errorf("corrupt contributor count")
	}
	rest = rest[read:]
	if cnt > 0 {
		if cnt > uint64(len(rest))/2 {
			return tempEdition{}, fmt.Errorf("corrupt contributor count %d", cnt)
		}
		out := arena.contribSlab.alloc(int(cnt))
		for i := range out {
			if out[i].Name, rest, err = readStrFromString(rest); err != nil {
				return tempEdition{}, err
			}
			if out[i].Role, rest, err = readStrFromString(rest); err != nil {
				return tempEdition{}, err
			}
		}
		te.rec.Contributors = out
	}
	if len(rest) != 0 {
		return tempEdition{}, fmt.Errorf("trailing bytes in temp edition record")
	}
	return te, nil
}

// lineSpan identifies a contiguous slice inside a reusable flat buffer.
type lineSpan struct {
	off uint32
	len uint32
}

// edRef is a compact, pointer-free index entry pointing into immutable edChunks.
// Pass 4 sorts, deduplicates, and caps editions using []edRef before decoding
// only the winning records directly into workEdBuf.
type edRef struct {
	olEditionNum uint32
	olWorkNum    uint32
	isbn13       uint64
	pages        uint32
	coverID      uint32
	chunkIdx     uint32
	off          uint32
	length       uint32
	flags        uint8
}

func extractEdRef(payload []byte, chunkIdx, off uint32) (edRef, error) {
	if len(payload) < 28 {
		return edRef{}, fmt.Errorf("truncated temp edition record")
	}
	ref := edRef{
		olWorkNum:    binary.LittleEndian.Uint32(payload[0:4]),
		olEditionNum: binary.LittleEndian.Uint32(payload[4:8]),
		isbn13:       binary.LittleEndian.Uint64(payload[8:16]),
		pages:        binary.LittleEndian.Uint32(payload[16:20]),
		coverID:      binary.LittleEndian.Uint32(payload[20:24]),
		chunkIdx:     chunkIdx,
		off:          off,
		length:       uint32(len(payload)),
	}
	rest := payload[28:]
	tLen, n := binary.Uvarint(rest)
	if n <= 0 || tLen > uint64(len(rest)-n) {
		return edRef{}, fmt.Errorf("corrupt edition title length")
	}
	rest = rest[n+int(tLen):]
	i10Len, m := binary.Uvarint(rest)
	if m <= 0 || i10Len > uint64(len(rest)-m) {
		return edRef{}, fmt.Errorf("corrupt edition ISBN-10 length")
	}
	if i10Len > 0 {
		ref.flags |= edRefHasISBN10
	}
	return ref, nil
}

// compareEdRefs sorts by (OLEditionNum ASC, olWorkNum ASC), preferring richer
// records (valid ISBN-13 > ISBN-10 > cover > pages) before deterministic raw
// frame tie-breaking.
func compareEdRefs(a, b edRef, chunks []string) int {
	if c := cmp.Compare(a.olEditionNum, b.olEditionNum); c != 0 {
		return c
	}
	if c := cmp.Compare(a.olWorkNum, b.olWorkNum); c != 0 {
		return c
	}
	aHas13 := a.isbn13 != 0
	bHas13 := b.isbn13 != 0
	if aHas13 != bHas13 {
		if aHas13 {
			return -1
		}
		return 1
	}
	aHas10 := a.flags&edRefHasISBN10 != 0
	bHas10 := b.flags&edRefHasISBN10 != 0
	if aHas10 != bHas10 {
		if aHas10 {
			return -1
		}
		return 1
	}
	aHasCover := a.coverID != 0
	bHasCover := b.coverID != 0
	if aHasCover != bHasCover {
		if aHasCover {
			return -1
		}
		return 1
	}
	aHasPages := a.pages > 0
	bHasPages := b.pages > 0
	if aHasPages != bHasPages {
		if aHasPages {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.isbn13, b.isbn13); c != 0 {
		return c
	}
	if c := cmp.Compare(a.coverID, b.coverID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.pages, b.pages); c != 0 {
		return c
	}
	rawA := chunks[a.chunkIdx][a.off : a.off+a.length]
	rawB := chunks[b.chunkIdx][b.off : b.off+b.length]
	return cmp.Compare(rawA, rawB)
}

// bucketArena holds reusable decode/join scratch buffers for Pass 4 double-buffering.
// Two alternating arenas let bucket b+1 load, join, and sort while bucket b streams
// into olarchive.Writer.AddWork.
type bucketArena struct {
	works       []tempWork
	workIdx     map[uint32]int
	edRefs      []edRef
	edChunks    []string
	strSlab     strSlab
	contribSlab contribSlab
	workEdBuf   []olarchive.EditionRecord
	edCounts    []int
	edOffsets   []int
	edYears     []int16
	frameBuf    []byte
	chunkBuf    []byte
	chunkSpans  []lineSpan

	dupWorks       uint64
	dupEditions    uint64
	cappedEditions uint64
	err            error
}

func newBucketArena() *bucketArena {
	return &bucketArena{
		workIdx: make(map[uint32]int),
	}
}

func (a *bucketArena) reset() {
	// Zero pointer-bearing slice entries so the GC immediately reclaims the
	// previous bucket's string chunks while keeping outer capacities warm.
	clear(a.works)
	a.works = a.works[:0]
	clear(a.workIdx)
	a.edRefs = a.edRefs[:0]
	clear(a.edChunks)
	a.edChunks = a.edChunks[:0]
	a.strSlab.reset()
	a.contribSlab.reset()
	clear(a.workEdBuf)
	a.workEdBuf = a.workEdBuf[:0]
	a.edCounts = a.edCounts[:0]
	a.edOffsets = a.edOffsets[:0]
	a.edYears = a.edYears[:0]
	if cap(a.frameBuf) > maxRetainedChunkCap {
		a.frameBuf = nil
	} else {
		a.frameBuf = a.frameBuf[:0]
	}
	if cap(a.chunkBuf) > maxRetainedChunkCap {
		a.chunkBuf = nil
	} else {
		a.chunkBuf = a.chunkBuf[:0]
	}
	a.chunkSpans = a.chunkSpans[:0]
	a.dupWorks = 0
	a.dupEditions = 0
	a.cappedEditions = 0
	a.err = nil
}

// readFramesIntoChunks batches framed records from path into ~16 MiB chunks,
// converting each chunk into a single immutable Go string so decoded fields
// share backing storage with zero per-string heap allocations.
func readFramesIntoChunks(
	path string,
	arena *bucketArena,
	acceptPrefix func(payload []byte) bool,
	onChunk func(blob string, spans []lineSpan) error,
) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReaderSize(f, bucketIOBufBytes)
	var lenBuf [4]byte

	flushChunk := func() error {
		if len(arena.chunkSpans) == 0 {
			return nil
		}
		blob := string(arena.chunkBuf)
		err := onChunk(blob, arena.chunkSpans)
		arena.chunkBuf = arena.chunkBuf[:0]
		arena.chunkSpans = arena.chunkSpans[:0]
		return err
	}

	for {
		_, err := io.ReadFull(br, lenBuf[:])
		if err == io.EOF {
			return flushChunk()
		}
		if err != nil {
			return err
		}
		n := int(binary.LittleEndian.Uint32(lenBuf[:]))
		if acceptPrefix != nil {
			if cap(arena.frameBuf) < n {
				arena.frameBuf = make([]byte, n)
			} else {
				arena.frameBuf = arena.frameBuf[:n]
			}
			if _, err := io.ReadFull(br, arena.frameBuf); err != nil {
				return err
			}
			if !acceptPrefix(arena.frameBuf) {
				continue
			}
			if len(arena.chunkSpans) > 0 && len(arena.chunkBuf)+n > bucketChunkTargetBytes {
				if err := flushChunk(); err != nil {
					return err
				}
			}
			off := len(arena.chunkBuf)
			arena.chunkBuf = append(arena.chunkBuf, arena.frameBuf...)
			arena.chunkSpans = append(arena.chunkSpans, lineSpan{off: uint32(off), len: uint32(n)})
			continue
		}

		if len(arena.chunkSpans) > 0 && len(arena.chunkBuf)+n > bucketChunkTargetBytes {
			if err := flushChunk(); err != nil {
				return err
			}
		}
		off := len(arena.chunkBuf)
		if cap(arena.chunkBuf)-off < n {
			arena.chunkBuf = slices.Grow(arena.chunkBuf, n)
		}
		arena.chunkBuf = arena.chunkBuf[:off+n]
		if _, err := io.ReadFull(br, arena.chunkBuf[off:off+n]); err != nil {
			return err
		}
		arena.chunkSpans = append(arena.chunkSpans, lineSpan{off: uint32(off), len: uint32(n)})
	}
}

// prepareBucket loads, deduplicates, joins, and deterministically sorts one
// Pass 4 bucket inside arena, removing the consumed temporary files.
func prepareBucket(b int, workPath, edPath string, arena *bucketArena) {
	arena.reset()

	if err := readFramesIntoChunks(workPath, arena, nil, func(blob string, spans []lineSpan) error {
		for _, sp := range spans {
			tw, err := decodeTempWorkFromString(blob[sp.off:sp.off+sp.len], arena)
			if err != nil {
				return err
			}
			arena.works = append(arena.works, tw)
		}
		return nil
	}); err != nil {
		arena.err = fmt.Errorf("pass 4 (read work bucket %d): %w", b, err)
		return
	}
	_ = os.Remove(workPath)

	var dups int
	arena.works, dups = sortAndDedupeWorks(arena.works)
	arena.dupWorks = uint64(dups)
	if len(arena.works) == 0 {
		_ = os.Remove(edPath)
		return
	}

	for i := range arena.works {
		arena.workIdx[arena.works[i].rec.OLWorkNum] = i
	}

	acceptEd := func(payload []byte) bool {
		if len(payload) < 4 {
			return true
		}
		_, ok := arena.workIdx[binary.LittleEndian.Uint32(payload[0:4])]
		return ok
	}
	if err := readFramesIntoChunks(edPath, arena, acceptEd, func(blob string, spans []lineSpan) error {
		chunkIdx := uint32(len(arena.edChunks))
		arena.edChunks = append(arena.edChunks, blob)
		for _, sp := range spans {
			ref, err := extractEdRef(arena.chunkBuf[sp.off:sp.off+sp.len], chunkIdx, sp.off)
			if err != nil {
				return err
			}
			arena.edRefs = append(arena.edRefs, ref)
		}
		return nil
	}); err != nil {
		arena.err = fmt.Errorf("pass 4 (read edition bucket %d): %w", b, err)
		return
	}
	_ = os.Remove(edPath)

	if len(arena.edRefs) == 0 {
		return
	}

	// Sort compact pointer-free edRefs deterministically by (OLEditionNum ASC,
	// olWorkNum ASC, richest metadata first, raw frame tie-breaker) so parallel
	// Pass 3B write order never affects dedup winners, cap cutoffs, or embedded
	// edition ordering in ol-archive.bin.
	chunks := arena.edChunks
	slices.SortFunc(arena.edRefs, func(a, b edRef) int {
		return compareEdRefs(a, b, chunks)
	})

	// Deduplicate adjacent identical OLEditionNum values and count retained
	// editions per work without decoding discarded records or allocating seenEd.
	if cap(arena.edCounts) < len(arena.works) {
		arena.edCounts = make([]int, len(arena.works))
	} else {
		arena.edCounts = arena.edCounts[:len(arena.works)]
		clear(arena.edCounts)
	}

	kept := 0
	var lastAcceptedEd uint32
	for i := range arena.edRefs {
		ref := arena.edRefs[i]
		if kept > 0 && ref.olEditionNum == lastAcceptedEd {
			arena.dupEditions++
			continue
		}
		wi := arena.workIdx[ref.olWorkNum]
		if arena.edCounts[wi] >= maxEditionsPerWork {
			arena.cappedEditions++
			continue
		}
		lastAcceptedEd = ref.olEditionNum
		arena.edCounts[wi]++
		arena.edRefs[kept] = ref
		kept++
	}
	arena.edRefs = arena.edRefs[:kept]
	if kept == 0 {
		clear(arena.edChunks)
		arena.edChunks = arena.edChunks[:0]
		return
	}

	// Prefix-sum scatter retained editions directly from raw frames into a
	// single flat workEdBuf slice (preserving strictly ascending OLEditionNum).
	if cap(arena.edOffsets) < len(arena.works) {
		arena.edOffsets = make([]int, len(arena.works))
	} else {
		arena.edOffsets = arena.edOffsets[:len(arena.works)]
	}
	total := 0
	for i, cnt := range arena.edCounts {
		arena.edOffsets[i] = total
		total += cnt
	}
	if cap(arena.workEdBuf) < total {
		arena.workEdBuf = make([]olarchive.EditionRecord, total)
	} else {
		if total < len(arena.workEdBuf) {
			clear(arena.workEdBuf[total:])
		}
		arena.workEdBuf = arena.workEdBuf[:total]
	}
	for i := range arena.works {
		if cnt := arena.edCounts[i]; cnt > 0 {
			off := arena.edOffsets[i]
			arena.works[i].rec.Editions = arena.workEdBuf[off : off+cnt : off+cnt]
		} else {
			arena.works[i].rec.Editions = nil
		}
	}
	for i := range arena.edRefs {
		ref := arena.edRefs[i]
		raw := arena.edChunks[ref.chunkIdx][ref.off : ref.off+ref.length]
		te, err := decodeTempEditionFromString(raw, arena)
		if err != nil {
			arena.err = fmt.Errorf("pass 4 (decode edition bucket %d): %w", b, err)
			return
		}
		wi := arena.workIdx[ref.olWorkNum]
		pos := arena.edOffsets[wi]
		arena.workEdBuf[pos] = te.rec
		arena.edOffsets[wi] = pos + 1
	}

	// Derive missing FirstPublishYear from joined editions before archiving or
	// selecting L1 candidates, using arena.edYears to avoid per-work allocs.
	for i := range arena.works {
		rec := &arena.works[i].rec
		if rec.FirstPublishYear == 0 && len(rec.Editions) > 0 {
			rec.FirstPublishYear, arena.edYears = deriveFirstPublishYear(rec.Editions, arena.edYears)
		}
	}

	// Drop chunk slice references now that workEdBuf holds only the surviving
	// records' substrings (GC retains only chunks referenced by live strings).
	clear(arena.edChunks)
	arena.edChunks = arena.edChunks[:0]
	arena.edRefs = arena.edRefs[:0]
}

func compareTempWorks(a, b tempWork) int {
	if c := cmp.Compare(a.rec.OLWorkNum, b.rec.OLWorkNum); c != 0 {
		return c
	}
	if c := cmp.Compare(b.rev, a.rev); c != 0 {
		return c
	}
	// Deterministic content tie-breaker if two lines share (OLWorkNum, rev).
	if c := cmp.Compare(a.rec.Title, b.rec.Title); c != 0 {
		return c
	}
	if c := cmp.Compare(a.rec.Subtitle, b.rec.Subtitle); c != 0 {
		return c
	}
	aHasYear := a.rec.FirstPublishYear != 0
	bHasYear := b.rec.FirstPublishYear != 0
	if aHasYear != bHasYear {
		if aHasYear {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.rec.FirstPublishYear, b.rec.FirstPublishYear); c != 0 {
		return c
	}
	aHasCover := a.rec.CoverID != 0
	bHasCover := b.rec.CoverID != 0
	if aHasCover != bHasCover {
		if aHasCover {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.rec.CoverID, b.rec.CoverID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.rec.SeriesName, b.rec.SeriesName); c != 0 {
		return c
	}
	if c := cmp.Compare(a.rec.Description, b.rec.Description); c != 0 {
		return c
	}
	if c := slices.Compare(a.rec.Authors, b.rec.Authors); c != 0 {
		return c
	}
	return slices.Compare(a.rec.Subjects, b.rec.Subjects)
}

// sortAndDedupeWorks sorts works by (OLWorkNum ASC, rev DESC, content) and keeps
// only the winning entry for each duplicate OLWorkNum, clearing discarded tails.
func sortAndDedupeWorks(works []tempWork) (out []tempWork, dups int) {
	if len(works) == 0 {
		return nil, 0
	}
	slices.SortFunc(works, compareTempWorks)
	write := 0
	for i := range works {
		if write > 0 && works[i].rec.OLWorkNum == works[write-1].rec.OLWorkNum {
			dups++
			continue
		}
		works[write] = works[i]
		write++
	}
	if write < len(works) {
		clear(works[write:])
	}
	return works[:write], dups
}

// l1Candidate represents a candidate work for the hot L1 RAM snapshot.
type l1Candidate struct {
	olWorkNum uint32
	seedPop   uint16
}

// candidateWorse orders a min-heap so the WORST candidate sits at index 0:
// lower SeedPopularity is worse; on tie, larger OLWorkNum is worse.
func candidateWorse(a, b l1Candidate) bool {
	if a.seedPop != b.seedPop {
		return a.seedPop < b.seedPop
	}
	return a.olWorkNum > b.olWorkNum
}

type l1MinHeap struct {
	limit int
	items []l1Candidate
}

func (h *l1MinHeap) Len() int           { return len(h.items) }
func (h *l1MinHeap) Less(i, j int) bool { return candidateWorse(h.items[i], h.items[j]) }
func (h *l1MinHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *l1MinHeap) Push(x any)         { h.items = append(h.items, x.(l1Candidate)) }
func (h *l1MinHeap) Pop() any {
	n := len(h.items)
	v := h.items[n-1]
	h.items = h.items[:n-1]
	return v
}

func (h *l1MinHeap) offer(c l1Candidate) {
	if h.limit <= 0 {
		return
	}
	if len(h.items) < h.limit {
		heap.Push(h, c)
		return
	}
	// Replace root only if c is strictly better than the worst retained candidate.
	if candidateWorse(h.items[0], c) {
		h.items[0] = c
		heap.Fix(h, 0)
	}
}

func (h *l1MinHeap) sortedDesc() []l1Candidate {
	out := slices.Clone(h.items)
	slices.SortFunc(out, func(a, b l1Candidate) int {
		if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
			return c
		}
		return cmp.Compare(a.olWorkNum, b.olWorkNum)
	})
	return out
}
