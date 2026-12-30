package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"hashbooks/internal/model"
)

func TestPhase3SmartShelfSchemaRoundTripAllPaths(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	u := capture(s.CreateUser(model.User{Key: "phase3-u1", Handle: "phase3reader"})).must(t)
	check(t, s.PutUserShelf(u.ID, model.UserShelf{Slot: 0, Name: "Favorites"}))

	// 1. Direct PutSmartShelf create with all 6 new fields populated + new sort key.
	sh1 := capture(s.PutSmartShelf(u.ID, model.SmartShelf{
		Name:              "Translated Audio Favorites",
		HasStatus:         true,
		Status:            model.StatusFinished,
		ShelfSlot:         0,
		Format:            model.FormatAudiobook,
		MinRating:         16,
		OwnedOnly:         true,
		Author:            "Lem",
		Sort:              "favorite_rank_asc",
		FavoriteOnly:      true,
		Contributor:       "Bill Johnston",
		DNFKind:           model.DNFSoft,
		AbridgedFilter:    model.AbridgedFilterUnabridged,
		GenreThemeInclude: uint32(model.GenreFiction | model.GenreSciFi),
		GenreThemeExclude: uint32(model.GenreHorror),
		ProfileInclude:    model.ProfileFilterDemandDemanding | model.ProfileFilterPaceUnhurried,
		ProfileExclude:    model.ProfileFilterEmotionalWeightHeavy,
		ToneInclude:       model.ToneAtmospheric | model.ToneReflective,
		ToneExclude:       model.ToneWitty,
		TaxonomyFlags:     model.TaxonomyFlagUnknownKind,
		Language:          "en",
		MinAudioSeconds:   3600,
		MaxAudioSeconds:   72000,
		HasNotes:          true,
		HasQuote:          true,
	})).must(t)
	equal(t, sh1.ID, uint32(1))
	equal(t, sh1.FavoriteOnly, true)
	equal(t, sh1.Contributor, "Bill Johnston")
	equal(t, sh1.DNFKind, model.DNFSoft)
	equal(t, sh1.AbridgedFilter, model.AbridgedFilterUnabridged)
	equal(t, sh1.HasNotes, true)
	equal(t, sh1.HasQuote, true)
	equal(t, sh1.Sort, "favorite_rank_asc")

	// Update sh1 to verify field updates including max-length 128-byte Contributor.
	maxContrib := strings.Repeat("n", 128)
	sh1.Contributor = maxContrib
	sh1.AbridgedFilter = model.AbridgedFilterAbridged
	sh1.DNFKind = model.DNFHard
	sh1.HasQuote = false
	sh1.Sort = "pub_year_desc"
	sh1 = capture(s.PutSmartShelf(u.ID, sh1)).must(t)
	equal(t, sh1.Contributor, maxContrib)
	equal(t, sh1.AbridgedFilter, model.AbridgedFilterAbridged)
	equal(t, sh1.DNFKind, model.DNFHard)
	equal(t, sh1.HasQuote, false)
	equal(t, sh1.Sort, "pub_year_desc")

	// 2. Atomic opBatch containing multiple opSmartShelf sub-ops with new fields and sort keys.
	rec2 := smartShelfRecord{
		user: u.ID,
		shelf: model.SmartShelf{
			Name:           "Quoted Soft DNFs",
			ShelfSlot:      -1,
			FavoriteOnly:   false,
			Contributor:    "Łukasz Nowak",
			DNFKind:        model.DNFSoft,
			AbridgedFilter: model.AbridgedFilterUnknown,
			HasNotes:       true,
			HasQuote:       true,
			Sort:           "pages_desc",
		},
	}
	rec3 := smartShelfRecord{
		user: u.ID,
		shelf: model.SmartShelf{
			Name:         "Rating Asc Favorites",
			ShelfSlot:    -1,
			FavoriteOnly: true,
			Sort:         "rating_asc",
		},
	}
	lsnBefore := s.LSN()
	check(t, s.putBatchForUser(u.ID, []batchSubOp{
		{op: opSmartShelf, record: &rec2},
		{op: opSmartShelf, record: &rec3},
	}))
	equal(t, s.LSN(), lsnBefore+1)
	equal(t, rec2.shelf.ID, uint32(2))
	equal(t, rec3.shelf.ID, uint32(3))

	// 3. Atomic opBatch must reject the whole batch if any sub-op fails validation.
	for _, bad := range []model.SmartShelf{
		{Name: "Bad DNFKind", ShelfSlot: -1, DNFKind: model.DNFSoft + 1},
		{Name: "Bad AbridgedFilter", ShelfSlot: -1, AbridgedFilter: model.AbridgedFilterUnknown + 1},
		{Name: "Bad ProfileExclude Unknown", ShelfSlot: -1, ProfileExclude: model.ProfileFilterDemandUnknown},
		{Name: "Bad Contributor", ShelfSlot: -1, Contributor: strings.Repeat("x", 129)},
		{Name: "Too Long Sort", ShelfSlot: -1, Sort: strings.Repeat("x", 33)},
	} {
		goodRec := smartShelfRecord{user: u.ID, shelf: model.SmartShelf{Name: "Should Roll Back", ShelfSlot: -1, FavoriteOnly: true}}
		badRec := smartShelfRecord{user: u.ID, shelf: bad}
		err := s.putBatchForUser(u.ID, []batchSubOp{
			{op: opSmartShelf, record: &goodRec},
			{op: opSmartShelf, record: &badRec},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("putBatchForUser(%+v): got err=%v, want ErrInvalid", bad, err)
		}
		if _, err := s.PutSmartShelf(u.ID, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("PutSmartShelf(%+v): got err=%v, want ErrInvalid", bad, err)
		}
	}

	wantShelves := []model.SmartShelf{sh1, rec2.shelf, rec3.shelf}
	assertAllState := func(st *Store, phase string) {
		t.Helper()
		check(t, st.ViewLibrary(u.ID, func(v LibraryView) error {
			equal(t, v.SmartShelves(), wantShelves)
			return nil
		}))
		if err := st.VerifyInvariants(); err != nil {
			t.Fatalf("%s: VerifyInvariants: %v", phase, err)
		}
	}

	assertAllState(s, "live")
	check(t, s.Close())

	// Path A: WAL-only replay reopen.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	assertAllState(s, "wal-replay")

	// Path B: PZU1 flush + PZS1 v2 Compact + reopen cold + cold hydrate.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	equal(t, s.libs[u.ID].state, stateCold)
	assertAllState(s, "pzs1-v2-cold-hydrate")
	check(t, s.Close())

	// Path C: Offline verification tools (VerifyBackupStructural, VerifyBackup, InspectDir, SalvageDir).
	lsnStruct := capture(VerifyBackupStructural(dir)).must(t)
	lsnFull := capture(VerifyBackup(dir)).must(t)
	equal(t, lsnStruct, lsnFull)
	rep := capture(InspectDir(dir)).must(t)
	equal(t, rep.SnapshotValid, true)
	equal(t, rep.SnapshotCorruptUserFiles, 0)
	equal(t, rep.SnapshotMissingUserFiles, 0)

	salvageDst := filepath.Join(t.TempDir(), "salvaged")
	srep := capture(SalvageDir(dir, salvageDst)).must(t)
	equal(t, srep.RecoveredLSN, lsnFull)
	ss := capture(Open(salvageDst, Options{DisableSync: true})).must(t)
	assertAllState(ss, "salvaged")
	check(t, ss.Close())

	// Path D: Legacy PZS1 v1 snapshot round-trip.
	v1Dir := t.TempDir()
	copyStoreDir(t, dir, v1Dir)
	sv1 := capture(Open(v1Dir, Options{DisableSync: true})).must(t)
	assertAllState(sv1, "pre-v1-compact")
	check(t, sv1.compactV1())
	check(t, sv1.Close())
	sv1 = capture(Open(v1Dir, Options{DisableSync: true})).must(t)
	assertAllState(sv1, "pzs1-v1-reopen")
	check(t, sv1.Close())
}

func TestPhase3SmartShelfLegacy23TagBackwardsCompat(t *testing.T) {
	// Construct a legacy 23-tag opSmartShelf payload (including retired tags 9..12, omitting tags 24..40).
	orig := smartShelfRecord{
		user: 1,
		shelf: model.SmartShelf{
			ID:           1,
			Name:         "Legacy Classics",
			HasStatus:    true,
			Status:       model.StatusFinished,
			ShelfSlot:    -1,
			Format:       model.FormatPrint,
			YearFinished: 2025,
			MinRating:    16,
			MaxRating:    20,
			OwnedOnly:    true,
			MinPages:     200,
			MaxPages:     800,
			MinPubYear:   1800,
			MaxPubYear:   1950,
			Author:       "Dumas",
			Series:       "Classics",
			Query:        "Monte",
			Sort:         "rating_desc",
		},
	}
	var enc codec
	s := &orig.shelf
	legacyMood, legacyGenre := uint64(0x0800), uint64(0x0004)
	legacyPace, legacyFocus := uint8(2), uint8(1)
	enc.fields(&orig.user, &s.ID, &s.Name, &s.HasStatus, (*uint8)(&s.Status), &s.ShelfSlot,
		(*uint8)(&s.Format), &s.YearFinished, &legacyMood, &legacyPace, &legacyFocus,
		&legacyGenre, (*uint8)(&s.MinRating), (*uint8)(&s.MaxRating), &s.OwnedOnly,
		&s.MinPages, &s.MaxPages, &s.MinPubYear, &s.MaxPubYear, &s.Author, &s.Series, &s.Query, &s.Sort)
	equal(t, enc.bad, false)

	// Decode via codec.record: retired tags 9..12 are skipped and trailing fields default to zero values.
	var decoded smartShelfRecord
	dec := codec{src: enc.dst, decoding: true}
	dec.record(&decoded)
	equal(t, dec.bad, false)
	equal(t, decoded, orig)
	equal(t, decoded.shelf.FavoriteOnly, false)
	equal(t, decoded.shelf.Contributor, "")
	equal(t, decoded.shelf.DNFKind, model.DNFUnspecified)
	equal(t, decoded.shelf.AbridgedFilter, model.AbridgedFilterAny)
	equal(t, decoded.shelf.HasNotes, false)
	equal(t, decoded.shelf.HasQuote, false)

	// Decode via decodeBatchSubRecord as well.
	subRec, uid, err := decodeBatchSubRecord(opSmartShelf, enc.dst)
	check(t, err)
	equal(t, uid, uint32(1))
	equal(t, *subRec.(*smartShelfRecord), orig)
}

func TestPhase3SmartShelfLegacySortBackwardsCompat(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	u := capture(s.CreateUser(model.User{Key: "legacy-sort-u1", Handle: "legacysort"})).must(t)

	shDeleted := capture(s.PutSmartShelf(u.ID, model.SmartShelf{
		Name:      "Legacy Deleted Sort",
		ShelfSlot: -1,
		Sort:      "deleted_desc",
	})).must(t)
	shCustom32 := capture(s.PutSmartShelf(u.ID, model.SmartShelf{
		Name:      "Legacy 32B Sort",
		ShelfSlot: -1,
		Sort:      strings.Repeat("s", 32),
	})).must(t)
	if _, err := s.PutSmartShelf(u.ID, model.SmartShelf{
		Name:      "Too Long Sort",
		ShelfSlot: -1,
		Sort:      strings.Repeat("s", 33),
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("PutSmartShelf(33B sort): got err=%v, want ErrInvalid", err)
	}

	want := []model.SmartShelf{shDeleted, shCustom32}
	assertShelves := func(st *Store, phase string) {
		t.Helper()
		check(t, st.ViewLibrary(u.ID, func(v LibraryView) error {
			equal(t, v.SmartShelves(), want)
			return nil
		}))
		if err := st.VerifyInvariants(); err != nil {
			t.Fatalf("%s: VerifyInvariants: %v", phase, err)
		}
	}

	assertShelves(s, "live")
	check(t, s.Close())

	// WAL-only replay reopen.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	assertShelves(s, "wal-replay")

	// PZU1 flush + PZS1 v2 Compact + cold reopen + hydrate.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	equal(t, s.libs[u.ID].state, stateCold)
	assertShelves(s, "pzs1-v2-cold-hydrate")
	check(t, s.Close())
}

func TestPhase3SmartShelfCodecFailClosed(t *testing.T) {
	base := smartShelfRecord{
		user: 1,
		shelf: model.SmartShelf{
			ID:        1,
			Name:      "Codec Check",
			ShelfSlot: -1,
		},
	}
	basePayload, err := encode(nil, &base)
	check(t, err)

	// Boundary check: 128-byte Contributor is accepted by codec.record.
	ok128 := setTLV(parseTLVs(t, basePayload), 25, bytes.Repeat([]byte("a"), 128))
	var decOK smartShelfRecord
	cOK := codec{src: buildTLVs(ok128), decoding: true}
	cOK.record(&decOK)
	equal(t, cOK.bad, false)
	equal(t, len(decOK.shelf.Contributor), 128)

	// Invalid values on tags 24..29 must mark c.bad = true and fail decodeBatchSubRecord with ErrCorrupt.
	badCases := []struct {
		name string
		tag  byte
		val  []byte
	}{
		{"invalid_favorite_only_bool", 24, []byte{2}},
		{"contributor_129_bytes", 25, bytes.Repeat([]byte("a"), 129)},
		{"invalid_dnf_kind", 26, encodeUvarintBytes(uint64(model.DNFSoft + 1))},
		{"invalid_has_notes_bool", 28, []byte{2}},
		{"invalid_has_quote_bool", 29, []byte{2}},
		{"invalid_genre_include_bit27", 30, encodeUvarintBytes(1 << 27)},
		{"invalid_profile_include_bit12", 32, encodeUvarintBytes(1 << 12)},
		{"invalid_profile_exclude_unknown_bit", 33, encodeUvarintBytes(uint64(model.ProfileFilterPaceUnknown))},
		{"invalid_tone_include_bit5", 34, encodeUvarintBytes(0x20)},
		{"invalid_taxonomy_flags_bit4", 36, encodeUvarintBytes(0x10)},
		{"invalid_abridged_filter", 37, encodeUvarintBytes(uint64(model.AbridgedFilterUnknown + 1))},
		{"language_33_bytes", 38, bytes.Repeat([]byte("e"), 33)},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := buildTLVs(setTLV(parseTLVs(t, basePayload), tc.tag, tc.val))
			var rec smartShelfRecord
			c := codec{src: mutated, decoding: true}
			c.record(&rec)
			if !c.bad {
				t.Fatalf("codec.record accepted %s", tc.name)
			}
			if _, _, err := decodeBatchSubRecord(opSmartShelf, mutated); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("decodeBatchSubRecord(%s) = %v, want ErrCorrupt", tc.name, err)
			}
		})
	}
}
