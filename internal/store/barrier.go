package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
)

const (
	erasureBarrierFile    = "erasure.barrier"
	erasureBarrierTmp     = "erasure.barrier.tmp"
	erasureBarrierMagic   = "PZB1"
	erasureBarrierVersion = uint32(1)
	erasureBarrierSize    = 24
)

// readErasureBarrier reads and validates the optional erasure.barrier file in dir.
// Returns (0, false, nil) if absent, (lsn, true, nil) if valid, or ErrCorrupt on
// malformed/symlinked/truncated/checksum-mismatched files.
func readErasureBarrier(dir string) (uint64, bool, error) {
	path := filepath.Join(dir, erasureBarrierFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !info.Mode().IsRegular() || info.Size() != erasureBarrierSize {
		return 0, false, fmt.Errorf("%w: invalid %s file", ErrCorrupt, erasureBarrierFile)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false, err
	}
	if len(raw) != erasureBarrierSize ||
		string(raw[0:4]) != erasureBarrierMagic ||
		byteOrder.Uint32(raw[4:8]) != erasureBarrierVersion ||
		byteOrder.Uint32(raw[16:20]) != 0 {
		return 0, false, fmt.Errorf("%w: corrupt %s header", ErrCorrupt, erasureBarrierFile)
	}
	wantCRC := byteOrder.Uint32(raw[20:24])
	if crc32.ChecksumIEEE(raw[0:20]) != wantCRC {
		return 0, false, fmt.Errorf("%w: %s checksum mismatch", ErrCorrupt, erasureBarrierFile)
	}
	lsn := byteOrder.Uint64(raw[8:16])
	if lsn == 0 {
		return 0, false, fmt.Errorf("%w: zero %s LSN", ErrCorrupt, erasureBarrierFile)
	}
	return lsn, true, nil
}

func (s *Store) advanceLastErasureLSN(lsn uint64) {
	for {
		cur := s.lastErasureLSN.Load()
		if cur >= lsn {
			return
		}
		if s.lastErasureLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// syncErasureBarrier atomically persists erasure.barrier to at least minLSN.
// Serialized by barrierMu so concurrent erasures never regress the barrier LSN.
func (s *Store) syncErasureBarrier(minLSN uint64) error {
	if minLSN == 0 {
		return nil
	}
	s.advanceLastErasureLSN(minLSN)
	s.barrierMu.Lock()
	defer s.barrierMu.Unlock()

	target := s.lastErasureLSN.Load()
	if target <= s.persistedBarrierLSN.Load() {
		return nil
	}
	if s.fault != nil {
		if err := s.fault("erasure.barrier"); err != nil {
			return err
		}
	}
	var buf [erasureBarrierSize]byte
	copy(buf[0:4], erasureBarrierMagic)
	byteOrder.PutUint32(buf[4:8], erasureBarrierVersion)
	byteOrder.PutUint64(buf[8:16], target)
	byteOrder.PutUint32(buf[16:20], 0)
	byteOrder.PutUint32(buf[20:24], crc32.ChecksumIEEE(buf[0:20]))

	tmpPath := filepath.Join(s.dir, erasureBarrierTmp)
	finalPath := filepath.Join(s.dir, erasureBarrierFile)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	written := false
	defer func() {
		if !written {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(buf[:]); err != nil {
		_ = f.Close()
		return err
	}
	if !s.opts.DisableSync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return err
	}
	written = true
	if !s.opts.DisableSync {
		if err := syncDir(s.dir); err != nil {
			return err
		}
	}
	s.persistedBarrierLSN.Store(target)
	return nil
}

// readSnapshotHeaderLSN reads only the 16-byte snapshot header to obtain its LSN.
func readSnapshotHeaderLSN(path string) (uint64, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = f.Close() }()
	var hdr [snapHeader]byte
	n, err := f.Read(hdr[:])
	if err != nil || n != snapHeader || string(hdr[:4]) != snapMagic {
		return 0, true, ErrCorrupt
	}
	return byteOrder.Uint64(hdr[8:16]), true, nil
}
