package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

// Static labels and option lists for templates.
type optionItem struct {
	Value string
	Label string
}

var (
	allKindOptions = []optionItem{
		{"fiction", "Fiction"},
		{"nonfiction", "Nonfiction"},
	}
	allGenreOptions = []optionItem{
		{"fantasy", "Fantasy"},
		{"sci-fi", "Sci-Fi"},
		{"mystery", "Mystery"},
		{"thriller", "Thriller"},
		{"horror", "Horror"},
		{"historical", "Historical"},
		{"romance", "Romance"},
		{"adventure", "Adventure"},
		{"literary", "Literary"},
		{"dystopian", "Dystopian"},
		{"crime", "Crime"},
	}
	allSubjectOptions = []optionItem{
		{"biography", "Biography"},
		{"history", "History"},
		{"philosophy", "Philosophy"},
		{"religion", "Religion"},
		{"science", "Science"},
		{"war", "War"},
		{"nature-travel", "Nature/Travel"},
		{"arts-culture", "Arts/Culture"},
		{"society-politics", "Society/Politics"},
	}
	allFormOptions = []optionItem{
		{"poetry", "Poetry"},
		{"drama", "Drama"},
		{"essays", "Essays"},
		{"memoir", "Memoir"},
		{"short-stories", "Short Stories"},
	}
	allGenreThemeOptions = []optionItem{
		// Kind (0..1)
		{"fiction", "Fiction"},
		{"nonfiction", "Nonfiction"},
		// Genre (2..12)
		{"fantasy", "Fantasy"},
		{"sci-fi", "Sci-Fi"},
		{"mystery", "Mystery"},
		{"thriller", "Thriller"},
		{"horror", "Horror"},
		{"historical", "Historical"},
		{"romance", "Romance"},
		{"adventure", "Adventure"},
		{"literary", "Literary"},
		{"dystopian", "Dystopian"},
		{"crime", "Crime"},
		// Subject (13..21)
		{"biography", "Biography"},
		{"history", "History"},
		{"philosophy", "Philosophy"},
		{"religion", "Religion"},
		{"science", "Science"},
		{"war", "War"},
		{"nature-travel", "Nature/Travel"},
		{"arts-culture", "Arts/Culture"},
		{"society-politics", "Society/Politics"},
		// Form (22..26)
		{"poetry", "Poetry"},
		{"drama", "Drama"},
		{"essays", "Essays"},
		{"memoir", "Memoir"},
		{"short-stories", "Short Stories"},
	}
	allToneOptions = []optionItem{
		{"atmospheric", "Atmospheric"},
		{"hopeful", "Hopeful"},
		{"reflective", "Reflective"},
		{"tense", "Tense"},
		{"witty", "Witty"},
	}
	allFormatOptions = []optionItem{
		{"print", "Print"},
		{"hardcover", "Hardcover"},
		{"paperback", "Paperback"},
		{"ebook", "Ebook"},
		{"audiobook", "Audiobook"},
	}
	allStatusOptions = []optionItem{
		{"tbr", "To Read"},
		{"reading", "Reading"},
		{"finished", "Finished"},
		{"paused", "Paused"},
		{"dnf", "DNF"},
	}
	allSubmissionCategoryOptions = []optionItem{
		{"wrong_cover", "Wrong or missing cover"},
		{"wrong_isbn", "Wrong ISBN"},
		{"wrong_title_author", "Wrong title or author"},
		{"duplicate_work", "Duplicate book"},
		{"wrong_pages_year", "Wrong page count or publication year"},
		{"wrong_taxonomy", "Wrong genre, tone, or reading profile"},
		{"missing_series", "Missing or wrong series"},
		{"other", "Other"},
	}
	allSortOptions = []optionItem{
		{"added_desc", "Recently Added"},
		{"updated_desc", "Recently Updated"},
		{"finished_desc", "Recently Finished"},
		{"rating_desc", "Highest Rated"},
		{"rating_asc", "Lowest Rated"},
		{"title_asc", "Title A–Z"},
		{"title_desc", "Title Z–A"},
		{"author_asc", "Author A–Z"},
		{"author_desc", "Author Z–A"},
		{"pages_asc", "Shortest First"},
		{"pages_desc", "Longest First"},
		{"pub_year_asc", "Oldest First"},
		{"pub_year_desc", "Newest First"},
		{"favorite_rank_asc", "Favorite Rank"},
	}
	trashSortOptions = []optionItem{
		{"deleted_desc", "Recently Deleted"},
		{"added_desc", "Recently Added"},
		{"updated_desc", "Recently Updated"},
		{"finished_desc", "Recently Finished"},
		{"rating_desc", "Highest Rated"},
		{"rating_asc", "Lowest Rated"},
		{"title_asc", "Title A–Z"},
		{"title_desc", "Title Z–A"},
		{"author_asc", "Author A–Z"},
		{"author_desc", "Author Z–A"},
		{"pages_asc", "Shortest First"},
		{"pages_desc", "Longest First"},
		{"pub_year_asc", "Oldest First"},
		{"pub_year_desc", "Newest First"},
		{"favorite_rank_asc", "Favorite Rank"},
	}
)

type ratingStep struct {
	Value    int
	Label    string
	Class    string
	IsWhole  bool
	HalfOnly bool
	Selected bool
}

// precomputedRatingSteps stores the 20 quarter-star rating steps (20 down to 1,
// matching CSS flex-direction: row-reverse for :has() star hover/fill) for each
// possible current rating 0..20 so GET /book/{id} renders with zero allocations
// and zero template printf calls.
var precomputedRatingSteps = func() [21][20]ratingStep {
	var base [20]ratingStep
	for i := range 20 {
		v := 20 - i
		isWhole := v%4 == 0
		halfOnly := v%2 == 0
		cls := "quarter-step"
		if isWhole {
			cls = "whole-star"
		} else if halfOnly {
			cls = ""
		}
		base[i] = ratingStep{
			Value:    v,
			Label:    model.Rating(v).String() + " stars",
			Class:    cls,
			IsWhole:  isWhole,
			HalfOnly: halfOnly,
		}
	}
	var table [21][20]ratingStep
	for r := range 21 {
		table[r] = base
		if r >= 1 && r <= 20 {
			table[r][20-r].Selected = true
		}
	}
	return table
}()

func ratingStepsFor(r model.Rating) []ratingStep {
	if int(r) >= len(precomputedRatingSteps) {
		return precomputedRatingSteps[0][:]
	}
	return precomputedRatingSteps[r][:]
}

func formatLabel(f model.Format) string {
	switch f {
	case model.FormatPrint:
		return "Print"
	case model.FormatEbook:
		return "Ebook"
	case model.FormatAudiobook:
		return "Audiobook"
	case model.FormatHardcover:
		return "Hardcover"
	case model.FormatPaperback:
		return "Paperback"
	default:
		return "Unknown"
	}
}

func formatKey(f model.Format) string {
	return service.FormatKey(f)
}

func statusLabel(s model.Status) string {
	switch s {
	case model.StatusTBR:
		return "To Read"
	case model.StatusReading:
		return "Reading"
	case model.StatusFinished:
		return "Finished"
	case model.StatusDNF:
		return "DNF"
	case model.StatusPaused:
		return "Paused"
	default:
		return ""
	}
}

func statusKey(s model.Status) string {
	switch s {
	case model.StatusTBR:
		return "tbr"
	case model.StatusReading:
		return "reading"
	case model.StatusFinished:
		return "finished"
	case model.StatusDNF:
		return "dnf"
	case model.StatusPaused:
		return "paused"
	default:
		return ""
	}
}

func parseStatus(s string) (model.Status, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "tbr", "to-read", "to_read":
		return model.StatusTBR, true
	case "reading", "currently-reading":
		return model.StatusReading, true
	case "finished", "read":
		return model.StatusFinished, true
	case "dnf", "did-not-finish":
		return model.StatusDNF, true
	case "paused":
		return model.StatusPaused, true
	default:
		return 0, false
	}
}

func parseFormat(s string) (model.Format, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "print":
		return model.FormatPrint, true
	case "ebook":
		return model.FormatEbook, true
	case "audiobook":
		return model.FormatAudiobook, true
	case "hardcover":
		return model.FormatHardcover, true
	case "paperback":
		return model.FormatPaperback, true
	default:
		return model.FormatUnknown, false
	}
}

type profileAxisDef struct {
	Axis        model.ProfileAxis
	Key         string
	Label       string
	ExtAKey     string
	ExtALabel   string
	ExtBKey     string
	ExtBLabel   string
	OverrideBit uint8
}

var allProfileAxes = [4]profileAxisDef{
	{
		Axis:        model.AxisDemand,
		Key:         "demand",
		Label:       "Demand",
		ExtAKey:     "accessible",
		ExtALabel:   "Accessible",
		ExtBKey:     "demanding",
		ExtBLabel:   "Demanding",
		OverrideBit: model.ProfileOverrideDemand,
	},
	{
		Axis:        model.AxisPace,
		Key:         "pace",
		Label:       "Pace",
		ExtAKey:     "unhurried",
		ExtALabel:   "Unhurried",
		ExtBKey:     "propulsive",
		ExtBLabel:   "Propulsive",
		OverrideBit: model.ProfileOverridePace,
	},
	{
		Axis:        model.AxisContinuity,
		Key:         "continuity",
		Label:       "Continuity",
		ExtAKey:     "dip_in",
		ExtALabel:   "Dip-in",
		ExtBKey:     "cumulative",
		ExtBLabel:   "Cumulative",
		OverrideBit: model.ProfileOverrideContinuity,
	},
	{
		Axis:        model.AxisEmotionalWeight,
		Key:         "emotional_weight",
		Label:       "Emotional weight",
		ExtAKey:     "gentle",
		ExtALabel:   "Gentle",
		ExtBKey:     "heavy",
		ExtBLabel:   "Heavy",
		OverrideBit: model.ProfileOverrideEmotionalWeight,
	},
}

func genreDisplayLabel(key string) string {
	for _, opt := range allGenreThemeOptions {
		if opt.Value == key {
			return opt.Label
		}
	}
	return key
}

func toneDisplayLabel(key string) string {
	for _, opt := range allToneOptions {
		if opt.Value == key {
			return opt.Label
		}
	}
	return key
}

type profileBadgeView struct {
	Key    string
	Label  string
	Custom bool
}

// profileBadges returns only extreme (01/10) ReadingProfile badges for display.
// Unknown (00) and internal-only Neither (11) are intentionally omitted.
func profileBadges(eff model.ReadingProfile, overrideMask uint8) []profileBadgeView {
	var out []profileBadgeView
	for _, def := range allProfileAxes {
		v := eff.Axis(def.Axis)
		custom := overrideMask&def.OverrideBit != 0
		switch v {
		case model.AxisExtremeA:
			out = append(out, profileBadgeView{Key: def.ExtAKey, Label: def.ExtALabel, Custom: custom})
		case model.AxisExtremeB:
			out = append(out, profileBadgeView{Key: def.ExtBKey, Label: def.ExtBLabel, Custom: custom})
		}
	}
	return out
}

type profileAxisControl struct {
	Axis      model.ProfileAxis
	Key       string
	Label     string
	ExtAKey   string
	ExtALabel string
	ExtBKey   string
	ExtBLabel string
	Selected  string // "", "keep" (stored internal Neither), ExtAKey, ExtBKey, "unknown"
}

func buildProfileAxisControls(ub model.UserBook) [4]profileAxisControl {
	var out [4]profileAxisControl
	for i, def := range allProfileAxes {
		sel := ""
		if ub.ProfileOverrideMask&def.OverrideBit != 0 {
			switch ub.ProfileOverride.Axis(def.Axis) {
			case model.AxisExtremeA:
				sel = def.ExtAKey
			case model.AxisExtremeB:
				sel = def.ExtBKey
			case model.AxisNeither:
				sel = "keep"
			case model.AxisUnknown:
				sel = "unknown"
			}
		}
		out[i] = profileAxisControl{
			Axis:      def.Axis,
			Key:       def.Key,
			Label:     def.Label,
			ExtAKey:   def.ExtAKey,
			ExtALabel: def.ExtALabel,
			ExtBKey:   def.ExtBKey,
			ExtBLabel: def.ExtBLabel,
			Selected:  sel,
		}
	}
	return out
}

func parseGenreThemeValues(vals []string) (model.GenreThemeMask, error) {
	var mask model.GenreThemeMask
	for _, raw := range vals {
		for part := range strings.SplitSeq(raw, ",") {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			bit, ok := model.ParseGenreTheme(tok)
			if !ok {
				return 0, fmt.Errorf("invalid genre/theme %q", tok)
			}
			mask |= bit
		}
	}
	return mask, nil
}

func parseToneValues(vals []string) (model.ToneMask, error) {
	var mask model.ToneMask
	for _, raw := range vals {
		for part := range strings.SplitSeq(raw, ",") {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			bit, ok := model.ParseTone(tok)
			if !ok {
				return 0, fmt.Errorf("invalid tone %q", tok)
			}
			mask |= bit
		}
	}
	return mask, nil
}

func parseProfileFilterValues(vals []string, allowUnknown bool) (uint16, error) {
	var mask uint16
	for _, raw := range vals {
		for part := range strings.SplitSeq(raw, ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok == "" {
				continue
			}
			if axis, val, ok := model.ParseProfilePole(tok); ok {
				mask |= model.ProfileFilterBit(axis, val)
				continue
			}
			if axisName, isUnk := strings.CutSuffix(tok, ":unknown"); isUnk {
				if axis, ok := model.ParseProfileAxis(axisName); ok {
					if !allowUnknown {
						return 0, fmt.Errorf("unknown cannot be excluded (%q)", tok)
					}
					mask |= model.ProfileFilterBit(axis, model.AxisUnknown)
					continue
				}
			}
			if axisName, isUnk := strings.CutPrefix(tok, "unknown_"); isUnk {
				if axis, ok := model.ParseProfileAxis(axisName); ok {
					if !allowUnknown {
						return 0, fmt.Errorf("unknown cannot be excluded (%q)", tok)
					}
					mask |= model.ProfileFilterBit(axis, model.AxisUnknown)
					continue
				}
			}
			if n, err := strconv.ParseUint(tok, 0, 16); err == nil {
				m := uint16(n)
				if allowUnknown {
					if !model.ValidProfileInclude(m) {
						return 0, fmt.Errorf("invalid profile include mask 0x%x", m)
					}
				} else {
					if !model.ValidProfileExclude(m) {
						return 0, fmt.Errorf("invalid profile exclude mask 0x%x", m)
					}
				}
				mask |= m
				continue
			}
			return 0, fmt.Errorf("invalid profile filter token %q", tok)
		}
	}
	if !allowUnknown && !model.ValidProfileExclude(mask) {
		return 0, errors.New("profile exclude mask cannot contain unknown bits")
	}
	if allowUnknown && !model.ValidProfileInclude(mask) {
		return 0, errors.New("profile include mask out of range")
	}
	return mask, nil
}

func formatProfileFilterParam(mask uint16) string {
	if mask == 0 {
		return ""
	}
	var parts []string
	for _, def := range allProfileAxes {
		if mask&model.ProfileFilterBit(def.Axis, model.AxisUnknown) != 0 {
			parts = append(parts, def.Key+":unknown")
		}
		if mask&model.ProfileFilterBit(def.Axis, model.AxisExtremeA) != 0 {
			parts = append(parts, def.ExtAKey)
		}
		if mask&model.ProfileFilterBit(def.Axis, model.AxisExtremeB) != 0 {
			parts = append(parts, def.ExtBKey)
		}
	}
	return strings.Join(parts, ",")
}

func profileFilterLabels(mask uint16) []string {
	var parts []string
	for _, def := range allProfileAxes {
		if mask&model.ProfileFilterBit(def.Axis, model.AxisUnknown) != 0 {
			parts = append(parts, def.Label+": Unknown")
		}
		if mask&model.ProfileFilterBit(def.Axis, model.AxisExtremeA) != 0 {
			parts = append(parts, def.ExtALabel)
		}
		if mask&model.ProfileFilterBit(def.Axis, model.AxisExtremeB) != 0 {
			parts = append(parts, def.ExtBLabel)
		}
	}
	return parts
}

const maxAudioHoursParamLen = 16

func parseAudioHoursParam(raw string) (uint32, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxAudioHoursParamLen {
		return 0, false
	}
	h, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(h) || math.IsInf(h, 0) || h <= 0 {
		return 0, false
	}
	secs := math.Round(h * 3600)
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 || secs > math.MaxUint32 {
		return 0, false
	}
	return uint32(secs), true
}

func formatAudioHoursParam(secs uint32) string {
	if secs == 0 {
		return ""
	}
	if secs%3600 == 0 {
		return strconv.FormatUint(uint64(secs/3600), 10)
	}
	s := strconv.FormatFloat(float64(secs)/3600.0, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

func findMatchingEraPreset(minY, maxY int16) (model.EraPreset, bool) {
	for _, ep := range model.EraPresets {
		if ep.MinYear == minY && ep.MaxYear == maxY {
			return ep, true
		}
	}
	return model.EraPreset{}, false
}

func skippedLegacyColNames(mask uint8) []string {
	if mask == 0 {
		return nil
	}
	var out []string
	if mask&model.SkipColMoods != 0 {
		out = append(out, "moods")
	}
	if mask&model.SkipColPace != 0 {
		out = append(out, "pace")
	}
	if mask&model.SkipColFocus != 0 {
		out = append(out, "character- or plot-driven?")
	}
	if mask&model.SkipColStrongDev != 0 {
		out = append(out, "strong character development?")
	}
	if mask&model.SkipColLoveable != 0 {
		out = append(out, "loveable characters?")
	}
	if mask&model.SkipColDiverse != 0 {
		out = append(out, "diverse characters?")
	}
	if mask&model.SkipColFlawed != 0 {
		out = append(out, "flaws of characters a main focus?")
	}
	return out
}

func outcomeLabel(o model.Outcome) string {
	switch o {
	case model.OutcomeInProgress:
		return "Reading"
	case model.OutcomeFinished:
		return "Finished"
	case model.OutcomeDNF:
		return "DNF"
	default:
		return ""
	}
}

func ratingLabel(r model.Rating) string {
	if r == 0 {
		return ""
	}
	return r.String()
}

func scopeLabel(sc model.TokenScope) string {
	var parts []string
	if sc&model.ScopeRead != 0 {
		parts = append(parts, "read")
	}
	if sc&model.ScopeWrite != 0 {
		parts = append(parts, "write")
	}
	if sc&model.ScopeShare != 0 {
		parts = append(parts, "share")
	}
	return strings.Join(parts, ", ")
}

func classificationSourceLabel(src model.ClassificationSource) string {
	switch src {
	case model.ClassificationAIInferred:
		return "AI-inferred"
	case model.ClassificationCommunity:
		return "Community"
	case model.ClassificationCurated:
		return "Curated"
	default:
		return ""
	}
}

func abridgedLabel(a model.AbridgedState) string {
	switch a {
	case model.AbridgedUnabridged:
		return "Unabridged"
	case model.AbridgedYes:
		return "Abridged"
	default:
		return ""
	}
}

func abridgedFilterKey(f model.AbridgedFilter) string {
	switch f {
	case model.AbridgedFilterUnabridged:
		return "unabridged"
	case model.AbridgedFilterAbridged:
		return "abridged"
	case model.AbridgedFilterUnknown:
		return "unknown"
	default:
		return ""
	}
}

func dnfKindLabel(k model.DNFKind) string {
	switch k {
	case model.DNFHard:
		return "Hard DNF"
	case model.DNFSoft:
		return "Soft DNF"
	default:
		return ""
	}
}

func dnfKindKey(k model.DNFKind) string {
	switch k {
	case model.DNFHard:
		return "hard"
	case model.DNFSoft:
		return "soft"
	default:
		return ""
	}
}

func parseOwnedFormatName(s string) (model.OwnedFormats, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "print":
		return model.OwnPrint, true
	case "hardcover":
		return model.OwnHardcover, true
	case "paperback":
		return model.OwnPaperback, true
	case "ebook":
		return model.OwnEbook, true
	case "audiobook":
		return model.OwnAudiobook, true
	default:
		return 0, false
	}
}

func parseStrictBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		return false, false
	}
}

func parseDNFKind(s string) (model.DNFKind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "unspecified":
		return model.DNFUnspecified, true
	case "hard":
		return model.DNFHard, true
	case "soft":
		return model.DNFSoft, true
	default:
		return model.DNFUnspecified, false
	}
}

func noteKindLabel(k model.NoteKind) string {
	switch k {
	case model.NoteQuote:
		return "Quote"
	default:
		return "Thought"
	}
}

func anchorLabel(u model.ProgressUnit, v uint32) string {
	if v == 0 {
		return ""
	}
	switch u {
	case model.UnitPages:
		return fmt.Sprintf("p. %d", v)
	case model.UnitPercent:
		return fmt.Sprintf("%d%%", v)
	case model.UnitAudioSeconds:
		return fmt.Sprintf("%ds", v)
	default:
		return ""
	}
}

func parseNoteKind(s string) (model.NoteKind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "thought":
		return model.NoteThought, true
	case "quote":
		return model.NoteQuote, true
	default:
		return model.NoteThought, false
	}
}

// formatYear formats a signed int16 publication year safely for all values
// including -32768 (widens to int before negation). Zero returns "".
func formatYear(y int16) string {
	if y == 0 {
		return ""
	}
	n := int(y)
	if n < 0 {
		return strconv.Itoa(-n) + " BC"
	}
	return strconv.Itoa(n)
}

func formatYearParam(raw string) string {
	if v, err := strconv.Atoi(raw); err == nil && v >= -32768 && v <= 32767 && v != 0 {
		return formatYear(int16(v))
	}
	return raw
}

func formatAudioDuration(seconds uint32) string {
	if seconds == 0 {
		return ""
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

func parseDateInput(s string) (model.Date, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0, err
	}
	y, m, d := t.Date()
	date := model.Date(y*10000 + int(m)*100 + d)
	if !date.Valid() {
		return 0, errors.New("invalid date")
	}
	return date, nil
}

func parseUint32Path(r *http.Request, name string) (uint32, bool) {
	raw := r.PathValue(name)
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint32(v), true
}

func parseRatingInput(s string) (model.Rating, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" || strings.EqualFold(s, "unrated") {
		return 0, nil
	}
	if v, err := strconv.Atoi(s); err == nil && !strings.Contains(s, ".") && v >= 0 && v <= 20 {
		return model.Rating(v), nil
	}
	return model.ParseRating(s)
}

func parseStarRatingInput(s string) (model.Rating, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" || strings.EqualFold(s, "unrated") {
		return 0, nil
	}
	return model.ParseRating(s)
}

// ---------- Static & Covers ----------

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" {
			return true
		}
		cand = strings.TrimPrefix(cand, "W/")
		if cand == etag {
			return true
		}
	}
	return false
}

func (s *Server) serveStaticAsset(w http.ResponseWriter, r *http.Request, asset *staticAsset) {
	useGzip := len(asset.gzipped) > 0 && acceptsGzip(r)
	etag := asset.rawETag
	body := asset.raw
	if useGzip {
		etag = asset.gzETag
		body = asset.gzipped
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", etag)
	if len(asset.gzipped) > 0 {
		addVaryAcceptEncoding(w.Header())
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	clean := path.Clean("/" + name)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || strings.Contains(clean, "..") {
		s.renderError(w, r, http.StatusNotFound, "Asset not found.")
		return
	}
	asset, ok := s.staticAssets[clean]
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Asset not found.")
		return
	}
	s.serveStaticAsset(w, r, asset)
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	asset, ok := s.staticAssets["manifest.webmanifest"]
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Manifest not found.")
		return
	}
	s.serveStaticAsset(w, r, asset)
}

func (s *Server) handleCoverFile(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	digest, ok := strings.CutSuffix(file, ".jpg")
	if !ok || len(digest) != 64 {
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	f, fi, found := s.cat.OpenCoverFile(digest)
	if !found {
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, file, fi.ModTime(), f)
}

func (s *Server) handlePendingCover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, user, ok := s.currentSession(r)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	sha := r.PathValue("sha")
	f, fi, found := s.svc.OpenPendingCoverFile(user.ID, sha)
	if !found {
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

func (s *Server) serveCoverJPEGNoCache(w http.ResponseWriter, r *http.Request, digest string) bool {
	f, _, found := s.cat.OpenCoverFile(digest)
	if !found {
		return false
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+digest+`"`)
	http.ServeContent(w, r, digest+".jpg", time.Time{}, f)
	return true
}

func (s *Server) serveCoverJPEGNoStore(w http.ResponseWriter, r *http.Request, digest string) bool {
	f, _, found := s.cat.OpenCoverFile(digest)
	if !found {
		return false
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, digest+".jpg", time.Time{}, f)
	return true
}

func (s *Server) serveCoverJPEGPrivateNoStore(w http.ResponseWriter, r *http.Request, digest string) bool {
	f, _, found := s.cat.OpenCoverFile(digest)
	if !found {
		return false
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, digest+".jpg", time.Time{}, f)
	return true
}

func (s *Server) handleEditionCover(w http.ResponseWriter, r *http.Request) {
	editionID, ok := parseUint32Path(r, "id")
	if !ok {
		w.Header().Set("Cache-Control", "private, no-store")
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	var viewerID uint32
	if _, u, authed := s.currentSession(r); authed {
		viewerID = u.ID
	}
	s.serveEditionCoverForUser(w, r, editionID, viewerID, r.URL.Query().Get("local") == "1")
}

func (s *Server) handleWorkCover(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.currentSession(r)
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		w.Header().Set("Cache-Control", "private, no-store")
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	work, workOK := s.st.GetWorkForUser(workID, user.ID)
	if !workOK {
		w.Header().Set("Cache-Control", "private, no-store")
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	if ed, hasEd := s.bestWorkCoverEditionForUser(workID, user.ID); hasEd {
		s.serveEditionCoverForUser(w, r, ed.ID, user.ID, r.URL.Query().Get("local") == "1")
		return
	}
	svg := catalog.RenderFallbackSVG(work.Title, work.Authors, work.ID, model.FormatUnknown)
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	if work.OwnerUserID != 0 {
		w.Header().Set("Cache-Control", "private, no-store")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(svg)
}

func (s *Server) fallbackCoverTitleForUser(work model.Work, ed model.Edition, viewerID uint32) string {
	title := service.DisplayTitle(work.Title, ed)
	if title == work.Title || title == service.StripEditionNoise(work.Title) {
		return service.DisplayTitleForWork(work.Title, ed, s.st.ListEditionsForUser(work.ID, viewerID))
	}
	return title
}

func (s *Server) fallbackCoverTitle(work model.Work, ed model.Edition) string {
	return s.fallbackCoverTitleForUser(work, ed, 0)
}

func (s *Server) servePrivateEditionCover(w http.ResponseWriter, r *http.Request, ed model.Edition, viewerID uint32) {
	if ed.CoverSHA256 != [32]byte{} && s.cat.HasCover(ed.CoverSHA256) {
		if s.serveCoverJPEGPrivateNoStore(w, r, hex.EncodeToString(ed.CoverSHA256[:])) {
			return
		}
	}
	if ed.Flags&model.EditionFlagReference == 0 && ed.WorkID != 0 {
		if refEd, hasRef := s.referenceEditionForUser(ed.WorkID, viewerID); hasRef && refEd.ID != ed.ID {
			if refEd.CoverSHA256 != [32]byte{} && s.cat.HasCover(refEd.CoverSHA256) {
				if s.serveCoverJPEGPrivateNoStore(w, r, hex.EncodeToString(refEd.CoverSHA256[:])) {
					return
				}
			}
		}
	}
	work, _ := s.st.GetWorkForUser(ed.WorkID, viewerID)
	svg := catalog.RenderFallbackSVG(s.fallbackCoverTitleForUser(work, ed, viewerID), work.Authors, work.ID, ed.Format)
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(svg)
}

func (s *Server) serveEditionCoverForUser(w http.ResponseWriter, r *http.Request, editionID, viewerID uint32, localOnly bool) {
	ed, edOK := s.st.GetEditionForUser(editionID, viewerID)
	if !edOK {
		w.Header().Set("Cache-Control", "private, no-store")
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	if ed.OwnerUserID != 0 {
		s.servePrivateEditionCover(w, r, ed, viewerID)
		return
	}
	s.serveEditionCover(w, r, editionID, localOnly)
}

func (s *Server) serveEditionCover(w http.ResponseWriter, r *http.Request, editionID uint32, localOnly bool) {
	if localOnly {
		local, err := s.cat.ResolveLocalCover(editionID)
		if err != nil {
			s.renderError(w, r, http.StatusNotFound, "Cover not found.")
			return
		}
		if local.SHA256Hex != "" {
			if local.Inherited {
				if s.serveCoverJPEGNoStore(w, r, local.SHA256Hex) {
					return
				}
			} else if s.serveCoverJPEGNoCache(w, r, local.SHA256Hex) {
				return
			}
		}
		ed, edOK := s.st.GetEdition(editionID)
		if !edOK {
			s.renderError(w, r, http.StatusNotFound, "Cover not found.")
			return
		}
		work, _ := s.st.GetWork(ed.WorkID)
		svg := catalog.RenderFallbackSVG(s.fallbackCoverTitle(work, ed), work.Authors, work.ID, ed.Format)
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(svg)
		return
	}
	res, err := s.cat.ResolveCover(r.Context(), editionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Cover not found.")
			return
		}
		ed, edOK := s.st.GetEdition(editionID)
		if !edOK {
			s.renderError(w, r, http.StatusNotFound, "Cover not found.")
			return
		}
		work, _ := s.st.GetWork(ed.WorkID)
		svg := catalog.RenderFallbackSVG(s.fallbackCoverTitle(work, ed), work.Authors, work.ID, ed.Format)
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(svg)
		return
	}
	if res.FilePath != "" {
		base := path.Base(res.FilePath)
		if digest, ok := strings.CutSuffix(base, ".jpg"); ok {
			if s.serveCoverJPEGNoCache(w, r, digest) {
				return
			}
		}
	}
	svg := res.SVGFallback
	if ed, edOK := s.st.GetEdition(editionID); edOK {
		work, _ := s.st.GetWork(ed.WorkID)
		dispTitle := s.fallbackCoverTitle(work, ed)
		catTitle := ed.Title
		if catTitle == "" {
			catTitle = work.Title
		}
		if len(svg) == 0 || dispTitle != catTitle {
			svg = catalog.RenderFallbackSVG(dispTitle, work.Authors, work.ID, ed.Format)
		}
	} else if len(svg) == 0 {
		s.renderError(w, r, http.StatusNotFound, "Cover not found.")
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(svg)
}

func (s *Server) handleCoverPreview(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireSession(w, r); !ok {
		return
	}
	coverID, ok := parseUint32Path(r, "id")
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := s.cat.PreviewCoverByID(r.Context(), coverID)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ---------- Landing & Auth ----------

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		if !s.hasSessionCookie(r) && !s.hasFlashCookie(r) {
			s.serveStatic404(w, r)
			return
		}
		s.renderError(w, r, http.StatusNotFound, "We could not find that page.")
		return
	}
	if s.hasSessionCookie(r) {
		if _, _, ok := s.currentSession(r); ok {
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
	}
	if s.hasFlashCookie(r) {
		withGzip(w, r, func(w http.ResponseWriter, r *http.Request) {
			data := struct {
				pageBase
			}{
				pageBase: s.baseData(w, r, "HashBooks — Quiet Reading Tracker", "", nil, nil),
			}
			s.render(w, "landing.html", http.StatusOK, data)
		})
		return
	}
	s.serveStaticLanding(w, r)
}

type authViewData struct {
	pageBase
	Mode          string // "login" or "register"
	NeedTOTP      bool
	TOTPChallenge string
	AnonCSRF      string
	Identifier    string
	Handle        string
	Name          string
	Email         string
	FormError     string
	Providers     []oauthProviderButton
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	view := authViewData{
		pageBase:  s.baseData(w, r, "Sign in — HashBooks", "login", nil, nil),
		Mode:      "login",
		AnonCSRF:  s.ensureAnonCSRF(w, r),
		Providers: s.enabledProviders(),
	}
	if nonce := strings.TrimSpace(r.URL.Query().Get("totp_challenge")); nonce != "" {
		now := s.now()
		s.oauth2FAMu.Lock()
		pending, exists := s.oauth2FAPending[nonce]
		if exists {
			u, ok := s.st.GetUser(pending.userID)
			if now.After(pending.expires) || !ok || u.Erased {
				delete(s.oauth2FAPending, nonce)
				exists = false
			}
		}
		s.oauth2FAMu.Unlock()
		if !exists {
			view.FormError = "Two-factor verification expired. Please sign in again."
		} else {
			view.NeedTOTP = true
			view.TOTPChallenge = nonce
		}
	}
	s.render(w, "auth.html", http.StatusOK, view)
}

func (s *Server) handleAuthTOTPPost(w http.ResponseWriter, r *http.Request) {
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many verification attempts. Please wait a minute and try again.")
		return
	}
	if !s.requireAnonCSRF(w, r) {
		return
	}
	nonce := strings.TrimSpace(r.FormValue("totp_challenge"))
	code := strings.TrimSpace(r.FormValue("totp"))
	now := s.now()
	s.oauth2FAMu.Lock()
	pending, exists := s.oauth2FAPending[nonce]
	if exists {
		u, ok := s.st.GetUser(pending.userID)
		if now.After(pending.expires) || !ok || u.Erased {
			delete(s.oauth2FAPending, nonce)
			exists = false
		}
	}
	s.oauth2FAMu.Unlock()
	if !exists {
		s.render(w, "auth.html", http.StatusUnauthorized, authViewData{
			pageBase:  s.baseData(w, r, "Sign in — HashBooks", "login", nil, nil),
			Mode:      "login",
			AnonCSRF:  s.ensureAnonCSRF(w, r),
			FormError: "Two-factor verification expired. Please sign in again.",
			Providers: s.enabledProviders(),
		})
		return
	}
	if err := s.svc.VerifyUserTOTP(pending.userID, code); err != nil {
		s.render(w, "auth.html", http.StatusUnauthorized, authViewData{
			pageBase:      s.baseData(w, r, "Two-Factor Verification — HashBooks", "login", nil, nil),
			Mode:          "login",
			NeedTOTP:      true,
			TOTPChallenge: nonce,
			AnonCSRF:      s.ensureAnonCSRF(w, r),
			FormError:     "Invalid 6-digit authenticator code.",
			Providers:     s.enabledProviders(),
		})
		return
	}
	s.oauth2FAMu.Lock()
	delete(s.oauth2FAPending, nonce)
	s.oauth2FAMu.Unlock()
	tok, _, err := s.svc.CreateSession(pending.userID)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			s.render(w, "auth.html", http.StatusUnauthorized, authViewData{
				pageBase:  s.baseData(w, r, "Sign in — HashBooks", "login", nil, nil),
				Mode:      "login",
				AnonCSRF:  s.ensureAnonCSRF(w, r),
				FormError: "Two-factor verification expired. Please sign in again.",
				Providers: s.enabledProviders(),
			})
			return
		}
		s.renderError(w, r, http.StatusInternalServerError, "Could not create session.")
		return
	}
	s.setSessionCookie(w, tok)
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.DisableLocalAuth {
		s.renderError(w, r, http.StatusForbidden, "Local password sign-in is disabled. Use an external provider.")
		return
	}
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many sign-in attempts. Please wait a minute and try again.")
		return
	}
	if !s.requireAnonCSRF(w, r) {
		return
	}
	identifier := strings.TrimSpace(r.FormValue("identifier"))
	password := r.FormValue("password")
	totp := strings.TrimSpace(r.FormValue("totp"))
	res, err := s.svc.LoginLocal(identifier, password, totp)
	if err != nil {
		view := authViewData{
			pageBase:   s.baseData(w, r, "Sign in — HashBooks", "login", nil, nil),
			Mode:       "login",
			AnonCSRF:   s.ensureAnonCSRF(w, r),
			Identifier: identifier,
			Providers:  s.enabledProviders(),
		}
		if errors.Is(err, service.ErrTOTPRequired) {
			view.NeedTOTP = true
			view.FormError = "Enter your password and 6-digit authenticator code to finish signing in."
			s.render(w, "auth.html", http.StatusOK, view)
			return
		}
		view.NeedTOTP = totp != ""
		view.FormError = "Invalid credentials or authenticator code."
		s.render(w, "auth.html", http.StatusUnauthorized, view)
		return
	}
	s.setSessionCookie(w, res.SessionToken)
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func (s *Server) handleRegisterGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.DisableLocalAuth {
		s.renderError(w, r, http.StatusForbidden, "Local account registration is disabled.")
		return
	}
	if _, _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	s.render(w, "auth.html", http.StatusOK, authViewData{
		pageBase:  s.baseData(w, r, "Create account — HashBooks", "register", nil, nil),
		Mode:      "register",
		AnonCSRF:  s.ensureAnonCSRF(w, r),
		Providers: s.enabledProviders(),
	})
}

func (s *Server) handleRegisterPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.DisableLocalAuth {
		s.renderError(w, r, http.StatusForbidden, "Local account registration is disabled.")
		return
	}
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many registration attempts. Please wait a minute and try again.")
		return
	}
	if !s.requireAnonCSRF(w, r) {
		return
	}
	handle := strings.TrimSpace(r.FormValue("handle"))
	name := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")

	_, err := s.svc.RegisterLocal(service.RegisterInput{
		Handle:      handle,
		DisplayName: name,
		Email:       email,
		Password:    password,
	})
	if err != nil {
		msg := "Could not create account. Use a lowercase handle (a-z, 0-9, -, _), valid email, and password of at least 8 characters."
		status := http.StatusBadRequest
		if errors.Is(err, service.ErrConflict) {
			msg = "That handle or email address is already registered."
			status = http.StatusConflict
		}
		s.render(w, "auth.html", status, authViewData{
			pageBase:  s.baseData(w, r, "Create account — HashBooks", "register", nil, nil),
			Mode:      "register",
			AnonCSRF:  s.ensureAnonCSRF(w, r),
			Handle:    handle,
			Name:      name,
			Email:     email,
			FormError: msg,
			Providers: s.enabledProviders(),
		})
		return
	}
	res, err := s.svc.LoginLocal(handle, password, "")
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.setSessionCookie(w, res.SessionToken)
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.currentSession(r)
	if !ok {
		s.clearSessionCookie(w)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.requireCSRF(w, r, sess, "logout") {
		return
	}
	if c, err := r.Cookie(s.sessionCookieName()); err == nil && c.Value != "" {
		_ = s.svc.Logout(c.Value)
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- Shelf ----------

type shelfCard struct {
	service.BookSummary
	ProgressPct  int
	HasProgress  bool
	ProgressText string
	CoverURL     string
	StatusKey    string
	RestoreCSRF  string
}

type statusTab struct {
	Key    string
	Label  string
	Count  int
	Active bool
}

func (s *Server) handleShelf(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	smartShelves, err := s.svc.ListSmartShelves(user.ID)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load smart shelves.")
		return
	}
	var activeSmart model.SmartShelf
	smartParam := strings.TrimSpace(q.Get("smart"))
	if smartParam != "" {
		if smartID, err := strconv.ParseUint(smartParam, 10, 32); err == nil && smartID > 0 {
			for _, sh := range smartShelves {
				if sh.ID == uint32(smartID) {
					activeSmart = sh
					break
				}
			}
		}
		if activeSmart.ID == 0 {
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
	}

	var filter service.BooksFilter
	var activeStatus, shelfParam, formatParam, yearParam string
	var genreParam, genreExcludeParam, profileParam, profileExcludeParam, toneParam, toneExcludeParam string
	var unclassifiedParam, unknownToneParam, unknownGenreParam, unknownKindParam string
	var minRatingParam, maxRatingParam, ownedParam, minPagesParam, maxPagesParam, minPubYearParam, maxPubYearParam string
	var authorParam, seriesParam, languageParam, minAudioHoursParam, maxAudioHoursParam, pickThreeParam string
	var favoriteOnlyParam, contributorParam, dnfKindParam, abridgedParam, hasNotesParam, hasQuoteParam string

	if activeSmart.ID != 0 {
		filter = service.SmartShelfFilter(activeSmart)
		if overrideSort := strings.TrimSpace(q.Get("sort")); overrideSort != "" {
			filter.Sort = overrideSort
		}
		if pt := strings.TrimSpace(q.Get("pick_three")); pt == "1" || strings.EqualFold(pt, "true") {
			filter.PickThree = true
			pickThreeParam = "1"
		}
		if activeSmart.HasStatus {
			activeStatus = statusKey(activeSmart.Status)
		}
		if activeSmart.ShelfSlot >= 0 {
			shelfParam = strconv.Itoa(int(activeSmart.ShelfSlot))
		}
		if activeSmart.Format != 0 {
			formatParam = strings.ToLower(formatLabel(activeSmart.Format))
		}
		if activeSmart.YearFinished > 0 {
			yearParam = strconv.Itoa(int(activeSmart.YearFinished))
		}
		if names := model.GenreThemeMask(activeSmart.GenreThemeInclude).Names(); len(names) > 0 {
			genreParam = strings.Join(names, ",")
		}
		if names := model.GenreThemeMask(activeSmart.GenreThemeExclude).Names(); len(names) > 0 {
			genreExcludeParam = strings.Join(names, ",")
		}
		if activeSmart.ProfileInclude != 0 {
			profileParam = formatProfileFilterParam(activeSmart.ProfileInclude)
		}
		if activeSmart.ProfileExclude != 0 {
			profileExcludeParam = formatProfileFilterParam(activeSmart.ProfileExclude)
		}
		if names := activeSmart.ToneInclude.Names(); len(names) > 0 {
			toneParam = strings.Join(names, ",")
		}
		if names := activeSmart.ToneExclude.Names(); len(names) > 0 {
			toneExcludeParam = strings.Join(names, ",")
		}
		if activeSmart.TaxonomyFlags&model.TaxonomyFlagUnclassifiedOnly != 0 {
			unclassifiedParam = "1"
		}
		if activeSmart.TaxonomyFlags&model.TaxonomyFlagUnknownTone != 0 {
			unknownToneParam = "1"
		}
		if activeSmart.TaxonomyFlags&model.TaxonomyFlagUnknownGenre != 0 {
			unknownGenreParam = "1"
		}
		if activeSmart.TaxonomyFlags&model.TaxonomyFlagUnknownKind != 0 {
			unknownKindParam = "1"
		}
		if activeSmart.MinRating > 0 {
			minRatingParam = strconv.Itoa(int(activeSmart.MinRating))
		}
		if activeSmart.MaxRating > 0 {
			maxRatingParam = strconv.Itoa(int(activeSmart.MaxRating))
		}
		if activeSmart.OwnedOnly {
			ownedParam = "1"
		}
		if activeSmart.FavoriteOnly {
			favoriteOnlyParam = "1"
		}
		if activeSmart.MinPages > 0 {
			minPagesParam = strconv.FormatUint(uint64(activeSmart.MinPages), 10)
		}
		if activeSmart.MaxPages > 0 {
			maxPagesParam = strconv.FormatUint(uint64(activeSmart.MaxPages), 10)
		}
		if activeSmart.MinPubYear != 0 {
			minPubYearParam = strconv.Itoa(int(activeSmart.MinPubYear))
		}
		if activeSmart.MaxPubYear != 0 {
			maxPubYearParam = strconv.Itoa(int(activeSmart.MaxPubYear))
		}
		authorParam = activeSmart.Author
		seriesParam = activeSmart.Series
		contributorParam = activeSmart.Contributor
		languageParam = activeSmart.Language
		if activeSmart.MinAudioSeconds > 0 {
			minAudioHoursParam = formatAudioHoursParam(activeSmart.MinAudioSeconds)
		}
		if activeSmart.MaxAudioSeconds > 0 {
			maxAudioHoursParam = formatAudioHoursParam(activeSmart.MaxAudioSeconds)
		}
		if activeSmart.DNFKind != model.DNFUnspecified {
			dnfKindParam = dnfKindKey(activeSmart.DNFKind)
		}
		if activeSmart.AbridgedFilter != model.AbridgedFilterAny {
			abridgedParam = abridgedFilterKey(activeSmart.AbridgedFilter)
		}
		if activeSmart.HasNotes {
			hasNotesParam = "1"
		}
		if activeSmart.HasQuote {
			hasQuoteParam = "1"
		}
	} else {
		filter = service.BooksFilter{
			ShelfSlot: -1,
			Query:     strings.TrimSpace(q.Get("q")),
			Sort:      strings.TrimSpace(q.Get("sort")),
		}
		activeStatus = strings.ToLower(strings.TrimSpace(q.Get("status")))
		if st, valid := parseStatus(activeStatus); valid {
			filter.Status = &st
		} else {
			activeStatus = ""
		}
		shelfParam = strings.TrimSpace(q.Get("shelf"))
		if shelfParam != "" {
			if slot, err := strconv.Atoi(shelfParam); err == nil && slot >= 0 && slot < 64 {
				filter.ShelfSlot = slot
			} else {
				shelfParam = ""
			}
		}
		formatParam = strings.TrimSpace(q.Get("format"))
		if f, valid := parseFormat(formatParam); valid {
			filter.Format = f
		} else {
			formatParam = ""
		}
		yearParam = strings.TrimSpace(q.Get("year"))
		if y, err := strconv.Atoi(yearParam); err == nil && y > 0 && y <= 9999 {
			filter.YearFinished = y
		} else {
			yearParam = ""
		}
		var genreIncVals []string
		genreIncVals = append(genreIncVals, q["genre"]...)
		genreIncVals = append(genreIncVals, q["genre_include"]...)
		genreIncVals = append(genreIncVals, q["kind"]...)
		genreIncVals = append(genreIncVals, q["subject"]...)
		genreIncVals = append(genreIncVals, q["form"]...)
		if len(genreIncVals) > 0 {
			gInc, gErr := parseGenreThemeValues(genreIncVals)
			if gErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.GenreThemeInclude = gInc
			if names := gInc.Names(); len(names) > 0 {
				genreParam = strings.Join(names, ",")
			}
		}
		if len(q["genre_exclude"]) > 0 {
			gExc, gErr := parseGenreThemeValues(q["genre_exclude"])
			if gErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.GenreThemeExclude = gExc
			if names := gExc.Names(); len(names) > 0 {
				genreExcludeParam = strings.Join(names, ",")
			}
		}
		var profIncVals []string
		profIncVals = append(profIncVals, q["profile"]...)
		profIncVals = append(profIncVals, q["profile_include"]...)
		if len(profIncVals) > 0 {
			pInc, pErr := parseProfileFilterValues(profIncVals, true)
			if pErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.ProfileInclude = pInc
			profileParam = formatProfileFilterParam(pInc)
		}
		if len(q["profile_exclude"]) > 0 {
			pExc, pErr := parseProfileFilterValues(q["profile_exclude"], false)
			if pErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.ProfileExclude = pExc
			profileExcludeParam = formatProfileFilterParam(pExc)
		}
		var toneIncVals []string
		toneIncVals = append(toneIncVals, q["tone"]...)
		toneIncVals = append(toneIncVals, q["tone_include"]...)
		if len(toneIncVals) > 0 {
			tInc, tErr := parseToneValues(toneIncVals)
			if tErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.ToneInclude = tInc
			if names := tInc.Names(); len(names) > 0 {
				toneParam = strings.Join(names, ",")
			}
		}
		if len(q["tone_exclude"]) > 0 {
			tExc, tErr := parseToneValues(q["tone_exclude"])
			if tErr != nil {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.ToneExclude = tExc
			if names := tExc.Names(); len(names) > 0 {
				toneExcludeParam = strings.Join(names, ",")
			}
		}
		if rawFlags := strings.TrimSpace(q.Get("taxonomy_flags")); rawFlags != "" {
			fv, fErr := strconv.ParseUint(rawFlags, 0, 8)
			if fErr != nil || !model.ValidTaxonomyFlags(uint8(fv)) {
				s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
				return
			}
			filter.TaxonomyFlags |= uint8(fv)
		}
		if v := strings.TrimSpace(q.Get("unclassified")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
			filter.TaxonomyFlags |= model.TaxonomyFlagUnclassifiedOnly
		}
		if v := strings.TrimSpace(q.Get("unknown_tone")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
			filter.TaxonomyFlags |= model.TaxonomyFlagUnknownTone
		}
		if v := strings.TrimSpace(q.Get("unknown_genre")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
			filter.TaxonomyFlags |= model.TaxonomyFlagUnknownGenre
		}
		if v := strings.TrimSpace(q.Get("unknown_kind")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
			filter.TaxonomyFlags |= model.TaxonomyFlagUnknownKind
		}
		if filter.TaxonomyFlags&model.TaxonomyFlagUnclassifiedOnly != 0 {
			unclassifiedParam = "1"
		}
		if filter.TaxonomyFlags&model.TaxonomyFlagUnknownTone != 0 {
			unknownToneParam = "1"
		}
		if filter.TaxonomyFlags&model.TaxonomyFlagUnknownGenre != 0 {
			unknownGenreParam = "1"
		}
		if filter.TaxonomyFlags&model.TaxonomyFlagUnknownKind != 0 {
			unknownKindParam = "1"
		}
		minRatingParam = strings.TrimSpace(q.Get("min_rating"))
		if minRatingParam != "" {
			if rVal, err := parseRatingInput(minRatingParam); err == nil {
				filter.MinRating = rVal
			} else {
				minRatingParam = ""
			}
		}
		maxRatingParam = strings.TrimSpace(q.Get("max_rating"))
		if maxRatingParam != "" {
			if rVal, err := parseRatingInput(maxRatingParam); err == nil {
				filter.MaxRating = rVal
			} else {
				maxRatingParam = ""
			}
		}
		if owned := strings.TrimSpace(q.Get("owned")); owned == "1" || strings.EqualFold(owned, "true") {
			filter.OwnedOnly = true
			ownedParam = "1"
		}
		minPagesParam = strings.TrimSpace(q.Get("min_pages"))
		if minPagesParam != "" {
			if v, err := strconv.ParseUint(minPagesParam, 10, 32); err == nil && v > 0 {
				filter.MinPages = uint32(v)
			} else {
				minPagesParam = ""
			}
		}
		maxPagesParam = strings.TrimSpace(q.Get("max_pages"))
		if maxPagesParam != "" {
			if v, err := strconv.ParseUint(maxPagesParam, 10, 32); err == nil && v > 0 {
				filter.MaxPages = uint32(v)
			} else {
				maxPagesParam = ""
			}
		}
		minPubYearParam = strings.TrimSpace(q.Get("min_pub_year"))
		maxPubYearParam = strings.TrimSpace(q.Get("max_pub_year"))
		if minPubYearParam == "" && maxPubYearParam == "" {
			if eraRaw := strings.TrimSpace(q.Get("era")); eraRaw != "" {
				if ep, ok := model.FindEraPreset(eraRaw); ok {
					filter.MinPubYear = ep.MinYear
					filter.MaxPubYear = ep.MaxYear
					minPubYearParam = strconv.Itoa(int(ep.MinYear))
					maxPubYearParam = strconv.Itoa(int(ep.MaxYear))
				}
			}
		} else {
			if minPubYearParam != "" {
				if v, err := strconv.Atoi(minPubYearParam); err == nil && v >= -32768 && v <= 9999 && v != 0 {
					filter.MinPubYear = int16(v)
				} else {
					minPubYearParam = ""
				}
			}
			if maxPubYearParam != "" {
				if v, err := strconv.Atoi(maxPubYearParam); err == nil && v >= -32768 && v <= 9999 && v != 0 {
					filter.MaxPubYear = int16(v)
				} else {
					maxPubYearParam = ""
				}
			}
		}
		authorParam = strings.TrimSpace(q.Get("author"))
		filter.Author = authorParam
		seriesParam = strings.TrimSpace(q.Get("series"))
		filter.Series = seriesParam
		favRaw := strings.TrimSpace(q.Get("favorite_only"))
		if favRaw == "" {
			favRaw = strings.TrimSpace(q.Get("fav"))
		}
		if favRaw == "1" || strings.EqualFold(favRaw, "true") {
			filter.FavoriteOnly = true
			favoriteOnlyParam = "1"
		}
		contributorParam = strings.TrimSpace(q.Get("contributor"))
		filter.Contributor = contributorParam
		languageParam = strings.TrimSpace(q.Get("language"))
		filter.Language = languageParam
		if raw := strings.TrimSpace(q.Get("min_audio_hours")); raw != "" {
			secs, ok := parseAudioHoursParam(raw)
			if !ok {
				s.renderError(w, r, http.StatusBadRequest, "Invalid audio hours filter.")
				return
			}
			filter.MinAudioSeconds = secs
			minAudioHoursParam = formatAudioHoursParam(secs)
		} else if rawSecs := strings.TrimSpace(q.Get("min_audio_seconds")); rawSecs != "" {
			v, err := strconv.ParseUint(rawSecs, 10, 32)
			if err != nil || v == 0 {
				s.renderError(w, r, http.StatusBadRequest, "Invalid audio seconds filter.")
				return
			}
			filter.MinAudioSeconds = uint32(v)
			minAudioHoursParam = formatAudioHoursParam(uint32(v))
		}
		if raw := strings.TrimSpace(q.Get("max_audio_hours")); raw != "" {
			secs, ok := parseAudioHoursParam(raw)
			if !ok {
				s.renderError(w, r, http.StatusBadRequest, "Invalid audio hours filter.")
				return
			}
			filter.MaxAudioSeconds = secs
			maxAudioHoursParam = formatAudioHoursParam(secs)
		} else if rawSecs := strings.TrimSpace(q.Get("max_audio_seconds")); rawSecs != "" {
			v, err := strconv.ParseUint(rawSecs, 10, 32)
			if err != nil || v == 0 {
				s.renderError(w, r, http.StatusBadRequest, "Invalid audio seconds filter.")
				return
			}
			filter.MaxAudioSeconds = uint32(v)
			maxAudioHoursParam = formatAudioHoursParam(uint32(v))
		}
		if dk, valid := parseDNFKind(q.Get("dnf_kind")); valid && dk != model.DNFUnspecified {
			filter.DNFKind = dk
			dnfKindParam = dnfKindKey(dk)
		}
		if rawAb := strings.TrimSpace(q.Get("abridged")); rawAb != "" {
			if af, valid := model.ParseAbridgedFilter(rawAb); valid && af != model.AbridgedFilterAny {
				filter.AbridgedFilter = af
				abridgedParam = abridgedFilterKey(af)
			}
		}
		if hn := strings.TrimSpace(q.Get("has_notes")); hn == "1" || strings.EqualFold(hn, "true") {
			filter.HasNotes = true
			hasNotesParam = "1"
		}
		if hq := strings.TrimSpace(q.Get("has_quote")); hq == "1" || strings.EqualFold(hq, "true") {
			filter.HasQuote = true
			hasQuoteParam = "1"
		}
		if pt := strings.TrimSpace(q.Get("pick_three")); pt == "1" || strings.EqualFold(pt, "true") {
			filter.PickThree = true
			pickThreeParam = "1"
		}
	}

	showParam := strings.ToLower(strings.TrimSpace(q.Get("show")))
	isTrash := showParam == "removed"
	showAll := !isTrash && showParam == "all"
	showAllCapped := false
	pageSize := defaultShelfPageSize
	curPage := 1
	totalPages := 1
	if isTrash {
		showParam = "removed"
		filter.RemovedOnly = true
		if filter.Sort == "" {
			filter.Sort = "deleted_desc"
		}
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			if pv, err := strconv.Atoi(rawPage); err == nil && pv >= 1 {
				curPage = pv
			}
		}
		if curPage > 1 && curPage-1 > math.MaxInt/pageSize {
			filter.Offset = math.MaxInt
		} else {
			filter.Offset = (curPage - 1) * pageSize
		}
		filter.Limit = pageSize
	} else if showAll {
		showParam = "all"
		filter.Limit = maxShelfShowAll
		filter.Offset = 0
	} else {
		showParam = ""
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			if pv, err := strconv.Atoi(rawPage); err == nil && pv >= 1 {
				curPage = pv
			}
		}
		if curPage > 1 && curPage-1 > math.MaxInt/pageSize {
			filter.Offset = math.MaxInt
		} else {
			filter.Offset = (curPage - 1) * pageSize
		}
		filter.Limit = pageSize
	}

	page, err := s.svc.ListBooks(user.ID, filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalid) || errors.Is(err, service.ErrInvalid) {
			s.renderError(w, r, http.StatusBadRequest, "Invalid shelf filter.")
			return
		}
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
		return
	}
	if showAll {
		showAllCapped = page.Total > maxShelfShowAll
	} else {
		totalPages = max(1, (page.Total+pageSize-1)/pageSize)
		for range 2 {
			if curPage <= totalPages || page.Total == 0 {
				break
			}
			curPage = totalPages
			filter.Offset = (curPage - 1) * pageSize
			page, err = s.svc.ListBooks(user.ID, filter)
			if err != nil {
				s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
				return
			}
			totalPages = max(1, (page.Total+pageSize-1)/pageSize)
		}
		curPage = min(curPage, totalPages)
	}
	visibleBooks := page.Books

	shelves, err := s.svc.ListShelves(user.ID)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load shelves.")
		return
	}

	visibleNeedProgress := make(map[uint32]int, len(visibleBooks))
	for i, bs := range visibleBooks {
		if bs.UserBook.Status == model.StatusReading || bs.UserBook.Status == model.StatusPaused || bs.UserBook.Status == model.StatusDNF {
			visibleNeedProgress[bs.Work.ID] = i
		}
	}

	// Gather status counts, available years, and visible progress snapshots in a single read lock.
	// Resolve alternate editions outside ViewLibrary so slot.mu and catalogMu are never nested.
	type progressSnap struct {
		visIdx     int
		workID     uint32
		log        model.ProgressLog
		editionID  uint32
		dnfPercent uint8
	}
	var statusCounts [5]int
	yearsSeen := make(map[int]struct{}, 8)
	var progSnaps []progressSnap
	addYear := func(y int) {
		if y > 0 && y <= 9999 {
			yearsSeen[y] = struct{}{}
		}
	}
	if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
		v.Books(func(b model.UserBook) bool {
			if b.DeletedAt != 0 {
				return true
			}
			if b.Status.Valid() {
				statusCounts[b.Status]++
			}
			visIdx, wantProg := visibleNeedProgress[b.WorkID]
			var latestRead model.ReadThrough
			v.ReadThroughs(b.ID, func(rt model.ReadThrough) bool {
				addYear(int(rt.StartedDate) / 10000)
				addYear(int(rt.EndedDate) / 10000)
				latestRead = rt
				return true
			})
			if wantProg && latestRead.ID != 0 {
				var latestLog model.ProgressLog
				v.ProgressLogs(latestRead.ID, func(pl model.ProgressLog) bool {
					if pl.Unit == model.UnitAnnotation {
						return true
					}
					if pl.LoggedAt >= latestLog.LoggedAt {
						latestLog = pl
					}
					return true
				})
				if latestLog.ID != 0 || latestRead.DNFPercent > 0 {
					progSnaps = append(progSnaps, progressSnap{
						visIdx:     visIdx,
						workID:     b.WorkID,
						log:        latestLog,
						editionID:  latestRead.EditionID,
						dnfPercent: latestRead.DNFPercent,
					})
				}
			}
			return true
		})
		return nil
	}); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
		return
	}

	progressMap := make(map[uint32]struct {
		pct  int
		text string
	}, len(progSnaps))
	for _, snap := range progSnaps {
		if snap.log.ID != 0 {
			vis := &visibleBooks[snap.visIdx]
			edPages := vis.Edition.PageCount
			edAudio := vis.Edition.AudioSeconds
			if snap.editionID != 0 && snap.editionID != vis.UserBook.EditionID {
				edPages, edAudio = 0, 0
				if ed, ok := s.st.GetEditionForUser(snap.editionID, user.ID); ok {
					edPages = ed.PageCount
					edAudio = ed.AudioSeconds
				}
			}
			pages := firstUint32(edPages, vis.Work.MedianPages)
			pct := 0
			text := ""
			switch snap.log.Unit {
			case model.UnitPercent:
				pct = min(100, int(snap.log.Value))
				text = strconv.Itoa(pct) + "%"
			case model.UnitPages:
				if pages > 0 {
					pct = min(100, int(snap.log.Value*100/pages))
					text = "p. " + strconv.FormatUint(uint64(snap.log.Value), 10) + " / " + strconv.FormatUint(uint64(pages), 10) + " (" + strconv.Itoa(pct) + "%)"
				} else {
					text = "p. " + strconv.FormatUint(uint64(snap.log.Value), 10)
				}
			case model.UnitAudioSeconds:
				if edAudio > 0 {
					pct = min(100, int(snap.log.Value*100/edAudio))
					text = formatAudioDuration(snap.log.Value) + " (" + strconv.Itoa(pct) + "%)"
				} else {
					text = formatAudioDuration(snap.log.Value)
				}
			}
			progressMap[snap.workID] = struct {
				pct  int
				text string
			}{pct: pct, text: text}
		} else if snap.dnfPercent > 0 {
			progressMap[snap.workID] = struct {
				pct  int
				text string
			}{pct: int(snap.dnfPercent), text: "Stopped at " + strconv.Itoa(int(snap.dnfPercent)) + "%"}
		}
	}

	years := make([]int, 0, len(yearsSeen))
	for y := range yearsSeen {
		years = append(years, y)
	}
	slices.SortFunc(years, func(a, b int) int { return b - a })

	totalAll := 0
	for _, c := range statusCounts {
		totalAll += c
	}
	tabs := []statusTab{
		{Key: "", Label: "All", Count: totalAll, Active: activeStatus == ""},
		{Key: "reading", Label: "Reading", Count: statusCounts[model.StatusReading], Active: activeStatus == "reading"},
		{Key: "tbr", Label: "To Read", Count: statusCounts[model.StatusTBR], Active: activeStatus == "tbr"},
		{Key: "finished", Label: "Finished", Count: statusCounts[model.StatusFinished], Active: activeStatus == "finished"},
		{Key: "paused", Label: "Paused", Count: statusCounts[model.StatusPaused], Active: activeStatus == "paused"},
		{Key: "dnf", Label: "DNF", Count: statusCounts[model.StatusDNF], Active: activeStatus == "dnf"},
	}

	isLive := r.Header.Get("X-HB-Live") == "1"
	pendingCovers := s.svc.UserPendingCoverMap(user.ID)
	cards := make([]shelfCard, 0, len(visibleBooks))
	for _, bs := range visibleBooks {
		var cover string
		if sha, ok := pendingCovers[bs.Work.ID]; ok {
			cover = "/covers/pending/" + sha
		} else {
			cover = s.coverURLWithWorkFallback(bs.Work.ID, bs.CoverEditionID, bs.CoverSHA256, isLive)
		}
		card := shelfCard{
			BookSummary: bs,
			CoverURL:    cover,
			StatusKey:   statusKey(bs.UserBook.Status),
		}
		if isTrash {
			card.RestoreCSRF = service.SignCSRF(sess.CSRFSecret, fmt.Sprintf("book:%d:restore", bs.Work.ID))
		}
		if !isTrash {
			if p, found := progressMap[bs.Work.ID]; found {
				card.HasProgress = true
				card.ProgressPct = p.pct
				card.ProgressText = p.text
			}
		}
		cards = append(cards, card)
	}

	var msg, errMsg string
	if !isLive {
		msg, errMsg = s.popFlash(w, r)
	}
	hasFilters := filter.Query != "" || filter.ShelfSlot != -1 || filter.Format != 0 || filter.YearFinished != 0 ||
		filter.GenreThemeInclude != 0 || filter.GenreThemeExclude != 0 ||
		filter.ProfileInclude != 0 || filter.ProfileExclude != 0 ||
		filter.ToneInclude != 0 || filter.ToneExclude != 0 || filter.TaxonomyFlags != 0 ||
		filter.MinRating != 0 || filter.MaxRating != 0 || filter.OwnedOnly || filter.FavoriteOnly ||
		filter.MinPages > 0 || filter.MaxPages > 0 || filter.MinPubYear != 0 || filter.MaxPubYear != 0 ||
		filter.Author != "" || filter.Series != "" || filter.Contributor != "" ||
		filter.DNFKind != model.DNFUnspecified || filter.AbridgedFilter != model.AbridgedFilterAny ||
		filter.Language != "" || filter.MinAudioSeconds > 0 || filter.MaxAudioSeconds > 0 ||
		filter.HasNotes || filter.HasQuote || filter.PickThree
	var smartIDStr string
	if activeSmart.ID != 0 {
		smartIDStr = strconv.FormatUint(uint64(activeSmart.ID), 10)
	}
	sortOptions := allSortOptions
	if isTrash {
		sortOptions = trashSortOptions
	}
	data := shelfPageData{
		User:             user,
		LogoutCSRF:       service.SignCSRF(sess.CSRFSecret, "logout"),
		SmartCreateCSRF:  service.SignCSRF(sess.CSRFSecret, "shelf:smart"),
		SmartDeleteCSRF:  service.SignCSRF(sess.CSRFSecret, "shelf:smart:delete"),
		BulkCSRF:         service.SignCSRF(sess.CSRFSecret, "shelf:bulk"),
		FlashMsg:         msg,
		FlashErr:         errMsg,
		Cards:            cards,
		Total:            page.Total,
		ShownCount:       len(cards),
		Page:             curPage,
		TotalPages:       totalPages,
		PageSize:         pageSize,
		ShowAll:          showAll,
		ShowAllCapped:    showAllCapped,
		IsTrash:          isTrash,
		Tabs:             tabs,
		Shelves:          shelves,
		SmartShelves:     smartShelves,
		ActiveSmartID:    activeSmart.ID,
		ActiveSmartName:  activeSmart.Name,
		Years:            years,
		Formats:          allFormatOptions,
		Sorts:            sortOptions,
		GenreIncludeMask: filter.GenreThemeInclude,
		GenreExcludeMask: filter.GenreThemeExclude,
		ProfileInclude:   filter.ProfileInclude,
		ProfileExclude:   filter.ProfileExclude,
		ToneIncludeMask:  filter.ToneInclude,
		ToneExcludeMask:  filter.ToneExclude,
		TaxonomyFlags:    filter.TaxonomyFlags,
		MinPubYear:       filter.MinPubYear,
		MaxPubYear:       filter.MaxPubYear,
		Params: shelfQueryParams{
			Smart:          smartIDStr,
			Q:              filter.Query,
			Status:         activeStatus,
			Shelf:          shelfParam,
			Format:         formatParam,
			Year:           yearParam,
			Genre:          genreParam,
			GenreExclude:   genreExcludeParam,
			Profile:        profileParam,
			ProfileExclude: profileExcludeParam,
			Tone:           toneParam,
			ToneExclude:    toneExcludeParam,
			Unclassified:   unclassifiedParam,
			UnknownTone:    unknownToneParam,
			UnknownGenre:   unknownGenreParam,
			UnknownKind:    unknownKindParam,
			MinRating:      minRatingParam,
			MaxRating:      maxRatingParam,
			Owned:          ownedParam,
			MinPages:       minPagesParam,
			MaxPages:       maxPagesParam,
			MinPubYear:     minPubYearParam,
			MaxPubYear:     maxPubYearParam,
			Author:         authorParam,
			Series:         seriesParam,
			FavoriteOnly:   favoriteOnlyParam,
			Contributor:    contributorParam,
			Language:       languageParam,
			MinAudioHours:  minAudioHoursParam,
			MaxAudioHours:  maxAudioHoursParam,
			DNFKind:        dnfKindParam,
			Abridged:       abridgedParam,
			HasNotes:       hasNotesParam,
			HasQuote:       hasQuoteParam,
			PickThree:      pickThreeParam,
			Sort:           filter.Sort,
			Show:           showParam,
		},
		HasAnyFilters: hasFilters,
		StrictZeroJS:  s.isStrictZeroJS(r),
	}
	if isLive {
		renderShelfLiveFast(w, &data)
		return
	}
	renderShelfFast(w, &data)
}

const maxBulkWorkIDs = 1000

func safeShelfReturnPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !isSafeRelativeURL(raw) {
		return "/shelf"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "/shelf"
	}
	if u.Path != "/shelf" {
		return "/shelf"
	}
	if u.RawQuery == "" {
		return "/shelf"
	}
	return "/shelf?" + u.RawQuery
}

func pluralBooks(n int) string {
	if n == 1 {
		return "book"
	}
	return "books"
}

func (s *Server) handleShelfBulk(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "shelf:bulk") {
		return
	}
	ret := safeShelfReturnPath(r.FormValue("return"))

	rawIDs := r.Form["work_ids"]
	if len(rawIDs) == 0 {
		s.setFlash(w, "err", "Select at least one book.")
		http.Redirect(w, r, ret, http.StatusSeeOther)
		return
	}
	if len(rawIDs) > maxBulkWorkIDs {
		s.setFlash(w, "err", fmt.Sprintf("Select at most %d books at once.", maxBulkWorkIDs))
		http.Redirect(w, r, ret, http.StatusSeeOther)
		return
	}
	workIDs := make([]uint32, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
		if err != nil || id == 0 {
			s.setFlash(w, "err", "Invalid book selection.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		workIDs = append(workIDs, uint32(id))
	}

	action := service.BulkEditAction(strings.TrimSpace(r.FormValue("action")))
	if !action.Valid() {
		s.setFlash(w, "err", "Invalid bulk action.")
		http.Redirect(w, r, ret, http.StatusSeeOther)
		return
	}

	in := service.BulkEditInput{
		WorkIDs:   workIDs,
		Action:    action,
		ShelfSlot: -1,
	}

	switch action {
	case service.BulkActionSetStatus:
		st, valid := parseStatus(r.FormValue("status"))
		if !valid {
			s.setFlash(w, "err", "Select a valid reading status.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		dnfKind, ok := parseDNFKind(r.FormValue("dnf_kind"))
		if !ok || (st != model.StatusDNF && dnfKind != model.DNFUnspecified) {
			s.setFlash(w, "err", "Invalid DNF kind for the selected status.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		in.Status = &st
		in.DNFKind = dnfKind
	case service.BulkActionAddShelf, service.BulkActionRemoveShelf:
		slotStr := strings.TrimSpace(r.FormValue("shelf_slot"))
		slot, err := strconv.Atoi(slotStr)
		if err != nil || slot < 0 || slot >= 64 {
			s.setFlash(w, "err", "Select a valid shelf.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		in.ShelfSlot = slot
	case service.BulkActionSetFavorite:
		fav, valid := parseStrictBool(r.FormValue("favorite"))
		if !valid {
			s.setFlash(w, "err", "Select favorite or not favorite.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		in.Favorite = &fav
	case service.BulkActionAddOwnedFormat, service.BulkActionRemoveOwnedFormat, service.BulkActionSetOwnedFormats:
		var owned model.OwnedFormats
		for _, raw := range r.Form["owned_formats"] {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			bit, valid := parseOwnedFormatName(raw)
			if !valid {
				s.setFlash(w, "err", "Invalid owned format.")
				http.Redirect(w, r, ret, http.StatusSeeOther)
				return
			}
			owned |= bit
		}
		if action != service.BulkActionSetOwnedFormats && owned == 0 {
			s.setFlash(w, "err", "Select at least one owned format.")
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		in.OwnedFormats = &owned
	case service.BulkActionRemoveBook, service.BulkActionRestoreBook:
	}

	res, err := s.svc.BulkEditBooks(user.ID, in)
	if err != nil {
		switch {
		case len(res.CommittedIDs) > 0 || len(res.UnattemptedIDs) > 0:
			s.setFlash(w, "err", fmt.Sprintf("Bulk edit stopped after %d updated (%d skipped, %d not attempted).", len(res.CommittedIDs), len(res.Rejected), len(res.UnattemptedIDs)))
		case errors.Is(err, service.ErrInvalid):
			s.setFlash(w, "err", "Invalid bulk edit request.")
		default:
			s.setFlash(w, "err", "Could not apply bulk edit.")
		}
		http.Redirect(w, r, ret, http.StatusSeeOther)
		return
	}

	if len(res.Rejected) > 0 {
		if len(res.CommittedIDs) == 0 {
			s.setFlash(w, "err", fmt.Sprintf("No books updated (%d skipped).", len(res.Rejected)))
		} else {
			s.setFlash(w, "msg", fmt.Sprintf("Updated %d %s (%d skipped).", len(res.CommittedIDs), pluralBooks(len(res.CommittedIDs)), len(res.Rejected)))
		}
	} else {
		s.setFlash(w, "msg", fmt.Sprintf("Updated %d %s.", len(res.CommittedIDs), pluralBooks(len(res.CommittedIDs))))
	}
	http.Redirect(w, r, ret, http.StatusSeeOther)
}

func (s *Server) handleSmartShelfCreate(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "shelf:smart") {
		return
	}
	sh := model.SmartShelf{
		Name:        strings.TrimSpace(r.FormValue("name")),
		ShelfSlot:   -1,
		Query:       strings.TrimSpace(r.FormValue("q")),
		Author:      strings.TrimSpace(r.FormValue("author")),
		Series:      strings.TrimSpace(r.FormValue("series")),
		Contributor: strings.TrimSpace(r.FormValue("contributor")),
		Language:    strings.TrimSpace(r.FormValue("language")),
		Sort:        strings.TrimSpace(r.FormValue("sort")),
	}
	if !model.ValidSmartShelfSort(sh.Sort) {
		s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	if st, valid := parseStatus(r.FormValue("status")); valid {
		sh.HasStatus = true
		sh.Status = st
	}
	if raw := strings.TrimSpace(r.FormValue("shelf")); raw != "" {
		if slot, err := strconv.Atoi(raw); err == nil && slot >= 0 && slot < 64 {
			sh.ShelfSlot = int8(slot)
		}
	}
	if f, valid := parseFormat(r.FormValue("format")); valid {
		sh.Format = f
	}
	if raw := strings.TrimSpace(r.FormValue("year")); raw != "" {
		if y, err := strconv.Atoi(raw); err == nil && y > 0 && y <= 9999 {
			sh.YearFinished = uint16(y)
		}
	}
	var genreIncVals []string
	genreIncVals = append(genreIncVals, r.Form["genre"]...)
	genreIncVals = append(genreIncVals, r.Form["genre_include"]...)
	genreIncVals = append(genreIncVals, r.Form["kind"]...)
	genreIncVals = append(genreIncVals, r.Form["subject"]...)
	genreIncVals = append(genreIncVals, r.Form["form"]...)
	if len(genreIncVals) > 0 {
		gInc, err := parseGenreThemeValues(genreIncVals)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.GenreThemeInclude = uint32(gInc)
	}
	if len(r.Form["genre_exclude"]) > 0 {
		gExc, err := parseGenreThemeValues(r.Form["genre_exclude"])
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.GenreThemeExclude = uint32(gExc)
	}
	var profIncVals []string
	profIncVals = append(profIncVals, r.Form["profile"]...)
	profIncVals = append(profIncVals, r.Form["profile_include"]...)
	if len(profIncVals) > 0 {
		pInc, err := parseProfileFilterValues(profIncVals, true)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.ProfileInclude = pInc
	}
	if len(r.Form["profile_exclude"]) > 0 {
		pExc, err := parseProfileFilterValues(r.Form["profile_exclude"], false)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.ProfileExclude = pExc
	}
	var toneIncVals []string
	toneIncVals = append(toneIncVals, r.Form["tone"]...)
	toneIncVals = append(toneIncVals, r.Form["tone_include"]...)
	if len(toneIncVals) > 0 {
		tInc, err := parseToneValues(toneIncVals)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.ToneInclude = tInc
	}
	if len(r.Form["tone_exclude"]) > 0 {
		tExc, err := parseToneValues(r.Form["tone_exclude"])
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.ToneExclude = tExc
	}
	if rawFlags := strings.TrimSpace(r.FormValue("taxonomy_flags")); rawFlags != "" {
		fv, err := strconv.ParseUint(rawFlags, 0, 8)
		if err != nil || !model.ValidTaxonomyFlags(uint8(fv)) {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.TaxonomyFlags |= uint8(fv)
	}
	if v := strings.TrimSpace(r.FormValue("unclassified")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		sh.TaxonomyFlags |= model.TaxonomyFlagUnclassifiedOnly
	}
	if v := strings.TrimSpace(r.FormValue("unknown_tone")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		sh.TaxonomyFlags |= model.TaxonomyFlagUnknownTone
	}
	if v := strings.TrimSpace(r.FormValue("unknown_genre")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		sh.TaxonomyFlags |= model.TaxonomyFlagUnknownGenre
	}
	if v := strings.TrimSpace(r.FormValue("unknown_kind")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		sh.TaxonomyFlags |= model.TaxonomyFlagUnknownKind
	}
	if raw := strings.TrimSpace(r.FormValue("min_rating")); raw != "" {
		if rv, err := parseRatingInput(raw); err == nil {
			sh.MinRating = rv
		}
	}
	if raw := strings.TrimSpace(r.FormValue("max_rating")); raw != "" {
		if rv, err := parseRatingInput(raw); err == nil {
			sh.MaxRating = rv
		}
	}
	if owned := strings.TrimSpace(r.FormValue("owned")); owned == "1" || strings.EqualFold(owned, "true") {
		sh.OwnedOnly = true
	}
	favRaw := strings.TrimSpace(r.FormValue("favorite_only"))
	if favRaw == "" {
		favRaw = strings.TrimSpace(r.FormValue("fav"))
	}
	if favRaw == "1" || strings.EqualFold(favRaw, "true") {
		sh.FavoriteOnly = true
	}
	if dk, valid := parseDNFKind(r.FormValue("dnf_kind")); valid && dk != model.DNFUnspecified {
		sh.DNFKind = dk
	}
	if rawAb := strings.TrimSpace(r.FormValue("abridged")); rawAb != "" {
		if af, valid := model.ParseAbridgedFilter(rawAb); valid {
			sh.AbridgedFilter = af
		}
	}
	if hn := strings.TrimSpace(r.FormValue("has_notes")); hn == "1" || strings.EqualFold(hn, "true") {
		sh.HasNotes = true
	}
	if hq := strings.TrimSpace(r.FormValue("has_quote")); hq == "1" || strings.EqualFold(hq, "true") {
		sh.HasQuote = true
	}
	if raw := strings.TrimSpace(r.FormValue("min_pages")); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 32); err == nil {
			sh.MinPages = uint32(v)
		}
	}
	if raw := strings.TrimSpace(r.FormValue("max_pages")); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 32); err == nil {
			sh.MaxPages = uint32(v)
		}
	}
	if raw := strings.TrimSpace(r.FormValue("min_audio_hours")); raw != "" {
		secs, ok := parseAudioHoursParam(raw)
		if !ok {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.MinAudioSeconds = secs
	} else if raw := strings.TrimSpace(r.FormValue("min_audio_seconds")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.MinAudioSeconds = uint32(v)
	}
	if raw := strings.TrimSpace(r.FormValue("max_audio_hours")); raw != "" {
		secs, ok := parseAudioHoursParam(raw)
		if !ok {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.MaxAudioSeconds = secs
	} else if raw := strings.TrimSpace(r.FormValue("max_audio_seconds")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
			http.Redirect(w, r, "/shelf", http.StatusSeeOther)
			return
		}
		sh.MaxAudioSeconds = uint32(v)
	}
	minPubRaw := strings.TrimSpace(r.FormValue("min_pub_year"))
	maxPubRaw := strings.TrimSpace(r.FormValue("max_pub_year"))
	if minPubRaw == "" && maxPubRaw == "" {
		if eraRaw := strings.TrimSpace(r.FormValue("era")); eraRaw != "" {
			if ep, ok := model.FindEraPreset(eraRaw); ok {
				sh.MinPubYear = ep.MinYear
				sh.MaxPubYear = ep.MaxYear
			}
		}
	} else {
		if minPubRaw != "" {
			if v, err := strconv.Atoi(minPubRaw); err == nil && v >= -32768 && v <= 9999 {
				sh.MinPubYear = int16(v)
			}
		}
		if maxPubRaw != "" {
			if v, err := strconv.Atoi(maxPubRaw); err == nil && v >= -32768 && v <= 9999 {
				sh.MaxPubYear = int16(v)
			}
		}
	}
	saved, err := s.svc.SaveSmartShelf(user.ID, sh)
	if err != nil {
		if errors.Is(err, service.ErrConflict) {
			s.setFlash(w, "err", "A smart shelf with that name already exists, or you reached the limit of 32.")
		} else {
			s.setFlash(w, "err", "Could not save smart shelf. Check name and filter values.")
		}
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Saved smart shelf.")
	http.Redirect(w, r, fmt.Sprintf("/shelf?smart=%d", saved.ID), http.StatusSeeOther)
}

func (s *Server) handleSmartShelfDelete(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "shelf:smart:delete") {
		return
	}
	id, ok := parseUint32Path(r, "id")
	if !ok {
		s.setFlash(w, "err", "Smart shelf not found.")
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	if err := s.svc.DeleteSmartShelf(user.ID, id); err != nil {
		s.setFlash(w, "err", "Could not delete smart shelf.")
		http.Redirect(w, r, "/shelf", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Deleted smart shelf.")
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func formatCoverPath(sha [32]byte) string {
	var buf [76]byte
	copy(buf[:8], "/covers/")
	hex.Encode(buf[8:72], sha[:])
	copy(buf[72:], ".jpg")
	return string(buf[:])
}

func (s *Server) coverURL(ed model.Edition) string {
	if ed.CoverSHA256 != [32]byte{} && s.cat.HasCover(ed.CoverSHA256) {
		return formatCoverPath(ed.CoverSHA256)
	}
	if ed.ID != 0 {
		return "/covers/edition/" + strconv.FormatUint(uint64(ed.ID), 10)
	}
	return ""
}

func (s *Server) coverURLLocalOnly(ed model.Edition) string {
	if ed.CoverSHA256 != [32]byte{} && s.cat.HasCover(ed.CoverSHA256) {
		return formatCoverPath(ed.CoverSHA256)
	}
	if ed.ID != 0 {
		return "/covers/edition/" + strconv.FormatUint(uint64(ed.ID), 10) + "?local=1"
	}
	return ""
}

func (s *Server) workCoverURL(workID uint32, localOnly bool) string {
	if workID == 0 {
		return ""
	}
	u := "/covers/work/" + strconv.FormatUint(uint64(workID), 10)
	if localOnly {
		return u + "?local=1"
	}
	return u
}

func (s *Server) referenceEditionForUser(workID, viewerID uint32) (model.Edition, bool) {
	var refEd model.Edition
	var hasRef bool
	s.st.ViewCatalog(func(cv store.CatalogView) {
		if refID := cv.ReferenceEditionIDForUser(workID, viewerID); refID != 0 {
			refEd, hasRef = cv.GetEditionForUser(refID, viewerID)
		}
	})
	return refEd, hasRef
}

// defaultWorkEdition returns a deterministic default edition for work-level
// form submissions: the work's ReferenceEdition if present, otherwise the
// lowest-ID global edition, never depending on cover cache presence on disk.
func (s *Server) defaultWorkEdition(workID uint32) (model.Edition, bool) {
	return s.defaultWorkEditionForUser(workID, 0)
}

func (s *Server) defaultWorkEditionForUser(workID, viewerID uint32) (model.Edition, bool) {
	if refEd, hasRef := s.referenceEditionForUser(workID, viewerID); hasRef {
		return refEd, true
	}
	if eds := s.st.ListEditionsForUser(workID, viewerID); len(eds) > 0 {
		return eds[0], true
	}
	return model.Edition{}, false
}

func (s *Server) bestWorkCoverEdition(workID uint32) (model.Edition, bool) {
	return s.bestWorkCoverEditionForUser(workID, 0)
}

func (s *Server) bestWorkCoverEditionForUser(workID, viewerID uint32) (model.Edition, bool) {
	if refEd, hasRef := s.referenceEditionForUser(workID, viewerID); hasRef {
		return refEd, true
	}
	eds := s.st.ListEditionsForUser(workID, viewerID)
	if len(eds) == 0 {
		return model.Edition{}, false
	}
	best := eds[0]
	var bestHasSHA model.Edition
	for _, ed := range eds {
		if ed.CoverSHA256 != [32]byte{} {
			if s.cat.HasCover(ed.CoverSHA256) {
				return ed, true
			}
			if bestHasSHA.ID == 0 {
				bestHasSHA = ed
			}
		}
		if best.OpenLibraryCoverID == 0 && ed.OpenLibraryCoverID != 0 {
			best = ed
		}
	}
	if bestHasSHA.ID != 0 {
		return bestHasSHA, true
	}
	return best, true
}

func (s *Server) coverURLWithWorkFallback(workID, editionID uint32, sha [32]byte, localOnly bool) string {
	ed := model.Edition{ID: editionID, CoverSHA256: sha}
	if localOnly {
		if u := s.coverURLLocalOnly(ed); u != "" {
			return u
		}
	} else {
		if u := s.coverURL(ed); u != "" {
			return u
		}
	}
	return s.workCoverURL(workID, localOnly)
}

func (s *Server) coverURLForWorkOrEditionForUser(workID, editionID uint32, sha [32]byte, viewerID uint32) string {
	if editionID != 0 {
		return s.coverURL(model.Edition{ID: editionID, CoverSHA256: sha})
	}
	if ed, ok := s.bestWorkCoverEditionForUser(workID, viewerID); ok {
		return s.coverURL(ed)
	}
	return s.workCoverURL(workID, false)
}

func firstUint32(vals ...uint32) uint32 {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

// ---------- Book Detail & Mutations ----------

type similarCard struct {
	WorkID      uint32
	Title       string
	AuthorsText string
	CoverURL    string
	Score       int
}

type ownedOptionView struct {
	Name    string
	Label   string
	Checked bool
}

func isOLKey(key, prefix string, suffix byte) bool {
	if !strings.HasPrefix(key, prefix+"OL") || len(key) < len(prefix)+4 || key[len(key)-1] != suffix {
		return false
	}
	digits := key[len(prefix)+2 : len(key)-1]
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func isOLWorkKey(key string) bool    { return isOLKey(key, "/works/", 'W') }
func isOLEditionKey(key string) bool { return isOLKey(key, "/books/", 'M') }

func primaryOLWorkKeyForWork(work model.Work) string {
	if isOLWorkKey(work.Key) {
		return work.Key
	}
	for _, alias := range work.MergedOLKeys {
		if isOLWorkKey(alias) {
			return alias
		}
	}
	return ""
}

func (s *Server) handleBookGet(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	detail, err := s.svc.GetBookDetail(user.ID, workID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, service.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Book not found.")
			return
		}
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load book.")
		return
	}
	if s.cat != nil && detail.Work.OwnerUserID == 0 {
		detail.WorkMeta = s.cat.OverlayWorkMeta(detail.Work, detail.WorkMeta)
		if (detail.WorkMeta.Description == "" || len(detail.Work.Authors) == 0) && isOLWorkKey(detail.Work.Key) {
			s.cat.ScheduleEnsureWorkMeta(detail.Work.ID)
		}
	}
	allShelves, err := s.svc.ListShelves(user.ID)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load shelves.")
		return
	}

	isOLWork := detail.Work.OwnerUserID == 0 && primaryOLWorkKeyForWork(detail.Work) != ""
	showRemoteEditions := isOLWork && detail.HasUserBook && r.URL.Query().Get("editions") == "1"
	var remoteEditions []catalog.RemoteEdition
	var remoteEditionsErr string
	if showRemoteEditions {
		eds, err := s.cat.ListRemoteEditions(r.Context(), detail.Work.Key, 25)
		if err != nil {
			remoteEditionsErr = "Could not load Open Library editions right now."
		} else {
			if s.remoteCoversDisabled() && len(eds) > 0 {
				filtered := make([]catalog.RemoteEdition, len(eds))
				copy(filtered, eds)
				for i := range filtered {
					if !s.previewCoverAvailable(filtered[i].OpenLibraryCoverID) {
						filtered[i].OpenLibraryCoverID = 0
					}
				}
				eds = filtered
			}
			remoteEditions = eds
		}
	}

	var selectedEd model.Edition
	if detail.UserBook.EditionID != 0 {
		if detail.CurrentEdition.ID == detail.UserBook.EditionID {
			selectedEd = detail.CurrentEdition
		} else {
			for _, ed := range detail.Editions {
				if ed.ID == detail.UserBook.EditionID {
					selectedEd = ed
					break
				}
			}
		}
	}
	currentEd := detail.CurrentEdition
	if currentEd.ID == 0 {
		currentEd = selectedEd
	}
	if currentEd.ID == 0 && len(detail.Editions) > 0 {
		currentEd = detail.Editions[0]
		for _, ed := range detail.Editions {
			if ed.Flags&model.EditionFlagReference != 0 {
				currentEd = ed
				break
			}
		}
	}
	bookDisplayTitle := service.DisplayTitleForWork(detail.Work.Title, selectedEd, detail.Editions)

	hasActiveRead := false
	for _, rt := range detail.ReadThroughs {
		if rt.Outcome == model.OutcomeInProgress {
			hasActiveRead = true
		}
	}

	pendingCovers := s.svc.UserPendingCoverMap(user.ID)
	workCoverURL := func(wid, eid uint32, sha [32]byte) string {
		if psha, ok := pendingCovers[wid]; ok {
			return "/covers/pending/" + psha
		}
		return s.coverURLForWorkOrEditionForUser(wid, eid, sha, user.ID)
	}

	simCards := make([]similarCard, 0, len(detail.SimilarWorks))
	for _, sw := range detail.SimilarWorks {
		simCards = append(simCards, similarCard{
			WorkID:      sw.Work.ID,
			Title:       sw.Work.Title,
			AuthorsText: strings.Join(sw.Work.Authors, ", "),
			CoverURL:    workCoverURL(sw.Work.ID, 0, [32]byte{}),
			Score:       sw.Score,
		})
	}

	var (
		isRemoved        bool
		csrfAdd          string
		csrfStatus       string
		csrfProgress     string
		csrfReread       string
		csrfFinish       string
		csrfDNF          string
		csrfReview       string
		csrfOverrides    string
		csrfTranslator   string
		csrfShelves      string
		csrfEdition      string
		csrfEditionNew   string
		csrfFormat       string
		csrfCoverRefetch string
		csrfFavorite     string
		csrfRemove       string
		csrfRestore      string
		csrfNote         string
		csrfSuggest      string
		csrfSubmitCover  string
		readCSRFs        map[uint32]string
	)
	workPrefix := "book:" + strconv.FormatUint(uint64(workID), 10) + ":"
	csrfSuggest = service.SignCSRF(sess.CSRFSecret, workPrefix+"suggest")
	csrfSubmitCover = service.SignCSRF(sess.CSRFSecret, workPrefix+"submit-cover")
	if detail.HasUserBook {
		prefix := workPrefix
		csrfStatus = service.SignCSRF(sess.CSRFSecret, prefix+"status")
		csrfProgress = service.SignCSRF(sess.CSRFSecret, prefix+"progress")
		if hasActiveRead {
			csrfFinish = service.SignCSRF(sess.CSRFSecret, prefix+"finish")
		} else {
			csrfReread = service.SignCSRF(sess.CSRFSecret, prefix+"reread")
		}
		csrfDNF = service.SignCSRF(sess.CSRFSecret, prefix+"dnf")
		csrfReview = service.SignCSRF(sess.CSRFSecret, prefix+"review")
		csrfOverrides = service.SignCSRF(sess.CSRFSecret, prefix+"overrides")
		csrfTranslator = service.SignCSRF(sess.CSRFSecret, prefix+"translator")
		csrfShelves = service.SignCSRF(sess.CSRFSecret, prefix+"shelves")
		csrfEditionNew = service.SignCSRF(sess.CSRFSecret, prefix+"edition:new")
		csrfFormat = service.SignCSRF(sess.CSRFSecret, prefix+"format")
		refetchTarget := s.bookCoverRefetchTarget(workID, user.ID, detail)
		if !s.remoteCoversDisabled() && detail.Work.OwnerUserID == 0 && refetchTarget.OwnerUserID == 0 && !isCoverLockedEdition(detail.Work, refetchTarget) {
			csrfCoverRefetch = service.SignCSRF(sess.CSRFSecret, prefix+"cover:refetch")
		}
		csrfFavorite = service.SignCSRF(sess.CSRFSecret, prefix+"favorite")
		csrfRemove = service.SignCSRF(sess.CSRFSecret, prefix+"remove")
		if len(detail.ReadThroughs) > 0 {
			csrfNote = service.SignCSRF(sess.CSRFSecret, prefix+"note")
			readCSRFs = make(map[uint32]string, len(detail.ReadThroughs))
			for _, rt := range detail.ReadThroughs {
				readCSRFs[rt.ID] = service.SignCSRF(sess.CSRFSecret, prefix+"read:"+strconv.FormatUint(uint64(rt.ID), 10))
			}
		}
		if len(detail.Editions) > 0 || len(remoteEditions) > 0 {
			csrfEdition = service.SignCSRF(sess.CSRFSecret, prefix+"edition")
		}
	} else {
		_ = s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
			if b, ok := v.GetBook(workID); ok && b.DeletedAt != 0 {
				isRemoved = true
			}
			return nil
		})
		if isRemoved {
			csrfRestore = service.SignCSRF(sess.CSRFSecret, "book:"+strconv.FormatUint(uint64(workID), 10)+":restore")
		} else {
			csrfAdd = service.SignCSRF(sess.CSRFSecret, "add")
		}
	}

	type workSubmissionView struct {
		ID           uint32
		KindLabel    string
		CategoryText string
		Summary      string
		CreatedAt    int64
		WithdrawCSRF string
	}
	openSubs := s.svc.ListUserWorkSubmissions(user.ID, workID)
	subViews := make([]workSubmissionView, 0, len(openSubs))
	for _, sub := range openSubs {
		subViews = append(subViews, workSubmissionView{
			ID:           sub.ID,
			KindLabel:    submissionKindLabel(sub.Kind),
			CategoryText: submissionCategoryLabel(sub.Category),
			Summary:      submissionSummaryText(sub),
			CreatedAt:    sub.CreatedAt,
			WithdrawCSRF: service.SignCSRF(sess.CSRFSecret, workPrefix+"sub:"+strconv.FormatUint(uint64(sub.ID), 10)+":withdraw"),
		})
	}

	type overlappingReadView struct {
		WorkID       uint32
		Title        string
		AuthorsText  string
		CoverURL     string
		OverlapStart model.Date
		OverlapEnd   model.Date
		Ongoing      bool
	}
	overlappingViews := make([]overlappingReadView, 0, len(detail.OverlappingReads))
	for _, ov := range detail.OverlappingReads {
		overlappingViews = append(overlappingViews, overlappingReadView{
			WorkID:       ov.WorkID,
			Title:        ov.Title,
			AuthorsText:  strings.Join(ov.Authors, ", "),
			CoverURL:     workCoverURL(ov.WorkID, ov.EditionID, ov.CoverSHA256),
			OverlapStart: ov.OverlapStart,
			OverlapEnd:   ov.OverlapEnd,
			Ongoing:      ov.Ongoing,
		})
	}

	data := struct {
		pageBase
		Detail               service.BookDetail
		DisplayTitle         string
		CurrentEdition       model.Edition
		CoverURL             string
		StatusKey            string
		FormatOverrideKey    string
		HasActiveRead        bool
		HasReadThroughs      bool
		IsRemoved            bool
		AllShelves           []model.UserShelf
		Statuses             []optionItem
		Formats              []optionItem
		SubmissionCategories []optionItem
		WorkSubmissions      []workSubmissionView
		ProfileBadges        []profileBadgeView
		ProfileAxisControls  [4]profileAxisControl
		Tones                []optionItem
		ToneCheckboxMask     model.ToneMask
		RatingSteps          []ratingStep
		Today                string
		Similar              []similarCard
		Overlapping          []overlappingReadView
		IsOLWork             bool
		ShowRemoteEditions   bool
		RemoteEditions       []catalog.RemoteEdition
		RemoteEditionsErr    string
		OwnedOptions         [5]ownedOptionView
		CSRFAdd              string
		CSRFStatus           string
		CSRFProgress         string
		CSRFReread           string
		CSRFFinish           string
		CSRFDNF              string
		CSRFReview           string
		CSRFOverrides        string
		CSRFTranslator       string
		CSRFShelves          string
		CSRFEdition          string
		CSRFEditionNew       string
		CSRFFormat           string
		CSRFCoverRefetch     string
		CSRFFavorite         string
		CSRFRemove           string
		CSRFRestore          string
		CSRFNote             string
		CSRFSuggest          string
		CSRFSubmitCover      string
		ReadCSRFs            map[uint32]string
	}{
		pageBase:             s.baseData(w, r, bookDisplayTitle+" — HashBooks", "shelf", &user, &sess, "logout"),
		Detail:               detail,
		DisplayTitle:         bookDisplayTitle,
		CurrentEdition:       currentEd,
		CoverURL:             workCoverURL(detail.Work.ID, currentEd.ID, currentEd.CoverSHA256),
		StatusKey:            statusKey(detail.UserBook.Status),
		FormatOverrideKey:    formatKey(detail.FormatOverride),
		HasActiveRead:        hasActiveRead,
		HasReadThroughs:      len(detail.ReadThroughs) > 0,
		IsRemoved:            isRemoved,
		AllShelves:           allShelves,
		Statuses:             allStatusOptions,
		Formats:              allFormatOptions,
		SubmissionCategories: allSubmissionCategoryOptions,
		WorkSubmissions:      subViews,
		ProfileBadges:        profileBadges(detail.EffectiveProfile, detail.UserBook.ProfileOverrideMask),
		ProfileAxisControls:  buildProfileAxisControls(detail.UserBook),
		Tones:                allToneOptions,
		ToneCheckboxMask:     detail.EffectiveTone,
		RatingSteps:          ratingStepsFor(detail.UserBook.Rating),
		Today:                s.now().Format("2006-01-02"),
		Similar:              simCards,
		Overlapping:          overlappingViews,
		IsOLWork:             isOLWork,
		ShowRemoteEditions:   showRemoteEditions,
		RemoteEditions:       remoteEditions,
		RemoteEditionsErr:    remoteEditionsErr,
		OwnedOptions: [5]ownedOptionView{
			{Name: "print", Label: "Print", Checked: detail.UserBook.OwnedFormats&model.OwnPrint != 0},
			{Name: "hardcover", Label: "Hardcover", Checked: detail.UserBook.OwnedFormats&model.OwnHardcover != 0},
			{Name: "paperback", Label: "Paperback", Checked: detail.UserBook.OwnedFormats&model.OwnPaperback != 0},
			{Name: "ebook", Label: "Ebook", Checked: detail.UserBook.OwnedFormats&model.OwnEbook != 0},
			{Name: "audiobook", Label: "Audiobook", Checked: detail.UserBook.OwnedFormats&model.OwnAudiobook != 0},
		},
		CSRFAdd:          csrfAdd,
		CSRFStatus:       csrfStatus,
		CSRFProgress:     csrfProgress,
		CSRFReread:       csrfReread,
		CSRFFinish:       csrfFinish,
		CSRFDNF:          csrfDNF,
		CSRFReview:       csrfReview,
		CSRFOverrides:    csrfOverrides,
		CSRFTranslator:   csrfTranslator,
		CSRFShelves:      csrfShelves,
		CSRFEdition:      csrfEdition,
		CSRFEditionNew:   csrfEditionNew,
		CSRFFormat:       csrfFormat,
		CSRFCoverRefetch: csrfCoverRefetch,
		CSRFFavorite:     csrfFavorite,
		CSRFRemove:       csrfRemove,
		CSRFRestore:      csrfRestore,
		CSRFNote:         csrfNote,
		CSRFSuggest:      csrfSuggest,
		CSRFSubmitCover:  csrfSubmitCover,
		ReadCSRFs:        readCSRFs,
	}
	s.render(w, "book.html", http.StatusOK, data)
}

func (s *Server) handleBookStatus(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:status", workID)) {
		return
	}
	status, valid := parseStatus(r.FormValue("status"))
	if !valid {
		s.setFlash(w, "err", "Invalid reading status.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	date, err := parseDateInput(r.FormValue("date"))
	if err != nil {
		s.setFlash(w, "err", "Invalid date format. Use YYYY-MM-DD.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	var edID uint32
	if rawEd := strings.TrimSpace(r.FormValue("edition_id")); rawEd != "" {
		if v, err := strconv.ParseUint(rawEd, 10, 32); err == nil {
			edID = uint32(v)
		}
	}
	if _, err := s.svc.UpdateStatus(user.ID, workID, status, edID, date); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			_, err = s.svc.AddBook(user.ID, service.AddBookInput{
				WorkID:      workID,
				EditionID:   edID,
				Status:      status,
				StartedDate: date,
			})
		}
		if err != nil {
			s.setFlash(w, "err", "Could not update reading status.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
	}
	s.setFlash(w, "msg", "Status updated to "+statusLabel(status)+".")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookProgress(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:progress", workID)) {
		return
	}
	var unit model.ProgressUnit
	switch strings.ToLower(strings.TrimSpace(r.FormValue("unit"))) {
	case "pages", "":
		unit = model.UnitPages
	case "percent":
		unit = model.UnitPercent
	case "audio_minutes", "minutes":
		unit = model.UnitAudioSeconds
	default:
		s.setFlash(w, "err", "Invalid progress unit.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	rawVal := strings.TrimSpace(r.FormValue("value"))
	val64, err := strconv.ParseUint(rawVal, 10, 32)
	if err != nil {
		s.setFlash(w, "err", "Enter a valid non-negative progress number.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	val := uint32(val64)
	if strings.EqualFold(r.FormValue("unit"), "audio_minutes") || strings.EqualFold(r.FormValue("unit"), "minutes") {
		val *= 60
	}
	res, err := s.svc.LogProgress(user.ID, workID, service.LogProgressInput{
		Unit:  unit,
		Value: val,
		Note:  strings.TrimSpace(r.FormValue("note")),
	})
	if err != nil {
		s.setFlash(w, "err", "Could not log progress. Check the value (percentages must be 0–100).")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if res.AutoFinished {
		s.setFlash(w, "msg", "Finished! Marked as read.")
	} else {
		s.setFlash(w, "msg", "Progress logged.")
	}
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookReRead(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:reread", workID)) {
		return
	}
	started, err := parseDateInput(r.FormValue("started_date"))
	if err != nil {
		s.setFlash(w, "err", "Invalid start date.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	var edID uint32
	if rawEd := strings.TrimSpace(r.FormValue("edition_id")); rawEd != "" {
		if v, err := strconv.ParseUint(rawEd, 10, 32); err == nil {
			edID = uint32(v)
		}
	}
	if _, err := s.svc.StartReRead(user.ID, workID, edID, started); err != nil {
		if errors.Is(err, service.ErrConflict) {
			s.setFlash(w, "err", "Finish or mark DNF on the current read before starting a re-read.")
		} else {
			s.setFlash(w, "err", "Could not start re-read.")
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Started a new read-through.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookFinish(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:finish", workID)) {
		return
	}
	ended, err := parseDateInput(r.FormValue("ended_date"))
	if err != nil {
		s.setFlash(w, "err", "Invalid finish date.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	started, err := parseDateInput(r.FormValue("started_date"))
	if err != nil {
		s.setFlash(w, "err", "Invalid start date.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	in := service.FinishBookInput{StartedDate: started, EndedDate: ended}
	if rawRating := strings.TrimSpace(r.FormValue("rating")); rawRating != "" {
		rating, err := parseRatingInput(rawRating)
		if err != nil {
			s.setFlash(w, "err", "Invalid rating.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		in.Rating = &rating
	}
	if _, _, err := s.svc.FinishBook(user.ID, workID, in); err != nil {
		s.setFlash(w, "err", "Could not mark book as finished.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Marked as finished.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookDNF(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:dnf", workID)) {
		return
	}
	ended, err := parseDateInput(r.FormValue("ended_date"))
	if err != nil {
		s.setFlash(w, "err", "Invalid DNF date.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	var dnfPct uint8
	if rawPct := strings.TrimSpace(r.FormValue("dnf_percent")); rawPct != "" {
		v, err := strconv.ParseUint(rawPct, 10, 8)
		if err != nil || v > 100 {
			s.setFlash(w, "err", "DNF percentage must be between 0 and 100.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		dnfPct = uint8(v)
	}
	var dnfPages uint32
	if rawPages := strings.TrimSpace(r.FormValue("dnf_pages")); rawPages != "" {
		v, err := strconv.ParseUint(rawPages, 10, 32)
		if err != nil {
			s.setFlash(w, "err", "Invalid DNF page count.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		dnfPages = uint32(v)
	}
	dnfKind, validKind := parseDNFKind(r.FormValue("dnf_kind"))
	if !validKind {
		s.setFlash(w, "err", "Invalid DNF kind.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if _, _, err := s.svc.MarkDNF(user.ID, workID, service.MarkDNFInput{
		EndedDate:  ended,
		DNFKind:    dnfKind,
		DNFPercent: dnfPct,
		DNFPages:   dnfPages,
		DNFReason:  strings.TrimSpace(r.FormValue("dnf_reason")),
	}); err != nil {
		s.setFlash(w, "err", "Could not mark book as DNF.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Marked as did not finish.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookReview(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:review", workID)) {
		return
	}
	rating, err := parseRatingInput(r.FormValue("rating"))
	if err != nil {
		s.setFlash(w, "err", "Invalid rating value.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	reviewText := strings.TrimSpace(r.FormValue("review_text"))
	privateNotes := strings.TrimSpace(r.FormValue("private_notes"))
	cwNote := strings.TrimSpace(r.FormValue("content_warning_note"))
	spoilers := r.FormValue("spoilers") == "1" || r.FormValue("spoilers") == "on"

	patch := service.PatchBookInput{
		Rating:             &rating,
		ReviewHasSpoilers:  &spoilers,
		ReviewText:         &reviewText,
		PrivateNotes:       &privateNotes,
		ContentWarningNote: &cwNote,
	}
	if r.Form.Has("translator") {
		tr := r.FormValue("translator")
		patch.Translator = &tr
	}

	if _, err := s.svc.PatchRateReviewAndOverrides(user.ID, workID, patch); err != nil {
		if errors.Is(err, service.ErrInvalid) {
			s.setFlash(w, "err", "Could not save review. Check that any translator note is under 256 bytes with no control characters.")
		} else {
			s.setFlash(w, "err", "Could not save review.")
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Rating and review saved.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookOverrides(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:overrides", workID)) {
		return
	}
	var profileMask uint8
	var profileOverride model.ReadingProfile
	var existingDetail *service.BookDetail
	for _, def := range allProfileAxes {
		raw := strings.TrimSpace(r.FormValue(def.Key))
		if raw == "" {
			continue
		}
		if raw == "keep" {
			if existingDetail == nil {
				d, err := s.svc.GetBookDetail(user.ID, workID)
				if err != nil {
					s.setFlash(w, "err", "Could not save personal facet overrides.")
					http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
					return
				}
				existingDetail = &d
			}
			if existingDetail.UserBook.ProfileOverrideMask&def.OverrideBit == 0 ||
				existingDetail.UserBook.ProfileOverride.Axis(def.Axis) != model.AxisNeither {
				s.setFlash(w, "err", "Invalid reading profile value for "+def.Label+".")
				http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
				return
			}
			profileMask |= def.OverrideBit
			profileOverride = profileOverride.WithAxis(def.Axis, model.AxisNeither)
			continue
		}
		val, valid := model.ParseAxisValue(def.Axis, raw)
		if !valid || val == model.AxisNeither {
			s.setFlash(w, "err", "Invalid reading profile value for "+def.Label+".")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		profileMask |= def.OverrideBit
		profileOverride = profileOverride.WithAxis(def.Axis, val)
	}

	clearToneOverride := r.FormValue("clear_tone_override") == "1" || r.FormValue("clear_tone_override") == "on"
	toneOverridden := r.FormValue("tone_overridden") == "1" || r.FormValue("tone_overridden") == "on"
	var toneMask model.ToneMask
	if clearToneOverride {
		toneOverridden = false
		toneMask = 0
	} else if toneOverridden {
		for _, tName := range r.Form["tones"] {
			t, valid := model.ParseTone(tName)
			if !valid {
				s.setFlash(w, "err", "Invalid tone selection.")
				http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
				return
			}
			toneMask |= t
		}
		if !toneMask.Valid() {
			s.setFlash(w, "err", "Select at most 2 tones.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
	}

	patch := service.PatchBookInput{
		ProfileOverrideMask: &profileMask,
		ProfileOverride:     &profileOverride,
		ToneOverridden:      &toneOverridden,
		ToneOverride:        &toneMask,
		ClearToneOverride:   &clearToneOverride,
	}
	if _, err := s.svc.PatchRateReviewAndOverrides(user.ID, workID, patch); err != nil {
		s.setFlash(w, "err", "Could not save personal facet overrides.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Personal facets updated.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookTranslator(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:translator", workID)) {
		return
	}
	rawTranslator := r.FormValue("translator")
	if err := s.svc.SetUserBookTranslator(user.ID, workID, rawTranslator); err != nil {
		if errors.Is(err, service.ErrInvalid) {
			s.setFlash(w, "err", "Translator must be at most 256 bytes and contain no control characters.")
		} else {
			s.setFlash(w, "err", "Could not save translation note.")
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if strings.TrimSpace(rawTranslator) == "" {
		s.setFlash(w, "msg", "Translation note cleared.")
	} else {
		s.setFlash(w, "msg", "Translation note saved.")
	}
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookShelves(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:shelves", workID)) {
		return
	}
	var mask uint64
	for _, rawSlot := range r.Form["shelf"] {
		if slot, err := strconv.Atoi(rawSlot); err == nil && slot >= 0 && slot < 64 {
			mask |= uint64(1) << slot
		}
	}
	if _, err := s.svc.SetBookShelves(user.ID, workID, mask); err != nil {
		s.setFlash(w, "err", "Could not update shelves.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}

	var owned model.OwnedFormats
	for _, name := range r.Form["owned"] {
		if bit, valid := parseOwnedFormatName(name); valid {
			owned |= bit
		}
	}
	_, _ = s.svc.SetOwnedFormats(user.ID, workID, owned)

	s.setFlash(w, "msg", "Shelves and owned formats updated.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookFavorite(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:favorite", workID)) {
		return
	}
	favVal := strings.ToLower(strings.TrimSpace(r.FormValue("favorite")))
	favorite := favVal == "1" || favVal == "on" || favVal == "true"
	var rank uint8
	if rawRank := strings.TrimSpace(r.FormValue("favorite_rank")); rawRank != "" {
		v, err := strconv.ParseUint(rawRank, 10, 8)
		if err != nil || v > uint64(model.MaxPinnedFavorites) {
			s.setFlash(w, "err", "Favorite rank must be between 0 and 5.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		rank = uint8(v)
	}
	if _, err := s.svc.SetFavorite(user.ID, workID, favorite, rank); err != nil {
		if errors.Is(err, service.ErrInvalid) {
			s.setFlash(w, "err", "Check Favorite before pinning a rank (1–5).")
		} else {
			s.setFlash(w, "err", "Could not update favorite status.")
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if favorite && rank > 0 {
		s.setFlash(w, "msg", fmt.Sprintf("Pinned as favorite #%d.", rank))
	} else if favorite {
		s.setFlash(w, "msg", "Marked as favorite.")
	} else {
		s.setFlash(w, "msg", "Removed from favorites.")
	}
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookRemove(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:remove", workID)) {
		return
	}
	wipeVal := strings.ToLower(strings.TrimSpace(r.FormValue("wipe_text")))
	wipeText := wipeVal == "1" || wipeVal == "on" || wipeVal == "true"
	if err := s.svc.RemoveBook(user.ID, workID, wipeText); err != nil {
		s.setFlash(w, "err", "Could not remove book.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if wipeText {
		s.setFlash(w, "msg", "Book moved to Trash and free text wiped.")
	} else {
		s.setFlash(w, "msg", "Book moved to Trash.")
	}
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func (s *Server) handleBookRestore(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:restore", workID)) {
		return
	}
	if err := s.svc.RestoreBook(user.ID, workID); err != nil {
		s.setFlash(w, "err", "Could not restore book.")
		if r.FormValue("return") == "trash" {
			http.Redirect(w, r, "/shelf?show=removed", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Book restored to shelf.")
	if r.FormValue("return") == "trash" {
		http.Redirect(w, r, "/shelf?show=removed", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookReadUpdate(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	readID, ok := parseUint32Path(r, "rid")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Read-through not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:read:%d", workID, readID)) {
		return
	}
	var patch service.ReadThroughPatch
	if r.Form.Has("rating") {
		rating, err := parseStarRatingInput(r.FormValue("rating"))
		if err != nil {
			s.setFlash(w, "err", "Invalid read-through rating.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		patch.Rating = &rating
	}
	if r.Form.Has("reflection") {
		reflection := strings.TrimSpace(r.FormValue("reflection"))
		patch.Reflection = &reflection
	}
	if r.Form.Has("dnf_kind") {
		kind, valid := parseDNFKind(r.FormValue("dnf_kind"))
		if !valid {
			s.setFlash(w, "err", "Invalid DNF kind.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		patch.DNFKind = &kind
	}
	if r.Form.Has("dnf_reason") {
		reason := strings.TrimSpace(r.FormValue("dnf_reason"))
		patch.DNFReason = &reason
	}
	if r.Form.Has("translator") {
		tr := r.FormValue("translator")
		patch.Translator = &tr
	}
	if _, err := s.svc.UpdateReadThrough(user.ID, workID, readID, patch); err != nil {
		if errors.Is(err, service.ErrInvalid) {
			s.setFlash(w, "err", "Invalid read-through values. Translator must be at most 256 bytes with no control characters.")
		} else {
			s.setFlash(w, "err", "Could not update read-through.")
		}
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Read-through updated.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookNote(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:note", workID)) {
		return
	}
	kind, valid := parseNoteKind(r.FormValue("kind"))
	if !valid {
		s.setFlash(w, "err", "Invalid note kind.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	anchorUnitStr := strings.ToLower(strings.TrimSpace(r.FormValue("anchor_unit")))
	var anchorUnit model.ProgressUnit
	switch anchorUnitStr {
	case "", "annotation":
		anchorUnit = model.UnitAnnotation
	case "pages":
		anchorUnit = model.UnitPages
	case "percent":
		anchorUnit = model.UnitPercent
	case "audio_minutes", "minutes":
		anchorUnit = model.UnitAudioSeconds
	default:
		s.setFlash(w, "err", "Invalid anchor unit.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	var anchorValue uint32
	if rawVal := strings.TrimSpace(r.FormValue("anchor_value")); rawVal != "" {
		v, err := strconv.ParseUint(rawVal, 10, 32)
		if err != nil {
			s.setFlash(w, "err", "Invalid anchor value.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		anchorValue = uint32(v)
		if anchorUnitStr == "audio_minutes" || anchorUnitStr == "minutes" {
			anchorValue *= 60
		}
	}
	var readThroughID uint32
	if rawRID := strings.TrimSpace(r.FormValue("read_through_id")); rawRID != "" {
		if v, err := strconv.ParseUint(rawRID, 10, 32); err == nil {
			readThroughID = uint32(v)
		}
	}
	if _, err := s.svc.AddNote(user.ID, service.AddNoteInput{
		WorkID:        workID,
		ReadThroughID: readThroughID,
		Kind:          kind,
		Location:      strings.TrimSpace(r.FormValue("location")),
		AnchorUnit:    anchorUnit,
		AnchorValue:   anchorValue,
		Text:          strings.TrimSpace(r.FormValue("text")),
	}); err != nil {
		s.setFlash(w, "err", "Could not save note. Ensure text is non-empty and a read-through exists.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", noteKindLabel(kind)+" saved.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookEdition(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:edition", workID)) {
		return
	}
	detail, err := s.svc.GetBookDetail(user.ID, workID)
	if err != nil || !detail.HasUserBook {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}

	if editionKey := strings.TrimSpace(r.FormValue("edition_key")); editionKey != "" {
		olWorkKey := primaryOLWorkKeyForWork(detail.Work)
		if detail.Work.OwnerUserID != 0 || !isOLEditionKey(editionKey) || olWorkKey == "" {
			s.setFlash(w, "err", "Invalid Open Library edition key.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		// Reuse any existing edition visible to this user that already matches editionKey.
		for _, existing := range s.st.ListEditionsForUser(workID, user.ID) {
			if existing.OpenLibraryKey == editionKey {
				if _, err := s.svc.ChangeEdition(user.ID, workID, existing.ID); err != nil {
					s.setFlash(w, "err", "Could not switch edition.")
					http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
					return
				}
				s.setFlash(w, "msg", "Switched to selected edition.")
				http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
				return
			}
		}
		// Strictly read-only Open Library lookup -> user-local EditionDelta (never mutates global L1).
		lw, led, _, err := s.cat.LookupRemoteBookReadOnly(r.Context(), olWorkKey, editionKey, "")
		if err != nil {
			s.setFlash(w, "err", "Could not switch to that Open Library edition.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		if lw.Key != "" {
			if resolvedID, found := s.svc.ResolveWorkByKey(lw.Key); !found || resolvedID != workID {
				s.setFlash(w, "err", "Could not switch to that Open Library edition.")
				http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
				return
			}
		}
		if _, err := s.svc.CreateUserEdition(user.ID, workID, service.CreateUserEditionInput{
			Title:          led.Title,
			Format:         led.Format,
			ISBN13:         led.ISBN13,
			ISBN10:         led.ISBN10,
			ASIN:           led.ASIN,
			OpenLibraryKey: firstNonEmpty(led.OpenLibraryKey, editionKey),
			PageCount:      led.PageCount,
			AudioSeconds:   led.AudioSeconds,
			Publisher:      led.Publisher,
			PublishYear:    led.PublishYear,
			Abridged:       led.Abridged,
			Language:       led.Language,
			Contributors:   led.Contributors,
		}); err != nil {
			s.setFlash(w, "err", "Could not switch edition.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		s.setFlash(w, "msg", "Switched to selected edition.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}

	edID64, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("edition_id")), 10, 32)
	if err != nil || edID64 == 0 {
		s.setFlash(w, "err", "Select a valid edition.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	edID := uint32(edID64)
	ed, found := s.st.GetEditionForUser(edID, user.ID)
	if !found || ed.WorkID != workID {
		s.setFlash(w, "err", "Edition does not belong to this book.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if _, err := s.svc.ChangeEdition(user.ID, workID, edID); err != nil {
		s.setFlash(w, "err", "Could not switch edition.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Edition updated.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func (s *Server) handleBookFormat(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:format", workID)) {
		return
	}
	detail, err := s.svc.GetBookDetail(user.ID, workID)
	if err != nil || !detail.HasUserBook {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	rawFormat := strings.TrimSpace(r.FormValue("format"))
	var format model.Format
	if rawFormat == "" || strings.EqualFold(rawFormat, "unknown") || strings.EqualFold(rawFormat, "default") {
		format = model.FormatUnknown
	} else {
		parsed, valid := parseFormat(rawFormat)
		if !valid {
			s.setFlash(w, "err", "Invalid format.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
			return
		}
		format = parsed
	}
	if err := s.svc.SetUserBookFormatOverride(user.ID, workID, format); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Book not found.")
			return
		}
		s.setFlash(w, "err", "Could not update format.")
		http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
		return
	}
	if format == model.FormatUnknown {
		s.setFlash(w, "msg", "Format reset to edition default.")
	} else {
		s.setFlash(w, "msg", "Format updated to "+formatLabel(format)+".")
	}
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

const maxFormAudioMinutes uint64 = 100000

func parseOptionalFormatInput(raw string) (model.Format, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return model.FormatUnknown, ""
	}
	parsed, valid := parseFormat(raw)
	if !valid {
		return model.FormatUnknown, "Invalid format."
	}
	return parsed, ""
}

func parseOptionalISBNInput(raw string) (isbn13, isbn10, errMsg string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", ""
	}
	cleaned := model.ValidISBN(raw)
	if cleaned == "" {
		return "", "", "Invalid ISBN-10 or ISBN-13."
	}
	if len(cleaned) == 13 {
		return cleaned, "", ""
	}
	isbn13, _ = model.ISBN10To13(cleaned)
	return isbn13, cleaned, ""
}

func parseOptionalYearInput(raw string, allowZero bool) (int16, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, ""
	}
	y, err := strconv.Atoi(raw)
	if err != nil || y < -32768 || y > 9999 || (!allowZero && y == 0) {
		return 0, "Invalid publication year."
	}
	return int16(y), ""
}

func parseOptionalPagesInput(raw string) (uint32, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, ""
	}
	p, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, "Invalid page count."
	}
	return uint32(p), ""
}

func parseOptionalAudioDurationInput(rawHours, rawMins string) (uint32, string) {
	rawHours = strings.TrimSpace(rawHours)
	rawMins = strings.TrimSpace(rawMins)
	var totalSecs uint64
	if rawHours != "" {
		if len(rawHours) > maxAudioHoursParamLen {
			return 0, "Invalid audio duration."
		}
		h, err := strconv.ParseFloat(rawHours, 64)
		if err != nil || math.IsNaN(h) || math.IsInf(h, 0) || h < 0 || h > float64(maxFormAudioMinutes)/60.0 {
			return 0, "Invalid audio duration."
		}
		totalSecs += uint64(math.Round(h * 3600))
	}
	if rawMins != "" {
		m, err := strconv.ParseUint(rawMins, 10, 64)
		if err != nil || m > maxFormAudioMinutes {
			return 0, "Invalid audio duration."
		}
		totalSecs += m * 60
	}
	if totalSecs > maxFormAudioMinutes*60 || totalSecs > math.MaxUint32 {
		return 0, "Audio duration is too large."
	}
	return uint32(totalSecs), ""
}

// parseRoleContributors parses one or more names for a fixed contributor role
// (e.g. Narrator or Translator), splitting only on semicolons or newlines so
// names containing commas (such as "Smith, Jane") are preserved losslessly.
func parseRoleContributors(raw, role string) []model.Contributor {
	var out []model.Contributor
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	}) {
		name := model.NormalizeWhitespace(part)
		if name == "" {
			continue
		}
		out = append(out, model.Contributor{Name: name, Role: role})
	}
	return out
}

func (s *Server) handleBookEditionNew(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:edition:new", workID)) {
		return
	}
	detail, err := s.svc.GetBookDetail(user.ID, workID)
	if err != nil || !detail.HasUserBook {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	redirectURL := fmt.Sprintf("/book/%d", workID)

	format, errMsg := parseOptionalFormatInput(r.FormValue("format"))
	if errMsg != "" {
		s.setFlash(w, "err", "Invalid edition format.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	isbn13, isbn10, errMsg := parseOptionalISBNInput(r.FormValue("isbn"))
	if errMsg != "" {
		s.setFlash(w, "err", errMsg)
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	pages, errMsg := parseOptionalPagesInput(r.FormValue("pages"))
	if errMsg != "" {
		s.setFlash(w, "err", errMsg)
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	audioSecs, errMsg := parseOptionalAudioDurationInput(r.FormValue("audio_hours"), r.FormValue("audio_minutes"))
	if errMsg != "" {
		s.setFlash(w, "err", errMsg)
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	pubYear, errMsg := parseOptionalYearInput(r.FormValue("publish_year"), true)
	if errMsg != "" {
		s.setFlash(w, "err", errMsg)
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	var abridged model.AbridgedState
	switch strings.ToLower(strings.TrimSpace(r.FormValue("abridged"))) {
	case "", "unknown":
		abridged = model.AbridgedUnknown
	case "unabridged":
		abridged = model.AbridgedUnabridged
	case "abridged":
		abridged = model.AbridgedYes
	default:
		s.setFlash(w, "err", "Invalid abridged value.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}

	var contributors []model.Contributor
	contributors = append(contributors, parseRoleContributors(r.FormValue("narrator"), "Narrator")...)
	contributors = append(contributors, parseRoleContributors(r.FormValue("translator"), "Translator")...)

	_, err = s.svc.CreateUserEdition(user.ID, workID, service.CreateUserEditionInput{
		Title:        strings.TrimSpace(r.FormValue("title")),
		Format:       format,
		ISBN13:       isbn13,
		ISBN10:       isbn10,
		ASIN:         strings.TrimSpace(r.FormValue("asin")),
		PageCount:    pages,
		AudioSeconds: audioSecs,
		Publisher:    strings.TrimSpace(r.FormValue("publisher")),
		PublishYear:  pubYear,
		Abridged:     abridged,
		Language:     strings.TrimSpace(r.FormValue("language")),
		Contributors: contributors,
	})
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Book not found.")
			return
		}
		s.setFlash(w, "err", "Could not save your edition.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Your edition was added.")
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

func (s *Server) remoteCatalogDisabled() bool {
	return s.cat == nil || s.cat.DisableRemote()
}

func (s *Server) remoteCoversDisabled() bool {
	return s.cat == nil || s.cat.DisableRemoteCovers()
}

func (s *Server) previewCoverAvailable(coverID uint32) bool {
	if coverID == 0 {
		return false
	}
	if !s.remoteCoversDisabled() {
		return true
	}
	return s.cat != nil && s.cat.HasCachedPreview(coverID)
}

func (s *Server) bookCoverRefetchTarget(workID, userID uint32, detail service.BookDetail) model.Edition {
	if detail.UserBook.EditionID != 0 {
		if detail.CurrentEdition.ID == detail.UserBook.EditionID && detail.CurrentEdition.WorkID == workID {
			return detail.CurrentEdition
		}
		if ed, found := s.st.GetEditionForUser(detail.UserBook.EditionID, userID); found && ed.WorkID == workID {
			return ed
		}
	}
	ed, _ := s.bestWorkCoverEditionForUser(workID, userID)
	return ed
}

func isCoverLockedEdition(work model.Work, ed model.Edition) bool {
	return work.Flags&model.WorkFlagCoverLocked != 0 && ed.Flags&model.EditionFlagReference != 0
}

func isTransientCoverRefetchError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, catalog.ErrCoverTransient) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "temporarily unavailable") ||
		strings.Contains(msg, "cooldown") ||
		strings.Contains(msg, "transient") ||
		strings.Contains(msg, "429") ||
		strings.Contains(msg, "timeout")
}

func (s *Server) claimCoverRefetchCooldown(userID, editionID uint32) bool {
	now := s.now()
	key := coverRefetchKey{userID: userID, editionID: editionID}
	s.coverRefetchMu.Lock()
	defer s.coverRefetchMu.Unlock()
	if s.coverRefetchCooldown == nil {
		s.coverRefetchCooldown = make(map[coverRefetchKey]time.Time)
	}
	if exp, ok := s.coverRefetchCooldown[key]; ok && now.Before(exp) {
		return false
	}
	if len(s.coverRefetchCooldown) >= maxCoverRefetchCooldowns {
		for k, exp := range s.coverRefetchCooldown {
			if !now.Before(exp) {
				delete(s.coverRefetchCooldown, k)
			}
		}
		if len(s.coverRefetchCooldown) >= maxCoverRefetchCooldowns {
			return false
		}
	}
	s.coverRefetchCooldown[key] = now.Add(coverRefetchCooldown)
	return true
}

func (s *Server) handleBookCoverRefetch(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:cover:refetch", workID)) {
		return
	}
	detail, err := s.svc.GetBookDetail(user.ID, workID)
	if err != nil || !detail.HasUserBook {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	redirectURL := fmt.Sprintf("/book/%d", workID)
	targetEd := s.bookCoverRefetchTarget(workID, user.ID, detail)
	if detail.Work.OwnerUserID != 0 || targetEd.OwnerUserID != 0 {
		s.setFlash(w, "err", "Cover refresh is only available for shared catalog editions.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if isCoverLockedEdition(detail.Work, targetEd) {
		s.renderError(w, r, http.StatusForbidden, "This edition's cover is locked and cannot be refreshed.")
		return
	}
	if s.remoteCoversDisabled() {
		if s.remoteCatalogDisabled() {
			s.setFlash(w, "err", "Cover refresh is unavailable while remote lookups are disabled.")
		} else {
			s.setFlash(w, "err", "Cover refresh is unavailable while remote cover fetching is disabled.")
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if targetEd.ID == 0 {
		s.setFlash(w, "err", "This book has no edition metadata to refresh a cover for.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if !s.claimCoverRefetchCooldown(user.ID, targetEd.ID) {
		s.setFlash(w, "err", "Please wait a moment before refreshing this cover again.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	digest, err := s.cat.RefetchCover(r.Context(), targetEd)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrCoverLocked):
			s.renderError(w, r, http.StatusForbidden, "This edition's cover is locked and cannot be refreshed.")
			return
		case errors.Is(err, store.ErrNotFound):
			s.setFlash(w, "err", "No replacement cover was found. Your existing cover was kept.")
		case errors.Is(err, catalog.ErrRemoteCoversDisabled):
			s.setFlash(w, "err", "Cover refresh is unavailable while remote cover fetching is disabled.")
		case err.Error() == "remote catalog is disabled":
			s.setFlash(w, "err", "Cover refresh is unavailable while remote lookups are disabled.")
		case isTransientCoverRefetchError(err):
			s.setFlash(w, "err", "Cover provider is temporarily unavailable — please try again shortly. Your existing cover was kept.")
		default:
			s.setFlash(w, "err", "Could not refresh cover right now. Your existing cover was kept.")
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if digest == "" {
		s.setFlash(w, "err", "No replacement cover was found. Your existing cover was kept.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Cover refreshed.")
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

func parseSubmissionCategory(raw string) (model.SubmissionCategory, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "wrong_cover":
		return model.SubmissionCatWrongCover, true
	case "wrong_isbn":
		return model.SubmissionCatWrongISBN, true
	case "wrong_title_author":
		return model.SubmissionCatWrongTitleAuthor, true
	case "duplicate_work":
		return model.SubmissionCatDuplicateWork, true
	case "wrong_pages_year":
		return model.SubmissionCatWrongPagesYear, true
	case "wrong_taxonomy":
		return model.SubmissionCatWrongTaxonomy, true
	case "missing_series":
		return model.SubmissionCatMissingSeries, true
	case "other":
		return model.SubmissionCatOther, true
	default:
		return model.SubmissionCatNone, false
	}
}

func submissionKindLabel(k model.SubmissionKind) string {
	switch k {
	case model.SubmissionSuggestUpdate:
		return "Metadata suggestion"
	case model.SubmissionSubmitCover:
		return "Cover upload"
	case model.SubmissionNewWork:
		return "New book"
	case model.SubmissionNewEdition:
		return "New edition"
	case model.SubmissionUnverifiedISBNAlias:
		return "ISBN link"
	default:
		return "Submission"
	}
}

func submissionCategoryLabel(c model.SubmissionCategory) string {
	for _, opt := range allSubmissionCategoryOptions {
		if opt.Value == c.String() {
			return opt.Label
		}
	}
	return ""
}

func submissionSummaryText(sub model.CatalogSubmission) string {
	if sub.PayloadJSON != "" {
		var parsed struct {
			ProposedValue string `json:"proposed_value"`
			Note          string `json:"note"`
			Title         string `json:"title"`
		}
		if err := json.Unmarshal([]byte(sub.PayloadJSON), &parsed); err == nil {
			switch {
			case parsed.ProposedValue != "" && parsed.Note != "":
				return parsed.ProposedValue + " — " + parsed.Note
			case parsed.ProposedValue != "":
				return parsed.ProposedValue
			case parsed.Note != "":
				return parsed.Note
			case parsed.Title != "":
				return parsed.Title
			}
		}
	}
	if sub.Kind == model.SubmissionSubmitCover {
		return "Pending cover preview (visible only to you)"
	}
	return ""
}

func (s *Server) handleBookSuggestFix(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:suggest", workID)) {
		return
	}
	if _, visible := s.st.GetWorkForUser(workID, user.ID); !visible {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	redirectURL := fmt.Sprintf("/book/%d", workID)
	cat, validCat := parseSubmissionCategory(r.FormValue("category"))
	if !validCat {
		s.setFlash(w, "err", "Choose a valid issue category.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	proposedValue := strings.TrimSpace(r.FormValue("proposed_value"))
	note := strings.TrimSpace(r.FormValue("note"))
	if proposedValue == "" && note == "" {
		s.setFlash(w, "err", "Enter a proposed fix or a note.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if _, err := s.svc.SubmitCatalogUpdate(user.ID, workID, cat, proposedValue, note); err != nil {
		switch {
		case errors.Is(err, service.ErrNotFound):
			s.renderError(w, r, http.StatusNotFound, "Book not found.")
			return
		case errors.Is(err, store.ErrSubmissionLimit):
			s.setFlash(w, "err", "You have reached the open submission limit (50). Withdraw an older submission to add a new one.")
		case errors.Is(err, service.ErrInvalid):
			s.setFlash(w, "err", "Invalid catalog suggestion. Please check your input.")
		default:
			s.setFlash(w, "err", "Could not save your suggestion right now.")
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Thanks! Your suggestion has been queued for catalog review.")
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

func (s *Server) handleBookSubmitCover(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCoverUploadBody)
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:submit-cover", workID)) {
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	if _, visible := s.st.GetWorkForUser(workID, user.ID); !visible {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	redirectURL := fmt.Sprintf("/book/%d", workID)

	file, _, err := r.FormFile("cover")
	if err != nil {
		s.setFlash(w, "err", "Choose a JPEG or PNG cover image to upload.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	defer func() { _ = file.Close() }()

	raw, err := io.ReadAll(io.LimitReader(file, service.MaxPendingCoverUploadBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderError(w, r, http.StatusRequestEntityTooLarge, "Cover upload exceeds the 2 MiB size limit.")
			return
		}
		s.setFlash(w, "err", "Could not read uploaded cover image.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	if len(raw) > service.MaxPendingCoverUploadBytes {
		s.renderError(w, r, http.StatusRequestEntityTooLarge, "Cover upload exceeds the 2 MiB size limit.")
		return
	}

	var editionID uint32
	if rawEd := strings.TrimSpace(r.FormValue("edition_id")); rawEd != "" {
		if parsed, err := strconv.ParseUint(rawEd, 10, 32); err == nil {
			editionID = uint32(parsed)
		}
	}
	note := strings.TrimSpace(r.FormValue("note"))

	if _, err := s.svc.SubmitPendingCover(user.ID, workID, editionID, raw, note); err != nil {
		switch {
		case errors.Is(err, service.ErrNotFound):
			s.renderError(w, r, http.StatusNotFound, "Book not found.")
			return
		case errors.Is(err, service.ErrCoverTooLarge):
			s.renderError(w, r, http.StatusRequestEntityTooLarge, "Cover upload exceeds the 2 MiB size limit.")
			return
		case errors.Is(err, store.ErrSubmissionLimit):
			s.setFlash(w, "err", "You have reached the open submission limit (50). Withdraw an older submission to upload a new cover.")
		case errors.Is(err, service.ErrInvalidCover):
			s.setFlash(w, "err", "Invalid cover image. Upload a JPEG or PNG between 32×32 and 4096×4096 pixels (max 2 MiB).")
		case errors.Is(err, service.ErrInvalid):
			s.setFlash(w, "err", "Invalid cover submission.")
		default:
			s.setFlash(w, "err", "Could not save cover upload right now.")
		}
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Cover uploaded! Only you can see this preview while it awaits review.")
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

func (s *Server) handleBookSubmissionWithdraw(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	workID, ok := parseUint32Path(r, "id")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Book not found.")
		return
	}
	subID, ok := parseUint32Path(r, "subID")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Submission not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("book:%d:sub:%d:withdraw", workID, subID)) {
		return
	}
	ownedForWork := false
	for _, sub := range s.svc.ListUserWorkSubmissions(user.ID, workID) {
		if sub.ID == subID {
			ownedForWork = true
			break
		}
	}
	if !ownedForWork {
		s.renderError(w, r, http.StatusNotFound, "Submission not found.")
		return
	}
	redirectURL := fmt.Sprintf("/book/%d", workID)
	if err := s.svc.WithdrawSubmission(user.ID, subID); err != nil {
		if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrForbidden) {
			s.renderError(w, r, http.StatusNotFound, "Submission not found.")
			return
		}
		s.setFlash(w, "err", "Could not withdraw submission.")
		http.Redirect(w, r, redirectURL, http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Submission withdrawn.")
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

// ---------- Add / Search ----------

type addHitView struct {
	WorkID      uint32
	WorkKey     string
	Title       string
	AuthorsText string
	YearText    string
	EditionID   uint32
	EditionKey  string
	ISBN        string
	HasRemoteEd bool
	InLibrary   bool
	StatusKey   string
	StatusLabel string
	CoverURL    string
	IsRemote    bool
	IsL2        bool
	PrefillURL  string
}

type manualBookForm struct {
	Title          string
	Subtitle       string
	Authors        string
	Contributors   string
	ISBN           string
	Year           string
	SeriesName     string
	SeriesPosition string
	Pages          string
	AudioMinutes   string
	Format         string
	Status         string
	Description    string
	L2WorkKey      string
}

type duplicateWarningView struct {
	WorkID       uint32
	Title        string
	AuthorsText  string
	YearText     string
	Reason       string
	ISBNConflict bool
}

type addPageData struct {
	pageBase
	AddCSRF       string
	Query         string
	IncludeRemote bool
	Hits          []addHitView
	SearchErr     string
	Formats       []optionItem
	Statuses      []optionItem
	Manual        manualBookForm
	DupWarning    *duplicateWarningView
}

var liveAddBufPool = sync.Pool{
	New: func() any {
		b := new(bytes.Buffer)
		b.Grow(16 << 10)
		return b
	},
}

func makeAddHitView(work model.Work, ed model.Edition, inLibrary bool, userStatus model.Status, hasRemoteEd bool) addHitView {
	yearText := formatYear(work.Year)
	isbn := ed.ISBN13
	if isbn == "" {
		isbn = ed.ISBN10
	}
	return addHitView{
		WorkID:      work.ID,
		WorkKey:     work.Key,
		Title:       work.Title,
		AuthorsText: strings.Join(work.Authors, ", "),
		YearText:    yearText,
		EditionID:   ed.ID,
		EditionKey:  ed.OpenLibraryKey,
		ISBN:        isbn,
		HasRemoteEd: hasRemoteEd,
		InLibrary:   inLibrary,
		StatusKey:   statusKey(userStatus),
		StatusLabel: statusLabel(userStatus),
		IsRemote:    work.ID == 0 || hasRemoteEd,
	}
}

func buildL2PrefillURL(workKey, editionKey, isbn, query string) string {
	vals := url.Values{}
	if workKey != "" {
		vals.Set("prefill_l2", workKey)
	}
	if editionKey != "" {
		vals.Set("prefill_ed", editionKey)
	}
	if isbn != "" {
		vals.Set("prefill_isbn", isbn)
	}
	if query != "" {
		vals.Set("q", query)
	}
	return "/add?" + vals.Encode() + "#manual-add"
}

func formatManualContributors(contribs []model.Contributor) string {
	if len(contribs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(contribs))
	for _, c := range contribs {
		if c.Role != "" {
			parts = append(parts, c.Name+" ("+c.Role+")")
		} else {
			parts = append(parts, c.Name)
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Server) handleAddGet(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	isLive := r.Header.Get("X-HB-Live") == "1"
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	// Include L3 remote Open Library HTTP only on explicit submit with remote=1.
	includeRemote := !isLive && q.Get("remote") == "1"

	var hits []addHitView
	var searchErr string
	if query != "" {
		if includeRemote {
			res, err := s.cat.SearchCombined(r.Context(), user.ID, query, catalog.SearchOptions{
				Limit:         24,
				IncludeRemote: true,
			})
			if err != nil {
				if errors.Is(err, catalog.ErrLibraryLoad) || errors.Is(err, store.ErrCorrupt) || errors.Is(err, os.ErrClosed) {
					s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
					return
				}
				searchErr = "Remote Open Library search had an error; showing available matches."
			}
			hits = s.toAddHitViews(res.Hits, isLive, false, query)
		} else {
			// L1-first local search; falls back to local L2 archive (zero network) on ISBN miss or <8 L1 hits.
			if isbn := model.ValidISBN(query); isbn != "" {
				if ed, found := s.st.FindEditionByISBN(isbn); found {
					if work, ok := s.st.GetWork(ed.WorkID); ok {
						var inLib bool
						var status model.Status
						if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
							if ub, ok := v.GetBook(work.ID); ok && ub.DeletedAt == 0 {
								inLib = true
								status = ub.Status
							}
							return nil
						}); err != nil {
							s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
							return
						}
						hit := makeAddHitView(work, ed, inLib, status, false)
						if isLive {
							hit.CoverURL = s.coverURLLocalOnly(ed)
						} else {
							hit.CoverURL = s.coverURL(ed)
						}
						hits = []addHitView{hit}
					}
				} else if s.cat.HasOLArchive() {
					res, err := s.cat.SearchCombined(r.Context(), user.ID, query, catalog.SearchOptions{
						Limit:     24,
						LocalOnly: true,
					})
					if err != nil {
						if errors.Is(err, catalog.ErrLibraryLoad) || errors.Is(err, store.ErrCorrupt) || errors.Is(err, os.ErrClosed) {
							s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
							return
						}
						searchErr = "Local archive search had an error; showing available matches."
					}
					hits = s.toAddHitViews(res.Hits, isLive, false, query)
				}
			} else {
				works := s.st.SearchWorks(query, 24)
				if s.cat.HasOLArchive() && len(works) < 8 {
					res, err := s.cat.SearchCombined(r.Context(), user.ID, query, catalog.SearchOptions{
						Limit:     24,
						LocalOnly: true,
					})
					if err != nil {
						if errors.Is(err, catalog.ErrLibraryLoad) || errors.Is(err, store.ErrCorrupt) || errors.Is(err, os.ErrClosed) {
							s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
							return
						}
						searchErr = "Local archive search had an error; showing available matches."
					}
					hits = s.toAddHitViews(res.Hits, isLive, false, query)
				} else if len(works) > 0 {
					// Read library membership without nesting catalogMu.RLock() inside slot.mu.RLock().
					var inLibArr [24]bool
					var statusArr [24]model.Status
					var inLib []bool
					var statuses []model.Status
					if len(works) <= len(inLibArr) {
						inLib = inLibArr[:len(works)]
						statuses = statusArr[:len(works)]
					} else {
						inLib = make([]bool, len(works))
						statuses = make([]model.Status, len(works))
					}
					if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
						for i, work := range works {
							if ub, found := v.GetBook(work.ID); found && ub.DeletedAt == 0 {
								inLib[i] = true
								statuses[i] = ub.Status
							}
						}
						return nil
					}); err != nil {
						s.renderError(w, r, http.StatusInternalServerError, "Unable to load library.")
						return
					}
					hits = make([]addHitView, len(works))
					for i, work := range works {
						formEd, _ := s.defaultWorkEdition(work.ID)
						coverEd, _ := s.bestWorkCoverEdition(work.ID)
						hits[i] = makeAddHitView(work, formEd, inLib[i], statuses[i], false)
						if isLive {
							hits[i].CoverURL = s.coverURLLocalOnly(coverEd)
						} else {
							hits[i].CoverURL = s.coverURL(coverEd)
						}
					}
				}
			}
		}
	}

	addCSRF := service.SignCSRF(sess.CSRFSecret, "add")
	if isLive {
		liveData := struct {
			AddCSRF   string
			Query     string
			Hits      []addHitView
			SearchErr string
		}{
			AddCSRF:   addCSRF,
			Query:     query,
			Hits:      hits,
			SearchErr: searchErr,
		}
		buf := liveAddBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		defer func() {
			buf.Reset()
			if buf.Cap() <= 256<<10 {
				liveAddBufPool.Put(buf)
			}
		}()
		if err := s.pages["add.html"].ExecuteTemplate(buf, "add_results", liveData); err != nil {
			http.Error(w, "template render error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
		return
	}

	var manualForm manualBookForm
	if prefillL2 := model.NormalizeOLWorkKey(q.Get("prefill_l2")); prefillL2 != "" && s.cat.HasOLArchive() {
		prefillEd := strings.TrimSpace(q.Get("prefill_ed"))
		prefillISBN := strings.TrimSpace(q.Get("prefill_isbn"))
		if lw, led, lmeta, found, err := s.cat.LookupL2Work(prefillL2, prefillEd, prefillISBN); err == nil && found {
			var yearStr string
			if lw.Year != 0 {
				yearStr = strconv.Itoa(int(lw.Year))
			}
			var pagesStr string
			pages := led.PageCount
			if pages == 0 && led.Format != model.FormatAudiobook {
				pages = lw.MedianPages
			}
			if pages > 0 {
				pagesStr = strconv.FormatUint(uint64(pages), 10)
			}
			manualForm = manualBookForm{
				Title:          lw.Title,
				Subtitle:       lmeta.Subtitle,
				Authors:        strings.Join(lw.Authors, ", "),
				Contributors:   formatManualContributors(led.Contributors),
				ISBN:           firstNonEmpty(led.ISBN13, led.ISBN10),
				Year:           yearStr,
				SeriesName:     lmeta.SeriesName,
				SeriesPosition: lmeta.SeriesPosition,
				Pages:          pagesStr,
				Format:         formatKey(led.Format),
				Status:         "tbr",
				Description:    lmeta.Description,
				L2WorkKey:      lw.Key,
			}
		}
	}

	data := addPageData{
		pageBase:      s.baseData(w, r, "Add Books — HashBooks", "add", &user, &sess, "logout", "add_manual"),
		AddCSRF:       addCSRF,
		Query:         query,
		IncludeRemote: includeRemote,
		Hits:          hits,
		SearchErr:     searchErr,
		Formats:       allFormatOptions,
		Statuses:      allStatusOptions,
		Manual:        manualForm,
	}
	s.render(w, "add.html", http.StatusOK, data)
}

func (s *Server) toAddHitViews(raw []catalog.SearchHit, localOnly, editionsResolved bool, query string) []addHitView {
	out := make([]addHitView, 0, len(raw))
	for _, h := range raw {
		hasRemoteEd := h.Work.ID != 0 && h.Edition.ID == 0 &&
			(h.Edition.OpenLibraryKey != "" || h.Edition.ISBN13 != "" || h.Edition.ISBN10 != "")
		ed := h.Edition
		var coverURL string
		if h.Work.ID != 0 {
			coverEd := ed
			if !hasRemoteEd && ed.ID == 0 && !editionsResolved {
				if defEd, ok := s.defaultWorkEdition(h.Work.ID); ok {
					ed = defEd
				}
				if best, ok := s.bestWorkCoverEdition(h.Work.ID); ok {
					coverEd = best
				}
			} else if hasRemoteEd {
				if best, ok := s.bestWorkCoverEdition(h.Work.ID); ok {
					coverEd = best
				}
			}
			if localOnly {
				coverURL = s.coverURLLocalOnly(coverEd)
			} else {
				coverURL = s.coverURL(coverEd)
			}
		}
		v := makeAddHitView(h.Work, ed, h.InLibrary, h.UserStatus, hasRemoteEd)
		v.CoverURL = coverURL
		if h.Work.ID == 0 && h.FromArchive && v.WorkKey != "" {
			v.IsL2 = true
			v.PrefillURL = buildL2PrefillURL(v.WorkKey, v.EditionKey, v.ISBN, query)
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) handleAddPost(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "add") {
		return
	}
	status := model.StatusTBR
	if parsed, valid := parseStatus(r.FormValue("status")); valid {
		status = parsed
	}
	var workID, editionID uint32
	if raw := strings.TrimSpace(r.FormValue("work_id")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			s.setFlash(w, "err", "Invalid work identifier.")
			http.Redirect(w, r, "/add", http.StatusSeeOther)
			return
		}
		workID = uint32(v)
	}
	if raw := strings.TrimSpace(r.FormValue("edition_id")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 32)
		if err == nil {
			editionID = uint32(v)
		}
	}
	workKey := strings.TrimSpace(r.FormValue("work_key"))
	editionKey := strings.TrimSpace(r.FormValue("edition_key"))
	isbn := strings.TrimSpace(r.FormValue("isbn"))

	if workID != 0 && editionID == 0 && (workKey != "" || editionKey != "" || isbn != "") {
		targetWork, ok := s.st.GetWorkForUser(workID, user.ID)
		if !ok {
			s.setFlash(w, "err", "Book not found.")
			http.Redirect(w, r, "/add", http.StatusSeeOther)
			return
		}
		// Validate any supplied work_key against targetWork BEFORE any lookup or write.
		if workKey != "" {
			normWK := model.NormalizeOLWorkKey(workKey)
			if normWK == "" {
				s.setFlash(w, "err", "Invalid Open Library work key.")
				http.Redirect(w, r, "/add", http.StatusSeeOther)
				return
			}
			if resolvedID, found := s.svc.ResolveWorkByKey(normWK); !found || resolvedID != targetWork.ID {
				s.setFlash(w, "err", "Open Library edition belongs to a different work.")
				http.Redirect(w, r, "/add", http.StatusSeeOther)
				return
			}
		}
		if editionKey != "" || isbn != "" {
			// Check if a matching edition already exists for this user on targetWork.
			normEdKey := model.NormalizeOLEditionKey(editionKey)
			cleanISBN := model.ValidISBN(isbn)
			for _, existing := range s.st.ListEditionsForUser(targetWork.ID, user.ID) {
				if (normEdKey != "" && existing.OpenLibraryKey == normEdKey) ||
					(cleanISBN != "" && (existing.ISBN13 == cleanISBN || existing.ISBN10 == cleanISBN)) {
					editionID = existing.ID
					break
				}
			}
			if editionID == 0 {
				// Strictly read-only lookup; validate parent work BEFORE creating any user-local EditionDelta.
				lw, led, _, err := s.cat.LookupRemoteBookReadOnly(r.Context(), workKey, editionKey, isbn)
				if err != nil {
					s.setFlash(w, "err", "Could not fetch edition details from Open Library.")
					http.Redirect(w, r, "/add", http.StatusSeeOther)
					return
				}
				if lw.Key != "" {
					if resolvedID, found := s.svc.ResolveWorkByKey(lw.Key); !found || resolvedID != targetWork.ID {
						s.setFlash(w, "err", "Open Library edition belongs to a different work.")
						http.Redirect(w, r, "/add", http.StatusSeeOther)
						return
					}
				}
				if led.OpenLibraryKey != "" || led.ISBN13 != "" || led.ISBN10 != "" || led.Format != model.FormatUnknown {
					createdEd, err := s.svc.CreateUserEdition(user.ID, targetWork.ID, service.CreateUserEditionInput{
						Title:          led.Title,
						Format:         led.Format,
						ISBN13:         led.ISBN13,
						ISBN10:         led.ISBN10,
						ASIN:           led.ASIN,
						OpenLibraryKey: led.OpenLibraryKey,
						PageCount:      led.PageCount,
						AudioSeconds:   led.AudioSeconds,
						Publisher:      led.Publisher,
						PublishYear:    led.PublishYear,
						Abridged:       led.Abridged,
						Language:       led.Language,
						Contributors:   led.Contributors,
					})
					if err != nil {
						s.setFlash(w, "err", "Could not save edition details.")
						http.Redirect(w, r, "/add", http.StatusSeeOther)
						return
					}
					editionID = createdEd.ID
				} else if defEd, ok := s.defaultWorkEditionForUser(targetWork.ID, user.ID); ok {
					editionID = defEd.ID
				}
			}
		}
	} else if workID == 0 && (workKey != "" || editionKey != "" || isbn != "") {
		if workKey != "" {
			if resolvedID, found := s.svc.ResolveWorkByKey(workKey); found {
				workID = resolvedID
			}
		}
		if workID == 0 && isbn != "" {
			if cleanISBN := model.ValidISBN(isbn); cleanISBN != "" {
				if ed, found := s.st.FindEditionByISBN(cleanISBN); found {
					workID = ed.WorkID
					editionID = ed.ID
				}
			}
		}
		if workID == 0 {
			// L2 archive or remote OL hits NEVER mutate global L1: resolve read-only
			// and create a strictly private user-local work + SubmissionNewWork.
			lw, led, lmeta, err := s.cat.LookupRemoteBookReadOnly(r.Context(), workKey, editionKey, isbn)
			if err != nil {
				s.setFlash(w, "err", "Could not fetch book details from Open Library.")
				http.Redirect(w, r, "/add", http.StatusSeeOther)
				return
			}
			pages := led.PageCount
			if pages == 0 && led.Format != model.FormatAudiobook {
				pages = lw.MedianPages
			}
			created, err := s.svc.CreateUserWorkAndAdd(user.ID, service.CreateUserWorkAndAddInput{
				Title:          lw.Title,
				Subtitle:       lmeta.Subtitle,
				Authors:        lw.Authors,
				Contributors:   led.Contributors,
				ISBN13:         led.ISBN13,
				ISBN10:         led.ISBN10,
				Year:           lw.Year,
				SeriesName:     lmeta.SeriesName,
				SeriesPosition: lmeta.SeriesPosition,
				PageCount:      pages,
				AudioSeconds:   led.AudioSeconds,
				Format:         led.Format,
				Publisher:      led.Publisher,
				Language:       led.Language,
				Description:    lmeta.Description,
				Subjects:       lmeta.Subjects,
				Status:         status,
				L2WorkKey:      firstNonEmpty(lw.Key, workKey),
				Source:         "web_add_post",
			})
			if err != nil {
				s.setFlash(w, "err", "Could not add book to your shelf.")
				http.Redirect(w, r, "/add", http.StatusSeeOther)
				return
			}
			s.setFlash(w, "msg", "Added to your shelf.")
			http.Redirect(w, r, fmt.Sprintf("/book/%d", created.Work.ID), http.StatusSeeOther)
			return
		}
	}
	if workID == 0 {
		s.setFlash(w, "err", "Missing book identifier.")
		http.Redirect(w, r, "/add", http.StatusSeeOther)
		return
	}
	if _, err := s.svc.AddBook(user.ID, service.AddBookInput{
		WorkID:    workID,
		EditionID: editionID,
		Status:    status,
	}); err != nil {
		s.setFlash(w, "err", "Could not add book to your shelf.")
		http.Redirect(w, r, "/add", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Added to your shelf.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", workID), http.StatusSeeOther)
}

func parseManualContributors(raw string) []model.Contributor {
	var out []model.Contributor
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	}) {
		s := model.NormalizeWhitespace(part)
		if s == "" {
			continue
		}
		name, role := s, "Contributor"
		if open := strings.LastIndex(s, "("); open > 0 && strings.HasSuffix(s, ")") {
			candName := model.NormalizeWhitespace(s[:open])
			candRole := model.NormalizeWhitespace(s[open+1 : len(s)-1])
			if candName != "" && candRole != "" {
				name, role = candName, candRole
			}
		} else if colon := strings.Index(s, ":"); colon > 0 {
			candName := model.NormalizeWhitespace(s[:colon])
			candRole := model.NormalizeWhitespace(s[colon+1:])
			if candName != "" && candRole != "" {
				name, role = candName, candRole
			}
		}
		c := model.Contributor{Name: name, Role: role}
		if c.Validate() == nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) findISBNConflict(isbn13, isbn10 string) *duplicateWarningView {
	for _, isbn := range []string{isbn13, isbn10} {
		if isbn == "" {
			continue
		}
		if ed, found := s.st.FindEditionByISBN(isbn); found {
			if w, ok := s.st.GetWork(ed.WorkID); ok {
				return &duplicateWarningView{
					WorkID:       w.ID,
					Title:        w.Title,
					AuthorsText:  strings.Join(w.Authors, ", "),
					YearText:     formatYear(w.Year),
					Reason:       "matching ISBN " + isbn,
					ISBNConflict: true,
				}
			}
		}
	}
	return nil
}

func (s *Server) findManualDuplicate(title string, authors []string) *duplicateWarningView {
	normTitle := strings.ToLower(model.NormalizeWhitespace(title))
	normAuthors := make(map[string]bool, len(authors))
	for _, a := range authors {
		if na := strings.ToLower(model.NormalizeWhitespace(a)); na != "" {
			normAuthors[na] = true
		}
	}
	for _, w := range s.st.SearchWorks(title, 12) {
		if strings.ToLower(model.NormalizeWhitespace(w.Title)) != normTitle {
			continue
		}
		if len(normAuthors) > 0 {
			matched := false
			for _, wa := range w.Authors {
				if normAuthors[strings.ToLower(model.NormalizeWhitespace(wa))] {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		return &duplicateWarningView{
			WorkID:      w.ID,
			Title:       w.Title,
			AuthorsText: strings.Join(w.Authors, ", "),
			YearText:    formatYear(w.Year),
			Reason: "matching title" + func() string {
				if len(normAuthors) > 0 {
					return " and author"
				}
				return ""
			}(),
		}
	}
	return nil
}

func (s *Server) renderAddManualError(w http.ResponseWriter, r *http.Request, user model.User, sess model.Session, form manualBookForm, errMsg string) {
	pb := s.baseData(w, r, "Add Books — HashBooks", "add", &user, &sess, "logout", "add_manual")
	pb.FlashErr = errMsg
	data := addPageData{
		pageBase: pb,
		AddCSRF:  service.SignCSRF(sess.CSRFSecret, "add"),
		Formats:  allFormatOptions,
		Statuses: allStatusOptions,
		Manual:   form,
	}
	s.render(w, "add.html", http.StatusBadRequest, data)
}

func (s *Server) handleAddManual(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "add_manual") {
		return
	}
	form := manualBookForm{
		Title:          model.NormalizeWhitespace(r.FormValue("title")),
		Subtitle:       model.NormalizeWhitespace(r.FormValue("subtitle")),
		Authors:        strings.TrimSpace(r.FormValue("authors")),
		Contributors:   strings.TrimSpace(r.FormValue("contributors")),
		ISBN:           strings.TrimSpace(r.FormValue("isbn")),
		Year:           strings.TrimSpace(r.FormValue("year")),
		SeriesName:     model.NormalizeWhitespace(r.FormValue("series_name")),
		SeriesPosition: model.NormalizeWhitespace(r.FormValue("series_position")),
		Pages:          strings.TrimSpace(r.FormValue("pages")),
		AudioMinutes:   strings.TrimSpace(r.FormValue("audio_minutes")),
		Format:         strings.TrimSpace(r.FormValue("format")),
		Status:         strings.TrimSpace(r.FormValue("status")),
		Description:    strings.TrimSpace(r.FormValue("description")),
		L2WorkKey:      model.NormalizeOLWorkKey(r.FormValue("l2_work_key")),
	}
	title := form.Title
	if title == "" {
		s.renderAddManualError(w, r, user, sess, form, "Book title is required.")
		return
	}
	var authors []string
	for _, a := range strings.Split(form.Authors, ",") {
		if clean := model.NormalizeWhitespace(a); clean != "" {
			authors = append(authors, clean)
		}
	}
	contributors := parseManualContributors(form.Contributors)
	year, errMsg := parseOptionalYearInput(form.Year, false)
	if errMsg != "" {
		s.renderAddManualError(w, r, user, sess, form, errMsg)
		return
	}
	pages, errMsg := parseOptionalPagesInput(form.Pages)
	if errMsg != "" {
		s.renderAddManualError(w, r, user, sess, form, errMsg)
		return
	}
	audioSecs, errMsg := parseOptionalAudioDurationInput("", form.AudioMinutes)
	if errMsg != "" {
		s.renderAddManualError(w, r, user, sess, form, errMsg)
		return
	}
	format, errMsg := parseOptionalFormatInput(form.Format)
	if errMsg != "" {
		s.renderAddManualError(w, r, user, sess, form, errMsg)
		return
	}
	status := model.StatusTBR
	if form.Status != "" {
		parsed, valid := parseStatus(form.Status)
		if !valid {
			s.renderAddManualError(w, r, user, sess, form, "Invalid reading status.")
			return
		}
		status = parsed
	}
	isbn13, isbn10, errMsg := parseOptionalISBNInput(form.ISBN)
	if errMsg != "" {
		s.renderAddManualError(w, r, user, sess, form, errMsg)
		return
	}

	// ISBN uniqueness against global L1 is checked unconditionally (even with
	// allow_duplicate=1) before creating any user-local work so users can jump
	// straight to the shared catalog entry instead of creating duplicates.
	if conflict := s.findISBNConflict(isbn13, isbn10); conflict != nil {
		data := addPageData{
			pageBase:   s.baseData(w, r, "Add Books — HashBooks", "add", &user, &sess, "logout", "add_manual"),
			AddCSRF:    service.SignCSRF(sess.CSRFSecret, "add"),
			Formats:    allFormatOptions,
			Statuses:   allStatusOptions,
			Manual:     form,
			DupWarning: conflict,
		}
		s.render(w, "add.html", http.StatusOK, data)
		return
	}

	if r.FormValue("allow_duplicate") != "1" {
		if dup := s.findManualDuplicate(title, authors); dup != nil {
			data := addPageData{
				pageBase:   s.baseData(w, r, "Add Books — HashBooks", "add", &user, &sess, "logout", "add_manual"),
				AddCSRF:    service.SignCSRF(sess.CSRFSecret, "add"),
				Formats:    allFormatOptions,
				Statuses:   allStatusOptions,
				Manual:     form,
				DupWarning: dup,
			}
			s.render(w, "add.html", http.StatusOK, data)
			return
		}
	}

	source := "web_manual"
	if form.L2WorkKey != "" {
		source = "web_l2_prefill"
	}
	created, err := s.svc.CreateUserWorkAndAdd(user.ID, service.CreateUserWorkAndAddInput{
		Title:          title,
		Subtitle:       form.Subtitle,
		Authors:        authors,
		Contributors:   contributors,
		ISBN13:         isbn13,
		ISBN10:         isbn10,
		Year:           year,
		SeriesName:     form.SeriesName,
		SeriesPosition: form.SeriesPosition,
		PageCount:      pages,
		AudioSeconds:   audioSecs,
		Format:         format,
		Description:    form.Description,
		Status:         status,
		L2WorkKey:      form.L2WorkKey,
		Source:         source,
	})
	if err != nil {
		s.setFlash(w, "err", "Could not save manual book.")
		http.Redirect(w, r, "/add", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Book added to your shelf.")
	http.Redirect(w, r, fmt.Sprintf("/book/%d", created.Work.ID), http.StatusSeeOther)
}

// ---------- Import & Review Queue ----------

type importJobView struct {
	model.ImportJob
	SourceLabel string
	StatusLabel string
}

func importSourceLabel(src model.ImportSource) string {
	switch src {
	case model.ImportGoodreadsCSV:
		return "Goodreads CSV"
	case model.ImportStoryGraphCSV:
		return "StoryGraph CSV"
	default:
		return "CSV"
	}
}

func importJobStatusLabel(st model.ImportJobStatus) string {
	switch st {
	case model.ImportPending:
		return "Pending"
	case model.ImportRunning:
		return "Running"
	case model.ImportNeedsReview:
		return "Needs Review"
	case model.ImportCompleted:
		return "Completed"
	case model.ImportFailed:
		return "Failed"
	default:
		return "Unknown"
	}
}

func (s *Server) handleImportGet(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	var jobs []importJobView
	if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			jobs = append(jobs, importJobView{
				ImportJob:   j,
				SourceLabel: importSourceLabel(j.Source),
				StatusLabel: importJobStatusLabel(j.Status),
			})
			return true
		})
		return nil
	}); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load import jobs.")
		return
	}
	slices.Reverse(jobs)
	data := struct {
		pageBase
		Jobs []importJobView
	}{
		pageBase: s.baseData(w, r, "Import Library — HashBooks", "import", &user, &sess, "logout", "import"),
		Jobs:     jobs,
	}
	s.render(w, "import.html", http.StatusOK, data)
}

func (s *Server) handleImportPost(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many import requests. Please wait a moment.")
		return
	}
	if !s.requireCSRF(w, r, sess, "import") {
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		s.setFlash(w, "err", "Choose a Goodreads or StoryGraph CSV file to import.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}
	defer func() { _ = file.Close() }()

	const maxCSVBytes = 25 << 20
	var source model.ImportSource
	switch strings.ToLower(strings.TrimSpace(r.FormValue("source"))) {
	case "goodreads":
		source = model.ImportGoodreadsCSV
	case "storygraph":
		source = model.ImportStoryGraphCSV
	}

	detected, err := s.cat.ValidateImportCSV(source, file)
	if err != nil {
		s.setFlash(w, "err", "Unrecognized or invalid CSV header. Please upload a Goodreads or StoryGraph CSV export.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		s.setFlash(w, "err", "Could not read uploaded CSV file.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}

	if existingID, reserved := s.imports.tryReserveUser(user.ID); !reserved {
		if existingID != 0 {
			s.setFlash(w, "err", fmt.Sprintf("You already have an import in progress (#%d).", existingID))
			http.Redirect(w, r, fmt.Sprintf("/import/%d", existingID), http.StatusSeeOther)
			return
		}
		s.setFlash(w, "err", "An import is already being queued. Please try again in a moment.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}

	job, err := s.st.PutImportJob(user.ID, model.ImportJob{
		UserID:    user.ID,
		Source:    detected,
		Status:    model.ImportPending,
		CreatedAt: s.now().Unix(),
	})
	if err != nil {
		s.imports.releaseUser(user.ID, 0)
		s.setFlash(w, "err", "Could not create import job.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}

	// Track the job ID BEFORE staging/releasing the reservation so a concurrent
	// CancelAndPurgeUser waiting on userReserving observes and cleans up any files.
	s.imports.recordSeenJob(user.ID, job.ID)

	csvPath, err := s.imports.stageCSVFromReader(job.ID, file, maxCSVBytes)
	if err != nil {
		if cleanupErr := s.imports.removeJobFiles(job.ID, ""); cleanupErr == nil {
			s.imports.forgetSeenJob(user.ID, job.ID)
		}
		s.imports.releaseUser(user.ID, 0)
		errMsg := "Could not stage uploaded CSV file."
		if errors.Is(err, errCSVTooLarge) {
			errMsg = "CSV file exceeds the 25 MiB limit."
		}
		job.Status = model.ImportFailed
		job.ErrorText = errMsg
		job.CompletedAt = s.now().Unix()
		_, _ = s.st.PutImportJob(user.ID, job)
		s.setFlash(w, "err", errMsg)
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}

	if err := s.imports.enqueueReserved(importTask{
		userID:  user.ID,
		jobID:   job.ID,
		csvPath: csvPath,
	}); err != nil {
		_ = s.abortRejectedImport(user.ID, job, csvPath)
		s.setFlash(w, "err", "Import queue is busy right now. Please try again shortly.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}

	s.setFlash(w, "msg", "Import queued! This page refreshes automatically until complete.")
	http.Redirect(w, r, fmt.Sprintf("/import/%d", job.ID), http.StatusSeeOther)
}

func (s *Server) abortRejectedImport(userID uint32, job model.ImportJob, csvPath string) error {
	job.Status = model.ImportFailed
	job.ErrorText = "Import queue is full; please try again shortly."
	job.CompletedAt = s.now().Unix()
	_, putErr := s.st.PutImportJob(userID, job)
	var cleanupErr error
	if s.imports != nil {
		cleanupErr = s.imports.removeJobFiles(job.ID, csvPath)
		if cleanupErr == nil {
			s.imports.forgetSeenJob(userID, job.ID)
		}
	} else if csvPath != "" {
		if err := os.Remove(csvPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = err
		}
	}
	return errors.Join(putErr, cleanupErr)
}

type localReviewCandidateView struct {
	Work         model.Work
	EditionCount int
	KeyLabel     string
}

type importRowView struct {
	model.ImportRow
	StatusLabel      string
	Candidates       []localReviewCandidateView
	LookupDone       bool
	LookupErr        string
	LookupQuery      string
	RemoteCandidates []catalog.SearchHit
}

const maxImportLookupQueryBytes = 200

func (s *Server) handleImportDetail(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	jobID, ok := parseUint32Path(r, "jobID")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Import job not found.")
		return
	}
	var lookupRow uint32
	if raw := strings.TrimSpace(r.URL.Query().Get("lookup")); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 32); err == nil {
			lookupRow = uint32(v)
		}
	}
	lookupQuery := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(lookupQuery) > maxImportLookupQueryBytes {
		cut := maxImportLookupQueryBytes
		for cut > 0 && !utf8.RuneStart(lookupQuery[cut]) {
			cut--
		}
		lookupQuery = strings.TrimSpace(lookupQuery[:cut])
	}
	var job model.ImportJob
	var reviewRows []importRowView
	if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
				return false
			}
			return true
		})
		if job.ID == 0 || job.Status == model.ImportPending || job.Status == model.ImportRunning {
			return nil
		}
		v.ImportRows(jobID, func(row model.ImportRow) bool {
			if row.Status == model.ImportRowAmbiguous || row.Status == model.ImportRowUnmatched || row.Status == model.ImportRowPending {
				label := "Unmatched"
				switch row.Status {
				case model.ImportRowAmbiguous:
					label = "Ambiguous"
				case model.ImportRowPending:
					label = "Pending"
				}
				reviewRows = append(reviewRows, importRowView{
					ImportRow:   row,
					StatusLabel: label,
					LookupQuery: row.RawTitle,
				})
			}
			return true
		})
		return nil
	}); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load import job.")
		return
	}
	if job.ID == 0 {
		s.renderError(w, r, http.StatusNotFound, "Import job not found.")
		return
	}
	isPending := job.Status == model.ImportPending
	isRunning := job.Status == model.ImportRunning
	var queuePos int
	var live importLiveState
	if isPending || isRunning {
		queuePos, live = s.imports.status(job.ID)
		if live.Running {
			isPending = false
			isRunning = true
		}
	}
	if !isPending && !isRunning {
		editionCounts := make(map[uint32]int)
		for i := range reviewRows {
			if reviewRows[i].RawTitle != "" {
				works := s.cat.FindLocalReviewCandidates(reviewRows[i].RawTitle, reviewRows[i].RawAuthor, 5)
				if len(works) > 0 {
					cands := make([]localReviewCandidateView, len(works))
					s.st.ViewCatalog(func(cv store.CatalogView) {
						for j, w := range works {
							edCount, ok := editionCounts[w.ID]
							if !ok {
								edCount = len(cv.ListEditions(w.ID))
								editionCounts[w.ID] = edCount
							}
							cands[j] = localReviewCandidateView{
								Work:         w,
								EditionCount: edCount,
								KeyLabel:     strings.TrimPrefix(w.Key, "/works/"),
							}
						}
					})
					reviewRows[i].Candidates = cands
				}
			}
			if lookupRow != 0 && reviewRows[i].RowIndex == lookupRow {
				overrideQuery := ""
				if lookupQuery != "" {
					overrideQuery = lookupQuery
					reviewRows[i].LookupQuery = lookupQuery
				}
				hits, err := s.cat.FindRemoteCandidatesWithQuery(r.Context(), reviewRows[i].RawTitle, reviewRows[i].RawAuthor, reviewRows[i].RawISBN, overrideQuery, 5)
				reviewRows[i].LookupDone = true
				if err != nil {
					reviewRows[i].LookupErr = "Could not look up candidates on Open Library right now."
				} else {
					if s.remoteCoversDisabled() && len(hits) > 0 {
						filtered := make([]catalog.SearchHit, len(hits))
						copy(filtered, hits)
						for j := range filtered {
							if !s.previewCoverAvailable(filtered[j].Edition.OpenLibraryCoverID) {
								filtered[j].Edition.OpenLibraryCoverID = 0
							}
						}
						hits = filtered
					}
					reviewRows[i].RemoteCandidates = hits
				}
			}
		}
	}
	resolveAction := fmt.Sprintf("import:%d:resolve", job.ID)
	rematchAction := fmt.Sprintf("import:%d:rematch", job.ID)
	pb := s.baseData(w, r, fmt.Sprintf("Import #%d — HashBooks", job.ID), "import", &user, &sess, "logout", resolveAction, rematchAction)
	if isPending || isRunning {
		pb.RefreshSec = 2
	}
	data := struct {
		pageBase
		Job               importJobView
		SkippedLegacyCols []string
		ReviewRows        []importRowView
		ResolveCSRF       string
		RematchCSRF       string
		IsPending         bool
		IsRunning         bool
		QueuePos          int
		Live              importLiveState
	}{
		pageBase: pb,
		Job: importJobView{
			ImportJob:   job,
			SourceLabel: importSourceLabel(job.Source),
			StatusLabel: importJobStatusLabel(job.Status),
		},
		SkippedLegacyCols: skippedLegacyColNames(job.SkippedLegacyCols),
		ReviewRows:        reviewRows,
		IsPending:         isPending,
		IsRunning:         isRunning,
		QueuePos:          queuePos,
		Live:              live,
	}
	data.ResolveCSRF = data.CSRF[resolveAction]
	data.RematchCSRF = data.CSRF[rematchAction]
	s.render(w, "import_detail.html", http.StatusOK, data)
}

func (s *Server) handleImportRematch(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	jobID, ok := parseUint32Path(r, "jobID")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Import job not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("import:%d:rematch", jobID)) {
		return
	}
	var job model.ImportJob
	var found bool
	var unresolvedTotal uint32
	if err := s.st.ViewLibrary(user.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
				found = true
				return false
			}
			return true
		})
		if !found {
			return nil
		}
		v.ImportRows(jobID, func(row model.ImportRow) bool {
			if row.Status == model.ImportRowUnmatched || row.Status == model.ImportRowAmbiguous || row.Status == model.ImportRowPending {
				unresolvedTotal++
			}
			return true
		})
		return nil
	}); err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load import job.")
		return
	}
	if !found {
		s.renderError(w, r, http.StatusNotFound, "Import job not found.")
		return
	}
	if job.Status == model.ImportFailed {
		s.setFlash(w, "err", "Incomplete failed imports cannot be re-matched; please re-upload the CSV.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	if job.Status == model.ImportCompleted {
		s.setFlash(w, "msg", "This import is already completed.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	if job.Status == model.ImportPending || job.Status == model.ImportRunning {
		s.setFlash(w, "msg", "This import is already queued or running.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	if existingID, reserved := s.imports.tryReserveUser(user.ID); !reserved {
		if existingID != 0 {
			s.setFlash(w, "err", fmt.Sprintf("You already have an import in progress (#%d).", existingID))
			http.Redirect(w, r, fmt.Sprintf("/import/%d", existingID), http.StatusSeeOther)
			return
		}
		s.setFlash(w, "err", "An import is already being queued. Please try again in a moment.")
		http.Redirect(w, r, "/import", http.StatusSeeOther)
		return
	}
	prevStatus := job.Status
	prevErr := job.ErrorText
	job.Status = model.ImportPending
	job.ErrorText = ""
	if _, err := s.st.PutImportJob(user.ID, job); err != nil {
		s.imports.releaseUser(user.ID, 0)
		s.setFlash(w, "err", "Could not queue re-match job.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	if err := s.imports.enqueueReserved(importTask{
		userID:          user.ID,
		jobID:           jobID,
		rematch:         true,
		unresolvedTotal: unresolvedTotal,
	}); err != nil {
		job.Status = prevStatus
		job.ErrorText = prevErr
		_, _ = s.st.PutImportJob(user.ID, job)
		s.setFlash(w, "err", "Import queue is busy right now. Please try again shortly.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Re-match queued! This page refreshes automatically until complete.")
	http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
}

func (s *Server) handleImportResolve(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	jobID, ok := parseUint32Path(r, "jobID")
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Import job not found.")
		return
	}
	if !s.requireCSRF(w, r, sess, fmt.Sprintf("import:%d:resolve", jobID)) {
		return
	}
	rowIdx64, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("row_index")), 10, 32)
	if err != nil || rowIdx64 == 0 {
		s.setFlash(w, "err", "Invalid import row.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	var action catalog.ResolveAction
	switch r.FormValue("action") {
	case "pick_work":
		workKey := strings.TrimSpace(r.FormValue("work_key"))
		editionKey := strings.TrimSpace(r.FormValue("edition_key"))
		if workKey != "" || editionKey != "" {
			action = catalog.ResolveAction{
				Kind:       catalog.ResolvePickWork,
				WorkKey:    workKey,
				EditionKey: editionKey,
			}
		} else {
			wID, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("work_id")), 10, 32)
			if err != nil || wID == 0 {
				s.setFlash(w, "err", "Select a valid work to match.")
				http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
				return
			}
			action = catalog.ResolveAction{Kind: catalog.ResolvePickWork, WorkID: uint32(wID)}
		}
	case "create_local":
		action = catalog.ResolveAction{Kind: catalog.ResolveCreateLocal}
	case "skip":
		action = catalog.ResolveAction{Kind: catalog.ResolveSkip}
	default:
		s.setFlash(w, "err", "Unknown resolution action.")
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	if err := s.cat.ResolveImportRow(r.Context(), user.ID, jobID, uint32(rowIdx64), action); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderError(w, r, http.StatusNotFound, "Import job or row not found.")
			return
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			s.setFlash(w, "err", "Open Library timed out. Please try again.")
		case errors.Is(err, store.ErrConflict):
			s.setFlash(w, "err", "That book conflicts with an existing catalog entry.")
		default:
			s.setFlash(w, "err", "Could not resolve import row.")
		}
		http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Import row resolved.")
	http.Redirect(w, r, fmt.Sprintf("/import/%d", jobID), http.StatusSeeOther)
}

// ---------- Stats ----------

type facetCount struct {
	Key   string
	Label string
	Count uint32
}

type ratingBucket struct {
	Label string
	Count uint32
	Pct   int
}

type statsFilterLink struct {
	Label  string
	Href   string
	Active bool
}

type statsFilterMenu struct {
	Label       string
	ActiveLabel string
	Active      bool
	Links       []statsFilterLink
}

func appendStatsQueryParam(b *strings.Builder, sep byte, key, val string) byte {
	if val == "" {
		return sep
	}
	b.WriteByte(sep)
	b.WriteString(key)
	b.WriteByte('=')
	b.WriteString(url.QueryEscape(val))
	return '&'
}

type profileAxisRow struct {
	Label     string
	ExtAKey   string
	ExtALabel string
	ExtACount uint32
	ExtBKey   string
	ExtBLabel string
	ExtBCount uint32
	Unknown   uint32
}

type statsQueryParams struct {
	Year           string
	Format         string
	Genre          string
	GenreExclude   string
	Tone           string
	ToneExclude    string
	Profile        string
	ProfileExclude string
	Shelf          string
	Unclassified   string
	UnknownTone    string
	UnknownGenre   string
	UnknownKind    string
}

func buildStatsHref(p statsQueryParams) string {
	if p == (statsQueryParams{}) {
		return "/stats"
	}
	var b strings.Builder
	b.Grow(96)
	b.WriteString("/stats")
	sep := byte('?')
	sep = appendStatsQueryParam(&b, sep, "format", p.Format)
	sep = appendStatsQueryParam(&b, sep, "genre", p.Genre)
	sep = appendStatsQueryParam(&b, sep, "genre_exclude", p.GenreExclude)
	sep = appendStatsQueryParam(&b, sep, "profile", p.Profile)
	sep = appendStatsQueryParam(&b, sep, "profile_exclude", p.ProfileExclude)
	sep = appendStatsQueryParam(&b, sep, "shelf", p.Shelf)
	sep = appendStatsQueryParam(&b, sep, "tone", p.Tone)
	sep = appendStatsQueryParam(&b, sep, "tone_exclude", p.ToneExclude)
	sep = appendStatsQueryParam(&b, sep, "unclassified", p.Unclassified)
	sep = appendStatsQueryParam(&b, sep, "unknown_genre", p.UnknownGenre)
	sep = appendStatsQueryParam(&b, sep, "unknown_kind", p.UnknownKind)
	sep = appendStatsQueryParam(&b, sep, "unknown_tone", p.UnknownTone)
	_ = appendStatsQueryParam(&b, sep, "year", p.Year)
	return b.String()
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter := service.StatsFilter{ShelfSlot: -1}
	var statsParams statsQueryParams
	yearParam := strings.TrimSpace(q.Get("year"))
	if y, err := strconv.Atoi(yearParam); err == nil && y > 0 && y <= 9999 {
		filter.Year = y
	} else {
		yearParam = ""
	}
	statsParams.Year = yearParam
	formatParam := strings.TrimSpace(q.Get("format"))
	if f, valid := parseFormat(formatParam); valid {
		filter.Format = f
	} else {
		formatParam = ""
	}
	statsParams.Format = formatParam
	var genreParam string
	var genreIncVals []string
	genreIncVals = append(genreIncVals, q["genre"]...)
	genreIncVals = append(genreIncVals, q["genre_include"]...)
	genreIncVals = append(genreIncVals, q["kind"]...)
	if len(genreIncVals) > 0 {
		gInc, err := parseGenreThemeValues(genreIncVals)
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.GenreThemeInclude = gInc
		genreParam = strings.Join(gInc.Names(), ",")
	}
	statsParams.Genre = genreParam
	if len(q["genre_exclude"]) > 0 {
		gExc, err := parseGenreThemeValues(q["genre_exclude"])
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.GenreThemeExclude = gExc
		statsParams.GenreExclude = strings.Join(gExc.Names(), ",")
	}
	var toneParam string
	var toneIncVals []string
	toneIncVals = append(toneIncVals, q["tone"]...)
	toneIncVals = append(toneIncVals, q["tone_include"]...)
	if len(toneIncVals) > 0 {
		tInc, err := parseToneValues(toneIncVals)
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.ToneInclude = tInc
		toneParam = strings.Join(tInc.Names(), ",")
	}
	statsParams.Tone = toneParam
	if len(q["tone_exclude"]) > 0 {
		tExc, err := parseToneValues(q["tone_exclude"])
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.ToneExclude = tExc
		statsParams.ToneExclude = strings.Join(tExc.Names(), ",")
	}
	var profileParam string
	var profIncVals []string
	profIncVals = append(profIncVals, q["profile"]...)
	profIncVals = append(profIncVals, q["profile_include"]...)
	if len(profIncVals) > 0 {
		pInc, err := parseProfileFilterValues(profIncVals, true)
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.ProfileInclude = pInc
		profileParam = formatProfileFilterParam(pInc)
	}
	statsParams.Profile = profileParam
	if len(q["profile_exclude"]) > 0 {
		pExc, err := parseProfileFilterValues(q["profile_exclude"], false)
		if err != nil {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.ProfileExclude = pExc
		statsParams.ProfileExclude = formatProfileFilterParam(pExc)
	}
	if rawFlags := strings.TrimSpace(q.Get("taxonomy_flags")); rawFlags != "" {
		fv, err := strconv.ParseUint(rawFlags, 0, 8)
		if err != nil || !model.ValidTaxonomyFlags(uint8(fv)) {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		filter.TaxonomyFlags |= uint8(fv)
	}
	if v := strings.TrimSpace(q.Get("unclassified")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		filter.TaxonomyFlags |= model.TaxonomyFlagUnclassifiedOnly
	}
	if v := strings.TrimSpace(q.Get("unknown_tone")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		filter.TaxonomyFlags |= model.TaxonomyFlagUnknownTone
	}
	if v := strings.TrimSpace(q.Get("unknown_genre")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		filter.TaxonomyFlags |= model.TaxonomyFlagUnknownGenre
	}
	if v := strings.TrimSpace(q.Get("unknown_kind")); v == "1" || strings.EqualFold(v, "true") || v == "on" {
		filter.TaxonomyFlags |= model.TaxonomyFlagUnknownKind
	}
	if filter.TaxonomyFlags&model.TaxonomyFlagUnclassifiedOnly != 0 {
		statsParams.Unclassified = "1"
	}
	if filter.TaxonomyFlags&model.TaxonomyFlagUnknownTone != 0 {
		statsParams.UnknownTone = "1"
	}
	if filter.TaxonomyFlags&model.TaxonomyFlagUnknownGenre != 0 {
		statsParams.UnknownGenre = "1"
	}
	if filter.TaxonomyFlags&model.TaxonomyFlagUnknownKind != 0 {
		statsParams.UnknownKind = "1"
	}
	shelfParam := strings.TrimSpace(q.Get("shelf"))
	if slot, err := strconv.Atoi(shelfParam); err == nil && slot >= 0 && slot < 64 {
		filter.ShelfSlot = slot
	} else {
		shelfParam = ""
	}
	statsParams.Shelf = shelfParam

	stats, err := s.svc.GetStats(user.ID, filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalid) || errors.Is(err, service.ErrInvalid) {
			s.renderError(w, r, http.StatusBadRequest, "Invalid stats filter.")
			return
		}
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load stats.")
		return
	}
	shelves, err := s.svc.ListShelves(user.ID)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load shelves.")
		return
	}

	var maxRatingCount uint32
	var ratings []ratingBucket
	for i := 20; i >= 1; i-- {
		c := stats.RatingHistogram[i]
		if c == 0 {
			continue
		}
		if c > maxRatingCount {
			maxRatingCount = c
		}
		ratings = append(ratings, ratingBucket{Label: model.Rating(i).String(), Count: c})
	}
	if maxRatingCount > 0 {
		for i := range ratings {
			ratings[i].Pct = int(ratings[i].Count * 100 / maxRatingCount)
		}
	}

	var kindRows []facetCount
	var kindBars []FacetBar
	for i, opt := range allKindOptions {
		if stats.KindCounts[i] > 0 {
			kindRows = append(kindRows, facetCount{Key: opt.Value, Label: opt.Label, Count: stats.KindCounts[i]})
			kindBars = append(kindBars, FacetBar{Key: opt.Value, Label: opt.Label, Count: stats.KindCounts[i]})
		}
	}
	var genreRows []facetCount
	var genreBars []FacetBar
	for i := 2; i < len(allGenreThemeOptions); i++ {
		opt := allGenreThemeOptions[i]
		if stats.GenreThemeCounts[i] > 0 {
			genreRows = append(genreRows, facetCount{Key: opt.Value, Label: opt.Label, Count: stats.GenreThemeCounts[i]})
			genreBars = append(genreBars, FacetBar{Key: opt.Value, Label: opt.Label, Count: stats.GenreThemeCounts[i]})
		}
	}
	var toneRows []facetCount
	var toneBars []FacetBar
	for i, opt := range allToneOptions {
		if stats.ToneCounts[i] > 0 {
			toneRows = append(toneRows, facetCount{Key: opt.Value, Label: opt.Label, Count: stats.ToneCounts[i]})
			toneBars = append(toneBars, FacetBar{Key: opt.Value, Label: opt.Label, Count: stats.ToneCounts[i]})
		}
	}
	var profileRows []profileAxisRow
	var profileBars []FacetBar
	for i, def := range allProfileAxes {
		c := stats.ProfileCounts[i]
		profileRows = append(profileRows, profileAxisRow{
			Label:     def.Label,
			ExtAKey:   def.ExtAKey,
			ExtALabel: def.ExtALabel,
			ExtACount: c.ExtremeA,
			ExtBKey:   def.ExtBKey,
			ExtBLabel: def.ExtBLabel,
			ExtBCount: c.ExtremeB,
			Unknown:   c.Unknown,
		})
		if c.ExtremeA > 0 {
			profileBars = append(profileBars, FacetBar{Key: def.ExtAKey, Label: def.ExtALabel, Count: c.ExtremeA})
		}
		if c.ExtremeB > 0 {
			profileBars = append(profileBars, FacetBar{Key: def.ExtBKey, Label: def.ExtBLabel, Count: c.ExtremeB})
		}
	}
	var formatRows []facetCount
	for _, opt := range allFormatOptions {
		if f, valid := parseFormat(opt.Value); valid && stats.FormatCounts[f] > 0 {
			formatRows = append(formatRows, facetCount{Key: opt.Value, Label: opt.Label, Count: stats.FormatCounts[f]})
		}
	}

	yearLinks := make([]statsFilterLink, 0, len(stats.AvailableYears)+1)
	{
		yp := statsParams
		yp.Year = ""
		yearLinks = append(yearLinks, statsFilterLink{
			Label:  "All time",
			Href:   buildStatsHref(yp),
			Active: yearParam == "",
		})
	}
	for _, y := range stats.AvailableYears {
		ys := strconv.Itoa(y)
		yp := statsParams
		yp.Year = ys
		yearLinks = append(yearLinks, statsFilterLink{
			Label:  ys,
			Href:   buildStatsHref(yp),
			Active: yearParam == ys,
		})
	}

	makeStatsMenu := func(label, activeVal, anyLabel string, opts []optionItem, set func(string) string) statsFilterMenu {
		links := make([]statsFilterLink, 0, len(opts)+1)
		links = append(links, statsFilterLink{Label: anyLabel, Href: set(""), Active: activeVal == ""})
		activeLabel := ""
		for _, opt := range opts {
			isAct := activeVal == opt.Value
			if isAct {
				activeLabel = opt.Label
			}
			links = append(links, statsFilterLink{Label: opt.Label, Href: set(opt.Value), Active: isAct})
		}
		return statsFilterMenu{Label: label, ActiveLabel: activeLabel, Active: activeVal != "", Links: links}
	}

	profileOpts := make([]optionItem, 0, 8)
	for _, def := range allProfileAxes {
		profileOpts = append(profileOpts,
			optionItem{Value: def.ExtAKey, Label: def.ExtALabel},
			optionItem{Value: def.ExtBKey, Label: def.ExtBLabel},
		)
	}
	shelfOpts := make([]optionItem, len(shelves))
	for i, sh := range shelves {
		shelfOpts[i] = optionItem{Value: strconv.Itoa(int(sh.Slot)), Label: sh.Name}
	}
	filterMenus := []statsFilterMenu{
		makeStatsMenu("Format", formatParam, "All formats", allFormatOptions, func(v string) string {
			np := statsParams
			np.Format = v
			return buildStatsHref(np)
		}),
		makeStatsMenu("Genre & Subject", genreParam, "All genres", allGenreThemeOptions, func(v string) string {
			np := statsParams
			np.Genre = v
			return buildStatsHref(np)
		}),
		makeStatsMenu("Tone", toneParam, "All tones", allToneOptions, func(v string) string {
			np := statsParams
			np.Tone = v
			return buildStatsHref(np)
		}),
		makeStatsMenu("Profile", profileParam, "All profiles", profileOpts, func(v string) string {
			np := statsParams
			np.Profile = v
			return buildStatsHref(np)
		}),
	}
	if len(shelfOpts) > 0 {
		filterMenus = append(filterMenus, makeStatsMenu("Shelf", shelfParam, "All shelves", shelfOpts, func(v string) string {
			np := statsParams
			np.Shelf = v
			return buildStatsHref(np)
		}))
	}

	hasFilters := statsParams != (statsQueryParams{})

	data := struct {
		pageBase
		Stats       service.StatsView
		YearLinks   []statsFilterLink
		FilterMenus []statsFilterMenu
		HasFilters  bool
		Ratings     []ratingBucket
		KindRows    []facetCount
		GenreRows   []facetCount
		ToneRows    []facetCount
		ProfileRows []profileAxisRow
		FormatRows  []facetCount
		GoalSVG     template.HTML
		MonthlySVG  template.HTML
		HeatmapSVG  template.HTML
		RatingSVG   template.HTML
		KindSVG     template.HTML
		GenreSVG    template.HTML
		ToneSVG     template.HTML
		ProfileSVG  template.HTML
		FormatSVG   template.HTML
	}{
		pageBase:    s.baseData(w, r, "Stats — HashBooks", "stats", &user, &sess, "logout"),
		Stats:       stats,
		YearLinks:   yearLinks,
		FilterMenus: filterMenus,
		HasFilters:  hasFilters,
		Ratings:     ratings,
		KindRows:    kindRows,
		GenreRows:   genreRows,
		ToneRows:    toneRows,
		ProfileRows: profileRows,
		FormatRows:  formatRows,
		GoalSVG:     RenderGoalSVG(stats.GoalProgress),
		MonthlySVG:  RenderMonthlySVG(stats.Monthly, filter.Year),
		HeatmapSVG:  RenderHeatmapSVG(stats.Heatmap),
		RatingSVG:   RenderRatingHistogramSVG(stats.RatingHistogram, stats.AverageRating, stats.RatedCount),
		KindSVG:     RenderFacetBarsSVG("Kind Breakdown", "genre", kindBars),
		GenreSVG:    RenderFacetBarsSVG("Genre, Subject and Form Breakdown", "genre", genreBars),
		ToneSVG:     RenderFacetBarsSVG("Tone Breakdown", "tone", toneBars),
		ProfileSVG:  RenderFacetBarsSVG("Reading Profile Breakdown", "profile", profileBars),
		FormatSVG:   RenderFormatSVG(stats.FormatCounts),
	}
	s.render(w, "stats.html", http.StatusOK, data)
}

// ---------- Settings & Export ----------

type settingsShareLinkView struct {
	ID         uint32
	Label      string
	KindLabel  string
	ShowHandle bool
	CreatedAt  int64
	ExpiresAt  int64
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	fullUser, _ := s.st.GetUser(user.ID)
	hasPassword := len(fullUser.PasswordHash) != 0
	totpEnabled := len(fullUser.TOTPSecretEnc) != 0

	var totpQR template.HTML
	var totpSecretB32 string
	s.totpMu.Lock()
	if pending, exists := s.totpPending[sess.TokenHash]; exists && pending.userID == user.ID && s.now().Before(pending.expires) {
		totpSecretB32 = pending.base32
		if svg, err := RenderQRSVG(pending.uri); err == nil {
			totpQR = svg
		}
	} else if exists {
		delete(s.totpPending, sess.TokenHash)
	}
	s.totpMu.Unlock()

	shelves, err := s.svc.ListShelves(user.ID)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Unable to load shelves.")
		return
	}
	tokens, _ := s.svc.ListAccessTokens(user.ID)
	identities := s.st.ListAuthIdentities(user.ID)
	newTokLabel, newTokRaw := s.popOneTimeToken(w, r, user.ID)
	newShareLabel, newShareURL := s.popOneTimeShareURL(w, r, user.ID)
	_, shareBaseURLReady := s.canonicalBaseURL()

	rawShareLinks, _ := s.svc.ListShareLinks(user.ID)
	shareLinks := make([]settingsShareLinkView, 0, len(rawShareLinks))
	for _, l := range rawShareLinks {
		var kindLabel string
		switch l.Kind {
		case model.ShareKindWrapYear:
			kindLabel = fmt.Sprintf("Year Wrap (%d)", l.Year)
		case model.ShareKindWrapMonth:
			kindLabel = fmt.Sprintf("Month Wrap (%s %d)", time.Month(l.Month).String(), l.Year)
		case model.ShareKindFavorites:
			kindLabel = "Favorites"
		default:
			kindLabel = l.Kind.String()
		}
		shareLinks = append(shareLinks, settingsShareLinkView{
			ID:         l.ID,
			Label:      shareLinkDisplayLabel(l),
			KindLabel:  kindLabel,
			ShowHandle: l.ShowHandle,
			CreatedAt:  l.CreatedAt,
			ExpiresAt:  l.ExpiresAt,
		})
	}

	currentYear := uint16(s.now().Year())
	currentMonth := uint8(s.now().Month())
	var currentGoal model.YearlyGoal
	currentGoal.Year = currentYear
	for _, g := range user.YearlyGoals {
		if g.Year == currentYear {
			currentGoal = g
			break
		}
	}

	deleteReauthToken := s.issueDeleteReauthToken(user.ID, sess.TokenHash)

	actions := []string{
		"logout",
		"settings:profile",
		"settings:preferences",
		"settings:password",
		"settings:totp:setup",
		"settings:totp:enable",
		"settings:totp:disable",
		"settings:shelves:create",
		"settings:shelves:rename",
		"settings:shelves:delete",
		"settings:tokens:create",
		"settings:tokens:revoke",
		"share:create",
		"share:regenerate",
		"share:revoke",
		"settings:delete-account",
		"link:google",
		"link:github",
		"link:apple",
	}

	data := struct {
		pageBase
		HasPassword       bool
		TOTPEnabled       bool
		TOTPPending       bool
		TOTPQRSVG         template.HTML
		TOTPSecretB32     string
		Shelves           []model.UserShelf
		Tokens            []model.AccessToken
		NewTokenLabel     string
		NewTokenRaw       string
		ShareLinks        []settingsShareLinkView
		NewShareLabel     string
		NewShareURL       string
		ShareBaseURLReady bool
		CurrentYear       uint16
		CurrentMonth      uint8
		DeleteReauthToken string
		Identities        []model.AuthIdentity
		Providers         []oauthProviderButton
		Goal              model.YearlyGoal
	}{
		pageBase:          s.baseData(w, r, "Settings — HashBooks", "settings", &user, &sess, actions...),
		HasPassword:       hasPassword,
		TOTPEnabled:       totpEnabled,
		TOTPPending:       totpSecretB32 != "",
		TOTPQRSVG:         totpQR,
		TOTPSecretB32:     totpSecretB32,
		Shelves:           shelves,
		Tokens:            tokens,
		NewTokenLabel:     newTokLabel,
		NewTokenRaw:       newTokRaw,
		ShareLinks:        shareLinks,
		NewShareLabel:     newShareLabel,
		NewShareURL:       newShareURL,
		ShareBaseURLReady: shareBaseURLReady,
		CurrentYear:       currentYear,
		CurrentMonth:      currentMonth,
		DeleteReauthToken: deleteReauthToken,
		Identities:        identities,
		Providers:         s.enabledProviders(),
		Goal:              currentGoal,
	}
	s.render(w, "settings.html", http.StatusOK, data)
}

func (s *Server) handleSettingsProfile(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:profile") {
		return
	}
	goals := slices.Clone(user.YearlyGoals)
	if rawYear := strings.TrimSpace(r.FormValue("goal_year")); rawYear != "" {
		yr, err := strconv.ParseUint(rawYear, 10, 16)
		if err == nil && yr > 0 && yr <= 9999 {
			books, _ := strconv.ParseUint(strings.TrimSpace(r.FormValue("goal_books")), 10, 16)
			pages, _ := strconv.ParseUint(strings.TrimSpace(r.FormValue("goal_pages")), 10, 32)
			audio, _ := strconv.ParseUint(strings.TrimSpace(r.FormValue("goal_audio_minutes")), 10, 32)
			g := model.YearlyGoal{
				Year:         uint16(yr),
				Books:        uint16(books),
				Pages:        uint32(pages),
				AudioMinutes: uint32(audio),
			}
			replaced := false
			for i := range goals {
				if goals[i].Year == g.Year {
					goals[i] = g
					replaced = true
					break
				}
			}
			if !replaced && (g.Books > 0 || g.Pages > 0 || g.AudioMinutes > 0) {
				goals = append(goals, g)
			}
		}
	}
	_, err := s.svc.UpdateProfile(user.ID, service.UpdateProfileInput{
		Handle:      r.FormValue("handle"),
		DisplayName: r.FormValue("display_name"),
		Email:       r.FormValue("email"),
		YearlyGoals: goals,
	})
	if err != nil {
		s.setFlash(w, "err", "Could not update profile. Check handle and email format.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Profile updated.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleSettingsPreferences(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:preferences") {
		return
	}
	strict := r.FormValue("strict_nojs") == "1"
	val := ""
	maxAge := -1
	msg := "Switched to Progressive mode (≤ 1 KB vanilla JS)."
	if strict {
		val = "1"
		maxAge = 365 * 86400
		msg = "Switched to Strict Zero-JS mode (script-src 'none')."
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.noJSCookieName(),
		Value:    val,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
	s.setFlash(w, "msg", msg)
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleSettingsPassword(w http.ResponseWriter, r *http.Request) {
	if s.opts.DisableLocalAuth {
		s.renderError(w, r, http.StatusForbidden, "Local password management is disabled.")
		return
	}
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:password") {
		return
	}
	if err := s.svc.ChangePassword(user.ID, r.FormValue("old_password"), r.FormValue("new_password")); err != nil {
		s.setFlash(w, "err", "Could not change password. Check your current password and ensure the new one is at least 8 characters.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.clearSessionCookie(w)
	s.setFlash(w, "msg", "Password changed. Please sign in again.")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleTOTPSetup(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:totp:setup") {
		return
	}
	secret, err := service.GenerateTOTPSecret()
	if err != nil {
		s.setFlash(w, "err", "Could not generate TOTP secret.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	account := firstNonEmpty(user.Email, user.Handle)
	uri := service.TOTPProvisioningURI(s.opts.Issuer, account, secret)
	b32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	now := s.now()
	s.totpMu.Lock()
	if u, ok := s.st.GetUser(user.ID); !ok || u.Erased {
		s.totpMu.Unlock()
		s.clearSessionCookie(w)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if len(s.totpPending) >= maxPendingTOTP {
		for k, v := range s.totpPending {
			if now.After(v.expires) {
				delete(s.totpPending, k)
			}
		}
		if len(s.totpPending) >= maxPendingTOTP {
			var oldestKey [32]byte
			var oldestExp time.Time
			first := true
			for k, v := range s.totpPending {
				if first || v.expires.Before(oldestExp) {
					oldestKey, oldestExp, first = k, v.expires, false
				}
			}
			delete(s.totpPending, oldestKey)
		}
	}
	s.totpPending[sess.TokenHash] = pendingTOTP{
		userID:  user.ID,
		secret:  secret,
		uri:     uri,
		base32:  b32,
		expires: now.Add(totpPendingTTL),
	}
	s.totpMu.Unlock()
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleTOTPEnable(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:totp:enable") {
		return
	}
	s.totpMu.Lock()
	pending, exists := s.totpPending[sess.TokenHash]
	s.totpMu.Unlock()
	if !exists || pending.userID != user.ID || s.now().After(pending.expires) {
		s.totpMu.Lock()
		delete(s.totpPending, sess.TokenHash)
		s.totpMu.Unlock()
		s.setFlash(w, "err", "TOTP setup expired. Start setup again.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))
	if err := s.svc.EnableTOTP(user.ID, pending.secret, code); err != nil {
		s.setFlash(w, "err", "Invalid 6-digit verification code. Try again.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.totpMu.Lock()
	delete(s.totpPending, sess.TokenHash)
	s.totpMu.Unlock()
	s.setFlash(w, "msg", "Two-factor authentication enabled.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleTOTPDisable(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:totp:disable") {
		return
	}
	fullUser, _ := s.st.GetUser(user.ID)
	if len(fullUser.PasswordHash) == 0 {
		if err := s.svc.DisableTOTPWithCode(user.ID, strings.TrimSpace(r.FormValue("totp_code"))); err != nil {
			s.setFlash(w, "err", "Could not disable two-factor authentication. Verify your current authenticator code.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
	} else {
		if err := s.svc.DisableTOTP(user.ID, r.FormValue("password")); err != nil {
			s.setFlash(w, "err", "Could not disable two-factor authentication. Verify your password.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
	}
	s.setFlash(w, "msg", "Two-factor authentication disabled.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleShelfCreate(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:shelves:create") {
		return
	}
	if _, err := s.svc.CreateShelf(user.ID, r.FormValue("name")); err != nil {
		s.setFlash(w, "err", "Could not create shelf.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Shelf created.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleShelfRename(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:shelves:rename") {
		return
	}
	slot, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("slot")), 10, 8)
	if err != nil {
		s.setFlash(w, "err", "Invalid shelf slot.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if _, err := s.svc.RenameShelf(user.ID, uint8(slot), r.FormValue("name")); err != nil {
		s.setFlash(w, "err", "Could not rename shelf.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Shelf renamed.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleShelfDelete(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:shelves:delete") {
		return
	}
	slot, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("slot")), 10, 8)
	if err != nil {
		s.setFlash(w, "err", "Invalid shelf slot.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if err := s.svc.DeleteShelf(user.ID, uint8(slot)); err != nil {
		s.setFlash(w, "err", "Could not delete shelf.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Shelf deleted.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleTokenCreate(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:tokens:create") {
		return
	}
	label := model.NormalizeWhitespace(r.FormValue("label"))
	if label == "" {
		label = "Agent token"
	}
	var scopes model.TokenScope
	for _, sc := range r.Form["scopes"] {
		switch sc {
		case "read":
			scopes |= model.ScopeRead
		case "write":
			scopes |= model.ScopeWrite
		case "share":
			scopes |= model.ScopeShare
		}
	}
	if scopes == 0 {
		scopes = model.ScopeRead
	}
	raw, _, err := s.svc.CreateAccessToken(user.ID, label, scopes)
	if err != nil {
		s.setFlash(w, "err", "Could not create access token.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.storeOneTimeToken(w, user.ID, label, raw)
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleTokenRevoke(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:tokens:revoke") {
		return
	}
	tokID, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("token_id")), 10, 32)
	if err != nil || tokID == 0 {
		s.setFlash(w, "err", "Invalid token identifier.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if err := s.svc.RevokeAccessToken(user.ID, uint32(tokID)); err != nil {
		s.setFlash(w, "err", "Could not revoke access token.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Access token revoked.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleExportJSON(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	var includeRemoved bool
	q := r.URL.Query()
	if q.Has("include_removed") {
		vals := q["include_removed"]
		if len(vals) != 1 {
			s.renderError(w, r, http.StatusBadRequest, "Invalid include_removed parameter; expected 0 or 1.")
			return
		}
		switch vals[0] {
		case "0":
			includeRemoved = false
		case "1":
			includeRemoved = true
		default:
			s.renderError(w, r, http.StatusBadRequest, "Invalid include_removed parameter; expected 0 or 1.")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="hashbooks-export.json"`)
	if err := s.svc.ExportJSONWithOptions(user.ID, w, service.ExportJSONOptions{IncludeRemoved: includeRemoved}); err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
	}
}

func (s *Server) handleSettingsDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many requests. Please wait a minute and try again.")
		return
	}
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "settings:delete-account") {
		return
	}
	if !s.consumeDeleteReauthToken(r.FormValue("reauth_token"), user.ID, sess.TokenHash) {
		s.renderError(w, r, http.StatusForbidden, "Account deletion verification expired or already used. Reload Settings and try again.")
		return
	}
	if strings.TrimSpace(r.FormValue("confirm_handle")) != user.Handle {
		s.renderError(w, r, http.StatusForbidden, "Handle confirmation did not match your account handle.")
		return
	}
	fullUser, found := s.st.GetUser(user.ID)
	if !found || fullUser.Erased {
		s.clearSessionCookie(w)
		s.renderError(w, r, http.StatusNotFound, "Account not found.")
		return
	}
	origPasswordHash := slices.Clone(fullUser.PasswordHash)
	hasPassword := len(origPasswordHash) != 0
	if hasPassword {
		if err := s.svc.ReverifyPassword(user.ID, r.FormValue("password")); err != nil {
			s.renderError(w, r, http.StatusForbidden, "Password verification failed.")
			return
		}
	} else {
		if r.FormValue("confirm_delete") != "1" {
			s.renderError(w, r, http.StatusForbidden, "You must check the permanent deletion confirmation box.")
			return
		}
		if s.now().Sub(time.Unix(sess.CreatedAt, 0)) > freshSessionMaxAge {
			s.renderError(w, r, http.StatusForbidden, "Please sign in again before deleting your account.")
			return
		}
	}

	// Cancel and drain per-user import workers OUTSIDE service.lockUser to prevent deadlock.
	s.beginDeleteAccount(user.ID)
	unblockOnExit := false
	defer func() {
		s.endDeleteAccount(user.ID, unblockOnExit)
	}()

	jobIDs := s.svc.UserImportJobIDs(user.ID)
	if err := s.imports.CancelAndPurgeUser(user.ID, jobIDs); err != nil {
		// Retain blockedUsers and pending job IDs so cleanup can be retried before erasure.
		s.renderError(w, r, http.StatusInternalServerError, "Could not clean up pending import files. Please retry account deletion.")
		return
	}

	// Revalidate session and credentials AFTER import drain completes (while userID
	// remains blocked from new imports) to prevent TOCTOU if the session was revoked
	// or password/credentials changed mid-drain.
	curUser, found := s.st.GetUser(user.ID)
	if !found || curUser.Erased {
		s.purgeUserTransientState(user.ID)
		s.clearSessionCookie(w)
		s.renderError(w, r, http.StatusNotFound, "Account not found.")
		return
	}
	curSess, curPublicUser, sessOK := s.currentSession(r)
	if !sessOK || curSess.UserID != user.ID || curPublicUser.ID != user.ID || subtle.ConstantTimeCompare(curSess.TokenHash[:], sess.TokenHash[:]) != 1 {
		unblockOnExit = true
		s.clearSessionCookie(w)
		s.renderError(w, r, http.StatusForbidden, "Your session is no longer valid. Please sign in again and retry account deletion.")
		return
	}
	if subtle.ConstantTimeCompare(curUser.PasswordHash, origPasswordHash) != 1 {
		unblockOnExit = true
		s.renderError(w, r, http.StatusForbidden, "Account credentials changed during verification. Please reload Settings and try again.")
		return
	}
	if !hasPassword && s.now().Sub(time.Unix(curSess.CreatedAt, 0)) > freshSessionMaxAge {
		unblockOnExit = true
		s.renderError(w, r, http.StatusForbidden, "Please sign in again before deleting your account.")
		return
	}

	if err := s.svc.EraseAccount(user.ID); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			s.purgeUserTransientState(user.ID)
			s.clearSessionCookie(w)
			s.renderError(w, r, http.StatusNotFound, "Account not found.")
			return
		}
		if u, ok := s.st.GetUser(user.ID); ok && u.Erased {
			s.purgeUserTransientState(user.ID)
			s.clearSessionCookie(w)
			s.renderError(w, r, http.StatusInternalServerError, "Your account was deleted, but finalizing storage cleanup failed. Please contact the administrator.")
			return
		}
		unblockOnExit = true
		s.renderError(w, r, http.StatusInternalServerError, "Could not delete account.")
		return
	}

	s.purgeUserTransientState(user.ID)
	s.clearSessionCookie(w)
	s.setFlash(w, "msg", "Your account and library have been permanently deleted.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="hashbooks-export.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.svc.ExportCSV(user.ID, w); err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
	}
}

func (s *Server) handleExportReadsCSV(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="hashbooks-reads.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.svc.ExportReadsCSV(user.ID, w); err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
	}
}

func (s *Server) handleExportNotesCSV(w http.ResponseWriter, r *http.Request) {
	_, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="hashbooks-notes.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.svc.ExportNotesCSV(user.ID, w); err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
	}
}
