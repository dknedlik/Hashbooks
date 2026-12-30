package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"testing"

	"hashbooks/internal/model"
)

type rawRecord struct {
	op      byte
	payload []byte
}

type rawTLV struct {
	tag byte
	val []byte
}

func parseSnapshotV2Raw(t *testing.T, raw []byte) (hdr [snapHeader]byte, recs []rawRecord, crc uint32) {
	t.Helper()
	if len(raw) < snapHeader+crcSize {
		t.Fatalf("short snapshot: %d", len(raw))
	}
	copy(hdr[:], raw[:snapHeader])
	crc = byteOrder.Uint32(raw[len(raw)-crcSize:])
	pos := snapHeader
	end := len(raw) - crcSize
	for pos < end {
		if pos+recHeader > end {
			t.Fatalf("truncated record header at %d", pos)
		}
		op := raw[pos]
		sz := int(byteOrder.Uint32(raw[pos+1 : pos+recHeader]))
		pos += recHeader
		if pos+sz > end {
			t.Fatalf("truncated record payload at %d (len %d)", pos, sz)
		}
		p := make([]byte, sz)
		copy(p, raw[pos:pos+sz])
		recs = append(recs, rawRecord{op: op, payload: p})
		pos += sz
	}
	return hdr, recs, crc
}

func buildSnapshotV2Raw(hdr [snapHeader]byte, recs []rawRecord) []byte {
	var buf bytes.Buffer
	buf.Write(hdr[:])
	var rh [recHeader]byte
	for _, r := range recs {
		rh[0] = r.op
		byteOrder.PutUint32(rh[1:], uint32(len(r.payload)))
		buf.Write(rh[:])
		buf.Write(r.payload)
	}
	crc := crc32.ChecksumIEEE(buf.Bytes())
	var trailer [crcSize]byte
	byteOrder.PutUint32(trailer[:], crc)
	buf.Write(trailer[:])
	return buf.Bytes()
}

func parseUserFileV1Raw(t *testing.T, raw []byte) (hdr [userFileHeader]byte, recs []rawRecord, crc uint32) {
	t.Helper()
	if len(raw) < userFileMinSize {
		t.Fatalf("short PZU1: %d", len(raw))
	}
	copy(hdr[:], raw[:userFileHeader])
	crc = byteOrder.Uint32(raw[len(raw)-crcSize:])
	pos := userFileHeader
	end := len(raw) - crcSize
	for pos < end {
		if pos+recHeader > end {
			t.Fatalf("truncated PZU1 record header at %d", pos)
		}
		op := raw[pos]
		sz := int(byteOrder.Uint32(raw[pos+1 : pos+recHeader]))
		pos += recHeader
		if pos+sz > end {
			t.Fatalf("truncated PZU1 record payload at %d (len %d)", pos, sz)
		}
		p := make([]byte, sz)
		copy(p, raw[pos:pos+sz])
		recs = append(recs, rawRecord{op: op, payload: p})
		pos += sz
	}
	return hdr, recs, crc
}

func buildUserFileV1Raw(hdr [userFileHeader]byte, recs []rawRecord) []byte {
	var buf bytes.Buffer
	buf.Write(hdr[:])
	var rh [recHeader]byte
	for _, r := range recs {
		rh[0] = r.op
		byteOrder.PutUint32(rh[1:], uint32(len(r.payload)))
		buf.Write(rh[:])
		buf.Write(r.payload)
	}
	crc := crc32.ChecksumIEEE(buf.Bytes())
	var trailer [crcSize]byte
	byteOrder.PutUint32(trailer[:], crc)
	buf.Write(trailer[:])
	return buf.Bytes()
}

func parseTLVs(t *testing.T, src []byte) []rawTLV {
	t.Helper()
	var out []rawTLV
	for len(src) > 0 {
		tag := src[0]
		sz, n := binary.Uvarint(src[1:])
		if n <= 0 || sz > uint64(len(src)-1-n) {
			t.Fatalf("bad TLV at tag %d", tag)
		}
		val := make([]byte, sz)
		copy(val, src[1+n:1+n+int(sz)])
		out = append(out, rawTLV{tag: tag, val: val})
		src = src[1+n+int(sz):]
	}
	return out
}

func buildTLVs(tlvs []rawTLV) []byte {
	var out []byte
	for _, f := range tlvs {
		out = append(out, f.tag)
		out = binary.AppendUvarint(out, uint64(len(f.val)))
		out = append(out, f.val...)
	}
	return out
}

func setTLV(tlvs []rawTLV, tag byte, val []byte) []rawTLV {
	out := make([]rawTLV, 0, len(tlvs)+1)
	found := false
	for _, f := range tlvs {
		if f.tag == tag {
			out = append(out, rawTLV{tag: tag, val: val})
			found = true
		} else {
			out = append(out, f)
		}
	}
	if !found {
		out = append(out, rawTLV{tag: tag, val: val})
	}
	return out
}

// Independent expected-tag tables (intentionally decoupled from prod pzu1KnownTagLimit
// so schema/codec drift is caught independently).
var expectedPZU1MaxTags = map[byte]int{
	opBook:                  26,
	opRead:                  14,
	opLog:                   5, // tag 6 is WAL-only and forbidden in PZU1
	opUserBookText:          6,
	opReadThroughReason:     3,
	opReadThroughTranslator: 3,
	opProgressNote:          6,
	opUserShelf:             3,
	opSmartShelf:            40,
	opImportJob:             12,
	opImportRow:             12,
}

var expectedSnapshotV2MaxTags = map[byte]int{
	recCounts:           6,
	recGlobalSeq:        11,
	recUserGen:          10,
	opWork:              16,
	opEdition:           19,
	opPrivateWork:       17,
	opPrivateEdition:    20,
	opWorkMeta:          7,
	opClassification:    2,
	opKeyOverride:       5,
	opUser:              12,
	opAuthIdentity:      6,
	opSessionPut:        6,
	opAccessToken:       8,
	opShareLink:         11,
	opCatalogSubmission: 11,
}

func encodeUvarintBytes(v uint64) []byte {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	return b[:n]
}

func encodeVarintBytes(v int64) []byte {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutVarint(b[:], v)
	return b[:n]
}

func findFirstRec(recs []rawRecord, op byte) int {
	for i := range recs {
		if recs[i].op == op {
			return i
		}
	}
	return -1
}

func findRecOffset(t *testing.T, raw []byte, headerLen int, targetOp byte) (start, payloadStart, end int) {
	t.Helper()
	pos := headerLen
	limit := len(raw) - crcSize
	for pos < limit {
		op := raw[pos]
		sz := int(byteOrder.Uint32(raw[pos+1 : pos+recHeader]))
		if op == targetOp {
			return pos, pos + recHeader, pos + recHeader + sz
		}
		pos += recHeader + sz
	}
	t.Fatalf("opcode %d not found", targetOp)
	return 0, 0, 0
}

func cloneRecs(recs []rawRecord) []rawRecord {
	out := make([]rawRecord, len(recs))
	for i, r := range recs {
		p := make([]byte, len(r.payload))
		copy(p, r.payload)
		out[i] = rawRecord{op: r.op, payload: p}
	}
	return out
}

func decodeUserGenDescRaw(t *testing.T, payload []byte) userGenDesc {
	t.Helper()
	var d userGenDesc
	c := codec{src: payload, decoding: true}
	c.userGenDescUnique(&d)
	if c.bad {
		t.Fatalf("failed to decode userGenDesc")
	}
	return d
}

func encodeUserGenDescRaw(t *testing.T, d userGenDesc) []byte {
	t.Helper()
	b, err := encode(nil, &d)
	check(t, err)
	return b
}

func decodeGlobalSeqRaw(t *testing.T, payload []byte) globalSeqRecord {
	t.Helper()
	var g globalSeqRecord
	c := codec{src: payload, decoding: true}
	c.globalSeqUnique(&g)
	if c.bad {
		t.Fatalf("failed to decode globalSeqRecord")
	}
	return g
}

func encodeGlobalSeqRaw(t *testing.T, g globalSeqRecord) []byte {
	t.Helper()
	b, err := encode(nil, &g)
	check(t, err)
	return b
}

func decodeCountsRaw(t *testing.T, payload []byte) counts {
	t.Helper()
	var cnt counts
	c := codec{src: payload, decoding: true}
	c.counts(&cnt)
	if c.bad {
		t.Fatalf("failed to decode counts")
	}
	return cnt
}

func encodeCountsRaw(t *testing.T, cnt counts) []byte {
	t.Helper()
	b, err := encode(nil, &cnt)
	check(t, err)
	return b
}

func updateManifestDescForUser(t *testing.T, snapBytes []byte, uid uint32, mutate func(*userGenDesc)) []byte {
	t.Helper()
	hdr, recs, _ := parseSnapshotV2Raw(t, snapBytes)
	recs = cloneRecs(recs)
	found := false
	for i := range recs {
		if recs[i].op != recUserGen {
			continue
		}
		d := decodeUserGenDescRaw(t, recs[i].payload)
		if d.userID == uid {
			mutate(&d)
			recs[i].payload = encodeUserGenDescRaw(t, d)
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("user %d recUserGen not found", uid)
	}
	return buildSnapshotV2Raw(hdr, recs)
}

func updateManifestForUserFile(t *testing.T, dir string, uid uint32, gen uint64, pzuBytes []byte, syncCounts bool) {
	t.Helper()
	check(t, os.WriteFile(userGenPath(dir, uid, gen), pzuBytes, 0600))
	snapPath := filepath.Join(dir, "snapshot.bin")
	snap := capture(os.ReadFile(snapPath)).must(t)
	newCRC := crc32.ChecksumIEEE(pzuBytes[:len(pzuBytes)-crcSize])
	newLen := uint64(len(pzuBytes))
	var bookCnt, readCnt, logCnt, jobCnt, activeCnt uint32
	var incLSN uint64
	if syncCounts && len(pzuBytes) >= userFileHeader {
		incLSN = byteOrder.Uint64(pzuBytes[20:28])
		bookCnt = byteOrder.Uint32(pzuBytes[28:32])
		readCnt = byteOrder.Uint32(pzuBytes[32:36])
		logCnt = byteOrder.Uint32(pzuBytes[36:40])
		jobCnt = byteOrder.Uint32(pzuBytes[40:44])
		activeCnt = byteOrder.Uint32(pzuBytes[48:52])
	}
	snap = updateManifestDescForUser(t, snap, uid, func(d *userGenDesc) {
		d.byteLen = newLen
		d.crc32 = newCRC
		if syncCounts {
			d.includedLSN = incLSN
			d.bookCount = bookCnt
			d.readCount = readCnt
			d.logCount = logCnt
			d.jobCount = jobCnt
			d.activeImportCount = activeCnt
		}
	})
	check(t, os.WriteFile(snapPath, snap, 0600))
}

func inspectReportsCorruption(rep DirReport) bool {
	return !rep.SnapshotValid ||
		rep.IncompleteBackup ||
		rep.SnapshotMissingUserFiles > 0 ||
		rep.SnapshotCorruptUserFiles > 0 ||
		rep.WALCorruptOffset != -1
}

type sweepCase struct {
	name         string
	mutate       func(t *testing.T, dir string, gens map[uint32]userGenDesc)
	lazyUserID   uint32 // when > 0, Open may succeed lazily and must fail ErrCorrupt on ViewLibrary(lazyUserID)/VerifyInvariants()
	semanticOnly bool   // structural O(1)-RAM verifiers (VerifyBackupStructural/InspectDir) check framing/CRC/header/counts, not decoded record semantics
	tempMarker   bool   // snapshot.tmp/snapshot.bin.tmp: VerifyBackup* reject; InspectDir ignores; Open cleans snapshot.tmp / ignores snapshot.bin.tmp
}

func runSweepCase(t *testing.T, tc sweepCase, gens map[uint32]userGenDesc) {
	t.Helper()
	dir := t.TempDir()
	copyStoreDir(t, goldenV2Dir, dir)
	tc.mutate(t, dir, gens)

	before := snapshotDirInventory(t, dir)

	// 1. VerifyBackupStructural must return ErrCorrupt (unless semanticOnly) and make 0 writes.
	_, errStruct := VerifyBackupStructural(dir)
	if tc.semanticOnly {
		if errStruct != nil && !errors.Is(errStruct, ErrCorrupt) {
			t.Errorf("VerifyBackupStructural (semanticOnly): got err=%v, want nil or ErrCorrupt", errStruct)
		}
	} else if !errors.Is(errStruct, ErrCorrupt) {
		t.Errorf("VerifyBackupStructural: got err=%v, want ErrCorrupt", errStruct)
	}

	// 2. VerifyBackup must ALWAYS return ErrCorrupt and make 0 writes.
	_, errFull := VerifyBackup(dir)
	if !errors.Is(errFull, ErrCorrupt) {
		t.Errorf("VerifyBackup: got err=%v, want ErrCorrupt", errFull)
	}

	// 3. InspectDir must return err != nil OR report corruption cleanly (unless semanticOnly/tempMarker), and make 0 writes.
	rep, errInsp := InspectDir(dir)
	if !tc.semanticOnly && !tc.tempMarker {
		if errInsp == nil && !inspectReportsCorruption(rep) {
			t.Errorf("InspectDir failed closed violation: reported clean/valid store: %+v", rep)
		}
	} else if errInsp != nil && !errors.Is(errInsp, ErrCorrupt) {
		t.Errorf("InspectDir: got unexpected err=%v", errInsp)
	}

	after := snapshotDirInventory(t, dir)
	equal(t, after, before)

	if tc.tempMarker {
		return
	}

	// 4. Open (and lazy hydration if applicable) must return ErrCorrupt.
	s, errOpen := Open(dir, Options{DisableSync: true})
	if tc.lazyUserID == 0 {
		if errOpen == nil {
			_ = s.Close()
			t.Errorf("Open: expected ErrCorrupt, got nil")
		} else if !errors.Is(errOpen, ErrCorrupt) {
			t.Errorf("Open: got err=%v, want ErrCorrupt", errOpen)
		}
		return
	}
	if errOpen != nil {
		if !errors.Is(errOpen, ErrCorrupt) {
			t.Errorf("Open (lazy case): got err=%v, want ErrCorrupt", errOpen)
		}
		return
	}
	defer func() { _ = s.Close() }()
	errView := s.ViewLibrary(tc.lazyUserID, func(LibraryView) error { return nil })
	if !errors.Is(errView, ErrCorrupt) {
		t.Errorf("Open succeeded lazily; ViewLibrary(%d) got err=%v, want ErrCorrupt", tc.lazyUserID, errView)
	}
	errInv := s.VerifyInvariants()
	if !errors.Is(errInv, ErrCorrupt) {
		t.Errorf("Open succeeded lazily; VerifyInvariants() got err=%v, want ErrCorrupt", errInv)
	}
}

func loadGoldenV2Gens(t *testing.T) (snapBytes []byte, gens map[uint32]userGenDesc, gseq globalSeqRecord, cnt counts) {
	t.Helper()
	snapBytes = capture(os.ReadFile(filepath.Join(goldenV2Dir, "snapshot.bin"))).must(t)
	_, recs, _ := parseSnapshotV2Raw(t, snapBytes)
	gens = make(map[uint32]userGenDesc)
	for _, r := range recs {
		switch r.op {
		case recCounts:
			cnt = decodeCountsRaw(t, r.payload)
		case recGlobalSeq:
			gseq = decodeGlobalSeqRaw(t, r.payload)
		case recUserGen:
			d := decodeUserGenDescRaw(t, r.payload)
			gens[d.userID] = d
		}
	}
	return snapBytes, gens, gseq, cnt
}

func TestCorruptionSweepV2Snapshot(t *testing.T) {
	baseSnap, gens, baseGSeq, baseCounts := loadGoldenV2Gens(t)
	baseHdr, baseRecs, _ := parseSnapshotV2Raw(t, baseSnap)
	baseLSN := byteOrder.Uint64(baseHdr[8:16])

	writeSnap := func(t *testing.T, dir string, data []byte) {
		t.Helper()
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), data, 0600))
	}

	var cases []sweepCase

	// --- 1. Header: magic bytes (raw and CRC-recomputed) ---
	for i := range 4 {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/magic_byte_%d_raw", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				b[idx] ^= 0xff
				writeSnap(t, dir, b)
			},
		})
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/magic_byte_%d_recrc", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseHdr
				hdr[idx] ^= 0x01
				writeSnap(t, dir, buildSnapshotV2Raw(hdr, baseRecs))
			},
		})
	}

	// --- 2. Header: version ---
	for _, ver := range []uint32{0, 1, 3, 0xffff, 0xffffffff} {
		v := ver
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/version_%d_raw", v),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				byteOrder.PutUint32(b[4:8], v)
				writeSnap(t, dir, b)
			},
		})
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/version_%d_recrc", v),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseHdr
				byteOrder.PutUint32(hdr[4:8], v)
				writeSnap(t, dir, buildSnapshotV2Raw(hdr, baseRecs))
			},
		})
	}

	// --- 3. Header: snapshotLSN ---
	cases = append(cases,
		sweepCase{
			name: "header/snapshotLSN_raw_flip",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				b[8] ^= 0x01
				writeSnap(t, dir, b)
			},
		},
		sweepCase{
			name: "header/snapshotLSN_below_includedLSN_recrc",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseHdr
				byteOrder.PutUint64(hdr[8:16], baseLSN-1)
				writeSnap(t, dir, buildSnapshotV2Raw(hdr, baseRecs))
			},
		},
		sweepCase{
			name: "header/snapshotLSN_zero_recrc",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseHdr
				byteOrder.PutUint64(hdr[8:16], 0)
				writeSnap(t, dir, buildSnapshotV2Raw(hdr, baseRecs))
			},
		},
	)

	// --- 4. recCounts mutations ---
	cases = append(cases,
		sweepCase{
			name: "recCounts/missing",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				idx := findFirstRec(baseRecs, recCounts)
				recs := append(cloneRecs(baseRecs[:idx]), cloneRecs(baseRecs[idx+1:])...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recCounts/duplicate",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				idx := findFirstRec(baseRecs, recCounts)
				recs := append([]rawRecord{baseRecs[idx]}, baseRecs...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recCounts/after_globalSeq",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ci := findFirstRec(recs, recCounts)
				gi := findFirstRec(recs, recGlobalSeq)
				recs[ci], recs[gi] = recs[gi], recs[ci]
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
	)
	for i := range 6 {
		idx := i
		for _, val := range []uint32{baseCounts[idx] + 1, 0x7fffffff, 0xffffffff} {
			v := val
			cases = append(cases, sweepCase{
				name: fmt.Sprintf("recCounts/slot_%d_val_%d", idx, v),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseRecs)
					cnt := baseCounts
					cnt[idx] = v
					ci := findFirstRec(recs, recCounts)
					recs[ci].payload = encodeCountsRaw(t, cnt)
					writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
				},
			})
		}
		if baseCounts[idx] > 0 {
			cases = append(cases, sweepCase{
				name: fmt.Sprintf("recCounts/slot_%d_minus1", idx),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseRecs)
					cnt := baseCounts
					cnt[idx]--
					ci := findFirstRec(recs, recCounts)
					recs[ci].payload = encodeCountsRaw(t, cnt)
					writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
				},
			})
		}
	}

	// --- 5. recGlobalSeq mutations ---
	gi := findFirstRec(baseRecs, recGlobalSeq)
	cases = append(cases,
		sweepCase{
			name: "recGlobalSeq/missing",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := append(cloneRecs(baseRecs[:gi]), cloneRecs(baseRecs[gi+1:])...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/duplicate",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := append(cloneRecs(baseRecs[:gi+1]), cloneRecs(baseRecs[gi:])...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/after_userGen",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				g := recs[gi]
				recs = append(recs[:gi], recs[gi+1:]...)
				recs = append(recs, g)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/truncated_payload",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[gi].payload = recs[gi].payload[:len(recs[gi].payload)-1]
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/tag_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[gi].payload = append(recs[gi].payload, 0, 1, 1)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/bad_varint",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[gi].payload = append(recs[gi].payload, 1, 1, 0x80)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/lastGen_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				g := baseGSeq
				g.lastGen = 0
				recs[gi].payload = encodeGlobalSeqRaw(t, g)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recGlobalSeq/lastGen_below_manifest_max",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				g := baseGSeq
				g.lastGen--
				recs[gi].payload = encodeGlobalSeqRaw(t, g)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
	)
	for tag := byte(1); tag <= 5; tag++ {
		tg := tag
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("recGlobalSeq/duplicate_tag_%d", tg),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				tlvs := parseTLVs(t, recs[gi].payload)
				tlvs = append(tlvs, rawTLV{tag: tg, val: encodeUvarintBytes(1)})
				recs[gi].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
	}
	for _, field := range []string{"maxBookID", "maxReadID", "maxLogID", "maxJobID"} {
		for _, delta := range []int{-1, 1} {
			f, d := field, delta
			cases = append(cases, sweepCase{
				name: fmt.Sprintf("recGlobalSeq/%s_delta_%+d", f, d),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseRecs)
					g := baseGSeq
					switch f {
					case "maxBookID":
						g.maxBookID = uint32(int(g.maxBookID) + d)
					case "maxReadID":
						g.maxReadID = uint32(int(g.maxReadID) + d)
					case "maxLogID":
						g.maxLogID = uint32(int(g.maxLogID) + d)
					case "maxJobID":
						g.maxJobID = uint32(int(g.maxJobID) + d)
					}
					recs[gi].payload = encodeGlobalSeqRaw(t, g)
					writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
				},
			})
		}
	}

	// --- 6. Catalog & Account section opcodes, ordering, and TLV framing ---
	disallowedOps := []byte{
		0, 0xfe, 0xff,
		recCounts, opBook, opRead, opLog, opUserBookText, opReadThroughReason, opProgressNote,
		opUserShelf, opDeleteUserShelf, opSmartShelf, opDeleteSmartShelf, opSmartShelfSeq,
		opImportJob, opImportRow, opUpdateUser, opSessionDelete, opDeleteUserSessions, opRevokeAccessToken,
		opBatch, opDeleteAuthIdentity, opScrubAccessToken, opDeleteShareLink, opEraseUser,
		opCatalogSubmissionStatus,
	}
	for _, op := range disallowedOps {
		o := op
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("catalog/disallowed_op_%d", o),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				wi := findFirstRec(recs, opWork)
				recs = append(recs[:wi], append([]rawRecord{{op: o, payload: []byte{1, 1, 1}}}, recs[wi:]...)...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
	}
	for _, sz := range []uint32{maxPayload + 1, 0xffffffff} {
		s := sz
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("catalog/oversized_rec_len_%d", s),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				start, _, _ := findRecOffset(t, b, snapHeader, opWork)
				byteOrder.PutUint32(b[start+1:start+recHeader], s)
				// Recompute CRC so we verify length check fires past CRC.
				body := b[:len(b)-crcSize]
				byteOrder.PutUint32(b[len(b)-crcSize:], crc32.ChecksumIEEE(body))
				writeSnap(t, dir, b)
			},
		})
	}
	for _, op := range []byte{opWork, opEdition, opWorkMeta, opClassification, opUser, opAuthIdentity, opSessionPut, opAccessToken} {
		o := op
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("catalog/op_%d_tag_zero_tlv", o),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				idx := findFirstRec(recs, o)
				recs[idx].payload = append(recs[idx].payload, 0, 1, 1)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("catalog/op_%d_truncated_varint", o),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				idx := findFirstRec(recs, o)
				recs[idx].payload = append(recs[idx].payload, 1, 0x80)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("catalog/op_%d_oversized_tlv_len", o),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				idx := findFirstRec(recs, o)
				recs[idx].payload = append(recs[idx].payload, 2, 0x40, 0xaa)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
	}
	cases = append(cases,
		sweepCase{
			name: "catalog/work_after_userGen",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				wi := findFirstRec(recs, opWork)
				w := recs[wi]
				recs = append(recs[:wi], recs[wi+1:]...)
				recs = append(recs, w)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "catalog/work_out_of_order_id",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				wi := findFirstRec(recs, opWork)
				recs[wi], recs[wi+1] = recs[wi+1], recs[wi]
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "catalog/edition_dangling_workID",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ei := findFirstRec(recs, opEdition)
				tlvs := parseTLVs(t, recs[ei].payload)
				tlvs = setTLV(tlvs, 2, encodeUvarintBytes(999))
				recs[ei].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "catalog/edition_invalid_abridged",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ei := findFirstRec(recs, opEdition)
				tlvs := parseTLVs(t, recs[ei].payload)
				tlvs = setTLV(tlvs, 18, encodeUvarintBytes(uint64(model.AbridgedYes+1)))
				recs[ei].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "catalog/workMeta_dangling_workID",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				mi := findFirstRec(recs, opWorkMeta)
				tlvs := parseTLVs(t, recs[mi].payload)
				tlvs = setTLV(tlvs, 1, encodeUvarintBytes(999))
				recs[mi].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "catalog/classification_facet_mismatch",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ci := findFirstRec(recs, opClassification)
				tlvs := parseTLVs(t, recs[ci].payload)
				clsTLVs := parseTLVs(t, tlvs[1].val)
				clsTLVs = setTLV(clsTLVs, 12, encodeUvarintBytes(uint64(model.DemandDemanding|model.PacePropulsive)))
				tlvs[1].val = buildTLVs(clsTLVs)
				recs[ci].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "account/duplicate_auth_identity",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ai := findFirstRec(recs, opAuthIdentity)
				recs = append(recs[:ai+1], recs[ai:]...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "account/duplicate_session",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				si := findFirstRec(recs, opSessionPut)
				recs = append(recs[:si+1], recs[si:]...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
		sweepCase{
			name: "account/access_token_wrong_id",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				ti := findFirstRec(recs, opAccessToken)
				tlvs := parseTLVs(t, recs[ti].payload)
				tlvs = setTLV(tlvs, 1, encodeUvarintBytes(9))
				recs[ti].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			semanticOnly: true,
		},
	)

	// --- 7. recUserGen section ---
	ug1 := findFirstRec(baseRecs, recUserGen)
	cases = append(cases,
		sweepCase{
			name: "recUserGen/before_all_users",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				u := recs[ug1]
				ui := findFirstRec(recs, opUser)
				recs = append(recs[:ug1], recs[ug1+1:]...)
				recs = append(recs[:ui], append([]rawRecord{u}, recs[ui:]...)...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/unsorted_userID",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[ug1], recs[ug1+1] = recs[ug1+1], recs[ug1]
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/duplicate_userID",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[ug1+1].payload = append([]byte(nil), recs[ug1].payload...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/userID_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.userID = 0 }))
			},
		},
		sweepCase{
			name: "recUserGen/userID_gt_maxUserID",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 3, func(d *userGenDesc) { d.userID = baseCounts[2] + 1 }))
			},
		},
		sweepCase{
			name: "recUserGen/gen_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.gen = 0 }))
			},
		},
		sweepCase{
			name: "recUserGen/gen_gt_lastGen",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.gen = baseGSeq.lastGen + 1 }))
			},
		},
		sweepCase{
			name: "recUserGen/includedLSN_gt_snapshotLSN",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.includedLSN = baseLSN + 1 }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_byteLen_minus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.byteLen-- }))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "recUserGen/forged_byteLen_plus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.byteLen++ }))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "recUserGen/forged_byteLen_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.byteLen = 0 }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_byteLen_maxuint64",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.byteLen = math.MaxUint64 }))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "recUserGen/forged_crc32_flip",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.crc32 ^= 1 }))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "recUserGen/forged_crc32_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.crc32 = 0 }))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "recUserGen/forged_bookCount_plus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.bookCount++ }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_readCount_plus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.readCount++ }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_logCount_plus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.logCount++ }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_jobCount_plus1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.jobCount++ }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_activeImportCount_mismatch",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 2, func(d *userGenDesc) { d.activeImportCount = 1 }))
			},
			lazyUserID: 2,
		},
		sweepCase{
			name: "recUserGen/forged_activeImportCount_gt_jobCount",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 2, func(d *userGenDesc) { d.activeImportCount = d.jobCount + 1 }))
			},
		},
		sweepCase{
			name: "recUserGen/forged_huge_bookCount_oob",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, updateManifestDescForUser(t, baseSnap, 1, func(d *userGenDesc) { d.bookCount = 0x7fffffff }))
			},
		},
		sweepCase{
			name: "recUserGen/truncated_payload",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[ug1].payload = recs[ug1].payload[:len(recs[ug1].payload)-1]
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/tag_zero",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				recs[ug1].payload = append(recs[ug1].payload, 0, 1, 1)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/missing_user_1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := append(cloneRecs(baseRecs[:ug1]), cloneRecs(baseRecs[ug1+1:])...)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		},
		sweepCase{
			name: "recUserGen/spurious_entry_for_empty_user_4",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				d := userGenDesc{userID: 4, gen: 1, includedLSN: baseLSN, byteLen: userFileMinSize, crc32: 1}
				recs = append(recs, rawRecord{op: recUserGen, payload: encodeUserGenDescRaw(t, d)})
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
			lazyUserID: 4,
		},
	)
	// Test duplicate TLV tags 1..10 on user 2's descriptor (where activeImportCount=2 so tag 10 is present).
	for tag := byte(1); tag <= 10; tag++ {
		tg := tag
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("recUserGen/duplicate_tag_%d", tg),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseRecs)
				tlvs := parseTLVs(t, recs[ug1+1].payload)
				tlvs = append(tlvs, rawTLV{tag: tg, val: encodeUvarintBytes(1)})
				recs[ug1+1].payload = buildTLVs(tlvs)
				writeSnap(t, dir, buildSnapshotV2Raw(baseHdr, recs))
			},
		})
	}

	// --- 8. Framing, trailing bytes, truncation, CRC flips ---
	for _, extra := range []int{1, 4, 64} {
		n := extra
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/trailing_garbage_%d", n),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append(append([]byte(nil), baseSnap...), make([]byte, n)...)
				b[len(b)-1] = 0xab
				writeSnap(t, dir, b)
			},
		})
	}
	wStart, wPay, _ := findRecOffset(t, baseSnap, snapHeader, opWork)
	uStart, uPay, _ := findRecOffset(t, baseSnap, snapHeader, opUser)
	ugStart, ugPay, _ := findRecOffset(t, baseSnap, snapHeader, recUserGen)
	truncPoints := []int{
		0, 1, 4, 8, 15, 16,
		snapHeader + 2,
		wStart + 2, wPay + 1,
		uStart + 2, uPay + 1,
		ugStart + 2, ugPay + 1,
		len(baseSnap) - 4, len(baseSnap) - 3, len(baseSnap) - 2, len(baseSnap) - 1,
	}
	for _, pos := range truncPoints {
		p := pos
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/truncate_at_%d", p),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				writeSnap(t, dir, baseSnap[:p])
			},
		})
	}
	for i := range crcSize {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/crc_flip_byte_%d", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				b[len(b)-crcSize+idx] ^= 0x5a
				writeSnap(t, dir, b)
			},
		})
	}
	for _, target := range []struct {
		name string
		off  int
	}{
		{"recCounts", snapHeader + recHeader + 1},
		{"recGlobalSeq", func() int { _, p, _ := findRecOffset(t, baseSnap, snapHeader, recGlobalSeq); return p + 1 }()},
		{"opWork", wPay + 1},
		{"opUser", uPay + 1},
		{"recUserGen", ugPay + 1},
	} {
		tg := target
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/raw_flip_%s", tg.name),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseSnap...)
				b[tg.off] ^= 0x01
				writeSnap(t, dir, b)
			},
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSweepCase(t, tc, gens)
		})
	}
}

func TestCorruptionSweepV2UserFile(t *testing.T) {
	_, gens, baseGSeq, _ := loadGoldenV2Gens(t)
	d1 := gens[1]
	d2 := gens[2]
	d3 := gens[3]
	baseU1 := capture(os.ReadFile(userGenPath(goldenV2Dir, 1, d1.gen))).must(t)
	baseU2 := capture(os.ReadFile(userGenPath(goldenV2Dir, 2, d2.gen))).must(t)
	baseU1Hdr, baseU1Recs, _ := parseUserFileV1Raw(t, baseU1)
	baseU2Hdr, baseU2Recs, _ := parseUserFileV1Raw(t, baseU2)

	var cases []sweepCase

	// --- 1. Header (all 64 bytes): magic, version, flags, identity, counts, smartShelfNext, activeImportCount, reserved 52..63 ---
	for i := range 4 {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/magic_%d_raw", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseU1...)
				b[idx] ^= 0xff
				check(t, os.WriteFile(userGenPath(dir, 1, d1.gen), b, 0600))
			},
			lazyUserID: 1,
		})
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/magic_%d_recrc_manifest", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU1Hdr
				hdr[idx] ^= 0x01
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(hdr, baseU1Recs), false)
			},
			lazyUserID: 1,
		})
	}
	for _, ver := range []uint16{0, 2, 0xffff} {
		v := ver
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/version_%d_recrc_manifest", v),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU1Hdr
				byteOrder.PutUint16(hdr[4:6], v)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(hdr, baseU1Recs), false)
			},
			lazyUserID: 1,
		})
	}
	for _, flags := range []uint16{1, 0x0100, 0xffff} {
		fl := flags
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/flags_%04x_recrc_manifest", fl),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU1Hdr
				byteOrder.PutUint16(hdr[6:8], fl)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(hdr, baseU1Recs), false)
			},
			lazyUserID: 1,
		})
	}
	// Reserved bytes 52..63: every single byte non-zero (raw + recrc+manifest).
	for i := 52; i < userFileHeader; i++ {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/reserved_byte_%d_recrc_manifest", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU1Hdr
				hdr[idx] = 0x80
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(hdr, baseU1Recs), false)
			},
			lazyUserID: 1,
		})
	}
	// Raw flip on every single byte of the 64-byte PZU1 header (without recomputing CRC).
	for i := range userFileHeader {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/raw_flip_byte_%d", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseU1...)
				b[idx] ^= 0x01
				check(t, os.WriteFile(userGenPath(dir, 1, d1.gen), b, 0600))
			},
			lazyUserID: 1,
		})
	}
	// Header identity & descriptor fields.
	headerMutations := []struct {
		name         string
		fn           func(*[userFileHeader]byte)
		semanticOnly bool
	}{
		{"userID_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[8:12], 0) }, false},
		{"userID_wrong", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[8:12], 2) }, false},
		{"gen_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint64(h[12:20], 0) }, false},
		{"gen_wrong", func(h *[userFileHeader]byte) { byteOrder.PutUint64(h[12:20], d1.gen+1) }, false},
		{"includedLSN_plus1", func(h *[userFileHeader]byte) { byteOrder.PutUint64(h[20:28], d1.includedLSN+1) }, false},
		{"bookCount_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[28:32], 0) }, false},
		{"bookCount_plus1", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[28:32], d1.bookCount+1) }, false},
		{"bookCount_huge", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[28:32], 0x7fffffff) }, false},
		{"readCount_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[32:36], 0) }, false},
		{"readCount_plus1", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[32:36], d1.readCount+1) }, false},
		{"logCount_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[36:40], 0) }, false},
		{"logCount_plus1", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[36:40], d1.logCount+1) }, false},
		{"jobCount_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[40:44], 0) }, false},
		{"jobCount_plus1", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[40:44], d1.jobCount+1) }, false},
		{"smartShelfNext_zero", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[44:48], 0) }, false},
		{"smartShelfNext_below_max_id", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[44:48], 2) }, false},
		{"activeImportCount_nonzero_on_u1", func(h *[userFileHeader]byte) { byteOrder.PutUint32(h[48:52], 1) }, false},
	}
	for _, hm := range headerMutations {
		m := hm
		cases = append(cases, sweepCase{
			name: "header/" + m.name + "_recrc_manifest",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU1Hdr
				m.fn(&hdr)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(hdr, baseU1Recs), false)
			},
			lazyUserID:   1,
			semanticOnly: m.semanticOnly,
		})
	}
	// activeImportCount on user 2 (actual = 2): mismatch past CRC+manifest.
	for _, val := range []uint32{0, 1, 3} {
		v := val
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("header/u2_activeImportCount_%d_recrc_manifest_synced", v),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				hdr := baseU2Hdr
				byteOrder.PutUint32(hdr[48:52], v)
				updateManifestForUserFile(t, dir, 2, d2.gen, buildUserFileV1Raw(hdr, baseU2Recs), v <= d2.jobCount)
			},
			lazyUserID:   2,
			semanticOnly: false,
		})
	}

	// --- 2. Body records: section order, disallowed ops, lengths ---
	cases = append(cases,
		sweepCase{
			name: "body/out_of_order_book_read",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseU1Recs)
				bi := findFirstRec(recs, opBook)
				ri := findFirstRec(recs, opRead)
				recs[bi], recs[ri] = recs[ri], recs[bi]
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "body/out_of_order_job_row",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseU1Recs)
				ji := findFirstRec(recs, opImportJob)
				ri := findFirstRec(recs, opImportRow)
				recs[ji], recs[ri] = recs[ri], recs[ji]
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "body/zero_length_record",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := append([]rawRecord{{op: opBook, payload: nil}}, cloneRecs(baseU1Recs)...)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "body/oversized_record_len",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseU1...)
				byteOrder.PutUint32(b[userFileHeader+1:userFileHeader+recHeader], maxPayload+1)
				updateManifestForUserFile(t, dir, 1, d1.gen, b, false)
			},
			lazyUserID: 1,
		},
	)
	for _, op := range []byte{
		0, 0xff, opWork, opEdition, opUser, opWorkMeta, opClassification,
		opAuthIdentity, opSessionPut, opAccessToken, recCounts, recGlobalSeq, recUserGen,
		opUpdateUser, opDeleteUserShelf, opDeleteSmartShelf, opSmartShelfSeq, opBatch,
		opDeleteAuthIdentity, opScrubAccessToken, opShareLink, opDeleteShareLink, opEraseUser,
	} {
		o := op
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("body/disallowed_op_%d", o),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := append([]rawRecord{{op: o, payload: []byte{1, 1, 1}}}, cloneRecs(baseU1Recs)...)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		})
	}

	// --- 3. Per-record TLV framing & duplicate tag sweep across ALL 10 PZU1 opcodes ---
	allUserOps := []byte{
		opBook, opRead, opLog, opUserBookText, opReadThroughReason,
		opProgressNote, opUserShelf, opSmartShelf, opImportJob, opImportRow,
	}
	for _, op := range allUserOps {
		o := op
		cases = append(cases,
			sweepCase{
				name: fmt.Sprintf("tlv/op_%d_duplicate_tag_1", o),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseU1Recs)
					idx := findFirstRec(recs, o)
					tlvs := parseTLVs(t, recs[idx].payload)
					tlvs = append(tlvs, tlvs[0])
					recs[idx].payload = buildTLVs(tlvs)
					updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				},
				lazyUserID:   1,
				semanticOnly: false,
			},
			sweepCase{
				name: fmt.Sprintf("tlv/op_%d_duplicate_max_known_tag", o),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseU1Recs)
					idx := findFirstRec(recs, o)
					maxTag := byte(expectedPZU1MaxTags[o])
					recs[idx].payload = append(recs[idx].payload, maxTag, 1, 1, maxTag, 1, 1)
					updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				},
				lazyUserID:   1,
				semanticOnly: false,
			},
			sweepCase{
				name: fmt.Sprintf("tlv/op_%d_tag_zero", o),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseU1Recs)
					idx := findFirstRec(recs, o)
					recs[idx].payload = append(recs[idx].payload, 0, 1, 1)
					updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				},
				lazyUserID: 1,
			},
			sweepCase{
				name: fmt.Sprintf("tlv/op_%d_truncated_varint", o),
				mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
					recs := cloneRecs(baseU1Recs)
					idx := findFirstRec(recs, o)
					recs[idx].payload = append(recs[idx].payload, 1, 0x80)
					updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				},
				lazyUserID: 1,
			},
		)
	}

	// --- 4. Semantic body mutations (with recomputed CRC + updated manifest!) ---
	mutateU1Rec := func(t *testing.T, dir string, op byte, occurrence int, fn func(t *testing.T, tlvs []rawTLV) []rawTLV) {
		t.Helper()
		recs := cloneRecs(baseU1Recs)
		seen := 0
		for i := range recs {
			if recs[i].op != op {
				continue
			}
			if seen == occurrence {
				tlvs := parseTLVs(t, recs[i].payload)
				recs[i].payload = buildTLVs(fn(t, tlvs))
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				return
			}
			seen++
		}
		t.Fatalf("op %d occurrence %d not found", op, occurrence)
	}
	semanticCases := []struct {
		name string
		op   byte
		occ  int
		fn   func(t *testing.T, tlvs []rawTLV) []rawTLV
	}{
		{"book_wrong_userID", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(2)) }},
		{"book_id_zero", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(0)) }},
		{"book_unsorted_id", opBook, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(1)) }},
		{"book_id_gt_maxBookID", opBook, 1, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 1, encodeUvarintBytes(uint64(baseGSeq.maxBookID)+1))
		}},
		{"book_duplicate_workID", opBook, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, encodeUvarintBytes(6)) }},
		{"book_dangling_workID", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, encodeUvarintBytes(999)) }},
		{"book_dangling_editionID", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 4, encodeUvarintBytes(999)) }},
		{"book_invalid_status", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 5, encodeUvarintBytes(99)) }},
		{"book_invalid_rating", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 6, encodeUvarintBytes(21)) }},
		{"book_invalid_favorite_bool", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 19, []byte{2}) }},
		{"book_negative_deleted_at", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 20, encodeVarintBytes(-1)) }},
		{"book_favorite_rank_gt_max", opBook, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 21, encodeUvarintBytes(uint64(model.MaxPinnedFavorites+1)))
		}},
		{"read_wrong_userID", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, encodeUvarintBytes(2)) }},
		{"read_unsorted_id", opRead, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(1)) }},
		{"read_dangling_bookID", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"read_mismatched_workID", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 4, encodeUvarintBytes(3)) }},
		{"read_invalid_outcome", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 6, encodeUvarintBytes(9)) }},
		{"read_invalid_dnf_percent", opRead, 2, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 9, encodeUvarintBytes(101)) }},
		{"read_invalid_dnf_kind", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 11, encodeUvarintBytes(uint64(model.DNFSoft+1)))
		}},
		{"read_invalid_rating", opRead, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 12, encodeUvarintBytes(21)) }},
		{"log_unsorted_id", opLog, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(1)) }},
		{"log_wal_only_tag_6", opLog, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 6, encodeUvarintBytes(1)) }},
		{"log_dangling_readID", opLog, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"log_invalid_unit", opLog, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 4, encodeUvarintBytes(9)) }},
		{"log_percent_gt_100", opLog, 2, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 5, encodeUvarintBytes(101)) }},
		{"bookText_wrong_userID", opUserBookText, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(2)) }},
		{"bookText_dangling_bookID", opUserBookText, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"reason_wrong_userID", opReadThroughReason, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(2)) }},
		{"reason_dangling_readID", opReadThroughReason, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"note_wrong_userID", opProgressNote, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(2)) }},
		{"note_dangling_logID", opProgressNote, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"note_invalid_kind", opProgressNote, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 4, encodeUvarintBytes(uint64(model.NoteQuote+1)))
		}},
		{"note_invalid_anchor_unit_annotation", opProgressNote, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 6, encodeUvarintBytes(uint64(model.UnitAnnotation)))
		}},
		{"note_invalid_anchor_unit_oob", opProgressNote, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 6, encodeUvarintBytes(uint64(model.UnitAnnotation+1)))
		}},
		{"shelf_wrong_userID", opUserShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(2)) }},
		{"shelf_slot_64", opUserShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(64)) }},
		{"shelf_unsorted_slot", opUserShelf, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(3)) }},
		{"shelf_duplicate_name", opUserShelf, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, []byte("à relire")) }},
		{"smartShelf_wrong_userID", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(2)) }},
		{"smartShelf_id_gt_next", opSmartShelf, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(99)) }},
		{"smartShelf_duplicate_name", opSmartShelf, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, []byte("long classics")) }},
		{"smartShelf_sort_too_long", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 23, bytes.Repeat([]byte("s"), 33)) }},
		{"smartShelf_invalid_favorite_only", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 24, []byte{2}) }},
		{"smartShelf_contributor_too_long", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 25, bytes.Repeat([]byte("a"), 129)) }},
		{"smartShelf_invalid_dnf_kind", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 26, encodeUvarintBytes(uint64(model.DNFSoft+1)))
		}},
		{"smartShelf_invalid_abridged", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 37, encodeUvarintBytes(uint64(model.AbridgedFilterUnknown+1)))
		}},
		{"smartShelf_invalid_profile_exclude_unknown", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV {
			return setTLV(t, 33, encodeUvarintBytes(uint64(model.ProfileFilterPaceUnknown)))
		}},
		{"smartShelf_invalid_has_notes", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 28, []byte{2}) }},
		{"smartShelf_invalid_has_quote", opSmartShelf, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 29, []byte{2}) }},
		{"importJob_wrong_userID", opImportJob, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(2)) }},
		{"importJob_invalid_source", opImportJob, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, encodeUvarintBytes(99)) }},
		{"importJob_invalid_status", opImportJob, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 4, encodeUvarintBytes(99)) }},
		{"importJob_counts_gt_total", opImportJob, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 6, encodeUvarintBytes(10)) }},
		{"importRow_wrong_userID", opImportRow, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 3, encodeUvarintBytes(2)) }},
		{"importRow_dangling_jobID", opImportRow, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 1, encodeUvarintBytes(99)) }},
		{"importRow_dangling_workID", opImportRow, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 11, encodeUvarintBytes(999)) }},
		{"importRow_dangling_editionID", opImportRow, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 12, encodeUvarintBytes(999)) }},
		{"importRow_unsorted_index", opImportRow, 1, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 2, encodeUvarintBytes(0)) }},
		{"importRow_matched_without_work", opImportRow, 0, func(_ *testing.T, t []rawTLV) []rawTLV { return setTLV(t, 11, encodeUvarintBytes(0)) }},
	}
	for _, sc := range semanticCases {
		c := sc
		structural := c.name == "log_wal_only_tag_6" ||
			c.name == "smartShelf_id_gt_next" ||
			c.name == "smartShelf_invalid_favorite_only" ||
			c.name == "smartShelf_contributor_too_long" ||
			c.name == "smartShelf_invalid_dnf_kind" ||
			c.name == "smartShelf_invalid_abridged" ||
			c.name == "smartShelf_invalid_profile_exclude_unknown" ||
			c.name == "smartShelf_invalid_has_notes" ||
			c.name == "smartShelf_invalid_has_quote" ||
			c.name == "importJob_invalid_status" ||
			c.name == "book_invalid_favorite_bool" ||
			c.name == "book_negative_deleted_at" ||
			c.name == "book_favorite_rank_gt_max" ||
			c.name == "read_invalid_dnf_kind" ||
			c.name == "read_invalid_rating" ||
			c.name == "note_invalid_kind" ||
			c.name == "note_invalid_anchor_unit_annotation" ||
			c.name == "note_invalid_anchor_unit_oob"
		cases = append(cases, sweepCase{
			name: "semantic/" + c.name,
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				mutateU1Rec(t, dir, c.op, c.occ, c.fn)
			},
			lazyUserID:   1,
			semanticOnly: !structural,
		})
	}
	// Duplicate/extra primary record exceeding header count.
	cases = append(cases,
		sweepCase{
			name: "semantic/extra_book_exceeding_header_count",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseU1Recs)
				bi := findFirstRec(recs, opBook)
				extra := rawRecord{op: opBook, payload: append([]byte(nil), recs[bi].payload...)}
				recs = append(recs[:bi+1], append([]rawRecord{extra}, recs[bi+1:]...)...)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "semantic/missing_book_record",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				recs := cloneRecs(baseU1Recs)
				bi := findFirstRec(recs, opBook)
				recs = append(recs[:bi], recs[bi+1:]...)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
			},
			lazyUserID: 1,
		},
	)

	// --- 5. Truncation & CRC trailer flips ---
	for _, pos := range []int{0, 4, 63, 64, 67, len(baseU1) - 5, len(baseU1) - 1} {
		p := pos
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/u1_truncate_at_%d", p),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				check(t, os.WriteFile(userGenPath(dir, 1, d1.gen), baseU1[:p], 0600))
			},
			lazyUserID: 1,
		})
	}
	for i := range crcSize {
		idx := i
		cases = append(cases, sweepCase{
			name: fmt.Sprintf("framing/u1_crc_flip_byte_%d", idx),
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append([]byte(nil), baseU1...)
				b[len(b)-crcSize+idx] ^= 0xff
				check(t, os.WriteFile(userGenPath(dir, 1, d1.gen), b, 0600))
			},
			lazyUserID: 1,
		})
	}

	// --- 6. Cross-file & filesystem anomalies ---
	cases = append(cases,
		sweepCase{
			name: "fs/missing_user_1_file",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				check(t, os.Remove(userGenPath(dir, 1, d1.gen)))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "fs/missing_user_3_seq_only_file",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				check(t, os.Remove(userGenPath(dir, 3, d3.gen)))
			},
			lazyUserID: 3,
		},
		sweepCase{
			name: "fs/extra_trailing_byte_u1",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				b := append(append([]byte(nil), baseU1...), 0x42)
				check(t, os.WriteFile(userGenPath(dir, 1, d1.gen), b, 0600))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "fs/symlink_user_file",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				outside := filepath.Join(t.TempDir(), "u1.bin")
				check(t, os.WriteFile(outside, baseU1, 0600))
				p := userGenPath(dir, 1, d1.gen)
				check(t, os.Remove(p))
				check(t, os.Symlink(outside, p))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "fs/symlink_shard_dir",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				outside := filepath.Join(t.TempDir(), "shard1")
				check(t, os.MkdirAll(outside, 0700))
				check(t, os.WriteFile(filepath.Join(outside, filepath.Base(userGenPath(dir, 1, d1.gen))), baseU1, 0600))
				shard := userShardDir(dir, 1)
				check(t, os.RemoveAll(shard))
				check(t, os.Symlink(outside, shard))
			},
			lazyUserID: 1,
		},
		sweepCase{
			name: "fs/symlink_users_root",
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				outside := filepath.Join(t.TempDir(), "users_real")
				copyStoreDir(t, filepath.Join(dir, "users"), outside)
				usersRoot := filepath.Join(dir, "users")
				check(t, os.RemoveAll(usersRoot))
				check(t, os.Symlink(outside, usersRoot))
			},
		},
	)
	for _, marker := range []string{".backup.incomplete", "snapshot.tmp", "snapshot.bin.tmp", "wal.tmp"} {
		mk := marker
		cases = append(cases, sweepCase{
			name: "fs/marker_" + mk,
			mutate: func(t *testing.T, dir string, _ map[uint32]userGenDesc) {
				check(t, os.WriteFile(filepath.Join(dir, mk), []byte("x"), 0600))
			},
			tempMarker: mk != backupIncompleteMarker && mk != "wal.tmp",
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSweepCase(t, tc, gens)
		})
	}
}

// TestKnownTagLimitsMatchAndWithinUint64Mask independently verifies that prod
// pzu1KnownTagLimit matches expectedPZU1MaxTags and fails closed if any known
// record schema exceeds 64 tags (guarding fieldsUnique's uint64 shift mask).
func TestKnownTagLimitsMatchAndWithinUint64Mask(t *testing.T) {
	for op := range 256 {
		got := pzu1KnownTagLimit(byte(op))
		want := expectedPZU1MaxTags[byte(op)]
		if got != want {
			t.Errorf("pzu1KnownTagLimit(%d) = %d, want %d", op, got, want)
		}
		if got > 64 {
			t.Fatalf("pzu1KnownTagLimit(%d) = %d exceeds uint64 bitmask width (64)", op, got)
		}
	}
	for op, maxTag := range expectedPZU1MaxTags {
		if maxTag <= 0 || maxTag > 64 {
			t.Fatalf("expectedPZU1MaxTags[%d] = %d out of 1..64 range", op, maxTag)
		}
	}
	for op, maxTag := range expectedSnapshotV2MaxTags {
		if maxTag <= 0 || maxTag > 64 {
			t.Fatalf("expectedSnapshotV2MaxTags[%d] = %d out of 1..64 range", op, maxTag)
		}
	}
	// Verify fieldsUnique fails closed if invoked with > 64 fields.
	var slots [65]uint8
	fields := make([]any, 65)
	for i := range slots {
		fields[i] = &slots[i]
	}
	c := codec{src: []byte{1, 1, 1}, decoding: true}
	c.fieldsUnique(fields...)
	if !c.bad {
		t.Fatal("fieldsUnique with > 64 fields did not fail closed")
	}
}

// TestForwardCompatUnknownTLVTagsV2 locks in the current forward-compatibility
// behavior of codec.go: well-framed unknown TLV tags (> len(fields)) are skipped
// without error across PZS1 v2 metadata, opEdition, and all 10 PZU1 v1 record types.
func TestForwardCompatUnknownTLVTagsV2(t *testing.T) {
	baseSnap, gens, _, _ := loadGoldenV2Gens(t)
	baseHdr, baseRecs, _ := parseSnapshotV2Raw(t, baseSnap)
	d1 := gens[1]
	baseU1 := capture(os.ReadFile(userGenPath(goldenV2Dir, 1, d1.gen))).must(t)
	baseU1Hdr, baseU1Recs, _ := parseUserFileV1Raw(t, baseU1)

	for _, op := range []byte{recGlobalSeq, recUserGen, opWork, opEdition} {
		o := op
		nextUnknown := byte(expectedSnapshotV2MaxTags[o] + 1)
		switch o {
		case opWork:
			nextUnknown = 18 // tag 17 is reserved for OwnerUserID (nonzero rejected on legacy opWork)
		case opEdition:
			nextUnknown = 21 // tag 20 is reserved for OwnerUserID (nonzero rejected on legacy opEdition)
		}
		for _, unknownTag := range []byte{nextUnknown, 99} {
			ut := unknownTag
			t.Run(fmt.Sprintf("snapshot_op_%d_unknown_tag_%d", o, ut), func(t *testing.T) {
				dir := t.TempDir()
				copyStoreDir(t, goldenV2Dir, dir)
				recs := cloneRecs(baseRecs)
				idx := findFirstRec(recs, o)
				recs[idx].payload = append(recs[idx].payload, ut, 1, 1)
				check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
				check(t, capture(VerifyBackupStructural(dir)).err)
				check(t, capture(VerifyBackup(dir)).err)
				rep := capture(InspectDir(dir)).must(t)
				equal(t, rep.SnapshotValid, true)
				s := capture(Open(dir, Options{DisableSync: true})).must(t)
				check(t, s.VerifyInvariants())
				check(t, s.Close())
			})
		}
	}
	for _, op := range []byte{
		opBook, opRead, opLog, opUserBookText, opReadThroughReason,
		opProgressNote, opUserShelf, opSmartShelf, opImportJob, opImportRow,
	} {
		o := op
		nextUnknown := byte(expectedPZU1MaxTags[o] + 1)
		if o == opLog {
			nextUnknown = 7 // tag 6 is WAL-only and forbidden in PZU1
		}
		for _, unknownTag := range []byte{nextUnknown, 99} {
			ut := unknownTag
			t.Run(fmt.Sprintf("pzu1_op_%d_unknown_tag_%d", o, ut), func(t *testing.T) {
				dir := t.TempDir()
				copyStoreDir(t, goldenV2Dir, dir)
				recs := cloneRecs(baseU1Recs)
				idx := findFirstRec(recs, o)
				recs[idx].payload = append(recs[idx].payload, ut, 1, 1)
				updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
				check(t, capture(VerifyBackupStructural(dir)).err)
				check(t, capture(VerifyBackup(dir)).err)
				rep := capture(InspectDir(dir)).must(t)
				equal(t, rep.SnapshotValid, true)
				s := capture(Open(dir, Options{DisableSync: true})).must(t)
				check(t, s.VerifyInvariants())
				check(t, s.Close())
			})
		}
	}
}

func TestSalvageRejectsIncompleteBackupWithoutSnapshot(t *testing.T) {
	for _, marker := range []string{backupIncompleteMarker, "wal.tmp"} {
		mk := marker
		t.Run(mk, func(t *testing.T) {
			src := t.TempDir()
			check(t, os.WriteFile(filepath.Join(src, mk), []byte("incomplete"), 0600))
			dst := filepath.Join(t.TempDir(), "salvaged")
			_, err := SalvageDir(src, dst)
			expect(t, err, ErrCorrupt)
		})
	}
}
