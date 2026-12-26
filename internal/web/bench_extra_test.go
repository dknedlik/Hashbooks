package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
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

func seedBenchHostile500(b *testing.B) (*Server, *http.Cookie) {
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
		Handle:      "hostilereader",
		DisplayName: "Hostile & O'Brien Reader",
		Email:       "hostile@example.com",
		Password:    "benchpassword123",
	})
	if err != nil {
		b.Fatalf("register: %v", err)
	}
	shelfNames := []string{"Favorites", "O'Brien's Picks", "Sci-Fi & Fantasy", "Award Winners", "Re-reads"}
	for _, sn := range shelfNames {
		if _, err := svc.CreateShelf(user.ID, sn); err != nil {
			b.Fatalf("create shelf %s: %v", sn, err)
		}
	}

	titles := [...]string{
		"Ender's Game",
		"Harry Potter & the Philosopher's Stone",
		`C++ <Primer> & "Patterns"`,
		"L'Étranger",
		`O'Neill's Guide to "Zero-JS" & <HTML>`,
		"Slaughterhouse-Five, or The Children's Crusade",
		"Gravity's Rainbow & Friends",
		"The Handmaid's Tale",
	}
	authors := [...]string{
		"Tim O'Brien",
		"Orson Scott Card",
		"J.K. Rowling & Co.",
		"Albert Camus",
		`A. <Smith> "Jr."`,
		"Kurt Vonnegut",
		"Thomas Pynchon",
		"Margaret Atwood",
	}
	formats := [...]model.Format{
		model.FormatHardcover,
		model.FormatPaperback,
		model.FormatEbook,
		model.FormatAudiobook,
		model.FormatPrint,
	}
	statuses := [...]model.Status{
		model.StatusFinished,
		model.StatusFinished,
		model.StatusReading,
		model.StatusTBR,
		model.StatusPaused,
		model.StatusDNF,
	}

	for i := range 500 {
		pages := uint32(180 + (i*37)%480)
		audio := uint32(0)
		f := formats[i%len(formats)]
		if f == model.FormatAudiobook {
			audio = uint32(18000 + (i*913)%36000)
		}
		title := fmt.Sprintf("%s (Vol. %d)", titles[i%len(titles)], i+1)
		author := authors[i%len(authors)]
		work, err := st.PutWork(model.Work{
			Key:         fmt.Sprintf("bench:hostile:%d", i+1),
			Title:       title,
			Authors:     []string{author},
			Year:        int16(1950 + (i % 76)),
			MedianPages: pages,
		})
		if err != nil {
			b.Fatalf("put work: %v", err)
		}
		ed, err := st.PutEdition(model.Edition{
			WorkID:       work.ID,
			Title:        title,
			Format:       f,
			PageCount:    pages,
			AudioSeconds: audio,
			PublishYear:  work.Year,
		})
		if err != nil {
			b.Fatalf("put edition: %v", err)
		}
		if _, err := st.PutUserBook(user.ID, model.UserBook{
			UserID:       user.ID,
			WorkID:       work.ID,
			EditionID:    ed.ID,
			Status:       statuses[i%len(statuses)],
			Rating:       model.Rating((i % 20) + 1),
			Shelves:      uint64(1) << uint(i%len(shelfNames)),
			OwnedFormats: model.OwnPaperback,
			AddedAt:      now.AddDate(0, 0, -(i % 365)).Unix(),
			UpdatedAt:    now.AddDate(0, 0, -(i % 30)).Unix(),
		}); err != nil {
			b.Fatalf("put user book: %v", err)
		}
	}

	rawTok, _, err := svc.CreateSession(user.ID)
	if err != nil {
		b.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: "sid", Value: rawTok, Path: "/"}
	return srv, cookie
}

func seedBenchPublicServer(b *testing.B, withProviders, enableRateLimit bool) *Server {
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
	opts := Options{
		InsecureHTTP:     true,
		DisableRateLimit: !enableRateLimit,
		Now:              func() time.Time { return now },
		ImportDir:        filepath.Join(dir, "imports"),
	}
	if withProviders {
		ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			b.Fatalf("generate apple ec key: %v", err)
		}
		ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
		if err != nil {
			b.Fatalf("marshal apple ec key: %v", err)
		}
		ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))
		opts.Google = OAuthConfig{
			ClientID:     "bench-google-id",
			ClientSecret: "bench-google-secret",
		}
		opts.GitHub = OAuthConfig{
			ClientID:     "bench-github-id",
			ClientSecret: "bench-github-secret",
		}
		opts.Apple = AppleOAuthConfig{
			ClientID:      "org.hashbooks.bench",
			TeamID:        "BENCHTEAM1",
			KeyID:         "BENCHKEY01",
			PrivateKeyPEM: ecPEM,
		}
	}
	srv, err := New(st, svc, cat, nil, opts)
	if err != nil {
		b.Fatalf("new server: %v", err)
	}
	b.Cleanup(srv.Close)
	return srv
}

func BenchmarkSSRShelfHostile(b *testing.B) {
	srv, cookie := seedBenchHostile500(b)
	b.ReportAllocs()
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

func BenchmarkSSRShelfPageGzip(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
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

func BenchmarkSSRBookGzip(b *testing.B) {
	srv, cookie, workID := seedBench500(b)
	target := fmt.Sprintf("/book/%d", workID)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, target, nil)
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

func BenchmarkSSRStatsSVGGzip(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/stats?year=2026", nil)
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

func BenchmarkLiveSearchAddGzip(b *testing.B) {
	srv, cookie, _ := seedBench500(b)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/add?q=Volume+1&remote=1", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("X-HB-Live", "1")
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

func BenchmarkLandingIdentity(b *testing.B) {
	srv := seedBenchPublicServer(b, false, false)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "hashbooks.test"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkLandingGzip(b *testing.B) {
	srv := seedBenchPublicServer(b, false, false)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
		gzBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(gzBytes), "gz_B/op")
}

func BenchmarkLandingIdentityProviders(b *testing.B) {
	srv := seedBenchPublicServer(b, true, false)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "hashbooks.test"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
	}
}

func BenchmarkLandingGzipProviders(b *testing.B) {
	srv := seedBenchPublicServer(b, true, false)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", rec.Code)
		}
		gzBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(gzBytes), "gz_B/op")
}

func BenchmarkAnon404(b *testing.B) {
	srv := seedBenchPublicServer(b, false, false)
	var gzBytes int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/nonexistent-page-xyz", nil)
		req.Host = "hashbooks.test"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			b.Fatalf("expected 404, got %d", rec.Code)
		}
		gzBytes = rec.Body.Len()
	}
	b.ReportMetric(float64(gzBytes), "gz_B/op")
}

func BenchmarkAnon429(b *testing.B) {
	srv := seedBenchPublicServer(b, false, true)
	const clientAddr = "198.51.100.42:12345"
	// Exhaust the fixed-clock IP token bucket (burst 60) before timing.
	for range 200 {
		req := httptest.NewRequest(http.MethodGet, "/nonexistent-page-xyz", nil)
		req.Host = "hashbooks.test"
		req.RemoteAddr = clientAddr
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			break
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/nonexistent-page-xyz", nil)
		req.Host = "hashbooks.test"
		req.RemoteAddr = clientAddr
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			b.Fatalf("expected 429, got %d", rec.Code)
		}
	}
}
