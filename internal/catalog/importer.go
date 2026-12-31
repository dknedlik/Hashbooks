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
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

const (
	maxCSV                   = 25 << 20
	maxCSVColumns            = 128
	maxCSVRecordBytes        = 256 << 10
	maxImportRows            = 25_000
	maxImportedReads         = 100
	importParseBatchMaxRows  = 64
	importParseBatchMaxBytes = 256 << 10
	importCommitMaxItems     = 64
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
	RawISBN10                     string `json:"RawISBN10,omitempty"`
	RawISBN13                     string `json:"RawISBN13,omitempty"`
	Disagreement                  bool   `json:"Disagreement,omitempty"`
	DisagreementMsg               string `json:"DisagreementMsg,omitempty"`
	IDStatus                      string `json:"IDStatus,omitempty"`
	ResolveMethod                 string `json:"ResolveMethod,omitempty"`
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
	route           string
	method          string
	work            model.Work
	ed              model.Edition
	formatOverride  model.Format
	status          model.ImportRowStatus
	idClass         importIDClass
	disagreement    bool
	disagreementMsg string
	forceWorkOnly   bool
	done            bool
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
		c.precheckImportDisagreement(&data)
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

// processImportItems runs the deterministic, 100% local Golden v2 4-step
// import resolver across all parsed rows (zero outbound HTTP requests) and
// commits resolved rows in ascending CSV order via batched WAL chunks.
func (c *Catalog) processImportItems(ctx context.Context, job *model.ImportJob, items []parsedImportRow, rematch bool, onProgress func(ImportProgress)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	results := make([]importMatchResult, len(items))
	trace := os.Getenv("HB_IMPORT_TRACE") == "1"
	var initialWorks int64
	if trace {
		initialWorks = c.st.Stats().Works
	}

	progressJob := *job
	if !rematch && progressJob.TotalRows == 0 {
		progressJob.TotalRows = uint32(len(items))
	}
	if !rematch && onProgress != nil {
		onProgress(ImportProgress{ImportJob: progressJob})
	}

	localCache := make(map[string]userLocalWorkPair)
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := c.resolveImportRowV2(job.UserID, item.data, localCache)
		if err != nil {
			return err
		}
		results[i] = res
		if onProgress != nil {
			if rematch && item.row.Status != model.ImportRowMatched && item.row.Status != model.ImportRowSkipped && progressJob.NeedsReviewRows > 0 {
				progressJob.NeedsReviewRows--
			}
			countImportRow(&progressJob, res.status)
			onProgress(ImportProgress{
				ImportJob: progressJob,
				RowIndex:  item.row.RowIndex,
				RowStatus: res.status,
			})
		}
	}

	// Commit all resolved rows in ascending CSV order via chunked opBatch commits.
	nextCommit := 0
	for nextCommit < len(items) {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(nextCommit+importCommitMaxItems, len(items))
		batchLen := end - nextCommit
		commits := make([]service.ImportedRowCommit, batchLen)
		for i := range batchLen {
			idx := nextCommit + i
			commits[i] = buildImportedRowCommit(job.UserID, items[idx], results[idx])
		}
		committed, err := c.svc.CommitImportedChunk(ctx, job.UserID, commits)
		if err != nil {
			return err
		}
		if committed <= 0 || committed > batchLen {
			return fmt.Errorf("unexpected import chunk commit count %d for %d items", committed, batchLen)
		}
		for i := range committed {
			idx := nextCommit + i
			if rematch && items[idx].row.Status != model.ImportRowMatched && items[idx].row.Status != model.ImportRowSkipped && job.NeedsReviewRows > 0 {
				job.NeedsReviewRows--
			}
			countImportRow(job, results[idx].status)
		}
		nextCommit += committed
	}

	if trace {
		traceImport(job.ID, rematch, initialWorks, items, results)
	}
	return ctx.Err()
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

// ReRunImportReview re-runs the deterministic local Golden v2 matcher across
// all unresolved rows (unmatched, ambiguous, or pending) in an existing stored
// import job.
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

func hasEditionIdentifier(ed model.Edition) bool {
	return ed.ISBN13 != "" || ed.ISBN10 != "" || ed.ASIN != ""
}

// matchLocalImport resolves a single importData row strictly against local L1
// (Steps 0-3 without user-local writes) for callers/tests inspecting L1 matching.
func (c *Catalog) matchLocalImport(data importData) (model.Work, model.Edition, model.ImportRowStatus, bool) {
	// Run Steps 0-3 read-only (userID=0 disables Step 4 L2 and user-local creation).
	idInfo := classifyImportIdentifiers(data)
	rc := prepareResolveContext(data)
	// Step 1: Concrete L1 identifiers.
	if idInfo.class == idClassValidISBN || idInfo.asin != "" || idInfo.goodreadsID != "" {
		res, err := c.resolveImportRowV2(0, data, nil)
		if err == nil && res.status != model.ImportRowUnmatched {
			return res.work, res.ed, res.status, true
		}
		return model.Work{}, model.Edition{}, 0, false
	}
	// Step 3: Title aliases / unseeded L1 fallback.
	titleRes := c.resolveTitleOnly(data, rc, idInfo)
	if titleRes.status == model.ImportRowAmbiguous {
		return model.Work{}, model.Edition{}, model.ImportRowAmbiguous, true
	}
	if titleRes.status == model.ImportRowMatched && titleRes.workID != 0 {
		if w, ok := c.st.GetWork(titleRes.workID); ok {
			var ed model.Edition
			if titleRes.method != "dartagnan_title_alias" {
				ed = c.pickMatchingFormatEdition(w.ID, data.Edition.Format)
			}
			return w, ed, model.ImportRowMatched, true
		}
	}
	return model.Work{}, model.Edition{}, 0, false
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
	n := FoldMatch(name)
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

	cleaned := CleanSearchTitle(rawTitle)
	main := MainTitle(cleaned)
	if main == "" {
		main = cleaned
	}
	alts := AlternateTitles(rawTitle)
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
	if FoldMatch(cleaned) != FoldMatch(rawTitle) {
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

	rawIsDeriv := IsDerivativeTitle(rawTitle)
	foldedRaw := FoldMatch(rawTitle)
	foldedClean := FoldMatch(cleaned)
	foldedMain := FoldMatch(main)
	titleRankOf := func(t string) int {
		if t == "" {
			return 2
		}
		tf := FoldMatch(t)
		if tf == "" {
			return 2
		}
		if (foldedRaw != "" && tf == foldedRaw) || (foldedClean != "" && tf == foldedClean) {
			return 0
		}
		tm := FoldMatch(MainTitle(t))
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
			aDeriv, bDeriv := IsDerivativeTitle(a.Title), IsDerivativeTitle(b.Title)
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
	return buildImportedBookWithOptions(work, ed, data, model.FormatUnknown, isDArtagnanWorkOnlyMatch(work, ed, data))
}

func buildImportedBookWithOptions(work model.Work, ed model.Edition, data importData, formatOverride model.Format, forceWorkOnly bool) service.ImportedBook {
	in := data.Reading
	in.Book.WorkID, in.Book.EditionID = work.ID, ed.ID
	if formatOverride != model.FormatUnknown {
		in.Book.FormatOverride = formatOverride
	}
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
	// Store.putImportRow treats RawJSON as immutable once persisted in Pass 1
	// (empty RawJSON retains the Pass 1 value). Never write a different non-empty RawJSON here.
	if res.status == model.ImportRowMatched && !res.disagreement && (res.ed.ID != 0 || !hasEditionIdentifier(item.data.Edition)) {
		row.RawJSON = ""
	}
	rc := service.ImportedRowCommit{Row: row}
	if res.work.ID != 0 {
		rc.HasMerge = true
		rc.Merge = buildImportedBookWithOptions(res.work, res.ed, item.data, res.formatOverride, res.forceWorkOnly)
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

// createLocal creates a private user-local Work and single user-local
// ReferenceEdition for row.UserID without ever mutating global L1.
func (c *Catalog) createLocal(row model.ImportRow, data importData) (model.Work, model.Edition, error) {
	key := fmt.Sprintf("import:%d:%d", row.JobID, row.RowIndex)
	if existing, ok := c.findUserLocalWorkPair(row.UserID, key); ok {
		return existing.work, existing.ed, nil
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if existing, ok := c.findUserLocalWorkPair(row.UserID, key); ok {
		return existing.work, existing.ed, nil
	}

	ed := data.Edition
	if hasConflictingRowISBNs(ed) {
		return model.Work{}, model.Edition{}, store.ErrConflict
	}
	// Explicitly creating a separate work cannot claim an identifier already owned in global L1.
	if ed.ISBN13 != "" {
		if _, found := c.localISBN(ed.ISBN13); found {
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}
	if ed.ISBN10 != "" {
		if _, found := c.localISBN(ed.ISBN10); found {
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}
	if ed.ASIN != "" {
		if _, found := c.st.FindEditionByASIN(ed.ASIN); found {
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}
	if ed.GoodreadsID != "" {
		if _, found := c.st.FindEditionByGoodreadsID(ed.GoodreadsID); found {
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}
	if ed.OpenLibraryKey != "" {
		if _, found := c.st.FindEditionByOpenLibraryKey(ed.OpenLibraryKey); found {
			return model.Work{}, model.Edition{}, store.ErrConflict
		}
	}

	candWork := data.Work
	candWork.OwnerUserID = row.UserID
	candWork.Key = key
	if err := candWork.Validate(); err != nil {
		return model.Work{}, model.Edition{}, err
	}
	candEd := ed
	candEd.OwnerUserID = row.UserID
	candEd.Flags = model.EditionFlagReference
	candEd.CoverSHA256 = [32]byte{}
	candEd.OpenLibraryCoverID = 0
	candEd.WorkID = 1
	if err := candEd.Validate(); err != nil {
		return model.Work{}, model.Edition{}, err
	}
	w, err := c.st.PutWork(candWork)
	if err != nil {
		return w, model.Edition{}, err
	}
	if len(data.Series) > 0 {
		if err := c.st.PutWorkMeta(model.WorkMeta{WorkID: w.ID, SeriesName: strings.Join(data.Series, "; "),
			SeriesPosition: strings.Join(data.SeriesNumbers, "; ")}); err != nil {
			return w, model.Edition{}, err
		}
	}
	candEd.WorkID = w.ID
	savedEd, err := c.st.PutEdition(candEd)
	return w, savedEd, err
}

func normalizeImport(source model.ImportSource, get func(string) string) importData {
	data := importData{}
	title, authors := get("title"), get("authors")
	var extraAuthors string
	var owned bool
	var dateAdded model.Date
	var yearPublished, pageCount string
	var readCount uint32
	if source == model.ImportGoodreadsCSV {
		authors = get("author")
		extraAuthors = get("additional authors")
		data.RawTitle, data.RawAuthors = title, authors
		if strings.TrimSpace(extraAuthors) != "" {
			if data.RawAuthors != "" {
				data.RawAuthors += ", " + extraAuthors
			} else {
				data.RawAuthors = extraAuthors
			}
		}
		data.RawISBN10 = model.CleanISBN(get("isbn"))
		data.RawISBN13 = model.CleanISBN(get("isbn13"))
		data.RawISBN = first(data.RawISBN13, data.RawISBN10)
		setImportISBN(&data.Edition, data.RawISBN10)
		setImportISBN(&data.Edition, data.RawISBN13)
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
		data.Work.Authors = cleanStrings(RecombineDumasAuthorParts(strings.Split(authors, ","), ", "))
	} else {
		list := []string{authors}
		if strings.TrimSpace(extraAuthors) != "" {
			list = append(list, strings.Split(extraAuthors, ",")...)
		}
		data.Work.Authors = cleanStrings(list)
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

func dArtagnanCanonicalKey(data importData) string {
	if IsDArtagnanExcludedDerivative(data.RawTitle, data.Work.Title, data.RawFormat, data.Edition.Abridged) ||
		!IsAlexandreDumas(data.RawAuthors, data.Work.Authors) {
		return ""
	}
	if target := DArtagnanSplitKeyTarget(data.Work.Key); target != "" {
		return target
	}
	return DArtagnanTitleCanonicalKey(data.Work.Title)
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
