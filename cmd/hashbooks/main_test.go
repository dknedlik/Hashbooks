package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
