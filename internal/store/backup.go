package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Backup writes a point-in-time copy to a directory with no existing store data.
func (s *Store) Backup(destDir string) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	dest, err := prepareDestination(s.dir, destDir, false)
	if err != nil {
		return err
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	return s.writeBackup(s.dir, dest)
}

// VerifyBackup checks a snapshot and WAL without locking or changing the directory.
func VerifyBackup(dir string) (uint64, error) {
	s := newStore(dir)
	s.legacyReadOwner = make([]uint32, 1)
	defer func() { s.legacyReadOwner = nil }()
	if err := checkDirectory(dir); err != nil {
		return 0, err
	}
	if err := s.readCurrentSnapshot(); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(dir, "wal.log")); errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("%w: snapshot.bin and wal.log are missing", ErrCorrupt)
		} else if err != nil {
			return 0, err
		}
	} else if err != nil {
		return 0, err
	}
	if _, err := readDirectoryWAL(dir, s.LSN(), s); err != nil {
		return 0, err
	}
	s.legacyReadOwner = nil
	if err := s.rebuildSearch(); err != nil {
		return 0, err
	}
	if err := s.VerifyInvariants(); err != nil {
		return 0, err
	}
	for _, user := range s.users[1:] {
		if len(user.TOTPSecretEnc) == 0 {
			continue
		}
		key, err := os.Stat(filepath.Join(dir, "totp.key"))
		if errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("%w: totp.key is missing", ErrCorrupt)
		}
		if err != nil {
			return 0, err
		}
		if !key.Mode().IsRegular() || key.Size() != 32 {
			return 0, fmt.Errorf("%w: totp.key must be a 32-byte file", ErrCorrupt)
		}
		break
	}
	return s.LSN(), nil
}

// VerifyBackupStructural checks snapshot.bin (header, TLV framing, record counts,
// CRC32), wal.log (frame headers, monotonic LSNs, TLV framing, CRC32), and
// totp.key in O(1) RAM without loading records or rebuilding search indexes.
func VerifyBackupStructural(dir string) (uint64, error) {
	if err := checkDirectory(dir); err != nil {
		return 0, err
	}
	var needsTOTP bool
	snapLSN, err := readSnapshotCore(filepath.Join(dir, "snapshot.bin"), nil, true, &needsTOTP)
	snapMissing := errors.Is(err, os.ErrNotExist)
	if snapMissing {
		_, prevErr := os.Lstat(filepath.Join(dir, "snapshot.prev.bin"))
		if prevErr == nil {
			return 0, fmt.Errorf("%w: snapshot.bin is missing while snapshot.prev.bin exists", ErrCorrupt)
		}
		if !errors.Is(prevErr, os.ErrNotExist) {
			return 0, prevErr
		}
	} else if err != nil {
		return 0, err
	}

	walPath := filepath.Join(dir, "wal.log")
	var walLSN uint64
	wf, err := os.Open(walPath)
	if errors.Is(err, os.ErrNotExist) {
		if snapMissing {
			return 0, fmt.Errorf("%w: snapshot.bin and wal.log are missing", ErrCorrupt)
		}
	} else if err != nil {
		return 0, err
	} else {
		defer func() { _ = wf.Close() }()
		scan, err := scanWALHook(wf, snapLSN, nil, func(op byte, payload []byte) error {
			if op == opUser || op == opUpdateUser {
				hasTOTP, ok := hasNonEmptyTag(payload, 8)
				if !ok {
					return fmt.Errorf("record type %d TLV framing", op)
				}
				if hasTOTP {
					needsTOTP = true
				}
				return nil
			}
			if !validateTLVFraming(payload) {
				return fmt.Errorf("record type %d TLV framing", op)
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		walLSN = scan.last
	}

	keyInfo, err := os.Stat(filepath.Join(dir, "totp.key"))
	if errors.Is(err, os.ErrNotExist) {
		if needsTOTP {
			return 0, fmt.Errorf("%w: totp.key is missing", ErrCorrupt)
		}
	} else if err != nil {
		return 0, err
	} else if !keyInfo.Mode().IsRegular() || keyInfo.Size() != 32 {
		return 0, fmt.Errorf("%w: totp.key must be a 32-byte file", ErrCorrupt)
	}
	return max(snapLSN, walLSN), nil
}

type DirReport struct {
	SnapshotExists, SnapshotValid         bool
	SnapshotLSN                           uint64
	PrevSnapshotExists, PrevSnapshotValid bool
	PrevSnapshotLSN                       uint64
	WALBytes                              int64
	WALValidFrames                        int
	WALValidLSN                           uint64
	WALCorruptOffset                      int64 // -1 when the complete WAL is valid.
	WALTrailingBytes                      int64
	HasTOTPKey                            bool
}

// InspectDir checks snapshot framing and reports the structurally valid WAL prefix.
func InspectDir(dir string) (DirReport, error) {
	report := DirReport{WALCorruptOffset: -1}
	if err := checkDirectory(dir); err != nil {
		return report, err
	}
	var err error
	report.SnapshotExists, report.SnapshotValid, report.SnapshotLSN, err = inspectSnapshot(dir, "snapshot.bin")
	if err != nil {
		return report, err
	}
	report.PrevSnapshotExists, report.PrevSnapshotValid, report.PrevSnapshotLSN, err = inspectSnapshot(dir, "snapshot.prev.bin")
	if err != nil {
		return report, err
	}
	base := report.SnapshotLSN
	if !report.SnapshotValid {
		base = report.PrevSnapshotLSN
	}
	scan, err := readDirectoryWAL(dir, base, nil)
	report.WALBytes = scan.end
	report.WALValidFrames, report.WALValidLSN = scan.frames, scan.last
	if errors.Is(err, ErrCorrupt) {
		report.WALCorruptOffset = scan.offset
		report.WALTrailingBytes = scan.end - scan.offset
	} else if err != nil {
		return report, err
	}
	_, err = os.Stat(filepath.Join(dir, "totp.key"))
	report.HasTOTPKey = err == nil
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return report, err
}

func inspectSnapshot(dir, name string) (exists, valid bool, lsn uint64, err error) {
	lsn, err = readSnapshot(filepath.Join(dir, name), nil)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, false, 0, nil
	case errors.Is(err, ErrCorrupt):
		return true, false, 0, nil
	default:
		return true, err == nil, lsn, err
	}
}

type SalvageReport struct {
	UsedPrevSnapshot bool
	RecoveredFrames  int
	RecoveredLSN     uint64
	StoppedAtOffset  int64 // -1 when all WAL bytes were read.
	DroppedBytes     int64
}

// SalvageDir recovers a snapshot and the replayable WAL prefix into an empty directory.
// The source should be offline or a stable copy.
func SalvageDir(srcDir, destDir string) (SalvageReport, error) {
	report := SalvageReport{StoppedAtOffset: -1}
	if err := checkDirectory(srcDir); err != nil {
		return report, err
	}
	s := newStore(srcDir)
	s.legacyReadOwner = make([]uint32, 1)
	_, currentErr := readSnapshot(filepath.Join(srcDir, "snapshot.bin"), s)
	if currentErr != nil {
		if !errors.Is(currentErr, os.ErrNotExist) && !errors.Is(currentErr, ErrCorrupt) {
			s.legacyReadOwner = nil
			return report, currentErr
		}
		s = newStore(srcDir)
		s.legacyReadOwner = make([]uint32, 1)
		_, prevErr := readSnapshot(filepath.Join(srcDir, "snapshot.prev.bin"), s)
		switch {
		case prevErr == nil:
			report.UsedPrevSnapshot = true
		case errors.Is(prevErr, os.ErrNotExist) && errors.Is(currentErr, os.ErrNotExist):
		default:
			s.legacyReadOwner = nil
			return report, errors.Join(currentErr, prevErr)
		}
	}

	scan, err := readDirectoryWAL(srcDir, s.LSN(), s)
	s.legacyReadOwner = nil
	report.RecoveredFrames, report.RecoveredLSN = scan.applied, s.LSN()
	if errors.Is(err, ErrCorrupt) {
		report.StoppedAtOffset = scan.offset
		report.DroppedBytes = scan.end - scan.offset
	} else if err != nil {
		return report, err
	}
	if err := s.rebuildSearch(); err != nil {
		return report, err
	}
	if err := s.VerifyInvariants(); err != nil {
		return report, err
	}
	dest, err := prepareDestination(srcDir, destDir, true)
	if err != nil {
		return report, err
	}
	return report, s.writeBackup(srcDir, dest)
}

func readDirectoryWAL(dir string, base uint64, s *Store) (walScan, error) {
	f, err := os.Open(filepath.Join(dir, "wal.log"))
	if errors.Is(err, os.ErrNotExist) {
		return walScan{}, nil
	}
	if err != nil {
		return walScan{}, err
	}
	defer func() { _ = f.Close() }()
	return scanWAL(f, base, s)
}

func checkDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %q is not a directory", ErrInvalid, path)
	}
	return nil
}

// Resolve existing ancestors as well, so a missing destination under a symlink
// into the source can be rejected before creating directories.
func resolveDestination(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return real, err
	}
	parent, err := resolveDestination(filepath.Dir(path))
	return filepath.Join(parent, filepath.Base(path)), err
}

func prepareDestination(src, dest string, empty bool) (string, error) {
	if dest == "" {
		return "", fmt.Errorf("%w: empty destination path", ErrInvalid)
	}
	sourceInfo, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	dest, err = filepath.Abs(dest)
	if err != nil {
		return "", err
	}
	dest, err = resolveDestination(dest)
	if err != nil {
		return "", err
	}
	for path := dest; ; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err == nil && os.SameFile(sourceInfo, info) {
			return "", fmt.Errorf("%w: destination overlaps source", ErrConflict)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if path == filepath.Dir(path) {
			break
		}
	}
	if err := mkdirBackup(dest); err != nil {
		return "", err
	}
	if empty {
		entries, err := os.ReadDir(dest)
		if err != nil {
			return "", err
		}
		if len(entries) != 0 {
			return "", fmt.Errorf("%w: destination directory is not empty", ErrConflict)
		}
	}
	return dest, nil
}

func mkdirBackup(path string) error {
	if err := checkDirectory(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if err := mkdirBackup(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0750); errors.Is(err, os.ErrExist) {
		if err := checkDirectory(path); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return syncDir(parent)
}

func (s *Store) writeBackup(src, dest string) error {
	tmp := filepath.Join(dest, "snapshot.bin.tmp")
	f, err := createBackupFile(tmp)
	if err != nil {
		return err
	}
	published := false
	var created []string
	defer func() {
		if !published {
			for _, path := range created {
				_ = os.Remove(path)
			}
			_ = os.Remove(tmp)
		}
	}()

	snap := filepath.Join(dest, "snapshot.bin")
	wal := filepath.Join(dest, "wal.log")
	key := filepath.Join(dest, "totp.key")
	for _, path := range []string{snap, wal, key, filepath.Join(dest, "snapshot.prev.bin")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			_ = f.Close()
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: %q exists", ErrConflict, path)
		}
	}
	if err := finishFile(f, s.writeSnapshot(f, time.Now().Unix())); err != nil {
		return err
	}
	if _, err := readSnapshot(tmp, nil); err != nil {
		return err
	}
	if err := copySyncedFile(filepath.Join(src, "totp.key"), key); err == nil {
		created = append(created, key)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err = createBackupFile(wal)
	if err != nil {
		return err
	}
	created = append(created, wal)
	if err := finishFile(f, nil); err != nil {
		return err
	}
	// Make the prerequisites durable before publishing the completion marker.
	if err := syncDir(dest); err != nil {
		return err
	}
	if err := os.Link(tmp, snap); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	} else if err != nil {
		return err
	}
	// Once the marker is visible, keep its prerequisites even if the final sync fails.
	published = true
	return errors.Join(os.Remove(tmp), syncDir(dest))
}

func createBackupFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return f, err
}

func finishFile(f *os.File, err error) error {
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func copySyncedFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := createBackupFile(dest)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := finishFile(out, err); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}
