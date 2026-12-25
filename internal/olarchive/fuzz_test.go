package olarchive

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func restampHeaderCRC(data []byte) []byte {
	out := slices.Clone(data)
	sum := crc32.ChecksumIEEE(out[:HeaderBytes-4])
	binary.LittleEndian.PutUint32(out[HeaderBytes-4:HeaderBytes], sum)
	return out
}

func restampHeaderFileSizeAndCRC(data []byte) []byte {
	out := slices.Clone(data)
	binary.LittleEndian.PutUint64(out[16:24], uint64(len(out)))
	sum := crc32.ChecksumIEEE(out[:HeaderBytes-4])
	binary.LittleEndian.PutUint32(out[HeaderBytes-4:HeaderBytes], sum)
	return out
}

func buildFuzzMultiPageWorks(n int) []WorkRecord {
	works := make([]WorkRecord, n)
	for i := range n {
		p12 := uint64(978000100000) + uint64(i*7+1)
		isbn := p12*10 + uint64(isbn13CheckDigit(p12))
		works[i] = WorkRecord{
			OLWorkNum:        uint32((i + 1) * 3),
			Title:            fmt.Sprintf("FuzzWork %03d Shōgun 三体", i),
			Authors:          []string{fmt.Sprintf("Author%03d", i)},
			FirstPublishYear: int16(1950 + i%70),
			SeedPopularity:   uint16(10 + i%200),
			Editions: []EditionRecord{
				{
					OLEditionNum: uint32(50000 + i*2),
					ISBN13:       isbn,
					Format:       FormatPrint,
					Pages:        uint32(100 + i%400),
				},
			},
		}
	}
	return works
}

func FuzzOLArchiveOpenAndLookup(f *testing.F) {
	dir := f.TempDir()

	// Seed (a): full archive with cold index and ISBN Bloom filter.
	fullPath := filepath.Join(dir, "full.bin")
	if _, err := Build(fullPath, sampleWorks(), WriterOptions{BlockTargetBytes: 512, BuildUnix: 1700000000}); err != nil {
		f.Fatalf("Build full seed: %v", err)
	}
	fullBytes, err := os.ReadFile(fullPath)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(fullBytes)

	// Seed (b): minimal archive without cold index.
	minPath := filepath.Join(dir, "minimal.bin")
	if _, err := Build(minPath, sampleWorks()[:2], WriterOptions{DisableColdIndex: true, BlockTargetBytes: 512, BuildUnix: 1700000000}); err != nil {
		f.Fatalf("Build minimal seed: %v", err)
	}
	minBytes, err := os.ReadFile(minPath)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(minBytes)

	// Seed (c): multi-page archive crossing WorksIndex & ISBNIndex page boundaries.
	mpPath := filepath.Join(dir, "multipage.bin")
	if _, err := Build(mpPath, buildFuzzMultiPageWorks(260), WriterOptions{BlockTargetBytes: 1024, SortChunkEntries: 32, BuildUnix: 1700000000}); err != nil {
		f.Fatalf("Build multipage seed: %v", err)
	}
	mpBytes, err := os.ReadFile(mpPath)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(mpBytes)

	// Edge seeds.
	f.Add([]byte{})
	f.Add(fullBytes[:HeaderBytes-1])
	f.Add(fullBytes[:len(fullBytes)-1])

	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "fuzz.bin")

		// 1. Raw input as-is.
		exerciseFuzzedBytes(t, p, data)

		if len(data) < HeaderBytes {
			return
		}

		// 2. Re-stamped header CRC32 so mutations punch past the header checksum check.
		crcFixed := restampHeaderCRC(data)
		exerciseFuzzedBytes(t, p, crcFixed)

		// 3. When magic matches, also test FileSize + CRC32 re-stamped so mutations
		// punch straight into section parsing, fence loading, Bloom filter, TLV, and cold search.
		if string(data[:4]) == Magic && binary.LittleEndian.Uint64(data[16:24]) != uint64(len(data)) {
			sizeFixed := restampHeaderFileSizeAndCRC(data)
			exerciseFuzzedBytes(t, p, sizeFixed)
		}
	})
}

func exerciseFuzzedBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write fuzz input: %v", err)
	}

	_, _ = Verify(path)

	for _, disableMmap := range []bool{false, true} {
		r, err := openInternal(path, disableMmap)
		if err != nil {
			continue
		}

		_ = r.Header()
		_ = r.Stats()

		workKeys := []uint32{0, 1, 3, 10, 25, 40, 100}
		if len(r.workFences) > 0 {
			workKeys = append(workKeys, r.workFences[0], r.workFences[len(r.workFences)-1])
		}
		for _, wk := range workKeys {
			_, _, _ = r.LookupWork(wk)
		}

		isbnKeys := []uint64{0, 9780441172719, 9780140449136}
		if len(r.isbnFences) > 0 {
			isbnKeys = append(isbnKeys, r.isbnFences[0], r.isbnFences[len(r.isbnFences)-1])
		}
		for _, isbn := range isbnKeys {
			_, _, _, _ = r.ResolveISBN13(isbn)
			_, _, _, _ = r.LookupISBN13(isbn)
		}

		edKeys := []uint32{0, 1001, 2001, 50000}
		if len(r.editionFences) > 0 {
			edKeys = append(edKeys, r.editionFences[0], r.editionFences[len(r.editionFences)-1])
		}
		for _, ed := range edKeys {
			_, _, _ = r.ResolveEdition(ed)
			_, _, _ = r.LookupEdition(ed)
		}

		queries := []string{"", "dune", "shogun", "三体", "dune frank"}
		if len(r.vocabOff) > 1 {
			queries = append(queries, string(r.vocabFence(0)))
			if last := len(r.vocabOff) - 2; last > 0 {
				queries = append(queries, string(r.vocabFence(last)))
			}
		}
		for _, q := range queries {
			_, _ = r.SearchColdHits(q, 5)
			_, _ = r.SearchCold(q, 3)
		}

		if err := r.Close(); err != nil {
			t.Fatalf("Close (disableMmap=%v): %v", disableMmap, err)
		}
	}
}

func makeRawWorkBlock(recs ...WorkRecord) []byte {
	var body []byte
	var edScratch []byte
	spans := make([]recSpan, 0, len(recs))
	for _, rec := range recs {
		start := len(body)
		body, edScratch = appendWorkTLV(body, rec, edScratch)
		spans = append(spans, recSpan{start: start, end: len(body)})
	}
	dirBytes := 4 + (len(spans)+1)*4
	raw := make([]byte, dirBytes+len(body))
	binary.LittleEndian.PutUint32(raw[0:4], uint32(len(spans)))
	off := dirBytes
	for i, sp := range spans {
		binary.LittleEndian.PutUint32(raw[4+i*4:8+i*4], uint32(off))
		copy(raw[off:], body[sp.start:sp.end])
		off += sp.end - sp.start
	}
	binary.LittleEndian.PutUint32(raw[4+len(spans)*4:8+len(spans)*4], uint32(off))
	return raw
}

func compressFlateForTest(t testing.TB, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func FuzzDecodeWorkBlock(f *testing.F) {
	validRaw := makeRawWorkBlock(sampleWorks()[0], sampleWorks()[1])
	validComp := compressFlateForTest(f, validRaw)

	// Valid compressed & raw blocks.
	f.Add(uint32(len(validRaw)), uint32(len(validComp)), blockFlagFlate, validComp, uint32(0))
	f.Add(uint32(len(validRaw)), uint32(len(validRaw)), blockFlagRaw, validRaw, uint32(1))
	// Forged oversized uncompLen and compLen declarations.
	f.Add(uint32(math.MaxUint32), uint32(len(validComp)), blockFlagFlate, validComp, uint32(0))
	f.Add(uint32(maxWorkBlockUncompressedBytes+1), uint32(len(validComp)), blockFlagFlate, validComp, uint32(0))
	f.Add(uint32(len(validRaw)), uint32(maxWorkBlockCompressedBytes+1), blockFlagFlate, validComp, uint32(0))
	// Extra trailing inflated output beyond declared uncompLen (must fail exact EOF check).
	f.Add(uint32(len(validRaw)-1), uint32(len(validComp)), blockFlagFlate, validComp, uint32(0))
	// Oversized (>256 KiB) declared uncompLen with tiny payload (triggers readBoundedFlate path).
	f.Add(uint32(maxPooledScratchBytes+1024), uint32(len(validComp)), blockFlagFlate, validComp, uint32(0))
	// Corrupt directory offsets.
	badDir := slices.Clone(validRaw)
	binary.LittleEndian.PutUint32(badDir[0:4], 100)
	f.Add(uint32(len(badDir)), uint32(len(badDir)), blockFlagRaw, badDir, uint32(0))
	// Truncated / empty / unknown flag.
	f.Add(uint32(0), uint32(0), blockFlagRaw, []byte{}, uint32(0))
	f.Add(uint32(len(validRaw)), uint32(len(validRaw)), uint32(99), validRaw, uint32(0))

	r := &Reader{}
	f.Fuzz(func(t *testing.T, uncompLen, compLen, flag uint32, payload []byte, inBlockIdx uint32) {
		_, _, _, cleanup, err := r.decodeWorkBlockPayload(uncompLen, compLen, flag, payload, inBlockIdx)
		if cleanup != nil {
			cleanup()
		}
		if err != nil && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected ErrCorrupt, got %v", err)
		}

		// Also exercise exact payload with matching compLen directly past frame header checks.
		_, _, _, cleanup2, err2 := r.decodeWorkBlockPayload(uncompLen, uint32(len(payload)), flag, payload, inBlockIdx)
		if cleanup2 != nil {
			cleanup2()
		}
		if err2 != nil && !errors.Is(err2, ErrCorrupt) {
			t.Fatalf("expected ErrCorrupt (matched compLen), got %v", err2)
		}

		// Exercise TLV decoder directly on arbitrary payload bytes.
		if _, terr := decodeWorkTLV(payload); terr != nil && !errors.Is(terr, ErrCorrupt) {
			t.Fatalf("decodeWorkTLV unexpected err: %v", terr)
		}
	})
}

func FuzzDecodePostingList(f *testing.F) {
	// Valid 2-entry posting list.
	var valid []byte
	valid = binary.AppendUvarint(valid, 10)
	valid = binary.AppendUvarint(valid, 500)
	valid = binary.AppendUvarint(valid, 15)
	valid = binary.AppendUvarint(valid, 1200)
	f.Add(uint32(2), uint32(0), valid)
	f.Add(uint32(2), postingFlagTrunc, valid)
	// Forged huge docCount with empty/tiny payload.
	f.Add(uint32(math.MaxUint32), uint32(0), []byte{})
	f.Add(uint32(2), uint32(0), []byte{1, 1})
	// Delta overflowing uint32.
	var deltaOvf []byte
	deltaOvf = binary.AppendUvarint(deltaOvf, uint64(math.MaxUint32)+1)
	deltaOvf = binary.AppendUvarint(deltaOvf, 1)
	f.Add(uint32(1), uint32(0), deltaOvf)
	// WorkNum sum overflowing uint32.
	var sumOvf []byte
	sumOvf = binary.AppendUvarint(sumOvf, uint64(math.MaxUint32)-1)
	sumOvf = binary.AppendUvarint(sumOvf, 1)
	sumOvf = binary.AppendUvarint(sumOvf, 10)
	sumOvf = binary.AppendUvarint(sumOvf, 1)
	f.Add(uint32(2), uint32(0), sumOvf)
	// Popularity overflowing uint16.
	var popOvf []byte
	popOvf = binary.AppendUvarint(popOvf, 1)
	popOvf = binary.AppendUvarint(popOvf, uint64(math.MaxUint16)+1)
	f.Add(uint32(1), uint32(0), popOvf)
	// Zero delta on second entry (non-ascending workNum).
	var zeroDelta []byte
	zeroDelta = binary.AppendUvarint(zeroDelta, 5)
	zeroDelta = binary.AppendUvarint(zeroDelta, 1)
	zeroDelta = binary.AppendUvarint(zeroDelta, 0)
	zeroDelta = binary.AppendUvarint(zeroDelta, 1)
	f.Add(uint32(2), uint32(0), zeroDelta)
	// Unterminated varint & trailing bytes.
	f.Add(uint32(1), uint32(0), []byte{0x80, 0x80, 0x80})
	f.Add(uint32(1), uint32(0), []byte{1, 2, 3})

	f.Fuzz(func(t *testing.T, docCount, flags uint32, raw []byte) {
		// Valid-CRC frame punches straight past checksum into docCount/varint/overflow checks.
		frame := make([]byte, postingHeaderBytes+len(raw)+postingTrailerBytes)
		binary.LittleEndian.PutUint32(frame[0:4], docCount)
		binary.LittleEndian.PutUint32(frame[4:8], uint32(len(raw)))
		binary.LittleEndian.PutUint32(frame[8:12], flags)
		copy(frame[postingHeaderBytes:], raw)
		sum := crc32.ChecksumIEEE(frame[:len(frame)-postingTrailerBytes])
		binary.LittleEndian.PutUint32(frame[len(frame)-postingTrailerBytes:], sum)

		if _, err := decodePostingList(frame); err != nil && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("decodePostingList(frame) unexpected err: %v", err)
		}
		// Arbitrary raw bytes path.
		if _, err := decodePostingList(raw); err != nil && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("decodePostingList(raw) unexpected err: %v", err)
		}
	})
}
