package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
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

	// verify
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"verify", "-data", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("verify exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Verified OK") {
		t.Errorf("unexpected verify output:\n%s", out.String())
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
	if code := run([]string{"inspect", "-data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("inspect exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Snapshot:          exists=true valid=true lsn=1") || !strings.Contains(out.String(), "WAL:               bytes=0") {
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

	// Online backup via admin socket succeeds and verifies.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"backup", "-data", dataDir, "-admin-sock", sockPath, "-out", backupDir}, &out, &errBuf); code != 0 {
		t.Fatalf("online backup exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Backup complete and verified (online):") {
		t.Fatalf("unexpected online backup output:\n%s", out.String())
	}
	lsn, err := store.VerifyBackup(backupDir)
	if err != nil || lsn != 1 {
		t.Fatalf("VerifyBackup(%q) = (%d, %v), want (1, nil)", backupDir, lsn, err)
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
	if _, err := startAdminServer(regularFile, st, logger); err == nil {
		t.Fatal("expected startAdminServer to refuse overwriting non-socket file")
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

	// 2. Interval trigger compacts non-empty WAL automatically.
	if _, err := st.PutWork(model.Work{Key: "w:interval", Title: "Interval Trigger"}); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	wait2 := startCompactionLoop(ctx2, st, logger, 20*time.Millisecond, 5*time.Millisecond, 0)
	deadline = time.Now().Add(2 * time.Second)
	for st.WALBytes() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel2()
	wait2()
	if st.WALBytes() != 0 {
		t.Fatalf("expected interval-triggered compaction to reset WALBytes to 0, got %d", st.WALBytes())
	}
}
