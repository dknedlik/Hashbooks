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
	errUserImportActive  = errors.New("user already has an active import")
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
	wg        sync.WaitGroup
	closeOnce sync.Once

	mu             sync.Mutex
	closed         bool
	pendingOrder   []uint32
	activeProgress map[uint32]importLiveState
	userActive     map[uint32]uint32 // userID -> jobID (0 means slot reserved before job creation)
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
		q.pendingOrder = append(q.pendingOrder, task.jobID)
		return nil
	default:
		if id, exists := q.userActive[task.userID]; exists && id == 0 {
			delete(q.userActive, task.userID)
		}
		return errImportQueueFull
	}
}

func (q *importQueue) enqueue(task importTask) (uint32, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, errImportQueueClosed
	}
	if existing, exists := q.userActive[task.userID]; exists {
		return existing, errUserImportActive
	}
	select {
	case q.tasks <- task:
		q.userActive[task.userID] = task.jobID
		q.pendingOrder = append(q.pendingOrder, task.jobID)
		return task.jobID, nil
	default:
		return 0, errImportQueueFull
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
	if id, exists := q.userActive[task.userID]; exists && id == task.jobID {
		delete(q.userActive, task.userID)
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
		q.failJob(task.userID, task.jobID, err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	job, err := q.cat.RunImportForJob(q.ctx, task.userID, task.jobID, f, onProgress)
	if job.ID == 0 {
		if errors.Is(err, context.Canceled) || errors.Is(err, store.ErrCorrupt) || errors.Is(err, os.ErrClosed) {
			// Job never started before shutdown or store/hydration error; preserve staged CSV for recovery.
			return
		}
		if err != nil && !errors.Is(err, store.ErrConflict) {
			q.failJob(task.userID, task.jobID, err.Error())
			_ = os.Remove(csvPath)
		}
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) && (job.Status == model.ImportPending || job.Status == model.ImportRunning) {
		q.failJob(task.userID, task.jobID, err.Error())
	}
	if !errors.Is(err, store.ErrCorrupt) && !errors.Is(err, os.ErrClosed) {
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

func (q *importQueue) failJob(userID, jobID uint32, msg string) {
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
	if err != nil || job.ID == 0 {
		return
	}
	job.Status = model.ImportFailed
	job.ErrorText = msg
	job.CompletedAt = q.now().Unix()
	_, _ = q.st.PutImportJob(userID, job)
}

func (q *importQueue) recoverPendingImports() error {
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
					return fmt.Errorf("update running import %d for user %d: %w", job.ID, userID, err)
				}
				_ = os.Remove(csvPath)
			case model.ImportPending:
				if !hasCSV {
					if err := q.recountJob(userID, &job); err != nil {
						return fmt.Errorf("recount pending import %d for user %d: %w", job.ID, userID, err)
					}
					isInterruptedRematch := job.TotalRows > 0 && job.NeedsReviewRows > 0
					if isInterruptedRematch {
						job.Status = model.ImportNeedsReview
						job.ErrorText = rematchInterruptedMsg
					} else {
						job.Status = model.ImportFailed
						job.ErrorText = restartInterruptedMsg
					}
					job.CompletedAt = q.now().Unix()
					if _, err := q.st.PutImportJob(userID, job); err != nil {
						return fmt.Errorf("update pending import %d for user %d: %w", job.ID, userID, err)
					}
					continue
				}
				if _, err := q.enqueue(importTask{userID: userID, jobID: job.ID, csvPath: csvPath}); err != nil {
					if err := q.recountJob(userID, &job); err != nil {
						return fmt.Errorf("recount overflow import %d for user %d: %w", job.ID, userID, err)
					}
					job.Status = model.ImportFailed
					job.ErrorText = restartInterruptedMsg
					job.CompletedAt = q.now().Unix()
					if _, putErr := q.st.PutImportJob(userID, job); putErr != nil {
						return fmt.Errorf("fail overflow import %d for user %d: %w", job.ID, userID, putErr)
					}
					_ = os.Remove(csvPath)
				}
			}
		}
	}
	return nil
}

func (q *importQueue) close() {
	q.closeOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		q.cancel()
		close(q.tasks)
		q.mu.Unlock()
		q.wg.Wait()
	})
}
