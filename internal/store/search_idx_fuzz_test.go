package store

import (
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"hashbooks/internal/model"
)

type sidecarFuzzFixture struct {
	snapLSN      uint64
	snapSize     uint64
	snapCRC      uint32
	workCount    uint32
	editionCount uint32
	validIdx     []byte
	tmpl         *Store
	probeDir     string
	queries      []string
}

func newSidecarFuzzFixture(f *testing.F, numWorks int, commonPrefix bool, queries []string) sidecarFuzzFixture {
	f.Helper()
	dir := f.TempDir()
	opts := Options{DisableSync: true}

	sb, err := NewSeedBuilder(dir)
	if err != nil {
		f.Fatalf("NewSeedBuilder: %v", err)
	}
	for i := 1; i <= numWorks; i++ {
		title := fmt.Sprintf("The Term%03d Novel %d", i%150, i)
		if commonPrefix {
			title = fmt.Sprintf("Common Item%04d %d", i%200, i)
		}
		if _, err := sb.AddWork(model.Work{
			Key:            fmt.Sprintf("w:%d", i),
			Title:          title,
			Authors:        []string{fmt.Sprintf("Author%02d", i%40)},
			SeedPopularity: uint16((i * 10) % 65000),
		}); err != nil {
			f.Fatalf("AddWork(%d): %v", i, err)
		}
	}
	if _, err := sb.AddEdition(model.Edition{
		WorkID: 1,
		Title:  "Alternate Sidecar Edition",
		Format: model.FormatPrint,
	}); err != nil {
		f.Fatalf("AddEdition: %v", err)
	}
	if _, err := sb.Close(); err != nil {
		f.Fatalf("SeedBuilder.Close: %v", err)
	}

	idxPath := filepath.Join(dir, searchIdxFile)
	_ = os.Remove(idxPath)

	// Open once without search.idx to generate a valid sidecar.
	s := capture(Open(dir, opts)).must(f)
	snapLSN := s.LSN()
	workCount := uint32(len(s.works) - 1)
	editionCount := uint32(len(s.editions) - 1)
	check(f, s.Close())

	_, snapSize, snapCRC, err := readSnapshotInfo(filepath.Join(dir, "snapshot.bin"), nil, false, nil)
	if err != nil {
		f.Fatalf("readSnapshotInfo: %v", err)
	}
	validIdx := capture(os.ReadFile(idxPath)).must(f)

	tmpl := newStore(dir)
	if _, _, err := tmpl.readCurrentSnapshotInfo(); err != nil {
		f.Fatalf("load template snapshot: %v", err)
	}
	if uint32(len(tmpl.works)-1) != workCount || uint32(len(tmpl.editions)-1) != editionCount {
		f.Fatalf("template dimensions mismatch")
	}

	return sidecarFuzzFixture{
		snapLSN:      snapLSN,
		snapSize:     snapSize,
		snapCRC:      snapCRC,
		workCount:    workCount,
		editionCount: editionCount,
		validIdx:     validIdx,
		tmpl:         tmpl,
		probeDir:     f.TempDir(),
		queries:      queries,
	}
}

func (fx *sidecarFuzzFixture) stampAndResign(in []byte) []byte {
	cp := slices.Clone(in)
	copy(cp[0:4], searchIdxMagic)
	byteOrder.PutUint32(cp[4:8], searchIdxVersion)
	byteOrder.PutUint64(cp[8:16], fx.snapLSN)
	byteOrder.PutUint32(cp[16:20], fx.workCount)
	byteOrder.PutUint32(cp[20:24], fx.editionCount)
	byteOrder.PutUint32(cp[24:28], fx.workCount)
	byteOrder.PutUint32(cp[28:32], fx.snapCRC)
	byteOrder.PutUint64(cp[32:40], fx.snapSize)
	byteOrder.PutUint64(cp[104:112], 0)
	sum := crc32.ChecksumIEEE(cp[:len(cp)-crcSize])
	byteOrder.PutUint32(cp[len(cp)-crcSize:], sum)
	return cp
}

func (fx *sidecarFuzzFixture) probe(t *testing.T, payload []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fx.probeDir, searchIdxFile), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	idx, ok := loadSearchSidecar(fx.probeDir, fx.snapLSN, fx.snapSize, fx.snapCRC, fx.workCount, fx.editionCount)
	if !ok {
		return
	}
	fx.tmpl.search = idx
	// Must never panic on any query against a loaded sidecar.
	for _, q := range fx.queries {
		_ = fx.tmpl.SearchWorks(q, 10)
	}
}

func (fx *sidecarFuzzFixture) addSeeds(f *testing.F) {
	f.Helper()
	f.Add(fx.validIdx)
	f.Add([]byte{})
	f.Add(fx.validIdx[:searchIdxHeader-1])
	f.Add(fx.validIdx[:len(fx.validIdx)-1])
	badCRC := slices.Clone(fx.validIdx)
	badCRC[len(badCRC)-1] ^= 0xff
	f.Add(badCRC)
}

func FuzzSearchSidecarLoad(f *testing.F) {
	fx := newSidecarFuzzFixture(f, 200, false, []string{
		"", "the", "term001", "term", "novel 42", "author07", "alternate sidecar", "nonexistentxyz",
	})
	fx.addSeeds(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		fx.probe(t, data)
		if len(data) >= searchIdxHeader+crcSize {
			fx.probe(t, fx.stampAndResign(data))
		}
	})
}

func FuzzSearchSidecarHighDF(f *testing.F) {
	// Exceed highDFThreshold (4096) so baseHighDFIdx and baseHighDF are non-empty.
	fx := newSidecarFuzzFixture(f, highDFThreshold+128, true, []string{
		"", "common", "comm", "common item0042", "item0042", "author07", "alternate sidecar", "nonexistentxyz",
	})
	var hdr [searchIdxHeader]byte
	copy(hdr[:], fx.validIdx[:searchIdxHeader])
	meta, ok := decodeSearchIdxMeta(&hdr)
	if !ok || meta.highDFIdxCount == 0 || meta.highDFCount == 0 {
		f.Fatalf("expected populated high-DF sections in seed sidecar: ok=%v meta=%+v", ok, meta)
	}
	fx.addSeeds(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		fx.probe(t, data)
		if len(data) >= searchIdxHeader+crcSize {
			fx.probe(t, fx.stampAndResign(data))
		}
	})
}
