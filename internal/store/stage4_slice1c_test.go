package store

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"

	"hashbooks/internal/model"
)

func TestStage4Slice1cUserLocalWorkAndEditionRoundTripAndIsolation(t *testing.T) {
	dir := t.TempDir()

	// Seed a global v2 catalog containing a locked classic with a reference edition
	// and an immutable isbn_alias so we can verify user-local isolation against it.
	b := capture(NewSeedBuilderV2(dir)).must(t)
	globalClassicID := capture(b.AddWork(model.Work{
		Key:            "/works/OL1001W",
		Title:          "Dune",
		Authors:        []string{"Frank Herbert"},
		Year:           1965,
		Flags:          model.WorkFlagCoverLocked,
		SeedPopularity: 500,
	})).must(t)
	globalOtherID := capture(b.AddWork(model.Work{
		Key:     "/works/OL1002W",
		Title:   "Foundation",
		Authors: []string{"Isaac Asimov"},
		Year:    1951,
	})).must(t)
	globalRefCover := [32]byte{0x11, 0x22, 0x33}
	globalRefEdID := capture(b.AddEdition(model.Edition{
		WorkID:      globalClassicID,
		Title:       "Dune (Reference Hardcover)",
		Format:      model.FormatHardcover,
		ISBN13:      "9780441172719",
		PageCount:   412,
		Publisher:   "Chilton",
		CoverSHA256: globalRefCover,
		Flags:       model.EditionFlagReference,
	})).must(t)
	aliasISBN, ok := model.CanonicalISBN13Uint64("9780553293357")
	equal(t, ok, true)
	check(t, b.AddISBNAlias(aliasISBN, globalOtherID))
	_ = capture(b.Close()).must(t)

	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", Email: "alice@example.com"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", Email: "bob@example.com"})).must(t)

	// 1. Owner existence check & user-local Work validation rules.
	expect(t, capture(s.PutWork(model.Work{Title: "Ghost", OwnerUserID: 999})).err, ErrNotFound)
	expect(t, capture(s.PutWork(model.Work{Title: "BadLock", OwnerUserID: u1.ID, Flags: model.WorkFlagCoverLocked})).err, ErrInvalid)
	expect(t, capture(s.PutWork(model.Work{Title: "BadAlias", OwnerUserID: u1.ID, MergedOLKeys: []string{"/works/OL888W"}})).err, ErrInvalid)

	// 2. Create user-local Work for u1 using the SAME key as globalClassicID (proving key namespace isolation!).
	localWork := capture(s.PutWork(model.Work{
		Key:         "/works/OL1001W",
		Title:       "Alice Private Notebook",
		Authors:     []string{"Alice Private Author"},
		Year:        2026,
		OwnerUserID: u1.ID,
	})).must(t)
	equal(t, localWork.OwnerUserID, u1.ID)

	// User u2 can ALSO create a user-local work with the exact same key without conflict.
	u2LocalWork := capture(s.PutWork(model.Work{
		Key:         "/works/OL1001W",
		Title:       "Bob Private Notebook",
		Authors:     []string{"Bob Private Author"},
		OwnerUserID: u2.ID,
	})).must(t)
	equal(t, u2LocalWork.OwnerUserID, u2.ID)

	// 3. OwnerUserID immutability on Work updates.
	promoteWork := localWork
	promoteWork.OwnerUserID = 0
	expect(t, capture(s.PutWork(promoteWork)).err, ErrInvalid)
	transferWork := localWork
	transferWork.OwnerUserID = u2.ID
	expect(t, capture(s.PutWork(transferWork)).err, ErrInvalid)
	gotGlobal, _ := s.GetWork(globalClassicID)
	privatizeGlobal := gotGlobal
	privatizeGlobal.OwnerUserID = u1.ID
	expect(t, capture(s.PutWork(privatizeGlobal)).err, ErrInvalid)

	// Valid update keeping OwnerUserID unchanged succeeds.
	localWork.Title = "Alice Private Notebook Rev2"
	localWork = capture(s.PutWork(localWork)).must(t)
	equal(t, localWork.OwnerUserID, u1.ID)

	// 4. Work <-> Edition owner rules.
	// User-local work rejects global edition and other-user edition.
	expect(t, capture(s.PutEdition(model.Edition{WorkID: localWork.ID, Format: model.FormatPaperback, OwnerUserID: 0})).err, ErrInvalid)
	expect(t, capture(s.PutEdition(model.Edition{WorkID: localWork.ID, Format: model.FormatPaperback, OwnerUserID: u2.ID})).err, ErrInvalid)
	// Non-existent owner rejected.
	expect(t, capture(s.PutEdition(model.Edition{WorkID: globalClassicID, Format: model.FormatPaperback, OwnerUserID: 999})).err, ErrNotFound)
	// User-local edition on global work MUST NEVER have EditionFlagReference.
	expect(t, capture(s.PutEdition(model.Edition{
		WorkID:      globalClassicID,
		Format:      model.FormatPaperback,
		Flags:       model.EditionFlagReference,
		OwnerUserID: u1.ID,
	})).err, ErrInvalid)
	// User-local edition on user-local work CAN have EditionFlagReference AND can reuse
	// global ISBN / global isbn_alias ISBN without conflict!
	localWorkRefEd := capture(s.PutEdition(model.Edition{
		WorkID:         localWork.ID,
		Title:          "Alice Private Edition",
		Format:         model.FormatHardcover,
		ISBN13:         "9780441172719", // collides with global Dune ref edition, allowed for private!
		ISBN10:         "0553293354",    // collides with global isbn_alias (9780553293357), allowed for private!
		ASIN:           "B000PRIVATE",
		OpenLibraryKey: "/books/OL999M",
		GoodreadsID:    "999888",
		Publisher:      "Self Published",
		PageCount:      250,
		Flags:          model.EditionFlagReference,
		OwnerUserID:    u1.ID,
	})).must(t)
	equal(t, localWorkRefEd.OwnerUserID, u1.ID)

	// User-local EditionFlagDelta with custom cover on a global cover-locked classic succeeds
	// without modifying the global work's ReferenceEdition!
	u1CustomCover := [32]byte{0xaa, 0xbb, 0xcc}
	u1DeltaOnGlobal := capture(s.PutEdition(model.Edition{
		WorkID:      globalClassicID,
		Title:       "", // inherits title from global reference edition
		Format:      model.FormatPaperback,
		ISBN13:      "9780553293357", // same as global isbn_alias for Foundation, allowed for private!
		Publisher:   "Alice Special Press",
		CoverSHA256: u1CustomCover,
		Flags:       model.EditionFlagDelta,
		OwnerUserID: u1.ID,
	})).must(t)
	equal(t, u1DeltaOnGlobal.OwnerUserID, u1.ID)

	// Also create a user-local delta on global classic with custom title (must NOT leak to global search)
	// and empty cover/pages (must inherit from global reference edition).
	u1InheritDelta := capture(s.PutEdition(model.Edition{
		WorkID:      globalClassicID,
		Title:       "SECRET_PRIVATE_EDITION_SUBTITLE",
		Format:      model.FormatEbook,
		Flags:       model.EditionFlagDelta,
		OwnerUserID: u1.ID,
	})).must(t)

	// Edition OwnerUserID immutability.
	promoteEd := u1DeltaOnGlobal
	promoteEd.OwnerUserID = 0
	expect(t, capture(s.PutEdition(promoteEd)).err, ErrInvalid)
	transferEd := u1DeltaOnGlobal
	transferEd.OwnerUserID = u2.ID
	expect(t, capture(s.PutEdition(transferEd)).err, ErrInvalid)
	gotGlobalRef, _ := s.GetEdition(globalRefEdID)
	privatizeEd := gotGlobalRef
	privatizeEd.OwnerUserID = u1.ID
	expect(t, capture(s.PutEdition(privatizeEd)).err, ErrInvalid)

	// 5. Global namespace isolation checks.
	equal(t, len(s.SearchWorks("Alice Private", 10)), 0)
	equal(t, len(s.SearchWorks("SECRET_PRIVATE_EDITION_SUBTITLE", 10)), 0)
	equal(t, len(s.FindWorksByIdentity("Alice Private Notebook Rev2", []string{"Alice Private Author"}, 10)), 0)
	allListed := s.SearchWorks("", 100)
	equal(t, len(allListed), 2) // ONLY globalClassicID and globalOtherID!
	for _, w := range allListed {
		if w.OwnerUserID != 0 {
			t.Fatalf("empty-query SearchWorks leaked user-local work %d", w.ID)
		}
	}
	// Global key lookup returns globalClassicID, NEVER localWork.
	foundByKey, ok := s.FindWorkByKeyOrAlias("/works/OL1001W")
	equal(t, ok, true)
	equal(t, foundByKey.ID, globalClassicID)
	// Global edition lookups never resolve user-local editions.
	if _, ok := s.FindEditionByASIN("B000PRIVATE"); ok {
		t.Fatal("FindEditionByASIN leaked user-local edition")
	}
	if _, ok := s.FindEditionByOpenLibraryKey("/books/OL999M"); ok {
		t.Fatal("FindEditionByOpenLibraryKey leaked user-local edition")
	}
	if _, ok := s.FindEditionByGoodreadsID("999888"); ok {
		t.Fatal("FindEditionByGoodreadsID leaked user-local edition")
	}
	foundByISBN, ok := s.FindEditionByISBN("9780441172719")
	equal(t, ok, true)
	equal(t, foundByISBN.ID, globalRefEdID)
	if _, ok := s.FindEditionByISBN("9780553293357"); ok {
		t.Fatal("FindEditionByISBN leaked user-local edition")
	}

	// 6. Fail-closed unscoped APIs vs owner-aware *ForUser APIs & CatalogView checks.
	verifyCatalogView := func(st *Store) {
		// Unscoped store getters MUST fail closed for private works and private editions!
		if _, ok := st.GetWork(localWork.ID); ok {
			t.Fatal("unscoped GetWork leaked Alice's private work")
		}
		if _, ok := st.GetEdition(localWorkRefEd.ID); ok {
			t.Fatal("unscoped GetEdition leaked Alice's private work edition")
		}
		if _, ok := st.GetEdition(u1DeltaOnGlobal.ID); ok {
			t.Fatal("unscoped GetEdition leaked Alice's private edition on global work")
		}
		equal(t, len(st.ListEditions(localWork.ID)), 0)
		// Unscoped ListEditions on global work returns ONLY global editions (omits Alice's private deltas).
		globalOnlyEds := st.ListEditions(globalClassicID)
		equal(t, len(globalOnlyEds), 1)
		equal(t, globalOnlyEds[0].ID, globalRefEdID)

		// Bob (u2) calling *ForUser MUST NOT see Alice's private work or private editions.
		if _, ok := st.GetWorkForUser(localWork.ID, u2.ID); ok {
			t.Fatal("GetWorkForUser(bob) leaked Alice's private work")
		}
		if _, ok := st.GetWorkForUser(localWork.ID, 0); ok {
			t.Fatal("GetWorkForUser(0) leaked Alice's private work")
		}
		if _, ok := st.GetEditionForUser(u1DeltaOnGlobal.ID, u2.ID); ok {
			t.Fatal("GetEditionForUser(bob) leaked Alice's private edition on global work")
		}
		if _, ok := st.GetEditionForUser(localWorkRefEd.ID, u2.ID); ok {
			t.Fatal("GetEditionForUser(bob) leaked Alice's private work edition")
		}
		equal(t, len(st.ListEditionsForUser(localWork.ID, u2.ID)), 0)
		bobGlobalEds := st.ListEditionsForUser(globalClassicID, u2.ID)
		equal(t, len(bobGlobalEds), 1)
		equal(t, bobGlobalEds[0].ID, globalRefEdID)

		// Alice (u1) calling *ForUser CAN see her private work, her private editions, and global records.
		gotAliceW, ok := st.GetWorkForUser(localWork.ID, u1.ID)
		equal(t, ok, true)
		equal(t, gotAliceW.OwnerUserID, u1.ID)
		equal(t, gotAliceW.Authors, []string{"Alice Private Author"})
		gotAliceEd, ok := st.GetEditionForUser(u1DeltaOnGlobal.ID, u1.ID)
		equal(t, ok, true)
		equal(t, gotAliceEd.OwnerUserID, u1.ID)
		equal(t, len(st.ListEditionsForUser(localWork.ID, u1.ID)), 1)
		equal(t, len(st.ListEditionsForUser(globalClassicID, u1.ID)), 3) // global ref + 2 Alice deltas

		st.ViewCatalog(func(cv CatalogView) {
			equal(t, cv.ReferenceEditionID(globalClassicID), globalRefEdID)
			// Unscoped ReferenceEditionID is global-only; owner-aware sees private ref edition.
			equal(t, cv.ReferenceEditionID(localWork.ID), uint32(0))
			equal(t, cv.ReferenceEditionIDForUser(localWork.ID, u2.ID), uint32(0))
			equal(t, cv.ReferenceEditionIDForUser(localWork.ID, u1.ID), localWorkRefEd.ID)

			// Unscoped CatalogView getters MUST fail closed on private works/editions.
			if _, ok := cv.GetWork(localWork.ID); ok {
				t.Fatal("CatalogView.GetWork leaked private work")
			}
			if _, ok := cv.GetEdition(u1DeltaOnGlobal.ID); ok {
				t.Fatal("CatalogView.GetEdition leaked private edition")
			}
			if _, ok := cv.WorkNumeric(localWork.ID); ok {
				t.Fatal("CatalogView.WorkNumeric leaked private work")
			}
			if _, ok := cv.EditionNumeric(u1DeltaOnGlobal.ID); ok {
				t.Fatal("CatalogView.EditionNumeric leaked private edition")
			}
			equal(t, len(cv.ListEditions(localWork.ID)), 0)
			equal(t, len(cv.ListEditions(globalClassicID)), 1)
			if _, ok := cv.EffectiveEdition(globalClassicID, u1DeltaOnGlobal.ID); ok {
				t.Fatal("unscoped EffectiveEdition leaked private delta edition")
			}
			if _, ok := cv.EffectiveEditionNumeric(globalClassicID, u1DeltaOnGlobal.ID); ok {
				t.Fatal("unscoped EffectiveEditionNumeric leaked private delta edition")
			}

			// Bob via CatalogView *ForUser MUST NOT see Alice's private records.
			if _, ok := cv.GetWorkForUser(localWork.ID, u2.ID); ok {
				t.Fatal("CatalogView.GetWorkForUser(bob) leaked Alice's work")
			}
			if _, ok := cv.GetEditionForUser(u1DeltaOnGlobal.ID, u2.ID); ok {
				t.Fatal("CatalogView.GetEditionForUser(bob) leaked Alice's edition")
			}
			equal(t, len(cv.ListEditionsForUser(globalClassicID, u2.ID)), 1)
			if _, ok := cv.EffectiveEditionForUser(globalClassicID, u1DeltaOnGlobal.ID, u2.ID); ok {
				t.Fatal("CatalogView.EffectiveEditionForUser(bob) leaked Alice's edition")
			}
			if _, ok := cv.EffectiveEditionNumericForUser(globalClassicID, u1DeltaOnGlobal.ID, u2.ID); ok {
				t.Fatal("CatalogView.EffectiveEditionNumericForUser(bob) leaked Alice's edition")
			}

			// Alice via CatalogView *ForUser sees her private work & editions cleanly.
			if got, ok := cv.GetWorkForUser(localWork.ID, u1.ID); !ok || got.ID != localWork.ID {
				t.Fatalf("CatalogView.GetWorkForUser(alice) = (%+v, %v)", got, ok)
			}
			if got, ok := cv.GetEditionForUser(u1DeltaOnGlobal.ID, u1.ID); !ok || got.ID != u1DeltaOnGlobal.ID {
				t.Fatalf("CatalogView.GetEditionForUser(alice) = (%+v, %v)", got, ok)
			}
			equal(t, len(cv.ListEditionsForUser(globalClassicID, u1.ID)), 3)

			equal(t, cv.WorkVisibleTo(globalClassicID, 0), true)
			equal(t, cv.WorkVisibleTo(globalClassicID, u1.ID), true)
			equal(t, cv.WorkVisibleTo(globalClassicID, u2.ID), true)
			equal(t, cv.WorkVisibleTo(localWork.ID, 0), false)
			equal(t, cv.WorkVisibleTo(localWork.ID, u1.ID), true)
			equal(t, cv.WorkVisibleTo(localWork.ID, u2.ID), false)

			equal(t, cv.EditionVisibleTo(globalRefEdID, 0), true)
			equal(t, cv.EditionVisibleTo(globalRefEdID, u2.ID), true)
			equal(t, cv.EditionVisibleTo(localWorkRefEd.ID, 0), false)
			equal(t, cv.EditionVisibleTo(localWorkRefEd.ID, u1.ID), true)
			equal(t, cv.EditionVisibleTo(localWorkRefEd.ID, u2.ID), false)
			equal(t, cv.EditionVisibleTo(u1DeltaOnGlobal.ID, 0), false)
			equal(t, cv.EditionVisibleTo(u1DeltaOnGlobal.ID, u1.ID), true)
			equal(t, cv.EditionVisibleTo(u1DeltaOnGlobal.ID, u2.ID), false)

			// User-local delta with custom cover inherits title & pages from global ref, keeps custom cover.
			effCustom, ok := cv.EffectiveEditionForUser(globalClassicID, u1DeltaOnGlobal.ID, u1.ID)
			equal(t, ok, true)
			equal(t, effCustom.Title, "Dune (Reference Hardcover)")
			equal(t, effCustom.PageCount, uint32(412))
			equal(t, effCustom.CoverSHA256, u1CustomCover)
			equal(t, effCustom.OwnerUserID, u1.ID)

			effCustomNum, ok := cv.EffectiveEditionNumericForUser(globalClassicID, u1DeltaOnGlobal.ID, u1.ID)
			equal(t, ok, true)
			equal(t, effCustomNum.PageCount, uint32(412))
			equal(t, effCustomNum.CoverSHA256, u1CustomCover)

			// User-local delta with empty cover inherits global ref cover & pages.
			effInherit, ok := cv.EffectiveEditionForUser(globalClassicID, u1InheritDelta.ID, u1.ID)
			equal(t, ok, true)
			equal(t, effInherit.Title, "SECRET_PRIVATE_EDITION_SUBTITLE")
			equal(t, effInherit.PageCount, uint32(412))
			equal(t, effInherit.CoverSHA256, globalRefCover)
		})
	}
	verifyCatalogView(s)

	// 7. Tenant isolation on UserBook: u1 can shelve own private work/edition; u2 cannot.
	_ = capture(s.PutUserBook(u1.ID, model.UserBook{
		UserID:    u1.ID,
		WorkID:    localWork.ID,
		EditionID: localWorkRefEd.ID,
		Status:    model.StatusReading,
	})).must(t)
	_ = capture(s.PutUserBook(u1.ID, model.UserBook{
		UserID:    u1.ID,
		WorkID:    globalClassicID,
		EditionID: u1DeltaOnGlobal.ID,
		Status:    model.StatusFinished,
	})).must(t)
	expect(t, capture(s.PutUserBook(u2.ID, model.UserBook{
		UserID: u2.ID,
		WorkID: localWork.ID,
		Status: model.StatusTBR,
	})).err, ErrNotFound)
	expect(t, capture(s.PutUserBook(u2.ID, model.UserBook{
		UserID:    u2.ID,
		WorkID:    globalClassicID,
		EditionID: u1DeltaOnGlobal.ID,
		Status:    model.StatusTBR,
	})).err, ErrNotFound)

	check(t, s.VerifyInvariants())

	// 8. WAL replay round-trip (before Compact).
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, s.VerifyInvariants())
	verifyCatalogView(s)
	equal(t, len(s.SearchWorks("Alice Private", 10)), 0)
	equal(t, len(s.SearchWorks("SECRET_PRIVATE_EDITION_SUBTITLE", 10)), 0)

	// 9. Compact (snapshot v2) + reopen + VerifyBackup + VerifyBackupStructural + Backup.
	check(t, s.Compact())
	backupDir := t.TempDir()
	check(t, s.Backup(backupDir))
	check(t, s.Close())

	if _, err := VerifyBackupStructural(dir); err != nil {
		t.Fatalf("VerifyBackupStructural: %v", err)
	}
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if _, err := VerifyBackup(backupDir); err != nil {
		t.Fatalf("VerifyBackup(backupDir): %v", err)
	}

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()
	check(t, s.VerifyInvariants())
	verifyCatalogView(s)
	equal(t, len(s.SearchWorks("Alice Private", 10)), 0)
	equal(t, len(s.SearchWorks("SECRET_PRIVATE_EDITION_SUBTITLE", 10)), 0)
	gotLocal, ok := s.GetWorkForUser(localWork.ID, u1.ID)
	equal(t, ok, true)
	equal(t, gotLocal.OwnerUserID, u1.ID)
	equal(t, gotLocal.Title, "Alice Private Notebook Rev2")
	equal(t, gotLocal.Authors, []string{"Alice Private Author"})
}

func TestStage4Slice1cCatalogSubmissionsCRUDCapsDedupAndCovers(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", Email: "alice@example.com"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", Email: "bob@example.com"})).must(t)
	gw := capture(s.PutWork(model.Work{Key: "/works/OL2001W", Title: "Public Work"})).must(t)
	ge := capture(s.PutEdition(model.Edition{WorkID: gw.ID, Format: model.FormatHardcover})).must(t)
	u1LocalEd := capture(s.PutEdition(model.Edition{
		WorkID:      gw.ID,
		Format:      model.FormatPaperback,
		CoverSHA256: [32]byte{0xde, 0xad},
		OwnerUserID: u1.ID,
	})).must(t)

	coverSHA := [32]byte{0x01, 0x02, 0x03, 0x04}

	// 1. Create all 5 submission kinds.
	sub1 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionSuggestUpdate,
		Category:    model.SubmissionCatWrongTitleAuthor,
		WorkID:      gw.ID,
		PayloadJSON: `{"note":"fix spelling"}`,
		CreatedAt:   1000,
	})).must(t)
	equal(t, sub1.ID, uint32(1))
	equal(t, sub1.Status, model.SubmissionOpen)

	sub2 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionSubmitCover,
		Category:           model.SubmissionCatWrongCover,
		WorkID:             gw.ID,
		EditionID:          ge.ID,
		PendingCoverSHA256: coverSHA,
		CreatedAt:          1001,
	})).must(t)
	equal(t, sub2.ID, uint32(2))

	sub3 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"title":"Missing Book"}`,
		CreatedAt:   1002,
	})).must(t)
	equal(t, sub3.ID, uint32(3))

	sub4 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewEdition,
		WorkID:      gw.ID,
		EditionID:   u1LocalEd.ID,
		PayloadJSON: `{"publisher":"Indie"}`,
		CreatedAt:   1003,
	})).must(t)
	equal(t, sub4.ID, uint32(4))

	sub5 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionUnverifiedISBNAlias,
		WorkID:      gw.ID,
		PayloadJSON: `{"isbn13":"9780441172719"}`,
		CreatedAt:   1004,
	})).must(t)
	equal(t, sub5.ID, uint32(5))

	// Invalid creations rejected.
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{ID: 99, UserID: u1.ID, Kind: model.SubmissionNewWork})).err, ErrInvalid)
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{UserID: 999, Kind: model.SubmissionNewWork})).err, ErrNotFound)
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{UserID: u2.ID, Kind: model.SubmissionNewEdition, WorkID: gw.ID, EditionID: u1LocalEd.ID})).err, ErrNotFound)
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{UserID: u1.ID, Kind: model.SubmissionSubmitCover, WorkID: gw.ID})).err, ErrInvalid) // missing cover SHA

	// 2. Idempotent duplicate detection.
	lsnBefore := s.LSN()
	dupSub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionSuggestUpdate,
		Category:    model.SubmissionCatWrongTitleAuthor,
		WorkID:      gw.ID,
		PayloadJSON: `{"note":"fix spelling"}`,
		CreatedAt:   9999,
	})).must(t)
	equal(t, dupSub.ID, sub1.ID)
	equal(t, dupSub.CreatedAt, int64(1000))
	equal(t, s.LSN(), lsnBefore) // zero WAL frame written

	// 3. Pending cover ownership checks: strictly tied to server-created active
	// pending cover submissions (SubmitCover, NewWork, NewEdition), NEVER arbitrary Edition.CoverSHA256.
	equal(t, s.UserOwnsPendingCover(u1.ID, coverSHA), true)
	equal(t, s.UserOwnsPendingCover(u1.ID, [32]byte{0xde, 0xad}), false) // arbitrary edition cover does NOT claim pending cover
	equal(t, s.UserOwnsPendingCover(u2.ID, coverSHA), false)
	equal(t, s.UserOwnsPendingCover(u2.ID, [32]byte{0xde, 0xad}), false)
	equal(t, s.UserOwnsPendingCover(0, coverSHA), false)
	equal(t, s.UserOwnsPendingCover(u1.ID, [32]byte{}), false)

	// PendingCoverSHA256 is rejected on SuggestUpdate & UnverifiedISBNAlias.
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionSuggestUpdate,
		WorkID:             gw.ID,
		PendingCoverSHA256: [32]byte{0xaa},
	})).err, ErrInvalid)
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionUnverifiedISBNAlias,
		WorkID:             gw.ID,
		PendingCoverSHA256: [32]byte{0xbb},
	})).err, ErrInvalid)

	// 4. Tenant-enforced WithdrawCatalogSubmission & strict terminal status transitions.
	expect(t, s.WithdrawCatalogSubmission(u2.ID, sub2.ID, 1100), ErrForbidden)
	check(t, s.WithdrawCatalogSubmission(u1.ID, sub2.ID, 1100))
	// Withdrawn cover submission no longer grants cover ownership, and terminal status is immutable!
	equal(t, s.UserOwnsPendingCover(u1.ID, coverSHA), false)
	expect(t, s.UpdateCatalogSubmissionStatus(sub2.ID, model.SubmissionOpen, 1101), ErrInvalid)
	expect(t, s.UpdateCatalogSubmissionStatus(sub2.ID, model.SubmissionApproved, 1102), ErrInvalid)
	expect(t, s.WithdrawCatalogSubmission(u1.ID, sub2.ID, 1103), ErrInvalid)

	// Approve sub1 -> terminal; cannot be withdrawn or reopened.
	expect(t, s.UpdateCatalogSubmissionStatus(sub1.ID, model.SubmissionOpen, 1199), ErrInvalid)
	check(t, s.UpdateCatalogSubmissionStatus(sub1.ID, model.SubmissionApproved, 1200))
	expect(t, s.WithdrawCatalogSubmission(u1.ID, sub1.ID, 1205), ErrInvalid)
	expect(t, s.UpdateCatalogSubmissionStatus(sub1.ID, model.SubmissionRejected, 1206), ErrInvalid)
	expect(t, s.UpdateCatalogSubmissionStatus(sub1.ID, model.SubmissionOpen, 1207), ErrInvalid)

	approvedCoverSHA := [32]byte{0x77, 0x88}
	subCoverApproved := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionSubmitCover,
		WorkID:             gw.ID,
		PendingCoverSHA256: approvedCoverSHA,
		CreatedAt:          1210,
	})).must(t)
	equal(t, s.UserOwnsPendingCover(u1.ID, approvedCoverSHA), true)
	check(t, s.UpdateCatalogSubmissionStatus(subCoverApproved.ID, model.SubmissionApproved, 1215))
	// Strict allowlist: ONLY SubmissionOpen grants pending cover access (Approved/Rejected/Withdrawn all return false).
	equal(t, s.UserOwnsPendingCover(u1.ID, approvedCoverSHA), false)

	rejectedCoverSHA := [32]byte{0x99, 0xaa}
	subCoverRejected := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionSubmitCover,
		WorkID:             gw.ID,
		PendingCoverSHA256: rejectedCoverSHA,
		CreatedAt:          1220,
	})).must(t)
	equal(t, s.UserOwnsPendingCover(u1.ID, rejectedCoverSHA), true)
	check(t, s.UpdateCatalogSubmissionStatus(subCoverRejected.ID, model.SubmissionRejected, 1225))
	equal(t, s.UserOwnsPendingCover(u1.ID, rejectedCoverSHA), false)

	// 5. Separate per-user caps: 50 user submissions (kinds 1..4) vs 200 auto-evidence (kind 5).
	// u2 starts at 0 open submissions.
	for i := range MaxOpenUserSubmissions {
		_ = capture(s.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      u2.ID,
			Kind:        model.SubmissionSuggestUpdate,
			WorkID:      gw.ID,
			PayloadJSON: fmt.Sprintf(`{"idx":%d}`, i),
			CreatedAt:   2000 + int64(i),
		})).must(t)
	}
	// 51st user submission fails with ErrSubmissionLimit.
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"idx":50}`,
		CreatedAt:   2100,
	})).err, ErrSubmissionLimit)
	// Duplicate of an existing open submission STILL returns idempotently even at cap!
	u2Dup := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionSuggestUpdate,
		WorkID:      gw.ID,
		PayloadJSON: `{"idx":0}`,
		CreatedAt:   2101,
	})).must(t)
	equal(t, u2Dup.PayloadJSON, `{"idx":0}`)

	// Meanwhile, auto-evidence (kind 5) has its OWN independent cap of 200!
	for i := range MaxOpenAutoEvidenceSubmissions {
		_ = capture(s.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      u2.ID,
			Kind:        model.SubmissionUnverifiedISBNAlias,
			WorkID:      gw.ID,
			PayloadJSON: fmt.Sprintf(`{"isbn":%d}`, i),
			CreatedAt:   3000 + int64(i),
		})).must(t)
	}
	// 201st auto-evidence submission fails with ErrSubmissionLimit.
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionUnverifiedISBNAlias,
		WorkID:      gw.ID,
		PayloadJSON: `{"isbn":200}`,
		CreatedAt:   3300,
	})).err, ErrSubmissionLimit)

	// Withdrawing one user submission frees a slot.
	u2Subs := s.ListUserCatalogSubmissions(u2.ID)
	equal(t, len(u2Subs), MaxOpenUserSubmissions+MaxOpenAutoEvidenceSubmissions)
	check(t, s.WithdrawCatalogSubmission(u2.ID, u2Subs[0].ID, 3400))
	_ = capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"idx":"after-withdraw"}`,
		CreatedAt:   3401,
	})).must(t)

	// 6. Global ceiling check via test override.
	allBefore := s.ListAllCatalogSubmissions(0)
	s.submissionGlobalLimit = len(allBefore)
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"over":"global"}`,
		CreatedAt:   3500,
	})).err, ErrSubmissionLimit)
	s.submissionGlobalLimit = 0

	// 7. Listing filters & persistence across Compact + reopen.
	openOnly := s.ListAllCatalogSubmissions(model.SubmissionOpen)
	withdrawnOnly := s.ListAllCatalogSubmissions(model.SubmissionWithdrawn)
	approvedOnly := s.ListAllCatalogSubmissions(model.SubmissionApproved)
	rejectedOnly := s.ListAllCatalogSubmissions(model.SubmissionRejected)
	equal(t, len(openOnly)+len(withdrawnOnly)+len(approvedOnly)+len(rejectedOnly), len(allBefore))
	equal(t, len(approvedOnly), 2)
	equal(t, len(rejectedOnly), 1)
	equal(t, len(withdrawnOnly), 2)

	check(t, s.VerifyInvariants())
	check(t, s.Compact())
	check(t, s.Close())

	if _, err := VerifyBackupStructural(dir); err != nil {
		t.Fatalf("VerifyBackupStructural: %v", err)
	}
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}

	s2 := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, s2.Close()) }()
	check(t, s2.VerifyInvariants())
	equal(t, len(s2.ListAllCatalogSubmissions(0)), len(allBefore))
	equal(t, len(s2.ListUserCatalogSubmissions(u1.ID)), 7)
	equal(t, s2.UserOwnsPendingCover(u1.ID, approvedCoverSHA), false)
	equal(t, s2.UserOwnsPendingCover(u1.ID, rejectedCoverSHA), false)
	equal(t, s2.UserOwnsPendingCover(u1.ID, coverSHA), false)

	// Next submission ID continues monotonically after reopen.
	nextSub := capture(s2.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"after":"reopen"}`,
		CreatedAt:   4000,
	})).must(t)
	if nextSub.ID <= allBefore[len(allBefore)-1].ID {
		t.Fatalf("submission ID did not stay monotonic across restart: got %d <= %d", nextSub.ID, allBefore[len(allBefore)-1].ID)
	}
}

func TestStage4Slice1cFlushGroupConflicts(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", Email: "alice@example.com"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob", Email: "bob@example.com"})).must(t)
	u3 := capture(s.CreateUser(model.User{Key: "u3", Handle: "carol", Email: "carol@example.com"})).must(t)
	gw := capture(s.PutWork(model.Work{Key: "/works/OL3001W", Title: "Global Book"})).must(t)

	// 1. Two submissions by DIFFERENT users batch together in a single flushGroup.
	subA := model.CatalogSubmission{UserID: u1.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"u":1}`, CreatedAt: 100, UpdatedAt: 100}
	subB := model.CatalogSubmission{UserID: u2.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"u":2}`, CreatedAt: 100, UpdatedAt: 100}
	rA := &commitReq{op: opCatalogSubmission, record: &subA}
	rB := &commitReq{op: opCatalogSubmission, record: &subB}
	equal(t, s.flushGroup([]*commitReq{rA, rB}), 2)
	check(t, rA.err)
	check(t, rB.err)
	if subA.ID == 0 || subB.ID == 0 || subA.ID == subB.ID {
		t.Fatalf("expected distinct IDs for different-user batch, got %d and %d", subA.ID, subB.ID)
	}

	// 2. Two submissions by the SAME user split cleanly (serializing cap check & dedup).
	// Fill u1 to 49 open user submissions (u1 already has 1).
	for i := 1; i < MaxOpenUserSubmissions-1; i++ {
		_ = capture(s.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      u1.ID,
			Kind:        model.SubmissionNewWork,
			PayloadJSON: fmt.Sprintf(`{"fill":%d}`, i),
			CreatedAt:   100 + int64(i),
		})).must(t)
	}
	sub50 := model.CatalogSubmission{UserID: u1.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"fill":50}`, CreatedAt: 200, UpdatedAt: 200}
	sub51 := model.CatalogSubmission{UserID: u1.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"fill":51}`, CreatedAt: 200, UpdatedAt: 200}
	r50 := &commitReq{op: opCatalogSubmission, record: &sub50}
	r51 := &commitReq{op: opCatalogSubmission, record: &sub51}
	equal(t, s.flushGroup([]*commitReq{r50, r51}), 1)
	check(t, r50.err)
	equal(t, s.flushGroup([]*commitReq{r51}), 1)
	expect(t, r51.err, ErrSubmissionLimit)

	// 3. opCatalogSubmission vs opEraseUser for the SAME user MUST split.
	subErase := model.CatalogSubmission{UserID: u2.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"race":1}`, CreatedAt: 300, UpdatedAt: 300}
	eraseU2 := userErase{user: u2.ID, at: 301}
	reqSub := &commitReq{op: opCatalogSubmission, record: &subErase}
	reqErase := &commitReq{op: opEraseUser, record: &eraseU2}
	equal(t, s.flushGroup([]*commitReq{reqErase, reqSub}), 1)
	check(t, reqErase.err)
	equal(t, s.flushGroup([]*commitReq{reqSub}), 1)
	expect(t, reqSub.err, ErrNotFound)

	// 4. User-local opPrivateWork and opPrivateEdition vs opEraseUser for the SAME user MUST split.
	localW := model.Work{Title: "Race Local Work", OwnerUserID: u3.ID}
	eraseU3 := userErase{user: u3.ID, at: 400}
	reqW := &commitReq{op: opPrivateWork, record: &localW}
	reqErase3 := &commitReq{op: opEraseUser, record: &eraseU3}
	equal(t, s.flushGroup([]*commitReq{reqErase3, reqW}), 1)
	check(t, reqErase3.err)
	equal(t, s.flushGroup([]*commitReq{reqW}), 1)
	expect(t, reqW.err, ErrNotFound)

	// User-local opPrivateEdition vs opEraseUser for the SAME user MUST split.
	u4 := capture(s.CreateUser(model.User{Key: "u4", Handle: "dave", Email: "dave@example.com"})).must(t)
	localEd := model.Edition{WorkID: gw.ID, Format: model.FormatEbook, OwnerUserID: u4.ID}
	eraseU4 := userErase{user: u4.ID, at: 500}
	reqEd := &commitReq{op: opPrivateEdition, record: &localEd}
	reqErase4 := &commitReq{op: opEraseUser, record: &eraseU4}
	equal(t, s.flushGroup([]*commitReq{reqErase4, reqEd}), 1)
	check(t, reqErase4.err)
	equal(t, s.flushGroup([]*commitReq{reqEd}), 1)
	expect(t, reqEd.err, ErrNotFound)

	// 5. Concurrent global opWork + private opPrivateWork in the SAME flushGroup share allocation bucket (distinct IDs!).
	u5 := capture(s.CreateUser(model.User{Key: "u5", Handle: "eve", Email: "eve@example.com"})).must(t)
	gwBatch := model.Work{Key: "/works/OL3099W", Title: "Global Batch"}
	pwBatch := model.Work{Title: "Private Batch", OwnerUserID: u5.ID}
	reqGW := &commitReq{op: opWork, record: &gwBatch}
	reqPW := &commitReq{op: opPrivateWork, record: &pwBatch}
	equal(t, s.flushGroup([]*commitReq{reqGW, reqPW}), 2)
	check(t, reqGW.err)
	check(t, reqPW.err)
	if gwBatch.ID == 0 || pwBatch.ID == 0 || gwBatch.ID == pwBatch.ID {
		t.Fatalf("expected distinct work IDs for global+private batch, got %d and %d", gwBatch.ID, pwBatch.ID)
	}

	check(t, s.VerifyInvariants())
}

func TestStage4Slice1cGDPRErasureBarrierAndRawSnapshotAudit(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "eraseduser", Email: "erased@example.com"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "keptuser", Email: "kept@example.com"})).must(t)

	globalW := capture(s.PutWork(model.Work{Key: "/works/OL4001W", Title: "Shared Classic"})).must(t)
	globalEd := capture(s.PutEdition(model.Edition{WorkID: globalW.ID, Format: model.FormatHardcover, Flags: model.EditionFlagReference})).must(t)

	// User 1 creates private work, work meta, private editions (on both private work and global work),
	// library records, and catalog submissions with secret strings & pending cover SHA.
	u1Work := capture(s.PutWork(model.Work{
		Key:         "PRIVATE_KEY_SECRET",
		Title:       "PRIVATE_DIARY_TITLE",
		Authors:     []string{"PRIVATE_DIARY_AUTHOR"},
		Year:        2025,
		OwnerUserID: u1.ID,
	})).must(t)
	check(t, s.PutWorkMeta(model.WorkMeta{
		WorkID:      u1Work.ID,
		Subtitle:    "PRIVATE_SUBTITLE_SECRET",
		Description: "PRIVATE_DESC_SECRET",
		SeriesName:  "PRIVATE_SERIES_SECRET",
	}))
	u1EdCover := [32]byte{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x50}
	u1WorkEd := capture(s.PutEdition(model.Edition{
		WorkID:      u1Work.ID,
		Title:       "PRIVATE_ED_TITLE",
		Format:      model.FormatPaperback,
		Publisher:   "PRIVATE_PUBLISHER",
		Language:    "en",
		CoverSHA256: u1EdCover,
		Flags:       model.EditionFlagReference,
		OwnerUserID: u1.ID,
	})).must(t)
	u1GlobalDelta := capture(s.PutEdition(model.Edition{
		WorkID:      globalW.ID,
		Title:       "PRIVATE_GLOBAL_DELTA_TITLE",
		Format:      model.FormatEbook,
		Publisher:   "PRIVATE_GLOBAL_DELTA_PUB",
		Flags:       model.EditionFlagDelta,
		OwnerUserID: u1.ID,
	})).must(t)
	u1Book := capture(s.PutUserBook(u1.ID, model.UserBook{
		UserID:    u1.ID,
		WorkID:    u1Work.ID,
		EditionID: u1WorkEd.ID,
		Status:    model.StatusReading,
	})).must(t)
	_ = capture(s.PutReadThrough(u1.ID, model.ReadThrough{
		UserBookID: u1Book.ID,
		UserID:     u1.ID,
		WorkID:     u1Work.ID,
		EditionID:  u1WorkEd.ID,
		Outcome:    model.OutcomeInProgress,
	})).must(t)

	pendingCoverSHA := [32]byte{0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70}
	u1Sub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             u1.ID,
		Kind:               model.SubmissionSubmitCover,
		Category:           model.SubmissionCatWrongCover,
		WorkID:             globalW.ID,
		PayloadJSON:        `{"note":"PRIVATE_NOTE_SECRET"}`,
		PendingCoverSHA256: pendingCoverSHA,
		CreatedAt:          1000,
	})).must(t)

	// User 2 creates records that MUST survive u1's erasure untouched.
	u2Work := capture(s.PutWork(model.Work{
		Title:       "USER2_KEPT_WORK",
		Authors:     []string{"User Two"},
		OwnerUserID: u2.ID,
	})).must(t)
	u2Ed := capture(s.PutEdition(model.Edition{
		WorkID:      u2Work.ID,
		Format:      model.FormatPaperback,
		Publisher:   "USER2_KEPT_PUB",
		OwnerUserID: u2.ID,
	})).must(t)
	_ = capture(s.PutUserBook(u2.ID, model.UserBook{
		UserID:    u2.ID,
		WorkID:    u2Work.ID,
		EditionID: u2Ed.ID,
		Status:    model.StatusTBR,
	})).must(t)
	u2Sub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionSuggestUpdate,
		WorkID:      globalW.ID,
		PayloadJSON: `{"note":"USER2_KEPT_SUB"}`,
		CreatedAt:   1005,
	})).must(t)

	// Pre-erasure Compact creates a snapshot.bin containing u1's secrets (to test
	// that post-erasure Compact removes snapshot.prev.bin via erasure.barrier!).
	check(t, s.Compact())

	// Atomically erase u1.
	check(t, s.EraseUser(u1.ID, 2000))

	// Immediate post-erasure checks.
	if _, ok := s.GetWorkForUser(u1Work.ID, u1.ID); ok {
		t.Fatal("erased user's work still visible via GetWorkForUser")
	}
	if _, ok := s.GetEditionForUser(u1WorkEd.ID, u1.ID); ok {
		t.Fatal("erased user's edition still visible via GetEditionForUser")
	}
	if _, ok := s.GetEditionForUser(u1GlobalDelta.ID, u1.ID); ok {
		t.Fatal("erased user's delta edition on global work still visible via GetEditionForUser")
	}
	if _, ok := s.GetWorkMetaForUser(u1Work.ID, u1.ID); ok {
		t.Fatal("erased user's work meta still visible via GetWorkMetaForUser")
	}
	// Verify private author NEVER entered global authorText arena and zero private work/edition text lingers in memory!
	s.catalogMu.RLock()
	if bytes.Contains(s.authorText, []byte("PRIVATE_DIARY_AUTHOR")) {
		s.catalogMu.RUnlock()
		t.Fatal("private work author leaked into global s.authorText arena")
	}
	if bytes.Contains(s.workText, []byte("PRIVATE_DIARY_TITLE")) || bytes.Contains(s.workText, []byte("PRIVATE_KEY_SECRET")) {
		s.catalogMu.RUnlock()
		t.Fatal("erased user work text lingered in in-memory s.workText")
	}
	if bytes.Contains(s.editionText, []byte("PRIVATE_PUBLISHER")) || bytes.Contains(s.editionText, []byte("PRIVATE_GLOBAL_DELTA_PUB")) {
		s.catalogMu.RUnlock()
		t.Fatal("erased user edition text lingered in in-memory s.editionText")
	}
	s.catalogMu.RUnlock()
	globalEds := s.ListEditions(globalW.ID)
	equal(t, len(globalEds), 1)
	equal(t, globalEds[0].ID, globalEd.ID)
	equal(t, len(s.ListUserCatalogSubmissions(u1.ID)), 0)
	equal(t, len(s.ListAllCatalogSubmissions(0)), 1)
	equal(t, s.UserOwnsPendingCover(u1.ID, pendingCoverSHA), false)
	equal(t, s.UserOwnsPendingCover(u1.ID, u1EdCover), false)

	// Live mutations targeting erased u1 or u1's scrubbed work MUST be rejected.
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"x":1}`,
		CreatedAt:   2010,
	})).err, ErrNotFound)
	expect(t, s.UpdateCatalogSubmissionStatus(u1Sub.ID, model.SubmissionApproved, 2011), ErrNotFound)
	expect(t, s.WithdrawCatalogSubmission(u1.ID, u1Sub.ID, 2012), ErrNotFound)
	expect(t, capture(s.PutWork(model.Work{Title: "Post Erase Work", OwnerUserID: u1.ID})).err, ErrNotFound)
	expect(t, capture(s.PutEdition(model.Edition{WorkID: globalW.ID, Format: model.FormatEbook, OwnerUserID: u1.ID})).err, ErrNotFound)
	expect(t, s.PutWorkMeta(model.WorkMeta{WorkID: u1Work.ID, Subtitle: "Post Erase Meta"}), ErrNotFound)
	expect(t, s.PutClassification(u1Work.ID, model.Classification{Source: model.ClassificationCurated}), ErrNotFound)

	check(t, s.VerifyInvariants())

	// Compact -> removes snapshot.prev.bin (erasure barrier) and scrubs all u1 secrets from disk.
	check(t, s.Compact())
	if _, err := os.Stat(filepath.Join(dir, "snapshot.prev.bin")); !os.IsNotExist(err) {
		t.Fatalf("expected pre-erasure snapshot.prev.bin to be deleted, stat err=%v", err)
	}
	check(t, s.Close())

	// Raw byte audit on snapshot.bin and wal.log: ZERO traces of u1's private data!
	snapBytes := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	walBytes := capture(os.ReadFile(filepath.Join(dir, "wal.log"))).must(t)
	equal(t, len(walBytes), 0)
	forbidden := [][]byte{
		[]byte("PRIVATE_KEY_SECRET"),
		[]byte("PRIVATE_DIARY_TITLE"),
		[]byte("PRIVATE_DIARY_AUTHOR"),
		[]byte("PRIVATE_SUBTITLE_SECRET"),
		[]byte("PRIVATE_DESC_SECRET"),
		[]byte("PRIVATE_SERIES_SECRET"),
		[]byte("PRIVATE_ED_TITLE"),
		[]byte("PRIVATE_PUBLISHER"),
		[]byte("PRIVATE_GLOBAL_DELTA_TITLE"),
		[]byte("PRIVATE_GLOBAL_DELTA_PUB"),
		[]byte("PRIVATE_NOTE_SECRET"),
		pendingCoverSHA[:],
		u1EdCover[:],
	}
	for _, needle := range forbidden {
		if bytes.Contains(snapBytes, needle) {
			t.Fatalf("compacted snapshot.bin still contains erased user data %q", needle)
		}
	}

	// VerifyBackupStructural, VerifyBackup, InspectDir, SalvageDir, and Open all pass!
	if _, err := VerifyBackupStructural(dir); err != nil {
		t.Fatalf("VerifyBackupStructural after erasure+compact: %v", err)
	}
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup after erasure+compact: %v", err)
	}
	rep := capture(InspectDir(dir)).must(t)
	equal(t, rep.SnapshotValid, true)

	salvageDest := t.TempDir()
	salvageRep := capture(SalvageDir(dir, salvageDest)).must(t)
	equal(t, salvageRep.UsedPrevSnapshot, false)
	if _, err := VerifyBackup(salvageDest); err != nil {
		t.Fatalf("VerifyBackup(salvageDest): %v", err)
	}

	sReopen := capture(Open(dir, Options{DisableSync: true})).must(t)
	check(t, sReopen.VerifyInvariants())
	// u2's data survived intact (and unscoped GetWork/GetEdition still fail closed on u2's private records)!
	if _, ok := sReopen.GetWork(u2Work.ID); ok {
		t.Fatal("unscoped GetWork leaked u2's private work after reopen")
	}
	if _, ok := sReopen.GetEdition(u2Ed.ID); ok {
		t.Fatal("unscoped GetEdition leaked u2's private edition after reopen")
	}
	gotU2Work, ok := sReopen.GetWorkForUser(u2Work.ID, u2.ID)
	equal(t, ok, true)
	equal(t, gotU2Work.Title, "USER2_KEPT_WORK")
	equal(t, gotU2Work.OwnerUserID, u2.ID)
	equal(t, gotU2Work.Authors, []string{"User Two"})
	gotU2Ed, ok := sReopen.GetEditionForUser(u2Ed.ID, u2.ID)
	equal(t, ok, true)
	equal(t, gotU2Ed.Publisher, "USER2_KEPT_PUB")
	u2Subs := sReopen.ListUserCatalogSubmissions(u2.ID)
	equal(t, len(u2Subs), 1)
	equal(t, u2Subs[0].ID, u2Sub.ID)
	// Erased u1's IDs remain scrubbed & invisible.
	if _, ok := sReopen.GetWorkForUser(u1Work.ID, u1.ID); ok {
		t.Fatal("reopened store resurrected erased user work")
	}
	if _, ok := sReopen.GetEditionForUser(u1WorkEd.ID, u1.ID); ok {
		t.Fatal("reopened store resurrected erased user edition")
	}
	reopenLSN := sReopen.LSN()
	check(t, sReopen.Close())

	// Forged WAL replay after erasure MUST fail closed with ErrCorrupt for all 4 record types!
	forgedCases := []struct {
		name string
		op   byte
		rec  any
	}{
		{
			name: "opCatalogSubmission_for_erased_user",
			op:   opCatalogSubmission,
			rec: &model.CatalogSubmission{
				ID:          99,
				UserID:      u1.ID,
				Kind:        model.SubmissionNewWork,
				Status:      model.SubmissionOpen,
				PayloadJSON: `{"forged":1}`,
				CreatedAt:   3000,
				UpdatedAt:   3000,
			},
		},
		{
			name: "opCatalogSubmissionStatus_for_erased_submission",
			op:   opCatalogSubmissionStatus,
			rec: &catalogSubmissionStatusUpdate{
				id:        u1Sub.ID,
				status:    model.SubmissionApproved,
				updatedAt: 3000,
			},
		},
		{
			name: "opPrivateWork_user_local_for_erased_user",
			op:   opPrivateWork,
			rec: &model.Work{
				ID:          u2Work.ID + 1,
				Title:       "Forged Local Work",
				OwnerUserID: u1.ID,
			},
		},
		{
			name: "opPrivateEdition_user_local_for_erased_user",
			op:   opPrivateEdition,
			rec: &model.Edition{
				ID:          u2Ed.ID + 1,
				WorkID:      globalW.ID,
				Format:      model.FormatEbook,
				OwnerUserID: u1.ID,
			},
		},
		{
			name: "opWorkMeta_for_scrubbed_work",
			op:   opWorkMeta,
			rec: &model.WorkMeta{
				WorkID:   u1Work.ID,
				Subtitle: "Forged Meta",
			},
		},
		{
			name: "opClassification_for_scrubbed_work",
			op:   opClassification,
			rec: &classificationRecord{
				WorkID:         u1Work.ID,
				Classification: model.Classification{Source: model.ClassificationCurated},
			},
		},
	}
	for _, tc := range forgedCases {
		t.Run(tc.name, func(t *testing.T) {
			copyDir := t.TempDir()
			copyStoreDir(t, dir, copyDir)
			frame := capture(encodeFrame(nil, tc.op, tc.rec, reopenLSN)).must(t)
			check(t, os.WriteFile(filepath.Join(copyDir, "wal.log"), frame, 0600))
			expect(t, capture(Open(copyDir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(copyDir)).err, ErrCorrupt)
		})
	}
}

func TestStage4Slice1cOpcodeAllowlistMatrix(t *testing.T) {
	// 1. Direct allowlist predicate matrix (39..42).
	equal(t, validOp(opCatalogSubmission), true)
	equal(t, validOp(opCatalogSubmissionStatus), true)
	equal(t, validOp(opPrivateWork), true)
	equal(t, validOp(opPrivateEdition), true)
	equal(t, validSnapshotOp(opCatalogSubmission), false)
	equal(t, validSnapshotOp(opCatalogSubmissionStatus), false)
	equal(t, validSnapshotOp(opPrivateWork), false)
	equal(t, validSnapshotOp(opPrivateEdition), false)
	equal(t, validSnapshotOpV2(opCatalogSubmission), true)
	equal(t, validSnapshotOpV2(opCatalogSubmissionStatus), false)
	equal(t, validSnapshotOpV2(opPrivateWork), true)
	equal(t, validSnapshotOpV2(opPrivateEdition), true)
	equal(t, validBatchSubOp(opCatalogSubmission), false)
	equal(t, validBatchSubOp(opCatalogSubmissionStatus), false)
	equal(t, validBatchSubOp(opPrivateWork), false)
	equal(t, validBatchSubOp(opPrivateEdition), false)

	// Legacy opWork/opEdition MUST refuse to encode OwnerUserID != 0.
	expect(t, capture(encodeOp(nil, opWork, &model.Work{ID: 1, Title: "X", OwnerUserID: 1})).err, ErrInvalid)
	expect(t, capture(encodeOp(nil, opEdition, &model.Edition{ID: 1, WorkID: 1, OwnerUserID: 1})).err, ErrInvalid)

	// 2. Reject 39..42 inside raw opBatch WAL frames.
	for _, op := range []byte{opCatalogSubmission, opCatalogSubmissionStatus, opPrivateWork, opPrivateEdition} {
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
		check(t, s.Compact())
		lsn := s.LSN()
		check(t, s.Close())

		var subPayload []byte
		switch op {
		case opCatalogSubmission:
			subPayload = capture(encode(nil, &model.CatalogSubmission{
				ID: 1, UserID: u.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, CreatedAt: 10, UpdatedAt: 10,
			})).must(t)
		case opCatalogSubmissionStatus:
			subPayload = capture(encode(nil, &catalogSubmissionStatusUpdate{id: 1, status: model.SubmissionApproved, updatedAt: 11})).must(t)
		case opPrivateWork:
			subPayload = capture(encodeOp(nil, opPrivateWork, &model.Work{ID: 1, Title: "Bad", OwnerUserID: u.ID})).must(t)
		case opPrivateEdition:
			subPayload = capture(encodeOp(nil, opPrivateEdition, &model.Edition{ID: 1, WorkID: 1, OwnerUserID: u.ID})).must(t)
		}
		var batchBody []byte
		batchBody = append(batchBody, 1) // 1 sub-op
		batchBody = append(batchBody, op)
		batchBody = append(batchBody, encodeUvarintBytes(uint64(len(subPayload)))...)
		batchBody = append(batchBody, subPayload...)

		rawFrame := buildRawWALFrame(opBatch, lsn+1, batchBody)
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), rawFrame, 0600))
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	}

	// 3. Reject 40 inside PZS1 v2 snapshot.
	baseSnap, gens, _, _ := loadGoldenV2Gens(t)
	baseHdr, baseRecs, _ := parseSnapshotV2Raw(t, baseSnap)
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		p40 := capture(encode(nil, &catalogSubmissionStatusUpdate{id: 1, status: model.SubmissionApproved, updatedAt: 10})).must(t)
		ui := findFirstRec(recs, recUserGen)
		recs = append(recs[:ui], append([]rawRecord{{op: opCatalogSubmissionStatus, payload: p40}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}

	// 4. Reject 39..42 inside PZU1 user generation files.
	d1 := gens[1]
	baseU1 := capture(os.ReadFile(userGenPath(goldenV2Dir, 1, d1.gen))).must(t)
	baseU1Hdr, baseU1Recs, _ := parseUserFileV1Raw(t, baseU1)
	for _, op := range []byte{opCatalogSubmission, opCatalogSubmissionStatus, opPrivateWork, opPrivateEdition} {
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseU1Recs)
		recs = append(recs, rawRecord{op: op, payload: []byte{1, 1, 1}})
		updateManifestForUserFile(t, dir, 1, d1.gen, buildUserFileV1Raw(baseU1Hdr, recs), false)
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	}

	// 5. Reject PZS1 v2 snapshot with opPrivateWork referencing unknown user ID, and duplicate tag 17/20!
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		wi := findFirstRec(recs, opWork)
		recs[wi].op = opPrivateWork
		tlvs := parseTLVs(t, recs[wi].payload)
		tlvs = setTLV(tlvs, 17, encodeUvarintBytes(999)) // nonexistent OwnerUserID
		recs[wi].payload = buildTLVs(tlvs)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}
	// Duplicate tag 17 on opPrivateWork (snapshot v2 + WAL) MUST be rejected by fieldsUnique.
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		wi := findFirstRec(recs, opWork)
		recs[wi].op = opPrivateWork
		p := capture(encodeOp(nil, opPrivateWork, &model.Work{ID: 1, Title: "DupOwner", OwnerUserID: 1})).must(t)
		p = append(p, 17, 1, 0) // duplicate tag 17 attempting to overwrite OwnerUserID to 0!
		recs[wi].payload = p
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}
	// Duplicate tag 20 on opPrivateEdition (snapshot v2 + WAL) MUST be rejected by fieldsUnique.
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		ei := findFirstRec(recs, opEdition)
		recs[ei].op = opPrivateEdition
		p := capture(encodeOp(nil, opPrivateEdition, &model.Edition{ID: 1, WorkID: 1, Format: model.FormatPaperback, OwnerUserID: 1})).must(t)
		p = append(p, 20, 1, 0) // duplicate tag 20 attempting to overwrite OwnerUserID to 0!
		recs[ei].payload = p
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}
	// WAL duplicate tag 17 on opPrivateWork and tag 20 on opPrivateEdition rejected!
	{
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
		gw := capture(s.PutWork(model.Work{Key: "/works/OL91W", Title: "Base"})).must(t)
		check(t, s.Compact())
		lsn := s.LSN()
		check(t, s.Close())

		pW := capture(encodeOp(nil, opPrivateWork, &model.Work{ID: gw.ID + 1, Title: "W", OwnerUserID: u.ID})).must(t)
		pW = append(pW, 17, 1, 0)
		dW := t.TempDir()
		copyStoreDir(t, dir, dW)
		check(t, os.WriteFile(filepath.Join(dW, "wal.log"), buildRawWALFrame(opPrivateWork, lsn+1, pW), 0600))
		expect(t, capture(Open(dW, Options{DisableSync: true})).err, ErrCorrupt)

		pE := capture(encodeOp(nil, opPrivateEdition, &model.Edition{ID: 1, WorkID: gw.ID, OwnerUserID: u.ID})).must(t)
		pE = append(pE, 20, 1, 0)
		dE := t.TempDir()
		copyStoreDir(t, dir, dE)
		check(t, os.WriteFile(filepath.Join(dE, "wal.log"), buildRawWALFrame(opPrivateEdition, lsn+1, pE), 0600))
		expect(t, capture(Open(dE, Options{DisableSync: true})).err, ErrCorrupt)
	}

	// 6. Reject PZS1 v2 snapshot with opCatalogSubmission ID >= nextSubmissionID,
	// submission before opUser (unified check in Open + VerifyBackupStructural), and duplicate open submissions!
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		gi := findFirstRec(recs, recGlobalSeq)
		tlvs := parseTLVs(t, recs[gi].payload)
		tlvs = setTLV(tlvs, 11, encodeUvarintBytes(2)) // nextSubmissionID = 2
		recs[gi].payload = buildTLVs(tlvs)
		subPayload := capture(encode(nil, &model.CatalogSubmission{
			ID: 2, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, CreatedAt: 10, UpdatedAt: 10,
		})).must(t)
		ui := findFirstRec(recs, recUserGen)
		recs = append(recs[:ui], append([]rawRecord{{op: opCatalogSubmission, payload: subPayload}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}
	// Submission placed BEFORE opUser MUST fail both VerifyBackupStructural and Open.
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		subPayload := capture(encode(nil, &model.CatalogSubmission{
			ID: 1, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, CreatedAt: 10, UpdatedAt: 10,
		})).must(t)
		ui := findFirstRec(recs, opUser)
		recs = append(recs[:ui], append([]rawRecord{{op: opCatalogSubmission, payload: subPayload}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}
	// Duplicate open submissions in snapshot v2 MUST fail Open() via verifyCatalogSubmissionsLocked!
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		sub1 := capture(encode(nil, &model.CatalogSubmission{
			ID: 1, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"dup":1}`, CreatedAt: 10, UpdatedAt: 10,
		})).must(t)
		sub2 := capture(encode(nil, &model.CatalogSubmission{
			ID: 2, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"dup":1}`, CreatedAt: 11, UpdatedAt: 11,
		})).must(t)
		ui := findFirstRec(recs, recUserGen)
		recs = append(recs[:ui], append([]rawRecord{{op: opCatalogSubmission, payload: sub1}, {op: opCatalogSubmission, payload: sub2}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	}

	// 7. Reject PZS1 v1 snapshot containing opcodes 39..42.
	for _, op := range []byte{opCatalogSubmission, opCatalogSubmissionStatus, opPrivateWork, opPrivateEdition} {
		dir := t.TempDir()
		v1Snap := capture(os.ReadFile(filepath.Join("testdata", "v1_golden", "snapshot.bin"))).must(t)
		body := append([]byte(nil), v1Snap[:len(v1Snap)-crcSize]...)
		var rh [recHeader]byte
		rh[0] = op
		byteOrder.PutUint32(rh[1:], 3)
		body = append(body, rh[:]...)
		body = append(body, 1, 1, 1)
		body = byteOrder.AppendUint32(body, crc32.ChecksumIEEE(body))
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), body, 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}

	// 8. Reject duplicate TLV tags inside opCatalogSubmission in snapshot v2.
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		recs := cloneRecs(baseRecs)
		subPayload := capture(encode(nil, &model.CatalogSubmission{
			ID: 1, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, CreatedAt: 10, UpdatedAt: 10,
		})).must(t)
		subPayload = append(subPayload, 1, 1, 1)
		ui := findFirstRec(recs, recUserGen)
		recs = append(recs[:ui], append([]rawRecord{{op: opCatalogSubmission, payload: subPayload}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(baseHdr, recs), 0600))
		expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
	}

	// 9. Reject forged opCatalogSubmission WAL frames violating WAL creation invariants
	// (non-open status, duplicate open key, non-monotonic ID, and over-cap open count).
	{
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		u := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
		s1 := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
			UserID: u.ID, Kind: model.SubmissionNewWork, PayloadJSON: `{"orig":1}`, CreatedAt: 10,
		})).must(t)
		check(t, s.Compact())
		lsn := s.LSN()
		check(t, s.Close())

		walForge := []struct {
			name string
			sub  model.CatalogSubmission
		}{
			{"non_open_status", model.CatalogSubmission{ID: s1.ID + 1, UserID: u.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionApproved, PayloadJSON: `{"x":1}`, CreatedAt: 20, UpdatedAt: 20}},
			{"duplicate_open_key", model.CatalogSubmission{ID: s1.ID + 1, UserID: u.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"orig":1}`, CreatedAt: 20, UpdatedAt: 20}},
			{"non_monotonic_id", model.CatalogSubmission{ID: s1.ID, UserID: u.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"x":2}`, CreatedAt: 20, UpdatedAt: 20}},
		}
		for _, tc := range walForge {
			t.Run("wal_submission_"+tc.name, func(t *testing.T) {
				d := t.TempDir()
				copyStoreDir(t, dir, d)
				frame := capture(encodeFrame(nil, opCatalogSubmission, &tc.sub, lsn)).must(t)
				check(t, os.WriteFile(filepath.Join(d, "wal.log"), frame, 0600))
				expect(t, capture(Open(d, Options{DisableSync: true})).err, ErrCorrupt)
				expect(t, capture(VerifyBackup(d)).err, ErrCorrupt)
			})
		}

		// Over-cap open count in WAL replay rejected with ErrCorrupt.
		capDir := t.TempDir()
		sCap := capture(Open(capDir, Options{DisableSync: true})).must(t)
		uc := capture(sCap.CreateUser(model.User{Key: "uc", Handle: "capper"})).must(t)
		for i := range MaxOpenUserSubmissions {
			_ = capture(sCap.CreateCatalogSubmission(model.CatalogSubmission{
				UserID: uc.ID, Kind: model.SubmissionNewWork, PayloadJSON: fmt.Sprintf(`{"i":%d}`, i), CreatedAt: 100 + int64(i),
			})).must(t)
		}
		check(t, sCap.Compact())
		capLSN := sCap.LSN()
		nextID := sCap.nextSubmissionID
		check(t, sCap.Close())
		overFrame := capture(encodeFrame(nil, opCatalogSubmission, &model.CatalogSubmission{
			ID: nextID, UserID: uc.ID, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen, PayloadJSON: `{"i":50}`, CreatedAt: 999, UpdatedAt: 999,
		}, capLSN)).must(t)
		check(t, os.WriteFile(filepath.Join(capDir, "wal.log"), overFrame, 0600))
		expect(t, capture(Open(capDir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(capDir)).err, ErrCorrupt)
	}

	// 10. Backwards compatibility: v2 snapshot omitting tag 11 (nextSubmissionID) in recGlobalSeq
	// opens cleanly and defaults nextSubmissionID to 1 (or max(existing)+1).
	{
		dir := t.TempDir()
		copyStoreDir(t, goldenV2Dir, dir)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		sub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      1,
			Kind:        model.SubmissionNewWork,
			PayloadJSON: `{"legacy_v2":"ok"}`,
			CreatedAt:   100,
		})).must(t)
		equal(t, sub.ID, uint32(1))
		check(t, s.VerifyInvariants())
		check(t, s.Close())
	}
}

func TestStage4Slice1cConcurrentSubmitAndEraseRace(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: false})).must(t)
	defer func() { check(t, s.Close()) }()

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "racer1"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "racer2"})).must(t)
	gw := capture(s.PutWork(model.Work{Key: "/works/OL5001W", Title: "Shared"})).must(t)
	sha := [32]byte{0x55, 0x66}

	errCh := make(chan error, 8)
	// Concurrent identical submissions by u1 should deduplicate cleanly in group-commit mode.
	for range 4 {
		go func() {
			_, err := s.CreateCatalogSubmission(model.CatalogSubmission{
				UserID:             u1.ID,
				Kind:               model.SubmissionSubmitCover,
				WorkID:             gw.ID,
				PendingCoverSHA256: sha,
				PayloadJSON:        `{"same":true}`,
				CreatedAt:          500,
			})
			errCh <- err
		}()
	}
	for range 4 {
		check(t, <-errCh)
	}
	equal(t, len(s.ListUserCatalogSubmissions(u1.ID)), 1)

	// Concurrent user-local writes + cover ownership reads + EraseUser on u2 must be race-free.
	done := make(chan struct{}, 3)
	go func() {
		defer func() { done <- struct{}{} }()
		for i := range 10 {
			_, _ = s.PutWork(model.Work{Title: fmt.Sprintf("Race %d", i), OwnerUserID: u2.ID})
			_, _ = s.CreateCatalogSubmission(model.CatalogSubmission{
				UserID:      u2.ID,
				Kind:        model.SubmissionNewWork,
				PayloadJSON: fmt.Sprintf(`{"r":%d}`, i),
				CreatedAt:   600 + int64(i),
			})
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		for range 20 {
			_ = s.UserOwnsPendingCover(u2.ID, sha)
			s.ViewCatalog(func(cv CatalogView) {
				_ = cv.WorkVisibleTo(gw.ID, u2.ID)
			})
		}
	}()
	eraseErrCh := make(chan error, 1)
	go func() {
		defer func() { done <- struct{}{} }()
		eraseErrCh <- s.EraseUser(u2.ID, 700)
	}()
	for range 3 {
		<-done
	}
	check(t, <-eraseErrCh)
	equal(t, len(s.ListUserCatalogSubmissions(u2.ID)), 0)
	check(t, s.VerifyInvariants())
}

func TestStage4Slice1cPrivateSpanWipeAndNextSubmissionIDSaturation(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	defer func() { check(t, s.Close()) }()

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
	lw := capture(s.PutWork(model.Work{
		Key:         "OLD_PRIVATE_KEY_999",
		Title:       "OLD_PRIVATE_TITLE_999",
		Authors:     []string{"OLD_PRIVATE_AUTHOR_999"},
		OwnerUserID: u1.ID,
	})).must(t)
	le := capture(s.PutEdition(model.Edition{
		WorkID:      lw.ID,
		Title:       "OLD_PRIVATE_ED_TITLE_999",
		Publisher:   "OLD_PRIVATE_PUB_999",
		Format:      model.FormatPaperback,
		OwnerUserID: u1.ID,
	})).must(t)

	// Update private work & edition -> superseded text spans MUST be zero-wiped immediately!
	lw.Key = "NEW_PRIVATE_KEY_111"
	lw.Title = "NEW_PRIVATE_TITLE_111"
	lw.Authors = []string{"NEW_PRIVATE_AUTHOR_111"}
	lw = capture(s.PutWork(lw)).must(t)

	le.Title = "NEW_PRIVATE_ED_TITLE_111"
	le.Publisher = "NEW_PRIVATE_PUB_111"
	le = capture(s.PutEdition(le)).must(t)

	s.catalogMu.RLock()
	if bytes.Contains(s.workText, []byte("OLD_PRIVATE_KEY_999")) || bytes.Contains(s.workText, []byte("OLD_PRIVATE_TITLE_999")) {
		s.catalogMu.RUnlock()
		t.Fatal("superseded private work text was not immediately zero-wiped")
	}
	if bytes.Contains(s.authorText, []byte("OLD_PRIVATE_AUTHOR_999")) || bytes.Contains(s.authorText, []byte("NEW_PRIVATE_AUTHOR_111")) {
		s.catalogMu.RUnlock()
		t.Fatal("private work author entered shared global s.authorText arena")
	}
	if bytes.Contains(s.editionText, []byte("OLD_PRIVATE_ED_TITLE_999")) || bytes.Contains(s.editionText, []byte("OLD_PRIVATE_PUB_999")) {
		s.catalogMu.RUnlock()
		t.Fatal("superseded private edition text was not immediately zero-wiped")
	}
	s.catalogMu.RUnlock()

	// nextSubmissionID saturation at math.MaxUint32 must fail cleanly with ErrSubmissionLimit
	// rather than allocating math.MaxUint32 and producing an unreopenable snapshot.
	s.nextSubmissionID = math.MaxUint32
	expect(t, capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		PayloadJSON: `{"overflow":true}`,
		CreatedAt:   100,
	})).err, ErrSubmissionLimit)
	s.nextSubmissionID = 1
	check(t, s.VerifyInvariants())
}

func TestStage4Slice1cPreCompactEraseWALReplayAndSalvage(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "crashuser"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "survivor"})).must(t)
	gw := capture(s.PutWork(model.Work{Key: "/works/OL6001W", Title: "Global Anchor"})).must(t)
	ge := capture(s.PutEdition(model.Edition{WorkID: gw.ID, Format: model.FormatHardcover, Flags: model.EditionFlagReference})).must(t)

	lw := capture(s.PutWork(model.Work{Title: "CRASH_PRIVATE_WORK", Authors: []string{"Crash Author"}, OwnerUserID: u1.ID})).must(t)
	// Attach multiple user-local editions on the SAME global work to also exercise O(N) batch detachment.
	var deltaIDs []uint32
	for i := range 5 {
		ed := capture(s.PutEdition(model.Edition{
			WorkID:      gw.ID,
			Title:       fmt.Sprintf("CRASH_DELTA_%d", i),
			Format:      model.FormatEbook,
			Flags:       model.EditionFlagDelta,
			OwnerUserID: u1.ID,
		})).must(t)
		deltaIDs = append(deltaIDs, ed.ID)
	}
	_ = capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u1.ID,
		Kind:        model.SubmissionNewWork,
		WorkID:      lw.ID,
		PayloadJSON: `{"crash":"precompact"}`,
		CreatedAt:   100,
	})).must(t)
	u2Sub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      u2.ID,
		Kind:        model.SubmissionSuggestUpdate,
		WorkID:      gw.ID,
		PayloadJSON: `{"keep":"yes"}`,
		CreatedAt:   101,
	})).must(t)

	// Compact BEFORE erasure, then erase WITHOUT compacting (simulating crash right after opEraseUser).
	check(t, s.Compact())
	check(t, s.EraseUser(u1.ID, 500))
	check(t, s.Close())

	// 1. Pre-compaction VerifyBackup & SalvageDir must both succeed and preserve erasure.
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup pre-compact after EraseUser: %v", err)
	}
	salvageDir := t.TempDir()
	_ = capture(SalvageDir(dir, salvageDir)).must(t)
	sSalv := capture(Open(salvageDir, Options{DisableSync: true})).must(t)
	check(t, sSalv.VerifyInvariants())
	if _, ok := sSalv.GetWorkForUser(lw.ID, u1.ID); ok {
		t.Fatal("salvaged store resurrected pre-compact erased work")
	}
	equal(t, len(sSalv.ListUserCatalogSubmissions(u1.ID)), 0)
	equal(t, len(sSalv.ListUserCatalogSubmissions(u2.ID)), 1)
	equal(t, sSalv.ListUserCatalogSubmissions(u2.ID)[0].ID, u2Sub.ID)
	equal(t, len(sSalv.ListEditions(gw.ID)), 1)
	equal(t, sSalv.ListEditions(gw.ID)[0].ID, ge.ID)
	check(t, sSalv.Close())

	// 2. Normal Open() replaying WAL opEraseUser over pre-erasure snapshot.bin must preserve erasure.
	sReopen := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, sReopen.Close()) }()
	check(t, sReopen.VerifyInvariants())
	if _, ok := sReopen.GetWorkForUser(lw.ID, u1.ID); ok {
		t.Fatal("reopened store resurrected pre-compact erased work")
	}
	for _, did := range deltaIDs {
		if _, ok := sReopen.GetEditionForUser(did, u1.ID); ok {
			t.Fatalf("reopened store resurrected pre-compact erased edition %d", did)
		}
	}
	equal(t, len(sReopen.ListUserCatalogSubmissions(u1.ID)), 0)
	equal(t, len(sReopen.ListEditions(gw.ID)), 1)
}

func TestStage4Slice1cCrossTenantReadThroughImportRowBatchAndColdHydration(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "bob"})).must(t)
	gw := capture(s.PutWork(model.Work{Key: "/works/OL7001W", Title: "Global Shared"})).must(t)
	u1Work := capture(s.PutWork(model.Work{Title: "Alice Only", OwnerUserID: u1.ID})).must(t)
	u1Delta := capture(s.PutEdition(model.Edition{WorkID: gw.ID, Format: model.FormatEbook, Flags: model.EditionFlagDelta, OwnerUserID: u1.ID})).must(t)

	// Bob has a valid UserBook on gw, and an ImportJob.
	bobBook := capture(s.PutUserBook(u2.ID, model.UserBook{UserID: u2.ID, WorkID: gw.ID, Status: model.StatusReading})).must(t)
	bobJob := capture(s.PutImportJob(u2.ID, model.ImportJob{UserID: u2.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending})).must(t)

	// 1. Cross-tenant ReadThrough referencing Alice's private edition on global work MUST be rejected.
	expect(t, capture(s.PutReadThrough(u2.ID, model.ReadThrough{
		UserBookID: bobBook.ID,
		UserID:     u2.ID,
		WorkID:     gw.ID,
		EditionID:  u1Delta.ID,
		Outcome:    model.OutcomeInProgress,
	})).err, ErrNotFound)

	// 2. Cross-tenant ImportRow referencing Alice's private work or private edition MUST be rejected.
	expect(t, s.PutImportRow(u2.ID, model.ImportRow{
		JobID:          bobJob.ID,
		RowIndex:       0,
		UserID:         u2.ID,
		Status:         model.ImportRowMatched,
		ResolvedWorkID: u1Work.ID,
	}), ErrNotFound)
	expect(t, s.PutImportRow(u2.ID, model.ImportRow{
		JobID:             bobJob.ID,
		RowIndex:          1,
		UserID:            u2.ID,
		Status:            model.ImportRowMatched,
		ResolvedWorkID:    gw.ID,
		ResolvedEditionID: u1Delta.ID,
	}), ErrNotFound)

	// 3. Multi-op opBatch (valid op 1 on global work + cross-tenant op 2 on Alice's private work/edition)
	// MUST atomically roll back op 1 across live commit, WAL replay, and SalvageDir!
	gw2 := capture(s.PutWork(model.Work{Key: "/works/OL7002W", Title: "Global Second"})).must(t)
	expect(t, s.putBatchForUser(u2.ID, []batchSubOp{
		{op: opBook, record: &model.UserBook{
			UserID: u2.ID, WorkID: gw2.ID, Status: model.StatusTBR,
		}},
		{op: opRead, record: &model.ReadThrough{
			UserBookID: bobBook.ID, UserID: u2.ID, WorkID: gw.ID, EditionID: u1Delta.ID, Outcome: model.OutcomeInProgress,
		}},
	}), ErrNotFound)
	// Verify op 1 (gw2 UserBook) was completely rolled back!
	check(t, s.ViewLibrary(u2.ID, func(lv LibraryView) error {
		if _, found := lv.GetBook(gw2.ID); found {
			t.Fatal("multi-op opBatch failed to roll back op 1 on cross-tenant ReadThrough failure")
		}
		return nil
	}))

	expect(t, s.putBatchForUser(u2.ID, []batchSubOp{
		{op: opBook, record: &model.UserBook{
			UserID: u2.ID, WorkID: gw2.ID, Status: model.StatusTBR,
		}},
		{op: opImportRow, record: &model.ImportRow{
			JobID: bobJob.ID, RowIndex: 2, UserID: u2.ID, Status: model.ImportRowMatched, ResolvedWorkID: u1Work.ID,
		}},
	}), ErrNotFound)
	check(t, s.ViewLibrary(u2.ID, func(lv LibraryView) error {
		if _, found := lv.GetBook(gw2.ID); found {
			t.Fatal("multi-op opBatch failed to roll back op 1 on cross-tenant ImportRow failure")
		}
		return nil
	}))

	// Test multi-op opBatch rollback during WAL replay AND SalvageDir!
	check(t, s.Compact())
	batchLSN := s.LSN()
	nextBookID := s.maxBookID + 1
	nextReadID := s.maxReadID + 1
	check(t, s.Close())

	{
		walDir := t.TempDir()
		copyStoreDir(t, dir, walDir)
		op1Payload := capture(encode(nil, &model.UserBook{
			ID: nextBookID, UserID: u2.ID, WorkID: gw2.ID, Status: model.StatusTBR,
		})).must(t)
		op2Payload := capture(encode(nil, &model.ReadThrough{
			ID: nextReadID, UserBookID: bobBook.ID, UserID: u2.ID, WorkID: gw.ID, EditionID: u1Delta.ID, Outcome: model.OutcomeInProgress,
		})).must(t)
		var batchBody []byte
		batchBody = append(batchBody, 2) // 2 sub-ops
		batchBody = append(batchBody, opBook)
		batchBody = append(batchBody, encodeUvarintBytes(uint64(len(op1Payload)))...)
		batchBody = append(batchBody, op1Payload...)
		batchBody = append(batchBody, opRead)
		batchBody = append(batchBody, encodeUvarintBytes(uint64(len(op2Payload)))...)
		batchBody = append(batchBody, op2Payload...)

		check(t, os.WriteFile(filepath.Join(walDir, "wal.log"), buildRawWALFrame(opBatch, batchLSN+1, batchBody), 0600))
		expect(t, capture(Open(walDir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(walDir)).err, ErrCorrupt)

		salvDir := t.TempDir()
		_ = capture(SalvageDir(walDir, salvDir)).must(t)
		sSalv := capture(Open(salvDir, Options{DisableSync: true})).must(t)
		check(t, sSalv.ViewLibrary(u2.ID, func(lv LibraryView) error {
			if _, found := lv.GetBook(gw2.ID); found {
				t.Fatal("SalvageDir failed to roll back op 1 of cross-tenant multi-op opBatch")
			}
			return nil
		}))
		check(t, sSalv.VerifyInvariants())
		check(t, sSalv.Close())
	}

	// 4. Cold PZU1 hydration MUST reject a tampered PZU1 file where Bob's book references Alice's private edition!

	snapBytes := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
	_, recs, _ := parseSnapshotV2Raw(t, snapBytes)
	var u2Desc userGenDesc
	for _, r := range recs {
		if r.op == recUserGen {
			var d userGenDesc
			c := codec{src: r.payload, decoding: true}
			c.userGenDescUnique(&d)
			if d.userID == u2.ID {
				u2Desc = d
			}
		}
	}
	if u2Desc.gen == 0 {
		t.Fatal("missing u2 PZU1 generation")
	}
	u2Raw := capture(os.ReadFile(userGenPath(dir, u2.ID, u2Desc.gen))).must(t)
	u2Hdr, u2Recs, _ := parseUserFileV1Raw(t, u2Raw)
	bi := findFirstRec(u2Recs, opBook)
	tlvs := parseTLVs(t, u2Recs[bi].payload)
	tlvs = setTLV(tlvs, 4, encodeUvarintBytes(uint64(u1Delta.ID))) // EditionID = Alice's private delta
	u2Recs[bi].payload = buildTLVs(tlvs)
	updateManifestForUserFile(t, dir, u2.ID, u2Desc.gen, buildUserFileV1Raw(u2Hdr, u2Recs), false)

	// VerifyBackup (cold streaming) rejects cross-tenant PZU1 reference.
	expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	// Live cold hydration via Open + ViewLibrary rejects cross-tenant PZU1 reference!
	sCold := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { check(t, sCold.Close()) }()
	expect(t, sCold.ViewLibrary(u2.ID, func(LibraryView) error { return nil }), ErrCorrupt)
}

func TestStage4Slice1cSnapshotRejectsAliasesAndOverridesTargetingPrivateOrScrubbedWorks(t *testing.T) {
	// Build a v2 snapshot with global work 1, private work 2 (owned by u1), and scrubbed work 3 (erased u2).
	makeBaseDir := func(t *testing.T) (string, uint32, uint32) {
		t.Helper()
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "alice"})).must(t)
		u2 := capture(s.CreateUser(model.User{Key: "u2", Handle: "erased"})).must(t)
		_ = capture(s.PutWork(model.Work{Key: "/works/OL8001W", Title: "Global One"})).must(t)
		privW := capture(s.PutWork(model.Work{Key: "/works/OL8002W", Title: "Private Two", OwnerUserID: u1.ID})).must(t)
		scrubW := capture(s.PutWork(model.Work{Key: "/works/OL8003W", Title: "Scrub Three", OwnerUserID: u2.ID})).must(t)
		check(t, s.EraseUser(u2.ID, 1000))
		check(t, s.Compact())
		check(t, s.Close())
		return dir, privW.ID, scrubW.ID
	}

	// Build raw chunk payloads for opISBNAliasChunk, opTitleAliasChunk, and opKeyOverride.
	encodeSingleISBNAliasChunk := func(isbn uint64, targetWorkID uint32) []byte {
		var buf []byte
		buf = binary.AppendUvarint(buf, 1) // count = 1
		buf = binary.AppendUvarint(buf, isbn)
		buf = binary.AppendUvarint(buf, uint64(targetWorkID))
		return buf
	}
	encodeSingleTitleAliasChunk := func(normTitle string, targetWorkID uint32) []byte {
		var buf []byte
		buf = binary.AppendUvarint(buf, 1) // count = 1
		buf = binary.AppendUvarint(buf, uint64(targetWorkID))
		buf = append(buf, byte(model.TitleAliasCanonical))
		buf = binary.AppendUvarint(buf, uint64(len(normTitle)))
		buf = append(buf, normTitle...)
		buf = binary.AppendUvarint(buf, 0) // empty author
		return buf
	}

	validISBN, ok := model.CanonicalISBN13Uint64("9780441172719")
	equal(t, ok, true)

	injectAndExpectCorrupt := func(t *testing.T, baseDir string, op byte, payload []byte) {
		t.Helper()
		dir := t.TempDir()
		copyStoreDir(t, baseDir, dir)
		snapRaw := capture(os.ReadFile(filepath.Join(dir, "snapshot.bin"))).must(t)
		hdr, recs, _ := parseSnapshotV2Raw(t, snapRaw)
		// Insert right before opUser (valid position for alias/override records).
		ui := findFirstRec(recs, opUser)
		recs = append(recs[:ui], append([]rawRecord{{op: op, payload: payload}}, recs[ui:]...)...)
		check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), buildSnapshotV2Raw(hdr, recs), 0600))
		expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
		expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
	}

	baseDir, privID, scrubID := makeBaseDir(t)

	t.Run("isbn_alias_targeting_private_work", func(t *testing.T) {
		injectAndExpectCorrupt(t, baseDir, opISBNAliasChunk, encodeSingleISBNAliasChunk(validISBN, privID))
	})
	t.Run("isbn_alias_targeting_scrubbed_work", func(t *testing.T) {
		injectAndExpectCorrupt(t, baseDir, opISBNAliasChunk, encodeSingleISBNAliasChunk(validISBN, scrubID))
	})
	t.Run("title_alias_targeting_private_work", func(t *testing.T) {
		injectAndExpectCorrupt(t, baseDir, opTitleAliasChunk, encodeSingleTitleAliasChunk("private two", privID))
	})
	t.Run("title_alias_targeting_scrubbed_work", func(t *testing.T) {
		injectAndExpectCorrupt(t, baseDir, opTitleAliasChunk, encodeSingleTitleAliasChunk("scrub three", scrubID))
	})
	t.Run("key_override_targeting_private_work_key", func(t *testing.T) {
		ovPayload := capture(encode(nil, &model.KeyOverride{FromKey: "/works/OL9999W", ToKey: "/works/OL8002W"})).must(t)
		injectAndExpectCorrupt(t, baseDir, opKeyOverride, ovPayload)
	})
	t.Run("key_override_targeting_scrubbed_work_key", func(t *testing.T) {
		ovPayload := capture(encode(nil, &model.KeyOverride{FromKey: "/works/OL9999W", ToKey: "/works/OL8003W"})).must(t)
		injectAndExpectCorrupt(t, baseDir, opKeyOverride, ovPayload)
	})
}

func TestStage4Slice1cWALAndSnapshotScratchZeroed(t *testing.T) {
	for _, disableSync := range []bool{true, false} {
		name := "sync_group_commit"
		if disableSync {
			name = "direct_commit"
		}
		t.Run(name, func(t *testing.T) {
			s := capture(Open(t.TempDir(), Options{DisableSync: disableSync})).must(t)
			defer func() { check(t, s.Close()) }()

			u1 := capture(s.CreateUser(model.User{Key: "u1", Handle: "scratchuser"})).must(t)
			assertScratchClean := func(what string, needles ...[]byte) {
				t.Helper()
				s.walMu.Lock()
				full := s.scratch[:cap(s.scratch)]
				for _, needle := range needles {
					if bytes.Contains(full, needle) {
						s.walMu.Unlock()
						t.Fatalf("s.scratch retained private bytes %q after %s", needle, what)
					}
				}
				s.walMu.Unlock()
			}

			w := capture(s.PutWork(model.Work{
				Key:         "SCRATCH_SECRET_KEY",
				Title:       "SCRATCH_SECRET_WORK",
				Authors:     []string{"SCRATCH_SECRET_AUTHOR"},
				OwnerUserID: u1.ID,
			})).must(t)
			assertScratchClean("PutWork(private)", []byte("SCRATCH_SECRET_KEY"), []byte("SCRATCH_SECRET_WORK"), []byte("SCRATCH_SECRET_AUTHOR"))

			check(t, s.PutWorkMeta(model.WorkMeta{
				WorkID:   w.ID,
				Subtitle: "SCRATCH_SECRET_META",
			}))
			assertScratchClean("PutWorkMeta(private)", []byte("SCRATCH_SECRET_META"))

			_ = capture(s.PutEdition(model.Edition{
				WorkID:      w.ID,
				Title:       "SCRATCH_SECRET_EDITION",
				Publisher:   "SCRATCH_SECRET_PUBLISHER",
				Format:      model.FormatPaperback,
				OwnerUserID: u1.ID,
			})).must(t)
			assertScratchClean("PutEdition(private)", []byte("SCRATCH_SECRET_EDITION"), []byte("SCRATCH_SECRET_PUBLISHER"))

			sub := capture(s.CreateCatalogSubmission(model.CatalogSubmission{
				UserID:      u1.ID,
				Kind:        model.SubmissionNewWork,
				PayloadJSON: `{"secret":"SCRATCH_SECRET_SUBMISSION"}`,
				CreatedAt:   100,
			})).must(t)
			assertScratchClean("CreateCatalogSubmission", []byte("SCRATCH_SECRET_SUBMISSION"))

			check(t, s.UpdateCatalogSubmissionStatus(sub.ID, model.SubmissionApproved, 200))
			assertScratchClean("UpdateCatalogSubmissionStatus", []byte("SCRATCH_SECRET_SUBMISSION"))

			// Verify Compact() with private records does NOT return its bufio.Writer
			// back to bufioWriterPool (positive control on a global-only store below).
			{
				prevGC := debug.SetGCPercent(-1)
				sentinel := bufio.NewWriterSize(nil, 65537)
				bufioWriterPool.Put(sentinel)
				check(t, s.Compact())
				got := bufioWriterPool.Get().(*bufio.Writer)
				debug.SetGCPercent(prevGC)
				if got == sentinel {
					t.Fatal("writeSnapshotV2WithState returned private bufio.Writer back to bufioWriterPool")
				}
			}

			check(t, s.EraseUser(u1.ID, 300))
			assertScratchClean("EraseUser", []byte("SCRATCH_SECRET_WORK"), []byte("SCRATCH_SECRET_SUBMISSION"))
		})
	}

	// Direct snapshotWriter scratch clearing + wrotePrivate flag + global pool positive control.
	t.Run("snapshotWriter_scratch_and_pool_exclusion", func(t *testing.T) {
		var sink bytes.Buffer
		sw := snapshotWriter{buf: bufio.NewWriter(&sink), sum: crc32.NewIEEE()}

		// Global record leaves wrotePrivate == false.
		sw.record(opWork, &model.Work{ID: 1, Key: "g1", Title: "Global Title"})
		check(t, sw.err)
		equal(t, sw.wrotePrivate, false)

		assertSnapScratchClean := func(what string, needles ...[]byte) {
			t.Helper()
			full := sw.scratch[:cap(sw.scratch)]
			for _, needle := range needles {
				if bytes.Contains(full, needle) {
					t.Fatalf("snapshotWriter.scratch retained private bytes %q after %s", needle, what)
				}
			}
		}

		// Private work, edition, submission, and clearNext private workMeta must clear scratch & set wrotePrivate.
		sw.record(opPrivateWork, &model.Work{
			ID: 2, Key: "SNAP_PRIV_KEY", Title: "SNAP_PRIV_WORK", Authors: []string{"SNAP_PRIV_AUTH"}, OwnerUserID: 1,
		})
		check(t, sw.err)
		equal(t, sw.wrotePrivate, true)
		assertSnapScratchClean("opPrivateWork", []byte("SNAP_PRIV_KEY"), []byte("SNAP_PRIV_WORK"), []byte("SNAP_PRIV_AUTH"))

		sw.record(opPrivateEdition, &model.Edition{
			ID: 2, WorkID: 2, Title: "SNAP_PRIV_ED", Publisher: "SNAP_PRIV_PUB", Format: model.FormatHardcover, OwnerUserID: 1,
		})
		check(t, sw.err)
		assertSnapScratchClean("opPrivateEdition", []byte("SNAP_PRIV_ED"), []byte("SNAP_PRIV_PUB"))

		sw.clearNext = true
		sw.record(opWorkMeta, &model.WorkMeta{WorkID: 2, Subtitle: "SNAP_PRIV_META"})
		check(t, sw.err)
		assertSnapScratchClean("opWorkMeta(clearNext)", []byte("SNAP_PRIV_META"))

		sw.record(opCatalogSubmission, &model.CatalogSubmission{
			ID: 1, UserID: 1, Kind: model.SubmissionNewWork, Status: model.SubmissionOpen,
			PayloadJSON: `{"secret":"SNAP_PRIV_SUB"}`, CreatedAt: 10,
		})
		check(t, sw.err)
		assertSnapScratchClean("opCatalogSubmission", []byte("SNAP_PRIV_SUB"))

		// Positive control: global-only Compact() DOES return the sentinel bufio.Writer to the pool.
		gDir := t.TempDir()
		gs := capture(Open(gDir, Options{DisableSync: true})).must(t)
		defer func() { _ = gs.Close() }()
		_ = capture(gs.PutWork(model.Work{Key: "global_only", Title: "Global Only"})).must(t)

		prevGC := debug.SetGCPercent(-1)
		sentinel := bufio.NewWriterSize(io.Discard, 65537)
		bufioWriterPool.Put(sentinel)
		check(t, gs.Compact())
		got := bufioWriterPool.Get().(*bufio.Writer)
		debug.SetGCPercent(prevGC)
		if got != sentinel {
			t.Fatal("global-only Compact() unexpectedly failed to return bufio.Writer to bufioWriterPool")
		}
	})
}

func TestStage4Slice1cLegacyWorkEditionRejectNonZeroOwnerTagOnDecode(t *testing.T) {
	// Helper to create a clean v2 store with 1 global work, 1 global edition, 1 user.
	makeBaseStore := func(t *testing.T) (string, uint64, uint32, uint32) {
		t.Helper()
		dir := t.TempDir()
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		_ = capture(s.CreateUser(model.User{Key: "u1", Handle: "alice", DisplayName: "Alice", CreatedAt: 1})).must(t)
		gw := capture(s.PutWork(model.Work{Key: "/works/OLG1W", Title: "Global Base"})).must(t)
		ge := capture(s.PutEdition(model.Edition{WorkID: gw.ID, Title: "Global Ed", Format: model.FormatHardcover})).must(t)
		check(t, s.Compact())
		lsn := s.LSN()
		check(t, s.Close())
		return dir, lsn, gw.ID, ge.ID
	}

	// 1. WAL replay + VerifyBackup + VerifyBackupStructural + SalvageDir MUST reject
	// legacy opWork carrying nonzero tag 17 (including duplicate [1, 0]) and legacy
	// opEdition carrying nonzero tag 20 (including duplicate [1, 0]).
	type walCase struct {
		name    string
		op      byte
		payload func(gwID, geID uint32) []byte
	}
	walRejectCases := []walCase{
		{
			name: "wal_legacy_opWork_tag17_nonzero",
			op:   opWork,
			payload: func(gwID, _ uint32) []byte {
				p := capture(encodeOp(nil, opWork, &model.Work{ID: gwID + 1, Key: "/works/CRAFT1", Title: "Crafted"})).must(t)
				return append(p, 17, 1, 1) // tag 17 = OwnerUserID 1
			},
		},
		{
			name: "wal_legacy_opWork_tag17_dup_nonzero_then_zero",
			op:   opWork,
			payload: func(gwID, _ uint32) []byte {
				p := capture(encodeOp(nil, opWork, &model.Work{ID: gwID + 1, Key: "/works/CRAFT2", Title: "Crafted"})).must(t)
				return append(p, 17, 1, 1, 17, 1, 0)
			},
		},
		{
			name: "wal_legacy_opEdition_tag20_nonzero",
			op:   opEdition,
			payload: func(gwID, geID uint32) []byte {
				p := capture(encodeOp(nil, opEdition, &model.Edition{ID: geID + 1, WorkID: gwID, Title: "Crafted Ed", Format: model.FormatPaperback})).must(t)
				return append(p, 20, 1, 1) // tag 20 = OwnerUserID 1
			},
		},
		{
			name: "wal_legacy_opEdition_tag20_dup_nonzero_then_zero",
			op:   opEdition,
			payload: func(gwID, geID uint32) []byte {
				p := capture(encodeOp(nil, opEdition, &model.Edition{ID: geID + 1, WorkID: gwID, Title: "Crafted Ed", Format: model.FormatPaperback})).must(t)
				return append(p, 20, 1, 1, 20, 1, 0)
			},
		},
	}
	for _, tc := range walRejectCases {
		t.Run(tc.name, func(t *testing.T) {
			dir, lsn, gwID, geID := makeBaseStore(t)
			frame := buildRawWALFrame(tc.op, lsn+1, tc.payload(gwID, geID))
			f := capture(os.OpenFile(filepath.Join(dir, "wal.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)).must(t)
			_, err := f.Write(frame)
			check(t, err)
			check(t, f.Close())

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)

			salvageDst := filepath.Join(t.TempDir(), "salvaged")
			rep := capture(SalvageDir(dir, salvageDst)).must(t)
			if rep.DroppedBytes == 0 || rep.RecoveredFrames != 0 {
				t.Fatalf("SalvageDir expected dropped corrupt legacy frame, got %+v", rep)
			}
			ss := capture(Open(salvageDst, Options{DisableSync: true})).must(t)
			defer func() { _ = ss.Close() }()
			if _, ok := ss.GetWork(gwID + 1); ok {
				t.Fatal("crafted legacy opWork survived SalvageDir")
			}
			if _, ok := ss.GetEdition(geID + 1); ok {
				t.Fatal("crafted legacy opEdition survived SalvageDir")
			}
		})
	}

	// 2. PZS1 v2 snapshot MUST reject legacy opWork with nonzero tag 17 (incl. dup [1, 0])
	// and legacy opEdition with nonzero tag 20 (incl. dup [1, 0]) across Open, VerifyBackup,
	// VerifyBackupStructural, and InspectDir.
	snapRejectCases := []struct {
		name   string
		op     byte
		append []byte
	}{
		{"snap_v2_legacy_opWork_tag17_nonzero", opWork, []byte{17, 1, 1}},
		{"snap_v2_legacy_opWork_tag17_dup_nonzero_then_zero", opWork, []byte{17, 1, 1, 17, 1, 0}},
		{"snap_v2_legacy_opEdition_tag20_nonzero", opEdition, []byte{20, 1, 1}},
		{"snap_v2_legacy_opEdition_tag20_dup_nonzero_then_zero", opEdition, []byte{20, 1, 1, 20, 1, 0}},
	}
	for _, tc := range snapRejectCases {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _, _ := makeBaseStore(t)
			snapPath := filepath.Join(dir, "snapshot.bin")
			raw := capture(os.ReadFile(snapPath)).must(t)
			hdr, recs, _ := parseSnapshotV2Raw(t, raw)
			idx := findFirstRec(recs, tc.op)
			recs[idx].payload = append(recs[idx].payload, tc.append...)
			check(t, os.WriteFile(snapPath, buildSnapshotV2Raw(hdr, recs), 0600))

			expect(t, capture(Open(dir, Options{DisableSync: true})).err, ErrCorrupt)
			expect(t, capture(VerifyBackup(dir)).err, ErrCorrupt)
			expect(t, capture(VerifyBackupStructural(dir)).err, ErrCorrupt)
			rep := capture(InspectDir(dir)).must(t)
			equal(t, rep.SnapshotValid, false)
		})
	}

	// 3. Forward-compat: genuinely unknown future tags (>= 18 on opWork, >= 21 on opEdition)
	// remain accepted in both WAL and PZS1 v2 snapshot.
	t.Run("forward_compat_future_tags_wal_and_snapshot", func(t *testing.T) {
		dir, lsn, gwID, geID := makeBaseStore(t)
		// Append WAL frames with future tags 18 (opWork) and 21 (opEdition).
		wPay := append(capture(encodeOp(nil, opWork, &model.Work{ID: gwID + 1, Key: "/works/FUT1", Title: "Future Work"})).must(t), 18, 1, 7)
		ePay := append(capture(encodeOp(nil, opEdition, &model.Edition{ID: geID + 1, WorkID: gwID + 1, Title: "Future Ed", Format: model.FormatPaperback})).must(t), 21, 1, 9)
		f := capture(os.OpenFile(filepath.Join(dir, "wal.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)).must(t)
		_, err := f.Write(buildRawWALFrame(opWork, lsn+1, wPay))
		check(t, err)
		_, err = f.Write(buildRawWALFrame(opEdition, lsn+2, ePay))
		check(t, err)
		check(t, f.Close())

		check(t, capture(VerifyBackupStructural(dir)).err)
		check(t, capture(VerifyBackup(dir)).err)
		s := capture(Open(dir, Options{DisableSync: true})).must(t)
		if _, ok := s.GetWork(gwID + 1); !ok {
			t.Fatal("future-tag opWork was not loaded")
		}
		if _, ok := s.GetEdition(geID + 1); !ok {
			t.Fatal("future-tag opEdition was not loaded")
		}
		check(t, s.VerifyInvariants())
		check(t, s.Close())
	})
}
