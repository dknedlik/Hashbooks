package web

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func seedBench5k(b *testing.B) (*Server, *http.Cookie, uint32) {
	b.Helper()
	dir := b.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), store.Options{DisableSync: true})
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc := service.New(st, service.Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, nil, Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	})
	if err != nil {
		b.Fatalf("new server: %v", err)
	}
	b.Cleanup(srv.Close)

	user, err := svc.RegisterLocal(service.RegisterInput{
		Handle:      "bench5kreader",
		DisplayName: "Bench 5k Reader",
		Email:       "bench5k@example.com",
		Password:    "bench5kpassword123",
	})
	if err != nil {
		b.Fatalf("register: %v", err)
	}
	_, err = svc.UpdateProfile(user.ID, service.UpdateProfileInput{
		Handle:      user.Handle,
		DisplayName: user.DisplayName,
		Email:       user.Email,
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 120, Pages: 45000, AudioMinutes: 6000}},
	})
	if err != nil {
		b.Fatalf("update goal: %v", err)
	}
	shelfNames := []string{"Favorites", "Book Club", "Award Winners", "Re-reads", "Comfort"}
	for _, sn := range shelfNames {
		if _, err := svc.CreateShelf(user.ID, sn); err != nil {
			b.Fatalf("create shelf %s: %v", sn, err)
		}
	}

	titlePrefixes := [...]string{
		"Atlas of Work",
		"Chronicles of Work",
		"Echoes of Work",
		"Études on Work",
		"Field Guide to Work",
		"Fragments of Work",
		"History of Work",
		"Letters on Work",
		"Memoirs of Work",
		"Notes on Work",
		"Origins of Work",
		"Reflections on Work",
		"Shadows of Work",
		"Studies in Work",
		"Tales of Work",
		"Visions of Work",
	}
	formats := [...]model.Format{
		model.FormatHardcover,
		model.FormatPaperback,
		model.FormatEbook,
		model.FormatAudiobook,
		model.FormatPrint,
	}
	profiles := [...]model.ReadingProfile{
		model.DemandAccessible | model.PaceUnhurried | model.ContinuityDipIn | model.EmotionalWeightGentle,
		model.DemandDemanding | model.PacePropulsive | model.ContinuityCumulative | model.EmotionalWeightHeavy,
		model.DemandNeither | model.PaceNeither | model.ContinuityNeither | model.EmotionalWeightNeither,
	}
	statuses := [...]model.Status{
		model.StatusFinished,
		model.StatusFinished,
		model.StatusFinished,
		model.StatusReading,
		model.StatusTBR,
		model.StatusPaused,
		model.StatusDNF,
	}

	var sampleWorkID uint32
	for i := range 5000 {
		pages := uint32(140 + (i*43)%580)
		audio := uint32(0)
		f := formats[(i*3)%len(formats)]
		if f == model.FormatAudiobook {
			audio = uint32(18000 + (i*913)%36000)
		}
		tones := model.ToneMask(1<<uint((i*11)%5)) | model.ToneMask(1<<uint((i*13+2)%5))
		genres := model.GenreThemeMask(1<<uint((i*17)%27)) | model.GenreThemeMask(1<<uint((i*19+7)%27))

		authors := []string{fmt.Sprintf("Author %d", (i*37)%200+1)}
		if i%5 == 0 {
			authors = append(authors, fmt.Sprintf("Author %d", (i*53+11)%200+1))
		}
		title := fmt.Sprintf("%s %d", titlePrefixes[(i*7)%len(titlePrefixes)], i+1)

		work, err := st.PutWork(model.Work{
			Key:            fmt.Sprintf("bench5k:work:%d", i+1),
			Title:          title,
			Authors:        authors,
			Year:           int16(1920 + (i*19)%107),
			ReadingProfile: profiles[i%len(profiles)],
			ToneMask:       tones,
			GenreThemes:    genres,
			MedianPages:    pages,
		})
		if err != nil {
			b.Fatalf("put work: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:       work.ID,
			Title:        work.Title,
			Format:       f,
			PageCount:    pages,
			AudioSeconds: audio,
			PublishYear:  work.Year,
		})
		if err != nil {
			b.Fatalf("put edition: %v", err)
		}
		if i == 0 {
			sampleWorkID = work.ID
		}
		stVal := statuses[i%len(statuses)]
		var rating model.Rating
		if stVal != model.StatusTBR || i%3 == 0 {
			rating = model.Rating((i*7)%20 + 1)
		}
		ub, err := st.PutUserBook(user.ID, model.UserBook{
			UserID:       user.ID,
			WorkID:       work.ID,
			EditionID:    ed.ID,
			Status:       stVal,
			Rating:       rating,
			Shelves:      uint64(1) << uint(i%len(shelfNames)),
			OwnedFormats: model.OwnPaperback,
			AddedAt:      now.AddDate(0, 0, -((i * 17) % 1095)).Unix(),
			UpdatedAt:    now.AddDate(0, 0, -((i * 13) % 180)).Unix(),
		})
		if err != nil {
			b.Fatalf("put user book: %v", err)
		}

		// Populate two years of read-throughs and progress logs across active/finished/DNF books.
		if stVal == model.StatusFinished || stVal == model.StatusReading || stVal == model.StatusDNF {
			dayIdx := (i * 29) % 730
			endTime := now.AddDate(0, 0, -dayIdx)
			startTime := endTime.AddDate(0, 0, -((i % 14) + 2))
			startDate := model.Date(startTime.Year()*10000 + int(startTime.Month())*100 + startTime.Day())
			endDate := model.Date(endTime.Year()*10000 + int(endTime.Month())*100 + endTime.Day())
			outcome := model.OutcomeFinished
			var dnfPct uint8
			switch stVal {
			case model.StatusReading:
				outcome = model.OutcomeInProgress
				endDate = 0
			case model.StatusDNF:
				outcome = model.OutcomeDNF
				dnfPct = 35
			}
			rt, err := st.PutReadThrough(user.ID, model.ReadThrough{
				UserBookID:  ub.ID,
				UserID:      user.ID,
				WorkID:      work.ID,
				EditionID:   ed.ID,
				Outcome:     outcome,
				StartedDate: startDate,
				EndedDate:   endDate,
				DNFPercent:  dnfPct,
			})
			if err != nil {
				b.Fatalf("put read-through: %v", err)
			}
			if _, err := st.AppendProgress(user.ID, model.ProgressLog{
				ReadThroughID: rt.ID,
				LoggedAt:      startTime.Add(24 * time.Hour).Unix(),
				Unit:          model.UnitPages,
				Value:         pages / 3,
			}); err != nil {
				b.Fatalf("append progress 1: %v", err)
			}
			if _, err := st.AppendProgress(user.ID, model.ProgressLog{
				ReadThroughID: rt.ID,
				LoggedAt:      endTime.Unix(),
				Unit:          model.UnitPages,
				Value:         pages,
			}); err != nil {
				b.Fatalf("append progress 2: %v", err)
			}
		}
	}

	rawTok, _, err := svc.CreateSession(user.ID)
	if err != nil {
		b.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: "sid", Value: rawTok, Path: "/"}
	return srv, cookie, sampleWorkID
}

func BenchmarkSSRShelf5kPage(b *testing.B) {
	srv, cookie, _ := seedBench5k(b)
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Host = "hashbooks.test"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkSSRShelf5kTitleSort(b *testing.B) {
	srv, cookie, _ := seedBench5k(b)
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf?sort=title_asc", nil)
		req.Host = "hashbooks.test"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkLiveSearchShelf5k(b *testing.B) {
	srv, cookie, _ := seedBench5k(b)
	// Sanity-check that the query matches real books before timing.
	checkReq := httptest.NewRequest(http.MethodGet, "/shelf?q=work+12&live=1", nil)
	checkReq.Host = "hashbooks.test"
	checkReq.Header.Set("X-HB-Live", "1")
	checkReq.AddCookie(cookie)
	checkRec := httptest.NewRecorder()
	srv.ServeHTTP(checkRec, checkReq)
	if checkRec.Code != http.StatusOK {
		b.Fatalf("sanity check expected 200, got %d", checkRec.Code)
	}
	if !bytes.Contains(checkRec.Body.Bytes(), []byte("Work 12")) {
		b.Fatalf("sanity check expected live search results containing %q", "Work 12")
	}

	var outBytes int
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf?q=work+12&live=1", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("X-HB-Live", "1")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
		outBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(outBytes), "frag_B/op")
}
