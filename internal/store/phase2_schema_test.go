package store

import (
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"hashbooks/internal/model"
)

func TestProgressLogSize24Bytes(t *testing.T) {
	if got := unsafe.Sizeof(model.ProgressLog{}); got != 24 {
		t.Fatalf("unsafe.Sizeof(model.ProgressLog{}) = %d, want 24", got)
	}
}

func TestPhase2SchemaRoundTripAllPaths(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	w1 := capture(s.PutWork(model.Work{Key: "/works/OL1W", Title: "Dune", Authors: []string{"Frank Herbert"}})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL2W", Title: "Foundation", Authors: []string{"Isaac Asimov"}})).must(t)

	ed1 := capture(s.PutEdition(model.Edition{
		WorkID:       w1.ID,
		Title:        "Dune Unabridged Audio",
		Format:       model.FormatAudiobook,
		Abridged:     model.AbridgedUnabridged,
		AudioSeconds: 75600,
	})).must(t)
	ed2 := capture(s.PutEdition(model.Edition{
		WorkID:   w2.ID,
		Title:    "Foundation Abridged",
		Format:   model.FormatAudiobook,
		Abridged: model.AbridgedYes,
	})).must(t)
	equal(t, ed1.Abridged, model.AbridgedUnabridged)
	equal(t, ed2.Abridged, model.AbridgedYes)

	u := capture(s.CreateUser(model.User{Key: "phase2-u1", Handle: "phase2reader"})).must(t)

	// 1. Direct PutUserBook + CommitUserBookReading with Reflection, Rating, DNFKind, and DNFReason.
	dnfReason := "Pacing stalled in act two"
	longReflection := strings.Repeat("Deep reflection on narrative structure and themes. ", 120)
	b1, r1, err := s.CommitUserBookReading(u.ID, UserBookReadingCommit{
		Book: model.UserBook{
			WorkID:       w1.ID,
			EditionID:    ed1.ID,
			Status:       model.StatusDNF,
			Rating:       18,
			Favorite:     true,
			FavoriteRank: 1,
			AddedAt:      1700000001,
			UpdatedAt:    1700000010,
		},
		Read: &model.ReadThrough{
			WorkID:      w1.ID,
			EditionID:   ed1.ID,
			Outcome:     model.OutcomeDNF,
			DNFKind:     model.DNFSoft,
			Rating:      14, // distinct from UserBook.Rating (18)
			StartedDate: 20260101,
			EndedDate:   20260110,
			DNFPercent:  45,
			DNFPages:    220,
			Reflection:  longReflection,
		},
		DNFReason: &dnfReason,
	})
	check(t, err)
	equal(t, b1.Favorite, true)
	equal(t, b1.FavoriteRank, uint8(1))
	equal(t, r1.DNFKind, model.DNFSoft)
	equal(t, r1.Rating, model.Rating(14))
	equal(t, r1.Reflection, longReflection)

	// 2. Second book created with soft-delete timestamp, then atomic PutUserBooks rank displacement.
	b2 := capture(s.PutUserBook(u.ID, model.UserBook{
		WorkID:    w2.ID,
		EditionID: ed2.ID,
		Status:    model.StatusFinished,
		Favorite:  true,
		AddedAt:   1700000002,
		UpdatedAt: 1700000020,
		DeletedAt: 1700000099,
	})).must(t)
	equal(t, b2.DeletedAt, int64(1700000099))

	// Atomic rank displacement via PutUserBooks (single opBatch frame -> LSN increments by 1).
	lsnBefore := s.LSN()
	b1Moved := b1
	b1Moved.FavoriteRank = 2
	b2Pinned := b2
	b2Pinned.FavoriteRank = 1
	b2Pinned.DeletedAt = 1700000123
	updatedBooks := capture(s.PutUserBooks(u.ID, []model.UserBook{b1Moved, b2Pinned})).must(t)
	equal(t, len(updatedBooks), 2)
	equal(t, s.LSN(), lsnBefore+1)

	// 3. CommitUserProgress with UnitAnnotation (Value > 100 allowed) + structured ProgressNote records
	// covering all three valid AnchorUnit values (UnitPages, UnitPercent, UnitAudioSeconds).
	quoteNote := model.ProgressNote{
		Kind:       model.NoteQuote,
		AnchorUnit: model.UnitPages,
		Location:   "p. 47",
		Text:       "Fear is the mind-killer.",
	}
	progRes := capture(s.CommitUserProgress(u.ID, UserProgressCommit{
		Log: model.ProgressLog{
			ReadThroughID: r1.ID,
			LoggedAt:      1700000200,
			Unit:          model.UnitAnnotation,
			Value:         250, // > 100 is valid for UnitAnnotation
		},
		NoteRecord: &quoteNote,
	})).must(t)
	equal(t, progRes.Log.Unit, model.UnitAnnotation)
	equal(t, progRes.Log.Value, uint32(250))

	// Percent-anchored annotation note.
	percentNote := model.ProgressNote{
		Kind:       model.NoteQuote,
		AnchorUnit: model.UnitPercent,
		Location:   "42%",
		Text:       "Midpoint turn.",
	}
	progResPct := capture(s.CommitUserProgress(u.ID, UserProgressCommit{
		Log: model.ProgressLog{
			ReadThroughID: r1.ID,
			LoggedAt:      1700000250,
			Unit:          model.UnitAnnotation,
			Value:         42,
		},
		NoteRecord: &percentNote,
	})).must(t)

	// Audio-seconds-anchored thought annotation + legacy text-only progress note.
	thoughtNote := model.ProgressNote{
		Kind:       model.NoteThought,
		AnchorUnit: model.UnitAudioSeconds,
		Location:   "01:23:10",
		Text:       "Great voice acting in this chapter.",
	}
	progRes2 := capture(s.CommitUserProgress(u.ID, UserProgressCommit{
		Log: model.ProgressLog{
			ReadThroughID: r1.ID,
			LoggedAt:      1700000300,
			Unit:          model.UnitAnnotation,
			Value:         4990,
		},
		NoteRecord: &thoughtNote,
	})).must(t)

	progRes3 := capture(s.CommitUserProgress(u.ID, UserProgressCommit{
		Log: model.ProgressLog{
			ReadThroughID: r1.ID,
			LoggedAt:      1700000400,
			Unit:          model.UnitPages,
			Value:         50,
		},
		Note: "Legacy text-only note",
	})).must(t)

	// 4. CommitImportBatch with Reflection string + verify EstimateImportBatchWALBytes accounts for Reflection.
	w3 := capture(s.PutWork(model.Work{Key: "/works/OL3W", Title: "Hyperion"})).must(t)
	importReflection := strings.Repeat("Imported read reflection text. ", 200)
	impCommit := ImportBatchCommit{
		Books: []ImportBookCommit{
			{
				Book: &model.UserBook{
					WorkID:       w3.ID,
					Status:       model.StatusFinished,
					Favorite:     true,
					FavoriteRank: 5,
					AddedAt:      1700000500,
				},
				Reads: []model.ReadThrough{
					{
						WorkID:      w3.ID,
						Outcome:     model.OutcomeFinished,
						DNFKind:     model.DNFUnspecified,
						Rating:      20,
						StartedDate: 20260201,
						EndedDate:   20260214,
						Reflection:  importReflection,
					},
				},
			},
		},
	}
	estBytes := EstimateImportBatchWALBytes(impCommit)
	if estBytes < uint64(len(importReflection)) {
		t.Fatalf("EstimateImportBatchWALBytes(%d) did not account for ReadThrough.Reflection (%d bytes)", estBytes, len(importReflection))
	}
	check(t, s.CommitImportBatch(u.ID, impCommit))

	assertAllState := func(st *Store, phase string) {
		t.Helper()
		gotEd1, ok := st.GetEdition(ed1.ID)
		equal(t, ok, true)
		equal(t, gotEd1.Abridged, model.AbridgedUnabridged)
		gotEd2, ok := st.GetEdition(ed2.ID)
		equal(t, ok, true)
		equal(t, gotEd2.Abridged, model.AbridgedYes)

		check(t, st.ViewLibrary(u.ID, func(v LibraryView) error {
			gb1, ok := v.GetBook(w1.ID)
			equal(t, ok, true)
			equal(t, gb1.Favorite, true)
			equal(t, gb1.FavoriteRank, uint8(2))
			equal(t, gb1.DeletedAt, int64(0))

			gb2, ok := v.GetBook(w2.ID)
			equal(t, ok, true)
			equal(t, gb2.Favorite, true)
			equal(t, gb2.FavoriteRank, uint8(1))
			equal(t, gb2.DeletedAt, int64(1700000123))

			gb3, ok := v.GetBook(w3.ID)
			equal(t, ok, true)
			equal(t, gb3.Favorite, true)
			equal(t, gb3.FavoriteRank, uint8(5))

			var r1s []model.ReadThrough
			v.ReadThroughs(gb1.ID, func(r model.ReadThrough) bool {
				r1s = append(r1s, r)
				return true
			})
			equal(t, len(r1s), 1)
			equal(t, r1s[0].DNFKind, model.DNFSoft)
			equal(t, r1s[0].Rating, model.Rating(14))
			equal(t, r1s[0].Reflection, longReflection)

			reason, ok := v.DNFReason(r1s[0].ID)
			equal(t, ok, true)
			equal(t, reason, dnfReason)

			var logs []model.ProgressLog
			v.ProgressLogs(r1s[0].ID, func(p model.ProgressLog) bool {
				logs = append(logs, p)
				return true
			})
			equal(t, len(logs), 4)
			equal(t, logs[0].Unit, model.UnitAnnotation)
			equal(t, logs[0].Value, uint32(250))
			equal(t, logs[1].Unit, model.UnitAnnotation)
			equal(t, logs[1].Value, uint32(42))
			equal(t, logs[2].Unit, model.UnitAnnotation)
			equal(t, logs[2].Value, uint32(4990))
			equal(t, logs[3].Unit, model.UnitPages)
			equal(t, logs[3].Value, uint32(50))

			gotNote1, ok := v.ProgressNoteRecord(progRes.Log.ID)
			equal(t, ok, true)
			equal(t, gotNote1, quoteNote)
			gotNote1Text, ok := v.ProgressNote(progRes.Log.ID)
			equal(t, ok, true)
			equal(t, gotNote1Text, quoteNote.Text)

			gotNotePct, ok := v.ProgressNoteRecord(progResPct.Log.ID)
			equal(t, ok, true)
			equal(t, gotNotePct, percentNote)

			gotNote2, ok := v.ProgressNoteRecord(progRes2.Log.ID)
			equal(t, ok, true)
			equal(t, gotNote2, thoughtNote)

			gotNote3, ok := v.ProgressNoteRecord(progRes3.Log.ID)
			equal(t, ok, true)
			equal(t, gotNote3, model.ProgressNote{Kind: model.NoteThought, AnchorUnit: model.UnitPages, Text: "Legacy text-only note"})

			var r3s []model.ReadThrough
			v.ReadThroughs(gb3.ID, func(r model.ReadThrough) bool {
				r3s = append(r3s, r)
				return true
			})
			equal(t, len(r3s), 1)
			equal(t, r3s[0].Rating, model.Rating(20))
			equal(t, r3s[0].Reflection, importReflection)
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

	// Path B: PZU1 flush + eviction to stateCold + cold hydration.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	// Confirm user slot starts stateCold after v2 snapshot reopen, then hydrates cleanly.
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
	// Hydrate user so compactV1 writes all records inline.
	assertAllState(sv1, "pre-v1-compact")
	check(t, sv1.compactV1())
	check(t, sv1.Close())
	sv1 = capture(Open(v1Dir, Options{DisableSync: true})).must(t)
	assertAllState(sv1, "pzs1-v1-reopen")
	check(t, sv1.Close())
}

func TestPhase2ProgressNoteLifecycleAndValidation(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })

	w := capture(s.PutWork(model.Work{Title: "Note Test"})).must(t)
	ed := capture(s.PutEdition(model.Edition{WorkID: w.ID, Format: model.FormatPrint})).must(t)
	u := capture(s.CreateUser(model.User{Key: "note-u", Handle: "noteuser"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusReading})).must(t)
	rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID, EditionID: ed.ID})).must(t)
	pl := capture(s.AppendProgress(u.ID, model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation, Value: 12})).must(t)

	// PutProgressNoteRecord create -> update -> clear via zero struct -> re-add -> clear via legacy PutProgressNote("").
	n1 := model.ProgressNote{Kind: model.NoteQuote, Location: "ch. 3", Text: "First quote"}
	check(t, s.PutProgressNoteRecord(u.ID, pl.ID, n1))
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, true)
		equal(t, got, n1)
		txt, ok := v.ProgressNote(pl.ID)
		equal(t, ok, true)
		equal(t, txt, n1.Text)
		return nil
	}))

	// Clear via zero ProgressNote.
	check(t, s.PutProgressNoteRecord(u.ID, pl.ID, model.ProgressNote{}))
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		_, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, false)
		return nil
	}))

	// Location-only bookmark survives without Text.
	nLoc := model.ProgressNote{Kind: model.NoteThought, Location: "p. 99"}
	check(t, s.PutProgressNoteRecord(u.ID, pl.ID, nLoc))
	check(t, s.Compact())
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, true)
		equal(t, got, nLoc)
		return nil
	}))

	// Legacy PutProgressNote("") clears it completely.
	check(t, s.PutProgressNote(u.ID, pl.ID, ""))
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		_, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, false)
		return nil
	}))

	// Validation rejections.
	expect(t, s.PutProgressNoteRecord(u.ID, pl.ID, model.ProgressNote{Kind: model.NoteQuote + 1, Text: "bad"}), ErrInvalid)
	_, err := s.CommitUserProgress(u.ID, UserProgressCommit{
		Log:        model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation},
		Note:       "conflict",
		NoteRecord: &n1,
	})
	expect(t, err, ErrInvalid)
	_, err = s.CommitUserProgress(u.ID, UserProgressCommit{
		Log:        model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation},
		NoteRecord: &model.ProgressNote{Kind: model.NoteQuote + 1, Text: "bad"},
	})
	expect(t, err, ErrInvalid)

	// Model/store validation rejections for all new fields.
	_, err = s.PutEdition(model.Edition{WorkID: w.ID, Abridged: model.AbridgedYes + 1})
	expect(t, err, ErrInvalid)
	_, err = s.PutUserBook(u.ID, model.UserBook{ID: b.ID, WorkID: w.ID, DeletedAt: -1})
	expect(t, err, ErrInvalid)
	_, err = s.PutUserBook(u.ID, model.UserBook{ID: b.ID, WorkID: w.ID, FavoriteRank: model.MaxPinnedFavorites + 1})
	expect(t, err, ErrInvalid)
	_, err = s.PutReadThrough(u.ID, model.ReadThrough{ID: rt.ID, UserBookID: b.ID, WorkID: w.ID, DNFKind: model.DNFSoft + 1})
	expect(t, err, ErrInvalid)
	_, err = s.PutReadThrough(u.ID, model.ReadThrough{ID: rt.ID, UserBookID: b.ID, WorkID: w.ID, Rating: 21})
	expect(t, err, ErrInvalid)
	_, err = s.AppendProgress(u.ID, model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitPercent, Value: 101})
	expect(t, err, ErrInvalid)
	_, err = s.AppendProgress(u.ID, model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation + 1, Value: 0})
	expect(t, err, ErrInvalid)

	// PutUserBooks all-or-nothing rollback when second book is invalid.
	w2 := capture(s.PutWork(model.Work{Title: "Second"})).must(t)
	bValid := b
	bValid.Favorite = true
	bValid.FavoriteRank = 1
	bBad := model.UserBook{WorkID: w2.ID, FavoriteRank: model.MaxPinnedFavorites + 1}
	_, err = s.PutUserBooks(u.ID, []model.UserBook{bValid, bBad})
	expect(t, err, ErrInvalid)
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.GetBook(w.ID)
		equal(t, ok, true)
		equal(t, got.Favorite, false)
		equal(t, got.FavoriteRank, uint8(0))
		_, ok2 := v.GetBook(w2.ID)
		equal(t, ok2, false)
		return nil
	}))
}

func TestSeedBuilderEditionAbridged(t *testing.T) {
	dir := t.TempDir()
	b := capture(NewSeedBuilder(dir)).must(t)
	wid := capture(b.AddWork(model.Work{Title: "Seeded Audio"})).must(t)
	eid := capture(b.AddEdition(model.Edition{
		WorkID:   wid,
		Format:   model.FormatAudiobook,
		Abridged: model.AbridgedUnabridged,
	})).must(t)
	_, err := b.AddEdition(model.Edition{
		WorkID:   wid,
		Format:   model.FormatAudiobook,
		Abridged: model.AbridgedYes + 1,
	})
	expect(t, err, ErrInvalid)
	_ = capture(b.Close()).must(t)

	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	ed, ok := s.GetEdition(eid)
	equal(t, ok, true)
	equal(t, ed.Abridged, model.AbridgedUnabridged)
	check(t, s.VerifyInvariants())
}

func TestPhase2ProgressNoteAnchorUnitCompatAndValidation(t *testing.T) {
	// 1. Legacy 3-tag and 5-tag opProgressNote payloads decode with AnchorUnit == UnitPages (0).
	encLegacy := func(fields ...any) []byte {
		var c codec
		c.fields(fields...)
		if c.bad {
			t.Fatal("legacy encode failed")
		}
		return c.dst
	}
	u1, log1, txt, kind, loc := uint32(1), uint32(7), "legacy note", uint8(model.NoteQuote), "p. 12"
	for _, tc := range []struct {
		name    string
		payload []byte
		want    model.ProgressNote
	}{
		{
			name:    "3-tag",
			payload: encLegacy(&u1, &log1, &txt),
			want:    model.ProgressNote{Kind: model.NoteThought, AnchorUnit: model.UnitPages, Text: txt},
		},
		{
			name:    "5-tag",
			payload: encLegacy(&u1, &log1, &txt, &kind, &loc),
			want:    model.ProgressNote{Kind: model.NoteQuote, AnchorUnit: model.UnitPages, Location: loc, Text: txt},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rec progressNoteRecord
			c := codec{src: tc.payload, decoding: true}
			c.record(&rec)
			if c.bad {
				t.Fatalf("codec rejected valid %s opProgressNote", tc.name)
			}
			equal(t, rec.user, u1)
			equal(t, rec.id, log1)
			equal(t, rec.note, tc.want)

			subRec, gotUser, err := decodeBatchSubRecord(opProgressNote, tc.payload)
			check(t, err)
			equal(t, gotUser, u1)
			equal(t, subRec.(*progressNoteRecord).note, tc.want)

			var lastSmart, seenActive uint32
			if !validatePZU1RecordStructural(opProgressNote, tc.payload, 0, &lastSmart, &seenActive) {
				t.Fatalf("validatePZU1RecordStructural rejected valid %s opProgressNote", tc.name)
			}
		})
	}

	// 2. Corrupt 6-tag payloads with AnchorUnit == UnitAnnotation (3) or >= 4 fail closed
	// across codec decoding, decodeBatchSubRecord, and validatePZU1RecordStructural.
	for _, badUnit := range []model.ProgressUnit{model.UnitAnnotation, model.UnitAnnotation + 1, 255} {
		raw := capture(encode(nil, &progressNoteRecord{
			user: 1,
			id:   7,
			note: model.ProgressNote{Kind: model.NoteQuote, AnchorUnit: badUnit, Location: "p. 1", Text: "x"},
		})).must(t)

		var rec progressNoteRecord
		c := codec{src: raw, decoding: true}
		c.record(&rec)
		if !c.bad {
			t.Fatalf("codec accepted invalid AnchorUnit=%d", badUnit)
		}
		_, _, err := decodeBatchSubRecord(opProgressNote, raw)
		expect(t, err, ErrCorrupt)

		var lastSmart, seenActive uint32
		if validatePZU1RecordStructural(opProgressNote, raw, 0, &lastSmart, &seenActive) {
			t.Fatalf("validatePZU1RecordStructural accepted invalid AnchorUnit=%d", badUnit)
		}
	}

	// 3. Live validation + AnchorUnit-only bookmark persistence & clearing.
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	w := capture(s.PutWork(model.Work{Title: "Anchor Test"})).must(t)
	u := capture(s.CreateUser(model.User{Key: "anchor-u", Handle: "anchoruser"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading})).must(t)
	rt := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID})).must(t)
	pl := capture(s.AppendProgress(u.ID, model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation, Value: 55})).must(t)

	for _, badUnit := range []model.ProgressUnit{model.UnitAnnotation, model.UnitAnnotation + 1} {
		badNote := model.ProgressNote{Kind: model.NoteThought, AnchorUnit: badUnit, Text: "bad"}
		expect(t, s.PutProgressNoteRecord(u.ID, pl.ID, badNote), ErrInvalid)
		_, err := s.CommitUserProgress(u.ID, UserProgressCommit{
			Log:        model.ProgressLog{ReadThroughID: rt.ID, Unit: model.UnitAnnotation, Value: 10},
			NoteRecord: &badNote,
		})
		expect(t, err, ErrInvalid)
		_, err = s.CommitUserBookBundle(u.ID, UserBookBundle{
			Notes: []ProgressNoteUpdate{{ProgressLogID: pl.ID, Note: badNote}},
		})
		expect(t, err, ErrInvalid)
	}

	// AnchorUnit-only bookmark (no text/location, Kind == NoteThought) survives Compact + reopen.
	anchorOnly := model.ProgressNote{AnchorUnit: model.UnitPercent}
	check(t, s.PutProgressNoteRecord(u.ID, pl.ID, anchorOnly))
	check(t, s.Compact())
	check(t, s.Close())

	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		got, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, true)
		equal(t, got, anchorOnly)
		return nil
	}))
	check(t, s.PutProgressNote(u.ID, pl.ID, ""))
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		_, ok := v.ProgressNoteRecord(pl.ID)
		equal(t, ok, false)
		return nil
	}))
	check(t, s.VerifyInvariants())
}

func TestCommitUserBookBundleAtomicAndRollback(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)

	w1 := capture(s.PutWork(model.Work{Key: "/works/OL101W", Title: "Book One"})).must(t)
	w2 := capture(s.PutWork(model.Work{Key: "/works/OL102W", Title: "Book Two"})).must(t)
	w3 := capture(s.PutWork(model.Work{Key: "/works/OL103W", Title: "Book Three"})).must(t)
	w4 := capture(s.PutWork(model.Work{Key: "/works/OL104W", Title: "Book Four"})).must(t)

	u1 := capture(s.CreateUser(model.User{Key: "bundle-u1", Handle: "bundleone"})).must(t)
	u2 := capture(s.CreateUser(model.User{Key: "bundle-u2", Handle: "bundletwo"})).must(t)

	b1 := capture(s.PutUserBook(u1.ID, model.UserBook{
		WorkID:       w1.ID,
		Status:       model.StatusFinished,
		Favorite:     true,
		FavoriteRank: 1,
		AddedAt:      1700000001,
	})).must(t)
	b2 := capture(s.PutUserBook(u1.ID, model.UserBook{
		WorkID:  w2.ID,
		Status:  model.StatusReading,
		AddedAt: 1700000002,
	})).must(t)
	r1 := capture(s.PutReadThrough(u1.ID, model.ReadThrough{
		UserBookID: b1.ID,
		WorkID:     w1.ID,
		Outcome:    model.OutcomeFinished,
		Reflection: "Initial reflection",
	})).must(t)
	pl1 := capture(s.AppendProgress(u1.ID, model.ProgressLog{
		ReadThroughID: r1.ID,
		LoggedAt:      1700000010,
		Unit:          model.UnitAnnotation,
		Value:         40,
	})).must(t)

	// Other user's book/read/log for cross-tenant isolation tests.
	u2Book := capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: w1.ID, Status: model.StatusReading})).must(t)
	u2Read := capture(s.PutReadThrough(u2.ID, model.ReadThrough{UserBookID: u2Book.ID, WorkID: w1.ID})).must(t)
	u2Log := capture(s.AppendProgress(u2.ID, model.ProgressLog{ReadThroughID: u2Read.ID, Unit: model.UnitPages, Value: 10})).must(t)

	// 1. Atomic single-opBatch commit: target book + displaced FavoriteRank book + text + new read + DNFReason + note.
	lsnBefore := s.LSN()
	b2Pinned := b2
	b2Pinned.Status = model.StatusDNF
	b2Pinned.Favorite = true
	b2Pinned.FavoriteRank = 1
	b2Pinned.UpdatedAt = 1700000100
	b1Displaced := b1
	b1Displaced.FavoriteRank = 0
	b1Displaced.UpdatedAt = 1700000100

	bundle1 := UserBookBundle{
		Books: []model.UserBook{b2Pinned, b1Displaced},
		Texts: []model.UserBookText{{
			UserBookID:         b2.ID,
			ReviewText:         "Pinned #1 despite DNF",
			PrivateNotes:       "Revisit next year",
			ContentWarningNote: "Spoilers",
		}},
		Reads: []model.ReadThrough{{
			UserBookID:  b2.ID,
			WorkID:      w2.ID,
			Outcome:     model.OutcomeDNF,
			DNFKind:     model.DNFSoft,
			Rating:      12,
			StartedDate: 20260105,
			EndedDate:   20260115,
			DNFPercent:  35,
			Reflection:  "Good start, slow middle",
		}},
		DNFReasons: []ReadReasonUpdate{{
			ReadThroughID: 0, // links to sole newly created ReadThrough above
			Text:          "Lost momentum in part 2",
		}},
		Notes: []ProgressNoteUpdate{{
			ProgressLogID: pl1.ID,
			Note: model.ProgressNote{
				Kind:       model.NoteQuote,
				AnchorUnit: model.UnitPercent,
				Location:   "40%",
				Text:       "Updated note in same bundle",
			},
		}},
	}
	equal(t, bundle1.OpCount(), 6)
	res1 := capture(s.CommitUserBookBundle(u1.ID, bundle1)).must(t)
	equal(t, s.LSN(), lsnBefore+1) // single opBatch WAL frame
	equal(t, len(res1.Books), 2)
	equal(t, res1.Books[0].ID, b2.ID)
	equal(t, res1.Books[1].ID, b1.ID)
	equal(t, len(res1.Reads), 1)
	if res1.Reads[0].ID == 0 {
		t.Fatal("expected allocated ReadThrough ID in UserBookBundleResult")
	}
	b2ReadID := res1.Reads[0].ID

	// 2. Creating a NEW book (ID == 0) + displacing an existing FavoriteRank book + zero-ID linked Text/Read/DNFReason.
	lsnBefore = s.LSN()
	b2Displaced := res1.Books[0]
	b2Displaced.FavoriteRank = 0
	resNew := capture(s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{
			{
				WorkID:       w3.ID,
				Status:       model.StatusDNF,
				Favorite:     true,
				FavoriteRank: 1,
				AddedAt:      1700000200,
				UpdatedAt:    1700000200,
			},
			b2Displaced,
		},
		Texts: []model.UserBookText{{
			UserBookID: 0, // links to sole newly created book (w3)
			ReviewText: "New favorite #1",
		}},
		Reads: []model.ReadThrough{{
			UserBookID: 0, // links to sole newly created book (w3)
			WorkID:     w3.ID,
			Outcome:    model.OutcomeDNF,
			DNFKind:    model.DNFHard,
			Reflection: "Short but memorable",
		}},
		DNFReasons: []ReadReasonUpdate{{
			ReadThroughID: 0, // links to sole newly created read
			Text:          "Too bleak",
		}},
	})).must(t)
	equal(t, s.LSN(), lsnBefore+1)
	equal(t, len(resNew.Books), 2)
	equal(t, resNew.Books[0].WorkID, w3.ID)
	equal(t, resNew.Books[1].ID, b2.ID)
	if resNew.Books[0].ID == 0 || resNew.Reads[0].ID == 0 {
		t.Fatalf("expected allocated IDs for new book/read, got %+v", resNew)
	}
	equal(t, resNew.Reads[0].UserBookID, resNew.Books[0].ID)
	b3 := resNew.Books[0]
	r3 := resNew.Reads[0]

	// 3. Rollback on invalid sub-ops: ZERO mutations applied and LSN unchanged.
	lsnBefore = s.LSN()
	b3Attempt := b3
	b3Attempt.FavoriteRank = 0
	b1Attempt := b1Displaced
	b1Attempt.FavoriteRank = 1

	// 3a. Last sub-op (ProgressNote) references nonexistent log ID -> ErrNotFound in Phase 1 staging.
	_, err := s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt, b3Attempt},
		Texts: []model.UserBookText{{UserBookID: b1.ID, ReviewText: "SHOULD NOT COMMIT"}},
		Reads: []model.ReadThrough{{UserBookID: b1.ID, WorkID: w1.ID, Outcome: model.OutcomeFinished, Reflection: "SHOULD NOT COMMIT"}},
		DNFReasons: []ReadReasonUpdate{{
			ReadThroughID: 0,
			Text:          "SHOULD NOT COMMIT",
		}},
		Notes: []ProgressNoteUpdate{{
			ProgressLogID: 999999,
			Note:          model.ProgressNote{Text: "dangling log"},
		}},
	})
	expect(t, err, ErrNotFound)

	// 3b. Last sub-op (ProgressNote) targets another user's log -> ErrForbidden in Phase 1 staging.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt, b3Attempt},
		Texts: []model.UserBookText{{UserBookID: b1.ID, ReviewText: "SHOULD NOT COMMIT"}},
		Notes: []ProgressNoteUpdate{{
			ProgressLogID: u2Log.ID,
			Note:          model.ProgressNote{Text: "cross-tenant"},
		}},
	})
	expect(t, err, ErrForbidden)

	// 3c. Last sub-op (DNFReason) targets another user's read -> ErrForbidden in Phase 1 staging.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books:      []model.UserBook{b1Attempt, b3Attempt},
		DNFReasons: []ReadReasonUpdate{{ReadThroughID: u2Read.ID, Text: "cross-tenant"}},
	})
	expect(t, err, ErrForbidden)

	// 3d. Invalid ReadThrough (EndedDate < StartedDate) after valid Books + Texts -> ErrInvalid in Phase 1 staging.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt, b3Attempt},
		Texts: []model.UserBookText{{UserBookID: b1.ID, ReviewText: "SHOULD NOT COMMIT"}},
		Reads: []model.ReadThrough{{
			UserBookID:  b1.ID,
			WorkID:      w1.ID,
			StartedDate: 20260510,
			EndedDate:   20260501,
		}},
	})
	expect(t, err, ErrInvalid)

	// 3e. Invalid Note AnchorUnit -> ErrInvalid.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt, b3Attempt},
		Notes: []ProgressNoteUpdate{{
			ProgressLogID: pl1.ID,
			Note:          model.ProgressNote{AnchorUnit: model.UnitAnnotation, Text: "bad"},
		}},
	})
	expect(t, err, ErrInvalid)

	// 3f. Empty bundle, > 256 sub-ops, > 16 MiB payload, cross-user UserID, and ambiguous zero-ID links.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{})
	expect(t, err, ErrInvalid)

	tooManyNotes := make([]ProgressNoteUpdate, ImportBatchMaxOps+1)
	for i := range tooManyNotes {
		tooManyNotes[i] = ProgressNoteUpdate{ProgressLogID: pl1.ID, Note: model.ProgressNote{Text: "x"}}
	}
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{Notes: tooManyNotes})
	expect(t, err, ErrInvalid)

	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt},
		Texts: []model.UserBookText{{
			UserBookID: b1.ID,
			ReviewText: strings.Repeat("A", ImportBatchMaxPayload+1),
		}},
	})
	expect(t, err, ErrInvalid)

	wrongOwnerBook := b1Attempt
	wrongOwnerBook.UserID = u2.ID
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{Books: []model.UserBook{wrongOwnerBook}})
	expect(t, err, ErrForbidden)

	// Ambiguous zero-ID Text when 2 existing books are in Books.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books: []model.UserBook{b1Attempt, b3Attempt},
		Texts: []model.UserBookText{{UserBookID: 0, ReviewText: "ambiguous"}},
	})
	expect(t, err, ErrInvalid)

	// Ambiguous zero-ID DNFReason when 0 reads are in Reads.
	_, err = s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books:      []model.UserBook{b1Attempt},
		DNFReasons: []ReadReasonUpdate{{ReadThroughID: 0, Text: "no read"}},
	})
	expect(t, err, ErrInvalid)

	// Verify ZERO mutations occurred across all rejected calls.
	equal(t, s.LSN(), lsnBefore)
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		gb1, _ := v.GetBook(w1.ID)
		equal(t, gb1.FavoriteRank, uint8(0))
		_, hasT1 := v.BookText(b1.ID)
		equal(t, hasT1, false)
		gb3, _ := v.GetBook(w3.ID)
		equal(t, gb3.FavoriteRank, uint8(1))
		gotN1, ok := v.ProgressNoteRecord(pl1.ID)
		equal(t, ok, true)
		equal(t, gotN1.Text, "Updated note in same bundle")
		equal(t, gotN1.AnchorUnit, model.UnitPercent)
		var r1Count int
		v.ReadThroughs(b1.ID, func(model.ReadThrough) bool {
			r1Count++
			return true
		})
		equal(t, r1Count, 1)
		return nil
	}))

	// 4. Single-frame RemoveBook wipe (<= 256 ops) on b3 (text + read reflection + DNF reason + DeletedAt).
	lsnBefore = s.LSN()
	b3Deleted := b3
	b3Deleted.FavoriteRank = 0
	b3Deleted.DeletedAt = 1700000500
	r3Wiped := r3
	r3Wiped.Reflection = ""
	_ = capture(s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books:      []model.UserBook{b3Deleted},
		Texts:      []model.UserBookText{{UserBookID: b3.ID}},
		Reads:      []model.ReadThrough{r3Wiped},
		DNFReasons: []ReadReasonUpdate{{ReadThroughID: r3.ID, Text: ""}},
	})).must(t)
	equal(t, s.LSN(), lsnBefore+1)

	// 5. Resumable chunked RemoveBook wipe (> 256 ops): 260 notes + text + read + reason + DeletedAt = 264 ops.
	b4 := capture(s.PutUserBook(u1.ID, model.UserBook{WorkID: w4.ID, Status: model.StatusDNF, Favorite: true, FavoriteRank: 3})).must(t)
	check(t, s.PutUserBookText(u1.ID, model.UserBookText{UserBookID: b4.ID, ReviewText: "Chunked review"}))
	r4 := capture(s.PutReadThrough(u1.ID, model.ReadThrough{UserBookID: b4.ID, WorkID: w4.ID, Outcome: model.OutcomeDNF, Reflection: "Chunked refl"})).must(t)
	check(t, s.PutReadThroughReason(u1.ID, r4.ID, "Chunked reason"))
	noteLogIDs := make([]uint32, 260)
	for i := range noteLogIDs {
		pr := capture(s.CommitUserProgress(u1.ID, UserProgressCommit{
			Log: model.ProgressLog{
				ReadThroughID: r4.ID,
				LoggedAt:      1700001000 + int64(i),
				Unit:          model.UnitAnnotation,
				Value:         uint32(i + 1),
			},
			NoteRecord: &model.ProgressNote{
				Kind:       model.NoteThought,
				AnchorUnit: model.UnitPages,
				Text:       "wipe me",
			},
		})).must(t)
		noteLogIDs[i] = pr.Log.ID
	}

	// Chunk 1: wipe first 256 notes in one opBatch frame (book remains live with DeletedAt == 0).
	lsnBefore = s.LSN()
	wipeChunk1 := make([]ProgressNoteUpdate, ImportBatchMaxOps)
	for i := range wipeChunk1 {
		wipeChunk1[i] = ProgressNoteUpdate{ProgressLogID: noteLogIDs[i]}
	}
	_ = capture(s.CommitUserBookBundle(u1.ID, UserBookBundle{Notes: wipeChunk1})).must(t)
	equal(t, s.LSN(), lsnBefore+1)
	check(t, s.ViewLibrary(u1.ID, func(v LibraryView) error {
		gb4, _ := v.GetBook(w4.ID)
		equal(t, gb4.DeletedAt, int64(0)) // still live before final chunk
		_, ok0 := v.ProgressNoteRecord(noteLogIDs[0])
		equal(t, ok0, false)
		_, okLast := v.ProgressNoteRecord(noteLogIDs[259])
		equal(t, okLast, true)
		return nil
	}))

	// Chunk 2: wipe remaining 4 notes + reason + read reflection + text + set DeletedAt in final opBatch frame.
	lsnBefore = s.LSN()
	wipeChunk2 := make([]ProgressNoteUpdate, 4)
	for i := range wipeChunk2 {
		wipeChunk2[i] = ProgressNoteUpdate{ProgressLogID: noteLogIDs[ImportBatchMaxOps+i]}
	}
	b4Deleted := b4
	b4Deleted.FavoriteRank = 0
	b4Deleted.DeletedAt = 1700002000
	r4Wiped := r4
	r4Wiped.Reflection = ""
	_ = capture(s.CommitUserBookBundle(u1.ID, UserBookBundle{
		Books:      []model.UserBook{b4Deleted},
		Texts:      []model.UserBookText{{UserBookID: b4.ID}},
		Reads:      []model.ReadThrough{r4Wiped},
		DNFReasons: []ReadReasonUpdate{{ReadThroughID: r4.ID, Text: ""}},
		Notes:      wipeChunk2,
	})).must(t)
	equal(t, s.LSN(), lsnBefore+1)

	assertBundleState := func(st *Store, phase string) {
		t.Helper()
		check(t, st.ViewLibrary(u1.ID, func(v LibraryView) error {
			gb1, _ := v.GetBook(w1.ID)
			equal(t, gb1.FavoriteRank, uint8(0))
			gotN1, ok := v.ProgressNoteRecord(pl1.ID)
			equal(t, ok, true)
			equal(t, gotN1.Kind, model.NoteQuote)
			equal(t, gotN1.AnchorUnit, model.UnitPercent)
			equal(t, gotN1.Location, "40%")
			equal(t, gotN1.Text, "Updated note in same bundle")

			gb2, _ := v.GetBook(w2.ID)
			equal(t, gb2.Favorite, true)
			equal(t, gb2.FavoriteRank, uint8(0)) // displaced by b3
			t2, ok := v.BookText(b2.ID)
			equal(t, ok, true)
			equal(t, t2.ReviewText, "Pinned #1 despite DNF")
			reason2, ok := v.DNFReason(b2ReadID)
			equal(t, ok, true)
			equal(t, reason2, "Lost momentum in part 2")

			gb3, _ := v.GetBook(w3.ID)
			equal(t, gb3.DeletedAt, int64(1700000500))
			equal(t, gb3.FavoriteRank, uint8(0))
			_, hasT3 := v.BookText(b3.ID)
			equal(t, hasT3, false)
			_, hasReason3 := v.DNFReason(r3.ID)
			equal(t, hasReason3, false)
			var gotR3 model.ReadThrough
			v.ReadThroughs(b3.ID, func(r model.ReadThrough) bool {
				gotR3 = r
				return false
			})
			equal(t, gotR3.Reflection, "")

			gb4, _ := v.GetBook(w4.ID)
			equal(t, gb4.DeletedAt, int64(1700002000))
			equal(t, gb4.FavoriteRank, uint8(0))
			_, hasT4 := v.BookText(b4.ID)
			equal(t, hasT4, false)
			_, hasReason4 := v.DNFReason(r4.ID)
			equal(t, hasReason4, false)
			var gotR4 model.ReadThrough
			v.ReadThroughs(b4.ID, func(r model.ReadThrough) bool {
				gotR4 = r
				return false
			})
			equal(t, gotR4.Reflection, "")
			for _, id := range noteLogIDs {
				if _, ok := v.ProgressNoteRecord(id); ok {
					t.Fatalf("%s: expected note %d wiped", phase, id)
				}
			}
			return nil
		}))
		check(t, st.VerifyInvariants())
	}

	assertBundleState(s, "live")
	check(t, s.Close())

	// WAL replay reopen.
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	assertBundleState(s, "wal-replay")

	// Compact -> PZU1 + PZS1 v2 -> cold hydrate -> verify.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	equal(t, s.libs[u1.ID].state, stateCold)
	assertBundleState(s, "pzs1-v2-cold-hydrate")
	check(t, s.Close())

	lsnStruct := capture(VerifyBackupStructural(dir)).must(t)
	lsnFull := capture(VerifyBackup(dir)).must(t)
	equal(t, lsnStruct, lsnFull)
}
