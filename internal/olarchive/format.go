// Package olarchive implements an immutable, single-file, read-only L2 Open Library
// archive (ol-archive.bin) designed for pure-Go stdlib deployment at ~20M editions.
//
// File layout (little-endian, 4 KiB-aligned sections):
//
//	Offset 0:   Header (256 bytes, magic "OLA1", version 1, trailing CRC32)
//	Section 1:  WorksData — framed 16 KiB (target) flate-compressed TLV work blocks with trailing CRC32
//	Section 2:  WorksIndex — 4 KiB sorted pages of (OLWorkNum, InBlockIdx, BlockOffset, BlockLen) + CRC32
//	Section 3:  ISBNIndex — 4 KiB sorted pages of (ISBN13, OLWorkNum, OLEditionNum) + CRC32
//	Section 4:  EditionIndex — 4 KiB sorted pages of (OLEditionNum, OLWorkNum) + CRC32
//	Section 5A: ColdVocab (optional) — 4 KiB sorted term pages with uint16 offset dir + CRC32
//	Section 5B: ColdPostings (optional) — delta-varint (OLWorkNum, SeedPopularity) lists + CRC32
//	Section 7:  ISBNFilter (optional) — 512-bit blocked Bloom filter ([]uint64) + CRC32
//
// Reads use read-only mmap when available (with pread fallback) and a pointer-free
// slab cache for decompressed work blocks. Reader is safe for heavy concurrent use.
package olarchive

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
)

const (
	// Magic identifies an Open Library archive file.
	Magic = "OLA1"
	// Version is the current binary format version.
	Version uint16 = 1

	// HeaderBytes is the fixed size of the archive header.
	HeaderBytes = 256
	// PageBytes is the fixed alignment and page size for index sections.
	PageBytes = 4096
	// DefaultBlockTarget is the default uncompressed target size for work data blocks.
	DefaultBlockTarget = 16 * 1024
	// DefaultMaxTermPostings caps stored postings per ultra-high-DF term in the cold index.
	DefaultMaxTermPostings = 8192
	// DefaultSortChunkEntries is the default in-memory entry budget per external-sort run.
	DefaultSortChunkEntries = 262144
	// MaxTermLen is the maximum UTF-8 byte length of an indexed cold-search token.
	MaxTermLen = 256

	// FlagHasColdIndex indicates Section 5 (ColdVocab + ColdPostings) is present.
	FlagHasColdIndex uint16 = 1 << 0
	// FlagHasISBNFilter indicates Section 7 (ISBNFilter blocked Bloom filter) is present.
	FlagHasISBNFilter uint16 = 1 << 1

	// Format values for EditionRecord.Format.
	FormatUnknown   uint8 = 0
	FormatPrint     uint8 = 1
	FormatEbook     uint8 = 2
	FormatAudiobook uint8 = 3

	blockHeaderBytes  = 12
	blockTrailerBytes = 4
	blockFlagRaw      = uint32(0)
	blockFlagFlate    = uint32(1)

	maxPooledScratchBytes         = 256 << 10                                 // 256 KiB cap prevents oversized blocks pinning memory in sync.Pool
	maxWorkBlockUncompressedBytes = 64 << 20                                  // 64 MiB hard cap shared by writer, reader, and Verify
	maxWorkBlockCompressedBytes   = maxWorkBlockUncompressedBytes + (1 << 20) // headroom for raw/slightly expanded payloads
	maxWorkBlockFrameBytes        = blockHeaderBytes + maxWorkBlockCompressedBytes + blockTrailerBytes

	pageHeaderBytes  = 4
	pageTrailerBytes = 4

	workIdxEntryBytes    = 20
	worksPerPage         = (PageBytes - pageHeaderBytes - pageTrailerBytes) / workIdxEntryBytes // 204
	isbnIdxEntryBytes    = 16
	isbnsPerPage         = (PageBytes - pageHeaderBytes - pageTrailerBytes) / isbnIdxEntryBytes // 255
	editionIdxEntryBytes = 8
	editionsPerPage      = (PageBytes - pageHeaderBytes - pageTrailerBytes) / editionIdxEntryBytes // 510

	vocabFixedBytes = 18 // postOff(8) + postLen(4) + docCount(4) + termLen(2)

	postingHeaderBytes  = 12 // docCount(4) + rawLen(4) + flags(4)
	postingTrailerBytes = 4  // crc32(4)
	postingFlagTrunc    = uint32(1 << 0)
)

// Sentinel errors returned by olarchive operations.
var (
	ErrInvalidMagic       = errors.New("olarchive: invalid magic")
	ErrUnsupportedVersion = errors.New("olarchive: unsupported format version")
	ErrCorrupt            = errors.New("olarchive: corrupt archive")
	ErrOutOfOrder         = errors.New("olarchive: works must be added in strictly ascending OLWorkNum order")
	ErrInvalidRecord      = errors.New("olarchive: invalid record")
	ErrClosed             = errors.New("olarchive: reader or writer closed")
)

// Contributor describes a secondary creator (translator, narrator, editor, etc.) on an edition.
type Contributor struct {
	Name string
	Role string
}

// EditionRecord stores a single Open Library edition embedded within its parent WorkRecord.
type EditionRecord struct {
	OLEditionNum uint32
	Title        string
	ISBN13       uint64
	ISBN10       string
	Format       uint8
	Pages        uint32
	PublishYear  int16
	Publisher    string
	Language     string
	CoverID      uint32
	Contributors []Contributor
	Abridged     bool
}

// WorkRecord stores a single Open Library work and all of its editions.
type WorkRecord struct {
	OLWorkNum        uint32
	Title            string
	Subtitle         string
	Authors          []string
	FirstPublishYear int16
	SeedPopularity   uint16
	CoverID          uint32
	SeriesName       string
	SeriesPosition   string
	Description      string
	Subjects         []string
	Editions         []EditionRecord
}

// ColdHit is a lightweight hit returned by SearchColdHits before fetching WorkRecord payloads.
type ColdHit struct {
	OLWorkNum      uint32
	SeedPopularity uint16
	Score          uint32
}

// SectionDesc describes the byte range and checksum of an archive section.
type SectionDesc struct {
	Offset uint64
	Length uint64
	CRC32  uint32
}

// Header captures the fixed 256-byte archive header.
type Header struct {
	Magic            string
	Version          uint16
	Flags            uint16
	BuildUnix        int64
	FileSize         uint64
	WorkCount        uint64
	EditionCount     uint64
	ISBNCount        uint64
	TermCount        uint64
	WorkBlockCount   uint64
	BlockTargetBytes uint32
	PageBytes        uint32
	WorksData        SectionDesc
	WorksIndex       SectionDesc
	ISBNIndex        SectionDesc
	EditionIndex     SectionDesc
	ColdVocab        SectionDesc
	ColdPostings     SectionDesc
	ISBNFilter       SectionDesc
	HeaderCRC32      uint32
}

// HasColdIndex reports whether the archive includes the optional cold inverted index.
func (h Header) HasColdIndex() bool {
	return h.Flags&FlagHasColdIndex != 0
}

// HasISBNFilter reports whether the archive includes the optional blocked ISBN-13 Bloom filter.
func (h Header) HasISBNFilter() bool {
	return h.Flags&FlagHasISBNFilter != 0
}

// Stats summarizes archive counts, layout sizes, and section metadata.
type Stats struct {
	Header
	WorksIndexPages   int
	ISBNIndexPages    int
	EditionIndexPages int
	ColdVocabPages    int
}

func alignUp(v, align uint64) uint64 {
	if align == 0 {
		return v
	}
	rem := v % align
	if rem == 0 {
		return v
	}
	return v + (align - rem)
}

func pageCount(length uint64) int {
	if length == 0 {
		return 0
	}
	return int(length / PageBytes)
}

func putSectionDesc(dst []byte, s SectionDesc) {
	binary.LittleEndian.PutUint64(dst[0:8], s.Offset)
	binary.LittleEndian.PutUint64(dst[8:16], s.Length)
	binary.LittleEndian.PutUint32(dst[16:20], s.CRC32)
	binary.LittleEndian.PutUint32(dst[20:24], 0)
}

func getSectionDesc(src []byte) SectionDesc {
	return SectionDesc{
		Offset: binary.LittleEndian.Uint64(src[0:8]),
		Length: binary.LittleEndian.Uint64(src[8:16]),
		CRC32:  binary.LittleEndian.Uint32(src[16:20]),
	}
}

func encodeHeader(h Header) [HeaderBytes]byte {
	var buf [HeaderBytes]byte
	copy(buf[0:4], Magic)
	binary.LittleEndian.PutUint16(buf[4:6], h.Version)
	binary.LittleEndian.PutUint16(buf[6:8], h.Flags)
	binary.LittleEndian.PutUint64(buf[8:16], uint64(h.BuildUnix))
	binary.LittleEndian.PutUint64(buf[16:24], h.FileSize)
	binary.LittleEndian.PutUint64(buf[24:32], h.WorkCount)
	binary.LittleEndian.PutUint64(buf[32:40], h.EditionCount)
	binary.LittleEndian.PutUint64(buf[40:48], h.ISBNCount)
	binary.LittleEndian.PutUint64(buf[48:56], h.TermCount)
	binary.LittleEndian.PutUint32(buf[56:60], h.BlockTargetBytes)
	binary.LittleEndian.PutUint32(buf[60:64], h.PageBytes)
	putSectionDesc(buf[64:88], h.WorksData)
	putSectionDesc(buf[88:112], h.WorksIndex)
	putSectionDesc(buf[112:136], h.ISBNIndex)
	putSectionDesc(buf[136:160], h.EditionIndex)
	putSectionDesc(buf[160:184], h.ColdVocab)
	putSectionDesc(buf[184:208], h.ColdPostings)
	binary.LittleEndian.PutUint64(buf[208:216], h.WorkBlockCount)
	putSectionDesc(buf[216:240], h.ISBNFilter)
	sum := crc32.ChecksumIEEE(buf[:HeaderBytes-4])
	binary.LittleEndian.PutUint32(buf[HeaderBytes-4:HeaderBytes], sum)
	return buf
}

func decodeHeader(buf []byte) (Header, error) {
	if len(buf) < HeaderBytes {
		return Header{}, fmt.Errorf("%w: truncated header (%d bytes)", ErrCorrupt, len(buf))
	}
	magic := string(buf[0:4])
	if magic != Magic {
		return Header{}, fmt.Errorf("%w: got %q", ErrInvalidMagic, magic)
	}
	wantCRC := binary.LittleEndian.Uint32(buf[HeaderBytes-4 : HeaderBytes])
	gotCRC := crc32.ChecksumIEEE(buf[:HeaderBytes-4])
	if wantCRC != gotCRC {
		return Header{}, fmt.Errorf("%w: header CRC mismatch (got %08x, want %08x)", ErrCorrupt, gotCRC, wantCRC)
	}
	ver := binary.LittleEndian.Uint16(buf[4:6])
	if ver != Version {
		return Header{}, fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
	}
	h := Header{
		Magic:            magic,
		Version:          ver,
		Flags:            binary.LittleEndian.Uint16(buf[6:8]),
		BuildUnix:        int64(binary.LittleEndian.Uint64(buf[8:16])),
		FileSize:         binary.LittleEndian.Uint64(buf[16:24]),
		WorkCount:        binary.LittleEndian.Uint64(buf[24:32]),
		EditionCount:     binary.LittleEndian.Uint64(buf[32:40]),
		ISBNCount:        binary.LittleEndian.Uint64(buf[40:48]),
		TermCount:        binary.LittleEndian.Uint64(buf[48:56]),
		WorkBlockCount:   binary.LittleEndian.Uint64(buf[208:216]),
		BlockTargetBytes: binary.LittleEndian.Uint32(buf[56:60]),
		PageBytes:        binary.LittleEndian.Uint32(buf[60:64]),
		WorksData:        getSectionDesc(buf[64:88]),
		WorksIndex:       getSectionDesc(buf[88:112]),
		ISBNIndex:        getSectionDesc(buf[112:136]),
		EditionIndex:     getSectionDesc(buf[136:160]),
		ColdVocab:        getSectionDesc(buf[160:184]),
		ColdPostings:     getSectionDesc(buf[184:208]),
		ISBNFilter:       getSectionDesc(buf[216:240]),
		HeaderCRC32:      wantCRC,
	}
	if h.PageBytes != PageBytes {
		return Header{}, fmt.Errorf("%w: unexpected page size %d", ErrCorrupt, h.PageBytes)
	}
	return h, nil
}

// TLV tags for WorkRecord.
const (
	wTagTitle            byte = 1
	wTagSubtitle         byte = 2
	wTagAuthor           byte = 3
	wTagFirstPublishYear byte = 4
	wTagSeedPopularity   byte = 5
	wTagCoverID          byte = 6
	wTagSeriesName       byte = 7
	wTagSeriesPosition   byte = 8
	wTagDescription      byte = 9
	wTagSubject          byte = 10
	wTagEdition          byte = 11
	wTagOLWorkNum        byte = 12
)

// TLV tags for EditionRecord.
const (
	eTagOLEditionNum byte = 1
	eTagTitle        byte = 2
	eTagISBN13       byte = 3
	eTagISBN10       byte = 4
	eTagFormat       byte = 5
	eTagPages        byte = 6
	eTagPublishYear  byte = 7
	eTagPublisher    byte = 8
	eTagLanguage     byte = 9
	eTagCoverID      byte = 10
	eTagContributor  byte = 11
	eTagAbridged     byte = 12
)

func appendTLVBytes(dst []byte, tag byte, payload []byte) []byte {
	dst = append(dst, tag)
	dst = binary.AppendUvarint(dst, uint64(len(payload)))
	return append(dst, payload...)
}

func appendTLVString(dst []byte, tag byte, s string) []byte {
	if s == "" {
		return dst
	}
	dst = append(dst, tag)
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func appendTLVUint16(dst []byte, tag byte, v uint16) []byte {
	if v == 0 {
		return dst
	}
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], v)
	return appendTLVBytes(dst, tag, b[:])
}

func appendTLVUint32(dst []byte, tag byte, v uint32) []byte {
	if v == 0 {
		return dst
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return appendTLVBytes(dst, tag, b[:])
}

func appendTLVUint64(dst []byte, tag byte, v uint64) []byte {
	if v == 0 {
		return dst
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return appendTLVBytes(dst, tag, b[:])
}

func appendWorkTLV(dst []byte, w WorkRecord, edScratch []byte) ([]byte, []byte) {
	dst = appendTLVUint32(dst, wTagOLWorkNum, w.OLWorkNum)
	dst = appendTLVString(dst, wTagTitle, w.Title)
	dst = appendTLVString(dst, wTagSubtitle, w.Subtitle)
	for _, a := range w.Authors {
		if a != "" {
			dst = appendTLVString(dst, wTagAuthor, a)
		}
	}
	if w.FirstPublishYear != 0 {
		dst = appendTLVUint16(dst, wTagFirstPublishYear, uint16(w.FirstPublishYear))
	}
	dst = appendTLVUint16(dst, wTagSeedPopularity, w.SeedPopularity)
	dst = appendTLVUint32(dst, wTagCoverID, w.CoverID)
	dst = appendTLVString(dst, wTagSeriesName, w.SeriesName)
	dst = appendTLVString(dst, wTagSeriesPosition, w.SeriesPosition)
	dst = appendTLVString(dst, wTagDescription, w.Description)
	for _, s := range w.Subjects {
		if s != "" {
			dst = appendTLVString(dst, wTagSubject, s)
		}
	}
	for _, ed := range w.Editions {
		edScratch = appendEditionTLV(edScratch[:0], ed)
		dst = appendTLVBytes(dst, wTagEdition, edScratch)
	}
	return dst, edScratch
}

func appendEditionTLV(dst []byte, ed EditionRecord) []byte {
	dst = appendTLVUint32(dst, eTagOLEditionNum, ed.OLEditionNum)
	dst = appendTLVString(dst, eTagTitle, ed.Title)
	dst = appendTLVUint64(dst, eTagISBN13, ed.ISBN13)
	dst = appendTLVString(dst, eTagISBN10, ed.ISBN10)
	if ed.Format != 0 {
		dst = appendTLVBytes(dst, eTagFormat, []byte{ed.Format})
	}
	dst = appendTLVUint32(dst, eTagPages, ed.Pages)
	if ed.PublishYear != 0 {
		dst = appendTLVUint16(dst, eTagPublishYear, uint16(ed.PublishYear))
	}
	dst = appendTLVString(dst, eTagPublisher, ed.Publisher)
	dst = appendTLVString(dst, eTagLanguage, ed.Language)
	dst = appendTLVUint32(dst, eTagCoverID, ed.CoverID)
	for _, c := range ed.Contributors {
		if c.Name == "" && c.Role == "" {
			continue
		}
		dst = append(dst, eTagContributor)
		var nlBuf [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(nlBuf[:], uint64(len(c.Name)))
		total := n + len(c.Name) + len(c.Role)
		dst = binary.AppendUvarint(dst, uint64(total))
		dst = append(dst, nlBuf[:n]...)
		dst = append(dst, c.Name...)
		dst = append(dst, c.Role...)
	}
	if ed.Abridged {
		dst = appendTLVBytes(dst, eTagAbridged, []byte{1})
	}
	return dst
}

func nextTLV(src []byte) (tag byte, payload, rest []byte, err error) {
	if len(src) < 2 {
		return 0, nil, nil, fmt.Errorf("%w: truncated TLV field", ErrCorrupt)
	}
	tag = src[0]
	n, read := binary.Uvarint(src[1:])
	if read <= 0 {
		return 0, nil, nil, fmt.Errorf("%w: invalid TLV length varint", ErrCorrupt)
	}
	start := 1 + read
	if n > uint64(len(src)-start) {
		return 0, nil, nil, fmt.Errorf("%w: TLV payload out of bounds", ErrCorrupt)
	}
	end := start + int(n)
	return tag, src[start:end], src[end:], nil
}

func decodeWorkTLV(src []byte) (WorkRecord, error) {
	var w WorkRecord
	for len(src) > 0 {
		tag, payload, rest, err := nextTLV(src)
		if err != nil {
			return WorkRecord{}, err
		}
		src = rest
		switch tag {
		case wTagOLWorkNum:
			if len(payload) != 4 {
				return WorkRecord{}, fmt.Errorf("%w: invalid OLWorkNum length %d", ErrCorrupt, len(payload))
			}
			w.OLWorkNum = binary.LittleEndian.Uint32(payload)
		case wTagTitle:
			w.Title = string(payload)
		case wTagSubtitle:
			w.Subtitle = string(payload)
		case wTagAuthor:
			w.Authors = append(w.Authors, string(payload))
		case wTagFirstPublishYear:
			if len(payload) != 2 {
				return WorkRecord{}, fmt.Errorf("%w: invalid FirstPublishYear length %d", ErrCorrupt, len(payload))
			}
			w.FirstPublishYear = int16(binary.LittleEndian.Uint16(payload))
		case wTagSeedPopularity:
			if len(payload) != 2 {
				return WorkRecord{}, fmt.Errorf("%w: invalid SeedPopularity length %d", ErrCorrupt, len(payload))
			}
			w.SeedPopularity = binary.LittleEndian.Uint16(payload)
		case wTagCoverID:
			if len(payload) != 4 {
				return WorkRecord{}, fmt.Errorf("%w: invalid CoverID length %d", ErrCorrupt, len(payload))
			}
			w.CoverID = binary.LittleEndian.Uint32(payload)
		case wTagSeriesName:
			w.SeriesName = string(payload)
		case wTagSeriesPosition:
			w.SeriesPosition = string(payload)
		case wTagDescription:
			w.Description = string(payload)
		case wTagSubject:
			w.Subjects = append(w.Subjects, string(payload))
		case wTagEdition:
			ed, err := decodeEditionTLV(payload)
			if err != nil {
				return WorkRecord{}, err
			}
			w.Editions = append(w.Editions, ed)
		}
	}
	return w, nil
}

func decodeEditionTLV(src []byte) (EditionRecord, error) {
	var ed EditionRecord
	for len(src) > 0 {
		tag, payload, rest, err := nextTLV(src)
		if err != nil {
			return EditionRecord{}, err
		}
		src = rest
		switch tag {
		case eTagOLEditionNum:
			if len(payload) != 4 {
				return EditionRecord{}, fmt.Errorf("%w: invalid OLEditionNum length %d", ErrCorrupt, len(payload))
			}
			ed.OLEditionNum = binary.LittleEndian.Uint32(payload)
		case eTagTitle:
			ed.Title = string(payload)
		case eTagISBN13:
			if len(payload) != 8 {
				return EditionRecord{}, fmt.Errorf("%w: invalid ISBN13 length %d", ErrCorrupt, len(payload))
			}
			ed.ISBN13 = binary.LittleEndian.Uint64(payload)
		case eTagISBN10:
			ed.ISBN10 = string(payload)
		case eTagFormat:
			if len(payload) != 1 {
				return EditionRecord{}, fmt.Errorf("%w: invalid Format length %d", ErrCorrupt, len(payload))
			}
			ed.Format = payload[0]
		case eTagPages:
			if len(payload) != 4 {
				return EditionRecord{}, fmt.Errorf("%w: invalid Pages length %d", ErrCorrupt, len(payload))
			}
			ed.Pages = binary.LittleEndian.Uint32(payload)
		case eTagPublishYear:
			if len(payload) != 2 {
				return EditionRecord{}, fmt.Errorf("%w: invalid PublishYear length %d", ErrCorrupt, len(payload))
			}
			ed.PublishYear = int16(binary.LittleEndian.Uint16(payload))
		case eTagPublisher:
			ed.Publisher = string(payload)
		case eTagLanguage:
			ed.Language = string(payload)
		case eTagCoverID:
			if len(payload) != 4 {
				return EditionRecord{}, fmt.Errorf("%w: invalid edition CoverID length %d", ErrCorrupt, len(payload))
			}
			ed.CoverID = binary.LittleEndian.Uint32(payload)
		case eTagContributor:
			nameLen, n := binary.Uvarint(payload)
			if n <= 0 || nameLen > uint64(len(payload)-n) {
				return EditionRecord{}, fmt.Errorf("%w: invalid contributor payload", ErrCorrupt)
			}
			nameEnd := n + int(nameLen)
			ed.Contributors = append(ed.Contributors, Contributor{
				Name: string(payload[n:nameEnd]),
				Role: string(payload[nameEnd:]),
			})
		case eTagAbridged:
			if len(payload) != 1 {
				return EditionRecord{}, fmt.Errorf("%w: invalid Abridged length %d", ErrCorrupt, len(payload))
			}
			ed.Abridged = payload[0] != 0
		}
	}
	return ed, nil
}

// ParseOLWorkNum parses the numeric ID from an Open Library work key such as
// "/works/OL12345W" or "OL12345W". Returns (0, false) for invalid or zero IDs.
func ParseOLWorkNum(key string) (uint32, bool) {
	return parseOLKeyNum(key, "/works/", 'W')
}

// ParseOLEditionNum parses the numeric ID from an Open Library edition key such as
// "/books/OL12345M" or "OL12345M". Returns (0, false) for invalid or zero IDs.
func ParseOLEditionNum(key string) (uint32, bool) {
	return parseOLKeyNum(key, "/books/", 'M')
}

func parseOLKeyNum(key, prefix string, suffix byte) (uint32, bool) {
	s := strings.TrimSpace(key)
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		s = s[len(prefix):]
	}
	if len(s) < 4 { // at least OL1X
		return 0, false
	}
	if (s[0] != 'O' && s[0] != 'o') || (s[1] != 'L' && s[1] != 'l') {
		return 0, false
	}
	last := s[len(s)-1]
	if last != suffix && last != suffix+('a'-'A') {
		return 0, false
	}
	digits := s[2 : len(s)-1]
	var v uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		if v > math.MaxUint32 {
			return 0, false
		}
	}
	if v == 0 {
		return 0, false
	}
	return uint32(v), true
}

// ParseISBN13 normalizes and validates an ISBN-13 or ISBN-10 string into a canonical
// 13-digit numeric ISBN. Hyphens and spaces are ignored. Valid ISBN-10 values are
// converted to their 978-prefixed ISBN-13 equivalent.
func ParseISBN13(s string) (uint64, bool) {
	var clean [13]byte
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == ' ' || c == '\t' {
			continue
		}
		if n >= 13 {
			return 0, false
		}
		clean[n] = c
		n++
	}
	switch n {
	case 13:
		var sum int
		var val uint64
		for i := 0; i < 13; i++ {
			c := clean[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			d := int(c - '0')
			if i%2 == 0 {
				sum += d
			} else {
				sum += d * 3
			}
			val = val*10 + uint64(d)
		}
		if sum%10 != 0 {
			return 0, false
		}
		// Valid ISBN-13 prefix must be 978 or 979.
		prefix := val / 10000000000
		if prefix != 978 && prefix != 979 {
			return 0, false
		}
		return val, true
	case 10:
		var sum int
		var body uint64 = 978
		for i := 0; i < 10; i++ {
			c := clean[i]
			var d int
			switch {
			case c >= '0' && c <= '9':
				d = int(c - '0')
			case i == 9 && (c == 'X' || c == 'x'):
				d = 10
			default:
				return 0, false
			}
			sum += d * (10 - i)
			if i < 9 {
				body = body*10 + uint64(d)
			}
		}
		if sum%11 != 0 {
			return 0, false
		}
		check := isbn13CheckDigit(body)
		return body*10 + uint64(check), true
	default:
		return 0, false
	}
}

func isbn13CheckDigit(prefix12 uint64) int {
	var sum int
	for i := 11; i >= 0; i-- {
		d := int(prefix12 % 10)
		prefix12 /= 10
		if i%2 == 0 {
			sum += d
		} else {
			sum += d * 3
		}
	}
	return (10 - sum%10) % 10
}
