package model

import (
	"reflect"
	"slices"
	"testing"
)

func TestValues(t *testing.T) {
	for n := range 256 {
		if Format(n).Valid() != (n <= 3) || Status(n).Valid() != (n <= 3) ||
			Outcome(n).Valid() != (n <= 2) || ProgressUnit(n).Valid() != (n <= 2) ||
			Pace(n).Valid() != (n <= 3) || Rating(n).Valid() != (n <= 10) {
			t.Errorf("enum bounds at %d", n)
		}
	}
	for i, want := range []string{"unrated", "0.5", "1.0", "1.5", "2.0", "2.5", "3.0", "3.5", "4.0", "4.5", "5.0"} {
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
		Work{Title: "A"},
		Edition{WorkID: 1, ISBN13: "9781234567890"},
		User{Key: "k", Handle: "Reader"},
		UserBook{UserID: 1, WorkID: 1},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1},
		ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 100},
	}
	for _, v := range valid {
		if err := v.Validate(); err != nil {
			t.Errorf("%T %+v: %v", v, v, err)
		}
	}
	for _, v := range []entity{
		Work{Title: " "}, Work{Title: "A", Moods: 1 << 16},
		Edition{}, Edition{WorkID: 1, ISBN13: "978123456789X"},
		User{Key: "k", Handle: " "}, User{Handle: "reader"},
		UserBook{WorkID: 1}, UserBook{UserID: 1, WorkID: 1, Rating: 11},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, StartedDate: 20261231, EndedDate: 20260101},
		ReadThrough{UserID: 1, WorkID: 1, UserBookID: 1, EndedDate: 20260229},
		ProgressLog{}, ProgressLog{ReadThroughID: 1, Unit: UnitPercent, Value: 101},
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
	for _, v := range []any{UserBook{}, ReadThrough{}, ProgressLog{}} {
		if !pointerFree(reflect.TypeOf(v)) {
			t.Errorf("%T must remain pointer-free", v)
		}
	}
}
