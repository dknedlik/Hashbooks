package web

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func userGenFilePath(t *testing.T, dbDir string, userID uint32) string {
	t.Helper()
	shard := filepath.Join(dbDir, "users", fmt.Sprintf("%d", userID%256))
	entries, err := os.ReadDir(shard)
	if err != nil {
		t.Fatalf("read shard %q: %v", shard, err)
	}
	prefix := fmt.Sprintf("%d.", userID)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), ".bin") {
			return filepath.Join(shard, e.Name())
		}
	}
	t.Fatalf("no generation file found for user %d in %q", userID, shard)
	return ""
}

func corruptUserGenFile(t *testing.T, dbDir string, userID uint32) string {
	t.Helper()
	full := userGenFilePath(t, dbDir, userID)
	b, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("read %q: %v", full, err)
	}
	if len(b) < 8 {
		t.Fatalf("unexpected short user gen file %q (%d bytes)", full, len(b))
	}
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(full, b, 0o600); err != nil {
		t.Fatalf("corrupt %q: %v", full, err)
	}
	return full
}

func TestImportRecoveryUsesActiveImportUsersAndPreservesCSVsOnError(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("skips cold idle users and recovers active users in ascending order", func(t *testing.T) {
		dir := t.TempDir()
		dbDir := filepath.Join(dir, "db")
		importDir := filepath.Join(dir, "imports")
		if err := os.MkdirAll(importDir, 0o700); err != nil {
			t.Fatal(err)
		}

		st, err := store.Open(dbDir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		w, err := st.PutWork(model.Work{Key: "w:1", Title: "Dune", Authors: []string{"Frank Herbert"}})
		if err != nil {
			t.Fatal(err)
		}
		u1, err := st.CreateUser(model.User{Key: "u1", Handle: "idle"})
		if err != nil {
			t.Fatal(err)
		}
		u2, err := st.CreateUser(model.User{Key: "u2", Handle: "pending"})
		if err != nil {
			t.Fatal(err)
		}
		u3, err := st.CreateUser(model.User{Key: "u3", Handle: "running"})
		if err != nil {
			t.Fatal(err)
		}
		// Give u1 a book (so u1 gets a PZU1 generation file) and NO active imports.
		if _, err := st.PutUserBook(u1.ID, model.UserBook{WorkID: w.ID, Status: model.StatusTBR}); err != nil {
			t.Fatal(err)
		}
		// Give u2 a pending job with a valid staged CSV.
		j2, err := st.PutImportJob(u2.ID, model.ImportJob{
			UserID: u2.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		csvBody := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"
		if err := os.WriteFile(filepath.Join(importDir, fmt.Sprintf("job-%d.csv", j2.ID)), []byte(csvBody), 0o600); err != nil {
			t.Fatal(err)
		}
		// Give u3 an interrupted running job without a staged CSV.
		j3, err := st.PutImportJob(u3.ID, model.ImportJob{
			UserID: u3.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportRunning, CreatedAt: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := st.Compact(); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		// Corrupt u1's cold PZU1 file BEFORE reopening and starting web.New.
		corruptUserGenFile(t, dbDir, u1.ID)

		st, err = store.Open(dbDir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		gotActive := st.ActiveImportUsers()
		wantActive := []uint32{u2.ID, u3.ID}
		if !slices.Equal(gotActive, wantActive) {
			t.Fatalf("ActiveImportUsers = %v, want %v", gotActive, wantActive)
		}

		svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
		cat := catalog.New(st, svc, catalog.Options{
			CoverDir:      filepath.Join(dir, "covers"),
			DisableRemote: true,
			Now:           func() time.Time { return now },
		})
		srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
			InsecureHTTP:     true,
			DisableRateLimit: true,
			ImportDir:        importDir,
			ImportWorkers:    1,
			ImportQueueSize:  8,
			Now:              func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("web.New should NOT hydrate idle corrupt user 1: %v", err)
		}
		defer srv.Close()

		// Wait for recovered pending job j2 to finish.
		deadline := time.Now().Add(5 * time.Second)
		for {
			var status2, status3 model.ImportJobStatus
			_ = st.ViewLibrary(u2.ID, func(v store.LibraryView) error {
				v.ImportJobs(func(j model.ImportJob) bool {
					if j.ID == j2.ID {
						status2 = j.Status
					}
					return true
				})
				return nil
			})
			_ = st.ViewLibrary(u3.ID, func(v store.LibraryView) error {
				v.ImportJobs(func(j model.ImportJob) bool {
					if j.ID == j3.ID {
						status3 = j.Status
					}
					return true
				})
				return nil
			})
			if status2 == model.ImportCompleted && status3 == model.ImportFailed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for import recovery: j2=%v j3=%v", status2, status3)
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Confirm u1 is still corrupt (recovery truly never hydrated u1).
		if err := st.ViewLibrary(u1.ID, func(store.LibraryView) error { return nil }); !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("expected u1 ViewLibrary ErrCorrupt, got %v", err)
		}
	})

	t.Run("hydration error fails startup and preserves staged CSV", func(t *testing.T) {
		dir := t.TempDir()
		dbDir := filepath.Join(dir, "db")
		importDir := filepath.Join(dir, "imports")
		if err := os.MkdirAll(importDir, 0o700); err != nil {
			t.Fatal(err)
		}

		st, err := store.Open(dbDir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		u, err := st.CreateUser(model.User{Key: "u1", Handle: "corrupt"})
		if err != nil {
			t.Fatal(err)
		}
		job, err := st.PutImportJob(u.ID, model.ImportJob{
			UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		csvPath := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", job.ID))
		csvBody := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"
		if err := os.WriteFile(csvPath, []byte(csvBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := st.Compact(); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		corruptUserGenFile(t, dbDir, u.ID)

		st, err = store.Open(dbDir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
		cat := catalog.New(st, svc, catalog.Options{
			CoverDir:      filepath.Join(dir, "covers"),
			DisableRemote: true,
			Now:           func() time.Time { return now },
		})
		srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
			InsecureHTTP:     true,
			DisableRateLimit: true,
			ImportDir:        importDir,
			ImportWorkers:    1,
			ImportQueueSize:  8,
			Now:              func() time.Time { return now },
		})
		if !errors.Is(err, store.ErrCorrupt) {
			if srv != nil {
				srv.Close()
			}
			t.Fatalf("expected web.New to fail with ErrCorrupt, got %v", err)
		}
		gotCSV, statErr := os.ReadFile(csvPath)
		if statErr != nil {
			t.Fatalf("staged CSV %q was discarded on recovery error: %v", csvPath, statErr)
		}
		if string(gotCSV) != csvBody {
			t.Fatalf("staged CSV contents mutated: got %q", gotCSV)
		}
	})
}

func TestCorruptColdLibrarySurfaces500InWebHandlers(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	now := time.Now().UTC().Truncate(time.Second)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := st.PutWork(model.Work{Key: "w:dune", Title: "Dune", Authors: []string{"Frank Herbert"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: "9780441172719", Format: model.FormatPrint}); err != nil {
		t.Fatal(err)
	}
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	tok, sess, err := svc.CreateSession(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}
	job, err := st.PutImportJob(u.ID, model.ImportJob{
		UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportNeedsReview, TotalRows: 1, NeedsReviewRows: 1, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u.ID, model.ImportRow{
		JobID: job.ID, UserID: u.ID, RowIndex: 1, RawTitle: "Unknown", Status: model.ImportRowUnmatched,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	corruptUserGenFile(t, dbDir, u.ID)

	st, err = store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	svc = service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	cookie := &http.Cookie{Name: srv.sessionCookieName(), Value: tok}
	rematchCSRF := service.SignCSRF(sess.CSRFSecret, fmt.Sprintf("import:%d:rematch", job.ID))

	cases := []struct {
		name   string
		method string
		target string
		form   url.Values
	}{
		{"shelf", http.MethodGet, "/shelf", nil},
		{"book detail", http.MethodGet, fmt.Sprintf("/book/%d", w.ID), nil},
		{"add ISBN lookup", http.MethodGet, "/add?q=9780441172719", nil},
		{"add text search", http.MethodGet, "/add?q=Dune", nil},
		{"add remote search", http.MethodGet, "/add?q=Dune&remote=1", nil},
		{"import list", http.MethodGet, "/import", nil},
		{"import detail", http.MethodGet, fmt.Sprintf("/import/%d", job.ID), nil},
		{"import rematch", http.MethodPost, fmt.Sprintf("/import/%d/rematch", job.ID), url.Values{"csrf": {rematchCSRF}}},
		{"stats", http.MethodGet, "/stats", nil},
		{"settings", http.MethodGet, "/settings", nil},
		{"export json", http.MethodGet, "/settings/export.json", nil},
		{"export csv", http.MethodGet, "/settings/export.csv", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body *bytes.Reader
			if tc.form != nil {
				body = bytes.NewReader([]byte(tc.form.Encode()))
			} else {
				body = bytes.NewReader(nil)
			}
			req := httptest.NewRequest(tc.method, tc.target, body)
			req.AddCookie(cookie)
			if tc.form != nil {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Sec-Fetch-Site", "same-origin")
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s %s = HTTP %d, want 500 (body=%q)", tc.method, tc.target, rec.Code, rec.Body.String())
			}
		})
	}

	// Verify service and catalog layers also propagate ErrCorrupt directly.
	if _, err := svc.GetBookDetail(u.ID, w.ID); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("service.GetBookDetail = %v, want ErrCorrupt", err)
	}
	if _, err := cat.SearchCombined(t.Context(), u.ID, "Dune", catalog.SearchOptions{Limit: 10}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("catalog.SearchCombined = %v, want ErrCorrupt", err)
	}
	_ = fs.ErrNotExist
}

func TestImportWorkerPreservesCSVOnOperationalHydrationError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 000 permission test when running as root")
	}
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	importDir := filepath.Join(dir, "imports")
	if err := os.MkdirAll(importDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUser(model.User{Key: "u1", Handle: "permuser"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.PutImportJob(u.ID, model.ImportJob{
		UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	csvPath := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", job.ID))
	csvBody := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"
	if err := os.WriteFile(csvPath, []byte(csvBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	genFile := userGenFilePath(t, dbDir, u.ID)
	if err := os.Chmod(genFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(genFile, 0o600) })

	st, err = store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	iq, err := newImportQueue(st, cat, importDir, 1, 4, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer iq.close()

	// Executing the worker task directly must preserve the staged CSV on raw EACCES hydration error.
	iq.runTask(importTask{userID: u.ID, jobID: job.ID, csvPath: csvPath})
	gotCSV, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("staged CSV %q was discarded on operational hydration error: %v", csvPath, err)
	}
	if string(gotCSV) != csvBody {
		t.Fatalf("staged CSV contents mutated: got %q", gotCSV)
	}
	// failJob must return a non-nil error while hydration fails.
	if err := iq.failJob(u.ID, job.ID, "boom"); err == nil {
		t.Fatalf("expected failJob to return error on unreadable user file")
	}

	// Restore permissions and verify recovery succeeds cleanly with the preserved CSV.
	if err := os.Chmod(genFile, 0o600); err != nil {
		t.Fatal(err)
	}
	iq.start()
	if err := iq.recoverPendingImports(); err != nil {
		t.Fatalf("recoverPendingImports after chmod restore: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status model.ImportJobStatus
		_ = st.ViewLibrary(u.ID, func(v store.LibraryView) error {
			v.ImportJobs(func(j model.ImportJob) bool {
				if j.ID == job.ID {
					status = j.Status
				}
				return true
			})
			return nil
		})
		if status == model.ImportCompleted || status == model.ImportNeedsReview {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for recovered import after restoring permissions; status=%v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestImportRecoveryHandlesOverflowWithoutFailingPendingJobs(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	importDir := filepath.Join(dir, "imports")
	if err := os.MkdirAll(importDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	const (
		queueSize = 4
		jobCount  = queueSize + 10
	)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutWork(model.Work{Key: "w:dune", Title: "Dune", Authors: []string{"Frank Herbert"}}); err != nil {
		t.Fatal(err)
	}
	csvBody := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"

	type seeded struct {
		userID uint32
		jobID  uint32
	}
	var jobs []seeded
	// Mix multiple users AND multiple pending jobs on a single user to verify both overflow and per-user recovery.
	for i := range jobCount {
		var u model.User
		if i < 4 {
			if i == 0 {
				u, err = st.CreateUser(model.User{Key: "u-multi", Handle: "multi"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				u.ID = jobs[0].userID
			}
		} else {
			u, err = st.CreateUser(model.User{Key: fmt.Sprintf("u-%d", i), Handle: fmt.Sprintf("user%d", i)})
			if err != nil {
				t.Fatal(err)
			}
		}
		j, err := st.PutImportJob(u.ID, model.ImportJob{
			UserID: u.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(importDir, fmt.Sprintf("job-%d.csv", j.ID)), []byte(csvBody), 0o600); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, seeded{userID: u.ID, jobID: j.ID})
	}
	if err := st.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		ImportDir:        importDir,
		ImportWorkers:    2,
		ImportQueueSize:  queueSize,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	defer srv.Close()

	deadline := time.Now().Add(10 * time.Second)
	for {
		done := 0
		for _, sj := range jobs {
			var status model.ImportJobStatus
			_ = st.ViewLibrary(sj.userID, func(v store.LibraryView) error {
				v.ImportJobs(func(j model.ImportJob) bool {
					if j.ID == sj.jobID {
						status = j.Status
					}
					return true
				})
				return nil
			})
			if status == model.ImportFailed {
				t.Fatalf("recovered job %d (user %d) permanently failed on overflow", sj.jobID, sj.userID)
			}
			if status == model.ImportCompleted || status == model.ImportNeedsReview {
				done++
			}
		}
		if done == len(jobs) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d recovered imports; only %d completed", len(jobs), done)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestRemoteSearchSurfacesErrLibraryLoadAs500(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 000 permission test when running as root")
	}
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	now := time.Now().UTC().Truncate(time.Second)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := st.PutWork(model.Work{Key: "w:dune", Title: "Dune", Authors: []string{"Frank Herbert"}})
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := svc.CreateSession(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusReading}); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	genFile := userGenFilePath(t, dbDir, u.ID)
	if err := os.Chmod(genFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(genFile, 0o600) })

	st, err = store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	svc = service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if _, err := cat.SearchCombined(t.Context(), u.ID, "Dune", catalog.SearchOptions{Limit: 10, IncludeRemote: true}); !errors.Is(err, catalog.ErrLibraryLoad) {
		t.Fatalf("SearchCombined err = %v, want errors.Is(catalog.ErrLibraryLoad)", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/add?q=Dune&remote=1", nil)
	req.AddCookie(&http.Cookie{Name: srv.sessionCookieName(), Value: tok})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /add?q=Dune&remote=1 = HTTP %d, want 500 (body=%q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Unable to load library.") {
		t.Fatalf("expected library load error message, got %q", rec.Body.String())
	}
}

func TestImportQueueRejectionPreservesCSVUntilFailurePersisted(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	importDir := filepath.Join(dir, "imports")
	now := time.Now().UTC().Truncate(time.Second)

	st, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 100})
	u, err := svc.RegisterLocal(service.RegisterInput{Handle: "reader", Email: "reader@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := svc.CreateSession(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:      filepath.Join(dir, "covers"),
		DisableRemote: true,
		Now:           func() time.Time { return now },
	})
	srv, err := New(st, svc, cat, mcp.New(svc, cat), Options{
		InsecureHTTP:     true,
		DisableRateLimit: true,
		ImportDir:        importDir,
		ImportWorkers:    1,
		ImportQueueSize:  1,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Grab CSRF token from GET /import before blocking the queue.
	getReq := httptest.NewRequest(http.MethodGet, "/import", nil)
	getReq.AddCookie(&http.Cookie{Name: srv.sessionCookieName(), Value: tok})
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /import = %d, want 200", getRec.Code)
	}
	csrf := extractCSRFForAction(t, getRec.Body.String(), "/import")

	// Fill the import queue buffer and prevent workers from draining by replacing
	// the queue with an unstarted queue of capacity 1 pre-filled with a sentinel task.
	blockedIQ, err := newImportQueue(st, cat, importDir, 1, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	blockedIQ.tasks <- importTask{userID: 99999, jobID: 99999}
	origIQ := srv.imports
	srv.imports = blockedIQ
	t.Cleanup(func() {
		blockedIQ.cancel()
		srv.imports = origIQ
		srv.Close()
	})

	csvBody := "Book Id,Title,Author,ISBN,ISBN13,My Rating,Binding,Exclusive Shelf\n1,Dune,Frank Herbert,,,5,Paperback,read\n"
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("csrf", csrf)
	_ = mw.WriteField("source", "goodreads")
	fw, err := mw.CreateFormFile("file", "books.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(csvBody)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	// Part 1: healthy store + full queue -> persists ImportFailed and removes staged CSV.
	postReq := httptest.NewRequest(http.MethodPost, "/import", &mp)
	postReq.Header.Set("Content-Type", mw.FormDataContentType())
	postReq.AddCookie(&http.Cookie{Name: srv.sessionCookieName(), Value: tok})
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther || postRec.Header().Get("Location") != "/import" {
		t.Fatalf("POST /import on full queue = %d loc=%q, want 303 /import", postRec.Code, postRec.Header().Get("Location"))
	}
	var failedJob model.ImportJob
	if err := st.ViewLibrary(u.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			failedJob = j
			return true
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if failedJob.ID == 0 || failedJob.Status != model.ImportFailed {
		t.Fatalf("expected persisted ImportFailed job, got %+v", failedJob)
	}
	if _, err := os.Stat(filepath.Join(importDir, fmt.Sprintf("job-%d.csv", failedJob.ID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged CSV for persisted ImportFailed job %d to be removed, stat err=%v", failedJob.ID, err)
	}

	// Part 2: PutImportJob persistence failure -> abortRejectedImport still deletes
	// the staged CSV (and any .tmp files) so rejected uploads cannot leak PII on disk
	// during concurrent account erasure; restart recovery handles pending jobs without CSVs.
	pendingJob, err := st.PutImportJob(u.ID, model.ImportJob{
		UserID:    u.ID,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportPending,
		CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	pendingCSV := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", pendingJob.ID))
	pendingTmp := filepath.Join(importDir, fmt.Sprintf(".job-%d-part.tmp", pendingJob.ID))
	if err := os.WriteFile(pendingCSV, []byte(csvBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := srv.abortRejectedImport(u.ID, pendingJob, pendingCSV); err == nil {
		t.Fatal("expected abortRejectedImport to fail on closed store")
	}
	if _, err := os.Stat(pendingCSV); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged CSV %q to be deleted despite PutImportJob failure, stat err=%v", pendingCSV, err)
	}
	if _, err := os.Stat(pendingTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged temp file %q to be deleted despite PutImportJob failure, stat err=%v", pendingTmp, err)
	}

	// Reopen store and confirm the job is still pending for restart recovery.
	reopened, err := store.Open(dbDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var reopenedStatus model.ImportJobStatus
	if err := reopened.ViewLibrary(u.ID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == pendingJob.ID {
				reopenedStatus = j.Status
			}
			return true
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if reopenedStatus != model.ImportPending {
		t.Fatalf("job %d status after reopen = %v, want ImportPending", pendingJob.ID, reopenedStatus)
	}
}
