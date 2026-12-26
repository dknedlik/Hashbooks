// Package model contains HashBooks's persisted reading records and value types.
package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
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

type Pace uint8

const (
	PaceUnknown Pace = iota
	PaceSlow
	PaceMedium
	PaceFast
)

func (v Pace) Valid() bool { return v <= PaceFast }

type Focus uint8

const (
	FocusUnknown Focus = iota
	FocusCharacter
	FocusPlot
	FocusBalanced
)

func (v Focus) Valid() bool { return v <= FocusBalanced }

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

type TriState uint8

const (
	TriUnset TriState = iota
	TriYes
	TriNo
	TriComplicated
)

type CharTraits uint8

const (
	TraitStrongDev uint8 = 2 * iota
	TraitLoveable
	TraitDiverse
	TraitFlawed
)

func (v CharTraits) Get(shift uint8) TriState { return TriState(v >> shift & 3) }
func (v CharTraits) Set(shift uint8, state TriState) CharTraits {
	return v & ^(3<<shift) | (CharTraits(state)&3)<<shift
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

type MoodMask uint64

const (
	MoodAdventurous MoodMask = 1 << iota
	MoodAtmospheric
	MoodChallenging
	MoodDark
	MoodEmotional
	MoodFunny
	MoodHopeful
	MoodInformative
	MoodInspiring
	MoodLighthearted
	MoodMysterious
	MoodReflective
	MoodRelaxing
	MoodSad
	MoodSuspenseful
	MoodTense
)

var moods = [...]string{
	"adventurous", "atmospheric", "challenging", "dark", "emotional", "funny",
	"hopeful", "informative", "inspiring", "lighthearted", "mysterious",
	"reflective", "relaxing", "sad", "suspenseful", "tense",
}

func (m MoodMask) Valid() bool         { return m < 1<<len(moods) }
func (m MoodMask) Has(v MoodMask) bool { return m&v == v }

func (m MoodMask) Strings() []string { return maskStrings(uint64(m), moods[:]) }

func ParseMood(s string) (MoodMask, bool) {
	mask, ok := parseMask(s, moods[:])
	return MoodMask(mask), ok
}

type GenreThemeMask uint64

const (
	GenreFiction GenreThemeMask = 1 << iota
	GenreNonFiction
	GenreClassics
	GenreFantasy
	GenreSciFi
	GenreMystery
	GenreThriller
	GenreHorror
	GenreHistorical
	GenreRomance
	GenreBiography
	GenreHistory
	GenrePhilosophy
	GenreReligion
	GenreScience
	GenrePoetry
	GenreDrama
	GenreEssays
	GenreAdventure
	GenreLiterary
	GenreDystopian
	GenreCrime
	GenreHumor
	GenreWar
)

var genreThemes = [...]string{
	"fiction", "nonfiction", "classics", "fantasy", "sci-fi", "mystery",
	"thriller", "horror", "historical", "romance", "biography", "history",
	"philosophy", "religion", "science", "poetry", "drama", "essays",
	"adventure", "literary", "dystopian", "crime", "humor", "war",
}

func (m GenreThemeMask) Valid() bool               { return m < 1<<len(genreThemes) }
func (m GenreThemeMask) Has(v GenreThemeMask) bool { return m&v == v }
func (m GenreThemeMask) Strings() []string         { return maskStrings(uint64(m), genreThemes[:]) }

func ParseGenreTheme(s string) (GenreThemeMask, bool) {
	mask, ok := parseMask(s, genreThemes[:])
	return GenreThemeMask(mask), ok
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

type Work struct {
	ID             uint32
	Key            string
	Title          string
	Authors        []string
	Year           int16
	Moods          MoodMask
	GenreThemes    GenreThemeMask
	Pace           Pace
	Focus          Focus
	MedianPages    uint32
	SeedPopularity uint16 `json:"-"`
}

type Classification struct {
	Moods           MoodMask
	GenreThemes     GenreThemeMask
	Pace            Pace
	Focus           Focus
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
}

const MaxPinnedFavorites uint8 = 5

type UserBook struct {
	ID, UserID, WorkID, EditionID uint32
	Status                        Status
	Rating                        Rating
	Shelves                       uint64
	OwnedFormats                  OwnedFormats
	MoodsOverridden               bool
	MoodOverrides                 MoodMask
	PaceOverridden                bool
	PaceOverride                  Pace
	FocusOverridden               bool
	FocusOverride                 Focus
	CharTraits                    CharTraits
	ReviewHasSpoilers             bool
	Favorite                      bool
	FavoriteRank                  uint8
	AddedAt                       int64
	UpdatedAt                     int64
	DeletedAt                     int64
}

type UserBookText struct {
	UserBookID         uint32
	ReviewText         string
	PrivateNotes       string
	ContentWarningNote string
}

type ReadThrough struct {
	ID, UserBookID, UserID, WorkID, EditionID uint32
	Outcome                                   Outcome
	DNFKind                                   DNFKind
	Rating                                    Rating
	StartedDate                               Date
	EndedDate                                 Date
	DNFPercent                                uint8
	DNFPages                                  uint32
	Reflection                                string
}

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

func EffectiveMoods(workMoods MoodMask, ub UserBook) MoodMask {
	if ub.MoodsOverridden {
		return ub.MoodOverrides
	}
	return workMoods
}

func EffectivePace(workPace Pace, ub UserBook) Pace {
	if ub.PaceOverridden {
		return ub.PaceOverride
	}
	return workPace
}

func EffectiveFocus(workFocus Focus, ub UserBook) Focus {
	if ub.FocusOverridden {
		return ub.FocusOverride
	}
	return workFocus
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

func NormalizeOLWorkKey(key string) string    { return normalizeOLKey(key, "works", 'W') }
func NormalizeOLEditionKey(key string) string { return normalizeOLKey(key, "books", 'M') }
func NormalizeOLAuthorKey(key string) string  { return normalizeOLKey(key, "authors", 'A') }

func normalizeOLKey(key, kind string, suffix byte) string {
	prefix := "/" + kind + "/"
	id := strings.TrimPrefix(strings.TrimSpace(key), prefix)
	if len(id) < 4 || !strings.HasPrefix(id, "OL") || id[len(id)-1] != suffix {
		return ""
	}
	for i := 2; i < len(id)-1; i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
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
	// Preserve unknown facet bits so older stores can carry future taxonomy values.
	if strings.TrimSpace(w.Title) == "" || !w.Pace.Valid() || !w.Focus.Valid() {
		return errors.New("invalid work title or classification facets")
	}
	return nil
}

func (c Classification) Validate() error {
	if !c.Moods.Valid() || !c.GenreThemes.Valid() || !c.Pace.Valid() ||
		!c.Focus.Valid() || c.Source > ClassificationCurated {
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
	return nil
}

func (b UserBook) Validate() error {
	if b.UserID == 0 || b.WorkID == 0 || !b.Status.Valid() || !b.Rating.Valid() ||
		!b.MoodOverrides.Valid() || !b.PaceOverride.Valid() || !b.FocusOverride.Valid() || !b.OwnedFormats.Valid() ||
		b.DeletedAt < 0 || b.FavoriteRank > MaxPinnedFavorites {
		return errors.New("invalid user book owner, work, status, rating, formats, overrides, deletion timestamp, or favorite rank")
	}
	return nil
}

func (r ReadThrough) Validate() error {
	if r.UserBookID == 0 || r.UserID == 0 || r.WorkID == 0 || !r.Outcome.Valid() || !r.DNFKind.Valid() || !r.Rating.Valid() || r.DNFPercent > 100 ||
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
	ID           uint32
	Name         string
	HasStatus    bool
	Status       Status
	ShelfSlot    int8 // -1 = any, 0..63 = manual shelf slot
	Format       Format
	YearFinished uint16
	Mood         MoodMask
	Pace         Pace
	Focus        Focus
	GenreTheme   GenreThemeMask
	MinRating    Rating
	MaxRating    Rating
	OwnedOnly    bool
	MinPages     uint32
	MaxPages     uint32
	MinPubYear   int16
	MaxPubYear   int16
	Author       string
	Series       string
	Query        string
	Sort         string
	FavoriteOnly bool
	Contributor  string
	DNFKind      DNFKind
	Abridged     AbridgedState
	HasNotes     bool
	HasQuote     bool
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
	if !s.Format.Valid() || !s.Mood.Valid() || !s.Pace.Valid() || !s.Focus.Valid() || !s.GenreTheme.Valid() ||
		!s.DNFKind.Valid() || !s.Abridged.Valid() {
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
	if s.MinPubYear != 0 && s.MaxPubYear != 0 && s.MinPubYear > s.MaxPubYear {
		return errors.New("invalid smart shelf publication year range")
	}
	if len(s.Author) > 128 || len(s.Series) > 128 || len(s.Contributor) > 128 || len(s.Query) > 128 || len(s.Sort) > 32 {
		return errors.New("smart shelf text filter too long")
	}
	// Sort is intentionally only length-checked here so legacy WAL/PZU1 stores
	// with older or custom sort keys still recover; mutation boundaries enforce
	// ValidSmartShelfSort.
	return nil
}
