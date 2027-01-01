package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

func seedStore(t *testing.T, dir string) uint64 {
	t.Helper()
	st, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := st.PutWork(model.Work{Key: "w:1", Title: "The Left Hand of Darkness", Authors: []string{"Ursula K. Le Guin"}}); err != nil {
		_ = st.Close()
		t.Fatalf("put work: %v", err)
	}
	lsn := st.LSN()
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	return lsn
}

func TestParseMemLimit(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"1024", 1024, true},
		{"512B", 512, true},
		{"64KiB", 64 << 10, true},
		{"3200MiB", 3200 << 20, true},
		{"4GiB", 4 << 30, true},
		{"2GB", 2_000_000_000, true},
		{"1TiB", 1 << 40, true},
		{"", 0, false},
		{"0", 0, false},
		{"-10MiB", 0, false},
		{"10XB", 0, false},
		{"999999999999TiB", 0, false},
	}
	for _, tc := range cases {
		got, err := parseMemLimit(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("parseMemLimit(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("parseMemLimit(%q) succeeded (%d), expected error", tc.in, got)
		}
	}
}

func TestCLIBackupVerifyInspectSalvage(t *testing.T) {
	t.Setenv("HB_ADMIN_SOCK", "")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	backupDir := filepath.Join(base, "backup")
	salvageDir := filepath.Join(base, "salvaged")

	seedStore(t, dataDir)

	var out, errBuf bytes.Buffer

	// inspect
	if code := run([]string{"inspect", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("inspect exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "valid_frames=1") || !strings.Contains(out.String(), "corrupt_offset=-1") {
		t.Errorf("unexpected inspect output:\n%s", out.String())
	}

	// backup (also verifies!)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", dataDir, "-out", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("backup exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Backup complete and verified") {
		t.Errorf("unexpected backup output:\n%s", out.String())
	}

	// verify (full semantic default)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"verify", "-data", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("verify exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Verified OK") {
		t.Errorf("unexpected verify output:\n%s", out.String())
	}

	// verify -structural (O(1)-RAM structural mode)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"verify", "-structural", "-data", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("verify -structural exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Verified OK") {
		t.Errorf("unexpected verify -structural output:\n%s", out.String())
	}

	// backup -full-verify
	fullBackupDir := filepath.Join(base, "backup-full")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-full-verify", "-data", dataDir, "-out", fullBackupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("backup -full-verify exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Backup complete and verified") {
		t.Errorf("unexpected backup -full-verify output:\n%s", out.String())
	}

	// Append garbage trailing bytes to WAL in backupDir, then salvage into salvageDir.
	walPath := filepath.Join(backupDir, "wal.log")
	f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("CORRUPT-TAIL"))
	_ = f.Close()

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"salvage", "-data", backupDir, "-out", salvageDir}, &out, &errBuf); code != 0 {
		t.Fatalf("salvage exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Salvage complete") || !strings.Contains(out.String(), "Dropped Bytes:     12") {
		t.Errorf("unexpected salvage output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"verify", "-data", salvageDir}, &out, &errBuf); code != 0 {
		t.Fatalf("verify salvaged exit=%d stderr=%s", code, errBuf.String())
	}
}

func TestCLIInvalidFlagsAndUnknownCommand(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Errorf("unknown subcommand: expected exit 2, got %d", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"serve", "-mem-limit", "nope"}, &out, &errBuf); code != 2 {
		t.Errorf("invalid mem-limit: expected exit 2, got %d", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", t.TempDir()}, &out, &errBuf); code != 2 {
		t.Errorf("backup missing -out: expected exit 2, got %d", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"salvage"}, &out, &errBuf); code != 2 {
		t.Errorf("salvage missing flags: expected exit 2, got %d", code)
	}
}

func TestEnvHelpersPrecedence(t *testing.T) {
	t.Setenv("HB_ADDR", "")
	t.Setenv("PZ_ADDR", ":9090")
	if got := envString("HB_ADDR", "PZ_ADDR", ":8080"); got != ":9090" {
		t.Fatalf("expected PZ_ADDR fallback :9090, got %q", got)
	}
	t.Setenv("HB_ADDR", ":7070")
	if got := envString("HB_ADDR", "PZ_ADDR", ":8080"); got != ":7070" {
		t.Fatalf("expected HB_ADDR precedence :7070, got %q", got)
	}
	t.Setenv("HB_INSECURE_HTTP", "")
	t.Setenv("PZ_INSECURE_HTTP", "true")
	if !envBool("HB_INSECURE_HTTP", "PZ_INSECURE_HTTP") {
		t.Fatalf("expected PZ_INSECURE_HTTP fallback true")
	}
	t.Setenv("HB_INSECURE_HTTP", "false")
	if envBool("HB_INSECURE_HTTP", "PZ_INSECURE_HTTP") {
		t.Fatalf("expected HB_INSECURE_HTTP=false to override PZ_INSECURE_HTTP=true")
	}
}

func TestParseCompactFlags(t *testing.T) {
	if d, err := parseDurationOrZero("0"); err != nil || d != 0 {
		t.Fatalf("parseDurationOrZero(0) = (%v, %v)", d, err)
	}
	if d, err := parseDurationOrZero("6h"); err != nil || d != 6*time.Hour {
		t.Fatalf("parseDurationOrZero(6h) = (%v, %v)", d, err)
	}
	if _, err := parseDurationOrZero("-1m"); err == nil {
		t.Fatalf("expected error for negative duration")
	}
	if n, err := parseByteSizeOrZero("0"); err != nil || n != 0 {
		t.Fatalf("parseByteSizeOrZero(0) = (%d, %v)", n, err)
	}
	if n, err := parseByteSizeOrZero("64MiB"); err != nil || n != 64<<20 {
		t.Fatalf("parseByteSizeOrZero(64MiB) = (%d, %v)", n, err)
	}
	if _, err := parseByteSizeOrZero("-5MiB"); err == nil {
		t.Fatalf("expected error for negative byte size")
	}
}

func TestCLIOfflineCompact(t *testing.T) {
	t.Setenv("HB_ADMIN_SOCK", "")
	dataDir := filepath.Join(t.TempDir(), "data")
	seedStore(t, dataDir)

	var out, errBuf bytes.Buffer
	if code := run([]string{"compact", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("compact exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Compaction complete:") || !strings.Contains(out.String(), "-> 0 bytes") {
		t.Fatalf("unexpected compact output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"compact", "-force", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("compact -force on idle WAL exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Compaction complete:") || !strings.Contains(out.String(), "WAL 0 -> 0 bytes") {
		t.Fatalf("unexpected compact -force output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("inspect exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Snapshot:          exists=true valid=true version=2 lsn=1") || !strings.Contains(out.String(), "WAL:               bytes=0") {
		t.Fatalf("unexpected inspect output after compact:\n%s", out.String())
	}
}

func shortTempSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hb-sock-*")
	if err != nil {
		t.Fatalf("mkdir temp sock dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "admin.sock")
}

func TestLiveOnlineBackupAndCompact(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	backupDir := filepath.Join(base, "live-backup")
	offlineTryDir := filepath.Join(base, "offline-try")
	sockPath := shortTempSock(t)

	seedStore(t, dataDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan string, 1)
	done := make(chan int, 1)
	var srvOut, srvErr bytes.Buffer
	go func() {
		done <- runServeContext(ctx, []string{
			"-addr", "127.0.0.1:0",
			"-data", dataDir,
			"-admin-sock", sockPath,
			"-insecure-http",
			"-disable-remote",
			"-compact-interval", "0",
			"-compact-wal-bytes", "0",
		}, &srvOut, &srvErr, func(addr string) {
			ready <- addr
		})
	}()

	select {
	case <-ready:
	case code := <-done:
		t.Fatalf("serve exited early with code %d: stdout=%s stderr=%s", code, srvOut.String(), srvErr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve to listen")
	}

	// Admin socket must be owner-only 0600.
	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("stat admin socket: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("expected admin socket mode 0600, got %o", info.Mode().Perm())
	}

	// Offline backup must fail while serve holds LOCK.
	var out, errBuf bytes.Buffer
	if code := run([]string{"backup", "-data", dataDir, "-admin-sock", "none", "-out", offlineTryDir}, &out, &errBuf); code != 1 {
		t.Fatalf("expected offline backup against live server to fail (exit 1), got %d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}

	// Online backup via admin socket succeeds, omits LSN from server response, and verifies in CLI.
	rawBackupDir := filepath.Join(base, "raw-backup")
	var rawResp map[string]any
	reached, err := tryAdminPost(sockPath, "/backup", adminBackupRequest{DataDir: dataDir, Out: rawBackupDir}, &rawResp)
	if err != nil || !reached {
		t.Fatalf("direct /backup post: reached=%v err=%v", reached, err)
	}
	if _, hasLSN := rawResp["lsn"]; hasLSN {
		t.Fatalf("expected /backup response to omit lsn (verification belongs in CLI), got %v", rawResp)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", dataDir, "-admin-sock", sockPath, "-out", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("online backup exit=%d stderr=%s", code, errBuf.String())
	}
	wantLine := fmt.Sprintf("Backup complete and verified (online): %s (LSN 1)", backupDir)
	if !strings.Contains(out.String(), wantLine) {
		t.Fatalf("expected online backup output to contain %q, got:\n%s", wantLine, out.String())
	}
	lsn, err := store.VerifyBackup(backupDir)
	if err != nil || lsn != 1 {
		t.Fatalf("VerifyBackup(%q) = (%d, %v), want (1, nil)", backupDir, lsn, err)
	}

	// Mismatched -data against the live admin socket must fail cleanly for both backup and compact.
	otherDir := filepath.Join(base, "other-data")
	seedStore(t, otherDir)
	otherWALBefore, err := os.Stat(filepath.Join(otherDir, "wal.log"))
	if err != nil {
		t.Fatalf("stat other wal: %v", err)
	}
	liveWALBefore, err := os.Stat(filepath.Join(dataDir, "wal.log"))
	if err != nil {
		t.Fatalf("stat live wal: %v", err)
	}
	mismatchBackupDir := filepath.Join(base, "mismatch-backup")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", otherDir, "-admin-sock", sockPath, "-out", mismatchBackupDir}, &out, &errBuf); code != 1 {
		t.Fatalf("expected mismatched backup to fail with exit 1, got %d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "different store directory") {
		t.Fatalf("expected mismatched backup error to mention different store directory, got: %s", errBuf.String())
	}
	if _, err := os.Stat(mismatchBackupDir); !os.IsNotExist(err) {
		t.Fatalf("expected mismatched backup dir not to be created, stat err=%v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"compact", "-data", otherDir, "-admin-sock", sockPath}, &out, &errBuf); code != 1 {
		t.Fatalf("expected mismatched compact to fail with exit 1, got %d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "different store directory") {
		t.Fatalf("expected mismatched compact error to mention different store directory, got: %s", errBuf.String())
	}
	if otherWALAfter, err := os.Stat(filepath.Join(otherDir, "wal.log")); err != nil || otherWALAfter.Size() != otherWALBefore.Size() {
		t.Fatalf("expected other store WAL untouched (%d), got (%v, %v)", otherWALBefore.Size(), otherWALAfter, err)
	}
	if liveWALAfter, err := os.Stat(filepath.Join(dataDir, "wal.log")); err != nil || liveWALAfter.Size() != liveWALBefore.Size() {
		t.Fatalf("expected live store WAL untouched (%d), got (%v, %v)", liveWALBefore.Size(), liveWALAfter, err)
	}

	// Second online backup to same directory must cleanly return conflict (exit 1) without harming server.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", dataDir, "-admin-sock", sockPath, "-out", backupDir}, &out, &errBuf); code != 1 {
		t.Fatalf("expected duplicate online backup to fail with exit 1, got %d", code)
	}

	// Online compaction via admin socket drains WAL to 0 bytes.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"compact", "-data", dataDir, "-admin-sock", sockPath}, &out, &errBuf); code != 0 {
		t.Fatalf("online compact exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Compaction complete (online):") || !strings.Contains(out.String(), "-> 0 bytes") {
		t.Fatalf("unexpected online compact output:\n%s", out.String())
	}

	// Shutdown cleanly and confirm admin socket is removed.
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exit=%d stderr=%s", code, srvErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve shutdown")
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected admin socket removed on shutdown, stat err=%v", err)
	}
}

func TestStaleAdminSocketFallbackAndNonSocketGuard(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	backupDir := filepath.Join(base, "backup")
	seedStore(t, dataDir)

	// Create a stale Unix socket file (listened and closed without unlinking).
	sockPath := shortTempSock(t)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = ln.Close()

	var out, errBuf bytes.Buffer
	if code := run([]string{"backup", "-data", dataDir, "-admin-sock", sockPath, "-out", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("stale socket fallback backup exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Backup complete and verified:") {
		t.Fatalf("unexpected fallback backup output:\n%s", out.String())
	}

	// Non-socket file at adminSock must be refused by startAdminServer.
	regularFile := filepath.Join(base, "not-a-sock")
	if err := os.WriteFile(regularFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := startAdminServer(regularFile, dataDir, st, logger); err == nil {
		t.Fatal("expected startAdminServer to refuse overwriting non-socket file")
	}

	// A live socket that cannot be dialed due to permissions must not be unlinked.
	if os.Geteuid() != 0 {
		permSock := shortTempSock(t)
		pln, err := net.Listen("unix", permSock)
		if err != nil {
			t.Fatalf("listen perm unix: %v", err)
		}
		defer func() { _ = pln.Close() }()
		if err := os.Chmod(permSock, 0000); err != nil {
			t.Fatalf("chmod perm sock: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(permSock, 0600) })
		if _, err := startAdminServer(permSock, dataDir, st, logger); err == nil {
			t.Fatal("expected startAdminServer to fail when dial returns permission denied")
		}
		if _, err := os.Lstat(permSock); err != nil {
			t.Fatalf("expected unconfirmed socket not to be removed, stat err=%v", err)
		}
	}
}

func TestPeriodicCompactionLoop(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. WAL-size trigger compacts automatically.
	if _, err := st.PutWork(model.Work{Key: "w:size", Title: "Size Trigger"}); err != nil {
		t.Fatal(err)
	}
	if st.WALBytes() <= 0 {
		t.Fatalf("expected WALBytes > 0 before compaction")
	}

	ctx, cancel := context.WithCancel(context.Background())
	wait := startCompactionLoop(ctx, st, logger, 0, 5*time.Millisecond, 1)
	deadline := time.Now().Add(2 * time.Second)
	for st.WALBytes() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	wait()
	if st.WALBytes() != 0 {
		t.Fatalf("expected size-triggered compaction to reset WALBytes to 0, got %d", st.WALBytes())
	}

	// 2. Interval trigger compacts non-empty WAL automatically on consecutive short intervals (< pollEvery).
	ctx2, cancel2 := context.WithCancel(context.Background())
	wait2 := startCompactionLoop(ctx2, st, logger, 35*time.Millisecond, 500*time.Millisecond, 0)
	for i := 1; i <= 2; i++ {
		key := fmt.Sprintf("w:interval:%d", i)
		if _, err := st.PutWork(model.Work{Key: key, Title: "Interval Trigger"}); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(250 * time.Millisecond)
		for st.WALBytes() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if st.WALBytes() != 0 {
			cancel2()
			wait2()
			t.Fatalf("cycle %d: expected interval-triggered compaction to reset WALBytes to 0 before pollEvery, got %d", i, st.WALBytes())
		}
	}
	cancel2()
	wait2()
}

func TestServeDisableLocalAuthRequiresOAuth(t *testing.T) {
	t.Setenv("HB_GOOGLE_CLIENT_ID", "")
	t.Setenv("HB_GOOGLE_CLIENT_SECRET", "")
	t.Setenv("PZ_GOOGLE_CLIENT_ID", "")
	t.Setenv("PZ_GOOGLE_CLIENT_SECRET", "")
	t.Setenv("HB_GITHUB_CLIENT_ID", "")
	t.Setenv("HB_GITHUB_CLIENT_SECRET", "")
	t.Setenv("PZ_GITHUB_CLIENT_ID", "")
	t.Setenv("PZ_GITHUB_CLIENT_SECRET", "")
	t.Setenv("HB_APPLE_CLIENT_ID", "")
	t.Setenv("HB_APPLE_TEAM_ID", "")
	t.Setenv("HB_APPLE_KEY_ID", "")
	t.Setenv("HB_APPLE_PRIVATE_KEY_PATH", "")
	t.Setenv("PZ_APPLE_CLIENT_ID", "")
	t.Setenv("PZ_APPLE_TEAM_ID", "")
	t.Setenv("PZ_APPLE_KEY_ID", "")
	t.Setenv("PZ_APPLE_PRIVATE_KEY_PATH", "")
	t.Setenv("HB_DISABLE_LOCAL_AUTH", "")
	t.Setenv("PZ_DISABLE_LOCAL_AUTH", "")

	var out, errBuf bytes.Buffer
	code := run([]string{"serve", "-data", t.TempDir(), "-disable-local-auth"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("expected exit 2 when -disable-local-auth has no OAuth providers, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "OAuth") {
		t.Fatalf("expected clear OAuth error message, got %q", errBuf.String())
	}

	// Legacy PZ_DISABLE_LOCAL_AUTH env fallback also triggers lockout guard.
	t.Setenv("PZ_DISABLE_LOCAL_AUTH", "1")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"serve", "-data", t.TempDir()}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 with PZ_DISABLE_LOCAL_AUTH=1 and no providers, got %d", code)
	}
}

func TestServeTrustProxyAndDisableLocalAuthStartStop(t *testing.T) {
	t.Setenv("HB_GOOGLE_CLIENT_ID", "gid")
	t.Setenv("HB_GOOGLE_CLIENT_SECRET", "gsec")
	t.Setenv("HB_TRUST_PROXY", "true")
	t.Setenv("HB_DISABLE_LOCAL_AUTH", "true")

	dataDir := filepath.Join(t.TempDir(), "data")
	var out, errBuf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{
			"-addr", "127.0.0.1:0",
			"-data", dataDir,
			"-admin-sock", "none",
			"-disable-remote",
		}, &out, &errBuf, func(string) {
			cancel()
		})
	}()
	code := <-done
	if code != 0 {
		t.Fatalf("runServeContext exit=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	logs := out.String()
	for _, want := range []string{"trust_proxy=true", "disable_local_auth=true"} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected startup log to contain %q, got:\n%s", want, logs)
		}
	}
}

func buildMiniOLArchive(t *testing.T, path string) {
	t.Helper()
	isbn13, ok := olarchive.ParseISBN13("9780441172719")
	if !ok {
		t.Fatal("failed to parse test ISBN-13")
	}
	_, err := olarchive.Build(path, []olarchive.WorkRecord{
		{
			OLWorkNum:      101,
			Title:          "Dune",
			Authors:        []string{"Frank Herbert"},
			SeedPopularity: 900,
			Editions: []olarchive.EditionRecord{
				{OLEditionNum: 201, Title: "Dune", ISBN13: isbn13, Format: olarchive.FormatPrint},
			},
		},
	}, olarchive.WriterOptions{})
	if err != nil {
		t.Fatalf("olarchive.Build(%q): %v", path, err)
	}
}

func TestServeOLArchiveFlagAndAutoDetect(t *testing.T) {
	t.Setenv("HB_OL_ARCHIVE", "")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	seedStore(t, dataDir)

	// 1. Explicit nonexistent -ol-archive fails fast with exit 1.
	var out, errBuf bytes.Buffer
	missing := filepath.Join(base, "does-not-exist.bin")
	if code := runServeContext(context.Background(), []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
		"-ol-archive", missing,
	}, &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected exit 1 for missing -ol-archive, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "ol-archive") {
		t.Fatalf("expected clear ol-archive error message, got %q", errBuf.String())
	}

	// 2. Explicit corrupt -ol-archive fails fast with exit 1.
	corrupt := filepath.Join(base, "corrupt.bin")
	if err := os.WriteFile(corrupt, []byte("not an archive"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runServeContext(context.Background(), []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
		"-ol-archive", corrupt,
	}, &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected exit 1 for corrupt -ol-archive, got %d (stderr=%q)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "ol-archive") {
		t.Fatalf("expected clear ol-archive error message, got %q", errBuf.String())
	}

	// 3. Valid explicit -ol-archive starts cleanly, logs stats, and shuts down cleanly.
	explicitArch := filepath.Join(base, "custom-archive.bin")
	buildMiniOLArchive(t, explicitArch)
	out.Reset()
	errBuf.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	code := runServeContext(ctx, []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
		"-ol-archive", explicitArch,
	}, &out, &errBuf, func(string) {
		cancel()
	})
	if code != 0 {
		t.Fatalf("valid explicit -ol-archive exit=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	for _, want := range []string{"ol-archive opened", "works=1", "editions=1", "isbns=1", "cold_index=true"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("expected startup log to contain %q, got:\n%s", want, out.String())
		}
	}

	// 4. Auto-detected <data>/ol-archive.bin opens cleanly when -ol-archive is empty.
	autoArch := filepath.Join(dataDir, "ol-archive.bin")
	buildMiniOLArchive(t, autoArch)
	out.Reset()
	errBuf.Reset()
	ctx2, cancel2 := context.WithCancel(context.Background())
	code = runServeContext(ctx2, []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
	}, &out, &errBuf, func(string) {
		cancel2()
	})
	if code != 0 {
		t.Fatalf("auto-detected ol-archive exit=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	if !strings.Contains(out.String(), "ol-archive opened") || !strings.Contains(out.String(), autoArch) {
		t.Errorf("expected auto-detected ol-archive log for %q, got:\n%s", autoArch, out.String())
	}

	// 5. Corrupt auto-detected <data>/ol-archive.bin fails fast with exit 1.
	if err := os.WriteFile(autoArch, []byte("corrupt auto"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runServeContext(context.Background(), []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
	}, &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected exit 1 for corrupt auto-detected ol-archive, got %d (stderr=%q)", code, errBuf.String())
	}
}

func TestParseUserEvictionConfig(t *testing.T) {
	cases := []struct {
		idle    string
		maxRes  string
		wantTTL time.Duration
		wantMax int
		ok      bool
	}{
		{"30m", "0", 30 * time.Minute, 0, true},
		{"0", "", 0, 0, true},
		{"5s", "128", 5 * time.Second, 128, true},
		{"-1m", "0", 0, 0, false},
		{"bogus", "0", 0, 0, false},
		{"30m", "-5", 0, 0, false},
		{"30m", "abc", 0, 0, false},
	}
	for _, tc := range cases {
		ttl, maxRes, err := parseUserEvictionConfig(tc.idle, tc.maxRes)
		if tc.ok && (err != nil || ttl != tc.wantTTL || maxRes != tc.wantMax) {
			t.Errorf("parseUserEvictionConfig(%q, %q) = (%v, %d, %v), want (%v, %d, nil)", tc.idle, tc.maxRes, ttl, maxRes, err, tc.wantTTL, tc.wantMax)
		}
		if !tc.ok && err == nil {
			t.Errorf("parseUserEvictionConfig(%q, %q) succeeded, expected error", tc.idle, tc.maxRes)
		}
	}
}

func TestCLIServeEvictionFlagsAndInspectV2(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUser(model.User{Key: "u1", Handle: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := st.PutWork(model.Work{Key: "w1", Title: "Dune"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, Status: model.StatusTBR}); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"inspect", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("inspect exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"version=2", "user_files=1", "missing_user_files=0", "corrupt_user_files=0", "Incomplete Backup: false"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, out.String())
		}
	}

	// Negative CLI flags and env vars rejected cleanly with exit 2.
	for _, args := range [][]string{
		{"serve", "-user-idle-ttl", "-10s", "-data", dataDir, "-admin-sock", "none"},
		{"serve", "-max-resident-users", "-1", "-data", dataDir, "-admin-sock", "none"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(args, &out, &errBuf); code != 2 {
			t.Errorf("run(%v) = %d, want 2 (stderr=%q)", args, code, errBuf.String())
		}
	}
	t.Setenv("HB_USER_IDLE_TTL", "15m")
	t.Setenv("HB_MAX_RESIDENT_USERS", "4")
	out.Reset()
	errBuf.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	code := runServeContext(ctx, []string{
		"-addr", "127.0.0.1:0",
		"-data", dataDir,
		"-admin-sock", "none",
		"-disable-remote",
	}, &out, &errBuf, func(string) { cancel() })
	if code != 0 {
		t.Fatalf("serve with eviction env vars exit=%d stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"user_idle_ttl=15m0s", "max_resident_users=4"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("startup log missing %q:\n%s", want, out.String())
		}
	}
}

func TestAdminCompactForceOnIdleWAL(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sockPath := shortTempSock(t)
	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.PutWork(model.Work{Key: "w:1", Title: "Dune"}); err != nil {
		t.Fatalf("put work: %v", err)
	}
	if err := st.Compact(); err != nil {
		t.Fatalf("initial compact: %v", err)
	}
	if got := st.WALBytes(); got != 0 {
		t.Fatalf("expected idle WAL (0 bytes) before forced compact, got %d", got)
	}
	wantLSN := st.LSN()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	adminSrv, err := startAdminServer(sockPath, dataDir, st, logger)
	if err != nil {
		t.Fatalf("startAdminServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Close(ctx)
	}()

	reqBody, err := json.Marshal(adminCompactRequest{DataDir: dataDir})
	if err != nil {
		t.Fatalf("marshal compact request: %v", err)
	}
	client := newUnixHTTPClient(sockPath)
	defer client.CloseIdleConnections()

	resp, err := client.Post("http://unix/compact?force=1", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST /compact?force=1: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read /compact?force=1 response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /compact?force=1 status=%d body=%s, want 200", resp.StatusCode, string(raw))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("POST /compact?force=1 Content-Type=%q, want application/json", ct)
	}
	var got adminCompactResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal /compact?force=1 response %q: %v", string(raw), err)
	}
	if got.LSN != wantLSN || got.WALBytesBefore != 0 || got.WALBytesAfter != 0 {
		t.Fatalf("unexpected /compact?force=1 summary: %+v (want LSN=%d WAL 0->0)", got, wantLSN)
	}
	if !strings.Contains(logBuf.String(), "force=true") {
		t.Errorf("expected compaction log to contain force=true, got:\n%s", logBuf.String())
	}

	// CLI `compact -force` against the live admin socket succeeds on the idle WAL.
	var out, errBuf bytes.Buffer
	if code := run([]string{"compact", "-force", "-data", dataDir, "-admin-sock", sockPath}, &out, &errBuf); code != 0 {
		t.Fatalf("online compact -force exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Compaction complete (online):") || !strings.Contains(out.String(), "WAL 0 -> 0 bytes") {
		t.Fatalf("unexpected online compact -force output:\n%s", out.String())
	}
}

func TestGoogleBooksAPIKeyFlagAndEnvNeverLeak(t *testing.T) {
	const secretEnv = "AIzaTestEnvSecretKey98765"
	const secretFlag = "AIzaTestFlagSecretKey12345"

	t.Setenv("HB_GOOGLE_BOOKS_API_KEY", secretEnv)

	// 1) `serve -h` must never print the env API key as a flag default.
	var out, errBuf bytes.Buffer
	_ = runServeContext(t.Context(), []string{"-h"}, &out, &errBuf, nil)
	combined := out.String() + errBuf.String()
	if strings.Contains(combined, secretEnv) {
		t.Fatalf("HB_GOOGLE_BOOKS_API_KEY leaked in serve -h output: %s", combined)
	}
	if !strings.Contains(combined, "-google-books-api-key") {
		t.Fatalf("expected -google-books-api-key flag in help output: %s", combined)
	}

	// 2) Starting `serve` with env key or flag key must never log the key, only google_books_covers=true.
	for _, tc := range []struct {
		name string
		args []string
		leak string
	}{
		{"env", nil, secretEnv},
		{"flag", []string{"-google-books-api-key", secretFlag}, secretFlag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stdout, stderr bytes.Buffer
			args := append([]string{
				"-addr", "127.0.0.1:0",
				"-data", dataDir,
				"-admin-sock", "none",
				"-insecure-http",
				"-disable-remote",
			}, tc.args...)
			code := runServeContext(ctx, args, &stdout, &stderr, func(_ string) {
				cancel()
			})
			if code != 0 {
				t.Fatalf("serve exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			logs := stdout.String() + stderr.String()
			if strings.Contains(logs, tc.leak) || strings.Contains(logs, secretEnv) || strings.Contains(logs, secretFlag) {
				t.Fatalf("Google Books API key leaked in server output:\n%s", logs)
			}
			if !strings.Contains(logs, "google_books_covers=true") {
				t.Fatalf("expected google_books_covers=true in startup log:\n%s", logs)
			}
		})
	}
}

func TestServeQuietCoversDefaultAndOptInFlag(t *testing.T) {
	cases := []struct {
		name             string
		envVal           string
		extraArgs        []string
		wantRemoteCovers string
	}{
		{name: "default_quiet", wantRemoteCovers: "remote_covers=false"},
		{name: "opt_in_flag", extraArgs: []string{"-remote-covers"}, wantRemoteCovers: "remote_covers=true"},
		{name: "opt_in_env", envVal: "1", wantRemoteCovers: "remote_covers=true"},
		{name: "disable_remote_overrides_remote_covers", envVal: "1", extraArgs: []string{"-disable-remote", "-remote-covers"}, wantRemoteCovers: "remote_covers=false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HB_REMOTE_COVERS", tc.envVal)
			t.Setenv("HB_DISABLE_REMOTE", "")
			dataDir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stdout, stderr bytes.Buffer
			args := append([]string{
				"-addr", "127.0.0.1:0",
				"-data", dataDir,
				"-admin-sock", "none",
				"-insecure-http",
			}, tc.extraArgs...)
			code := runServeContext(ctx, args, &stdout, &stderr, func(_ string) {
				cancel()
			})
			if code != 0 {
				t.Fatalf("serve exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			logs := stdout.String() + stderr.String()
			if !strings.Contains(logs, tc.wantRemoteCovers) {
				t.Fatalf("expected %q in startup log:\n%s", tc.wantRemoteCovers, logs)
			}
		})
	}
}

func snapshotDirInventory(t *testing.T, root string) []string {
	t.Helper()
	var inv []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		inv = append(inv, fmt.Sprintf("%s|%t|%d|%d", filepath.ToSlash(rel), d.IsDir(), info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q): %v", root, err)
	}
	slices.Sort(inv)
	return inv
}

func TestCLIExportSubmissionsReadOnly(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")

	st, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	alice, err := st.CreateUser(model.User{Key: "u:alice", Handle: "alice", Email: "alice@example.com"})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	eve, err := st.CreateUser(model.User{Key: "u:eve", Handle: "eve", Email: "eve@example.com"})
	if err != nil {
		t.Fatalf("CreateUser eve: %v", err)
	}
	globalWork, err := st.PutWork(model.Work{
		Key:     "/works/OL88001W",
		Title:   "Dune",
		Authors: []string{"Frank Herbert"},
		Year:    1965,
	})
	if err != nil {
		t.Fatalf("PutWork global: %v", err)
	}
	globalEd, err := st.PutEdition(model.Edition{
		WorkID: globalWork.ID,
		Title:  "Dune HC",
		Format: model.FormatHardcover,
		Flags:  model.EditionFlagReference,
	})
	if err != nil {
		t.Fatalf("PutEdition global: %v", err)
	}
	privWork, err := st.PutWork(model.Work{
		OwnerUserID: alice.ID,
		Key:         "manual:alice-private-1",
		Title:       "Alice Zine",
		Authors:     []string{"Alice"},
	})
	if err != nil {
		t.Fatalf("PutWork private: %v", err)
	}
	privEd, err := st.PutEdition(model.Edition{
		OwnerUserID: alice.ID,
		WorkID:      privWork.ID,
		Title:       "Alice Zine #1",
		Format:      model.FormatPaperback,
		Flags:       model.EditionFlagReference,
	})
	if err != nil {
		t.Fatalf("PutEdition private: %v", err)
	}

	coverSHA := sha256.Sum256([]byte("sanitized-jpeg-bytes"))
	coverHex := hex.EncodeToString(coverSHA[:])

	// Seed all 5 submission kinds across open + terminal statuses + an erased user.
	subSuggest, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      alice.ID,
		Kind:        model.SubmissionSuggestUpdate,
		Status:      model.SubmissionOpen,
		Category:    model.SubmissionCatWrongPagesYear,
		WorkID:      globalWork.ID,
		PayloadJSON: `{"proposed_value":"412","note":"first edition page count"}`,
		CreatedAt:   1000,
		UpdatedAt:   1000,
	})
	if err != nil {
		t.Fatalf("create suggest: %v", err)
	}
	subCover, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             alice.ID,
		Kind:               model.SubmissionSubmitCover,
		Status:             model.SubmissionOpen,
		WorkID:             globalWork.ID,
		EditionID:          globalEd.ID,
		PendingCoverSHA256: coverSHA,
		PayloadJSON:        `{"note":"clean scan","width":600,"height":800}`,
		CreatedAt:          1001,
		UpdatedAt:          1001,
	})
	if err != nil {
		t.Fatalf("create cover: %v", err)
	}
	subNewWork, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      alice.ID,
		Kind:        model.SubmissionNewWork,
		Status:      model.SubmissionOpen,
		WorkID:      privWork.ID,
		EditionID:   privEd.ID,
		PayloadJSON: `{"title":"Alice Zine"}`,
		CreatedAt:   1002,
		UpdatedAt:   1002,
	})
	if err != nil {
		t.Fatalf("create new_work: %v", err)
	}
	subNewEd, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      alice.ID,
		Kind:        model.SubmissionNewEdition,
		Status:      model.SubmissionOpen,
		WorkID:      globalWork.ID,
		PayloadJSON: `{"format":"audiobook"}`,
		CreatedAt:   1003,
		UpdatedAt:   1003,
	})
	if err != nil {
		t.Fatalf("create new_edition: %v", err)
	}
	if err := st.UpdateCatalogSubmissionStatus(subNewEd.ID, model.SubmissionApproved, 1004); err != nil {
		t.Fatalf("approve new_edition: %v", err)
	}
	subAlias, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      alice.ID,
		Kind:        model.SubmissionUnverifiedISBNAlias,
		Status:      model.SubmissionOpen,
		WorkID:      globalWork.ID,
		PayloadJSON: `{"isbn13":"9780441172719"}`,
		CreatedAt:   1005,
		UpdatedAt:   1005,
	})
	if err != nil {
		t.Fatalf("create alias: %v", err)
	}
	if err := st.WithdrawCatalogSubmission(alice.ID, subAlias.ID, 1006); err != nil {
		t.Fatalf("withdraw alias: %v", err)
	}
	// Eve's submission must vanish after EraseUser.
	if _, err := st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      eve.ID,
		Kind:        model.SubmissionSuggestUpdate,
		Status:      model.SubmissionOpen,
		Category:    model.SubmissionCatOther,
		WorkID:      globalWork.ID,
		PayloadJSON: `{"note":"eve secret"}`,
		CreatedAt:   1007,
		UpdatedAt:   1007,
	}); err != nil {
		t.Fatalf("create eve sub: %v", err)
	}
	if err := st.EraseUser(eve.ID, 1008); err != nil {
		t.Fatalf("EraseUser eve: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	beforeInv := snapshotDirInventory(t, dataDir)

	// 1. Default (-status open) to stdout.
	var out, errBuf bytes.Buffer
	if code := run([]string{"export-submissions", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("export-submissions default exit=%d stderr=%s", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("open JSONL lines = %d, want 3:\n%s", len(lines), out.String())
	}
	var gotOpen []map[string]any
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d invalid JSON: %v\n%s", i, err, line)
		}
		gotOpen = append(gotOpen, obj)
	}
	if uint32(gotOpen[0]["id"].(float64)) != subSuggest.ID ||
		gotOpen[0]["kind"] != "suggest_update" ||
		gotOpen[0]["status"] != "open" ||
		gotOpen[0]["category"] != "wrong_pages_year" ||
		gotOpen[0]["work_key"] != "/works/OL88001W" ||
		gotOpen[0]["work_title"] != "Dune" {
		t.Fatalf("unexpected open[0]: %+v", gotOpen[0])
	}
	payload0, ok := gotOpen[0]["payload"].(map[string]any)
	if !ok || payload0["proposed_value"] != "412" {
		t.Fatalf("expected parsed JSON payload object, got %#v", gotOpen[0]["payload"])
	}
	wantRelPath := fmt.Sprintf("pending_covers/%d/%s.jpg", alice.ID, coverHex)
	if uint32(gotOpen[1]["id"].(float64)) != subCover.ID ||
		gotOpen[1]["kind"] != "submit_cover" ||
		gotOpen[1]["pending_cover_sha256"] != coverHex ||
		gotOpen[1]["pending_cover_relpath"] != wantRelPath {
		t.Fatalf("unexpected open[1]: %+v", gotOpen[1])
	}
	if uint32(gotOpen[2]["id"].(float64)) != subNewWork.ID ||
		gotOpen[2]["kind"] != "new_work" ||
		gotOpen[2]["work_key"] != "manual:alice-private-1" ||
		gotOpen[2]["work_title"] != "Alice Zine" {
		t.Fatalf("unexpected open[2] (private work resolution): %+v", gotOpen[2])
	}

	// 2. -status all -out <file> includes all 5 non-erased submissions (never Eve's).
	outFile := filepath.Join(base, "submissions.jsonl")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"export-submissions", "-data", dataDir, "-status", "all", "-out", outFile}, &out, &errBuf); code != 0 {
		t.Fatalf("export-submissions -status all exit=%d stderr=%s", code, errBuf.String())
	}
	rawFile, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", outFile, err)
	}
	if strings.Contains(string(rawFile), "eve secret") {
		t.Fatal("export-submissions leaked erased user's submission")
	}
	allLines := strings.Split(strings.TrimSpace(string(rawFile)), "\n")
	if len(allLines) != 5 {
		t.Fatalf("-status all JSONL lines = %d, want 5:\n%s", len(allLines), string(rawFile))
	}

	// 3. Invalid -status returns exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"export-submissions", "-data", dataDir, "-status", "bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("export-submissions invalid status exit=%d, want 2", code)
	}

	// 4. Safe -out handling: reject -out inside -data (direct, nested, and via symlink)
	//    and reject overwriting an existing file or symlink!
	dataSymlink := filepath.Join(base, "link-to-data")
	if err := os.Symlink(dataDir, dataSymlink); err != nil {
		t.Fatalf("Symlink dataDir: %v", err)
	}
	for _, badOut := range []string{
		filepath.Join(dataDir, "dump.jsonl"),
		filepath.Join(dataDir, "nested", "dump.jsonl"),
		filepath.Join(dataSymlink, "escaped.jsonl"),
	} {
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"export-submissions", "-data", dataDir, "-out", badOut}, &out, &errBuf); code != 2 {
			t.Fatalf("export-submissions -out %q exit=%d, want 2 (stderr=%s)", badOut, code, errBuf.String())
		}
	}
	existingOut := filepath.Join(base, "existing.jsonl")
	if err := os.WriteFile(existingOut, []byte("DO_NOT_OVERWRITE\n"), 0o600); err != nil {
		t.Fatalf("WriteFile existingOut: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"export-submissions", "-data", dataDir, "-out", existingOut}, &out, &errBuf); code == 0 {
		t.Fatalf("export-submissions overwrote existing -out file %q", existingOut)
	}
	gotExisting, err := os.ReadFile(existingOut)
	if err != nil || string(gotExisting) != "DO_NOT_OVERWRITE\n" {
		t.Fatalf("existing -out file was modified: %q (err=%v)", string(gotExisting), err)
	}

	// 5. Strictly read-only: dataDir inventory before and after MUST be 100% identical!
	afterInv := snapshotDirInventory(t, dataDir)
	if !slices.Equal(beforeInv, afterInv) {
		t.Fatalf("export-submissions mutated dataDir!\nbefore: %v\nafter:  %v", beforeInv, afterInv)
	}

	// 6. Compacted v2 snapshot + post-compaction WAL status update + erased user.
	st2, err := store.Open(dataDir, store.Options{})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if err := st2.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	// Post-compaction WAL mutation: reject subSuggest, and add + erase another user.
	if err := st2.UpdateCatalogSubmissionStatus(subSuggest.ID, model.SubmissionRejected, 2000); err != nil {
		t.Fatalf("post-compact reject: %v", err)
	}
	frank, err := st2.CreateUser(model.User{Key: "u:frank", Handle: "frank", Email: "frank@example.com"})
	if err != nil {
		t.Fatalf("CreateUser frank: %v", err)
	}
	if _, err := st2.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      frank.ID,
		Kind:        model.SubmissionSuggestUpdate,
		Status:      model.SubmissionOpen,
		Category:    model.SubmissionCatOther,
		WorkID:      globalWork.ID,
		PayloadJSON: `{"note":"frank erased after compact"}`,
		CreatedAt:   2001,
		UpdatedAt:   2001,
	}); err != nil {
		t.Fatalf("create frank sub: %v", err)
	}
	if err := st2.EraseUser(frank.ID, 2002); err != nil {
		t.Fatalf("EraseUser frank: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("st2.Close: %v", err)
	}

	beforeCompactInv := snapshotDirInventory(t, dataDir)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"export-submissions", "-data", dataDir, "-status", "open"}, &out, &errBuf); code != 0 {
		t.Fatalf("post-compact export-submissions open exit=%d stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "frank erased") {
		t.Fatal("post-compact export leaked erased user Frank")
	}
	openAfterCompact := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(openAfterCompact) != 2 {
		t.Fatalf("post-compact open count = %d, want 2:\n%s", len(openAfterCompact), out.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"export-submissions", "-data", dataDir, "-status", "rejected"}, &out, &errBuf); code != 0 {
		t.Fatalf("post-compact export-submissions rejected exit=%d stderr=%s", code, errBuf.String())
	}
	rejectedLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(rejectedLines) != 1 || !strings.Contains(rejectedLines[0], `"status":"rejected"`) {
		t.Fatalf("expected 1 rejected submission after WAL update, got:\n%s", out.String())
	}
	afterCompactInv := snapshotDirInventory(t, dataDir)
	if !slices.Equal(beforeCompactInv, afterCompactInv) {
		t.Fatalf("post-compact export-submissions mutated dataDir!\nbefore: %v\nafter:  %v", beforeCompactInv, afterCompactInv)
	}
}

func TestServeRejectsOverlappingCoversAndPendingCoversDir(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	for _, coversArg := range []string{
		filepath.Join(dataDir, "pending_covers"),
		filepath.Join(dataDir, "pending_covers", "nested"),
		dataDir,
	} {
		var stdout, stderr bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		code := runServeContext(ctx, []string{
			"-addr", "127.0.0.1:0",
			"-data", dataDir,
			"-covers", coversArg,
			"-admin-sock", "none",
			"-insecure-http",
			"-disable-remote",
		}, &stdout, &stderr, func(_ string) {
			cancel()
		})
		cancel()
		if code != 2 {
			t.Fatalf("serve -covers %q exit=%d, want 2 (stderr=%s)", coversArg, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "must not overlap") {
			t.Fatalf("serve -covers %q missing overlap error message: %s", coversArg, stderr.String())
		}
	}
}
