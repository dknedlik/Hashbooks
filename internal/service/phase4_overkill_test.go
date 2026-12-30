package service

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// FuzzSafeCSVCell fuzzes safeCSVCell across arbitrary byte strings (including
// leading spaces, \t, \r, \n, Unicode whitespace, =, +, -, @, quotes, commas,
// and invalid UTF-8) to verify formula neutralization, idempotence, CSV round-trip
// safety, and zero panics.
func FuzzSafeCSVCell(f *testing.F) {
	seeds := []string{
		"",
		"plain",
		"  plain",
		"normal\nline2",
		"'=1+1",
		"=1+1",
		"+1",
		"-1",
		"@SUM(A1)",
		"\t=1+1",
		"\r=1+1",
		"\n=1+1",
		"\r\n-1",
		"  +1",
		" \t\r\n=cmd|' /C calc'!A0",
		"   -100",
		"  @HYPERLINK(\"http://evil\",\"click\")",
		"\nplain",
		"\tplain",
		"\rplain",
		// Unicode whitespace & vertical/form feed seeds
		"\u00a0=1+1",
		"\u2000+1",
		"\u3000-1",
		"\u2003@SUM(A1)",
		"\ufeff=1+1",
		"\v=1+1",
		"\f+1",
		"\u0085-1",
		"\u2028=cmd",
		"\u2029=cmd",
		// CSV structural chars & invalid UTF-8
		"\"=1+1\"",
		"a,b,c",
		"\"quoted\r\n=cmd\"",
		"\x00=1+1",
		"\xff\xfe=1+1",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	isFormulaStart := func(b byte) bool {
		return b == '=' || b == '+' || b == '-' || b == '@'
	}
	isLeadingControl := func(b byte) bool {
		return b == '\t' || b == '\r' || b == '\n'
	}
	trimLead := func(v string) string {
		return strings.TrimLeftFunc(v, func(r rune) bool {
			return unicode.IsSpace(r) || r == '\ufeff'
		})
	}

	f.Fuzz(func(t *testing.T, s string) {
		got := safeCSVCell(s)

		// 1. Output is either identical to s or "'" + s.
		if got != s && got != "'"+s {
			t.Fatalf("safeCSVCell(%q) = %q, want either input or single-quote prefixed", s, got)
		}

		// 2. Neutralization post-conditions: never starts with formula or control byte,
		//    and after stripping Unicode whitespace and BOM never starts with =, +, -, @.
		if got != "" {
			if isFormulaStart(got[0]) || isLeadingControl(got[0]) {
				t.Fatalf("safeCSVCell(%q) = %q still starts with unsafe byte 0x%02x", s, got, got[0])
			}
			trimmedGot := trimLead(got)
			if trimmedGot != "" && isFormulaStart(trimmedGot[0]) {
				t.Fatalf("safeCSVCell(%q) = %q still starts with formula byte after whitespace/BOM trim: %q", s, got, trimmedGot)
			}
		}

		// 3. Required neutralization when input begins with unsafe byte or whitespace/BOM + formula.
		if s != "" {
			mustPrefix := isFormulaStart(s[0]) || isLeadingControl(s[0])
			if !mustPrefix {
				if trimmed := trimLead(s); trimmed != "" && isFormulaStart(trimmed[0]) {
					mustPrefix = true
				}
			}
			if mustPrefix && got != "'"+s {
				t.Fatalf("safeCSVCell(%q) = %q, expected quote prefix", s, got)
			}
		}

		// 4. Idempotence: applying safeCSVCell twice never double-prefixes.
		if twice := safeCSVCell(got); twice != got {
			t.Fatalf("safeCSVCell not idempotent: once=%q twice=%q", got, twice)
		}

		// 5. encoding/csv round-trip never panics and produces a safe cell.
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		w.UseCRLF = true
		if err := w.Write([]string{"col", got}); err != nil {
			t.Fatalf("csv.Writer.Write(%q): %v", got, err)
		}
		w.Flush()
		if err := w.Error(); err != nil {
			t.Fatalf("csv.Writer.Flush(%q): %v", got, err)
		}
		rows, err := csv.NewReader(&buf).ReadAll()
		if err != nil {
			t.Fatalf("csv.Reader.ReadAll(%q): %v", got, err)
		}
		if len(rows) != 1 || len(rows[0]) != 2 {
			t.Fatalf("csv round-trip produced %d rows, want 1x2", len(rows))
		}
		if rows[0][1] != "" {
			if isFormulaStart(rows[0][1][0]) || isLeadingControl(rows[0][1][0]) {
				t.Fatalf("csv round-trip cell for %q starts with unsafe byte: %q", s, rows[0][1])
			}
			if trimmedCell := trimLead(rows[0][1]); trimmedCell != "" && isFormulaStart(trimmedCell[0]) {
				t.Fatalf("csv round-trip cell for %q starts with formula byte after whitespace/BOM trim: %q", s, rows[0][1])
			}
		}
	})
}

// ---------- Service Benchmarks (-benchmem) ----------

type phase4BenchFixture struct {
	st      *store.Store
	svc     *Service
	uid     uint32
	workIDs []uint32
}

func seedServicePhase4Bench(b *testing.B, numBooks int) phase4BenchFixture {
	b.Helper()
	st, err := store.Open(b.TempDir(), store.Options{DisableSync: true})
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	svc := New(st, Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	u, err := svc.RegisterLocal(RegisterInput{
		Handle:      "benchuser",
		DisplayName: "Bench Reader",
		Email:       "bench@example.test",
		Password:    "password1234",
	})
	if err != nil {
		b.Fatalf("RegisterLocal: %v", err)
	}
	if _, err := svc.UpdateProfile(u.ID, UpdateProfileInput{
		Handle:      u.Handle,
		DisplayName: u.DisplayName,
		Email:       u.Email,
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 120, Pages: 40000, AudioMinutes: 6000}},
	}); err != nil {
		b.Fatalf("UpdateProfile: %v", err)
	}
	for _, name := range []string{"Favorites", "Book Club", "Translated"} {
		if _, err := svc.CreateShelf(u.ID, name); err != nil {
			b.Fatalf("CreateShelf: %v", err)
		}
	}

	formats := [...]model.Format{
		model.FormatHardcover,
		model.FormatPaperback,
		model.FormatEbook,
		model.FormatAudiobook,
		model.FormatPrint,
	}
	translators := [...]string{
		"Antonia Lloyd-Jones",
		"Stephen Fry",
		"Łukasz Nowak",
		"Emily Wilson",
		"Ken Liu",
	}
	abridgedStates := [...]model.AbridgedState{
		model.AbridgedUnknown,
		model.AbridgedUnabridged,
		model.AbridgedYes,
	}
	years := [...]int16{-750, -44, 1605, 1847, 1965, 1999, 2024}

	workIDs := make([]uint32, 0, numBooks)
	for i := range numBooks {
		pages := uint32(160 + (i*41)%540)
		f := formats[i%len(formats)]
		audio := uint32(0)
		if f == model.FormatAudiobook {
			audio = uint32(18000 + (i*613)%36000)
		}
		w, err := st.PutWork(model.Work{
			Key:            fmt.Sprintf("svc-bench-w-%d", i+1),
			Title:          fmt.Sprintf("Volume %04d of Chronicles", i+1),
			Authors:        []string{fmt.Sprintf("Author %d", (i%30)+1)},
			Year:           years[i%len(years)],
			ReadingProfile: model.ReadingProfile(1 + (i % 3)),
			ToneMask:       model.ToneMask(1 << uint(i%5)),
			GenreThemes:    model.GenreThemeMask(1 << uint(i%27)),
			MedianPages:    pages,
		})
		if err != nil {
			b.Fatalf("PutWork: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:       w.ID,
			Title:        w.Title,
			Format:       f,
			PageCount:    pages,
			AudioSeconds: audio,
			Abridged:     abridgedStates[i%len(abridgedStates)],
			Contributors: []model.Contributor{
				{Name: translators[i%len(translators)], Role: "translator"},
			},
		})
		if err != nil {
			b.Fatalf("PutEdition: %v", err)
		}
		workIDs = append(workIDs, w.ID)

		if _, err := svc.AddBook(u.ID, AddBookInput{
			WorkID:    w.ID,
			EditionID: ed.ID,
			Status:    model.StatusTBR,
		}); err != nil {
			b.Fatalf("AddBook: %v", err)
		}

		switch i % 10 {
		case 0, 1, 2, 3, 4: // 50% finished across 2024..2026
			yr := 2024 + (i % 3)
			mo := 1 + (i % 12)
			day := 1 + (i % 25)
			start := model.Date(yr*10000 + mo*100 + max(1, day-5))
			end := model.Date(yr*10000 + mo*100 + day)
			rating := model.Rating(10 + (i % 11))
			if _, _, err := svc.FinishBook(u.ID, w.ID, FinishBookInput{
				StartedDate: start,
				EndedDate:   end,
				Rating:      &rating,
			}); err != nil {
				b.Fatalf("FinishBook: %v", err)
			}
		case 5: // 10% DNF (Soft / Hard)
			dk := model.DNFSoft
			if i%20 == 15 {
				dk = model.DNFHard
			}
			if _, _, err := svc.MarkDNF(u.ID, w.ID, MarkDNFInput{
				EndedDate: model.Date(20260101 + (i%6)*100 + (i % 20)),
				DNFKind:   dk,
				DNFReason: "pacing",
			}); err != nil {
				b.Fatalf("MarkDNF: %v", err)
			}
		case 6: // 10% Reading
			if _, err := svc.UpdateStatus(u.ID, w.ID, model.StatusReading, ed.ID, 20260501); err != nil {
				b.Fatalf("UpdateStatus reading: %v", err)
			}
		case 7: // 10% Paused
			if _, err := svc.UpdateStatus(u.ID, w.ID, model.StatusPaused, ed.ID, 0); err != nil {
				b.Fatalf("UpdateStatus paused: %v", err)
			}
		default: // 20% TBR
		}

		// Favorites (20%) with pinned ranks on first 10.
		if i%5 == 0 {
			rank := uint8(0)
			if i/5 < int(model.MaxPinnedFavorites) {
				rank = uint8(i/5 + 1)
			}
			if _, err := svc.SetFavorite(u.ID, w.ID, true, rank); err != nil {
				b.Fatalf("SetFavorite: %v", err)
			}
		}

		// ProgressNotes on books with a ReadThrough (Finished/DNF/Reading/Paused): Thought & Quote.
		if i%10 < 8 && i%4 == 0 {
			kind := model.NoteThought
			if i%8 == 0 {
				kind = model.NoteQuote
			}
			if _, err := svc.AddNote(u.ID, AddNoteInput{
				WorkID:      w.ID,
				Kind:        kind,
				Location:    fmt.Sprintf("p. %d", 10+i%200),
				AnchorUnit:  model.ProgressUnit(i % 3),
				AnchorValue: uint32(10 + i%90),
				Text:        "A sharp observation about the chapter.",
			}); err != nil {
				b.Fatalf("AddNote: %v", err)
			}
		}
	}

	return phase4BenchFixture{st: st, svc: svc, uid: u.ID, workIDs: workIDs}
}

func BenchmarkGetJournal(b *testing.B) {
	fx := seedServicePhase4Bench(b, 500)

	b.Run("Index", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			v, err := fx.svc.GetJournal(fx.uid, 0, 0)
			if err != nil || len(v.Years) == 0 {
				b.Fatalf("GetJournal index: err=%v years=%d", err, len(v.Years))
			}
		}
	})

	b.Run("Annual2026", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			v, err := fx.svc.GetJournal(fx.uid, 2026, 0)
			if err != nil || v.BooksFinished == 0 {
				b.Fatalf("GetJournal 2026: err=%v finished=%d", err, v.BooksFinished)
			}
		}
	})

	b.Run("Monthly2026_06", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			v, err := fx.svc.GetJournal(fx.uid, 2026, 6)
			if err != nil || v.Year != 2026 || v.Month != 6 {
				b.Fatalf("GetJournal 2026-06: err=%v view=%+v", err, v)
			}
		}
	})
}

func BenchmarkListBooksPhase3(b *testing.B) {
	fx := seedServicePhase4Bench(b, 500)

	cases := []struct {
		name   string
		filter BooksFilter
	}{
		{"FilterFavoriteOnly", BooksFilter{ShelfSlot: -1, FavoriteOnly: true, Limit: 50}},
		{"FilterContributor", BooksFilter{ShelfSlot: -1, Contributor: "lloyd-jones", Limit: 50}},
		{"FilterContributorUnicode", BooksFilter{ShelfSlot: -1, Contributor: "łukasz", Limit: 50}},
		{"FilterDNFSoft", BooksFilter{ShelfSlot: -1, DNFKind: model.DNFSoft, Limit: 50}},
		{"FilterAbridged", BooksFilter{ShelfSlot: -1, AbridgedFilter: model.AbridgedFilterUnabridged, Limit: 50}},
		{"FilterHasNotes", BooksFilter{ShelfSlot: -1, HasNotes: true, Limit: 50}},
		{"FilterHasQuote", BooksFilter{ShelfSlot: -1, HasQuote: true, Limit: 50}},
		{"FilterCombinedPhase3", BooksFilter{
			ShelfSlot:      -1,
			FavoriteOnly:   true,
			Contributor:    "antonia",
			AbridgedFilter: model.AbridgedFilterUnabridged,
			HasNotes:       true,
			HasQuote:       true,
			Sort:           "pages_desc",
			Limit:          50,
		}},
		{"SortTitleDesc", BooksFilter{ShelfSlot: -1, Sort: "title_desc", Limit: 50}},
		{"SortAuthorAsc", BooksFilter{ShelfSlot: -1, Sort: "author_asc", Limit: 50}},
		{"SortAuthorDesc", BooksFilter{ShelfSlot: -1, Sort: "author_desc", Limit: 50}},
		{"SortRatingAsc", BooksFilter{ShelfSlot: -1, Sort: "rating_asc", Limit: 50}},
		{"SortPagesDesc", BooksFilter{ShelfSlot: -1, Sort: "pages_desc", Limit: 50}},
		{"SortPubYearAsc", BooksFilter{ShelfSlot: -1, Sort: "pub_year_asc", Limit: 50}},
		{"SortPubYearDesc", BooksFilter{ShelfSlot: -1, Sort: "pub_year_desc", Limit: 50}},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := fx.svc.ListBooks(fx.uid, tc.filter); err != nil {
					b.Fatalf("ListBooks(%s): %v", tc.name, err)
				}
			}
		})
	}
}

func BenchmarkListBooksAuthorSort(b *testing.B) {
	fx := seedServicePhase4Bench(b, 500)
	for _, sort := range []string{"author_asc", "author_desc"} {
		b.Run(sort, func(b *testing.B) {
			f := BooksFilter{ShelfSlot: -1, Sort: sort, Limit: 50}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := fx.svc.ListBooks(fx.uid, f); err != nil {
					b.Fatalf("ListBooks(%s): %v", sort, err)
				}
			}
		})
	}
}

func BenchmarkBulkEditBooks(b *testing.B) {
	fx := seedServicePhase4Bench(b, 200)
	ids50 := fx.workIDs[:50]
	ids100 := fx.workIDs[:100]

	b.Run("SetFavorite_50", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		fav := true
		for b.Loop() {
			fav = !fav
			res, err := fx.svc.BulkEditBooks(fx.uid, BulkEditInput{
				WorkIDs:  ids50,
				Action:   BulkActionSetFavorite,
				Favorite: &fav,
			})
			if err != nil || len(res.CommittedIDs) != 50 {
				b.Fatalf("BulkEditBooks SetFavorite: err=%v committed=%d", err, len(res.CommittedIDs))
			}
		}
	})

	b.Run("AddRemoveShelf_100", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		add := true
		for b.Loop() {
			action := BulkActionAddShelf
			if !add {
				action = BulkActionRemoveShelf
			}
			add = !add
			res, err := fx.svc.BulkEditBooks(fx.uid, BulkEditInput{
				WorkIDs:   ids100,
				Action:    action,
				ShelfSlot: 1,
			})
			if err != nil || len(res.CommittedIDs) != 100 {
				b.Fatalf("BulkEditBooks shelf: err=%v committed=%d", err, len(res.CommittedIDs))
			}
		}
	})

	b.Run("SetStatus_50", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		stTBR := model.StatusTBR
		stPaused := model.StatusPaused
		toggle := false
		for b.Loop() {
			toggle = !toggle
			target := &stTBR
			if toggle {
				target = &stPaused
			}
			res, err := fx.svc.BulkEditBooks(fx.uid, BulkEditInput{
				WorkIDs: ids50,
				Action:  BulkActionSetStatus,
				Status:  target,
			})
			if err != nil || len(res.CommittedIDs) != 50 {
				b.Fatalf("BulkEditBooks status: err=%v committed=%d", err, len(res.CommittedIDs))
			}
		}
	})

	b.Run("RemoveRestore_50", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res, err := fx.svc.BulkEditBooks(fx.uid, BulkEditInput{
				WorkIDs: ids50,
				Action:  BulkActionRemoveBook,
			})
			if err != nil || len(res.CommittedIDs) != 50 {
				b.Fatalf("BulkEditBooks remove: err=%v committed=%d", err, len(res.CommittedIDs))
			}
			res, err = fx.svc.BulkEditBooks(fx.uid, BulkEditInput{
				WorkIDs: ids50,
				Action:  BulkActionRestoreBook,
			})
			if err != nil || len(res.CommittedIDs) != 50 {
				b.Fatalf("BulkEditBooks restore: err=%v committed=%d", err, len(res.CommittedIDs))
			}
		}
	})
}
