package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hashbooks/internal/model"
)

func TestPutWorkPreservesTaxonomyAndPutClassificationUpdatesAtomically(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	// 1. Inserting a new work accepts initial taxonomy with classified == false.
	initProfile := model.DemandAccessible | model.PaceUnhurried | model.ContinuityDipIn | model.EmotionalWeightGentle
	initTone := model.ToneAtmospheric | model.ToneHopeful
	initGenre := model.GenreFiction | model.GenreFantasy | model.GenreShortStories
	w := capture(s.PutWork(model.Work{
		Key:            "/works/OL100W",
		Title:          "Initial Work",
		Authors:        []string{"Author One"},
		Year:           -2100,
		ReadingProfile: initProfile,
		ToneMask:       initTone,
		GenreThemes:    initGenre,
		MedianPages:    240,
	})).must(t)

	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w.ID)
		equal(t, ok, true)
		equal(t, num.ReadingProfile, initProfile)
		equal(t, num.ToneMask, initTone)
		equal(t, num.GenreThemes, initGenre)
		equal(t, num.Classified, false)
	})

	// 2. Updating an existing unclassified work via PutWork preserves existing taxonomy.
	updated := capture(s.PutWork(model.Work{
		ID:             w.ID,
		Key:            "/works/OL100W",
		Title:          "Renamed Work",
		Authors:        []string{"Author One"},
		Year:           -2100,
		ReadingProfile: model.DemandDemanding | model.PacePropulsive,
		ToneMask:       model.ToneTense,
		GenreThemes:    model.GenreHorror,
		MedianPages:    250,
	})).must(t)
	equal(t, updated.Title, "Renamed Work")
	equal(t, updated.ReadingProfile, initProfile)
	equal(t, updated.ToneMask, initTone)
	equal(t, updated.GenreThemes, initGenre)
	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w.ID)
		equal(t, ok, true)
		equal(t, num.Classified, false)
		equal(t, num.ReadingProfile, initProfile)
	})

	// 3. PutClassification updates opClassification and workSlot atomically and sets classified == true.
	cls := model.Classification{
		ReadingProfile: model.DemandDemanding | model.ContinuityCumulative,
		ToneMask:       model.ToneReflective,
		GenreThemes:    model.GenreNonfiction | model.GenreHistory,
		Source:         model.ClassificationCurated,
		ClassifiedAt:   1700000000,
	}
	check(t, s.PutClassification(w.ID, cls))
	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w.ID)
		equal(t, ok, true)
		equal(t, num.Classified, true)
		equal(t, num.ReadingProfile, cls.ReadingProfile)
		equal(t, num.ToneMask, cls.ToneMask)
		equal(t, num.GenreThemes, cls.GenreThemes)
	})

	// Subsequent PutWork still preserves the classified taxonomy.
	updated2 := capture(s.PutWork(model.Work{
		ID:             w.ID,
		Key:            "/works/OL100W",
		Title:          "Renamed Again",
		ReadingProfile: 0,
		ToneMask:       0,
		GenreThemes:    0,
	})).must(t)
	equal(t, updated2.ReadingProfile, cls.ReadingProfile)
	equal(t, updated2.ToneMask, cls.ToneMask)
	equal(t, updated2.GenreThemes, cls.GenreThemes)

	// 4. Clearing taxonomy to all-zero goes strictly through PutClassification.
	check(t, s.PutClassification(w.ID, model.Classification{}))
	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w.ID)
		equal(t, ok, true)
		equal(t, num.Classified, true)
		equal(t, num.ReadingProfile, model.ReadingProfile(0))
		equal(t, num.ToneMask, model.ToneMask(0))
		equal(t, num.GenreThemes, model.GenreThemeMask(0))
	})

	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	check(t, s2.VerifyInvariants())
	s2.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w.ID)
		equal(t, ok, true)
		equal(t, num.Classified, true)
		equal(t, num.ReadingProfile, model.ReadingProfile(0))
		equal(t, num.ToneMask, model.ToneMask(0))
		equal(t, num.GenreThemes, model.GenreThemeMask(0))
	})
}

func TestMergedOLKeysLifecycleAndUniqueness(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	// Create work with canonical key + OL aliases.
	w1 := capture(s.PutWork(model.Work{
		Key:          "/works/OL1W",
		Title:        "The Odyssey",
		Authors:      []string{"Homer"},
		Year:         -720,
		MergedOLKeys: []string{"/works/OL10W", "/works/OL11W", "/works/OL13W"},
	})).must(t)
	equal(t, w1.MergedOLKeys, []string{"/works/OL10W", "/works/OL11W", "/works/OL13W"})

	// Verify LookupWorkByKeyOrAlias and FindWorkByKeyOrAlias (including bare OL lookup).
	for _, k := range []string{"/works/OL1W", "OL1W", "/works/OL10W", "OL10W", "/works/OL11W", "/works/OL13W"} {
		got, ok := s.FindWorkByKeyOrAlias(k)
		equal(t, ok, true)
		equal(t, got.ID, w1.ID)
		s.ViewCatalog(func(cv CatalogView) {
			id, ok := cv.LookupWorkByKeyOrAlias(k)
			equal(t, ok, true)
			equal(t, id, w1.ID)
		})
	}
	s.ViewCatalog(func(cv CatalogView) {
		_, ok := cv.LookupWorkByKeyOrAlias("")
		equal(t, ok, false)
		_, ok = cv.LookupWorkByKeyOrAlias("/works/OL9999W")
		equal(t, ok, false)
	})

	// Unified uniqueness namespace rejections pre-WAL:
	// 1. Canonical (both normalized and bare OL) collides with existing alias.
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL10W", Title: "Dup Canonical"})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{Key: "OL10W", Title: "Dup Bare Canonical"})).err, ErrConflict)
	// 2. Alias collides with existing canonical (and bare canonical collides with canonical).
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Dup Alias Canon", MergedOLKeys: []string{"/works/OL1W"}})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{Key: "OL1W", Title: "Dup Bare Canon"})).err, ErrConflict)
	// 3. Alias collides with existing alias.
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Dup Alias", MergedOLKeys: []string{"/works/OL11W"}})).err, ErrConflict)
	// 4. Self-duplicate alias, alias == canonical (including bare OL canonical), non-OL / invalid alias.
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Self Dup", MergedOLKeys: []string{"/works/OL20W", "/works/OL20W"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Alias Eq Canon", MergedOLKeys: []string{"/works/OL2W"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "OL2W", Title: "Bare Canon Eq Alias", MergedOLKeys: []string{"/works/OL2W"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Bare Alias", MergedOLKeys: []string{"OL20W"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Loc Alias Rejected", MergedOLKeys: []string{"loc:lccn0001"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "SE Alias Rejected", MergedOLKeys: []string{"se:homer/the-odyssey"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Bad Alias", MergedOLKeys: []string{"not-a-valid-key"}})).err, ErrInvalid)

	// Bare OL canonical key normalizes to /works/OL...W so /works/OL...W alias collides cleanly,
	// while unrelated legacy non-OL canonical keys remain preserved untouched.
	wBare := capture(s.PutWork(model.Work{Key: "OL123W", Title: "Bare Canonical"})).must(t)
	equal(t, wBare.Key, "/works/OL123W")
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL124W", Title: "Collides With Bare Canon", MergedOLKeys: []string{"/works/OL123W"}})).err, ErrConflict)
	wLegacy := capture(s.PutWork(model.Work{Key: "legacy-work-1", Title: "Legacy Canonical"})).must(t)
	equal(t, wLegacy.Key, "legacy-work-1")

	// Omitted (MergedOLKeys == nil) preserves existing aliases!
	w1Omit := capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "/works/OL1W",
		Title:        "The Odyssey (Revised)",
		Authors:      []string{"Homer"},
		Year:         -720,
		MergedOLKeys: nil,
	})).must(t)
	equal(t, w1Omit.MergedOLKeys, []string{"/works/OL10W", "/works/OL11W", "/works/OL13W"})

	// Re-keying onto an own preserved alias (normalized or bare) while omitting MergedOLKeys must fail ErrConflict.
	expect(t, capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "/works/OL10W",
		Title:        "Collision With Preserved Alias",
		MergedOLKeys: nil,
	})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "OL10W",
		Title:        "Bare Collision With Preserved Alias",
		MergedOLKeys: nil,
	})).err, ErrConflict)

	// Re-keying by swapping canonical key and alias explicitly succeeds!
	w1Swap := capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "/works/OL10W",
		Title:        "The Odyssey (Swapped)",
		Authors:      []string{"Homer"},
		Year:         -720,
		MergedOLKeys: []string{"/works/OL1W", "/works/OL12W"},
	})).must(t)
	equal(t, w1Swap.Key, "/works/OL10W")
	equal(t, w1Swap.MergedOLKeys, []string{"/works/OL1W", "/works/OL12W"})
	check(t, s.VerifyInvariants())

	// Old removed alias "/works/OL11W" is now free for another work to claim!
	w2 := capture(s.PutWork(model.Work{
		Key:          "/works/OL11W",
		Title:        "The Iliad",
		Authors:      []string{"Homer"},
		Year:         -750,
		MergedOLKeys: []string{"/works/OL14W"},
	})).must(t)
	equal(t, w2.Key, "/works/OL11W")

	// Explicit clear (non-nil empty slice) clears all aliases.
	w1Cleared := capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "/works/OL10W",
		Title:        "The Odyssey (Cleared)",
		Authors:      []string{"Homer"},
		Year:         -720,
		MergedOLKeys: []string{},
	})).must(t)
	equal(t, len(w1Cleared.MergedOLKeys), 0)
	gotW1, ok := s.GetWork(w1.ID)
	equal(t, ok, true)
	equal(t, len(gotW1.MergedOLKeys), 0)
	_, ok = s.FindWorkByKeyOrAlias("/works/OL1W")
	equal(t, ok, false)
	_, ok = s.FindWorkByKeyOrAlias("/works/OL12W")
	equal(t, ok, false)

	// WAL replay must faithfully reproduce omit, swap, and clear semantics.
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, s.VerifyInvariants())
	gotW1, ok = s.GetWork(w1.ID)
	equal(t, ok, true)
	equal(t, gotW1.Key, "/works/OL10W")
	equal(t, len(gotW1.MergedOLKeys), 0)
	gotW2, ok := s.GetWork(w2.ID)
	equal(t, ok, true)
	equal(t, gotW2.MergedOLKeys, []string{"/works/OL14W"})

	// Re-add aliases, compact (triggers repack), and reopen + verify backup.
	w1 = capture(s.PutWork(model.Work{
		ID:           w1.ID,
		Key:          "/works/OL10W",
		Title:        "The Odyssey (Final)",
		Authors:      []string{"Homer"},
		Year:         -720,
		MergedOLKeys: []string{"/works/OL1W", "/works/OL12W"},
	})).must(t)
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	equal(t, capture(VerifyBackup(dir)).must(t), capture(VerifyBackupStructural(dir)).must(t))
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()
	check(t, s.VerifyInvariants())
	gotW1, _ = s.GetWork(w1.ID)
	equal(t, gotW1.MergedOLKeys, []string{"/works/OL1W", "/works/OL12W"})
	gotW2, _ = s.GetWork(w2.ID)
	equal(t, gotW2.MergedOLKeys, []string{"/works/OL14W"})
}

func TestMergedOLKeysConcurrentGroupCommitConflicts(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	// 1. Direct flushGroup batch check: canonical key vs alias key in same group batch must split cleanly.
	a := model.Work{Key: "/works/OL500W", Title: "Work A"}
	b := model.Work{Key: "/works/OL501W", Title: "Work B", MergedOLKeys: []string{"/works/OL500W"}}
	batch := []*commitReq{{op: opWork, record: &a}, {op: opWork, record: &b}}
	equal(t, s.flushGroup(batch), 1)
	check(t, batch[0].err)
	equal(t, s.flushGroup(batch[1:]), 1)
	expect(t, batch[1].err, ErrConflict)

	// 1b. Direct flushGroup batch check with BARE OL canonical key vs /works/ alias key:
	// recordGroupAccesses must normalize before conflict-key collection so the batch splits pre-WAL!
	bareA := model.Work{Key: "OL600W", Title: "Bare Work A"}
	aliasB := model.Work{Key: "/works/OL601W", Title: "Alias Work B", MergedOLKeys: []string{"/works/OL600W"}}
	lsnBefore := s.LSN()
	bareBatch := []*commitReq{{op: opWork, record: &bareA}, {op: opWork, record: &aliasB}}
	equal(t, s.flushGroup(bareBatch), 1)
	check(t, bareBatch[0].err)
	equal(t, bareA.Key, "/works/OL600W")
	equal(t, s.LSN(), lsnBefore+1)
	equal(t, s.flushGroup(bareBatch[1:]), 1)
	expect(t, bareBatch[1].err, ErrConflict)
	equal(t, s.LSN(), lsnBefore+1) // rejected pre-WAL!

	// 2. Concurrent goroutines racing to claim the same key across bare OL canonical & /works/ alias.
	const workers = 16
	var winners atomic.Int32
	var conflicts atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var err error
			if i%2 == 0 {
				key := "/works/OL777W"
				if i%4 == 0 {
					key = "OL777W" // bare OL canonical key!
				}
				_, err = s.PutWork(model.Work{
					Key:   key,
					Title: fmt.Sprintf("Canonical %d", i),
				})
			} else {
				_, err = s.PutWork(model.Work{
					Key:          fmt.Sprintf("/works/OL8%02dW", i),
					Title:        fmt.Sprintf("Aliaser %d", i),
					MergedOLKeys: []string{"/works/OL777W"},
				})
			}
			if err == nil {
				winners.Add(1)
			} else if errors.Is(err, ErrConflict) {
				conflicts.Add(1)
			} else {
				t.Errorf("worker %d unexpected err: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	equal(t, winners.Load(), int32(1))
	equal(t, conflicts.Load(), int32(workers-1))
	check(t, s.VerifyInvariants())
}

func TestMaterializedWorkPayloadLimitPreWAL(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	// Build a work whose preserved MergedOLKeys occupy ~8 MiB so an update omitting
	// MergedOLKeys (MergedOLKeys == nil) with a ~9 MiB title fits in a WAL frame alone
	// but would exceed maxPayload (16 MiB) once materialized with its preserved aliases.
	const aliasCount = 500000 // ~8.5 MiB encoded ("/works/OL100000W" = 16B + 1B len = 17B each)
	aliases := make([]string, aliasCount)
	for i := range aliasCount {
		aliases[i] = fmt.Sprintf("/works/OL%06dW", 100000+i)
	}
	w := capture(s.PutWork(model.Work{
		Key:          "/works/OL1W",
		Title:        "Base Title",
		Authors:      []string{"Author A"},
		Year:         1965,
		MergedOLKeys: aliases,
	})).must(t)

	// Verify exact byte-for-byte parity between encodedMaterializedWorkSize,
	// materializedWorkEncodedSize, and encode(nil, &got).
	got, ok := s.GetWork(w.ID)
	equal(t, ok, true)
	rawEncoded, err := encode(nil, &got)
	check(t, err)
	equal(t, s.materializedWorkEncodedSize(w.ID, got.ReadingProfile, got.ToneMask, got.GenreThemes), uint64(len(rawEncoded)))

	// Calculate the exact remaining headroom up to maxPayload.
	// Note: title length varint is 3 bytes once len(title) >= 16384 (16384..2097151 -> 3 bytes,
	// >= 2097152 -> 4 bytes). Start with a large title so length varint is stable (4 bytes).
	baseTitleLen := 4 << 20
	w = capture(s.PutWork(model.Work{
		ID:           w.ID,
		Key:          w.Key,
		Title:        strings.Repeat("A", baseTitleLen),
		Authors:      w.Authors,
		Year:         w.Year,
		MergedOLKeys: nil, // preserves aliases!
	})).must(t)
	got, _ = s.GetWork(w.ID)
	rawEncoded, err = encode(nil, &got)
	check(t, err)
	equal(t, s.materializedWorkEncodedSize(w.ID, got.ReadingProfile, got.ToneMask, got.GenreThemes), uint64(len(rawEncoded)))

	// 1. PutWork update omitting MergedOLKeys that pushes materialized size to maxPayload+1
	// MUST fail with ErrInvalid BEFORE WAL admission (LSN unchanged!).
	headroom := maxPayload - len(rawEncoded)
	if headroom <= 16 {
		t.Fatalf("unexpectedly small headroom: %d", headroom)
	}
	lsnBefore := s.LSN()
	expect(t, capture(s.PutWork(model.Work{
		ID:           w.ID,
		Key:          w.Key,
		Title:        strings.Repeat("B", baseTitleLen+headroom+1),
		Authors:      w.Authors,
		Year:         w.Year,
		MergedOLKeys: nil,
	})).err, ErrInvalid)
	equal(t, s.LSN(), lsnBefore)

	// 2. PutWork update omitting MergedOLKeys that hits EXACTLY maxPayload-2 bytes succeeds!
	w = capture(s.PutWork(model.Work{
		ID:           w.ID,
		Key:          w.Key,
		Title:        strings.Repeat("C", baseTitleLen+headroom-2),
		Authors:      w.Authors,
		Year:         w.Year,
		MergedOLKeys: nil,
	})).must(t)
	got, _ = s.GetWork(w.ID)
	rawEncoded, err = encode(nil, &got)
	check(t, err)
	equal(t, len(rawEncoded), maxPayload-2)

	// 3. PutClassification setting non-zero taxonomy fields adds >= 3 bytes to materialized
	// Work (currently at maxPayload-2 with zero taxonomy!) -> MUST be rejected PRE-WAL!
	lsnBeforeCls := s.LSN()
	expect(t, s.PutClassification(w.ID, model.Classification{
		ReadingProfile: model.DemandDemanding,
		ToneMask:       model.ToneTense,
		GenreThemes:    model.GenreFiction,
		Source:         model.ClassificationCurated,
	}), ErrInvalid)
	equal(t, s.LSN(), lsnBeforeCls)

	// Compaction MUST still succeed cleanly because neither oversized mutation entered WAL!
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
}

func TestReadThroughTranslatorLifecycleBatchesAndCorruption(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true, MaxResidentUsers: 1})).must(t)

	w1 := capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "War and Peace", Authors: []string{"Leo Tolstoy"}, Year: 1869})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Crime and Punishment", Authors: []string{"Fyodor Dostoevsky"}, Year: 1866})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "reader1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "reader2"})).must(t)

	// 1. CommitUserBookReading with ALL 5 sub-ops (Book + Read + Text + DNFReason + ReadTranslator).
	tr1 := "Anthony Briggs"
	dnf1 := "Long battle chapters"
	bk1, rd1, err := s.CommitUserBookReading(u1.ID, UserBookReadingCommit{
		Book: model.UserBook{
			WorkID:              w1.ID,
			Status:              model.StatusDNF,
			ProfileOverrideMask: model.ProfileOverrideDemand,
			ProfileOverride:     model.DemandDemanding,
			ToneOverridden:      true,
			ToneOverride:        model.ToneReflective,
		},
		Read: &model.ReadThrough{
			WorkID:      w1.ID,
			Outcome:     model.OutcomeDNF,
			DNFKind:     model.DNFSoft,
			StartedDate: 20250101,
		},
		Text: &model.UserBookText{
			ReviewText: "Sweeping epic",
			Translator: "Maude",
		},
		DNFReason:      &dnf1,
		ReadTranslator: &tr1,
	})
	check(t, err)
	if bk1.ID == 0 || rd1.ID == 0 {
		t.Fatalf("expected allocated IDs, got book=%d read=%d", bk1.ID, rd1.ID)
	}

	// Verify ReadTranslator zero-alloc when absent + present check.
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		gotTr, ok := v.ReadTranslator(rd1.ID)
		equal(t, ok, true)
		equal(t, gotTr, "Anthony Briggs")
		gotTxt, ok := v.BookText(bk1.ID)
		equal(t, ok, true)
		equal(t, gotTxt.Translator, "Maude")
		gotDNF, ok := v.DNFReason(rd1.ID)
		equal(t, ok, true)
		equal(t, gotDNF, dnf1)
		return nil
	}))
	// Zero-alloc absent lookup on u2 (nil readTranslators map).
	check(t, s.ViewLibrary(u2.ID, func(v LibraryView) error {
		allocs := testing.AllocsPerRun(100, func() {
			tr, ok := v.ReadTranslator(999)
			if ok || tr != "" {
				t.Fatalf("unexpected translator: %q %v", tr, ok)
			}
		})
		if allocs != 0 {
			t.Fatalf("absent ReadTranslator allocs = %v, want 0", allocs)
		}
		return nil
	}))

	// 2. CommitUserBookBundle intra-batch parent linking + OpCount + rollback on failure.
	bundle := UserBookBundle{
		Books: []model.UserBook{{WorkID: w2.ID, Status: model.StatusFinished}},
		Reads: []model.ReadThrough{{WorkID: w2.ID, Outcome: model.OutcomeFinished}},
		ReadTranslators: []ReadTranslatorUpdate{
			{ReadThroughID: 0, Text: "Oliver Ready"},
		},
	}
	equal(t, bundle.OpCount(), 3)
	res, err := s.CommitUserBookBundle(u1.ID, bundle)
	check(t, err)
	equal(t, len(res.Reads), 1)
	rd2 := res.Reads[0]
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		tr, ok := v.ReadTranslator(rd2.ID)
		equal(t, ok, true)
		equal(t, tr, "Oliver Ready")
		return nil
	}))

	// Bundle rollback: invalid oversized translator rejects entire bundle without mutating state.
	badBundle := UserBookBundle{
		Reads: []model.ReadThrough{{UserBookID: bk1.ID, WorkID: w1.ID, Outcome: model.OutcomeInProgress}},
		ReadTranslators: []ReadTranslatorUpdate{
			{ReadThroughID: 0, Text: strings.Repeat("x", model.MaxTranslatorBytes+1)},
		},
	}
	expect(t, capture(s.CommitUserBookBundle(u1.ID, badBundle)).err, ErrInvalid)
	// Orphan read ID fails with ErrNotFound / ErrForbidden.
	expect(t, s.PutReadThroughTranslator(u1.ID, 9999, "Ghost"), ErrNotFound)
	expect(t, s.PutReadThroughTranslator(u2.ID, rd1.ID, "Wrong Owner"), ErrForbidden)

	// Also test ImportJob.SkippedLegacyCols persistence alongside PZU1 section 11.
	job := capture(s.PutImportJob(u1.ID, model.ImportJob{
		Source:            model.ImportStoryGraphCSV,
		Status:            model.ImportCompleted,
		TotalRows:         1,
		MatchedRows:       1,
		SkippedLegacyCols: model.SkipColMoods | model.SkipColPace | model.SkipColFlawed,
	})).must(t)
	equal(t, job.SkippedLegacyCols, model.SkipColMoods|model.SkipColPace|model.SkipColFlawed)

	// 3. Compact, evict u1 (by hydrating u2), cold hydrate u1, verify backup & salvage!
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	lsnFull := capture(VerifyBackup(dir)).must(t)
	lsnStruct := capture(VerifyBackupStructural(dir)).must(t)
	equal(t, lsnFull, lsnStruct)

	salvageDst := filepath.Join(t.TempDir(), "salvaged")
	srep := capture(SalvageDir(dir, salvageDst)).must(t)
	equal(t, srep.RecoveredLSN, lsnFull)

	s = capture(Open(dir, Options{DisableSync: true, MaxResidentUsers: 1})).must(t)
	equal(t, s.libs[u1.ID].state, stateCold)
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		tr, ok := v.ReadTranslator(rd1.ID)
		equal(t, ok, true)
		equal(t, tr, "Anthony Briggs")
		tr2, ok := v.ReadTranslator(rd2.ID)
		equal(t, ok, true)
		equal(t, tr2, "Oliver Ready")
		txt, ok := v.BookText(bk1.ID)
		equal(t, ok, true)
		equal(t, txt.Translator, "Maude")
		var jobs []model.ImportJob
		v.ImportJobs(func(j model.ImportJob) bool { jobs = append(jobs, j); return true })
		equal(t, len(jobs), 1)
		equal(t, jobs[0].SkippedLegacyCols, model.SkipColMoods|model.SkipColPace|model.SkipColFlawed)
		return nil
	}))
	// Force eviction of u1 via u2 access + evictSweep.
	check(t, s.ViewLibrary(u2.ID, func(LibraryView) error { return nil }))
	s.evictSweep()
	s.libs[u1.ID].stateMu.Lock()
	u1State := s.libs[u1.ID].state
	s.libs[u1.ID].stateMu.Unlock()
	equal(t, u1State, stateCold)

	// 4. WAL empty and whitespace-only deletes remove entries and reset sparse map to nil.
	check(t, s.PutReadThroughTranslator(u1.ID, rd1.ID, "   \t\n "))
	check(t, s.PutReadThroughTranslator(u1.ID, rd2.ID, ""))
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		_, ok := v.ReadTranslator(rd1.ID)
		equal(t, ok, false)
		_, ok = v.ReadTranslator(rd2.ID)
		equal(t, ok, false)
		if v.lib.readTranslators != nil {
			t.Fatalf("expected nil readTranslators map after deleting all entries, got len=%d", len(v.lib.readTranslators))
		}
		return nil
	}))
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// Verify salvaged copy preserved the pre-delete translators.
	ss := capture(Open(salvageDst, Options{DisableSync: true})).must(t)
	check(t, ss.ViewLibrary(u1.ID, func(v LibraryView) error {
		tr, ok := v.ReadTranslator(rd1.ID)
		equal(t, ok, true)
		equal(t, tr, "Anthony Briggs")
		return nil
	}))
	check(t, ss.Close())

	// 5. Persisted PZU1 section 11 strictly rejects empty/whitespace-only and orphan ReadThroughIDs.
	t.Run("PZU1_rejects_empty_whitespace_and_orphan", func(t *testing.T) {
		pzuDir := t.TempDir()
		ps := capture(Open(pzuDir, Options{DisableSync: true})).must(t)
		pw := capture(ps.PutWork(model.Work{Title: "Book"})).must(t)
		pu := capture(ps.CreateUser(model.User{Key: "pu", Handle: "pu"})).must(t)
		pb := capture(ps.PutUserBook(pu.ID, model.UserBook{WorkID: pw.ID})).must(t)
		pr := capture(ps.PutReadThrough(pu.ID, model.ReadThrough{UserBookID: pb.ID, WorkID: pw.ID})).must(t)
		check(t, ps.PutReadThroughTranslator(pu.ID, pr.ID, "Valid Translator"))
		check(t, ps.Compact())
		gen := ps.currentGens[pu.ID]
		check(t, ps.Close())

		pzuPath := userGenPath(pzuDir, pu.ID, gen.gen)
		origBytes := capture(os.ReadFile(pzuPath)).must(t)
		hdr, recs, _ := parseUserFileV1Raw(t, origBytes)

		for _, tc := range []struct {
			name       string
			mutate     func([]rawTLV) []rawTLV
			structural bool
		}{
			{
				name: "empty_translator",
				mutate: func(tlvs []rawTLV) []rawTLV {
					return setTLV(tlvs, 3, []byte{})
				},
				structural: true,
			},
			{
				name: "whitespace_only_translator",
				mutate: func(tlvs []rawTLV) []rawTLV {
					return setTLV(tlvs, 3, []byte("   \t "))
				},
				structural: true,
			},
			{
				name: "oversized_translator",
				mutate: func(tlvs []rawTLV) []rawTLV {
					return setTLV(tlvs, 3, bytes.Repeat([]byte("a"), model.MaxTranslatorBytes+1))
				},
				structural: true,
			},
			{
				name: "orphan_read_id",
				mutate: func(tlvs []rawTLV) []rawTLV {
					return setTLV(tlvs, 2, encodeUvarintBytes(999))
				},
				structural: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mutRecs := cloneRecs(recs)
				idx := findFirstRec(mutRecs, opReadThroughTranslator)
				tlvs := parseTLVs(t, mutRecs[idx].payload)
				mutRecs[idx].payload = buildTLVs(tc.mutate(tlvs))
				raw := buildUserFileV1Raw(hdr, mutRecs)
				tmpFile := filepath.Join(t.TempDir(), "1.0000000000000001.bin")
				check(t, os.WriteFile(tmpFile, raw, 0600))
				desc := gen
				desc.byteLen = uint64(len(raw))
				desc.crc32 = byteOrder.Uint32(raw[len(raw)-crcSize:])

				if tc.structural {
					if err := verifyUserGenFileStructural(tmpFile, desc); !errors.Is(err, ErrCorrupt) {
						t.Fatalf("verifyUserGenFileStructural(%s) = %v, want ErrCorrupt", tc.name, err)
					}
				}
				if _, err := readUserGenFileDesc(tmpFile, desc, 10, 10, 10, 10, nil); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("readUserGenFileDesc(%s) = %v, want ErrCorrupt", tc.name, err)
				}
			})
		}
	})
	// 6. Real WAL flush failure rollback after parent linking, uncompacted opcode 35
	// write+delete reopen, and salvage of valid batch followed by malformed/torn opcode 35 batch.
	t.Run("WALFlushFailureRollbackAfterParentLinking", func(t *testing.T) {
		for _, faultPoint := range []string{"wal.write", "wal.sync"} {
			t.Run(faultPoint, func(t *testing.T) {
				rbDir := t.TempDir()
				rs := capture(Open(rbDir, Options{})).must(t)

				rw1 := capture(rs.PutWork(model.Work{Key: "/works/OL2001W", Title: "Rollback Work 1"})).must(t)
				rw2 := capture(rs.PutWork(model.Work{Key: "/works/OL2002W", Title: "Rollback Work 2"})).must(t)
				ru := capture(rs.CreateUser(model.User{Key: "rbu", Handle: "rbu"})).must(t)

				// Seed one existing book+read+translator so we verify existing state stays untouched.
				seedRes, err := rs.CommitUserBookBundle(ru.ID, UserBookBundle{
					Books:           []model.UserBook{{WorkID: rw1.ID, Status: model.StatusFinished}},
					Reads:           []model.ReadThrough{{WorkID: rw1.ID, Outcome: model.OutcomeFinished}},
					ReadTranslators: []ReadTranslatorUpdate{{ReadThroughID: 0, Text: "Existing Translator"}},
				})
				check(t, err)
				equal(t, len(seedRes.Books), 1)
				equal(t, len(seedRes.Reads), 1)

				beforeLSN := rs.LSN()
				beforeMaxBook := rs.maxBookID
				beforeMaxRead := rs.maxReadID
				injected := errors.New("injected " + faultPoint)
				rs.fault = func(point string) error {
					if point == faultPoint {
						return injected
					}
					return nil
				}
				bundle := UserBookBundle{
					Books:           []model.UserBook{{WorkID: rw2.ID, Status: model.StatusFinished}},
					Reads:           []model.ReadThrough{{WorkID: rw2.ID, Outcome: model.OutcomeFinished}},
					ReadTranslators: []ReadTranslatorUpdate{{ReadThroughID: 0, Text: "Should Roll Back"}},
				}
				failRes, failErr := rs.CommitUserBookBundle(ru.ID, bundle)
				rs.fault = nil

				expect(t, failErr, injected)
				equal(t, len(failRes.Books), 0)
				equal(t, len(failRes.Reads), 0)
				equal(t, rs.LSN(), beforeLSN)
				equal(t, rs.maxBookID, beforeMaxBook)
				equal(t, rs.maxReadID, beforeMaxRead)
				check(t, rs.ViewLibrary(ru.ID, func(v LibraryView) error {
					if _, ok := v.GetBook(rw2.ID); ok {
						t.Fatalf("%s rollback leaked book for rw2", faultPoint)
					}
					tr, ok := v.ReadTranslator(seedRes.Reads[0].ID)
					equal(t, ok, true)
					equal(t, tr, "Existing Translator")
					return nil
				}))
				check(t, rs.VerifyInvariants())
				check(t, rs.Close())

				// Reopen cleanly after the WAL fault and verify the exact same bundle now succeeds
				// and allocates the exact next Book/Read IDs.
				rs = capture(Open(rbDir, Options{})).must(t)
				defer func() { check(t, rs.Close()) }()
				equal(t, rs.LSN(), beforeLSN)
				equal(t, rs.maxBookID, beforeMaxBook)
				equal(t, rs.maxReadID, beforeMaxRead)

				okRes, err := rs.CommitUserBookBundle(ru.ID, UserBookBundle{
					Books:           []model.UserBook{{WorkID: rw2.ID, Status: model.StatusFinished}},
					Reads:           []model.ReadThrough{{WorkID: rw2.ID, Outcome: model.OutcomeFinished}},
					ReadTranslators: []ReadTranslatorUpdate{{ReadThroughID: 0, Text: "Clean Retry Translator"}},
				})
				check(t, err)
				equal(t, okRes.Books[0].ID, seedRes.Books[0].ID+1)
				equal(t, okRes.Reads[0].ID, seedRes.Reads[0].ID+1)
				check(t, rs.ViewLibrary(ru.ID, func(v LibraryView) error {
					tr, ok := v.ReadTranslator(okRes.Reads[0].ID)
					equal(t, ok, true)
					equal(t, tr, "Clean Retry Translator")
					return nil
				}))
				check(t, rs.VerifyInvariants())
			})
		}
	})

	t.Run("UncompactedOpcode35WritesAndDeletesReopen", func(t *testing.T) {
		uDir := t.TempDir()
		us := capture(Open(uDir, Options{DisableSync: true})).must(t)
		uw1 := capture(us.PutWork(model.Work{Key: "/works/OL3001W", Title: "Uncompacted 1"})).must(t)
		uw2 := capture(us.PutWork(model.Work{Key: "/works/OL3002W", Title: "Uncompacted 2"})).must(t)
		uu := capture(us.CreateUser(model.User{Key: "uu", Handle: "uu"})).must(t)
		ub1 := capture(us.PutUserBook(uu.ID, model.UserBook{WorkID: uw1.ID})).must(t)
		ur1 := capture(us.PutReadThrough(uu.ID, model.ReadThrough{UserBookID: ub1.ID, WorkID: uw1.ID})).must(t)
		check(t, us.Compact())

		// Uncompacted standalone + batched opcode 35 writes (NO Compact before Close!).
		check(t, us.PutReadThroughTranslator(uu.ID, ur1.ID, "Standalone WAL Translator"))
		bRes, err := us.CommitUserBookBundle(uu.ID, UserBookBundle{
			Books:           []model.UserBook{{WorkID: uw2.ID, Status: model.StatusFinished}},
			Reads:           []model.ReadThrough{{WorkID: uw2.ID, Outcome: model.OutcomeFinished}},
			ReadTranslators: []ReadTranslatorUpdate{{ReadThroughID: 0, Text: "Batched WAL Translator"}},
		})
		check(t, err)
		ur2ID := bRes.Reads[0].ID
		check(t, us.Close())

		// Reopen directly from uncompacted WAL and verify both opcode 35 writes replayed.
		us = capture(Open(uDir, Options{DisableSync: true})).must(t)
		check(t, us.VerifyInvariants())
		check(t, us.ViewLibrary(uu.ID, func(v LibraryView) error {
			tr1, ok := v.ReadTranslator(ur1.ID)
			equal(t, ok, true)
			equal(t, tr1, "Standalone WAL Translator")
			tr2, ok := v.ReadTranslator(ur2ID)
			equal(t, ok, true)
			equal(t, tr2, "Batched WAL Translator")
			return nil
		}))

		// Uncompacted opcode 35 deletes (empty + whitespace-only) WITHOUT Compact before Close!
		check(t, us.PutReadThroughTranslator(uu.ID, ur1.ID, ""))
		check(t, us.PutReadThroughTranslator(uu.ID, ur2ID, " \t\n "))
		check(t, us.Close())

		us = capture(Open(uDir, Options{DisableSync: true})).must(t)
		defer func() { check(t, us.Close()) }()
		check(t, us.VerifyInvariants())
		check(t, us.ViewLibrary(uu.ID, func(v LibraryView) error {
			_, ok := v.ReadTranslator(ur1.ID)
			equal(t, ok, false)
			_, ok = v.ReadTranslator(ur2ID)
			equal(t, ok, false)
			if v.lib.readTranslators != nil {
				t.Fatalf("expected nil readTranslators map after uncompacted WAL deletes, got len=%d", len(v.lib.readTranslators))
			}
			return nil
		}))
	})

	t.Run("SalvageValidBatchFollowedByMalformedOrTornOpcode35Batch", func(t *testing.T) {
		baseDir := t.TempDir()
		bs := capture(Open(baseDir, Options{DisableSync: true})).must(t)
		sw1 := capture(bs.PutWork(model.Work{Key: "/works/OL4001W", Title: "Salvage Work 1"})).must(t)
		sw2 := capture(bs.PutWork(model.Work{Key: "/works/OL4002W", Title: "Salvage Work 2"})).must(t)
		su := capture(bs.CreateUser(model.User{Key: "su", Handle: "su"})).must(t)
		check(t, bs.Compact())

		// Write one valid uncompacted opcode 35 batch into WAL.
		validRes, err := bs.CommitUserBookBundle(su.ID, UserBookBundle{
			Books:           []model.UserBook{{WorkID: sw1.ID, Status: model.StatusFinished}},
			Reads:           []model.ReadThrough{{WorkID: sw1.ID, Outcome: model.OutcomeFinished}},
			ReadTranslators: []ReadTranslatorUpdate{{ReadThroughID: 0, Text: "Preserved Batch Translator"}},
		})
		check(t, err)
		validLSN := bs.LSN()
		validReadID := validRes.Reads[0].ID
		check(t, bs.Close())

		validWAL := capture(os.ReadFile(filepath.Join(baseDir, "wal.log"))).must(t)

		packBatch := func(entries ...rawBatchSubOp) []byte {
			out := binary.AppendUvarint(nil, uint64(len(entries)))
			for _, e := range entries {
				out = append(out, e.op)
				out = binary.AppendUvarint(out, uint64(len(e.payload)))
				out = append(out, e.payload...)
			}
			return out
		}
		encBook := func(id, uid, wid uint32) []byte {
			b, err := encode(nil, &model.UserBook{ID: id, UserID: uid, WorkID: wid, Status: model.StatusFinished})
			check(t, err)
			return b
		}
		encRead := func(id, bid, uid, wid uint32) []byte {
			b, err := encode(nil, &model.ReadThrough{ID: id, UserBookID: bid, UserID: uid, WorkID: wid, Outcome: model.OutcomeFinished})
			check(t, err)
			return b
		}
		encTrans := func(uid, rid uint32, text string) []byte {
			b, err := encode(nil, &readTranslatorRecord{user: uid, id: rid, text: text})
			check(t, err)
			return b
		}

		// Case A: valid batch followed by a malformed opcode 35 batch (valid outer CRC32,
		// oversized translator text in sub-op 2 after valid book + read sub-ops 0 & 1).
		malformedPayload := packBatch(
			rawBatchSubOp{op: opBook, payload: encBook(2, su.ID, sw2.ID)},
			rawBatchSubOp{op: opRead, payload: encRead(2, 2, su.ID, sw2.ID)},
			rawBatchSubOp{op: opReadThroughTranslator, payload: encTrans(su.ID, 2, strings.Repeat("Z", model.MaxTranslatorBytes+1))},
		)
		malformedFrame := makeRawWALFrame(opBatch, validLSN+1, malformedPayload)

		// Case B: valid batch followed by a torn (truncated) valid opcode 35 batch.
		goodSecondPayload := packBatch(
			rawBatchSubOp{op: opBook, payload: encBook(2, su.ID, sw2.ID)},
			rawBatchSubOp{op: opRead, payload: encRead(2, 2, su.ID, sw2.ID)},
			rawBatchSubOp{op: opReadThroughTranslator, payload: encTrans(su.ID, 2, "Torn Batch Translator")},
		)
		fullSecondFrame := makeRawWALFrame(opBatch, validLSN+1, goodSecondPayload)
		tornFrame := fullSecondFrame[:len(fullSecondFrame)-7]

		for _, tc := range []struct {
			name            string
			suffix          []byte
			openMustCorrupt bool
		}{
			{"malformed_opcode35_batch", malformedFrame, true},
			{"torn_opcode35_batch", tornFrame, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srcDir := t.TempDir()
				copyStoreFiles(t, baseDir, srcDir)
				combinedWAL := append(slices.Clone(validWAL), tc.suffix...)
				check(t, os.WriteFile(filepath.Join(srcDir, "wal.log"), combinedWAL, 0o600))

				if _, err := VerifyBackup(srcDir); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("VerifyBackup(%s) = %v, want ErrCorrupt", tc.name, err)
				}
				if tc.openMustCorrupt {
					if _, err := Open(srcDir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
						t.Fatalf("Open(%s) = %v, want ErrCorrupt", tc.name, err)
					}
				}
				salvDir := t.TempDir()
				srep, err := SalvageDir(srcDir, salvDir)
				check(t, err)
				equal(t, srep.RecoveredLSN, validLSN)
				equal(t, srep.StoppedAtOffset, int64(len(validWAL)))

				ss := capture(Open(salvDir, Options{DisableSync: true})).must(t)
				defer func() { check(t, ss.Close()) }()
				check(t, ss.VerifyInvariants())
				check(t, ss.ViewLibrary(su.ID, func(v LibraryView) error {
					tr, ok := v.ReadTranslator(validReadID)
					equal(t, ok, true)
					equal(t, tr, "Preserved Batch Translator")
					if _, leaked := v.GetBook(sw2.ID); leaked {
						t.Fatalf("%s leaked partial book sw2 into salvaged store", tc.name)
					}
					return nil
				}))
			})
		}
	})
}

func TestCatalogViewAudioAndLanguageHelpers(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	w := capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Audio Classic"})).must(t)
	e := capture(s.PutEdition(model.Edition{
		WorkID:       w.ID,
		Title:        "First Edition",
		Format:       model.FormatAudiobook,
		AudioSeconds: 54321,
		Language:     "en-GB",
	})).must(t)
	e2 := capture(s.PutEdition(model.Edition{
		WorkID:   w.ID,
		Title:    "Adjacent Arena Guard",
		Format:   model.FormatPrint,
		Language: "fre",
	})).must(t)

	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.EditionNumeric(e.ID)
		equal(t, ok, true)
		equal(t, num.AudioSeconds, uint32(54321))
		equal(t, cv.EditionLanguageEqualsFold(e.ID, "EN-gb"), true)
		equal(t, cv.EditionLanguageEqualsFold(e.ID, "fr"), false)
		langBytes := cv.EditionLanguageBytes(e.ID)
		equal(t, string(langBytes), "en-GB")
		// Three-index capacity boundary: accidental append must reallocate instead of
		// overwriting adjacent edition arena bytes.
		equal(t, cap(langBytes), len(langBytes))
		_ = append(langBytes, []byte("OVERWRITE_ATTEMPT")...)
		gotE2, ok := cv.GetEdition(e2.ID)
		equal(t, ok, true)
		equal(t, gotE2.Title, "Adjacent Arena Guard")
		equal(t, gotE2.Language, "fre")

		allocs := testing.AllocsPerRun(100, func() {
			if !cv.EditionLanguageEqualsFold(e.ID, "en-gb") {
				t.Fatal("expected match")
			}
			if b := cv.EditionLanguageBytes(e.ID); len(b) != 5 {
				t.Fatal("unexpected language bytes")
			}
		})
		if allocs != 0 {
			t.Fatalf("EditionLanguage helpers allocs = %v, want 0", allocs)
		}
	})
}

func TestSeedBuilderDiscoveryTaxonomyAliasesAndIDFreeEdition(t *testing.T) {
	dir := t.TempDir()
	b, err := NewSeedBuilder(dir)
	check(t, err)

	profile := model.DemandDemanding | model.PaceUnhurried | model.ContinuityCumulative | model.EmotionalWeightHeavy
	w1, err := b.AddWork(model.Work{
		Key:            "se:homer/the-iliad",
		Title:          "The Iliad",
		Authors:        []string{"Homer"},
		Year:           -2100,
		ReadingProfile: profile,
		ToneMask:       model.ToneAtmospheric | model.ToneTense,
		GenreThemes:    model.GenreFiction | model.GenreWar | model.GenrePoetry,
		MedianPages:    560,
		MergedOLKeys:   []string{"/works/OL9001W", "/works/OL9002W"},
	})
	check(t, err)
	w2, err := b.AddWork(model.Work{
		Key:          "loc:n79012345",
		Title:        "Ancient Fragment",
		Authors:      []string{"Anonymous"},
		Year:         -400,
		GenreThemes:  model.GenreNonfiction | model.GenreHistory,
		MergedOLKeys: []string{"/works/OL9003W"},
	})
	check(t, err)

	// Unified uniqueness checks in SeedBuilder (including bare OL normalization & non-OL alias rejection).
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL9001W", Title: "Canon Collides Alias"})).err, ErrConflict)
	expect(t, capture(b.AddWork(model.Work{Key: "OL9001W", Title: "Bare Canon Collides Alias"})).err, ErrConflict)
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL9004W", Title: "Loc Alias Rejected", MergedOLKeys: []string{"loc:n79012345"}})).err, ErrInvalid)
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL9004W", Title: "SE Alias Rejected", MergedOLKeys: []string{"se:homer/the-iliad"}})).err, ErrInvalid)
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL9005W", Title: "Alias Collides Alias", MergedOLKeys: []string{"/works/OL9002W"}})).err, ErrConflict)
	expect(t, capture(b.AddWork(model.Work{Key: "loc:", Title: "Bad Loc Key"})).err, ErrInvalid)
	expect(t, capture(b.AddWork(model.Work{Key: "se:bad key", Title: "Bad SE Key"})).err, ErrInvalid)

	// Identifier-free primary edition (no ISBN13/ISBN10/ASIN/OLKey/GoodreadsID) with cover/metadata!
	e1, err := b.AddEdition(model.Edition{
		WorkID:             w1,
		Title:              "The Iliad (Standard Ebooks)",
		Format:             model.FormatEbook,
		PageCount:          560,
		Language:           "en",
		OpenLibraryCoverID: 77777,
	})
	check(t, err)
	e2, err := b.AddEdition(model.Edition{
		WorkID:       w2,
		Title:        "Ancient Fragment Audio",
		Format:       model.FormatAudiobook,
		AudioSeconds: 18000,
		Language:     "grc",
	})
	check(t, err)
	if e1 != 1 || e2 != 2 {
		t.Fatalf("unexpected edition IDs: %d, %d", e1, e2)
	}

	stats, err := b.Close()
	check(t, err)
	equal(t, stats.Works, uint32(2))
	equal(t, stats.Editions, uint32(2))

	lsn := capture(VerifyBackup(dir)).must(t)
	equal(t, lsn, stats.LSN)

	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()
	check(t, s.VerifyInvariants())

	got1, ok := s.GetWork(w1)
	equal(t, ok, true)
	equal(t, got1.Key, "se:homer/the-iliad")
	equal(t, got1.Year, int16(-2100))
	equal(t, got1.ReadingProfile, profile)
	equal(t, got1.ToneMask, model.ToneAtmospheric|model.ToneTense)
	equal(t, got1.GenreThemes, model.GenreFiction|model.GenreWar|model.GenrePoetry)
	if !slices.Equal(got1.MergedOLKeys, []string{"/works/OL9001W", "/works/OL9002W"}) {
		t.Fatalf("unexpected MergedOLKeys: %v", got1.MergedOLKeys)
	}
	// Seeded work must have classified == false (zero false classified=true!).
	s.ViewCatalog(func(cv CatalogView) {
		num, ok := cv.WorkNumeric(w1)
		equal(t, ok, true)
		equal(t, num.Classified, false)
		id, ok := cv.LookupWorkByKeyOrAlias("/works/OL9002W")
		equal(t, ok, true)
		equal(t, id, w1)
		id2, ok := cv.LookupWorkByKeyOrAlias("loc:n79012345")
		equal(t, ok, true)
		equal(t, id2, w2)
		edNum, ok := cv.EditionNumeric(e2)
		equal(t, ok, true)
		equal(t, edNum.AudioSeconds, uint32(18000))
	})

	// Identifier-free primary editions survived cleanly.
	eds1 := s.ListEditions(w1)
	equal(t, len(eds1), 1)
	equal(t, eds1[0].ISBN13, "")
	equal(t, eds1[0].OpenLibraryKey, "")
	equal(t, eds1[0].OpenLibraryCoverID, uint32(77777))
}
