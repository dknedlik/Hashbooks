package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
		if tc.name != "zero digest" {
			if _, ok := cat.CoverFilePath(tc.hex); ok {
				t.Errorf("%s: CoverFilePath accepted invalid/unsafe cover %q", tc.name, tc.hex)
			}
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
	img := image.NewRGBA(image.Rect(0, 0, 120, 180))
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
	cat, st, _, _, _ := setup(t, Options{HTTPClient: client})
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

func TestCoverCacheConcurrentRace(t *testing.T) {
	const numCovers = 8
	images := make([][]byte, numCovers)
	for i := range numCovers {
		img := image.NewRGBA(image.Rect(0, 0, 40, 60))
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

	cat, st, _, _, _ := setup(t, Options{HTTPClient: client})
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
