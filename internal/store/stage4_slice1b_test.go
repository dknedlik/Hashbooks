package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"hashbooks/internal/model"
)

// makeValidISBN13 constructs a valid 978 ISBN-13 from a 9-digit stem (0..999_999_999).
func makeValidISBN13(stem uint64) uint64 {
	var digits [12]uint64
	digits[0], digits[1], digits[2] = 9, 7, 8
	x := stem
	for i := 11; i >= 3; i-- {
		digits[i] = x % 10
		x /= 10
	}
	var sum uint64
	var v uint64
	for i := range 12 {
		v = v*10 + digits[i]
		sum += digits[i] * (1 + 2*uint64(i%2))
	}
	cd := (10 - sum%10) % 10
	return v*10 + cd
}

func makeRawISBNAliasChunk(entries []isbnAliasEntry) []byte {
	var buf []byte
	buf = binary.AppendUvarint(buf, uint64(len(entries)))
	var prev uint64
	for i, e := range entries {
		val := e.isbn13
		if i > 0 {
			val = e.isbn13 - prev
		}
		buf = binary.AppendUvarint(buf, val)
		buf = binary.AppendUvarint(buf, uint64(e.workID))
		prev = e.isbn13
	}
	return buf
}

type rawTitleAlias struct {
	workID uint32
	kind   byte
	title  string
	author string
}

func makeRawTitleAliasChunk(entries []rawTitleAlias) []byte {
	var buf []byte
	buf = binary.AppendUvarint(buf, uint64(len(entries)))
	for _, e := range entries {
		buf = binary.AppendUvarint(buf, uint64(e.workID))
		buf = append(buf, e.kind)
		buf = binary.AppendUvarint(buf, uint64(len(e.title)))
		buf = append(buf, e.title...)
		buf = binary.AppendUvarint(buf, uint64(len(e.author)))
		buf = append(buf, e.author...)
	}
	return buf
}

func buildRawWALFrame(op byte, lsn uint64, payload []byte) []byte {
	frame := make([]byte, walHeader+len(payload)+crcSize)
	copy(frame[:4], walMagic)
	frame[4] = version
	frame[5] = op
	byteOrder.PutUint64(frame[8:16], lsn)
	byteOrder.PutUint32(frame[16:20], uint32(len(payload)))
	copy(frame[walHeader:], payload)
	crc := crc32.ChecksumIEEE(frame[:walHeader+len(payload)])
	byteOrder.PutUint32(frame[walHeader+len(payload):], crc)
	return frame
}

func buildSnapshotV1Raw(lsn uint64, recs []rawRecord) []byte {
	var out []byte
	var hdr [snapHeader]byte
	copy(hdr[:4], snapMagic)
	byteOrder.PutUint32(hdr[4:8], snapVersionV1)
	byteOrder.PutUint64(hdr[8:16], lsn)
	out = append(out, hdr[:]...)
	for _, r := range recs {
		var rh [recHeader]byte
		rh[0] = r.op
		byteOrder.PutUint32(rh[1:5], uint32(len(r.payload)))
		out = append(out, rh[:]...)
		out = append(out, r.payload...)
	}
	return byteOrder.AppendUint32(out, crc32.ChecksumIEEE(out))
}

func TestStage4Slice1bStructSizesAndOpcodeMatrix(t *testing.T) {
	equal(t, unsafe.Sizeof(isbnAliasEntry{}), uintptr(16))
	equal(t, unsafe.Sizeof(titleAliasEntry{}), uintptr(24))

	for _, op := range []byte{opISBNAliasChunk, opTitleAliasChunk, opKeyOverride} {
		if validOp(op) {
			t.Fatalf("validOp(%d) = true, want false (snapshot-v2-only)", op)
		}
		if validSnapshotOp(op) {
			t.Fatalf("validSnapshotOp(%d) = true, want false (forbidden in PZS1 v1)", op)
		}
		if !validSnapshotOpV2(op) {
			t.Fatalf("validSnapshotOpV2(%d) = false, want true", op)
		}
		if validBatchSubOp(op) {
			t.Fatalf("validBatchSubOp(%d) = true, want false", op)
		}
		if sec := userFileSection(op); sec != 0 {
			t.Fatalf("userFileSection(%d) = %d, want 0 (forbidden in PZU1)", op, sec)
		}
	}
}

func TestStage4Slice1bSeedBuilderV2RoundTripMultiChunkAndCompact(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilderV2(dir)
	check(t, err)
	// Force aggressive chunk splitting so both ISBN and title aliases span multiple chunks.
	b.aliasChunkLimit = 64

	w1, err := b.AddWork(model.Work{
		Key:            "/works/OL100W",
		Title:          "The Three Musketeers",
		Authors:        []string{"Alexandre Dumas"},
		Year:           1844,
		MergedOLKeys:   []string{"/works/OL1000W"},
		Flags:          model.WorkFlagCoverLocked,
		SeedPopularity: 50000,
	})
	check(t, err)
	w2, err := b.AddWork(model.Work{
		Key:            "/works/OL200W",
		Title:          "Twenty Years After",
		Authors:        []string{"Alexandre Dumas"},
		Year:           1845,
		SeedPopularity: 30000,
	})
	check(t, err)
	w3, err := b.AddWork(model.Work{
		Key:            "loc:n2001001",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		Year:           1965,
		SeedPopularity: 45000,
	})
	check(t, err)

	// Reference edition on w1 with a valid ISBN-13 (also echoed in isbn_aliases for w1).
	refISBN13 := makeValidISBN13(100000001)
	refEd, err := b.AddEdition(model.Edition{
		WorkID:    w1,
		Title:     "The Three Musketeers",
		Format:    model.FormatHardcover,
		ISBN13:    fmt.Sprintf("%013d", refISBN13),
		PageCount: 625,
		Flags:     model.EditionFlagReference,
	})
	check(t, err)
	equal(t, refEd, uint32(1))

	check(t, b.AddWorkMeta(model.WorkMeta{
		WorkID:      w1,
		SeriesName:  "d'Artagnan Romances",
		Description: "Classic swashbuckling adventure.",
	}))

	// Add 25 ISBN aliases in unsorted order to verify sorting + multi-chunk delta encoding.
	wantISBN := make(map[uint64]uint32, 26)
	// Same work as reference edition: ALLOWED!
	check(t, b.AddISBNAlias(refISBN13, w1))
	wantISBN[refISBN13] = w1

	for i := range 25 {
		// Insert out of order (descending stems).
		stem := uint64(500000000 - i*7919)
		isbn := makeValidISBN13(stem)
		wid := uint32((i % 3) + 1)
		check(t, b.AddISBNAlias(isbn, wid))
		wantISBN[isbn] = wid
	}

	// Add title aliases covering all 8 kinds, multiple authors for the same normTitle,
	// empty normAuthor, Unicode text, and enough entries to split across multiple chunks.
	type taSpec struct {
		title  string
		author string
		workID uint32
		kind   model.TitleAliasKind
	}
	titleSpecs := []taSpec{
		{"three musketeers", "alexandre dumas", w1, model.TitleAliasLeadingArticleStripped},
		{"three musketeers", "dumas pere", w1, model.TitleAliasDArtagnanThreeMusketeers},
		{"three musketeers", "", w1, model.TitleAliasCanonical},
		{"les trois mousquetaires", "alexandre dumas", w1, model.TitleAliasOLArchiveEdition},
		{"twenty years after", "alexandre dumas", w2, model.TitleAliasDArtagnanTwentyYearsAfter},
		{"vingt ans apres", "alexandre dumas", w2, model.TitleAliasSubtitleStripped},
		{"vicomte de bragelonne", "alexandre dumas", w2, model.TitleAliasDArtagnanVicomteBragelonne},
		{"dune", "frank herbert", w3, model.TitleAliasCanonical},
		{"dune", "f herbert", w3, model.TitleAliasMerged},
		{"les misérables", "victor hugo", w1, model.TitleAliasOLArchiveEdition},
	}
	for _, spec := range titleSpecs {
		check(t, b.AddTitleAlias(spec.title, spec.author, spec.workID, spec.kind))
	}

	// Add key overrides (targeting canonical OL key, merged OL key, and loc: key).
	overrides := []model.KeyOverride{
		{
			FromKey:            "/works/OL9991W",
			ToKey:              "/works/OL100W",
			Rule:               "dartagnan_split",
			RequiresAuthor:     "alexandre dumas",
			ExcludesDerivative: true,
		},
		{
			FromKey: "se:dumas/twenty-years-after",
			ToKey:   "/works/OL1000W", // resolves via w1's MergedOLKeys
			Rule:    "merged_redirect",
		},
		{
			FromKey: "/works/OL9993W",
			ToKey:   "loc:n2001001",
			Rule:    "loc_canonical",
		},
	}
	for _, ov := range overrides {
		check(t, b.AddKeyOverride(ov))
	}

	stats, err := b.Close()
	check(t, err)
	equal(t, stats.Works, uint32(3))
	equal(t, stats.Editions, uint32(1))
	equal(t, stats.WorkMetas, uint32(1))
	equal(t, stats.ISBNAliases, uint32(len(wantISBN)))
	equal(t, stats.TitleAliases, uint32(len(titleSpecs)))
	equal(t, stats.KeyOverrides, uint32(len(overrides)))

	// Inspect raw snapshot.bin to confirm multi-chunk splitting actually happened.
	snapBytes := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	_, rawRecs, _ := parseSnapshotV2Raw(t, snapBytes)
	isbnChunks, titleChunks, ovRecs := 0, 0, 0
	for _, r := range rawRecs {
		switch r.op {
		case opISBNAliasChunk:
			isbnChunks++
			if len(r.payload) > 64 {
				t.Fatalf("opISBNAliasChunk payload %d exceeded configured limit 64", len(r.payload))
			}
		case opTitleAliasChunk:
			titleChunks++
			if len(r.payload) > 64 {
				t.Fatalf("opTitleAliasChunk payload %d exceeded configured limit 64", len(r.payload))
			}
		case opKeyOverride:
			ovRecs++
		}
	}
	if isbnChunks < 2 {
		t.Fatalf("expected multi-chunk ISBN aliases (>=2), got %d", isbnChunks)
	}
	if titleChunks < 2 {
		t.Fatalf("expected multi-chunk title aliases (>=2), got %d", titleChunks)
	}
	equal(t, ovRecs, len(overrides))

	// Offline structural + semantic + inspect checks (read-only).
	rep := capture(InspectDir(dir)).must(t)
	equal(t, rep.SnapshotExists, true)
	equal(t, rep.SnapshotValid, true)
	equal(t, rep.SnapshotVersion, uint32(snapVersionV2))
	equal(t, rep.SnapshotLSN, stats.LSN)
	equal(t, capture(VerifyBackupStructural(dir)).must(t), stats.LSN)
	equal(t, capture(VerifyBackup(dir)).must(t), stats.LSN)

	verifyStoreContents := func(s *Store) {
		t.Helper()
		check(t, s.VerifyInvariants())
		s.ViewCatalog(func(cv CatalogView) {
			equal(t, cv.ISBNAliasCount(), len(wantISBN))
			equal(t, cv.TitleAliasCount(), len(titleSpecs))
			equal(t, cv.KeyOverrideCount(), len(overrides))

			for isbn, wantWID := range wantISBN {
				gotWID, ok := cv.LookupISBNAlias(isbn)
				if !ok || gotWID != wantWID {
					t.Fatalf("LookupISBNAlias(%d) = (%d, %v), want (%d, true)", isbn, gotWID, ok, wantWID)
				}
			}
			if _, ok := cv.LookupISBNAlias(makeValidISBN13(999999999)); ok {
				t.Fatal("unexpected hit for absent ISBN alias")
			}

			// Multiple authors for same normTitle in exact order.
			type gotTA struct {
				author string
				workID uint32
				kind   model.TitleAliasKind
			}
			var got []gotTA
			cv.LookupTitleAliases("three musketeers", func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				got = append(got, gotTA{string(normAuthor), workID, kind})
				return true
			})
			wantTM := []gotTA{
				{"alexandre dumas", w1, model.TitleAliasLeadingArticleStripped},
				{"dumas pere", w1, model.TitleAliasDArtagnanThreeMusketeers},
				{"", w1, model.TitleAliasCanonical},
			}
			if !slices.Equal(got, wantTM) {
				t.Fatalf("LookupTitleAliases('three musketeers') = %+v, want %+v", got, wantTM)
			}

			// Early stop when callback returns false.
			visited := 0
			cv.LookupTitleAliases("three musketeers", func([]byte, uint32, model.TitleAliasKind) bool {
				visited++
				return false
			})
			equal(t, visited, 1)

			// Unicode match + miss.
			got = nil
			cv.LookupTitleAliases("les misérables", func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				got = append(got, gotTA{string(normAuthor), workID, kind})
				return true
			})
			if len(got) != 1 || got[0].author != "victor hugo" || got[0].workID != w1 {
				t.Fatalf("Unicode LookupTitleAliases got %+v", got)
			}
			got = nil
			cv.LookupTitleAliases("nonexistent title", func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				got = append(got, gotTA{string(normAuthor), workID, kind})
				return true
			})
			equal(t, len(got), 0)

			for _, ov := range overrides {
				gotOv, ok := cv.LookupKeyOverride(ov.FromKey)
				if !ok || gotOv != ov {
					t.Fatalf("LookupKeyOverride(%q) = (%+v, %v), want (%+v, true)", ov.FromKey, gotOv, ok, ov)
				}
			}
			// Bare OL key canonicalization on lookup.
			gotOv, ok := cv.LookupKeyOverride("OL9991W")
			if !ok || gotOv != overrides[0] {
				t.Fatalf("LookupKeyOverride('OL9991W') = (%+v, %v)", gotOv, ok)
			}
			if _, ok := cv.LookupKeyOverride("/works/OL404W"); ok {
				t.Fatal("unexpected hit for absent KeyOverride")
			}
		})
	}

	// Open, verify, mutate (user + book + new work), Compact (with small chunk limit too),
	// Backup, SalvageDir, and reopen.
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	verifyStoreContents(s)

	// Cannot orphan a KeyOverride.ToKey via PutWork update.
	w1Got, _ := s.GetWork(w1)
	w1BadKey := w1Got
	w1BadKey.Key = "/works/OL7777W"
	expect(t, capture(s.PutWork(w1BadKey)).err, ErrConflict)
	w1DropMerged := w1Got
	w1DropMerged.MergedOLKeys = []string{} // drops /works/OL1000W targeted by override[1]
	expect(t, capture(s.PutWork(w1DropMerged)).err, ErrConflict)

	u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
	capture(s.PutUserBook(u.ID, model.UserBook{UserID: u.ID, WorkID: w1, Status: model.StatusReading})).must(t)
	s.aliasChunkLimit = 64
	check(t, s.Compact())
	verifyStoreContents(s)

	backupDir := t.TempDir()
	check(t, s.Backup(backupDir))
	check(t, s.Close())

	// Verify compacted store, backup, and salvaged copy all preserve every alias and override.
	for _, checkDir := range []string{dir, backupDir} {
		equal(t, capture(InspectDir(checkDir)).must(t).SnapshotValid, true)
		check(t, capture(VerifyBackupStructural(checkDir)).err)
		check(t, capture(VerifyBackup(checkDir)).err)
		reopened := capture(Open(checkDir, Options{DisableSync: true})).must(t)
		verifyStoreContents(reopened)
		check(t, reopened.Close())
	}

	salvageDir := t.TempDir()
	capture(SalvageDir(dir, salvageDir)).must(t)
	check(t, capture(VerifyBackup(salvageDir)).err)
	salvaged := capture(Open(salvageDir, Options{DisableSync: true})).must(t)
	verifyStoreContents(salvaged)
	check(t, salvaged.Close())
}

func TestStage4Slice1bTitleAliasCollisionAndZeroAllocs(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilderV2(dir)
	check(t, err)
	w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Alpha"})
	check(t, err)
	w2, err := b.AddWork(model.Work{Key: "/works/OL2W", Title: "Beta"})
	check(t, err)

	// Add enough distinct titles that bucket collisions (mod 16/32/64) are guaranteed.
	// Find two distinct strings that land in the exact same bucket mod 64.
	targetTitle := "collision probe title"
	targetBucket := fnv64a(targetTitle) & 63
	var collidingTitle string
	for i := range 10000 {
		cand := fmt.Sprintf("other title %d", i)
		if fnv64a(cand)&63 == targetBucket && cand != targetTitle {
			collidingTitle = cand
			break
		}
	}
	if collidingTitle == "" {
		t.Fatal("failed to find colliding title in mod-64 bucket")
	}

	check(t, b.AddTitleAlias(targetTitle, "author one", w1, model.TitleAliasCanonical))
	check(t, b.AddTitleAlias(collidingTitle, "wrong author", w2, model.TitleAliasMerged))
	check(t, b.AddTitleAlias(targetTitle, "author two", w2, model.TitleAliasSubtitleStripped))
	for i := range 30 {
		check(t, b.AddTitleAlias(fmt.Sprintf("filler title %d", i), "filler", w1, model.TitleAliasCanonical))
	}
	isbn := makeValidISBN13(123456789)
	check(t, b.AddISBNAlias(isbn, w1))
	check(t, b.AddKeyOverride(model.KeyOverride{FromKey: "/works/OL9W", ToKey: "/works/OL1W"}))
	_, err = b.Close()
	check(t, err)

	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	// Confirm bucket size is 64 so targetTitle and collidingTitle genuinely share a bucket.
	s.catalogMu.RLock()
	equal(t, len(s.titleAliasBuckets), 64)
	s.catalogMu.RUnlock()

	// Verify full byte equality filters out collidingTitle cleanly.
	var hits int
	s.ViewCatalog(func(cv CatalogView) {
		cv.LookupTitleAliases(targetTitle, func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
			if string(normAuthor) == "wrong author" {
				t.Fatal("hash collision leaked wrong title into LookupTitleAliases callback")
			}
			hits++
			return true
		})
	})
	equal(t, hits, 2)

	// Zero-allocation verification on LookupTitleAliases, LookupISBNAlias, and LookupKeyOverride.
	var sinkWork uint32
	var sinkLen int
	s.ViewCatalog(func(cv CatalogView) {
		allocsTitle := testing.AllocsPerRun(100, func() {
			cv.LookupTitleAliases(targetTitle, func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				sinkWork ^= workID
				sinkLen += len(normAuthor)
				return true
			})
		})
		if allocsTitle != 0 {
			t.Fatalf("LookupTitleAliases allocated %v allocs/op, want 0", allocsTitle)
		}

		allocsISBN := testing.AllocsPerRun(100, func() {
			if wid, ok := cv.LookupISBNAlias(isbn); ok {
				sinkWork ^= wid
			}
		})
		if allocsISBN != 0 {
			t.Fatalf("LookupISBNAlias allocated %v allocs/op, want 0", allocsISBN)
		}

		allocsOverride := testing.AllocsPerRun(100, func() {
			if ov, ok := cv.LookupKeyOverride("/works/OL9W"); ok {
				sinkLen += len(ov.ToKey)
			}
		})
		if allocsOverride != 0 {
			t.Fatalf("LookupKeyOverride(canonical) allocated %v allocs/op, want 0", allocsOverride)
		}

		allocsBareOverride := testing.AllocsPerRun(100, func() {
			if ov, ok := cv.LookupKeyOverride("OL9W"); ok {
				sinkLen += len(ov.ToKey)
			}
		})
		if allocsBareOverride != 0 {
			t.Fatalf("LookupKeyOverride(bare OL key) allocated %v allocs/op, want 0", allocsBareOverride)
		}

		allocsPaddedOverride := testing.AllocsPerRun(100, func() {
			if ov, ok := cv.LookupKeyOverride("  OL9W  "); ok {
				sinkLen += len(ov.ToKey)
			}
		})
		if allocsPaddedOverride != 0 {
			t.Fatalf("LookupKeyOverride(padded bare OL key) allocated %v allocs/op, want 0", allocsPaddedOverride)
		}
	})
	if sinkWork == 0 && sinkLen == 0 {
		t.Fatal("unexpected zero sink")
	}
}

func TestStage4Slice1bUnifiedISBNOwnershipAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilderV2(dir)
	check(t, err)
	w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Dune"})
	check(t, err)
	w2, err := b.AddWork(model.Work{Key: "/works/OL2W", Title: "Foundation"})
	check(t, err)

	// Add concrete edition on w1 with ISBN-13 = 9780547928227 (ISBN-10 = 054792822X).
	_, err = b.AddEdition(model.Edition{WorkID: w1, ISBN13: "9780547928227"})
	check(t, err)
	// SeedBuilder must reject cross-format ISBN-10 on w2!
	expect(t, capture(b.AddEdition(model.Edition{WorkID: w2, ISBN10: "054792822X"})).err, ErrConflict)
	// SeedBuilder must reject isbn_alias for w2 colliding with w1's concrete edition!
	expect(t, b.AddISBNAlias(9780547928227, w2), ErrConflict)
	// SeedBuilder allows isbn_alias for w1 (same work as concrete edition).
	check(t, b.AddISBNAlias(9780547928227, w1))

	// Add alias-only ISBN-13 for w1: 9780441172719 (ISBN-10 = 0441172717).
	check(t, b.AddISBNAlias(9780441172719, w1))
	// Duplicate alias rejected.
	expect(t, b.AddISBNAlias(9780441172719, w1), ErrConflict)
	// Invalid ISBN-13 rejected.
	expect(t, b.AddISBNAlias(9780441172718, w1), ErrInvalid)
	// Unknown work rejected.
	expect(t, b.AddISBNAlias(makeValidISBN13(42), 99), ErrNotFound)

	_, err = b.Close()
	check(t, err)

	// Open WITH fsync/group-commit enabled so concurrent ISBN-10 vs ISBN-13 race hits group commit!
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	defer func() { check(t, s.Close()) }()

	// 1. PutEdition on w2 claiming w1's alias via ISBN13 -> ErrConflict.
	expect(t, capture(s.PutEdition(model.Edition{WorkID: w2, ISBN13: "9780441172719"})).err, ErrConflict)
	// 2. PutEdition on w2 claiming w1's alias via equivalent ISBN10 -> ErrConflict.
	expect(t, capture(s.PutEdition(model.Edition{WorkID: w2, ISBN10: "0441172717"})).err, ErrConflict)
	// 3. PutEdition on w1 claiming its OWN alias via ISBN10 -> ALLOWED!
	edOwn := capture(s.PutEdition(model.Edition{WorkID: w1, ISBN10: "0441172717"})).must(t)
	equal(t, edOwn.WorkID, w1)
	// 4. PutEdition on w1 updating same edition to also carry equivalent ISBN13 -> ALLOWED!
	edOwn.ISBN13 = "9780441172719"
	edOwn = capture(s.PutEdition(edOwn)).must(t)
	equal(t, edOwn.ISBN13, "9780441172719")

	// 5. Cross-format concrete edition conflict (no alias involved):
	//    w1 owns concrete ISBN10 080442957X (9780804429573); w2 tries ISBN13 9780804429573 -> ErrConflict.
	capture(s.PutEdition(model.Edition{WorkID: w1, ISBN10: "080442957X"})).must(t)
	expect(t, capture(s.PutEdition(model.Edition{WorkID: w2, ISBN13: "9780804429573"})).err, ErrConflict)
	//    Same work w1 can add an edition with the equivalent ISBN13 -> ALLOWED!
	capture(s.PutEdition(model.Edition{WorkID: w1, ISBN13: "9780804429573"})).must(t)

	// 6. Legacy non-checksum placeholder strings remain tolerated.
	capture(s.PutEdition(model.Edition{WorkID: w2, ISBN13: "1111111111111", ISBN10: "1111111111"})).must(t)

	// 7. Concurrent group-commit race: goroutine A claims ISBN-13 on w1, goroutine B
	//    claims equivalent ISBN-10 on w2 simultaneously across multiple rounds.
	for round := range 20 {
		stem := uint64(300000000 + round*13)
		isbn13Val := makeValidISBN13(stem)
		isbn13Str := fmt.Sprintf("%013d", isbn13Val)
		isbn10Str, ok := model.ISBN13To10(isbn13Str)
		if !ok {
			t.Fatalf("ISBN13To10(%q) failed", isbn13Str)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, errA = s.PutEdition(model.Edition{WorkID: w1, ISBN13: isbn13Str})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errB = s.PutEdition(model.Edition{WorkID: w2, ISBN10: isbn10Str})
		}()
		close(start)
		wg.Wait()

		okA, okB := errA == nil, errB == nil
		if okA == okB {
			t.Fatalf("round %d: expected exactly one winner, got errA=%v errB=%v", round, errA, errB)
		}
		if !okA && !errors.Is(errA, ErrConflict) {
			t.Fatalf("round %d: loser A got %v, want ErrConflict", round, errA)
		}
		if !okB && !errors.Is(errB, ErrConflict) {
			t.Fatalf("round %d: loser B got %v, want ErrConflict", round, errB)
		}
	}
	check(t, s.VerifyInvariants())
}

func TestStage4Slice1bOpcodeAllowlistRejection(t *testing.T) {
	validISBNPayload := makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: 9780441172719, workID: 1}})
	validTitlePayload := makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: byte(model.TitleAliasCanonical), title: "dune", author: "frank herbert"}})
	validOverridePayload, err := encode(nil, &model.KeyOverride{FromKey: "/works/OL2W", ToKey: "/works/OL1W"})
	check(t, err)

	ops := []struct {
		name    string
		op      byte
		payload []byte
	}{
		{"opISBNAliasChunk", opISBNAliasChunk, validISBNPayload},
		{"opTitleAliasChunk", opTitleAliasChunk, validTitlePayload},
		{"opKeyOverride", opKeyOverride, validOverridePayload},
	}

	// 1. Reject 36..38 in PZS1 v1 snapshots.
	for _, tc := range ops {
		t.Run("v1_snapshot_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cntPayload, err := encode(nil, &counts{1, 0, 0, 0, 0, 0})
			check(t, err)
			wPayload, err := encode(nil, &model.Work{ID: 1, Key: "/works/OL1W", Title: "Dune"})
			check(t, err)
			snap := buildSnapshotV1Raw(1, []rawRecord{
				{op: recCounts, payload: cntPayload},
				{op: opWork, payload: wPayload},
				{op: tc.op, payload: tc.payload},
			})
			check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), snap, 0600))
			check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
			rep := capture(InspectDir(dir)).must(t)
			equal(t, rep.SnapshotValid, false)
		})
	}

	// 2. Reject 36..38 in WAL PZW1 frames.
	for _, tc := range ops {
		t.Run("wal_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{DisableSync: true})).must(t)
			capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune"})).must(t)
			nextLSN := s.LSN() + 1
			check(t, s.Close())

			walPath := filepath.Join(dir, "wal.log")
			walData := capture(os.ReadFile(walPath)).must(t)
			walData = append(walData, buildRawWALFrame(tc.op, nextLSN, tc.payload)...)
			check(t, os.WriteFile(walPath, walData, 0600))

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
			rep := capture(InspectDir(dir)).must(t)
			if rep.WALCorruptOffset < 0 {
				t.Fatalf("InspectDir did not flag WAL opcode %d as corrupt", tc.op)
			}
		})
	}

	// 3. Reject 36..38 inside opBatch WAL frames.
	for _, tc := range ops {
		t.Run("opBatch_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{DisableSync: true})).must(t)
			capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune"})).must(t)
			capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
			nextLSN := s.LSN() + 1
			check(t, s.Close())

			var batchPayload []byte
			batchPayload = binary.AppendUvarint(batchPayload, 1)
			batchPayload = append(batchPayload, tc.op)
			batchPayload = binary.AppendUvarint(batchPayload, uint64(len(tc.payload)))
			batchPayload = append(batchPayload, tc.payload...)

			walPath := filepath.Join(dir, "wal.log")
			walData := capture(os.ReadFile(walPath)).must(t)
			walData = append(walData, buildRawWALFrame(opBatch, nextLSN, batchPayload)...)
			check(t, os.WriteFile(walPath, walData, 0600))

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		})
	}

	// 4. Reject SeedBuilder v1 calls to v2-only alias/override methods.
	v1Dir := t.TempDir()
	b1, err := NewSeedBuilder(v1Dir)
	check(t, err)
	defer func() { _ = b1.Abort() }()
	w1, err := b1.AddWork(model.Work{Key: "/works/OL1W", Title: "Dune"})
	check(t, err)
	expect(t, b1.AddISBNAlias(9780441172719, w1), ErrInvalid)
	expect(t, b1.AddTitleAlias("dune", "frank herbert", w1, model.TitleAliasCanonical), ErrInvalid)
	expect(t, b1.AddKeyOverride(model.KeyOverride{FromKey: "/works/OL2W", ToKey: "/works/OL1W"}), ErrInvalid)
}

func TestStage4Slice1bCorruptionCases(t *testing.T) {
	// Build a minimal valid PZS1 v2 snapshot with 2 works and 1 edition as a clean base.
	baseDir := t.TempDir()
	b, err := NewSeedBuilderV2(baseDir)
	check(t, err)
	w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Dune"})
	check(t, err)
	_, err = b.AddWork(model.Work{Key: "/works/OL2W", Title: "Foundation"})
	check(t, err)
	_, err = b.AddEdition(model.Edition{WorkID: w1, ISBN13: "9780441172719"})
	check(t, err)
	_, err = b.Close()
	check(t, err)

	baseSnap := capture(os.ReadFile(filepath.Join(baseDir, "snapshot.bin"))).must(t)
	baseHdr, baseRecs, _ := parseSnapshotV2Raw(t, baseSnap)

	runCorruptCase := func(name string, extra []rawRecord, checkStructural bool) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			recs := append(cloneRecs(baseRecs), extra...)
			check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
			check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			if checkStructural {
				expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
				rep := capture(InspectDir(dir)).must(t)
				equal(t, rep.SnapshotValid, false)
			}
		})
	}

	// ISBN alias chunk corruption cases.
	isbnA := makeValidISBN13(100)
	isbnB := makeValidISBN13(200)

	// Duplicate ISBN (delta == 0) inside a chunk.
	var dupInChunk []byte
	dupInChunk = binary.AppendUvarint(dupInChunk, 2)
	dupInChunk = binary.AppendUvarint(dupInChunk, isbnA)
	dupInChunk = binary.AppendUvarint(dupInChunk, 1)
	dupInChunk = binary.AppendUvarint(dupInChunk, 0) // delta == 0
	dupInChunk = binary.AppendUvarint(dupInChunk, 1)
	runCorruptCase("isbn_duplicate_delta_zero", []rawRecord{{op: opISBNAliasChunk, payload: dupInChunk}}, true)

	// Unsorted across chunks (chunk 2 first ISBN <= chunk 1 last ISBN).
	runCorruptCase("isbn_unsorted_across_chunks", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnB, workID: 1}})},
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 1}})},
	}, true)
	runCorruptCase("isbn_duplicate_across_chunks", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 1}})},
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 1}})},
	}, true)

	// Invalid ISBN check digit.
	runCorruptCase("isbn_bad_check_digit", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA ^ 1, workID: 1}})},
	}, true)

	// Dangling workID (0 and workCount+1).
	runCorruptCase("isbn_workid_zero", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 0}})},
	}, true)
	runCorruptCase("isbn_dangling_workid", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 3}})},
	}, true)

	// Empty chunk (count == 0), forged huge count, trailing bytes.
	runCorruptCase("isbn_empty_chunk", []rawRecord{{op: opISBNAliasChunk, payload: []byte{0}}}, true)
	forgedISBNCount := binary.AppendUvarint(nil, 1<<30)
	forgedISBNCount = append(forgedISBNCount, 1, 2, 3, 4)
	runCorruptCase("isbn_forged_count", []rawRecord{{op: opISBNAliasChunk, payload: forgedISBNCount}}, true)
	trailingISBN := append(makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbnA, workID: 1}}), 0x42)
	runCorruptCase("isbn_trailing_bytes", []rawRecord{{op: opISBNAliasChunk, payload: trailingISBN}}, true)

	// Concrete edition on w1 owns 9780441172719; alias claiming it for w2 must fail Open/VerifyBackup.
	runCorruptCase("isbn_alias_conflicts_with_edition", []rawRecord{
		{op: opISBNAliasChunk, payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: 9780441172719, workID: 2}})},
	}, false)

	// Title alias chunk corruption cases.
	runCorruptCase("title_kind_zero", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 0, title: "dune"}})},
	}, true)
	runCorruptCase("title_kind_unknown", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 9, title: "dune"}})},
	}, true)
	runCorruptCase("title_empty_title", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 1, title: ""}})},
	}, true)
	runCorruptCase("title_oversized_title", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 1, title: strings.Repeat("a", MaxTitleAliasTitleBytes+1)}})},
	}, true)
	runCorruptCase("title_invalid_utf8", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 1, title: "\xff\xfe"}})},
	}, true)
	runCorruptCase("title_dangling_workid", []rawRecord{
		{op: opTitleAliasChunk, payload: makeRawTitleAliasChunk([]rawTitleAlias{{workID: 3, kind: 1, title: "dune"}})},
	}, true)
	runCorruptCase("title_empty_chunk", []rawRecord{{op: opTitleAliasChunk, payload: []byte{0}}}, true)
	forgedTitleCount := binary.AppendUvarint(nil, 1<<30)
	forgedTitleCount = append(forgedTitleCount, 1, 1, 1, 'a', 0)
	runCorruptCase("title_forged_count", []rawRecord{{op: opTitleAliasChunk, payload: forgedTitleCount}}, true)
	trailingTitle := append(makeRawTitleAliasChunk([]rawTitleAlias{{workID: 1, kind: 1, title: "dune"}}), 0x99)
	runCorruptCase("title_trailing_bytes", []rawRecord{{op: opTitleAliasChunk, payload: trailingTitle}}, true)

	// KeyOverride corruption cases.
	badOvPayload, err := encode(nil, &model.KeyOverride{FromKey: "/works/OL1W", ToKey: "/works/OL1W"})
	check(t, err)
	runCorruptCase("override_same_from_to", []rawRecord{{op: opKeyOverride, payload: badOvPayload}}, true)

	danglingOvPayload, err := encode(nil, &model.KeyOverride{FromKey: "/works/OL9W", ToKey: "/works/OL404W"})
	check(t, err)
	runCorruptCase("override_dangling_tokey", []rawRecord{{op: opKeyOverride, payload: danglingOvPayload}}, false)

	validOvPayload, err := encode(nil, &model.KeyOverride{FromKey: "/works/OL9W", ToKey: "/works/OL1W"})
	check(t, err)
	runCorruptCase("override_duplicate_fromkey", []rawRecord{
		{op: opKeyOverride, payload: validOvPayload},
		{op: opKeyOverride, payload: validOvPayload},
	}, false)

	// Duplicate TLV tag 1 inside opKeyOverride.
	dupTagOv := append(slices.Clone(validOvPayload), validOvPayload...)
	runCorruptCase("override_duplicate_tlv_tag", []rawRecord{{op: opKeyOverride, payload: dupTagOv}}, true)

	// Oversized payload header (> maxPayload = 16 MiB) rejected immediately.
	t.Run("oversized_payload_header", func(t *testing.T) {
		dir := t.TempDir()
		raw := slices.Clone(baseSnap[:len(baseSnap)-crcSize])
		var rh [recHeader]byte
		rh[0] = opISBNAliasChunk
		byteOrder.PutUint32(rh[1:5], uint32(maxPayload+1))
		raw = append(raw, rh[:]...)
		raw = byteOrder.AppendUint32(raw, crc32.ChecksumIEEE(raw))
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), raw, 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
	})
}

func TestStage4Slice1bEmptyAliasesNotEmittedInV2Snapshot(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune"})).must(t)
	check(t, s.Compact())
	check(t, s.Close())

	snap := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	_, recs, _ := parseSnapshotV2Raw(t, snap)
	for _, r := range recs {
		if r.op == opISBNAliasChunk || r.op == opTitleAliasChunk || r.op == opKeyOverride {
			t.Fatalf("unexpected empty alias/override opcode %d emitted in snapshot.bin", r.op)
		}
	}
}

func TestStage4Slice1bLegacyCrossFormatISBNRecoveryAllowed(t *testing.T) {
	// Simulate a pre-Stage-4.1b store where Work 1 owns concrete ISBN-13
	// 9780547928227 and Work 2 owns concrete equivalent ISBN-10 054792822X
	// (valid under prior versions). Recovery, VerifyBackup, VerifyInvariants,
	// Compact, and SalvageDir MUST all continue succeeding, while a new live
	// PutEdition cross-format conflict is rejected with ErrConflict.
	t.Run("legacy_wal_recovery", func(t *testing.T) {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		w1 := capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "The Hobbit"})).must(t)
		w2 := capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Duplicate Work"})).must(t)
		capture(s.PutEdition(model.Edition{WorkID: w1.ID, ISBN13: "9780547928227"})).must(t)
		nextLSN := s.LSN() + 1
		check(t, s.Close())

		// Append a legacy opEdition WAL frame on w2 carrying equivalent ISBN-10 054792822X.
		edPayload, err := encode(nil, &model.Edition{ID: 2, WorkID: w2.ID, ISBN10: "054792822X"})
		check(t, err)
		walPath := filepath.Join(dir, "wal.log")
		walData := capture(os.ReadFile(walPath)).must(t)
		walData = append(walData, buildRawWALFrame(opEdition, nextLSN, edPayload)...)
		check(t, os.WriteFile(walPath, walData, 0600))

		// Must pass VerifyBackup, Open, VerifyInvariants, Compact, SalvageDir.
		equal(t, capture(VerifyBackup(dir)).must(t), nextLSN)
		reopened := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, reopened.VerifyInvariants())

		// New live PutEdition cross-format conflict MUST still be rejected with ErrConflict.
		capture(reopened.PutEdition(model.Edition{WorkID: w1.ID, ISBN13: "9780441172719"})).must(t)
		expect(t, capture(reopened.PutEdition(model.Edition{WorkID: w2.ID, ISBN10: "0441172717"})).err, ErrConflict)

		check(t, reopened.Compact())
		check(t, reopened.VerifyInvariants())
		check(t, reopened.Close())

		salvageDir := t.TempDir()
		capture(SalvageDir(dir, salvageDir)).must(t)
		check(t, capture(VerifyBackup(salvageDir)).err)
	})

	t.Run("legacy_v1_snapshot_recovery", func(t *testing.T) {
		dir := t.TempDir()
		b, err := NewSeedBuilder(dir) // v1 SeedBuilder preserves legacy tolerance
		check(t, err)
		w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Work A"})
		check(t, err)
		w2, err := b.AddWork(model.Work{Key: "/works/OL2W", Title: "Work B"})
		check(t, err)
		_, err = b.AddEdition(model.Edition{WorkID: w1, ISBN13: "9780547928227"})
		check(t, err)
		_, err = b.AddEdition(model.Edition{WorkID: w2, ISBN10: "054792822X"})
		check(t, err)
		_, err = b.Close()
		check(t, err)

		check(t, capture(VerifyBackup(dir)).err)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s.VerifyInvariants())
		check(t, s.Close())
	})
}

func TestStage4Slice1bChunkSizeLimitsAndManySmallChunks(t *testing.T) {
	baseDir := t.TempDir()
	b, err := NewSeedBuilderV2(baseDir)
	check(t, err)
	_, err = b.AddWork(model.Work{Key: "/works/OL1W", Title: "Dune"})
	check(t, err)
	_, err = b.Close()
	check(t, err)

	baseSnap := capture(os.ReadFile(filepath.Join(baseDir, "snapshot.bin"))).must(t)
	baseHdr, baseRecs, _ := parseSnapshotV2Raw(t, baseSnap)

	// Helper to build an exact-byte-length valid opTitleAliasChunk payload.
	buildExactTitleChunk := func(targetBytes int) []byte {
		const (
			fullTitleLen  = 4000
			fullAuthorLen = 1000
		)
		bigTitle := strings.Repeat("t", fullTitleLen)
		bigAuthor := strings.Repeat("a", fullAuthorLen)
		// Entry size for (workID=1 [1B], kind=1 [1B], tLen=4000 [2B], title [4000B], aLen=1000 [2B], auth [1000B]) = 5006B.
		const fullEntrySize = 1 + 1 + 2 + fullTitleLen + 2 + fullAuthorLen
		// With count ~419..420, uvarint(count) is 2 bytes (128..16383).
		nFull := (targetBytes - 2) / fullEntrySize
		rem := targetBytes - 2 - nFull*fullEntrySize
		// Ensure remainder leaves room for a final entry (>= 5 bytes, <= fullEntrySize).
		if rem < 10 {
			nFull--
			rem += fullEntrySize
		}
		count := uint64(nFull + 1)
		if uvarintLen(count) != 2 {
			t.Fatalf("unexpected count uvarint len %d for count %d", uvarintLen(count), count)
		}
		// Final entry: workID(1B) + kind(1B) + titleLen(uvarint) + title + authLen(uvarint) + auth == rem.
		// Keep auth empty (authLen = 0 -> 1B), leaving rem - 3 bytes for (uvarint(tLen) + tLen).
		remForTitle := rem - 3
		tLen := remForTitle - 2 // for 128 <= tLen <= 4096, uvarint(tLen) == 2 bytes
		if tLen < 128 {
			tLen = remForTitle - 1
		}
		if tLen > MaxTitleAliasTitleBytes {
			// Split remainder across title (4000B, 2B len) + author (2B len if >=128 else 1B).
			tLen = fullTitleLen
			remAuth := rem - (1 + 1 + 2 + tLen)
			aLen := remAuth - 2
			if aLen < 128 {
				aLen = remAuth - 1
			}
			out := make([]byte, 0, targetBytes)
			out = binary.AppendUvarint(out, count)
			for range nFull {
				out = append(out, 1, byte(model.TitleAliasCanonical))
				out = binary.AppendUvarint(out, fullTitleLen)
				out = append(out, bigTitle...)
				out = binary.AppendUvarint(out, fullAuthorLen)
				out = append(out, bigAuthor...)
			}
			out = append(out, 1, byte(model.TitleAliasCanonical))
			out = binary.AppendUvarint(out, uint64(tLen))
			out = append(out, strings.Repeat("z", tLen)...)
			out = binary.AppendUvarint(out, uint64(aLen))
			out = append(out, strings.Repeat("b", aLen)...)
			equal(t, len(out), targetBytes)
			return out
		}
		out := make([]byte, 0, targetBytes)
		out = binary.AppendUvarint(out, count)
		for range nFull {
			out = append(out, 1, byte(model.TitleAliasCanonical))
			out = binary.AppendUvarint(out, fullTitleLen)
			out = append(out, bigTitle...)
			out = binary.AppendUvarint(out, fullAuthorLen)
			out = append(out, bigAuthor...)
		}
		out = append(out, 1, byte(model.TitleAliasCanonical))
		out = binary.AppendUvarint(out, uint64(tLen))
		out = append(out, strings.Repeat("z", tLen)...)
		out = append(out, 0) // empty author
		equal(t, len(out), targetBytes)
		return out
	}

	// Helper to build an exact-byte-length valid opISBNAliasChunk payload.
	buildExactISBNChunk := func(targetBytes int) []byte {
		// Use step=1700 stems so every delta is ~17,000 (3-byte uvarint) + workID 1 (1-byte) = 4 bytes/entry.
		// Header count (~524k -> 3 bytes) + entry 0 (7B isbn13 + 1B workID = 8B) = 11 bytes.
		var entries []byte
		var count uint64
		stem := uint64(1)
		isbn0 := makeValidISBN13(stem)
		entries = binary.AppendUvarint(entries, isbn0)
		entries = binary.AppendUvarint(entries, 1)
		prev := isbn0
		count = 1
		const countLen = 3 // count will be ~524k, always 3-byte uvarint
		for countLen+len(entries) < targetBytes-8 {
			stem += 1700
			next := makeValidISBN13(stem)
			delta := next - prev
			entries = binary.AppendUvarint(entries, delta)
			entries = binary.AppendUvarint(entries, 1)
			prev = next
			count++
		}
		// Finish exact byte count using 2-byte (delta < 128) and/or 3-byte (delta in [128,16383]) entries.
		for countLen+len(entries) < targetBytes {
			rem := targetBytes - (countLen + len(entries))
			switch {
			case rem == 3 || rem%2 == 1:
				// Emit a 3-byte entry (2-byte delta + 1-byte workID).
				stem += 20
				next := makeValidISBN13(stem)
				entries = binary.AppendUvarint(entries, next-prev)
				entries = binary.AppendUvarint(entries, 1)
				prev = next
				count++
			default:
				// Emit a 2-byte entry (1-byte delta + 1-byte workID).
				stem++
				next := makeValidISBN13(stem)
				entries = binary.AppendUvarint(entries, next-prev)
				entries = binary.AppendUvarint(entries, 1)
				prev = next
				count++
			}
		}
		if int(uvarintLen(count)) != countLen {
			t.Fatalf("unexpected ISBN count uvarint len %d for count %d", uvarintLen(count), count)
		}
		out := make([]byte, 0, targetBytes)
		out = binary.AppendUvarint(out, count)
		out = append(out, entries...)
		equal(t, len(out), targetBytes)
		return out
	}

	t.Run("exact_2MiB_title_chunk_accepted", func(t *testing.T) {
		dir := t.TempDir()
		recs := append(cloneRecs(baseRecs), rawRecord{op: opTitleAliasChunk, payload: buildExactTitleChunk(defaultAliasChunkMaxBytes)})
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		check(t, capture(VerifyBackupStructural(dir)).err)
		check(t, capture(VerifyBackup(dir)).err)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s.VerifyInvariants())
		check(t, s.Close())
	})

	t.Run("2MiB_plus_1_title_chunk_rejected", func(t *testing.T) {
		dir := t.TempDir()
		recs := append(cloneRecs(baseRecs), rawRecord{op: opTitleAliasChunk, payload: buildExactTitleChunk(defaultAliasChunkMaxBytes + 1)})
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		equal(t, capture(InspectDir(dir)).must(t).SnapshotValid, false)
	})

	t.Run("exact_2MiB_isbn_chunk_accepted", func(t *testing.T) {
		dir := t.TempDir()
		recs := append(cloneRecs(baseRecs), rawRecord{op: opISBNAliasChunk, payload: buildExactISBNChunk(defaultAliasChunkMaxBytes)})
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		check(t, capture(VerifyBackupStructural(dir)).err)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		s.ViewCatalog(func(cv CatalogView) {
			if cv.ISBNAliasCount() < 500_000 {
				t.Fatalf("expected >500k ISBN aliases in exact 2 MiB chunk, got %d", cv.ISBNAliasCount())
			}
			wid, ok := cv.LookupISBNAlias(makeValidISBN13(1))
			if !ok || wid != 1 {
				t.Fatalf("LookupISBNAlias(first) = (%d, %v)", wid, ok)
			}
		})
		check(t, s.Close())
	})

	t.Run("2MiB_plus_1_isbn_chunk_rejected", func(t *testing.T) {
		dir := t.TempDir()
		recs := append(cloneRecs(baseRecs), rawRecord{op: opISBNAliasChunk, payload: buildExactISBNChunk(defaultAliasChunkMaxBytes + 1)})
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		equal(t, capture(InspectDir(dir)).must(t).SnapshotValid, false)
	})

	t.Run("many_small_chunks_amortized", func(t *testing.T) {
		const numChunks = 2000
		dir := t.TempDir()
		recs := cloneRecs(baseRecs)
		for i := range numChunks {
			isbn := makeValidISBN13(uint64(10000 + i*10))
			recs = append(recs, rawRecord{
				op:      opISBNAliasChunk,
				payload: makeRawISBNAliasChunk([]isbnAliasEntry{{isbn13: isbn, workID: 1}}),
			})
		}
		for i := range numChunks {
			recs = append(recs, rawRecord{
				op: opTitleAliasChunk,
				payload: makeRawTitleAliasChunk([]rawTitleAlias{{
					workID: 1,
					kind:   byte(model.TitleAliasCanonical),
					title:  fmt.Sprintf("small chunk title %d", i),
					author: "author",
				}}),
			})
		}
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), nil, 0600))

		check(t, capture(VerifyBackupStructural(dir)).err)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		check(t, s.VerifyInvariants())
		s.ViewCatalog(func(cv CatalogView) {
			equal(t, cv.ISBNAliasCount(), numChunks)
			equal(t, cv.TitleAliasCount(), numChunks)
			wid, ok := cv.LookupISBNAlias(makeValidISBN13(uint64(10000 + (numChunks-1)*10)))
			if !ok || wid != 1 {
				t.Fatalf("LookupISBNAlias(last) = (%d, %v)", wid, ok)
			}
		})
		check(t, s.Close())
	})
}

func TestStage4Slice1bWriteSnapshotV1RejectsAliases(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilderV2(dir)
	check(t, err)
	w1, err := b.AddWork(model.Work{Key: "/works/OL1W", Title: "Dune"})
	check(t, err)
	check(t, b.AddISBNAlias(9780441172719, w1))
	_, err = b.Close()
	check(t, err)

	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()
	expect(t, s.compactV1(), ErrInvalid)
}

func TestStage4Slice1bFlushGroupDeterministicISBNConflict(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	w1 := capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Work 1"})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Work 2"})).must(t)

	// (a) Conflicting canonical ISBN-13 vs ISBN-10 across two works drains 1;
	//     retrying the second request sees the published edition and fails with ErrConflict.
	ed1 := model.Edition{WorkID: w1.ID, ISBN13: "9780547928227"}
	ed2 := model.Edition{WorkID: w2.ID, ISBN10: "054792822X"}
	req1 := &commitReq{op: opEdition, record: &ed1}
	req2 := &commitReq{op: opEdition, record: &ed2}
	done := s.flushGroup([]*commitReq{req1, req2})
	equal(t, done, 1)
	check(t, req1.err)
	if ed1.ID == 0 {
		t.Fatal("expected ed1 to receive an allocated ID")
	}

	done2 := s.flushGroup([]*commitReq{req2})
	equal(t, done2, 1)
	expect(t, req2.err, ErrConflict)

	// (b) Disjoint canonical ISBN claims drain both requests (2) in a single batch.
	ed3 := model.Edition{WorkID: w1.ID, ISBN13: "9780441172719"}
	ed4 := model.Edition{WorkID: w2.ID, ISBN10: "080442957X"}
	req3 := &commitReq{op: opEdition, record: &ed3}
	req4 := &commitReq{op: opEdition, record: &ed4}
	doneDisjoint := s.flushGroup([]*commitReq{req3, req4})
	equal(t, doneDisjoint, 2)
	check(t, req3.err)
	check(t, req4.err)

	// (c) Updating ed1 to a new ISBN-13 serializes against a concurrent claim on
	//     ed1's OLD canonical ISBN-13 (drains 1), and then releases the old ISBN
	//     so the subsequent retry succeeds cleanly.
	ed1Updated := ed1
	ed1Updated.ISBN13 = fmt.Sprintf("%013d", makeValidISBN13(777777))
	edClaimOld := model.Edition{WorkID: w2.ID, ISBN10: "054792822X"}
	reqUpd := &commitReq{op: opEdition, record: &ed1Updated}
	reqClaim := &commitReq{op: opEdition, record: &edClaimOld}
	doneUpd := s.flushGroup([]*commitReq{reqUpd, reqClaim})
	equal(t, doneUpd, 1)
	check(t, reqUpd.err)

	doneClaim := s.flushGroup([]*commitReq{reqClaim})
	equal(t, doneClaim, 1)
	check(t, reqClaim.err)
	check(t, s.VerifyInvariants())
}
