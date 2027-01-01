package service

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	maxUserEditionContributors = 20
	maxUserContributorBytes    = 128
)

// CreateUserWorkAndAddInput configures creation of a private user-local Work,
// its user-local ReferenceEdition, optional WorkMeta, shelf addition, and
// best-effort SubmissionNewWork review queue entry.
type CreateUserWorkAndAddInput struct {
	Title          string
	Subtitle       string
	Authors        []string
	Contributors   []model.Contributor
	ISBN13         string
	ISBN10         string
	Year           int16
	SeriesName     string
	SeriesPosition string
	PageCount      uint32
	AudioSeconds   uint32
	Format         model.Format
	Publisher      string
	Language       string
	Description    string
	Subjects       []string
	Status         model.Status
	L2WorkKey      string // optional sanitized Open Library work key provenance (e.g. "/works/OL501W")
	Source         string // optional provenance tag (e.g. "web_manual", "web_l2_prefill")
}

// CreateUserWorkAndAddResult returns the created user-local Work, its
// user-local ReferenceEdition, and the UserBook added to the owner's shelf.
type CreateUserWorkAndAddResult struct {
	Work     model.Work
	Edition  model.Edition
	UserBook model.UserBook
}

// CreateUserEditionInput configures creation of a private user-local Edition
// attached to an existing visible Work (EditionFlagDelta when the parent work
// is global L1; unflagged when the parent work is user-local).
type CreateUserEditionInput struct {
	Title          string
	Format         model.Format
	ISBN13         string
	ISBN10         string
	ASIN           string
	OpenLibraryKey string
	PageCount      uint32
	AudioSeconds   uint32
	Publisher      string
	PublishYear    int16
	Abridged       model.AbridgedState
	Language       string
	Narrator       string
	Translator     string
	Contributors   []model.Contributor
}

// FormatKey returns the canonical lowercase slug for a model.Format, or "" for FormatUnknown.
func FormatKey(f model.Format) string {
	switch f {
	case model.FormatPrint:
		return "print"
	case model.FormatEbook:
		return "ebook"
	case model.FormatAudiobook:
		return "audiobook"
	case model.FormatHardcover:
		return "hardcover"
	case model.FormatPaperback:
		return "paperback"
	default:
		return ""
	}
}

func cleanISBNPair(raw13, raw10 string) (isbn13, isbn10 string, err error) {
	raw13 = strings.TrimSpace(raw13)
	raw10 = strings.TrimSpace(raw10)
	if raw13 != "" {
		v := model.ValidISBN(raw13)
		if v == "" {
			return "", "", ErrInvalid
		}
		if len(v) == 13 {
			isbn13 = v
		} else {
			isbn10 = v
			isbn13, _ = model.ISBN10To13(v)
		}
	}
	if raw10 != "" {
		v := model.ValidISBN(raw10)
		if v == "" {
			return "", "", ErrInvalid
		}
		if len(v) == 10 {
			isbn10 = v
			if isbn13 == "" {
				isbn13, _ = model.ISBN10To13(v)
			}
		} else if isbn13 == "" {
			isbn13 = v
		}
	}
	if isbn13 != "" && isbn10 == "" {
		isbn10, _ = model.ISBN13To10(isbn13)
	}
	return isbn13, isbn10, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// marshalSubmissionPayloadBounded encodes payload JSON guaranteed to be
// <= model.MaxSubmissionPayloadBytes after JSON escaping by progressively
// shrinking field budgets, dropping optional fields, and falling back to minimal.
func marshalSubmissionPayloadBounded(build func(maxBytes int, includeOptional bool) any, minimal any) string {
	for _, includeOpt := range []bool{true, false} {
		for _, limit := range []int{768, 512, 256, 128, 64, 32, 16} {
			if raw, err := json.Marshal(build(limit, includeOpt)); err == nil && len(raw) <= model.MaxSubmissionPayloadBytes {
				return string(raw)
			}
		}
	}
	if raw, err := json.Marshal(minimal); err == nil && len(raw) <= model.MaxSubmissionPayloadBytes {
		return string(raw)
	}
	return "{}"
}

func (s *Service) enqueueCatalogSubmissionBestEffort(userID uint32, kind model.SubmissionKind, workID, editionID uint32, payloadJSON string) {
	if userID == 0 || workID == 0 {
		return
	}
	now := s.now().Unix()
	if _, err := s.st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      userID,
		Kind:        kind,
		Status:      model.SubmissionOpen,
		WorkID:      workID,
		EditionID:   editionID,
		PayloadJSON: payloadJSON,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil && !errors.Is(err, store.ErrSubmissionLimit) {
		slog.Warn("catalog submission enqueue failed",
			"user_id", userID,
			"kind", kind.String(),
			"work_id", workID,
			"edition_id", editionID,
			"err", err,
		)
	}
}

func normalizeAndBoundContributors(in []model.Contributor, narrator, translator string) ([]model.Contributor, error) {
	rawCount := len(in)
	if model.NormalizeWhitespace(narrator) != "" {
		rawCount++
	}
	if model.NormalizeWhitespace(translator) != "" {
		rawCount++
	}
	if rawCount > maxUserEditionContributors {
		return nil, ErrInvalid
	}
	var out []model.Contributor
	add := func(name, role string) error {
		name = model.NormalizeWhitespace(name)
		role = model.NormalizeWhitespace(role)
		if name == "" {
			return nil
		}
		if len(name) > maxUserContributorBytes || len(role) > maxUserContributorBytes {
			return ErrInvalid
		}
		c := model.Contributor{Name: name, Role: role}
		if c.Validate() != nil {
			return ErrInvalid
		}
		for _, existing := range out {
			if strings.EqualFold(existing.Name, c.Name) && strings.EqualFold(existing.Role, c.Role) {
				return nil
			}
		}
		out = append(out, c)
		return nil
	}
	for _, c := range in {
		if model.NormalizeWhitespace(c.Name) == "" || model.NormalizeWhitespace(c.Role) == "" {
			return nil, ErrInvalid
		}
		if err := add(c.Name, c.Role); err != nil {
			return nil, err
		}
	}
	if err := add(narrator, "Narrator"); err != nil {
		return nil, err
	}
	if err := add(translator, "Translator"); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateUserWorkAndAdd creates a strictly private user-local Work
// (OwnerUserID = userID) and user-local ReferenceEdition
// (OwnerUserID = userID, Flags = EditionFlagReference), saves any optional
// WorkMeta, adds the book to userID's shelf, and best-effort enqueues a
// SubmissionNewWork entry (silently ignoring store.ErrSubmissionLimit).
// Global L1 (OwnerUserID == 0) is never mutated.
func (s *Service) CreateUserWorkAndAdd(userID uint32, in CreateUserWorkAndAddInput) (CreateUserWorkAndAddResult, error) {
	if userID == 0 {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}
	title := model.NormalizeWhitespace(in.Title)
	if title == "" {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}
	if !in.Format.Valid() {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}
	status := in.Status
	if status == 0 {
		status = model.StatusTBR
	}
	if !status.Valid() {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}
	isbn13, isbn10, err := cleanISBNPair(in.ISBN13, in.ISBN10)
	if err != nil {
		return CreateUserWorkAndAddResult{}, err
	}

	var authors []string
	for _, a := range in.Authors {
		if clean := model.NormalizeWhitespace(a); clean != "" {
			authors = append(authors, clean)
		}
	}
	contributors, err := normalizeAndBoundContributors(in.Contributors, "", "")
	if err != nil {
		return CreateUserWorkAndAddResult{}, err
	}

	subtitle := model.NormalizeWhitespace(in.Subtitle)
	seriesName := model.NormalizeWhitespace(in.SeriesName)
	seriesPos := model.NormalizeWhitespace(in.SeriesPosition)
	publisher := model.NormalizeWhitespace(in.Publisher)
	language := strings.TrimSpace(in.Language)
	description := strings.TrimSpace(in.Description)
	var subjects []string
	for _, subj := range in.Subjects {
		if clean := model.NormalizeWhitespace(subj); clean != "" {
			subjects = append(subjects, clean)
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return CreateUserWorkAndAddResult{}, err
	}
	workInput := model.Work{
		OwnerUserID: userID,
		Key:         "manual:" + hex.EncodeToString(rnd[:]),
		Title:       title,
		Authors:     authors,
		Year:        in.Year,
		MedianPages: in.PageCount,
	}
	if err := workInput.Validate(); err != nil {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}

	edInput := model.Edition{
		OwnerUserID:  userID,
		WorkID:       1, // placeholder for pre-validation; overwritten with work.ID below
		Title:        title,
		Format:       in.Format,
		ISBN13:       isbn13,
		ISBN10:       isbn10,
		PageCount:    in.PageCount,
		AudioSeconds: in.AudioSeconds,
		PublishYear:  in.Year,
		Publisher:    publisher,
		Language:     language,
		Contributors: contributors,
		Flags:        model.EditionFlagReference,
	}
	if err := edInput.Validate(); err != nil {
		return CreateUserWorkAndAddResult{}, ErrInvalid
	}

	hasMeta := subtitle != "" || description != "" || seriesName != "" || seriesPos != "" || len(subjects) > 0
	if hasMeta {
		metaPrecheck := model.WorkMeta{
			WorkID:         1,
			Subtitle:       subtitle,
			Description:    description,
			SeriesName:     seriesName,
			SeriesPosition: seriesPos,
			Subjects:       subjects,
		}
		if err := metaPrecheck.Validate(); err != nil {
			return CreateUserWorkAndAddResult{}, ErrInvalid
		}
	}

	work, err := s.st.PutWork(workInput)
	if err != nil {
		return CreateUserWorkAndAddResult{}, err
	}
	if hasMeta {
		if err := s.st.PutWorkMeta(model.WorkMeta{
			WorkID:         work.ID,
			Subtitle:       subtitle,
			Description:    description,
			SeriesName:     seriesName,
			SeriesPosition: seriesPos,
			Subjects:       subjects,
		}); err != nil {
			return CreateUserWorkAndAddResult{}, err
		}
	}
	edInput.WorkID = work.ID
	savedEd, err := s.st.PutEdition(edInput)
	if err != nil {
		return CreateUserWorkAndAddResult{}, err
	}
	ub, err := s.AddBook(userID, AddBookInput{
		WorkID:    work.ID,
		EditionID: savedEd.ID,
		Status:    status,
	})
	if err != nil {
		return CreateUserWorkAndAddResult{}, err
	}

	// Best-effort review queue submission with post-marshal size guarantee.
	l2WorkKey := model.NormalizeOLWorkKey(in.L2WorkKey)
	srcTag := truncateUTF8Bytes(strings.TrimSpace(in.Source), 32)
	type newWorkPayload struct {
		Title        string   `json:"title,omitempty"`
		Authors      []string `json:"authors,omitempty"`
		Year         int16    `json:"year,omitempty"`
		Pages        uint32   `json:"pages,omitempty"`
		AudioSeconds uint32   `json:"audio_seconds,omitempty"`
		ISBN13       string   `json:"isbn13,omitempty"`
		ISBN10       string   `json:"isbn10,omitempty"`
		Format       string   `json:"format,omitempty"`
		L2WorkKey    string   `json:"l2_work_key,omitempty"`
		Source       string   `json:"source,omitempty"`
	}
	payloadJSON := marshalSubmissionPayloadBounded(
		func(maxBytes int, includeOptional bool) any {
			titleLimit := min(maxBytes, 256)
			p := newWorkPayload{
				Title:     truncateUTF8Bytes(title, titleLimit),
				ISBN13:    isbn13,
				Format:    FormatKey(in.Format),
				L2WorkKey: truncateUTF8Bytes(l2WorkKey, 64),
				Source:    srcTag,
			}
			if includeOptional {
				subAuthors := slices.Clone(authors)
				if len(subAuthors) > 6 {
					subAuthors = subAuthors[:6]
				}
				authorMax := min(maxBytes, 128)
				for i := range subAuthors {
					subAuthors[i] = truncateUTF8Bytes(subAuthors[i], authorMax)
				}
				p.Authors = subAuthors
				p.Year = in.Year
				p.Pages = in.PageCount
				p.AudioSeconds = in.AudioSeconds
				p.ISBN10 = isbn10
			}
			return p
		},
		newWorkPayload{
			ISBN13:    isbn13,
			L2WorkKey: truncateUTF8Bytes(l2WorkKey, 64),
			Source:    srcTag,
		},
	)
	s.enqueueCatalogSubmissionBestEffort(userID, model.SubmissionNewWork, work.ID, savedEd.ID, payloadJSON)

	return CreateUserWorkAndAddResult{
		Work:     work,
		Edition:  savedEd,
		UserBook: ub,
	}, nil
}

// CreateUserEdition creates a private user-local Edition (OwnerUserID = userID)
// for a Work visible to userID. When the parent work is global L1
// (OwnerUserID == 0), the edition is flagged EditionFlagDelta (never
// EditionFlagReference); when the parent work is user-local, Flags is 0.
// If the user already has the work on their shelf, their UserBook (and active
// read-through) is switched onto the new edition via ChangeEdition. A
// SubmissionNewEdition review entry is enqueued best-effort for every persisted
// edition.
func (s *Service) CreateUserEdition(userID, workID uint32, in CreateUserEditionInput) (model.Edition, error) {
	if userID == 0 {
		return model.Edition{}, ErrInvalid
	}
	if workID == 0 {
		return model.Edition{}, ErrNotFound
	}
	work, ok := s.st.GetWorkForUser(workID, userID)
	if !ok {
		return model.Edition{}, ErrNotFound
	}
	if !in.Format.Valid() || !in.Abridged.Valid() {
		return model.Edition{}, ErrInvalid
	}
	isbn13, isbn10, err := cleanISBNPair(in.ISBN13, in.ISBN10)
	if err != nil {
		return model.Edition{}, err
	}
	asin := strings.ToUpper(strings.TrimSpace(in.ASIN))
	if len(asin) > 32 {
		return model.Edition{}, ErrInvalid
	}
	var olEdKey string
	if strings.TrimSpace(in.OpenLibraryKey) != "" {
		olEdKey = model.NormalizeOLEditionKey(in.OpenLibraryKey)
		if olEdKey == "" {
			return model.Edition{}, ErrInvalid
		}
	}

	contributors, err := normalizeAndBoundContributors(in.Contributors, in.Narrator, in.Translator)
	if err != nil {
		return model.Edition{}, err
	}

	var flags uint8
	if work.OwnerUserID == 0 {
		flags = model.EditionFlagDelta
	}

	ed := model.Edition{
		WorkID:         workID,
		OwnerUserID:    userID,
		Title:          model.NormalizeWhitespace(in.Title),
		Format:         in.Format,
		Abridged:       in.Abridged,
		ISBN13:         isbn13,
		ISBN10:         isbn10,
		ASIN:           asin,
		OpenLibraryKey: olEdKey,
		PageCount:      in.PageCount,
		AudioSeconds:   in.AudioSeconds,
		Publisher:      model.NormalizeWhitespace(in.Publisher),
		PublishYear:    in.PublishYear,
		Language:       strings.TrimSpace(in.Language),
		Contributors:   contributors,
		Flags:          flags,
	}
	if err := ed.Validate(); err != nil {
		return model.Edition{}, ErrInvalid
	}

	// Verify user's library can be read cleanly before persisting any edition.
	var onShelf bool
	if err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		if b, found := v.GetBook(workID); found && isLiveBook(b) {
			onShelf = true
		}
		return nil
	}); err != nil {
		return model.Edition{}, err
	}

	savedEd, err := s.st.PutEdition(ed)
	if err != nil {
		return model.Edition{}, err
	}

	// Always enqueue best-effort review submission for the persisted edition.
	type subContrib struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	type newEditionPayload struct {
		Title          string       `json:"title,omitempty"`
		Format         string       `json:"format,omitempty"`
		ISBN13         string       `json:"isbn13,omitempty"`
		ISBN10         string       `json:"isbn10,omitempty"`
		ASIN           string       `json:"asin,omitempty"`
		OpenLibraryKey string       `json:"ol_edition_key,omitempty"`
		PageCount      uint32       `json:"page_count,omitempty"`
		AudioSeconds   uint32       `json:"audio_seconds,omitempty"`
		Publisher      string       `json:"publisher,omitempty"`
		PublishYear    int16        `json:"publish_year,omitempty"`
		Abridged       string       `json:"abridged,omitempty"`
		Language       string       `json:"language,omitempty"`
		Contributors   []subContrib `json:"contributors,omitempty"`
	}
	var abridgedStr string
	if in.Abridged != model.AbridgedUnknown {
		abridgedStr = in.Abridged.String()
	}
	payloadJSON := marshalSubmissionPayloadBounded(
		func(maxBytes int, includeOptional bool) any {
			titleLimit := min(maxBytes, 256)
			p := newEditionPayload{
				Title:          truncateUTF8Bytes(ed.Title, titleLimit),
				Format:         FormatKey(ed.Format),
				ISBN13:         ed.ISBN13,
				ASIN:           ed.ASIN,
				OpenLibraryKey: ed.OpenLibraryKey,
			}
			if includeOptional {
				p.ISBN10 = ed.ISBN10
				p.PageCount = ed.PageCount
				p.AudioSeconds = ed.AudioSeconds
				p.Publisher = truncateUTF8Bytes(ed.Publisher, min(maxBytes, 128))
				p.PublishYear = ed.PublishYear
				p.Abridged = abridgedStr
				p.Language = truncateUTF8Bytes(ed.Language, 32)
				contribMax := min(maxBytes, 96)
				for i, c := range contributors {
					if i >= 6 {
						break
					}
					p.Contributors = append(p.Contributors, subContrib{
						Name: truncateUTF8Bytes(c.Name, contribMax),
						Role: truncateUTF8Bytes(c.Role, 32),
					})
				}
			}
			return p
		},
		newEditionPayload{
			Format:         FormatKey(ed.Format),
			ISBN13:         ed.ISBN13,
			ASIN:           ed.ASIN,
			OpenLibraryKey: ed.OpenLibraryKey,
		},
	)
	s.enqueueCatalogSubmissionBestEffort(userID, model.SubmissionNewEdition, workID, savedEd.ID, payloadJSON)

	// Switch the user's shelf entry onto the new edition if present.
	if onShelf {
		if _, err := s.ChangeEdition(userID, workID, savedEd.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return savedEd, err
		}
	}

	return savedEd, nil
}

// SubmitCatalogUpdate enqueues a user-submitted metadata fix suggestion
// (SubmissionSuggestUpdate) for a Work visible to userID. Global catalog
// records are never mutated; store.ErrSubmissionLimit is returned directly so
// callers can present a friendly quota message.
func (s *Service) SubmitCatalogUpdate(userID, workID uint32, category model.SubmissionCategory, proposedValue, note string) (model.CatalogSubmission, error) {
	if userID == 0 {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if workID == 0 {
		return model.CatalogSubmission{}, ErrNotFound
	}
	if _, ok := s.st.GetWorkForUser(workID, userID); !ok {
		return model.CatalogSubmission{}, ErrNotFound
	}
	if !category.Valid() || category == model.SubmissionCatNone {
		return model.CatalogSubmission{}, ErrInvalid
	}
	proposedValue = strings.TrimSpace(proposedValue)
	note = strings.TrimSpace(note)
	if !utf8.ValidString(proposedValue) || !utf8.ValidString(note) {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if proposedValue == "" && note == "" {
		return model.CatalogSubmission{}, ErrInvalid
	}

	type suggestUpdatePayload struct {
		ProposedValue string `json:"proposed_value,omitempty"`
		Note          string `json:"note,omitempty"`
	}
	payloadJSON := marshalSubmissionPayloadBounded(
		func(maxBytes int, includeOptional bool) any {
			p := suggestUpdatePayload{
				ProposedValue: truncateUTF8Bytes(proposedValue, maxBytes),
			}
			if includeOptional || proposedValue == "" {
				p.Note = truncateUTF8Bytes(note, maxBytes)
			}
			return p
		},
		suggestUpdatePayload{
			ProposedValue: truncateUTF8Bytes(proposedValue, 64),
			Note:          truncateUTF8Bytes(note, 64),
		},
	)
	now := s.now().Unix()
	return s.st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      userID,
		Kind:        model.SubmissionSuggestUpdate,
		Status:      model.SubmissionOpen,
		Category:    category,
		WorkID:      workID,
		PayloadJSON: payloadJSON,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
}

// ListUserWorkSubmissions returns ONLY userID's open catalog submissions for
// workID in deterministic ascending ID order (strictly tenant-isolated).
func (s *Service) ListUserWorkSubmissions(userID, workID uint32) []model.CatalogSubmission {
	if userID == 0 || workID == 0 {
		return nil
	}
	if _, ok := s.st.GetWorkForUser(workID, userID); !ok {
		return nil
	}
	subs := s.st.ListUserCatalogSubmissions(userID)
	if len(subs) == 0 {
		return nil
	}
	var out []model.CatalogSubmission
	for _, sub := range subs {
		if sub.Status == model.SubmissionOpen && sub.WorkID == workID {
			out = append(out, sub)
		}
	}
	return out
}

// UserPendingCoverMap returns a per-user map of workID -> 64-char lowercase hex
// SHA-256 for userID's open SubmissionSubmitCover submissions (newest open
// submission wins per work). Returns nil with zero allocations when the user
// has no open cover submissions.
func (s *Service) UserPendingCoverMap(userID uint32) map[uint32]string {
	if userID == 0 {
		return nil
	}
	subs := s.st.ListUserCatalogSubmissions(userID)
	if len(subs) == 0 {
		return nil
	}
	var out map[uint32]string
	for _, sub := range subs {
		if sub.Status != model.SubmissionOpen || sub.Kind != model.SubmissionSubmitCover || sub.WorkID == 0 || sub.PendingCoverSHA256 == [32]byte{} {
			continue
		}
		if out == nil {
			out = make(map[uint32]string)
		}
		out[sub.WorkID] = hex.EncodeToString(sub.PendingCoverSHA256[:])
	}
	return out
}

// WithdrawSubmission transitions an open submission owned by userID to
// SubmissionWithdrawn. If the withdrawn submission referenced a pending cover
// file that is no longer referenced by any remaining open submission of userID,
// the quarantined file is unlinked cleanly from disk.
func (s *Service) WithdrawSubmission(userID, submissionID uint32) error {
	if userID == 0 {
		return ErrNotFound
	}
	if submissionID == 0 {
		return ErrInvalid
	}
	defer s.lockUser(userID)()

	var pendingSHA [32]byte
	for _, sub := range s.st.ListUserCatalogSubmissions(userID) {
		if sub.ID == submissionID {
			pendingSHA = sub.PendingCoverSHA256
			break
		}
	}

	if err := s.st.WithdrawCatalogSubmission(userID, submissionID, s.now().Unix()); err != nil {
		return err
	}
	if pendingSHA != [32]byte{} && !s.st.UserOwnsPendingCover(userID, pendingSHA) {
		s.removePendingCoverFile(userID, pendingSHA)
	}
	return nil
}
