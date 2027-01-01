package web

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

// Selectable bookplate themes are reserved for the UI redesign.

func journalHref(year, month int) string {
	switch {
	case year == 0:
		return "/journal"
	case month == 0:
		return fmt.Sprintf("/journal/%d", year)
	default:
		return fmt.Sprintf("/journal/%d/%d", year, month)
	}
}

type journalNavLink struct {
	Label  string
	Href   string
	Active bool
}

type journalYearCard struct {
	service.JournalYearSummary
	Href string
}

type journalBookCard struct {
	service.JournalBook
	AuthorsText string
	CoverURL    string
}

func (s *Server) handleJournalIndex(w http.ResponseWriter, r *http.Request) {
	s.renderJournal(w, r, 0, 0)
}

func (s *Server) handleJournalYear(w http.ResponseWriter, r *http.Request) {
	year, err := strconv.Atoi(r.PathValue("year"))
	if err != nil || year < 1 || year > 9999 {
		s.renderError(w, r, http.StatusBadRequest, "Invalid journal year.")
		return
	}
	s.renderJournal(w, r, year, 0)
}

func (s *Server) handleJournalMonth(w http.ResponseWriter, r *http.Request) {
	year, err := strconv.Atoi(r.PathValue("year"))
	if err != nil || year < 1 || year > 9999 {
		s.renderError(w, r, http.StatusBadRequest, "Invalid journal year.")
		return
	}
	month, err := strconv.Atoi(r.PathValue("month"))
	if err != nil || month < 1 || month > 12 {
		s.renderError(w, r, http.StatusBadRequest, "Invalid journal month.")
		return
	}
	s.renderJournal(w, r, year, month)
}

func (s *Server) renderJournal(w http.ResponseWriter, r *http.Request, year, month int) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	j, err := s.svc.GetJournal(user.ID, year, month)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalid), errors.Is(err, store.ErrInvalid):
			s.renderError(w, r, http.StatusBadRequest, "Invalid journal period.")
		case errors.Is(err, service.ErrNotFound), errors.Is(err, store.ErrNotFound):
			s.renderError(w, r, http.StatusNotFound, "Journal not found.")
		default:
			s.renderError(w, r, http.StatusInternalServerError, "Unable to load reading journal.")
		}
		return
	}

	var heading, title, periodLabel string
	switch {
	case year == 0:
		heading = "Reading Journal"
		title = "Reading Journal — HashBooks"
	case month == 0:
		heading = fmt.Sprintf("%d Reading Journal", year)
		title = heading + " — HashBooks"
		periodLabel = fmt.Sprintf("Jan 1–Dec 31, %d", year)
	default:
		m := time.Month(month)
		lastDay := time.Date(year, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
		heading = fmt.Sprintf("%s %d Reading Journal", m.String(), year)
		title = heading + " — HashBooks"
		short := m.String()[:3]
		periodLabel = fmt.Sprintf("%s 1–%s %d, %d", short, short, lastDay, year)
	}

	var navLinks []journalNavLink
	if year > 0 || len(j.AvailableYears) > 0 {
		navLinks = append(navLinks, journalNavLink{
			Label:  "All Years",
			Href:   journalHref(0, 0),
			Active: year == 0,
		})
		for _, y := range j.AvailableYears {
			navLinks = append(navLinks, journalNavLink{
				Label:  strconv.Itoa(y),
				Href:   journalHref(y, 0),
				Active: y == year && month == 0,
			})
		}
	}

	var monthLinks []journalNavLink
	if year > 0 {
		monthLinks = make([]journalNavLink, 0, 12)
		for m := 1; m <= 12; m++ {
			monthLinks = append(monthLinks, journalNavLink{
				Label:  time.Month(m).String()[:3],
				Href:   journalHref(year, m),
				Active: m == month,
			})
		}
	}

	yearSummaries := make([]journalYearCard, 0, len(j.Years))
	for _, ys := range j.Years {
		yearSummaries = append(yearSummaries, journalYearCard{
			JournalYearSummary: ys,
			Href:               journalHref(ys.Year, 0),
		})
	}

	pendingCovers := s.svc.UserPendingCoverMap(user.ID)
	books := make([]journalBookCard, 0, len(j.FinishedBooks))
	for _, b := range j.FinishedBooks {
		var cover string
		if sha, ok := pendingCovers[b.WorkID]; ok {
			cover = "/covers/pending/" + sha
		} else {
			cover = s.coverURLForWorkOrEditionForUser(b.WorkID, b.EditionID, b.CoverSHA256, user.ID)
		}
		books = append(books, journalBookCard{
			JournalBook: b,
			AuthorsText: strings.Join(b.Authors, ", "),
			CoverURL:    cover,
		})
	}

	var heatmapSVG, goalSVG template.HTML
	if year > 0 {
		heatmapSVG = RenderHeatmapSVG(j.Days)
		if j.GoalProgress != nil {
			goalSVG = RenderGoalSVG(j.GoalProgress)
		}
	}

	data := struct {
		pageBase
		Heading       string
		PeriodLabel   string
		NavLinks      []journalNavLink
		MonthLinks    []journalNavLink
		Journal       service.JournalView
		YearSummaries []journalYearCard
		Books         []journalBookCard
		HeatmapSVG    template.HTML
		GoalSVG       template.HTML
	}{
		pageBase:      s.baseData(w, r, title, "journal", &user, &sess, "logout"),
		Heading:       heading,
		PeriodLabel:   periodLabel,
		NavLinks:      navLinks,
		MonthLinks:    monthLinks,
		Journal:       j,
		YearSummaries: yearSummaries,
		Books:         books,
		HeatmapSVG:    heatmapSVG,
		GoalSVG:       goalSVG,
	}
	s.render(w, "journal.html", http.StatusOK, data)
}
