package store

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"hashbooks/internal/model"
)

const (
	// MaxOpenUserSubmissions caps open user-initiated submissions (kinds 1..4) per user.
	MaxOpenUserSubmissions = 50
	// MaxOpenAutoEvidenceSubmissions caps open auto-captured ISBN alias evidence (kind 5) per user.
	MaxOpenAutoEvidenceSubmissions = 200
	// MaxTotalCatalogSubmissions caps total stored submissions across all users.
	MaxTotalCatalogSubmissions = 100000
)

type catalogSubmissionStatusUpdate struct {
	id           uint32
	status       model.SubmissionStatus
	updatedAt    int64
	expectedUser uint32 // transient ownership check for WithdrawCatalogSubmission (not serialized)
}

type openSubmissionKey struct {
	userID             uint32
	kind               model.SubmissionKind
	workID             uint32
	editionID          uint32
	category           model.SubmissionCategory
	payloadJSON        string
	pendingCoverSHA256 [32]byte
}

func makeOpenSubmissionKey(sub model.CatalogSubmission) openSubmissionKey {
	return openSubmissionKey{
		userID:             sub.UserID,
		kind:               sub.Kind,
		workID:             sub.WorkID,
		editionID:          sub.EditionID,
		category:           sub.Category,
		payloadJSON:        sub.PayloadJSON,
		pendingCoverSHA256: sub.PendingCoverSHA256,
	}
}

func (s *Store) maxTotalSubmissions() int {
	if s.submissionGlobalLimit > 0 {
		return s.submissionGlobalLimit
	}
	return MaxTotalCatalogSubmissions
}

func (s *Store) peekNextSubmissionID() uint32 {
	if s.nextSubmissionID == 0 {
		return 1
	}
	return s.nextSubmissionID
}

// CreateCatalogSubmission creates a new open catalog submission in the unified
// offline review queue, returning an existing identical open submission
// idempotently when a duplicate is detected.
func (s *Store) CreateCatalogSubmission(sub model.CatalogSubmission) (model.CatalogSubmission, error) {
	if sub.ID != 0 {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if sub.Status == 0 {
		sub.Status = model.SubmissionOpen
	} else if sub.Status != model.SubmissionOpen {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if sub.CreatedAt == 0 {
		sub.CreatedAt = time.Now().Unix()
	}
	if sub.UpdatedAt == 0 {
		sub.UpdatedAt = sub.CreatedAt
	}
	if err := s.put(opCatalogSubmission, &sub); err != nil {
		return model.CatalogSubmission{}, err
	}
	return sub, nil
}

// UpdateCatalogSubmissionStatus transitions an open catalog submission to a
// terminal status (SubmissionApproved, SubmissionRejected, or SubmissionWithdrawn).
// Reopening or mutating already-terminal submissions is rejected with ErrInvalid.
func (s *Store) UpdateCatalogSubmissionStatus(id uint32, status model.SubmissionStatus, now int64) error {
	if id == 0 || !status.Valid() || status == model.SubmissionOpen {
		return ErrInvalid
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	return s.put(opCatalogSubmissionStatus, &catalogSubmissionStatusUpdate{
		id:        id,
		status:    status,
		updatedAt: now,
	})
}

// WithdrawCatalogSubmission transitions an open submission owned by userID to
// SubmissionWithdrawn, enforcing strict tenant ownership.
func (s *Store) WithdrawCatalogSubmission(userID, id uint32, now int64) error {
	if userID == 0 {
		return ErrNotFound
	}
	if id == 0 {
		return ErrInvalid
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	return s.put(opCatalogSubmissionStatus, &catalogSubmissionStatusUpdate{
		id:           id,
		status:       model.SubmissionWithdrawn,
		updatedAt:    now,
		expectedUser: userID,
	})
}

// ListUserCatalogSubmissions returns all submissions owned by userID in
// deterministic ascending ID order.
func (s *Store) ListUserCatalogSubmissions(userID uint32) []model.CatalogSubmission {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	if !exists(userID, len(s.users)) || s.users[userID].Erased {
		return nil
	}
	ids := s.submissionsByUser[userID]
	if len(ids) == 0 {
		return nil
	}
	out := make([]model.CatalogSubmission, 0, len(ids))
	for _, id := range ids {
		if sub, ok := s.submissions[id]; ok {
			out = append(out, sub)
		}
	}
	slices.SortFunc(out, func(a, b model.CatalogSubmission) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// ListAllCatalogSubmissions returns all submissions across all non-erased users
// matching statusFilter (or all statuses when statusFilter == 0) in
// deterministic ascending ID order.
func (s *Store) ListAllCatalogSubmissions(statusFilter model.SubmissionStatus) []model.CatalogSubmission {
	if statusFilter != 0 && !statusFilter.Valid() {
		return nil
	}
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	if len(s.submissions) == 0 {
		return nil
	}
	out := make([]model.CatalogSubmission, 0, len(s.submissions))
	for _, sub := range s.submissions {
		if statusFilter != 0 && sub.Status != statusFilter {
			continue
		}
		out = append(out, sub)
	}
	slices.SortFunc(out, func(a, b model.CatalogSubmission) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func isPendingCoverSubmissionKind(k model.SubmissionKind) bool {
	return k == model.SubmissionSubmitCover ||
		k == model.SubmissionNewWork ||
		k == model.SubmissionNewEdition
}

// UserOwnsPendingCover reports whether userID owns an open catalog submission
// of kind SubmitCover, NewWork, or NewEdition referencing sha.
//
// Pending-cover authorization is strictly allowlisted to SubmissionOpen records
// (never Approved, Rejected, Withdrawn, or arbitrary Edition.CoverSHA256 values).
// Callers in the service/web layer MUST isolate pending cover files per-user under
// <pending_covers>/<userID>/<sha256>.jpg and mint PendingCoverSHA256 strictly
// from server-validated uploaded bytes.
func (s *Store) UserOwnsPendingCover(userID uint32, sha [32]byte) bool {
	if userID == 0 || sha == [32]byte{} {
		return false
	}
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	if !exists(userID, len(s.users)) || s.users[userID].Erased {
		return false
	}
	for _, sid := range s.submissionsByUser[userID] {
		sub, ok := s.submissions[sid]
		if !ok {
			continue
		}
		if sub.Status == model.SubmissionOpen &&
			isPendingCoverSubmissionKind(sub.Kind) &&
			sub.PendingCoverSHA256 == sha {
			return true
		}
	}
	return false
}

func (s *Store) findOpenDuplicateSubmissionLocked(sub model.CatalogSubmission) (model.CatalogSubmission, bool) {
	want := makeOpenSubmissionKey(sub)
	for _, id := range s.submissionsByUser[sub.UserID] {
		existing, ok := s.submissions[id]
		if !ok || existing.Status != model.SubmissionOpen {
			continue
		}
		if makeOpenSubmissionKey(existing) == want {
			return existing, true
		}
	}
	return model.CatalogSubmission{}, false
}

// validateSubmissionCatalogRefsLocked validates optional WorkID and EditionID
// references on a catalog submission against tenant visibility and scrubbed state.
func (s *Store) validateSubmissionCatalogRefsLocked(userID, workID, editionID uint32) error {
	if workID != 0 {
		return s.checkWorkEditionForUser(userID, workID, editionID)
	}
	if editionID != 0 {
		if !exists(editionID, len(s.editions)) || s.editions[editionID].isScrubbed() {
			return ErrNotFound
		}
		e := s.editions[editionID]
		if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() {
			return ErrNotFound
		}
		if owner := s.workOwners[e.workID]; owner != 0 && owner != userID {
			return ErrNotFound
		}
		if owner := s.editionOwners[editionID]; owner != 0 && owner != userID {
			return ErrNotFound
		}
	}
	return nil
}

func (s *Store) putCatalogSubmission(v *model.CatalogSubmission, m mutation) error {
	if !exists(v.UserID, len(s.users)) {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrNotFound
	}
	if s.users[v.UserID].Erased {
		return erasedOwnerErr(m)
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if err := s.validateSubmissionCatalogRefsLocked(v.UserID, v.WorkID, v.EditionID); err != nil {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return err
	}

	checkSubmissionCaps := func(userID uint32, kind model.SubmissionKind) error {
		if len(s.submissions) >= s.maxTotalSubmissions() {
			return ErrSubmissionLimit
		}
		openCount := 0
		isAuto := kind == model.SubmissionUnverifiedISBNAlias
		for _, id := range s.submissionsByUser[userID] {
			ex, ok := s.submissions[id]
			if !ok || ex.Status != model.SubmissionOpen {
				continue
			}
			if (ex.Kind == model.SubmissionUnverifiedISBNAlias) == isAuto {
				openCount++
			}
		}
		limit := MaxOpenUserSubmissions
		if isAuto {
			limit = MaxOpenAutoEvidenceSubmissions
		}
		if openCount >= limit {
			return ErrSubmissionLimit
		}
		return nil
	}

	switch {
	case m.mode == recovery && m.fromSnapshot:
		if !m.fromSnapshotV2 || v.ID == 0 || v.ID == math.MaxUint32 {
			return ErrCorrupt
		}
		if _, dup := s.submissions[v.ID]; dup {
			return ErrCorrupt
		}
	case m.mode == recovery:
		// WAL replay: opCatalogSubmission is strictly creation of a fresh open submission.
		if v.ID == 0 || v.ID == math.MaxUint32 || v.Status != model.SubmissionOpen {
			return ErrCorrupt
		}
		if v.ID < s.peekNextSubmissionID() {
			return ErrCorrupt
		}
		if _, dup := s.submissions[v.ID]; dup {
			return ErrCorrupt
		}
		if _, dup := s.findOpenDuplicateSubmissionLocked(*v); dup {
			return ErrCorrupt
		}
		if err := checkSubmissionCaps(v.UserID, v.Kind); err != nil {
			return ErrCorrupt
		}
	case m.mode == publishing:
		if v.ID == 0 || v.ID == math.MaxUint32 {
			return ErrCorrupt
		}
		if _, dup := s.submissions[v.ID]; dup {
			return ErrConflict
		}
	default:
		if v.ID != 0 || v.Status != model.SubmissionOpen {
			return ErrInvalid
		}
		// Idempotent duplicate detection runs BEFORE cap checks so re-submitting
		// an existing open submission succeeds even when the user is at cap.
		if existing, dup := s.findOpenDuplicateSubmissionLocked(*v); dup {
			*v = existing
			if m.mode == staging {
				return errNoChange
			}
			return nil
		}
		if err := checkSubmissionCaps(v.UserID, v.Kind); err != nil {
			return err
		}
		if s.nextSubmissionID == math.MaxUint32 {
			return ErrSubmissionLimit
		}
		next := uint64(s.peekNextSubmissionID()) + uint64(m.added)
		if next == 0 || next >= math.MaxUint32 {
			return ErrSubmissionLimit
		}
		if _, dup := s.submissions[uint32(next)]; dup {
			return ErrSubmissionLimit
		}
		v.ID = uint32(next)
	}

	if err := s.commit(opCatalogSubmission, v, m); err != nil || m.mode == staging {
		return err
	}

	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if s.submissions == nil {
		s.submissions = make(map[uint32]model.CatalogSubmission)
	}
	if s.submissionsByUser == nil {
		s.submissionsByUser = make(map[uint32][]uint32)
	}
	s.submissions[v.ID] = *v
	s.submissionsByUser[v.UserID] = append(s.submissionsByUser[v.UserID], v.ID)
	if v.ID >= s.nextSubmissionID {
		s.nextSubmissionID = v.ID + 1
	}
	s.applied(m)
	return nil
}

func (s *Store) updateCatalogSubmissionStatus(v *catalogSubmissionStatusUpdate, m mutation) error {
	if v.id == 0 || !v.status.Valid() || v.status == model.SubmissionOpen || v.updatedAt < 0 {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrInvalid
	}
	if v.expectedUser != 0 {
		if !exists(v.expectedUser, len(s.users)) {
			return ErrNotFound
		}
		if s.users[v.expectedUser].Erased {
			return erasedOwnerErr(m)
		}
	}
	sub, ok := s.submissions[v.id]
	if !ok {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrNotFound
	}
	if !exists(sub.UserID, len(s.users)) || s.users[sub.UserID].Erased {
		return erasedOwnerErr(m)
	}
	if v.expectedUser != 0 && sub.UserID != v.expectedUser {
		return ErrForbidden
	}
	// Terminal submissions (Approved, Rejected, Withdrawn) are immutable; only
	// SubmissionOpen -> {Approved, Rejected, Withdrawn} transitions are allowed.
	if sub.Status != model.SubmissionOpen {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrInvalid
	}
	if err := s.commit(opCatalogSubmissionStatus, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	sub.Status = v.status
	sub.UpdatedAt = v.updatedAt
	s.submissions[v.id] = sub
	s.applied(m)
	return nil
}

func (s *Store) deleteUserCatalogSubmissionsLocked(userID uint32) {
	for _, id := range s.submissionsByUser[userID] {
		delete(s.submissions, id)
	}
	delete(s.submissionsByUser, userID)
}

// ExportedSubmission is the JSONL record shape emitted by
// ExportCatalogSubmissionsReadOnly and `hashbooks export-submissions`.
type ExportedSubmission struct {
	ID                  uint32 `json:"id"`
	UserID              uint32 `json:"user_id"`
	Kind                string `json:"kind"`
	Status              string `json:"status"`
	Category            string `json:"category"`
	WorkID              uint32 `json:"work_id"`
	WorkKey             string `json:"work_key"`
	WorkTitle           string `json:"work_title"`
	EditionID           uint32 `json:"edition_id"`
	PendingCoverSHA256  string `json:"pending_cover_sha256"`
	PendingCoverRelPath string `json:"pending_cover_relpath"`
	Payload             any    `json:"payload"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

type readOnlyFileStamp struct {
	exists bool
	info   os.FileInfo
	size   int64
	mtime  int64
}

type readOnlyDirStamp struct {
	snap    readOnlyFileStamp
	wal     readOnlyFileStamp
	barrier readOnlyFileStamp
}

func statReadOnlyFile(path string) (readOnlyFileStamp, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return readOnlyFileStamp{}, nil
	}
	if err != nil {
		return readOnlyFileStamp{}, err
	}
	return readOnlyFileStamp{
		exists: true,
		info:   fi,
		size:   fi.Size(),
		mtime:  fi.ModTime().UnixNano(),
	}, nil
}

func captureReadOnlyDirStamp(dir string) (readOnlyDirStamp, error) {
	snap, err := statReadOnlyFile(filepath.Join(dir, "snapshot.bin"))
	if err != nil {
		return readOnlyDirStamp{}, err
	}
	wal, err := statReadOnlyFile(filepath.Join(dir, "wal.log"))
	if err != nil {
		return readOnlyDirStamp{}, err
	}
	barrier, err := statReadOnlyFile(filepath.Join(dir, erasureBarrierFile))
	if err != nil {
		return readOnlyDirStamp{}, err
	}
	return readOnlyDirStamp{snap: snap, wal: wal, barrier: barrier}, nil
}

func sameReadOnlyFileStamp(a, b readOnlyFileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return os.SameFile(a.info, b.info) && a.size == b.size && a.mtime == b.mtime
}

func sameReadOnlyDirStamp(a, b readOnlyDirStamp) bool {
	return sameReadOnlyFileStamp(a.snap, b.snap) &&
		sameReadOnlyFileStamp(a.wal, b.wal) &&
		sameReadOnlyFileStamp(a.barrier, b.barrier)
}

// ExportCatalogSubmissionsReadOnly loads snapshot.bin and wal.log strictly
// read-only into an ephemeral in-memory Store (without acquiring locks or
// mutating any file in dir) and returns all matching catalog submissions in
// deterministic ascending ID order. Pass statusFilter == 0 for all statuses.
// Before/after file identity stamps guard against concurrent compaction or
// erasure races with bounded retries.
func ExportCatalogSubmissionsReadOnly(dir string, statusFilter model.SubmissionStatus) ([]ExportedSubmission, error) {
	if statusFilter != 0 && !statusFilter.Valid() {
		return nil, ErrInvalid
	}
	if err := checkDirectory(dir); err != nil {
		return nil, err
	}

	const maxAttempts = 4
	var s *Store
	for attempt := range maxAttempts {
		before, err := captureReadOnlyDirStamp(dir)
		if err != nil {
			return nil, err
		}
		loaded, loadErr := loadReadOnlySnapshotAndWAL(dir)
		after, afterErr := captureReadOnlyDirStamp(dir)
		if afterErr != nil {
			if loadErr != nil {
				return nil, loadErr
			}
			return nil, afterErr
		}
		if sameReadOnlyDirStamp(before, after) {
			if loadErr != nil {
				return nil, loadErr
			}
			s = loaded
			break
		}
		if attempt == maxAttempts-1 {
			return nil, fmt.Errorf("%w: store directory changed concurrently during read-only export", ErrConflict)
		}
	}

	subs := s.ListAllCatalogSubmissions(statusFilter)
	out := make([]ExportedSubmission, 0, len(subs))
	for _, sub := range subs {
		var workKey, workTitle string
		if sub.WorkID != 0 {
			if w, ok := s.GetWorkForUser(sub.WorkID, sub.UserID); ok {
				workKey = w.Key
				workTitle = w.Title
			}
		}
		var coverHex, coverRelPath string
		if sub.PendingCoverSHA256 != [32]byte{} {
			coverHex = hex.EncodeToString(sub.PendingCoverSHA256[:])
			coverRelPath = fmt.Sprintf("pending_covers/%d/%s.jpg", sub.UserID, coverHex)
		}
		var payload any
		if sub.PayloadJSON != "" {
			var compact bytes.Buffer
			if err := json.Compact(&compact, []byte(sub.PayloadJSON)); err == nil {
				payload = json.RawMessage(compact.Bytes())
			} else {
				payload = sub.PayloadJSON
			}
		}
		out = append(out, ExportedSubmission{
			ID:                  sub.ID,
			UserID:              sub.UserID,
			Kind:                sub.Kind.String(),
			Status:              sub.Status.String(),
			Category:            sub.Category.String(),
			WorkID:              sub.WorkID,
			WorkKey:             workKey,
			WorkTitle:           workTitle,
			EditionID:           sub.EditionID,
			PendingCoverSHA256:  coverHex,
			PendingCoverRelPath: coverRelPath,
			Payload:             payload,
			CreatedAt:           sub.CreatedAt,
			UpdatedAt:           sub.UpdatedAt,
		})
	}
	return out, nil
}
