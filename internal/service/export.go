package service

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

type exportUser struct {
	Key         string       `json:"key"`
	Handle      string       `json:"handle"`
	DisplayName string       `json:"display_name"`
	Email       string       `json:"email"`
	YearlyGoals []exportGoal `json:"yearly_goals"`
	CreatedAt   int64        `json:"created_at"`
}

type exportGoal struct {
	Year         uint16 `json:"year"`
	Books        uint16 `json:"books"`
	Pages        uint32 `json:"pages"`
	AudioMinutes uint32 `json:"audio_minutes"`
}

func (s *Service) ExportJSON(userID uint32, w io.Writer) error {
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	ids, shelves, smartShelves, err := s.exportBookIDs(userID)
	if err != nil {
		return err
	}
	if smartShelves == nil {
		smartShelves = []model.SmartShelf{}
	}
	goals := make([]exportGoal, 0, len(u.YearlyGoals))
	for _, g := range u.YearlyGoals {
		goals = append(goals, exportGoal{g.Year, g.Books, g.Pages, g.AudioMinutes})
	}
	enc := json.NewEncoder(w)
	if _, err := io.WriteString(w, `{"exported_at":`); err != nil {
		return err
	}
	if err := enc.Encode(s.now()); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"user":`); err != nil {
		return err
	}
	if err := enc.Encode(exportUser{u.Key, u.Handle, u.DisplayName, u.Email, goals, u.CreatedAt}); err != nil {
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
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, true)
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
			meta, _ := s.st.GetWorkMeta(b.Work.ID)
			book := struct {
				Work     model.Work         `json:"work"`
				WorkMeta model.WorkMeta     `json:"work_meta"`
				Edition  model.Edition      `json:"edition"`
				UserBook model.UserBook     `json:"user_book"`
				Text     model.UserBookText `json:"text"`
			}{b.Work, meta, b.Edition, b.UserBook, bookEntry.text}
			if err := encodeObjectStart(w, book, `,"read_throughs":[`); err != nil {
				return err
			}
			for j, r := range bookEntry.reads {
				if j != 0 {
					if _, err := io.WriteString(w, ","); err != nil {
						return err
					}
				}
				edition, _ := s.st.GetEdition(r.EditionID)
				read := struct {
					model.ReadThrough
					Edition   model.Edition `json:"edition"`
					DNFReason string        `json:"dnf_reason"`
				}{r.ReadThrough, edition, r.DNFReason}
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
					if err := enc.Encode(progressView(p.ProgressLog, p.Note, b.Work, edition)); err != nil {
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
	ids, shelves, _, err := s.exportBookIDs(userID)
	if err != nil {
		return err
	}
	out := csv.NewWriter(w)
	out.UseCRLF = true
	if err := out.Write([]string{
		"title", "authors", "isbn13", "isbn10", "asin", "format", "status", "rating",
		"read_count", "dates_read", "shelves", "review", "private_notes", "content_warning_note",
		"review_has_spoilers", "moods_overridden", "mood_overrides", "pace_overridden",
		"pace_override", "focus_overridden", "focus_override",
		"owned_formats", "dnf_reason", "char_traits", "started_date",
	}); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 64 {
		entries, err := s.exportBookChunk(userID, ids[start:min(start+64, len(ids))], true, false)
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
				[...]string{"unknown", "print", "ebook", "audiobook", "hardcover", "paperback"}[b.Edition.Format],
				[...]string{"tbr", "reading", "finished", "dnf", "paused"}[b.UserBook.Status],
				rating, strconv.Itoa(readCount), strings.Join(dates, "; "), strings.Join(names, "; "),
				entry.text.ReviewText, entry.text.PrivateNotes, entry.text.ContentWarningNote,
				strconv.FormatBool(b.UserBook.ReviewHasSpoilers),
				strconv.FormatBool(b.UserBook.MoodsOverridden), strings.Join(b.UserBook.MoodOverrides.Strings(), "; "),
				strconv.FormatBool(b.UserBook.PaceOverridden),
				[...]string{"", "slow", "medium", "fast"}[b.UserBook.PaceOverride],
				strconv.FormatBool(b.UserBook.FocusOverridden),
				[...]string{"", "character", "plot", "balanced"}[b.UserBook.FocusOverride],
				strings.Join(ownedFormatNames(b.UserBook.OwnedFormats), "; "),
				strings.Join(dnfReasons, "; "),
				formatCharTraits(b.UserBook.CharTraits),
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

func formatCharTraits(traits model.CharTraits) string {
	defs := [...]struct {
		shift uint8
		name  string
	}{
		{model.TraitStrongDev, "strong_dev"},
		{model.TraitLoveable, "loveable"},
		{model.TraitDiverse, "diverse"},
		{model.TraitFlawed, "flawed"},
	}
	stateNames := [...]string{"", "yes", "no", "complicated"}
	var parts []string
	for _, d := range defs {
		if st := traits.Get(d.shift); st != model.TriUnset && int(st) < len(stateNames) {
			parts = append(parts, d.name+"="+stateNames[st])
		}
	}
	return strings.Join(parts, "; ")
}

func safeCSVCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (s *Service) exportBookIDs(userID uint32) ([]uint32, []model.UserShelf, []model.SmartShelf, error) {
	var ids []uint32
	var shelves []model.UserShelf
	var smartShelves []model.SmartShelf
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		shelves = v.Shelves()
		smartShelves = v.SmartShelves()
		v.Books(func(b model.UserBook) bool { ids = append(ids, b.ID); return true })
		return nil
	})
	return ids, shelves, smartShelves, err
}

func (s *Service) exportBookChunk(userID uint32, ids []uint32, reads, logs bool) ([]libraryBook, error) {
	books := make([]libraryBook, 0, len(ids))
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		for _, id := range ids {
			b, ok := v.GetBookByID(id)
			if !ok {
				continue
			}
			books = append(books, copyBook(v, b, logs, true))
		}
		return nil
	})
	return books, err
}
