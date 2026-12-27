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
	"strings"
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
	errImportQueueClosed  = errors.New("import queue is shutting down")
	errImportQueueFull    = errors.New("import queue is full")
	errImportQueueBlocked = errors.New("imports are disabled for this account")
	errCSVTooLarge        = errors.New("CSV file exceeds size limit")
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
	syncDir   func(string) error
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
	blockedUsers   map[uint32]bool
	userReserving  map[uint32]int
	userRunning    map[uint32]int
	userCancels    map[uint32]map[uint32]context.CancelFunc
	userSeenJobs   map[uint32]map[uint32]struct{}
	userDone       *sync.Cond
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
		syncDir:        syncImportDir,
		tasks:          make(chan importTask, queueSize),
		ctx:            ctx,
		cancel:         cancel,
		activeProgress: make(map[uint32]importLiveState),
		userActive:     make(map[uint32]uint32),
		userTaskCount:  make(map[uint32]int),
		blockedUsers:   make(map[uint32]bool),
		userReserving:  make(map[uint32]int),
		userRunning:    make(map[uint32]int),
		userCancels:    make(map[uint32]map[uint32]context.CancelFunc),
		userSeenJobs:   make(map[uint32]map[uint32]struct{}),
	}
	q.userDone = sync.NewCond(&q.mu)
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
	if q.closed || q.blockedUsers[userID] {
		return 0, false
	}
	if id, exists := q.userActive[userID]; exists {
		return id, false
	}
	q.userActive[userID] = 0
	q.userReserving[userID]++
	return 0, true
}

func (q *importQueue) releaseUser(userID, expectedJobID uint32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if id, exists := q.userActive[userID]; exists && id == expectedJobID {
		delete(q.userActive, userID)
	}
	if expectedJobID == 0 && q.userReserving[userID] > 0 {
		q.userReserving[userID]--
		if q.userReserving[userID] == 0 {
			delete(q.userReserving, userID)
		}
		q.userDone.Broadcast()
	}
}

func (q *importQueue) recordSeenJob(userID, jobID uint32) {
	if q == nil || userID == 0 || jobID == 0 {
		return
	}
	q.mu.Lock()
	q.recordSeenJobLocked(userID, jobID)
	q.mu.Unlock()
}

func (q *importQueue) recordSeenJobLocked(userID, jobID uint32) {
	if userID == 0 || jobID == 0 {
		return
	}
	seen := q.userSeenJobs[userID]
	if seen == nil {
		seen = make(map[uint32]struct{})
		q.userSeenJobs[userID] = seen
	}
	seen[jobID] = struct{}{}
}

func (q *importQueue) forgetSeenJob(userID, jobID uint32) {
	if q == nil || userID == 0 || jobID == 0 {
		return
	}
	q.mu.Lock()
	if !q.blockedUsers[userID] {
		q.forgetSeenJobLocked(userID, jobID)
	}
	q.mu.Unlock()
}

func (q *importQueue) forgetSeenJobLocked(userID, jobID uint32) {
	seen := q.userSeenJobs[userID]
	if seen == nil {
		return
	}
	delete(seen, jobID)
	if len(seen) == 0 {
		delete(q.userSeenJobs, userID)
	}
}

func (q *importQueue) syncDirFn(dir string) error {
	if q != nil && q.syncDir != nil {
		return q.syncDir(dir)
	}
	return syncImportDir(dir)
}

func (q *importQueue) removeJobFiles(jobID uint32, csvPath string) error {
	var errs []error
	removedAny := false
	tryRemove := func(path string) {
		if path == "" {
			return
		}
		if err := os.Remove(path); err == nil {
			removedAny = true
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	tryRemove(csvPath)
	if q != nil && q.dir != "" && jobID != 0 {
		defaultCSV := q.csvPath(jobID)
		if defaultCSV != csvPath {
			tryRemove(defaultCSV)
		}
		entries, err := os.ReadDir(q.dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("read import dir: %w", err))
			}
		} else {
			prefix := fmt.Sprintf(".job-%d-", jobID)
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".tmp") {
					tryRemove(filepath.Join(q.dir, name))
				}
			}
		}
		if removedAny {
			if err := q.syncDirFn(q.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("sync import dir: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}

func (q *importQueue) enqueueReserved(task importTask) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Always record the staged job ID BEFORE releasing the reservation — including
	// on rejected enqueues (closed, blocked, or full) — so a concurrent
	// CancelAndPurgeUser waiting on userReserving observes and purges it.
	q.recordSeenJobLocked(task.userID, task.jobID)
	defer func() {
		if q.userReserving[task.userID] > 0 {
			q.userReserving[task.userID]--
			if q.userReserving[task.userID] == 0 {
				delete(q.userReserving, task.userID)
			}
			q.userDone.Broadcast()
		}
	}()
	if q.closed {
		if id, exists := q.userActive[task.userID]; exists && id == 0 {
			delete(q.userActive, task.userID)
		}
		return errImportQueueClosed
	}
	if q.blockedUsers[task.userID] {
		if id, exists := q.userActive[task.userID]; exists && id == 0 {
			delete(q.userActive, task.userID)
		}
		return errImportQueueBlocked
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

func (q *importQueue) isUserBlocked(userID uint32) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.blockedUsers[userID]
}

// UnblockUser clears the import admission block for userID when an account
// erasure is aborted before commit and no pending unpurged jobs remain.
func (q *importQueue) UnblockUser(userID uint32) {
	if q == nil || userID == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.userSeenJobs[userID]) > 0 {
		return
	}
	delete(q.blockedUsers, userID)
}

// CancelAndPurgeUser blocks new import admissions for userID, cancels any active
// import context for userID, waits for active workers and in-flight staging
// reservations for userID to drain, and durably removes staged CSV and temp
// files for the user's jobs. Any non-ErrNotExist cleanup error is returned and
// pending job IDs and blocked state are retained so cleanup can be retried
// before confirming account erasure. Callers MUST invoke this OUTSIDE
// service.lockUser.
func (q *importQueue) CancelAndPurgeUser(userID uint32, jobIDs []uint32) error {
	if q == nil || userID == 0 {
		return nil
	}
	q.mu.Lock()
	q.blockedUsers[userID] = true
	for _, cancel := range q.userCancels[userID] {
		cancel()
	}
	for q.userRunning[userID] > 0 || q.userReserving[userID] > 0 {
		q.userDone.Wait()
	}
	for _, id := range jobIDs {
		q.recordSeenJobLocked(userID, id)
	}
	purgeSet := make(map[uint32]struct{}, len(q.userSeenJobs[userID]))
	for id := range q.userSeenJobs[userID] {
		if id != 0 {
			purgeSet[id] = struct{}{}
		}
	}
	q.mu.Unlock()

	if len(purgeSet) == 0 || q.dir == "" {
		q.mu.Lock()
		for id := range purgeSet {
			q.forgetSeenJobLocked(userID, id)
		}
		q.mu.Unlock()
		return nil
	}
	var errs []error
	removedAny := false
	for id := range purgeSet {
		if err := os.Remove(q.csvPath(id)); err == nil {
			removedAny = true
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove staged csv for job %d: %w", id, err))
		}
	}
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("read import dir: %w", err))
		}
	} else {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, ".job-") || !strings.HasSuffix(name, ".tmp") {
				continue
			}
			for id := range purgeSet {
				prefix := fmt.Sprintf(".job-%d-", id)
				if strings.HasPrefix(name, prefix) {
					if err := os.Remove(filepath.Join(q.dir, name)); err == nil {
						removedAny = true
					} else if !errors.Is(err, os.ErrNotExist) {
						errs = append(errs, fmt.Errorf("remove temp import file %q: %w", name, err))
					}
					break
				}
			}
		}
	}
	if removedAny {
		if err := q.syncDirFn(q.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("sync import dir: %w", err))
		}
	}
	if len(errs) > 0 {
		// Retain userSeenJobs[userID] and blockedUsers[userID] so cleanup can be retried.
		return errors.Join(errs...)
	}
	q.mu.Lock()
	for id := range purgeSet {
		q.forgetSeenJobLocked(userID, id)
	}
	q.mu.Unlock()
	return nil
}

func syncImportDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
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
		taskCtx, ok := q.startTask(task)
		if !ok {
			if q.isUserBlocked(task.userID) {
				csvPath := task.csvPath
				if csvPath == "" && task.jobID != 0 {
					csvPath = q.csvPath(task.jobID)
				}
				if csvPath != "" {
					_ = os.Remove(csvPath)
				}
			}
			continue
		}
		csvRemoved := q.runTaskWithContext(taskCtx, task)
		q.finishTask(task, csvRemoved)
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

func (q *importQueue) startTask(task importTask) (context.Context, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil || q.blockedUsers[task.userID] {
		q.clearTaskLocked(task)
		return nil, false
	}
	if idx := slices.Index(q.pendingOrder, task.jobID); idx >= 0 {
		q.pendingOrder = slices.Delete(q.pendingOrder, idx, idx+1)
	}
	st := importLiveState{Running: true}
	if task.rematch {
		st.Total = task.unresolvedTotal
	}
	q.activeProgress[task.jobID] = st
	taskCtx, cancel := context.WithCancel(q.ctx)
	if q.userCancels[task.userID] == nil {
		q.userCancels[task.userID] = make(map[uint32]context.CancelFunc)
	}
	q.userCancels[task.userID][task.jobID] = cancel
	q.userRunning[task.userID]++
	return taskCtx, true
}

func (q *importQueue) finishTask(task importTask, csvRemoved bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if cancels := q.userCancels[task.userID]; cancels != nil {
		if cancel, ok := cancels[task.jobID]; ok {
			cancel()
			delete(cancels, task.jobID)
		}
		if len(cancels) == 0 {
			delete(q.userCancels, task.userID)
		}
	}
	if q.userRunning[task.userID] > 0 {
		q.userRunning[task.userID]--
		if q.userRunning[task.userID] == 0 {
			delete(q.userRunning, task.userID)
		}
	}
	if csvRemoved && !q.blockedUsers[task.userID] {
		q.forgetSeenJobLocked(task.userID, task.jobID)
	}
	q.clearTaskLocked(task)
	q.userDone.Broadcast()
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
	q.clearTaskLocked(task)
}

func (q *importQueue) clearTaskLocked(task importTask) {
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
	_ = q.runTaskWithContext(q.ctx, task)
}

func (q *importQueue) runTaskWithContext(ctx context.Context, task importTask) (csvRemoved bool) {
	if task.rematch {
		var processed uint32
		rematchProgress := func(p catalog.ImportProgress) {
			processed++
			q.updateRematchProgress(task.jobID, processed, task.unresolvedTotal, p)
		}
		_, _ = q.cat.ReRunImportReview(ctx, task.userID, task.jobID, rematchProgress)
		return true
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
		return errors.Is(err, os.ErrNotExist)
	}
	defer func() { _ = f.Close() }()
	job, err := q.cat.RunImportForJob(ctx, task.userID, task.jobID, f, onProgress)
	if err == nil {
		if job.Status == model.ImportCompleted || job.Status == model.ImportNeedsReview || job.Status == model.ImportFailed {
			if rmErr := os.Remove(csvPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				return true
			}
		}
		return false
	}
	if errors.Is(err, store.ErrNotFound) {
		if rmErr := os.Remove(csvPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			return true
		}
		return false
	}
	if errors.Is(err, context.Canceled) {
		if q.isUserBlocked(task.userID) {
			if rmErr := os.Remove(csvPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				return true
			}
		}
		// Otherwise job was canceled by server shutdown; preserve staged CSV for recovery.
		return false
	}
	if errors.Is(err, store.ErrConflict) {
		q.handleConflict(task, csvPath)
		return false
	}
	if job.ID == 0 {
		// Hydration/store/lookup error before job started (including raw I/O errors); preserve staged CSV for recovery.
		return false
	}
	// Only remove the staged CSV once a terminal status is durably persisted in the store.
	if q.failJob(task.userID, task.jobID, err.Error()) == nil && !errors.Is(err, store.ErrCorrupt) && !errors.Is(err, os.ErrClosed) {
		if rmErr := os.Remove(csvPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			return true
		}
	}
	return false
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
		q.recordSeenJobLocked(task.userID, task.jobID)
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
