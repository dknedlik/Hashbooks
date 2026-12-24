// Package model contains PageZero's persisted reading records and value types.
package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type Format uint8

const (
	FormatUnknown Format = iota
	FormatPrint
	FormatEbook
	FormatAudiobook
)

func (v Format) Valid() bool { return v <= FormatAudiobook }

type Status uint8

const (
	StatusTBR Status = iota
	StatusReading
	StatusFinished
	StatusDNF
)

func (v Status) Valid() bool { return v <= StatusDNF }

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
)

func (v ProgressUnit) Valid() bool { return v <= UnitAudioSeconds }

type Pace uint8

const (
	PaceUnknown Pace = iota
	PaceSlow
	PaceMedium
	PaceFast
)

func (v Pace) Valid() bool { return v <= PaceFast }

type Rating uint8

func (v Rating) Valid() bool { return v <= 10 }

func (v Rating) String() string {
	if v == 0 {
		return "unrated"
	}
	return fmt.Sprintf("%d.%d", v/2, (v%2)*5)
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

func (m MoodMask) Strings() []string {
	var names []string
	for i, name := range moods {
		if m.Has(1 << i) {
			names = append(names, name)
		}
	}
	return names
}

func ParseMood(s string) (MoodMask, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	for i, name := range moods {
		if s == name {
			return 1 << i, true
		}
	}
	return 0, false
}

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
	ID      uint32
	Key     string
	Title   string
	Authors []string
	Year    uint16
	Moods   MoodMask
	Pace    Pace
}

type Edition struct {
	ID           uint32
	WorkID       uint32
	Format       Format
	ISBN13       string
	PageCount    uint32
	AudioSeconds uint32
}

type User struct {
	ID     uint32
	Key    string
	Handle string
}

type UserBook struct {
	ID              uint32
	UserID          uint32
	WorkID          uint32
	EditionID       uint32
	Status          Status
	Rating          Rating
	MoodsOverridden bool
	MoodOverrides   MoodMask
	PaceOverridden  bool
	PaceOverride    Pace
	AddedAt         int64
	UpdatedAt       int64
}

type ReadThrough struct {
	ID          uint32
	UserBookID  uint32
	UserID      uint32
	WorkID      uint32
	EditionID   uint32
	Outcome     Outcome
	StartedDate Date
	EndedDate   Date
}

type ProgressLog struct {
	ID            uint32
	ReadThroughID uint32
	LoggedAt      int64
	Unit          ProgressUnit
	Value         uint32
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

func (w Work) Validate() error {
	if strings.TrimSpace(w.Title) == "" || !w.Moods.Valid() || !w.Pace.Valid() {
		return errors.New("invalid work title, moods, or pace")
	}
	return nil
}

func (e Edition) Validate() error {
	if e.WorkID == 0 || !e.Format.Valid() {
		return errors.New("invalid edition work or format")
	}
	if e.ISBN13 != "" {
		if len(e.ISBN13) != 13 || strings.IndexFunc(e.ISBN13, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return errors.New("ISBN13 must contain 13 digits")
		}
	}
	return nil
}

func (u User) Validate() error {
	if strings.TrimSpace(u.Key) == "" || strings.TrimSpace(u.Handle) == "" {
		return errors.New("user key and handle are required")
	}
	return nil
}

func (b UserBook) Validate() error {
	if b.UserID == 0 || b.WorkID == 0 || !b.Status.Valid() || !b.Rating.Valid() ||
		!b.MoodOverrides.Valid() || !b.PaceOverride.Valid() {
		return errors.New("invalid user book owner, work, status, rating, moods, or pace")
	}
	return nil
}

func (r ReadThrough) Validate() error {
	if r.UserBookID == 0 || r.UserID == 0 || r.WorkID == 0 || !r.Outcome.Valid() ||
		!r.StartedDate.Valid() || !r.EndedDate.Valid() ||
		(r.StartedDate != 0 && r.EndedDate != 0 && r.EndedDate < r.StartedDate) {
		return errors.New("invalid read-through book, owner, work, outcome, or dates")
	}
	return nil
}

func (p ProgressLog) Validate() error {
	if p.ReadThroughID == 0 || !p.Unit.Valid() || (p.Unit == UnitPercent && p.Value > 100) {
		return errors.New("invalid progress parent, unit, or value")
	}
	return nil
}
