package service

import (
	"cmp"
	"encoding/csv"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// ExportJSONOptions controls optional behavior for ExportJSONWithOptions.
type ExportJSONOptions struct {
	IncludeRemoved bool
}

type exportUser struct {
	Key           string       `json:"key"`
	Handle        string       `json:"handle"`
	DisplayName   string       `json:"display_name"`
	Email         string       `json:"email"`
	EmailVerified bool         `json:"email_verified"`
	HasPassword   bool         `json:"has_password"`
	TOTPEnabled   bool         `json:"totp_enabled"`
	YearlyGoals   []exportGoal `json:"yearly_goals"`
	CreatedAt     int64        `json:"created_at"`
}

type exportGoal struct {
	Year         uint16 `json:"year"`
	Books        uint16 `json:"books"`
	Pages        uint32 `json:"pages"`
	AudioMinutes uint32 `json:"audio_minutes"`
}

type exportAuthIdentity struct {
	Provider      string `json:"provider"`
	ProviderEmail string `json:"provider_email"`
	CreatedAt     int64  `json:"created_at"`
	LastLoginAt   int64  `json:"last_login_at"`
}

type exportAccessToken struct {
	ID         uint32   `json:"id"`
	Label      string   `json:"label"`
	Scopes     []string `json:"scopes"`
	CreatedAt  int64    `json:"created_at"`
	LastUsedAt int64    `json:"last_used_at"`
	RevokedAt  int64    `json:"revoked_at"`
}

type exportShareLink struct {
	ID         uint32 `json:"id"`
	Kind       string `json:"kind"`
	Year       uint16 `json:"year,omitempty"`
	Month      uint8  `json:"month,omitempty"`
	Title      string `json:"title,omitempty"`
	ShowHandle bool   `json:"show_handle"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
}

type exportImportJob struct {
	ID                uint32 `json:"id"`
	Source            string `json:"source"`
	Status            string `json:"status"`
	TotalRows         uint32 `json:"total_rows"`
	MatchedRows       uint32 `json:"matched_rows"`
	NeedsReviewRows   uint32 `json:"needs_review_rows"`
	SkippedRows       uint32 `json:"skipped_rows"`
	SkippedLegacyCols uint8  `json:"skipped_legacy_cols,omitempty"`
	CreatedAt         int64  `json:"created_at"`
	CompletedAt       int64  `json:"completed_at"`
}

type exportProgressLog struct {
	ProgressResult
	AnchorUnit *model.ProgressUnit `json:"anchor_unit,omitempty"`
}

func tokenScopeNames(scopes model.TokenScope) []string {
	out := make([]string, 0, 3)
	if scopes&model.ScopeRead != 0 {
		out = append(out, "read")
	}
	if scopes&model.ScopeWrite != 0 {
		out = append(out, "write")
	}
	if scopes&model.ScopeShare != 0 {
		out = append(out, "share")
	}
	return out
}

func importSourceName(src model.ImportSource) string {
	switch src {
	case model.ImportGoodreadsCSV:
		return "goodreads_csv"
	case model.ImportStoryGraphCSV:
		return "storygraph_csv"
	default:
		return "unknown"
	}
}

func importJobStatusName(st model.ImportJobStatus) string {
	switch st {
	case model.ImportPending:
		return "pending"
	case model.ImportRunning:
		return "running"
	case model.ImportNeedsReview:
		return "needs_review"
	case model.ImportCompleted:
		return "completed"
	case model.ImportFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// exportReadEditionAndFormat resolves the edition and effective format for one
// exported ReadThrough consistently across ExportJSON and ExportReadsCSV.
// When r.EditionID == 0 (unresolved historical read), it never substitutes the
// current book's concrete edition for either format or progress calculation,
// while still honoring explicit ReadThrough / UserBook FormatOverrides.
func (s *Service) exportReadEditionAndFormat(userID uint32, b BookSummary, r model.ReadThrough) (model.Edition, model.Format) {
	if r.EditionID == 0 {
		return model.Edition{}, EffectiveReadFormat(b.UserBook, model.FormatUnknown, r, model.FormatUnknown)
	}
	ed, _ := s.effectiveEditionForUser(b.Work.ID, r.EditionID, userID)
	return ed, EffectiveReadFormat(b.UserBook, b.Edition.Format, r, ed.Format)
}

func (s *Service) ExportJSON(userID uint32, w io.Writer) error {
	return s.ExportJSONWithOptions(userID, w, ExportJSONOptions{})
}

func (s *Service) ExportJSONWithOptions(userID uint32, w io.Writer, opts ExportJSONOptions) error {
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	ids, shelves, smartShelves, importJobs, err := s.exportLibraryMeta(userID, opts.IncludeRemoved)
	if err != nil {
		return err
	}
	if smartShelves == nil {
		smartShelves = []model.SmartShelf{}
	}
	now := s.now()
	rawIdentities := s.st.ListAuthIdentities(userID)
	identities := make([]exportAuthIdentity, 0, len(rawIdentities))
	for _, id := range rawIdentities {
		identities = append(identities, exportAuthIdentity{
			Provider:      id.Provider,
			ProviderEmail: id.ProviderEmail,
			CreatedAt:     id.CreatedAt,
			LastLoginAt:   id.LastLoginAt,
		})
	}
	rawTokens := s.st.ListAccessTokens(userID)
	tokens := make([]exportAccessToken, 0, len(rawTokens))
	for _, tok := range rawTokens {
		if tok.IsScrubbed() {
			continue
		}
		tokens = append(tokens, exportAccessToken{
			ID:         tok.ID,
			Label:      tok.Label,
			Scopes:     tokenScopeNames(tok.Scopes),
			CreatedAt:  tok.CreatedAt,
			LastUsedAt: tok.LastUsedAt,
			RevokedAt:  tok.RevokedAt,
		})
	}
	slices.SortFunc(tokens, func(a, b exportAccessToken) int {
		return cmp.Compare(a.ID, b.ID)
	})
	rawLinks := s.st.ListShareLinks(userID, now.Unix())
	shareLinks := make([]exportShareLink, 0, len(rawLinks))
	for _, l := range rawLinks {
		shareLinks = append(shareLinks, exportShareLink{
			ID:         l.ID,
			Kind:       l.Kind.String(),
			Year:       l.Year,
			Month:      l.Month,
			Title:      l.Title,
			ShowHandle: l.ShowHandle,
			CreatedAt:  l.CreatedAt,
			ExpiresAt:  l.ExpiresAt,
		})
	}
	goals := make([]exportGoal, 0, len(u.YearlyGoals))
	for _, g := range u.YearlyGoals {
		goals = append(goals, exportGoal{g.Year, g.Books, g.Pages, g.AudioMinutes})
	}
	enc := json.NewEncoder(w)
	if _, err := io.WriteString(w, `{"exported_at":`); err != nil {
		return err
	}
	if err := enc.Encode(now); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"user":`); err != nil {
		return err
	}
	if err := enc.Encode(exportUser{
		Key:           u.Key,
		Handle:        u.Handle,
		DisplayName:   u.DisplayName,
		Email:         u.Email,
		EmailVerified: u.EmailVerified,
		HasPassword:   len(u.PasswordHash) != 0,
		TOTPEnabled:   len(u.TOTPSecretEnc) != 0,
		YearlyGoals:   goals,
		CreatedAt:     u.CreatedAt,
	}); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"auth_identities":`); err != nil {
		return err
	}
	if err := enc.Encode(identities); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"access_tokens":`); err != nil {
		return err
	}
	if err := enc.Encode(tokens); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"share_links":`); err != nil {
		return err
	}
	if err := enc.Encode(shareLinks); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"import_jobs":`); err != nil {
		return err
	}
	if err := enc.Encode(importJobs); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"shelves":`); err != nil {
		return err
	}
	if err := enc.Encode(shelves); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"smart_shelves":`); err != nil {
		return err
	}
	if err := enc.Encode(smartShelves); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"books":[`); err != nil {
		return err
	}
	index := 0
	for start := 0; start < len(ids); start += 64 {
		if _, err := s.user(userID); err != nil {
			return err
		}
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, true, opts.IncludeRemoved)
		if err != nil {
			return err
		}
		for _, bookEntry := range entries {
			if index != 0 {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			b := s.summary(bookEntry.book)
			meta, _ := s.st.GetWorkMetaForUser(b.Work.ID, userID)
			book := struct {
				Work            model.Work         `json:"work"`
				WorkMeta        model.WorkMeta     `json:"work_meta"`
				Edition         model.Edition      `json:"edition"`
				UserBook        model.UserBook     `json:"user_book"`
				EffectiveFormat model.Format       `json:"effective_format"`
				Text            model.UserBookText `json:"text"`
			}{b.Work, meta, b.Edition, b.UserBook, b.Format, bookEntry.text}
			if err := encodeObjectStart(w, book, `,"read_throughs":[`); err != nil {
				return err
			}
			for j, r := range bookEntry.reads {
				if j != 0 {
					if _, err := io.WriteString(w, ","); err != nil {
						return err
					}
				}
				edition, effReadFormat := s.exportReadEditionAndFormat(userID, b, r.ReadThrough)
				read := struct {
					model.ReadThrough
					Edition         model.Edition `json:"edition"`
					EffectiveFormat model.Format  `json:"effective_format"`
					DNFReason       string        `json:"dnf_reason"`
					Translator      string        `json:"translator,omitempty"`
				}{r.ReadThrough, edition, effReadFormat, r.DNFReason, r.Translator}
				if err := encodeObjectStart(w, read, `,"progress_logs":[`); err != nil {
					return err
				}
				sortLogs(r.ProgressLogs)
				for k, p := range r.ProgressLogs {
					if k != 0 {
						if _, err := io.WriteString(w, ","); err != nil {
							return err
						}
					}
					noteRec := model.ProgressNote{Kind: p.NoteKind, AnchorUnit: p.AnchorUnit, Location: p.Location, Text: p.Note}
					pv := progressView(p.ProgressLog, noteRec, b.Work, edition)
					outLog := exportProgressLog{ProgressResult: pv}
					if p.Unit == model.UnitAnnotation {
						au := pv.AnchorUnit
						outLog.AnchorUnit = &au
					}
					if err := enc.Encode(outLog); err != nil {
						return err
					}
				}
				if _, err := io.WriteString(w, "]}"); err != nil {
					return err
				}
			}
			if _, err := io.WriteString(w, "]}"); err != nil {
				return err
			}
			index++
		}
	}
	_, err = io.WriteString(w, "]}\n")
	return err
}

// Encode a single object while keeping its closing brace available for nested
// arrays. Each subsequent record goes directly to the writer.
func encodeObjectStart(w io.Writer, value any, next string) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := w.Write(data[:len(data)-1]); err != nil {
		return err
	}
	_, err = io.WriteString(w, next)
	return err
}

func (s *Service) ExportCSV(userID uint32, w io.Writer) error {
	if _, err := s.user(userID); err != nil {
		return err
	}
	ids, shelves, _, _, err := s.exportLibraryMeta(userID, false)
	if err != nil {
		return err
	}
	out := csv.NewWriter(w)
	out.UseCRLF = true
	if err := out.Write([]string{
		"title", "authors", "isbn13", "isbn10", "asin", "format", "status", "rating",
		"read_count", "dates_read", "shelves", "review", "private_notes", "content_warning_note",
		"translator", "review_has_spoilers",
		"reading_profile", "tone", "genre_themes",
		"profile_override_mask", "profile_override", "tone_overridden", "tone_override",
		"owned_formats", "dnf_reason", "started_date",
	}); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 64 {
		if _, err := s.user(userID); err != nil {
			return err
		}
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, false, false)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			b := s.summary(entry.book)
			var dates, startedDates, dnfReasons, names []string
			readCount := 0
			for _, r := range entry.reads {
				if r.StartedDate != 0 {
					startedDates = append(startedDates, r.StartedDate.String())
				}
				if r.Outcome == model.OutcomeFinished {
					readCount++
					if r.EndedDate != 0 {
						dates = append(dates, r.EndedDate.String())
					}
				}
				if r.Outcome == model.OutcomeDNF && r.DNFReason != "" {
					dnfReasons = append(dnfReasons, r.DNFReason)
				}
			}
			for _, shelf := range bookShelves(shelves, b.UserBook.Shelves) {
				names = append(names, shelf.Name)
			}
			rating := ""
			if b.UserBook.Rating != 0 {
				rating = b.UserBook.Rating.String()
			}
			record := []string{
				b.Work.Title, strings.Join(b.Work.Authors, ", "), b.Edition.ISBN13, b.Edition.ISBN10, b.Edition.ASIN,
				[...]string{"unknown", "print", "ebook", "audiobook", "hardcover", "paperback"}[b.Format],
				[...]string{"tbr", "reading", "finished", "dnf", "paused"}[b.UserBook.Status],
				rating, strconv.Itoa(readCount), strings.Join(dates, "; "), strings.Join(names, "; "),
				entry.text.ReviewText, entry.text.PrivateNotes, entry.text.ContentWarningNote,
				entry.text.Translator,
				strconv.FormatBool(b.UserBook.ReviewHasSpoilers),
				formatReadingProfile(b.EffectiveProfile),
				strings.Join(b.EffectiveTone.Names(), "; "),
				strings.Join(b.Work.GenreThemes.Names(), "; "),
				formatProfileOverrideMask(b.UserBook.ProfileOverrideMask),
				formatReadingProfile(b.UserBook.ProfileOverride),
				strconv.FormatBool(b.UserBook.ToneOverridden),
				strings.Join(b.UserBook.ToneOverride.Names(), "; "),
				strings.Join(ownedFormatNames(b.UserBook.OwnedFormats), "; "),
				strings.Join(dnfReasons, "; "),
				strings.Join(startedDates, "; "),
			}
			for i := range record {
				record[i] = safeCSVCell(record[i])
			}
			if err := out.Write(record); err != nil {
				return err
			}
		}
	}
	out.Flush()
	return out.Error()
}

func ownedFormatNames(owned model.OwnedFormats) []string {
	var names []string
	if owned&model.OwnPrint != 0 {
		names = append(names, "print")
	}
	if owned&model.OwnHardcover != 0 {
		names = append(names, "hardcover")
	}
	if owned&model.OwnPaperback != 0 {
		names = append(names, "paperback")
	}
	if owned&model.OwnEbook != 0 {
		names = append(names, "ebook")
	}
	if owned&model.OwnAudiobook != 0 {
		names = append(names, "audiobook")
	}
	return names
}

func formatReadingProfile(p model.ReadingProfile) string {
	var parts []string
	for a := range model.ProfileAxis(4) {
		if v := p.Axis(a); v != model.AxisUnknown {
			parts = append(parts, a.String()+"="+model.FormatAxisValue(a, v))
		}
	}
	return strings.Join(parts, "; ")
}

func formatProfileOverrideMask(mask uint8) string {
	var parts []string
	for a := range model.ProfileAxis(4) {
		if mask&(1<<uint(a)) != 0 {
			parts = append(parts, a.String())
		}
	}
	return strings.Join(parts, "; ")
}

func safeCSVCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return "'" + s
	}
	trimmed := strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\ufeff'
	})
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@':
			return "'" + s
		}
	}
	return s
}

// ExportReadsCSV writes one normalized CSV row per ReadThrough belonging to
// live (non-removed) books in userID's library. Every cell is sanitized via safeCSVCell.
func (s *Service) ExportReadsCSV(userID uint32, w io.Writer) error {
	if _, err := s.user(userID); err != nil {
		return err
	}
	ids, _, _, _, err := s.exportLibraryMeta(userID, false)
	if err != nil {
		return err
	}
	out := csv.NewWriter(w)
	out.UseCRLF = true
	if err := out.Write([]string{
		"work_id", "title", "authors", "edition_id", "isbn13", "format", "abridged",
		"read_through_id", "outcome", "dnf_kind", "dnf_percent", "dnf_pages",
		"dnf_reason", "translator", "started_date", "ended_date", "rating", "reflection",
	}); err != nil {
		return err
	}
	formatNames := [...]string{"unknown", "print", "ebook", "audiobook", "hardcover", "paperback"}
	outcomeNames := [...]string{"in_progress", "finished", "dnf"}
	for start := 0; start < len(ids); start += 64 {
		if _, err := s.user(userID); err != nil {
			return err
		}
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, false, false)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			b := s.summary(entry.book)
			authors := strings.Join(b.Work.Authors, ", ")
			for _, r := range entry.reads {
				ed, readFormat := s.exportReadEditionAndFormat(userID, b, r.ReadThrough)
				edIDStr := ""
				if r.EditionID != 0 {
					edIDStr = strconv.FormatUint(uint64(r.EditionID), 10)
				}
				dnfKind := ""
				dnfPercent := ""
				dnfPages := ""
				if r.Outcome == model.OutcomeDNF {
					if r.DNFKind != model.DNFUnspecified {
						dnfKind = r.DNFKind.String()
					}
					if r.DNFPercent != 0 {
						dnfPercent = strconv.Itoa(int(r.DNFPercent))
					}
					if r.DNFPages != 0 {
						dnfPages = strconv.FormatUint(uint64(r.DNFPages), 10)
					}
				}
				rating := ""
				if r.Rating != 0 {
					rating = r.Rating.String()
				}
				record := []string{
					strconv.FormatUint(uint64(b.Work.ID), 10),
					b.Work.Title,
					authors,
					edIDStr,
					ed.ISBN13,
					formatNames[readFormat],
					ed.Abridged.String(),
					strconv.FormatUint(uint64(r.ID), 10),
					outcomeNames[r.Outcome],
					dnfKind,
					dnfPercent,
					dnfPages,
					r.DNFReason,
					r.Translator,
					r.StartedDate.String(),
					r.EndedDate.String(),
					rating,
					r.Reflection,
				}
				for i := range record {
					record[i] = safeCSVCell(record[i])
				}
				if err := out.Write(record); err != nil {
					return err
				}
			}
		}
	}
	out.Flush()
	return out.Error()
}

// ExportNotesCSV writes one normalized CSV row per ProgressNote belonging to
// live (non-removed) books in userID's library. Every cell is sanitized via safeCSVCell.
func (s *Service) ExportNotesCSV(userID uint32, w io.Writer) error {
	if _, err := s.user(userID); err != nil {
		return err
	}
	ids, _, _, _, err := s.exportLibraryMeta(userID, false)
	if err != nil {
		return err
	}
	out := csv.NewWriter(w)
	out.UseCRLF = true
	if err := out.Write([]string{
		"work_id", "title", "authors", "read_through_id", "log_id",
		"logged_at", "anchor_unit", "anchor_value", "kind", "location", "text",
	}); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 64 {
		if _, err := s.user(userID); err != nil {
			return err
		}
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, true, false)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			b := s.summary(entry.book)
			authors := strings.Join(b.Work.Authors, ", ")
			for _, r := range entry.reads {
				sortLogs(r.ProgressLogs)
				for _, p := range r.ProgressLogs {
					if p.Note == "" && p.Location == "" && p.NoteKind == model.NoteThought && p.AnchorUnit == model.UnitPages {
						continue
					}
					anchorUnit := p.Unit
					if p.Unit == model.UnitAnnotation {
						anchorUnit = p.AnchorUnit
					}
					anchorUnitStr := ""
					if p.Unit != model.UnitAnnotation || p.Value != 0 || p.AnchorUnit != model.UnitPages {
						anchorUnitStr = anchorUnit.String()
					}
					anchor := ""
					if p.Value != 0 {
						anchor = strconv.FormatUint(uint64(p.Value), 10)
					}
					record := []string{
						strconv.FormatUint(uint64(b.Work.ID), 10),
						b.Work.Title,
						authors,
						strconv.FormatUint(uint64(r.ID), 10),
						strconv.FormatUint(uint64(p.ID), 10),
						time.Unix(p.LoggedAt, 0).UTC().Format(time.RFC3339),
						anchorUnitStr,
						anchor,
						p.NoteKind.String(),
						p.Location,
						p.Note,
					}
					for i := range record {
						record[i] = safeCSVCell(record[i])
					}
					if err := out.Write(record); err != nil {
						return err
					}
				}
			}
		}
	}
	out.Flush()
	return out.Error()
}

func (s *Service) exportLibraryMeta(userID uint32, includeRemoved bool) ([]uint32, []model.UserShelf, []model.SmartShelf, []exportImportJob, error) {
	var ids []uint32
	var shelves []model.UserShelf
	var smartShelves []model.SmartShelf
	jobs := []exportImportJob{}
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		shelves = v.Shelves()
		smartShelves = v.SmartShelves()
		v.Books(func(b model.UserBook) bool {
			if !includeRemoved && !isLiveBook(b) {
				return true
			}
			ids = append(ids, b.ID)
			return true
		})
		v.ImportJobs(func(j model.ImportJob) bool {
			jobs = append(jobs, exportImportJob{
				ID:                j.ID,
				Source:            importSourceName(j.Source),
				Status:            importJobStatusName(j.Status),
				TotalRows:         j.TotalRows,
				MatchedRows:       j.MatchedRows,
				NeedsReviewRows:   j.NeedsReviewRows,
				SkippedRows:       j.SkippedRows,
				SkippedLegacyCols: j.SkippedLegacyCols,
				CreatedAt:         j.CreatedAt,
				CompletedAt:       j.CompletedAt,
			})
			return true
		})
		return nil
	})
	slices.SortFunc(jobs, func(a, b exportImportJob) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return ids, shelves, smartShelves, jobs, err
}

func (s *Service) exportBookChunk(userID uint32, ids []uint32, reads, logs, includeRemoved bool) ([]libraryBook, error) {
	books := make([]libraryBook, 0, len(ids))
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		for _, id := range ids {
			b, ok := v.GetBookByID(id)
			if !ok || (!includeRemoved && !isLiveBook(b)) {
				continue
			}
			books = append(books, copyBook(v, b, logs, true))
		}
		return nil
	})
	return books, err
}
