// Package service implements HashBooks's shared account and reading operations.
package service

import (
	"errors"
	"sync"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

var (
	ErrNotFound            = store.ErrNotFound
	ErrConflict            = store.ErrConflict
	ErrInvalid             = store.ErrInvalid
	ErrForbidden           = store.ErrForbidden
	ErrUnauthorized        = errors.New("unauthorized")
	ErrScopeDenied         = errors.New("token scope denied")
	ErrAccountLinkRequired = errors.New("account linking required")
	ErrTOTPRequired        = errors.New("TOTP code required")
)

type Options struct {
	Now              func() time.Time
	PBKDF2Iterations int
	SessionTTL       time.Duration
}

type Service struct {
	st        *store.Store
	opts      Options
	totpKey   func() ([32]byte, error)
	dummyHash []byte
	totpMu    sync.Mutex
	totpSteps map[uint32]int64
	// Serialize service-level read/modify/write sequences independently of store locks.
	users  [64]sync.Mutex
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
	dummy, _ := hashPassword("hashbooks-dummy-password", opts.PBKDF2Iterations)
	return &Service{st: st, opts: opts, totpKey: sync.OnceValues(st.TOTPKey), dummyHash: dummy, totpSteps: make(map[uint32]int64)}
}

func (s *Service) lockUser(id uint32) func() {
	mu := &s.users[id%uint32(len(s.users))]
	mu.Lock()
	return mu.Unlock
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) user(id uint32) (model.User, error) {
	u, ok := s.st.GetUser(id)
	if !ok {
		return model.User{}, ErrNotFound
	}
	return u, nil
}

func publicUser(u model.User) model.User {
	u.PasswordHash, u.TOTPSecretEnc = nil, nil
	return u
}
