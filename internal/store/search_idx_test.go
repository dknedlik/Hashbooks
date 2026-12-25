package store

import (
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"hashbooks/internal/model"
)

func TestSearchSidecarRoundTripAndWALReplay(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)

	// Exceed highDFThreshold for "the" so baseHighDFIdx/baseHighDF are populated.
	totalWorks := highDFThreshold + 80
	for i := 1; i <= totalWorks; i++ {
		title := fmt.Sprintf("The Volume %04d", i)
		var pop uint16
		if i%100 == 0 {
			pop = uint16(i)
		}
		if i == 1 {
			title = "The"
			pop = 100
		}
		if i == 2 {
			title = "The"
			pop = 50000
		}
		capture(s.PutWork(model.Work{
			Key:            fmt.Sprintf("w:%d", i),
			Title:          title,
			Authors:        []string{fmt.Sprintf("Author %02d", i%30)},
			SeedPopularity: pop,
		})).must(t)
	}
	capture(s.PutEdition(model.Edition{
		WorkID: 3,
		Title:  "Special Alternate Edition Title",
		Format: model.FormatPrint,
		ISBN13: "9780441172719",
	})).must(t)

	// Compact writes snapshot.bin + search.idx (once deltaDocs is 0).
	check(t, s.Compact())
	// After Compact() with decoupled search rebuild, deltaDocs may be non-zero
	// until search is rebuilt; force a clean open without sidecar to generate search.idx.
	check(t, s.Close())

	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)

	// First cold open builds search and persists search.idx.
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	if _, err := os.Stat(idxPath); err != nil {
		t.Fatalf("expected search.idx to be written on cold open: %v", err)
	}

	queries := []string{"the", "volume 0042", "special alternate", "author 07", "the volume 4100", "nonexistentxyz"}
	want := make(map[string][]uint32, len(queries))
	for _, q := range queries {
		want[q] = searchIDs(s, q, 20)
	}
	wantVocab := len(s.search.baseVocab)
	wantHighDF := len(s.search.baseHighDFIdx)
	if wantHighDF == 0 {
		t.Fatal("expected non-empty baseHighDFIdx for high-DF term 'the'")
	}
	check(t, s.Close())

	// Second cold open MUST load search.idx directly and produce identical results.
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	equal(t, len(s.search.baseVocab), wantVocab)
	equal(t, len(s.search.baseHighDFIdx), wantHighDF)
	equal(t, s.search.deltaDocs, 0)
	for _, q := range queries {
		equal(t, searchIDs(s, q, 20), want[q])
	}

	// Now apply WAL mutations on top of the snapshot+sidecar without compacting:
	// 1) new work with high SeedPopularity matching "the"
	newWork := capture(s.PutWork(model.Work{
		Key:            "w:wal-new",
		Title:          "The",
		Authors:        []string{"New Author"},
		SeedPopularity: 60000,
	})).must(t)
	// 2) promote existing base work's SeedPopularity
	w1, _ := s.GetWork(1)
	w1.SeedPopularity = 65000
	capture(s.PutWork(w1)).must(t)
	// 3) edit existing base work's title
	w10, _ := s.GetWork(10)
	w10.Title = "Renamed In WAL"
	capture(s.PutWork(w10)).must(t)
	// 4) add alternate edition title to existing base work
	capture(s.PutEdition(model.Edition{
		WorkID: 11,
		Title:  "WAL Edition Alias",
		Format: model.FormatEbook,
	})).must(t)
	// 5) edit non-search field on a work (should not require dirtying)
	w12, _ := s.GetWork(12)
	w12.MedianPages = 420
	capture(s.PutWork(w12)).must(t)

	walQueries := []string{"the", "volume 0010", "renamed in wal", "wal edition alias", "new author", "special alternate"}
	expectedWithWAL := make(map[string][]uint32, len(walQueries))
	for _, q := range walQueries {
		expectedWithWAL[q] = searchIDs(s, q, 20)
	}
	equal(t, expectedWithWAL["the"][0], w1.ID)
	equal(t, expectedWithWAL["the"][1], newWork.ID)
	equal(t, expectedWithWAL["renamed in wal"], []uint32{10})
	equal(t, expectedWithWAL["wal edition alias"], []uint32{11})
	equal(t, expectedWithWAL["volume 0010"], []uint32(nil))
	check(t, s.Close())

	// Reopen WITH search.idx + WAL delta replay.
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	if s.search.deltaDocs == 0 {
		t.Fatal("expected non-zero deltaDocs after WAL replay on top of sidecar")
	}
	for _, q := range walQueries {
		equal(t, searchIDs(s, q, 20), expectedWithWAL[q])
	}
	check(t, s.Close())

	// Remove search.idx and compare bit-for-bit against full rebuildSearch().
	check(t, os.Remove(idxPath))
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	for _, q := range walQueries {
		equal(t, searchIDs(s, q, 20), expectedWithWAL[q])
	}
	check(t, s.Close())
}

func TestSearchSidecarCorruptionFallback(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	for i := 1; i <= 50; i++ {
		capture(s.PutWork(model.Work{
			Key:     fmt.Sprintf("w:%d", i),
			Title:   fmt.Sprintf("Chronicle %d", i),
			Authors: []string{"Ada Writer"},
		})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())

	// Ensure search.idx exists for the compacted snapshot.
	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)
	s = capture(Open(dir, opts)).must(t)
	want := searchIDs(s, "chronicle 25", 10)
	check(t, s.Close())

	orig := capture(os.ReadFile(idxPath)).must(t)
	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"stale LSN", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			byteOrder.PutUint64(out[8:16], byteOrder.Uint64(out[8:16])+999)
			return out
		}},
		{"stale work count", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			byteOrder.PutUint32(out[16:20], byteOrder.Uint32(out[16:20])+1)
			return out
		}},
		{"wrong version", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			byteOrder.PutUint32(out[4:8], 99)
			return out
		}},
		{"bad magic", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			copy(out[0:4], "BAD!")
			return out
		}},
		{"truncated", func(b []byte) []byte {
			return b[:len(b)/2]
		}},
		{"single-byte bit-flip in body", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			out[len(out)/2] ^= 0x01
			return out
		}},
		{"single-byte bit-flip in CRC trailer", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			out[len(out)-1] ^= 0x80
			return out
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check(t, os.WriteFile(idxPath, tc.mutate(orig), 0600))
			reopened := capture(Open(dir, opts)).must(t)
			defer func() { check(t, reopened.Close()) }()
			check(t, reopened.VerifyInvariants())
			equal(t, searchIDs(reopened, "chronicle 25", 10), want)
		})
	}
}

func BenchmarkColdOpenSearchSidecar(b *testing.B) {
	const numWorks = 10_000
	dir := b.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(b)
	for i := range numWorks {
		capture(s.PutWork(scaleWork(i))).must(b)
	}
	if err := s.Compact(); err != nil {
		b.Fatal(err)
	}
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}

	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)
	// First open creates search.idx.
	s = capture(Open(dir, opts)).must(b)
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}
	savedIdx, err := os.ReadFile(idxPath)
	if err != nil {
		b.Fatalf("read search.idx: %v", err)
	}
	b.Logf("search.idx size for %d works: %d bytes", numWorks, len(savedIdx))

	b.Run("with_sidecar", func(b *testing.B) {
		if err := os.WriteFile(idxPath, savedIdx, 0600); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for range b.N {
			st, err := Open(dir, opts)
			if err != nil {
				b.Fatal(err)
			}
			if err := st.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("without_sidecar", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			_ = os.Remove(idxPath)
			b.StartTimer()
			st, err := Open(dir, opts)
			if err != nil {
				b.Fatal(err)
			}
			if err := st.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestSearchSidecarRejectsSwappedSnapshotSameLSN(t *testing.T) {
	opts := Options{DisableSync: true}
	dirA := t.TempDir()
	sA := capture(Open(dirA, opts)).must(t)
	capture(sA.PutWork(model.Work{Key: "w:1", Title: "Alpha Novel", Authors: []string{"Writer One"}})).must(t)
	check(t, sA.Compact())
	check(t, sA.Close())

	// Ensure search.idx exists for dirA.
	sA = capture(Open(dirA, opts)).must(t)
	check(t, sA.Close())

	dirB := t.TempDir()
	sB := capture(Open(dirB, opts)).must(t)
	capture(sB.PutWork(model.Work{Key: "w:1", Title: "Beta Chronicle", Authors: []string{"Writer Two"}})).must(t)
	check(t, sB.Compact())
	check(t, sB.Close())

	// Swap dirB's snapshot.bin (same LSN=1, workCount=1, editionCount=0) next to dirA's search.idx.
	snapB := capture(os.ReadFile(filepath.Join(dirB, "snapshot.bin"))).must(t)
	check(t, os.WriteFile(filepath.Join(dirA, "snapshot.bin"), snapB, 0600))

	reopened := capture(Open(dirA, opts)).must(t)
	defer func() { check(t, reopened.Close()) }()
	check(t, reopened.VerifyInvariants())
	equal(t, searchIDs(reopened, "alpha", 10), []uint32(nil))
	equal(t, searchIDs(reopened, "beta", 10), []uint32{1})
}

func TestSearchAdmissionGuardRejectsBeforeWALCommit(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()
	capture(s.PutWork(model.Work{Key: "w:1", Title: "Short"})).must(t)
	lsnBefore := s.LSN()
	walBefore := s.WALBytes()

	s.searchArenaLimit = 128
	longTitle := "This title is intentionally much longer than the configured search arena limit"
	expect(t, capture(s.PutWork(model.Work{Key: "w:2", Title: longTitle})).err, ErrInvalid)
	equal(t, s.LSN(), lsnBefore)
	equal(t, s.WALBytes(), walBefore)

	expect(t, capture(s.PutEdition(model.Edition{WorkID: 1, Title: longTitle, Format: model.FormatPrint})).err, ErrInvalid)
	equal(t, s.LSN(), lsnBefore)
	equal(t, s.WALBytes(), walBefore)

	// Non-search update (e.g. edition without title) still commits cleanly.
	capture(s.PutEdition(model.Edition{WorkID: 1, Format: model.FormatPrint, PageCount: 250})).must(t)
	equal(t, s.LSN(), lsnBefore+1)

	// Reset limit and confirm store remains usable and consistent.
	s.searchArenaLimit = 0
	check(t, s.VerifyInvariants())
}

func TestHighDFExcludesOverriddenBasePostings(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)

	// 4,000 exact "zeta" matches + 150 prefix "zetax..." matches (< highDFThreshold = 4096).
	for i := range 4000 {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("w:e:%d", i),
			Title: fmt.Sprintf("zeta %d", i),
		})).must(t)
	}
	for i := range 150 {
		capture(s.PutWork(model.Work{
			Key:   fmt.Sprintf("w:p:%d", i),
			Title: fmt.Sprintf("zetax%03d", i),
		})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())

	// Build sidecar cleanly at 4,150 works.
	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)
	s = capture(Open(dir, opts)).must(t)

	// Apply 97 popularity-only updates to existing base works containing "zeta".
	// Naive base(4000) + delta(97) = 4097 > 4096; exact live DF is still 4000 <= 4096!
	for i := 1; i <= 97; i++ {
		w, ok := s.GetWork(uint32(i))
		if !ok {
			t.Fatalf("missing work %d", i)
		}
		w.SeedPopularity = uint16(1000 + i)
		capture(s.PutWork(w)).must(t)
	}
	if s.search.isHighDF("zeta", func() int { at, _ := s.search.findVocab("zeta"); return at }(), true) {
		t.Fatal("expected exact live DF for 'zeta' to be 4000 (not high-DF)")
	}
	check(t, s.Close())

	// Reopen WITH sidecar + WAL replay.
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	gotSidecar := searchIDs(s, "zeta", 5000)
	check(t, s.Close())

	// Reopen WITHOUT sidecar (full rebuild).
	check(t, os.Remove(idxPath))
	s = capture(Open(dir, opts)).must(t)
	check(t, s.VerifyInvariants())
	gotRebuild := searchIDs(s, "zeta", 5000)
	check(t, s.Close())

	equal(t, gotSidecar, gotRebuild)
}

func resignSidecarCRC(buf []byte) []byte {
	out := append([]byte(nil), buf...)
	sum := crc32.ChecksumIEEE(out[:len(out)-crcSize])
	byteOrder.PutUint32(out[len(out)-crcSize:], sum)
	return out
}

func TestSearchSidecarDeepValidationFallbacks(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	for i := 1; i <= highDFThreshold+10; i++ {
		capture(s.PutWork(model.Work{Key: fmt.Sprintf("w:%d", i), Title: fmt.Sprintf("The Item %d", i)})).must(t)
	}
	check(t, s.Compact())
	check(t, s.Close())

	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)
	s = capture(Open(dir, opts)).must(t)
	want := searchIDs(s, "item 42", 10)
	check(t, s.Close())

	orig := capture(os.ReadFile(idxPath)).must(t)
	var hdr [searchIdxHeader]byte
	copy(hdr[:], orig[:searchIdxHeader])
	meta, ok := decodeSearchIdxMeta(&hdr)
	if !ok {
		t.Fatal("failed to decode test sidecar header")
	}

	// Calculate section offsets for targeted CRC-valid mutations.
	postOff := uint64(searchIdxHeader)
	skipOff := postOff + meta.postingsLen
	vocabOff := skipOff + meta.skipsCount*skipElemBytes
	vocabBytesOff := vocabOff + meta.vocabCount*vocabElemBytes
	eytzOff := vocabBytesOff + meta.vocabBytesLen
	highDFIdxOff := eytzOff + meta.eytzCount*eytzElemBytes
	if meta.highDFIdxCount == 0 {
		t.Fatal("expected non-empty highDFIdx in test sidecar")
	}

	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"CRC-valid highDF count > highDFTopK", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			byteOrder.PutUint16(out[highDFIdxOff+8:highDFIdxOff+10], highDFTopK+1)
			return resignSidecarCRC(out)
		}},
		{"CRC-valid malformed varint in postings", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			out[postOff] = 0x80 // truncated continuation byte
			return resignSidecarCRC(out)
		}},
		{"CRC-valid wrong skip pointer", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			byteOrder.PutUint32(out[skipOff+4:skipOff+8], 0)
			return resignSidecarCRC(out)
		}},
		{"CRC-valid zero delta in postings", func(b []byte) []byte {
			out := append([]byte(nil), b...)
			out[postOff] = 0x00
			return resignSidecarCRC(out)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check(t, os.WriteFile(idxPath, tc.mutate(orig), 0600))
			reopened := capture(Open(dir, opts)).must(t)
			defer func() { check(t, reopened.Close()) }()
			check(t, reopened.VerifyInvariants())
			equal(t, searchIDs(reopened, "item 42", 10), want)
		})
	}
}

func TestSearchSidecarLargeWALReplayFallsBackToRebuild(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	capture(s.PutWork(model.Work{Key: "w:0", Title: "Base Seed Work"})).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	// Ensure valid sidecar exists for snapshotLSN=1.
	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)
	s = capture(Open(dir, opts)).must(t)
	for i := 1; i <= searchDeltaLimit; i++ {
		capture(s.PutWork(model.Work{Key: fmt.Sprintf("w:%d", i), Title: fmt.Sprintf("Replay Work %d", i)})).must(t)
	}
	want := searchIDs(s, "replay work 1234", 10)
	check(t, s.Close())

	// Reopen: WAL has searchDeltaLimit dirty works -> should discard sidecar and rebuild cleanly.
	s = capture(Open(dir, opts)).must(t)
	defer func() { check(t, s.Close()) }()
	check(t, s.VerifyInvariants())
	equal(t, s.search.deltaDocs, 0)
	equal(t, s.search.baseDocs, uint32(1+searchDeltaLimit))
	equal(t, searchIDs(s, "replay work 1234", 10), want)
}

func TestOpenCleansStaleSearchSidecarTemps(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	capture(s.PutWork(model.Work{Key: "w:1", Title: "Clean Temp"})).must(t)
	check(t, s.Close())

	stale := filepath.Join(dir, ".search.idx-123.tmp")
	check(t, os.WriteFile(stale, []byte("abandoned"), 0600))
	s = capture(Open(dir, opts)).must(t)
	check(t, s.Close())

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file %q to be removed on Open, err=%v", stale, err)
	}
}

func TestSearchSidecarScaleAndGCProof(t *testing.T) {
	const numWorks = 25_000
	dir := t.TempDir()
	opts := Options{DisableSync: true}

	sb, err := NewSeedBuilder(dir)
	if err != nil {
		t.Fatalf("NewSeedBuilder: %v", err)
	}
	for i := 1; i <= numWorks; i++ {
		w := scaleWork(i)
		w.Key = fmt.Sprintf("w:%d", i)
		w.SeedPopularity = uint16((i * 17) % 65000)
		if _, err := sb.AddWork(w); err != nil {
			t.Fatalf("AddWork(%d): %v", i, err)
		}
	}
	if _, err := sb.Close(); err != nil {
		t.Fatalf("SeedBuilder.Close: %v", err)
	}

	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)

	// Cold open WITHOUT search.idx (also generates search.idx for the next comparison).
	runtime.GC()
	var mBeforeNoIdx, mAfterNoIdx runtime.MemStats
	runtime.ReadMemStats(&mBeforeNoIdx)
	t0 := time.Now()
	sNoIdx, err := Open(dir, opts)
	openNoIdx := time.Since(t0)
	runtime.ReadMemStats(&mAfterNoIdx)
	if err != nil {
		t.Fatalf("Open without sidecar: %v", err)
	}

	queries := []string{"the", "novel", "volume", "author", "chronicle", "garden", "12345", "nonexistentxyz"}
	want := make(map[string][]uint32, len(queries))
	for _, q := range queries {
		want[q] = searchIDs(sNoIdx, q, 25)
	}
	check(t, sNoIdx.Close())

	info, err := os.Stat(idxPath)
	if err != nil {
		t.Fatalf("expected search.idx to exist after cold open: %v", err)
	}

	// Cold open WITH search.idx.
	runtime.GC()
	var mBeforeIdx, mAfterIdx runtime.MemStats
	runtime.ReadMemStats(&mBeforeIdx)
	t1 := time.Now()
	sWithIdx, err := Open(dir, opts)
	openWithIdx := time.Since(t1)
	runtime.ReadMemStats(&mAfterIdx)
	if err != nil {
		t.Fatalf("Open with sidecar: %v", err)
	}
	infoAfter, err := os.Stat(idxPath)
	if err != nil || !os.SameFile(info, infoAfter) {
		t.Fatalf("expected Open to reuse existing search.idx without rewriting it (err=%v)", err)
	}

	for _, q := range queries {
		equal(t, searchIDs(sWithIdx, q, 25), want[q])
	}
	check(t, sWithIdx.Close())

	t.Logf("25,000-work search.idx size: %d bytes (%.2f MiB)", info.Size(), float64(info.Size())/(1024*1024))
	t.Logf("WITHOUT search.idx: openTime=%v TotalAlloc=%d bytes HeapObjects=%d NumGC=%d",
		openNoIdx, mAfterNoIdx.TotalAlloc-mBeforeNoIdx.TotalAlloc, mAfterNoIdx.HeapObjects, mAfterNoIdx.NumGC-mBeforeNoIdx.NumGC)
	t.Logf("WITH    search.idx: openTime=%v TotalAlloc=%d bytes HeapObjects=%d NumGC=%d",
		openWithIdx, mAfterIdx.TotalAlloc-mBeforeIdx.TotalAlloc, mAfterIdx.HeapObjects, mAfterIdx.NumGC-mBeforeIdx.NumGC)
}
