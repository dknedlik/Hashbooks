package model

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

func TestValues(t *testing.T) {
	for n := range 256 {
		if Format(n).Valid() != (n <= 5) || Status(n).Valid() != (n <= 4) ||
			Outcome(n).Valid() != (n <= 2) || ProgressUnit(n).Valid() != (n <= 3) ||
			DNFKind(n).Valid() != (n <= 2) || NoteKind(n).Valid() != (n <= 1) ||
			AbridgedState(n).Valid() != (n <= 2) ||
			Pace(n).Valid() != (n <= 3) || Rating(n).Valid() != (n <= 20) {
			t.Errorf("enum bounds at %d", n)
		}
	}
	if UnitPages.String() != "pages" || UnitPercent.String() != "percent" ||
		UnitAudioSeconds.String() != "audio_seconds" || UnitAnnotation.String() != "annotation" {
		t.Fatal("ProgressUnit.String() mismatch")
	}
	if DNFUnspecified.String() != "unspecified" || DNFHard.String() != "hard" || DNFSoft.String() != "soft" {
		t.Fatal("DNFKind.String() mismatch")
	}
	if NoteThought.String() != "thought" || NoteQuote.String() != "quote" {
		t.Fatal("NoteKind.String() mismatch")
	}
	if AbridgedUnknown.String() != "unknown" || AbridgedUnabridged.String() != "unabridged" || AbridgedYes.String() != "abridged" {
		t.Fatal("AbridgedState.String() mismatch")
	}
	for i, want := range []string{"unrated", "0.25", "0.5", "0.75", "1.0", "1.25", "1.5", "1.75", "2.0", "2.25", "2.5", "2.75", "3.0", "3.25", "3.5", "3.75", "4.0", "4.25", "4.5", "4.75", "5.0"} {
		if got := Rating(i).String(); got != want {
			t.Errorf("rating %d = %q, want %q", i, got, want)
		}
	}
	names := []string{"adventurous", "atmospheric", "challenging", "dark", "emotional", "funny", "hopeful", "informative", "inspiring", "lighthearted", "mysterious", "reflective", "relaxing", "sad", "suspenseful", "tense"}
	bits := []MoodMask{MoodAdventurous, MoodAtmospheric, MoodChallenging, MoodDark, MoodEmotional, MoodFunny, MoodHopeful, MoodInformative, MoodInspiring, MoodLighthearted, MoodMysterious, MoodReflective, MoodRelaxing, MoodSad, MoodSuspenseful, MoodTense}
	var mask MoodMask
	for i, name := range names {
		got, ok := ParseMood(name)
		if !ok || got != bits[i] || got != 1<<i {
			t.Fatalf("ParseMood(%q) = %d, %t", name, got, ok)
		}
		mask |= got
	}
	if !mask.Valid() || (MoodMask(1) << 16).Valid() || !mask.Has(MoodDark|MoodSad) ||
		MoodDark.Has(MoodDark|MoodSad) || !slices.Equal(mask.Strings(), names) {
		t.Fatal("mood mask behavior")
	}
	if parsed, ok := ParseMood("  DARk "); !ok || parsed != MoodDark {
		t.Fatal("normalizing mood")
	}
	if parsed, ok := ParseMood("unknown"); ok || parsed != 0 {
		t.Fatal("unknown mood accepted")
	}
}

func TestDate(t *testing.T) {
	for _, d := range []Date{0, 10101, 20000229, 20240229, 20260430, 99991231} {
		if !d.Valid() {
			t.Errorf("%d should be valid", d)
		}
	}
	for _, d := range []Date{-1, 101, 19000229, 20230229, 20260431, 20260500, 20261301, 10000101 + 90000000} {
		if d.Valid() {
			t.Errorf("%d should be invalid", d)
		}
	}
	if Date(0).String() != "" || Date(20240229).String() != "2024-02-29" || Date(10101).String() != "0001-01-01" {
		t.Fatal("date formatting")
	}
}

func TestEffectiveOverrides(t *testing.T) {
	b := UserBook{MoodOverrides: MoodDark, PaceOverride: PaceFast}
	if EffectiveMoods(MoodFunny, b) != MoodFunny || EffectivePace(PaceSlow, b) != PaceSlow {
		t.Fatal("inactive overrides should inherit")
	}
	b.MoodsOverridden, b.PaceOverridden = true, true
	if EffectiveMoods(MoodFunny, b) != MoodDark || EffectivePace(PaceSlow, b) != PaceFast {
		t.Fatal("active overrides should replace")
	}
	b.MoodOverrides, b.PaceOverride = 0, PaceUnknown
	if EffectiveMoods(MoodFunny, b) != 0 || EffectivePace(PaceSlow, b) != PaceUnknown {
		t.Fatal("active empty overrides should clear")
	}
}

func TestEntityValidation(t *testing.T) {
	type entity interface{ Validate() error }
	valid := []entity{
		Work{Title: "A", Year: -750, Moods: ^MoodMask(0), GenreThemes: ^GenreThemeMask(0)},
		Edition{WorkID: 1, ISBN13: "9781234567890", Abridged: AbridgedUnabridged},
		Edition{WorkID: 1, Abridged: AbridgedYes},
		User{Key: "k", Handle: "Reader"},
		UserBook{UserID: 1, WorkID: 1, Status: StatusPaused, Favorite: true, FavoriteRank: MaxPinnedFavorites, DeletedAt: 1700000000},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, Outcome: OutcomeFinished, DNFKind: DNFSoft, Rating: 20, Reflection: "Memorable ending"},
		ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 100},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation, Value: 0},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation, Value: 450},
		ProgressNote{Kind: NoteThought, Text: "Great scene"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitPages, Location: "p. 47", Text: "Quoted passage"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitPercent, Location: "42%", Text: "Halfway mark"},
		ProgressNote{Kind: NoteThought, AnchorUnit: UnitAudioSeconds, Location: "01:15:00", Text: "Great narration"},
	}
	for _, v := range valid {
		if err := v.Validate(); err != nil {
			t.Errorf("%T %+v: %v", v, v, err)
		}
	}
	for _, v := range []entity{
		Work{Title: " "}, Work{Title: "A", Pace: 255},
		Edition{}, Edition{WorkID: 1, ISBN13: "978123456789X"}, Edition{WorkID: 1, Abridged: AbridgedYes + 1},
		User{Key: "k", Handle: " "}, User{Handle: "reader"},
		UserBook{WorkID: 1}, UserBook{UserID: 1, WorkID: 1, Rating: 21},
		UserBook{UserID: 1, WorkID: 1, DeletedAt: -1},
		UserBook{UserID: 1, WorkID: 1, FavoriteRank: MaxPinnedFavorites + 1},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, StartedDate: 20261231, EndedDate: 20260101},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, EndedDate: 20260229},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, DNFKind: DNFSoft + 1},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, Rating: 21},
		ProgressLog{}, ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 101},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation + 1, Value: 0},
		ProgressNote{Kind: NoteQuote + 1, Text: "bad"},
		ProgressNote{Kind: NoteThought, AnchorUnit: UnitAnnotation, Text: "bad anchor"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitAnnotation + 1, Text: "oob anchor"},
	} {
		if err := v.Validate(); err == nil {
			t.Errorf("%T %+v accepted", v, v)
		}
	}
}

func TestHotEntitiesPointerFree(t *testing.T) {
	var pointerFree func(reflect.Type) bool
	pointerFree = func(typ reflect.Type) bool {
		switch typ.Kind() {
		case reflect.Struct:
			for i := range typ.NumField() {
				if !pointerFree(typ.Field(i).Type) {
					return false
				}
			}
			return true
		case reflect.Array:
			return pointerFree(typ.Elem())
		case reflect.Bool, reflect.Uint8, reflect.Uint32, reflect.Uint64, reflect.Int32, reflect.Int64:
			return true
		default:
			return false
		}
	}
	// UserBook and ProgressLog remain strictly pointer-free; ReadThrough carries
	// an optional Reflection string in Phase 2.
	for _, v := range []any{UserBook{}, ProgressLog{}} {
		if !pointerFree(reflect.TypeOf(v)) {
			t.Errorf("%T must remain pointer-free", v)
		}
	}
	if got := unsafe.Sizeof(ProgressLog{}); got != 24 {
		t.Fatalf("unsafe.Sizeof(ProgressLog{}) = %d, want 24", got)
	}
}

func TestLayer2Values(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  Rating
	}{
		{"0.25", 1}, {"3.25", 13}, {"3.50", 14}, {" 3.75 ", 15}, {"4", 16}, {"5.00", 20}, {"unrated", 0},
	} {
		if got, err := ParseRating(tt.input); err != nil || got != tt.want {
			t.Errorf("ParseRating(%q) = %v, %v, want %v", tt.input, got, err, tt.want)
		}
	}
	for _, input := range []string{"5.25", "3.2", "NaN", "-0.25", "4e0", "4.", "", ".5"} {
		if _, err := ParseRating(input); err == nil {
			t.Errorf("ParseRating(%q) accepted", input)
		}
	}

	traits := CharTraits(0).Set(TraitFlawed, TriYes).Set(TraitDiverse, TriComplicated).Set(TraitLoveable, TriNo).Set(TraitStrongDev, TriYes)
	if traits.Get(TraitFlawed) != TriYes || traits.Get(TraitDiverse) != TriComplicated || traits.Get(TraitLoveable) != TriNo ||
		traits.Set(TraitStrongDev, TriUnset).Get(TraitStrongDev) != TriUnset || traits.Get(TraitStrongDev) != TriYes {
		t.Fatal("character traits did not remain independent")
	}
	var genres GenreThemeMask
	for i, name := range genreThemes {
		mask, ok := ParseGenreTheme(name)
		if !ok || mask != 1<<i {
			t.Errorf("genre %q = %v, %t", name, mask, ok)
		}
		genres |= mask
	}
	if !genres.Valid() || (GenreThemeMask(1) << 24).Valid() || !genres.Has(GenreWar|GenreClassics) ||
		!slices.Equal(genres.Strings(), genreThemes[:]) {
		t.Fatal("invalid genre mask behavior")
	}
	b := UserBook{FocusOverride: FocusPlot}
	if EffectiveFocus(FocusCharacter, b) != FocusCharacter {
		t.Fatal("inactive focus did not inherit")
	}
	b.FocusOverridden = true
	if EffectiveFocus(FocusCharacter, b) != FocusPlot {
		t.Fatal("active focus did not override")
	}
	b.FocusOverride = FocusUnknown
	if EffectiveFocus(FocusCharacter, b) != FocusUnknown {
		t.Fatal("active empty focus did not clear")
	}

	if got := CleanISBN(` ="0-8044 2957-x" `); got != "080442957X" {
		t.Errorf("CleanISBN = %q", got)
	}
	if got, ok := NormalizeISBN10("0-8044-2957-x"); !ok || got != "080442957X" {
		t.Errorf("NormalizeISBN10 = %q, %t", got, ok)
	}
	if _, ok := NormalizeISBN10("0804429570"); ok {
		t.Fatal("invalid ISBN-10 checksum accepted by NormalizeISBN10")
	}
	if got, ok := NormalizeISBN13("978-0-8044-2957-3"); !ok || got != "9780804429573" {
		t.Errorf("NormalizeISBN13 = %q, %t", got, ok)
	}
	if _, ok := NormalizeISBN13("9780804429570"); ok {
		t.Fatal("invalid ISBN-13 checksum accepted by NormalizeISBN13")
	}
	if _, ok := NormalizeISBN13("1230804429570"); ok {
		t.Fatal("non-978/979 ISBN-13 accepted")
	}
	if got, ok := ISBN10To13("0-8044-2957-X"); !ok || got != "9780804429573" {
		t.Errorf("ISBN10To13 = %q, %t", got, ok)
	}
	if got, ok := ISBN10To13("0306406152"); !ok || got != "9780306406157" {
		t.Errorf("ISBN10To13 = %q, %t", got, ok)
	}
	if got, ok := ISBN13To10("978-0-8044-2957-3"); !ok || got != "080442957X" {
		t.Errorf("ISBN13To10 = %q, %t", got, ok)
	}
	if got, ok := ISBN13To10("9780306406157"); !ok || got != "0306406152" {
		t.Errorf("ISBN13To10 = %q, %t", got, ok)
	}
	if _, ok := ISBN13To10("9791234567896"); ok {
		t.Fatal("979 ISBN-13 should not convert to ISBN-10")
	}
	if _, ok := ISBN10To13("0804429570"); ok {
		t.Fatal("invalid ISBN-10 checksum accepted")
	}
	if got := ValidISBN("978-0-140-44926-6"); got != "9780140449266" {
		t.Errorf("ValidISBN(13) = %q", got)
	}
	if got := ValidISBN("0140449264"); got != "0140449264" {
		t.Errorf("ValidISBN(10) = %q", got)
	}
	if got := ValidISBN("9780140449260"); got != "" {
		t.Errorf("ValidISBN(bad) = %q", got)
	}
	if got := AlternateISBN("9780140449266"); got != "0140449264" {
		t.Errorf("AlternateISBN(13) = %q", got)
	}
	if got := AlternateISBN("0140449264"); got != "9780140449266" {
		t.Errorf("AlternateISBN(10) = %q", got)
	}
	if got := NormalizeOLWorkKey("OL123W"); got != "/works/OL123W" {
		t.Errorf("NormalizeOLWorkKey(bare) = %q", got)
	}
	if got := NormalizeOLWorkKey(" /works/OL123W "); got != "/works/OL123W" {
		t.Errorf("NormalizeOLWorkKey(prefixed) = %q", got)
	}
	if got := NormalizeOLWorkKey("OL123M"); got != "" {
		t.Errorf("NormalizeOLWorkKey(edition) = %q", got)
	}
	if got := NormalizeOLEditionKey("OL456M"); got != "/books/OL456M" {
		t.Errorf("NormalizeOLEditionKey = %q", got)
	}
	if got := NormalizeOLAuthorKey("/authors/OL789A"); got != "/authors/OL789A" {
		t.Errorf("NormalizeOLAuthorKey = %q", got)
	}
	if got := NormalizeOLAuthorKey("OL789W"); got != "" {
		t.Errorf("NormalizeOLAuthorKey(work) = %q", got)
	}
	if got := NormalizeWhitespace("  one\n two\u00a0 three  "); got != "one two three" {
		t.Errorf("NormalizeWhitespace = %q", got)
	}
}

func TestValidBooksSortAndSmartShelfValidation(t *testing.T) {
	allBooksSorts := []string{
		"", "added_desc", "updated_desc", "finished_desc",
		"rating_desc", "rating_asc",
		"title_asc", "title_desc",
		"pages_asc", "pages_desc",
		"pub_year_asc", "pub_year_desc",
		"deleted_desc", "favorite_rank_asc",
	}
	for _, s := range allBooksSorts {
		if !ValidBooksSort(s) {
			t.Errorf("ValidBooksSort(%q) = false, want true", s)
		}
		wantSmart := s != "deleted_desc"
		if ValidSmartShelfSort(s) != wantSmart {
			t.Errorf("ValidSmartShelfSort(%q) = %v, want %v", s, !wantSmart, wantSmart)
		}
	}
	for _, bad := range []string{"bogus", "ADDED_DESC", "title", "pages", "pub_year", "favorite_rank_desc", "deleted_asc", " "} {
		if ValidBooksSort(bad) {
			t.Errorf("ValidBooksSort(%q) = true, want false", bad)
		}
		if ValidSmartShelfSort(bad) {
			t.Errorf("ValidSmartShelfSort(%q) = true, want false", bad)
		}
	}

	valid := []SmartShelf{
		{
			Name:         "Translated Favorites",
			ShelfSlot:    -1,
			FavoriteOnly: true,
			Contributor:  "Bill Johnston",
			DNFKind:      DNFSoft,
			Abridged:     AbridgedUnabridged,
			HasNotes:     true,
			HasQuote:     true,
			Sort:         "favorite_rank_asc",
		},
		{
			Name:        "Max Contributor Length",
			ShelfSlot:   0,
			Contributor: strings.Repeat("a", 128),
			DNFKind:     DNFHard,
			Abridged:    AbridgedYes,
			Sort:        "pub_year_desc",
		},
		{
			Name:      "Pages Asc",
			ShelfSlot: 63,
			Sort:      "pages_asc",
		},
		{
			Name:      "Legacy Deleted Sort",
			ShelfSlot: -1,
			Sort:      "deleted_desc",
		},
		{
			Name:      "Legacy Custom 32B Sort",
			ShelfSlot: -1,
			Sort:      strings.Repeat("s", 32),
		},
	}
	for _, sh := range valid {
		if err := sh.Validate(); err != nil {
			t.Errorf("SmartShelf %+v rejected: %v", sh, err)
		}
	}

	invalid := []SmartShelf{
		{Name: "Bad DNFKind", ShelfSlot: -1, DNFKind: DNFSoft + 1},
		{Name: "Bad Abridged", ShelfSlot: -1, Abridged: AbridgedYes + 1},
		{Name: "Too Long Contributor", ShelfSlot: -1, Contributor: strings.Repeat("a", 129)},
		{Name: "Too Long Sort", ShelfSlot: -1, Sort: strings.Repeat("s", 33)},
	}
	for _, sh := range invalid {
		if err := sh.Validate(); err == nil {
			t.Errorf("SmartShelf %+v accepted, want error", sh)
		}
	}
}

func TestPhase4AccountModels(t *testing.T) {
	if ScopeShare != 4 {
		t.Fatalf("ScopeShare = %d, want 4", ScopeShare)
	}
	if !IsReservedHandle("~deleted-1") || !IsReservedHandle(" ~DELETED-42 ") {
		t.Fatal("IsReservedHandle rejected reserved prefix")
	}
	if IsReservedHandle("deleted-1") || IsReservedHandle("alice") {
		t.Fatal("IsReservedHandle flagged normal handle")
	}
	if got := ErasedHandle(7); got != "~deleted-7" {
		t.Fatalf("ErasedHandle(7) = %q, want ~deleted-7", got)
	}

	// AccessToken ScopeShare + scrubbed tombstone validation.
	hash := [32]byte{1}
	validTokens := []AccessToken{
		{UserID: 1, TokenHash: hash, Scopes: ScopeShare},
		{UserID: 1, TokenHash: hash, Scopes: ScopeRead | ScopeWrite | ScopeShare},
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100}, // scrubbed tombstone
	}
	for _, tok := range validTokens {
		if err := tok.Validate(); err != nil {
			t.Errorf("AccessToken %+v rejected: %v", tok, err)
		}
	}
	invalidTokens := []AccessToken{
		{UserID: 1, TokenHash: hash, Scopes: 1 << 3},                       // unknown scope bit
		{UserID: 1, Scopes: ScopeRead},                                     // zero hash, not revoked
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100, Label: "still-set"}, // zero hash with label
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100, LastUsedAt: 50},     // zero hash with last_used
	}
	for _, tok := range invalidTokens {
		if err := tok.Validate(); err == nil {
			t.Errorf("AccessToken %+v accepted, want error", tok)
		}
	}

	// User erased validation.
	erasedOK := User{Key: "usr_1", Handle: ErasedHandle(1), Erased: true, ErasedAt: 1000}
	if err := erasedOK.Validate(); err != nil {
		t.Fatalf("valid erased user rejected: %v", err)
	}
	invalidUsers := []User{
		{Key: "u", Handle: "a", Erased: false, ErasedAt: 10},
		{Key: "u", Handle: "a", Erased: true, ErasedAt: -1},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, Email: "a@b.c"},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, EmailVerified: true},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, DisplayName: "Alice"},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, PasswordHash: []byte{1}},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, TOTPSecretEnc: []byte{1}},
		{Key: "u", Handle: "~deleted-1", Erased: true, ErasedAt: 1, YearlyGoals: []YearlyGoal{{Year: 2025, Books: 12}}},
	}
	for _, u := range invalidUsers {
		if err := u.Validate(); err == nil {
			t.Errorf("invalid User %+v accepted, want error", u)
		}
	}

	// ShareKind & ShareLink validation.
	if ShareKind(0).Valid() || !ShareKindWrapYear.Valid() || !ShareKindWrapMonth.Valid() || !ShareKindFavorites.Valid() || ShareKind(4).Valid() {
		t.Fatal("ShareKind.Valid() mismatch")
	}
	if ShareKindWrapYear.String() != "wrap_year" || ShareKindWrapMonth.String() != "wrap_month" || ShareKindFavorites.String() != "favorites" {
		t.Fatal("ShareKind.String() mismatch")
	}
	validLinks := []ShareLink{
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapYear, Year: 2025, Title: "My 2025", CreatedAt: 100, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapMonth, Year: 2025, Month: 12, CreatedAt: 100, ExpiresAt: 200, Rev: 2},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, Title: strings.Repeat("x", MaxShareTitleBytes), ShowHandle: true, CreatedAt: 100, Rev: 1},
	}
	for _, l := range validLinks {
		if err := l.Validate(); err != nil {
			t.Errorf("ShareLink %+v rejected: %v", l, err)
		}
	}
	invalidLinks := []ShareLink{
		{UserID: 0, TokenHash: hash, Kind: ShareKindFavorites, Rev: 1},
		{UserID: 1, Kind: ShareKindFavorites, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKind(0), Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKind(4), Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, Rev: 0},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, Title: strings.Repeat("x", MaxShareTitleBytes+1), Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, CreatedAt: -1, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, CreatedAt: 100, ExpiresAt: 100, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapYear, Year: 0, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapYear, Year: 2025, Month: 1, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapMonth, Year: 2025, Month: 0, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindWrapMonth, Year: 2025, Month: 13, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, Year: 2025, Rev: 1},
		{UserID: 1, TokenHash: hash, Kind: ShareKindFavorites, Month: 1, Rev: 1},
	}
	for _, l := range invalidLinks {
		if err := l.Validate(); err == nil {
			t.Errorf("ShareLink %+v accepted, want error", l)
		}
	}
}
