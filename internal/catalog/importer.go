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
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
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
	RawTitle, RawAuthors          string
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
	route         string
	work          model.Work
	ed            model.Edition
	status        model.ImportRowStatus
	forceWorkOnly bool
	done          bool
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
		if job.Source == model.ImportStoryGraphCSV {
			job.SkippedLegacyCols |= skippedStoryGraphLegacyCols(get)
		}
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
	trace := os.Getenv("HB_IMPORT_TRACE") == "1"
	var initialWorks int64
	if trace {
		initialWorks = c.st.Stats().Works
	}
	finish := func() error {
		if trace {
			traceImport(job.ID, rematch, initialWorks, items, results)
		}
		return workerCtx.Err()
	}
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
		if res, ok := c.matchLocalImportResult(item.data); ok {
			results[i] = res
			reportResolved(item, res.status)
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
			res, ok, err := c.matchArchiveImport(workerCtx, entry.item.data)
			if err != nil {
				return err
			}
			if ok {
				results[entry.idx] = res
				reportResolved(entry.item, res.status)
				continue
			}
		}
		isbn := first(entry.item.data.Edition.ISBN13, entry.item.data.Edition.ISBN10)
		// Precedence 4: Work-only fallback to D'Artagnan canonical works or L1 title+author
		// on unresolved ISBN/ASIN (for offline imports or ASIN-only rows where remote has
		// no ASIN endpoint) strictly when identity is unambiguously and strongly corroborated.
		if hasEditionIdentifier(entry.item.data.Edition) && (c.opts.DisableRemote || isbn == "") {
			if w, ok := c.matchDArtagnanCanonical(entry.item.data); ok {
				results[entry.idx] = importMatchResult{route: "dartagnan", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}
				reportResolved(entry.item, model.ImportRowMatched)
				continue
			}
			if local, status, ok := c.matchLocalStrongWorkOnly(entry.item.data); ok {
				results[entry.idx] = importMatchResult{route: "l1_title_fallback", work: local, status: status, done: true}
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
		if isbn != "" && !seenPrimary[isbn] {
			seenPrimary[isbn] = true
			primaryISBNs = append(primaryISBNs, isbn)
		}
	}

	// Commit any contiguous leading locally-resolved rows immediately via the shared chunk drainer.
	if err := drainReady(); err != nil {
		return err
	}
	if len(unresolved) == 0 {
		return finish()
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
				res, err := c.matchRemoteImport(workerCtx, workItem.item.data, prefetched)
				if err != nil {
					setErr(err)
					continue
				}
				res.done = true
				mu.Lock()
				results[workItem.idx] = res
				mu.Unlock()
				reportResolved(workItem.item, res.status)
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
	return finish()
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

func hasConflictingRowISBNs(ed model.Edition) bool {
	if ed.ISBN10 == "" || ed.ISBN13 == "" {
		return false
	}
	derived, ok := model.ISBN10To13(ed.ISBN10)
	return ok && derived != ed.ISBN13
}

func editionIdentifiersConflict(row, stored model.Edition) bool {
	if row.ISBN13 != "" && stored.ISBN13 != "" && row.ISBN13 != stored.ISBN13 {
		return true
	}
	if row.ISBN10 != "" && stored.ISBN10 != "" && row.ISBN10 != stored.ISBN10 {
		return true
	}
	if row.ISBN13 != "" && stored.ISBN10 != "" {
		if derived, ok := model.ISBN10To13(stored.ISBN10); ok && derived != row.ISBN13 {
			return true
		}
	}
	if row.ISBN10 != "" && stored.ISBN13 != "" {
		if derived, ok := model.ISBN10To13(row.ISBN10); ok && derived != stored.ISBN13 {
			return true
		}
	}
	if row.ASIN != "" && stored.ASIN != "" && row.ASIN != stored.ASIN {
		return true
	}
	return false
}

// matchImportIdentifier checks exact L1 identifiers in strict precedence order
// (ISBN-13/10 -> ASIN -> GoodreadsID) and flags conflicting identifier matches
// so conflicting IDs are preserved for manual review instead of silently fused.
func (c *Catalog) matchImportIdentifier(ed model.Edition) (matched model.Edition, found bool, conflict bool) {
	if hasConflictingRowISBNs(ed) {
		return model.Edition{}, false, true
	}
	var primary model.Edition
	hasPrimary := false
	matchedByISBN := false
	check := func(cand model.Edition, ok, isISBN bool) bool {
		if !ok {
			return false
		}
		if editionIdentifiersConflict(ed, cand) {
			return true
		}
		if !hasPrimary {
			primary = cand
			hasPrimary = true
			matchedByISBN = isISBN
			return false
		}
		if cand.WorkID != primary.WorkID {
			return true
		}
		return false
	}
	if ed.ISBN13 != "" {
		if m, ok := c.localISBN(ed.ISBN13); check(m, ok, true) {
			return model.Edition{}, false, true
		}
	}
	if ed.ISBN10 != "" {
		if m, ok := c.localISBN(ed.ISBN10); check(m, ok, true) {
			return model.Edition{}, false, true
		}
	}
	if ed.ASIN != "" {
		if m, ok := c.st.FindEditionByASIN(ed.ASIN); check(m, ok, false) {
			return model.Edition{}, false, true
		}
	}
	if ed.GoodreadsID != "" {
		if m, ok := c.st.FindEditionByGoodreadsID(ed.GoodreadsID); check(m, ok, false) {
			return model.Edition{}, false, true
		}
	}
	if !hasPrimary {
		return model.Edition{}, false, false
	}
	// If matched only via ASIN/GoodreadsID while an explicit row ISBN resolves in L2
	// to a different work, flag conflict for manual review rather than silently fusing.
	if !matchedByISBN && c.opts.OLArchive != nil {
		if isbn := first(ed.ISBN13, ed.ISBN10); isbn != "" {
			if hit, _, ok, err := c.archiveLookupISBN(isbn); err == nil && ok {
				if hit.Work.ID != 0 && hit.Work.ID != primary.WorkID {
					return model.Edition{}, false, true
				}
				if hit.Work.ID == 0 && hit.Work.Key != "" {
					if pw, ok := c.st.GetWork(primary.WorkID); ok && pw.Key != "" && !c.sameWorkKey(pw.ID, pw.Key, hit.Work.Key) {
						return model.Edition{}, false, true
					}
				}
			}
		}
	}
	return primary, true, false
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

func (c *Catalog) archiveEditionCount(work model.Work) (int, bool) {
	if c.opts.OLArchive == nil {
		return 0, false
	}
	rec, found, err := c.archiveLookupWorkForModel(work)
	if err != nil || !found {
		return 0, false
	}
	return len(rec.Editions), true
}

// parseTitleAndSeries peels alternating anchored edition/imprint noise and
// trailing series tags in strictly linear time via service.StripEditionNoise
// and service.SplitTitleSeries, returning the clean core title and all parsed
// series references in left-to-right order.
func parseTitleAndSeries(raw string) (string, []service.TitleSeriesRef) {
	s := model.NormalizeWhitespace(raw)
	if s == "" {
		return "", nil
	}
	var refs []service.TitleSeriesRef
	for {
		s2 := service.StripEditionNoise(s)
		base, more := service.SplitTitleSeries(s2)
		if len(more) > 0 {
			refs = append(more, refs...)
			s = base
			continue
		}
		if s2 != s {
			s = s2
			continue
		}
		break
	}
	return strings.TrimSpace(s), refs
}

func normalizeSeriesNum(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "#")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if head, _, hasSlash := strings.Cut(s, "/"); hasSlash && strings.TrimSpace(head) != "" {
		s = strings.TrimSpace(head)
	}
	for len(s) > 1 && s[0] == '0' && s[1] >= '0' && s[1] <= '9' {
		s = s[1:]
	}
	return s
}

type normalizedSeriesPair struct {
	name string
	pos  string
}

func normalizeSeriesName(name string) string {
	n := foldMatch(name)
	if rest, ok := strings.CutPrefix(n, "the "); ok && rest != "" {
		n = rest
	}
	if base, ok := strings.CutSuffix(n, " series"); ok && base != "" {
		n = base
	}
	return strings.TrimSpace(n)
}

func parseWorkMetaSeriesPairs(seriesName, seriesPos string) []normalizedSeriesPair {
	if strings.TrimSpace(seriesPos) == "" {
		return nil
	}
	var names []string
	for rn := range strings.SplitSeq(seriesName, ";") {
		if trimmed := strings.TrimSpace(rn); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	var posSemi []string
	for rp := range strings.SplitSeq(seriesPos, ";") {
		if trimmed := strings.TrimSpace(rp); trimmed != "" {
			posSemi = append(posSemi, trimmed)
		}
	}
	var out []normalizedSeriesPair
	addPair := func(rawName, rawPos string) {
		nn := normalizeSeriesName(rawName)
		for part := range strings.FieldsFuncSeq(rawPos, func(r rune) bool { return r == ',' || r == ';' }) {
			if np := normalizeSeriesNum(part); np != "" {
				p := normalizedSeriesPair{name: nn, pos: np}
				if !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	switch {
	case len(names) == 0:
		addPair("", seriesPos)
	case len(names) == 1:
		addPair(names[0], seriesPos)
	case len(names) == len(posSemi):
		for i := range names {
			addPair(names[i], posSemi[i])
		}
	default:
		for i, rp := range posSemi {
			name := ""
			if i < len(names) {
				name = names[i]
			}
			addPair(name, rp)
		}
	}
	return out
}

func collectSeriesPairs(explicitNames, explicitNums []string, refs []service.TitleSeriesRef) []normalizedSeriesPair {
	var out []normalizedSeriesPair
	add := func(name, num string) {
		np := normalizeSeriesNum(num)
		if np == "" {
			return
		}
		p := normalizedSeriesPair{name: normalizeSeriesName(name), pos: np}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for i, rawNum := range explicitNums {
		name := ""
		if i < len(explicitNames) {
			name = explicitNames[i]
		}
		add(name, rawNum)
	}
	for _, ref := range refs {
		add(ref.Name, ref.Number)
	}
	return out
}

func mergeSeriesPairs(groups ...[]normalizedSeriesPair) []normalizedSeriesPair {
	var out []normalizedSeriesPair
	for _, g := range groups {
		for _, p := range g {
			if p.pos != "" && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// seriesPairsConflict reports whether query and cand carry conflicting series
// volume assignments. Named series are compared per normalized series name so a
// secondary series number cannot mask a primary series volume conflict.
func seriesPairsConflict(query, cand []normalizedSeriesPair) bool {
	if len(query) == 0 || len(cand) == 0 {
		return false
	}
	qByName := make(map[string][]string)
	cByName := make(map[string][]string)
	var qUnnamed, cUnnamed []string
	var qAll, cAll []string

	for _, p := range query {
		if p.pos == "" {
			continue
		}
		if !slices.Contains(qAll, p.pos) {
			qAll = append(qAll, p.pos)
		}
		if p.name == "" {
			if !slices.Contains(qUnnamed, p.pos) {
				qUnnamed = append(qUnnamed, p.pos)
			}
		} else if !slices.Contains(qByName[p.name], p.pos) {
			qByName[p.name] = append(qByName[p.name], p.pos)
		}
	}
	for _, p := range cand {
		if p.pos == "" {
			continue
		}
		if !slices.Contains(cAll, p.pos) {
			cAll = append(cAll, p.pos)
		}
		if p.name == "" {
			if !slices.Contains(cUnnamed, p.pos) {
				cUnnamed = append(cUnnamed, p.pos)
			}
		} else if !slices.Contains(cByName[p.name], p.pos) {
			cByName[p.name] = append(cByName[p.name], p.pos)
		}
	}

	hasOverlap := func(a, b []string) bool {
		for _, x := range a {
			if slices.Contains(b, x) {
				return true
			}
		}
		return false
	}

	matchedNamedSeries := false
	for name, qPos := range qByName {
		cPos, ok := cByName[name]
		if !ok {
			continue
		}
		matchedNamedSeries = true
		if !hasOverlap(qPos, cPos) {
			return true
		}
	}
	if len(qUnnamed) > 0 && len(cUnnamed) > 0 && !hasOverlap(qUnnamed, cUnnamed) {
		return true
	}
	if !matchedNamedSeries {
		if len(qUnnamed) > 0 && !hasOverlap(qUnnamed, cAll) {
			return true
		}
		if len(cUnnamed) > 0 && !hasOverlap(cUnnamed, qAll) {
			return true
		}
	}
	return false
}

// swapDeOf swaps standalone "de" <-> "of" tokens for secondary L1 lookup.
func swapDeOf(s string) string {
	fields := strings.Fields(s)
	if len(fields) < 3 {
		return ""
	}
	changed := false
	for i, f := range fields {
		switch strings.ToLower(f) {
		case "de":
			fields[i] = "of"
			changed = true
		case "of":
			fields[i] = "de"
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return strings.Join(fields, " ")
}

// foldDeOfCanonical normalizes standalone "de" tokens to "of" in an already
// folded title string as secondary match evidence only. Requires at least one
// "de"/"of" particle and at least two non-particle content tokens.
func foldDeOfCanonical(folded string) (string, bool) {
	fields := strings.Fields(folded)
	if len(fields) < 3 {
		return "", false
	}
	hasParticle := false
	contentTokens := 0
	for i, f := range fields {
		switch f {
		case "de", "of":
			fields[i] = "of"
			hasParticle = true
		case "the", "a", "an", "la", "le", "les", "el", "los", "las":
		default:
			contentTokens++
		}
	}
	if !hasParticle || contentTokens < 2 {
		return "", false
	}
	return strings.Join(fields, " "), true
}

func foldedAlternateTitles(s string) []string {
	alts := alternateTitles(s)
	if len(alts) == 0 {
		return nil
	}
	out := make([]string, 0, len(alts))
	for _, alt := range alts {
		if fa := foldMatch(alt); fa != "" && !slices.Contains(out, fa) {
			out = append(out, fa)
		}
	}
	return out
}

func isSingleInitialName(tokens []string) bool {
	return len(tokens) == 2 && utf8.RuneCountInString(tokens[0]) == 1
}

func hasCorroboratingFullAuthor(authors []string) bool {
	for _, a := range authors {
		fa := foldMatch(a)
		if fa == "" {
			continue
		}
		toks := strings.Fields(fa)
		if len(toks) == 0 || isSingleInitialName(toks) || (len(toks) == 1 && utf8.RuneCountInString(toks[0]) < 2) {
			continue
		}
		return true
	}
	return false
}

func middleTokenCompatible(a, b string) bool {
	if a == b {
		return true
	}
	if utf8.RuneCountInString(a) == 1 {
		return strings.HasPrefix(b, a)
	}
	if utf8.RuneCountInString(b) == 1 {
		return strings.HasPrefix(a, b)
	}
	return false
}

// authorPairFullNameMatch checks for a corroborating full-name author match
// suitable for unresolved ISBN/ASIN work-only fallback. It rejects empty
// authors, surname+first-initial-only matches (e.g. "L. Tolstoy" vs "Leo Tolstoy"),
// and distinct first names sharing an initial (e.g. "John Smith" vs "Jane Smith").
func authorPairFullNameMatch(a, b string) bool {
	fa, fb := foldMatch(a), foldMatch(b)
	if fa == "" || fb == "" {
		return false
	}
	ta, tb := strings.Fields(fa), strings.Fields(fb)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	if isSingleInitialName(ta) || isSingleInitialName(tb) {
		return false
	}
	if (len(ta) == 1 && utf8.RuneCountInString(ta[0]) < 2) ||
		(len(tb) == 1 && utf8.RuneCountInString(tb[0]) < 2) {
		return false
	}
	if fa == fb {
		return true
	}
	if len(ta) < 2 || len(tb) < 2 ||
		utf8.RuneCountInString(ta[0]) < 2 || utf8.RuneCountInString(tb[0]) < 2 {
		return false
	}
	// Do not match across generational suffixes (e.g. "Alexandre Dumas fils" vs "Alexandre Dumas").
	if authorGenerationalSuffix(ta) != authorGenerationalSuffix(tb) {
		return false
	}
	short, long := ta, tb
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) >= 2 && slices.Equal(short, long[:len(short)]) {
		return true
	}
	if ta[0] != tb[0] || ta[len(ta)-1] != tb[len(tb)-1] {
		return false
	}
	midA, midB := ta[1:len(ta)-1], tb[1:len(tb)-1]
	if len(midA) == 0 || len(midB) == 0 {
		return true
	}
	if len(midA) != len(midB) {
		shortMid, longMid := midA, midB
		if len(shortMid) > len(longMid) {
			shortMid, longMid = longMid, shortMid
		}
		j := 0
		for _, tok := range longMid {
			if j < len(shortMid) && middleTokenCompatible(shortMid[j], tok) {
				j++
			}
		}
		return j == len(shortMid)
	}
	for i := range midA {
		if !middleTokenCompatible(midA[i], midB[i]) {
			return false
		}
	}
	return true
}

func authorsFullNameMatch(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, xa := range a {
		for _, xb := range b {
			if authorPairFullNameMatch(xa, xb) {
				return true
			}
		}
	}
	return false
}

func (c *Catalog) workSeriesPairs(workID uint32) []normalizedSeriesPair {
	if workID == 0 {
		return nil
	}
	var name, pos string
	c.st.ViewCatalog(func(cv store.CatalogView) {
		name, pos, _ = cv.WorkMetaSeries(workID)
	})
	return parseWorkMetaSeriesPairs(name, pos)
}

func (c *Catalog) resolveDominantLocal(matched []model.Work, targetAuthors []string) (model.Work, model.ImportRowStatus, bool) {
	if len(matched) == 0 {
		return model.Work{}, 0, false
	}
	if len(matched) == 1 {
		return matched[0], model.ImportRowMatched, true
	}
	if len(targetAuthors) == 0 {
		return model.Work{}, model.ImportRowAmbiguous, true
	}

	if c.opts.OLArchive != nil {
		bestIdx := -1
		bestEd, secondEd := 0, 0
		for i, w := range matched {
			edCount, _ := c.archiveEditionCount(w)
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
		if bestIdx >= 0 && bestEd >= 5 && bestEd >= 2*secondEd {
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
	if bestIdx >= 0 && bestPop >= 50 && (bestPop >= 3*secondPop || bestPop >= secondPop+5000) {
		return matched[bestIdx], model.ImportRowMatched, true
	}
	return model.Work{}, model.ImportRowAmbiguous, true
}

type strictWorkMatcher struct {
	cleanedQ         string
	foldedFullQ      string
	foldedMainQ      string
	queryHasSubtitle bool
	querySeries      []normalizedSeriesPair
	queryAlts        []string
	queryDeOf        string
	queryHasDeOf     bool
	queryMainDeOf    string
	queryHasMainDeOf bool
	targetAuthors    []string
}

var (
	reStrictDerivativeTitle  = regexp.MustCompile(`(?i)\b(?:manga|graphic novels?|comics?|retelling|retold by|study guides?|sparknotes|cliffsnotes|summary (?:and|&) analysis)\b|(?:[:(\[]\s*(?:a\s+)?(?:summary|analysis|adaptation|retelling|abridged)\b)`)
	reStrictDerivativeFormat = regexp.MustCompile(`(?i)\b(?:manga|graphic novels?|comics?)\b`)
)

func isStrictDerivativeTitle(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return isDerivativeTitle(s) || reStrictDerivativeTitle.MatchString(s) || detectAbridgedTitle(s) == model.AbridgedYes
}

func isStrictDerivativeFormat(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return reStrictDerivativeFormat.MatchString(s) || detectAbridgedMetadata(s) == model.AbridgedYes
}

func isStrictDedupeDerivative(data importData, resolved model.Work, resolvedEd model.Edition) bool {
	if isBlockedDerivativeTitleFallback(data) {
		return true
	}
	if data.Edition.Abridged == model.AbridgedYes || resolvedEd.Abridged == model.AbridgedYes {
		return true
	}
	if isStrictDerivativeFormat(data.RawFormat) {
		return true
	}
	for _, s := range []string{data.RawTitle, data.Work.Title, resolved.Title, resolvedEd.Title} {
		if isStrictDerivativeTitle(s) {
			return true
		}
	}
	return false
}

const minLeadingTheResidualRunes = 3

func stripLeadingTheFolded(folded string) (string, bool) {
	rest, ok := strings.CutPrefix(folded, "the ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if utf8.RuneCountInString(rest) < minLeadingTheResidualRunes {
		return "", false
	}
	return rest, true
}

func stripLeadingTheRaw(title string) (string, bool) {
	s := strings.TrimSpace(title)
	if len(s) <= 4 || !strings.EqualFold(s[:4], "the ") {
		return "", false
	}
	rest := strings.TrimSpace(s[4:])
	if utf8.RuneCountInString(foldMatch(rest)) < minLeadingTheResidualRunes {
		return "", false
	}
	return rest, true
}

func foldedEqualViaLeadingThe(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	if na, ok := stripLeadingTheFolded(a); ok && na == b {
		return true
	}
	if nb, ok := stripLeadingTheFolded(b); ok && a == nb {
		return true
	}
	return false
}

func foldedEqualIgnoringLeadingThe(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || foldedEqualViaLeadingThe(a, b)
}

func primaryAuthorFullNameMatch(candAuthors, queryAuthors []string) bool {
	return len(candAuthors) > 0 && len(queryAuthors) > 0 && authorPairFullNameMatch(candAuthors[0], queryAuthors[0])
}

func normalizedWorkMetaSubtitle(subtitle string) string {
	return foldMatch(model.NormalizeWhitespace(subtitle))
}

func titleInlineSubtitle(rawTitle string) string {
	cleaned, _ := parseTitleAndSeries(rawTitle)
	if cleaned == "" {
		return ""
	}
	_, rest, ok := strings.Cut(cleaned, ":")
	if !ok {
		return ""
	}
	return foldMatch(strings.TrimSpace(rest))
}

func workSubtitlesConflict(aMeta, aTitle, bMeta, bTitle string) bool {
	am := normalizedWorkMetaSubtitle(aMeta)
	bm := normalizedWorkMetaSubtitle(bMeta)
	if am != "" && bm != "" && am != bm {
		return true
	}
	at := titleInlineSubtitle(aTitle)
	bt := titleInlineSubtitle(bTitle)
	aSub := first(am, at)
	bSub := first(bm, bt)
	return aSub != "" && bSub != "" && aSub != bSub
}

func (c *Catalog) worksHaveConflictingSubtitles(works []model.Work) bool {
	var firstSub string
	for _, w := range works {
		meta, _ := c.st.GetWorkMeta(w.ID)
		sub := first(normalizedWorkMetaSubtitle(meta.Subtitle), titleInlineSubtitle(w.Title))
		if sub == "" {
			continue
		}
		if firstSub == "" {
			firstSub = sub
		} else if sub != firstSub {
			return true
		}
	}
	return false
}

func (c *Catalog) searchHitSubtitle(h SearchHit) string {
	var metaSub string
	if h.Work.ID != 0 {
		meta, _ := c.st.GetWorkMeta(h.Work.ID)
		metaSub = meta.Subtitle
	} else if h.Work.Key != "" {
		if local, ok := c.lookupWorkByKeyOrAlias(h.Work.Key); ok {
			meta, _ := c.st.GetWorkMeta(local.ID)
			metaSub = first(meta.Subtitle, titleInlineSubtitle(local.Title))
		}
	}
	return first(normalizedWorkMetaSubtitle(metaSub), titleInlineSubtitle(h.Work.Title))
}

func (c *Catalog) searchHitsHaveConflictingSubtitles(hits []SearchHit) bool {
	var firstSub string
	for _, h := range hits {
		sub := c.searchHitSubtitle(h)
		if sub == "" {
			continue
		}
		if firstSub == "" {
			firstSub = sub
		} else if sub != firstSub {
			return true
		}
	}
	return false
}

func rowPrimaryAuthorCompatible(rowAuthors []string, candPrimary string) bool {
	if len(rowAuthors) == 0 {
		return true
	}
	rowPrimary := rowAuthors[0]
	fa := foldMatch(rowPrimary)
	if fa == "" {
		return true
	}
	if isSingleInitialName(strings.Fields(fa)) {
		return authorPairMatch(rowPrimary, candPrimary)
	}
	return authorPairFullNameMatch(rowPrimary, candPrimary)
}

func (c *Catalog) hasConflictingL1EditionIdentifier(canonWorkID uint32, rowEd, resolvedEd model.Edition) bool {
	if hasConflictingRowISBNs(rowEd) || hasConflictingRowISBNs(resolvedEd) {
		return true
	}
	if editionIdentifiersConflict(rowEd, resolvedEd) {
		return true
	}
	check := func(stored model.Edition, ok bool) bool {
		if !ok {
			return false
		}
		if stored.WorkID != canonWorkID {
			return true
		}
		return editionIdentifiersConflict(rowEd, stored) || editionIdentifiersConflict(resolvedEd, stored)
	}
	for _, ed := range []model.Edition{rowEd, resolvedEd} {
		if ed.ISBN13 != "" {
			if m, ok := c.localISBN(ed.ISBN13); check(m, ok) {
				return true
			}
		}
		if ed.ISBN10 != "" {
			if m, ok := c.localISBN(ed.ISBN10); check(m, ok) {
				return true
			}
		}
		if ed.ASIN != "" {
			if m, ok := c.st.FindEditionByASIN(ed.ASIN); check(m, ok) {
				return true
			}
		}
		if ed.GoodreadsID != "" {
			if m, ok := c.st.FindEditionByGoodreadsID(ed.GoodreadsID); check(m, ok) {
				return true
			}
		}
		if ed.OpenLibraryKey != "" {
			if m, ok := c.st.FindEditionByOpenLibraryKey(ed.OpenLibraryKey); check(m, ok) {
				return true
			}
		}
	}
	return false
}

func newStrictWorkMatcher(data importData) (strictWorkMatcher, bool) {
	if !hasCorroboratingFullAuthor(data.Work.Authors) ||
		isStrictDerivativeTitle(data.RawTitle) ||
		isStrictDerivativeTitle(data.Work.Title) ||
		isStrictDerivativeFormat(data.RawFormat) ||
		isBlockedDerivativeTitleFallback(data) {
		return strictWorkMatcher{}, false
	}
	cleanedQ, queryRefs := parseTitleAndSeries(data.Work.Title)
	foldedFullQ := foldMatch(cleanedQ)
	foldedMainQ := foldMatch(mainTitle(cleanedQ))
	if foldedFullQ == "" {
		return strictWorkMatcher{}, false
	}
	queryDeOf, queryHasDeOf := foldDeOfCanonical(foldedFullQ)
	queryMainDeOf, queryHasMainDeOf := foldDeOfCanonical(foldedMainQ)
	return strictWorkMatcher{
		cleanedQ:         cleanedQ,
		foldedFullQ:      foldedFullQ,
		foldedMainQ:      foldedMainQ,
		queryHasSubtitle: foldedMainQ != "" && foldedMainQ != foldedFullQ,
		querySeries:      collectSeriesPairs(data.Series, data.SeriesNumbers, queryRefs),
		queryAlts:        foldedAlternateTitles(cleanedQ),
		queryDeOf:        queryDeOf,
		queryHasDeOf:     queryHasDeOf,
		queryMainDeOf:    queryMainDeOf,
		queryHasMainDeOf: queryHasMainDeOf,
		targetAuthors:    data.Work.Authors,
	}, true
}

func (m strictWorkMatcher) classifyTitle(rawTitle string, allowLeadingThe bool) int {
	if rawTitle == "" || isStrictDerivativeTitle(rawTitle) {
		return 0
	}
	rawNoSeries, _ := service.SplitTitleSeries(model.NormalizeWhitespace(rawTitle))
	rawCandFull := foldMatch(rawNoSeries)
	cleanedC, _ := parseTitleAndSeries(rawTitle)
	candFull := foldMatch(cleanedC)
	if candFull == "" {
		return 0
	}
	candMain := foldMatch(mainTitle(cleanedC))
	candHasSubtitle := candMain != "" && candMain != candFull
	eqTitle := func(a, b string) bool {
		if allowLeadingThe {
			return foldedEqualIgnoringLeadingThe(a, b)
		}
		return a != "" && a == b
	}

	// Tier 3 (highest): exact normalized title match (without stripping noise from candidate
	// so a noisy candidate like "Dune: Collector Edition" cannot preempt a canonical or sibling work).
	if rawCandFull == m.foldedFullQ {
		return 3
	}
	// Tier 2: candidate-noise-stripped exact match, leading-"The " normalized exact match
	// (only when primary full-name author corroborates), or normalized main-title
	// match without conflicting subtitles.
	if candFull == m.foldedFullQ ||
		eqTitle(rawCandFull, m.foldedFullQ) ||
		eqTitle(candFull, m.foldedFullQ) {
		return 2
	}
	if m.foldedMainQ != "" {
		if eqTitle(candFull, m.foldedMainQ) && !candHasSubtitle {
			return 2
		}
		if !m.queryHasSubtitle && eqTitle(candMain, m.foldedFullQ) {
			return 2
		}
	}
	// Tier 1 (secondary evidence only): de<->of or ", or," alternate titles.
	if m.queryHasDeOf {
		if candDeOf, ok := foldDeOfCanonical(candFull); ok && candDeOf == m.queryDeOf {
			return 1
		}
		if !m.queryHasSubtitle {
			if candMainDeOf, ok := foldDeOfCanonical(candMain); ok && candMainDeOf == m.queryDeOf {
				return 1
			}
		}
	}
	if m.queryHasMainDeOf && !candHasSubtitle {
		if candDeOf, ok := foldDeOfCanonical(candFull); ok && candDeOf == m.queryMainDeOf {
			return 1
		}
	}
	for _, qa := range m.queryAlts {
		if eqTitle(candFull, qa) || (!candHasSubtitle && eqTitle(candMain, qa)) {
			return 1
		}
	}
	for _, ca := range foldedAlternateTitles(cleanedC) {
		if eqTitle(ca, m.foldedFullQ) || (!m.queryHasSubtitle && eqTitle(ca, m.foldedMainQ)) {
			return 1
		}
	}
	return 0
}

func (c *Catalog) strictCanonicalWorkMatches(m strictWorkMatcher, work model.Work, l1Series []normalizedSeriesPair) bool {
	if work.ID == 0 || isDerivativeTitle(work.Title) || !authorsFullNameMatch(work.Authors, m.targetAuthors) {
		return false
	}
	if seriesPairsConflict(m.querySeries, l1Series) {
		return false
	}
	_, workRefs := parseTitleAndSeries(work.Title)
	if seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, workRefs)) {
		return false
	}
	candMeta, _ := c.st.GetWorkMeta(work.ID)
	if workSubtitlesConflict("", m.cleanedQ, candMeta.Subtitle, work.Title) {
		return false
	}
	allowLeadingThe := primaryAuthorFullNameMatch(work.Authors, m.targetAuthors)
	if m.classifyTitle(work.Title, allowLeadingThe) > 0 {
		return true
	}
	for _, ed := range c.st.ListEditions(work.ID) {
		if ed.Title == "" || isDerivativeTitle(ed.Title) {
			continue
		}
		_, edRefs := parseTitleAndSeries(ed.Title)
		if seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, edRefs)) {
			continue
		}
		if m.classifyTitle(ed.Title, allowLeadingThe) > 0 {
			return true
		}
	}
	return false
}

// pickStrictRemoteHit applies the exact same strict title, full-name author,
// non-derivative, and paired series-volume corroboration (including canonical
// L1 WorkMetaSeries) as matchLocalStrongWorkOnly before an unresolved ISBN/ASIN
// row may auto-match or materialize a remote Open Library work. Unlike
// pickCanonicalHit, it never falls back to author-only translated-classic
// matching and requires meaningful dominance on ties.
func (c *Catalog) pickStrictRemoteHit(hits []SearchHit, data importData) (SearchHit, bool) {
	m, ok := newStrictWorkMatcher(data)
	if !ok {
		return SearchHit{}, false
	}
	blockDArtagnanWorks := isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == ""
	subtitleRejected := isDArtagnanSubtitleRejected(data)
	seen := make(map[string]int, len(hits))
	dedup := make([]SearchHit, 0, len(hits))
	for _, h := range hits {
		key := model.NormalizeOLWorkKey(h.Work.Key)
		if key == "" {
			continue
		}
		h.Work.Key = key
		if idx, exists := seen[key]; exists {
			if h.EditionCount > dedup[idx].EditionCount ||
				(dedup[idx].Edition.OpenLibraryKey == "" && h.Edition.OpenLibraryKey != "") {
				dedup[idx] = h
			}
			continue
		}
		seen[key] = len(dedup)
		dedup = append(dedup, h)
	}

	var exactHits, mainHits, secondaryHits []SearchHit
	var tierSubtitleConflict [4]bool
	for _, cand := range dedup {
		if (blockDArtagnanWorks && isCanonicalDArtagnanWork(cand.Work)) || (subtitleRejected && isDArtagnanWork(cand.Work)) {
			continue
		}
		if isDerivativeTitle(cand.Work.Title) || !authorsFullNameMatch(cand.Work.Authors, m.targetAuthors) {
			continue
		}
		var (
			local     model.Work
			hasLocal  bool
			localMeta model.WorkMeta
			l1Series  []normalizedSeriesPair
		)
		if cand.Work.ID != 0 {
			local, hasLocal = c.st.GetWork(cand.Work.ID)
		} else if cand.Work.Key != "" {
			local, hasLocal = c.lookupWorkByKeyOrAlias(cand.Work.Key)
		}
		if hasLocal {
			l1Series = c.workSeriesPairs(local.ID)
			localMeta, _ = c.st.GetWorkMeta(local.ID)
		}
		_, candRefs := parseTitleAndSeries(cand.Work.Title)
		if seriesPairsConflict(m.querySeries, l1Series) ||
			seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, candRefs)) {
			continue
		}
		allowLeadingThe := primaryAuthorFullNameMatch(cand.Work.Authors, m.targetAuthors)
		tier := m.classifyTitle(cand.Work.Title, allowLeadingThe)
		if tier < 3 && cand.Edition.Title != "" && cand.Edition.Title != cand.Work.Title && !isDerivativeTitle(cand.Edition.Title) {
			_, edRefs := parseTitleAndSeries(cand.Edition.Title)
			if !seriesPairsConflict(m.querySeries, l1Series) &&
				!seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, edRefs)) {
				if et := m.classifyTitle(cand.Edition.Title, allowLeadingThe); et > tier {
					tier = et
				}
			}
		}
		if hasLocal && !c.strictCanonicalWorkMatches(m, local, l1Series) {
			if tier > 0 && authorsFullNameMatch(local.Authors, m.targetAuthors) &&
				workSubtitlesConflict("", m.cleanedQ, localMeta.Subtitle, local.Title) {
				tierSubtitleConflict[tier] = true
			}
			continue
		}
		if workSubtitlesConflict("", m.cleanedQ, localMeta.Subtitle, cand.Work.Title) {
			if tier > 0 {
				tierSubtitleConflict[tier] = true
			}
			continue
		}
		if subtitleRejected && tier < 3 {
			continue
		}
		switch tier {
		case 3:
			exactHits = append(exactHits, cand)
		case 2:
			mainHits = append(mainHits, cand)
		case 1:
			secondaryHits = append(secondaryHits, cand)
		}
	}

	var group []SearchHit
	var groupTier int
	switch {
	case len(exactHits) > 0:
		group, groupTier = exactHits, 3
	case len(mainHits) > 0:
		group, groupTier = mainHits, 2
	case len(secondaryHits) > 0:
		group, groupTier = secondaryHits, 1
	}
	if len(group) == 0 {
		if tierSubtitleConflict[3] || tierSubtitleConflict[2] || tierSubtitleConflict[1] {
			return SearchHit{}, true
		}
		return SearchHit{}, false
	}
	if tierSubtitleConflict[groupTier] {
		return SearchHit{}, true
	}
	if len(group) > 1 {
		var primary []SearchHit
		for _, cand := range group {
			if len(cand.Work.Authors) > 0 && authorsFullNameMatch(cand.Work.Authors[:1], m.targetAuthors) {
				primary = append(primary, cand)
			}
		}
		if len(primary) > 0 {
			group = primary
		}
	}
	if len(group) > 1 && c.searchHitsHaveConflictingSubtitles(group) {
		return SearchHit{}, true
	}
	if len(group) == 1 {
		return group[0], false
	}
	sortHitsByEditionCount(group, m.targetAuthors)
	if group[0].EditionCount >= 5 && group[0].EditionCount >= 2*group[1].EditionCount {
		return group[0], false
	}
	return SearchHit{}, true
}

// matchLocalStrongWorkOnly performs the strict Precedence-4 work-only L1
// fallback for rows carrying an unresolved ISBN/ASIN. It only matches when:
//   - query title is non-derivative and normalized via StripEditionNoise + SplitTitleSeries,
//   - query carries a non-empty full-name author (rejecting missing and initial-only authors),
//   - candidate is non-derivative, matches full-name author, and has no series volume conflict,
//   - de<->of and ", or," alternate titles are treated strictly as secondary evidence,
//   - a unique dominant L1 candidate exists (close ties stay Ambiguous).
func (c *Catalog) matchLocalStrongWorkOnly(data importData) (model.Work, model.ImportRowStatus, bool) {
	m, ok := newStrictWorkMatcher(data)
	if !ok {
		return model.Work{}, 0, false
	}
	blockDArtagnanWorks := isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == ""
	subtitleRejected := isDArtagnanSubtitleRejected(data)
	return c.matchLocalStrongWithMatcher(m, data.Work.Title, data.Work.Authors, blockDArtagnanWorks, subtitleRejected, nil)
}

func (c *Catalog) matchLocalStrongWithMatcher(
	m strictWorkMatcher,
	rawTitle string,
	queryAuthors []string,
	blockDArtagnanWorks, subtitleRejected bool,
	extraFilter func(model.Work) bool,
) (model.Work, model.ImportRowStatus, bool) {
	seen := make(map[uint32]bool)
	var pool []model.Work
	add := func(works []model.Work) {
		for _, w := range works {
			if w.ID == 0 || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			pool = append(pool, w)
		}
	}
	canQueryLeadingThe := len(queryAuthors) > 0 && hasCorroboratingFullAuthor(queryAuthors[:1])
	add(c.st.FindWorksByIdentity(m.cleanedQ, queryAuthors, 0))
	if m.cleanedQ != rawTitle {
		add(c.st.FindWorksByIdentity(rawTitle, queryAuthors, 0))
	}
	if canQueryLeadingThe {
		if noThe, ok := stripLeadingTheRaw(m.cleanedQ); ok {
			add(c.st.FindWorksByIdentity(noThe, queryAuthors, 0))
		} else if utf8.RuneCountInString(m.foldedFullQ) >= minLeadingTheResidualRunes {
			add(c.st.FindWorksByIdentity("The "+m.cleanedQ, queryAuthors, 0))
		}
	}
	if m.queryHasSubtitle {
		mainQ := mainTitle(m.cleanedQ)
		add(c.st.FindWorksByIdentity(mainQ, queryAuthors, 0))
		if canQueryLeadingThe {
			if noThe, ok := stripLeadingTheRaw(mainQ); ok {
				add(c.st.FindWorksByIdentity(noThe, queryAuthors, 0))
			}
		}
	}
	for _, alt := range alternateTitles(m.cleanedQ) {
		add(c.st.FindWorksByIdentity(alt, queryAuthors, 0))
	}
	if swapped := swapDeOf(m.cleanedQ); swapped != "" {
		add(c.st.FindWorksByIdentity(swapped, queryAuthors, 0))
	}
	// Supplement with author-anchored local search so L1 works storing trailing
	// edition noise, leading "The ", or ", or," alternate titles are discoverable.
	anchorTitle := first(mainTitle(m.cleanedQ), m.cleanedQ)
	add(c.st.SearchWorks(model.NormalizeWhitespace(anchorTitle+" "+queryAuthors[0]), 20))
	if canQueryLeadingThe {
		if noThe, ok := stripLeadingTheRaw(anchorTitle); ok {
			add(c.st.SearchWorks(model.NormalizeWhitespace(noThe+" "+queryAuthors[0]), 20))
		}
	}
	if len(pool) == 0 {
		return model.Work{}, 0, false
	}

	var exactLocal, mainLocal, secondaryLocal []model.Work
	for _, w := range pool {
		if (blockDArtagnanWorks && isCanonicalDArtagnanWork(w)) || (subtitleRejected && isDArtagnanWork(w)) {
			continue
		}
		if isStrictDerivativeTitle(w.Title) {
			continue
		}
		if !authorsFullNameMatch(w.Authors, queryAuthors) {
			continue
		}
		if extraFilter != nil && !extraFilter(w) {
			continue
		}
		_, candRefs := parseTitleAndSeries(w.Title)
		if seriesPairsConflict(m.querySeries, c.workSeriesPairs(w.ID)) ||
			seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, candRefs)) {
			continue
		}
		allowLeadingThe := primaryAuthorFullNameMatch(w.Authors, queryAuthors)
		tier := m.classifyTitle(w.Title, allowLeadingThe)
		if tier < 3 {
			for _, ed := range c.st.ListEditions(w.ID) {
				if ed.Title == "" || isStrictDerivativeTitle(ed.Title) {
					continue
				}
				_, edRefs := parseTitleAndSeries(ed.Title)
				if seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, edRefs)) {
					continue
				}
				if et := m.classifyTitle(ed.Title, allowLeadingThe); et > tier {
					tier = et
					if tier == 3 {
						break
					}
				}
			}
		}
		if subtitleRejected && tier < 3 {
			continue
		}
		switch tier {
		case 3:
			exactLocal = append(exactLocal, w)
		case 2:
			mainLocal = append(mainLocal, w)
		case 1:
			secondaryLocal = append(secondaryLocal, w)
		}
	}

	matched := exactLocal
	if len(matched) == 0 {
		matched = mainLocal
	}
	if len(matched) == 0 {
		matched = secondaryLocal
	}
	if len(matched) == 0 {
		return model.Work{}, 0, false
	}

	if len(matched) > 1 {
		var primary []model.Work
		for _, w := range matched {
			if len(w.Authors) > 0 && authorsFullNameMatch(w.Authors[:1], queryAuthors) {
				primary = append(primary, w)
			}
		}
		if len(primary) > 0 {
			matched = primary
		}
	}
	if len(matched) > 1 && c.worksHaveConflictingSubtitles(matched) {
		return model.Work{}, model.ImportRowAmbiguous, true
	}
	for _, w := range matched {
		candMeta, _ := c.st.GetWorkMeta(w.ID)
		if workSubtitlesConflict("", m.cleanedQ, candMeta.Subtitle, w.Title) {
			return model.Work{}, model.ImportRowAmbiguous, true
		}
	}
	return c.resolveDominantLocal(matched, queryAuthors)
}

func (c *Catalog) strictCanonicalWorkMatchesTitle(m strictWorkMatcher, work model.Work) bool {
	allowLeadingThe := primaryAuthorFullNameMatch(work.Authors, m.targetAuthors)
	if m.classifyTitle(work.Title, allowLeadingThe) > 0 {
		return true
	}
	for _, ed := range c.st.ListEditions(work.ID) {
		if ed.Title == "" || isStrictDerivativeTitle(ed.Title) {
			continue
		}
		_, edRefs := parseTitleAndSeries(ed.Title)
		if seriesPairsConflict(m.querySeries, collectSeriesPairs(nil, nil, edRefs)) {
			continue
		}
		if m.classifyTitle(ed.Title, allowLeadingThe) > 0 {
			return true
		}
	}
	return false
}

// dedupeResolvedWorkToL1 is the strong-dedupe gate executed before materializing
// a brand-new L2 or L3 work whose OL key (and MergedOLKeys aliases) is not
// already in L1. When an unambiguous canonical L1 work strongly corroborates the
// resolved work's title, primary full-name author, series, and non-conflicting
// identifiers (as well as the CSV row's title/author/series when present), it
// returns that canonical L1 work so callers attach work-only (EditionID=0,
// forceWorkOnly=true) without creating a duplicate L1 work.
func (c *Catalog) dedupeResolvedWorkToL1(data importData, resolved model.Work, resolvedEd model.Edition, resolvedMeta model.WorkMeta) (model.Work, bool) {
	if resolved.ID != 0 {
		return model.Work{}, false
	}
	if key := model.NormalizeOLWorkKey(resolved.Key); key != "" {
		if _, exists := c.lookupWorkByKeyOrAlias(key); exists {
			return model.Work{}, false
		}
	}
	for _, alias := range resolved.MergedOLKeys {
		if key := model.NormalizeOLWorkKey(alias); key != "" {
			if _, exists := c.lookupWorkByKeyOrAlias(key); exists {
				return model.Work{}, false
			}
		}
	}
	if isStrictDedupeDerivative(data, resolved, resolvedEd) {
		return model.Work{}, false
	}
	if len(resolved.Authors) == 0 || !hasCorroboratingFullAuthor(resolved.Authors[:1]) {
		return model.Work{}, false
	}
	if !rowPrimaryAuthorCompatible(data.Work.Authors, resolved.Authors[0]) {
		return model.Work{}, false
	}
	if isDArtagnanSubtitleRejected(data) {
		cleanedRow, _ := parseTitleAndSeries(data.Work.Title)
		cleanedRes, _ := parseTitleAndSeries(resolved.Title)
		if foldMatch(cleanedRes) != foldMatch(cleanedRow) {
			return model.Work{}, false
		}
	}

	_, rawRowRefs := parseTitleAndSeries(data.RawTitle)
	_, rowRefs := parseTitleAndSeries(data.Work.Title)
	rowSeries := mergeSeriesPairs(
		collectSeriesPairs(data.Series, data.SeriesNumbers, rowRefs),
		collectSeriesPairs(nil, nil, rawRowRefs),
	)
	_, resolvedRefs := parseTitleAndSeries(resolved.Title)
	_, resolvedEdRefs := parseTitleAndSeries(resolvedEd.Title)
	resolvedSeries := mergeSeriesPairs(
		collectSeriesPairs(nil, nil, resolvedRefs),
		collectSeriesPairs(nil, nil, resolvedEdRefs),
		parseWorkMetaSeriesPairs(resolvedMeta.SeriesName, resolvedMeta.SeriesPosition),
	)
	if seriesPairsConflict(rowSeries, resolvedSeries) {
		return model.Work{}, false
	}
	if workSubtitlesConflict("", data.Work.Title, resolvedMeta.Subtitle, resolved.Title) {
		return model.Work{}, false
	}
	mergedSeries := mergeSeriesPairs(rowSeries, resolvedSeries)

	var (
		rowMatcher    strictWorkMatcher
		hasRowMatcher bool
	)
	if foldMatch(data.Work.Title) != "" {
		rowAuthors := data.Work.Authors
		if len(rowAuthors) == 0 || !hasCorroboratingFullAuthor(rowAuthors) {
			rowAuthors = resolved.Authors
		}
		rowData := importData{
			Work: model.Work{
				Title:   data.Work.Title,
				Authors: rowAuthors,
			},
			Series:        data.Series,
			SeriesNumbers: data.SeriesNumbers,
			RawTitle:      data.RawTitle,
			RawAuthors:    data.RawAuthors,
			RawFormat:     data.RawFormat,
		}
		var ok bool
		rowMatcher, ok = newStrictWorkMatcher(rowData)
		if !ok {
			return model.Work{}, false
		}
		rowMatcher.querySeries = mergedSeries
		hasRowMatcher = true
	}

	candData := importData{
		Work: model.Work{
			Title:   resolved.Title,
			Authors: resolved.Authors,
		},
		RawTitle:  resolved.Title,
		RawFormat: data.RawFormat,
	}
	m, ok := newStrictWorkMatcher(candData)
	if !ok {
		return model.Work{}, false
	}
	m.querySeries = mergedSeries

	blockDArtagnanWorks := (isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == "") ||
		(isAlexandreDumasData(candData) && dArtagnanCanonicalKey(candData) == "")
	subtitleRejected := isDArtagnanSubtitleRejected(data) || isDArtagnanSubtitleRejected(candData)

	w, status, matched := c.matchLocalStrongWithMatcher(m, resolved.Title, resolved.Authors, blockDArtagnanWorks, subtitleRejected, func(cand model.Work) bool {
		if len(cand.Authors) == 0 || !authorPairFullNameMatch(cand.Authors[0], resolved.Authors[0]) {
			return false
		}
		if !rowPrimaryAuthorCompatible(data.Work.Authors, cand.Authors[0]) {
			return false
		}
		candMeta, _ := c.st.GetWorkMeta(cand.ID)
		if workSubtitlesConflict(resolvedMeta.Subtitle, resolved.Title, candMeta.Subtitle, cand.Title) {
			return false
		}
		if workSubtitlesConflict("", data.Work.Title, candMeta.Subtitle, cand.Title) {
			return false
		}
		if hasRowMatcher && !c.strictCanonicalWorkMatchesTitle(rowMatcher, cand) {
			return false
		}
		if c.hasConflictingL1EditionIdentifier(cand.ID, data.Edition, resolvedEd) {
			return false
		}
		return true
	})
	if !matched || status != model.ImportRowMatched || w.ID == 0 {
		return model.Work{}, false
	}
	return w, true
}

func (c *Catalog) matchLocalTitleAuthor(data importData) (model.Work, model.ImportRowStatus, bool) {
	if isBlockedDerivativeTitleFallback(data) {
		return model.Work{}, 0, false
	}
	blockDArtagnanWorks := isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == ""
	subtitleRejected := isDArtagnanSubtitleRejected(data)
	cleanedQ, queryRefs := parseTitleAndSeries(data.Work.Title)
	foldedFull := foldMatch(cleanedQ)
	foldedMain := foldMatch(mainTitle(cleanedQ))
	if foldedFull == "" {
		return model.Work{}, 0, false
	}
	querySeries := collectSeriesPairs(data.Series, data.SeriesNumbers, queryRefs)
	querySub := titleInlineSubtitle(data.Work.Title)
	matchTitle := func(t string, allowLeadingThe bool) (exact, main bool) {
		rawNoSeries, _ := service.SplitTitleSeries(model.NormalizeWhitespace(t))
		ct, _ := parseTitleAndSeries(t)
		rawFold := foldMatch(rawNoSeries)
		wf := foldMatch(ct)
		wm := foldMatch(mainTitle(ct))
		if rawFold == foldedFull {
			return true, false
		}
		if wf == foldedFull {
			return false, true
		}
		if allowLeadingThe && (foldedEqualViaLeadingThe(rawFold, foldedFull) || foldedEqualViaLeadingThe(wf, foldedFull)) {
			return false, true
		}
		if foldedMain != "" {
			if wm == foldedMain || wf == foldedMain || wm == foldedFull {
				return false, true
			}
			if allowLeadingThe && (foldedEqualViaLeadingThe(wm, foldedMain) || foldedEqualViaLeadingThe(wf, foldedMain) || foldedEqualViaLeadingThe(wm, foldedFull)) {
				return false, true
			}
		}
		return false, false
	}
	// Step 1: Exact vs main-title bucketing (treating Work.Title and Edition.Title
	// exact matches equally so English-titled duplicate stubs do not preempt
	// translated canonical works before dominance comparison).
	seen := make(map[uint32]bool)
	var pool []model.Work
	add := func(works []model.Work) {
		for _, w := range works {
			if w.ID == 0 || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			pool = append(pool, w)
		}
	}
	canQueryLeadingThe := len(data.Work.Authors) > 0 && hasCorroboratingFullAuthor(data.Work.Authors[:1])
	add(c.st.FindWorksByIdentity(cleanedQ, data.Work.Authors, 0))
	if cleanedQ != data.Work.Title {
		add(c.st.FindWorksByIdentity(data.Work.Title, data.Work.Authors, 0))
	}
	if canQueryLeadingThe {
		if noThe, ok := stripLeadingTheRaw(cleanedQ); ok {
			add(c.st.FindWorksByIdentity(noThe, data.Work.Authors, 0))
		} else if utf8.RuneCountInString(foldedFull) >= minLeadingTheResidualRunes {
			add(c.st.FindWorksByIdentity("The "+cleanedQ, data.Work.Authors, 0))
		}
		if foldedMain != "" && foldedMain != foldedFull {
			if noThe, ok := stripLeadingTheRaw(mainTitle(cleanedQ)); ok {
				add(c.st.FindWorksByIdentity(noThe, data.Work.Authors, 0))
			}
		}
	}

	var exactLocal, mainLocal []model.Work
	for _, w := range pool {
		if (blockDArtagnanWorks && isCanonicalDArtagnanWork(w)) || (subtitleRejected && isDArtagnanWork(w)) {
			continue
		}
		if len(data.Work.Authors) > 0 && !authorsMatch(w.Authors, data.Work.Authors) {
			continue
		}
		_, candRefs := parseTitleAndSeries(w.Title)
		candSeries := mergeSeriesPairs(c.workSeriesPairs(w.ID), collectSeriesPairs(nil, nil, candRefs))
		if seriesPairsConflict(querySeries, candSeries) {
			continue
		}
		allowLeadingThe := primaryAuthorFullNameMatch(w.Authors, data.Work.Authors)
		isExact, isMain := matchTitle(w.Title, allowLeadingThe)
		if !isExact {
			for _, ed := range c.st.ListEditions(w.ID) {
				if ed.Title == "" {
					continue
				}
				_, edRefs := parseTitleAndSeries(ed.Title)
				if seriesPairsConflict(querySeries, collectSeriesPairs(nil, nil, edRefs)) {
					continue
				}
				edExact, edMain := matchTitle(ed.Title, allowLeadingThe)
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
		} else if isMain && !subtitleRejected {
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
	if len(matched) > 1 && !isDerivativeTitle(data.RawTitle) && !isDerivativeTitle(data.Work.Title) {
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

	if len(matched) > 1 && c.worksHaveConflictingSubtitles(matched) {
		return model.Work{}, model.ImportRowAmbiguous, true
	}
	if len(exactLocal) == 0 && querySub != "" {
		for _, w := range matched {
			candMeta, _ := c.st.GetWorkMeta(w.ID)
			if workSubtitlesConflict("", data.Work.Title, candMeta.Subtitle, w.Title) {
				return model.Work{}, model.ImportRowAmbiguous, true
			}
		}
	}

	return c.resolveDominantLocal(matched, data.Work.Authors)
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
	res, ok := c.matchLocalImportResult(data)
	if !ok {
		return model.Work{}, model.Edition{}, 0, false
	}
	return res.work, res.ed, res.status, true
}

func (c *Catalog) matchLocalImportResult(data importData) (importMatchResult, bool) {
	if ed, ok, conflict := c.matchImportIdentifier(data.Edition); conflict {
		return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true
	} else if ok {
		w, _ := c.st.GetWork(ed.WorkID)
		if cw, overridden := c.overrideDArtagnanResolvedWork(data, w); overridden {
			return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true
		}
		return importMatchResult{route: "l1_identifier", work: w, ed: ed, status: model.ImportRowMatched, done: true}, true
	}
	// Never silently fall through to a title/author match before L2 exact ID
	// lookup has run when a row carries an ISBN or ASIN.
	if hasEditionIdentifier(data.Edition) {
		return importMatchResult{}, false
	}
	if w, ok := c.matchDArtagnanCanonical(data); ok {
		return importMatchResult{route: "dartagnan", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true
	}
	if local, status, ok := c.matchLocalTitleAuthor(data); ok {
		if status != model.ImportRowMatched {
			return importMatchResult{status: status, done: true}, true
		}
		return importMatchResult{route: "l1_title", work: local, ed: c.pickMatchingFormatEdition(local.ID, data.Edition.Format), status: model.ImportRowMatched, done: true}, true
	}
	return importMatchResult{}, false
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

func (c *Catalog) matchArchiveImport(ctx context.Context, data importData) (importMatchResult, bool, error) {
	if c.opts.OLArchive == nil {
		return importMatchResult{}, false, nil
	}
	// Re-check L1 in case an earlier row in Step A2 already materialized this work/edition.
	if res, ok := c.matchLocalImportResult(data); ok {
		return res, true, nil
	}
	isbn := first(data.Edition.ISBN13, data.Edition.ISBN10)
	if isbn != "" {
		hit, meta, found, err := c.archiveLookupISBN(isbn)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
			}
			return importMatchResult{status: model.ImportRowPending}, false, err
		}
		if !found {
			return importMatchResult{}, false, nil
		}
		if cw, overridden := c.overrideDArtagnanResolvedWork(data, hit.Work); overridden {
			return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
		}
		w, ed, deduped, err := c.persistResolvedBookWithDedupe(ctx, hit, meta, SearchHit{}, func(rw model.Work, red model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
			return c.dedupeResolvedWorkToL1(data, rw, red, rmeta)
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
			}
			return importMatchResult{status: model.ImportRowPending}, false, err
		}
		if deduped {
			return importMatchResult{route: "l2_isbn", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
		}
		return importMatchResult{route: "l2_isbn", work: w, ed: ed, status: model.ImportRowMatched, done: true}, true, nil
	}
	if data.Edition.OpenLibraryKey != "" || data.Work.Key != "" {
		workKey := model.NormalizeOLWorkKey(data.Work.Key)
		edKey := model.NormalizeOLEditionKey(data.Edition.OpenLibraryKey)
		hit, meta, found, err := c.archiveLookupBook(workKey, edKey, "")
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
			}
			return importMatchResult{status: model.ImportRowPending}, false, err
		}
		if found {
			if cw, overridden := c.overrideDArtagnanResolvedWork(data, hit.Work); overridden {
				return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
			}
			w, ed, deduped, err := c.persistResolvedBookWithDedupe(ctx, hit, meta, SearchHit{}, func(rw model.Work, red model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
				return c.dedupeResolvedWorkToL1(data, rw, red, rmeta)
			})
			if err != nil {
				if errors.Is(err, store.ErrConflict) {
					return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
				}
				return importMatchResult{status: model.ImportRowPending}, false, err
			}
			if deduped {
				return importMatchResult{route: "l2_key", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
			}
			return importMatchResult{route: "l2_key", work: w, ed: ed, status: model.ImportRowMatched, done: true}, true, nil
		}
	}
	// Preserve Phase 1 identity invariant: never fall through to title/author
	// matching when a row carries an unresolved ISBN or ASIN.
	if hasEditionIdentifier(data.Edition) {
		return importMatchResult{}, false, nil
	}
	if isBlockedDerivativeTitleFallback(data) {
		return importMatchResult{}, false, nil
	}
	if !c.opts.OLArchive.Header().HasColdIndex() || foldMatch(data.Work.Title) == "" || len(data.Work.Authors) == 0 {
		return importMatchResult{}, false, nil
	}
	queryMain := mainTitle(data.Work.Title)
	recs, err := c.opts.OLArchive.SearchCold(queryMain+" "+data.Work.Authors[0], 20)
	if err != nil {
		return importMatchResult{status: model.ImportRowPending}, false, err
	}
	if len(recs) == 0 {
		recs, err = c.opts.OLArchive.SearchCold(queryMain, 20)
		if err != nil {
			return importMatchResult{status: model.ImportRowPending}, false, err
		}
	}
	recs = filterDArtagnanArchiveRecs(recs, data)
	rec, ambiguous := pickArchiveColdHit(recs, data.Work.Title, data.Work.Authors)
	if ambiguous {
		return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
	}
	if rec.OLWorkNum == 0 {
		return importMatchResult{}, false, nil
	}
	if cw, overridden := c.overrideDArtagnanResolvedWork(data, model.Work{Key: archiveWorkKey(rec.OLWorkNum), Title: rec.Title, Authors: rec.Authors}); overridden {
		return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
	}
	// Respect imported format: only attach an archive edition whose format matches
	// data.Edition.Format; otherwise materialize the work alone (EditionID=0).
	if edRec, ok := pickArchiveEditionForFormat(rec, data.Edition.Format); ok {
		hit, meta := c.archiveWorkToHit(rec, edRec.OLEditionNum, "")
		if hit.Work.ID == 0 && hit.Work.Validate() != nil {
			return importMatchResult{}, false, nil
		}
		w, ed, deduped, err := c.persistResolvedBookWithDedupe(ctx, hit, meta, SearchHit{}, func(rw model.Work, red model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
			return c.dedupeResolvedWorkToL1(data, rw, red, rmeta)
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
			}
			return importMatchResult{status: model.ImportRowPending}, false, err
		}
		if deduped {
			return importMatchResult{route: "l2_title", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
		}
		return importMatchResult{route: "l2_title", work: w, ed: ed, status: model.ImportRowMatched, done: true}, true, nil
	}
	hit, meta := c.archiveWorkToHit(rec, 0, "")
	if hit.Work.ID == 0 && hit.Work.Validate() != nil {
		return importMatchResult{}, false, nil
	}
	w, deduped, err := c.persistResolvedWorkOnlyWithDedupe(ctx, hit, meta, func(rw model.Work, red model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
		return c.dedupeResolvedWorkToL1(data, rw, red, rmeta)
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return importMatchResult{status: model.ImportRowAmbiguous, done: true}, true, nil
		}
		return importMatchResult{status: model.ImportRowPending}, false, err
	}
	if deduped {
		return importMatchResult{route: "l2_title", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, true, nil
	}
	return importMatchResult{route: "l2_title", work: w, status: model.ImportRowMatched, done: true}, true, nil
}

func (c *Catalog) matchRemoteImport(ctx context.Context, data importData, prefetched map[string]olBook) (importMatchResult, error) {
	// Re-check local store in case an earlier concurrent row just materialized this work.
	if res, ok := c.matchLocalImportResult(data); ok {
		return res, nil
	}
	if c.opts.DisableRemote {
		if hasEditionIdentifier(data.Edition) {
			if w, ok := c.matchDArtagnanCanonical(data); ok {
				return importMatchResult{route: "dartagnan", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
			}
		}
		return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
	}
	timeout := c.opts.importRowTimeout
	if timeout <= 0 {
		timeout = defaultImportRowTimeout
	}
	rowCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := c.matchRemoteImportWithCtx(ctx, rowCtx, data, prefetched)
	if err != nil {
		if ctx.Err() != nil {
			return importMatchResult{status: model.ImportRowPending}, ctx.Err()
		}
		if rowCtx.Err() != nil {
			return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
		}
		return importMatchResult{status: model.ImportRowPending}, err
	}
	return res, nil
}

func hasValidOLWorkLink(works []olKey) bool {
	for _, link := range works {
		if model.NormalizeOLWorkKey(link.Key) != "" {
			return true
		}
	}
	return false
}

// resolveRemoteForImport resolves a work/edition via L1, L2 archive, or L3 remote
// without persisting a brand-new L2/L3 work to L1 yet. When alreadyLocal is true,
// w and ed are already stored in L1; otherwise hit and meta hold the resolved
// candidate ready for strong L1 deduplication or persistence.
func (c *Catalog) resolveRemoteForImport(ctx context.Context, workKey, editionKey, isbn string, preview SearchHit, prefetched *olBook) (
	w model.Work, ed model.Edition, alreadyLocal bool, hit SearchHit, meta model.WorkMeta, err error,
) {
	if workKey != "" {
		workKey = model.NormalizeOLWorkKey(workKey)
		if workKey == "" {
			return model.Work{}, model.Edition{}, false, SearchHit{}, model.WorkMeta{}, store.ErrInvalid
		}
	}
	if editionKey != "" {
		editionKey = model.NormalizeOLEditionKey(editionKey)
		if editionKey == "" {
			return model.Work{}, model.Edition{}, false, SearchHit{}, model.WorkMeta{}, store.ErrInvalid
		}
	}
	isbn = model.ValidISBN(isbn)
	previewAuthors := authoritativePreviewAuthors(preview)
	if lw, led, ok, lerr := c.localRemoteBook(workKey, editionKey, isbn); ok || lerr != nil {
		if lerr == nil && len(lw.Authors) == 0 && len(previewAuthors) > 0 {
			c.writeMu.Lock()
			lw, lerr = c.backfillWorkAuthorsLocked(lw.ID, previewAuthors)
			c.writeMu.Unlock()
			if lerr != nil {
				return model.Work{}, model.Edition{}, false, SearchHit{}, model.WorkMeta{}, lerr
			}
		}
		return lw, led, true, SearchHit{}, model.WorkMeta{}, lerr
	}
	if c.opts.OLArchive != nil && prefetched == nil {
		ah, am, found, aerr := c.archiveLookupBook(workKey, editionKey, isbn)
		if aerr != nil {
			return model.Work{}, model.Edition{}, false, SearchHit{}, model.WorkMeta{}, aerr
		}
		if found {
			return model.Work{}, model.Edition{}, false, ah, am, nil
		}
	}
	rh, rm, rerr := c.remoteBookWith(ctx, workKey, editionKey, isbn, previewAuthors, prefetched)
	if rerr != nil {
		return model.Work{}, model.Edition{}, false, SearchHit{}, model.WorkMeta{}, remoteBookError{rerr}
	}
	return model.Work{}, model.Edition{}, false, rh, rm, nil
}

func (c *Catalog) matchRemoteImportWithCtx(parentCtx, ctx context.Context, data importData, prefetched map[string]olBook) (importMatchResult, error) {
	materializeRemoteImportBook := func(workKey, editionKey, isbnArg string, preview SearchHit, prefetchedBook *olBook, fallbackISBN string) (importMatchResult, error) {
		route := "remote_title"
		if isbnArg != "" {
			route = "remote_isbn"
		}
		w, ed, alreadyLocal, hit, meta, err := c.resolveRemoteForImport(ctx, workKey, editionKey, isbnArg, preview, prefetchedBook)
		if err != nil {
			return importMatchResult{}, err
		}
		if alreadyLocal {
			if cw, overridden := c.overrideDArtagnanResolvedWork(data, w); overridden {
				return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
			}
			return importMatchResult{route: route, work: w, ed: ed, status: model.ImportRowMatched, done: true}, nil
		}
		persistCtx := ctx
		if prefetchedBook != nil && (hit.Work.Key == "" || len(hit.Work.Authors) == 0) && fallbackISBN != "" {
			fbHit, fbMeta, fbErr := c.remoteBookWith(ctx, "", "", fallbackISBN, nil, nil)
			if fbErr == nil {
				hit, meta = fbHit, fbMeta
			} else if parentCtx.Err() != nil {
				return importMatchResult{status: model.ImportRowPending}, parentCtx.Err()
			} else if ctx.Err() != nil {
				persistCtx = parentCtx
			}
		}
		if cw, overridden := c.overrideDArtagnanResolvedWork(data, hit.Work); overridden {
			return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
		}
		var deduped bool
		w, ed, deduped, err = c.persistResolvedBookWithDedupe(persistCtx, hit, meta, preview, func(rw model.Work, red model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
			return c.dedupeResolvedWorkToL1(data, rw, red, rmeta)
		})
		if err != nil {
			return importMatchResult{}, err
		}
		if deduped {
			return importMatchResult{route: route, work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
		}
		return importMatchResult{route: route, work: w, ed: ed, status: model.ImportRowMatched, done: true}, nil
	}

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
		res, err := materializeRemoteImportBook("", "", preISBN, SearchHit{}, pre, isbn)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return importMatchResult{status: model.ImportRowPending}, ctx.Err()
		}
		if errors.Is(err, store.ErrConflict) {
			return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
		}
		var unavailable remoteBookError
		if !errors.As(err, &unavailable) {
			return importMatchResult{status: model.ImportRowPending}, err
		}
		// If a prefetched batch entry was incomplete, fall back once to /isbn/<isbn>.json.
		if pre != nil {
			res, err = materializeRemoteImportBook("", "", isbn, SearchHit{}, nil, "")
			if err == nil {
				return res, nil
			}
			if ctx.Err() != nil {
				return importMatchResult{status: model.ImportRowPending}, ctx.Err()
			}
			if errors.Is(err, store.ErrConflict) {
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
			}
			if !errors.As(err, &unavailable) {
				return importMatchResult{status: model.ImportRowPending}, err
			}
		}
	}
	// When an unknown ISBN/ASIN could not be resolved directly (e.g. OL 404 or
	// ASIN-only audiobook), try D'Artagnan canonical mapping first (no conflicting
	// ID exists in L1/L2/L3), then strict work-only L1 fallback (EditionID=0, RawJSON preserved).
	if hasEditionIdentifier(data.Edition) {
		if w, ok := c.matchDArtagnanCanonical(data); ok {
			return importMatchResult{route: "dartagnan", work: w, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
		}
		if local, status, ok := c.matchLocalStrongWorkOnly(data); ok {
			return importMatchResult{route: "l1_title_fallback", work: local, status: status, done: true}, nil
		}
		if !hasCorroboratingFullAuthor(data.Work.Authors) || isStrictDerivativeTitle(data.RawTitle) || isStrictDerivativeTitle(data.Work.Title) || isStrictDerivativeFormat(data.RawFormat) || isBlockedDerivativeTitleFallback(data) {
			return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
		}
	}
	if isBlockedDerivativeTitleFallback(data) {
		return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
	}
	cleanedTitle, _ := parseTitleAndSeries(data.Work.Title)
	foldedFull := foldMatch(cleanedTitle)
	if foldedFull == "" || len(data.Work.Authors) == 0 {
		return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
	}
	primaryAuthor := data.Work.Authors[0]
	queryMain := mainTitle(cleanedTitle)
	hits, _ := c.searchStructured(ctx, queryMain, primaryAuthor, 20)
	if len(hits) == 0 && ctx.Err() == nil {
		hits, _ = c.remoteSearch(ctx, cleanedTitle+" "+primaryAuthor, "", 20)
	}
	var hit SearchHit
	var ambiguous bool
	if hasEditionIdentifier(data.Edition) {
		hit, ambiguous = c.pickStrictRemoteHit(hits, data)
	} else {
		hits = filterDArtagnanRemoteHits(hits, data)
		hit, ambiguous = pickCanonicalHit(hits, data.Work.Title, data.Work.Authors)
	}
	if err := ctx.Err(); err != nil {
		return importMatchResult{status: model.ImportRowPending}, err
	}
	if ambiguous {
		return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
	}
	if hit.Work.Key != "" || hit.Edition.OpenLibraryKey != "" {
		if hasEditionIdentifier(data.Edition) {
			w, _, alreadyLocal, resolvedHit, resolvedMeta, err := c.resolveRemoteForImport(ctx, hit.Work.Key, "", "", hit, nil)
			var forceWorkOnly bool
			if err == nil && !alreadyLocal {
				if workSubtitlesConflict("", data.Work.Title, resolvedMeta.Subtitle, resolvedHit.Work.Title) {
					return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
				}
				if cw, overridden := c.overrideDArtagnanResolvedWork(data, resolvedHit.Work); overridden {
					return importMatchResult{route: "dartagnan", work: cw, status: model.ImportRowMatched, forceWorkOnly: true, done: true}, nil
				}
				strictDedupe := func(rw model.Work, _ model.Edition, rmeta model.WorkMeta) (model.Work, bool) {
					canon, ok := c.dedupeResolvedWorkToL1(data, rw, model.Edition{}, rmeta)
					if !ok {
						return model.Work{}, false
					}
					if m, ok := newStrictWorkMatcher(data); ok && c.strictCanonicalWorkMatches(m, canon, c.workSeriesPairs(canon.ID)) {
						return canon, true
					}
					return model.Work{}, false
				}
				w, _, forceWorkOnly, err = c.persistResolvedBookWithDedupe(ctx, resolvedHit, resolvedMeta, hit, strictDedupe)
			}
			var unavailable remoteBookError
			switch {
			case err == nil:
				if m, ok := newStrictWorkMatcher(data); !ok || !c.strictCanonicalWorkMatches(m, w, c.workSeriesPairs(w.ID)) {
					return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
				}
				return importMatchResult{route: "remote_title", work: w, status: model.ImportRowMatched, forceWorkOnly: forceWorkOnly, done: true}, nil
			case ctx.Err() != nil:
				return importMatchResult{status: model.ImportRowPending}, ctx.Err()
			case errors.Is(err, store.ErrConflict):
				return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
			case errors.As(err, &unavailable):
				return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
			default:
				return importMatchResult{status: model.ImportRowPending}, err
			}
		}
		// Only forward a queried ISBN when the ISBN lookup actually found the edition.
		res, err := materializeRemoteImportBook(hit.Work.Key, hit.Edition.OpenLibraryKey,
			first(hit.Edition.ISBN13, hit.Edition.ISBN10), hit, nil, "")
		var unavailable remoteBookError
		switch {
		case err == nil:
			return res, nil
		case ctx.Err() != nil:
			return importMatchResult{status: model.ImportRowPending}, ctx.Err()
		case errors.Is(err, store.ErrConflict):
			return importMatchResult{status: model.ImportRowAmbiguous, done: true}, nil
		case errors.As(err, &unavailable):
			return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
		default:
			return importMatchResult{status: model.ImportRowPending}, err
		}
	}
	return importMatchResult{status: model.ImportRowUnmatched, done: true}, nil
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
	return buildImportedBookWithWorkOnly(work, ed, data, isDArtagnanWorkOnlyMatch(work, ed, data))
}

func buildImportedBookWithWorkOnly(work model.Work, ed model.Edition, data importData, forceWorkOnly bool) service.ImportedBook {
	in := data.Reading
	in.Book.WorkID, in.Book.EditionID = work.ID, ed.ID
	in.KeepUnresolvedEdition = ed.ID == 0 && (forceWorkOnly || hasEditionIdentifier(data.Edition))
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
		rc.Merge = buildImportedBookWithWorkOnly(res.work, res.ed, item.data, res.forceWorkOnly)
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
	w, ok := c.lookupWorkByKeyOrAlias(key)
	ed := data.Edition
	match, found, conflict := c.matchImportIdentifier(ed)
	if conflict {
		return model.Work{}, model.Edition{}, store.ErrConflict
	}
	if found {
		if ok && match.WorkID == w.ID {
			return w, match, nil
		}
		// Explicitly creating a separate work cannot claim an existing identifier.
		return model.Work{}, model.Edition{}, store.ErrConflict
	}
	if ed.OpenLibraryKey != "" {
		if existing, exists := c.st.FindEditionByOpenLibraryKey(ed.OpenLibraryKey); exists {
			if ok && existing.WorkID == w.ID {
				return w, existing, nil
			}
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}
	if !ok {
		candWork := data.Work
		candWork.Key = key
		if err := candWork.Validate(); err != nil {
			return model.Work{}, model.Edition{}, err
		}
		candEd := ed
		candEd.WorkID = 1
		if err := candEd.Validate(); err != nil {
			return model.Work{}, model.Edition{}, err
		}
		var err error
		w, err = c.st.PutWork(candWork)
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
		data.RawTitle, data.RawAuthors = title, authors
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
		rawUID := get("isbn/uid")
		data.RawTitle, data.RawAuthors = title, authors
		data.RawISBN = model.CleanISBN(rawUID)
		setImportISBN(&data.Edition, data.RawISBN)
		data.Edition.ASIN = asin(rawUID)
		data.Edition.Contributors = importContributors(get("contributors"))
		data.RawFormat, data.RawStatus = get("format"), get("read status")
		data.Reading.Book.Rating, _ = model.ParseRating(get("star rating"))
		data.Reading.Text.ReviewText = cleanReview(get("review"))
		data.Reading.Text.ContentWarningNote = cleanReview(get("content warning description"))
		dateAdded = importDate(get("date added"))
		yearPublished, pageCount = get("publication year"), get("number of pages")
		owned = parseOwned(get("owned?"))
		data.Reading.Shelves = importShelves(get("tags"), false)
		data.Reading.Reads = storyDates(get("dates read"), importStatus(data.RawStatus))
	}
	data.Work.Title = model.NormalizeWhitespace(title)
	if source == model.ImportStoryGraphCSV {
		data.Work.Authors = cleanStrings(recombineDumasAuthorParts(strings.Split(authors, ","), ", "))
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

var reDArtagnanDerivative = regexp.MustCompile(`\b(?:manga|graphic novel|comics?|adaptation|retelling|abridged|study guide|sparknotes|cliffsnotes|summary|analysis)\b`)

func recombineDumasAuthorParts(parts []string, sep string) []string {
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		f := foldMatch(p)
		if f == "" {
			continue
		}
		if len(out) > 0 {
			switch f {
			case "fils", "jr", "pere", "sr":
				out[len(out)-1] += sep + p
				continue
			}
			if foldMatch(out[len(out)-1]) == "dumas" && slices.Contains(strings.Fields(f), "alexandre") {
				out[len(out)-1] += sep + p
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

func isAlexandreDumasData(data importData) bool {
	var candidates []string
	if strings.TrimSpace(data.RawAuthors) != "" {
		candidates = recombineDumasAuthorParts(strings.Split(data.RawAuthors, ","), " ")
	} else {
		candidates = recombineDumasAuthorParts(data.Work.Authors, " ")
	}
	for _, a := range candidates {
		f := foldMatch(a)
		if f == "" {
			continue
		}
		toks := strings.Fields(f)
		if slices.Contains(toks, "fils") || slices.Contains(toks, "jr") {
			continue
		}
		if slices.Contains(toks, "alexandre") && slices.Contains(toks, "dumas") {
			return true
		}
	}
	return false
}

func isDArtagnanExcludedDerivative(data importData) bool {
	if data.Edition.Abridged == model.AbridgedYes {
		return true
	}
	for _, raw := range []string{data.RawTitle, data.Work.Title, data.RawFormat} {
		if raw == "" {
			continue
		}
		if isDerivativeTitle(raw) {
			return true
		}
		if f := foldMatch(raw); f != "" && reDArtagnanDerivative.MatchString(f) {
			return true
		}
	}
	return false
}

func dArtagnanSplitKeyTarget(key string) string {
	switch model.NormalizeOLWorkKey(key) {
	case "/works/OL36371W", "/works/OL36787W":
		return "/works/OL36738W"
	default:
		return ""
	}
}

func dArtagnanSplitTargetForWork(w model.Work) string {
	if target := dArtagnanSplitKeyTarget(w.Key); target != "" {
		return target
	}
	for _, k := range w.MergedOLKeys {
		if target := dArtagnanSplitKeyTarget(k); target != "" {
			return target
		}
	}
	return ""
}

func isDArtagnanCanonicalKey(key string) bool {
	switch model.NormalizeOLWorkKey(key) {
	case "/works/OL36861W", "/works/OL36462W", "/works/OL36738W":
		return true
	default:
		return false
	}
}

func isCanonicalDArtagnanWork(w model.Work) bool {
	if isDArtagnanCanonicalKey(w.Key) {
		return true
	}
	for _, k := range w.MergedOLKeys {
		if isDArtagnanCanonicalKey(k) {
			return true
		}
	}
	return false
}

func isDArtagnanWork(w model.Work) bool {
	if isCanonicalDArtagnanWork(w) || dArtagnanSplitKeyTarget(w.Key) != "" {
		return true
	}
	for _, k := range w.MergedOLKeys {
		if dArtagnanSplitKeyTarget(k) != "" {
			return true
		}
	}
	return false
}

func hasStrippedDerivativeMarker(data importData) bool {
	if isDerivativeTitle(data.RawTitle) && !isDerivativeTitle(data.Work.Title) {
		return true
	}
	rawFold := foldMatch(data.RawTitle)
	if rawFold == "" || !reDArtagnanDerivative.MatchString(rawFold) {
		return false
	}
	return !reDArtagnanDerivative.MatchString(foldMatch(data.Work.Title))
}

func isBlockedDerivativeTitleFallback(data importData) bool {
	if isAlexandreDumasData(data) && isDArtagnanExcludedDerivative(data) {
		return true
	}
	return hasStrippedDerivativeMarker(data)
}

func isDArtagnanSubtitleRejected(data importData) bool {
	if !isAlexandreDumasData(data) || dArtagnanCanonicalKey(data) != "" {
		return false
	}
	return dArtagnanTitleCanonicalKey(mainTitle(cleanSearchTitle(data.Work.Title))) != ""
}

func filterDArtagnanArchiveRecs(recs []olarchive.WorkRecord, data importData) []olarchive.WorkRecord {
	blockDArtagnanWorks := isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == ""
	subtitleRejected := isDArtagnanSubtitleRejected(data)
	if !blockDArtagnanWorks && !subtitleRejected {
		return recs
	}
	foldedFull := foldMatch(data.Work.Title)
	out := make([]olarchive.WorkRecord, 0, len(recs))
	for _, rec := range recs {
		key := archiveWorkKey(rec.OLWorkNum)
		if (blockDArtagnanWorks && isDArtagnanCanonicalKey(key)) || (subtitleRejected && dArtagnanSplitKeyTarget(key) != "") {
			continue
		}
		if subtitleRejected {
			exact := foldedFull != "" && foldMatch(rec.Title) == foldedFull
			if !exact {
				for _, ed := range rec.Editions {
					if ed.Title != "" && foldMatch(ed.Title) == foldedFull {
						exact = true
						break
					}
				}
			}
			if !exact {
				continue
			}
		}
		out = append(out, rec)
	}
	return out
}

func filterDArtagnanRemoteHits(hits []SearchHit, data importData) []SearchHit {
	blockDArtagnanWorks := isAlexandreDumasData(data) && dArtagnanCanonicalKey(data) == ""
	subtitleRejected := isDArtagnanSubtitleRejected(data)
	if !blockDArtagnanWorks && !subtitleRejected {
		return hits
	}
	foldedFull := foldMatch(data.Work.Title)
	out := make([]SearchHit, 0, len(hits))
	for _, h := range hits {
		if (blockDArtagnanWorks && isCanonicalDArtagnanWork(h.Work)) || (subtitleRejected && isDArtagnanWork(h.Work)) {
			continue
		}
		if subtitleRejected {
			exact := foldedFull != "" && (foldMatch(h.Work.Title) == foldedFull ||
				(h.Edition.Title != "" && foldMatch(h.Edition.Title) == foldedFull))
			if !exact {
				continue
			}
		}
		out = append(out, h)
	}
	return out
}

// dArtagnanCanonicalKey maps Alexandre Dumas's D'Artagnan Romances splits onto
// the canonical 3-volume Standard Ebooks Open Library works. Returns "" when
// the row is not an eligible D'Artagnan volume.
func dArtagnanCanonicalKey(data importData) string {
	if isDArtagnanExcludedDerivative(data) || !isAlexandreDumasData(data) {
		return ""
	}
	if target := dArtagnanSplitKeyTarget(data.Work.Key); target != "" {
		return target
	}
	return dArtagnanTitleCanonicalKey(data.Work.Title)
}

func dArtagnanTitleCanonicalKey(title string) string {
	folded := foldMatch(cleanSearchTitle(title))
	switch folded {
	case "the three musketeers",
		"les trois mousquetaires":
		return "/works/OL36861W"
	case "twenty years after",
		"twenty years after a sequel to the three musketeers",
		"vingt ans apres",
		"blood royal",
		"blood royal or the son of milady",
		"blood royal the son of milady":
		return "/works/OL36462W"
	case "the vicomte de bragelonne",
		"the vicomte of bragelonne",
		"the vicomte de bragelonne ten years later",
		"the vicomte of bragelonne ten years later",
		"the vicomte de bragelonne or ten years later",
		"the vicomte of bragelonne or ten years later",
		"the vicomte de bragelonne louise de la valliere",
		"the vicomte of bragelonne louise de la valliere",
		"the vicomte de bragelonne the man in the iron mask",
		"the vicomte of bragelonne the man in the iron mask",
		"ten years later",
		"le vicomte de bragelonne",
		"le vicomte de bragelonne ou dix ans plus tard",
		"le vicomte de bragelonne dix ans plus tard",
		"louise de la valliere",
		"louise de la valliere or the love of bragelonne",
		"the man in the iron mask",
		"le masque de fer":
		return "/works/OL36738W"
	default:
		return ""
	}
}

func isDArtagnanWorkOnlyMatch(work model.Work, ed model.Edition, data importData) bool {
	if ed.ID != 0 {
		return false
	}
	targetKey := dArtagnanCanonicalKey(data)
	if targetKey == "" {
		return false
	}
	if model.NormalizeOLWorkKey(work.Key) == targetKey {
		return true
	}
	for _, k := range work.MergedOLKeys {
		if model.NormalizeOLWorkKey(k) == targetKey {
			return true
		}
	}
	return false
}

func (c *Catalog) overrideDArtagnanResolvedWork(data importData, w model.Work) (model.Work, bool) {
	if isDArtagnanExcludedDerivative(data) || !isAlexandreDumasData(data) {
		return model.Work{}, false
	}
	targetKey := dArtagnanSplitTargetForWork(w)
	if targetKey == "" {
		return model.Work{}, false
	}
	canonical, ok := c.lookupWorkByKeyOrAlias(targetKey)
	if !ok || canonical.ID == 0 || canonical.ID == w.ID {
		return model.Work{}, false
	}
	return canonical, true
}

func (c *Catalog) matchDArtagnanCanonical(data importData) (model.Work, bool) {
	targetKey := dArtagnanCanonicalKey(data)
	if targetKey == "" {
		return model.Work{}, false
	}
	return c.lookupWorkByKeyOrAlias(targetKey)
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
	if after, ok := strings.CutPrefix(s, "ASIN"); ok {
		s = strings.TrimLeft(after, " \t:-")
	}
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
	contributors = regexp.MustCompile(`\s*([^()]+?)\s*\(([^()]+)\)\s*[,;]?\s*`)
	reviewBreaks = regexp.MustCompile(`(?i)<\s*(?:br\s*/?|/\s*(?:div|p|li)\s*)>`)
	reviewTags   = regexp.MustCompile(`(?is)<!--.*?-->|</?[a-z][a-z0-9]*(?:\s[^>]*|/?)>`)
)

func titleSeries(title string) (string, []string, []string) {
	base, refs := service.SplitTitleSeries(title)
	if len(refs) == 0 {
		return base, nil, nil
	}
	names := make([]string, len(refs))
	positions := make([]string, len(refs))
	for i, ref := range refs {
		names[i] = ref.Name
		positions[i] = ref.Number
	}
	return base, names, positions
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

func parseOwned(s string) bool {
	switch normalized(s) {
	case "yes", "true":
		return true
	default:
		return false
	}
}

func skippedStoryGraphLegacyCols(get func(string) string) uint8 {
	var mask uint8
	if get("moods") != "" {
		mask |= model.SkipColMoods
	}
	if get("pace") != "" {
		mask |= model.SkipColPace
	}
	if get("character- or plot-driven?") != "" {
		mask |= model.SkipColFocus
	}
	if get("strong character development?") != "" {
		mask |= model.SkipColStrongDev
	}
	if get("loveable characters?") != "" {
		mask |= model.SkipColLoveable
	}
	if get("diverse characters?") != "" {
		mask |= model.SkipColDiverse
	}
	if get("flaws of characters a main focus?") != "" {
		mask |= model.SkipColFlawed
	}
	return mask
}
