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
			AbridgedFilter(n).Valid() != (n <= 3) ||
			ProfileAxis(n).Valid() != (n <= 3) ||
			AxisValue(n).Valid() != (n <= 3) ||
			Rating(n).Valid() != (n <= 20) {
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
	if AbridgedFilterAny.String() != "any" || AbridgedFilterUnabridged.String() != "unabridged" ||
		AbridgedFilterAbridged.String() != "abridged" || AbridgedFilterUnknown.String() != "unknown" {
		t.Fatal("AbridgedFilter.String() mismatch")
	}
	for i, want := range []string{"unrated", "0.25", "0.5", "0.75", "1.0", "1.25", "1.5", "1.75", "2.0", "2.25", "2.5", "2.75", "3.0", "3.25", "3.5", "3.75", "4.0", "4.25", "4.5", "4.75", "5.0"} {
		if got := Rating(i).String(); got != want {
			t.Errorf("rating %d = %q, want %q", i, got, want)
		}
	}
}

func TestReadingProfileAndFilters(t *testing.T) {
	if DemandAccessible != 0x01 || DemandDemanding != 0x02 || DemandNeither != 0x03 ||
		PaceUnhurried != 0x04 || PacePropulsive != 0x08 || PaceNeither != 0x0c ||
		ContinuityDipIn != 0x10 || ContinuityCumulative != 0x20 || ContinuityNeither != 0x30 ||
		EmotionalWeightGentle != 0x40 || EmotionalWeightHeavy != 0x80 || EmotionalWeightNeither != 0xc0 {
		t.Fatal("ReadingProfile bit positions mismatch")
	}

	p := ReadingProfile(0).
		WithAxis(AxisDemand, AxisExtremeA).
		WithAxis(AxisPace, AxisExtremeB).
		WithAxis(AxisContinuity, AxisExtremeA).
		WithAxis(AxisEmotionalWeight, AxisExtremeB)
	if p != DemandAccessible|PacePropulsive|ContinuityDipIn|EmotionalWeightHeavy {
		t.Fatalf("packed profile = 0x%02x", uint8(p))
	}
	if p.Demand() != AxisExtremeA || p.Pace() != AxisExtremeB ||
		p.Continuity() != AxisExtremeA || p.EmotionalWeight() != AxisExtremeB {
		t.Fatal("axis getters mismatch")
	}
	if p.AxisString(AxisDemand) != "accessible" || p.AxisString(AxisPace) != "propulsive" ||
		p.AxisString(AxisContinuity) != "dip_in" || p.AxisString(AxisEmotionalWeight) != "heavy" {
		t.Fatal("AxisString mismatch")
	}

	// Parsers accept dip_in / dip-in and axis aliases.
	for _, s := range []string{"dip_in", "dip-in", "DIP-IN", "dip in", "dipin"} {
		if v, ok := ParseAxisValue(AxisContinuity, s); !ok || v != AxisExtremeA {
			t.Errorf("ParseAxisValue(Continuity, %q) = %v, %t", s, v, ok)
		}
		if ax, v, ok := ParseProfilePole(s); !ok || ax != AxisContinuity || v != AxisExtremeA {
			t.Errorf("ParseProfilePole(%q) = %v, %v, %t", s, ax, v, ok)
		}
	}
	if _, ok := ParseAxisValue(AxisDemand, "dip-in"); ok {
		t.Fatal("cross-axis pole accepted")
	}
	for _, s := range []string{"emotional_weight", "emotional-weight", "emotionalweight"} {
		if ax, ok := ParseProfileAxis(s); !ok || ax != AxisEmotionalWeight {
			t.Errorf("ParseProfileAxis(%q) = %v, %t", s, ax, ok)
		}
	}

	// ApplyOverride replaces only masked axes.
	base := DemandAccessible | PaceUnhurried | ContinuityCumulative | EmotionalWeightGentle
	ov := DemandDemanding | EmotionalWeightHeavy
	got := base.ApplyOverride(ProfileOverrideDemand|ProfileOverrideEmotionalWeight, ov)
	want := DemandDemanding | PaceUnhurried | ContinuityCumulative | EmotionalWeightHeavy
	if got != want {
		t.Fatalf("ApplyOverride = 0x%02x, want 0x%02x", uint8(got), uint8(want))
	}
	// Clearing an axis to Unknown via override.
	cleared := base.ApplyOverride(ProfileOverridePace, 0)
	if cleared.Pace() != AxisUnknown || cleared.Demand() != AxisExtremeA {
		t.Fatalf("clearing via ApplyOverride failed: 0x%02x", uint8(cleared))
	}

	// ValidProfileOverride checks.
	if !ValidProfileOverride(0, 0) || !ValidProfileOverride(ProfileOverridePace, PacePropulsive) || !ValidProfileOverride(ProfileOverridePace, 0) {
		t.Fatal("valid overrides rejected")
	}
	if ValidProfileOverride(0x10, 0) {
		t.Fatal("high nibble in ProfileOverrideMask accepted")
	}
	if ValidProfileOverride(ProfileOverrideDemand, PacePropulsive) {
		t.Fatal("override bits for unset axis accepted")
	}

	// Profile filter masks & algebra.
	if ProfileExcludeUnknownBits != 0x0249 {
		t.Fatalf("ProfileExcludeUnknownBits = 0x%04x, want 0x0249", ProfileExcludeUnknownBits)
	}
	if !ValidProfileInclude(0x0fff) || ValidProfileInclude(0x1000) {
		t.Fatal("ValidProfileInclude bounds")
	}
	if !ValidProfileExclude(0x0fff&^0x0249) || ValidProfileExclude(0x1000) {
		t.Fatal("ValidProfileExclude bounds")
	}
	for _, bit := range []uint16{
		ProfileFilterDemandUnknown,
		ProfileFilterPaceUnknown,
		ProfileFilterContinuityUnknown,
		ProfileFilterEmotionalWeightUnknown,
	} {
		if ValidProfileExclude(bit) {
			t.Errorf("ValidProfileExclude accepted unknown bit 0x%04x", bit)
		}
	}
	if ProfileFilterBit(AxisDemand, AxisNeither) != 0 {
		t.Fatal("ProfileFilterBit must return 0 for AxisNeither")
	}

	// OR within axis, AND across axes.
	bookP := DemandAccessible | PacePropulsive | EmotionalWeightGentle
	if !MatchesProfileFilter(bookP, ProfileFilterDemandAccessible|ProfileFilterDemandDemanding, 0) {
		t.Fatal("OR within axis failed")
	}
	if !MatchesProfileFilter(bookP, ProfileFilterDemandAccessible|ProfileFilterPacePropulsive, 0) {
		t.Fatal("AND across axes failed")
	}
	if MatchesProfileFilter(bookP, ProfileFilterDemandAccessible|ProfileFilterPaceUnhurried, 0) {
		t.Fatal("AND across axes falsely matched")
	}
	// Exclude rejects known matches and retains 00 Unknown.
	if MatchesProfileFilter(bookP, 0, ProfileFilterPacePropulsive) {
		t.Fatal("exclude did not reject matching known pole")
	}
	if !MatchesProfileFilter(bookP, 0, ProfileFilterContinuityCumulative) {
		t.Fatal("exclude did not retain 00 Unknown")
	}
	// 11 Neither is internal-only: never matched by Unknown/extA/extB include, not excluded by extA/extB.
	neitherP := DemandNeither
	if MatchesProfileFilter(neitherP, ProfileFilterDemandUnknown|ProfileFilterDemandAccessible|ProfileFilterDemandDemanding, 0) {
		t.Fatal("AxisNeither falsely matched include mask")
	}
	if !MatchesProfileFilter(neitherP, 0, ProfileFilterDemandAccessible|ProfileFilterDemandDemanding) {
		t.Fatal("AxisNeither falsely excluded")
	}
	// Unknown include bit matches 00 Unknown only.
	if !MatchesProfileFilter(0, ProfileFilterDemandUnknown, 0) {
		t.Fatal("Unknown include bit did not match 00 Unknown")
	}
	if MatchesProfileFilter(DemandAccessible, ProfileFilterDemandUnknown, 0) {
		t.Fatal("Unknown include bit matched known value")
	}
}

func TestToneMaskAndGenreThemeMask(t *testing.T) {
	tones := []string{"atmospheric", "hopeful", "reflective", "tense", "witty"}
	toneBits := []ToneMask{ToneAtmospheric, ToneHopeful, ToneReflective, ToneTense, ToneWitty}
	var allTones ToneMask
	for i, name := range tones {
		got, ok := ParseTone(name)
		if !ok || got != toneBits[i] || got != 1<<i {
			t.Fatalf("ParseTone(%q) = %d, %t", name, got, ok)
		}
		allTones |= got
	}
	if allTones != AllTonesMask || !allTones.ValidFilter() || allTones.Valid() {
		t.Fatal("ToneMask stored vs filter validity mismatch")
	}
	if !(ToneAtmospheric | ToneWitty).Valid() {
		t.Fatal("2 tones should be valid")
	}
	if (ToneAtmospheric | ToneHopeful | ToneWitty).Valid() {
		t.Fatal("3 tones should fail stored Valid()")
	}
	if !(ToneAtmospheric | ToneHopeful | ToneWitty).ValidFilter() {
		t.Fatal("3 tones should pass ValidFilter()")
	}
	if ToneMask(0x20).Valid() || ToneMask(0x20).ValidFilter() {
		t.Fatal("bit 5 should be invalid for ToneMask")
	}
	if !slices.Equal(allTones.Names(), tones) {
		t.Fatalf("ToneMask.Names() = %v", allTones.Names())
	}

	// Verify all 27 GenreThemeMask bits bit-for-bit.
	if KindMask != 0x00000003 || GenreMask != 0x00001ffc ||
		SubjectMask != 0x003fe000 || FormMask != 0x07c00000 ||
		AllGenreThemesMask != 0x07ffffff ||
		KindMask|GenreMask|SubjectMask|FormMask != AllGenreThemesMask {
		t.Fatal("GenreThemeMask group masks mismatch")
	}
	var allGenres GenreThemeMask
	for i, name := range genreThemes {
		mask, ok := ParseGenreTheme(name)
		if !ok || mask != 1<<i {
			t.Fatalf("genre %d %q = 0x%x, %t", i, name, mask, ok)
		}
		allGenres |= mask
	}
	if allGenres != AllGenreThemesMask || !allGenres.Valid() || (GenreThemeMask(1) << 27).Valid() ||
		!allGenres.Has(GenreFiction|GenreShortStories) || !slices.Equal(allGenres.Strings(), genreThemes[:]) {
		t.Fatal("GenreThemeMask 27-bit validation failed")
	}
	// Golden JSONL spellings and friendly slugs.
	for input, want := range map[string]GenreThemeMask{
		"SciFi":            GenreSciFi,
		"science-fiction":  GenreSciFi,
		"Nature/Travel":    GenreNatureTravel,
		"nature-travel":    GenreNatureTravel,
		"Arts/Culture":     GenreArtsCulture,
		"arts-culture":     GenreArtsCulture,
		"Society/Politics": GenreSocietyPolitics,
		"society-politics": GenreSocietyPolitics,
		"ShortStories":     GenreShortStories,
		"short-stories":    GenreShortStories,
		"Non-Fiction":      GenreNonfiction,
	} {
		if got, ok := ParseGenreTheme(input); !ok || got != want {
			t.Errorf("ParseGenreTheme(%q) = 0x%x, %t; want 0x%x", input, got, ok, want)
		}
	}
}

func TestEraPresetsAndYearRange(t *testing.T) {
	if len(EraPresets) != 6 {
		t.Fatalf("len(EraPresets) = %d, want 6", len(EraPresets))
	}
	ancient, ok := FindEraPreset("ancient")
	if !ok || ancient.MinYear != -32768 || ancient.MaxYear != 499 || ancient.Label != "BC–499 AD" {
		t.Fatalf("unexpected ancient preset: %+v", ancient)
	}
	if !MatchesYearRange(-2100, ancient.MinYear, ancient.MaxYear) ||
		!MatchesYearRange(499, ancient.MinYear, ancient.MaxYear) ||
		MatchesYearRange(0, ancient.MinYear, ancient.MaxYear) ||
		MatchesYearRange(500, ancient.MinYear, ancient.MaxYear) {
		t.Fatal("MatchesYearRange ancient behavior failed")
	}
	if !MatchesYearRange(0, 0, 0) || MatchesYearRange(0, 2000, 0) || MatchesYearRange(0, 0, 1900) {
		t.Fatal("MatchesYearRange zero-year behavior failed")
	}
	if !AbridgedFilterAny.Matches(AbridgedUnknown) || !AbridgedFilterUnknown.Matches(AbridgedUnknown) ||
		AbridgedFilterUnknown.Matches(AbridgedUnabridged) || !AbridgedFilterAbridged.Matches(AbridgedYes) {
		t.Fatal("AbridgedFilter.Matches failed")
	}
}

func TestWorkKeys(t *testing.T) {
	for _, k := range []string{"loc:12345", "loc:n79012345", "se:jane-austen/pride-and-prejudice", "se:homer_iliad"} {
		if !IsValidNonOLWorkKey(k) || !ValidateWorkKey(k) || NormalizeWorkKey(k) != k {
			t.Errorf("non-OL work key %q rejected", k)
		}
		if NormalizeOLWorkKey(k) != "" {
			t.Errorf("NormalizeOLWorkKey must not accept %q", k)
		}
	}
	if !ValidateWorkKey("/works/OL123W") || !IsValidOLWorkKey("/works/OL123W") || NormalizeWorkKey("OL123W") != "/works/OL123W" {
		t.Fatal("OL work key validation failed")
	}
	if CanonicalWorkKey("OL123W") != "/works/OL123W" || CanonicalWorkKey(" /works/OL123W ") != "/works/OL123W" ||
		CanonicalWorkKey("loc:12345") != "loc:12345" || CanonicalWorkKey("se:homer/iliad") != "se:homer/iliad" ||
		CanonicalWorkKey("legacy-key") != "legacy-key" || CanonicalWorkKey("") != "" {
		t.Fatal("CanonicalWorkKey normalization failed")
	}
	for _, nonOL := range []string{"", "loc:12345", "se:homer/iliad", "OL123W", " /works/OL123W ", "/works/OL123M", "random"} {
		if IsValidOLWorkKey(nonOL) {
			t.Errorf("IsValidOLWorkKey(%q) = true, want false", nonOL)
		}
	}
	for _, bad := range []string{"", "loc:", "se:", "loc:has space", "se:has\nnewline", "OL123W", "/works/OL123M", "random"} {
		if ValidateWorkKey(bad) {
			t.Errorf("ValidateWorkKey(%q) = true, want false", bad)
		}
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
	b := UserBook{
		ProfileOverrideMask: ProfileOverridePace,
		ProfileOverride:     PacePropulsive,
	}
	if EffectiveProfile(DemandAccessible|PaceUnhurried, b) != DemandAccessible|PacePropulsive {
		t.Fatal("profile override did not replace masked axis")
	}
	if EffectiveTone(ToneHopeful, b) != ToneHopeful {
		t.Fatal("inactive tone override should inherit")
	}
	b.ToneOverridden = true
	b.ToneOverride = ToneTense | ToneAtmospheric
	if EffectiveTone(ToneHopeful, b) != ToneTense|ToneAtmospheric {
		t.Fatal("active tone override should replace")
	}
	b.ToneOverride = 0
	if EffectiveTone(ToneHopeful, b) != 0 {
		t.Fatal("active empty tone override should clear")
	}
}

func TestEntityValidation(t *testing.T) {
	type entity interface{ Validate() error }
	valid := []entity{
		Work{Title: "A", Key: "/works/OL1W", Year: -2100, ReadingProfile: DemandDemanding | PaceUnhurried, ToneMask: ToneAtmospheric | ToneReflective, GenreThemes: AllGenreThemesMask, MergedOLKeys: []string{"/works/OL2W", "/works/OL3W", "loc:12345", "se:homer/iliad"}, Flags: WorkFlagCoverLocked},
		Work{Title: "B", Key: "loc:98765", MergedOLKeys: []string{}},
		Work{Title: "C", Key: "se:homer/iliad", MergedOLKeys: []string{"/works/OL4W", "loc:98765"}},
		Work{Title: "D", Key: "legacy-work-key", MergedOLKeys: []string{"/works/OL5W"}},
		Classification{ReadingProfile: PacePropulsive, ToneMask: ToneWitty, GenreThemes: GenreFiction | GenreMystery, Source: ClassificationCurated},
		Edition{WorkID: 1, ISBN13: "9781234567890", Abridged: AbridgedUnabridged, Flags: EditionFlagReference},
		Edition{WorkID: 1, Abridged: AbridgedYes, Flags: EditionFlagDelta},
		User{Key: "k", Handle: "Reader"},
		UserBook{UserID: 1, WorkID: 1, Status: StatusPaused, ProfileOverrideMask: ProfileOverrideDemand, ProfileOverride: DemandAccessible, ToneOverridden: true, ToneOverride: ToneHopeful, Favorite: true, FavoriteRank: MaxPinnedFavorites, DeletedAt: 1700000000, FormatOverride: FormatPaperback},
		UserBookText{UserBookID: 1, Translator: strings.Repeat("a", MaxTranslatorBytes)},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, Outcome: OutcomeFinished, DNFKind: DNFSoft, Rating: 20, FormatOverride: FormatAudiobook, Reflection: "Memorable ending"},
		ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 100},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation, Value: 0},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation, Value: 450},
		ProgressNote{Kind: NoteThought, Text: "Great scene"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitPages, Location: "p. 47", Text: "Quoted passage"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitPercent, Location: "42%", Text: "Halfway mark"},
		ProgressNote{Kind: NoteThought, AnchorUnit: UnitAudioSeconds, Location: "01:15:00", Text: "Great narration"},
		ImportJob{UserID: 1, Source: ImportStoryGraphCSV, SkippedLegacyCols: SkipColAllMask},
	}
	for _, v := range valid {
		if err := v.Validate(); err != nil {
			t.Errorf("%T %+v: %v", v, v, err)
		}
	}
	for _, v := range []entity{
		Work{Title: " "},
		Work{Title: "A", ToneMask: ToneAtmospheric | ToneHopeful | ToneWitty},
		Work{Title: "A", ToneMask: 0x20},
		Work{Title: "A", GenreThemes: 1 << 27},
		Work{Title: "A", Key: "loc:"},
		Work{Title: "A", Key: "se:bad key"},
		Work{Title: "A", Key: "/works/OL1W", Flags: 1 << 1},
		Work{Title: "A", Key: "/works/OL1W", Flags: 0xff},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"/works/OL1W"}},
		Work{Title: "A", Key: "OL1W", MergedOLKeys: []string{"/works/OL1W"}},
		Work{Title: "A", Key: " /works/OL1W ", MergedOLKeys: []string{"/works/OL1W"}},
		Work{Title: "A", Key: "loc:12345", MergedOLKeys: []string{"loc:12345"}},
		Work{Title: "A", Key: "se:homer/iliad", MergedOLKeys: []string{"se:homer/iliad"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"OL2W"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"loc:"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"loc:bad space"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"se:"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"se:bad\tkey"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"/works/OL2W", "/works/OL2W"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"loc:12345", "loc:12345"}},
		Work{Title: "A", Key: "/works/OL1W", MergedOLKeys: []string{"bad-alias"}},
		Classification{ToneMask: ToneAtmospheric | ToneHopeful | ToneTense},
		Classification{GenreThemes: 1 << 27},
		Edition{}, Edition{WorkID: 1, ISBN13: "978123456789X"}, Edition{WorkID: 1, Abridged: AbridgedYes + 1},
		Edition{WorkID: 1, Flags: EditionFlagReference | EditionFlagDelta},
		Edition{WorkID: 1, Flags: 1 << 2},
		Edition{WorkID: 1, Flags: 0xff},
		User{Key: "k", Handle: " "}, User{Handle: "reader"},
		UserBook{WorkID: 1}, UserBook{UserID: 1, WorkID: 1, Rating: 21},
		UserBook{UserID: 1, WorkID: 1, FormatOverride: FormatPaperback + 1},
		UserBook{UserID: 1, WorkID: 1, DeletedAt: -1},
		UserBook{UserID: 1, WorkID: 1, FavoriteRank: MaxPinnedFavorites + 1},
		UserBook{UserID: 1, WorkID: 1, ProfileOverrideMask: 0x10},
		UserBook{UserID: 1, WorkID: 1, ProfileOverrideMask: 0, ProfileOverride: DemandAccessible},
		UserBook{UserID: 1, WorkID: 1, ToneOverridden: false, ToneOverride: ToneWitty},
		UserBook{UserID: 1, WorkID: 1, ToneOverridden: true, ToneOverride: ToneAtmospheric | ToneHopeful | ToneWitty},
		UserBookText{UserBookID: 1, Translator: strings.Repeat("a", MaxTranslatorBytes+1)},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, StartedDate: 20261231, EndedDate: 20260101},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, EndedDate: 20260229},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, DNFKind: DNFSoft + 1},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, Rating: 21},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, FormatOverride: FormatPaperback + 1},
		ProgressLog{}, ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 101},
		ProgressLog{ReadThroughID: 1, Unit: UnitAnnotation + 1, Value: 0},
		ProgressNote{Kind: NoteQuote + 1, Text: "bad"},
		ProgressNote{Kind: NoteThought, AnchorUnit: UnitAnnotation, Text: "bad anchor"},
		ProgressNote{Kind: NoteQuote, AnchorUnit: UnitAnnotation + 1, Text: "oob anchor"},
		ImportJob{UserID: 1, Source: ImportStoryGraphCSV, SkippedLegacyCols: 0x80},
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
	for _, v := range []any{UserBook{}, ProgressLog{}} {
		if !pointerFree(reflect.TypeOf(v)) {
			t.Errorf("%T must remain pointer-free", v)
		}
	}
	if got := unsafe.Sizeof(UserBook{}); got != 64 {
		t.Fatalf("unsafe.Sizeof(UserBook{}) = %d, want 64", got)
	}
	if got := unsafe.Sizeof(ReadThrough{}); got != 56 {
		t.Fatalf("unsafe.Sizeof(ReadThrough{}) = %d, want 56", got)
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
		"author_asc", "author_desc",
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
	for _, bad := range []string{"bogus", "ADDED_DESC", "title", "author", "pages", "pub_year", "favorite_rank_desc", "deleted_asc", " "} {
		if ValidBooksSort(bad) {
			t.Errorf("ValidBooksSort(%q) = true, want false", bad)
		}
		if ValidSmartShelfSort(bad) {
			t.Errorf("ValidSmartShelfSort(%q) = true, want false", bad)
		}
	}

	valid := []SmartShelf{
		{
			Name:              "Translated Favorites",
			ShelfSlot:         -1,
			FavoriteOnly:      true,
			Contributor:       "Bill Johnston",
			DNFKind:           DNFSoft,
			AbridgedFilter:    AbridgedFilterUnabridged,
			GenreThemeInclude: uint32(GenreFiction | GenreLiterary),
			GenreThemeExclude: uint32(GenreHorror),
			ProfileInclude:    ProfileFilterDemandDemanding | ProfileFilterPaceUnhurried,
			ProfileExclude:    ProfileFilterEmotionalWeightHeavy,
			ToneInclude:       ToneAtmospheric | ToneReflective | ToneHopeful,
			ToneExclude:       ToneTense,
			TaxonomyFlags:     TaxonomyFlagUnknownKind,
			Language:          "en",
			MinAudioSeconds:   3600,
			MaxAudioSeconds:   72000,
			HasNotes:          true,
			HasQuote:          true,
			Sort:              "favorite_rank_asc",
		},
		{
			Name:           "Max Contributor Length",
			ShelfSlot:      0,
			Contributor:    strings.Repeat("a", 128),
			DNFKind:        DNFHard,
			AbridgedFilter: AbridgedFilterUnknown,
			Sort:           "pub_year_desc",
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
		{Name: "Bad AbridgedFilter", ShelfSlot: -1, AbridgedFilter: AbridgedFilterUnknown + 1},
		{Name: "Bad GenreInclude", ShelfSlot: -1, GenreThemeInclude: 1 << 27},
		{Name: "Bad GenreExclude", ShelfSlot: -1, GenreThemeExclude: 1 << 27},
		{Name: "Bad ProfileInclude", ShelfSlot: -1, ProfileInclude: 1 << 12},
		{Name: "Bad ProfileExclude UnknownBit", ShelfSlot: -1, ProfileExclude: ProfileFilterPaceUnknown},
		{Name: "Bad ToneInclude", ShelfSlot: -1, ToneInclude: 0x20},
		{Name: "Bad ToneExclude", ShelfSlot: -1, ToneExclude: 0x20},
		{Name: "Bad TaxonomyFlags", ShelfSlot: -1, TaxonomyFlags: 0x10},
		{Name: "Bad AudioRange", ShelfSlot: -1, MinAudioSeconds: 100, MaxAudioSeconds: 50},
		{Name: "Too Long Language", ShelfSlot: -1, Language: strings.Repeat("e", 33)},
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

	hash := [32]byte{1}
	validTokens := []AccessToken{
		{UserID: 1, TokenHash: hash, Scopes: ScopeShare},
		{UserID: 1, TokenHash: hash, Scopes: ScopeRead | ScopeWrite | ScopeShare},
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100},
	}
	for _, tok := range validTokens {
		if err := tok.Validate(); err != nil {
			t.Errorf("AccessToken %+v rejected: %v", tok, err)
		}
	}
	invalidTokens := []AccessToken{
		{UserID: 1, TokenHash: hash, Scopes: 1 << 3},
		{UserID: 1, Scopes: ScopeRead},
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100, Label: "still-set"},
		{UserID: 1, Scopes: ScopeRead, RevokedAt: 100, LastUsedAt: 50},
	}
	for _, tok := range invalidTokens {
		if err := tok.Validate(); err == nil {
			t.Errorf("AccessToken %+v accepted, want error", tok)
		}
	}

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

func TestStage4Slice1bTitleAliasKindAndKeyOverride(t *testing.T) {
	if TitleAliasKind(0).Valid() {
		t.Fatal("TitleAliasKind(0) must be invalid")
	}
	if TitleAliasKind(9).Valid() {
		t.Fatal("TitleAliasKind(9) must be invalid")
	}
	if got := TitleAliasKind(0).String(); got != "TitleAliasKind(0)" {
		t.Fatalf("TitleAliasKind(0).String() = %q", got)
	}
	if got := TitleAliasKind(99).String(); got != "TitleAliasKind(99)" {
		t.Fatalf("TitleAliasKind(99).String() = %q", got)
	}

	kinds := []struct {
		k    TitleAliasKind
		name string
	}{
		{TitleAliasCanonical, "canonical"},
		{TitleAliasOLArchiveEdition, "ol_archive_edition_title"},
		{TitleAliasLeadingArticleStripped, "leading_article_stripped"},
		{TitleAliasSubtitleStripped, "subtitle_stripped"},
		{TitleAliasMerged, "merged_title_alias"},
		{TitleAliasDArtagnanThreeMusketeers, "dartagnan_three_musketeers"},
		{TitleAliasDArtagnanTwentyYearsAfter, "dartagnan_twenty_years_after"},
		{TitleAliasDArtagnanVicomteBragelonne, "dartagnan_vicomte_bragelonne"},
	}
	for i, tc := range kinds {
		if uint8(tc.k) != uint8(i+1) {
			t.Fatalf("kind %s has value %d, want %d", tc.name, tc.k, i+1)
		}
		if !tc.k.Valid() {
			t.Fatalf("kind %d (%s) not valid", tc.k, tc.name)
		}
		if tc.k.String() != tc.name {
			t.Fatalf("kind %d String() = %q, want %q", tc.k, tc.k.String(), tc.name)
		}
		got, ok := ParseTitleAliasKind("  " + strings.ToUpper(tc.name) + " ")
		if !ok || got != tc.k {
			t.Fatalf("ParseTitleAliasKind(%q) = (%v, %v), want (%v, true)", tc.name, got, ok, tc.k)
		}
	}
	if _, ok := ParseTitleAliasKind("unknown"); ok {
		t.Fatal("ParseTitleAliasKind(unknown) succeeded")
	}
	if _, ok := ParseTitleAliasKind(""); ok {
		t.Fatal("ParseTitleAliasKind('') succeeded")
	}

	validOverrides := []KeyOverride{
		{FromKey: "/works/OL1W", ToKey: "/works/OL2W"},
		{FromKey: "loc:n12345", ToKey: "/works/OL99W", Rule: "editions_merge", RequiresAuthor: "alexandre dumas", ExcludesDerivative: true},
		{FromKey: "/works/OL10W", ToKey: "se:dumas/three-musketeers", Rule: strings.Repeat("r", MaxKeyOverrideRuleBytes), RequiresAuthor: strings.Repeat("a", MaxKeyOverrideAuthorBytes)},
	}
	for _, ov := range validOverrides {
		if err := ov.Validate(); err != nil {
			t.Errorf("KeyOverride %+v rejected: %v", ov, err)
		}
	}

	invalidOverrides := []KeyOverride{
		{FromKey: "", ToKey: "/works/OL2W"},
		{FromKey: "/works/OL1W", ToKey: ""},
		{FromKey: "/works/OL1W", ToKey: "/works/OL1W"},
		{FromKey: "OL1W", ToKey: "/works/OL2W"},          // unnormalized OL key
		{FromKey: "/works/OL1W", ToKey: "OL2W"},          // unnormalized OL key
		{FromKey: "bad:key", ToKey: "/works/OL2W"},       // unknown prefix
		{FromKey: "/works/OL1W", ToKey: "loc:has space"}, // whitespace in non-OL key
		{FromKey: "loc:" + strings.Repeat("x", MaxKeyOverrideKeyBytes), ToKey: "/works/OL2W"},
		{FromKey: "/works/OL1W", ToKey: "loc:" + strings.Repeat("x", MaxKeyOverrideKeyBytes)},
		{FromKey: "/works/OL1W", ToKey: "/works/OL2W", Rule: strings.Repeat("r", MaxKeyOverrideRuleBytes+1)},
		{FromKey: "/works/OL1W", ToKey: "/works/OL2W", RequiresAuthor: strings.Repeat("a", MaxKeyOverrideAuthorBytes+1)},
		{FromKey: "/works/OL1W", ToKey: "/works/OL2W", Rule: "\xff\xfe"},
		{FromKey: "/works/OL1W", ToKey: "/works/OL2W", RequiresAuthor: "\xff"},
	}
	for _, ov := range invalidOverrides {
		if err := ov.Validate(); err == nil {
			t.Errorf("invalid KeyOverride %+v accepted", ov)
		}
	}
}

func TestStage4Slice1bCanonicalAndValidISBN13Uint64(t *testing.T) {
	validCases := []struct {
		raw  string
		want uint64
	}{
		{"9780441172719", 9780441172719},
		{"978-0-441-17271-9", 9780441172719},
		{" 978 0 441 17271 9 ", 9780441172719},
		{`="978-0-441-17271-9"`, 9780441172719},
		{"9791090636071", 9791090636071},
		{"979-10-90636-07-1", 9791090636071},
		{"0441172717", 9780441172719},
		{"0-441-17271-7", 9780441172719},
		{"080442957X", 9780804429573},
		{"0-8044-2957-x", 9780804429573},
		{"0 8044 2957 X", 9780804429573},
		{`="0-8044-2957-x"`, 9780804429573},
		{"9780000000002", 9780000000002}, // min valid 978
		{"9799999999990", 9799999999990}, // max valid 979
	}
	for _, tc := range validCases {
		got, ok := CanonicalISBN13Uint64(tc.raw)
		if !ok || got != tc.want {
			t.Errorf("CanonicalISBN13Uint64(%q) = (%d, %v), want (%d, true)", tc.raw, got, ok, tc.want)
		}
		if !ValidISBN13Uint64(tc.want) {
			t.Errorf("ValidISBN13Uint64(%d) = false, want true", tc.want)
		}
	}

	invalidRaw := []string{
		"",
		"   ",
		"9780441172718", // bad check digit
		"9791090636070", // bad check digit
		"9770441172710", // wrong prefix (977)
		"9800000000002", // wrong prefix (980)
		"0441172718",    // bad ISBN-10 check digit
		"0804429570",    // bad ISBN-10 check digit (should be X)
		"0X04429571",    // X not in last position
		"978044117271X", // X in ISBN-13
		"123456789",     // 9 digits
		"12345678901",   // 11 digits
		"97804411727190",
		"978-0-441-17271-a",
		"placeholder-isbn",
	}
	for _, raw := range invalidRaw {
		if got, ok := CanonicalISBN13Uint64(raw); ok {
			t.Errorf("CanonicalISBN13Uint64(%q) = (%d, true), want false", raw, got)
		}
	}

	invalidUint := []uint64{
		0,
		1234567890,
		9779999999998,
		9780000000000, // bad check digit
		9780441172718, // bad check digit
		9799999999999, // bad check digit
		9800000000000,
		^uint64(0),
	}
	for _, v := range invalidUint {
		if ValidISBN13Uint64(v) {
			t.Errorf("ValidISBN13Uint64(%d) = true, want false", v)
		}
	}
}

func TestUserLocalWorkAndEditionValidation(t *testing.T) {
	if err := (Work{Title: "My Private Book", OwnerUserID: 7}).Validate(); err != nil {
		t.Fatalf("valid user-local work rejected: %v", err)
	}
	if err := (Work{Title: "My Private Book", OwnerUserID: 7, MergedOLKeys: []string{"/works/OL99W"}}).Validate(); err == nil {
		t.Fatal("user-local work with MergedOLKeys accepted")
	}
	if err := (Work{Title: "My Private Book", OwnerUserID: 7, Flags: WorkFlagCoverLocked}).Validate(); err == nil {
		t.Fatal("user-local work with WorkFlagCoverLocked accepted")
	}
	if err := (Edition{WorkID: 1, OwnerUserID: 7, Flags: EditionFlagDelta}).Validate(); err != nil {
		t.Fatalf("valid user-local edition rejected: %v", err)
	}
}

func TestCatalogSubmissionTypesAndValidation(t *testing.T) {
	kinds := []struct {
		k    SubmissionKind
		want string
	}{
		{SubmissionSuggestUpdate, "suggest_update"},
		{SubmissionSubmitCover, "submit_cover"},
		{SubmissionNewWork, "new_work"},
		{SubmissionNewEdition, "new_edition"},
		{SubmissionUnverifiedISBNAlias, "unverified_isbn_alias"},
	}
	for _, tc := range kinds {
		if !tc.k.Valid() {
			t.Errorf("SubmissionKind(%d).Valid() = false", tc.k)
		}
		if got := tc.k.String(); got != tc.want {
			t.Errorf("SubmissionKind(%d).String() = %q, want %q", tc.k, got, tc.want)
		}
	}
	if SubmissionKind(0).Valid() || SubmissionKind(6).Valid() {
		t.Fatal("out-of-range SubmissionKind accepted")
	}
	if got := SubmissionKind(99).String(); got != "SubmissionKind(99)" {
		t.Errorf("unknown SubmissionKind string = %q", got)
	}

	statuses := []struct {
		s    SubmissionStatus
		want string
	}{
		{SubmissionOpen, "open"},
		{SubmissionApproved, "approved"},
		{SubmissionRejected, "rejected"},
		{SubmissionWithdrawn, "withdrawn"},
	}
	for _, tc := range statuses {
		if !tc.s.Valid() {
			t.Errorf("SubmissionStatus(%d).Valid() = false", tc.s)
		}
		if got := tc.s.String(); got != tc.want {
			t.Errorf("SubmissionStatus(%d).String() = %q, want %q", tc.s, got, tc.want)
		}
	}
	if SubmissionStatus(0).Valid() || SubmissionStatus(5).Valid() {
		t.Fatal("out-of-range SubmissionStatus accepted")
	}
	if got := SubmissionStatus(99).String(); got != "SubmissionStatus(99)" {
		t.Errorf("unknown SubmissionStatus string = %q", got)
	}

	cats := []struct {
		c    SubmissionCategory
		want string
	}{
		{SubmissionCatNone, "none"},
		{SubmissionCatWrongCover, "wrong_cover"},
		{SubmissionCatWrongISBN, "wrong_isbn"},
		{SubmissionCatWrongTitleAuthor, "wrong_title_author"},
		{SubmissionCatDuplicateWork, "duplicate_work"},
		{SubmissionCatWrongPagesYear, "wrong_pages_year"},
		{SubmissionCatWrongTaxonomy, "wrong_taxonomy"},
		{SubmissionCatMissingSeries, "missing_series"},
		{SubmissionCatOther, "other"},
	}
	for _, tc := range cats {
		if !tc.c.Valid() {
			t.Errorf("SubmissionCategory(%d).Valid() = false", tc.c)
		}
		if got := tc.c.String(); got != tc.want {
			t.Errorf("SubmissionCategory(%d).String() = %q, want %q", tc.c, got, tc.want)
		}
	}
	if SubmissionCategory(9).Valid() {
		t.Fatal("out-of-range SubmissionCategory accepted")
	}
	if got := SubmissionCategory(99).String(); got != "SubmissionCategory(99)" {
		t.Errorf("unknown SubmissionCategory string = %q", got)
	}

	sha := [32]byte{1, 2, 3}
	validSubs := []CatalogSubmission{
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, Category: SubmissionCatWrongTitleAuthor, WorkID: 10, PayloadJSON: `{"note":"fix typo"}`},
		{UserID: 1, Kind: SubmissionSubmitCover, Status: SubmissionOpen, WorkID: 10, PendingCoverSHA256: sha},
		{UserID: 2, Kind: SubmissionNewWork, Status: SubmissionApproved, PayloadJSON: strings.Repeat("x", MaxSubmissionPayloadBytes), PendingCoverSHA256: sha},
		{UserID: 2, Kind: SubmissionNewEdition, Status: SubmissionRejected, WorkID: 5, EditionID: 9, PendingCoverSHA256: sha},
		{UserID: 3, Kind: SubmissionUnverifiedISBNAlias, Status: SubmissionWithdrawn, WorkID: 5, PayloadJSON: `{"isbn":"9780441172719"}`},
	}
	for _, sub := range validSubs {
		if err := sub.Validate(); err != nil {
			t.Errorf("valid CatalogSubmission %+v rejected: %v", sub, err)
		}
	}

	invalidSubs := []CatalogSubmission{
		{UserID: 0, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen},
		{UserID: 1, Kind: 0, Status: SubmissionOpen},
		{UserID: 1, Kind: 6, Status: SubmissionOpen},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: 0},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: 5},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, Category: 9},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, PayloadJSON: strings.Repeat("a", MaxSubmissionPayloadBytes+1)},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, PayloadJSON: string([]byte{0xff, 0xfe})},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, CreatedAt: -1},
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, UpdatedAt: -1},
		{UserID: 1, Kind: SubmissionSubmitCover, Status: SubmissionOpen, WorkID: 10},              // missing SHA
		{UserID: 1, Kind: SubmissionSubmitCover, Status: SubmissionOpen, PendingCoverSHA256: sha}, // missing WorkID
		{UserID: 1, Kind: SubmissionSuggestUpdate, Status: SubmissionOpen, WorkID: 10, PendingCoverSHA256: sha},
		{UserID: 1, Kind: SubmissionUnverifiedISBNAlias, Status: SubmissionOpen, WorkID: 10, PendingCoverSHA256: sha},
	}
	for _, sub := range invalidSubs {
		if err := sub.Validate(); err == nil {
			t.Errorf("invalid CatalogSubmission %+v accepted", sub)
		}
	}
}
