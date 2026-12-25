package olarchive

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const fileIOBufBytes = 256 * 1024

// WriterOptions configures archive generation behavior.
type WriterOptions struct {
	// DisableColdIndex omits Section 5 (ColdVocab + ColdPostings) when true.
	DisableColdIndex bool
	// BlockTargetBytes sets the uncompressed target size for work data blocks (default 16 KiB).
	BlockTargetBytes int
	// CompressionLevel sets compress/flate level (0 uses flate.DefaultCompression).
	CompressionLevel int
	// TempDir specifies the directory for external sort run files (default: output file dir).
	TempDir string
	// SortChunkEntries caps entries buffered in RAM before spilling a sorted run file.
	SortChunkEntries int
	// MaxTermPostings caps stored postings per ultra-high-DF term in the cold index.
	MaxTermPostings int
	// BuildUnix overrides the header build timestamp (default: time.Now().Unix()).
	BuildUnix int64
}

func (o *WriterOptions) applyDefaults(outPath string) {
	if o.BlockTargetBytes <= 0 {
		o.BlockTargetBytes = DefaultBlockTarget
	}
	if o.CompressionLevel == 0 {
		o.CompressionLevel = flate.DefaultCompression
	}
	if o.TempDir == "" {
		o.TempDir = filepath.Dir(outPath)
	}
	if o.SortChunkEntries <= 0 {
		o.SortChunkEntries = DefaultSortChunkEntries
	}
	if o.MaxTermPostings <= 0 {
		o.MaxTermPostings = DefaultMaxTermPostings
	}
	if o.BuildUnix == 0 {
		o.BuildUnix = time.Now().UTC().Unix()
	}
}

type isbnSortEntry struct {
	isbn13       uint64
	seedPop      uint16
	olWorkNum    uint32
	olEditionNum uint32
}

type editionSortEntry struct {
	olEditionNum uint32
	seedPop      uint16
	olWorkNum    uint32
}

type postingSortEntry struct {
	term      string
	seedPop   uint16
	olWorkNum uint32
}

type recSpan struct {
	start int
	end   int
}

// Writer streams works into an immutable ol-archive.bin file atomically.
// Works must be added in strictly ascending OLWorkNum order.
type Writer struct {
	finalPath string
	tmpPath   string
	opts      WriterOptions

	f          *os.File
	bw         *bufio.Writer
	pos        uint64
	secHash    hash.Hash32
	secStart   uint64
	workBlocks uint64

	lastWorkNum  uint32
	workCount    uint64
	editionCount uint64
	isbnCount    uint64
	termCount    uint64

	header Header

	// Current uncompressed work block buffer.
	blockSpans  []recSpan
	blockBuf    []byte
	recScratch  []byte
	blockTarget int
	blockBytes  int
	edScratch   []byte
	compBuf     bytes.Buffer
	flateWriter *flate.Writer
	rawBlock    []byte

	// Works index writer (already sorted because works arrive in ascending OLWorkNum order).
	workIdxTmp     *os.File
	workIdxBW      *bufio.Writer
	workIdxEntries uint64

	// External sorters for ISBN, Edition, and optional Cold postings.
	isbnSorter    *extSorter[isbnSortEntry]
	editionSorter *extSorter[editionSortEntry]
	postingSorter *extSorter[postingSortEntry]

	// Scratch for tokenization.
	normBuf  []byte
	seenTerm map[string]struct{}

	closed bool
}

// NewWriter creates a new streaming archive writer targeting path.
// The archive is written to a unique temporary file in path's directory, fsynced,
// and atomically renamed on Close.
func NewWriter(path string, opts WriterOptions) (*Writer, error) {
	opts.applyDefaults(path)
	if opts.BlockTargetBytes > maxWorkBlockUncompressedBytes {
		return nil, fmt.Errorf("%w: BlockTargetBytes %d exceeds limit %d", ErrInvalidRecord, opts.BlockTargetBytes, maxWorkBlockUncompressedBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".olarchive-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpPath := f.Name()
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	workIdxTmp, err := os.CreateTemp(opts.TempDir, "olarchive-widx-*.tmp")
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	fw, err := flate.NewWriter(io.Discard, opts.CompressionLevel)
	if err != nil {
		_ = workIdxTmp.Close()
		_ = os.Remove(workIdxTmp.Name())
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}

	var flags uint16
	if !opts.DisableColdIndex {
		flags |= FlagHasColdIndex
	}

	w := &Writer{
		finalPath:   path,
		tmpPath:     tmpPath,
		opts:        opts,
		f:           f,
		bw:          bufio.NewWriterSize(f, fileIOBufBytes),
		secHash:     crc32.NewIEEE(),
		blockTarget: opts.BlockTargetBytes,
		flateWriter: fw,
		workIdxTmp:  workIdxTmp,
		workIdxBW:   bufio.NewWriterSize(workIdxTmp, fileIOBufBytes),
		header: Header{
			Magic:            Magic,
			Version:          Version,
			Flags:            flags,
			BuildUnix:        opts.BuildUnix,
			BlockTargetBytes: uint32(opts.BlockTargetBytes),
			PageBytes:        PageBytes,
		},
		isbnSorter: newExtSorter(
			opts.TempDir, "olarchive-isbn", opts.SortChunkEntries,
			func(a, b isbnSortEntry) int {
				if c := cmp.Compare(a.isbn13, b.isbn13); c != 0 {
					return c
				}
				if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
					return c
				}
				if c := cmp.Compare(a.olWorkNum, b.olWorkNum); c != 0 {
					return c
				}
				return cmp.Compare(a.olEditionNum, b.olEditionNum)
			},
			encodeISBNSortEntry,
			decodeISBNSortEntry,
		),
		editionSorter: newExtSorter(
			opts.TempDir, "olarchive-ed", opts.SortChunkEntries,
			func(a, b editionSortEntry) int {
				if c := cmp.Compare(a.olEditionNum, b.olEditionNum); c != 0 {
					return c
				}
				if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
					return c
				}
				return cmp.Compare(a.olWorkNum, b.olWorkNum)
			},
			encodeEditionSortEntry,
			decodeEditionSortEntry,
		),
	}

	if !opts.DisableColdIndex {
		w.seenTerm = make(map[string]struct{}, 32)
		w.postingSorter = newExtSorter(
			opts.TempDir, "olarchive-post", opts.SortChunkEntries,
			func(a, b postingSortEntry) int {
				if c := cmp.Compare(a.term, b.term); c != 0 {
					return c
				}
				if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
					return c
				}
				return cmp.Compare(a.olWorkNum, b.olWorkNum)
			},
			encodePostingSortEntry,
			decodePostingSortEntry,
		)
	}

	// Reserve Header + padding up to first 4 KiB page boundary for Section 1 (WorksData).
	var zeros [PageBytes]byte
	if _, err := w.bw.Write(zeros[:]); err != nil {
		_ = w.Abort()
		return nil, err
	}
	w.pos = PageBytes
	w.startSection()
	return w, nil
}

// Build writes a slice of works into path atomically. Works must be sorted by ascending OLWorkNum.
func Build(path string, works []WorkRecord, opts WriterOptions) (Stats, error) {
	w, err := NewWriter(path, opts)
	if err != nil {
		return Stats{}, err
	}
	for i := range works {
		if err := w.AddWork(works[i]); err != nil {
			_ = w.Abort()
			return Stats{}, err
		}
	}
	return w.Close()
}

func (w *Writer) startSection() {
	w.secStart = w.pos
	w.secHash.Reset()
}

func (w *Writer) endSection() SectionDesc {
	length := w.pos - w.secStart
	if length == 0 {
		return SectionDesc{Offset: w.secStart}
	}
	return SectionDesc{
		Offset: w.secStart,
		Length: length,
		CRC32:  w.secHash.Sum32(),
	}
}

func (w *Writer) writeSectionBytes(p []byte) error {
	if _, err := w.bw.Write(p); err != nil {
		return err
	}
	_, _ = w.secHash.Write(p)
	w.pos += uint64(len(p))
	return nil
}

func (w *Writer) alignPage() error {
	next := alignUp(w.pos, PageBytes)
	if next == w.pos {
		return nil
	}
	pad := int(next - w.pos)
	var zeros [PageBytes]byte
	if _, err := w.bw.Write(zeros[:pad]); err != nil {
		return err
	}
	w.pos = next
	return nil
}

// AddWork appends a work record (and all embedded editions) to the archive.
// Works must have nonzero OLWorkNum in strictly ascending order.
func (w *Writer) AddWork(rec WorkRecord) error {
	if w.closed {
		return ErrClosed
	}
	if rec.OLWorkNum == 0 {
		return fmt.Errorf("%w: OLWorkNum must be nonzero", ErrInvalidRecord)
	}
	if w.workCount > 0 && rec.OLWorkNum <= w.lastWorkNum {
		return fmt.Errorf("%w: got %d after %d", ErrOutOfOrder, rec.OLWorkNum, w.lastWorkNum)
	}

	// Normalize ISBN-10-only editions to canonical ISBN-13 without mutating the caller's slice.
	var eds []EditionRecord
	for i, ed := range rec.Editions {
		if ed.ISBN13 == 0 && ed.ISBN10 != "" {
			if derived, ok := ParseISBN13(ed.ISBN10); ok {
				if eds == nil {
					eds = slices.Clone(rec.Editions)
				}
				eds[i].ISBN13 = derived
			}
		}
	}
	if eds != nil {
		rec.Editions = eds
	}

	// Encode work record into scratch first so oversized records fail without mutating state.
	var edBuf []byte
	w.recScratch, edBuf = appendWorkTLV(w.recScratch[:0], rec, w.edScratch)
	w.edScratch = edBuf
	recLen := len(w.recScratch)

	// Single record must fit within the shared block uncompressed size limit including directory overhead.
	if uint64(4+2*4)+uint64(recLen) > maxWorkBlockUncompressedBytes {
		return fmt.Errorf("%w: work record %d encoded size %d exceeds max block size %d", ErrInvalidRecord, rec.OLWorkNum, recLen, maxWorkBlockUncompressedBytes)
	}

	// If adding this record would push the pending block past the limit, flush the current block first.
	if len(w.blockSpans) > 0 && uint64(4+(len(w.blockSpans)+2)*4)+uint64(w.blockBytes+recLen) > maxWorkBlockUncompressedBytes {
		if err := w.flushWorkBlock(); err != nil {
			return err
		}
	}

	start := len(w.blockBuf)
	w.blockBuf = append(w.blockBuf, w.recScratch...)
	end := len(w.blockBuf)
	w.blockSpans = append(w.blockSpans, recSpan{start: start, end: end})
	w.blockBytes += end - start

	// Record pending index metadata (blockOffset & blockLen patched on flushBlock).
	w.lastWorkNum = rec.OLWorkNum
	w.workCount++

	// Enqueue edition and ISBN index entries for external sort.
	for _, ed := range rec.Editions {
		if ed.OLEditionNum != 0 {
			if err := w.editionSorter.add(editionSortEntry{
				olEditionNum: ed.OLEditionNum,
				seedPop:      rec.SeedPopularity,
				olWorkNum:    rec.OLWorkNum,
			}); err != nil {
				return err
			}
		}
		if ed.ISBN13 != 0 {
			if err := w.isbnSorter.add(isbnSortEntry{
				isbn13:       ed.ISBN13,
				seedPop:      rec.SeedPopularity,
				olWorkNum:    rec.OLWorkNum,
				olEditionNum: ed.OLEditionNum,
			}); err != nil {
				return err
			}
		}
	}

	// Enqueue deduplicated cold search postings for this work.
	if w.postingSorter != nil {
		if err := w.indexWorkTerms(rec); err != nil {
			return err
		}
	}

	// Flush block once uncompressed payload reaches target size.
	if w.blockBytes >= w.blockTarget {
		if err := w.flushWorkBlock(); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) indexWorkTerms(rec WorkRecord) error {
	clear(w.seenTerm)
	emit := func(tok []byte) {
		if len(tok) == 0 || len(tok) > MaxTermLen {
			return
		}
		if _, dup := w.seenTerm[string(tok)]; dup {
			return
		}
		s := string(tok)
		w.seenTerm[s] = struct{}{}
	}
	if rec.Title != "" {
		w.normBuf = normalizeText(w.normBuf, rec.Title)
		eachToken(w.normBuf, emit)
	}
	if rec.Subtitle != "" {
		w.normBuf = normalizeText(w.normBuf, rec.Subtitle)
		eachToken(w.normBuf, emit)
	}
	for _, author := range rec.Authors {
		if author != "" {
			w.normBuf = normalizeText(w.normBuf, author)
			eachToken(w.normBuf, emit)
		}
	}
	for term := range w.seenTerm {
		if err := w.postingSorter.add(postingSortEntry{
			term:      term,
			seedPop:   rec.SeedPopularity,
			olWorkNum: rec.OLWorkNum,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) flushWorkBlock() error {
	n := len(w.blockSpans)
	if n == 0 {
		return nil
	}

	// Build raw block: recordCount(4) + offsets[(n+1)*4] + concatenated TLV payloads.
	offsetsBytes := uint64(4) + uint64(n+1)*4
	totalUncomp := offsetsBytes + uint64(w.blockBytes)
	if totalUncomp > maxWorkBlockUncompressedBytes {
		return fmt.Errorf("%w: work block uncompressed size %d exceeds limit %d", ErrInvalidRecord, totalUncomp, maxWorkBlockUncompressedBytes)
	}
	if uint64(cap(w.rawBlock)) < totalUncomp {
		w.rawBlock = make([]byte, int(totalUncomp))
	} else {
		w.rawBlock = w.rawBlock[:int(totalUncomp)]
	}
	binary.LittleEndian.PutUint32(w.rawBlock[0:4], uint32(n))
	off := int(offsetsBytes)
	for i, sp := range w.blockSpans {
		rb := w.blockBuf[sp.start:sp.end]
		binary.LittleEndian.PutUint32(w.rawBlock[4+i*4:8+i*4], uint32(off))
		copy(w.rawBlock[off:], rb)
		off += len(rb)
	}
	binary.LittleEndian.PutUint32(w.rawBlock[4+n*4:8+n*4], uint32(off))

	// Compress with flate; fall back to raw if compression does not shrink.
	w.compBuf.Reset()
	w.flateWriter.Reset(&w.compBuf)
	if _, err := w.flateWriter.Write(w.rawBlock); err != nil {
		return err
	}
	if err := w.flateWriter.Close(); err != nil {
		return err
	}

	flag := blockFlagFlate
	payload := w.compBuf.Bytes()
	if len(payload) >= len(w.rawBlock) {
		flag = blockFlagRaw
		payload = w.rawBlock
	}

	blockOffset := w.pos
	var hdr [blockHeaderBytes]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(w.rawBlock)))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	binary.LittleEndian.PutUint32(hdr[8:12], flag)

	blockCRC := crc32.NewIEEE()
	_, _ = blockCRC.Write(hdr[:])
	_, _ = blockCRC.Write(payload)
	var trailer [blockTrailerBytes]byte
	binary.LittleEndian.PutUint32(trailer[:], blockCRC.Sum32())

	if err := w.writeSectionBytes(hdr[:]); err != nil {
		return err
	}
	if err := w.writeSectionBytes(payload); err != nil {
		return err
	}
	if err := w.writeSectionBytes(trailer[:]); err != nil {
		return err
	}
	blockLen := uint32(w.pos - blockOffset)
	w.workBlocks++

	// Write index entries for every work in this block to the temp index stream.
	var entryBuf [workIdxEntryBytes]byte
	for i, sp := range w.blockSpans {
		workNum, err := peekWorkNum(w.blockBuf[sp.start:sp.end])
		if err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(entryBuf[0:4], workNum)
		binary.LittleEndian.PutUint32(entryBuf[4:8], uint32(i))
		binary.LittleEndian.PutUint64(entryBuf[8:16], blockOffset)
		binary.LittleEndian.PutUint32(entryBuf[16:20], blockLen)
		if _, err := w.workIdxBW.Write(entryBuf[:]); err != nil {
			return err
		}
		w.workIdxEntries++
	}

	w.blockSpans = w.blockSpans[:0]
	w.blockBuf = w.blockBuf[:0]
	w.blockBytes = 0
	return nil
}

func peekWorkNum(recBytes []byte) (uint32, error) {
	tag, payload, _, err := nextTLV(recBytes)
	if err != nil {
		return 0, err
	}
	if tag != wTagOLWorkNum || len(payload) != 4 {
		return 0, fmt.Errorf("%w: missing leading OLWorkNum TLV", ErrCorrupt)
	}
	return binary.LittleEndian.Uint32(payload), nil
}

// Close finalizes all sections, writes the header, fsyncs, and atomically renames the archive.
func (w *Writer) Close() (Stats, error) {
	if w.closed {
		return Stats{}, ErrClosed
	}
	w.closed = true

	fail := func(err error) (Stats, error) {
		w.cleanupAll()
		return Stats{}, err
	}

	// Finalize Section 1: WorksData.
	if err := w.flushWorkBlock(); err != nil {
		return fail(err)
	}
	w.header.WorksData = w.endSection()
	if err := w.alignPage(); err != nil {
		return fail(err)
	}

	// Finalize Section 2: WorksIndex (4 KiB pages).
	w.startSection()
	if err := w.writeWorksIndexSection(); err != nil {
		return fail(err)
	}
	w.header.WorksIndex = w.endSection()
	if err := w.alignPage(); err != nil {
		return fail(err)
	}

	// Finalize Section 3: ISBNIndex (4 KiB pages).
	w.startSection()
	if err := w.writeISBNIndexSection(); err != nil {
		return fail(err)
	}
	w.header.ISBNIndex = w.endSection()
	if err := w.alignPage(); err != nil {
		return fail(err)
	}

	// Finalize Section 4: EditionIndex (4 KiB pages).
	w.startSection()
	if err := w.writeEditionIndexSection(); err != nil {
		return fail(err)
	}
	w.header.EditionIndex = w.endSection()
	if err := w.alignPage(); err != nil {
		return fail(err)
	}

	// Finalize Section 5 (optional): ColdPostings + ColdVocab.
	if w.postingSorter != nil {
		if err := w.writeColdSections(); err != nil {
			return fail(err)
		}
	} else {
		w.header.ColdVocab = SectionDesc{Offset: w.pos}
		w.header.ColdPostings = SectionDesc{Offset: w.pos}
	}

	// Finalize Section 7 (optional): Blocked ISBN-13 Bloom filter.
	if err := w.writeISBNFilterSection(); err != nil {
		return fail(err)
	}

	w.header.FileSize = w.pos
	w.header.WorkCount = w.workCount
	w.header.EditionCount = w.editionCount
	w.header.ISBNCount = w.isbnCount
	w.header.TermCount = w.termCount
	w.header.WorkBlockCount = w.workBlocks

	if err := w.bw.Flush(); err != nil {
		return fail(err)
	}
	hdrBytes := encodeHeader(w.header)
	w.header.HeaderCRC32 = binary.LittleEndian.Uint32(hdrBytes[HeaderBytes-4 : HeaderBytes])
	if _, err := w.f.WriteAt(hdrBytes[:], 0); err != nil {
		return fail(err)
	}
	if err := w.f.Sync(); err != nil {
		return fail(err)
	}
	if err := w.f.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		w.cleanupTemps()
		return Stats{}, err
	}
	w.cleanupTemps()
	if err := os.Rename(w.tmpPath, w.finalPath); err != nil {
		_ = os.Remove(w.tmpPath)
		return Stats{}, err
	}
	syncDir(filepath.Dir(w.finalPath))

	return Stats{
		Header:            w.header,
		WorksIndexPages:   pageCount(w.header.WorksIndex.Length),
		ISBNIndexPages:    pageCount(w.header.ISBNIndex.Length),
		EditionIndexPages: pageCount(w.header.EditionIndex.Length),
		ColdVocabPages:    pageCount(w.header.ColdVocab.Length),
	}, nil
}

func syncDir(dir string) {
	df, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = df.Sync()
	_ = df.Close()
}

// Abort cancels archive building and removes all temporary files.
func (w *Writer) Abort() error {
	if w.closed {
		return nil
	}
	w.closed = true
	w.cleanupAll()
	return nil
}

func (w *Writer) cleanupAll() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	_ = os.Remove(w.tmpPath)
	w.cleanupTemps()
}

func (w *Writer) cleanupTemps() {
	if w.workIdxTmp != nil {
		name := w.workIdxTmp.Name()
		_ = w.workIdxTmp.Close()
		_ = os.Remove(name)
		w.workIdxTmp = nil
	}
	if w.isbnSorter != nil {
		w.isbnSorter.cleanup()
	}
	if w.editionSorter != nil {
		w.editionSorter.cleanup()
	}
	if w.postingSorter != nil {
		w.postingSorter.cleanup()
	}
}

func (w *Writer) writeWorksIndexSection() error {
	if err := w.workIdxBW.Flush(); err != nil {
		return err
	}
	if w.workIdxEntries == 0 {
		return nil
	}
	if _, err := w.workIdxTmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReaderSize(w.workIdxTmp, fileIOBufBytes)
	var page [PageBytes]byte
	var entry [workIdxEntryBytes]byte
	count := 0

	flushPage := func() error {
		if count == 0 {
			return nil
		}
		clear(page[pageHeaderBytes+count*workIdxEntryBytes : PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint16(page[0:2], uint16(count))
		binary.LittleEndian.PutUint16(page[2:4], 0)
		crc := crc32.ChecksumIEEE(page[:PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint32(page[PageBytes-pageTrailerBytes:], crc)
		count = 0
		return w.writeSectionBytes(page[:])
	}

	for i := uint64(0); i < w.workIdxEntries; i++ {
		if _, err := io.ReadFull(br, entry[:]); err != nil {
			return err
		}
		copy(page[pageHeaderBytes+count*workIdxEntryBytes:], entry[:])
		count++
		if count == worksPerPage {
			if err := flushPage(); err != nil {
				return err
			}
		}
	}
	return flushPage()
}

func (w *Writer) writeISBNIndexSection() error {
	var page [PageBytes]byte
	count := 0
	var havePrev bool
	var prevISBN uint64

	flushPage := func() error {
		if count == 0 {
			return nil
		}
		clear(page[pageHeaderBytes+count*isbnIdxEntryBytes : PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint16(page[0:2], uint16(count))
		binary.LittleEndian.PutUint16(page[2:4], 0)
		crc := crc32.ChecksumIEEE(page[:PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint32(page[PageBytes-pageTrailerBytes:], crc)
		count = 0
		return w.writeSectionBytes(page[:])
	}

	err := w.isbnSorter.iterate(func(e isbnSortEntry) error {
		// Deterministic canonical winner: sorted by (ISBN13 ASC, SeedPop DESC, OLWorkNum ASC, OLEditionNum ASC).
		if havePrev && e.isbn13 == prevISBN {
			return nil
		}
		havePrev = true
		prevISBN = e.isbn13
		off := pageHeaderBytes + count*isbnIdxEntryBytes
		binary.LittleEndian.PutUint64(page[off:off+8], e.isbn13)
		binary.LittleEndian.PutUint32(page[off+8:off+12], e.olWorkNum)
		binary.LittleEndian.PutUint32(page[off+12:off+16], e.olEditionNum)
		count++
		w.isbnCount++
		if count == isbnsPerPage {
			return flushPage()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flushPage()
}

func (w *Writer) writeISBNFilterSection() error {
	if w.isbnCount == 0 {
		w.header.ISBNFilter = SectionDesc{Offset: w.pos}
		return nil
	}
	if err := w.bw.Flush(); err != nil {
		return err
	}

	bf := newISBNBloom(w.isbnCount)
	sr := io.NewSectionReader(w.f, int64(w.header.ISBNIndex.Offset), int64(w.header.ISBNIndex.Length))
	br := bufio.NewReaderSize(sr, fileIOBufBytes)
	var page [PageBytes]byte
	pages := pageCount(w.header.ISBNIndex.Length)
	for i := range pages {
		if _, err := io.ReadFull(br, page[:]); err != nil {
			return err
		}
		if err := verifyPageCRC(&page); err != nil {
			return fmt.Errorf("isbn index page %d: %w", i, err)
		}
		cnt := int(binary.LittleEndian.Uint16(page[0:2]))
		if cnt <= 0 || cnt > isbnsPerPage {
			return fmt.Errorf("%w: invalid isbn index page %d count %d", ErrCorrupt, i, cnt)
		}
		for j := range cnt {
			off := pageHeaderBytes + j*isbnIdxEntryBytes
			bf.add(binary.LittleEndian.Uint64(page[off : off+8]))
		}
	}

	w.startSection()
	var outBuf [PageBytes]byte
	outOff := 0
	for i := uint64(0); i < bf.numBlocks; i++ {
		base := i * isbnBloomBlockWords
		for j := range isbnBloomBlockWords {
			binary.LittleEndian.PutUint64(outBuf[outOff+j*8:outOff+j*8+8], bf.words[base+uint64(j)])
		}
		outOff += isbnBloomBlockBytes
		if outOff == len(outBuf) {
			if err := w.writeSectionBytes(outBuf[:]); err != nil {
				return err
			}
			outOff = 0
		}
	}
	if outOff > 0 {
		if err := w.writeSectionBytes(outBuf[:outOff]); err != nil {
			return err
		}
	}
	w.header.ISBNFilter = w.endSection()
	w.header.Flags |= FlagHasISBNFilter
	return w.alignPage()
}

func (w *Writer) writeEditionIndexSection() error {
	var page [PageBytes]byte
	count := 0
	var havePrev bool
	var prevEd uint32

	flushPage := func() error {
		if count == 0 {
			return nil
		}
		clear(page[pageHeaderBytes+count*editionIdxEntryBytes : PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint16(page[0:2], uint16(count))
		binary.LittleEndian.PutUint16(page[2:4], 0)
		crc := crc32.ChecksumIEEE(page[:PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint32(page[PageBytes-pageTrailerBytes:], crc)
		count = 0
		return w.writeSectionBytes(page[:])
	}

	err := w.editionSorter.iterate(func(e editionSortEntry) error {
		if havePrev && e.olEditionNum == prevEd {
			return nil
		}
		havePrev = true
		prevEd = e.olEditionNum
		off := pageHeaderBytes + count*editionIdxEntryBytes
		binary.LittleEndian.PutUint32(page[off:off+4], e.olEditionNum)
		binary.LittleEndian.PutUint32(page[off+4:off+8], e.olWorkNum)
		count++
		w.editionCount++
		if count == editionsPerPage {
			return flushPage()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flushPage()
}

type compactPosting struct {
	olWorkNum uint32
	seedPop   uint16
}

func (w *Writer) writeColdSections() error {
	// Write ColdVocab to a temporary file while streaming ColdPostings directly to w.bw.
	vocabTmp, err := os.CreateTemp(w.opts.TempDir, "olarchive-vocab-*.tmp")
	if err != nil {
		return err
	}
	vocabTmpName := vocabTmp.Name()
	defer func() {
		_ = vocabTmp.Close()
		_ = os.Remove(vocabTmpName)
	}()
	vocabBW := bufio.NewWriterSize(vocabTmp, fileIOBufBytes)
	vocabHash := crc32.NewIEEE()
	var vocabLen uint64

	var vocabPage [PageBytes]byte
	vocabCount := 0
	bodyStart := PageBytes - pageTrailerBytes

	flushVocabPage := func() error {
		if vocabCount == 0 {
			return nil
		}
		clear(vocabPage[pageHeaderBytes+vocabCount*2 : bodyStart])
		binary.LittleEndian.PutUint16(vocabPage[0:2], uint16(vocabCount))
		binary.LittleEndian.PutUint16(vocabPage[2:4], 0)
		crc := crc32.ChecksumIEEE(vocabPage[:PageBytes-pageTrailerBytes])
		binary.LittleEndian.PutUint32(vocabPage[PageBytes-pageTrailerBytes:], crc)
		if _, err := vocabBW.Write(vocabPage[:]); err != nil {
			return err
		}
		_, _ = vocabHash.Write(vocabPage[:])
		vocabLen += PageBytes
		vocabCount = 0
		bodyStart = PageBytes - pageTrailerBytes
		return nil
	}

	addVocabEntry := func(term string, postOff uint64, postLen, docCount uint32) error {
		entryLen := vocabFixedBytes + len(term)
		dirEnd := pageHeaderBytes + (vocabCount+1)*2
		if dirEnd+entryLen > bodyStart {
			if err := flushVocabPage(); err != nil {
				return err
			}
			dirEnd = pageHeaderBytes + 2
		}
		bodyStart -= entryLen
		pos := bodyStart
		binary.LittleEndian.PutUint64(vocabPage[pos:pos+8], postOff)
		binary.LittleEndian.PutUint32(vocabPage[pos+8:pos+12], postLen)
		binary.LittleEndian.PutUint32(vocabPage[pos+12:pos+16], docCount)
		binary.LittleEndian.PutUint16(vocabPage[pos+16:pos+18], uint16(len(term)))
		copy(vocabPage[pos+18:], term)
		binary.LittleEndian.PutUint16(vocabPage[pageHeaderBytes+vocabCount*2:dirEnd], uint16(bodyStart))
		vocabCount++
		w.termCount++
		return nil
	}

	// Section 5B: ColdPostings.
	w.startSection()
	var (
		curTerm  string
		haveTerm bool
		postings []compactPosting
		trunc    bool
		rawPost  []byte
	)

	flushTerm := func() error {
		if !haveTerm || len(postings) == 0 {
			return nil
		}
		// Sort kept postings by ascending OLWorkNum for delta-varint encoding & fast merge intersection.
		slices.SortFunc(postings, func(a, b compactPosting) int {
			return cmp.Compare(a.olWorkNum, b.olWorkNum)
		})
		rawPost = rawPost[:0]
		var prev uint32
		for _, p := range postings {
			delta := p.olWorkNum - prev
			prev = p.olWorkNum
			rawPost = binary.AppendUvarint(rawPost, uint64(delta))
			rawPost = binary.AppendUvarint(rawPost, uint64(p.seedPop))
		}
		postOff := w.pos
		var hdr [postingHeaderBytes]byte
		binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(postings)))
		binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(rawPost)))
		var flags uint32
		if trunc {
			flags |= postingFlagTrunc
		}
		binary.LittleEndian.PutUint32(hdr[8:12], flags)
		pcrc := crc32.NewIEEE()
		_, _ = pcrc.Write(hdr[:])
		_, _ = pcrc.Write(rawPost)
		var tr [postingTrailerBytes]byte
		binary.LittleEndian.PutUint32(tr[:], pcrc.Sum32())

		if err := w.writeSectionBytes(hdr[:]); err != nil {
			return err
		}
		if err := w.writeSectionBytes(rawPost); err != nil {
			return err
		}
		if err := w.writeSectionBytes(tr[:]); err != nil {
			return err
		}
		postLen := uint32(w.pos - postOff)
		if err := addVocabEntry(curTerm, postOff, postLen, uint32(len(postings))); err != nil {
			return err
		}
		postings = postings[:0]
		trunc = false
		return nil
	}

	err = w.postingSorter.iterate(func(e postingSortEntry) error {
		if !haveTerm || e.term != curTerm {
			if err := flushTerm(); err != nil {
				return err
			}
			curTerm = e.term
			haveTerm = true
		}
		if len(postings) >= w.opts.MaxTermPostings {
			trunc = true
			return nil
		}
		postings = append(postings, compactPosting{
			olWorkNum: e.olWorkNum,
			seedPop:   e.seedPop,
		})
		return nil
	})
	if err != nil {
		return err
	}
	if err := flushTerm(); err != nil {
		return err
	}
	if err := flushVocabPage(); err != nil {
		return err
	}
	if err := vocabBW.Flush(); err != nil {
		return err
	}
	w.header.ColdPostings = w.endSection()
	if err := w.alignPage(); err != nil {
		return err
	}

	// Copy ColdVocab section cleanly onto page-aligned offset.
	w.startSection()
	if vocabLen > 0 {
		if _, err := vocabTmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyBuffer(w.bw, vocabTmp, make([]byte, fileIOBufBytes)); err != nil {
			return err
		}
		w.pos += vocabLen
		w.header.ColdVocab = SectionDesc{
			Offset: w.secStart,
			Length: vocabLen,
			CRC32:  vocabHash.Sum32(),
		}
	} else {
		w.header.ColdVocab = SectionDesc{Offset: w.pos}
	}
	return w.alignPage()
}

func encodeISBNSortEntry(dst []byte, e isbnSortEntry) []byte {
	var b [18]byte
	binary.LittleEndian.PutUint64(b[0:8], e.isbn13)
	binary.LittleEndian.PutUint16(b[8:10], e.seedPop)
	binary.LittleEndian.PutUint32(b[10:14], e.olWorkNum)
	binary.LittleEndian.PutUint32(b[14:18], e.olEditionNum)
	return append(dst, b[:]...)
}

func decodeISBNSortEntry(src []byte) (isbnSortEntry, error) {
	if len(src) != 18 {
		return isbnSortEntry{}, fmt.Errorf("%w: bad isbn sort record len %d", ErrCorrupt, len(src))
	}
	return isbnSortEntry{
		isbn13:       binary.LittleEndian.Uint64(src[0:8]),
		seedPop:      binary.LittleEndian.Uint16(src[8:10]),
		olWorkNum:    binary.LittleEndian.Uint32(src[10:14]),
		olEditionNum: binary.LittleEndian.Uint32(src[14:18]),
	}, nil
}

func encodeEditionSortEntry(dst []byte, e editionSortEntry) []byte {
	var b [10]byte
	binary.LittleEndian.PutUint32(b[0:4], e.olEditionNum)
	binary.LittleEndian.PutUint16(b[4:6], e.seedPop)
	binary.LittleEndian.PutUint32(b[6:10], e.olWorkNum)
	return append(dst, b[:]...)
}

func decodeEditionSortEntry(src []byte) (editionSortEntry, error) {
	if len(src) != 10 {
		return editionSortEntry{}, fmt.Errorf("%w: bad edition sort record len %d", ErrCorrupt, len(src))
	}
	return editionSortEntry{
		olEditionNum: binary.LittleEndian.Uint32(src[0:4]),
		seedPop:      binary.LittleEndian.Uint16(src[4:6]),
		olWorkNum:    binary.LittleEndian.Uint32(src[6:10]),
	}, nil
}

func encodePostingSortEntry(dst []byte, e postingSortEntry) []byte {
	var b [6]byte
	binary.LittleEndian.PutUint16(b[0:2], e.seedPop)
	binary.LittleEndian.PutUint32(b[2:6], e.olWorkNum)
	dst = append(dst, b[:]...)
	return append(dst, e.term...)
}

func decodePostingSortEntry(src []byte) (postingSortEntry, error) {
	if len(src) < 6 {
		return postingSortEntry{}, fmt.Errorf("%w: bad posting sort record len %d", ErrCorrupt, len(src))
	}
	return postingSortEntry{
		seedPop:   binary.LittleEndian.Uint16(src[0:2]),
		olWorkNum: binary.LittleEndian.Uint32(src[2:6]),
		term:      string(src[6:]),
	}, nil
}
