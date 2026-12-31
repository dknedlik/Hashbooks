package store

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"hashbooks/internal/model"
)

func TestStage4Slice1aStructSizesAndZeroOmission(t *testing.T) {
	equal(t, unsafe.Sizeof(model.UserBook{}), uintptr(64))
	equal(t, unsafe.Sizeof(model.ReadThrough{}), uintptr(56))
	equal(t, unsafe.Sizeof(workSlot{}), uintptr(40))
	equal(t, unsafe.Alignof(workSlot{}), uintptr(4))
	equal(t, unsafe.Sizeof(editionSlot{}), uintptr(88))

	hasTag := func(raw []byte, want byte) bool {
		for len(raw) != 0 {
			tag := raw[0]
			_, rest, ok := lengthValue(raw[1:])
			if !ok {
				t.Fatalf("malformed TLV in encoded record")
			}
			if tag == want {
				return true
			}
			raw = rest
		}
		return false
	}

	// Zero-valued Stage 4 fields MUST be omitted on encode so frozen golden fixtures round-trip identically.
	wZero := model.Work{ID: 1, Key: "/works/OL1W", Title: "Dune"}
	rawW, err := encode(nil, &wZero)
	check(t, err)
	if hasTag(rawW, 16) {
		t.Fatalf("zero Work.Flags unexpectedly emitted tag 16")
	}
	wLocked := wZero
	wLocked.Flags = model.WorkFlagCoverLocked
	rawWLocked, err := encode(nil, &wLocked)
	check(t, err)
	if !hasTag(rawWLocked, 16) {
		t.Fatalf("non-zero Work.Flags did not emit tag 16")
	}

	edZero := model.Edition{ID: 1, WorkID: 1, Format: model.FormatHardcover}
	rawEd, err := encode(nil, &edZero)
	check(t, err)
	if hasTag(rawEd, 19) {
		t.Fatalf("zero Edition.Flags unexpectedly emitted tag 19")
	}
	edRef := edZero
	edRef.Flags = model.EditionFlagReference
	rawEdRef, err := encode(nil, &edRef)
	check(t, err)
	if !hasTag(rawEdRef, 19) {
		t.Fatalf("non-zero Edition.Flags did not emit tag 19")
	}

	ubZero := model.UserBook{ID: 1, UserID: 1, WorkID: 1, Status: model.StatusTBR}
	rawUB, err := encode(nil, &ubZero)
	check(t, err)
	if hasTag(rawUB, 26) {
		t.Fatalf("zero UserBook.FormatOverride unexpectedly emitted tag 26")
	}
	ubFmt := ubZero
	ubFmt.FormatOverride = model.FormatEbook
	rawUBFmt, err := encode(nil, &ubFmt)
	check(t, err)
	if !hasTag(rawUBFmt, 26) {
		t.Fatalf("non-zero UserBook.FormatOverride did not emit tag 26")
	}

	rtZero := model.ReadThrough{ID: 1, UserBookID: 1, UserID: 1, WorkID: 1}
	rawRT, err := encode(nil, &rtZero)
	check(t, err)
	if hasTag(rawRT, 14) {
		t.Fatalf("zero ReadThrough.FormatOverride unexpectedly emitted tag 14")
	}
	rtFmt := rtZero
	rtFmt.FormatOverride = model.FormatAudiobook
	rawRTFmt, err := encode(nil, &rtFmt)
	check(t, err)
	if !hasTag(rawRTFmt, 14) {
		t.Fatalf("non-zero ReadThrough.FormatOverride did not emit tag 14")
	}
}

func TestStage4Slice1aFormatOverridePersistenceAndPZU1Validation(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
	w := capture(s.PutWork(model.Work{Key: "/works/OL101W", Title: "The Left Hand of Darkness"})).must(t)

	// Reject out-of-range FormatOverride on UserBook and ReadThrough.
	expect(t, capture(s.PutUserBook(u.ID, model.UserBook{
		UserID:         u.ID,
		WorkID:         w.ID,
		Status:         model.StatusReading,
		FormatOverride: model.FormatPaperback + 1,
	})).err, ErrInvalid)

	ub := capture(s.PutUserBook(u.ID, model.UserBook{
		UserID:         u.ID,
		WorkID:         w.ID,
		Status:         model.StatusReading,
		FormatOverride: model.FormatAudiobook,
	})).must(t)
	equal(t, ub.FormatOverride, model.FormatAudiobook)

	expect(t, capture(s.PutReadThrough(u.ID, model.ReadThrough{
		UserBookID:     ub.ID,
		UserID:         u.ID,
		WorkID:         w.ID,
		Outcome:        model.OutcomeInProgress,
		FormatOverride: model.FormatPaperback + 1,
	})).err, ErrInvalid)

	rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{
		UserBookID:     ub.ID,
		UserID:         u.ID,
		WorkID:         w.ID,
		Outcome:        model.OutcomeFinished,
		FormatOverride: model.FormatPaperback,
	})).must(t)
	equal(t, rt.FormatOverride, model.FormatPaperback)

	check(t, s.VerifyInvariants())
	check(t, s.Close())

	readBack := func(st *Store) (model.UserBook, model.ReadThrough) {
		var gotUB model.UserBook
		var gotRT model.ReadThrough
		var foundUB, foundRT bool
		check(t, st.ViewLibrary(u.ID, func(v LibraryView) error {
			gotUB, foundUB = v.GetBookByID(ub.ID)
			v.ReadThroughs(ub.ID, func(r model.ReadThrough) bool {
				if r.ID == rt.ID {
					gotRT = r
					foundRT = true
					return false
				}
				return true
			})
			return nil
		}))
		equal(t, foundUB, true)
		equal(t, foundRT, true)
		return gotUB, gotRT
	}

	// Reopen from WAL and verify FormatOverride survives replay.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	gotUB, gotRT := readBack(s)
	equal(t, gotUB.FormatOverride, model.FormatAudiobook)
	equal(t, gotRT.FormatOverride, model.FormatPaperback)

	// Compact to PZS1 v2 + PZU1, close, run VerifyBackup + VerifyBackupStructural, reopen cold, hydrate.
	check(t, s.Compact())
	check(t, s.VerifyInvariants())
	check(t, s.Close())

	check(t, capture(VerifyBackupStructural(dir)).err)
	check(t, capture(VerifyBackup(dir)).err)

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	gotUB, gotRT = readBack(s)
	equal(t, gotUB.FormatOverride, model.FormatAudiobook)
	equal(t, gotRT.FormatOverride, model.FormatPaperback)
	check(t, s.VerifyInvariants())

	// PZU1 structural validator directly accepts valid FormatOverride and rejects out-of-range values.
	var lastSmart, seenActive uint32
	rawValidUB, err := encode(nil, &gotUB)
	check(t, err)
	if !validatePZU1RecordStructural(opBook, rawValidUB, 0, &lastSmart, &seenActive) {
		t.Fatalf("validatePZU1RecordStructural rejected valid opBook with FormatOverride")
	}
	badUB := gotUB
	badUB.FormatOverride = model.FormatPaperback + 1
	rawBadUB, err := encode(nil, &badUB)
	check(t, err)
	if validatePZU1RecordStructural(opBook, rawBadUB, 0, &lastSmart, &seenActive) {
		t.Fatalf("validatePZU1RecordStructural accepted invalid opBook FormatOverride=%d", badUB.FormatOverride)
	}

	rawValidRT, err := encode(nil, &gotRT)
	check(t, err)
	if !validatePZU1RecordStructural(opRead, rawValidRT, 0, &lastSmart, &seenActive) {
		t.Fatalf("validatePZU1RecordStructural rejected valid opRead with FormatOverride")
	}
	badRT := gotRT
	badRT.FormatOverride = model.FormatPaperback + 1
	rawBadRT, err := encode(nil, &badRT)
	check(t, err)
	if validatePZU1RecordStructural(opRead, rawBadRT, 0, &lastSmart, &seenActive) {
		t.Fatalf("validatePZU1RecordStructural accepted invalid opRead FormatOverride=%d", badRT.FormatOverride)
	}
}

func TestStage4Slice1aMergedNonOLKeys(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	w1 := capture(s.PutWork(model.Work{
		Key:          "/works/OL500W",
		Title:        "The Odyssey",
		Authors:      []string{"Homer"},
		MergedOLKeys: []string{"/works/OL501W", "loc:n79012345", "se:homer/the-odyssey"},
	})).must(t)
	equal(t, w1.MergedOLKeys, []string{"/works/OL501W", "loc:n79012345", "se:homer/the-odyssey"})

	for _, key := range []string{"/works/OL500W", "/works/OL501W", "loc:n79012345", "se:homer/the-odyssey"} {
		got, ok := s.FindWorkByKeyOrAlias(key)
		equal(t, ok, true)
		equal(t, got.ID, w1.ID)
		s.ViewCatalog(func(cv CatalogView) {
			id, found := cv.LookupWorkByKeyOrAlias(key)
			equal(t, found, true)
			equal(t, id, w1.ID)
		})
	}

	// Collisions against canonical or merged loc:/se: keys must fail with ErrConflict.
	expect(t, capture(s.PutWork(model.Work{Key: "loc:n79012345", Title: "Dup Canonical Loc"})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{Key: "se:homer/the-odyssey", Title: "Dup Canonical SE"})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL502W", Title: "Dup Alias Loc", MergedOLKeys: []string{"loc:n79012345"}})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL502W", Title: "Dup Alias SE", MergedOLKeys: []string{"se:homer/the-odyssey"}})).err, ErrConflict)

	// Self-key, duplicate, or malformed loc:/se: aliases must fail with ErrInvalid.
	expect(t, capture(s.PutWork(model.Work{Key: "loc:abc", Title: "Self Loc", MergedOLKeys: []string{"loc:abc"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL503W", Title: "Dup Loc", MergedOLKeys: []string{"loc:x", "loc:x"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL503W", Title: "Empty Loc", MergedOLKeys: []string{"loc:"}})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Key: "/works/OL503W", Title: "Space SE", MergedOLKeys: []string{"se:bad key"}})).err, ErrInvalid)

	check(t, s.VerifyInvariants())
	check(t, s.Compact())
	check(t, s.Close())

	check(t, capture(VerifyBackup(dir)).err)
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	got, ok := s.FindWorkByKeyOrAlias("loc:n79012345")
	equal(t, ok, true)
	equal(t, got.ID, w1.ID)
	got, ok = s.FindWorkByKeyOrAlias("se:homer/the-odyssey")
	equal(t, ok, true)
	equal(t, got.ID, w1.ID)
	check(t, s.VerifyInvariants())

	// SeedBuilder also accepts valid loc:/se: merged keys and enforces uniqueness.
	seedDir := t.TempDir()
	b := capture(NewSeedBuilder(seedDir)).must(t)
	id1 := capture(b.AddWork(model.Work{
		Key:          "se:homer/the-iliad",
		Title:        "The Iliad",
		MergedOLKeys: []string{"loc:lccn99001", "/works/OL800W"},
	})).must(t)
	equal(t, id1, uint32(1))
	expect(t, capture(b.AddWork(model.Work{Key: "loc:lccn99001", Title: "Collide Loc"})).err, ErrConflict)
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL801W", Title: "Collide Merged Loc", MergedOLKeys: []string{"loc:lccn99001"}})).err, ErrConflict)
	expect(t, capture(b.AddWork(model.Work{Key: "/works/OL802W", Title: "Bad Loc", MergedOLKeys: []string{"loc:bad\tkey"}})).err, ErrInvalid)
	capture(b.Close()).must(t)

	check(t, capture(VerifyBackup(seedDir)).err)
	ss := capture(Open(seedDir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, ss.Close()) })
	gotSeed, ok := ss.FindWorkByKeyOrAlias("loc:lccn99001")
	equal(t, ok, true)
	equal(t, gotSeed.ID, id1)
	check(t, ss.VerifyInvariants())
}

func TestStage4Slice1aReferenceEditionUniquenessAndRoleImmutability(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	w1 := capture(s.PutWork(model.Work{Key: "/works/OL1001W", Title: "Dune"})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL1002W", Title: "Dune Messiah"})).must(t)

	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.ReferenceEditionID(w1.ID), uint32(0))
		equal(t, cv.ReferenceEditionID(9999), uint32(0))
	})

	// Reject mutually exclusive flags and unknown bits.
	expect(t, capture(s.PutEdition(model.Edition{
		WorkID: w1.ID,
		Flags:  model.EditionFlagReference | model.EditionFlagDelta,
	})).err, ErrInvalid)
	expect(t, capture(s.PutEdition(model.Edition{
		WorkID: w1.ID,
		Flags:  1 << 2,
	})).err, ErrInvalid)

	ref1 := capture(s.PutEdition(model.Edition{
		WorkID:    w1.ID,
		Title:     "Dune",
		Format:    model.FormatHardcover,
		PageCount: 412,
		Flags:     model.EditionFlagReference,
	})).must(t)
	equal(t, ref1.Flags, model.EditionFlagReference)

	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.ReferenceEditionID(w1.ID), ref1.ID)
		equal(t, cv.EditionFlags(ref1.ID), model.EditionFlagReference)
		equal(t, cv.EditionFlags(9999), uint8(0))
	})

	// Second reference edition on the same work MUST fail with ErrConflict.
	expect(t, capture(s.PutEdition(model.Edition{
		WorkID: w1.ID,
		Format: model.FormatPaperback,
		Flags:  model.EditionFlagReference,
	})).err, ErrConflict)

	// Delta and unflagged editions on the same work succeed.
	delta1 := capture(s.PutEdition(model.Edition{
		WorkID: w1.ID,
		Format: model.FormatEbook,
		Flags:  model.EditionFlagDelta,
	})).must(t)
	plain1 := capture(s.PutEdition(model.Edition{
		WorkID: w1.ID,
		Format: model.FormatPaperback,
	})).must(t)
	plain2 := capture(s.PutEdition(model.Edition{
		WorkID: w2.ID,
		Format: model.FormatPaperback,
	})).must(t)

	// Updating ref1 keeping EditionFlagReference succeeds.
	ref1.PageCount = 415
	ref1 = capture(s.PutEdition(ref1)).must(t)
	equal(t, ref1.PageCount, uint32(415))
	equal(t, ref1.Flags, model.EditionFlagReference)

	// Role and WorkID immutability checks on update.
	demoteZero := ref1
	demoteZero.Flags = 0
	expect(t, capture(s.PutEdition(demoteZero)).err, ErrInvalid)

	demoteDelta := ref1
	demoteDelta.Flags = model.EditionFlagDelta
	expect(t, capture(s.PutEdition(demoteDelta)).err, ErrInvalid)

	moveRef := ref1
	moveRef.WorkID = w2.ID
	expect(t, capture(s.PutEdition(moveRef)).err, ErrInvalid)

	deltaToZero := delta1
	deltaToZero.Flags = 0
	expect(t, capture(s.PutEdition(deltaToZero)).err, ErrInvalid)

	deltaToRef := delta1
	deltaToRef.Flags = model.EditionFlagReference
	expect(t, capture(s.PutEdition(deltaToRef)).err, ErrConflict)

	plain1ToRef := plain1
	plain1ToRef.Flags = model.EditionFlagReference
	expect(t, capture(s.PutEdition(plain1ToRef)).err, ErrConflict)

	plain2ToRef := plain2
	plain2ToRef.Flags = model.EditionFlagReference
	expect(t, capture(s.PutEdition(plain2ToRef)).err, ErrInvalid)

	plain2ToDelta := plain2
	plain2ToDelta.Flags = model.EditionFlagDelta
	expect(t, capture(s.PutEdition(plain2ToDelta)).err, ErrInvalid)

	check(t, s.VerifyInvariants())
	check(t, s.Close())

	// WAL replay preserves referenceEditionID and Flags.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.ReferenceEditionID(w1.ID), ref1.ID)
		equal(t, cv.ReferenceEditionID(w2.ID), uint32(0))
		equal(t, cv.EditionFlags(ref1.ID), model.EditionFlagReference)
		equal(t, cv.EditionFlags(delta1.ID), model.EditionFlagDelta)
		equal(t, cv.EditionFlags(plain1.ID), uint8(0))
	})
	check(t, s.Compact())
	check(t, s.Close())

	// Snapshot v2 reload preserves referenceEditionID and Flags.
	check(t, capture(VerifyBackup(dir)).err)
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.ReferenceEditionID(w1.ID), ref1.ID)
		equal(t, cv.EditionFlags(ref1.ID), model.EditionFlagReference)
		equal(t, cv.EditionFlags(delta1.ID), model.EditionFlagDelta)
	})
	check(t, s.VerifyInvariants())

	// SeedBuilder enforces at most one ReferenceEdition per work.
	seedDir := t.TempDir()
	b := capture(NewSeedBuilder(seedDir)).must(t)
	sw := capture(b.AddWork(model.Work{Key: "/works/OL2001W", Title: "Seeded Work", Flags: model.WorkFlagCoverLocked})).must(t)
	sRef := capture(b.AddEdition(model.Edition{WorkID: sw, Format: model.FormatHardcover, Flags: model.EditionFlagReference})).must(t)
	expect(t, capture(b.AddEdition(model.Edition{WorkID: sw, Format: model.FormatPaperback, Flags: model.EditionFlagReference})).err, ErrConflict)
	sDelta := capture(b.AddEdition(model.Edition{WorkID: sw, Format: model.FormatEbook, Flags: model.EditionFlagDelta})).must(t)
	capture(b.Close()).must(t)

	check(t, capture(VerifyBackup(seedDir)).err)
	ss := capture(Open(seedDir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, ss.Close()) })
	ss.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.IsWorkCoverLocked(sw), true)
		equal(t, cv.ReferenceEditionID(sw), sRef)
		equal(t, cv.EditionFlags(sRef), model.EditionFlagReference)
		equal(t, cv.EditionFlags(sDelta), model.EditionFlagDelta)
	})
	check(t, ss.VerifyInvariants())
}

func TestStage4Slice1aWorkCoverLockInvariant(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	wLocked := capture(s.PutWork(model.Work{
		Key:     "/works/OL3001W",
		Title:   "Pride and Prejudice",
		Authors: []string{"Jane Austen"},
		Flags:   model.WorkFlagCoverLocked,
	})).must(t)
	equal(t, wLocked.Flags, model.WorkFlagCoverLocked)

	// Verify workSlot.flags bit 2 does not collide with workFlagHasAuthors (bit 0) or workFlagClassified (bit 1).
	check(t, s.PutClassification(wLocked.ID, model.Classification{
		ReadingProfile: model.DemandAccessible | model.PaceUnhurried,
		ToneMask:       model.ToneWitty,
		GenreThemes:    model.GenreFiction | model.GenreRomance,
		Source:         model.ClassificationCurated,
	}))
	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.IsWorkCoverLocked(wLocked.ID), true)
		num, ok := cv.WorkNumeric(wLocked.ID)
		equal(t, ok, true)
		equal(t, num.Classified, true)
		equal(t, cv.WorkHasAuthor(wLocked.ID), true)
	})

	// Exact size estimator parity including tag 16 (Work.Flags).
	gotWork, ok := s.GetWork(wLocked.ID)
	equal(t, ok, true)
	rawWork, err := encode(nil, &gotWork)
	check(t, err)
	s.walMu.Lock()
	equal(t, s.encodedMaterializedWorkSize(&gotWork, true), uint64(len(rawWork)))
	equal(t, s.materializedWorkEncodedSize(wLocked.ID, gotWork.ReadingProfile, gotWork.ToneMask, gotWork.GenreThemes), uint64(len(rawWork)))
	s.walMu.Unlock()

	// PutWork update omitting Flags (Flags == 0) MUST NEVER clear WorkFlagCoverLocked.
	updated, err := s.PutWork(model.Work{
		ID:      wLocked.ID,
		Key:     wLocked.Key,
		Title:   "Pride and Prejudice (Revised)",
		Authors: []string{"Jane Austen"},
		Flags:   0,
	})
	check(t, err)
	equal(t, updated.Flags, model.WorkFlagCoverLocked)
	gotWork, _ = s.GetWork(wLocked.ID)
	equal(t, gotWork.Flags, model.WorkFlagCoverLocked)

	// Initial creation of ReferenceEdition WITH its curated cover on a locked work succeeds.
	curatedSHA := [32]byte{1, 2, 3, 4}
	refEd := capture(s.PutEdition(model.Edition{
		WorkID:             wLocked.ID,
		Title:              "Pride and Prejudice",
		Format:             model.FormatHardcover,
		PageCount:          320,
		CoverSHA256:        curatedSHA,
		OpenLibraryCoverID: 9001,
		Flags:              model.EditionFlagReference,
	})).must(t)

	// Even when a ReferenceEdition on a locked work starts with empty cover fields,
	// any subsequent update mutating CoverSHA256 or OpenLibraryCoverID MUST fail with ErrCoverLocked.
	wLockedEmpty := capture(s.PutWork(model.Work{
		Key:   "/works/OL3001EMPTYW",
		Title: "Empty Locked Reference",
		Flags: model.WorkFlagCoverLocked,
	})).must(t)
	emptyRefEd := capture(s.PutEdition(model.Edition{
		WorkID: wLockedEmpty.ID,
		Title:  "Empty Locked Reference",
		Format: model.FormatHardcover,
		Flags:  model.EditionFlagReference,
	})).must(t)
	fillEmptySHA := emptyRefEd
	fillEmptySHA.CoverSHA256 = [32]byte{7, 7, 7}
	expect(t, capture(s.PutEdition(fillEmptySHA)).err, ErrCoverLocked)
	fillEmptyOL := emptyRefEd
	fillEmptyOL.OpenLibraryCoverID = 7777
	expect(t, capture(s.PutEdition(fillEmptyOL)).err, ErrCoverLocked)

	// Mutating CoverSHA256 or OpenLibraryCoverID on locked work's ReferenceEdition MUST fail with ErrCoverLocked.
	changeSHA := refEd
	changeSHA.CoverSHA256 = [32]byte{9, 9, 9}
	expect(t, capture(s.PutEdition(changeSHA)).err, ErrCoverLocked)

	clearSHA := refEd
	clearSHA.CoverSHA256 = [32]byte{}
	expect(t, capture(s.PutEdition(clearSHA)).err, ErrCoverLocked)

	changeOLCover := refEd
	changeOLCover.OpenLibraryCoverID = 9002
	expect(t, capture(s.PutEdition(changeOLCover)).err, ErrCoverLocked)

	clearBoth := refEd
	clearBoth.CoverSHA256 = [32]byte{}
	clearBoth.OpenLibraryCoverID = 0
	expect(t, capture(s.PutEdition(clearBoth)).err, ErrCoverLocked)

	// Updating non-cover metadata on locked work's ReferenceEdition while keeping cover unchanged succeeds.
	sameCover := refEd
	sameCover.PageCount = 328
	refEd = capture(s.PutEdition(sameCover)).must(t)
	equal(t, refEd.PageCount, uint32(328))

	// Non-reference Delta AND unflagged editions on the SAME locked work ARE allowed to set and change CoverSHA256/OLCoverID!
	deltaEd := capture(s.PutEdition(model.Edition{
		WorkID:      wLocked.ID,
		Format:      model.FormatAudiobook,
		Flags:       model.EditionFlagDelta,
		CoverSHA256: [32]byte{5, 6, 7},
	})).must(t)
	deltaEd.CoverSHA256 = [32]byte{8, 9, 10}
	deltaEd.OpenLibraryCoverID = 4242
	deltaEd = capture(s.PutEdition(deltaEd)).must(t)
	equal(t, deltaEd.CoverSHA256, [32]byte{8, 9, 10})

	plainEd := capture(s.PutEdition(model.Edition{
		WorkID:      wLocked.ID,
		Format:      model.FormatPaperback,
		CoverSHA256: [32]byte{11, 12},
	})).must(t)
	plainEd.CoverSHA256 = [32]byte{13, 14}
	plainEd = capture(s.PutEdition(plainEd)).must(t)
	equal(t, plainEd.CoverSHA256, [32]byte{13, 14})

	// Unlocked work allows changing its ReferenceEdition cover freely.
	wUnlocked := capture(s.PutWork(model.Work{Key: "/works/OL3002W", Title: "Unlocked Book"})).must(t)
	refUnlocked := capture(s.PutEdition(model.Edition{
		WorkID:      wUnlocked.ID,
		Format:      model.FormatHardcover,
		Flags:       model.EditionFlagReference,
		CoverSHA256: [32]byte{21},
	})).must(t)
	refUnlocked.CoverSHA256 = [32]byte{22}
	refUnlocked = capture(s.PutEdition(refUnlocked)).must(t)
	equal(t, refUnlocked.CoverSHA256, [32]byte{22})

	// Locking an existing unlocked work via PutWork succeeds and subsequently protects its ReferenceEdition cover.
	wUnlocked.Flags = model.WorkFlagCoverLocked
	wUnlocked = capture(s.PutWork(wUnlocked)).must(t)
	equal(t, wUnlocked.Flags, model.WorkFlagCoverLocked)
	refUnlocked.CoverSHA256 = [32]byte{23}
	expect(t, capture(s.PutEdition(refUnlocked)).err, ErrCoverLocked)

	check(t, s.VerifyInvariants())
	check(t, s.Compact())
	check(t, s.Close())

	check(t, capture(VerifyBackup(dir)).err)
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	s.ViewCatalog(func(cv CatalogView) {
		equal(t, cv.IsWorkCoverLocked(wLocked.ID), true)
		equal(t, cv.IsWorkCoverLocked(wUnlocked.ID), true)
	})
	check(t, s.VerifyInvariants())
}

func TestStage4Slice1aGroupCommitConflictsAndConcurrency(t *testing.T) {
	// 1. Deterministic flushGroup split tests for ReferenceEdition uniqueness and cover-lock races.
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Key: "/works/OL4001W", Title: "Concurrent Work"})).must(t)
	r1 := &commitReq{op: opEdition, record: &model.Edition{WorkID: w.ID, Format: model.FormatHardcover, Flags: model.EditionFlagReference}}
	r2 := &commitReq{op: opEdition, record: &model.Edition{WorkID: w.ID, Format: model.FormatPaperback, Flags: model.EditionFlagReference}}
	// Batch MUST split after r1; r1 succeeds, r2 cleanly returns ErrConflict without panicking.
	equal(t, s.flushGroup([]*commitReq{r1, r2}), 1)
	check(t, r1.err)
	equal(t, s.flushGroup([]*commitReq{r2}), 1)
	expect(t, r2.err, ErrConflict)

	// Set initial cover on reference edition of unlocked work, then race PutWork(lock) + PutEdition(mutate cover) in same batch.
	refEd, ok := s.GetEdition(r1.record.(*model.Edition).ID)
	equal(t, ok, true)
	refEd.CoverSHA256 = [32]byte{1, 2, 3}
	refEd = capture(s.PutEdition(refEd)).must(t)

	lockWork := &commitReq{op: opWork, record: &model.Work{ID: w.ID, Key: w.Key, Title: w.Title, Flags: model.WorkFlagCoverLocked}}
	mutCover := refEd
	mutCover.CoverSHA256 = [32]byte{4, 5, 6}
	editCover := &commitReq{op: opEdition, record: &mutCover}
	equal(t, s.flushGroup([]*commitReq{lockWork, editCover}), 1)
	check(t, lockWork.err)
	equal(t, s.flushGroup([]*commitReq{editCover}), 1)
	expect(t, editCover.err, ErrCoverLocked)

	// Reverse order: PutEdition(mutate cover) before PutWork(lock) on a second work.
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL4002W", Title: "Concurrent Work 2"})).must(t)
	ref2 := capture(s.PutEdition(model.Edition{WorkID: w2.ID, Format: model.FormatHardcover, Flags: model.EditionFlagReference, CoverSHA256: [32]byte{7}})).must(t)
	mut2 := ref2
	mut2.CoverSHA256 = [32]byte{8}
	reqEdFirst := &commitReq{op: opEdition, record: &mut2}
	reqLockSecond := &commitReq{op: opWork, record: &model.Work{ID: w2.ID, Key: w2.Key, Title: w2.Title, Flags: model.WorkFlagCoverLocked}}
	equal(t, s.flushGroup([]*commitReq{reqEdFirst, reqLockSecond}), 1)
	check(t, reqEdFirst.err)
	equal(t, s.flushGroup([]*commitReq{reqLockSecond}), 1)
	check(t, reqLockSecond.err)
	check(t, s.VerifyInvariants())

	// 2. Live concurrent goroutines under groupCommit (DisableSync: false) with -race.
	live := capture(Open(t.TempDir(), Options{DisableSync: false})).must(t)
	t.Cleanup(func() { check(t, live.Close()) })

	const workers = 12
	for round := range 4 {
		rw := capture(live.PutWork(model.Work{
			Key:   fmt.Sprintf("/works/OL410%dW", round),
			Title: fmt.Sprintf("Race Ref %d", round),
		})).must(t)

		start := make(chan struct{})
		var wins, conflicts atomic.Int32
		var wg sync.WaitGroup
		for g := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, err := live.PutEdition(model.Edition{
					WorkID: rw.ID,
					Title:  fmt.Sprintf("Ref %d-%d", round, idx),
					Format: model.FormatHardcover,
					Flags:  model.EditionFlagReference,
				})
				switch {
				case err == nil:
					wins.Add(1)
				case errors.Is(err, ErrConflict):
					conflicts.Add(1)
				default:
					t.Errorf("unexpected PutEdition error: %v", err)
				}
			}(g)
		}
		close(start)
		wg.Wait()
		equal(t, wins.Load(), int32(1))
		equal(t, conflicts.Load(), int32(workers-1))
	}

	// Concurrent PutWork(lock) vs PutEdition(cover change) under groupCommit.
	for round := range 4 {
		lw := capture(live.PutWork(model.Work{
			Key:   fmt.Sprintf("/works/OL420%dW", round),
			Title: fmt.Sprintf("Race Lock %d", round),
		})).must(t)
		lref := capture(live.PutEdition(model.Edition{
			WorkID:      lw.ID,
			Format:      model.FormatHardcover,
			Flags:       model.EditionFlagReference,
			CoverSHA256: [32]byte{byte(round + 1)},
		})).must(t)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			wCopy := lw
			wCopy.Flags = model.WorkFlagCoverLocked
			if _, err := live.PutWork(wCopy); err != nil {
				t.Errorf("PutWork lock error: %v", err)
			}
		}()
		for g := range 6 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				edCopy := lref
				edCopy.CoverSHA256 = [32]byte{byte(100 + idx)}
				_, err := live.PutEdition(edCopy)
				if err != nil && !errors.Is(err, ErrCoverLocked) {
					t.Errorf("unexpected PutEdition cover race error: %v", err)
				}
			}(g)
		}
		close(start)
		wg.Wait()
	}
	check(t, live.VerifyInvariants())
}

func TestStage4Slice1aEffectiveEditionAndParity(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Key: "/works/OL6001W", Title: "Dune"})).must(t)
	wNoRef := capture(s.PutWork(model.Work{Key: "/works/OL6002W", Title: "No Ref Work"})).must(t)
	plainNoRef := capture(s.PutEdition(model.Edition{WorkID: wNoRef.ID, Title: "Only Plain", Format: model.FormatPaperback, PageCount: 200})).must(t)

	refCover := [32]byte{0xaa, 0xbb, 0xcc}
	ref := capture(s.PutEdition(model.Edition{
		WorkID:             w.ID,
		Title:              "Dune (Reference Hardcover)",
		Format:             model.FormatHardcover,
		Abridged:           model.AbridgedUnabridged,
		ISBN13:             "9780441172719",
		ISBN10:             "0441172717",
		ASIN:               "B00B7NPRY8",
		OpenLibraryKey:     "/books/OL100M",
		GoodreadsID:        "234225",
		PageCount:          412,
		AudioSeconds:       1234,
		Publisher:          "Chilton Books",
		PublishYear:        1965,
		Language:           "en",
		CoverSHA256:        refCover,
		OpenLibraryCoverID: 55555,
		Contributors:       []model.Contributor{{Name: "John Schoenherr", Role: "Illustrator"}},
		Flags:              model.EditionFlagReference,
	})).must(t)

	// Delta print/ebook with empty title, pageCount=0, no cover -> inherits title, pageCount, cover; NEVER identifiers/audio/publisher/year/abridged/lang/contributors.
	deltaInherit := capture(s.PutEdition(model.Edition{
		WorkID: w.ID,
		Format: model.FormatEbook,
		Flags:  model.EditionFlagDelta,
	})).must(t)

	// Delta with own CoverSHA256 only -> MUST NOT inherit ref.OpenLibraryCoverID.
	ownSHA := [32]byte{0x11, 0x22}
	deltaOwnSHA := capture(s.PutEdition(model.Edition{
		WorkID:      w.ID,
		Title:       "Dune Paperback Delta",
		Format:      model.FormatPaperback,
		PageCount:   688,
		CoverSHA256: ownSHA,
		Flags:       model.EditionFlagDelta,
	})).must(t)

	// Delta with own OpenLibraryCoverID only -> MUST NOT inherit ref.CoverSHA256.
	deltaOwnOLCover := capture(s.PutEdition(model.Edition{
		WorkID:             w.ID,
		Format:             model.FormatPrint,
		OpenLibraryCoverID: 77777,
		Flags:              model.EditionFlagDelta,
	})).must(t)

	// Delta audiobook with PageCount==0 -> MUST NEVER inherit ref.PageCount!
	deltaAudio := capture(s.PutEdition(model.Edition{
		WorkID:       w.ID,
		Format:       model.FormatAudiobook,
		Abridged:     model.AbridgedYes,
		AudioSeconds: 75600,
		Publisher:    "Macmillan Audio",
		PublishYear:  2007,
		Language:     "en-US",
		Contributors: []model.Contributor{{Name: "Scott Brick", Role: "Narrator"}},
		Flags:        model.EditionFlagDelta,
	})).must(t)

	// Unflagged non-reference edition -> MUST NOT inherit anything from ref!
	unflagged := capture(s.PutEdition(model.Edition{
		WorkID: w.ID,
		Format: model.FormatPaperback,
	})).must(t)

	checkParity := func(cv CatalogView, name string, workID, edID uint32) (model.Edition, EffectiveEditionNumericInfo) {
		t.Helper()
		full, okFull := cv.EffectiveEdition(workID, edID)
		num, okNum := cv.EffectiveEditionNumeric(workID, edID)
		if okFull != okNum {
			t.Fatalf("%s: ok mismatch: full=%v num=%v", name, okFull, okNum)
		}
		if !okFull {
			return full, num
		}
		equal(t, num.EditionID, full.ID)
		equal(t, num.Format, full.Format)
		equal(t, num.Abridged, full.Abridged)
		equal(t, num.PageCount, full.PageCount)
		equal(t, num.AudioSeconds, full.AudioSeconds)
		equal(t, num.PublishYear, full.PublishYear)
		equal(t, num.CoverSHA256, full.CoverSHA256)
		equal(t, num.OpenLibraryCoverID, full.OpenLibraryCoverID)
		equal(t, num.Flags, full.Flags)
		equal(t, num.HasCover, full.CoverSHA256 != [32]byte{} || full.OpenLibraryCoverID != 0)
		return full, num
	}

	s.ViewCatalog(func(cv CatalogView) {
		// 1. Missing work / no ref / mismatched workID.
		_, ok := cv.EffectiveEdition(9999, 0)
		equal(t, ok, false)
		_, ok = cv.EffectiveEditionNumeric(9999, 0)
		equal(t, ok, false)
		_, ok = cv.EffectiveEdition(wNoRef.ID, 0)
		equal(t, ok, false)
		_, ok = cv.EffectiveEditionNumeric(wNoRef.ID, 0)
		equal(t, ok, false)
		_, ok = cv.EffectiveEdition(wNoRef.ID, ref.ID) // cross-work mismatch
		equal(t, ok, false)
		_, ok = cv.EffectiveEditionNumeric(wNoRef.ID, ref.ID)
		equal(t, ok, false)

		// Plain edition on work without reference edition still resolves directly.
		gotPlainNoRef, numPlainNoRef := checkParity(cv, "plainNoRef", wNoRef.ID, plainNoRef.ID)
		equal(t, gotPlainNoRef.ID, plainNoRef.ID)
		equal(t, numPlainNoRef.PageCount, uint32(200))
		equal(t, numPlainNoRef.HasCover, false)

		// 2. editionID == 0 resolves to ReferenceEdition.
		gotZero, numZero := checkParity(cv, "zeroFallback", w.ID, 0)
		equal(t, gotZero.ID, ref.ID)
		equal(t, gotZero.Title, ref.Title)
		equal(t, gotZero.ISBN13, ref.ISBN13)
		equal(t, numZero.HasCover, true)
		equal(t, numZero.CoverSHA256, refCover)
		equal(t, numZero.OpenLibraryCoverID, uint32(55555))

		// 3. Delta inherits title, print page count, and cover; NEVER identifiers/audio/publisher/year/abridged/lang/contributors.
		gotDelta, numDelta := checkParity(cv, "deltaInherit", w.ID, deltaInherit.ID)
		equal(t, gotDelta.ID, deltaInherit.ID)
		equal(t, gotDelta.Title, ref.Title)
		equal(t, gotDelta.Format, model.FormatEbook)
		equal(t, gotDelta.PageCount, uint32(412))
		equal(t, gotDelta.CoverSHA256, refCover)
		equal(t, gotDelta.OpenLibraryCoverID, uint32(55555))
		equal(t, numDelta.HasCover, true)
		equal(t, gotDelta.ISBN13, "")
		equal(t, gotDelta.ISBN10, "")
		equal(t, gotDelta.ASIN, "")
		equal(t, gotDelta.OpenLibraryKey, "")
		equal(t, gotDelta.GoodreadsID, "")
		equal(t, gotDelta.AudioSeconds, uint32(0))
		equal(t, gotDelta.Publisher, "")
		equal(t, gotDelta.PublishYear, int16(0))
		equal(t, gotDelta.Abridged, model.AbridgedUnknown)
		equal(t, gotDelta.Language, "")
		equal(t, len(gotDelta.Contributors), 0)

		// 4. Delta with own CoverSHA256 keeps own title/pages/SHA and does NOT inherit ref OpenLibraryCoverID.
		gotOwnSHA, numOwnSHA := checkParity(cv, "deltaOwnSHA", w.ID, deltaOwnSHA.ID)
		equal(t, gotOwnSHA.Title, "Dune Paperback Delta")
		equal(t, gotOwnSHA.PageCount, uint32(688))
		equal(t, gotOwnSHA.CoverSHA256, ownSHA)
		equal(t, gotOwnSHA.OpenLibraryCoverID, uint32(0))
		equal(t, numOwnSHA.HasCover, true)

		// 5. Delta with own OpenLibraryCoverID does NOT inherit ref CoverSHA256.
		gotOwnOL, numOwnOL := checkParity(cv, "deltaOwnOLCover", w.ID, deltaOwnOLCover.ID)
		equal(t, gotOwnOL.Title, ref.Title)
		equal(t, gotOwnOL.PageCount, uint32(412))
		equal(t, gotOwnOL.CoverSHA256, [32]byte{})
		equal(t, gotOwnOL.OpenLibraryCoverID, uint32(77777))
		equal(t, numOwnOL.HasCover, true)

		// 6. Delta audiobook NEVER inherits print PageCount, inherits cover & title when empty.
		gotAudio, numAudio := checkParity(cv, "deltaAudio", w.ID, deltaAudio.ID)
		equal(t, gotAudio.Title, ref.Title)
		equal(t, gotAudio.Format, model.FormatAudiobook)
		equal(t, gotAudio.PageCount, uint32(0))
		equal(t, gotAudio.AudioSeconds, uint32(75600))
		equal(t, gotAudio.Abridged, model.AbridgedYes)
		equal(t, gotAudio.Publisher, "Macmillan Audio")
		equal(t, gotAudio.PublishYear, int16(2007))
		equal(t, gotAudio.Language, "en-US")
		equal(t, len(gotAudio.Contributors), 1)
		equal(t, gotAudio.Contributors[0].Name, "Scott Brick")
		equal(t, gotAudio.CoverSHA256, refCover)
		equal(t, gotAudio.OpenLibraryCoverID, uint32(55555))
		equal(t, numAudio.HasCover, true)

		// 7. Unflagged non-reference edition does NOT inherit from ref.
		gotUnflagged, numUnflagged := checkParity(cv, "unflagged", w.ID, unflagged.ID)
		equal(t, gotUnflagged.Title, "")
		equal(t, gotUnflagged.PageCount, uint32(0))
		equal(t, gotUnflagged.CoverSHA256, [32]byte{})
		equal(t, gotUnflagged.OpenLibraryCoverID, uint32(0))
		equal(t, numUnflagged.HasCover, false)
	})

	// 8. Verify zero heap allocations for fast CatalogView helpers.
	allocs := testing.AllocsPerRun(100, func() {
		s.ViewCatalog(func(cv CatalogView) {
			_ = cv.IsWorkCoverLocked(w.ID)
			_ = cv.ReferenceEditionID(w.ID)
			_ = cv.EditionFlags(deltaInherit.ID)
			_, _ = cv.EffectiveEditionNumeric(w.ID, 0)
			_, _ = cv.EffectiveEditionNumeric(w.ID, deltaInherit.ID)
			_, _ = cv.EffectiveEditionNumeric(w.ID, deltaAudio.ID)
		})
	})
	if allocs != 0 {
		t.Fatalf("CatalogView fast helpers allocated %.2f allocs/run, want 0", allocs)
	}
}

func TestStage4Slice1aVerifyInvariantsDetectsCorruption(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	u := capture(s.CreateUser(model.User{Key: "u1", Handle: "corruptcheck"})).must(t)
	w := capture(s.PutWork(model.Work{Key: "/works/OL7001W", Title: "Check"})).must(t)
	ref := capture(s.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatHardcover, Flags: model.EditionFlagReference})).must(t)
	ub := capture(s.PutUserBook(u.ID, model.UserBook{UserID: u.ID, WorkID: w.ID, EditionID: ref.ID, Status: model.StatusTBR})).must(t)
	rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: ub.ID, UserID: u.ID, WorkID: w.ID, EditionID: ref.ID})).must(t)
	_ = rt

	// Corrupt workSlot.flags unknown bit.
	origWFlags := s.works[w.ID].flags
	s.works[w.ID].flags = 1 << 7
	expect(t, s.VerifyInvariants(), ErrCorrupt)
	s.works[w.ID].flags = origWFlags

	// Corrupt editionSlot.flags (both ref and delta).
	origEFlags := s.editions[ref.ID].flags
	s.editions[ref.ID].flags = model.EditionFlagReference | model.EditionFlagDelta
	expect(t, s.VerifyInvariants(), ErrCorrupt)
	s.editions[ref.ID].flags = origEFlags

	// Corrupt referenceEditionID mismatch.
	s.referenceEditionID[w.ID] = 0
	expect(t, s.VerifyInvariants(), ErrCorrupt)
	s.referenceEditionID[w.ID] = ref.ID

	// Corrupt UserBook.FormatOverride.
	slot := s.libs[u.ID]
	slot.lib.books[1].FormatOverride = model.FormatPaperback + 1
	expect(t, s.VerifyInvariants(), ErrCorrupt)
	slot.lib.books[1].FormatOverride = 0

	// Corrupt ReadThrough.FormatOverride.
	slot.lib.reads[1].FormatOverride = model.FormatPaperback + 1
	expect(t, s.VerifyInvariants(), ErrCorrupt)
	slot.lib.reads[1].FormatOverride = 0

	// Restored state passes cleanly.
	check(t, s.VerifyInvariants())

	// Also verify encoded bytes for a zero-flag Work/Edition are unaffected (sanity check with bytes.Equal).
	wA := model.Work{ID: 1, Key: "/works/OL1W", Title: "A"}
	raw1, err := encode(nil, &wA)
	check(t, err)
	raw2, err := encode(nil, &wA)
	check(t, err)
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("non-deterministic work encoding")
	}
}
