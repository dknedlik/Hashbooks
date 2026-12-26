package web

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestImportRecoveryHandlesPrePopulatedPendingJobs(t *testing.T) {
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
	defer func() { _ = st.Close() }()

	u1, err := st.CreateUser(model.User{Key: "u1", Handle: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	u2, err := st.CreateUser(model.User{Key: "u2", Handle: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	u3, err := st.CreateUser(model.User{Key: "u3", Handle: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	u4, err := st.CreateUser(model.User{Key: "u4", Handle: "dave"})
	if err != nil {
		t.Fatal(err)
	}
	u5, err := st.CreateUser(model.User{Key: "u5", Handle: "eve"})
	if err != nil {
		t.Fatal(err)
	}

	csvBody := "Book Id,Title,Author,Exclusive Shelf\n1,Dune,Frank Herbert,to-read\n"
	writeCSV := func(jobID uint32) string {
		p := filepath.Join(importDir, fmt.Sprintf("job-%d.csv", jobID))
		if err := os.WriteFile(p, []byte(csvBody), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	getJob := func(userID, jobID uint32) model.ImportJob {
		t.Helper()
		var got model.ImportJob
		if err := st.ViewLibrary(userID, func(v store.LibraryView) error {
			v.ImportJobs(func(j model.ImportJob) bool {
				if j.ID == jobID {
					got = j
					return false
				}
				return true
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}

	doneWork, err := st.PutWork(model.Work{Key: "work:m3-done", Title: "Matched", Authors: []string{"Author"}})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pending job with TotalRows=2, 2 durable rows, and leftover staged CSV.
	job1, err := st.PutImportJob(u1.ID, model.ImportJob{
		UserID: u1.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 2, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u1.ID, model.ImportRow{UserID: u1.ID, JobID: job1.ID, RowIndex: 1, Status: model.ImportRowMatched, RawTitle: "Matched", ResolvedWorkID: doneWork.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u1.ID, model.ImportRow{UserID: u1.ID, JobID: job1.ID, RowIndex: 2, Status: model.ImportRowUnmatched, RawTitle: "Unmatched"}); err != nil {
		t.Fatal(err)
	}
	csv1 := writeCSV(job1.ID)

	// 2. Pending job with stale TotalRows=0, 1 durable row, and leftover staged CSV.
	job2, err := st.PutImportJob(u2.ID, model.ImportJob{
		UserID: u2.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 0, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u2.ID, model.ImportRow{UserID: u2.ID, JobID: job2.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Partial"}); err != nil {
		t.Fatal(err)
	}
	csv2 := writeCSV(job2.ID)

	// 3. Pending job with TotalRows=1, 0 durable rows, and leftover staged CSV.
	job3, err := st.PutImportJob(u3.ID, model.ImportJob{
		UserID: u3.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, TotalRows: 1, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	csv3 := writeCSV(job3.ID)

	// 4. Pre-populated Pending job executed directly via runTask (ErrConflict path).
	job4, err := st.PutImportJob(u4.ID, model.ImportJob{
		UserID: u4.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportPending, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u4.ID, model.ImportRow{UserID: u4.ID, JobID: job4.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Conflict Row"}); err != nil {
		t.Fatal(err)
	}
	csv4 := writeCSV(job4.ID)

	// 5. Running job with durable row executed directly via runTask (must stay Running & preserve CSV).
	job5, err := st.PutImportJob(u5.ID, model.ImportJob{
		UserID: u5.ID, Source: model.ImportGoodreadsCSV, Status: model.ImportRunning, TotalRows: 1, CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutImportRow(u5.ID, model.ImportRow{UserID: u5.ID, JobID: job5.ID, RowIndex: 1, Status: model.ImportRowUnmatched, RawTitle: "Active Row"}); err != nil {
		t.Fatal(err)
	}
	csv5 := writeCSV(job5.ID)

	svc := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2})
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

	// Exercise worker ErrConflict handling directly for cases 4 and 5 before startup recovery.
	iq.runTask(importTask{userID: u4.ID, jobID: job4.ID, csvPath: csv4})
	iq.runTask(importTask{userID: u5.ID, jobID: job5.ID, csvPath: csv5})

	got4 := getJob(u4.ID, job4.ID)
	if got4.Status != model.ImportFailed || got4.TotalRows != 1 || got4.NeedsReviewRows != 1 || got4.CompletedAt != now.Unix() {
		t.Fatalf("conflict pending job4 = %+v, want Failed with recounted 1 row", got4)
	}
	if _, err := os.Stat(csv4); !os.IsNotExist(err) {
		t.Fatalf("expected csv4 %s to be removed, stat err=%v", csv4, err)
	}

	got5 := getJob(u5.ID, job5.ID)
	if got5.Status != model.ImportRunning {
		t.Fatalf("active running job5 status = %v, want ImportRunning", got5.Status)
	}
	if _, err := os.Stat(csv5); err != nil {
		t.Fatalf("expected csv5 %s to be preserved for active running job, stat err=%v", csv5, err)
	}

	// Startup recovery must transition pre-populated pending jobs 1, 2, 3 out of Pending and remove their CSVs.
	if err := iq.recoverPendingImports(); err != nil {
		t.Fatalf("recoverPendingImports: %v", err)
	}

	got1 := getJob(u1.ID, job1.ID)
	if got1.Status != model.ImportFailed || got1.ErrorText != restartInterruptedMsg || got1.TotalRows != 2 || got1.MatchedRows != 1 || got1.NeedsReviewRows != 1 {
		t.Fatalf("job1 = %+v, want Failed with recounted rows (2, 1, 1)", got1)
	}
	got2 := getJob(u2.ID, job2.ID)
	if got2.Status != model.ImportFailed || got2.ErrorText != restartInterruptedMsg || got2.TotalRows != 1 || got2.NeedsReviewRows != 1 {
		t.Fatalf("job2 = %+v, want Failed with recounted rows (1, 0, 1)", got2)
	}
	got3 := getJob(u3.ID, job3.ID)
	if got3.Status != model.ImportFailed || got3.ErrorText != restartInterruptedMsg || got3.TotalRows != 0 {
		t.Fatalf("job3 = %+v, want Failed with recounted 0 rows", got3)
	}
	for _, p := range []string{csv1, csv2, csv3} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected staged CSV %s to be removed, stat err=%v", p, err)
		}
	}
	for _, id := range []uint32{job1.ID, job2.ID, job3.ID} {
		if pos, live := iq.status(id); pos != 0 || live.Running {
			t.Fatalf("pre-populated pending job %d was enqueued: pos=%d live=%+v", id, pos, live)
		}
	}
}
