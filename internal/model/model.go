// Package model contains HashBooks's persisted reading records and value types.
package model

import (
	"errors"
	"fmt"
	"math/bits"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

type Format uint8

const (
	FormatUnknown Format = iota
	FormatPrint
	FormatEbook
	FormatAudiobook
	FormatHardcover
	FormatPaperback
)

func (v Format) Valid() bool { return v <= FormatPaperback }

type Status uint8

const (
	StatusTBR Status = iota
	StatusReading
	StatusFinished
	StatusDNF
	StatusPaused
)

func (v Status) Valid() bool { return v <= StatusPaused }

type Outcome uint8

const (
	OutcomeInProgress Outcome = iota
	OutcomeFinished
	OutcomeDNF
)

func (v Outcome) Valid() bool { return v <= OutcomeDNF }

type ProgressUnit uint8

const (
	UnitPages ProgressUnit = iota
	UnitPercent
	UnitAudioSeconds
	UnitAnnotation
)

func (v ProgressUnit) Valid() bool { return v <= UnitAnnotation }

func (v ProgressUnit) String() string {
	switch v {
	case UnitPages:
		return "pages"
	case UnitPercent:
		return "percent"
	case UnitAudioSeconds:
		return "audio_seconds"
	case UnitAnnotation:
		return "annotation"
	default:
		return fmt.Sprintf("ProgressUnit(%d)", v)
	}
}

type DNFKind uint8

const (
	DNFUnspecified DNFKind = iota
	DNFHard
	DNFSoft
)

func (v DNFKind) Valid() bool { return v <= DNFSoft }

func (v DNFKind) String() string {
	switch v {
	case DNFUnspecified:
		return "unspecified"
	case DNFHard:
		return "hard"
	case DNFSoft:
		return "soft"
	default:
		return fmt.Sprintf("DNFKind(%d)", v)
	}
}

type NoteKind uint8

const (
	NoteThought NoteKind = iota
	NoteQuote
)

func (v NoteKind) Valid() bool { return v <= NoteQuote }

func (v NoteKind) String() string {
	switch v {
	case NoteThought:
		return "thought"
	case NoteQuote:
		return "quote"
	default:
		return fmt.Sprintf("NoteKind(%d)", v)
	}
}

type AbridgedState uint8

const (
	AbridgedUnknown AbridgedState = iota
	AbridgedUnabridged
	AbridgedYes
)

func (v AbridgedState) Valid() bool { return v <= AbridgedYes }

func (v AbridgedState) String() string {
	switch v {
	case AbridgedUnknown:
		return "unknown"
	case AbridgedUnabridged:
		return "unabridged"
	case AbridgedYes:
		return "abridged"
	default:
		return fmt.Sprintf("AbridgedState(%d)", v)
	}
}

// AbridgedFilter is a 4-way filter distinct from AbridgedState so saved
// SmartShelves distinguish "Any" from "Unknown".
type AbridgedFilter uint8

const (
	AbridgedFilterAny        AbridgedFilter = 0
	AbridgedFilterUnabridged AbridgedFilter = 1
	AbridgedFilterAbridged   AbridgedFilter = 2
	AbridgedFilterUnknown    AbridgedFilter = 3
)

func (f AbridgedFilter) Valid() bool { return f <= AbridgedFilterUnknown }

func (f AbridgedFilter) String() string {
	switch f {
	case AbridgedFilterAny:
		return "any"
	case AbridgedFilterUnabridged:
		return "unabridged"
	case AbridgedFilterAbridged:
		return "abridged"
	case AbridgedFilterUnknown:
		return "unknown"
	default:
		return fmt.Sprintf("AbridgedFilter(%d)", f)
	}
}

func ParseAbridgedFilter(s string) (AbridgedFilter, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "any":
		return AbridgedFilterAny, true
	case "unabridged":
		return AbridgedFilterUnabridged, true
	case "abridged", "yes":
		return AbridgedFilterAbridged, true
	case "unknown":
		return AbridgedFilterUnknown, true
	default:
		return 0, false
	}
}

func (f AbridgedFilter) Matches(state AbridgedState) bool {
	switch f {
	case AbridgedFilterAny:
		return true
	case AbridgedFilterUnabridged:
		return state == AbridgedUnabridged
	case AbridgedFilterAbridged:
		return state == AbridgedYes
	case AbridgedFilterUnknown:
		return state == AbridgedUnknown
	default:
		return false
	}
}

type OwnedFormats uint8

const (
	OwnPrint OwnedFormats = 1 << iota
	OwnHardcover
	OwnPaperback
	OwnEbook
	OwnAudiobook
)

func (v OwnedFormats) Valid() bool {
	return v & ^(OwnPrint|OwnHardcover|OwnPaperback|OwnEbook|OwnAudiobook) == 0
}

type Rating uint8

func (v Rating) Valid() bool { return v <= 20 }

func (v Rating) String() string {
	if v == 0 {
		return "unrated"
	}
	return fmt.Sprintf("%d.%s", v/4, [...]string{"0", "25", "5", "75"}[v%4])
}

func ParseRating(s string) (Rating, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "unrated" {
		return 0, nil
	}
	whole, fraction, decimal := strings.Cut(s, ".")
	if len(whole) == 1 && whole[0] >= '0' && whole[0] <= '5' && (!decimal || fraction != "") {
		stars := Rating(whole[0]-'0') * 4
		switch fraction {
		case "", "0", "00":
		case "25":
			stars++
		case "5", "50":
			stars += 2
		case "75":
			stars += 3
		default:
			return 0, errors.New("invalid rating fraction")
		}
		if stars.Valid() {
			return stars, nil
		}
	}
	return 0, errors.New("invalid rating")
}

// ProfileAxis identifies one of the 4 two-bit reading-profile axes packed in ReadingProfile.
type ProfileAxis uint8

const (
	AxisDemand          ProfileAxis = 0 // bits 0..1 (0x03): Accessible / Demanding
	AxisPace            ProfileAxis = 1 // bits 2..3 (0x0c): Unhurried / Propulsive
	AxisContinuity      ProfileAxis = 2 // bits 4..5 (0x30): DipIn / Cumulative
	AxisEmotionalWeight ProfileAxis = 3 // bits 6..7 (0xc0): Gentle / Heavy
)

func (a ProfileAxis) Valid() bool { return a <= AxisEmotionalWeight }

func (a ProfileAxis) String() string {
	switch a {
	case AxisDemand:
		return "demand"
	case AxisPace:
		return "pace"
	case AxisContinuity:
		return "continuity"
	case AxisEmotionalWeight:
		return "emotional_weight"
	default:
		return fmt.Sprintf("ProfileAxis(%d)", a)
	}
}

func ParseProfileAxis(s string) (ProfileAxis, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "demand":
		return AxisDemand, true
	case "pace":
		return AxisPace, true
	case "continuity":
		return AxisContinuity, true
	case "emotional_weight", "emotional-weight", "emotionalweight", "emotional weight":
		return AxisEmotionalWeight, true
	default:
		return 0, false
	}
}

// AxisValue is the 2-bit state for a single ReadingProfile axis.
type AxisValue uint8

const (
	AxisUnknown  AxisValue = 0b00
	AxisExtremeA AxisValue = 0b01
	AxisExtremeB AxisValue = 0b10
	AxisNeither  AxisValue = 0b11 // Internal-only; never matched by extA/extB/Unknown filters.
)

func (v AxisValue) Valid() bool { return v <= AxisNeither }

// ReadingProfile packs 4 two-bit reading axes into a single byte:
//   - Bits 0..1 (0x03): Demand (01 Accessible, 10 Demanding)
//   - Bits 2..3 (0x0c): Pace (01 Unhurried, 10 Propulsive)
//   - Bits 4..5 (0x30): Continuity (01 DipIn, 10 Cumulative)
//   - Bits 6..7 (0xc0): EmotionalWeight (01 Gentle, 10 Heavy)
type ReadingProfile uint8

const (
	DemandAccessible       ReadingProfile = ReadingProfile(AxisExtremeA) << (2 * AxisDemand)          // 0x01
	DemandDemanding        ReadingProfile = ReadingProfile(AxisExtremeB) << (2 * AxisDemand)          // 0x02
	DemandNeither          ReadingProfile = ReadingProfile(AxisNeither) << (2 * AxisDemand)           // 0x03
	PaceUnhurried          ReadingProfile = ReadingProfile(AxisExtremeA) << (2 * AxisPace)            // 0x04
	PacePropulsive         ReadingProfile = ReadingProfile(AxisExtremeB) << (2 * AxisPace)            // 0x08
	PaceNeither            ReadingProfile = ReadingProfile(AxisNeither) << (2 * AxisPace)             // 0x0c
	ContinuityDipIn        ReadingProfile = ReadingProfile(AxisExtremeA) << (2 * AxisContinuity)      // 0x10
	ContinuityCumulative   ReadingProfile = ReadingProfile(AxisExtremeB) << (2 * AxisContinuity)      // 0x20
	ContinuityNeither      ReadingProfile = ReadingProfile(AxisNeither) << (2 * AxisContinuity)       // 0x30
	EmotionalWeightGentle  ReadingProfile = ReadingProfile(AxisExtremeA) << (2 * AxisEmotionalWeight) // 0x40
	EmotionalWeightHeavy   ReadingProfile = ReadingProfile(AxisExtremeB) << (2 * AxisEmotionalWeight) // 0x80
	EmotionalWeightNeither ReadingProfile = ReadingProfile(AxisNeither) << (2 * AxisEmotionalWeight)  // 0xc0
)

const (
	ProfileOverrideDemand          uint8 = 1 << AxisDemand          // 0x01
	ProfileOverridePace            uint8 = 1 << AxisPace            // 0x02
	ProfileOverrideContinuity      uint8 = 1 << AxisContinuity      // 0x04
	ProfileOverrideEmotionalWeight uint8 = 1 << AxisEmotionalWeight // 0x08
	ProfileOverrideAllMask         uint8 = 0x0f
)

// SpreadProfileOverrideMask expands the 4-bit per-axis override mask into the
// corresponding 8-bit ReadingProfile bitmask (two bits per axis).
func SpreadProfileOverrideMask(mask uint8) uint8 {
	var m uint8
	if mask&ProfileOverrideDemand != 0 {
		m |= 0x03
	}
	if mask&ProfileOverridePace != 0 {
		m |= 0x0c
	}
	if mask&ProfileOverrideContinuity != 0 {
		m |= 0x30
	}
	if mask&ProfileOverrideEmotionalWeight != 0 {
		m |= 0xc0
	}
	return m
}

func ValidProfileOverride(mask uint8, override ReadingProfile) bool {
	if mask&^ProfileOverrideAllMask != 0 {
		return false
	}
	return uint8(override)&^SpreadProfileOverrideMask(mask) == 0
}

func (p ReadingProfile) Axis(a ProfileAxis) AxisValue {
	if !a.Valid() {
		return AxisUnknown
	}
	return AxisValue((uint8(p) >> (2 * uint8(a))) & 0x03)
}

func (p ReadingProfile) WithAxis(a ProfileAxis, v AxisValue) ReadingProfile {
	if !a.Valid() {
		return p
	}
	shift := 2 * uint8(a)
	return ReadingProfile((uint8(p) &^ (0x03 << shift)) | ((uint8(v) & 0x03) << shift))
}

func (p ReadingProfile) Demand() AxisValue          { return p.Axis(AxisDemand) }
func (p ReadingProfile) Pace() AxisValue            { return p.Axis(AxisPace) }
func (p ReadingProfile) Continuity() AxisValue      { return p.Axis(AxisContinuity) }
func (p ReadingProfile) EmotionalWeight() AxisValue { return p.Axis(AxisEmotionalWeight) }

// ApplyOverride replaces every axis whose bit is set in mask (lower 4 bits)
// with the corresponding 2-bit value from override.
func (p ReadingProfile) ApplyOverride(mask uint8, override ReadingProfile) ReadingProfile {
	bitMask := SpreadProfileOverrideMask(mask)
	return ReadingProfile((uint8(p) &^ bitMask) | (uint8(override) & bitMask))
}

func (p ReadingProfile) AxisString(a ProfileAxis) string {
	return FormatAxisValue(a, p.Axis(a))
}

func FormatAxisValue(a ProfileAxis, v AxisValue) string {
	switch v {
	case AxisUnknown:
		return "unknown"
	case AxisNeither:
		return "neither"
	case AxisExtremeA:
		switch a {
		case AxisDemand:
			return "accessible"
		case AxisPace:
			return "unhurried"
		case AxisContinuity:
			return "dip_in"
		case AxisEmotionalWeight:
			return "gentle"
		}
	case AxisExtremeB:
		switch a {
		case AxisDemand:
			return "demanding"
		case AxisPace:
			return "propulsive"
		case AxisContinuity:
			return "cumulative"
		case AxisEmotionalWeight:
			return "heavy"
		}
	}
	return fmt.Sprintf("AxisValue(%d)", v)
}

func ParseAxisValue(a ProfileAxis, s string) (AxisValue, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "unknown":
		return AxisUnknown, a.Valid()
	case "neither":
		return AxisNeither, a.Valid()
	case "accessible":
		return AxisExtremeA, a == AxisDemand
	case "demanding":
		return AxisExtremeB, a == AxisDemand
	case "unhurried":
		return AxisExtremeA, a == AxisPace
	case "propulsive":
		return AxisExtremeB, a == AxisPace
	case "dip_in", "dip-in", "dipin", "dip in":
		return AxisExtremeA, a == AxisContinuity
	case "cumulative":
		return AxisExtremeB, a == AxisContinuity
	case "gentle":
		return AxisExtremeA, a == AxisEmotionalWeight
	case "heavy":
		return AxisExtremeB, a == AxisEmotionalWeight
	default:
		return AxisUnknown, false
	}
}

func ParseProfilePole(s string) (ProfileAxis, AxisValue, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "accessible":
		return AxisDemand, AxisExtremeA, true
	case "demanding":
		return AxisDemand, AxisExtremeB, true
	case "unhurried":
		return AxisPace, AxisExtremeA, true
	case "propulsive":
		return AxisPace, AxisExtremeB, true
	case "dip_in", "dip-in", "dipin", "dip in":
		return AxisContinuity, AxisExtremeA, true
	case "cumulative":
		return AxisContinuity, AxisExtremeB, true
	case "gentle":
		return AxisEmotionalWeight, AxisExtremeA, true
	case "heavy":
		return AxisEmotionalWeight, AxisExtremeB, true
	default:
		return 0, AxisUnknown, false
	}
}

// Profile filter masks use 12 bits (4 axes x 3 consecutive bits: [0]=unknown, [1]=extA, [2]=extB).
// Upper 4 bits must be 0. ProfileExclude must additionally have ProfileExcludeUnknownBits == 0.
const (
	ProfileFilterDemandUnknown          uint16 = 1 << 0
	ProfileFilterDemandAccessible       uint16 = 1 << 1
	ProfileFilterDemandDemanding        uint16 = 1 << 2
	ProfileFilterPaceUnknown            uint16 = 1 << 3
	ProfileFilterPaceUnhurried          uint16 = 1 << 4
	ProfileFilterPacePropulsive         uint16 = 1 << 5
	ProfileFilterContinuityUnknown      uint16 = 1 << 6
	ProfileFilterContinuityDipIn        uint16 = 1 << 7
	ProfileFilterContinuityCumulative   uint16 = 1 << 8
	ProfileFilterEmotionalWeightUnknown uint16 = 1 << 9
	ProfileFilterEmotionalWeightGentle  uint16 = 1 << 10
	ProfileFilterEmotionalWeightHeavy   uint16 = 1 << 11

	ProfileFilterAllMask      uint16 = 0x0fff
	ProfileExcludeUnknownBits uint16 = 0x0249 // bits 0, 3, 6, 9
)

// ProfileFilterBit returns the single filter mask bit for (axis, val).
// Returns 0 for invalid axes or AxisNeither (which is internal-only).
func ProfileFilterBit(axis ProfileAxis, val AxisValue) uint16 {
	if !axis.Valid() || val > AxisExtremeB {
		return 0
	}
	return uint16(1) << (3*uint(axis) + uint(val))
}

func ValidProfileInclude(mask uint16) bool {
	return mask <= ProfileFilterAllMask
}

func ValidProfileExclude(mask uint16) bool {
	return mask <= ProfileFilterAllMask && mask&ProfileExcludeUnknownBits == 0
}

// MatchesProfileFilter evaluates profile include/exclude algebra:
//   - OR within each axis, AND across axes for include.
//   - Exclude rejects matching known poles (extA/extB) and unconditionally retains 00 Unknown.
//   - Internal-only 11 Neither is never matched by Unknown/extA/extB include bits
//     and is not excluded by extA/extB exclude bits.
func MatchesProfileFilter(p ReadingProfile, include, exclude uint16) bool {
	for a := range ProfileAxis(4) {
		shift := 3 * uint(a)
		incAxis := (include >> shift) & 0x07
		excAxis := (exclude >> shift) & 0x07
		if incAxis == 0 && excAxis == 0 {
			continue
		}
		v := p.Axis(a)
		if incAxis != 0 {
			if v == AxisNeither {
				return false
			}
			if incAxis&(uint16(1)<<uint(v)) == 0 {
				return false
			}
		}
		if excAxis != 0 && (v == AxisExtremeA || v == AxisExtremeB) {
			if excAxis&(uint16(1)<<uint(v)) != 0 {
				return false
			}
		}
	}
	return true
}

// ToneMask is a 5-bit tone bitmask (0x1f). Stored book/work values allow at most 2 tones.
type ToneMask uint8

const (
	ToneAtmospheric ToneMask = 1 << iota // 0x01
	ToneHopeful                          // 0x02
	ToneReflective                       // 0x04
	ToneTense                            // 0x08
	ToneWitty                            // 0x10

	AllTonesMask ToneMask = 0x1f
)

var toneNames = [...]string{
	"atmospheric", "hopeful", "reflective", "tense", "witty",
}

// Valid checks whether m is a valid stored tone mask (<= 0x1f and at most 2 set bits).
func (m ToneMask) Valid() bool {
	return m <= AllTonesMask && bits.OnesCount8(uint8(m)) <= 2
}

// ValidFilter checks whether m is a valid tone filter mask (any combination of the 5 bits).
func (m ToneMask) ValidFilter() bool {
	return m <= AllTonesMask
}

func (m ToneMask) Has(v ToneMask) bool { return m&v == v }

func (m ToneMask) Names() []string   { return maskStrings(uint64(m), toneNames[:]) }
func (m ToneMask) Strings() []string { return m.Names() }

func ParseTone(s string) (ToneMask, bool) {
	mask, ok := parseMask(s, toneNames[:])
	return ToneMask(mask), ok
}

// GenreThemeMask is a 27-bit taxonomy bitmask (0x07ffffff) matching golden_catalog_v1.jsonl:
//   - Bits 0..1   Kind (2):    Fiction, Nonfiction
//   - Bits 2..12  Genre (11):  Fantasy..Crime
//   - Bits 13..21 Subject (9): Biography..SocietyPolitics
//   - Bits 22..26 Form (5):    Poetry..ShortStories
type GenreThemeMask uint32

const (
	// Bits 0..1: Kind (2)
	GenreFiction GenreThemeMask = 1 << iota
	GenreNonfiction

	// Bits 2..12: Genre (11)
	GenreFantasy
	GenreSciFi
	GenreMystery
	GenreThriller
	GenreHorror
	GenreHistorical
	GenreRomance
	GenreAdventure
	GenreLiterary
	GenreDystopian
	GenreCrime

	// Bits 13..21: Subject (9)
	GenreBiography
	GenreHistory
	GenrePhilosophy
	GenreReligion
	GenreScience
	GenreWar
	GenreNatureTravel
	GenreArtsCulture
	GenreSocietyPolitics

	// Bits 22..26: Form (5)
	GenrePoetry
	GenreDrama
	GenreEssays
	GenreMemoir
	GenreShortStories

	KindMask           GenreThemeMask = 0x00000003
	GenreMask          GenreThemeMask = 0x00001ffc
	SubjectMask        GenreThemeMask = 0x003fe000
	FormMask           GenreThemeMask = 0x07c00000
	AllGenreThemesMask GenreThemeMask = 0x07ffffff
)

var genreThemes = [...]string{
	// Kind (0..1)
	"fiction", "nonfiction",
	// Genre (2..12)
	"fantasy", "sci-fi", "mystery", "thriller", "horror",
	"historical", "romance", "adventure", "literary", "dystopian", "crime",
	// Subject (13..21)
	"biography", "history", "philosophy", "religion", "science",
	"war", "nature-travel", "arts-culture", "society-politics",
	// Form (22..26)
	"poetry", "drama", "essays", "memoir", "short-stories",
}

func (m GenreThemeMask) Valid() bool               { return m <= AllGenreThemesMask }
func (m GenreThemeMask) Has(v GenreThemeMask) bool { return m&v == v }
func (m GenreThemeMask) Strings() []string         { return maskStrings(uint64(m), genreThemes[:]) }
func (m GenreThemeMask) Names() []string           { return m.Strings() }

func ParseGenreTheme(s string) (GenreThemeMask, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "fiction":
		return GenreFiction, true
	case "nonfiction", "non-fiction", "non_fiction", "non fiction":
		return GenreNonfiction, true
	case "fantasy":
		return GenreFantasy, true
	case "sci-fi", "scifi", "sci_fi", "science-fiction", "science_fiction", "science fiction":
		return GenreSciFi, true
	case "mystery":
		return GenreMystery, true
	case "thriller":
		return GenreThriller, true
	case "horror":
		return GenreHorror, true
	case "historical", "historical-fiction", "historical_fiction", "historical fiction":
		return GenreHistorical, true
	case "romance":
		return GenreRomance, true
	case "adventure":
		return GenreAdventure, true
	case "literary", "literary-fiction", "literary_fiction", "literary fiction":
		return GenreLiterary, true
	case "dystopian":
		return GenreDystopian, true
	case "crime":
		return GenreCrime, true
	case "biography":
		return GenreBiography, true
	case "history":
		return GenreHistory, true
	case "philosophy":
		return GenrePhilosophy, true
	case "religion":
		return GenreReligion, true
	case "science":
		return GenreScience, true
	case "war":
		return GenreWar, true
	case "nature/travel", "nature-travel", "nature_travel", "naturetravel", "nature & travel", "nature and travel":
		return GenreNatureTravel, true
	case "arts/culture", "arts-culture", "arts_culture", "artsculture", "arts & culture", "arts and culture":
		return GenreArtsCulture, true
	case "society/politics", "society-politics", "society_politics", "societypolitics", "society & politics", "society and politics":
		return GenreSocietyPolitics, true
	case "poetry":
		return GenrePoetry, true
	case "drama":
		return GenreDrama, true
	case "essays":
		return GenreEssays, true
	case "memoir":
		return GenreMemoir, true
	case "short-stories", "shortstories", "short_stories", "short stories":
		return GenreShortStories, true
	default:
		return 0, false
	}
}

// TaxonomyFlags bit constants (upper 4 bits reserved = 0).
const (
	TaxonomyFlagUnclassifiedOnly uint8 = 0x01
	TaxonomyFlagUnknownTone      uint8 = 0x02
	TaxonomyFlagUnknownGenre     uint8 = 0x04
	TaxonomyFlagUnknownKind      uint8 = 0x08
	TaxonomyFlagsAllMask         uint8 = 0x0f
)

func ValidTaxonomyFlags(flags uint8) bool {
	return flags&^TaxonomyFlagsAllMask == 0
}

// EraPreset defines a canonical publication-year era filter range.
type EraPreset struct {
	Key     string
	Label   string
	MinYear int16
	MaxYear int16
}

// EraPresets is the shared single source of truth for era filter ranges.
var EraPresets = [...]EraPreset{
	{Key: "ancient", Label: "BC–499 AD", MinYear: -32768, MaxYear: 499},
	{Key: "500-1799", Label: "500–1799", MinYear: 500, MaxYear: 1799},
	{Key: "1800-1899", Label: "1800–1899", MinYear: 1800, MaxYear: 1899},
	{Key: "1900-1959", Label: "1900–1959", MinYear: 1900, MaxYear: 1959},
	{Key: "1960-1999", Label: "1960–1999", MinYear: 1960, MaxYear: 1999},
	{Key: "2000-present", Label: "2000–present", MinYear: 2000, MaxYear: 9999},
}

func FindEraPreset(key string) (EraPreset, bool) {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, p := range EraPresets {
		if p.Key == k {
			return p, true
		}
	}
	return EraPreset{}, false
}

// MatchesYearRange reports whether workYear falls within [minYear, maxYear].
// Unknown year (workYear == 0) is excluded whenever either bound is non-zero.
func MatchesYearRange(workYear, minYear, maxYear int16) bool {
	if minYear == 0 && maxYear == 0 {
		return true
	}
	if workYear == 0 {
		return false
	}
	if minYear != 0 && workYear < minYear {
		return false
	}
	if maxYear != 0 && workYear > maxYear {
		return false
	}
	return true
}

func maskStrings(mask uint64, labels []string) []string {
	var names []string
	for i, name := range labels {
		if mask&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	return names
}

func parseMask(s string, labels []string) (uint64, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	for i, name := range labels {
		if s == name {
			return 1 << i, true
		}
	}
	return 0, false
}

type ClassificationSource uint8

const (
	ClassificationNone ClassificationSource = iota
	ClassificationAIInferred
	ClassificationCommunity
	ClassificationCurated
)

type Date int32

func (d Date) Valid() bool {
	if d == 0 {
		return true
	}
	y, m, day := int(d)/10000, time.Month(d/100%100), int(d%100)
	if y < 1 || y > 9999 || m < 1 || m > 12 || day < 1 || day > 31 {
		return false
	}
	return time.Date(y, m, day, 0, 0, 0, 0, time.UTC).Month() == m
}

func (d Date) String() string {
	if d == 0 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", d/10000, d/100%100, d%100)
}

// TitleAliasKind classifies the provenance of an immutable catalog title alias.
// Zero is invalid; values 1..8 match the Stage 3.5 alias taxonomy.
type TitleAliasKind uint8

const (
	TitleAliasCanonical                  TitleAliasKind = 1
	TitleAliasOLArchiveEdition           TitleAliasKind = 2
	TitleAliasLeadingArticleStripped     TitleAliasKind = 3
	TitleAliasSubtitleStripped           TitleAliasKind = 4
	TitleAliasMerged                     TitleAliasKind = 5
	TitleAliasDArtagnanThreeMusketeers   TitleAliasKind = 6
	TitleAliasDArtagnanTwentyYearsAfter  TitleAliasKind = 7
	TitleAliasDArtagnanVicomteBragelonne TitleAliasKind = 8
)

func (k TitleAliasKind) Valid() bool {
	return k >= TitleAliasCanonical && k <= TitleAliasDArtagnanVicomteBragelonne
}

func (k TitleAliasKind) String() string {
	switch k {
	case TitleAliasCanonical:
		return "canonical"
	case TitleAliasOLArchiveEdition:
		return "ol_archive_edition_title"
	case TitleAliasLeadingArticleStripped:
		return "leading_article_stripped"
	case TitleAliasSubtitleStripped:
		return "subtitle_stripped"
	case TitleAliasMerged:
		return "merged_title_alias"
	case TitleAliasDArtagnanThreeMusketeers:
		return "dartagnan_three_musketeers"
	case TitleAliasDArtagnanTwentyYearsAfter:
		return "dartagnan_twenty_years_after"
	case TitleAliasDArtagnanVicomteBragelonne:
		return "dartagnan_vicomte_bragelonne"
	default:
		return fmt.Sprintf("TitleAliasKind(%d)", k)
	}
}

func ParseTitleAliasKind(s string) (TitleAliasKind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "canonical":
		return TitleAliasCanonical, true
	case "ol_archive_edition_title":
		return TitleAliasOLArchiveEdition, true
	case "leading_article_stripped":
		return TitleAliasLeadingArticleStripped, true
	case "subtitle_stripped":
		return TitleAliasSubtitleStripped, true
	case "merged_title_alias":
		return TitleAliasMerged, true
	case "dartagnan_three_musketeers":
		return TitleAliasDArtagnanThreeMusketeers, true
	case "dartagnan_twenty_years_after":
		return TitleAliasDArtagnanTwentyYearsAfter, true
	case "dartagnan_vicomte_bragelonne":
		return TitleAliasDArtagnanVicomteBragelonne, true
	default:
		return 0, false
	}
}

const (
	MaxKeyOverrideKeyBytes    = 128
	MaxKeyOverrideRuleBytes   = 128
	MaxKeyOverrideAuthorBytes = 256
)

// KeyOverride represents an immutable seed-time work-key redirect rule persisted
// in PZS1 v2 snapshots.
type KeyOverride struct {
	FromKey            string
	ToKey              string
	Rule               string
	RequiresAuthor     string
	ExcludesDerivative bool
}

func (k KeyOverride) Validate() error {
	if len(k.FromKey) == 0 || len(k.FromKey) > MaxKeyOverrideKeyBytes ||
		(!IsValidOLWorkKey(k.FromKey) && !IsValidNonOLWorkKey(k.FromKey)) {
		return errors.New("invalid key override FromKey")
	}
	if len(k.ToKey) == 0 || len(k.ToKey) > MaxKeyOverrideKeyBytes ||
		(!IsValidOLWorkKey(k.ToKey) && !IsValidNonOLWorkKey(k.ToKey)) {
		return errors.New("invalid key override ToKey")
	}
	if k.FromKey == k.ToKey {
		return errors.New("key override FromKey must differ from ToKey")
	}
	if len(k.Rule) > MaxKeyOverrideRuleBytes || !utf8.ValidString(k.Rule) {
		return errors.New("invalid key override Rule")
	}
	if len(k.RequiresAuthor) > MaxKeyOverrideAuthorBytes || !utf8.ValidString(k.RequiresAuthor) {
		return errors.New("invalid key override RequiresAuthor")
	}
	if !utf8.ValidString(k.FromKey) || !utf8.ValidString(k.ToKey) {
		return errors.New("invalid UTF-8 in key override keys")
	}
	return nil
}

const (
	WorkFlagCoverLocked uint8 = 1 << 0
	WorkFlagsAllMask    uint8 = WorkFlagCoverLocked
)

type Work struct {
	ID             uint32
	Key            string
	Title          string
	Authors        []string
	Year           int16
	ReadingProfile ReadingProfile
	ToneMask       ToneMask
	GenreThemes    GenreThemeMask
	MedianPages    uint32
	SeedPopularity uint16 `json:"-"`
	MergedOLKeys   []string
	Flags          uint8
	OwnerUserID    uint32
}

type Classification struct {
	ReadingProfile  ReadingProfile
	ToneMask        ToneMask
	GenreThemes     GenreThemeMask
	Themes          []string
	ContentWarnings []string
	Source          ClassificationSource
	TaxonomyVersion uint16
	Model           string
	PromptVersion   string
	ClassifiedAt    int64
}

type WorkMeta struct {
	WorkID         uint32
	Subtitle       string
	Description    string
	SeriesName     string
	SeriesPosition string
	Subjects       []string
	Classification Classification
}

type Contributor struct {
	Name string
	Role string
}

const (
	EditionFlagReference uint8 = 1 << 0
	EditionFlagDelta     uint8 = 1 << 1
	EditionFlagsAllMask  uint8 = EditionFlagReference | EditionFlagDelta
)

type Edition struct {
	ID                 uint32
	WorkID             uint32
	Title              string
	Format             Format
	Abridged           AbridgedState
	ISBN13             string
	ISBN10             string
	ASIN               string
	OpenLibraryKey     string
	GoodreadsID        string
	PageCount          uint32
	AudioSeconds       uint32
	Publisher          string
	PublishYear        int16
	Language           string
	CoverSHA256        [32]byte
	OpenLibraryCoverID uint32
	Contributors       []Contributor
	Flags              uint8
	OwnerUserID        uint32
}

// SubmissionKind identifies the category of a unified offline catalog review submission.
type SubmissionKind uint8

const (
	SubmissionSuggestUpdate       SubmissionKind = 1
	SubmissionSubmitCover         SubmissionKind = 2
	SubmissionNewWork             SubmissionKind = 3
	SubmissionNewEdition          SubmissionKind = 4
	SubmissionUnverifiedISBNAlias SubmissionKind = 5
)

func (k SubmissionKind) Valid() bool {
	return k >= SubmissionSuggestUpdate && k <= SubmissionUnverifiedISBNAlias
}

func (k SubmissionKind) String() string {
	switch k {
	case SubmissionSuggestUpdate:
		return "suggest_update"
	case SubmissionSubmitCover:
		return "submit_cover"
	case SubmissionNewWork:
		return "new_work"
	case SubmissionNewEdition:
		return "new_edition"
	case SubmissionUnverifiedISBNAlias:
		return "unverified_isbn_alias"
	default:
		return fmt.Sprintf("SubmissionKind(%d)", k)
	}
}

// SubmissionStatus tracks the lifecycle state of a CatalogSubmission.
type SubmissionStatus uint8

const (
	SubmissionOpen      SubmissionStatus = 1
	SubmissionApproved  SubmissionStatus = 2
	SubmissionRejected  SubmissionStatus = 3
	SubmissionWithdrawn SubmissionStatus = 4
)

func (s SubmissionStatus) Valid() bool {
	return s >= SubmissionOpen && s <= SubmissionWithdrawn
}

func (s SubmissionStatus) String() string {
	switch s {
	case SubmissionOpen:
		return "open"
	case SubmissionApproved:
		return "approved"
	case SubmissionRejected:
		return "rejected"
	case SubmissionWithdrawn:
		return "withdrawn"
	default:
		return fmt.Sprintf("SubmissionStatus(%d)", s)
	}
}

// SubmissionCategory classifies metadata update suggestions (optional for non-update kinds).
type SubmissionCategory uint8

const (
	SubmissionCatNone             SubmissionCategory = 0
	SubmissionCatWrongCover       SubmissionCategory = 1
	SubmissionCatWrongISBN        SubmissionCategory = 2
	SubmissionCatWrongTitleAuthor SubmissionCategory = 3
	SubmissionCatDuplicateWork    SubmissionCategory = 4
	SubmissionCatWrongPagesYear   SubmissionCategory = 5
	SubmissionCatWrongTaxonomy    SubmissionCategory = 6
	SubmissionCatMissingSeries    SubmissionCategory = 7
	SubmissionCatOther            SubmissionCategory = 8
)

func (c SubmissionCategory) Valid() bool {
	return c <= SubmissionCatOther
}

func (c SubmissionCategory) String() string {
	switch c {
	case SubmissionCatNone:
		return "none"
	case SubmissionCatWrongCover:
		return "wrong_cover"
	case SubmissionCatWrongISBN:
		return "wrong_isbn"
	case SubmissionCatWrongTitleAuthor:
		return "wrong_title_author"
	case SubmissionCatDuplicateWork:
		return "duplicate_work"
	case SubmissionCatWrongPagesYear:
		return "wrong_pages_year"
	case SubmissionCatWrongTaxonomy:
		return "wrong_taxonomy"
	case SubmissionCatMissingSeries:
		return "missing_series"
	case SubmissionCatOther:
		return "other"
	default:
		return fmt.Sprintf("SubmissionCategory(%d)", c)
	}
}

const MaxSubmissionPayloadBytes = 2048

// CatalogSubmission is a unified offline review queue record for user-submitted
// catalog feedback, cover uploads, new works/editions, and unverified ISBN aliases.
type CatalogSubmission struct {
	ID                 uint32
	UserID             uint32
	Kind               SubmissionKind
	Status             SubmissionStatus
	Category           SubmissionCategory
	WorkID             uint32
	EditionID          uint32
	PayloadJSON        string
	PendingCoverSHA256 [32]byte
	CreatedAt          int64
	UpdatedAt          int64
}

func (s CatalogSubmission) Validate() error {
	if s.UserID == 0 {
		return errors.New("catalog submission requires a user")
	}
	if !s.Kind.Valid() {
		return errors.New("invalid catalog submission kind")
	}
	if !s.Status.Valid() {
		return errors.New("invalid catalog submission status")
	}
	if !s.Category.Valid() {
		return errors.New("invalid catalog submission category")
	}
	if len(s.PayloadJSON) > MaxSubmissionPayloadBytes || !utf8.ValidString(s.PayloadJSON) {
		return errors.New("invalid catalog submission payload")
	}
	if s.CreatedAt < 0 || s.UpdatedAt < 0 {
		return errors.New("invalid catalog submission timestamp")
	}
	if s.Kind == SubmissionSubmitCover && (s.PendingCoverSHA256 == [32]byte{} || s.WorkID == 0) {
		return errors.New("cover submission requires work and pending cover SHA-256")
	}
	if s.PendingCoverSHA256 != [32]byte{} &&
		s.Kind != SubmissionSubmitCover &&
		s.Kind != SubmissionNewWork &&
		s.Kind != SubmissionNewEdition {
		return errors.New("pending cover SHA-256 is only allowed on cover, new-work, and new-edition submissions")
	}
	return nil
}

const MaxPinnedFavorites uint8 = 5
const MaxTranslatorBytes = 256

type UserBook struct {
	ID, UserID, WorkID, EditionID uint32
	Shelves                       uint64
	AddedAt                       int64
	UpdatedAt                     int64
	DeletedAt                     int64
	Status                        Status
	Rating                        Rating
	OwnedFormats                  OwnedFormats
	ProfileOverrideMask           uint8
	ProfileOverride               ReadingProfile
	ToneOverridden                bool
	ToneOverride                  ToneMask
	ReviewHasSpoilers             bool
	Favorite                      bool
	FavoriteRank                  uint8
	FormatOverride                Format
}

var _ [64]byte = [unsafe.Sizeof(UserBook{})]byte{}

type UserBookText struct {
	UserBookID         uint32
	ReviewText         string
	PrivateNotes       string
	ContentWarningNote string
	Translator         string
}

type ReadThrough struct {
	ID, UserBookID, UserID, WorkID, EditionID uint32
	Outcome                                   Outcome
	DNFKind                                   DNFKind
	Rating                                    Rating
	FormatOverride                            Format
	StartedDate                               Date
	EndedDate                                 Date
	DNFPercent                                uint8
	DNFPages                                  uint32
	Reflection                                string
}

var _ [56]byte = [unsafe.Sizeof(ReadThrough{})]byte{}

type ProgressLog struct {
	ID            uint32
	ReadThroughID uint32
	LoggedAt      int64
	Unit          ProgressUnit
	Value         uint32
}

type ProgressNote struct {
	Kind       NoteKind
	AnchorUnit ProgressUnit
	Location   string
	Text       string
}

func EffectiveProfile(workProfile ReadingProfile, ub UserBook) ReadingProfile {
	return workProfile.ApplyOverride(ub.ProfileOverrideMask, ub.ProfileOverride)
}

func EffectiveTone(workTone ToneMask, ub UserBook) ToneMask {
	if ub.ToneOverridden {
		return ub.ToneOverride
	}
	return workTone
}

func NormalizeWhitespace(s string) string { return strings.Join(strings.Fields(s), " ") }

func CleanISBN(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, `="`) && strings.HasSuffix(s, `"`) && len(s) >= 3 {
		s = s[2 : len(s)-1]
	}
	return strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		if r == 'x' {
			return 'X'
		}
		return r
	}, s)
}

func NormalizeOLWorkKey(key string) string    { return normalizeOLKey(key, "/works/", 'W') }
func NormalizeOLEditionKey(key string) string { return normalizeOLKey(key, "/books/", 'M') }
func NormalizeOLAuthorKey(key string) string  { return normalizeOLKey(key, "/authors/", 'A') }

// IsValidOLWorkKey reports whether key is a canonical normalized Open Library
// work key ("/works/OL<digits>W").
func IsValidOLWorkKey(key string) bool {
	return key != "" && NormalizeOLWorkKey(key) == key
}

// CanonicalWorkKey normalizes recognized Open Library work keys (such as bare
// "OL123W" or whitespace-padded "/works/OL123W") to "/works/OL<digits>W" while
// preserving non-OL keys (such as "loc:...", "se:...", or legacy keys) untouched.
func CanonicalWorkKey(key string) string {
	if norm := NormalizeOLWorkKey(key); norm != "" {
		return norm
	}
	return key
}

// IsValidNonOLWorkKey reports whether key is a valid non-Open-Library work key
// with prefix "loc:" or "se:" and a non-empty suffix containing no whitespace
// or control characters.
func IsValidNonOLWorkKey(key string) bool {
	var rest string
	switch {
	case strings.HasPrefix(key, "loc:"):
		rest = key[len("loc:"):]
	case strings.HasPrefix(key, "se:"):
		rest = key[len("se:"):]
	default:
		return false
	}
	if rest == "" {
		return false
	}
	for _, r := range rest {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ValidateWorkKey reports whether key is a canonical Open Library work key
// ("/works/OL<digits>W") or a valid non-OL work key ("loc:..." or "se:...").
func ValidateWorkKey(key string) bool {
	if key == "" {
		return false
	}
	if IsValidNonOLWorkKey(key) {
		return true
	}
	return NormalizeOLWorkKey(key) == key
}

// NormalizeWorkKey canonicalizes Open Library work keys while preserving valid
// "loc:" and "se:" keys untouched (never passing them through NormalizeOLWorkKey).
func NormalizeWorkKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if IsValidNonOLWorkKey(trimmed) {
		return trimmed
	}
	return NormalizeOLWorkKey(trimmed)
}

func normalizeOLKey(key, prefix string, suffix byte) string {
	trimmed := strings.TrimSpace(key)
	hasPrefix := strings.HasPrefix(trimmed, prefix)
	id := trimmed
	if hasPrefix {
		id = trimmed[len(prefix):]
	}
	if len(id) < 4 || !strings.HasPrefix(id, "OL") || id[len(id)-1] != suffix {
		return ""
	}
	for i := 2; i < len(id)-1; i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
	}
	if hasPrefix {
		return trimmed
	}
	return prefix + id
}

func NormalizeISBN10(s string) (string, bool) {
	s = CleanISBN(s)
	if !isbnDigits(s, 10) {
		return "", false
	}
	sum := 0
	for i := range 9 {
		sum += (10 - i) * int(s[i]-'0')
	}
	last := 10
	if s[9] != 'X' {
		last = int(s[9] - '0')
	}
	if (sum+last)%11 != 0 {
		return "", false
	}
	return s, true
}

func NormalizeISBN13(s string) (string, bool) {
	s = CleanISBN(s)
	if !isbnDigits(s, 13) || (!strings.HasPrefix(s, "978") && !strings.HasPrefix(s, "979")) {
		return "", false
	}
	sum := 0
	for i := range 13 {
		sum += int(s[i]-'0') * (1 + 2*(i%2))
	}
	if sum%10 != 0 {
		return "", false
	}
	return s, true
}

func ISBN10To13(isbn10 string) (string, bool) {
	isbn10, ok := NormalizeISBN10(isbn10)
	if !ok {
		return "", false
	}
	check := 38 // ISBN-13 weighted sum of the prefix 978.
	for i := range 9 {
		digit := int(isbn10[i] - '0')
		check += (3 - 2*(i%2)) * digit
	}
	return "978" + isbn10[:9] + string(byte('0'+(10-check%10)%10)), true
}

func ISBN13To10(isbn13 string) (string, bool) {
	isbn13, ok := NormalizeISBN13(isbn13)
	if !ok || !strings.HasPrefix(isbn13, "978") {
		return "", false
	}
	stem := isbn13[3:12]
	sum := 0
	for i := range 9 {
		sum += (10 - i) * int(stem[i]-'0')
	}
	rem := (11 - sum%11) % 11
	check := byte('0' + rem)
	if rem == 10 {
		check = 'X'
	}
	return stem + string(check), true
}

const (
	minISBN13Uint64 uint64 = 9780000000000
	maxISBN13Uint64 uint64 = 9799999999999
)

// ValidISBN13Uint64 reports whether v is a 13-digit 978/979 ISBN-13 with a valid
// mod-10 check digit.
func ValidISBN13Uint64(v uint64) bool {
	if v < minISBN13Uint64 || v > maxISBN13Uint64 {
		return false
	}
	var sum uint64
	weight := uint64(1)
	for x := v; x > 0; x /= 10 {
		sum += (x % 10) * weight
		weight = 4 - weight
	}
	return sum%10 == 0
}

// CanonicalISBN13Uint64 cleans hyphens/spaces (and optional CSV ="..." quoting)
// from raw and converts a valid 13-digit 978/979 ISBN-13 or valid 10-digit ISBN-10
// (with full check-digit validation) into its canonical uint64 ISBN-13 value.
func CanonicalISBN13Uint64(raw string) (uint64, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, `="`) && strings.HasSuffix(s, `"`) && len(s) >= 3 {
		s = s[2 : len(s)-1]
	}
	var buf [13]byte
	n := 0
	for _, r := range s {
		if r == '-' || unicode.IsSpace(r) {
			continue
		}
		if n == len(buf) {
			return 0, false
		}
		switch {
		case r >= '0' && r <= '9':
			buf[n] = byte(r)
		case r == 'x' || r == 'X':
			buf[n] = 'X'
		default:
			return 0, false
		}
		n++
	}
	switch n {
	case 13:
		if buf[0] != '9' || buf[1] != '7' || (buf[2] != '8' && buf[2] != '9') {
			return 0, false
		}
		var v uint64
		sum := 0
		for i := range 13 {
			b := buf[i]
			if b < '0' || b > '9' {
				return 0, false
			}
			d := int(b - '0')
			v = v*10 + uint64(d)
			sum += d * (1 + 2*(i%2))
		}
		if sum%10 != 0 {
			return 0, false
		}
		return v, true
	case 10:
		sum10 := 0
		for i := range 9 {
			b := buf[i]
			if b < '0' || b > '9' {
				return 0, false
			}
			sum10 += (10 - i) * int(b-'0')
		}
		last := 10
		if buf[9] != 'X' {
			if buf[9] < '0' || buf[9] > '9' {
				return 0, false
			}
			last = int(buf[9] - '0')
		}
		if (sum10+last)%11 != 0 {
			return 0, false
		}
		check := 38 // ISBN-13 weighted sum of prefix 978.
		v := uint64(978)
		for i := range 9 {
			d := int(buf[i] - '0')
			check += (3 - 2*(i%2)) * d
			v = v*10 + uint64(d)
		}
		cd := (10 - check%10) % 10
		v = v*10 + uint64(cd)
		return v, true
	default:
		return 0, false
	}
}

func ValidISBN(s string) string {
	if isbn10, ok := NormalizeISBN10(s); ok {
		return isbn10
	}
	if isbn13, ok := NormalizeISBN13(s); ok {
		return isbn13
	}
	return ""
}

func AlternateISBN(isbn string) string {
	switch valid := ValidISBN(isbn); len(valid) {
	case 13:
		alt, _ := ISBN13To10(valid)
		return alt
	case 10:
		alt, _ := ISBN10To13(valid)
		return alt
	default:
		return ""
	}
}

func isbnDigits(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range len(s) {
		digit := s[i] >= '0' && s[i] <= '9'
		checkDigit := n == 10 && i == 9 && s[i] == 'X'
		if !digit && !checkDigit {
			return false
		}
	}
	return true
}

func (w Work) Validate() error {
	if strings.TrimSpace(w.Title) == "" || !w.ToneMask.Valid() || !w.GenreThemes.Valid() {
		return errors.New("invalid work title or taxonomy facets")
	}
	if w.Flags&^WorkFlagsAllMask != 0 {
		return errors.New("invalid work flags")
	}
	if w.OwnerUserID != 0 {
		if len(w.MergedOLKeys) > 0 {
			return errors.New("user-local work cannot have merged work keys")
		}
		if w.Flags&WorkFlagCoverLocked != 0 {
			return errors.New("user-local work cannot be cover-locked")
		}
	}
	if (strings.HasPrefix(w.Key, "loc:") || strings.HasPrefix(w.Key, "se:")) && !IsValidNonOLWorkKey(w.Key) {
		return errors.New("invalid non-OL work key")
	}
	if len(w.MergedOLKeys) > 0 {
		canonKey := CanonicalWorkKey(w.Key)
		var seen map[string]struct{}
		if len(w.MergedOLKeys) > 16 {
			seen = make(map[string]struct{}, len(w.MergedOLKeys))
		}
		for i, alias := range w.MergedOLKeys {
			if !IsValidOLWorkKey(alias) && !IsValidNonOLWorkKey(alias) {
				return errors.New("invalid merged work key")
			}
			if alias == w.Key || alias == canonKey {
				return errors.New("merged work key duplicates canonical key")
			}
			if seen != nil {
				if _, dup := seen[alias]; dup {
					return errors.New("duplicate merged work key")
				}
				seen[alias] = struct{}{}
			} else {
				for j := range i {
					if w.MergedOLKeys[j] == alias {
						return errors.New("duplicate merged work key")
					}
				}
			}
		}
	}
	return nil
}

func (c Classification) Validate() error {
	if !c.ToneMask.Valid() || !c.GenreThemes.Valid() || c.Source > ClassificationCurated {
		return errors.New("invalid classification facets or source")
	}
	return nil
}

func (m WorkMeta) Validate() error {
	if m.WorkID == 0 {
		return errors.New("work metadata requires a work")
	}
	return m.Classification.Validate()
}

func (c Contributor) Validate() error {
	if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Role) == "" {
		return errors.New("contributor name and role are required")
	}
	return nil
}

func (e Edition) Validate() error {
	if e.WorkID == 0 || !e.Format.Valid() || !e.Abridged.Valid() {
		return errors.New("invalid edition work, format, or abridged state")
	}
	if e.Flags&^EditionFlagsAllMask != 0 {
		return errors.New("invalid edition flags")
	}
	if e.Flags&(EditionFlagReference|EditionFlagDelta) == (EditionFlagReference | EditionFlagDelta) {
		return errors.New("edition cannot be both reference and delta")
	}
	if e.ISBN13 != "" && !isbnDigits(e.ISBN13, 13) {
		return errors.New("ISBN13 must contain 13 digits")
	}
	if e.ISBN10 != "" && !isbnDigits(e.ISBN10, 10) {
		return errors.New("invalid ISBN10")
	}
	for _, c := range e.Contributors {
		if err := c.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (b UserBookText) Validate() error {
	if b.UserBookID == 0 {
		return errors.New("book text requires a user book")
	}
	if len(b.Translator) > MaxTranslatorBytes {
		return errors.New("book text translator exceeds max length")
	}
	return nil
}

func (b UserBook) Validate() error {
	if b.UserID == 0 || b.WorkID == 0 || !b.Status.Valid() || !b.Rating.Valid() ||
		!b.OwnedFormats.Valid() || !b.FormatOverride.Valid() ||
		!ValidProfileOverride(b.ProfileOverrideMask, b.ProfileOverride) ||
		!b.ToneOverride.Valid() || (!b.ToneOverridden && b.ToneOverride != 0) ||
		b.DeletedAt < 0 || b.FavoriteRank > MaxPinnedFavorites {
		return errors.New("invalid user book owner, work, status, rating, formats, overrides, deletion timestamp, or favorite rank")
	}
	return nil
}

func (r ReadThrough) Validate() error {
	if r.UserBookID == 0 || r.UserID == 0 || r.WorkID == 0 || !r.Outcome.Valid() || !r.DNFKind.Valid() || !r.Rating.Valid() || !r.FormatOverride.Valid() || r.DNFPercent > 100 ||
		!r.StartedDate.Valid() || !r.EndedDate.Valid() ||
		(r.StartedDate != 0 && r.EndedDate != 0 && r.EndedDate < r.StartedDate) {
		return errors.New("invalid read-through book, owner, work, outcome, DNF kind/percentage, rating, or dates")
	}
	return nil
}

func (p ProgressLog) Validate() error {
	if p.ReadThroughID == 0 || !p.Unit.Valid() || (p.Unit == UnitPercent && p.Value > 100) {
		return errors.New("invalid progress parent, unit, or value")
	}
	return nil
}

func (n ProgressNote) Validate() error {
	if !n.Kind.Valid() || n.AnchorUnit > UnitAudioSeconds {
		return errors.New("invalid progress note kind or anchor unit")
	}
	return nil
}

// ValidBooksSort reports whether s is a supported book listing sort key
// (including "" for the default sort order).
func ValidBooksSort(s string) bool {
	switch s {
	case "", "added_desc", "updated_desc", "finished_desc",
		"rating_desc", "rating_asc",
		"title_asc", "title_desc",
		"author_asc", "author_desc",
		"pages_asc", "pages_desc",
		"pub_year_asc", "pub_year_desc",
		"deleted_desc", "favorite_rank_asc":
		return true
	default:
		return false
	}
}

// ValidSmartShelfSort reports whether s is a supported sort key for a saved
// SmartShelf. Smart shelves operate on live books only, so "deleted_desc" is
// disallowed.
func ValidSmartShelfSort(s string) bool {
	return s != "deleted_desc" && ValidBooksSort(s)
}

const MaxSmartShelves = 32

type SmartShelf struct {
	ID                uint32
	Name              string
	HasStatus         bool
	Status            Status
	ShelfSlot         int8 // -1 = any, 0..63 = manual shelf slot
	Format            Format
	YearFinished      uint16
	MinRating         Rating
	MaxRating         Rating
	OwnedOnly         bool
	MinPages          uint32
	MaxPages          uint32
	MinPubYear        int16
	MaxPubYear        int16
	Author            string
	Series            string
	Query             string
	Sort              string
	FavoriteOnly      bool
	Contributor       string
	DNFKind           DNFKind
	HasNotes          bool
	HasQuote          bool
	GenreThemeInclude uint32
	GenreThemeExclude uint32
	ProfileInclude    uint16
	ProfileExclude    uint16
	ToneInclude       ToneMask
	ToneExclude       ToneMask
	TaxonomyFlags     uint8
	AbridgedFilter    AbridgedFilter
	Language          string
	MinAudioSeconds   uint32
	MaxAudioSeconds   uint32
}

func (s SmartShelf) Validate() error {
	name := NormalizeWhitespace(s.Name)
	if name == "" || len([]rune(name)) > 64 {
		return errors.New("smart shelf name must be 1–64 characters")
	}
	if s.ShelfSlot < -1 || s.ShelfSlot >= 64 {
		return errors.New("invalid smart shelf slot")
	}
	if s.HasStatus && !s.Status.Valid() {
		return errors.New("invalid smart shelf status")
	}
	if !s.Format.Valid() || !s.DNFKind.Valid() || !s.AbridgedFilter.Valid() ||
		!GenreThemeMask(s.GenreThemeInclude).Valid() || !GenreThemeMask(s.GenreThemeExclude).Valid() ||
		!ValidProfileInclude(s.ProfileInclude) || !ValidProfileExclude(s.ProfileExclude) ||
		!s.ToneInclude.ValidFilter() || !s.ToneExclude.ValidFilter() ||
		!ValidTaxonomyFlags(s.TaxonomyFlags) {
		return errors.New("invalid smart shelf facet filter")
	}
	if s.YearFinished > 9999 {
		return errors.New("invalid smart shelf year")
	}
	if !s.MinRating.Valid() || !s.MaxRating.Valid() || (s.MinRating > 0 && s.MaxRating > 0 && s.MinRating > s.MaxRating) {
		return errors.New("invalid smart shelf rating range")
	}
	if s.MinPages > 0 && s.MaxPages > 0 && s.MinPages > s.MaxPages {
		return errors.New("invalid smart shelf page range")
	}
	if s.MinAudioSeconds > 0 && s.MaxAudioSeconds > 0 && s.MinAudioSeconds > s.MaxAudioSeconds {
		return errors.New("invalid smart shelf audio duration range")
	}
	if s.MinPubYear != 0 && s.MaxPubYear != 0 && s.MinPubYear > s.MaxPubYear {
		return errors.New("invalid smart shelf publication year range")
	}
	if len(s.Author) > 128 || len(s.Series) > 128 || len(s.Contributor) > 128 || len(s.Query) > 128 || len(s.Sort) > 32 || len(s.Language) > 32 {
		return errors.New("smart shelf text filter too long")
	}
	// Sort is intentionally only length-checked here so legacy WAL/PZU1 stores
	// with older or custom sort keys still recover; mutation boundaries enforce
	// ValidSmartShelfSort.
	return nil
}
