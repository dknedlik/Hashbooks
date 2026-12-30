package web

import (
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

func seedBench500(b *testing.B) (*Server, *http.Cookie, uint32) {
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
		Handle:      "benchreader",
		DisplayName: "Bench Reader",
		Email:       "bench@example.com",
		Password:    "benchpassword123",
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
	for i := range 500 {
		pages := uint32(180 + (i*37)%480)
		audio := uint32(0)
		f := formats[i%len(formats)]
		if f == model.FormatAudiobook {
			audio = uint32(18000 + (i*913)%36000)
		}
		tones := model.ToneMask(1<<uint(i%5)) | model.ToneMask(1<<uint((i+2)%5))
		genres := model.GenreThemeMask(1<<uint(i%27)) | model.GenreThemeMask(1<<uint((i+7)%27))
		work, err := st.PutWork(model.Work{
			Key:            fmt.Sprintf("bench:work:%d", i+1),
			Title:          fmt.Sprintf("Chronicles of Volume %d", i+1),
			Authors:        []string{fmt.Sprintf("Author %d", (i%40)+1)},
			Year:           int16(1950 + (i % 76)),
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
		ub, err := st.PutUserBook(user.ID, model.UserBook{
			UserID:       user.ID,
			WorkID:       work.ID,
			EditionID:    ed.ID,
			Status:       stVal,
			Rating:       model.Rating((i % 20) + 1),
			Shelves:      uint64(1) << uint(i%len(shelfNames)),
			OwnedFormats: model.OwnPaperback,
			AddedAt:      now.AddDate(0, 0, -(i % 365)).Unix(),
			UpdatedAt:    now.AddDate(0, 0, -(i % 30)).Unix(),
		})
		if err != nil {
			b.Fatalf("put user book: %v", err)
		}

		// Populate 365 days of read-throughs and progress logs for realistic stats/heatmap load.
		if stVal == model.StatusFinished || stVal == model.StatusReading || stVal == model.StatusDNF {
			dayIdx := i % 365
			endTime := now.AddDate(0, 0, -dayIdx)
			startTime := endTime.AddDate(0, 0, -((i % 10) + 2))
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
			// Two progress checkpoints per active/finished read.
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

func BenchmarkSSRShelf(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf?show=all", nil)
		req.Host = "hashbooks.test"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkSSRShelfPage(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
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

func BenchmarkSSRShelfGzip(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var gzBytes int
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf?show=all", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("Accept-Encoding", "gzip")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			b.Fatalf("expected gzip Content-Encoding, got %q", rec.Header().Get("Content-Encoding"))
		}
		gzBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(gzBytes), "gz_B/op")
}

func BenchmarkSSRBook(b *testing.B) {
	srv, cookie, workID := seedBench500(b)
	target := fmt.Sprintf("/book/%d", workID)
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = "hashbooks.test"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkSSRStatsSVG(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/stats?year=2026", nil)
		req.Host = "hashbooks.test"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkLiveSearchShelf(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var outBytes int
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf?q=Volume+1", nil)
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

func BenchmarkLiveSearchAdd(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var outBytes int
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/add?q=Volume+1&remote=1", nil)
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
