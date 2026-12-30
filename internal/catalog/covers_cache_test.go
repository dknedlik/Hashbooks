package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func writeTestCoverFile(t *testing.T, coverDir string, data []byte) ([32]byte, string, string) {
	t.Helper()
	sha := sha256.Sum256(data)
	h := hex.EncodeToString(sha[:])
	shardDir := filepath.Join(coverDir, h[:2])
	ok(t, os.MkdirAll(shardDir, 0755))
	fullPath := filepath.Join(shardDir, h+".jpg")
	ok(t, os.WriteFile(fullPath, data, 0644))
	return sha, h, fullPath
}

func TestCoverCacheBootScanAndSecurity(t *testing.T) {
	coverDir := t.TempDir()

	// Valid regular cover files.
	sha1, hex1, path1 := writeTestCoverFile(t, coverDir, []byte("cover-one"))
	sha2, hex2, _ := writeTestCoverFile(t, coverDir, []byte("cover-two"))

	// Symlinked .jpg file inside a valid shard directory -> must be rejected.
	symFileSHA := sha256.Sum256([]byte("symlinked-file"))
	symFileHex := hex.EncodeToString(symFileSHA[:])
	symFileShard := filepath.Join(coverDir, symFileHex[:2])
	ok(t, os.MkdirAll(symFileShard, 0755))
	ok(t, os.Symlink(path1, filepath.Join(symFileShard, symFileHex+".jpg")))

	// Symlinked shard directory pointing to an outside directory -> must be rejected.
	outsideDir := t.TempDir()
	// Pick a digest whose shard prefix does not collide with sha1/sha2/symFileSHA.
	var symDirSHA [32]byte
	var symDirHex string
	for i := range 256 {
		cand := sha256.Sum256([]byte(fmt.Sprintf("symlink-dir-%d", i)))
		ch := hex.EncodeToString(cand[:])
		if ch[:2] != hex1[:2] && ch[:2] != hex2[:2] && ch[:2] != symFileHex[:2] {
			symDirSHA = cand
			symDirHex = ch
			break
		}
	}
	ok(t, os.WriteFile(filepath.Join(outsideDir, symDirHex+".jpg"), []byte("outside"), 0644))
	ok(t, os.Symlink(outsideDir, filepath.Join(coverDir, symDirHex[:2])))

	// Directory disguised as a .jpg filename -> must be rejected.
	dirAsFileSHA := sha256.Sum256([]byte("dir-as-jpg"))
	dirAsFileHex := hex.EncodeToString(dirAsFileSHA[:])
	ok(t, os.MkdirAll(filepath.Join(coverDir, dirAsFileHex[:2], dirAsFileHex+".jpg"), 0755))

	// Invalid filenames & layouts: uppercase, wrong shard prefix, flat file, wrong ext, all-zero digest.
	upperSHA := sha256.Sum256([]byte("uppercase"))
	upperHex := strings.ToUpper(hex.EncodeToString(upperSHA[:]))
	ok(t, os.MkdirAll(filepath.Join(coverDir, strings.ToLower(upperHex[:2])), 0755))
	ok(t, os.WriteFile(filepath.Join(coverDir, strings.ToLower(upperHex[:2]), upperHex+".jpg"), []byte("up"), 0644))

	mismatchSHA := sha256.Sum256([]byte("wrong-shard"))
	mismatchHex := hex.EncodeToString(mismatchSHA[:])
	wrongShard := "00"
	if mismatchHex[:2] == "00" {
		wrongShard = "ff"
	}
	ok(t, os.MkdirAll(filepath.Join(coverDir, wrongShard), 0755))
	ok(t, os.WriteFile(filepath.Join(coverDir, wrongShard, mismatchHex+".jpg"), []byte("mismatch"), 0644))

	flatSHA := sha256.Sum256([]byte("flat-file"))
	flatHex := hex.EncodeToString(flatSHA[:])
	ok(t, os.WriteFile(filepath.Join(coverDir, flatHex+".jpg"), []byte("flat"), 0644))

	pngSHA := sha256.Sum256([]byte("png-ext"))
	pngHex := hex.EncodeToString(pngSHA[:])
	ok(t, os.MkdirAll(filepath.Join(coverDir, pngHex[:2]), 0755))
	ok(t, os.WriteFile(filepath.Join(coverDir, pngHex[:2], pngHex+".png"), []byte("png"), 0644))

	zeroHex := strings.Repeat("0", 64)
	ok(t, os.MkdirAll(filepath.Join(coverDir, "00"), 0755))
	ok(t, os.WriteFile(filepath.Join(coverDir, "00", zeroHex+".jpg"), []byte("zero"), 0644))

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	if !cat.HasCover(sha1) || !cat.HasCover(sha2) {
		t.Fatalf("expected valid covers to be indexed on boot: sha1=%v sha2=%v", cat.HasCover(sha1), cat.HasCover(sha2))
	}

	rejected := []struct {
		name string
		sha  [32]byte
		hex  string
	}{
		{"symlink file", symFileSHA, symFileHex},
		{"symlink shard dir", symDirSHA, symDirHex},
		{"dir as jpg", dirAsFileSHA, dirAsFileHex},
		{"uppercase", upperSHA, upperHex},
		{"wrong shard", mismatchSHA, mismatchHex},
		{"flat file", flatSHA, flatHex},
		{"png ext", pngSHA, pngHex},
		{"zero digest", [32]byte{}, zeroHex},
	}
	for _, tc := range rejected {
		if cat.HasCover(tc.sha) {
			t.Errorf("%s: HasCover returned true, want false", tc.name)
		}
		if _, ok := cat.CoverFilePath(tc.hex); ok {
			t.Errorf("%s: CoverFilePath accepted invalid/unsafe cover %q", tc.name, tc.hex)
		}
	}

	// Path traversal and malformed inputs.
	for _, bad := range []string{
		"",
		"../" + hex1,
		hex1 + "/",
		hex1[:63],
		hex1 + "0",
		strings.ToUpper(hex1),
		strings.ReplaceAll(hex1, "a", "g"),
	} {
		if _, ok := cat.CoverFilePath(bad); ok {
			t.Errorf("CoverFilePath accepted malformed digest %q", bad)
		}
	}
}

func TestCoverCacheMissingAndEmptyDir(t *testing.T) {
	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})

	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	cat := New(st, svc, Options{CoverDir: missingDir, DisableRemote: true})
	someSHA := sha256.Sum256([]byte("missing"))
	if cat.HasCover(someSHA) {
		t.Fatal("HasCover returned true for missing coverDir")
	}
	if cat.HasCover([32]byte{}) {
		t.Fatal("HasCover returned true for zero digest")
	}

	// Uninitialized / empty CoverDir must safely return false without locking or panicking.
	empty := &Catalog{}
	if empty.HasCover(someSHA) {
		t.Fatal("HasCover returned true for empty CoverDir")
	}
	if empty.HasCover([32]byte{}) {
		t.Fatal("HasCover returned true for zero digest with empty CoverDir")
	}
	if _, ok := empty.CoverFilePath(hex.EncodeToString(someSHA[:])); ok {
		t.Fatal("CoverFilePath returned true for empty CoverDir")
	}
	empty.RefreshCoverCache()
	if empty.HasCover(someSHA) {
		t.Fatal("HasCover returned true after RefreshCoverCache on empty CoverDir")
	}
}

func TestCoverCacheWriteThroughAndSelfHeal(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	img.SetRGBA(10, 10, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	var imgBytes bytes.Buffer
	ok(t, png.Encode(&imgBytes, img))

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "covers.openlibrary.org" && r.URL.Path == "/b/id/555-M.jpg" {
				return mockResp(http.StatusOK, "image/png", imgBytes.Bytes()), nil
			}
			return mockResp(http.StatusNotFound, "text/plain", nil), nil
		}),
	}
	cat, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	work := checked(st.PutWork(model.Work{Title: "Write Through", Authors: []string{"Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: 555}))(t)

	res := checked(cat.ResolveCover(t.Context(), ed.ID))(t)
	if res.ContentType != "image/jpeg" {
		t.Fatalf("got content type %q, want image/jpeg", res.ContentType)
	}
	updated, found := st.GetEdition(ed.ID)
	if !found || updated.CoverSHA256 == [32]byte{} {
		t.Fatalf("edition cover digest not persisted")
	}
	if !cat.HasCover(updated.CoverSHA256) {
		t.Fatal("HasCover returned false immediately after ResolveCover wrote cover")
	}

	// External drop after boot: self-heals on CoverFilePath.
	extSHA, extHex, extPath := writeTestCoverFile(t, cat.opts.CoverDir, []byte("external-drop"))
	if cat.HasCover(extSHA) {
		t.Fatal("HasCover unexpectedly true before RefreshCoverCache or CoverFilePath")
	}
	gotPath, found := cat.CoverFilePath(extHex)
	if !found || gotPath != extPath {
		t.Fatalf("CoverFilePath(%s) = (%q, %v), want (%q, true)", extHex, gotPath, found, extPath)
	}
	if !cat.HasCover(extSHA) {
		t.Fatal("HasCover did not self-heal after CoverFilePath found file on disk")
	}

	// External deletion after boot: CoverFilePath evicts stale entry.
	ok(t, os.Remove(extPath))
	if _, found := cat.CoverFilePath(extHex); found {
		t.Fatal("CoverFilePath returned true after file deletion")
	}
	if cat.HasCover(extSHA) {
		t.Fatal("HasCover did not evict deleted cover after CoverFilePath miss")
	}

	// External replacement with symlink after boot: rejected & evicted.
	ok(t, os.Symlink(res.FilePath, extPath))
	cat.rememberCover(extSHA)
	if _, found := cat.CoverFilePath(extHex); found {
		t.Fatal("CoverFilePath accepted post-boot symlink replacement")
	}
	if cat.HasCover(extSHA) {
		t.Fatal("HasCover did not evict symlink-replaced cover")
	}

	// External drop + RefreshCoverCache.
	ext2SHA, _, _ := writeTestCoverFile(t, cat.opts.CoverDir, []byte("external-refresh"))
	cat.RefreshCoverCache()
	if !cat.HasCover(ext2SHA) {
		t.Fatal("HasCover false after RefreshCoverCache")
	}
	if !cat.HasCover(updated.CoverSHA256) {
		t.Fatal("HasCover lost previously downloaded cover after RefreshCoverCache")
	}
}

func TestCoverRefreshPreservesConcurrentWrite(t *testing.T) {
	coverDir := t.TempDir()
	initSHA, _, _ := writeTestCoverFile(t, coverDir, []byte("initial-cover"))

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	var concurrentSHA [32]byte
	// Deterministically simulate a writer completing rememberCover after the
	// directory scan finishes (gen > scanStartGen) and before the map swap.
	cat.refreshCoverCache(func() {
		concurrentSHA, _, _ = writeTestCoverFile(t, coverDir, []byte("concurrent-write"))
		cat.rememberCover(concurrentSHA)
	})
	if !cat.HasCover(initSHA) {
		t.Fatal("RefreshCoverCache lost pre-existing cover")
	}
	if !cat.HasCover(concurrentSHA) {
		t.Fatal("RefreshCoverCache dropped cover registered concurrently during scan")
	}

	// Verify concurrent refresh + rememberCover with an even newer registration
	// also survives when the second refresh runs after a generation bump.
	var secondSHA [32]byte
	cat.refreshCoverCache(func() {
		secondSHA = sha256.Sum256([]byte("in-memory-concurrent-only"))
		cat.rememberCover(secondSHA)
	})
	if !cat.HasCover(secondSHA) {
		t.Fatal("RefreshCoverCache dropped newer rememberCover with gen > scanStartGen")
	}
}

func TestCoverRefreshTransientErrorsAndConcurrentEviction(t *testing.T) {
	coverDir := t.TempDir()
	shaA, _, pathA := writeTestCoverFile(t, coverDir, []byte("shard-cover-a"))
	var shaB [32]byte
	var pathB string
	for i := range 512 {
		data := []byte(fmt.Sprintf("shard-cover-b-%d", i))
		cand := sha256.Sum256(data)
		if cand[0] != shaA[0] {
			shaB, _, pathB = writeTestCoverFile(t, coverDir, data)
			break
		}
	}
	if shaB == [32]byte{} {
		t.Fatal("failed to pick a second distinct shard")
	}

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})
	if !cat.HasCover(shaA) || !cat.HasCover(shaB) {
		t.Fatalf("expected both covers cached initially: A=%v B=%v", cat.HasCover(shaA), cat.HasCover(shaB))
	}

	// Concurrent eviction during refresh must NOT resurrect the deleted cover.
	cat.refreshCoverCache(func() {
		gen := cat.coverGenSnapshot()
		cat.forgetCoverIfOlder(shaA, gen)
	})
	if cat.HasCover(shaA) {
		t.Fatal("RefreshCoverCache resurrected cover evicted during scan")
	}
	if !cat.HasCover(shaB) {
		t.Fatal("RefreshCoverCache unexpectedly dropped unrelated cover")
	}

	// Re-add shaA via refresh, then verify delete followed by newer rememberCover
	// during the same scan keeps the newly added cover.
	cat.RefreshCoverCache()
	if !cat.HasCover(shaA) {
		t.Fatal("expected shaA restored from disk")
	}
	cat.refreshCoverCache(func() {
		gen := cat.coverGenSnapshot()
		cat.forgetCoverIfOlder(shaA, gen)
		cat.rememberCover(shaA)
	})
	if !cat.HasCover(shaA) {
		t.Fatal("RefreshCoverCache dropped cover re-added after concurrent eviction")
	}

	if os.Geteuid() != 0 {
		// Transient root ReadDir error must preserve existing coverExists.
		ok(t, os.Chmod(coverDir, 0))
		cat.RefreshCoverCache()
		ok(t, os.Chmod(coverDir, 0755))
		if !cat.HasCover(shaA) || !cat.HasCover(shaB) {
			t.Fatalf("RefreshCoverCache cleared cache on transient root ReadDir error: A=%v B=%v", cat.HasCover(shaA), cat.HasCover(shaB))
		}

		// Transient shard ReadDir error preserves covers in that shard while
		// still refreshing other shards (including picking up new files).
		shardADir := filepath.Dir(pathA)
		ok(t, os.Chmod(shardADir, 0))
		t.Cleanup(func() { _ = os.Chmod(shardADir, 0755) })
		ok(t, os.Remove(pathB))
		var shaC [32]byte
		for i := range 512 {
			data := []byte(fmt.Sprintf("shard-cover-c-%d", i))
			cand := sha256.Sum256(data)
			if cand[0] != shaA[0] && cand[0] != shaB[0] {
				shaC, _, _ = writeTestCoverFile(t, coverDir, data)
				break
			}
		}
		cat.RefreshCoverCache()
		ok(t, os.Chmod(shardADir, 0755))
		if !cat.HasCover(shaA) {
			t.Fatal("RefreshCoverCache evicted cover from shard with transient ReadDir error")
		}
		if cat.HasCover(shaB) {
			t.Fatal("RefreshCoverCache failed to evict removed cover from healthy shard")
		}
		if !cat.HasCover(shaC) {
			t.Fatal("RefreshCoverCache failed to index new cover in healthy shard")
		}
	}
}

func TestCoverForgetIfOlderProtectsNewerWrite(t *testing.T) {
	coverDir := t.TempDir()
	sha, h, path := writeTestCoverFile(t, coverDir, []byte("gen-protected"))

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	// Capture an older generation before a newer rememberCover.
	stalePreGen := cat.coverGenSnapshot()
	cat.rememberCover(sha)
	cat.forgetCoverIfOlder(sha, stalePreGen)
	if !cat.HasCover(sha) {
		t.Fatal("forgetCoverIfOlder evicted cover registered after preGen")
	}

	// Once preGen >= entry generation, eviction succeeds.
	curGen := cat.coverGenSnapshot()
	cat.forgetCoverIfOlder(sha, curGen)
	if cat.HasCover(sha) {
		t.Fatal("forgetCoverIfOlder failed to evict cover at or older than preGen")
	}

	// Transient permission error (not ENOENT/ELOOP/ENOTDIR) must NOT evict.
	if os.Geteuid() != 0 {
		cat.rememberCover(sha)
		shardDir := filepath.Dir(path)
		ok(t, os.Chmod(shardDir, 0))
		t.Cleanup(func() { _ = os.Chmod(shardDir, 0755) })
		if _, found := cat.CoverFilePath(h); found {
			t.Fatal("CoverFilePath unexpectedly succeeded on unreadable shard dir")
		}
		if !cat.HasCover(sha) {
			t.Fatal("CoverFilePath evicted cover on transient permission error")
		}
		if f, _, found := cat.OpenCoverFile(h); found {
			_ = f.Close()
			t.Fatal("OpenCoverFile unexpectedly succeeded on unreadable shard dir")
		}
		if !cat.HasCover(sha) {
			t.Fatal("OpenCoverFile evicted cover on transient permission error")
		}
	}
}

func TestOpenCoverFileRootedAndSymlinkSafe(t *testing.T) {
	coverDir := t.TempDir()
	validData := []byte("valid-rooted-cover")
	validSHA, validHex, validPath := writeTestCoverFile(t, coverDir, validData)

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	// Valid cover opens cleanly and returns matching bytes and regular FileInfo.
	f, fi, found := cat.OpenCoverFile(validHex)
	if !found || f == nil || fi == nil {
		t.Fatalf("OpenCoverFile(%s) = (%v, %v, %v), want valid file", validHex, f, fi, found)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		t.Fatalf("OpenCoverFile returned non-regular mode %v", fi.Mode())
	}
	got, err := io.ReadAll(f)
	ok(t, f.Close())
	ok(t, err)
	if !bytes.Equal(got, validData) {
		t.Fatalf("OpenCoverFile bytes = %q, want %q", got, validData)
	}
	if !cat.HasCover(validSHA) {
		t.Fatal("HasCover returned false for valid cover")
	}

	// External cover added post-boot self-heals HasCover on OpenCoverFile.
	extData := []byte("external-open-cover")
	extSHA, extHex, extPath := writeTestCoverFile(t, coverDir, extData)
	if cat.HasCover(extSHA) {
		t.Fatal("HasCover unexpectedly true before OpenCoverFile")
	}
	f, _, found = cat.OpenCoverFile(extHex)
	if !found || f == nil {
		t.Fatalf("OpenCoverFile failed to open external cover %s", extHex)
	}
	ok(t, f.Close())
	if !cat.HasCover(extSHA) {
		t.Fatal("HasCover did not self-heal after OpenCoverFile succeeded")
	}

	// Pick distinct shard prefixes for symlink tests.
	usedShards := map[string]bool{validHex[:2]: true, extHex[:2]: true}
	pickDigest := func(label string) ([32]byte, string) {
		for i := range 512 {
			cand := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", label, i)))
			ch := hex.EncodeToString(cand[:])
			if !usedShards[ch[:2]] {
				usedShards[ch[:2]] = true
				return cand, ch
			}
		}
		t.Fatalf("failed to pick unique shard for %s", label)
		return [32]byte{}, ""
	}

	// In-shard relative symlink pointing to another regular .jpg in the SAME shard -> must be rejected and evicted.
	var sameShardSHA [32]byte
	var sameShardHex string
	for i := range 4096 {
		cand := sha256.Sum256([]byte(fmt.Sprintf("same-shard-rel-sym-%d", i)))
		ch := hex.EncodeToString(cand[:])
		if ch[:2] == validHex[:2] && ch != validHex {
			sameShardSHA = cand
			sameShardHex = ch
			break
		}
	}
	if sameShardSHA == [32]byte{} {
		t.Fatal("failed to pick digest in same shard as validHex")
	}
	ok(t, os.Symlink(filepath.Base(validPath), filepath.Join(filepath.Dir(validPath), sameShardHex+".jpg")))
	cat.rememberCover(sameShardSHA)
	if f, _, found := cat.OpenCoverFile(sameShardHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile followed in-shard relative symlink file")
	}
	if cat.HasCover(sameShardSHA) {
		t.Fatal("OpenCoverFile did not evict in-shard relative symlink file")
	}

	// In-root relative symlink file -> must be rejected and evicted.
	relSymSHA, relSymHex := pickDigest("in-root-rel-sym-file")
	relSymShard := filepath.Join(coverDir, relSymHex[:2])
	ok(t, os.MkdirAll(relSymShard, 0755))
	relTarget, err := filepath.Rel(relSymShard, validPath)
	ok(t, err)
	ok(t, os.Symlink(relTarget, filepath.Join(relSymShard, relSymHex+".jpg")))
	cat.rememberCover(relSymSHA)
	if f, _, found := cat.OpenCoverFile(relSymHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile followed in-root relative symlink file")
	}
	if cat.HasCover(relSymSHA) {
		t.Fatal("OpenCoverFile did not evict in-root relative symlink file")
	}

	// In-root absolute symlink file -> must be rejected and evicted.
	absSymSHA, absSymHex := pickDigest("in-root-abs-sym-file")
	absSymShard := filepath.Join(coverDir, absSymHex[:2])
	ok(t, os.MkdirAll(absSymShard, 0755))
	ok(t, os.Symlink(validPath, filepath.Join(absSymShard, absSymHex+".jpg")))
	cat.rememberCover(absSymSHA)
	if f, _, found := cat.OpenCoverFile(absSymHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile followed in-root absolute symlink file")
	}
	if cat.HasCover(absSymSHA) {
		t.Fatal("OpenCoverFile did not evict in-root absolute symlink file")
	}

	// Out-of-root symlink file -> must be rejected and evicted.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.jpg")
	ok(t, os.WriteFile(outsideFile, []byte("outside"), 0644))
	outFileSHA, outFileHex := pickDigest("out-root-sym-file")
	outFileShard := filepath.Join(coverDir, outFileHex[:2])
	ok(t, os.MkdirAll(outFileShard, 0755))
	ok(t, os.Symlink(outsideFile, filepath.Join(outFileShard, outFileHex+".jpg")))
	cat.rememberCover(outFileSHA)
	if f, _, found := cat.OpenCoverFile(outFileHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile followed out-of-root symlink file")
	}
	if cat.HasCover(outFileSHA) {
		t.Fatal("OpenCoverFile did not evict out-of-root symlink file")
	}

	// Out-of-root symlink shard dir -> must be rejected and evicted.
	outDirSHA, outDirHex := pickDigest("out-root-sym-dir")
	ok(t, os.WriteFile(filepath.Join(outsideDir, outDirHex+".jpg"), []byte("outside-dir"), 0644))
	ok(t, os.Symlink(outsideDir, filepath.Join(coverDir, outDirHex[:2])))
	cat.rememberCover(outDirSHA)
	if f, _, found := cat.OpenCoverFile(outDirHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile traversed out-of-root symlink shard dir")
	}
	if cat.HasCover(outDirSHA) {
		t.Fatal("OpenCoverFile did not evict out-of-root symlink shard dir")
	}

	// In-root relative symlink shard dir -> must be rejected and evicted.
	inDirSHA, inDirHex := pickDigest("in-root-sym-dir")
	ok(t, os.WriteFile(filepath.Join(coverDir, validHex[:2], inDirHex+".jpg"), []byte("in-root-dir"), 0644))
	ok(t, os.Symlink(validHex[:2], filepath.Join(coverDir, inDirHex[:2])))
	cat.rememberCover(inDirSHA)
	if f, _, found := cat.OpenCoverFile(inDirHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile traversed in-root symlink shard dir")
	}
	if cat.HasCover(inDirSHA) {
		t.Fatal("OpenCoverFile did not evict in-root symlink shard dir")
	}

	// Directory disguised as .jpg -> rejected and evicted.
	dirFileSHA, dirFileHex := pickDigest("dir-as-jpg")
	ok(t, os.MkdirAll(filepath.Join(coverDir, dirFileHex[:2], dirFileHex+".jpg"), 0755))
	cat.rememberCover(dirFileSHA)
	if f, _, found := cat.OpenCoverFile(dirFileHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile opened directory disguised as .jpg")
	}
	if cat.HasCover(dirFileSHA) {
		t.Fatal("OpenCoverFile did not evict directory disguised as .jpg")
	}

	// Named pipe (FIFO) disguised as .jpg -> must not block, rejected and evicted.
	fifoSHA, fifoHex := pickDigest("fifo-as-jpg")
	fifoShard := filepath.Join(coverDir, fifoHex[:2])
	ok(t, os.MkdirAll(fifoShard, 0755))
	ok(t, syscall.Mkfifo(filepath.Join(fifoShard, fifoHex+".jpg"), 0644))
	cat.rememberCover(fifoSHA)
	if f, _, found := cat.OpenCoverFile(fifoHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile opened FIFO disguised as .jpg")
	}
	if cat.HasCover(fifoSHA) {
		t.Fatal("OpenCoverFile did not evict FIFO disguised as .jpg")
	}

	// Deleted file -> rejected and evicted.
	ok(t, os.Remove(extPath))
	if f, _, found := cat.OpenCoverFile(extHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile succeeded after file deletion")
	}
	if cat.HasCover(extSHA) {
		t.Fatal("OpenCoverFile did not evict deleted file")
	}

	// Invalid / traversal / zero digests and empty CoverDir.
	for _, bad := range []string{
		"",
		strings.Repeat("0", 64),
		"../" + validHex,
		validHex + "/",
		validHex[:63],
		validHex + "0",
		strings.ToUpper(validHex),
		strings.ReplaceAll(validHex, "a", "g"),
	} {
		if f, _, found := cat.OpenCoverFile(bad); found {
			_ = f.Close()
			t.Errorf("OpenCoverFile accepted invalid digest %q", bad)
		}
	}
	empty := &Catalog{}
	if f, _, found := empty.OpenCoverFile(validHex); found {
		_ = f.Close()
		t.Fatal("OpenCoverFile succeeded on empty CoverDir")
	}
}

func TestCoverStaleReaderCannotResurrectEviction(t *testing.T) {
	coverDir := t.TempDir()
	st, err := store.Open(t.TempDir(), store.Options{DisableSync: true})
	ok(t, err)
	defer func() { _ = st.Close() }()

	cat := New(st, nil, Options{CoverDir: coverDir, DisableRemote: true})
	sha := sha256.Sum256([]byte("stale-reader-cover"))
	cat.rememberCover(sha)

	// Reader snapshots preGen BEFORE deletion & refresh.
	stalePreGen := cat.coverGenSnapshot()

	// Eviction during active refresh (and then refresh completes).
	cat.refreshCoverCache(func() {
		evictPreGen := cat.coverGenSnapshot()
		cat.forgetCoverIfOlder(sha, evictPreGen)
		// Stale reader resuming during refresh must NOT resurrect sha.
		cat.rememberCoverFromProbe(sha, stalePreGen)
	})
	if cat.HasCover(sha) {
		t.Fatal("stale reader resurrected evicted cover during refresh")
	}

	// Stale reader resuming AFTER refresh also must NOT resurrect sha.
	cat.rememberCoverFromProbe(sha, stalePreGen)
	if cat.HasCover(sha) {
		t.Fatal("stale reader resurrected evicted cover after refresh")
	}

	// Genuine new write (downloadCover -> rememberCover) still registers cleanly.
	cat.rememberCover(sha)
	if !cat.HasCover(sha) {
		t.Fatal("genuine rememberCover failed after prior eviction")
	}

	// Non-refresh eviction also blocks stale reader from resurrecting sha.
	stalePreGen2 := cat.coverGenSnapshot()
	cat.forgetCoverIfOlder(sha, cat.coverGenSnapshot())
	cat.rememberCoverFromProbe(sha, stalePreGen2)
	if cat.HasCover(sha) {
		t.Fatal("stale reader resurrected evicted cover outside refresh")
	}

	// Aborted refresh (transient ReadDir error) must preserve deletion tombstones so
	// a stale reader still cannot resurrect an evicted cover.
	if os.Geteuid() != 0 {
		cat.rememberCover(sha)
		stalePreGen3 := cat.coverGenSnapshot()
		cat.forgetCoverIfOlder(sha, cat.coverGenSnapshot())
		ok(t, os.Chmod(coverDir, 0o000))
		cat.RefreshCoverCache()
		ok(t, os.Chmod(coverDir, 0o755))
		cat.rememberCoverFromProbe(sha, stalePreGen3)
		if cat.HasCover(sha) {
			t.Fatal("stale reader resurrected evicted cover after aborted refresh")
		}
	}
}

func TestCoverCacheConcurrentRace(t *testing.T) {
	const numCovers = 8
	images := make([][]byte, numCovers)
	for i := range numCovers {
		img := image.NewRGBA(image.Rect(0, 0, 160, 240))
		img.SetRGBA(0, 0, color.RGBA{R: uint8(i * 30), G: 100, B: 150, A: 255})
		var buf bytes.Buffer
		ok(t, png.Encode(&buf, img))
		images[i] = buf.Bytes()
	}

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "covers.openlibrary.org" {
				for i := range numCovers {
					if r.URL.Path == fmt.Sprintf("/b/id/%d-M.jpg", 1000+i) {
						return mockResp(http.StatusOK, "image/png", images[i]), nil
					}
				}
			}
			return mockResp(http.StatusNotFound, "text/plain", nil), nil
		}),
	}

	cat, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})
	work := checked(st.PutWork(model.Work{Title: "Concurrent Covers", Authors: []string{"Author"}}))(t)
	editions := make([]uint32, numCovers)
	for i := range numCovers {
		ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: uint32(1000 + i)}))(t)
		editions[i] = ed.ID
	}

	missSHA := sha256.Sum256([]byte("never-exists"))
	missHex := hex.EncodeToString(missSHA[:])

	var wg sync.WaitGroup
	// Writers: concurrently download and save covers.
	for i := range numCovers {
		edID := editions[i]
		wg.Go(func() {
			got, err := cat.ResolveCover(t.Context(), edID)
			if err != nil || got.ContentType != "image/jpeg" {
				t.Errorf("ResolveCover(%d) = (%+v, %v)", edID, got, err)
			}
		})
	}
	// Readers: concurrently poll HasCover and CoverFilePath.
	for r := range 8 {
		probeSHA := sha256.Sum256([]byte(fmt.Sprintf("probe-%d", r)))
		wg.Go(func() {
			for range 200 {
				_ = cat.HasCover(probeSHA)
				_ = cat.HasCover(missSHA)
				_ = cat.HasCover([32]byte{})
				_, _ = cat.CoverFilePath(missHex)
			}
		})
	}
	// Periodic rescan under concurrent load.
	wg.Go(func() {
		for range 5 {
			cat.RefreshCoverCache()
		}
	})
	wg.Wait()

	// Final consistency check after all writers finish.
	cat.RefreshCoverCache()
	for _, edID := range editions {
		ed, found := st.GetEdition(edID)
		if !found || !cat.HasCover(ed.CoverSHA256) {
			t.Errorf("edition %d cover not present in HasCover after concurrent writes", edID)
		}
	}
}

func TestCoverHasCoverZeroAllocs(t *testing.T) {
	coverDir := t.TempDir()
	hitSHA, _, _ := writeTestCoverFile(t, coverDir, []byte("alloc-test"))
	missSHA := sha256.Sum256([]byte("alloc-miss"))

	st := checked(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { ok(t, st.Close()) })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	for _, tc := range []struct {
		name string
		sha  [32]byte
		want bool
	}{
		{"hit", hitSHA, true},
		{"miss", missSHA, false},
		{"zero", [32]byte{}, false},
	} {
		allocs := testing.AllocsPerRun(1000, func() {
			if got := cat.HasCover(tc.sha); got != tc.want {
				t.Fatalf("HasCover(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
		if allocs != 0 {
			t.Errorf("HasCover(%s) allocs = %.1f, want 0", tc.name, allocs)
		}
	}
}

func BenchmarkHasCover(b *testing.B) {
	coverDir := b.TempDir()
	const count = 1000
	digests := make([][32]byte, count)
	for i := range count {
		sha := sha256.Sum256([]byte(fmt.Sprintf("bench-cover-%d", i)))
		h := hex.EncodeToString(sha[:])
		shardDir := filepath.Join(coverDir, h[:2])
		if err := os.MkdirAll(shardDir, 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shardDir, h+".jpg"), []byte("x"), 0644); err != nil {
			b.Fatal(err)
		}
		digests[i] = sha
	}

	st, err := store.Open(b.TempDir(), store.Options{DisableSync: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{PBKDF2Iterations: 2})
	cat := New(st, svc, Options{CoverDir: coverDir, DisableRemote: true})

	hitSHA := digests[count/2]
	missSHA := sha256.Sum256([]byte("bench-miss"))

	b.Run("Hit", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for b.Loop() {
			sink = cat.HasCover(hitSHA)
		}
		if !sink {
			b.Fatal("expected hit")
		}
	})

	b.Run("Miss", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for b.Loop() {
			sink = cat.HasCover(missSHA)
		}
		if sink {
			b.Fatal("expected miss")
		}
	})

	b.Run("Zero", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		var zero [32]byte
		for b.Loop() {
			sink = cat.HasCover(zero)
		}
		if sink {
			b.Fatal("expected false for zero digest")
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				if !cat.HasCover(digests[i%count]) {
					b.Error("expected hit")
				}
				i++
			}
		})
	})
}

func TestCoverLimiterIsolatedFromAPILimiter(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	img.SetRGBA(10, 10, color.RGBA{R: 120, G: 60, B: 200, A: 255})
	var imgBytes bytes.Buffer
	ok(t, png.Encode(&imgBytes, img))

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "covers.openlibrary.org" {
				return mockResp(http.StatusOK, "image/png", imgBytes.Bytes()), nil
			}
			return mockResp(http.StatusNotFound, "text/plain", nil), nil
		}),
	}

	// Default configuration must keep JSON API at 3 req/s and covers at 10 req/s.
	cat, st, _, _, _ := setup(t, Options{HTTPClient: client})
	if cat.opts.RemoteRatePerSec != defaultRemoteRatePerSec {
		t.Fatalf("default RemoteRatePerSec = %v, want %v", cat.opts.RemoteRatePerSec, defaultRemoteRatePerSec)
	}
	if cat.coverRatePerSec != defaultCoverRatePerSec {
		t.Fatalf("default coverRatePerSec = %v, want %v", cat.coverRatePerSec, defaultCoverRatePerSec)
	}

	// Explicit RemoteRatePerSec override must apply to both limiters.
	override, _, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 5})
	if override.opts.RemoteRatePerSec != 5 || override.coverRatePerSec != 5 {
		t.Fatalf("override rates = (api=%v, cover=%v), want (5, 5)", override.opts.RemoteRatePerSec, override.coverRatePerSec)
	}

	// Saturate the JSON API limiter far into the future; cover downloads must proceed immediately.
	cat.apiRate.mu.Lock()
	cat.apiRate.next = time.Now().Add(10 * time.Second)
	cat.apiRate.mu.Unlock()

	work := checked(st.PutWork(model.Work{Title: "Isolated Limiter", Authors: []string{"Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: 777}))(t)

	start := time.Now()
	res := checked(cat.ResolveCover(t.Context(), ed.ID))(t)
	elapsed := time.Since(start)
	if res.ContentType != "image/jpeg" {
		t.Fatalf("ResolveCover content type = %q, want image/jpeg", res.ContentType)
	}
	if elapsed >= time.Second {
		t.Fatalf("cover download took %v; expected it not to block on apiRate", elapsed)
	}

	start = time.Now()
	preview := checked(cat.PreviewCoverByID(t.Context(), 778))(t)
	elapsed = time.Since(start)
	if len(preview) == 0 {
		t.Fatal("PreviewCoverByID returned empty body")
	}
	if elapsed >= time.Second {
		t.Fatalf("cover preview took %v; expected it not to block on apiRate", elapsed)
	}
}

func TestCoverTimeoutStartsAfterRateLimitWait(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	img.SetRGBA(10, 10, color.RGBA{R: 20, G: 180, B: 90, A: 255})
	var imgBytes bytes.Buffer
	ok(t, png.Encode(&imgBytes, img))

	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			timer := time.NewTimer(40 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-timer.C:
			}
			return mockResp(http.StatusOK, "image/png", imgBytes.Bytes()), nil
		}),
	}

	cat, st, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
		CoverTimeout:     120 * time.Millisecond,
	})
	work := checked(st.PutWork(model.Work{Title: "Post-Wait Timeout", Authors: []string{"Author"}}))(t)
	ed := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: 888}))(t)

	// Force a 250ms wait in the cover rate limiter — longer than CoverTimeout (120ms).
	cat.coverRate.mu.Lock()
	cat.coverRate.next = time.Now().Add(250 * time.Millisecond)
	cat.coverRate.mu.Unlock()

	start := time.Now()
	res := checked(cat.ResolveCover(t.Context(), ed.ID))(t)
	elapsed := time.Since(start)
	if res.ContentType != "image/jpeg" {
		t.Fatalf("ResolveCover content type = %q after rate-limit wait, want image/jpeg", res.ContentType)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("expected wait >= 250ms before download completed, got %v", elapsed)
	}

	// Queue wait errors from acquireCoverSlot and waitCoverRemote must never be negatively cached.
	for range cap(cat.coverSlots) {
		cat.coverSlots <- struct{}{}
	}
	expiredQueueCtx, cancelQueue := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelQueue()
	_, slotErr := cat.acquireCoverSlot(expiredQueueCtx)
	for range cap(cat.coverSlots) {
		<-cat.coverSlots
	}
	var rw rateWaitError
	if !errors.As(slotErr, &rw) || !errors.Is(slotErr, context.DeadlineExceeded) {
		t.Fatalf("acquireCoverSlot err = %v, want rateWaitError wrapping DeadlineExceeded", slotErr)
	}
	if _, record := coverErrorNegTTL(slotErr); record {
		t.Fatal("acquireCoverSlot timeout must not be negatively cached")
	}

	// Verify coverErrorNegTTL preserves 24h for 404/410 and 5m for 429/5xx.
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		if ttl, record := coverErrorNegTTL(remoteStatus(code)); !record || ttl != coverNegTTLNotFound {
			t.Fatalf("status %d: ttl=%v record=%v, want %v true", code, ttl, record, coverNegTTLNotFound)
		}
	}
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		if ttl, record := coverErrorNegTTL(remoteStatus(code)); !record || ttl != coverNegTTLTransient {
			t.Fatalf("status %d: ttl=%v record=%v, want %v true", code, ttl, record, coverNegTTLTransient)
		}
	}
}

func TestRenderFallbackSVGValidXML(t *testing.T) {
	type svgDoc struct {
		XMLName xml.Name `xml:"svg"`
		Xmlns   string   `xml:"xmlns,attr"`
		ViewBox string   `xml:"viewBox,attr"`
		Label   string   `xml:"aria-label,attr"`
	}
	cases := []struct {
		name    string
		title   string
		authors []string
		workID  uint32
		format  model.Format
	}{
		{"plain", "Dune", []string{"Frank Herbert"}, 1, model.FormatEbook},
		{"audiobook", "The Hobbit", []string{"J. R. R. Tolkien"}, 2, model.FormatAudiobook},
		{"xml-escapes", `A <B> & "C" 'D'`, []string{`O'Brien & Co. <Ltd> "UK"`}, 3, model.FormatEbook},
		{"controls-and-nonchars", "Bad\x00\t\n\r\x1f\x7f\ufffe\uffffTitle", []string{"Auth\x00or"}, 4, model.FormatEbook},
		{"long-and-unicode", strings.Repeat("こんにちは世界 ", 20), []string{"José María Núñez-Álvarez"}, 5, model.FormatAudiobook},
		{"empty", "", nil, 6, model.FormatEbook},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := RenderFallbackSVG(tc.title, tc.authors, tc.workID, tc.format)
			var doc svgDoc
			if err := xml.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("xml.Unmarshal failed: %v\nsvg=%s", err, raw)
			}
			if doc.Xmlns != "http://www.w3.org/2000/svg" {
				t.Fatalf("xmlns = %q, want http://www.w3.org/2000/svg", doc.Xmlns)
			}
			if doc.ViewBox != "0 0 360 540" {
				t.Fatalf("viewBox = %q, want 0 0 360 540", doc.ViewBox)
			}
		})
	}
}

func TestResolveCoverBoundedSiblingProbes(t *testing.T) {
	t.Run("cap_404_siblings_no_own_cover_id", func(t *testing.T) {
		var appleProbes, probes atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "itunes.apple.com" {
					appleProbes.Add(1)
					return mockResp(http.StatusOK, "application/json", []byte(`{"resultCount":0,"results":[]}`)), nil
				}
				probes.Add(1)
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}),
		}
		cat, st, _, _, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
			CoverTimeout:     2 * time.Second,
		})
		work := checked(st.PutWork(model.Work{Title: "Popular Classic", Authors: []string{"Famous Author"}}))(t)
		target := checked(st.PutEdition(model.Edition{WorkID: work.ID, Title: "Target Edition"}))(t)
		for i := range 20 {
			_ = checked(st.PutEdition(model.Edition{
				WorkID:             work.ID,
				Title:              fmt.Sprintf("Sibling %d", i),
				OpenLibraryCoverID: uint32(50000 + i),
			}))(t)
		}

		start := time.Now()
		res := checked(cat.ResolveCover(t.Context(), target.ID))(t)
		elapsed := time.Since(start)
		if res.ContentType != "image/svg+xml" || len(res.SVGFallback) == 0 {
			t.Fatalf("ResolveCover = %+v, want fallback SVG", res)
		}
		if res.Transient {
			t.Fatalf("expected Transient=false for clean 404 sibling probes, got true")
		}
		if got := appleProbes.Load(); got > 1 {
			t.Fatalf("appleProbes = %d, want <= 1", got)
		}
		if got := probes.Load(); got > maxSiblingCoverProbes {
			t.Fatalf("remote sibling probes = %d, want <= %d", got, maxSiblingCoverProbes)
		}
		if probes.Load() == 0 {
			t.Fatal("expected at least 1 sibling probe before falling back")
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("ResolveCover took %v, want fast bounded completion", elapsed)
		}
	})

	t.Run("cap_404_siblings_with_dead_own_cover_id", func(t *testing.T) {
		var appleProbes, ownProbes, sibProbes atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "itunes.apple.com" {
					appleProbes.Add(1)
					return mockResp(http.StatusOK, "application/json", []byte(`{"resultCount":0,"results":[]}`)), nil
				}
				if r.URL.Path == "/b/id/49999-M.jpg" {
					ownProbes.Add(1)
				} else {
					sibProbes.Add(1)
				}
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}),
		}
		cat, st, _, _, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
		})
		work := checked(st.PutWork(model.Work{Title: "Dead Own Cover", Authors: []string{"Author"}}))(t)
		target := checked(st.PutEdition(model.Edition{WorkID: work.ID, OpenLibraryCoverID: 49999}))(t)
		for i := range 20 {
			_ = checked(st.PutEdition(model.Edition{
				WorkID:             work.ID,
				OpenLibraryCoverID: uint32(60000 + i),
			}))(t)
		}

		res := checked(cat.ResolveCover(t.Context(), target.ID))(t)
		if res.ContentType != "image/svg+xml" {
			t.Fatalf("ResolveCover = %+v, want fallback SVG", res)
		}
		if got := appleProbes.Load(); got > 1 {
			t.Fatalf("appleProbes = %d, want <= 1", got)
		}
		if ownProbes.Load() != 1 {
			t.Fatalf("ownProbes = %d, want 1", ownProbes.Load())
		}
		if got := sibProbes.Load(); got > maxSiblingCoverProbes {
			t.Fatalf("sibProbes = %d, want <= %d", got, maxSiblingCoverProbes)
		}
	})

	t.Run("overall_deadline_bounds_slow_siblings_and_marks_transient", func(t *testing.T) {
		origTimeout := coverResolveTimeout
		coverResolveTimeout = 250 * time.Millisecond
		t.Cleanup(func() { coverResolveTimeout = origTimeout })

		var appleProbes, probes atomic.Int32
		client := &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "itunes.apple.com" {
					appleProbes.Add(1)
					return mockResp(http.StatusOK, "application/json", []byte(`{"resultCount":0,"results":[]}`)), nil
				}
				probes.Add(1)
				timer := time.NewTimer(2 * time.Second)
				defer timer.Stop()
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-timer.C:
					return mockResp(http.StatusNotFound, "text/plain", nil), nil
				}
			}),
		}
		cat, st, _, _, _ := setup(t, Options{
			HTTPClient:       client,
			RemoteRatePerSec: 1000,
			CoverTimeout:     5 * time.Second,
		})
		work := checked(st.PutWork(model.Work{Title: "Slow Work", Authors: []string{"Slow Author"}}))(t)
		target := checked(st.PutEdition(model.Edition{WorkID: work.ID}))(t)
		for i := range 20 {
			_ = checked(st.PutEdition(model.Edition{
				WorkID:             work.ID,
				OpenLibraryCoverID: uint32(70000 + i),
			}))(t)
		}

		start := time.Now()
		res, err := cat.ResolveCover(t.Context(), target.ID)
		elapsed := time.Since(start)
		ok(t, err)
		if res.ContentType != "image/svg+xml" || len(res.SVGFallback) == 0 {
			t.Fatalf("ResolveCover = %+v, want fallback SVG on timeout", res)
		}
		if !res.Transient {
			t.Fatalf("expected Transient=true when ResolveCover hits overall deadline")
		}
		if got := appleProbes.Load(); got > 1 {
			t.Fatalf("appleProbes = %d, want <= 1", got)
		}
		if got := probes.Load(); got > maxSiblingCoverProbes {
			t.Fatalf("probes = %d, want <= %d", got, maxSiblingCoverProbes)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("ResolveCover took %v, exceeded overall timeout budget (%v)", elapsed, coverResolveTimeout)
		}
	})
}

func encodeSolidWhitePNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	ok(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func encodeMinimalistCoverPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	white := color.RGBA{R: 252, G: 250, B: 245, A: 255}
	ink := color.RGBA{R: 22, G: 24, B: 30, A: 255}
	accent := color.RGBA{R: 160, G: 40, B: 45, A: 255}
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, white)
		}
	}
	// Thin border inside the cover.
	for x := 16; x < w-16; x++ {
		img.SetRGBA(x, 16, accent)
		img.SetRGBA(x, 17, accent)
		img.SetRGBA(x, h-17, accent)
		img.SetRGBA(x, h-18, accent)
	}
	// Visible dark title typography band in upper-middle region.
	for y := h / 4; y < h/4+28; y++ {
		for x := w / 5; x < w-w/5; x++ {
			if (x/6)%2 == 0 {
				img.SetRGBA(x, y, ink)
			}
		}
	}
	var buf bytes.Buffer
	ok(t, png.Encode(&buf, img))
	return buf.Bytes()
}

// encodeSubtleGrayTextWhiteCoverPNG renders a minimalist white cover with
// centered medium-gray text (lum ~150, ~2% pixels, zero dark ink < 90).
func encodeSubtleGrayTextWhiteCoverPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 252, G: 252, B: 252, A: 255}
	text := color.RGBA{R: 150, G: 150, B: 150, A: 255}
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, bg)
		}
	}
	// Centered subtle medium-gray typography (~2% of total pixels).
	for y := h/2 - 20; y < h/2+20; y++ {
		if (y/4)%2 == 0 {
			for x := w / 4; x < w-w/4; x++ {
				if (x/3)%2 == 0 {
					img.SetRGBA(x, y, text)
				}
			}
		}
	}
	var buf bytes.Buffer
	ok(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestRejectBlankCoverScan(t *testing.T) {
	solidWhite := encodeSolidWhitePNG(t, 240, 360, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	creamScanWithEdge := func() []byte {
		img := image.NewRGBA(image.Rect(0, 0, 240, 360))
		for y := range 360 {
			for x := range 240 {
				// Subtle paper grain + thin dark scanner edge in outer 3px.
				if x < 3 || x >= 237 || y < 3 || y >= 357 {
					img.SetRGBA(x, y, color.RGBA{R: 40, G: 40, B: 40, A: 255})
					continue
				}
				n := uint8((x + y) % 3)
				img.SetRGBA(x, y, color.RGBA{R: 246 - n, G: 243 - n, B: 235 - n, A: 255})
			}
		}
		var buf bytes.Buffer
		ok(t, png.Encode(&buf, img))
		return buf.Bytes()
	}()
	subtleGrayWhiteCover := encodeSubtleGrayTextWhiteCoverPNG(t, 240, 360)
	realMinimalist := encodeMinimalistCoverPNG(t, 240, 360)

	// Direct encoder validation.
	for _, tc := range []struct {
		name string
		raw  []byte
		want bool
	}{
		{"solid white blank scan", solidWhite, false},
		{"cream blank scan with dark scanner edge", creamScanWithEdge, false},
		{"minimalist white cover with typography", realMinimalist, true},
		{"white cover with subtle centered medium-gray text", subtleGrayWhiteCover, true},
	} {
		_, accepted, err := encodeCoverJPEG(tc.raw, 360, 82, true)
		ok(t, err)
		if accepted != tc.want {
			t.Errorf("%s: encodeCoverJPEG accepted=%v, want %v", tc.name, accepted, tc.want)
		}
	}

	// End-to-end: blank OL cover is NOT cached to disk and falls through to
	// next candidate (ISBN cover) or SVG fallback, while a white cover with
	// subtle centered medium-gray text PASSES and is cached.
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/b/id/8001-M.jpg":
				return mockResp(http.StatusOK, "image/png", solidWhite), nil
			case "/b/isbn/9780441172719-M.jpg":
				return mockResp(http.StatusOK, "image/png", realMinimalist), nil
			case "/b/id/8002-M.jpg":
				return mockResp(http.StatusOK, "image/png", creamScanWithEdge), nil
			case "/b/id/8003-M.jpg":
				return mockResp(http.StatusOK, "image/png", subtleGrayWhiteCover), nil
			default:
				return mockResp(http.StatusNotFound, "text/plain", nil), nil
			}
		}),
	}
	cat, st, _, _, _ := setup(t, Options{HTTPClient: client, RemoteRatePerSec: 1000})

	// 1. Blank cover on OpenLibraryCoverID falls through to real minimalist ISBN cover.
	w1 := checked(st.PutWork(model.Work{Title: "Minimalist Novel", Authors: []string{"Designer"}}))(t)
	e1 := checked(st.PutEdition(model.Edition{
		WorkID:             w1.ID,
		OpenLibraryCoverID: 8001,
		ISBN13:             "9780441172719",
	}))(t)
	res1 := checked(cat.ResolveCover(t.Context(), e1.ID))(t)
	if res1.ContentType != "image/jpeg" || res1.FilePath == "" {
		t.Fatalf("expected fallthrough to minimalist JPEG cover, got %+v", res1)
	}
	if !cat.isCoverNegative("/b/id/8001-M.jpg?default=false") {
		t.Error("expected rejected blank cover path to be negatively cached")
	}

	// 2. Only blank scan available -> NOT cached to disk, returns SVG fallback.
	w2 := checked(st.PutWork(model.Work{Title: "Only Blank", Authors: []string{"Ghost"}}))(t)
	e2 := checked(st.PutEdition(model.Edition{WorkID: w2.ID, OpenLibraryCoverID: 8002}))(t)
	res2 := checked(cat.ResolveCover(t.Context(), e2.ID))(t)
	if res2.ContentType != "image/svg+xml" || res2.FilePath != "" {
		t.Fatalf("expected SVG fallback for blank scan, got %+v", res2)
	}
	e2Reload, _ := st.GetEdition(e2.ID)
	if e2Reload.CoverSHA256 != ([32]byte{}) {
		t.Fatalf("blank scan persisted CoverSHA256 = %x", e2Reload.CoverSHA256)
	}

	// 3. White cover with subtle centered medium-gray text (~2% pixels, zero dark ink) PASSES and is cached.
	w3 := checked(st.PutWork(model.Work{Title: "Subtle Minimalist", Authors: []string{"Designer"}}))(t)
	e3 := checked(st.PutEdition(model.Edition{WorkID: w3.ID, OpenLibraryCoverID: 8003}))(t)
	res3 := checked(cat.ResolveCover(t.Context(), e3.ID))(t)
	if res3.ContentType != "image/jpeg" || res3.FilePath == "" {
		t.Fatalf("expected white cover with subtle medium-gray text to pass and cache, got %+v", res3)
	}
	e3Reload, _ := st.GetEdition(e3.ID)
	if e3Reload.CoverSHA256 == ([32]byte{}) || !cat.HasCover(e3Reload.CoverSHA256) {
		t.Fatalf("subtle medium-gray white cover was not persisted/cached: %+v", e3Reload)
	}

	// Verify only the two real covers (realMinimalist + subtleGrayWhiteCover) exist in CoverDir.
	var jpgFiles int
	ok(t, filepath.WalkDir(cat.opts.CoverDir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".jpg") {
			jpgFiles++
		}
		return nil
	}))
	if jpgFiles != 2 {
		t.Fatalf("cached .jpg count in CoverDir = %d, want 2 (rejected blanks must not be cached)", jpgFiles)
	}
}

func TestResolveCoverSiblingFirstZeroRemoteAndRefetchStillHitsRemote(t *testing.T) {
	siblingPNG := encodeTestPNG(t, 200, 300)
	remotePNG := encodeTestPNG(t, 240, 360)

	var remoteCalls atomic.Int32
	client := &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			remoteCalls.Add(1)
			if r.URL.Path == "/b/id/9002-M.jpg" {
				return mockResp(http.StatusOK, "image/png", remotePNG), nil
			}
			return mockResp(http.StatusNotFound, "text/plain", nil), nil
		}),
	}
	c, st, _, _, _ := setup(t, Options{
		HTTPClient:       client,
		RemoteRatePerSec: 1000,
	})

	work := checked(st.PutWork(model.Work{
		Key:     "/works/OL20938W",
		Title:   "The Mill on the Floss",
		Authors: []string{"George Eliot"},
	}))(t)

	sibSHA, sibHex, sibPath := writeTestCoverFile(t, c.opts.CoverDir, siblingPNG)
	c.rememberCoverFromProbe(sibSHA, c.coverGenSnapshot())
	_ = checked(st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "The Mill on the Floss",
		CoverSHA256: sibSHA,
	}))(t)

	// Newly attached edition with ISBN + OL cover ID but zero CoverSHA256.
	newEd := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "The Mill on the Floss",
		ISBN13:             "9780198707530",
		OpenLibraryCoverID: 9002,
	}))(t)

	got := checked(c.ResolveCover(t.Context(), newEd.ID))(t)
	if got.ContentType != "image/jpeg" || got.FilePath != sibPath || got.SHA256Hex != sibHex {
		t.Fatalf("ResolveCover = %+v, want cached sibling (%s, %s)", got, sibHex, sibPath)
	}
	if calls := remoteCalls.Load(); calls != 0 {
		t.Fatalf("ResolveCover made %d remote HTTP calls despite cached sibling, want 0", calls)
	}
	reloaded, _ := st.GetEdition(newEd.ID)
	if reloaded.CoverSHA256 != ([32]byte{}) {
		t.Fatalf("ResolveCover mutated edition CoverSHA256 = %x, want zero", reloaded.CoverSHA256)
	}

	// Explicit manual RefetchCover must still hit remote and update CoverSHA256.
	refetchedHex := checked(c.RefetchCover(t.Context(), newEd))(t)
	if calls := remoteCalls.Load(); calls == 0 {
		t.Fatalf("RefetchCover made 0 remote HTTP calls, want > 0")
	}
	if refetchedHex == "" || refetchedHex == sibHex {
		t.Fatalf("RefetchCover returned %q, want non-empty digest distinct from sibling %q", refetchedHex, sibHex)
	}
	reloaded, _ = st.GetEdition(newEd.ID)
	if hex.EncodeToString(reloaded.CoverSHA256[:]) != refetchedHex {
		t.Fatalf("RefetchCover persisted CoverSHA256 = %x, want %s", reloaded.CoverSHA256, refetchedHex)
	}
}
