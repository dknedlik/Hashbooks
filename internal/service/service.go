// Package service implements HashBooks's shared account and reading operations.
package service

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

var (
	ErrNotFound            = store.ErrNotFound
	ErrConflict            = store.ErrConflict
	ErrInvalid             = store.ErrInvalid
	ErrForbidden           = store.ErrForbidden
	ErrSubmissionLimit     = store.ErrSubmissionLimit
	ErrCoverTooLarge       = fmt.Errorf("%w: cover exceeds size limit", ErrInvalid)
	ErrInvalidCover        = fmt.Errorf("%w: invalid cover image", ErrInvalid)
	ErrUnauthorized        = errors.New("unauthorized")
	ErrScopeDenied         = errors.New("token scope denied")
	ErrAccountLinkRequired = errors.New("account linking required")
	ErrTOTPRequired        = errors.New("TOTP code required")
)

type Options struct {
	Now               func() time.Time
	PBKDF2Iterations  int
	SessionTTL        time.Duration
	MaxConcurrentHash int
	PendingCoversDir  string
}

type Service struct {
	st             *store.Store
	opts           Options
	totpKey        func() ([32]byte, error)
	dummyHash      []byte
	hashSem        chan struct{}
	coverDecodeSem chan struct{}
	totpMu         sync.Mutex
	totpSteps      map[uint32]int64
	handleRev      atomic.Uint64
	// Serialize service-level read/modify/write sequences independently of store locks.
	users  [512]sync.Mutex
	signup sync.Mutex
}

func New(st *store.Store, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PBKDF2Iterations <= 0 {
		opts.PBKDF2Iterations = 210_000
	}
	if opts.SessionTTL <= 0 {
		opts.SessionTTL = 30 * 24 * time.Hour
	}
	if opts.MaxConcurrentHash <= 0 {
		opts.MaxConcurrentHash = max(2, runtime.NumCPU())
	}
	if opts.PendingCoversDir == "" && st != nil && st.Dir() != "" {
		opts.PendingCoversDir = filepath.Join(st.Dir(), "pending_covers")
	}
	dummy, _ := hashPassword("hashbooks-dummy-password", opts.PBKDF2Iterations)
	return &Service{
		st:             st,
		opts:           opts,
		totpKey:        sync.OnceValues(st.TOTPKey),
		dummyHash:      dummy,
		hashSem:        make(chan struct{}, opts.MaxConcurrentHash),
		coverDecodeSem: make(chan struct{}, 4),
		totpSteps:      make(map[uint32]int64),
	}
}

func (s *Service) withHashSlot(fn func()) {
	s.hashSem <- struct{}{}
	defer func() { <-s.hashSem }()
	fn()
}

func (s *Service) verifyPassword(hash []byte, password string) bool {
	var ok bool
	s.withHashSlot(func() {
		ok = VerifyPassword(hash, password)
	})
	return ok
}

func (s *Service) lockUser(id uint32) func() {
	mu := &s.users[id%uint32(len(s.users))]
	mu.Lock()
	return mu.Unlock
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

// HandleRevision returns a monotonically increasing revision bumped whenever
// any user handle changes via UpdateProfile (used for share-card cache keying).
func (s *Service) HandleRevision() uint64 { return s.handleRev.Load() }

func (s *Service) user(id uint32) (model.User, error) {
	u, ok := s.st.GetUser(id)
	if !ok || u.Erased {
		return model.User{}, ErrNotFound
	}
	return u, nil
}

func publicUser(u model.User) model.User {
	u.PasswordHash, u.TOTPSecretEnc = nil, nil
	return u
}
