package service

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	MaxReflectionBytes   = 64 << 10 // 64 KiB max per-read reflection
	MaxDNFReasonBytes    = 4 << 10  // 4 KiB max DNF reason
	MaxNoteTextBytes     = 4 << 10  // 4 KiB max reading note/quote text
	MaxNoteLocationBytes = 128      // 128 B max note location string
	DefaultNotesLimit    = 100
	MaxNotesLimit        = 500
)

type AddBookInput struct {
	WorkID, EditionID uint32
	Status            model.Status
	Shelves           uint64
	OwnedFormats      model.OwnedFormats
	StartedDate       model.Date
}

type FinishBookInput struct {
	EditionID              uint32
	StartedDate, EndedDate model.Date
	Rating                 *model.Rating
	ReadRating             *model.Rating
	Reflection             *string
	ReviewText             *string
	ReviewHasSpoilers      *bool
}

type MarkDNFInput struct {
	EditionID  uint32
	EndedDate  model.Date
	DNFKind    model.DNFKind
	DNFPercent uint8
	DNFPages   uint32
	DNFReason  string
	ReadRating *model.Rating
	Reflection *string
}

type LogProgressInput struct {
	Unit      model.ProgressUnit
	Value     uint32
	Note      string
	LoggedAt  int64
	EditionID uint32
}

type ProgressResult struct {
	model.ProgressLog
	Note             string             `json:"note"`
	NoteKind         model.NoteKind     `json:"note_kind"`
	AnchorUnit       model.ProgressUnit `json:"-"`
	Location         string             `json:"location,omitempty"`
	EstimatedPercent float64            `json:"estimated_percent"`
	EstimatedPages   uint32             `json:"estimated_pages"`
	AutoFinished     bool               `json:"auto_finished,omitempty"`
}

type RateReviewInput struct {
	Rating                                       model.Rating
	ReviewHasSpoilers                            bool
	ReviewText, PrivateNotes, ContentWarningNote string
	Translator                                   *string
}

type OverridesInput struct {
	ProfileOverrideMask uint8
	ProfileOverride     model.ReadingProfile
	ToneOverridden      bool
	ToneOverride        model.ToneMask
}

// sanitizeTranslator trims surrounding spaces, rejects ASCII control bytes
// (< 0x20 or 0x7f), and enforces model.MaxTranslatorBytes.
func sanitizeTranslator(raw string) (string, error) {
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", ErrInvalid
		}
	}
	s := strings.TrimSpace(raw)
	if len(s) > model.MaxTranslatorBytes {
		return "", ErrInvalid
	}
	return s, nil
}

// ResolveWorkByKey resolves either a canonical Work.Key or a merged alias key
// to its work ID via CatalogView.LookupWorkByKeyOrAlias.
func (s *Service) ResolveWorkByKey(key string) (uint32, bool) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return 0, false
	}
	canonical := model.CanonicalWorkKey(trimmed)
	var id uint32
	var ok bool
	s.st.ViewCatalog(func(cv store.CatalogView) {
		id, ok = cv.LookupWorkByKeyOrAlias(canonical)
	})
	return id, ok
}

// GetWorkByKey resolves a canonical Work.Key or merged alias key and returns
// the materialized Work under a single ViewCatalog read lock.
func (s *Service) GetWorkByKey(key string) (model.Work, bool) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return model.Work{}, false
	}
	canonical := model.CanonicalWorkKey(trimmed)
	var work model.Work
	var ok bool
	s.st.ViewCatalog(func(cv store.CatalogView) {
		var id uint32
		id, ok = cv.LookupWorkByKeyOrAlias(canonical)
		if ok {
			work, ok = cv.GetWork(id)
		}
	})
	return work, ok
}

func dateOf(t time.Time) model.Date {
	y, m, d := t.Date()
	return model.Date(y*10000 + int(m)*100 + d)
}

func dateTime(d model.Date) time.Time {
	return time.Date(int(d)/10000, time.Month(d/100%100), int(d%100), 0, 0, 0, 0, time.UTC)
}

func shelfMask(shelves []model.UserShelf) (mask uint64) {
	for _, shelf := range shelves {
		mask |= uint64(1) << shelf.Slot
	}
	return mask
}

type bookState struct {
	book    model.UserBook
	active  model.ReadThrough
	text    model.UserBookText
	shelves uint64
}

func (s *Service) readBookState(userID, workID uint32) (bookState, error) {
	var b bookState
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		b.shelves = shelfMask(v.Shelves())
		b.book, _ = v.GetBook(workID)
		if b.book.ID != 0 {
			b.text, _ = v.BookText(b.book.ID)
			v.ReadThroughs(b.book.ID, func(r model.ReadThrough) bool {
				if r.Outcome == model.OutcomeInProgress {
					b.active = r
				}
				return true
			})
		}
		return nil
	})
	return b, err
}

func isLiveBook(b model.UserBook) bool {
	return b.ID != 0 && b.DeletedAt == 0
}

func (s *Service) readingState(userID, workID uint32) (bookState, error) {
	b, err := s.readBookState(userID, workID)
	if err == nil && !isLiveBook(b.book) {
		err = ErrNotFound
	}
	return b, err
}

func (s *Service) catalogForUser(userID, workID, editionID uint32) (model.Work, model.Edition, error) {
	work, ok := s.st.GetWorkForUser(workID, userID)
	if !ok {
		return model.Work{}, model.Edition{}, ErrNotFound
	}
	if editionID == 0 {
		return work, model.Edition{}, nil
	}
	edition, ok := s.st.GetEditionForUser(editionID, userID)
	if !ok {
		return work, model.Edition{}, ErrNotFound
	}
	if edition.WorkID != workID {
		return work, model.Edition{}, ErrInvalid
	}
	return work, edition, nil
}

func (s *Service) effectiveEditionForUser(workID, editionID, userID uint32) (model.Edition, bool) {
	var ed model.Edition
	var ok bool
	s.st.ViewCatalog(func(cv store.CatalogView) {
		ed, ok = cv.EffectiveEditionForUser(workID, editionID, userID)
	})
	return ed, ok
}

// EffectiveBookFormat returns the user's effective format for a book:
// ub.FormatOverride when non-zero, otherwise effectiveEdFormat.
func EffectiveBookFormat(ub model.UserBook, effectiveEdFormat model.Format) model.Format {
	if ub.FormatOverride != model.FormatUnknown {
		return ub.FormatOverride
	}
	return effectiveEdFormat
}

// EffectiveReadFormat returns the effective format for a ReadThrough:
//  1. rt.FormatOverride when non-zero.
//  2. rtEdFormat when rt specifies an explicit edition differing from ub.EditionID
//     and rtEdFormat != FormatUnknown.
//  3. ub.FormatOverride when non-zero.
//  4. rtEdFormat when non-zero, otherwise effectiveEdFormat.
func EffectiveReadFormat(ub model.UserBook, effectiveEdFormat model.Format, rt model.ReadThrough, rtEdFormat model.Format) model.Format {
	if rt.FormatOverride != model.FormatUnknown {
		return rt.FormatOverride
	}
	if rt.EditionID != 0 && rt.EditionID != ub.EditionID && rtEdFormat != model.FormatUnknown {
		return rtEdFormat
	}
	if ub.FormatOverride != model.FormatUnknown {
		return ub.FormatOverride
	}
	if rtEdFormat != model.FormatUnknown {
		return rtEdFormat
	}
	return effectiveEdFormat
}

// clearFormatOverrideOnEditionSwitch clears *override only when switching from
// prevEdID to a different edition newEdID whose concrete format is known
// (newEdFormat != model.FormatUnknown). Same-edition resubmissions and
// formatless editions preserve any existing override.
func clearFormatOverrideOnEditionSwitch(override *model.Format, prevEdID, newEdID uint32, newEdFormat model.Format) {
	if newEdID != 0 && newEdID != prevEdID && newEdFormat != model.FormatUnknown {
		*override = model.FormatUnknown
	}
}

func (s *Service) saveBook(b model.UserBook) (model.UserBook, error) {
	b.UpdatedAt = s.now().Unix()
	if b.ID == 0 {
		b.AddedAt = b.UpdatedAt
	}
	return s.st.PutUserBook(b.UserID, b)
}

// AddBook adds a work to the user's library or overwrites status/shelves/owned
// formats on an existing entry. If the work was previously soft-deleted,
// AddBook clears DeletedAt, Favorite, and FavoriteRank so re-adding starts
// fresh without resurrecting a stale pinned favorite rank.
func (s *Service) AddBook(userID uint32, in AddBookInput) (model.UserBook, error) {
	defer s.lockUser(userID)()
	state, err := s.readBookState(userID, in.WorkID)
	if err != nil {
		return model.UserBook{}, err
	}
	if in.Shelves&^state.shelves != 0 || !in.StartedDate.Valid() {
		return model.UserBook{}, ErrInvalid
	}
	b := state.book
	if b.DeletedAt != 0 {
		b.DeletedAt = 0
		b.Favorite = false
		b.FavoriteRank = 0
	}
	b.UserID, b.WorkID = userID, in.WorkID
	b.Status, b.Shelves, b.OwnedFormats = in.Status, in.Shelves, in.OwnedFormats
	if in.EditionID != 0 {
		b.EditionID = in.EditionID
	}
	if !b.Status.Valid() || !b.OwnedFormats.Valid() {
		return model.UserBook{}, ErrInvalid
	}
	if b.Status == model.StatusReading {
		b, _, err = s.saveReading(b, state.active, b.Status, in.EditionID, in.StartedDate, 0)
		return b, err
	}
	return s.saveBook(b)
}

func (s *Service) UpdateStatus(userID, workID uint32, status model.Status, editionID uint32, date model.Date) (model.UserBook, error) {
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	if !status.Valid() || !date.Valid() {
		return model.UserBook{}, ErrInvalid
	}
	b := state.book
	switch status {
	case model.StatusReading:
		b, _, err = s.saveReading(b, state.active, status, editionID, date, 0)
	case model.StatusFinished, model.StatusDNF:
		b, _, err = s.saveReading(b, state.active, status, editionID, 0, date)
	case model.StatusPaused, model.StatusTBR:
		b.Status = status
		if editionID != 0 {
			b.EditionID = editionID
		}
		b, err = s.saveBook(b)
	}
	return b, err
}

func (s *Service) StartReRead(userID, workID, editionID uint32, started model.Date) (model.ReadThrough, error) {
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.ReadThrough{}, err
	}
	if state.active.ID != 0 {
		return model.ReadThrough{}, ErrConflict
	}
	_, read, err := s.saveReading(state.book, state.active, model.StatusReading, editionID, started, 0)
	return read, err
}

func (s *Service) FinishBook(userID, workID uint32, in FinishBookInput) (model.UserBook, model.ReadThrough, error) {
	if (in.Rating != nil && !in.Rating.Valid()) ||
		(in.ReadRating != nil && !in.ReadRating.Valid()) ||
		(in.Reflection != nil && len(*in.Reflection) > MaxReflectionBytes) {
		return model.UserBook{}, model.ReadThrough{}, ErrInvalid
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	b := state.book
	if in.Rating != nil {
		b.Rating = *in.Rating
	}
	if in.ReviewHasSpoilers != nil {
		b.ReviewHasSpoilers = *in.ReviewHasSpoilers
	}
	read := state.active
	if in.ReadRating != nil {
		read.Rating = *in.ReadRating
	}
	if in.Reflection != nil {
		read.Reflection = *in.Reflection
	}
	if in.ReviewText == nil {
		return s.saveReading(b, read, model.StatusFinished, in.EditionID, in.StartedDate, in.EndedDate)
	}
	b, read, readChanged, err := s.prepareReading(b, read, model.StatusFinished, in.EditionID, in.StartedDate, in.EndedDate)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	readChanged = readChanged || read != state.active || read.ID == 0
	state.text.UserBookID, state.text.ReviewText = b.ID, *in.ReviewText
	var readPtr *model.ReadThrough
	if readChanged {
		readPtr = &read
	}
	committedBook, committedRead, err := s.st.CommitUserBookReading(userID, store.UserBookReadingCommit{
		Book: b,
		Read: readPtr,
		Text: &state.text,
	})
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	if readChanged {
		read = committedRead
	}
	return committedBook, read, nil
}

func (s *Service) MarkDNF(userID, workID uint32, in MarkDNFInput) (model.UserBook, model.ReadThrough, error) {
	if !in.DNFKind.Valid() ||
		len(in.DNFReason) > MaxDNFReasonBytes ||
		(in.ReadRating != nil && !in.ReadRating.Valid()) ||
		(in.Reflection != nil && len(*in.Reflection) > MaxReflectionBytes) {
		return model.UserBook{}, model.ReadThrough{}, ErrInvalid
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	read := state.active
	read.DNFKind = in.DNFKind
	read.DNFPercent, read.DNFPages = in.DNFPercent, in.DNFPages
	if in.ReadRating != nil {
		read.Rating = *in.ReadRating
	}
	if in.Reflection != nil {
		read.Reflection = *in.Reflection
	}
	if in.DNFReason == "" {
		return s.saveReading(state.book, read, model.StatusDNF, in.EditionID, 0, in.EndedDate)
	}
	b, read, _, err := s.prepareReading(state.book, read, model.StatusDNF, in.EditionID, 0, in.EndedDate)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	reason := in.DNFReason
	return s.st.CommitUserBookReading(userID, store.UserBookReadingCommit{
		Book:      b,
		Read:      &read,
		DNFReason: &reason,
	})
}

func (s *Service) prepareReading(b model.UserBook, r model.ReadThrough, status model.Status, editionID uint32, started, ended model.Date) (model.UserBook, model.ReadThrough, bool, error) {
	previous := r
	prevBookEdID := b.EditionID
	prevReadEdID := r.EditionID
	b.Status = status
	r.UserID, r.WorkID, r.UserBookID = b.UserID, b.WorkID, b.ID
	r.EditionID = firstID(editionID, r.EditionID, b.EditionID)
	b.EditionID = r.EditionID
	_, ed, err := s.catalogForUser(b.UserID, b.WorkID, r.EditionID)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, false, err
	}
	clearFormatOverrideOnEditionSwitch(&b.FormatOverride, prevBookEdID, b.EditionID, ed.Format)
	clearFormatOverrideOnEditionSwitch(&r.FormatOverride, prevReadEdID, r.EditionID, ed.Format)
	if !started.Valid() || !ended.Valid() || r.DNFPercent > 100 || b.Validate() != nil {
		return model.UserBook{}, model.ReadThrough{}, false, ErrInvalid
	}
	if started != 0 && (r.ID == 0 || status != model.StatusReading) {
		r.StartedDate = started
	}
	now := s.now()
	today := dateOf(now)
	if status == model.StatusReading {
		if r.StartedDate == 0 && r.ID == 0 {
			r.StartedDate = today
		}
	} else {
		r.Outcome = model.OutcomeFinished
		if status == model.StatusDNF {
			r.Outcome = model.OutcomeDNF
		}
		if ended == 0 {
			ended = today
		}
		r.EndedDate = ended
	}
	if r.StartedDate != 0 && r.EndedDate != 0 && r.EndedDate < r.StartedDate {
		return model.UserBook{}, model.ReadThrough{}, false, ErrInvalid
	}
	b.UpdatedAt = now.Unix()
	if b.ID == 0 {
		b.AddedAt = b.UpdatedAt
	}
	return b, r, r != previous || r.ID == 0, nil
}

func (s *Service) saveReading(b model.UserBook, r model.ReadThrough, status model.Status, editionID uint32, started, ended model.Date) (model.UserBook, model.ReadThrough, error) {
	b, r, readChanged, err := s.prepareReading(b, r, status, editionID, started, ended)
	if err != nil {
		return model.UserBook{}, model.ReadThrough{}, err
	}
	if !readChanged {
		b, err = s.st.PutUserBook(b.UserID, b)
		return b, r, err
	}
	return s.st.CommitUserBookAndRead(b.UserID, b, r)
}

func firstID(ids ...uint32) uint32 {
	for _, id := range ids {
		if id != 0 {
			return id
		}
	}
	return 0
}

func readingSize(work model.Work, edition model.Edition) (uint32, uint32) {
	return firstID(edition.PageCount, work.MedianPages), edition.AudioSeconds
}

func progressAmounts(p model.ProgressLog, pages, seconds uint32) (percent, pageAmount, audioSeconds float64) {
	switch p.Unit {
	case model.UnitPages:
		pageAmount = float64(p.Value)
		if pages != 0 {
			percent = 100 * pageAmount / float64(pages)
			audioSeconds = float64(seconds) * min(100, percent) / 100
		}
	case model.UnitAudioSeconds:
		audioSeconds = float64(p.Value)
		if seconds != 0 {
			percent = 100 * audioSeconds / float64(seconds)
			pageAmount = float64(pages) * min(100, percent) / 100
		}
	case model.UnitPercent:
		percent = float64(p.Value)
		pageAmount = float64(pages) * percent / 100
		audioSeconds = float64(seconds) * percent / 100
	case model.UnitAnnotation:
		return 0, 0, 0
	}
	return min(100, percent), pageAmount, audioSeconds
}

func progressView(log model.ProgressLog, note model.ProgressNote, work model.Work, edition model.Edition) ProgressResult {
	res := ProgressResult{
		ProgressLog: log,
		Note:        note.Text,
		NoteKind:    note.Kind,
		AnchorUnit:  note.AnchorUnit,
		Location:    note.Location,
	}
	if log.Unit == model.UnitAnnotation {
		return res
	}
	pages, seconds := readingSize(work, edition)
	percent, amount, _ := progressAmounts(log, pages, seconds)
	res.EstimatedPercent = percent
	res.EstimatedPages = uint32(math.Round(amount))
	return res
}

func (s *Service) LogProgress(userID, workID uint32, in LogProgressInput) (ProgressResult, error) {
	// Decoupled annotations (quotes/thoughts) must use AddNote so they never
	// mutate status, edition, or auto-finish state.
	if in.Unit == model.UnitAnnotation {
		return ProgressResult{}, ErrInvalid
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return ProgressResult{}, err
	}
	log := model.ProgressLog{ReadThroughID: 1, LoggedAt: in.LoggedAt, Unit: in.Unit, Value: in.Value}
	if log.Validate() != nil {
		return ProgressResult{}, ErrInvalid
	}
	now := s.now()
	if log.LoggedAt == 0 {
		log.LoggedAt = now.Unix()
	}
	edID := firstID(in.EditionID, state.active.EditionID, state.book.EditionID)
	work, rawEd, err := s.catalogForUser(userID, workID, edID)
	if err != nil {
		return ProgressResult{}, err
	}
	edition, _ := s.effectiveEditionForUser(workID, edID, userID)
	started := model.Date(0)
	if in.LoggedAt != 0 && state.active.ID == 0 {
		started = dateOf(time.Unix(log.LoggedAt, 0).UTC())
	}
	b := state.book
	previousRead := state.active
	read := state.active
	prevBookEdID := b.EditionID
	prevReadEdID := read.EditionID
	read.UserID, read.WorkID, read.UserBookID = b.UserID, b.WorkID, b.ID
	read.EditionID = edID
	b.EditionID = edID
	clearFormatOverrideOnEditionSwitch(&b.FormatOverride, prevBookEdID, b.EditionID, rawEd.Format)
	clearFormatOverrideOnEditionSwitch(&read.FormatOverride, prevReadEdID, read.EditionID, rawEd.Format)
	b.Status = model.StatusReading
	if !started.Valid() || read.DNFPercent > 100 || b.Validate() != nil {
		return ProgressResult{}, ErrInvalid
	}
	if started != 0 && read.ID == 0 {
		read.StartedDate = started
	}
	if read.StartedDate == 0 && read.ID == 0 {
		read.StartedDate = dateOf(now)
	}
	completed := (in.Unit == model.UnitPercent && in.Value >= 100) ||
		(in.Unit == model.UnitPages && edition.PageCount > 0 && in.Value >= edition.PageCount) ||
		(in.Unit == model.UnitAudioSeconds && edition.AudioSeconds > 0 && in.Value >= edition.AudioSeconds)
	if completed {
		ended := dateOf(time.Unix(log.LoggedAt, 0).UTC())
		if read.StartedDate != 0 && ended < read.StartedDate {
			ended = read.StartedDate
		}
		read.Outcome = model.OutcomeFinished
		read.EndedDate = ended
		b.Status = model.StatusFinished
	}
	if !read.EndedDate.Valid() || (read.StartedDate != 0 && read.EndedDate != 0 && read.EndedDate < read.StartedDate) {
		return ProgressResult{}, ErrInvalid
	}
	b.UpdatedAt = now.Unix()
	if b.ID == 0 {
		b.AddedAt = b.UpdatedAt
	}
	var bookPtr *model.UserBook
	if b != state.book {
		bookPtr = &b
	}
	var readPtr *model.ReadThrough
	if read != previousRead || read.ID == 0 {
		readPtr = &read
	}
	log.ReadThroughID = read.ID
	committed, err := s.st.CommitUserProgress(userID, store.UserProgressCommit{
		Book: bookPtr,
		Read: readPtr,
		Log:  log,
		Note: in.Note,
	})
	if err != nil {
		return ProgressResult{}, err
	}
	res := progressView(committed.Log, model.ProgressNote{Text: in.Note}, work, edition)
	res.AutoFinished = completed
	return res, nil
}

func (s *Service) RateAndReview(userID, workID uint32, in RateReviewInput) (model.UserBook, error) {
	var cleanedTranslator string
	if in.Translator != nil {
		var err error
		cleanedTranslator, err = sanitizeTranslator(*in.Translator)
		if err != nil {
			return model.UserBook{}, err
		}
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	b := state.book
	b.Rating, b.ReviewHasSpoilers = in.Rating, in.ReviewHasSpoilers
	b.UpdatedAt = s.now().Unix()
	if b.ID == 0 {
		b.AddedAt = b.UpdatedAt
	}
	translator := state.text.Translator
	if in.Translator != nil {
		translator = cleanedTranslator
	}
	return s.st.CommitUserBookAndText(userID, b, model.UserBookText{
		UserBookID:         b.ID,
		ReviewText:         in.ReviewText,
		PrivateNotes:       in.PrivateNotes,
		ContentWarningNote: in.ContentWarningNote,
		Translator:         translator,
	})
}

func (s *Service) SetOverrides(userID, workID uint32, in OverridesInput) (model.UserBook, error) {
	if !model.ValidProfileOverride(in.ProfileOverrideMask, in.ProfileOverride) ||
		!in.ToneOverride.Valid() || (!in.ToneOverridden && in.ToneOverride != 0) {
		return model.UserBook{}, ErrInvalid
	}
	return s.editBook(userID, workID, func(b *model.UserBook) {
		b.ProfileOverrideMask, b.ProfileOverride = in.ProfileOverrideMask, in.ProfileOverride
		b.ToneOverridden, b.ToneOverride = in.ToneOverridden, in.ToneOverride
	})
}

// SetUserBookFormatOverride sets (or clears when f == model.FormatUnknown) the
// book-level format override on a live book in userID's library.
func (s *Service) SetUserBookFormatOverride(userID, workID uint32, f model.Format) error {
	if !f.Valid() {
		return ErrInvalid
	}
	_, err := s.editBook(userID, workID, func(b *model.UserBook) {
		b.FormatOverride = f
	})
	return err
}

// SetReadThroughFormatOverride sets (or clears when f == model.FormatUnknown)
// the per-read format override on an owned ReadThrough of a live book in
// userID's library.
func (s *Service) SetReadThroughFormatOverride(userID, readID uint32, f model.Format) error {
	if !f.Valid() {
		return ErrInvalid
	}
	if readID == 0 {
		return ErrNotFound
	}
	defer s.lockUser(userID)()
	var rt model.ReadThrough
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		r, ok := v.GetReadThrough(readID)
		if !ok {
			return ErrNotFound
		}
		b, ok := v.GetBookByID(r.UserBookID)
		if !ok || !isLiveBook(b) {
			return ErrNotFound
		}
		rt = r
		return nil
	})
	if err != nil {
		return err
	}
	rt.FormatOverride = f
	_, err = s.st.PutReadThrough(userID, rt)
	return err
}

// SetUserBookTranslator updates (or clears when empty/spaces) the private
// book-level translator note on a live book without disturbing review or notes.
func (s *Service) SetUserBookTranslator(userID, workID uint32, translator string) error {
	cleaned, err := sanitizeTranslator(translator)
	if err != nil {
		return err
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return err
	}
	text := state.text
	text.UserBookID = state.book.ID
	text.Translator = cleaned
	return s.st.PutUserBookText(userID, text)
}

// SetReadThroughTranslator updates (or clears when empty/spaces) the private
// per-read translator note on an owned ReadThrough of a live book.
func (s *Service) SetReadThroughTranslator(userID, workID, readThroughID uint32, translator string) error {
	if readThroughID == 0 {
		return ErrNotFound
	}
	cleaned, err := sanitizeTranslator(translator)
	if err != nil {
		return err
	}
	defer s.lockUser(userID)()
	err = s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		b, ok := v.GetBook(workID)
		if !ok || !isLiveBook(b) {
			return ErrNotFound
		}
		found := false
		v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
			if r.ID == readThroughID {
				found = true
				return false
			}
			return true
		})
		if !found {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.st.PutReadThroughTranslator(userID, readThroughID, cleaned)
}

type PatchBookInput struct {
	Rating              *model.Rating
	ReviewHasSpoilers   *bool
	ReviewText          *string
	PrivateNotes        *string
	ContentWarningNote  *string
	Translator          *string
	ProfileOverrideMask *uint8
	ProfileOverride     *model.ReadingProfile
	ToneOverridden      *bool
	ToneOverride        *model.ToneMask
	ClearToneOverride   *bool
	Favorite            *bool
	FavoriteRank        *uint8
}

func validateTaxonomyAndFavoritePatch(
	profileMask *uint8,
	profileOverride *model.ReadingProfile,
	toneOverridden *bool,
	toneOverride *model.ToneMask,
	clearToneOverride *bool,
	favorite *bool,
	favoriteRank *uint8,
) error {
	if profileMask != nil && *profileMask&^model.ProfileOverrideAllMask != 0 {
		return ErrInvalid
	}
	if profileMask != nil && profileOverride != nil && !model.ValidProfileOverride(*profileMask, *profileOverride) {
		return ErrInvalid
	}
	if toneOverride != nil && !toneOverride.Valid() {
		return ErrInvalid
	}
	if clearToneOverride != nil && *clearToneOverride {
		if (toneOverridden != nil && *toneOverridden) || (toneOverride != nil && *toneOverride != 0) {
			return ErrInvalid
		}
	}
	if favoriteRank != nil && *favoriteRank > model.MaxPinnedFavorites {
		return ErrInvalid
	}
	if favorite != nil && !*favorite && favoriteRank != nil && *favoriteRank > 0 {
		return ErrInvalid
	}
	return nil
}

func applyTaxonomyPatch(
	b *model.UserBook,
	profileMask *uint8,
	profileOverride *model.ReadingProfile,
	toneOverridden *bool,
	toneOverride *model.ToneMask,
	clearToneOverride *bool,
) (touched bool, err error) {
	if profileMask != nil {
		b.ProfileOverrideMask = *profileMask
		if profileOverride != nil {
			b.ProfileOverride = *profileOverride
		} else {
			b.ProfileOverride &= model.ReadingProfile(model.SpreadProfileOverrideMask(*profileMask))
		}
		touched = true
	} else if profileOverride != nil {
		if !model.ValidProfileOverride(b.ProfileOverrideMask, *profileOverride) {
			return false, ErrInvalid
		}
		b.ProfileOverride = *profileOverride
		touched = true
	}
	if clearToneOverride != nil && *clearToneOverride {
		b.ToneOverridden, b.ToneOverride = false, 0
		touched = true
	}
	if toneOverridden != nil {
		b.ToneOverridden = *toneOverridden
		if !*toneOverridden && toneOverride == nil {
			b.ToneOverride = 0
		}
		touched = true
	}
	if toneOverride != nil {
		b.ToneOverride = *toneOverride
		touched = true
	}
	return touched, nil
}

// displacedFavoriteBooks returns copies of any other live books in userID's
// library currently holding rank (> 0) with FavoriteRank cleared to 0.
// Caller must hold s.lockUser(userID).
func (s *Service) displacedFavoriteBooks(userID, workID uint32, rank uint8, now int64) ([]model.UserBook, error) {
	if rank == 0 {
		return nil, nil
	}
	var displaced []model.UserBook
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.Books(func(other model.UserBook) bool {
			if isLiveBook(other) && other.WorkID != workID && other.FavoriteRank == rank {
				other.FavoriteRank = 0
				other.UpdatedAt = now
				displaced = append(displaced, other)
			}
			return true
		})
		return nil
	})
	return displaced, err
}

// commitBookBundle atomically commits target along with any displaced pinned
// favorite books and optional text, read-through, DNF reason, and read
// translator updates in a single store.CommitUserBookBundle call (one opBatch
// WAL frame, one fsync, one slot.mu write lock hold, all-or-nothing rollback).
// Caller must hold s.lockUser(userID).
func (s *Service) commitBookBundle(
	userID, workID uint32,
	target model.UserBook,
	pinRank uint8,
	text *model.UserBookText,
	read *model.ReadThrough,
	dnfReason *string,
	readTranslator *string,
) (model.UserBook, error) {
	if pinRank > model.MaxPinnedFavorites {
		return model.UserBook{}, ErrInvalid
	}
	if target.DeletedAt != 0 {
		return model.UserBook{}, ErrNotFound
	}
	now := s.now().Unix()
	target.UserID = userID
	target.WorkID = workID
	if pinRank > 0 {
		target.Favorite = true
		target.FavoriteRank = pinRank
	}
	target.UpdatedAt = now
	if target.ID == 0 {
		target.AddedAt = now
	}
	if target.Validate() != nil {
		return model.UserBook{}, ErrInvalid
	}

	displaced, err := s.displacedFavoriteBooks(userID, workID, pinRank, now)
	if err != nil {
		return model.UserBook{}, err
	}

	bundle := store.UserBookBundle{
		Books: append(displaced, target),
	}
	if text != nil {
		t := *text
		if t.UserBookID == 0 {
			t.UserBookID = target.ID
		}
		bundle.Texts = []model.UserBookText{t}
	}
	if read != nil {
		r := *read
		if r.UserBookID == 0 {
			r.UserBookID = target.ID
		}
		bundle.Reads = []model.ReadThrough{r}
	}
	if dnfReason != nil {
		var rid uint32
		if read != nil {
			rid = read.ID
		}
		bundle.DNFReasons = []store.ReadReasonUpdate{{
			ReadThroughID: rid,
			Text:          *dnfReason,
		}}
	}
	if readTranslator != nil {
		var rid uint32
		if read != nil {
			rid = read.ID
		}
		bundle.ReadTranslators = []store.ReadTranslatorUpdate{{
			ReadThroughID: rid,
			Text:          *readTranslator,
		}}
	}

	res, err := s.st.CommitUserBookBundle(userID, bundle)
	if err != nil {
		return model.UserBook{}, err
	}
	return res.Books[len(res.Books)-1], nil
}

// applyFavoriteRank atomically persists target with FavoriteRank = rank (setting
// Favorite = true whenever rank > 0) and clears FavoriteRank = 0 on any other
// live book holding the same rank in a single store.CommitUserBookBundle call
// so there are never transient duplicate pinned ranks.
// Caller must hold s.lockUser(userID).
func (s *Service) applyFavoriteRank(userID, workID uint32, target model.UserBook, rank uint8) (model.UserBook, error) {
	target.FavoriteRank = rank
	if rank > 0 {
		target.Favorite = true
	}
	return s.commitBookBundle(userID, workID, target, rank, nil, nil, nil, nil)
}

// SetFavorite updates a live book's Favorite flag and optional pinned
// FavoriteRank (0..model.MaxPinnedFavorites). Pinning rank > 0 automatically
// sets Favorite = true and atomically displaces any other live book holding
// that rank. Setting favorite = false with rank > 0 returns ErrInvalid.
func (s *Service) SetFavorite(userID, workID uint32, favorite bool, rank uint8) (model.UserBook, error) {
	if rank > model.MaxPinnedFavorites || (!favorite && rank > 0) {
		return model.UserBook{}, ErrInvalid
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	b := state.book
	b.Favorite = favorite
	if !favorite {
		b.FavoriteRank = 0
	}
	if rank > 0 {
		return s.applyFavoriteRank(userID, workID, b, rank)
	}
	b.FavoriteRank = 0
	return s.saveBook(b)
}

func (s *Service) PatchRateReviewAndOverrides(userID, workID uint32, in PatchBookInput) (model.UserBook, error) {
	if (in.Rating != nil && !in.Rating.Valid()) ||
		validateTaxonomyAndFavoritePatch(
			in.ProfileOverrideMask, in.ProfileOverride,
			in.ToneOverridden, in.ToneOverride, in.ClearToneOverride,
			in.Favorite, in.FavoriteRank,
		) != nil {
		return model.UserBook{}, ErrInvalid
	}
	var cleanedTranslator string
	if in.Translator != nil {
		var err error
		cleanedTranslator, err = sanitizeTranslator(*in.Translator)
		if err != nil {
			return model.UserBook{}, err
		}
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	b, text := state.book, state.text
	text.UserBookID = b.ID
	touchBook, touchText := false, false
	if in.Rating != nil {
		b.Rating, touchBook = *in.Rating, true
	}
	if in.ReviewHasSpoilers != nil {
		b.ReviewHasSpoilers, touchBook = *in.ReviewHasSpoilers, true
	}
	if in.ReviewText != nil {
		text.ReviewText, touchText = *in.ReviewText, true
	}
	if in.PrivateNotes != nil {
		text.PrivateNotes, touchText = *in.PrivateNotes, true
	}
	if in.ContentWarningNote != nil {
		text.ContentWarningNote, touchText = *in.ContentWarningNote, true
	}
	if in.Translator != nil {
		text.Translator, touchText = cleanedTranslator, true
	}
	taxTouched, err := applyTaxonomyPatch(
		&b,
		in.ProfileOverrideMask, in.ProfileOverride,
		in.ToneOverridden, in.ToneOverride, in.ClearToneOverride,
	)
	if err != nil {
		return model.UserBook{}, err
	}
	if taxTouched {
		touchBook = true
	}
	if in.Favorite != nil {
		b.Favorite, touchBook = *in.Favorite, true
		if !*in.Favorite {
			b.FavoriteRank = 0
		}
	}
	pinRank := uint8(0)
	if in.FavoriteRank != nil {
		b.FavoriteRank, touchBook = *in.FavoriteRank, true
		if *in.FavoriteRank > 0 {
			b.Favorite = true
			pinRank = *in.FavoriteRank
		}
	}
	if touchBook && b.Validate() != nil {
		return model.UserBook{}, ErrInvalid
	}
	if touchBook && touchText {
		return s.commitBookBundle(userID, workID, b, pinRank, &text, nil, nil, nil)
	}
	if touchBook {
		if pinRank > 0 {
			return s.applyFavoriteRank(userID, workID, b, pinRank)
		}
		if b, err = s.saveBook(b); err != nil {
			return model.UserBook{}, err
		}
	}
	if touchText {
		if err = s.st.PutUserBookText(userID, text); err != nil {
			return b, err
		}
	}
	return b, nil
}

// UpdateBookInput specifies fields for a non-destructive atomic partial update
// of an existing library book. Nil pointer fields are left unchanged.
type UpdateBookInput struct {
	Status              *model.Status
	EditionID           *uint32
	FormatOverride      *model.Format
	Shelves             *uint64
	OwnedFormats        *model.OwnedFormats
	StartedDate         *model.Date
	EndedDate           *model.Date
	DNFKind             *model.DNFKind
	DNFPercent          *uint8
	DNFPages            *uint32
	DNFReason           *string
	ReadTranslator      *string
	ReadRating          *model.Rating
	Reflection          *string
	Rating              *model.Rating
	ReviewHasSpoilers   *bool
	ReviewText          *string
	PrivateNotes        *string
	ContentWarningNote  *string
	Translator          *string
	ProfileOverrideMask *uint8
	ProfileOverride     *model.ReadingProfile
	ToneOverridden      *bool
	ToneOverride        *model.ToneMask
	ClearToneOverride   *bool
	Favorite            *bool
	FavoriteRank        *uint8
}

// UpdateBook atomically updates only the explicitly supplied fields on an
// existing live UserBook (and optionally its active ReadThrough / text / DNF
// reason / read translator) without AddBook's overwrite behavior. Returns
// ErrNotFound if the work is missing or soft-deleted.
func (s *Service) UpdateBook(userID, workID uint32, in UpdateBookInput) (model.UserBook, error) {
	if (in.Status != nil && !in.Status.Valid()) ||
		(in.FormatOverride != nil && !in.FormatOverride.Valid()) ||
		(in.OwnedFormats != nil && !in.OwnedFormats.Valid()) ||
		(in.StartedDate != nil && !in.StartedDate.Valid()) ||
		(in.EndedDate != nil && !in.EndedDate.Valid()) ||
		(in.DNFKind != nil && !in.DNFKind.Valid()) ||
		(in.DNFPercent != nil && *in.DNFPercent > 100) ||
		(in.DNFReason != nil && len(*in.DNFReason) > MaxDNFReasonBytes) ||
		(in.ReadRating != nil && !in.ReadRating.Valid()) ||
		(in.Reflection != nil && len(*in.Reflection) > MaxReflectionBytes) ||
		(in.Rating != nil && !in.Rating.Valid()) ||
		validateTaxonomyAndFavoritePatch(
			in.ProfileOverrideMask, in.ProfileOverride,
			in.ToneOverridden, in.ToneOverride, in.ClearToneOverride,
			in.Favorite, in.FavoriteRank,
		) != nil {
		return model.UserBook{}, ErrInvalid
	}
	var cleanedTranslator string
	if in.Translator != nil {
		var err error
		cleanedTranslator, err = sanitizeTranslator(*in.Translator)
		if err != nil {
			return model.UserBook{}, err
		}
	}
	var cleanedReadTranslator *string
	if in.ReadTranslator != nil {
		tr, err := sanitizeTranslator(*in.ReadTranslator)
		if err != nil {
			return model.UserBook{}, err
		}
		cleanedReadTranslator = &tr
	}
	var edID uint32
	var selectedEd model.Edition
	if in.EditionID != nil && *in.EditionID != 0 {
		edID = *in.EditionID
		var err error
		_, selectedEd, err = s.catalogForUser(userID, workID, edID)
		if err != nil {
			return model.UserBook{}, err
		}
	}
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	b, read, text := state.book, state.active, state.text
	text.UserBookID = b.ID
	touchBook, touchText, readChanged := false, false, false

	if in.Shelves != nil {
		if *in.Shelves&^state.shelves != 0 {
			return model.UserBook{}, ErrInvalid
		}
		b.Shelves, touchBook = *in.Shelves, true
	}
	if in.OwnedFormats != nil {
		b.OwnedFormats, touchBook = *in.OwnedFormats, true
	}
	if edID != 0 {
		clearFormatOverrideOnEditionSwitch(&b.FormatOverride, b.EditionID, edID, selectedEd.Format)
		b.EditionID, touchBook = edID, true
	}
	if in.FormatOverride != nil {
		b.FormatOverride, touchBook = *in.FormatOverride, true
	}
	if in.Rating != nil {
		b.Rating, touchBook = *in.Rating, true
	}
	if in.ReviewHasSpoilers != nil {
		b.ReviewHasSpoilers, touchBook = *in.ReviewHasSpoilers, true
	}
	if in.ReviewText != nil {
		text.ReviewText, touchText = *in.ReviewText, true
	}
	if in.PrivateNotes != nil {
		text.PrivateNotes, touchText = *in.PrivateNotes, true
	}
	if in.ContentWarningNote != nil {
		text.ContentWarningNote, touchText = *in.ContentWarningNote, true
	}
	if in.Translator != nil {
		text.Translator, touchText = cleanedTranslator, true
	}
	taxTouched, err := applyTaxonomyPatch(
		&b,
		in.ProfileOverrideMask, in.ProfileOverride,
		in.ToneOverridden, in.ToneOverride, in.ClearToneOverride,
	)
	if err != nil {
		return model.UserBook{}, err
	}
	if taxTouched {
		touchBook = true
	}
	if in.Favorite != nil {
		b.Favorite, touchBook = *in.Favorite, true
		if !*in.Favorite {
			b.FavoriteRank = 0
		}
	}
	pinRank := uint8(0)
	if in.FavoriteRank != nil {
		b.FavoriteRank, touchBook = *in.FavoriteRank, true
		if *in.FavoriteRank > 0 {
			b.Favorite = true
			pinRank = *in.FavoriteRank
		}
	}

	if in.Status != nil {
		var started, ended model.Date
		if in.StartedDate != nil {
			started = *in.StartedDate
		}
		if in.EndedDate != nil {
			ended = *in.EndedDate
		}
		switch *in.Status {
		case model.StatusReading, model.StatusFinished, model.StatusDNF:
			isTerminal := *in.Status == model.StatusFinished || *in.Status == model.StatusDNF
			if isTerminal && *in.Status == b.Status && state.active.ID == 0 && started == 0 && ended == 0 {
				if in.DNFKind != nil || in.DNFPercent != nil || in.DNFPages != nil || in.DNFReason != nil ||
					in.ReadTranslator != nil || in.ReadRating != nil || in.Reflection != nil {
					return model.UserBook{}, ErrInvalid
				}
				break
			}
			if *in.Status != model.StatusDNF && in.DNFKind != nil && *in.DNFKind != model.DNFUnspecified {
				return model.UserBook{}, ErrInvalid
			}
			if *in.Status == model.StatusDNF {
				if in.DNFKind != nil {
					read.DNFKind = *in.DNFKind
				}
				if in.DNFPercent != nil {
					read.DNFPercent = *in.DNFPercent
				}
				if in.DNFPages != nil {
					read.DNFPages = *in.DNFPages
				}
			}
			if in.ReadRating != nil {
				read.Rating = *in.ReadRating
			}
			if in.Reflection != nil {
				read.Reflection = *in.Reflection
			}
			b, read, readChanged, err = s.prepareReading(b, read, *in.Status, edID, started, ended)
			if err != nil {
				return model.UserBook{}, err
			}
			if *in.Status == model.StatusReading && started != 0 && read.StartedDate != started {
				read.StartedDate = started
				readChanged = true
			}
			if read != state.active || read.ID == 0 || cleanedReadTranslator != nil {
				readChanged = true
			}
			if read.StartedDate != 0 && read.EndedDate != 0 && read.EndedDate < read.StartedDate {
				return model.UserBook{}, ErrInvalid
			}
			touchBook = true
		case model.StatusPaused, model.StatusTBR:
			if in.DNFKind != nil && *in.DNFKind != model.DNFUnspecified {
				return model.UserBook{}, ErrInvalid
			}
			b.Status, touchBook = *in.Status, true
			if edID != 0 && state.active.ID != 0 && state.active.EditionID != edID {
				clearFormatOverrideOnEditionSwitch(&read.FormatOverride, read.EditionID, edID, selectedEd.Format)
				read.EditionID = edID
				readChanged = true
			}
			if in.ReadRating != nil || in.Reflection != nil || cleanedReadTranslator != nil {
				if state.active.ID == 0 {
					return model.UserBook{}, ErrInvalid
				}
				if in.ReadRating != nil {
					read.Rating = *in.ReadRating
				}
				if in.Reflection != nil {
					read.Reflection = *in.Reflection
				}
				readChanged = true
			}
		}
	} else {
		if edID != 0 && state.active.ID != 0 && state.active.EditionID != edID {
			clearFormatOverrideOnEditionSwitch(&read.FormatOverride, read.EditionID, edID, selectedEd.Format)
			read.EditionID = edID
			readChanged = true
		}
		if in.StartedDate != nil || in.EndedDate != nil || in.DNFKind != nil ||
			in.DNFPercent != nil || in.DNFPages != nil || in.DNFReason != nil ||
			cleanedReadTranslator != nil || in.ReadRating != nil || in.Reflection != nil {
			if state.active.ID == 0 {
				return model.UserBook{}, ErrInvalid
			}
			if in.StartedDate != nil {
				read.StartedDate = *in.StartedDate
			}
			if in.EndedDate != nil {
				read.EndedDate = *in.EndedDate
			}
			if in.DNFKind != nil {
				if read.Outcome != model.OutcomeDNF && *in.DNFKind != model.DNFUnspecified {
					return model.UserBook{}, ErrInvalid
				}
				read.DNFKind = *in.DNFKind
			}
			if in.DNFPercent != nil {
				read.DNFPercent = *in.DNFPercent
			}
			if in.DNFPages != nil {
				read.DNFPages = *in.DNFPages
			}
			if in.ReadRating != nil {
				read.Rating = *in.ReadRating
			}
			if in.Reflection != nil {
				read.Reflection = *in.Reflection
			}
			if read.Validate() != nil {
				return model.UserBook{}, ErrInvalid
			}
			readChanged = true
		}
	}
	if (in.DNFReason != nil || cleanedReadTranslator != nil) && !readChanged {
		return model.UserBook{}, ErrInvalid
	}
	if readChanged && read.Outcome != model.OutcomeDNF && read.DNFKind != model.DNFUnspecified {
		return model.UserBook{}, ErrInvalid
	}
	if touchBook && b.Validate() != nil {
		return model.UserBook{}, ErrInvalid
	}
	if !touchBook && !touchText && !readChanged {
		return b, nil
	}
	if readChanged {
		var textPtr *model.UserBookText
		if touchText {
			textPtr = &text
		}
		return s.commitBookBundle(userID, workID, b, pinRank, textPtr, &read, in.DNFReason, cleanedReadTranslator)
	}
	if touchBook && touchText {
		return s.commitBookBundle(userID, workID, b, pinRank, &text, nil, nil, nil)
	}
	if touchBook {
		if pinRank > 0 {
			return s.applyFavoriteRank(userID, workID, b, pinRank)
		}
		return s.saveBook(b)
	}
	if err = s.st.PutUserBookText(userID, text); err != nil {
		return b, err
	}
	return b, nil
}

func (s *Service) SetOwnedFormats(userID, workID uint32, owned model.OwnedFormats) (model.UserBook, error) {
	return s.editBook(userID, workID, func(b *model.UserBook) { b.OwnedFormats = owned })
}

// ChangeEdition switches the user's selected edition for a book already in
// their library without overwriting rating, review, shelves, or read history.
// When switching to a different edition whose concrete format is known
// (editionID != prevEditionID && ed.Format != model.FormatUnknown), any stale
// book-level FormatOverride is cleared; same-edition resubmissions and
// formatless editions preserve the existing FormatOverride.
// If an in-progress read-through exists, its edition ID is updated as well
// using the same edition-switch rule (leaving historical reads untouched).
func (s *Service) ChangeEdition(userID, workID, editionID uint32) (model.UserBook, error) {
	defer s.lockUser(userID)()
	if editionID == 0 {
		return model.UserBook{}, ErrInvalid
	}
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	_, ed, err := s.catalogForUser(userID, workID, editionID)
	if err != nil {
		return model.UserBook{}, err
	}
	b := state.book
	clearFormatOverrideOnEditionSwitch(&b.FormatOverride, b.EditionID, editionID, ed.Format)
	b.EditionID = editionID
	if state.active.ID != 0 {
		rt := state.active
		clearFormatOverrideOnEditionSwitch(&rt.FormatOverride, rt.EditionID, editionID, ed.Format)
		rt.EditionID = editionID
		b.UpdatedAt = s.now().Unix()
		b, _, err = s.st.CommitUserBookAndRead(userID, b, rt)
		return b, err
	}
	return s.saveBook(b)
}

// RemoveBook soft-deletes a live book from userID's library by setting
// DeletedAt = now and clearing FavoriteRank = 0 (preserving Favorite for
// RestoreBook without reserving a pinned slot). Returns ErrNotFound if the
// book is absent, or if it is already soft-deleted and wipeText is false.
//
// When wipeText is true, RemoveBook also scrubs all user-authored free text
// attached to the book inside the same user lock:
//   - UserBookText (ReviewText, PrivateNotes, ContentWarningNote, Translator)
//   - ReadThrough.Reflection, DNFReason, and ReadTranslator on every read-through of the book
//   - Every ProgressNote record on every progress log of those read-throughs
//
// Wipe operations are committed atomically via store.CommitUserBookBundle: when
// the total sub-operation count fits within store.ImportBatchMaxOps (256), the
// soft-deleted UserBook and all wipe ops commit in one single bundle; when it
// exceeds 256, wipe chunks commit first and the soft-deleted UserBook commits
// in the final chunk. Calling RemoveBook(userID, workID, true) on an already
// soft-deleted book is idempotent and resumable, scrubbing any lingering text
// and returning nil once clean.
func (s *Service) RemoveBook(userID, workID uint32, wipeText bool) error {
	defer s.lockUser(userID)()
	var (
		b               model.UserBook
		texts           []model.UserBookText
		reads           []model.ReadThrough
		reasons         []store.ReadReasonUpdate
		readTranslators []store.ReadTranslatorUpdate
		notes           []store.ProgressNoteUpdate
	)
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		var ok bool
		b, ok = v.GetBook(workID)
		if !ok || b.ID == 0 {
			return ErrNotFound
		}
		if !isLiveBook(b) && !wipeText {
			return ErrNotFound
		}
		if !wipeText {
			return nil
		}
		if t, ok := v.BookText(b.ID); ok && (t.ReviewText != "" || t.PrivateNotes != "" || t.ContentWarningNote != "" || t.Translator != "") {
			texts = append(texts, model.UserBookText{UserBookID: b.ID})
		}
		v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
			if r.Reflection != "" {
				r.Reflection = ""
				reads = append(reads, r)
			}
			if reason, ok := v.DNFReason(r.ID); ok && reason != "" {
				reasons = append(reasons, store.ReadReasonUpdate{ReadThroughID: r.ID, Text: ""})
			}
			if tr, ok := v.ReadTranslator(r.ID); ok && tr != "" {
				readTranslators = append(readTranslators, store.ReadTranslatorUpdate{ReadThroughID: r.ID, Text: ""})
			}
			v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
				if note, ok := v.ProgressNoteRecord(p.ID); ok && note != (model.ProgressNote{}) {
					notes = append(notes, store.ProgressNoteUpdate{ProgressLogID: p.ID, Note: model.ProgressNote{}})
				}
				return true
			})
			return true
		})
		return nil
	})
	if err != nil {
		return err
	}

	needBookUpdate := b.DeletedAt == 0 || b.FavoriteRank != 0
	if needBookUpdate {
		now := s.now().Unix()
		if b.DeletedAt == 0 {
			b.DeletedAt = now
		}
		b.FavoriteRank = 0
		b.UpdatedAt = now
	}
	if !wipeText {
		_, err := s.st.PutUserBook(userID, b)
		return err
	}

	wipeOps := len(texts) + len(reads) + len(reasons) + len(readTranslators) + len(notes)
	totalOps := wipeOps
	if needBookUpdate {
		totalOps++
	}
	if totalOps == 0 {
		return nil
	}
	if totalOps <= store.ImportBatchMaxOps {
		bundle := store.UserBookBundle{
			Texts:           texts,
			Reads:           reads,
			DNFReasons:      reasons,
			ReadTranslators: readTranslators,
			Notes:           notes,
		}
		if needBookUpdate {
			bundle.Books = []model.UserBook{b}
		}
		_, err := s.st.CommitUserBookBundle(userID, bundle)
		return err
	}

	// Oversized wipe (> store.ImportBatchMaxOps): commit wipe chunks first and
	// include the soft-deleted UserBook in the final chunk.
	ti, ri, di, rti, ni := 0, 0, 0, 0, 0
	for ti < len(texts) || ri < len(reads) || di < len(reasons) || rti < len(readTranslators) || ni < len(notes) {
		var chunk store.UserBookBundle
		rem := store.ImportBatchMaxOps
		if n := min(rem, len(texts)-ti); n > 0 {
			chunk.Texts = texts[ti : ti+n]
			ti += n
			rem -= n
		}
		if n := min(rem, len(reads)-ri); n > 0 {
			chunk.Reads = reads[ri : ri+n]
			ri += n
			rem -= n
		}
		if n := min(rem, len(reasons)-di); n > 0 {
			chunk.DNFReasons = reasons[di : di+n]
			di += n
			rem -= n
		}
		if n := min(rem, len(readTranslators)-rti); n > 0 {
			chunk.ReadTranslators = readTranslators[rti : rti+n]
			rti += n
			rem -= n
		}
		if n := min(rem, len(notes)-ni); n > 0 {
			chunk.Notes = notes[ni : ni+n]
			ni += n
			rem -= n
		}
		moreWipes := ti < len(texts) || ri < len(reads) || di < len(reasons) || rti < len(readTranslators) || ni < len(notes)
		if !moreWipes && needBookUpdate && rem > 0 {
			chunk.Books = []model.UserBook{b}
			needBookUpdate = false
		}
		if _, err := s.st.CommitUserBookBundle(userID, chunk); err != nil {
			return err
		}
	}
	if needBookUpdate {
		_, err := s.st.CommitUserBookBundle(userID, store.UserBookBundle{Books: []model.UserBook{b}})
		return err
	}
	return nil
}

// RestoreBook clears DeletedAt = 0 (and ensures FavoriteRank = 0 so no
// displaced pinned slot is resurrected) on a soft-deleted book. Returns
// ErrNotFound if the book is absent or not currently soft-deleted.
func (s *Service) RestoreBook(userID, workID uint32) error {
	defer s.lockUser(userID)()
	var b model.UserBook
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		var ok bool
		b, ok = v.GetBook(workID)
		if !ok || b.DeletedAt == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.DeletedAt = 0
	b.FavoriteRank = 0
	_, err = s.saveBook(b)
	return err
}

// ReadThroughPatch specifies partial updates to a single owned ReadThrough.
// Nil pointer fields are left unchanged.
type ReadThroughPatch struct {
	EditionID   *uint32
	DNFKind     *model.DNFKind
	DNFPercent  *uint8
	DNFPages    *uint32
	DNFReason   *string
	Translator  *string
	Rating      *model.Rating
	Reflection  *string
	StartedDate *model.Date
	EndedDate   *model.Date
}

// UpdateReadThrough validates ownership and updates an individual ReadThrough
// (and optional DNFReason / Translator) on a live book in userID's library.
// Per-read Rating is independent of UserBook.Rating (0 stays unset).
func (s *Service) UpdateReadThrough(userID, workID, readThroughID uint32, in ReadThroughPatch) (model.ReadThrough, error) {
	if readThroughID == 0 {
		return model.ReadThrough{}, ErrNotFound
	}
	if (in.EditionID != nil && *in.EditionID == 0) ||
		(in.DNFKind != nil && !in.DNFKind.Valid()) ||
		(in.DNFPercent != nil && *in.DNFPercent > 100) ||
		(in.DNFReason != nil && len(*in.DNFReason) > MaxDNFReasonBytes) ||
		(in.Rating != nil && !in.Rating.Valid()) ||
		(in.Reflection != nil && len(*in.Reflection) > MaxReflectionBytes) ||
		(in.StartedDate != nil && !in.StartedDate.Valid()) ||
		(in.EndedDate != nil && !in.EndedDate.Valid()) {
		return model.ReadThrough{}, ErrInvalid
	}
	var cleanedTranslator *string
	if in.Translator != nil {
		tr, err := sanitizeTranslator(*in.Translator)
		if err != nil {
			return model.ReadThrough{}, err
		}
		cleanedTranslator = &tr
	}
	var selectedEd model.Edition
	if in.EditionID != nil {
		var err error
		_, selectedEd, err = s.catalogForUser(userID, workID, *in.EditionID)
		if err != nil {
			return model.ReadThrough{}, err
		}
	}
	defer s.lockUser(userID)()
	var (
		b  model.UserBook
		rt model.ReadThrough
	)
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		var ok bool
		b, ok = v.GetBook(workID)
		if !ok || !isLiveBook(b) {
			return ErrNotFound
		}
		found := false
		v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
			if r.ID == readThroughID {
				rt = r
				found = true
				return false
			}
			return true
		})
		if !found {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return model.ReadThrough{}, err
	}
	orig := rt
	if in.EditionID != nil {
		clearFormatOverrideOnEditionSwitch(&rt.FormatOverride, rt.EditionID, *in.EditionID, selectedEd.Format)
		rt.EditionID = *in.EditionID
	}
	if in.DNFKind != nil {
		if rt.Outcome != model.OutcomeDNF && *in.DNFKind != model.DNFUnspecified {
			return model.ReadThrough{}, ErrInvalid
		}
		rt.DNFKind = *in.DNFKind
	}
	if in.DNFPercent != nil {
		rt.DNFPercent = *in.DNFPercent
	}
	if in.DNFPages != nil {
		rt.DNFPages = *in.DNFPages
	}
	if in.Rating != nil {
		rt.Rating = *in.Rating
	}
	if in.Reflection != nil {
		rt.Reflection = *in.Reflection
	}
	if in.StartedDate != nil {
		rt.StartedDate = *in.StartedDate
	}
	if in.EndedDate != nil {
		rt.EndedDate = *in.EndedDate
	}
	if rt.Validate() != nil {
		return model.ReadThrough{}, ErrInvalid
	}
	readChanged := rt != orig
	if !readChanged && in.DNFReason == nil && cleanedTranslator == nil {
		return rt, nil
	}
	if readChanged && (in.DNFReason != nil || cleanedTranslator != nil) {
		b.UpdatedAt = s.now().Unix()
		_, committedRead, err := s.st.CommitUserBookReading(userID, store.UserBookReadingCommit{
			Book:           b,
			Read:           &rt,
			DNFReason:      in.DNFReason,
			ReadTranslator: cleanedTranslator,
		})
		return committedRead, err
	}
	if readChanged {
		return s.st.PutReadThrough(userID, rt)
	}
	if in.DNFReason != nil && cleanedTranslator != nil {
		_, err := s.st.CommitUserBookBundle(userID, store.UserBookBundle{
			DNFReasons:      []store.ReadReasonUpdate{{ReadThroughID: rt.ID, Text: *in.DNFReason}},
			ReadTranslators: []store.ReadTranslatorUpdate{{ReadThroughID: rt.ID, Text: *cleanedTranslator}},
		})
		if err != nil {
			return model.ReadThrough{}, err
		}
		return rt, nil
	}
	if in.DNFReason != nil {
		if err := s.st.PutReadThroughReason(userID, rt.ID, *in.DNFReason); err != nil {
			return model.ReadThrough{}, err
		}
		return rt, nil
	}
	if err := s.st.PutReadThroughTranslator(userID, rt.ID, *cleanedTranslator); err != nil {
		return model.ReadThrough{}, err
	}
	return rt, nil
}

// AddNoteInput attaches a decoupled reading note (thought or quote) as a
// UnitAnnotation ProgressLog + ProgressNote to an owned ReadThrough of a live
// book without mutating UserBook.Status, EditionID, or progress analytics.
type AddNoteInput struct {
	WorkID        uint32
	ReadThroughID uint32
	Kind          model.NoteKind
	Location      string
	AnchorUnit    model.ProgressUnit
	AnchorValue   uint32
	Text          string
	LoggedAt      int64
}

// NoteEntry represents one persisted reading note or quote returned by AddNote
// and ListNotes.
type NoteEntry struct {
	LogID         uint32             `json:"log_id"`
	WorkID        uint32             `json:"work_id"`
	WorkTitle     string             `json:"work_title,omitempty"`
	WorkAuthors   []string           `json:"work_authors,omitempty"`
	EditionID     uint32             `json:"edition_id,omitempty"`
	ReadThroughID uint32             `json:"read_through_id"`
	LoggedAt      int64              `json:"logged_at"`
	Unit          model.ProgressUnit `json:"unit"`
	AnchorUnit    model.ProgressUnit `json:"anchor_unit"`
	AnchorValue   uint32             `json:"anchor_value,omitempty"`
	Kind          model.NoteKind     `json:"kind"`
	Location      string             `json:"location,omitempty"`
	Text          string             `json:"text"`
}

func effectiveNoteAnchorUnit(logUnit model.ProgressUnit, note model.ProgressNote) model.ProgressUnit {
	if logUnit == model.UnitAnnotation {
		return note.AnchorUnit
	}
	return logUnit
}

func isMoreRecentRead(cand, cur model.ReadThrough) bool {
	if cur.ID == 0 {
		return true
	}
	if cand.EndedDate != cur.EndedDate {
		return cand.EndedDate > cur.EndedDate
	}
	if cand.StartedDate != cur.StartedDate {
		return cand.StartedDate > cur.StartedDate
	}
	return cand.ID > cur.ID
}

// NotesFilter filters reading notes returned by ListNotes.
type NotesFilter struct {
	WorkID uint32
	Kind   *model.NoteKind
	Query  string
	Limit  int
	Offset int
}

// NotesPage is a paginated slice of reading notes across live books.
type NotesPage struct {
	Notes  []NoteEntry
	Total  int
	Limit  int
	Offset int
}

// AddNote attaches a decoupled UnitAnnotation progress log and structured
// ProgressNote to an owned ReadThrough of a live book. When ReadThroughID is 0,
// AddNote targets the active in-progress read-through or, if none is active,
// the book's most recent read-through ordered by reading date (EndedDate desc,
// StartedDate desc, ID desc); returns ErrInvalid if the book has no
// read-throughs yet. AddNote never mutates UserBook.Status, EditionID, or
// read completion state.
func (s *Service) AddNote(userID uint32, in AddNoteInput) (NoteEntry, error) {
	if in.WorkID == 0 || !in.Kind.Valid() || !in.AnchorUnit.Valid() ||
		(in.AnchorUnit == model.UnitAnnotation && in.AnchorValue != 0) ||
		(in.AnchorUnit == model.UnitPercent && in.AnchorValue > 100) ||
		len(in.Location) > MaxNoteLocationBytes ||
		len(in.Text) > MaxNoteTextBytes {
		return NoteEntry{}, ErrInvalid
	}
	anchorUnit := in.AnchorUnit
	if anchorUnit == model.UnitAnnotation {
		anchorUnit = model.UnitPages
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return NoteEntry{}, ErrInvalid
	}
	location := strings.TrimSpace(in.Location)
	if len(location) > MaxNoteLocationBytes {
		return NoteEntry{}, ErrInvalid
	}

	defer s.lockUser(userID)()
	var (
		b  model.UserBook
		rt model.ReadThrough
	)
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		var ok bool
		b, ok = v.GetBook(in.WorkID)
		if !ok || !isLiveBook(b) {
			return ErrNotFound
		}
		var active, latest model.ReadThrough
		foundExplicit := false
		v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
			if in.ReadThroughID != 0 {
				if r.ID == in.ReadThroughID {
					rt = r
					foundExplicit = true
					return false
				}
				return true
			}
			if r.Outcome == model.OutcomeInProgress && isMoreRecentRead(r, active) {
				active = r
			}
			if isMoreRecentRead(r, latest) {
				latest = r
			}
			return true
		})
		if in.ReadThroughID != 0 {
			if !foundExplicit {
				return ErrNotFound
			}
			return nil
		}
		if active.ID != 0 {
			rt = active
			return nil
		}
		if latest.ID != 0 {
			rt = latest
			return nil
		}
		return ErrInvalid
	})
	if err != nil {
		return NoteEntry{}, err
	}

	loggedAt := in.LoggedAt
	if loggedAt == 0 {
		loggedAt = s.now().Unix()
	}
	log := model.ProgressLog{
		ReadThroughID: rt.ID,
		LoggedAt:      loggedAt,
		Unit:          model.UnitAnnotation,
		Value:         in.AnchorValue,
	}
	noteRec := model.ProgressNote{
		Kind:       in.Kind,
		AnchorUnit: anchorUnit,
		Location:   location,
		Text:       text,
	}
	committed, err := s.st.CommitUserProgress(userID, store.UserProgressCommit{
		Log:        log,
		NoteRecord: &noteRec,
	})
	if err != nil {
		return NoteEntry{}, err
	}
	work, _ := s.st.GetWorkForUser(in.WorkID, userID)
	return NoteEntry{
		LogID:         committed.Log.ID,
		WorkID:        in.WorkID,
		WorkTitle:     work.Title,
		WorkAuthors:   slices.Clone(work.Authors),
		EditionID:     firstID(rt.EditionID, b.EditionID),
		ReadThroughID: rt.ID,
		LoggedAt:      committed.Log.LoggedAt,
		Unit:          committed.Log.Unit,
		AnchorUnit:    noteRec.AnchorUnit,
		AnchorValue:   committed.Log.Value,
		Kind:          noteRec.Kind,
		Location:      noteRec.Location,
		Text:          noteRec.Text,
	}, nil
}

// ListNotes returns paginated reading notes and quotes across userID's live
// (non-removed) books, sorted newest first (LoggedAt desc, LogID desc).
func (s *Service) ListNotes(userID uint32, f NotesFilter) (NotesPage, error) {
	if f.Limit < 0 || f.Offset < 0 || (f.Kind != nil && !f.Kind.Valid()) {
		return NotesPage{}, ErrInvalid
	}
	limit := f.Limit
	if limit == 0 {
		limit = DefaultNotesLimit
	} else if limit > MaxNotesLimit {
		limit = MaxNotesLimit
	}

	type rawNote struct {
		logID         uint32
		workID        uint32
		editionID     uint32
		readThroughID uint32
		loggedAt      int64
		unit          model.ProgressUnit
		anchorValue   uint32
		note          model.ProgressNote
	}

	// Strict lock discipline: ViewLibrary -> exit -> ViewCatalog -> exit.
	var raw []rawNote
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		scanBook := func(b model.UserBook) {
			if !isLiveBook(b) {
				return
			}
			v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
				edID := firstID(r.EditionID, b.EditionID)
				v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
					note, ok := v.ProgressNoteRecord(p.ID)
					if !ok || strings.TrimSpace(note.Text) == "" {
						return true
					}
					if f.Kind != nil && note.Kind != *f.Kind {
						return true
					}
					raw = append(raw, rawNote{
						logID:         p.ID,
						workID:        b.WorkID,
						editionID:     edID,
						readThroughID: r.ID,
						loggedAt:      p.LoggedAt,
						unit:          p.Unit,
						anchorValue:   p.Value,
						note:          note,
					})
					return true
				})
				return true
			})
		}
		if f.WorkID != 0 {
			if b, ok := v.GetBook(f.WorkID); ok {
				scanBook(b)
			}
			return nil
		}
		v.Books(func(b model.UserBook) bool {
			scanBook(b)
			return true
		})
		return nil
	})
	if err != nil {
		return NotesPage{}, err
	}
	if len(raw) == 0 {
		return NotesPage{Notes: []NoteEntry{}, Total: 0, Limit: limit, Offset: f.Offset}, nil
	}

	var tokens []string
	if q := strings.TrimSpace(f.Query); q != "" {
		tokens = strings.Fields(strings.ToLower(q))
	}

	var notes []NoteEntry
	var total int
	s.st.ViewCatalog(func(cv store.CatalogView) {
		var matched []rawNote
		if len(tokens) == 0 {
			matched = raw
		} else {
			matched = make([]rawNote, 0, len(raw))
			for _, rn := range raw {
				lowerText := strings.ToLower(rn.note.Text)
				lowerLoc := strings.ToLower(rn.note.Location)
				ok := true
				for _, tok := range tokens {
					if strings.Contains(lowerText, tok) ||
						strings.Contains(lowerLoc, tok) ||
						cv.WorkTitleContainsFoldForUser(rn.workID, userID, tok) ||
						cv.WorkAnyAuthorContainsFoldForUser(rn.workID, userID, tok) {
						continue
					}
					ok = false
					break
				}
				if ok {
					matched = append(matched, rn)
				}
			}
		}
		total = len(matched)
		if total == 0 {
			notes = []NoteEntry{}
			return
		}
		slices.SortFunc(matched, func(a, b rawNote) int {
			if c := cmp.Compare(b.loggedAt, a.loggedAt); c != 0 {
				return c
			}
			return cmp.Compare(b.logID, a.logID)
		})
		start, end := pageBounds(total, f.Offset, limit)
		notes = make([]NoteEntry, end-start)
		for i, rn := range matched[start:end] {
			w, _ := cv.GetWorkForUser(rn.workID, userID)
			notes[i] = NoteEntry{
				LogID:         rn.logID,
				WorkID:        rn.workID,
				WorkTitle:     w.Title,
				WorkAuthors:   slices.Clone(w.Authors),
				EditionID:     rn.editionID,
				ReadThroughID: rn.readThroughID,
				LoggedAt:      rn.loggedAt,
				Unit:          rn.unit,
				AnchorUnit:    effectiveNoteAnchorUnit(rn.unit, rn.note),
				AnchorValue:   rn.anchorValue,
				Kind:          rn.note.Kind,
				Location:      rn.note.Location,
				Text:          rn.note.Text,
			}
		}
	})
	return NotesPage{Notes: notes, Total: total, Limit: limit, Offset: f.Offset}, nil
}

func (s *Service) editBook(userID, workID uint32, edit func(*model.UserBook)) (model.UserBook, error) {
	defer s.lockUser(userID)()
	var b model.UserBook
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		var ok bool
		b, ok = v.GetBook(workID)
		if !ok || !isLiveBook(b) {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return model.UserBook{}, err
	}
	edit(&b)
	return s.saveBook(b)
}

func (s *Service) ListShelves(userID uint32) ([]model.UserShelf, error) {
	var shelves []model.UserShelf
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		shelves = v.Shelves()
		return nil
	})
	return shelves, err
}

func (s *Service) CreateShelf(userID uint32, name string) (model.UserShelf, error) {
	defer s.lockUser(userID)()
	shelves, err := s.ListShelves(userID)
	if err != nil {
		return model.UserShelf{}, err
	}
	slot := bits.TrailingZeros64(^shelfMask(shelves))
	if slot == 64 {
		return model.UserShelf{}, ErrConflict
	}
	return s.saveShelf(userID, uint8(slot), name)
}

func (s *Service) RenameShelf(userID uint32, slot uint8, name string) (model.UserShelf, error) {
	defer s.lockUser(userID)()
	if err := s.checkShelf(userID, slot); err != nil {
		return model.UserShelf{}, err
	}
	return s.saveShelf(userID, slot, name)
}

func (s *Service) saveShelf(userID uint32, slot uint8, name string) (model.UserShelf, error) {
	shelf := model.UserShelf{Slot: slot, Name: model.NormalizeWhitespace(name)}
	if err := s.st.PutUserShelf(userID, shelf); err != nil {
		return model.UserShelf{}, err
	}
	return shelf, nil
}

func (s *Service) checkShelf(userID uint32, slot uint8) error {
	if slot >= 64 {
		return ErrInvalid
	}
	shelves, err := s.ListShelves(userID)
	if err != nil {
		return err
	}
	if shelfMask(shelves)&(uint64(1)<<slot) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) DeleteShelf(userID uint32, slot uint8) error {
	defer s.lockUser(userID)()
	if err := s.checkShelf(userID, slot); err != nil {
		return err
	}
	return s.st.DeleteUserShelf(userID, slot)
}

func (s *Service) SetBookShelves(userID, workID uint32, shelves uint64) (model.UserBook, error) {
	defer s.lockUser(userID)()
	state, err := s.readingState(userID, workID)
	if err != nil {
		return model.UserBook{}, err
	}
	if shelves&^state.shelves != 0 {
		return model.UserBook{}, ErrInvalid
	}
	state.book.Shelves = shelves
	return s.saveBook(state.book)
}

func (s *Service) ListSmartShelves(userID uint32) ([]model.SmartShelf, error) {
	var shelves []model.SmartShelf
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		shelves = v.SmartShelves()
		return nil
	})
	return shelves, err
}

func (s *Service) SaveSmartShelf(userID uint32, shelf model.SmartShelf) (model.SmartShelf, error) {
	defer s.lockUser(userID)()
	shelf.Name = model.NormalizeWhitespace(shelf.Name)
	shelf.Author = model.NormalizeWhitespace(shelf.Author)
	shelf.Series = model.NormalizeWhitespace(shelf.Series)
	shelf.Contributor = model.NormalizeWhitespace(shelf.Contributor)
	shelf.Language = strings.TrimSpace(shelf.Language)
	shelf.Query = model.NormalizeWhitespace(shelf.Query)
	shelf.Sort = strings.TrimSpace(shelf.Sort)
	if !model.ValidSmartShelfSort(shelf.Sort) || shelf.Validate() != nil {
		return model.SmartShelf{}, ErrInvalid
	}
	return s.st.PutSmartShelf(userID, shelf)
}

func (s *Service) DeleteSmartShelf(userID, id uint32) error {
	defer s.lockUser(userID)()
	if id == 0 {
		return ErrNotFound
	}
	return s.st.DeleteSmartShelf(userID, id)
}

// SmartShelfFilter converts a saved SmartShelf into a BooksFilter.
func SmartShelfFilter(s model.SmartShelf) BooksFilter {
	f := BooksFilter{
		ShelfSlot:         int(s.ShelfSlot),
		Format:            s.Format,
		YearFinished:      int(s.YearFinished),
		GenreThemeInclude: model.GenreThemeMask(s.GenreThemeInclude),
		GenreThemeExclude: model.GenreThemeMask(s.GenreThemeExclude),
		ProfileInclude:    s.ProfileInclude,
		ProfileExclude:    s.ProfileExclude,
		ToneInclude:       s.ToneInclude,
		ToneExclude:       s.ToneExclude,
		TaxonomyFlags:     s.TaxonomyFlags,
		MinRating:         s.MinRating,
		MaxRating:         s.MaxRating,
		OwnedOnly:         s.OwnedOnly,
		FavoriteOnly:      s.FavoriteOnly,
		MinPages:          s.MinPages,
		MaxPages:          s.MaxPages,
		MinPubYear:        s.MinPubYear,
		MaxPubYear:        s.MaxPubYear,
		Author:            s.Author,
		Series:            s.Series,
		Contributor:       s.Contributor,
		DNFKind:           s.DNFKind,
		AbridgedFilter:    s.AbridgedFilter,
		Language:          s.Language,
		MinAudioSeconds:   s.MinAudioSeconds,
		MaxAudioSeconds:   s.MaxAudioSeconds,
		HasNotes:          s.HasNotes,
		HasQuote:          s.HasQuote,
		Query:             s.Query,
		Sort:              s.Sort,
	}
	if s.HasStatus {
		st := s.Status
		f.Status = &st
	}
	return f
}

type BooksFilter struct {
	Status               *model.Status
	ShelfSlot            int // -1 disables shelf filtering.
	Format               model.Format
	YearFinished         int
	GenreThemeInclude    model.GenreThemeMask
	GenreThemeExclude    model.GenreThemeMask
	ProfileInclude       uint16
	ProfileExclude       uint16
	ToneInclude          model.ToneMask
	ToneExclude          model.ToneMask
	TaxonomyFlags        uint8
	MinRating, MaxRating model.Rating
	OwnedOnly            bool
	FavoriteOnly         bool
	IncludeRemoved       bool
	RemovedOnly          bool
	MinPages, MaxPages   uint32
	MinPubYear           int16
	MaxPubYear           int16
	Author               string
	Series               string
	// Contributor matches case-insensitively against any contributor name on the
	// book's selected EditionID (max 128 bytes).
	Contributor string
	// DNFKind, when non-zero, matches books with Status == StatusDNF whose
	// latest OutcomeDNF read-through has that DNFKind (matching GetStats).
	DNFKind model.DNFKind
	// AbridgedFilter filters the selected edition's abridgement state
	// (Any=0, Unabridged=1, Abridged=2, Unknown=3). EditionID==0 matches Any and Unknown.
	AbridgedFilter model.AbridgedFilter
	// Language matches the selected edition's Language case-insensitively (max 32 bytes).
	Language string
	// MinAudioSeconds / MaxAudioSeconds filter the selected edition's actual AudioSeconds.
	MinAudioSeconds uint32
	MaxAudioSeconds uint32
	// HasNotes matches books with at least one non-empty ProgressNote (Thought or Quote).
	HasNotes bool
	// HasQuote matches books with at least one non-empty ProgressNote of Kind == NoteQuote.
	HasQuote bool
	// PickThree samples up to 3 matching TBR books without replacement before pagination.
	PickThree     bool
	Query, Sort   string
	Limit, Offset int
}

type BookSummary struct {
	Work             model.Work
	Edition          model.Edition
	DisplayTitle     string
	CoverEditionID   uint32
	CoverSHA256      [32]byte
	UserBook         model.UserBook
	LastFinished     model.Date
	EffectiveProfile model.ReadingProfile
	EffectiveTone    model.ToneMask
	Format           model.Format
	FormatOverride   model.Format
}

type BooksPage struct {
	Books                []BookSummary
	Total, Limit, Offset int
}

type ReadThroughDetail struct {
	model.ReadThrough
	Edition      model.Edition    `json:"edition"`
	Format       model.Format     `json:"format"`
	DNFReason    string           `json:"dnf_reason"`
	Translator   string           `json:"translator,omitempty"`
	ProgressLogs []ProgressResult `json:"progress_logs"`
}

type OverlappingRead struct {
	WorkID             uint32
	EditionID          uint32
	Title              string
	Authors            []string
	CoverSHA256        [32]byte
	OpenLibraryCoverID uint32
	OverlapStart       model.Date
	OverlapEnd         model.Date
	Ongoing            bool
	Outcome            model.Outcome
	StartedDate        model.Date
	EndedDate          model.Date
}

type BookDetail struct {
	Work             model.Work
	WorkMeta         model.WorkMeta
	Editions         []model.Edition
	CurrentEdition   model.Edition
	SimilarWorks     []SimilarWork
	OverlappingReads []OverlappingRead
	HasUserBook      bool
	UserBook         model.UserBook
	UserBookText     model.UserBookText
	Translator       string
	ReadThroughs     []ReadThroughDetail
	EffectiveProfile model.ReadingProfile
	EffectiveTone    model.ToneMask
	Format           model.Format
	FormatOverride   model.Format
	Shelves          []model.UserShelf
}

type libraryBook struct {
	book  model.UserBook
	text  model.UserBookText
	reads []ReadThroughDetail
}

func copyBook(v store.LibraryView, b model.UserBook, logs, text bool) libraryBook {
	result := libraryBook{book: b}
	if text {
		result.text, _ = v.BookText(b.ID)
	}
	v.ReadThroughs(b.ID, func(read model.ReadThrough) bool {
		r := ReadThroughDetail{ReadThrough: read}
		if text {
			r.DNFReason, _ = v.DNFReason(read.ID)
			r.Translator, _ = v.ReadTranslator(read.ID)
		}
		if logs {
			v.ProgressLogs(read.ID, func(log model.ProgressLog) bool {
				p := ProgressResult{ProgressLog: log}
				if text {
					if note, ok := v.ProgressNoteRecord(log.ID); ok {
						p.Note = note.Text
						p.NoteKind = note.Kind
						p.AnchorUnit = note.AnchorUnit
						p.Location = note.Location
					}
				}
				r.ProgressLogs = append(r.ProgressLogs, p)
				return true
			})
		}
		result.reads = append(result.reads, r)
		return true
	})
	return result
}

func (s *Service) librarySnapshot(userID uint32, reads, logs, text bool) ([]libraryBook, []model.UserShelf, error) {
	var books []libraryBook
	var shelves []model.UserShelf
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		shelves = v.Shelves()
		v.Books(func(b model.UserBook) bool {
			if !isLiveBook(b) {
				return true
			}
			entry := libraryBook{book: b}
			if reads {
				entry = copyBook(v, b, logs, text)
			}
			books = append(books, entry)
			return true
		})
		return nil
	})
	return books, shelves, err
}

func (s *Service) summary(b model.UserBook) BookSummary {
	var work model.Work
	var edition model.Edition
	s.st.ViewCatalog(func(cv store.CatalogView) {
		work, _ = cv.GetWorkForUser(b.WorkID, b.UserID)
		edition, _ = cv.EffectiveEditionForUser(b.WorkID, b.EditionID, b.UserID)
	})
	return BookSummary{
		Work: work, Edition: edition, UserBook: b,
		EffectiveProfile: model.EffectiveProfile(work.ReadingProfile, b),
		EffectiveTone:    model.EffectiveTone(work.ToneMask, b),
		Format:           EffectiveBookFormat(b, edition.Format),
		FormatOverride:   b.FormatOverride,
	}
}

func isWorkUnclassified(p model.ReadingProfile, t model.ToneMask, g model.GenreThemeMask) bool {
	return p == 0 && t == 0 && g == 0
}

// matchesGenreThemeFilter evaluates OR within each taxonomy group (Kind, Genre,
// Subject, Form) and AND across distinct groups. Exclude rejects known matches
// while retaining 0 (Unknown).
func matchesGenreThemeFilter(mask, include, exclude model.GenreThemeMask) bool {
	if exclude != 0 && mask&exclude != 0 {
		return false
	}
	if include != 0 {
		if inc := include & model.KindMask; inc != 0 && mask&inc == 0 {
			return false
		}
		if inc := include & model.GenreMask; inc != 0 && mask&inc == 0 {
			return false
		}
		if inc := include & model.SubjectMask; inc != 0 && mask&inc == 0 {
			return false
		}
		if inc := include & model.FormMask; inc != 0 && mask&inc == 0 {
			return false
		}
	}
	return true
}

// matchesToneFilter evaluates OR within include tones and rejects excluded
// tones while retaining 0 (Unknown).
func matchesToneFilter(effTone, include, exclude model.ToneMask) bool {
	if exclude != 0 && effTone&exclude != 0 {
		return false
	}
	if include != 0 && effTone&include == 0 {
		return false
	}
	return true
}

// matchesTaxonomyFlags evaluates TaxonomyFlags bitmask filters.
// TaxonomyFlagUnclassifiedOnly checks w.ReadingProfile==0 && w.ToneMask==0 &&
// w.GenreThemes==0 strictly independent of WorkNumericInfo.Classified.
func matchesTaxonomyFlags(
	workProfile model.ReadingProfile,
	workTone model.ToneMask,
	workGenres model.GenreThemeMask,
	effTone model.ToneMask,
	flags uint8,
) bool {
	if flags&model.TaxonomyFlagUnclassifiedOnly != 0 && !isWorkUnclassified(workProfile, workTone, workGenres) {
		return false
	}
	if flags&model.TaxonomyFlagUnknownTone != 0 && effTone != 0 {
		return false
	}
	if flags&model.TaxonomyFlagUnknownGenre != 0 && workGenres&(model.GenreMask|model.SubjectMask|model.FormMask) != 0 {
		return false
	}
	if flags&model.TaxonomyFlagUnknownKind != 0 && workGenres&model.KindMask != 0 {
		return false
	}
	return true
}

func validDiscoveryFacets(
	shelf int,
	format model.Format,
	genreInclude, genreExclude model.GenreThemeMask,
	profileInclude, profileExclude uint16,
	toneInclude, toneExclude model.ToneMask,
	taxonomyFlags uint8,
) bool {
	return shelf >= -1 && shelf < 64 &&
		format.Valid() &&
		genreInclude.Valid() && genreExclude.Valid() &&
		model.ValidProfileInclude(profileInclude) && model.ValidProfileExclude(profileExclude) &&
		toneInclude.ValidFilter() && toneExclude.ValidFilter() &&
		model.ValidTaxonomyFlags(taxonomyFlags)
}

func (b BookSummary) matchesDiscoveryFacets(
	shelf int,
	genreInclude, genreExclude model.GenreThemeMask,
	profileInclude, profileExclude uint16,
	toneInclude, toneExclude model.ToneMask,
	taxonomyFlags uint8,
) bool {
	return (shelf == -1 || b.UserBook.Shelves&(uint64(1)<<shelf) != 0) &&
		matchesGenreThemeFilter(b.Work.GenreThemes, genreInclude, genreExclude) &&
		model.MatchesProfileFilter(b.EffectiveProfile, profileInclude, profileExclude) &&
		matchesToneFilter(b.EffectiveTone, toneInclude, toneExclude) &&
		matchesTaxonomyFlags(b.Work.ReadingProfile, b.Work.ToneMask, b.Work.GenreThemes, b.EffectiveTone, taxonomyFlags)
}

func pickThreeInPlace[T any](entries []T) []T {
	if len(entries) <= 3 {
		return entries
	}
	for i := range 3 {
		j := i + rand.IntN(len(entries)-i)
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries[:3]
}

const (
	initPooledShelfCands = 512
	maxPooledShelfCands  = 3584 // <= 256 KiB cap (~72 B/entry)
	initPooledNumEntries = 512
	maxPooledNumEntries  = 8192 // 128 KiB cap (16 B/entry)
)

var (
	shelfCandPool = sync.Pool{
		New: func() any {
			s := make([]shelfCandidate, 0, initPooledShelfCands)
			return &s
		},
	}
	numSortPool = sync.Pool{
		New: func() any {
			s := make([]numSortEntry, 0, initPooledNumEntries)
			return &s
		},
	}
)

type shelfCandidate struct {
	book         model.UserBook
	lastFinished model.Date
}

type numSortEntry struct {
	candIdx uint32
	bookID  uint32
	primary int64
}

type titleSortEntry struct {
	candIdx    uint32
	workID     uint32
	bookID     uint32
	lowerTitle string // non-empty only when title contains non-ASCII bytes
}

type authorSortEntry struct {
	candIdx    uint32
	workID     uint32
	bookID     uint32
	hasAuthor  bool
	lowerTitle string // non-empty only when title contains non-ASCII bytes
}

type seriesSortEntry struct {
	candIdx    uint32
	workID     uint32
	bookID     uint32
	year       int16
	hasNum     bool
	num        float64
	lowerTitle string // non-empty only when title contains non-ASCII bytes
}

func pageBounds(total, offset, limit int) (start, end int) {
	start = min(offset, total)
	end = total
	if limit != 0 {
		end = start + min(limit, end-start)
	}
	return start, end
}

func pickCoverEdition(eds []model.Edition) (model.Edition, bool) {
	if len(eds) == 0 {
		return model.Edition{}, false
	}
	for _, ed := range eds {
		if ed.Flags&model.EditionFlagReference != 0 {
			return ed, true
		}
	}
	best := eds[0]
	for _, ed := range eds {
		if ed.CoverSHA256 != [32]byte{} {
			return ed, true
		}
		if best.OpenLibraryCoverID == 0 && ed.OpenLibraryCoverID != 0 {
			best = ed
		}
	}
	return best, true
}

func effectiveCoverSHAForUser(cv store.CatalogView, viewerID, workID uint32, ed model.Edition) [32]byte {
	if ed.CoverSHA256 != [32]byte{} {
		return ed.CoverSHA256
	}
	if ed.ID == 0 || (ed.Flags&model.EditionFlagDelta != 0 && ed.Flags&model.EditionFlagReference == 0) {
		if refID := cv.ReferenceEditionIDForUser(workID, viewerID); refID != 0 {
			if refEd, ok := cv.GetEditionForUser(refID, viewerID); ok {
				return refEd.CoverSHA256
			}
		}
	}
	return [32]byte{}
}

// effectiveCoverSHA resolves covers strictly against global L1 editions
// (used by public/anonymous/share paths).
func effectiveCoverSHA(cv store.CatalogView, workID uint32, ed model.Edition) [32]byte {
	return effectiveCoverSHAForUser(cv, 0, workID, ed)
}

// shareCoverPair resolves cover pairs strictly against global L1 editions
// (never exposing user-local private editions or pending covers).
func shareCoverPair(cv store.CatalogView, workID uint32, ed model.Edition) (primary, fallback [32]byte) {
	primary = effectiveCoverSHA(cv, workID, ed)
	if ed.Flags&model.EditionFlagReference == 0 && ed.CoverSHA256 != [32]byte{} {
		if refID := cv.ReferenceEditionID(workID); refID != 0 {
			if refEd, ok := cv.GetEdition(refID); ok && refEd.CoverSHA256 != [32]byte{} && refEd.CoverSHA256 != primary {
				fallback = refEd.CoverSHA256
			}
		}
	}
	return primary, fallback
}

func materializeSummary(cv store.CatalogView, userID uint32, cand shelfCandidate) BookSummary {
	work, _ := cv.GetWorkForUser(cand.book.WorkID, userID)
	edition, _ := cv.GetEditionForUser(cand.book.EditionID, userID)
	coverEditionID := edition.ID
	coverSHA := edition.CoverSHA256
	effEdFormat := edition.Format
	var eds []model.Edition
	edsFetched := false
	if coverEditionID == 0 {
		if refID := cv.ReferenceEditionIDForUser(cand.book.WorkID, userID); refID != 0 {
			if refEd, ok := cv.GetEditionForUser(refID, userID); ok {
				coverEditionID = refEd.ID
				coverSHA = refEd.CoverSHA256
				effEdFormat = refEd.Format
			}
		}
		if coverEditionID == 0 {
			eds = cv.ListEditionsForUser(cand.book.WorkID, userID)
			edsFetched = true
			if coverEd, ok := pickCoverEdition(eds); ok {
				coverEditionID = coverEd.ID
				coverSHA = coverEd.CoverSHA256
			}
		}
	} else if coverSHA == [32]byte{} && edition.Flags&model.EditionFlagDelta != 0 && edition.Flags&model.EditionFlagReference == 0 {
		if refID := cv.ReferenceEditionIDForUser(cand.book.WorkID, userID); refID != 0 {
			if refEd, ok := cv.GetEditionForUser(refID, userID); ok {
				coverSHA = refEd.CoverSHA256
			}
		}
	}
	dispTitle := DisplayTitle(work.Title, edition)
	if dispTitle == work.Title && (edition.ID == 0 || hasNonLatinScript(work.Title)) {
		if !edsFetched {
			eds = cv.ListEditionsForUser(cand.book.WorkID, userID)
		}
		dispTitle = displayTitleFromEditions(work.Title, edition, eds)
	}
	return BookSummary{
		Work:             work,
		Edition:          edition,
		DisplayTitle:     dispTitle,
		CoverEditionID:   coverEditionID,
		CoverSHA256:      coverSHA,
		UserBook:         cand.book,
		LastFinished:     cand.lastFinished,
		EffectiveProfile: model.EffectiveProfile(work.ReadingProfile, cand.book),
		EffectiveTone:    model.EffectiveTone(work.ToneMask, cand.book),
		Format:           EffectiveBookFormat(cand.book, effEdFormat),
		FormatOverride:   cand.book.FormatOverride,
	}
}

// ListRemovedBooks returns soft-deleted books (Trash) for userID ordered by
// DeletedAt descending (most recently removed first), tie-breaking by book ID.
func (s *Service) ListRemovedBooks(userID uint32, limit, offset int) (BooksPage, error) {
	return s.ListBooks(userID, BooksFilter{
		ShelfSlot:   -1,
		RemovedOnly: true,
		Sort:        "deleted_desc",
		Limit:       limit,
		Offset:      offset,
	})
}

func (s *Service) ListBooks(userID uint32, f BooksFilter) (BooksPage, error) {
	if !validDiscoveryFacets(
		f.ShelfSlot, f.Format,
		f.GenreThemeInclude, f.GenreThemeExclude,
		f.ProfileInclude, f.ProfileExclude,
		f.ToneInclude, f.ToneExclude,
		f.TaxonomyFlags,
	) ||
		f.Offset < 0 || f.Limit < 0 || f.YearFinished < 0 || f.YearFinished > 9999 ||
		!f.MinRating.Valid() || !f.MaxRating.Valid() || (f.MaxRating != 0 && f.MinRating > f.MaxRating) ||
		(f.MinPages > 0 && f.MaxPages > 0 && f.MinPages > f.MaxPages) ||
		(f.MinAudioSeconds > 0 && f.MaxAudioSeconds > 0 && f.MinAudioSeconds > f.MaxAudioSeconds) ||
		(f.MinPubYear != 0 && f.MaxPubYear != 0 && f.MinPubYear > f.MaxPubYear) ||
		(f.Status != nil && !f.Status.Valid()) ||
		!f.DNFKind.Valid() || !f.AbridgedFilter.Valid() ||
		len(f.Contributor) > 128 || len(f.Language) > 32 ||
		(f.IncludeRemoved && f.RemovedOnly) ||
		!model.ValidBooksSort(f.Sort) {
		return BooksPage{}, ErrInvalid
	}

	// Step 1: scan compact pointer-free user candidates inside ViewLibrary
	// (no Shelves slice, no BookText/ReadTranslator reads, no ReadThroughDetail allocs).
	needReads := f.YearFinished != 0 || f.Sort == "finished_desc" ||
		f.DNFKind != model.DNFUnspecified || f.HasNotes || f.HasQuote
	needScanAllReads := f.YearFinished != 0 || f.Sort == "finished_desc" || f.DNFKind != model.DNFUnspecified
	candsPtr := shelfCandPool.Get().(*[]shelfCandidate)
	cands := (*candsPtr)[:0]
	defer func() {
		if cap(cands) <= maxPooledShelfCands {
			*candsPtr = cands[:0]
			shelfCandPool.Put(candsPtr)
		}
	}()
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.Books(func(b model.UserBook) bool {
			if f.RemovedOnly {
				if b.DeletedAt == 0 {
					return true
				}
			} else if !f.IncludeRemoved && !isLiveBook(b) {
				return true
			}
			if f.FavoriteOnly && !b.Favorite {
				return true
			}
			if f.PickThree && b.Status != model.StatusTBR {
				return true
			}
			if f.DNFKind != model.DNFUnspecified && b.Status != model.StatusDNF {
				return true
			}
			if (f.Status != nil && b.Status != *f.Status) ||
				b.Rating < f.MinRating ||
				(f.MaxRating != 0 && b.Rating > f.MaxRating) {
				return true
			}
			if f.OwnedOnly && b.OwnedFormats == 0 {
				return true
			}
			if f.ShelfSlot != -1 && b.Shelves&(uint64(1)<<f.ShelfSlot) == 0 {
				return true
			}
			var lastFinished model.Date
			if needReads {
				yearMatch := f.YearFinished == 0
				var latestDNF model.ReadThrough
				hasDNF := false
				hasNote := !f.HasNotes
				hasQuote := !f.HasQuote
				v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
					if r.Outcome == model.OutcomeFinished {
						if r.EndedDate > lastFinished {
							lastFinished = r.EndedDate
						}
						if !yearMatch && int(r.EndedDate)/10000 == f.YearFinished {
							yearMatch = true
						}
					}
					if f.DNFKind != model.DNFUnspecified && r.Outcome == model.OutcomeDNF {
						if !hasDNF || isMoreRecentRead(r, latestDNF) {
							latestDNF = r
							hasDNF = true
						}
					}
					if !hasNote || !hasQuote {
						v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
							note, ok := v.ProgressNoteRecord(p.ID)
							if !ok || strings.TrimSpace(note.Text) == "" {
								return true
							}
							hasNote = true
							if note.Kind == model.NoteQuote {
								hasQuote = true
							}
							return !hasNote || !hasQuote
						})
					}
					if !needScanAllReads && hasNote && hasQuote {
						return false
					}
					return true
				})
				if !yearMatch {
					return true
				}
				if f.DNFKind != model.DNFUnspecified && (!hasDNF || latestDNF.DNFKind != f.DNFKind) {
					return true
				}
				if !hasNote || !hasQuote {
					return true
				}
			}
			cands = append(cands, shelfCandidate{book: b, lastFinished: lastFinished})
			return true
		})
		return nil
	})
	if err != nil {
		return BooksPage{}, err
	}
	if len(cands) == 0 {
		return BooksPage{Books: []BookSummary{}, Total: 0, Limit: f.Limit, Offset: f.Offset}, nil
	}

	var tokens []string
	if f.Query != "" {
		tokens = strings.Fields(strings.ToLower(f.Query))
	}
	var authorFilter string
	if f.Author != "" {
		authorFilter = strings.ToLower(strings.TrimSpace(f.Author))
	}
	var seriesFilter string
	if f.Series != "" {
		seriesFilter = strings.ToLower(strings.TrimSpace(f.Series))
	}
	var contributorFilter string
	if f.Contributor != "" {
		contributorFilter = strings.ToLower(strings.TrimSpace(f.Contributor))
	}
	langFilter := strings.TrimSpace(f.Language)
	seriesSort := seriesFilter != "" && f.Sort == ""
	needWorkNum := f.GenreThemeInclude != 0 || f.GenreThemeExclude != 0 ||
		f.ProfileInclude != 0 || f.ProfileExclude != 0 ||
		f.ToneInclude != 0 || f.ToneExclude != 0 ||
		f.TaxonomyFlags != 0 ||
		f.MinPages > 0 || f.MaxPages > 0 ||
		f.MinPubYear != 0 || f.MaxPubYear != 0 || seriesSort ||
		f.Sort == "pages_asc" || f.Sort == "pages_desc" ||
		f.Sort == "pub_year_asc" || f.Sort == "pub_year_desc"
	needEdNum := f.Format != 0 || f.AbridgedFilter != model.AbridgedFilterAny ||
		f.MinPages > 0 || f.MaxPages > 0 ||
		f.MinAudioSeconds > 0 || f.MaxAudioSeconds > 0 ||
		f.Sort == "pages_asc" || f.Sort == "pages_desc"

	// Step 2: filter, sort compact pointer-free keys, slice [start:end], and
	// materialize Work/Edition ONLY for visible rows inside one ViewCatalog call.
	var rows []BookSummary
	var total int
	s.st.ViewCatalog(func(cv store.CatalogView) {
		filterCand := func(b model.UserBook) (wn store.WorkNumericInfo, en store.EffectiveEditionNumericInfo, seriesPos string, ok bool) {
			if needWorkNum {
				wn, _ = cv.WorkNumericForUser(b.WorkID, userID)
			}
			if needEdNum {
				en, _ = cv.EffectiveEditionNumericForUser(b.WorkID, b.EditionID, userID)
			}
			// Effective format evaluates UserBook.FormatOverride first, falling back
			// to the effective edition's Format. AbridgedFilter, Language, AudioSeconds,
			// and Contributor evaluate against the effective edition visible to userID.
			if f.Format != 0 && EffectiveBookFormat(b, en.Format) != f.Format {
				return wn, en, "", false
			}
			if f.AbridgedFilter != model.AbridgedFilterAny && !f.AbridgedFilter.Matches(en.Abridged) {
				return wn, en, "", false
			}
			effEdID := b.EditionID
			if effEdID == 0 && (langFilter != "" || contributorFilter != "" || len(tokens) != 0) {
				effEdID = cv.ReferenceEditionIDForUser(b.WorkID, userID)
			}
			if langFilter != "" && !cv.EditionLanguageEqualsFoldForUser(effEdID, userID, langFilter) {
				return wn, en, "", false
			}
			if f.MinAudioSeconds > 0 || f.MaxAudioSeconds > 0 {
				if f.MinAudioSeconds > 0 && en.AudioSeconds < f.MinAudioSeconds {
					return wn, en, "", false
				}
				if f.MaxAudioSeconds > 0 && (en.AudioSeconds == 0 || en.AudioSeconds > f.MaxAudioSeconds) {
					return wn, en, "", false
				}
			}
			if (f.GenreThemeInclude != 0 || f.GenreThemeExclude != 0) &&
				!matchesGenreThemeFilter(wn.GenreThemes, f.GenreThemeInclude, f.GenreThemeExclude) {
				return wn, en, "", false
			}
			if (f.ProfileInclude != 0 || f.ProfileExclude != 0) &&
				!model.MatchesProfileFilter(model.EffectiveProfile(wn.ReadingProfile, b), f.ProfileInclude, f.ProfileExclude) {
				return wn, en, "", false
			}
			if f.ToneInclude != 0 || f.ToneExclude != 0 || f.TaxonomyFlags != 0 {
				effTone := model.EffectiveTone(wn.ToneMask, b)
				if (f.ToneInclude != 0 || f.ToneExclude != 0) &&
					!matchesToneFilter(effTone, f.ToneInclude, f.ToneExclude) {
					return wn, en, "", false
				}
				if f.TaxonomyFlags != 0 &&
					!matchesTaxonomyFlags(wn.ReadingProfile, wn.ToneMask, wn.GenreThemes, effTone, f.TaxonomyFlags) {
					return wn, en, "", false
				}
			}
			if f.MinPages > 0 || f.MaxPages > 0 {
				pages := firstID(en.PageCount, wn.MedianPages)
				if f.MinPages > 0 && pages < f.MinPages {
					return wn, en, "", false
				}
				if f.MaxPages > 0 && (pages == 0 || pages > f.MaxPages) {
					return wn, en, "", false
				}
			}
			if (f.MinPubYear != 0 || f.MaxPubYear != 0) && !model.MatchesYearRange(wn.Year, f.MinPubYear, f.MaxPubYear) {
				return wn, en, "", false
			}
			if authorFilter != "" && !cv.WorkAnyAuthorContainsFoldForUser(b.WorkID, userID, authorFilter) {
				return wn, en, "", false
			}
			if contributorFilter != "" && !cv.EditionAnyContributorContainsFoldForUser(effEdID, userID, contributorFilter) {
				return wn, en, "", false
			}
			if seriesFilter != "" {
				var seriesName string
				var metaOK bool
				seriesName, seriesPos, metaOK = cv.WorkMetaSeriesForUser(b.WorkID, userID)
				if !metaOK || !strings.Contains(strings.ToLower(seriesName), seriesFilter) {
					return wn, en, "", false
				}
			}
			if len(tokens) != 0 && !matchesQueryCatalogForUser(cv, userID, b.WorkID, effEdID, tokens) {
				return wn, en, "", false
			}
			return wn, en, seriesPos, true
		}

		switch {
		case seriesSort:
			entries := make([]seriesSortEntry, 0, len(cands))
			for i := range cands {
				b := cands[i].book
				wn, _, seriesPos, ok := filterCand(b)
				if !ok {
					continue
				}
				num, hasNum := parseSeriesNumber(seriesPos)
				entries = append(entries, seriesSortEntry{
					candIdx:    uint32(i),
					workID:     b.WorkID,
					bookID:     b.ID,
					year:       wn.Year,
					hasNum:     hasNum,
					num:        num,
					lowerTitle: cv.WorkTitleLowerIfNonASCIIForUser(b.WorkID, userID),
				})
			}
			if f.PickThree {
				entries = pickThreeInPlace(entries)
			} else {
				slices.SortFunc(entries, func(a, b seriesSortEntry) int {
					var order int
					switch {
					case a.hasNum && b.hasNum:
						order = cmp.Compare(a.num, b.num)
					case a.hasNum:
						order = -1
					case b.hasNum:
						order = 1
					}
					if order == 0 {
						order = cmp.Compare(a.year, b.year)
					}
					if order == 0 {
						order = cv.CompareWorkTitlePreloweredForUser(a.workID, a.lowerTitle, b.workID, b.lowerTitle, userID)
					}
					if order == 0 {
						order = cmp.Compare(a.bookID, b.bookID)
					}
					return order
				})
			}
			total = len(entries)
			if total == 0 {
				rows = []BookSummary{}
				return
			}
			start, end := pageBounds(total, f.Offset, f.Limit)
			rows = make([]BookSummary, end-start)
			for i, e := range entries[start:end] {
				rows[i] = materializeSummary(cv, userID, cands[e.candIdx])
			}
		case f.Sort == "author_asc" || f.Sort == "author_desc":
			desc := f.Sort == "author_desc"
			entries := make([]authorSortEntry, 0, len(cands))
			for i := range cands {
				b := cands[i].book
				if _, _, _, ok := filterCand(b); !ok {
					continue
				}
				entries = append(entries, authorSortEntry{
					candIdx:    uint32(i),
					workID:     b.WorkID,
					bookID:     b.ID,
					hasAuthor:  cv.WorkHasPrimaryAuthorForUser(b.WorkID, userID),
					lowerTitle: cv.WorkTitleLowerIfNonASCIIForUser(b.WorkID, userID),
				})
			}
			if f.PickThree {
				entries = pickThreeInPlace(entries)
			} else {
				slices.SortFunc(entries, func(a, b authorSortEntry) int {
					if a.hasAuthor != b.hasAuthor {
						if a.hasAuthor {
							return -1
						}
						return 1
					}
					var order int
					if a.hasAuthor {
						order = cv.CompareWorkPrimaryAuthorForUser(a.workID, b.workID, userID)
						if desc {
							order = -order
						}
					}
					if order == 0 {
						order = cv.CompareWorkTitlePreloweredForUser(a.workID, a.lowerTitle, b.workID, b.lowerTitle, userID)
					}
					if order != 0 {
						return order
					}
					return cmp.Compare(a.bookID, b.bookID)
				})
			}
			total = len(entries)
			if total == 0 {
				rows = []BookSummary{}
				return
			}
			start, end := pageBounds(total, f.Offset, f.Limit)
			rows = make([]BookSummary, end-start)
			for i, e := range entries[start:end] {
				rows[i] = materializeSummary(cv, userID, cands[e.candIdx])
			}
		case f.Sort == "title_asc" || f.Sort == "title_desc":
			desc := f.Sort == "title_desc"
			entries := make([]titleSortEntry, 0, len(cands))
			for i := range cands {
				b := cands[i].book
				if _, _, _, ok := filterCand(b); !ok {
					continue
				}
				entries = append(entries, titleSortEntry{
					candIdx:    uint32(i),
					workID:     b.WorkID,
					bookID:     b.ID,
					lowerTitle: cv.WorkTitleLowerIfNonASCIIForUser(b.WorkID, userID),
				})
			}
			if f.PickThree {
				entries = pickThreeInPlace(entries)
			} else {
				slices.SortFunc(entries, func(a, b titleSortEntry) int {
					order := cv.CompareWorkTitlePreloweredForUser(a.workID, a.lowerTitle, b.workID, b.lowerTitle, userID)
					if desc {
						order = -order
					}
					if order != 0 {
						return order
					}
					return cmp.Compare(a.bookID, b.bookID)
				})
			}
			total = len(entries)
			if total == 0 {
				rows = []BookSummary{}
				return
			}
			start, end := pageBounds(total, f.Offset, f.Limit)
			rows = make([]BookSummary, end-start)
			for i, e := range entries[start:end] {
				rows[i] = materializeSummary(cv, userID, cands[e.candIdx])
			}
		default:
			entriesPtr := numSortPool.Get().(*[]numSortEntry)
			entries := (*entriesPtr)[:0]
			defer func() {
				if cap(entries) <= maxPooledNumEntries {
					*entriesPtr = entries[:0]
					numSortPool.Put(entriesPtr)
				}
			}()
			for i := range cands {
				cand := cands[i]
				b := cand.book
				wn, en, _, ok := filterCand(b)
				if !ok {
					continue
				}
				var primary int64
				switch f.Sort {
				case "updated_desc":
					primary = b.UpdatedAt
				case "finished_desc":
					primary = int64(cand.lastFinished)
				case "rating_desc":
					primary = int64(b.Rating)
				case "rating_asc":
					if b.Rating > 0 {
						primary = 21 - int64(b.Rating)
					}
				case "pages_asc":
					if pages := firstID(en.PageCount, wn.MedianPages); pages > 0 {
						primary = int64(math.MaxUint32) + 1 - int64(pages)
					}
				case "pages_desc":
					primary = int64(firstID(en.PageCount, wn.MedianPages))
				case "pub_year_asc":
					if wn.Year != 0 {
						primary = -int64(wn.Year)
					} else {
						primary = math.MinInt64
					}
				case "pub_year_desc":
					if wn.Year != 0 {
						primary = int64(wn.Year)
					} else {
						primary = math.MinInt64
					}
				case "deleted_desc":
					primary = b.DeletedAt
				case "favorite_rank_asc":
					if b.FavoriteRank > 0 && b.FavoriteRank <= model.MaxPinnedFavorites {
						primary = int64(model.MaxPinnedFavorites + 1 - b.FavoriteRank)
					}
				default:
					primary = b.AddedAt
				}
				entries = append(entries, numSortEntry{
					candIdx: uint32(i),
					bookID:  b.ID,
					primary: primary,
				})
			}
			if f.PickThree {
				entries = pickThreeInPlace(entries)
			} else {
				slices.SortFunc(entries, func(a, b numSortEntry) int {
					if order := cmp.Compare(b.primary, a.primary); order != 0 {
						return order
					}
					return cmp.Compare(a.bookID, b.bookID)
				})
			}
			total = len(entries)
			if total == 0 {
				rows = []BookSummary{}
				return
			}
			start, end := pageBounds(total, f.Offset, f.Limit)
			rows = make([]BookSummary, end-start)
			for i, e := range entries[start:end] {
				rows[i] = materializeSummary(cv, userID, cands[e.candIdx])
			}
		}
	})
	return BooksPage{Books: rows, Total: total, Limit: f.Limit, Offset: f.Offset}, nil
}

func parseSeriesNumber(pos string) (float64, bool) {
	pos = strings.TrimSpace(pos)
	if pos == "" {
		return 0, false
	}
	// Strip leading '#' and stop at first non-numeric delimiter (e.g. "1; 3" or "1a").
	pos = strings.TrimPrefix(pos, "#")
	end := 0
	seenDot := false
	for end < len(pos) {
		c := pos[end]
		if c >= '0' && c <= '9' {
			end++
		} else if c == '.' && !seenDot && end > 0 {
			seenDot = true
			end++
		} else {
			break
		}
	}
	if end == 0 {
		return 0, false
	}
	var val float64
	frac := 0.1
	inFrac := false
	for i := range end {
		c := pos[i]
		if c == '.' {
			inFrac = true
			continue
		}
		d := float64(c - '0')
		if inFrac {
			val += d * frac
			frac *= 0.1
		} else {
			val = val*10 + d
		}
	}
	return val, true
}

func matchesQueryCatalogForUser(cv store.CatalogView, viewerID, workID, editionID uint32, tokens []string) bool {
	for _, token := range tokens {
		if cv.WorkTitleContainsFoldForUser(workID, viewerID, token) ||
			cv.EditionTitleContainsFoldForUser(editionID, viewerID, token) ||
			cv.WorkAnyAuthorContainsFoldForUser(workID, viewerID, token) {
			continue
		}
		return false
	}
	return true
}

func (s *Service) GetBookDetail(userID, workID uint32) (BookDetail, error) {
	type readInterval struct {
		start, end model.Date
		open       bool
	}
	type overlapCand struct {
		workID, editionID uint32
		overlapStart      model.Date
		overlapEnd        model.Date
		ongoing           bool
		outcome           model.Outcome
		started, ended    model.Date
	}
	today := dateOf(s.now())
	toInterval := func(r model.ReadThrough) (readInterval, bool) {
		if r.StartedDate == 0 {
			return readInterval{}, false
		}
		if r.EndedDate == 0 {
			if r.Outcome != model.OutcomeInProgress {
				return readInterval{}, false
			}
			if today < r.StartedDate {
				return readInterval{}, false
			}
			return readInterval{start: r.StartedDate, end: today, open: true}, true
		}
		if r.EndedDate < r.StartedDate {
			return readInterval{}, false
		}
		return readInterval{start: r.StartedDate, end: r.EndedDate, open: false}, true
	}

	var entry libraryBook
	var shelves []model.UserShelf
	var overlapsByWork map[uint32]overlapCand
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		b, ok := v.GetBook(workID)
		if !ok || !isLiveBook(b) {
			return nil
		}
		entry = copyBook(v, b, true, true)
		shelves = v.Shelves()
		var mine []readInterval
		for _, r := range entry.reads {
			if iv, ok := toInterval(r.ReadThrough); ok {
				mine = append(mine, iv)
			}
		}
		if len(mine) == 0 {
			return nil
		}
		v.Books(func(other model.UserBook) bool {
			if !isLiveBook(other) || other.WorkID == workID {
				return true
			}
			v.ReadThroughs(other.ID, func(r model.ReadThrough) bool {
				ov, ok := toInterval(r)
				if !ok {
					return true
				}
				for _, m := range mine {
					start := max(m.start, ov.start)
					end := min(m.end, ov.end)
					if start > end {
						continue
					}
					cand := overlapCand{
						workID:       other.WorkID,
						editionID:    firstID(r.EditionID, other.EditionID),
						overlapStart: start,
						overlapEnd:   end,
						ongoing:      m.open && ov.open,
						outcome:      r.Outcome,
						started:      r.StartedDate,
						ended:        r.EndedDate,
					}
					if overlapsByWork == nil {
						overlapsByWork = make(map[uint32]overlapCand)
					}
					prev, exists := overlapsByWork[other.WorkID]
					if !exists ||
						cand.overlapStart > prev.overlapStart ||
						(cand.overlapStart == prev.overlapStart && cand.ongoing && !prev.ongoing) ||
						(cand.overlapStart == prev.overlapStart && cand.ongoing == prev.ongoing && cand.overlapEnd > prev.overlapEnd) {
						overlapsByWork[other.WorkID] = cand
					}
				}
				return true
			})
			return true
		})
		return nil
	})
	if err != nil {
		return BookDetail{}, err
	}
	work, ok := s.st.GetWorkForUser(workID, userID)
	if !ok {
		return BookDetail{}, ErrNotFound
	}
	meta, _ := s.st.GetWorkMetaForUser(workID, userID)
	editions := s.st.ListEditionsForUser(workID, userID)
	b := entry.book
	var effEdition model.Edition
	if effEd, ok := s.effectiveEditionForUser(workID, b.EditionID, userID); ok {
		effEdition = effEd
	}
	currentEdition := effEdition
	if currentEdition.ID == 0 && b.EditionID == 0 && len(editions) > 0 {
		// Display fallback only: keep BookDetail.Format strictly derived from
		// effEdition (matching ListBooks, GetStats, and exports).
		currentEdition = editions[0]
	}

	var overlappingReads []OverlappingRead
	if len(overlapsByWork) > 0 {
		overlappingReads = make([]OverlappingRead, 0, len(overlapsByWork))
		s.st.ViewCatalog(func(cv store.CatalogView) {
			for _, c := range overlapsByWork {
				ow, ok := cv.GetWorkForUser(c.workID, userID)
				if !ok {
					continue
				}
				var ed model.Edition
				if c.editionID != 0 {
					ed, _ = cv.GetEditionForUser(c.editionID, userID)
				}
				overlappingReads = append(overlappingReads, OverlappingRead{
					WorkID:             c.workID,
					EditionID:          c.editionID,
					Title:              displayTitleFromCatalogForUser(cv, userID, ow, ed),
					Authors:            ow.Authors,
					CoverSHA256:        effectiveCoverSHAForUser(cv, userID, c.workID, ed),
					OpenLibraryCoverID: ed.OpenLibraryCoverID,
					OverlapStart:       c.overlapStart,
					OverlapEnd:         c.overlapEnd,
					Ongoing:            c.ongoing,
					Outcome:            c.outcome,
					StartedDate:        c.started,
					EndedDate:          c.ended,
				})
			}
		})
		slices.SortFunc(overlappingReads, func(a, b OverlappingRead) int {
			if c := cmp.Compare(b.OverlapStart, a.OverlapStart); c != 0 {
				return c
			}
			return cmp.Compare(a.WorkID, b.WorkID)
		})
	}
	if overlappingReads == nil {
		overlappingReads = []OverlappingRead{}
	}

	return BookDetail{
		Work: work, WorkMeta: meta, Editions: editions, CurrentEdition: currentEdition,
		SimilarWorks: s.SimilarWorksForUser(userID, workID, 6), OverlappingReads: overlappingReads,
		HasUserBook: b.ID != 0, UserBook: b, UserBookText: entry.text, Translator: entry.text.Translator,
		ReadThroughs:     s.enrichReads(userID, b, effEdition.Format, entry.reads, work),
		EffectiveProfile: model.EffectiveProfile(work.ReadingProfile, b),
		EffectiveTone:    model.EffectiveTone(work.ToneMask, b),
		Format:           EffectiveBookFormat(b, effEdition.Format),
		FormatOverride:   b.FormatOverride,
		Shelves:          bookShelves(shelves, b.Shelves),
	}, nil
}

func (s *Service) enrichReads(userID uint32, ub model.UserBook, effectiveEdFormat model.Format, reads []ReadThroughDetail, work model.Work) []ReadThroughDetail {
	if reads == nil {
		reads = []ReadThroughDetail{}
	}
	if len(reads) == 0 {
		return reads
	}
	s.st.ViewCatalog(func(cv store.CatalogView) {
		for i := range reads {
			r := &reads[i]
			var progressEd model.Edition
			if r.EditionID != 0 {
				r.Edition, _ = cv.EffectiveEditionForUser(work.ID, r.EditionID, userID)
				progressEd = r.Edition
			} else if refEd, ok := cv.EffectiveEditionForUser(work.ID, 0, userID); ok {
				progressEd = refEd
			}
			r.Format = EffectiveReadFormat(ub, effectiveEdFormat, r.ReadThrough, r.Edition.Format)
			sortLogs(r.ProgressLogs)
			for j, p := range r.ProgressLogs {
				noteRec := model.ProgressNote{Kind: p.NoteKind, AnchorUnit: p.AnchorUnit, Location: p.Location, Text: p.Note}
				r.ProgressLogs[j] = progressView(p.ProgressLog, noteRec, work, progressEd)
			}
			if r.ProgressLogs == nil {
				r.ProgressLogs = []ProgressResult{}
			}
		}
	})
	return reads
}

func sortLogs(logs []ProgressResult) {
	slices.SortFunc(logs, func(a, b ProgressResult) int {
		if c := cmp.Compare(a.LoggedAt, b.LoggedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func bookShelves(shelves []model.UserShelf, mask uint64) []model.UserShelf {
	result := make([]model.UserShelf, 0)
	for _, shelf := range shelves {
		if mask&(uint64(1)<<shelf.Slot) != 0 {
			result = append(result, shelf)
		}
	}
	return result
}

type SimilarWork struct {
	Work  model.Work
	Score int
}

// SimilarWorks finds global L1 works similar to global L1 workID.
func (s *Service) SimilarWorks(workID uint32, limit int) []SimilarWork {
	return s.SimilarWorksForUser(0, workID, limit)
}

// SimilarWorksForUser finds global L1 works similar to workID visible to userID
// (userID == 0 sees global L1 only). Candidate works are always global L1 so
// private user-local works of other users are never exposed.
func (s *Service) SimilarWorksForUser(userID, workID uint32, limit int) []SimilarWork {
	work, ok := s.st.GetWorkForUser(workID, userID)
	if !ok || limit <= 0 {
		return nil
	}
	meta, _ := s.st.GetWorkMetaForUser(workID, userID)
	const (
		perQuery   = 32
		maxQueries = 12
	)
	queries := make([]string, 0, maxQueries)
	add := func(q string) {
		q = strings.ToLower(strings.TrimSpace(q))
		if q != "" && strings.ContainsFunc(q, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) &&
			!slices.Contains(queries, q) {
			queries = append(queries, q)
		}
	}
	for _, author := range work.Authors[:min(4, len(work.Authors))] {
		add(author)
	}
	tokens := func(value string, cap int) {
		for _, token := range strings.FieldsFunc(value, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
			if len(queries) >= cap {
				break
			}
			switch strings.ToLower(token) {
			case "the", "and", "for", "with", "from":
				continue
			}
			if len(token) >= 3 {
				add(token)
			}
		}
	}
	tokens(work.Title, len(queries)+4)
	for _, subject := range meta.Subjects {
		if len(queries) >= 12 {
			break
		}
		tokens(subject, 12)
	}
	type scoredWork struct {
		id    uint32
		score int32
	}
	// Open-addressed dedup table on the stack: <= maxQueries * perQuery + workID = 385 max.
	const seenSize = 1024
	const _ = uint(seenSize - 2*(maxQueries*perQuery+1)) // compile-time load-factor guard (< 50%)
	var seen [seenSize]uint32
	const seenMask = uint32(len(seen) - 1)
	insertSeen := func(id uint32) bool {
		idx := (id * 2654435761) >> 22
		for range len(seen) {
			cur := seen[idx&seenMask]
			if cur == id {
				return false
			}
			if cur == 0 {
				seen[idx&seenMask] = id
				return true
			}
			idx++
		}
		return false
	}
	insertSeen(workID)

	var idBuf [perQuery]uint32
	var candBuf [maxQueries * perQuery]uint32
	candIDs := candBuf[:0]
	for _, q := range queries {
		ids := s.st.SearchWorkIDs(q, perQuery, idBuf[:0])
		for _, id := range ids {
			if id != 0 && insertSeen(id) {
				candIDs = append(candIDs, id)
			}
		}
	}
	if len(candIDs) == 0 {
		return nil
	}

	var result []SimilarWork
	s.st.ViewCatalog(func(cv store.CatalogView) {
		base, baseOK := cv.WorkNumericForUser(workID, userID)
		if !baseOK {
			return
		}
		scoreCand := func(candID uint32) (int32, bool) {
			cand, ok := cv.WorkNumeric(candID)
			if !ok {
				return 0, false
			}
			score := int32(4*bits.OnesCount8(uint8(base.ToneMask&cand.ToneMask)) +
				3*bits.OnesCount32(uint32(base.GenreThemes&cand.GenreThemes)))
			for a := range model.ProfileAxis(4) {
				bv := base.ReadingProfile.Axis(a)
				if (bv == model.AxisExtremeA || bv == model.AxisExtremeB) && bv == cand.ReadingProfile.Axis(a) {
					score += 2
				}
			}
			if cv.WorksShareAuthorFoldForUser(workID, candID, userID) {
				score += 2
			}
			return score, true
		}
		better := func(a, b scoredWork) bool {
			return a.score > b.score || (a.score == b.score && a.id < b.id)
		}
		var top []scoredWork
		if limit <= 32 {
			var topBuf [32]scoredWork
			top = topBuf[:0]
			for _, candID := range candIDs {
				score, ok := scoreCand(candID)
				if !ok {
					continue
				}
				sw := scoredWork{id: candID, score: score}
				if len(top) < limit {
					top = append(top, sw)
					for i := len(top) - 1; i > 0 && better(top[i], top[i-1]); i-- {
						top[i], top[i-1] = top[i-1], top[i]
					}
				} else if better(sw, top[len(top)-1]) {
					top[len(top)-1] = sw
					for i := len(top) - 1; i > 0 && better(top[i], top[i-1]); i-- {
						top[i], top[i-1] = top[i-1], top[i]
					}
				}
			}
		} else {
			top = make([]scoredWork, 0, len(candIDs))
			for _, candID := range candIDs {
				score, ok := scoreCand(candID)
				if !ok {
					continue
				}
				top = append(top, scoredWork{id: candID, score: score})
			}
			slices.SortFunc(top, func(a, b scoredWork) int {
				if a.score != b.score {
					return cmp.Compare(b.score, a.score)
				}
				return cmp.Compare(a.id, b.id)
			})
			top = top[:min(limit, len(top))]
		}
		if len(top) == 0 {
			return
		}
		result = make([]SimilarWork, len(top))
		for i, sw := range top {
			w, _ := cv.GetWork(sw.id)
			result[i] = SimilarWork{Work: w, Score: int(sw.score)}
		}
	})
	return result
}

const (
	maxImportedReads    = 100
	importChunkMaxOps   = 64
	importChunkMaxBytes = 256 << 10
)

// ImportedBook is the normalized personal data for one imported catalog match.
type ImportedBook struct {
	Book                  model.UserBook
	Text                  model.UserBookText
	Reads                 []model.ReadThrough
	Shelves               []string
	UndatedFinishes       uint32
	KeepUnresolvedEdition bool
	ResurrectRemoved      bool
}

// ImportedRowCommit represents one resolved import row and its optional
// personal library merge to commit atomically inside CommitImportedChunk.
type ImportedRowCommit struct {
	Row      model.ImportRow
	HasMerge bool
	Merge    ImportedBook
}

func importStatusRank(s model.Status) int {
	switch s {
	case model.StatusTBR:
		return 0
	case model.StatusReading:
		return 1
	case model.StatusPaused:
		return 2
	case model.StatusDNF:
		return 3
	case model.StatusFinished:
		return 4
	default:
		return -1
	}
}

func normalizeImportShelf(name string) (cleaned, key string) {
	cleaned = model.NormalizeWhitespace(name)
	return cleaned, strings.ToLower(cleaned)
}

type importShelfPlanner struct {
	byNorm map[string]uint8
	taken  uint64
}

func newImportShelfPlanner(existing []model.UserShelf) importShelfPlanner {
	byNorm := make(map[string]uint8, len(existing))
	var taken uint64
	for _, sh := range existing {
		_, key := normalizeImportShelf(sh.Name)
		byNorm[key] = sh.Slot
		taken |= uint64(1) << sh.Slot
	}
	return importShelfPlanner{byNorm: byNorm, taken: taken}
}

func (p *importShelfPlanner) apply(newShelves []model.UserShelf, nextTaken uint64) {
	p.taken = nextTaken
	for _, sh := range newShelves {
		_, key := normalizeImportShelf(sh.Name)
		p.byNorm[key] = sh.Slot
	}
}

type importBookSnapshot struct {
	book  model.UserBook
	text  model.UserBookText
	reads []model.ReadThrough
}

type plannedBookMerge struct {
	commit     store.ImportBookCommit
	hasOps     bool
	newShelves []model.UserShelf
	nextTaken  uint64
}

func planImportedBookMerge(
	userID uint32,
	nowUnix int64,
	in ImportedBook,
	snap importBookSnapshot,
	shelves *importShelfPlanner,
) (plannedBookMerge, error) {
	old := snap.book
	oldText := snap.text
	existingReads := slices.Clone(snap.reads)

	// Re-importing a CSV must never silently resurrect a soft-deleted book
	// unless the caller explicitly sets ResurrectRemoved.
	if old.ID != 0 && old.DeletedAt != 0 && !in.ResurrectRemoved {
		return plannedBookMerge{}, nil
	}

	type readKey struct {
		outcome    model.Outcome
		start, end model.Date
	}
	key := func(r model.ReadThrough) readKey { return readKey{r.Outcome, r.StartedDate, r.EndedDate} }

	var activeIdx []int
	var totalExistingFinished uint32
	for idx, r := range existingReads {
		if r.Outcome == model.OutcomeInProgress {
			activeIdx = append(activeIdx, idx)
		}
		if r.Outcome == model.OutcomeFinished {
			totalExistingFinished++
		}
	}

	b := old
	if b.DeletedAt != 0 && in.ResurrectRemoved {
		b.DeletedAt = 0
		b.FavoriteRank = 0
	}
	b.UserID, b.WorkID = userID, in.Book.WorkID
	if b.EditionID == 0 {
		b.EditionID = in.Book.EditionID
	}
	if b.FormatOverride == model.FormatUnknown && in.Book.FormatOverride != model.FormatUnknown {
		b.FormatOverride = in.Book.FormatOverride
	}
	if b.ID == 0 || importStatusRank(in.Book.Status) > importStatusRank(b.Status) {
		b.Status = in.Book.Status
	}
	if b.ID == 0 {
		b.AddedAt = in.Book.AddedAt
		if b.AddedAt == 0 {
			b.AddedAt = nowUnix
		}
	} else if in.Book.AddedAt > 0 && (b.AddedAt == 0 || in.Book.AddedAt < b.AddedAt) {
		b.AddedAt = in.Book.AddedAt
	}
	if b.Rating == 0 {
		b.Rating = in.Book.Rating
	} else if in.Book.Rating != 0 && in.Book.Rating.Valid() {
		finerPrecision := (b.Rating%4 == 0 && in.Book.Rating%4 != 0) || (b.Rating%2 == 0 && in.Book.Rating%2 != 0)
		diff := int(in.Book.Rating) - int(b.Rating)
		if diff < 0 {
			diff = -diff
		}
		if finerPrecision && diff <= 3 {
			b.Rating = in.Book.Rating
		}
	}
	b.OwnedFormats |= in.Book.OwnedFormats
	if addMask := in.Book.ProfileOverrideMask &^ b.ProfileOverrideMask; addMask != 0 {
		b.ProfileOverrideMask |= addMask
		b.ProfileOverride = b.ProfileOverride.ApplyOverride(addMask, in.Book.ProfileOverride)
	}
	if !b.ToneOverridden && in.Book.ToneOverridden {
		b.ToneOverridden, b.ToneOverride = true, in.Book.ToneOverride
	}

	nextText := oldText
	if oldText.ReviewText == "" {
		nextText.ReviewText = in.Text.ReviewText
		b.ReviewHasSpoilers = b.ReviewHasSpoilers || in.Book.ReviewHasSpoilers
	}
	if oldText.PrivateNotes == "" {
		nextText.PrivateNotes = in.Text.PrivateNotes
	}
	if oldText.ContentWarningNote == "" {
		nextText.ContentWarningNote = in.Text.ContentWarningNote
	}
	if oldText.Translator == "" && in.Text.Translator != "" {
		cleaned, err := sanitizeTranslator(in.Text.Translator)
		if err != nil {
			return plannedBookMerge{}, err
		}
		nextText.Translator = cleaned
	}

	candTaken := shelves.taken
	var candNewShelves []model.UserShelf
	var candByNorm map[string]uint8
	for _, name := range in.Shelves {
		cleaned, norm := normalizeImportShelf(name)
		if cleaned == "" {
			return plannedBookMerge{}, ErrInvalid
		}
		if slot, ok := shelves.byNorm[norm]; ok {
			b.Shelves |= uint64(1) << slot
			continue
		}
		if slot, ok := candByNorm[norm]; ok {
			b.Shelves |= uint64(1) << slot
			continue
		}
		slot := bits.TrailingZeros64(^candTaken)
		if slot == 64 {
			continue
		}
		sh := model.UserShelf{Slot: uint8(slot), Name: cleaned}
		if err := sh.Validate(); err != nil {
			return plannedBookMerge{}, ErrInvalid
		}
		candNewShelves = append(candNewShelves, sh)
		if candByNorm == nil {
			candByNorm = make(map[string]uint8)
		}
		candByNorm[norm] = uint8(slot)
		candTaken |= uint64(1) << slot
		b.Shelves |= uint64(1) << slot
	}

	var bookPtr *model.UserBook
	if b.ID == 0 || b != old {
		b.UpdatedAt = nowUnix
		if err := b.Validate(); err != nil {
			return plannedBookMerge{}, ErrInvalid
		}
		bCopy := b
		bookPtr = &bCopy
	}

	var textPtr *model.UserBookText
	if nextText != oldText {
		tCopy := nextText
		tCopy.UserBookID = b.ID
		textPtr = &tCopy
	}

	var plannedReads []model.ReadThrough
	stageRead := func(editionID uint32, keepUnresolved bool, r model.ReadThrough) error {
		if r.UserBookID != 0 && r.UserBookID != b.ID {
			return ErrInvalid
		}
		if r.WorkID != 0 && r.WorkID != b.WorkID {
			return ErrInvalid
		}
		if editionID == 0 && !keepUnresolved {
			editionID = b.EditionID
		}
		r.UserID, r.EditionID = b.UserID, editionID
		if r.UserBookID == 0 {
			r.UserBookID = b.ID
		}
		if r.WorkID == 0 {
			r.WorkID = b.WorkID
		}
		check := r
		if check.UserBookID == 0 {
			check.UserBookID = 1
		}
		if err := check.Validate(); err != nil {
			return ErrInvalid
		}
		plannedReads = append(plannedReads, r)
		return nil
	}

	undatedFinishes := min(in.UndatedFinishes, maxImportedReads)
	seen := make(map[readKey]bool, len(in.Reads))
	filtered := make([]model.ReadThrough, 0, len(in.Reads))
	var datedFinishedInTotal uint32
	for _, r := range in.Reads {
		if r.UserBookID != 0 && r.UserBookID != b.ID {
			return plannedBookMerge{}, ErrInvalid
		}
		if r.WorkID != 0 && r.WorkID != b.WorkID {
			return plannedBookMerge{}, ErrInvalid
		}
		k := key(r)
		if k == (readKey{outcome: model.OutcomeFinished}) {
			if undatedFinishes < maxImportedReads {
				undatedFinishes++
			}
			continue
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		if r.Outcome == model.OutcomeFinished {
			datedFinishedInTotal++
		}
		filtered = append(filtered, r)
	}

	matched := make([]bool, len(existingReads))
	handled := make([]bool, len(filtered))
	merged := 0

	// Pass 1: exact matches, Case A (enrich Goodreads finish/DNF with StoryGraph start date),
	// and Case B (Goodreads re-imported over StoryGraph).
	for ri, r := range filtered {
		rk := key(r)
		exactIdx := -1
		for i, ex := range existingReads {
			if !matched[i] && key(ex) == rk {
				exactIdx = i
				break
			}
		}
		if exactIdx >= 0 {
			matched[exactIdx] = true
			handled[ri] = true
			continue
		}
		if (r.Outcome == model.OutcomeFinished || r.Outcome == model.OutcomeDNF) && r.EndedDate != 0 {
			if r.StartedDate != 0 {
				// Case A: enrich existing undated-start read-through in place.
				for i, ex := range existingReads {
					if !matched[i] && ex.Outcome == r.Outcome && ex.EndedDate == r.EndedDate && ex.StartedDate == 0 &&
						r.StartedDate <= ex.EndedDate {
						if merged >= maxImportedReads {
							break
						}
						ex.StartedDate = r.StartedDate
						if ex.EditionID == 0 && !in.KeepUnresolvedEdition {
							ex.EditionID = firstID(in.Book.EditionID, b.EditionID)
						}
						if err := stageRead(ex.EditionID, in.KeepUnresolvedEdition, ex); err != nil {
							return plannedBookMerge{}, err
						}
						existingReads[i] = ex
						matched[i] = true
						handled[ri] = true
						merged++
						break
					}
				}
			} else {
				// Case B: incoming read without start date is already covered by existing read with same outcome and end date.
				for i, ex := range existingReads {
					if !matched[i] && ex.Outcome == r.Outcome && ex.EndedDate == r.EndedDate {
						matched[i] = true
						handled[ri] = true
						break
					}
				}
			}
		}
	}

	// If the existing book or the import sets Finished or DNF, close any open
	// in-progress read and skip incoming in-progress reads so StartReRead is not blocked.
	closing := b.Status == model.StatusFinished || b.Status == model.StatusDNF ||
		in.Book.Status == model.StatusFinished || in.Book.Status == model.StatusDNF
	closeOutcome := model.OutcomeFinished
	if b.Status == model.StatusDNF || (b.Status != model.StatusFinished && in.Book.Status == model.StatusDNF) {
		closeOutcome = model.OutcomeDNF
	}
	active := len(activeIdx) > 0
	totalIncomingFinishes := datedFinishedInTotal + undatedFinishes

	// Pass 2: Case C (upgrade undated Goodreads finish in place), close active reads, or insert new reads.
	for ri, r := range filtered {
		if handled[ri] || (r.Outcome == model.OutcomeInProgress && (active || closing)) {
			continue
		}
		if merged >= maxImportedReads {
			continue
		}
		// Case C: always upgrade an unmatched existing undated finish in place before inserting a new dated finish.
		if r.Outcome == model.OutcomeFinished && r.EndedDate != 0 &&
			(r.StartedDate == 0 || r.StartedDate <= r.EndedDate) {
			upgraded := false
			for i, ex := range existingReads {
				if !matched[i] && ex.Outcome == model.OutcomeFinished && ex.StartedDate == 0 && ex.EndedDate == 0 {
					ex.StartedDate = r.StartedDate
					ex.EndedDate = r.EndedDate
					if ex.EditionID == 0 && !in.KeepUnresolvedEdition {
						ex.EditionID = firstID(in.Book.EditionID, b.EditionID)
					}
					if err := stageRead(ex.EditionID, in.KeepUnresolvedEdition, ex); err != nil {
						return plannedBookMerge{}, err
					}
					existingReads[i] = ex
					matched[i] = true
					merged++
					upgraded = true
					break
				}
			}
			if upgraded {
				continue
			}
		}
		if closing && len(activeIdx) > 0 && r.Outcome == closeOutcome {
			ai := activeIdx[0]
			ar := existingReads[ai]
			if r.StartedDate != 0 {
				ar.StartedDate = r.StartedDate
			}
			if r.EndedDate == 0 || ar.StartedDate == 0 || r.EndedDate >= ar.StartedDate {
				ar.Outcome = closeOutcome
				ar.EndedDate = r.EndedDate
				if ar.EditionID == 0 && !in.KeepUnresolvedEdition {
					ar.EditionID = firstID(in.Book.EditionID, b.EditionID)
				}
				if err := stageRead(ar.EditionID, in.KeepUnresolvedEdition, ar); err != nil {
					return plannedBookMerge{}, err
				}
				existingReads[ai] = ar
				matched[ai] = true
				activeIdx = activeIdx[1:]
				active = len(activeIdx) > 0
				if closeOutcome == model.OutcomeFinished {
					totalExistingFinished++
				}
				merged++
				continue
			}
		}
		if err := stageRead(in.Book.EditionID, in.KeepUnresolvedEdition, r); err != nil {
			return plannedBookMerge{}, err
		}
		if r.Outcome == model.OutcomeFinished {
			totalExistingFinished++
		}
		active = active || r.Outcome == model.OutcomeInProgress
		merged++
	}
	if closing {
		for _, ai := range activeIdx {
			ar := existingReads[ai]
			ar.Outcome = closeOutcome
			if ar.EditionID == 0 && !in.KeepUnresolvedEdition {
				ar.EditionID = firstID(in.Book.EditionID, b.EditionID)
			}
			if err := stageRead(ar.EditionID, in.KeepUnresolvedEdition, ar); err != nil {
				return plannedBookMerge{}, err
			}
			existingReads[ai] = ar
			matched[ai] = true
			if closeOutcome == model.OutcomeFinished {
				totalExistingFinished++
			}
			merged++
		}
	}
	// Case D: distinct undated finishes can only be represented by their count.
	// Avoid double-counting when existing dated finishes already satisfy the desired total.
	totalDesiredFinishes := min(totalIncomingFinishes, maxImportedReads)
	for totalExistingFinished < totalDesiredFinishes && merged < maxImportedReads {
		if err := stageRead(in.Book.EditionID, in.KeepUnresolvedEdition, model.ReadThrough{Outcome: model.OutcomeFinished}); err != nil {
			return plannedBookMerge{}, err
		}
		totalExistingFinished++
		merged++
	}

	commit := store.ImportBookCommit{
		Book:  bookPtr,
		Text:  textPtr,
		Reads: plannedReads,
	}
	return plannedBookMerge{
		commit:     commit,
		hasOps:     bookPtr != nil || textPtr != nil || len(plannedReads) > 0,
		newShelves: candNewShelves,
		nextTaken:  candTaken,
	}, nil
}

// MergeImportedBook serializes the merge with ordinary reading and shelf edits
// and commits all resulting shelves, book, text, and read-through mutations in
// at most one atomic opBatch WAL frame.
func (s *Service) MergeImportedBook(ctx context.Context, userID uint32, in ImportedBook) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer s.lockUser(userID)()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, err := s.catalogForUser(userID, in.Book.WorkID, in.Book.EditionID); err != nil {
		return err
	}
	var snap importBookSnapshot
	var existingShelves []model.UserShelf
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		snap.book, _ = v.GetBook(in.Book.WorkID)
		if snap.book.ID != 0 {
			snap.text, _ = v.BookText(snap.book.ID)
			v.ReadThroughs(snap.book.ID, func(r model.ReadThrough) bool {
				snap.reads = append(snap.reads, r)
				return true
			})
		}
		existingShelves = v.Shelves()
		return nil
	})
	if err != nil {
		return err
	}
	shelfPlanner := newImportShelfPlanner(existingShelves)
	planned, err := planImportedBookMerge(userID, s.now().Unix(), in, snap, &shelfPlanner)
	if err != nil {
		return err
	}
	var batch store.ImportBatchCommit
	batch.Shelves = planned.newShelves
	if planned.hasOps {
		batch.Books = []store.ImportBookCommit{planned.commit}
	}
	if batch.OpCount() == 0 {
		return nil
	}
	if ops := batch.OpCount(); ops > store.ImportBatchMaxOps {
		return fmt.Errorf("imported book merge exceeds atomic batch op limit (%d > %d): %w", ops, store.ImportBatchMaxOps, ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.st.CommitImportBatch(userID, batch)
}

// CommitImportedChunk commits the largest admissible prefix of items for userID
// in at most one atomic CommitImportBatch WAL frame. For nonempty items, on
// err == nil it guarantees committed >= 1; on err != nil it guarantees
// committed == 0 with zero library mutation.
func (s *Service) CommitImportedChunk(ctx context.Context, userID uint32, items []ImportedRowCommit) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, nil
	}
	defer s.lockUser(userID)()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Determine the candidate prefix window: at most importChunkMaxOps items
	// (every item contributes at least 1 ImportRow op) and stopping before any
	// duplicate nonzero WorkID so the next chunk replans against fresh state.
	windowLen := min(len(items), importChunkMaxOps)
	seenWorks := make(map[uint32]bool, windowLen)
	var workIDs []uint32
	for i := range windowLen {
		if !items[i].HasMerge {
			continue
		}
		wid := items[i].Merge.Book.WorkID
		rwid := items[i].Row.ResolvedWorkID
		if (wid != 0 && seenWorks[wid]) || (rwid != 0 && seenWorks[rwid]) {
			windowLen = i
			break
		}
		if wid != 0 {
			seenWorks[wid] = true
			workIDs = append(workIDs, wid)
		}
		if rwid != 0 && rwid != wid {
			seenWorks[rwid] = true
		}
	}

	// Snapshot existing shelves and per-work library state under ViewLibrary,
	// releasing the library read lock before any catalog checks or WAL commit.
	var existingShelves []model.UserShelf
	snaps := make(map[uint32]importBookSnapshot, len(workIDs))
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		existingShelves = v.Shelves()
		for _, wid := range workIDs {
			var snap importBookSnapshot
			snap.book, _ = v.GetBook(wid)
			if snap.book.ID != 0 {
				snap.text, _ = v.BookText(snap.book.ID)
				v.ReadThroughs(snap.book.ID, func(r model.ReadThrough) bool {
					snap.reads = append(snap.reads, r)
					return true
				})
			}
			snaps[wid] = snap
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	nowUnix := s.now().Unix()
	shelfPlanner := newImportShelfPlanner(existingShelves)
	var batch store.ImportBatchCommit
	batchOps := 0
	batchBytes := uint64(binary.MaxVarintLen64)
	committed := 0

	for i := range windowLen {
		item := items[i]
		row := item.Row
		if row.UserID != 0 && row.UserID != userID {
			if committed > 0 {
				break
			}
			return 0, ErrForbidden
		}
		row.UserID = userID
		if err := row.Validate(); err != nil {
			if committed > 0 {
				break
			}
			return 0, ErrInvalid
		}

		var planned plannedBookMerge
		if item.HasMerge {
			if item.Merge.Book.WorkID == 0 ||
				(row.ResolvedWorkID != 0 && row.ResolvedWorkID != item.Merge.Book.WorkID) ||
				(row.ResolvedEditionID != 0 && item.Merge.Book.EditionID != 0 && row.ResolvedEditionID != item.Merge.Book.EditionID) {
				if committed > 0 {
					break
				}
				return 0, ErrInvalid
			}
			if _, _, err := s.catalogForUser(userID, item.Merge.Book.WorkID, item.Merge.Book.EditionID); err != nil {
				if committed > 0 {
					break
				}
				return 0, err
			}
			var planErr error
			planned, planErr = planImportedBookMerge(userID, nowUnix, item.Merge, snaps[item.Merge.Book.WorkID], &shelfPlanner)
			if planErr != nil {
				if committed > 0 {
					break
				}
				return 0, planErr
			}
		}

		itemBatch := store.ImportBatchCommit{
			Shelves: planned.newShelves,
			Rows:    []model.ImportRow{row},
		}
		if planned.hasOps {
			itemBatch.Books = []store.ImportBookCommit{planned.commit}
		}
		itemOps := itemBatch.OpCount()
		itemBytes := store.EstimateImportBatchWALBytes(itemBatch) - uint64(binary.MaxVarintLen64)
		candOps := batchOps + itemOps
		candBytes := batchBytes + itemBytes

		if committed > 0 {
			if candOps > importChunkMaxOps || candBytes > importChunkMaxBytes ||
				candOps > store.ImportBatchMaxOps || candBytes > store.ImportBatchMaxPayload {
				break
			}
		} else {
			if candOps > store.ImportBatchMaxOps {
				return 0, fmt.Errorf("import row %d exceeds atomic batch op limit (%d > %d): %w",
					row.RowIndex, candOps, store.ImportBatchMaxOps, ErrInvalid)
			}
		}

		// Item accepted: apply speculative shelf allocations and append to batch.
		if len(planned.newShelves) > 0 {
			shelfPlanner.apply(planned.newShelves, planned.nextTaken)
			batch.Shelves = append(batch.Shelves, planned.newShelves...)
		}
		if planned.hasOps {
			batch.Books = append(batch.Books, planned.commit)
		}
		batch.Rows = append(batch.Rows, row)
		batchOps = candOps
		batchBytes = candBytes
		committed++
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := s.st.CommitImportBatch(userID, batch); err != nil {
		if committed == 1 && errors.Is(err, ErrInvalid) && batchBytes > store.ImportBatchMaxPayload {
			return 0, fmt.Errorf("import row %d exceeds atomic batch payload limit (estimated %d bytes, max %d): %w",
				batch.Rows[0].RowIndex, batchBytes, store.ImportBatchMaxPayload, err)
		}
		return 0, err
	}
	return committed, nil
}
