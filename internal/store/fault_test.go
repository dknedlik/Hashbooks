package store

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"hashbooks/internal/model"
)

func TestFaultInjection(t *testing.T) {
	for _, direct := range []bool{true, false} {
		for _, point := range []struct {
			name   string
			poison bool
			wal    bool
		}{
			{"wal.write", true, true},
			{"wal.sync", true, true},
			{"compact.write", false, false},
			{"compact.sync", false, false},
			{"compact.rename", false, false},
			{"compact.truncate", true, false},
			{"compact.wal_sync", true, false},
		} {
			for _, errno := range []error{syscall.EIO, syscall.ENOSPC} {
				t.Run(fmt.Sprintf("direct=%t/%s/%v", direct, point.name, errno), func(t *testing.T) {
					dir := t.TempDir()
					opts := Options{DisableSync: direct}
					s := capture(Open(dir, opts)).must(t)
					defer func() { check(t, s.Close()) }()
					f := seedFixture(t, s)
					// Exercise replacement of an existing snapshot with a WAL suffix.
					check(t, s.Compact())
					f.work.Title = "Committed suffix"
					f.work = capture(s.PutWork(f.work)).must(t)
					lsn := s.LSN()
					fail := fmt.Errorf("injected %w", errno)
					inject := func() {
						s.fault = func(at string) error {
							if at == point.name {
								return fail
							}
							return nil
						}
					}
					inject()
					if point.wal {
						dirty := f.work
						dirty.Title = "Uncommitted work"
						expect(t, capture(s.PutWork(dirty)).err, fail)
						equal(t, s.failed, fail)
						// Independently fail a library mutation at the same boundary.
						check(t, s.Close())
						s = capture(Open(dir, opts)).must(t)
						verifyFixture(t, s, f)
						equal(t, s.LSN(), lsn)
						inject()
						book := f.book
						book.Rating = 1
						expect(t, capture(s.PutUserBook(f.user.ID, book)).err, fail)
					} else {
						expect(t, s.Compact(), fail)
					}
					verifyFixture(t, s, f)
					equal(t, s.LSN(), lsn)
					check(t, s.VerifyInvariants())
					s.fault = nil
					if point.poison {
						equal(t, s.failed, fail)
						expect(t, capture(s.PutWork(model.Work{Title: "Rejected retry"})).err, fail)
						expect(t, capture(s.PutUserBook(f.user.ID, f.book)).err, fail)
						expect(t, s.Compact(), fail)
					} else {
						equal(t, s.failed, nil)
					}
					check(t, s.Close())
					s = capture(Open(dir, opts)).must(t)
					verifyFixture(t, s, f)
					equal(t, s.LSN(), lsn)
					check(t, s.VerifyInvariants())
					check(t, s.Compact())
					check(t, capture(s.PutWork(model.Work{Title: "Accepted retry"})).err)
				})
			}
		}
	}
}

type failingWAL struct {
	walFile
	syncFailure bool
}

func (w *failingWAL) WriteAt(p []byte, off int64) (int, error) {
	if w.syncFailure {
		return w.walFile.WriteAt(p, off)
	}
	n, err := w.walFile.WriteAt(p[:len(p)/2], off)
	return n, errors.Join(err, syscall.ENOSPC)
}

func (w *failingWAL) Sync() error {
	if w.syncFailure {
		w.syncFailure = false
		return syscall.EIO
	}
	return w.walFile.Sync()
}

// Real bytes reach the WAL before the write or sync reports an error.
func TestFaultInjectionWALRollback(t *testing.T) {
	for _, syncFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("sync=%t", syncFailure), func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{})).must(t)
			defer func() { check(t, s.Close()) }()
			f := seedFixture(t, s)
			end, lsn := s.walEnd, s.LSN()
			s.wal = &failingWAL{walFile: s.wal, syncFailure: syncFailure}
			want := syscall.ENOSPC
			if syncFailure {
				want = syscall.EIO
			}
			expect(t, capture(s.PutWork(model.Work{Title: "Unacknowledged"})).err, want)
			equal(t, capture(s.wal.Stat()).must(t).Size(), end)
			check(t, s.Close())
			s = capture(Open(dir, Options{})).must(t)
			equal(t, s.LSN(), lsn)
			_, found := s.GetWork(f.work.ID + 1)
			equal(t, found, false)
			verifyFixture(t, s, f)
			check(t, s.VerifyInvariants())
		})
	}
}
