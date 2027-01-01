package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const backupIncompleteMarker = ".backup.incomplete"

// Backup writes a point-in-time copy to a directory with no existing store data.
// User generation files are hardlinked (falling back to synced copies across devices)
// outside walMu while protected from Generation GC via genPins.
func (s *Store) Backup(destDir string) error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()

	// Reject poisoned or closed stores before touching destDir.
	s.walMu.Lock()
	err := s.writable()
	s.walMu.Unlock()
	if err != nil {
		return err
	}

	dest, err := prepareDestination(s.dir, destDir, false)
	if err != nil {
		return err
	}

	// Read-only pre-check BEFORE acquiring LOCK or creating .backup.incomplete so a
	// mistargeted Backup() cannot touch an already-populated valid store (Minor 1 + Astra M-B).
	for _, name := range []string{
		"LOCK", "snapshot.bin", "snapshot.prev.bin", "wal.log", "totp.key",
		"users", backupIncompleteMarker, "snapshot.tmp", "snapshot.bin.tmp", "wal.tmp",
		erasureBarrierFile, erasureBarrierTmp,
	} {
		path := filepath.Join(dest, name)
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: %q exists", ErrConflict, path)
		}
	}

	// Atomically create and lock LOCK (O_CREATE|O_EXCL + flock) so concurrent Open(dest)
	// and Backup(dest) are mutually exclusive across the full backup lifecycle, and Backup
	// can never take over or unlink a pre-existing LOCK file (Astra H4 + M-B).
	destLock, err := acquireBackupDirLock(dest)
	if err != nil {
		return err
	}
	defer func() {
		if destLock != nil {
			_ = releaseBackupDirLock(dest, destLock, true)
		}
	}()

	// Re-validate no pre-existing store artifacts exist under exclusive LOCK ownership
	// BEFORE creating .backup.incomplete (B5 + Astra H4).
	for _, name := range []string{
		"snapshot.bin", "snapshot.prev.bin", "wal.log", "totp.key",
		"users", backupIncompleteMarker, "snapshot.tmp", "snapshot.bin.tmp", "wal.tmp",
		erasureBarrierFile, erasureBarrierTmp,
	} {
		path := filepath.Join(dest, name)
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: %q exists", ErrConflict, path)
		}
	}

	// Acquire crash-durable incomplete marker under LOCK ownership.
	markerPath := filepath.Join(dest, backupIncompleteMarker)
	mf, err := createBackupFile(markerPath)
	if err != nil {
		return err
	}
	if err := finishFile(mf, nil); err != nil {
		_ = os.Remove(markerPath)
		return err
	}
	if err := syncDir(dest); err != nil {
		_ = os.Remove(markerPath)
		return err
	}

	var (
		published      bool
		createdSnapTmp bool
		createdWalTmp  bool
		createdTOTP    bool
		createdUsers   bool
		renamedWAL     bool
		renamedSnap    bool
	)
	snapTmp := filepath.Join(dest, "snapshot.tmp")
	walTmp := filepath.Join(dest, "wal.tmp")
	keyPath := filepath.Join(dest, "totp.key")
	usersDest := filepath.Join(dest, "users")

	// Safe rollback (B4): NEVER remove .backup.incomplete if any atomic rename
	// has occurred OR if cleaning up staged artifacts / syncing dest fails!
	defer func() {
		if published || renamedWAL || renamedSnap {
			return
		}
		var rmErr error
		if createdWalTmp {
			if e := os.Remove(walTmp); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdSnapTmp {
			if e := os.Remove(snapTmp); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdTOTP {
			if e := os.Remove(keyPath); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdUsers {
			if e := os.RemoveAll(usersDest); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if rmErr == nil && syncDir(dest) == nil {
			_ = os.Remove(markerPath)
			_ = syncDir(dest)
		}
	}()

	// Phase A (outside walMu): durably pre-flush currently dirty users (B3).
	flushed, err := s.preflushDirtyUsers(true)
	if err != nil {
		return err
	}

	// Phase B (inside walMu): flush newly-dirtied users, capture & pin manifest gens,
	// validate & copy totp.key (M3), write snapshot.tmp, and write empty wal.tmp.
	var pinned []userGenDesc
	defer func() {
		if len(pinned) > 0 {
			s.unpinGens(pinned)
		}
	}()

	err = func() error {
		s.walMu.Lock()
		defer s.walMu.Unlock()
		if err := s.writable(); err != nil {
			return err
		}
		for _, uid := range s.snapshotDirtyUserIDs() {
			if !exists(uid, len(s.libs)) {
				continue
			}
			desc, err := s.flushSlotLocked(s.libs[uid])
			if err != nil {
				return err
			}
			if desc.gen != 0 {
				if flushed == nil {
					flushed = make(map[userGenKey]struct{})
				}
				flushed[userGenKey{userID: desc.userID, gen: desc.gen}] = struct{}{}
			}
		}
		// B1 happens-before: snapshotActiveGenList runs AFTER dirtyUsers are drained.
		manifestList := s.snapshotActiveGenList(true)
		pinned = manifestList
		if err := s.validateManifestForPublish(manifestList, s.lsn.Load()); err != nil {
			return err
		}

		// Validate required totp.key presence & 32-byte regular file format before publishing (M3).
		s.accountsMu.RLock()
		needsTOTP := s.hasTOTPUsersLocked()
		s.accountsMu.RUnlock()

		s.totpMu.Lock()
		totpCopied, totpErr := copyValidatedTOTPKey(s.dir, keyPath, needsTOTP)
		s.totpMu.Unlock()
		if totpErr != nil {
			return totpErr
		}
		createdTOTP = totpCopied

		f, err := createBackupFile(snapTmp)
		if err != nil {
			return err
		}
		createdSnapTmp = true
		if err := finishFile(f, s.writeSnapshotV2(f, time.Now().Unix(), manifestList)); err != nil {
			return err
		}
		if _, err := readSnapshotMeta(snapTmp, snapshotReadOpts{}); err != nil {
			return err
		}

		wf, err := createBackupFile(walTmp)
		if err != nil {
			return err
		}
		createdWalTmp = true
		return finishFile(wf, nil)
	}()
	if err != nil {
		return err
	}

	// Phase C (outside walMu, while referenced generations remain pinned in genPins):
	// durably sync any DisableSync runtime gens (B3), structurally verify reused source
	// generations (B6), and hardlink (or copy on EXDEV) immutable PZU1 files into dest/users/.
	if len(pinned) > 0 {
		if _, err := ensureUserDir(usersDest); err != nil {
			return err
		}
		createdUsers = true
		syncedShards := make(map[string]struct{})
		for _, desc := range pinned {
			srcPath := userGenPath(s.dir, desc.userID, desc.gen)
			if err := s.ensureGenDurable(desc.userID, desc.gen); err != nil {
				return err
			}
			if _, fresh := flushed[userGenKey{userID: desc.userID, gen: desc.gen}]; !fresh {
				if err := s.verifyUserGenFastOrFull(srcPath, desc); err != nil {
					return err
				}
			}
			shardDir := userShardDir(dest, desc.userID)
			if _, seen := syncedShards[shardDir]; !seen {
				if _, err := ensureUserDir(shardDir); err != nil {
					return err
				}
				syncedShards[shardDir] = struct{}{}
			}
			dstPath := userGenPath(dest, desc.userID, desc.gen)
			preLinkStamp, preLinkOK, _ := lstatUserGenStamp(srcPath)
			linked, err := linkOrCopySyncedFile(srcPath, dstPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("%w %q", errMissingUserGen, srcPath)
				}
				return err
			}
			if linked && preLinkOK {
				s.refreshVerifiedGenAfterLink(desc.userID, desc.gen, srcPath, preLinkStamp)
			}
		}
		for shardDir := range syncedShards {
			if err := syncDir(shardDir); err != nil {
				return err
			}
		}
		if err := syncDir(usersDest); err != nil {
			return err
		}
	}

	// Ensure prerequisites are durable before atomic publication.
	if err := syncDir(dest); err != nil {
		return err
	}
	if err := os.Rename(walTmp, filepath.Join(dest, "wal.log")); err != nil {
		return err
	}
	renamedWAL = true
	if s.fault != nil {
		if err := s.fault("backup.rename_snap"); err != nil {
			return err
		}
	}
	if err := os.Rename(snapTmp, filepath.Join(dest, "snapshot.bin")); err != nil {
		return err
	}
	renamedSnap = true
	if s.fault != nil {
		if err := s.fault("backup.final_sync"); err != nil {
			return err
		}
	}
	// Make snapshot.bin and wal.log durable BEFORE removing .backup.incomplete.
	if err := syncDir(dest); err != nil {
		return err
	}
	if err := os.Remove(markerPath); err != nil {
		return err
	}
	published = true
	if err := syncDir(dest); err != nil {
		return err
	}
	lock := destLock
	destLock = nil
	return releaseBackupDirLock(dest, lock, true)
}

func (s *Store) hasTOTPUsersLocked() bool {
	for _, user := range s.users[1:] {
		if len(user.TOTPSecretEnc) > 0 {
			return true
		}
	}
	return false
}

func copyValidatedTOTPKey(srcDir, destKeyPath string, required bool) (copied bool, err error) {
	srcKeyPath := filepath.Join(srcDir, "totp.key")
	info, err := os.Lstat(srcKeyPath)
	if errors.Is(err, os.ErrNotExist) {
		if required {
			return false, fmt.Errorf("%w: totp.key is missing", ErrCorrupt)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		return false, fmt.Errorf("%w: totp.key must be a 32-byte file", ErrCorrupt)
	}
	if err := copySyncedFile(srcKeyPath, destKeyPath); err != nil {
		return false, err
	}
	return true, nil
}

var linkUserGenFile = os.Link

func linkOrCopySyncedFile(src, dst string) (bool, error) {
	err := linkUserGenFile(src, dst)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EPERM) {
		return false, copySyncedFile(src, dst)
	}
	return false, err
}

func checkBackupIncompleteMarkers(dir string) error {
	for _, name := range []string{backupIncompleteMarker, "snapshot.tmp", "snapshot.bin.tmp", "wal.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("%w: incomplete backup marker %q present", ErrCorrupt, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// hasUsersDirFiles streams users/ in bounded O(1)-RAM ReadDir batches (P8),
// rejecting a symlinked users/ root or shard directory (B12).
func hasUsersDirFiles(dir string) (bool, error) {
	usersDir := filepath.Join(dir, "users")
	ok, err := checkRealDir(usersDir)
	if err != nil || !ok {
		return false, err
	}
	uf, err := os.Open(usersDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = uf.Close() }()

	for {
		entries, err := uf.ReadDir(64)
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 {
				return false, fmt.Errorf("%w: symlink %q inside users/", ErrCorrupt, entry.Name())
			}
			if !entry.IsDir() {
				return true, nil
			}
			shardDir := filepath.Join(usersDir, entry.Name())
			sf, serr := os.Open(shardDir)
			if serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					continue
				}
				return false, serr
			}
			sub, rerr := sf.ReadDir(1)
			_ = sf.Close()
			if len(sub) > 0 {
				return true, nil
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return false, rerr
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// verifyWALStartsAtLSN1 checks that wal.log exists, is non-empty, and its first
// frame has a valid header with LSN == 1 (used by B9 when snapshot.bin is missing
// while users/ contains generation files).
func verifyWALStartsAtLSN1(walPath string) error {
	f, err := os.Open(walPath)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: snapshot.bin missing while users/ is populated and wal.log is absent", ErrCorrupt)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var hdr [walHeader]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return wrapReadCorrupt("snapshot.bin missing while users/ is populated and wal.log is empty or truncated", err)
	}
	if !validWALHeader(hdr[:]) || byteOrder.Uint64(hdr[8:16]) != 1 {
		return fmt.Errorf("%w: snapshot.bin missing while users/ is populated and wal.log does not start at LSN 1", ErrCorrupt)
	}
	return nil
}

// acquireBackupDirLock atomically creates LOCK with O_CREATE|O_EXCL and acquires
// an exclusive non-blocking flock so Backup() and SalvageDir() can never take over
// or delete a pre-existing LOCK file while remaining mutually exclusive with Open()
// (Astra H4 + M-B).
func acquireBackupDirLock(dir string) (*os.File, error) {
	lockPath := filepath.Join(dir, "LOCK")
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%w: %q exists", ErrConflict, lockPath)
		}
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// Another caller (e.g. concurrent Open()) won flock on this LOCK inode;
		// never unlink it while they may hold the lock.
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: store directory %q is locked", ErrConflict, dir)
		}
		return nil, err
	}
	return lock, nil
}

// verifyUserGenFileCovered streams the entire PZU1 generation file in O(1) memory,
// validates its trailing IEEE CRC32 and header against its canonical (uid, gen) path,
// and verifies the replayed WAL covers all mutations up through includedLSN
// (Astra H1 + H-C + L-A).
func (s *Store) verifyUserGenFileCovered(path string, uid uint32, gen uint64) error {
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %q disappeared during coverage check", ErrCorrupt, path)
		}
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrCorrupt, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	fileSize := fi.Size()
	if !fi.Mode().IsRegular() || fileSize < userFileMinSize {
		return fmt.Errorf("%w: %q invalid PZU1 file size %d", ErrCorrupt, path, fileSize)
	}

	br := getBufioReader(f)
	defer putBufioReader(br)
	sum := crc32.NewIEEE()

	var hdr [userFileHeader]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return wrapReadCorrupt("PZU1 header", err)
	}
	_, _ = sum.Write(hdr[:])
	if _, err := io.CopyN(sum, br, fileSize-userFileHeader-crcSize); err != nil {
		return wrapReadCorrupt("PZU1 body", err)
	}
	var trailer [crcSize]byte
	if _, err := io.ReadFull(br, trailer[:]); err != nil {
		return wrapReadCorrupt("PZU1 checksum", err)
	}
	var extra [1]byte
	if n, err := br.Read(extra[:]); n > 0 {
		return fmt.Errorf("%w: %q trailing bytes after PZU1 checksum", ErrCorrupt, path)
	} else if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("PZU1 trailer EOF: %w", err)
	}
	if byteOrder.Uint32(trailer[:]) != sum.Sum32() {
		return fmt.Errorf("%w: %q PZU1 checksum mismatch", ErrCorrupt, path)
	}

	if string(hdr[0:4]) != userFileMagic ||
		byteOrder.Uint16(hdr[4:6]) != userFileVersion ||
		byteOrder.Uint16(hdr[6:8]) != 0 {
		return fmt.Errorf("%w: %q invalid PZU1 header", ErrCorrupt, path)
	}
	for i := 52; i < userFileHeader; i++ {
		if hdr[i] != 0 {
			return fmt.Errorf("%w: %q nonzero PZU1 reserved header", ErrCorrupt, path)
		}
	}
	hdrUID := byteOrder.Uint32(hdr[8:12])
	hdrGen := byteOrder.Uint64(hdr[12:20])
	includedLSN := byteOrder.Uint64(hdr[20:28])
	bookCount := byteOrder.Uint32(hdr[28:32])
	readCount := byteOrder.Uint32(hdr[32:36])
	logCount := byteOrder.Uint32(hdr[36:40])
	jobCount := byteOrder.Uint32(hdr[40:44])
	smartShelfNext := byteOrder.Uint32(hdr[44:48])
	activeImportCount := byteOrder.Uint32(hdr[48:52])
	if hdrUID != uid || hdrGen != gen || activeImportCount > jobCount {
		return fmt.Errorf("%w: %q PZU1 header identity or count mismatch", ErrCorrupt, path)
	}
	if includedLSN == 0 && (bookCount|readCount|logCount|jobCount|smartShelfNext|activeImportCount != 0 || fileSize != userFileMinSize) {
		return fmt.Errorf("%w: %q PZU1 has persisted state with includedLSN 0", ErrCorrupt, path)
	}
	if !exists(uid, len(s.libs)) || s.libs[uid] == nil {
		return fmt.Errorf("%w: %q user %d not covered by WAL history without snapshot.bin", ErrCorrupt, path, uid)
	}
	slot := s.libs[uid]
	lastMutLSN := slot.lastMutLSN.Load()
	if includedLSN > s.LSN() || lastMutLSN < includedLSN {
		return fmt.Errorf("%w: %q includedLSN %d exceeds WAL coverage (store LSN %d, user lastMutLSN %d) without snapshot.bin",
			ErrCorrupt, path, includedLSN, s.LSN(), lastMutLSN)
	}
	return nil
}

// verifyUsersDirCoveredByStore checks that every canonical user generation file
// under users/ has a valid PZU1 header whose includedLSN is fully covered by the
// replayed WAL for that user (B9 + Astra H1).
func (s *Store) verifyUsersDirCoveredByStore(dir string) error {
	usersDir := filepath.Join(dir, "users")
	ok, err := checkRealDir(usersDir)
	if err != nil || !ok {
		return err
	}
	uf, err := os.Open(usersDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = uf.Close() }()

	for {
		shards, rerr := uf.ReadDir(64)
		for _, se := range shards {
			if se.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: symlink %q inside users/", ErrCorrupt, se.Name())
			}
			if !se.IsDir() {
				return fmt.Errorf("%w: unexpected file %q in users/ without snapshot.bin", ErrCorrupt, se.Name())
			}
			shardDir := filepath.Join(usersDir, se.Name())
			sf, serr := os.Open(shardDir)
			if serr != nil {
				return serr
			}
			for {
				files, ferr := sf.ReadDir(64)
				for _, fe := range files {
					if fe.Type()&os.ModeSymlink != 0 {
						_ = sf.Close()
						return fmt.Errorf("%w: symlink %q in users/%s", ErrCorrupt, fe.Name(), se.Name())
					}
					// Tolerate stale regular .u-<id>-*.tmp files left by a mid-eviction crash (Minor 2).
					if fe.Type().IsRegular() && isUserGenTempFilename(fe.Name()) {
						continue
					}
					uid, gen, ok := parseUserGenRelPath(se.Name(), fe.Name())
					if !ok {
						_ = sf.Close()
						return fmt.Errorf("%w: users/%s/%s malformed generation path without snapshot.bin", ErrCorrupt, se.Name(), fe.Name())
					}
					if err := s.verifyUserGenFileCovered(filepath.Join(shardDir, fe.Name()), uid, gen); err != nil {
						_ = sf.Close()
						return err
					}
				}
				if errors.Is(ferr, io.EOF) {
					break
				}
				if ferr != nil {
					_ = sf.Close()
					return ferr
				}
			}
			_ = sf.Close()
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// loadReadOnlySnapshotAndWAL loads snapshot.bin (v1 or v2) and wal.log strictly
// read-only into an ephemeral in-memory Store without locking or modifying dir.
func loadReadOnlySnapshotAndWAL(dir string) (*Store, error) {
	if err := checkDirectory(dir); err != nil {
		return nil, err
	}
	if err := checkBackupIncompleteMarkers(dir); err != nil {
		return nil, err
	}
	if _, err := checkRealDir(filepath.Join(dir, "users")); err != nil {
		return nil, err
	}
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	if err != nil {
		return nil, err
	}
	s := newStore(dir)
	s.legacyReadOwner = make([]uint32, 1)
	defer func() { s.legacyReadOwner = nil }()

	snapMeta, err := s.readCurrentSnapshotMeta()
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrCorrupt) {
		if _, err := os.Stat(filepath.Join(dir, "wal.log")); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: snapshot.bin and wal.log are missing", ErrCorrupt)
		} else if err != nil {
			return nil, err
		}
		hasUsers, err := hasUsersDirFiles(dir)
		if err != nil {
			return nil, err
		}
		if hasUsers {
			return nil, fmt.Errorf("%w: users/ files present without v2 snapshot.bin", ErrCorrupt)
		}
	} else if err != nil {
		return nil, err
	} else if snapMeta.version == snapVersionV2 {
		s.legacyReadOwner = nil
	} else {
		hasUsers, err := hasUsersDirFiles(dir)
		if err != nil {
			return nil, err
		}
		if hasUsers {
			return nil, fmt.Errorf("%w: users/ files present with v1 snapshot.bin", ErrCorrupt)
		}
	}

	if _, err := readDirectoryWAL(dir, s.LSN(), s); err != nil {
		return nil, err
	}
	s.legacyReadOwner = nil
	if hasBarrier && s.LSN() < barrierLSN {
		return nil, fmt.Errorf("%w: store LSN %d predates erasure barrier LSN %d", ErrCorrupt, s.LSN(), barrierLSN)
	}
	return s, nil
}

// VerifyBackup checks a snapshot, referenced PZU1 user generations, and WAL
// strictly read-only without locking or modifying the target directory.
func VerifyBackup(dir string) (uint64, error) {
	s, err := loadReadOnlySnapshotAndWAL(dir)
	if err != nil {
		return 0, err
	}
	if err := s.rebuildSearch(); err != nil {
		return 0, err
	}
	for _, verify := range []func() error{s.verifyCatalog, s.verifyAccounts, s.verifyLibrariesStreaming, s.search.verify} {
		if err := verify(); err != nil {
			return 0, err
		}
	}
	if err := verifyTOTPKeyFile(dir, s.hasTOTPUsersLocked()); err != nil {
		return 0, err
	}
	return s.LSN(), nil
}

func verifyTOTPKeyFile(dir string, required bool) error {
	key, err := os.Stat(filepath.Join(dir, "totp.key"))
	if errors.Is(err, os.ErrNotExist) {
		if required {
			return fmt.Errorf("%w: totp.key is missing", ErrCorrupt)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !key.Mode().IsRegular() || key.Size() != 32 {
		return fmt.Errorf("%w: totp.key must be a 32-byte file", ErrCorrupt)
	}
	return nil
}

// VerifyBackupStructural checks snapshot.bin (v1 or v2 header, TLV framing,
// record counts, CRC32), every v2 manifest-referenced PZU1 user generation file
// (existence, includedLSN <= snapshotLSN, header/size/counts/TLV/CRC32),
// wal.log, and totp.key in O(1) RAM without loading records or rebuilding search indexes.
func VerifyBackupStructural(dir string) (uint64, error) {
	if err := checkDirectory(dir); err != nil {
		return 0, err
	}
	if err := checkBackupIncompleteMarkers(dir); err != nil {
		return 0, err
	}
	if _, err := checkRealDir(filepath.Join(dir, "users")); err != nil {
		return 0, err
	}
	barrierLSN, hasBarrier, err := readErasureBarrier(dir)
	if err != nil {
		return 0, err
	}
	var needsTOTP bool
	snapMeta, err := readSnapshotMeta(filepath.Join(dir, "snapshot.bin"), snapshotReadOpts{
		checkTLV:  true,
		needsTOTP: &needsTOTP,
		onUserGen: func(desc userGenDesc) error {
			return verifyUserGenFileStructural(userGenPath(dir, desc.userID, desc.gen), desc)
		},
	})
	snapMissing := errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrCorrupt)
	if snapMissing {
		_, prevErr := os.Lstat(filepath.Join(dir, "snapshot.prev.bin"))
		if prevErr == nil {
			return 0, fmt.Errorf("%w: snapshot.bin is missing while snapshot.prev.bin exists", ErrCorrupt)
		}
		if !errors.Is(prevErr, os.ErrNotExist) {
			return 0, prevErr
		}
		hasUsers, err := hasUsersDirFiles(dir)
		if err != nil {
			return 0, err
		}
		if hasUsers {
			return 0, fmt.Errorf("%w: users/ files present without v2 snapshot.bin", ErrCorrupt)
		}
	} else if err != nil {
		return 0, err
	} else if snapMeta.version != snapVersionV2 {
		hasUsers, err := hasUsersDirFiles(dir)
		if err != nil {
			return 0, err
		}
		if hasUsers {
			return 0, fmt.Errorf("%w: users/ files present with v1 snapshot.bin", ErrCorrupt)
		}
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
		scan, err := scanWALHook(wf, snapMeta.lsn, nil, func(op byte, payload []byte) error {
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
			if op == opBatch {
				return validateBatchPayloadTLV(payload)
			}
			if op == opWork || op == opEdition {
				if !validateLegacyGlobalPayload(op, payload) {
					return fmt.Errorf("record type %d TLV framing", op)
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

	if err := verifyTOTPKeyFile(dir, needsTOTP); err != nil {
		return 0, err
	}
	finalLSN := max(snapMeta.lsn, walLSN)
	if hasBarrier && finalLSN < barrierLSN {
		return 0, fmt.Errorf("%w: store LSN %d predates erasure barrier LSN %d", ErrCorrupt, finalLSN, barrierLSN)
	}
	return finalLSN, nil
}

type DirReport struct {
	SnapshotExists, SnapshotValid         bool
	SnapshotVersion                       uint32
	SnapshotLSN                           uint64
	SnapshotUserFiles                     int
	SnapshotMissingUserFiles              int
	SnapshotCorruptUserFiles              int
	PrevSnapshotExists, PrevSnapshotValid bool
	PrevSnapshotVersion                   uint32
	PrevSnapshotLSN                       uint64
	PrevSnapshotUserFiles                 int
	PrevSnapshotMissingUserFiles          int
	PrevSnapshotCorruptUserFiles          int
	WALBytes                              int64
	WALValidFrames                        int
	WALValidLSN                           uint64
	WALCorruptOffset                      int64 // -1 when the complete WAL is valid.
	WALTrailingBytes                      int64
	HasTOTPKey                            bool
	IncompleteBackup                      bool
}

// InspectDir checks snapshot framing, inline TLV validity (M4), v2 manifest user files,
// and the structurally valid WAL prefix.
func InspectDir(dir string) (DirReport, error) {
	report := DirReport{WALCorruptOffset: -1}
	if err := checkDirectory(dir); err != nil {
		return report, err
	}
	if _, err := checkRealDir(filepath.Join(dir, "users")); err != nil {
		return report, err
	}
	for _, name := range []string{backupIncompleteMarker, "wal.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			report.IncompleteBackup = true
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return report, err
		}
	}

	cur, err := inspectSnapshot(dir, "snapshot.bin")
	if err != nil {
		return report, err
	}
	report.SnapshotExists = cur.exists
	report.SnapshotValid = cur.valid
	report.SnapshotVersion = cur.version
	report.SnapshotLSN = cur.lsn
	report.SnapshotUserFiles = cur.userFiles
	report.SnapshotMissingUserFiles = cur.missingUserFiles
	report.SnapshotCorruptUserFiles = cur.corruptUserFiles

	prev, err := inspectSnapshot(dir, "snapshot.prev.bin")
	if err != nil {
		return report, err
	}
	report.PrevSnapshotExists = prev.exists
	report.PrevSnapshotValid = prev.valid
	report.PrevSnapshotVersion = prev.version
	report.PrevSnapshotLSN = prev.lsn
	report.PrevSnapshotUserFiles = prev.userFiles
	report.PrevSnapshotMissingUserFiles = prev.missingUserFiles
	report.PrevSnapshotCorruptUserFiles = prev.corruptUserFiles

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

type snapInspection struct {
	exists           bool
	valid            bool
	version          uint32
	lsn              uint64
	userFiles        int
	missingUserFiles int
	corruptUserFiles int
}

func inspectSnapshot(dir, name string) (snapInspection, error) {
	var res snapInspection
	var ioErr error
	meta, err := readSnapshotMeta(filepath.Join(dir, name), snapshotReadOpts{
		checkTLV: true, // M4: validate inline catalog/account TLV framing too.
		onUserGen: func(desc userGenDesc) error {
			res.userFiles++
			uerr := verifyUserGenFileStructural(userGenPath(dir, desc.userID, desc.gen), desc)
			if uerr == nil {
				return nil
			}
			if errors.Is(uerr, errMissingUserGen) {
				res.missingUserFiles++
				return nil
			}
			if errors.Is(uerr, ErrCorrupt) {
				res.corruptUserFiles++
				return nil
			}
			ioErr = uerr
			return uerr
		},
	})
	if ioErr != nil {
		return snapInspection{exists: true}, ioErr
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return snapInspection{}, nil
	case errors.Is(err, ErrCorrupt):
		return snapInspection{exists: true, valid: false}, nil
	case err != nil:
		return snapInspection{exists: true}, err
	default:
		res.exists = true
		res.version = meta.version
		res.lsn = meta.lsn
		res.valid = res.missingUserFiles == 0 && res.corruptUserFiles == 0
		return res, nil
	}
}

type SalvageReport struct {
	UsedPrevSnapshot bool
	RecoveredFrames  int
	RecoveredLSN     uint64
	StoppedAtOffset  int64 // -1 when all WAL bytes were read.
	DroppedBytes     int64
}

// trySalvageCheckpoint loads a checkpoint, eagerly validates every referenced
// PZU1 file, replays the longest valid WAL prefix, rebuilds search, and runs
// full VerifyInvariants() BEFORE accepting the candidate (M2).
// If minSnapLSN > 0, checkpoints whose own LSN < minSnapLSN are refused (used
// to prevent falling back to a pre-erasure snapshot.prev.bin).
// If barrierLSN > 0, recovered state with LSN < barrierLSN is refused.
func trySalvageCheckpoint(srcDir, snapName string, minSnapLSN, barrierLSN uint64) (*Store, walScan, int64, int64, error) {
	s := newStore(srcDir)
	s.legacyReadOwner = make([]uint32, 1)
	meta, err := readSnapshotMeta(filepath.Join(srcDir, snapName), snapshotReadOpts{store: s})
	if err != nil {
		s.legacyReadOwner = nil
		return nil, walScan{}, -1, 0, err
	}
	if minSnapLSN > 0 && meta.lsn < minSnapLSN {
		s.legacyReadOwner = nil
		return nil, walScan{}, -1, 0, fmt.Errorf("%w: %s LSN %d predates erasure barrier LSN %d", ErrCorrupt, snapName, meta.lsn, minSnapLSN)
	}
	if meta.version == snapVersionV2 {
		s.legacyReadOwner = nil
		for uid := uint32(1); int(uid) < len(s.libs); uid++ {
			if s.users[uid].Erased {
				continue
			}
			if err := s.hydrateColdSlotForRecovery(uid); err != nil {
				return nil, walScan{}, -1, 0, err
			}
		}
	}
	// Verify snapshot invariants BEFORE WAL replay too (catches cross-user duplicate
	// IDs or corrupt checkpoint state so SalvageDir falls back to snapshot.prev.bin — M2).
	if err := s.verifyInvariantsLocked(); err != nil {
		s.legacyReadOwner = nil
		return nil, walScan{}, -1, 0, err
	}
	scan, walErr := readDirectoryWAL(srcDir, s.LSN(), s)
	s.legacyReadOwner = nil
	stoppedAt := int64(-1)
	var dropped int64
	if errors.Is(walErr, ErrCorrupt) {
		stoppedAt = scan.offset
		dropped = scan.end - scan.offset
	} else if walErr != nil {
		return nil, walScan{}, -1, 0, walErr
	}
	if barrierLSN > 0 && s.LSN() < barrierLSN {
		return nil, walScan{}, -1, 0, fmt.Errorf("%w: recovered LSN %d predates erasure barrier LSN %d", ErrCorrupt, s.LSN(), barrierLSN)
	}
	if err := s.rebuildSearch(); err != nil {
		return nil, walScan{}, -1, 0, err
	}
	if err := s.VerifyInvariants(); err != nil {
		return nil, walScan{}, -1, 0, err
	}
	return s, scan, stoppedAt, dropped, nil
}

// SalvageDir recovers a single coherent checkpoint (snapshot.bin or snapshot.prev.bin
// with its exact matching PZU1 user generations) plus the replayable WAL prefix into
// an empty destination directory as a self-contained v2 store.
func SalvageDir(srcDir, destDir string) (SalvageReport, error) {
	report := SalvageReport{StoppedAtOffset: -1}
	if err := checkDirectory(srcDir); err != nil {
		return report, err
	}
	// Unconditionally reject interrupted backup directories (matching Open and InspectDir — Astra M2).
	for _, marker := range []string{backupIncompleteMarker, "wal.tmp"} {
		if _, merr := os.Lstat(filepath.Join(srcDir, marker)); merr == nil {
			return report, fmt.Errorf("%w: incomplete backup marker %q present", ErrCorrupt, marker)
		} else if !errors.Is(merr, os.ErrNotExist) {
			return report, merr
		}
	}
	barrierLSN, hasBarrier, err := readErasureBarrier(srcDir)
	if err != nil {
		return report, err
	}

	s, scan, stoppedAt, dropped, currentErr := trySalvageCheckpoint(srcDir, "snapshot.bin", 0, barrierLSN)
	if currentErr != nil {
		if !errors.Is(currentErr, os.ErrNotExist) && !errors.Is(currentErr, ErrCorrupt) {
			return report, currentErr
		}
		var prevErr error
		s, scan, stoppedAt, dropped, prevErr = trySalvageCheckpoint(srcDir, "snapshot.prev.bin", barrierLSN, barrierLSN)
		switch {
		case prevErr == nil:
			report.UsedPrevSnapshot = true
		case errors.Is(prevErr, os.ErrNotExist) && errors.Is(currentErr, os.ErrNotExist):
			// WAL-only salvage: fail closed if users/ is populated without a complete WAL starting at LSN 1 (B9).
			hasUsers, uerr := hasUsersDirFiles(srcDir)
			if uerr != nil {
				return report, uerr
			}
			if hasUsers {
				if err := verifyWALStartsAtLSN1(filepath.Join(srcDir, "wal.log")); err != nil {
					return report, err
				}
			}
			s = newStore(srcDir)
			s.legacyReadOwner = make([]uint32, 1)
			var walErr error
			scan, walErr = readDirectoryWAL(srcDir, 0, s)
			s.legacyReadOwner = nil
			stoppedAt, dropped = -1, 0
			if errors.Is(walErr, ErrCorrupt) {
				stoppedAt = scan.offset
				dropped = scan.end - scan.offset
			} else if walErr != nil {
				return report, walErr
			}
			if hasBarrier && s.LSN() < barrierLSN {
				return report, fmt.Errorf("%w: recovered LSN %d predates erasure barrier LSN %d", ErrCorrupt, s.LSN(), barrierLSN)
			}
			if hasUsers {
				if err := s.verifyUsersDirCoveredByStore(srcDir); err != nil {
					return report, err
				}
			}
			if err := s.rebuildSearch(); err != nil {
				return report, err
			}
			if err := s.VerifyInvariants(); err != nil {
				return report, err
			}
		default:
			return report, errors.Join(currentErr, prevErr)
		}
	}

	// Validate required totp.key presence & format BEFORE creating/publishing destination (M3).
	if err := verifyTOTPKeyFile(srcDir, s.hasTOTPUsersLocked()); err != nil {
		return report, err
	}

	report.RecoveredFrames = scan.applied
	report.RecoveredLSN = s.LSN()
	report.StoppedAtOffset = stoppedAt
	report.DroppedBytes = dropped

	dest, err := prepareDestination(srcDir, destDir, true)
	if err != nil {
		return report, err
	}
	return report, s.writeSelfContainedV2(srcDir, dest)
}

// writeSelfContainedV2 writes a complete, verified, self-contained v2 store
// (snapshot.bin + freshly encoded PZU1 files + empty wal.log + validated totp.key)
// into dest using LOCK + exclusive .backup.incomplete atomic completion protocol (B4, B5, M3, Astra H4).
func (s *Store) writeSelfContainedV2(srcDir, dest string) error {
	destLock, err := acquireBackupDirLock(dest)
	if err != nil {
		return err
	}
	defer func() {
		if destLock != nil {
			_ = releaseBackupDirLock(dest, destLock, true)
		}
	}()

	// Re-verify under exclusive LOCK ownership that dest contains ONLY our LOCK
	// file BEFORE creating .backup.incomplete, preventing concurrent Open() or
	// SalvageDir() calls from racing and clobbering a sibling store (B5 + Astra H4 + M-B).
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != "LOCK" {
		return fmt.Errorf("%w: destination directory is not empty", ErrConflict)
	}

	markerPath := filepath.Join(dest, backupIncompleteMarker)
	mf, err := createBackupFile(markerPath)
	if err != nil {
		return err
	}
	if err := finishFile(mf, nil); err != nil {
		_ = os.Remove(markerPath)
		return err
	}
	if err := syncDir(dest); err != nil {
		_ = os.Remove(markerPath)
		return err
	}

	var (
		published      bool
		createdSnapTmp bool
		createdWalTmp  bool
		createdTOTP    bool
		createdUsers   bool
		renamedWAL     bool
		renamedSnap    bool
	)
	snapTmp := filepath.Join(dest, "snapshot.tmp")
	walTmp := filepath.Join(dest, "wal.tmp")
	keyPath := filepath.Join(dest, "totp.key")
	usersDest := filepath.Join(dest, "users")
	defer func() {
		if published || renamedWAL || renamedSnap {
			return
		}
		var rmErr error
		if createdWalTmp {
			if e := os.Remove(walTmp); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdSnapTmp {
			if e := os.Remove(snapTmp); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdTOTP {
			if e := os.Remove(keyPath); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if createdUsers {
			if e := os.RemoveAll(usersDest); e != nil && !errors.Is(e, os.ErrNotExist) {
				rmErr = errors.Join(rmErr, e)
			}
		}
		if rmErr == nil && syncDir(dest) == nil {
			_ = os.Remove(markerPath)
			_ = syncDir(dest)
		}
	}()

	var manifest []userGenDesc
	lsn := s.LSN()
	for uid := uint32(1); int(uid) < len(s.libs); uid++ {
		if s.users[uid].Erased {
			continue
		}
		slot := s.libs[uid]
		if slot == nil || slot.lib == nil || !slot.lib.hasPersistedState() {
			continue
		}
		gen, err := s.nextUserGen()
		if err != nil {
			return err
		}
		createdUsers = true
		desc, err := writeUserGenFileDesc(dest, uid, gen, lsn, slot.lib, false)
		if err != nil {
			return err
		}
		manifest = append(manifest, desc)
	}

	totpCopied, err := copyValidatedTOTPKey(srcDir, keyPath, s.hasTOTPUsersLocked())
	if err != nil {
		return err
	}
	createdTOTP = totpCopied

	sf, err := createBackupFile(snapTmp)
	if err != nil {
		return err
	}
	createdSnapTmp = true
	if err := finishFile(sf, s.writeSnapshotV2(sf, time.Now().Unix(), manifest)); err != nil {
		return err
	}
	if _, err := readSnapshotMeta(snapTmp, snapshotReadOpts{}); err != nil {
		return err
	}
	wf, err := createBackupFile(walTmp)
	if err != nil {
		return err
	}
	createdWalTmp = true
	if err := finishFile(wf, nil); err != nil {
		return err
	}
	if err := syncDir(dest); err != nil {
		return err
	}
	if err := os.Rename(walTmp, filepath.Join(dest, "wal.log")); err != nil {
		return err
	}
	renamedWAL = true
	if err := os.Rename(snapTmp, filepath.Join(dest, "snapshot.bin")); err != nil {
		return err
	}
	renamedSnap = true
	if err := syncDir(dest); err != nil {
		return err
	}
	if err := os.Remove(markerPath); err != nil {
		return err
	}
	published = true
	if err := syncDir(dest); err != nil {
		return err
	}
	lock := destLock
	destLock = nil
	return releaseBackupDirLock(dest, lock, true)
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
