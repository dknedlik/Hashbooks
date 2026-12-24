// Package store implements PageZero's in-process catalog, accounts, and libraries.
package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"pagezero/internal/model"
)

type Options struct {
	DisableSync bool
}

var (
	ErrNotFound  = errors.New("not found")
	ErrConflict  = errors.New("conflict")
	ErrInvalid   = errors.New("invalid record")
	ErrForbidden = errors.New("forbidden")
	ErrCorrupt   = errors.New("corrupt store")
)

// A directory is owned by one open Store. Writers acquire walMu first, then
// take the domain lock needed to publish the record. Account creation takes
// accountsMu before libsMu. View callbacks may hold a library read lock while
// reading catalog or accounts; writers never wait on a library under those locks.
type Store struct {
	catalogMu      sync.RWMutex
	works          []model.Work
	editions       []model.Edition
	editionsByWork map[uint32][]uint32
	workKeys       map[string]uint32
	isbns          map[string]uint32

	searchMu sync.RWMutex
	search   searchIndex

	accountsMu sync.RWMutex
	users      []model.User
	userKeys   map[string]uint32
	handles    map[string]uint32

	libsMu sync.RWMutex
	libs   []*userLibrary

	walMu   sync.Mutex
	dir     string
	wal     *os.File
	lock    *os.File
	opts    Options
	walEnd  int64
	lsn     atomic.Uint64
	failed  error
	scratch []byte
	books   []location
	reads   []location
	logs    []location
}

type location struct {
	user  uint32
	index uint32
}

func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "LOCK"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			lock.Close()
		}
	}()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: store directory %q is locked", ErrConflict, dir)
		}
		return nil, err
	}
	if err := os.Remove(filepath.Join(dir, "snapshot.tmp")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s := &Store{
		dir: dir, opts: opts, lock: lock,
		works: make([]model.Work, 1), editions: make([]model.Edition, 1),
		users: make([]model.User, 1), libs: make([]*userLibrary, 1),
		books: make([]location, 1), reads: make([]location, 1), logs: make([]location, 1),
		workKeys: make(map[string]uint32), isbns: make(map[string]uint32),
		editionsByWork: make(map[uint32][]uint32),
		userKeys:       make(map[string]uint32), handles: make(map[string]uint32),
	}
	if err := s.loadSnapshot(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "wal.log"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	s.wal = f
	if err := s.replayWAL(); err != nil {
		f.Close()
		return nil, err
	}
	if !opts.DisableSync {
		if err := syncDir(dir); err != nil {
			f.Close()
			return nil, err
		}
	}
	s.buildSearch()
	opened = true
	return s, nil
}

func (s *Store) Close() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if s.wal == nil {
		return nil
	}
	var err error
	if s.failed == nil {
		err = s.wal.Sync()
	}
	// Closing the lock descriptor releases the directory lock.
	err = errors.Join(err, s.wal.Close(), s.lock.Close())
	s.wal = nil
	return err
}

// LSN reports the last applied commit.
func (s *Store) LSN() uint64 {
	return s.lsn.Load()
}

func (s *Store) writable() error {
	if s.wal == nil {
		return os.ErrClosed
	}
	return s.failed
}

func (s *Store) put(op byte, record any) error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	return s.mutate(op, record, false)
}

func (s *Store) mutate(op byte, record any, replay bool) error {
	switch v := record.(type) {
	case *model.Work:
		return s.putWork(op, v, replay)
	case *model.Edition:
		return s.putEdition(op, v, replay)
	case *model.User:
		return s.putUser(op, v, replay)
	case *model.UserBook:
		return s.putBook(op, v, replay)
	case *model.ReadThrough:
		return s.putRead(op, v, replay)
	case *model.ProgressLog:
		return s.putLog(op, v, replay)
	default:
		return ErrInvalid
	}
}

func (s *Store) commit(op byte, record any, replay bool) error {
	if replay {
		return nil
	}
	return s.appendFrame(op, record)
}

// Publish the commit before releasing the domain lock that exposes the record.
func (s *Store) applied(replay bool) {
	if !replay {
		s.lsn.Add(1)
	}
}

func exists(id uint32, n int) bool { return id != 0 && uint64(id) < uint64(n) }

func assignID(id *uint32, n int, replay bool) error {
	if replay {
		if *id == 0 || uint64(*id) > uint64(n) {
			return ErrInvalid
		}
		return nil
	}
	if *id != 0 {
		if !exists(*id, n) {
			return ErrNotFound
		}
		return nil
	}
	if uint64(n) > uint64(^uint32(0)) {
		return fmt.Errorf("%w: ID space exhausted", ErrInvalid)
	}
	*id = uint32(n)
	return nil
}

func invalid(err error) error { return fmt.Errorf("%w: %v", ErrInvalid, err) }

func saveValue[T any](values *[]T, id uint32, value T) {
	if uint64(id) == uint64(len(*values)) {
		*values = append(*values, value)
	} else {
		(*values)[id] = value
	}
}
