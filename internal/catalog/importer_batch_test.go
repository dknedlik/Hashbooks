package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestGoodreads200RowImportWALSyncBudget(t *testing.T) {
	// Open with DisableSync: false so real fsyncs are counted in wal_syncs_total.
	st := checked(store.Open(t.TempDir(), store.Options{DisableSync: false}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	alice := checked(svc.RegisterLocal(service.RegisterInput{
		Handle: "alice", Email: "alice@example.test", Password: "long password",
	}))(t)

	const numRows = 200
	var csvBuf strings.Builder
	csvBuf.WriteString("Book Id,Title,Author,ISBN,ISBN13,My Rating,Date Read,Date Added,Bookshelves,Exclusive Shelf,My Review,Read Count,Owned Copies\n")
	for i := 1; i <= numRows; i++ {
		isbn := makeTestISBN13(i)
		w := checked(st.PutWork(model.Work{
			Key:     fmt.Sprintf("/works/OL%dW", i),
			Title:   fmt.Sprintf("Book %03d", i),
			Authors: []string{fmt.Sprintf("Author %03d", i)},
		}))(t)
		_ = checked(st.PutEdition(model.Edition{
			WorkID: w.ID,
			Title:  w.Title,
			ISBN13: isbn,
			Format: model.FormatPaperback,
		}))(t)
		shelf := fmt.Sprintf("shelf-%d", i%5)
		fmt.Fprintf(&csvBuf, "%d,Book %03d,Author %03d,,%s,%d,2024/05/10,2024/01/15,%s,read,Review for book %d,1,1\n",
			i, i, i, isbn, (i%5)+1, shelf, i)
	}

	cat := New(st, svc, Options{CoverDir: t.TempDir(), DisableRemote: true})
	syncsBefore := st.Stats().WALSyncsTotal
	var progressCount int
	var sawInitial bool
	job := checked(cat.RunImport(t.Context(), alice.ID, model.ImportGoodreadsCSV, strings.NewReader(csvBuf.String()), func(p ImportProgress) {
		if p.RowIndex == 0 {
			if sawInitial {
				t.Errorf("duplicate initial progress event: %+v", p)
			}
			sawInitial = true
			if p.TotalRows != numRows || p.MatchedRows != 0 || p.NeedsReviewRows != 0 || p.SkippedRows != 0 {
				t.Errorf("initial progress = %+v, want TotalRows=%d with 0 resolved", p, numRows)
			}
			return
		}
		progressCount++
		if p.RowIndex != uint32(progressCount) {
			t.Errorf("progress out of order: got row %d at step %d", p.RowIndex, progressCount)
		}
	}))(t)
	syncsDelta := st.Stats().WALSyncsTotal - syncsBefore

	if job.Status != model.ImportCompleted || job.TotalRows != numRows || job.MatchedRows != numRows || job.NeedsReviewRows != 0 {
		t.Fatalf("job = %+v, want Completed with %d matched", job, numRows)
	}
	if !sawInitial || progressCount != numRows {
		t.Fatalf("sawInitial=%v progress callbacks = %d, want true and %d", sawInitial, progressCount, numRows)
	}
	if syncsDelta > 25 {
		t.Fatalf("200-row Goodreads import used %d WAL fsyncs, want <= 25", syncsDelta)
	}
	if syncsDelta == 0 {
		t.Fatalf("expected non-zero WAL fsyncs with DisableSync=false")
	}
	t.Logf("200-row Goodreads import completed in %d WAL fsyncs (budget <= 25)", syncsDelta)

	page := checked(svc.ListBooks(alice.ID, service.BooksFilter{ShelfSlot: -1, Limit: 250}))(t)
	if page.Total != numRows {
		t.Fatalf("library books = %d, want %d", page.Total, numRows)
	}
	shelves := checked(svc.ListShelves(alice.ID))(t)
	if len(shelves) != 5 {
		t.Fatalf("shelves = %d, want 5", len(shelves))
	}
	ok(t, st.VerifyInvariants())
}

func TestImportPass1ParseErrorPreservesValidPrefix(t *testing.T) {
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})

	var csvBuf strings.Builder
	csvBuf.WriteString("Book Id,Title,Author,Exclusive Shelf,My Review\n")
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&csvBuf, "%d,Valid Book %d,Author,to-read,ok\n", i, i)
	}
	// Row 11 exceeds maxCSVRecordBytes (256 KiB), triggering a Pass 1 parse error mid-buffer.
	fmt.Fprintf(&csvBuf, "11,Huge Book,Author,to-read,%s\n", strings.Repeat("z", maxCSVRecordBytes+1024))

	job, err := c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvBuf.String()), nil)
	if !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if job.Status != model.ImportFailed {
		t.Fatalf("status = %v, want ImportFailed", job.Status)
	}
	if job.TotalRows != 10 {
		t.Fatalf("TotalRows = %d, want 10 preserved valid rows", job.TotalRows)
	}
	storedJob, rows := jobRows(t, st, alice, job.ID)
	if storedJob.TotalRows != 10 || len(rows) != 10 {
		t.Fatalf("stored TotalRows=%d rows=%d, want 10/10", storedJob.TotalRows, len(rows))
	}
	for i, r := range rows {
		if r.RowIndex != uint32(i+1) {
			t.Fatalf("row[%d].RowIndex = %d, want %d", i, r.RowIndex, i+1)
		}
	}
}

type cancelAfterReader struct {
	data   []byte
	offset int
	limit  int
	cancel context.CancelFunc
}

func (r *cancelAfterReader) Read(p []byte) (int, error) {
	if r.offset >= r.limit {
		r.cancel()
		return 0, context.Canceled
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	end := min(len(r.data), r.offset+len(p))
	if end > r.limit {
		end = r.limit
	}
	n := copy(p, r.data[r.offset:end])
	r.offset += n
	return n, nil
}

func TestImportCancellationPass1AndPass3(t *testing.T) {
	t.Run("Pass 1 cancellation stops cleanly with accurate durable count", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		var csvBuf strings.Builder
		csvBuf.WriteString("Book Id,Title,Author,Exclusive Shelf\n")
		for i := 1; i <= 150; i++ {
			fmt.Fprintf(&csvBuf, "%d,Book %03d,Author %03d,to-read\n", i, i, i)
		}
		raw := []byte(csvBuf.String())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Cancel after ~80 rows so batch 1 (64 rows) is durably committed and partial batch 2 is NOT flushed.
		r := &cancelAfterReader{data: raw, limit: len(raw) / 2, cancel: cancel}

		job, err := c.RunImport(ctx, alice, model.ImportGoodreadsCSV, r, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Pass 1 cancel err = %v, want context.Canceled", err)
		}
		if job.Status != model.ImportFailed {
			t.Fatalf("Pass 1 cancel status = %v, want ImportFailed", job.Status)
		}
		storedJob, rows := jobRows(t, st, alice, job.ID)
		if storedJob.TotalRows != uint32(len(rows)) || storedJob.TotalRows == 0 || storedJob.TotalRows >= 150 {
			t.Fatalf("Pass 1 cancel durable count mismatch: job.TotalRows=%d len(rows)=%d", storedJob.TotalRows, len(rows))
		}
	})

	t.Run("Pass 3 cancellation stops cleanly and never drops context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})

		var csvBuf strings.Builder
		csvBuf.WriteString("Book Id,Title,Author,Exclusive Shelf\n")
		for i := 1; i <= 12; i++ {
			fmt.Fprintf(&csvBuf, "%d,Book %d,Author %d,to-read\n", i, i, i)
		}
		job, err := c.RunImport(ctx, alice, model.ImportGoodreadsCSV, strings.NewReader(csvBuf.String()), func(p ImportProgress) {
			if p.RowIndex == 2 {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Pass 3 cancel err = %v, want context.Canceled", err)
		}
		if job.Status != model.ImportFailed {
			t.Fatalf("Pass 3 cancel status = %v, want ImportFailed", job.Status)
		}
		storedJob, rows := jobRows(t, st, alice, job.ID)
		if storedJob.TotalRows != 12 || len(rows) != 12 {
			t.Fatalf("Pass 3 cancel rows = %d/%d, want 12/12", storedJob.TotalRows, len(rows))
		}
		if storedJob.MatchedRows+storedJob.NeedsReviewRows+storedJob.SkippedRows != storedJob.TotalRows {
			t.Fatalf("Pass 3 cancel recounted totals inconsistent: %+v", storedJob)
		}
	})
}

func TestImportDuplicateWorkMatchesRowByRowMerge(t *testing.T) {
	// Compare batched CSV import against direct row-by-row MergeImportedBook on
	// two users with identical pre-seeded catalogs.
	c, st, svc, alice, bob := setup(t, Options{DisableRemote: true})
	ctx := t.Context()

	isbn1 := makeTestISBN13(501)
	isbn2 := makeTestISBN13(502)
	w := checked(st.PutWork(model.Work{Key: "/works/OL501W", Title: "Dune", Authors: []string{"Frank Herbert"}}))(t)
	ed1 := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: isbn1, Format: model.FormatPaperback}))(t)
	ed2 := checked(st.PutEdition(model.Edition{WorkID: w.ID, Title: "Dune", ISBN13: isbn2, Format: model.FormatHardcover}))(t)

	rows := [][]string{
		{"1", "Dune", "Frank Herbert", isbn1, "Paperback", "4", "2024/05/10", "2024/01/15", "sci-fi, classics", "read", "First note", "", "1", "1"},
		{"2", "Dune", "Frank Herbert", isbn2, "Hardcover", "5", "2025/02/01", "2023/12/01", "classics, re-reads", "read", "Second note", "Great re-read", "2", "1"},
	}
	headers := []string{"Book Id", "Title", "Author", "ISBN13", "Binding", "My Rating", "Date Read", "Date Added", "Bookshelves", "Exclusive Shelf", "Private Notes", "My Review", "Read Count", "Owned Copies"}
	grCSV := csvFixture(t, append([][]string{headers}, rows...)...)

	// Alice: batched CSV import via RunImport -> CommitImportedChunk.
	job := checked(c.RunImport(ctx, alice, model.ImportGoodreadsCSV, strings.NewReader(grCSV), nil))(t)
	if job.Status != model.ImportCompleted || job.MatchedRows != 2 {
		t.Fatalf("alice job = %+v", job)
	}

	// Bob: exact same rows merged one-by-one via MergeImportedBook.
	cols := headerColumns(headers)
	editions := []model.Edition{ed1, ed2}
	for i, fields := range rows {
		get := func(name string) string {
			if idx, ok := cols[name]; ok && idx < len(fields) {
				return strings.TrimSpace(fields[idx])
			}
			return ""
		}
		data := normalizeImport(model.ImportGoodreadsCSV, get)
		ok(t, c.mergeImport(ctx, bob, w, editions[i], data))
	}

	dAlice := checked(svc.GetBookDetail(alice, w.ID))(t)
	dBob := checked(svc.GetBookDetail(bob, w.ID))(t)

	// Normalize user-specific IDs/timestamps before deep equality comparison.
	bA, bB := dAlice.UserBook, dBob.UserBook
	bA.ID, bA.UserID, bA.UpdatedAt = 0, 0, 0
	bB.ID, bB.UserID, bB.UpdatedAt = 0, 0, 0
	if bA != bB {
		t.Fatalf("UserBook mismatch:\nalice=%+v\nbob  =%+v", bA, bB)
	}
	tA, tB := dAlice.UserBookText, dBob.UserBookText
	tA.UserBookID, tB.UserBookID = 0, 0
	if tA != tB {
		t.Fatalf("UserBookText mismatch:\nalice=%+v\nbob  =%+v", tA, tB)
	}
	if len(dAlice.ReadThroughs) != len(dBob.ReadThroughs) {
		t.Fatalf("ReadThroughs count mismatch: alice=%d bob=%d", len(dAlice.ReadThroughs), len(dBob.ReadThroughs))
	}
	for i := range dAlice.ReadThroughs {
		rA, rB := dAlice.ReadThroughs[i].ReadThrough, dBob.ReadThroughs[i].ReadThrough
		rA.ID, rA.UserID, rA.UserBookID = 0, 0, 0
		rB.ID, rB.UserID, rB.UserBookID = 0, 0, 0
		if rA != rB {
			t.Fatalf("ReadThrough[%d] mismatch:\nalice=%+v\nbob  =%+v", i, rA, rB)
		}
	}
	if !reflect.DeepEqual(dAlice.Shelves, dBob.Shelves) {
		t.Fatalf("Shelves mismatch:\nalice=%+v\nbob  =%+v", dAlice.Shelves, dBob.Shelves)
	}
}

func TestRunImportForJobRejectsPrePopulatedRunningJob(t *testing.T) {
	c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
	ctx := t.Context()

	job := checked(st.PutImportJob(alice, model.ImportJob{
		UserID:    alice,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportRunning,
		TotalRows: 1,
		CreatedAt: 1700000000,
	}))(t)
	ok(t, st.PutImportRow(alice, model.ImportRow{
		UserID:   alice,
		JobID:    job.ID,
		RowIndex: 1,
		Status:   model.ImportRowPending,
		RawTitle: "Existing Row",
	}))

	csvData := "Book Id,Title,Author,Exclusive Shelf\n1,New Row,Author,to-read\n"
	_, err := c.RunImportForJob(ctx, alice, job.ID, strings.NewReader(csvData), nil)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("RunImportForJob on pre-populated Running job err = %v, want ErrConflict", err)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	if len(rows) != 1 || rows[0].RawTitle != "Existing Row" {
		t.Fatalf("existing row was mutated: %+v", rows)
	}
}

type cancelOnSecondPhaseReader struct {
	first      []byte
	offset     int
	cancel     context.CancelFunc
	returnErr  error
	onBoundary func()
	triggered  bool
}

func (r *cancelOnSecondPhaseReader) Read(p []byte) (int, error) {
	if r.offset < len(r.first) {
		n := copy(p, r.first[r.offset:])
		r.offset += n
		return n, nil
	}
	if !r.triggered {
		r.triggered = true
		if r.onBoundary != nil {
			r.onBoundary()
		}
		r.cancel()
	}
	return 0, r.returnErr
}

func TestImportFlushesFullBatchBeforeRow65AndPreservesEOFCancel(t *testing.T) {
	t.Run("full 64-row batch is committed before blocking for row 65", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		var csvBuf strings.Builder
		csvBuf.WriteString("Book Id,Title,Author,Exclusive Shelf\n")
		for i := 1; i <= importParseBatchMaxRows; i++ {
			fmt.Fprintf(&csvBuf, "%d,Book %03d,Author %03d,to-read\n", i, i, i)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var durablyCommittedBeforeRow65 int
		r := &cancelOnSecondPhaseReader{
			first:     []byte(csvBuf.String()),
			cancel:    cancel,
			returnErr: context.Canceled,
			onBoundary: func() {
				_ = st.ViewLibrary(alice, func(v store.LibraryView) error {
					v.ImportJobs(func(j model.ImportJob) bool {
						v.ImportRows(j.ID, func(model.ImportRow) bool {
							durablyCommittedBeforeRow65++
							return true
						})
						return true
					})
					return nil
				})
			},
		}

		job, err := c.RunImport(ctx, alice, model.ImportGoodreadsCSV, r, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if job.Status != model.ImportFailed {
			t.Fatalf("status = %v, want ImportFailed", job.Status)
		}
		if durablyCommittedBeforeRow65 != importParseBatchMaxRows {
			t.Fatalf("rows committed before row-65 read = %d, want %d", durablyCommittedBeforeRow65, importParseBatchMaxRows)
		}
		storedJob, rows := jobRows(t, st, alice, job.ID)
		if storedJob.TotalRows != importParseBatchMaxRows || len(rows) != importParseBatchMaxRows {
			t.Fatalf("stored rows = %d/%d, want %d/%d", storedJob.TotalRows, len(rows), importParseBatchMaxRows, importParseBatchMaxRows)
		}
	})

	t.Run("cancellation at empty EOF on header-only CSV is not marked completed", func(t *testing.T) {
		c, st, _, alice, _ := setup(t, Options{DisableRemote: true})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		r := &cancelOnSecondPhaseReader{
			first:     []byte("Book Id,Title,Author,Exclusive Shelf\n"),
			cancel:    cancel,
			returnErr: io.EOF,
		}
		job, err := c.RunImport(ctx, alice, model.ImportGoodreadsCSV, r, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if job.Status != model.ImportFailed {
			t.Fatalf("status = %v, want ImportFailed (must not swallow cancel into Completed)", job.Status)
		}
		storedJob, rows := jobRows(t, st, alice, job.ID)
		if storedJob.Status != model.ImportFailed || storedJob.TotalRows != 0 || len(rows) != 0 {
			t.Fatalf("stored job=%+v rows=%d, want Failed with 0 rows", storedJob, len(rows))
		}
	})

	t.Run("processImportItems checks ctx.Err on empty items", func(t *testing.T) {
		c, _, _, alice, _ := setup(t, Options{DisableRemote: true})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		job := model.ImportJob{UserID: alice, Source: model.ImportGoodreadsCSV}
		err := c.processImportItems(ctx, &job, nil, false, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("processImportItems empty canceled err = %v, want context.Canceled", err)
		}
	})
}

func TestImportProgressPanicPropagatesCleanly(t *testing.T) {
	c, _, _, alice, _ := setup(t, Options{DisableRemote: true})
	const wantPanic = "progress callback panic"
	csvData := "Book Id,Title,Author,Exclusive Shelf\n1,Dune,Frank Herbert,to-read\n2,Foundation,Isaac Asimov,to-read\n"

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		_, _ = c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvData), func(ImportProgress) {
			panic(wantPanic)
		})
	}()
	if recovered != wantPanic {
		t.Fatalf("recovered panic = %v, want %q", recovered, wantPanic)
	}
}

func TestImportLiveProgressHeadOfLineAndZeroPrefix(t *testing.T) {
	t.Run("mixed matched and unmatched rows report initial TotalRows and monotonic per-row progress with zero HTTP", func(t *testing.T) {
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				t.Errorf("unexpected outbound HTTP during CSV import: %s", r.URL.Path)
				return mockJSON(http.StatusNotFound, `{}`), nil
			}),
		}
		c, st, svc, alice, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})

		var csvBuf strings.Builder
		csvBuf.WriteString("Book Id,Title,Author,ISBN,ISBN13,Exclusive Shelf\n")
		for i := 1; i <= 10; i++ {
			if i == 1 || i == 4 {
				fmt.Fprintf(&csvBuf, "%d,Unknown Row %d,Unknown Author %d,,,read\n", i, i, i)
				continue
			}
			isbn := makeTestISBN13(700 + i)
			w := checked(st.PutWork(model.Work{
				Key:     fmt.Sprintf("/works/OL%dW", 1000+i),
				Title:   fmt.Sprintf("Local Book %d", i),
				Authors: []string{fmt.Sprintf("Local Author %d", i)},
			}))(t)
			_ = checked(st.PutEdition(model.Edition{
				WorkID: w.ID,
				Title:  w.Title,
				ISBN13: isbn,
				Format: model.FormatPaperback,
			}))(t)
			fmt.Fprintf(&csvBuf, "%d,Local Book %d,Local Author %d,,%s,read\n", i, i, i, isbn)
		}

		var (
			lastProc   uint32
			sawInitial bool
			seenRows   = make(map[uint32]bool)
		)
		job, err := c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvBuf.String()), func(p ImportProgress) {
			if p.TotalRows != 10 {
				t.Errorf("progress TotalRows = %d, want 10 (event=%+v)", p.TotalRows, p)
			}
			proc := p.MatchedRows + p.NeedsReviewRows + p.SkippedRows
			if proc < lastProc {
				t.Errorf("progress regressed from %d to %d (%+v)", lastProc, proc, p)
			}
			lastProc = proc
			if p.RowIndex == 0 {
				sawInitial = true
				return
			}
			if seenRows[p.RowIndex] {
				t.Errorf("duplicate progress for row %d", p.RowIndex)
			}
			seenRows[p.RowIndex] = true
		})
		ok(t, err)
		if !sawInitial || lastProc != 10 || len(seenRows) != 10 {
			t.Fatalf("progress init=%v lastProc=%d seenRows=%d, want true/10/10", sawInitial, lastProc, len(seenRows))
		}
		if job.Status != model.ImportNeedsReview || job.TotalRows != 10 || job.MatchedRows != 8 || job.NeedsReviewRows != 2 {
			t.Fatalf("final job = %+v, want NeedsReview 8 matched / 2 review", job)
		}
		_, rows := jobRows(t, st, alice, job.ID)
		if len(rows) != 10 || rows[0].Status != model.ImportRowUnmatched || rows[3].Status != model.ImportRowUnmatched {
			t.Fatalf("rows = %+v", rows)
		}
		page := checked(svc.ListBooks(alice, service.BooksFilter{ShelfSlot: -1, Limit: 20}))(t)
		if page.Total != 8 {
			t.Fatalf("library books = %d, want 8", page.Total)
		}
	})
}

func TestImportDeterministicOrderAndZeroRemoteHTTP(t *testing.T) {
	// Verify deterministic ascending-index WAL commits (row 1's rating wins over
	// row 32's rating on a shared work) and zero outbound HTTP requests.
	const numRows = 32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("unexpected outbound HTTP during CSV import: %s", r.URL.Path)
			return mockJSON(http.StatusNotFound, `{}`), nil
		}),
	}
	c, st, svc, alice, _ := setup(t, Options{HTTPClient: client})
	sharedWork := checked(st.PutWork(model.Work{Key: "/works/OL5999W", Title: "Shared Race Book", Authors: []string{"Race Author"}}))(t)
	for i := 2; i < numRows; i++ {
		_ = checked(st.PutWork(model.Work{
			Key:     fmt.Sprintf("/works/OL%dW", 5000+i),
			Title:   fmt.Sprintf("Race Book %d", i),
			Authors: []string{"Race Author"},
		}))(t)
	}

	var csvBuf strings.Builder
	csvBuf.WriteString("Book Id,Title,Author,My Rating,Exclusive Shelf\n")
	for i := 1; i <= numRows; i++ {
		rating := 3
		title := fmt.Sprintf("Race Book %d", i)
		switch i {
		case 1:
			rating = 2
			title = "Shared Race Book"
		case numRows:
			rating = 5
			title = "Shared Race Book"
		}
		fmt.Fprintf(&csvBuf, "%d,%s,Race Author,%d,read\n", i, title, rating)
	}

	var (
		lastProc uint32
		seen     = make(map[uint32]bool)
	)
	job := checked(c.RunImport(t.Context(), alice, model.ImportGoodreadsCSV, strings.NewReader(csvBuf.String()), func(p ImportProgress) {
		proc := p.MatchedRows + p.NeedsReviewRows + p.SkippedRows
		if proc < lastProc {
			t.Errorf("progress regressed from %d to %d", lastProc, proc)
		}
		lastProc = proc
		if p.RowIndex != 0 {
			if seen[p.RowIndex] {
				t.Errorf("duplicate progress row %d", p.RowIndex)
			}
			seen[p.RowIndex] = true
		}
	}))(t)

	if job.Status != model.ImportCompleted || job.TotalRows != numRows || job.MatchedRows != numRows {
		t.Fatalf("job = %+v, want Completed %d/%d", job, numRows, numRows)
	}
	if len(seen) != numRows || lastProc != numRows {
		t.Fatalf("seen=%d lastProc=%d, want %d", len(seen), lastProc, numRows)
	}
	_, rows := jobRows(t, st, alice, job.ID)
	if len(rows) != numRows {
		t.Fatalf("stored rows = %d, want %d", len(rows), numRows)
	}
	for i, r := range rows {
		if r.RowIndex != uint32(i+1) || r.Status != model.ImportRowMatched {
			t.Fatalf("row[%d] = %+v", i, r)
		}
	}
	detail := checked(svc.GetBookDetail(alice, sharedWork.ID))(t)
	if detail.UserBook.Rating != 8 {
		t.Fatalf("shared work rating = %d, want 8 (row 1 committed before row %d)", detail.UserBook.Rating, numRows)
	}
}

func TestRateLimiterFIFOWaitAndCanceledWaiter(t *testing.T) {
	t.Run("strict FIFO completion order and rate pacing", func(t *testing.T) {
		var rl rateLimiter
		const rate = 40.0 // 25ms interval
		// Reserve slot 0 immediately so subsequent callers queue up deterministically.
		if err := rl.wait(t.Context(), rate); err != nil {
			t.Fatalf("initial wait: %v", err)
		}

		const n = 4
		var (
			mu    sync.Mutex
			order []int
			wg    sync.WaitGroup
		)
		for i := range n {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				if err := rl.wait(t.Context(), rate); err != nil {
					t.Errorf("waiter %d: %v", id, err)
					return
				}
				mu.Lock()
				order = append(order, id)
				mu.Unlock()
			}(i)
			// Small stagger so goroutines reserve slots in deterministic 0..n-1 order
			// while all waiting concurrently on their reserved timers.
			time.Sleep(6 * time.Millisecond)
		}
		wg.Wait()
		want := []int{0, 1, 2, 3}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("FIFO completion order = %v, want %v", order, want)
		}
	})

	t.Run("canceled middle and tail waiters do not break or poison later callers", func(t *testing.T) {
		var rl rateLimiter
		const rate = 20.0 // 50ms interval
		if err := rl.wait(t.Context(), rate); err != nil {
			t.Fatalf("initial wait: %v", err)
		}

		// Middle waiter cancels mid-wait; later waiter must still complete cleanly.
		cancelCtx, cancel := context.WithCancel(t.Context())
		middleErr := make(chan error, 1)
		go func() {
			middleErr <- rl.wait(cancelCtx, rate)
		}()
		time.Sleep(5 * time.Millisecond)

		laterErr := make(chan error, 1)
		go func() {
			laterErr <- rl.wait(t.Context(), rate)
		}()
		time.Sleep(5 * time.Millisecond)

		cancel()
		if err := <-middleErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled middle waiter err = %v, want context.Canceled", err)
		}
		if err := <-laterErr; err != nil {
			t.Fatalf("later waiter after canceled middle waiter failed: %v", err)
		}

		// Tail waiter cancels: its unused slot should roll back rl.next.
		rl.mu.Lock()
		rl.next = time.Now().Add(200 * time.Millisecond)
		savedNext := rl.next
		rl.mu.Unlock()

		tailCtx, tailCancel := context.WithCancel(t.Context())
		tailErr := make(chan error, 1)
		go func() {
			tailErr <- rl.wait(tailCtx, 1.0) // 1s interval
		}()
		time.Sleep(15 * time.Millisecond)
		tailCancel()
		if err := <-tailErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled tail waiter err = %v, want context.Canceled", err)
		}
		rl.mu.Lock()
		afterRollback := rl.next
		rl.mu.Unlock()
		if !afterRollback.Equal(savedNext) {
			t.Fatalf("tail cancel failed to roll back rl.next: got %v, want %v", afterRollback, savedNext)
		}

		// Caller with deadline earlier than slot fast-fails without advancing rl.next.
		rl.mu.Lock()
		rl.next = time.Now().Add(time.Hour)
		saturatedNext := rl.next
		rl.mu.Unlock()

		shortCtx, shortCancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer shortCancel()
		start := time.Now()
		err := rl.wait(shortCtx, 1.0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short deadline on saturated limiter err = %v, want DeadlineExceeded", err)
		}
		if time.Since(start) > 100*time.Millisecond {
			t.Fatalf("expected fast-fail when slot exceeds deadline")
		}
		rl.mu.Lock()
		stillSaturated := rl.next
		rl.mu.Unlock()
		if !stillSaturated.Equal(saturatedNext) {
			t.Fatalf("fast-failed deadline mutated rl.next: got %v, want %v", stillSaturated, saturatedNext)
		}
	})
}
