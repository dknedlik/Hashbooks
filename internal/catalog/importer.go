package catalog

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

const (
	maxCSV                   = 25 << 20
	maxCSVColumns            = 128
	maxCSVRecordBytes        = 256 << 10
	maxImportRows            = 25_000
	maxImportedReads         = 100
	importWorkers            = 8
	importParseBatchMaxRows  = 64
	importParseBatchMaxBytes = 256 << 10
	importCommitMaxItems     = 64
	defaultImportRowTimeout  = 15 * time.Second
)

var (
	errCSVRecordTooLarge = fmt.Errorf("%w: CSV record exceeds 256 KiB", store.ErrInvalid)
	errTooManyImportRows = fmt.Errorf("%w: import exceeds %d rows", store.ErrInvalid, maxImportRows)
)

type recordLimitReader struct {
	r         io.Reader
	remaining int
}

func (l *recordLimitReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errCSVRecordTooLarge
	}
	if len(p) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= n
	return n, err
}

type ImportProgress struct {
	model.ImportJob
	RowIndex  uint32
	RowStatus model.ImportRowStatus
}

type ResolveActionKind uint8

const (
	ResolvePickWork ResolveActionKind = iota + 1
	ResolveCreateLocal
	ResolveSkip
)

type ResolveAction struct {
	Kind                ResolveActionKind
	WorkID, EditionID   uint32
	WorkKey, EditionKey string
}

func DetectCSVSource(headers []string) (model.ImportSource, bool) {
	columns := headerColumns(headers)
	if _, ok := columns["book id"]; ok {
		if _, ok := columns["exclusive shelf"]; ok {
			return model.ImportGoodreadsCSV, true
		}
	}
	if _, ok := columns["isbn/uid"]; ok {
		_, status := columns["read status"]
		_, dates := columns["dates read"]
		if status && dates {
			return model.ImportStoryGraphCSV, true
		}
	}
	return 0, false
}

func headerColumns(headers []string) map[string]int {
	columns := make(map[string]int, len(headers))
	for i, header := range headers {
		columns[normalized(strings.TrimPrefix(header, "\ufeff"))] = i
	}
	return columns
}

type importData struct {
	Work                          model.Work
	Edition                       model.Edition
	Series, SeriesNumbers         []string
	Reading                       service.ImportedBook
	RawISBN, RawFormat, RawStatus string
}

func openCSVHeader(r io.Reader, source model.ImportSource) (model.ImportSource, []string, *csv.Reader, *recordLimitReader, *io.LimitedReader, *bufio.Reader, error) {
	bounded := &io.LimitedReader{R: r, N: maxCSV + 1}
	input := bufio.NewReader(bounded)
	if bom, _ := input.Peek(3); string(bom) == "\xef\xbb\xbf" {
		_, _ = input.Discard(3)
	}
	record := &recordLimitReader{r: input, remaining: maxCSVRecordBytes}
	reader := csv.NewReader(record)
	reader.FieldsPerRecord, reader.LazyQuotes = -1, true
	headers, err := readCSV(reader, record, bounded, input)
	if err != nil {
		return 0, nil, nil, nil, nil, nil, err
	}
	detected, ok := DetectCSVSource(headers)
	if !ok || (source != 0 && source != detected) {
		return 0, nil, nil, nil, nil, nil, fmt.Errorf("%w: unrecognized import headers", store.ErrInvalid)
	}
	return detected, headers, reader, record, bounded, input, nil
}

// ValidateImportCSV checks the bounded CSV header (stripping UTF-8 BOM) and
// returns the detected/verified ImportSource using the same rules as RunImport.
func (c *Catalog) ValidateImportCSV(source model.ImportSource, r io.Reader) (model.ImportSource, error) {
	detected, _, _, _, _, _, err := openCSVHeader(r, source)
	return detected, err
}

func (c *Catalog) RunImport(ctx context.Context, userID uint32, source model.ImportSource, r io.Reader, onProgress func(ImportProgress)) (model.ImportJob, error) {
	detected, headers, reader, record, bounded, input, err := openCSVHeader(r, source)
	if err != nil {
		return model.ImportJob{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.ImportJob{}, err
	}
	job, err := c.startImport(userID, detected)
	if err != nil {
		return job, err
	}
	defer c.imports.Delete(job.ID)
	return c.finishImportJob(ctx, job, reader, record, bounded, input, headers, onProgress)
}

// RunImportForJob executes an existing queued (ImportPending) import job from r,
// transitioning it to ImportRunning while processing and persisting its final
// terminal status (ImportCompleted, ImportNeedsReview, or ImportFailed).
func (c *Catalog) RunImportForJob(ctx context.Context, userID, jobID uint32, r io.Reader, onProgress func(ImportProgress)) (model.ImportJob, error) {
	lock := &c.jobs[jobID%uint32(len(c.jobs))]
	lock.Lock()

	if err := ctx.Err(); err != nil {
		lock.Unlock()
		return model.ImportJob{}, err
	}

	c.writeMu.Lock()
	if _, running := c.imports.Load(jobID); running {
		c.writeMu.Unlock()
		lock.Unlock()
		return model.ImportJob{}, store.ErrConflict
	}
	c.imports.Store(jobID, true)
	c.writeMu.Unlock()
	started := false
	defer func() {
		if !started {
			c.imports.Delete(jobID)
		}
	}()

	var job model.ImportJob
	var hasExistingRows bool
	err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
				return false
			}
			return true
		})
		if job.ID == 0 {
			return store.ErrNotFound
		}
		v.ImportRows(jobID, func(model.ImportRow) bool {
			hasExistingRows = true
			return false
		})
		return nil
	})
	if err != nil {
		lock.Unlock()
		return model.ImportJob{}, err
	}
	if (job.Status != model.ImportPending && job.Status != model.ImportRunning) ||
		job.TotalRows > 0 || hasExistingRows {
		lock.Unlock()
		return model.ImportJob{}, store.ErrConflict
	}
	detected, headers, reader, record, bounded, input, err := openCSVHeader(r, job.Source)
	if err != nil {
		job.Status = model.ImportFailed
		job.ErrorText = err.Error()
		job.CompletedAt = c.opts.Now().Unix()
		saved, saveErr := c.st.PutImportJob(userID, job)
		lock.Unlock()
		if saveErr == nil {
			job = saved
		}
		return job, errors.Join(err, saveErr)
	}
	job.Source = detected
	job.Status = model.ImportRunning
	job.ErrorText = ""
	saved, saveErr := c.st.PutImportJob(userID, job)
	if saveErr != nil {
		lock.Unlock()
		return job, saveErr
	}
	job = saved
	started = true
	lock.Unlock()
	defer c.imports.Delete(job.ID)

	return c.finishImportJob(ctx, job, reader, record, bounded, input, headers, onProgress)
}

func (c *Catalog) finishImportJob(ctx context.Context, job model.ImportJob, reader *csv.Reader, record *recordLimitReader, bounded *io.LimitedReader, input *bufio.Reader, headers []string, onProgress func(ImportProgress)) (model.ImportJob, error) {
	columns := headerColumns(headers)
	lookup := context.WithValue(ctx, importLookup{}, true)
	err := c.importRows(lookup, reader, record, bounded, input, columns, &job, onProgress)
	job.CompletedAt = c.opts.Now().Unix()
	switch {
	case err != nil:
		job.Status, job.ErrorText = model.ImportFailed, err.Error()
	case job.NeedsReviewRows != 0:
		job.Status = model.ImportNeedsReview
	default:
		job.Status = model.ImportCompleted
	}
	saved, saveErr := c.st.PutImportJob(job.UserID, job)
	if saveErr == nil {
		job = saved
	}
	return job, errors.Join(err, saveErr)
}

func (c *Catalog) startImport(userID uint32, source model.ImportSource) (model.ImportJob, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	job, err := c.st.PutImportJob(userID, model.ImportJob{UserID: userID, Source: source,
		Status: model.ImportRunning, CreatedAt: c.opts.Now().Unix()})
	if err == nil {
		c.imports.Store(job.ID, true)
	}
	return job, err
}

func readCSV(reader *csv.Reader, record *recordLimitReader, bounded *io.LimitedReader, input *bufio.Reader) ([]string, error) {
	record.remaining = maxCSVRecordBytes
	fields, err := reader.Read()
	if bounded.N == 0 && (input.Buffered() == 0 || err == io.EOF) {
		return nil, errors.New("CSV exceeds 25 MiB")
	}
	if err != nil {
		return nil, err
	}
	if len(fields) > maxCSVColumns {
		return nil, fmt.Errorf("%w: CSV exceeds %d columns", store.ErrInvalid, maxCSVColumns)
	}
	var size int
	for _, field := range fields {
		size += len(field)
	}
	if size > maxCSVRecordBytes {
		return nil, errCSVRecordTooLarge
	}
	return fields, nil
}

type parsedImportRow struct {
	row  model.ImportRow
	data importData
}

type importMatchResult struct {
	work   model.Work
	ed     model.Edition
	status model.ImportRowStatus
	done   bool
}

func (c *Catalog) importRows(ctx context.Context, reader *csv.Reader, record *recordLimitReader, bounded *io.LimitedReader, input *bufio.Reader,
	columns map[string]int, job *model.ImportJob, onProgress func(ImportProgress)) error {
	var (
		items      []parsedImportRow
		buf        = make([]model.ImportRow, 0, importParseBatchMaxRows)
		bufItems   = make([]parsedImportRow, 0, importParseBatchMaxRows)
		bufBytes   = uint64(binary.MaxVarintLen64)
		parsedRows uint32
	)
	flushBuf := func() error {
		if len(buf) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.st.PutImportRows(job.UserID, buf); err != nil {
			return err
		}
		job.TotalRows += uint32(len(buf))
		items = append(items, bufItems...)
		buf = buf[:0]
		bufItems = bufItems[:0]
		bufBytes = uint64(binary.MaxVarintLen64)
		return nil
	}
	finishErr := func(err error) error {
		if recountErr := c.recountImportJob(job.UserID, job); recountErr != nil {
			return errors.Join(err, recountErr)
		}
		return err
	}

	for {
		if err := ctx.Err(); err != nil {
			return finishErr(err)
		}
		fields, err := readCSV(reader, record, bounded, input)
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() == nil {
				if flushErr := flushBuf(); flushErr != nil {
					err = errors.Join(err, flushErr)
				}
			}
			return finishErr(err)
		}
		if parsedRows >= maxImportRows {
			limitErr := errTooManyImportRows
			if ctx.Err() == nil {
				if flushErr := flushBuf(); flushErr != nil {
					limitErr = errors.Join(limitErr, flushErr)
				}
			}
			return finishErr(limitErr)
		}
		get := func(name string) string {
			if i, ok := columns[name]; ok && i < len(fields) {
				return strings.TrimSpace(fields[i])
			}
			return ""
		}
		data := normalizeImport(job.Source, get)
		raw, err := json.Marshal(data)
		if err != nil {
			if ctx.Err() == nil {
				if flushErr := flushBuf(); flushErr != nil {
					err = errors.Join(err, flushErr)
				}
			}
			return finishErr(err)
		}
		parsedRows++
		row := model.ImportRow{JobID: job.ID, UserID: job.UserID, RowIndex: parsedRows,
			RawTitle: data.Work.Title, RawAuthor: strings.Join(data.Work.Authors, ", "),
			RawISBN: data.RawISBN, RawFormat: data.RawFormat, RawStatus: data.RawStatus, RawJSON: string(raw)}
		rowBytes := store.EstimateImportRowWALBytes(row)
		if uint64(binary.MaxVarintLen64)+rowBytes > store.ImportBatchMaxPayload {
			rowErr := fmt.Errorf("import row %d exceeds WAL batch payload limit (%d bytes): %w",
				row.RowIndex, rowBytes, store.ErrInvalid)
			if ctx.Err() == nil {
				if flushErr := flushBuf(); flushErr != nil {
					rowErr = errors.Join(rowErr, flushErr)
				}
			}
			return finishErr(rowErr)
		}
		if len(buf) > 0 && (len(buf) >= importParseBatchMaxRows || bufBytes+rowBytes > importParseBatchMaxBytes) {
			if err := flushBuf(); err != nil {
				return finishErr(err)
			}
		}
		buf = append(buf, row)
		bufItems = append(bufItems, parsedImportRow{row: row, data: data})
		bufBytes += rowBytes
		if len(buf) >= importParseBatchMaxRows || bufBytes >= importParseBatchMaxBytes {
			if err := flushBuf(); err != nil {
				return finishErr(err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return finishErr(err)
	}
	if err := flushBuf(); err != nil {
		return finishErr(err)
	}
	if err := c.processImportItems(ctx, job, items, false, onProgress); err != nil {
		return finishErr(err)
	}
	return nil
}

func (c *Catalog) processImportItems(ctx context.Context, job *model.ImportJob, items []parsedImportRow, rematch bool, onProgress func(ImportProgress)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	type indexedItem struct {
		idx  int
		item parsedImportRow
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]importMatchResult, len(items))
	nextCommit := 0
	committing := false
	var mu sync.Mutex
	var firstErr error
	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	// Track live resolution progress independently from contiguous-prefix WAL
	// commits so the UI sees total rows immediately and updates monotonically
	// as each row finishes resolution (Step A, Step A2, or Step C).
	progressJob := *job
	if !rematch && progressJob.TotalRows == 0 {
		progressJob.TotalRows = uint32(len(items))
	}
	var progressMu sync.Mutex
	reportResolved := func(item parsedImportRow, status model.ImportRowStatus) {
		if onProgress == nil {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		if rematch {
			if item.row.Status != model.ImportRowMatched && item.row.Status != model.ImportRowSkipped && progressJob.NeedsReviewRows > 0 {
				progressJob.NeedsReviewRows--
			}
		}
		countImportRow(&progressJob, status)
		onProgress(ImportProgress{
			ImportJob: progressJob,
			RowIndex:  item.row.RowIndex,
			RowStatus: status,
		})
	}

	// Emit initial progress right after CSV parse finishes so the UI shows
	// TotalRows immediately even when row #1 misses L1/L2 and blocks remotely.
	if !rematch && onProgress != nil {
		progressMu.Lock()
		initProgress := ImportProgress{ImportJob: progressJob}
		onProgress(initProgress)
		progressMu.Unlock()
	}

	// Shared chunk-commit helper for both the local contiguous prefix and the
	// concurrent remote-result drain. Commits contiguous ready items in
	// ascending CSV order via CommitImportedChunk and advances job counters
	// strictly after each chunk succeeds.
	drainReady := func() error {
		mu.Lock()
		if committing {
			mu.Unlock()
			return nil
		}
		committing = true
		mu.Unlock()
		released := false
		defer func() {
			if !released {
				mu.Lock()
				committing = false
				mu.Unlock()
			}
		}()

		for {
			var (
				start        int
				batchLen     int
				commits      []service.ImportedRowCommit
				statuses     []model.ImportRowStatus
				prevStatuses []model.ImportRowStatus
				retErr       error
				hasBatch     bool
			)
			mu.Lock()
			if nextCommit < len(items) && results[nextCommit].done && firstErr == nil {
				if err := workerCtx.Err(); err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					retErr = firstErr
				} else {
					start = nextCommit
					end := start
					for end < len(items) && results[end].done && end-start < importCommitMaxItems {
						end++
					}
					batchLen = end - start
					commits = make([]service.ImportedRowCommit, batchLen)
					statuses = make([]model.ImportRowStatus, batchLen)
					prevStatuses = make([]model.ImportRowStatus, batchLen)
					for i := range batchLen {
						idx := start + i
						res := results[idx]
						item := items[idx]
						commits[i] = buildImportedRowCommit(job.UserID, item, res)
						statuses[i] = res.status
						prevStatuses[i] = item.row.Status
					}
					hasBatch = true
				}
			} else {
				retErr = firstErr
			}
			if !hasBatch {
				committing = false
				released = true
			}
			mu.Unlock()

			if !hasBatch {
				return retErr
			}

			committed, err := c.svc.CommitImportedChunk(workerCtx, job.UserID, commits)

			mu.Lock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				retErr = firstErr
			} else if committed <= 0 || committed > batchLen {
				countErr := fmt.Errorf("unexpected import chunk commit count %d for %d items", committed, batchLen)
				if firstErr == nil {
					firstErr = countErr
					cancel()
				}
				retErr = firstErr
			} else {
				for i := range committed {
					if rematch {
						if prevStatuses[i] != model.ImportRowMatched && prevStatuses[i] != model.ImportRowSkipped && job.NeedsReviewRows > 0 {
							job.NeedsReviewRows--
						}
					}
					countImportRow(job, statuses[i])
				}
				nextCommit = start + committed
			}
			if retErr != nil {
				committing = false
				released = true
			}
			mu.Unlock()

			if retErr != nil {
				return retErr
			}
		}
	}

	// Step A: Fast L1 local pass (zero network calls).
	var l2Pending []indexedItem
	for i, item := range items {
		if err := workerCtx.Err(); err != nil {
			return err
		}
		if w, ed, status, ok := c.matchLocalImport(item.data); ok {
			results[i] = importMatchResult{work: w, ed: ed, status: status, done: true}
			reportResolved(item, status)
			continue
		}
		l2Pending = append(l2Pending, indexedItem{idx: i, item: item})
	}

	// Step A2: Fast L2 olarchive pass (local NVMe, runs even when DisableRemote is true).
	var unresolved []indexedItem
	var primaryISBNs []string
	seenPrimary := make(map[string]bool)
	for _, entry := range l2Pending {
		if err := workerCtx.Err(); err != nil {
			return err
		}
		if c.opts.OLArchive != nil {
			w, ed, status, ok, err := c.matchArchiveImport(workerCtx, entry.item.data)
			if err != nil {
				return err
			}
			if ok {
				results[entry.idx] = importMatchResult{work: w, ed: ed, status: status, done: true}
				reportResolved(entry.item, status)
				continue
			}
		}
		if c.opts.DisableRemote {
			results[entry.idx] = importMatchResult{status: model.ImportRowUnmatched, done: true}
			reportResolved(entry.item, model.ImportRowUnmatched)
			continue
		}
		unresolved = append(unresolved, entry)
		if isbn := first(entry.item.data.Edition.ISBN13, entry.item.data.Edition.ISBN10); isbn != "" && !seenPrimary[isbn] {
			seenPrimary[isbn] = true
			primaryISBNs = append(primaryISBNs, isbn)
		}
	}

	// Commit any contiguous leading locally-resolved rows immediately via the shared chunk drainer.
	if err := drainReady(); err != nil {
		return err
	}
	if len(unresolved) == 0 {
		return workerCtx.Err()
	}

	// Step B: Batch ISBN prefetch via /api/books when there are 2+ unique ISBNs.
	var prefetched map[string]olBook
	if !c.opts.DisableRemote && len(primaryISBNs) >= 2 {
		var err error
		prefetched, err = c.batchFetchISBNs(workerCtx, primaryISBNs)
		if err != nil {
			return err
		}
	}

	// Step C: Concurrent remote workers with deterministic ascending-index batched commits.
	jobsCh := make(chan indexedItem)

	workerCount := min(importWorkers, len(unresolved))
	var wg sync.WaitGroup
	for range workerCount {
		wg.Go(func() {
			for workItem := range jobsCh {
				if workerCtx.Err() != nil {
					setErr(workerCtx.Err())
					continue
				}
				work, ed, status, err := c.matchRemoteImport(workerCtx, workItem.item.data, prefetched)
				if err != nil {
					setErr(err)
					continue
				}
				mu.Lock()
				results[workItem.idx] = importMatchResult{work: work, ed: ed, status: status, done: true}
				mu.Unlock()
				reportResolved(workItem.item, status)
				_ = drainReady()
			}
		})
	}

feed:
	for _, item := range unresolved {
		select {
		case <-workerCtx.Done():
			break feed
		case jobsCh <- item:
		}
	}
	close(jobsCh)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := workerCtx.Err(); err != nil {
		return err
	}
	if err := drainReady(); err != nil {
		return err
	}
	return workerCtx.Err()
}

func (c *Catalog) recountImportJob(userID uint32, job *model.ImportJob) error {
	job.TotalRows, job.MatchedRows, job.NeedsReviewRows, job.SkippedRows = 0, 0, 0, 0
	return c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportRows(job.ID, func(r model.ImportRow) bool {
			job.TotalRows++
			countImportRow(job, r.Status)
			return true
		})
		return nil
	})
}

func fallbackImportData(row model.ImportRow) importData {
	var data importData
	data.Work.Title = model.NormalizeWhitespace(row.RawTitle)
	if row.RawAuthor != "" {
		data.Work.Authors = cleanStrings(strings.Split(row.RawAuthor, ","))
	}
	data.RawISBN = model.CleanISBN(row.RawISBN)
	setImportISBN(&data.Edition, data.RawISBN)
	data.Edition.Title = data.Work.Title
	data.RawFormat = row.RawFormat
	data.Edition.Format = bookFormat(row.RawFormat)
	data.Edition.Abridged = detectAbridgedMetadata(row.RawFormat)
	data.RawStatus = row.RawStatus
	data.Reading.Book.Status = importStatus(row.RawStatus)
	return data
}

// ReRunImportReview re-runs the smart matcher across all unresolved rows
// (unmatched, ambiguous, or pending) in an existing stored import job using
// concurrent Open Library workers.
func (c *Catalog) ReRunImportReview(ctx context.Context, userID, jobID uint32, onProgress func(ImportProgress)) (model.ImportJob, error) {
	lock := &c.jobs[jobID%uint32(len(c.jobs))]
	lock.Lock()
	defer lock.Unlock()

	if err := ctx.Err(); err != nil {
		return model.ImportJob{}, err
	}
	c.writeMu.Lock()
	if _, running := c.imports.Load(jobID); running {
		c.writeMu.Unlock()
		return model.ImportJob{}, store.ErrConflict
	}
	c.imports.Store(jobID, true)
	c.writeMu.Unlock()
	defer c.imports.Delete(jobID)

	var job model.ImportJob
	var items []parsedImportRow
	err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
				return false
			}
			return true
		})
		if job.ID == 0 {
			return store.ErrNotFound
		}
		v.ImportRows(jobID, func(r model.ImportRow) bool {
			if r.Status != model.ImportRowUnmatched && r.Status != model.ImportRowAmbiguous && r.Status != model.ImportRowPending {
				return true
			}
			var data importData
			if r.RawJSON == "" || json.Unmarshal([]byte(r.RawJSON), &data) != nil {
				data = fallbackImportData(r)
			}
			items = append(items, parsedImportRow{row: r, data: data})
			return true
		})
		return nil
	})
	if err != nil {
		return model.ImportJob{}, err
	}
	if job.Status == model.ImportFailed || job.Status == model.ImportCompleted {
		return model.ImportJob{}, store.ErrConflict
	}
	job.Status = model.ImportRunning
	job.ErrorText = ""
	if saved, saveErr := c.st.PutImportJob(userID, job); saveErr == nil {
		job = saved
	} else {
		return model.ImportJob{}, saveErr
	}

	lookupCtx := context.WithValue(ctx, importLookup{}, true)
	runErr := c.processImportItems(lookupCtx, &job, items, true, onProgress)

	recountErr := c.recountImportJob(userID, &job)
	switch {
	case runErr != nil:
		job.Status = model.ImportFailed
		job.ErrorText = runErr.Error()
		job.CompletedAt = c.opts.Now().Unix()
	case job.NeedsReviewRows == 0:
		job.Status = model.ImportCompleted
		job.CompletedAt = c.opts.Now().Unix()
	default:
		job.Status = model.ImportNeedsReview
	}
	saved, saveErr := c.st.PutImportJob(userID, job)
	if saveErr == nil {
		job = saved
	}
	return job, errors.Join(runErr, recountErr, saveErr)
}

func countImportRow(job *model.ImportJob, status model.ImportRowStatus) {
	switch status {
	case model.ImportRowMatched:
		job.MatchedRows++
	case model.ImportRowSkipped:
		job.SkippedRows++
	default:
		job.NeedsReviewRows++
	}
}

func (c *Catalog) importIdentifier(ed model.Edition) (model.Edition, bool) {
	for _, isbn := range []string{ed.ISBN13, ed.ISBN10} {
		if isbn != "" {
			if match, ok := c.localISBN(isbn); ok {
				return match, true
			}
		}
	}
	if ed.ASIN != "" {
		if match, ok := c.st.FindEditionByASIN(ed.ASIN); ok {
			return match, true
		}
	}
	if ed.GoodreadsID != "" {
		return c.st.FindEditionByGoodreadsID(ed.GoodreadsID)
	}
	return model.Edition{}, false
}

func isSoleAuthor(authors, targetAuthors []string) bool {
	return len(targetAuthors) == 1 && len(authors) == 1 && authorPairMatch(authors[0], targetAuthors[0])
}

func sortHitsByEditionCount(hits []SearchHit, targetAuthors []string) {
	slices.SortStableFunc(hits, func(a, b SearchHit) int {
		if c := cmp.Compare(b.EditionCount, a.EditionCount); c != 0 {
			return c
		}
		aSole, bSole := isSoleAuthor(a.Work.Authors, targetAuthors), isSoleAuthor(b.Work.Authors, targetAuthors)
		switch {
		case aSole && !bSole:
			return -1
		case !aSole && bSole:
			return 1
		}
		aHasEd, bHasEd := a.Edition.OpenLibraryKey != "", b.Edition.OpenLibraryKey != ""
		switch {
		case aHasEd && !bHasEd:
			return -1
		case !aHasEd && bHasEd:
			return 1
		default:
			return 0
		}
	})
}

func resolveCandidateGroup(group []SearchHit, targetAuthors []string) (SearchHit, bool, bool) {
	if len(group) == 0 {
		return SearchHit{}, false, false
	}
	if len(group) == 1 {
		return group[0], true, false
	}
	sortHitsByEditionCount(group, targetAuthors)
	best, second := group[0], group[1]
	if best.EditionCount > 0 {
		if best.EditionCount >= 2*second.EditionCount {
			return best, true, false
		}
		if foldMatch(best.Work.Title) == foldMatch(second.Work.Title) && authorsMatch(best.Work.Authors, second.Work.Authors) {
			return best, true, false
		}
	}
	return SearchHit{}, false, true
}

func narrowAuthorHits(hits []SearchHit, targetAuthors []string) []SearchHit {
	if len(hits) <= 1 || len(targetAuthors) == 0 {
		return hits
	}
	var primary []SearchHit
	for _, h := range hits {
		if len(h.Work.Authors) > 0 && authorsMatch(h.Work.Authors[:1], targetAuthors) {
			primary = append(primary, h)
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return hits
}

func pickCanonicalHit(hits []SearchHit, targetTitle string, targetAuthors []string) (SearchHit, bool) {
	// Deduplicate by work key, keeping highest edition count / edition key.
	seen := make(map[string]int, len(hits))
	dedup := make([]SearchHit, 0, len(hits))
	for _, h := range hits {
		if h.Work.Key == "" {
			continue
		}
		if idx, ok := seen[h.Work.Key]; ok {
			if h.EditionCount > dedup[idx].EditionCount ||
				(dedup[idx].Edition.OpenLibraryKey == "" && h.Edition.OpenLibraryKey != "") {
				dedup[idx] = h
			}
			continue
		}
		seen[h.Work.Key] = len(dedup)
		dedup = append(dedup, h)
	}

	var authorHits []SearchHit
	for _, cand := range dedup {
		if authorsMatch(cand.Work.Authors, targetAuthors) {
			authorHits = append(authorHits, cand)
		}
	}
	if len(authorHits) == 0 {
		return SearchHit{}, false
	}

	// Drop derivative/adaptation hits whenever at least one non-derivative
	// author hit exists (unless the imported title itself looks derivative).
	if !isDerivativeTitle(targetTitle) {
		var nonDeriv []SearchHit
		for _, cand := range authorHits {
			if !isDerivativeTitle(cand.Work.Title) {
				nonDeriv = append(nonDeriv, cand)
			}
		}
		if len(nonDeriv) > 0 {
			authorHits = nonDeriv
		}
	}

	foldedFull := foldMatch(targetTitle)
	foldedMain := foldMatch(mainTitle(cleanSearchTitle(targetTitle)))
	var altFolded []string
	for _, alt := range alternateTitles(targetTitle) {
		if fa := foldMatch(alt); fa != "" {
			altFolded = append(altFolded, fa)
		}
	}
	matchCandidateTitle := func(t string) (exact, main bool) {
		if t == "" {
			return false, false
		}
		candFull := foldMatch(t)
		candMain := foldMatch(mainTitle(t))
		if foldedFull != "" && candFull == foldedFull {
			return true, false
		}
		if foldedMain != "" && (candMain == foldedMain || candFull == foldedMain || (foldedFull != "" && candMain == foldedFull)) {
			return false, true
		}
		for _, fa := range altFolded {
			if candFull == fa || candMain == fa {
				return false, true
			}
		}
		return false, false
	}
	var exactHits, mainHits []SearchHit
	for _, cand := range authorHits {
		isExact, isMain := matchCandidateTitle(cand.Work.Title)
		if !isExact && cand.Edition.Title != "" && cand.Edition.Title != cand.Work.Title {
			edExact, edMain := matchCandidateTitle(cand.Edition.Title)
			if edExact {
				isExact = true
			} else if edMain {
				isMain = true
			}
		}
		if isExact {
			exactHits = append(exactHits, cand)
		} else if isMain {
			mainHits = append(mainHits, cand)
		}
	}

	sortHitsByEditionCount(authorHits, targetAuthors)
	top := authorHits[0]

	titleGroup := exactHits
	if len(titleGroup) == 0 {
		titleGroup = mainHits
	}
	if len(titleGroup) > 0 {
		titleGroup = narrowAuthorHits(titleGroup, targetAuthors)
		hit, _, amb := resolveCandidateGroup(titleGroup, targetAuthors)
		return hit, amb
	}
	// Translated classics fallback (e.g., "The Count of Monte Cristo" -> "Le Comte de Monte-Cristo").
	if top.EditionCount >= 5 && (len(authorHits) == 1 || top.EditionCount >= 3*authorHits[1].EditionCount) {
		return top, false
	}
	return SearchHit{}, false
}

func hasEditionIdentifier(ed model.Edition) bool {
	return ed.ISBN13 != "" || ed.ISBN10 != "" || ed.ASIN != ""
}

func (c *Catalog) archiveEditionCount(workKey string) (int, bool) {
	if c.opts.OLArchive == nil {
		return 0, false
	}
	key := model.NormalizeOLWorkKey(workKey)
	if key == "" {
		return 0, false
	}
	num, ok := olarchive.ParseOLWorkNum(key)
	if !ok {
		return 0, false
	}
	rec, found, err := c.opts.OLArchive.LookupWork(num)
	if err != nil || !found {
		return 0, false
	}
	return len(rec.Editions), true
}

func (c *Catalog) matchLocalTitleAuthor(data importData) (model.Work, model.ImportRowStatus, bool) {
	foldedFull := foldMatch(data.Work.Title)
	foldedMain := foldMatch(mainTitle(data.Work.Title))
	if foldedFull == "" {
		return model.Work{}, 0, false
	}
	matchTitle := func(t string) (exact, main bool) {
		wf := foldMatch(t)
		wm := foldMatch(mainTitle(t))
		if wf == foldedFull {
			return true, false
		}
		if foldedMain != "" && (wm == foldedMain || wf == foldedMain || wm == foldedFull) {
			return false, true
		}
		return false, false
	}
	// Step 1: Exact vs main-title bucketing (treating Work.Title and Edition.Title
	// exact matches equally so English-titled duplicate stubs do not preempt
	// translated canonical works before dominance comparison).
	var exactLocal, mainLocal []model.Work
	for _, w := range c.st.FindWorksByIdentity(data.Work.Title, data.Work.Authors, 0) {
		if len(data.Work.Authors) > 0 && !authorsMatch(w.Authors, data.Work.Authors) {
			continue
		}
		isExact, isMain := matchTitle(w.Title)
		if !isExact {
			for _, ed := range c.st.ListEditions(w.ID) {
				if ed.Title == "" {
					continue
				}
				edExact, edMain := matchTitle(ed.Title)
				if edExact {
					isExact = true
					break
				}
				if edMain {
					isMain = true
				}
			}
		}
		if isExact {
			exactLocal = append(exactLocal, w)
		} else if isMain {
			mainLocal = append(mainLocal, w)
		}
	}
	matched := exactLocal
	if len(matched) == 0 {
		matched = mainLocal
	}
	if len(matched) == 0 {
		return model.Work{}, 0, false
	}

	// Step 2: Drop derivative/adaptation works when >=1 non-derivative remains
	// (unless the raw CSV title itself looks derivative).
	if len(matched) > 1 && !isDerivativeTitle(data.Work.Title) {
		var nonDeriv []model.Work
		for _, w := range matched {
			if !isDerivativeTitle(w.Title) {
				nonDeriv = append(nonDeriv, w)
			}
		}
		if len(nonDeriv) > 0 {
			matched = nonDeriv
		}
	}

	// Step 3: Filter to primary-author matches (w.Authors[0]) so secondary
	// co-author adaptations/study guides are excluded while keeping canonical
	// [Author, Translator] works alongside sole-author duplicates.
	if len(matched) > 1 && len(data.Work.Authors) > 0 {
		var primary []model.Work
		for _, w := range matched {
			if len(w.Authors) > 0 && authorsMatch(w.Authors[:1], data.Work.Authors) {
				primary = append(primary, w)
			}
		}
		if len(primary) > 0 {
			matched = primary
		}
	}

	if len(matched) == 1 {
		return matched[0], model.ImportRowMatched, true
	}

	// Never use popularity or edition-count dominance to auto-pick among
	// colliding titles when the CSV row has no corroborating author identity.
	if len(data.Work.Authors) == 0 {
		return model.Work{}, model.ImportRowAmbiguous, true
	}

	// Step 4: Canonical dominance and exact-duplicate canonicalization across
	// duplicate/sibling works. Require full normalized primary-author equality
	// (not first-initial matching) so distinct authors like John Smith and
	// Jane Smith never collapse into a single canonical work.
	targetPrimary := foldMatch(data.Work.Authors[0])
	allExactDuplicates := targetPrimary != ""
	for _, w := range matched {
		if foldMatch(w.Title) != foldedFull || len(w.Authors) == 0 || foldMatch(w.Authors[0]) != targetPrimary {
			allExactDuplicates = false
			break
		}
	}

	if c.opts.OLArchive != nil {
		bestIdx := -1
		bestEd, secondEd := 0, 0
		for i, w := range matched {
			edCount, _ := c.archiveEditionCount(w.Key)
			if bestIdx < 0 || edCount > bestEd {
				if bestIdx >= 0 {
					secondEd = bestEd
				}
				bestEd = edCount
				bestIdx = i
			} else if edCount > secondEd {
				secondEd = edCount
			}
		}
		if bestIdx >= 0 && bestEd >= 5 && (bestEd >= 2*secondEd || (allExactDuplicates && bestEd > secondEd)) {
			return matched[bestIdx], model.ImportRowMatched, true
		}
	}

	bestIdx := -1
	var bestPop, secondPop uint64
	for i, w := range matched {
		pop := uint64(w.SeedPopularity)
		if bestIdx < 0 || pop > bestPop {
			if bestIdx >= 0 {
				secondPop = bestPop
			}
			bestPop = pop
			bestIdx = i
		} else if pop > secondPop {
			secondPop = pop
		}
	}
	if bestIdx >= 0 {
		if bestPop >= 50 && (bestPop >= 3*secondPop || bestPop >= secondPop+5000) {
			return matched[bestIdx], model.ImportRowMatched, true
		}
		if allExactDuplicates && bestPop >= 1000 && bestPop > secondPop {
			return matched[bestIdx], model.ImportRowMatched, true
		}
	}
	return model.Work{}, model.ImportRowAmbiguous, true
}

// FindLocalReviewCandidates returns up to limit deduplicated local catalog
// works for an unresolved import row, anchoring on author when available and
// ordering non-derivative canonical works ahead of adaptations.
func (c *Catalog) FindLocalReviewCandidates(rawTitle, rawAuthor string, limit int) []model.Work {
	limit = searchLimit(limit, 5)
	rawTitle = model.NormalizeWhitespace(rawTitle)
	rawAuthor = model.NormalizeWhitespace(rawAuthor)
	if rawTitle == "" {
		return nil
	}

	cleaned := cleanSearchTitle(rawTitle)
	main := mainTitle(cleaned)
	if main == "" {
		main = cleaned
	}
	alts := alternateTitles(rawTitle)
	authors := cleanStrings(strings.Split(rawAuthor, ","))
	var primaryAuthor string
	if len(authors) > 0 {
		primaryAuthor = authors[0]
	}

	seen := make(map[uint32]bool)
	var collected []model.Work
	add := func(works []model.Work) {
		for _, w := range works {
			if w.ID == 0 || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			collected = append(collected, w)
		}
	}

	// Author-anchored queries first.
	add(c.st.FindWorksByIdentity(cleaned, authors, 20))
	if foldMatch(cleaned) != foldMatch(rawTitle) {
		add(c.st.FindWorksByIdentity(rawTitle, authors, 20))
	}
	if primaryAuthor != "" {
		add(c.st.SearchWorks(model.NormalizeWhitespace(main+" "+primaryAuthor), 10))
		for _, alt := range alts {
			add(c.st.FindWorksByIdentity(alt, authors, 10))
			add(c.st.SearchWorks(model.NormalizeWhitespace(alt+" "+primaryAuthor), 10))
		}
	} else {
		for _, alt := range alts {
			add(c.st.FindWorksByIdentity(alt, nil, 10))
			add(c.st.SearchWorks(alt, 10))
		}
	}

	// Fall back to title-only search only when fewer than limit hits were found.
	if len(collected) < limit {
		add(c.st.SearchWorks(main, 20))
		if len(collected) < limit {
			for _, alt := range alts {
				add(c.st.SearchWorks(alt, 10))
			}
		}
	}

	// When an author is present and >=1 candidate matches that author, drop
	// non-author matches completely so unrelated titles cannot crowd out review.
	if len(authors) > 0 {
		var authorMatched []model.Work
		for _, w := range collected {
			if authorsMatch(w.Authors, authors) {
				authorMatched = append(authorMatched, w)
			}
		}
		if len(authorMatched) > 0 {
			collected = authorMatched
		}
	}

	rawIsDeriv := isDerivativeTitle(rawTitle)
	foldedRaw := foldMatch(rawTitle)
	foldedClean := foldMatch(cleaned)
	foldedMain := foldMatch(main)
	titleRankOf := func(t string) int {
		if t == "" {
			return 2
		}
		tf := foldMatch(t)
		if tf == "" {
			return 2
		}
		if (foldedRaw != "" && tf == foldedRaw) || (foldedClean != "" && tf == foldedClean) {
			return 0
		}
		tm := foldMatch(mainTitle(t))
		if foldedMain != "" && (tm == foldedMain || tf == foldedMain || (foldedRaw != "" && tm == foldedRaw) || (foldedClean != "" && tm == foldedClean)) {
			return 1
		}
		return 2
	}
	workTitleRank := make(map[uint32]int, len(collected))
	for _, w := range collected {
		r := titleRankOf(w.Title)
		if r > 0 {
			for _, ed := range c.st.ListEditions(w.ID) {
				if ed.Title == "" {
					continue
				}
				if er := titleRankOf(ed.Title); er < r {
					r = er
					if r == 0 {
						break
					}
				}
			}
		}
		workTitleRank[w.ID] = r
	}
	authorRank := func(w model.Work) int {
		if len(authors) == 0 {
			return 0
		}
		if len(authors) == 1 && len(w.Authors) == 1 && authorPairMatch(w.Authors[0], authors[0]) {
			return 0
		}
		if len(w.Authors) > 0 && authorsMatch(w.Authors[:1], authors) {
			return 1
		}
		if authorsMatch(w.Authors, authors) {
			return 2
		}
		return 3
	}
	slices.SortStableFunc(collected, func(a, b model.Work) int {
		if !rawIsDeriv {
			aDeriv, bDeriv := isDerivativeTitle(a.Title), isDerivativeTitle(b.Title)
			if aDeriv != bDeriv {
				if !aDeriv {
					return -1
				}
				return 1
			}
		}
		if c := cmp.Compare(workTitleRank[a.ID], workTitleRank[b.ID]); c != 0 {
			return c
		}
		if c := cmp.Compare(authorRank(a), authorRank(b)); c != 0 {
			return c
		}
		return cmp.Compare(b.SeedPopularity, a.SeedPopularity)
	})

	if len(collected) > limit {
		collected = collected[:limit]
	}
	return collected
}

func (c *Catalog) matchLocalImport(data importData) (model.Work, model.Edition, model.ImportRowStatus, bool) {
	if ed, ok := c.importIdentifier(data.Edition); ok {
		w, _ := c.st.GetWork(ed.WorkID)
		return w, ed, model.ImportRowMatched, true
	}
	// Never silently fall through to a title/author match when a row carries
	// a valid ISBN or ASIN that did not match any local edition.
	if hasEditionIdentifier(data.Edition) {
		return model.Work{}, model.Edition{}, 0, false
	}
	if local, status, ok := c.matchLocalTitleAuthor(data); ok {
		if status != model.ImportRowMatched {
			return model.Work{}, model.Edition{}, status, true
		}
		return local, c.pickMatchingFormatEdition(local.ID, data.Edition.Format), model.ImportRowMatched, true
	}
	return model.Work{}, model.Edition{}, 0, false
}

// pickArchiveColdHit selects a cold-index archive work ONLY when author identity
// AND an exact or main-title match (on the work title or one of its edition titles)
// are verified. Unlike remote pickCanonicalHit, it never falls back to author-only
// matching so partial-series or sequel titles (e.g. "Dune" vs "Dune Messiah") cannot
// silently auto-match.
func pickArchiveColdHit(recs []olarchive.WorkRecord, targetTitle string, targetAuthors []string) (olarchive.WorkRecord, bool) {
	foldedFull := foldMatch(targetTitle)
	foldedMain := foldMatch(mainTitle(targetTitle))
	if foldedFull == "" || len(targetAuthors) == 0 {
		return olarchive.WorkRecord{}, false
	}
	matchTitle := func(t string) (exact, main bool) {
		wf := foldMatch(t)
		wm := foldMatch(mainTitle(t))
		if wf == foldedFull {
			return true, false
		}
		if foldedMain != "" && (wm == foldedMain || wf == foldedMain || wm == foldedFull) {
			return false, true
		}
		return false, false
	}
	seen := make(map[uint32]bool, len(recs))
	var exactHits, mainHits []olarchive.WorkRecord
	for _, rec := range recs {
		if rec.OLWorkNum == 0 || seen[rec.OLWorkNum] {
			continue
		}
		seen[rec.OLWorkNum] = true
		if !authorsMatch(rec.Authors, targetAuthors) {
			continue
		}
		isExact, isMain := matchTitle(rec.Title)
		if !isExact {
			for _, ed := range rec.Editions {
				if ed.Title == "" {
					continue
				}
				edExact, edMain := matchTitle(ed.Title)
				if edExact {
					isExact = true
					break
				}
				if edMain {
					isMain = true
				}
			}
		}
		if isExact {
			exactHits = append(exactHits, rec)
		} else if isMain {
			mainHits = append(mainHits, rec)
		}
	}
	group := exactHits
	if len(group) == 0 {
		group = mainHits
	}
	if len(group) == 0 {
		return olarchive.WorkRecord{}, false
	}
	if len(group) > 1 && !isDerivativeTitle(targetTitle) {
		var nonDeriv []olarchive.WorkRecord
		for _, rec := range group {
			if !isDerivativeTitle(rec.Title) {
				nonDeriv = append(nonDeriv, rec)
			}
		}
		if len(nonDeriv) > 0 {
			group = nonDeriv
		}
	}
	if len(group) > 1 && len(targetAuthors) > 0 {
		var primary []olarchive.WorkRecord
		for _, rec := range group {
			if len(rec.Authors) > 0 && authorsMatch(rec.Authors[:1], targetAuthors) {
				primary = append(primary, rec)
			}
		}
		if len(primary) > 0 {
			group = primary
		}
	}
	if len(group) == 1 {
		return group[0], false
	}

	targetPrimary := foldMatch(targetAuthors[0])
	allExactDuplicates := targetPrimary != ""
	for _, rec := range group {
		if foldMatch(rec.Title) != foldedFull || len(rec.Authors) == 0 || foldMatch(rec.Authors[0]) != targetPrimary {
			allExactDuplicates = false
			break
		}
	}

	bestIdx := -1
	bestEd, secondEd := 0, 0
	for i, rec := range group {
		edCount := len(rec.Editions)
		if bestIdx < 0 || edCount > bestEd {
			if bestIdx >= 0 {
				secondEd = bestEd
			}
			bestEd = edCount
			bestIdx = i
		} else if edCount > secondEd {
			secondEd = edCount
		}
	}
	if bestIdx >= 0 && bestEd >= 5 && (bestEd >= 2*secondEd || (allExactDuplicates && bestEd > secondEd)) {
		return group[bestIdx], false
	}

	bestIdx = -1
	var bestPop, secondPop uint64
	for i, rec := range group {
		pop := uint64(rec.SeedPopularity)
		if bestIdx < 0 || pop > bestPop {
			if bestIdx >= 0 {
				secondPop = bestPop
			}
			bestPop = pop
			bestIdx = i
		} else if pop > secondPop {
			secondPop = pop
		}
	}
	if bestIdx >= 0 {
		if bestPop >= 50 && (bestPop >= 3*secondPop || bestPop >= secondPop+5000) {
			return group[bestIdx], false
		}
		if allExactDuplicates && bestPop >= 1000 && bestPop > secondPop {
			return group[bestIdx], false
		}
	}
	return olarchive.WorkRecord{}, true
}

func (c *Catalog) matchArchiveImport(ctx context.Context, data importData) (model.Work, model.Edition, model.ImportRowStatus, bool, error) {
	if c.opts.OLArchive == nil {
		return model.Work{}, model.Edition{}, 0, false, nil
	}
	// Re-check L1 in case an earlier row in Step A2 already materialized this work/edition.
	if w, ed, status, ok := c.matchLocalImport(data); ok {
		return w, ed, status, true, nil
	}
	isbn := first(data.Edition.ISBN13, data.Edition.ISBN10)
	if isbn != "" {
		hit, meta, found, err := c.archiveLookupISBN(isbn)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
			}
			return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
		}
		if !found {
			return model.Work{}, model.Edition{}, 0, false, nil
		}
		w, ed, err := c.persistResolvedBook(ctx, hit, meta, SearchHit{})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
			}
			return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
		}
		return w, ed, model.ImportRowMatched, true, nil
	}
	if data.Edition.OpenLibraryKey != "" || data.Work.Key != "" {
		workKey := model.NormalizeOLWorkKey(data.Work.Key)
		edKey := model.NormalizeOLEditionKey(data.Edition.OpenLibraryKey)
		hit, meta, found, err := c.archiveLookupBook(workKey, edKey, "")
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
			}
			return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
		}
		if found {
			w, ed, err := c.persistResolvedBook(ctx, hit, meta, SearchHit{})
			if err != nil {
				if errors.Is(err, store.ErrConflict) {
					return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
				}
				return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
			}
			return w, ed, model.ImportRowMatched, true, nil
		}
	}
	// Preserve Phase 1 identity invariant: never fall through to title/author
	// matching when a row carries an unresolved ISBN or ASIN.
	if hasEditionIdentifier(data.Edition) {
		return model.Work{}, model.Edition{}, 0, false, nil
	}
	if !c.opts.OLArchive.Header().HasColdIndex() || foldMatch(data.Work.Title) == "" || len(data.Work.Authors) == 0 {
		return model.Work{}, model.Edition{}, 0, false, nil
	}
	queryMain := mainTitle(data.Work.Title)
	recs, err := c.opts.OLArchive.SearchCold(queryMain+" "+data.Work.Authors[0], 20)
	if err != nil {
		return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
	}
	if len(recs) == 0 {
		recs, err = c.opts.OLArchive.SearchCold(queryMain, 20)
		if err != nil {
			return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
		}
	}
	rec, ambiguous := pickArchiveColdHit(recs, data.Work.Title, data.Work.Authors)
	if ambiguous {
		return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
	}
	if rec.OLWorkNum == 0 {
		return model.Work{}, model.Edition{}, 0, false, nil
	}
	// Respect imported format: only attach an archive edition whose format matches
	// data.Edition.Format; otherwise materialize the work alone (EditionID=0).
	if edRec, ok := pickArchiveEditionForFormat(rec, data.Edition.Format); ok {
		hit, meta := c.archiveWorkToHit(rec, edRec.OLEditionNum, "")
		if hit.Work.ID == 0 && hit.Work.Validate() != nil {
			return model.Work{}, model.Edition{}, 0, false, nil
		}
		w, ed, err := c.persistResolvedBook(ctx, hit, meta, SearchHit{})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
			}
			return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
		}
		return w, ed, model.ImportRowMatched, true, nil
	}
	hit, meta := c.archiveWorkToHit(rec, 0, "")
	if hit.Work.ID == 0 && hit.Work.Validate() != nil {
		return model.Work{}, model.Edition{}, 0, false, nil
	}
	w, err := c.persistResolvedWorkOnly(ctx, hit, meta)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true, nil
		}
		return model.Work{}, model.Edition{}, model.ImportRowPending, false, err
	}
	return w, model.Edition{}, model.ImportRowMatched, true, nil
}

func (c *Catalog) matchRemoteImport(ctx context.Context, data importData, prefetched map[string]olBook) (model.Work, model.Edition, model.ImportRowStatus, error) {
	// Re-check local store in case an earlier concurrent row just materialized this work.
	if w, ed, status, ok := c.matchLocalImport(data); ok {
		return w, ed, status, nil
	}
	if c.opts.DisableRemote {
		return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
	}
	timeout := c.opts.importRowTimeout
	if timeout <= 0 {
		timeout = defaultImportRowTimeout
	}
	rowCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	w, ed, status, err := c.matchRemoteImportWithCtx(ctx, rowCtx, data, prefetched)
	if err != nil {
		if ctx.Err() != nil {
			return model.Work{}, model.Edition{}, model.ImportRowPending, ctx.Err()
		}
		if rowCtx.Err() != nil {
			return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
		}
		return model.Work{}, model.Edition{}, model.ImportRowPending, err
	}
	return w, ed, status, nil
}

func hasValidOLWorkLink(works []olKey) bool {
	for _, link := range works {
		if model.NormalizeOLWorkKey(link.Key) != "" {
			return true
		}
	}
	return false
}

func (c *Catalog) matchRemoteImportWithCtx(parentCtx, ctx context.Context, data importData, prefetched map[string]olBook) (model.Work, model.Edition, model.ImportRowStatus, error) {
	isbn := first(data.Edition.ISBN13, data.Edition.ISBN10)
	if isbn != "" {
		var pre *olBook
		preISBN := isbn
		if prefetched != nil {
			if book, ok := prefetched[isbn]; ok {
				pre = &book
			} else if alt := model.AlternateISBN(isbn); alt != "" {
				if book, ok := prefetched[alt]; ok {
					pre = &book
					preISBN = alt
				}
			}
		}
		// Skip prefetched /api/books entries lacking a parent work link so we never
		// persist a keyless stub work in L1 instead of consulting /isbn/<isbn>.json.
		if pre != nil && !hasValidOLWorkLink(pre.Works) {
			pre = nil
			preISBN = isbn
		}
		w, ed, err := c.materializeWith(ctx, "", "", preISBN, SearchHit{}, pre)
		if err == nil {
			if pre != nil && (w.Key == "" || len(w.Authors) == 0) {
				fbHit, fbMeta, fbErr := c.remoteBookWith(ctx, "", "", isbn, nil, nil)
				if fbErr == nil {
					fbW, fbEd, pErr := c.persistResolvedBook(ctx, fbHit, fbMeta, SearchHit{})
					if pErr == nil {
						w, ed = fbW, fbEd
					} else if parentCtx.Err() != nil {
						return model.Work{}, model.Edition{}, model.ImportRowPending, parentCtx.Err()
					} else if !errors.Is(pErr, context.DeadlineExceeded) && !errors.Is(pErr, context.Canceled) && !errors.Is(pErr, store.ErrConflict) {
						return model.Work{}, model.Edition{}, model.ImportRowPending, pErr
					}
				} else if parentCtx.Err() != nil {
					return model.Work{}, model.Edition{}, model.ImportRowPending, parentCtx.Err()
				}
			}
			return w, ed, model.ImportRowMatched, nil
		}
		if ctx.Err() != nil {
			return model.Work{}, model.Edition{}, model.ImportRowPending, ctx.Err()
		}
		if errors.Is(err, store.ErrConflict) {
			return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, nil
		}
		var unavailable remoteBookError
		if !errors.As(err, &unavailable) {
			return model.Work{}, model.Edition{}, model.ImportRowPending, err
		}
		// If a prefetched batch entry was incomplete, fall back once to /isbn/<isbn>.json.
		if pre != nil {
			w, ed, err = c.materializeWith(ctx, "", "", isbn, SearchHit{}, nil)
			if err == nil {
				return w, ed, model.ImportRowMatched, nil
			}
			if ctx.Err() != nil {
				return model.Work{}, model.Edition{}, model.ImportRowPending, ctx.Err()
			}
			if errors.Is(err, store.ErrConflict) {
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, nil
			}
			if !errors.As(err, &unavailable) {
				return model.Work{}, model.Edition{}, model.ImportRowPending, err
			}
		}
	}
	// When an unknown ISBN/ASIN could not be resolved directly (e.g. OL 404 or
	// ASIN-only audiobook), match an existing local work with EditionID=0 so we
	// never attach a conflicting seeded edition. RawJSON stays preserved.
	if hasEditionIdentifier(data.Edition) {
		if local, status, ok := c.matchLocalTitleAuthor(data); ok {
			return local, model.Edition{}, status, nil
		}
	}
	foldedFull := foldMatch(data.Work.Title)
	if foldedFull == "" || len(data.Work.Authors) == 0 {
		return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
	}
	primaryAuthor := data.Work.Authors[0]
	cleanedTitle := cleanSearchTitle(data.Work.Title)
	queryMain := mainTitle(cleanedTitle)
	hits, _ := c.searchStructured(ctx, queryMain, primaryAuthor, 20)
	if len(hits) == 0 && ctx.Err() == nil {
		hits, _ = c.remoteSearch(ctx, cleanedTitle+" "+primaryAuthor, "", 20)
	}
	hit, ambiguous := pickCanonicalHit(hits, data.Work.Title, data.Work.Authors)
	if err := ctx.Err(); err != nil {
		return model.Work{}, model.Edition{}, model.ImportRowPending, err
	}
	if ambiguous {
		return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, nil
	}
	if hit.Work.Key != "" || hit.Edition.OpenLibraryKey != "" {
		if hasEditionIdentifier(data.Edition) {
			w, _, err := c.materialize(ctx, hit.Work.Key, "", "", hit)
			var unavailable remoteBookError
			switch {
			case err == nil:
				return w, model.Edition{}, model.ImportRowMatched, nil
			case ctx.Err() != nil:
				return model.Work{}, model.Edition{}, model.ImportRowPending, ctx.Err()
			case errors.Is(err, store.ErrConflict):
				return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, nil
			case errors.As(err, &unavailable):
				return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
			default:
				return model.Work{}, model.Edition{}, model.ImportRowPending, err
			}
		}
		// Only forward a queried ISBN when the ISBN lookup actually found the edition.
		w, ed, err := c.materialize(ctx, hit.Work.Key, hit.Edition.OpenLibraryKey,
			first(hit.Edition.ISBN13, hit.Edition.ISBN10), hit)
		var unavailable remoteBookError
		switch {
		case err == nil:
			return w, ed, model.ImportRowMatched, nil
		case ctx.Err() != nil:
			return model.Work{}, model.Edition{}, model.ImportRowPending, ctx.Err()
		case errors.Is(err, store.ErrConflict):
			return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, nil
		case errors.As(err, &unavailable):
			return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
		default:
			return model.Work{}, model.Edition{}, model.ImportRowPending, err
		}
	}
	return model.Work{}, model.Edition{}, model.ImportRowUnmatched, nil
}

func (c *Catalog) pickMatchingFormatEdition(workID uint32, format model.Format) model.Edition {
	if format == model.FormatUnknown {
		return model.Edition{}
	}
	for _, ed := range c.st.ListEditions(workID) {
		if ed.Format == format {
			return ed
		}
	}
	return model.Edition{}
}

func (c *Catalog) pickEdition(workID uint32, format model.Format) model.Edition {
	editions := c.st.ListEditions(workID)
	for _, ed := range editions {
		if ed.Format == format {
			return ed
		}
	}
	if len(editions) > 0 {
		return editions[0]
	}
	return model.Edition{}
}

func buildImportedBook(work model.Work, ed model.Edition, data importData) service.ImportedBook {
	in := data.Reading
	in.Book.WorkID, in.Book.EditionID = work.ID, ed.ID
	in.KeepUnresolvedEdition = ed.ID == 0 && hasEditionIdentifier(data.Edition)
	if ed.Format != model.FormatUnknown && data.Edition.Format == model.FormatUnknown && in.Book.OwnedFormats != 0 {
		in.Book.OwnedFormats = ownership(ed.Format)
	}
	return in
}

func buildImportedRowCommit(userID uint32, item parsedImportRow, res importMatchResult) service.ImportedRowCommit {
	row := item.row
	row.UserID = userID
	row.Status, row.ResolvedWorkID, row.ResolvedEditionID = res.status, res.work.ID, res.ed.ID
	if res.status == model.ImportRowMatched && (res.ed.ID != 0 || !hasEditionIdentifier(item.data.Edition)) {
		row.RawJSON = ""
	}
	rc := service.ImportedRowCommit{Row: row}
	if res.work.ID != 0 {
		rc.HasMerge = true
		rc.Merge = buildImportedBook(res.work, res.ed, item.data)
	}
	return rc
}

func (c *Catalog) mergeImport(ctx context.Context, userID uint32, work model.Work, ed model.Edition, data importData) error {
	return c.svc.MergeImportedBook(ctx, userID, buildImportedBook(work, ed, data))
}

func (c *Catalog) ResolveImportRow(ctx context.Context, userID, jobID, rowIndex uint32, action ResolveAction) error {
	lock := &c.jobs[jobID%uint32(len(c.jobs))]
	lock.Lock()
	defer lock.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if action.Kind < ResolvePickWork || action.Kind > ResolveSkip {
		return store.ErrInvalid
	}
	// Wait for any newly created job to register before inspecting its rows.
	c.writeMu.Lock()
	_, running := c.imports.Load(jobID)
	c.writeMu.Unlock()
	var job model.ImportJob
	var row model.ImportRow
	err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
			}
			return job.ID == 0
		})
		if job.ID == 0 {
			return store.ErrNotFound
		}
		v.ImportRows(jobID, func(r model.ImportRow) bool {
			if r.RowIndex == rowIndex {
				row = r
			}
			return row.JobID == 0
		})
		if row.JobID == 0 {
			return store.ErrNotFound
		}
		if running {
			return store.ErrConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	if row.Status != model.ImportRowMatched && row.Status != model.ImportRowSkipped {
		if err := c.resolveRow(ctx, &row, action); err != nil {
			return err
		}
	}
	// Recount from durable rows so a retry repairs a failed final job write.
	job.TotalRows, job.MatchedRows, job.NeedsReviewRows, job.SkippedRows = 0, 0, 0, 0
	if err := c.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportRows(jobID, func(r model.ImportRow) bool {
			job.TotalRows++
			countImportRow(&job, r.Status)
			return true
		})
		return nil
	}); err != nil {
		return err
	}
	if job.Status != model.ImportFailed {
		job.Status = model.ImportNeedsReview
		if job.NeedsReviewRows == 0 {
			job.Status, job.ErrorText = model.ImportCompleted, ""
			job.CompletedAt = c.opts.Now().Unix()
		}
	}
	_, err = c.st.PutImportJob(userID, job)
	return err
}

func (c *Catalog) resolveRow(ctx context.Context, row *model.ImportRow, action ResolveAction) error {
	row.Status = model.ImportRowSkipped
	if action.Kind != ResolveSkip {
		var data importData
		if row.RawJSON == "" || json.Unmarshal([]byte(row.RawJSON), &data) != nil {
			data = fallbackImportData(*row)
		}
		var w model.Work
		var ed model.Edition
		var err error
		switch action.Kind {
		case ResolvePickWork:
			w, ed, err = c.resolvePick(ctx, action, data.Edition.Format)
		case ResolveCreateLocal:
			w, ed, err = c.createLocal(*row, data)
		default:
			return store.ErrInvalid
		}
		if err != nil {
			return err
		}
		if err := c.mergeImport(ctx, row.UserID, w, ed, data); err != nil {
			return err
		}
		row.Status, row.ResolvedWorkID, row.ResolvedEditionID = model.ImportRowMatched, w.ID, ed.ID
	}
	row.RawJSON = ""
	return c.st.PutImportRow(row.UserID, *row)
}

func (c *Catalog) resolvePick(ctx context.Context, action ResolveAction, format model.Format) (model.Work, model.Edition, error) {
	if action.WorkKey != "" || action.EditionKey != "" {
		if action.WorkID != 0 || action.EditionID != 0 {
			return model.Work{}, model.Edition{}, store.ErrInvalid
		}
		return c.MaterializeOpenLibrary(ctx, action.WorkKey, action.EditionKey, "")
	}
	ed, ok := c.st.GetEdition(action.EditionID)
	if action.EditionID != 0 && !ok {
		return model.Work{}, model.Edition{}, store.ErrNotFound
	}
	workID := action.WorkID
	if workID == 0 {
		workID = ed.WorkID
	}
	w, ok := c.st.GetWork(workID)
	if !ok {
		return model.Work{}, model.Edition{}, store.ErrNotFound
	}
	if ed.ID != 0 && ed.WorkID != workID {
		return model.Work{}, model.Edition{}, store.ErrInvalid
	}
	if ed.ID == 0 {
		ed = c.pickEdition(workID, format)
	}
	return w, ed, nil
}

func (c *Catalog) createLocal(row model.ImportRow, data importData) (model.Work, model.Edition, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	key := fmt.Sprintf("import:%d:%d", row.JobID, row.RowIndex)
	w, ok := c.st.FindWorkByKey(key)
	ed := data.Edition
	if match, found := c.importIdentifier(ed); found {
		if ok && match.WorkID == w.ID {
			return w, match, nil
		}
		// Explicitly creating a separate work cannot claim an existing identifier.
		return model.Work{}, model.Edition{}, store.ErrConflict
	}
	if !ok {
		var err error
		w = data.Work
		w.Key = key
		w, err = c.st.PutWork(w)
		if err != nil {
			return w, model.Edition{}, err
		}
	}
	if existing := c.st.ListEditions(w.ID); len(existing) > 0 {
		return w, existing[0], nil
	}
	if len(data.Series) > 0 {
		if err := c.st.PutWorkMeta(model.WorkMeta{WorkID: w.ID, SeriesName: strings.Join(data.Series, "; "),
			SeriesPosition: strings.Join(data.SeriesNumbers, "; ")}); err != nil {
			return w, model.Edition{}, err
		}
	}
	ed.WorkID = w.ID
	ed, err := c.st.PutEdition(ed)
	return w, ed, err
}

func normalizeImport(source model.ImportSource, get func(string) string) importData {
	data := importData{}
	title, authors := get("title"), get("authors")
	var owned bool
	var dateAdded model.Date
	var yearPublished, pageCount string
	var readCount uint32
	if source == model.ImportGoodreadsCSV {
		authors = get("author")
		data.RawISBN = first(model.CleanISBN(get("isbn13")), model.CleanISBN(get("isbn")))
		setImportISBN(&data.Edition, get("isbn"))
		setImportISBN(&data.Edition, get("isbn13"))
		data.Edition.GoodreadsID, data.Edition.Publisher = get("book id"), get("publisher")
		data.RawFormat, data.RawStatus = get("binding"), get("exclusive shelf")
		data.Reading.Book.Rating, _ = model.ParseRating(get("my rating"))
		data.Reading.Text.ReviewText = cleanReview(get("my review"))
		data.Reading.Text.PrivateNotes = get("private notes")
		data.Reading.Book.ReviewHasSpoilers = strings.EqualFold(get("spoiler"), "true")
		dateAdded = importDate(get("date added"))
		yearPublished, pageCount = get("year published"), get("number of pages")
		data.Work.Year = year(get("original publication year"))
		readCount = number(get("read count"))
		owned = number(get("owned copies")) > 0
		rawBookshelves := get("bookshelves")
		data.Reading.Shelves = importShelves(rawBookshelves, true)
		curStatus := importStatus(data.RawStatus)
		if curStatus != model.StatusFinished && curStatus != model.StatusDNF {
			isDNF, isPaused := false, false
			for s := range strings.SplitSeq(rawBookshelves, ",") {
				switch normalized(s) {
				case "dnf", "did-not-finish", "did not finish", "abandoned":
					isDNF = true
				case "paused":
					isPaused = true
				}
			}
			if isDNF {
				data.RawStatus = "dnf"
			} else if isPaused && (curStatus == model.StatusTBR || curStatus == model.StatusReading) {
				data.RawStatus = "paused"
			}
		}
		title, data.Series, data.SeriesNumbers = titleSeries(title)
		end := importDate(get("date read"))
		if end != 0 {
			outcome := model.OutcomeFinished
			if importStatus(data.RawStatus) == model.StatusDNF && readCount == 0 {
				outcome = model.OutcomeDNF
			}
			data.Reading.Reads = append(data.Reading.Reads, model.ReadThrough{Outcome: outcome, EndedDate: end})
		}
	} else {
		data.RawISBN = model.CleanISBN(get("isbn/uid"))
		setImportISBN(&data.Edition, data.RawISBN)
		data.Edition.ASIN = asin(data.RawISBN)
		data.Edition.Contributors = importContributors(get("contributors"))
		data.RawFormat, data.RawStatus = get("format"), get("read status")
		data.Reading.Book.Rating, _ = model.ParseRating(get("star rating"))
		data.Reading.Text.ReviewText = cleanReview(get("review"))
		data.Reading.Text.ContentWarningNote = cleanReview(get("content warning description"))
		dateAdded = importDate(get("date added"))
		yearPublished, pageCount = get("publication year"), get("number of pages")
		owned = triState(get("owned?")) == model.TriYes
		data.Reading.Shelves = importShelves(get("tags"), false)
		facets(&data.Reading.Book, get)
		data.Reading.Reads = storyDates(get("dates read"), importStatus(data.RawStatus))
	}
	data.Work.Title = model.NormalizeWhitespace(title)
	if source == model.ImportStoryGraphCSV {
		data.Work.Authors = cleanStrings(strings.Split(authors, ","))
	} else {
		data.Work.Authors = cleanStrings([]string{authors})
	}
	data.Edition.Title = data.Work.Title
	data.Edition.Format = bookFormat(data.RawFormat)
	data.Edition.Abridged = detectAbridgedMetadata(data.RawFormat)
	data.Edition.PublishYear = year(yearPublished)
	if data.Edition.Format != model.FormatAudiobook {
		data.Edition.PageCount = number(pageCount)
	}
	if data.Work.Year == 0 {
		data.Work.Year = data.Edition.PublishYear
	}

	in := &data.Reading
	in.Book.Status = importStatus(data.RawStatus)
	if owned {
		in.Book.OwnedFormats = ownership(data.Edition.Format)
	}
	if dateAdded != 0 {
		t, _ := time.Parse(time.DateOnly, dateAdded.String())
		in.Book.AddedAt = t.Unix()
	}
	var finished uint32
	var dnf, active bool
	for _, read := range in.Reads {
		switch read.Outcome {
		case model.OutcomeFinished:
			finished++
		case model.OutcomeDNF:
			dnf = true
		case model.OutcomeInProgress:
			active = true
		}
	}
	if in.Book.Status == model.StatusFinished {
		readCount = max(readCount, 1)
	}
	if readCount > finished {
		in.UndatedFinishes = min(readCount-finished, maxImportedReads)
	}
	switch in.Book.Status {
	case model.StatusDNF:
		if !dnf {
			in.Reads = append(in.Reads, model.ReadThrough{Outcome: model.OutcomeDNF})
		}
	case model.StatusReading, model.StatusPaused:
		if !active {
			in.Reads = append(in.Reads, model.ReadThrough{Outcome: model.OutcomeInProgress})
		}
	}
	return data
}

func setImportISBN(ed *model.Edition, s string) {
	s = model.ValidISBN(s)
	switch len(s) {
	case 10:
		ed.ISBN10 = s
		if ed.ISBN13 == "" {
			ed.ISBN13, _ = model.ISBN10To13(s)
		}
	case 13:
		ed.ISBN13 = s
	}
}

func asin(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) == 10 && strings.HasPrefix(s, "B0") && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		return s
	}
	return ""
}

func bookFormat(s string) model.Format {
	s = normalized(s)
	switch {
	case strings.Contains(s, "audio"), strings.Contains(s, "audible"), strings.Contains(s, "sound recording"), s == "mp3 cd":
		return model.FormatAudiobook
	case strings.Contains(s, "paperback"), strings.Contains(s, "softcover"):
		return model.FormatPaperback
	case strings.Contains(s, "hardcover"), strings.Contains(s, "hardback"), strings.Contains(s, "hardbound"):
		return model.FormatHardcover
	case strings.Contains(s, "ebook"), strings.Contains(s, "e-book"), strings.Contains(s, "kindle"),
		strings.Contains(s, "electronic resource"), s == "digital":
		return model.FormatEbook
	case s == "print", s == "physical":
		return model.FormatPrint
	default:
		return model.FormatUnknown
	}
}

func ownership(format model.Format) model.OwnedFormats {
	switch format {
	case model.FormatHardcover:
		return model.OwnHardcover
	case model.FormatPaperback:
		return model.OwnPaperback
	case model.FormatEbook:
		return model.OwnEbook
	case model.FormatAudiobook:
		return model.OwnAudiobook
	default:
		return model.OwnPrint
	}
}

func importStatus(s string) model.Status {
	switch normalized(s) {
	case "read", "finished":
		return model.StatusFinished
	case "currently-reading", "currently reading", "reading":
		return model.StatusReading
	case "did-not-finish", "did not finish", "dnf":
		return model.StatusDNF
	case "paused":
		return model.StatusPaused
	default:
		return model.StatusTBR
	}
}

func importShelves(s string, goodreads bool) []string {
	shelves := cleanStrings(strings.Split(s, ","))
	if goodreads {
		shelves = slices.DeleteFunc(shelves, func(s string) bool {
			switch normalized(s) {
			case "read", "currently-reading", "to-read", "did-not-finish", "did not finish", "dnf", "abandoned", "paused":
				return true
			}
			return false
		})
	}
	return shelves
}

func number(s string) uint32 {
	v, err := strconv.ParseUint(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func importDate(s string) model.Date {
	for _, layout := range []string{"2006/1/2", "2006-1-2"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			y, m, d := t.Date()
			date := model.Date(y*10000 + int(m)*100 + d)
			if date.Valid() {
				return date
			}
		}
	}
	return 0
}

var dateRange = regexp.MustCompile(`^\s*(\d{4}[/\-]\d{1,2}[/\-]\d{1,2})?\s*[-–—]\s*(\d{4}[/\-]\d{1,2}[/\-]\d{1,2})?\s*$`)

func storyDates(s string, status model.Status) []model.ReadThrough {
	var reads []model.ReadThrough
	for part := range strings.SplitSeq(s, ",") {
		var read model.ReadThrough
		read.EndedDate = importDate(part)
		if read.EndedDate == 0 {
			if m := dateRange.FindStringSubmatch(part); m != nil {
				read.StartedDate, read.EndedDate = importDate(m[1]), importDate(m[2])
			}
		}
		switch {
		case read.StartedDate == 0 && read.EndedDate == 0:
			continue
		case read.EndedDate == 0:
			read.Outcome = model.OutcomeInProgress
		case read.StartedDate > read.EndedDate:
			continue
		default:
			read.Outcome = model.OutcomeFinished
		}
		reads = append(reads, read)
	}
	if n := len(reads); n > 0 && status == model.StatusDNF {
		reads[n-1].Outcome = model.OutcomeDNF
	}
	return reads
}

var (
	seriesPart   = regexp.MustCompile(`^(.*?)\s*(?:,\s*)?#\s*(\d+(?:\.\d+)?(?:/\d+)?)$`)
	seriesSplit  = regexp.MustCompile(`[;|]|,\s+([^,#;|]+,\s*#)`)
	seriesNumber = regexp.MustCompile(`^\d+(?:\.\d+)?(?:/\d+)?$`)
	contributors = regexp.MustCompile(`\s*([^()]+?)\s*\(([^()]+)\)\s*[,;]?\s*`)
	reviewBreaks = regexp.MustCompile(`(?i)<\s*(?:br\s*/?|/\s*(?:div|p|li)\s*)>`)
	reviewTags   = regexp.MustCompile(`(?is)<!--.*?-->|</?[a-z][a-z0-9]*(?:\s[^>]*|/?)>`)
)

func trimRightSpace(s string, end int) int {
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return end
}

func titleSeries(title string) (string, []string, []string) {
	var names, positions []string
	end := trimRightSpace(title, len(title))
	stripped := false
	for end > 0 && title[end-1] == ')' {
		open := -1
		for i := end - 2; i >= 0; i-- {
			if title[i] == ')' {
				break
			}
			if title[i] == '(' {
				open = i
				break
			}
		}
		if open < 0 || open+1 == end-1 {
			break
		}
		group := title[open+1 : end-1]
		group = seriesSplit.ReplaceAllStringFunc(group, func(match string) string {
			if strings.HasPrefix(match, ",") {
				return ";" + strings.TrimSpace(match[1:])
			}
			return ";"
		})
		var groupNames, groupPositions []string
		for part := range strings.SplitSeq(group, ";") {
			match := seriesPart.FindStringSubmatch(strings.TrimSpace(part))
			if match == nil {
				groupPositions = nil
				break
			}
			groupNames = append(groupNames, strings.TrimRight(model.NormalizeWhitespace(match[1]), ","))
			groupPositions = append(groupPositions, match[2])
		}
		if len(groupPositions) == 0 {
			break
		}
		for i := len(groupNames) - 1; i >= 0; i-- {
			names = append(names, groupNames[i])
			positions = append(positions, groupPositions[i])
		}
		end = trimRightSpace(title, open)
		stripped = true
	}
	// Check for a trailing " #N" series number in O(length of number).
	i := end
	for i > 0 {
		c := title[i-1]
		if (c >= '0' && c <= '9') || c == '.' || c == '/' {
			i--
			continue
		}
		break
	}
	if i < end && i >= 2 && title[i-1] == '#' {
		r, _ := utf8.DecodeLastRuneInString(title[:i-1])
		if unicode.IsSpace(r) && seriesNumber.MatchString(title[i:end]) {
			names = append(names, "")
			positions = append(positions, title[i:end])
			end = trimRightSpace(title, i-1)
			stripped = true
		}
	}
	slices.Reverse(names)
	slices.Reverse(positions)
	if stripped {
		title = strings.TrimSpace(title[:end])
	}
	return title, names, positions
}

func importContributors(s string) []model.Contributor {
	var people []model.Contributor
	for _, match := range contributors.FindAllStringSubmatch(s, -1) {
		person := model.Contributor{Name: model.NormalizeWhitespace(match[1]), Role: model.NormalizeWhitespace(match[2])}
		if person.Validate() == nil {
			people = append(people, person)
		}
	}
	return people
}

func cleanReview(s string) string {
	s = reviewBreaks.ReplaceAllString(s, "\n")
	s = html.UnescapeString(reviewTags.ReplaceAllString(s, ""))
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		line = model.NormalizeWhitespace(line)
		if line != "" || (len(lines) != 0 && lines[len(lines)-1] != "") {
			lines = append(lines, line)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func triState(s string) model.TriState {
	switch normalized(s) {
	case "yes", "true":
		return model.TriYes
	case "no", "false":
		return model.TriNo
	case "it's complicated", "it’s complicated":
		return model.TriComplicated
	}
	return model.TriUnset
}

func facets(b *model.UserBook, get func(string) string) {
	for s := range strings.SplitSeq(get("moods"), ",") {
		if mood, ok := model.ParseMood(s); ok {
			b.MoodsOverridden = true
			b.MoodOverrides |= mood
		}
	}
	switch normalized(get("pace")) {
	case "slow":
		b.PaceOverride = model.PaceSlow
	case "medium":
		b.PaceOverride = model.PaceMedium
	case "fast":
		b.PaceOverride = model.PaceFast
	}
	switch normalized(get("character- or plot-driven?")) {
	case "character", "character-driven":
		b.FocusOverride = model.FocusCharacter
	case "plot", "plot-driven":
		b.FocusOverride = model.FocusPlot
	case "a mix", "mix", "balanced", "both":
		b.FocusOverride = model.FocusBalanced
	}
	b.PaceOverridden, b.FocusOverridden = b.PaceOverride != 0, b.FocusOverride != 0
	for _, trait := range []struct {
		name  string
		shift uint8
	}{
		{"strong character development?", model.TraitStrongDev},
		{"loveable characters?", model.TraitLoveable},
		{"diverse characters?", model.TraitDiverse},
		{"flaws of characters a main focus?", model.TraitFlawed},
	} {
		b.CharTraits = b.CharTraits.Set(trait.shift, triState(get(trait.name)))
	}
}
