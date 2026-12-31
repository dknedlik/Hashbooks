package catalog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func setupGoldenV2Store(t *testing.T, build func(b *store.SeedBuilder), opts Options) (*Catalog, *store.Store, *service.Service, uint32, uint32) {
	t.Helper()
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")

	sb, err := store.NewSeedBuilderV2(dbDir)
	if err != nil {
		t.Fatalf("NewSeedBuilderV2: %v", err)
	}
	build(sb)
	if _, err := sb.Close(); err != nil {
		t.Fatalf("SeedBuilder.Close: %v", err)
	}

	st, err := store.Open(dbDir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { ok(t, st.Close()) })

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	alice := checked(svc.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@v2.test", Password: "password123"}))(t)
	bob := checked(svc.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@v2.test", Password: "password123"}))(t)

	if opts.CoverDir == "" {
		opts.CoverDir = filepath.Join(dir, "covers")
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return now }
	}
	cat := New(st, svc, opts)
	t.Cleanup(func() { _ = cat.Close() })
	return cat, st, svc, alice.ID, bob.ID
}

func globalCatalogCounts(st *store.Store) (works, editions, isbnAliases, titleAliases int) {
	st.ViewCatalog(func(cv store.CatalogView) {
		isbnAliases = cv.ISBNAliasCount()
		titleAliases = cv.TitleAliasCount()
	})
	// Count global L1 works & editions via public Store APIs (viewerID == 0).
	stats := st.Stats()
	for id := uint32(1); id <= uint32(stats.Works)+16; id++ {
		if w, ok := st.GetWork(id); ok && w.OwnerUserID == 0 {
			works++
			editions += len(st.ListEditions(w.ID))
		}
	}
	return works, editions, isbnAliases, titleAliases
}

func TestStage4Slice3aUnifiedNormalizer(t *testing.T) {
	// 1. FoldMatch strips apostrophes without inserting spaces and folds diacritics.
	if got := FoldMatch("Harry Potter and the Sorcerer's Stone"); got != "harry potter and the sorcerers stone" {
		t.Fatalf("FoldMatch ASCII apostrophe = %q", got)
	}
	if got := FoldMatch("Harry Potter and the Sorcerer’s Stone"); got != "harry potter and the sorcerers stone" {
		t.Fatalf("FoldMatch curly apostrophe = %q", got)
	}
	if got := FoldMatch("Les Misérables"); got != "les miserables" {
		t.Fatalf("FoldMatch diacritics = %q", got)
	}

	// 2. StripLeadingTheFolded requires >= 3 runes remaining.
	if got, ok := StripLeadingTheFolded("the hobbit"); !ok || got != "hobbit" {
		t.Fatalf("StripLeadingTheFolded(the hobbit) = (%q, %v)", got, ok)
	}
	if _, ok := StripLeadingTheFolded("the it"); ok {
		t.Fatal("StripLeadingTheFolded(the it) should be false (<3 runes)")
	}

	// 3. StripGenericSubtitleDescriptor preserves ": A Graphic Novel" and requires >= 3 runes.
	if got, ok := StripGenericSubtitleDescriptor("Pachinko: A Novel"); !ok || got != "Pachinko" {
		t.Fatalf("StripGenericSubtitleDescriptor(Pachinko: A Novel) = (%q, %v)", got, ok)
	}
	if got, ok := StripGenericSubtitleDescriptor("Dune: A Graphic Novel"); ok || got != "Dune: A Graphic Novel" {
		t.Fatalf("StripGenericSubtitleDescriptor must preserve ': A Graphic Novel', got (%q, %v)", got, ok)
	}
	if _, ok := StripGenericSubtitleDescriptor("It: A Novel"); ok {
		t.Fatal("StripGenericSubtitleDescriptor(It: A Novel) should be false (<3 runes)")
	}

	// 4. NormalizeSubtitleLeadingThe & FoldDeOfCanonical.
	if got, ok := NormalizeSubtitleLeadingThe("Dune: The Messiah"); !ok || got != "Dune: Messiah" {
		t.Fatalf("NormalizeSubtitleLeadingThe = (%q, %v)", got, ok)
	}
	if got, ok := FoldDeOfCanonical("the vicomte de bragelonne"); !ok || got != "the vicomte of bragelonne" {
		t.Fatalf("FoldDeOfCanonical = (%q, %v)", got, ok)
	}

	// 5. Author honorifics, generational suffixes, full-name matching, and Dumas recombining.
	if got := StripAuthorHonorific("Sir Walter Scott"); got != "Walter Scott" {
		t.Fatalf("StripAuthorHonorific = %q", got)
	}
	if got := AuthorGenerationalSuffix([]string{"alexandre", "dumas", "fils"}); got != "fils" {
		t.Fatalf("AuthorGenerationalSuffix = %q", got)
	}
	if AuthorPairFullNameMatch("J. R. R. Tolkien", "John Ronald Reuel Tolkien") {
		t.Fatal("initial-only first name token must be rejected")
	}
	if !AuthorPairFullNameMatch("John R. R. Tolkien", "John Ronald Reuel Tolkien") {
		t.Fatal("middle initial expansion should match")
	}
	if AuthorPairFullNameMatch("Alexandre Dumas", "Alexandre Dumas fils") {
		t.Fatal("generational suffix mismatch must be rejected")
	}
	if AuthorPairFullNameMatch("L. Tolstoy", "Leo Tolstoy") {
		t.Fatal("single-initial first name must be rejected")
	}
	if !AuthorPairFullNameMatch("Arthur Conan Doyle", "Arthur C. Doyle") {
		t.Fatal("middle initial compatibility should match")
	}
	recombined := RecombineDumasAuthorParts([]string{"Dumas", "Alexandre", "fils"}, " ")
	if len(recombined) != 1 || !strings.Contains(recombined[0], "fils") {
		t.Fatalf("RecombineDumasAuthorParts = %v", recombined)
	}
	if IsAlexandreDumas("Alexandre Dumas, fils", nil) {
		t.Fatal("IsAlexandreDumas must exclude fils")
	}
	if !IsAlexandreDumas("Dumas, Alexandre, père", nil) {
		t.Fatal("IsAlexandreDumas must accept Dumas, Alexandre, père")
	}

	// 6. Derivative & omnibus/volume guards.
	if !IsStrictDerivativeTitle("Dune: A Graphic Novel") || !IsStrictDerivativeFormat("Graphic Novel") {
		t.Fatal("strict derivative guards failed on Graphic Novel")
	}
	if !HasOmnibusOrVolumeMarker("Foundation Trilogy", "") || !HasOmnibusOrVolumeMarker("Chronicle: Volume 2", "") {
		t.Fatal("HasOmnibusOrVolumeMarker failed")
	}
	if !IsDArtagnanExcludedDerivative("The Man in the Iron Mask: A Graphic Novel", "The Man in the Iron Mask", "", model.AbridgedUnknown) {
		t.Fatal("IsDArtagnanExcludedDerivative failed")
	}

	// 7. Verify zero duplicate (Author, Title) entries in DArtagnanTitleAliases.
	seenD := make(map[string]bool)
	for _, m := range DArtagnanTitleAliases() {
		k := m.Author + "\x00" + m.Title
		if seenD[k] {
			t.Fatalf("duplicate D'Artagnan title alias entry: %+v", m)
		}
		seenD[k] = true
	}
}

func TestStage4Slice3aFourStepGoldenV2Pipeline(t *testing.T) {
	// Fail-fast RoundTripper proves CSV import makes ZERO outbound HTTP requests
	// (neither Open Library API nor cover scraping).
	failHTTP := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("FORBIDDEN outbound HTTP request during CSV import: %s %s", r.Method, r.URL.String())
			return nil, fmt.Errorf("outbound HTTP forbidden during CSV import: %s", r.URL.String())
		}),
	}

	// Build L2 archive with:
	//  - OL36371W (The Man in the Iron Mask) — in OL36738W's MergedOLKeys AND KeyOverride (Astra P1 #13!)
	//  - OL88001W (Merged L2 key belonging to Golden L1 work OL10006W "Patriot Games")
	//  - OL99001W (Genuinely L2-only work with 3 sibling editions — verifies single user-local edition & zero sibling promotion!)
	//  - OL99002W (Genuinely L2-only work matched via SearchCold)
	//  - OL99003W & OL99004W (Two identical L2-only works — verifies SearchCold multi-hit -> ImportRowAmbiguous!)
	l2MaskISBNStr := makeTestISBN13(101)
	l2MaskISBN, _ := olarchive.ParseISBN13(l2MaskISBNStr)
	l2MergedISBNStr := makeTestISBN13(102)
	l2MergedISBN, _ := olarchive.ParseISBN13(l2MergedISBNStr)
	l2OnlyISBNStr := makeTestISBN13(103)
	l2OnlyISBN, _ := olarchive.ParseISBN13(l2OnlyISBNStr)

	arch := buildTestArchive(t, []olarchive.WorkRecord{
		{
			OLWorkNum:        36371,
			Title:            "The Man in the Iron Mask",
			Authors:          []string{"Alexandre Dumas"},
			FirstPublishYear: 1850,
			CoverID:          555101,
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 3637101, Title: "The Man in the Iron Mask", ISBN13: l2MaskISBN, Format: olarchive.FormatPrint, Pages: 412, CoverID: 555101},
			},
		},
		{
			OLWorkNum:        88001,
			Title:            "Patriot Games",
			Authors:          []string{"Tom Clancy"},
			FirstPublishYear: 1987,
			CoverID:          555102,
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 8800101, Title: "Patriot Games", ISBN13: l2MergedISBN, Format: olarchive.FormatPrint, Pages: 540, CoverID: 555102},
			},
		},
		{
			OLWorkNum:        99001,
			Title:            "Rare Archive Monograph",
			Authors:          []string{"Clara Scholar"},
			FirstPublishYear: 1998,
			CoverID:          555103,
			Description:      "An archive-only historical monograph.",
			Subjects:         []string{"History"},
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 9900101, Title: "Rare Archive Monograph", ISBN13: l2OnlyISBN, Format: olarchive.FormatPrint, Pages: 320, PublishYear: 1998, Publisher: "Archive Press", CoverID: 555103},
				{OLEditionNum: 9900102, Title: "Rare Archive Monograph (Sibling PB)", Format: olarchive.FormatPrint, Pages: 318, PublishYear: 2001, CoverID: 555104},
				{OLEditionNum: 9900103, Title: "Rare Archive Monograph (Sibling Audio)", Format: olarchive.FormatAudiobook, CoverID: 555105},
			},
		},
		{
			OLWorkNum:        99002,
			Title:            "Cold Archive Novel",
			Authors:          []string{"Martin Cold"},
			FirstPublishYear: 2005,
			CoverID:          555106,
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 9900201, Title: "Cold Archive Novel", Format: olarchive.FormatPrint, Pages: 280, PublishYear: 2005, Publisher: "Cold Press", CoverID: 555106},
				{OLEditionNum: 9900202, Title: "Cold Archive Novel (Sibling)", Format: olarchive.FormatEbook, CoverID: 555107},
			},
		},
		{
			OLWorkNum: 99003,
			Title:     "Duplicate Cold Book",
			Authors:   []string{"Sam Twin"},
			Editions:  []olarchive.EditionRecord{{OLEditionNum: 9900301, Title: "Duplicate Cold Book", Format: olarchive.FormatPrint}},
		},
		{
			OLWorkNum: 99004,
			Title:     "Duplicate Cold Book",
			Authors:   []string{"Sam Twin"},
			Editions:  []olarchive.EditionRecord{{OLEditionNum: 9900401, Title: "Duplicate Cold Book", Format: olarchive.FormatPrint}},
		},
	}, olarchive.WriterOptions{})

	var (
		wConcreteID, edConcreteID uint32
		wAliasID, edAliasRefID    uint32
		wHarryID, edHarryRefID    uint32
		wHobbitID                 uint32
		wPachinkoID               uint32
		wSherlockID               uint32
		wVicomteID                uint32
		wPatriotID                uint32
		wIvanhoeID, edIvanhoeRef  uint32
		wAmbig1ID, wAmbig2ID      uint32
		wSubConflictID            uint32
	)

	concreteISBN := makeTestISBN13(201)
	aliasISBNStr := makeTestISBN13(202)
	aliasISBNNum, _ := olarchive.ParseISBN13(aliasISBNStr)
	aliasMismatchISBNStr := makeTestISBN13(203)
	aliasMismatchISBNNum, _ := olarchive.ParseISBN13(aliasMismatchISBNStr)
	ivanhoeUnknownISBN := makeTestISBN13(204)
	rowConflictISBN10 := "0140449132"
	rowConflictISBN13 := makeTestISBN13(205)

	var refCoverSHA [32]byte
	refCoverSHA[0] = 0xAB

	c, st, svc, alice, bob := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
		type seededSpec struct {
			work    model.Work
			ed      model.Edition
			workOut *uint32
			edOut   *uint32
		}
		specs := []seededSpec{
			{
				work:    model.Work{Key: "/works/OL10001W", Title: "Dune", Authors: []string{"Frank Herbert"}, Flags: model.WorkFlagCoverLocked},
				ed:      model.Edition{Title: "Dune", Format: model.FormatHardcover, ISBN13: concreteISBN, CoverSHA256: refCoverSHA, PageCount: 412},
				workOut: &wConcreteID, edOut: &edConcreteID,
			},
			{
				work:    model.Work{Key: "/works/OL10002W", Title: "Foundation", Authors: []string{"Isaac Asimov"}, Flags: model.WorkFlagCoverLocked},
				ed:      model.Edition{Title: "Foundation", Format: model.FormatHardcover, CoverSHA256: refCoverSHA, PageCount: 255, Publisher: "Gnome Press", PublishYear: 1951},
				workOut: &wAliasID, edOut: &edAliasRefID,
			},
			{
				work:    model.Work{Key: "/works/OL10003W", Title: "Harry Potter and the Sorcerer's Stone", Authors: []string{"J.K. Rowling"}},
				ed:      model.Edition{Title: "Harry Potter and the Sorcerer's Stone", Format: model.FormatHardcover, CoverSHA256: refCoverSHA},
				workOut: &wHarryID, edOut: &edHarryRefID,
			},
			{
				work:    model.Work{Key: "/works/OL10004W", Title: "The Hobbit", Authors: []string{"J.R.R. Tolkien"}},
				ed:      model.Edition{Title: "The Hobbit", Format: model.FormatHardcover},
				workOut: &wHobbitID,
			},
			{
				work:    model.Work{Key: "/works/OL10005W", Title: "Pachinko", Authors: []string{"Min Jin Lee"}},
				ed:      model.Edition{Title: "Pachinko", Format: model.FormatHardcover},
				workOut: &wPachinkoID,
			},
			{
				work:    model.Work{Key: "/works/OL10006W", Title: "The Hound of the Baskervilles", Authors: []string{"Arthur Conan Doyle"}},
				ed:      model.Edition{Title: "The Hound of the Baskervilles", Format: model.FormatHardcover},
				workOut: &wSherlockID,
			},
			{
				work: model.Work{
					Key:          VicomteBragelonneKey,
					MergedOLKeys: []string{ManInTheIronMaskKey},
					Title:        "The Vicomte de Bragelonne",
					Authors:      []string{"Alexandre Dumas"},
				},
				ed:      model.Edition{Title: "The Vicomte de Bragelonne", Format: model.FormatHardcover},
				workOut: &wVicomteID,
			},
			{
				work: model.Work{
					Key:          "/works/OL10007W",
					MergedOLKeys: []string{"/works/OL88001W"},
					Title:        "Patriot Games",
					Authors:      []string{"Tom Clancy"},
				},
				ed:      model.Edition{Title: "Patriot Games", Format: model.FormatHardcover},
				workOut: &wPatriotID,
			},
			{
				work:    model.Work{Key: "/works/OL10008W", Title: "Ivanhoe", Authors: []string{"Walter Scott"}, Flags: model.WorkFlagCoverLocked},
				ed:      model.Edition{Title: "Ivanhoe", Format: model.FormatHardcover, CoverSHA256: refCoverSHA, PageCount: 512},
				workOut: &wIvanhoeID, edOut: &edIvanhoeRef,
			},
			{
				work:    model.Work{Key: "/works/OL10009W", Title: "The Twin", Authors: []string{"Jane Ambig"}, SeedPopularity: 50000},
				ed:      model.Edition{Title: "The Twin", Format: model.FormatHardcover},
				workOut: &wAmbig1ID,
			},
			{
				work:    model.Work{Key: "/works/OL10010W", Title: "The Twin", Authors: []string{"Jane Ambig"}, SeedPopularity: 10},
				ed:      model.Edition{Title: "The Twin", Format: model.FormatHardcover},
				workOut: &wAmbig2ID,
			},
			{
				work:    model.Work{Key: "/works/OL10011W", Title: "Chronicle: Alpha", Authors: []string{"Eve Subtitle"}},
				ed:      model.Edition{Title: "Chronicle: Alpha", Format: model.FormatHardcover},
				workOut: &wSubConflictID,
			},
		}

		// Phase 1: Add all works.
		wids := make([]uint32, len(specs))
		for i := range specs {
			wid := checked(b.AddWork(specs[i].work))(t)
			wids[i] = wid
			if specs[i].workOut != nil {
				*specs[i].workOut = wid
			}
		}
		// Phase 2: Add all reference editions.
		for i := range specs {
			ed := specs[i].ed
			ed.WorkID = wids[i]
			ed.Flags = model.EditionFlagReference
			eid := checked(b.AddEdition(ed))(t)
			if specs[i].edOut != nil {
				*specs[i].edOut = eid
			}
		}
		// Phase 3: Add immutable isbn_aliases, title_aliases, and key_overrides.
		ok(t, b.AddISBNAlias(aliasISBNNum, wAliasID))
		ok(t, b.AddISBNAlias(aliasMismatchISBNNum, wAliasID))

		for i := range specs {
			ft := FoldMatch(specs[i].work.Title)
			for _, a := range specs[i].work.Authors {
				ok(t, b.AddTitleAlias(ft, FoldMatch(a), wids[i], model.TitleAliasCanonical))
			}
		}
		ok(t, b.AddTitleAlias("hobbit", "j r r tolkien", wHobbitID, model.TitleAliasLeadingArticleStripped))
		ok(t, b.AddTitleAlias("the man in the iron mask", "alexandre dumas", wVicomteID, model.TitleAliasDArtagnanVicomteBragelonne))
		ok(t, b.AddKeyOverride(model.KeyOverride{
			FromKey:            ManInTheIronMaskKey,
			ToKey:              VicomteBragelonneKey,
			Rule:               "dartagnan_split_key",
			RequiresAuthor:     "alexandre dumas",
			ExcludesDerivative: true,
		}))
		_ = wSubConflictID
		_ = wAmbig1ID
		_ = wAmbig2ID
	}, Options{
		HTTPClient:       failHTTP,
		OLArchive:        arch,
		RemoteRatePerSec: 1000,
	})

	worksBefore, edsBefore, isbnAliasesBefore, titleAliasesBefore := globalCatalogCounts(st)

	// --- Test A: Steps 0, 1, 2, 3, and 4 in a single StoryGraph + Goodreads sweep ---
	grCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Binding", "Number of Pages", "Publisher", "Year Published", "Exclusive Shelf"},
		// 1. Step 1 concrete editions_by_isbn (Dune).
		[]string{"101", "Dune", "Frank Herbert", "", concreteISBN, "Hardcover", "412", "", "", "read"},
		// 2. Step 2 isbn_aliases format-only (Foundation Audiobook) -> ReferenceEdition + FormatOverride (0 delta editions minted!).
		[]string{"102", "Foundation", "Isaac Asimov", "", aliasISBNStr, "Audible Audio", "", "", "", "read"},
		// 3. Step 2 isbn_aliases author mismatch -> still resolves via ISBN alias AND records isbn_author_mismatch disagreement!
		[]string{"103", "Wrong Book Title", "Completely Different Author", "", aliasMismatchISBNStr, "Hardcover", "", "", "", "read"},
		// 4. Step 3.2 apostrophe stripping ("Sorcerers Stone" matches "Sorcerer's Stone").
		[]string{"104", "Harry Potter and the Sorcerers Stone", "J.K. Rowling", "", "", "Paperback", "", "", "", "read"},
		// 5. Step 3.3 leading-"the " alias ("Hobbit" -> "The Hobbit").
		[]string{"105", "Hobbit", "J.R.R. Tolkien", "", "", "Hardcover", "", "", "", "read"},
		// 6. Step 3.6 generic subtitle descriptor stripped ("Pachinko: A Novel" -> "Pachinko").
		[]string{"106", "Pachinko: A Novel", "Min Jin Lee", "", "", "Paperback", "", "", "", "read"},
		// 7. Step 3.6 ": A Graphic Novel" preserved and blocked by derivative guard!
		[]string{"107", "Pachinko: A Graphic Novel", "Min Jin Lee", "", "", "Paperback", "", "", "", "read"},
		// 8. Step 3.4 expanded-author honorific stripping ("Sir Arthur Conan Doyle" -> "Arthur Conan Doyle").
		[]string{"108", "The Hound of the Baskervilles", "Sir Arthur Conan Doyle", "", "", "Hardcover", "", "", "", "read"},
		// 9. Step 0 row_conflict (conflicting ISBN10 vs ISBN13) -> records disagreement and falls through to Step 3!
		[]string{"109", "The Hound of the Baskervilles", "Arthur Conan Doyle", rowConflictISBN10, rowConflictISBN13, "Hardcover", "", "", "", "read"},
		// 10. Step 3.1 D'Artagnan title alias (non-derivative Alexandre Dumas).
		[]string{"110", "The Man in the Iron Mask", "Alexandre Dumas", "", "", "Hardcover", "", "", "", "read"},
		// 11. Step 3 multi-hit strict ambiguity (never tie-break by SeedPopularity 50000 vs 10!).
		[]string{"111", "The Twin", "Jane Ambig", "", "", "Hardcover", "", "", "", "read"},
		// 12. Step 3 organic valid_unknown ISBN (Ivanhoe with rich page/publisher delta) -> EditionDelta + SubmissionUnverifiedISBNAlias!
		[]string{"112", "Ivanhoe", "Sir Walter Scott", "", ivanhoeUnknownISBN, "Paperback", "608", "Penguin Classics", "2000", "read"},
		// 13. Astra P1 #13 (Step 4c key_overrides BEFORE merged_keys):
		//     Derivative row carrying L2 ISBN of /works/OL36371W (which is in OL36738W's MergedOLKeys!)
		//     MUST FAIL the key_override guard and NOT fall through to merged_keys -> MUST NOT resolve to wVicomteID!
		[]string{"113", "The Man in the Iron Mask: A Graphic Novel", "Alexandre Dumas", "", l2MaskISBNStr, "Paperback", "", "", "", "read"},
		// 14. Step 4c L2 ISBN matching L1 Golden MergedOLKeys (/works/OL88001W -> wPatriotID) -> zero duplicate promotion!
		[]string{"114", "Patriot Games (Special Edition)", "Tom Clancy", "", l2MergedISBNStr, "Hardcover", "", "", "", "read"},
		// 15. Step 4d L2-only LookupISBN13 (OL99001W with 3 archive editions) -> private user-local Work + single ReferenceEdition + SubmissionNewWork!
		[]string{"115", "Rare Archive Monograph", "Clara Scholar", "", l2OnlyISBNStr, "Hardcover", "", "", "", "read"},
		// 16. Step 4d L2-only SearchCold (OL99002W with 2 archive editions) -> private user-local Work + single ReferenceEdition + SubmissionNewWork!
		[]string{"116", "Cold Archive Novel", "Martin Cold", "", "", "Paperback", "", "", "", "read"},
		// 17. Step 4b L2 SearchCold multi-hit -> ImportRowAmbiguous!
		[]string{"117", "Duplicate Cold Book", "Sam Twin", "", "", "Paperback", "", "", "", "read"},
	)

	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if len(rows) != 17 {
		t.Fatalf("len(rows) = %d, want 17", len(rows))
	}

	// Row 1: Step 1 concrete editions_by_isbn.
	if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != wConcreteID || rows[0].ResolvedEditionID != edConcreteID {
		t.Errorf("row 1 (Step 1 concrete) = %+v, want work=%d ed=%d", rows[0], wConcreteID, edConcreteID)
	}

	// Row 2: Step 2 isbn_aliases format-only -> ReferenceEdition + FormatOverride (no delta edition!).
	if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != wAliasID {
		t.Errorf("row 2 (Step 2 format-only) = %+v, want work=%d", rows[1], wAliasID)
	}
	// Note: Goodreads CSV row 2 carried aliasISBNStr (which differs from edAliasRefID.ISBN13==""),
	// so distinct ISBN13 counts as a rich delta and mints a user-local sparse EditionDelta!
	ed2, ok2 := st.GetEditionForUser(rows[1].ResolvedEditionID, alice)
	if !ok2 || ed2.OwnerUserID != alice || ed2.Flags != model.EditionFlagDelta || ed2.CoverSHA256 != ([32]byte{}) || ed2.OpenLibraryCoverID != 0 {
		t.Errorf("row 2 user-local EditionDelta = %+v (ok=%v), want private delta with empty cover", ed2, ok2)
	}
	// Verify Bob CANNOT see Alice's private EditionDelta!
	if _, visibleToBob := st.GetEditionForUser(ed2.ID, bob); visibleToBob {
		t.Errorf("Alice's private EditionDelta %d leaked to Bob", ed2.ID)
	}
	if refAlias, ok := st.GetEdition(edAliasRefID); !ok || refAlias.ISBN13 != "" || refAlias.Format != model.FormatHardcover {
		t.Errorf("global Foundation ReferenceEdition mutated: %+v (ok=%v)", refAlias, ok)
	}

	// Row 3: Step 2 isbn_aliases author mismatch -> resolves via ISBN alias AND preserves isbn_author_mismatch disagreement!
	if rows[2].Status != model.ImportRowMatched || rows[2].ResolvedWorkID != wAliasID {
		t.Errorf("row 3 (Step 2 author mismatch) = %+v, want work=%d", rows[2], wAliasID)
	}
	if !strings.Contains(rows[2].RawJSON, `"Disagreement":true`) || !strings.Contains(rows[2].RawJSON, "isbn_author_mismatch") {
		t.Errorf("row 3 missing isbn_author_mismatch disagreement metadata: %s", rows[2].RawJSON)
	}

	// Row 4: Step 3.2 apostrophe stripping (format-only Paperback vs Hardcover ReferenceEdition -> FormatOverride, 0 delta editions!).
	if rows[3].Status != model.ImportRowMatched || rows[3].ResolvedWorkID != wHarryID || rows[3].ResolvedEditionID != edHarryRefID {
		t.Errorf("row 4 (Step 3.2 apostrophe format-only) = %+v, want work=%d refEd=%d", rows[3], wHarryID, edHarryRefID)
	}
	harryDetail := checked(svc.GetBookDetail(alice, wHarryID))(t)
	if harryDetail.UserBook.FormatOverride != model.FormatPaperback {
		t.Errorf("row 4 FormatOverride = %v, want FormatPaperback", harryDetail.UserBook.FormatOverride)
	}

	// Row 5: Step 3.3 leading-"the " alias.
	if rows[4].Status != model.ImportRowMatched || rows[4].ResolvedWorkID != wHobbitID {
		t.Errorf("row 5 (Step 3.3 leading-the) = %+v, want work=%d", rows[4], wHobbitID)
	}

	// Row 6: Step 3.6 ": A Novel" stripped.
	if rows[5].Status != model.ImportRowMatched || rows[5].ResolvedWorkID != wPachinkoID {
		t.Errorf("row 6 (Step 3.6 generic subtitle) = %+v, want work=%d", rows[5], wPachinkoID)
	}

	// Row 7: ": A Graphic Novel" preserved and blocked by derivative guard.
	if rows[6].Status != model.ImportRowUnmatched || rows[6].ResolvedWorkID != 0 {
		t.Errorf("row 7 (Graphic Novel guard) = %+v, want Unmatched", rows[6])
	}

	// Row 8: Step 3.4 expanded-author honorific stripping.
	if rows[7].Status != model.ImportRowMatched || rows[7].ResolvedWorkID != wSherlockID {
		t.Errorf("row 8 (Step 3.4 honorific) = %+v, want work=%d", rows[7], wSherlockID)
	}

	// Row 9: Step 0 row_conflict -> disagreement metadata + fallthrough to Step 3!
	if rows[8].Status != model.ImportRowMatched || rows[8].ResolvedWorkID != wSherlockID {
		t.Errorf("row 9 (Step 0 row_conflict fallthrough) = %+v, want work=%d", rows[8], wSherlockID)
	}
	if !strings.Contains(rows[8].RawJSON, `"Disagreement":true`) || !strings.Contains(rows[8].RawJSON, "row_isbn_mismatch:") {
		t.Errorf("row 9 missing row_isbn_mismatch disagreement metadata: %s", rows[8].RawJSON)
	}

	// Row 10: Step 3.1 D'Artagnan title alias.
	if rows[9].Status != model.ImportRowMatched || rows[9].ResolvedWorkID != wVicomteID {
		t.Errorf("row 10 (Step 3.1 D'Artagnan) = %+v, want work=%d", rows[9], wVicomteID)
	}

	// Row 11: Strict ambiguity (multi-hit returns ImportRowAmbiguous, never SeedPopularity tie-break).
	if rows[10].Status != model.ImportRowAmbiguous || rows[10].ResolvedWorkID != 0 {
		t.Errorf("row 11 (multi-hit strict ambiguity) = %+v, want ImportRowAmbiguous", rows[10])
	}

	// Row 12: Organic valid_unknown ISBN (Ivanhoe) -> Golden canonical work + user-local EditionDelta + SubmissionUnverifiedISBNAlias!
	if rows[11].Status != model.ImportRowMatched || rows[11].ResolvedWorkID != wIvanhoeID {
		t.Errorf("row 12 (Ivanhoe organic valid_unknown) = %+v, want work=%d", rows[11], wIvanhoeID)
	}
	ivanhoeEd, okIv := st.GetEditionForUser(rows[11].ResolvedEditionID, alice)
	if !okIv || ivanhoeEd.OwnerUserID != alice || ivanhoeEd.Flags != model.EditionFlagDelta ||
		ivanhoeEd.ISBN13 != ivanhoeUnknownISBN || ivanhoeEd.PageCount != 608 || ivanhoeEd.Publisher != "Penguin Classics" ||
		ivanhoeEd.PublishYear != 2000 || ivanhoeEd.CoverSHA256 != ([32]byte{}) {
		t.Errorf("row 12 Ivanhoe EditionDelta = %+v (ok=%v)", ivanhoeEd, okIv)
	}
	// Verify EffectiveEditionForUser inherits Ivanhoe's locked ReferenceEdition cover!
	var effIv model.Edition
	st.ViewCatalog(func(cv store.CatalogView) {
		effIv, _ = cv.EffectiveEditionForUser(wIvanhoeID, ivanhoeEd.ID, alice)
	})
	if effIv.CoverSHA256 != refCoverSHA {
		t.Errorf("Ivanhoe EffectiveEditionForUser cover = %x, want inherited refCoverSHA %x", effIv.CoverSHA256, refCoverSHA)
	}
	// Verify global Ivanhoe ReferenceEdition was NEVER mutated!
	refIv, _ := st.GetEdition(edIvanhoeRef)
	if refIv.ISBN13 != "" || refIv.PageCount != 512 || refIv.Publisher != "" {
		t.Errorf("global Ivanhoe ReferenceEdition mutated: %+v", refIv)
	}

	// Row 13: Astra P1 #13 — derivative row carrying L2 ISBN of /works/OL36371W MUST NOT hijack wVicomteID via MergedOLKeys!
	if rows[12].ResolvedWorkID == wVicomteID {
		t.Fatalf("Astra P1 #13 VIOLATION: derivative Iron Mask hijacked Vicomte de Bragelonne (%d) via merged_keys!", wVicomteID)
	}
	if rows[12].Status == model.ImportRowMatched {
		w13, ok13 := st.GetWorkForUser(rows[12].ResolvedWorkID, alice)
		if !ok13 || w13.OwnerUserID != alice {
			t.Errorf("row 13 created non-private work: %+v", w13)
		}
	}

	// Row 14: Step 4c L2 ISBN matching Golden L1 MergedOLKeys -> attaches to wPatriotID with 0 duplicate promotions!
	if rows[13].Status != model.ImportRowMatched || rows[13].ResolvedWorkID != wPatriotID {
		t.Errorf("row 14 (L2 MergedOLKeys -> L1 Patriot Games) = %+v, want work=%d", rows[13], wPatriotID)
	}

	// Row 15: Step 4d L2 LookupISBN13 (OL99001W) -> private user-local Work + SINGLE user-local ReferenceEdition (zero siblings!).
	if rows[14].Status != model.ImportRowMatched || rows[14].ResolvedWorkID == 0 || rows[14].ResolvedEditionID == 0 {
		t.Fatalf("row 15 (L2-only ISBN) = %+v, want matched user-local work+edition", rows[14])
	}
	if _, isGlobal := st.GetWork(rows[14].ResolvedWorkID); isGlobal {
		t.Errorf("row 15 L2-only work leaked into global L1")
	}
	if _, visBob := st.GetWorkForUser(rows[14].ResolvedWorkID, bob); visBob {
		t.Errorf("row 15 user-local work leaked to Bob")
	}
	w15, ok15 := st.GetWorkForUser(rows[14].ResolvedWorkID, alice)
	eds15 := st.ListEditionsForUser(rows[14].ResolvedWorkID, alice)
	if !ok15 || w15.OwnerUserID != alice || w15.Key != "/works/OL99001W" || len(eds15) != 1 ||
		eds15[0].OwnerUserID != alice || eds15[0].Flags != model.EditionFlagReference ||
		eds15[0].CoverSHA256 != ([32]byte{}) || eds15[0].OpenLibraryCoverID != 0 {
		t.Errorf("row 15 user-local work/eds = %+v / %+v, want private work + 1 ref edition with empty cover", w15, eds15)
	}

	// Row 16: Step 4d L2 SearchCold (OL99002W) -> private user-local Work + SINGLE user-local ReferenceEdition.
	if rows[15].Status != model.ImportRowMatched || rows[15].ResolvedWorkID == 0 || rows[15].ResolvedEditionID == 0 {
		t.Fatalf("row 16 (L2-only SearchCold) = %+v, want matched user-local work+edition", rows[15])
	}
	eds16 := st.ListEditionsForUser(rows[15].ResolvedWorkID, alice)
	if len(eds16) != 1 || eds16[0].OwnerUserID != alice || eds16[0].Flags != model.EditionFlagReference || eds16[0].OpenLibraryCoverID != 0 {
		t.Errorf("row 16 user-local editions = %+v, want single ref edition with zero sibling promotion and zero cover ID", eds16)
	}

	// Row 17: Step 4b L2 SearchCold multi-hit -> ImportRowAmbiguous!
	if rows[16].Status != model.ImportRowAmbiguous || rows[16].ResolvedWorkID != 0 {
		t.Errorf("row 17 (L2 SearchCold multi-hit) = %+v, want ImportRowAmbiguous", rows[16])
	}

	// Verify GLOBAL L1 catalog is 100% IMMUTABLE (zero global works, zero global editions,
	// zero global isbn_aliases, zero global title_aliases added or modified!).
	worksAfter, edsAfter, isbnAliasesAfter, titleAliasesAfter := globalCatalogCounts(st)
	if worksAfter != worksBefore || edsAfter != edsBefore || isbnAliasesAfter != isbnAliasesBefore || titleAliasesAfter != titleAliasesBefore {
		t.Fatalf("GLOBAL L1 MUTATED during CSV import! before=(w=%d e=%d ia=%d ta=%d) after=(w=%d e=%d ia=%d ta=%d)",
			worksBefore, edsBefore, isbnAliasesBefore, titleAliasesBefore,
			worksAfter, edsAfter, isbnAliasesAfter, titleAliasesAfter)
	}
	// Verify valid_unknown Ivanhoe ISBN was NOT added to global isbn_aliases or global editions!
	if _, foundGlobal := st.FindEditionByISBN(ivanhoeUnknownISBN); foundGlobal {
		t.Fatalf("valid_unknown Ivanhoe ISBN poisoned global editions_by_isbn")
	}
	ivNum, _ := olarchive.ParseISBN13(ivanhoeUnknownISBN)
	st.ViewCatalog(func(cv store.CatalogView) {
		if _, foundAlias := cv.LookupISBNAlias(ivNum); foundAlias {
			t.Fatalf("valid_unknown Ivanhoe ISBN poisoned global isbn_aliases")
		}
	})

	// Verify CatalogSubmission queue entries:
	// - SubmissionUnverifiedISBNAlias for Ivanhoe (row 12) and Patriot Games (row 14)
	// - SubmissionNewWork for OL99001W (row 15) and OL99002W (row 16)
	subs := st.ListUserCatalogSubmissions(alice)
	var sawIvanhoeSub, sawRareNewWork, sawColdNewWork bool
	for _, sub := range subs {
		if sub.Status != model.SubmissionOpen {
			t.Errorf("unexpected non-open submission: %+v", sub)
		}
		if sub.Kind == model.SubmissionUnverifiedISBNAlias && sub.WorkID == wIvanhoeID && strings.Contains(sub.PayloadJSON, ivanhoeUnknownISBN) {
			sawIvanhoeSub = true
		}
		if sub.Kind == model.SubmissionNewWork && sub.WorkID == rows[14].ResolvedWorkID && strings.Contains(sub.PayloadJSON, "/works/OL99001W") {
			sawRareNewWork = true
		}
		if sub.Kind == model.SubmissionNewWork && sub.WorkID == rows[15].ResolvedWorkID && strings.Contains(sub.PayloadJSON, "/works/OL99002W") {
			sawColdNewWork = true
		}
	}
	if !sawIvanhoeSub {
		t.Errorf("missing SubmissionUnverifiedISBNAlias for Ivanhoe; subs=%+v", subs)
	}
	if !sawRareNewWork {
		t.Errorf("missing SubmissionNewWork for OL99001W; subs=%+v", subs)
	}
	if !sawColdNewWork {
		t.Errorf("missing SubmissionNewWork for OL99002W; subs=%+v", subs)
	}

	// Verify Astra P1 #13 POSITIVE case: non-derivative Alexandre Dumas row carrying L2 ISBN
	// of /works/OL36371W DOES pass key_override guard and redirects to wVicomteID (0 duplicate works)
	// for BOTH a fresh user (bob) AND the SAME user (alice) who already owns a private OL36371W work
	// from importing the graphic novel in row 13 above (Astra P1 #1)!
	dumasPosCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"201", "Iron Mask Collector Print", "Alexandre Dumas", "", l2MaskISBNStr, "read"},
	)
	for _, tc := range []struct {
		name string
		uid  uint32
	}{
		{"fresh_user_bob", bob},
		{"same_user_alice_with_private_OL36371W", alice},
	} {
		dumasJob := checked(c.RunImport(t.Context(), tc.uid, model.ImportGoodreadsCSV, strings.NewReader(dumasPosCSV), nil))(t)
		_, dumasRows := jobRows(t, st, tc.uid, dumasJob.ID)
		if dumasRows[0].Status != model.ImportRowMatched || dumasRows[0].ResolvedWorkID != wVicomteID {
			t.Fatalf("%s: non-derivative Dumas key_override = %+v, want Matched wVicomteID(%d)", tc.name, dumasRows[0], wVicomteID)
		}
	}

	// Verify P2 #5: l2_isbn_author_mismatch disagreement is persisted on ImportRow.RawJSON!
	l2MismatchCSV := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
		[]string{"202", "Totally Different Book", "Unrelated Author", "", l2OnlyISBNStr, "read"},
	)
	l2MismatchJob := checked(c.RunImport(t.Context(), bob, model.ImportGoodreadsCSV, strings.NewReader(l2MismatchCSV), nil))(t)
	_, l2MismatchRows := jobRows(t, st, bob, l2MismatchJob.ID)
	if l2MismatchRows[0].Status != model.ImportRowMatched || l2MismatchRows[0].ResolvedWorkID == 0 {
		t.Fatalf("l2_isbn_author_mismatch row = %+v, want Matched", l2MismatchRows[0])
	}
	if !strings.Contains(l2MismatchRows[0].RawJSON, `"Disagreement":true`) || !strings.Contains(l2MismatchRows[0].RawJSON, "l2_isbn_author_mismatch") {
		t.Fatalf("l2_isbn_author_mismatch missing from ImportRow.RawJSON: %s", l2MismatchRows[0].RawJSON)
	}
}

func TestStage4Slice3aSubmissionCapExhaustionDoesNotFailImport(t *testing.T) {
	var wMythosID uint32
	c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
		wMythosID = checked(b.AddWork(model.Work{
			Key:     "/works/OL50001W",
			Title:   "Mythos",
			Authors: []string{"Stephen Fry"},
		}))(t)
		_ = checked(b.AddEdition(model.Edition{
			WorkID: wMythosID,
			Title:  "Mythos",
			Format: model.FormatHardcover,
			Flags:  model.EditionFlagReference,
		}))(t)
		ok(t, b.AddTitleAlias("mythos", "stephen fry", wMythosID, model.TitleAliasCanonical))
	}, Options{DisableRemote: true})

	// Exhaust MaxOpenAutoEvidenceSubmissions (200) for Alice before importing!
	for i := range store.MaxOpenAutoEvidenceSubmissions {
		payload, _ := json.Marshal(map[string]string{"isbn13": makeTestISBN13(5000 + i)})
		_, err := st.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      alice,
			Kind:        model.SubmissionUnverifiedISBNAlias,
			Status:      model.SubmissionOpen,
			WorkID:      wMythosID,
			PayloadJSON: string(payload),
		})
		if err != nil {
			t.Fatalf("pre-fill submission %d: %v", i, err)
		}
	}

	// Importing another valid_unknown ISBN for Mythos must SUCCEED cleanly even though
	// CreateCatalogSubmission returns store.ErrSubmissionLimit!
	newISBN := makeTestISBN13(9999)
	sgCSV := csvFixture(t,
		[]string{"Title", "Authors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"Mythos", "Stephen Fry", newISBN, "paperback", "read", "2024/05/01"},
	)
	job, err := c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgCSV), nil)
	if err != nil {
		t.Fatalf("RunImport failed when auto-evidence submission cap reached: %v", err)
	}
	if job.Status != model.ImportCompleted || job.MatchedRows != 1 {
		t.Fatalf("job = %+v, want Completed with 1 matched row", job)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != wMythosID {
		t.Fatalf("row = %+v, want matched Mythos (%d)", rows[0], wMythosID)
	}
	// Verify cap wasn't exceeded and global L1 wasn't mutated.
	if subs := st.ListUserCatalogSubmissions(alice); len(subs) != store.MaxOpenAutoEvidenceSubmissions {
		t.Fatalf("len(subs) = %d, want %d", len(subs), store.MaxOpenAutoEvidenceSubmissions)
	}
	if _, foundGlobal := st.FindEditionByISBN(newISBN); foundGlobal {
		t.Fatalf("valid_unknown ISBN leaked to global L1")
	}
	// Verify StoryGraph contributor delta (Narrator) mints user-local EditionDelta cleanly.
	sgContribCSV := csvFixture(t,
		[]string{"Title", "Authors", "Contributors", "ISBN/UID", "Format", "Read Status", "Dates Read"},
		[]string{"Mythos", "Stephen Fry", "Stephen Fry (Narrator)", "", "audio", "read", "2024/06/01"},
	)
	job2 := checked(c.RunImport(t.Context(), alice, model.ImportStoryGraphCSV, strings.NewReader(sgContribCSV), nil))(t)
	_, rows2 := jobRows(t, st, alice, job2.ID)
	if rows2[0].Status != model.ImportRowMatched || rows2[0].ResolvedWorkID != wMythosID {
		t.Fatalf("contributor row = %+v, want matched Mythos", rows2[0])
	}
	ed2, ok2 := st.GetEditionForUser(rows2[0].ResolvedEditionID, alice)
	if !ok2 || ed2.OwnerUserID != alice || ed2.Flags != model.EditionFlagDelta ||
		!slices.Equal(ed2.Contributors, []model.Contributor{{Name: "Stephen Fry", Role: "Narrator"}}) {
		t.Fatalf("narrator EditionDelta = %+v (ok=%v)", ed2, ok2)
	}
}

func TestStage4Slice3aTitleLadderSteps5And7(t *testing.T) {
	var wExpandedAliasID, wSubFallbackID, wSubConflictID, wMusketeersID uint32
	c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
		wExpandedAliasID = checked(b.AddWork(model.Work{
			Key:     "/works/OL60001W",
			Title:   "The Martian Chronicles",
			Authors: []string{"Ray Douglas Bradbury"},
		}))(t)
		wSubFallbackID = checked(b.AddWork(model.Work{
			Key:     "/works/OL60002W",
			Title:   "Great Gatsby",
			Authors: []string{"F. Scott Fitzgerald"},
		}))(t)
		wSubConflictID = checked(b.AddWork(model.Work{
			Key:     "/works/OL60003W",
			Title:   "Chronicle: Alpha",
			Authors: []string{"Eve Subtitle"},
		}))(t)
		wMusketeersID = checked(b.AddWork(model.Work{
			Key:     ThreeMusketeersKey,
			Title:   "The Three Musketeers",
			Authors: []string{"Alexandre Dumas"},
		}))(t)

		for _, wid := range []uint32{wExpandedAliasID, wSubFallbackID, wSubConflictID, wMusketeersID} {
			_ = checked(b.AddEdition(model.Edition{
				WorkID: wid,
				Format: model.FormatHardcover,
				Flags:  model.EditionFlagReference,
			}))(t)
		}

		// Step 3.5: non-canonical alias under expanded author name.
		ok(t, b.AddTitleAlias("the martian chronicles", "ray douglas bradbury", wExpandedAliasID, model.TitleAliasCanonical))
		ok(t, b.AddTitleAlias("martian chronicles", "ray douglas bradbury", wExpandedAliasID, model.TitleAliasLeadingArticleStripped))

		// Step 3.7: canonical works for subtitle_main_title_fallback tests.
		ok(t, b.AddTitleAlias("great gatsby", "f scott fitzgerald", wSubFallbackID, model.TitleAliasCanonical))
		ok(t, b.AddTitleAlias("chronicle alpha", "eve subtitle", wSubConflictID, model.TitleAliasCanonical))
		ok(t, b.AddTitleAlias("chronicle", "eve subtitle", wSubConflictID, model.TitleAliasSubtitleStripped))
		ok(t, b.AddTitleAlias("the three musketeers", "alexandre dumas", wMusketeersID, model.TitleAliasCanonical))
	}, Options{DisableRemote: true})

	csvIn := csvFixture(t,
		[]string{"Book Id", "Title", "Author", "Exclusive Shelf"},
		// 1. Step 3.5: expanded-author ("Ray D. Bradbury" -> "Ray Douglas Bradbury") non-canonical alias ("Martian Chronicles").
		[]string{"1", "Martian Chronicles", "Ray D. Bradbury", "read"},
		// 2. Step 3.7 positive: "The Great Gatsby: Centennial Reflections" -> main title "the great gatsby" -> strip leading "the " -> "great gatsby" (>=5 runes).
		[]string{"2", "The Great Gatsby: Centennial Reflections", "F. Scott Fitzgerald", "read"},
		// 3. Step 3.7 negative: conflicting subtitle ("Chronicle: Beta" vs candidate "Chronicle: Alpha") must NOT match!
		[]string{"3", "Chronicle: Beta", "Eve Subtitle", "read"},
		// 4. Step 3.7 negative: dumasSubReject blocks "The Three Musketeers: Unrelated Sub-book" from matching The Three Musketeers!
		[]string{"4", "The Three Musketeers: Unrelated Chronicle", "Alexandre Dumas", "read"},
	)

	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvIn), nil))(t)
	_, rows := jobRows(t, st, alice, job.ID)
	if len(rows) != 4 {
		t.Fatalf("len(rows) = %d, want 4", len(rows))
	}
	if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != wExpandedAliasID {
		t.Errorf("row 1 (Step 3.5 expanded-author non-canonical) = %+v, want work=%d", rows[0], wExpandedAliasID)
	}
	if rows[1].Status != model.ImportRowMatched || rows[1].ResolvedWorkID != wSubFallbackID {
		t.Errorf("row 2 (Step 3.7 subtitle_main_title_fallback positive) = %+v, want work=%d", rows[1], wSubFallbackID)
	}
	if rows[2].Status != model.ImportRowUnmatched || rows[2].ResolvedWorkID != 0 {
		t.Errorf("row 3 (Step 3.7 conflicting subtitle guard) = %+v, want Unmatched", rows[2])
	}
	if rows[3].Status != model.ImportRowUnmatched || rows[3].ResolvedWorkID != 0 {
		t.Errorf("row 4 (Step 3.7 dumasSubReject guard) = %+v, want Unmatched", rows[3])
	}
}

func TestStage4Slice3aAstraReviewRegressions(t *testing.T) {
	// 1. P2 #6: Step 6 (subtitle_normalized) aggregates ALL equivalent variants
	//    before deciding resolved vs Ambiguous.
	//    Query "The Echo: A Novel" yields subNormVars:
	//      - StripGenericSubtitleDescriptor -> "the echo" (matches Work A)
	//      - StripLeadingTheFolded          -> "echo a novel" (matches Work B)
	//    Must return ImportRowAmbiguous instead of picking Work A by variant order!
	t.Run("step6_variant_aggregation_ambiguous", func(t *testing.T) {
		c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
			wA := checked(b.AddWork(model.Work{Key: "/works/OL70001W", Title: "The Echo", Authors: []string{"Alex Variant"}}))(t)
			wB := checked(b.AddWork(model.Work{Key: "/works/OL70002W", Title: "Echo: A Novel", Authors: []string{"Alex Variant"}}))(t)
			_ = checked(b.AddEdition(model.Edition{WorkID: wA, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
			_ = checked(b.AddEdition(model.Edition{WorkID: wB, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
			ok(t, b.AddTitleAlias("the echo", "alex variant", wA, model.TitleAliasCanonical))
			ok(t, b.AddTitleAlias("echo a novel", "alex variant", wB, model.TitleAliasCanonical))
		}, Options{DisableRemote: true})

		csvIn := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "Exclusive Shelf"},
			[]string{"1", "The Echo: A Novel", "Alex Variant", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvIn), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("Step 6 cross-variant collision = %+v, want ImportRowAmbiguous", rows[0])
		}
	})

	// 2. P1 #3: L2 SearchCold must not truncate at 25 when >25 derivative/non-matching
	//    records precede a second strong match.
	t.Run("l2_cold_search_ambiguity_past_top_25", func(t *testing.T) {
		var archRecs []olarchive.WorkRecord
		// 30 higher-popularity derivative records that will rank ahead in SearchCold.
		for i := range 30 {
			archRecs = append(archRecs, olarchive.WorkRecord{
				OLWorkNum:      uint32(80001 + i),
				Title:          fmt.Sprintf("Twilight Zone: A Graphic Novel Vol %d", i+1),
				Authors:        []string{"Rod Serling"},
				SeedPopularity: uint16(5000 - i),
				Editions:       []olarchive.EditionRecord{{OLEditionNum: uint32(800010 + i), Title: "Graphic Novel", Format: olarchive.FormatPrint}},
			})
		}
		// 2 genuine non-derivative works past rank 25 -> MUST be detected as ImportRowAmbiguous!
		archRecs = append(archRecs,
			olarchive.WorkRecord{
				OLWorkNum:      80101,
				Title:          "Twilight Zone",
				Authors:        []string{"Rod Serling"},
				SeedPopularity: 10,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 801010, Title: "Twilight Zone", Format: olarchive.FormatPrint}},
			},
			olarchive.WorkRecord{
				OLWorkNum:      80102,
				Title:          "Twilight Zone",
				Authors:        []string{"Rod Serling"},
				SeedPopularity: 5,
				Editions:       []olarchive.EditionRecord{{OLEditionNum: 801020, Title: "Twilight Zone", Format: olarchive.FormatPrint}},
			},
		)
		arch := buildTestArchive(t, archRecs, olarchive.WriterOptions{})

		c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
			w := checked(b.AddWork(model.Work{Key: "/works/OL70010W", Title: "Unrelated Seed", Authors: []string{"Other Author"}}))(t)
			_ = checked(b.AddEdition(model.Edition{WorkID: w, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
			ok(t, b.AddTitleAlias("unrelated seed", "other author", w, model.TitleAliasCanonical))
		}, Options{DisableRemote: true, OLArchive: arch})

		csvIn := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "Exclusive Shelf"},
			[]string{"1", "Twilight Zone", "Rod Serling", "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvIn), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("L2 SearchCold >25 ambiguity = %+v, want ImportRowAmbiguous", rows[0])
		}
	})

	// 3. P1 #4 + P2 #8: Retry-safe private work reuse via FindUserWorkByKey even when
	//    no UserBook references the orphaned private work yet (simulating a prior cancelled import).
	t.Run("retry_safe_orphaned_private_l2_work_reuse", func(t *testing.T) {
		orphanISBNStr := makeTestISBN13(777)
		orphanISBN, _ := olarchive.ParseISBN13(orphanISBNStr)
		arch := buildTestArchive(t, []olarchive.WorkRecord{
			{
				OLWorkNum: 99099,
				Title:     "Orphaned Archive Study",
				Authors:   []string{"Nora Retry"},
				Editions: []olarchive.EditionRecord{
					{OLEditionNum: 9909901, Title: "Orphaned Archive Study", ISBN13: orphanISBN, Format: olarchive.FormatPrint},
				},
			},
		}, olarchive.WriterOptions{})

		c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
			w := checked(b.AddWork(model.Work{Key: "/works/OL70020W", Title: "Seed Placeholder", Authors: []string{"Seed Author"}}))(t)
			_ = checked(b.AddEdition(model.Edition{WorkID: w, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
			ok(t, b.AddTitleAlias("seed placeholder", "seed author", w, model.TitleAliasCanonical))
		}, Options{DisableRemote: true, OLArchive: arch})

		// Pre-create orphaned private work + edition with NO UserBook in Alice's library.
		orphanW := checked(st.PutWork(model.Work{
			OwnerUserID: alice,
			Key:         "/works/OL99099W",
			Title:       "Orphaned Archive Study",
			Authors:     []string{"Nora Retry"},
		}))(t)
		orphanEd := checked(st.PutEdition(model.Edition{
			WorkID:      orphanW.ID,
			OwnerUserID: alice,
			Title:       "Orphaned Archive Study",
			ISBN13:      orphanISBNStr,
			Format:      model.FormatHardcover,
			Flags:       model.EditionFlagReference,
		}))(t)

		csvIn := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Orphaned Archive Study", "Nora Retry", "", orphanISBNStr, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvIn), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowMatched || rows[0].ResolvedWorkID != orphanW.ID || rows[0].ResolvedEditionID != orphanEd.ID {
			t.Fatalf("retry orphan reuse = %+v, want work=%d ed=%d (0 duplicates)", rows[0], orphanW.ID, orphanEd.ID)
		}
	})

	// 4. P1 #1b: Multi-work private identifier match returns ImportRowAmbiguous instead of picking first.
	t.Run("private_edition_multi_work_ambiguous", func(t *testing.T) {
		c, st, _, alice, _ := setupGoldenV2Store(t, func(b *store.SeedBuilder) {
			w := checked(b.AddWork(model.Work{Key: "/works/OL70030W", Title: "Seed Placeholder", Authors: []string{"Seed Author"}}))(t)
			_ = checked(b.AddEdition(model.Edition{WorkID: w, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
			ok(t, b.AddTitleAlias("seed placeholder", "seed author", w, model.TitleAliasCanonical))
		}, Options{DisableRemote: true})

		sharedISBN := makeTestISBN13(888)
		w1 := checked(st.PutWork(model.Work{OwnerUserID: alice, Title: "Private Book One", Authors: []string{"Author One"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: w1.ID, OwnerUserID: alice, ISBN13: sharedISBN, Format: model.FormatHardcover, Flags: model.EditionFlagReference}))(t)
		w2 := checked(st.PutWork(model.Work{OwnerUserID: alice, Title: "Private Book Two", Authors: []string{"Author Two"}}))(t)
		_ = checked(st.PutEdition(model.Edition{WorkID: w2.ID, OwnerUserID: alice, ISBN13: sharedISBN, Format: model.FormatPaperback, Flags: model.EditionFlagReference}))(t)

		csvIn := csvFixture(t,
			[]string{"Book Id", "Title", "Author", "ISBN", "ISBN13", "Exclusive Shelf"},
			[]string{"1", "Ambiguous Private Book", "Someone Else", "", sharedISBN, "read"},
		)
		job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvIn), nil))(t)
		_, rows := jobRows(t, st, alice, job.ID)
		if rows[0].Status != model.ImportRowAmbiguous || rows[0].ResolvedWorkID != 0 {
			t.Fatalf("multi-work private identifier match = %+v, want ImportRowAmbiguous", rows[0])
		}
	})
}
