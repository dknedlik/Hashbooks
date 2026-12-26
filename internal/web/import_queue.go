package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	defaultImportWorkers   = 2
	defaultImportQueueSize = 64
	restartInterruptedMsg  = "Interrupted by server restart; please re-upload CSV"
	rematchInterruptedMsg  = "Re-match interrupted by server restart; you can re-run it."
)

var (
	errImportQueueClosed = errors.New("import queue is shutting down")
	errImportQueueFull   = errors.New("import queue is full")
	errCSVTooLarge       = errors.New("CSV file exceeds size limit")
)

type importLiveState struct {
	Running     bool
	Processed   uint32
	Total       uint32
	Matched     uint32
	NeedsReview uint32
	Skipped     uint32
}

type importTask struct {
	userID          uint32
	jobID           uint32
	rematch         bool
	unresolvedTotal uint32
	csvPath         string
}

type importQueue struct {
	st        *store.Store
	cat       *catalog.Catalog
	dir       string
	workers   int
	now       func() time.Time
	tasks     chan importTask
	ctx       context.Context
	cancel    context.CancelFunc
	feederWG  sync.WaitGroup
	wg        sync.WaitGroup
	closeOnce sync.Once

	mu             sync.Mutex
	closed         bool
	pendingOrder   []uint32
	activeProgress map[uint32]importLiveState
	userActive     map[uint32]uint32 // userID -> jobID (0 means slot reserved before job creation)
	userTaskCount  map[uint32]int    // userID -> queued or running tasks
}

func defaultImportDir() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(os.TempDir(), fmt.Sprintf("hashbooks-imports-%d-%s", os.Getpid(), hex.EncodeToString(b[:])))
}

func newImportQueue(st *store.Store, cat *catalog.Catalog, dir string, workers, queueSize int, now func() time.Time) (*importQueue, error) {
	if workers <= 0 {
		workers = defaultImportWorkers
	}
	if queueSize <= 0 {
		queueSize = defaultImportQueueSize
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create import staging dir %q: %w", dir, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	q := &importQueue{
		st:             st,
		cat:            cat,
		dir:            dir,
		workers:        workers,
		now:            now,
		tasks:          make(chan importTask, queueSize),
		ctx:            ctx,
		cancel:         cancel,
		activeProgress: make(map[uint32]importLiveState),
		userActive:     make(map[uint32]uint32),
		userTaskCount:  make(map[uint32]int),
	}
	return q, nil
}

func (q *importQueue) start() {
	for range q.workers {
		q.wg.Add(1)
		go q.worker()
	}
}

func (q *importQueue) csvPath(jobID uint32) string {
	return filepath.Join(q.dir, fmt.Sprintf("job-%d.csv", jobID))
}

// stageCSVFromReader streams the uploaded CSV atomically with 0600 permissions inside q.dir,
// rejecting payloads exceeding maxBytes without buffering the entire file in memory.
func (q *importQueue) stageCSVFromReader(jobID uint32, r io.Reader, maxBytes int64) (string, error) {
	if err := os.MkdirAll(q.dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(q.dir, fmt.Sprintf(".job-%d-*.tmp", jobID))
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	written, err := io.Copy(tmp, io.LimitReader(r, maxBytes+1))
	if err != nil {
		_ = tmp.Close()
		return "", err
	}
	if written > maxBytes {
		_ = tmp.Close()
		return "", errCSVTooLarge
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	finalPath := q.csvPath(jobID)
	if err := os.Rename(tmpName, finalPath); err != nil {
		return "", err
	}
	cleanup = false
	return finalPath, nil
}

func (q *importQueue) tryReserveUser(userID uint32) (existingJobID uint32, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, false
	}
	if id, exists := q.userActive[userID]; exists {
		return id, false
	}
	q.userActive[userID] = 0
	return 0, true
}

func (q *importQueue) releaseUser(userID, expectedJobID uint32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if id, exists := q.userActive[userID]; exists && id == expectedJobID {
		delete(q.userActive, userID)
	}
}

func (q *importQueue) enqueueReserved(task importTask) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		if id, exists := q.userActive[task.userID]; exists && id == 0 {
			delete(q.userActive, task.userID)
		}
		return errImportQueueClosed
	}
	select {
	case q.tasks <- task:
		q.userActive[task.userID] = task.jobID
		q.userTaskCount[task.userID]++
		q.pendingOrder = append(q.pendingOrder, task.jobID)
		return nil
	default:
		if id, exists := q.userActive[task.userID]; exists && id == 0 {
			delete(q.userActive, task.userID)
		}
		return errImportQueueFull
	}
}

func (q *importQueue) status(jobID uint32) (queuePos int, live importLiveState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if st, ok := q.activeProgress[jobID]; ok {
		return 0, st
	}
	if idx := slices.Index(q.pendingOrder, jobID); idx >= 0 {
		return idx + 1, importLiveState{}
	}
	return 0, importLiveState{}
}

func (q *importQueue) worker() {
	defer q.wg.Done()
	for task := range q.tasks {
		if q.ctx.Err() != nil {
			q.clearTask(task)
			continue
		}
		q.markRunning(task)
		q.runTask(task)
		q.clearTask(task)
	}
}

func (q *importQueue) markRunning(task importTask) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if idx := slices.Index(q.pendingOrder, task.jobID); idx >= 0 {
		q.pendingOrder = slices.Delete(q.pendingOrder, idx, idx+1)
	}
	st := importLiveState{Running: true}
	if task.rematch {
		st.Total = task.unresolvedTotal
	}
	q.activeProgress[task.jobID] = st
}

func (q *importQueue) updateProgress(jobID uint32, p catalog.ImportProgress) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.activeProgress[jobID] = importLiveState{
		Running:     true,
		Processed:   p.MatchedRows + p.NeedsReviewRows + p.SkippedRows,
		Total:       p.TotalRows,
		Matched:     p.MatchedRows,
		NeedsReview: p.NeedsReviewRows,
		Skipped:     p.SkippedRows,
	}
}

func (q *importQueue) updateRematchProgress(jobID, processed, total uint32, p catalog.ImportProgress) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.activeProgress[jobID] = importLiveState{
		Running:     true,
		Processed:   processed,
		Total:       total,
		Matched:     p.MatchedRows,
		NeedsReview: p.NeedsReviewRows,
		Skipped:     p.SkippedRows,
	}
}

func (q *importQueue) clearTask(task importTask) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if idx := slices.Index(q.pendingOrder, task.jobID); idx >= 0 {
		q.pendingOrder = slices.Delete(q.pendingOrder, idx, idx+1)
	}
	delete(q.activeProgress, task.jobID)
	if c := q.userTaskCount[task.userID]; c > 1 {
		q.userTaskCount[task.userID] = c - 1
	} else {
		delete(q.userTaskCount, task.userID)
		if id, exists := q.userActive[task.userID]; exists && id != 0 {
			delete(q.userActive, task.userID)
		}
	}
}

func (q *importQueue) runTask(task importTask) {
	if task.rematch {
		var processed uint32
		rematchProgress := func(p catalog.ImportProgress) {
			processed++
			q.updateRematchProgress(task.jobID, processed, task.unresolvedTotal, p)
		}
		_, _ = q.cat.ReRunImportReview(q.ctx, task.userID, task.jobID, rematchProgress)
		return
	}
	onProgress := func(p catalog.ImportProgress) {
		q.updateProgress(task.jobID, p)
	}
	csvPath := task.csvPath
	if csvPath == "" {
		csvPath = q.csvPath(task.jobID)
	}
	f, err := os.Open(csvPath)
	if err != nil {
		_ = q.failJob(task.userID, task.jobID, err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	job, err := q.cat.RunImportForJob(q.ctx, task.userID, task.jobID, f, onProgress)
	if err == nil {
		if job.Status == model.ImportCompleted || job.Status == model.ImportNeedsReview || job.Status == model.ImportFailed {
			_ = os.Remove(csvPath)
		}
		return
	}
	if errors.Is(err, context.Canceled) {
		// Job never started before shutdown or was canceled; preserve staged CSV.
		return
	}
	if errors.Is(err, store.ErrConflict) {
		q.handleConflict(task, csvPath)
		return
	}
	if job.ID == 0 {
		// Hydration/store/lookup error before job started (including raw I/O errors); preserve staged CSV for recovery.
		return
	}
	// Only remove the staged CSV once a terminal status is durably persisted in the store.
	if q.failJob(task.userID, task.jobID, err.Error()) == nil && !errors.Is(err, store.ErrCorrupt) && !errors.Is(err, os.ErrClosed) {
		_ = os.Remove(csvPath)
	}
}

func (q *importQueue) recountJob(userID uint32, job *model.ImportJob) error {
	var total, matched, needsReview, skipped uint32
	err := q.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportRows(job.ID, func(r model.ImportRow) bool {
			total++
			switch r.Status {
			case model.ImportRowMatched:
				matched++
			case model.ImportRowSkipped:
				skipped++
			default:
				needsReview++
			}
			return true
		})
		return nil
	})
	if err != nil {
		return err
	}
	job.TotalRows = total
	job.MatchedRows = matched
	job.NeedsReviewRows = needsReview
	job.SkippedRows = skipped
	return nil
}

func (q *importQueue) failJob(userID, jobID uint32, msg string) error {
	var job model.ImportJob
	err := q.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == jobID {
				job = j
				return false
			}
			return true
		})
		return nil
	})
	if err != nil {
		return err
	}
	if job.ID == 0 {
		return store.ErrNotFound
	}
	if job.Status == model.ImportCompleted || job.Status == model.ImportNeedsReview || job.Status == model.ImportFailed {
		return nil
	}
	job.Status = model.ImportFailed
	job.ErrorText = msg
	job.CompletedAt = q.now().Unix()
	_, err = q.st.PutImportJob(userID, job)
	return err
}

func (q *importQueue) interruptJob(userID uint32, job model.ImportJob, csvPath string, hasCSV bool) error {
	isInterruptedRematch := !hasCSV && job.TotalRows > 0 && job.NeedsReviewRows > 0
	if isInterruptedRematch {
		job.Status = model.ImportNeedsReview
		job.ErrorText = rematchInterruptedMsg
	} else {
		job.Status = model.ImportFailed
		job.ErrorText = restartInterruptedMsg
	}
	job.CompletedAt = q.now().Unix()
	if _, err := q.st.PutImportJob(userID, job); err != nil {
		return err
	}
	if hasCSV {
		_ = os.Remove(csvPath)
	}
	return nil
}

func (q *importQueue) handleConflict(task importTask, csvPath string) {
	var job model.ImportJob
	var hasRows bool
	err := q.st.ViewLibrary(task.userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			if j.ID == task.jobID {
				job = j
				return false
			}
			return true
		})
		if job.ID == 0 {
			return nil
		}
		v.ImportRows(task.jobID, func(model.ImportRow) bool {
			hasRows = true
			return false
		})
		return nil
	})
	if err != nil || job.ID == 0 {
		// Store/lookup error or missing job; preserve staged CSV.
		return
	}
	if job.Status == model.ImportPending && (job.TotalRows > 0 || hasRows) {
		if q.recountJob(task.userID, &job) != nil {
			return
		}
		_ = q.interruptJob(task.userID, job, csvPath, true)
	}
	// Otherwise the job is actively running under another worker or already terminal; preserve staged CSV.
}

func (q *importQueue) recoverPendingImports() error {
	var pendingTasks []importTask
	for _, userID := range q.st.ActiveImportUsers() {
		var jobs []model.ImportJob
		err := q.st.ViewLibrary(userID, func(v store.LibraryView) error {
			v.ImportJobs(func(j model.ImportJob) bool {
				if j.Status == model.ImportPending || j.Status == model.ImportRunning {
					jobs = append(jobs, j)
				}
				return true
			})
			return nil
		})
		if err != nil {
			// Do not silently skip or discard staged CSVs on hydration/store errors.
			return fmt.Errorf("recover pending imports for user %d: %w", userID, err)
		}
		for _, job := range jobs {
			csvPath := q.csvPath(job.ID)
			info, statErr := os.Stat(csvPath)
			hasCSV := statErr == nil && !info.IsDir()
			switch job.Status {
			case model.ImportRunning:
				if err := q.recountJob(userID, &job); err != nil {
					return fmt.Errorf("recount running import %d for user %d: %w", job.ID, userID, err)
				}
				if err := q.interruptJob(userID, job, csvPath, hasCSV); err != nil {
					return fmt.Errorf("update running import %d for user %d: %w", job.ID, userID, err)
				}
			case model.ImportPending:
				prevTotal := job.TotalRows
				if err := q.recountJob(userID, &job); err != nil {
					return fmt.Errorf("recount pending import %d for user %d: %w", job.ID, userID, err)
				}
				if !hasCSV || prevTotal > 0 || job.TotalRows > 0 {
					if err := q.interruptJob(userID, job, csvPath, hasCSV); err != nil {
						return fmt.Errorf("update pending import %d for user %d: %w", job.ID, userID, err)
					}
					continue
				}
				pendingTasks = append(pendingTasks, importTask{userID: userID, jobID: job.ID, csvPath: csvPath})
			}
		}
	}
	if len(pendingTasks) == 0 {
		return nil
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return errImportQueueClosed
	}
	for _, task := range pendingTasks {
		if _, exists := q.userActive[task.userID]; !exists {
			q.userActive[task.userID] = task.jobID
		}
		q.userTaskCount[task.userID]++
		q.pendingOrder = append(q.pendingOrder, task.jobID)
	}
	q.feederWG.Add(1)
	q.mu.Unlock()
	go func(tasks []importTask) {
		defer q.feederWG.Done()
		for i, task := range tasks {
			select {
			case q.tasks <- task:
			case <-q.ctx.Done():
				for _, rem := range tasks[i:] {
					q.clearTask(rem)
				}
				return
			}
		}
	}(pendingTasks)
	return nil
}

func (q *importQueue) close() {
	q.closeOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		q.cancel()
		q.mu.Unlock()
		q.feederWG.Wait()
		close(q.tasks)
		q.wg.Wait()
	})
}
