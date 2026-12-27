package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func TestScaleImageUpscaleDownscaleAndGuards(t *testing.T) {
	t.Run("upscale solid 10x10 to 100x100 has no edge artifacts", func(t *testing.T) {
		src := image.NewRGBA(image.Rect(0, 0, 10, 10))
		want := color.RGBA{R: 120, G: 200, B: 50, A: 255}
		for y := range 10 {
			for x := range 10 {
				src.SetRGBA(x, y, want)
			}
		}
		dst := ScaleImage(src, 100, 100)
		if dst.Bounds() != image.Rect(0, 0, 100, 100) {
			t.Fatalf("bounds = %v, want (0,0)-(100,100)", dst.Bounds())
		}
		for y := range 100 {
			for x := range 100 {
				got := dst.RGBAAt(x, y)
				if got != want {
					t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, got, want)
				}
			}
		}
	})

	t.Run("upscale gradient 10x10 to 100x100 clamps top and left edges", func(t *testing.T) {
		// Steep gradient starting at 0,0 makes negative fx/fy extrapolate below 0
		// and wrap around to ~255 if coordinates are not clamped.
		src := image.NewRGBA(image.Rect(0, 0, 10, 10))
		for y := range 10 {
			for x := range 10 {
				src.SetRGBA(x, y, color.RGBA{
					R: uint8(x * 25),
					G: uint8(y * 25),
					B: uint8((x + y) * 12),
					A: 255,
				})
			}
		}
		dst := ScaleImage(src, 100, 100)
		if dst.Bounds() != image.Rect(0, 0, 100, 100) {
			t.Fatalf("bounds = %v, want (0,0)-(100,100)", dst.Bounds())
		}
		// Top-left corner must clamp to source (0,0) = (0,0,0,255), never wrap.
		if got := dst.RGBAAt(0, 0); got != (color.RGBA{R: 0, G: 0, B: 0, A: 255}) {
			t.Fatalf("top-left pixel (0,0) = %v, want {0 0 0 255}", got)
		}
		// Top row must have G == 0 everywhere and monotonically non-decreasing R.
		for x := range 100 {
			p := dst.RGBAAt(x, 0)
			if p.G != 0 || p.A != 255 {
				t.Fatalf("top row (%d,0) = %v, want G=0 A=255", x, p)
			}
			if x > 0 && p.R < dst.RGBAAt(x-1, 0).R {
				t.Fatalf("top row R decreased at x=%d: %d < %d", x, p.R, dst.RGBAAt(x-1, 0).R)
			}
		}
		// Left column must have R == 0 everywhere and monotonically non-decreasing G.
		for y := range 100 {
			p := dst.RGBAAt(0, y)
			if p.R != 0 || p.A != 255 {
				t.Fatalf("left col (0,%d) = %v, want R=0 A=255", y, p)
			}
			if y > 0 && p.G < dst.RGBAAt(0, y-1).G {
				t.Fatalf("left col G decreased at y=%d: %d < %d", y, p.G, dst.RGBAAt(0, y-1).G)
			}
		}
		// Bottom-right corner must clamp cleanly to source (9,9) = (225,225,216,255).
		if got := dst.RGBAAt(99, 99); got != (color.RGBA{R: 225, G: 225, B: 216, A: 255}) {
			t.Fatalf("bottom-right pixel (99,99) = %v, want {225 225 216 255}", got)
		}
	})

	t.Run("upscale 1x1 and sub-image non-zero origin", func(t *testing.T) {
		one := image.NewRGBA(image.Rect(5, 7, 6, 8))
		want := color.RGBA{R: 42, G: 99, B: 201, A: 255}
		one.SetRGBA(5, 7, want)
		dst := ScaleImage(one, 8, 6)
		if dst.Bounds() != image.Rect(0, 0, 8, 6) {
			t.Fatalf("bounds = %v, want (0,0)-(8,6)", dst.Bounds())
		}
		for y := range 6 {
			for x := range 8 {
				if got := dst.RGBAAt(x, y); got != want {
					t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, got, want)
				}
			}
		}
	})

	t.Run("downscale 100x100 to 10x10", func(t *testing.T) {
		src := image.NewRGBA(image.Rect(0, 0, 100, 100))
		for y := range 100 {
			for x := range 100 {
				src.SetRGBA(x, y, color.RGBA{
					R: uint8(x * 2),
					G: uint8(y * 2),
					B: 128,
					A: 255,
				})
			}
		}
		dst := ScaleImage(src, 10, 10)
		if dst.Bounds() != image.Rect(0, 0, 10, 10) {
			t.Fatalf("bounds = %v, want (0,0)-(10,10)", dst.Bounds())
		}
		for y := range 10 {
			for x := range 10 {
				p := dst.RGBAAt(x, y)
				if p.A != 255 || p.B != 128 || p.R > 198 || p.G > 198 {
					t.Fatalf("downscaled pixel (%d,%d) = %v out of expected range", x, y, p)
				}
			}
		}
		// Spot-check scaleCover delegation produces identical output.
		delegated, ok := scaleCover(src, 10, 10).(*image.RGBA)
		if !ok {
			t.Fatal("scaleCover did not delegate to ScaleImage returning *image.RGBA")
		}
		if !bytes.Equal(delegated.Pix, dst.Pix) {
			t.Fatal("scaleCover output differs from ScaleImage")
		}
	})

	t.Run("transparent composites onto white", func(t *testing.T) {
		src := image.NewRGBA(image.Rect(0, 0, 2, 2))
		dst := ScaleImage(src, 4, 4)
		want := color.RGBA{R: 255, G: 255, B: 255, A: 255}
		if got := dst.RGBAAt(0, 0); got != want {
			t.Fatalf("transparent pixel = %v, want %v", got, want)
		}
	})

	t.Run("guards empty zero negative and nil", func(t *testing.T) {
		valid := image.NewRGBA(image.Rect(0, 0, 4, 4))
		empty := image.NewRGBA(image.Rectangle{})
		for _, tc := range []struct {
			name string
			src  image.Image
			w, h int
		}{
			{"nil src", nil, 10, 10},
			{"empty src", empty, 10, 10},
			{"zero width", valid, 0, 10},
			{"zero height", valid, 10, 0},
			{"negative width", valid, -5, 10},
			{"negative height", valid, 10, -5},
		} {
			got := ScaleImage(tc.src, tc.w, tc.h)
			if got == nil || !got.Bounds().Empty() {
				t.Errorf("%s: got %v, want non-nil empty RGBA", tc.name, got)
			}
		}
	})
}

func makePNGWithHeaderDims(t *testing.T, w, h int) []byte {
	t.Helper()
	// Build a valid PNG signature + IHDR chunk claiming w×h dimensions,
	// with no IDAT data so image.DecodeConfig parses the dimensions cleanly
	// without allocating w×h×4 bytes.
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	ihdr[0] = byte(w >> 24)
	ihdr[1] = byte(w >> 16)
	ihdr[2] = byte(w >> 8)
	ihdr[3] = byte(w)
	ihdr[4] = byte(h >> 24)
	ihdr[5] = byte(h >> 16)
	ihdr[6] = byte(h >> 8)
	ihdr[7] = byte(h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	buf.Write([]byte{0, 0, 0, 13})
	chunk := append([]byte("IHDR"), ihdr...)
	buf.Write(chunk)
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], crc32.ChecksumIEEE(chunk))
	buf.Write(crc[:])
	return buf.Bytes()
}

func TestOpenCoverImageLocalAndLimits(t *testing.T) {
	coverDir := t.TempDir()
	st, err := store.Open(t.TempDir(), store.Options{})
	ok(t, err)
	t.Cleanup(func() { _ = st.Close() })

	var httpCalls atomic.Int32
	cat := New(st, service.New(st, service.Options{}), Options{
		CoverDir:      coverDir,
		DisableRemote: false,
		HTTPClient: &http.Client{
			Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				return nil, errors.New("unexpected outbound HTTP call")
			}),
		},
	})

	// Valid local JPEG cover.
	src := image.NewRGBA(image.Rect(0, 0, 24, 32))
	for y := range 32 {
		for x := range 24 {
			src.SetRGBA(x, y, color.RGBA{R: 180, G: 90, B: 60, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	ok(t, jpeg.Encode(&jpgBuf, src, &jpeg.Options{Quality: 85}))
	_, validHex, validPath := writeTestCoverFile(t, coverDir, jpgBuf.Bytes())

	img, err := cat.OpenCoverImage(validHex, int64(jpgBuf.Len()), 100, 10000)
	ok(t, err)
	if img.Bounds().Dx() != 24 || img.Bounds().Dy() != 32 {
		t.Fatalf("decoded bounds = %v, want 24x32", img.Bounds())
	}

	// Oversized file bytes rejected (maxBytes = len - 1).
	if _, err := cat.OpenCoverImage(validHex, int64(jpgBuf.Len()-1), 100, 10000); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized bytes err = %v, want size limit error", err)
	}

	// Oversized dimensions rejected before full decode (bomb header claiming 8000x8000).
	bomb := makePNGWithHeaderDims(t, 8000, 8000)
	_, bombHex, _ := writeTestCoverFile(t, coverDir, bomb)
	if _, err := cat.OpenCoverImage(bombHex, 1<<20, 4096, 16_000_000); err == nil || !strings.Contains(err.Error(), "dimensions") {
		t.Fatalf("oversized dim err = %v, want dimensions limit error", err)
	}

	// Oversized total pixel count rejected even when each dimension <= maxDim.
	wideBomb := makePNGWithHeaderDims(t, 3000, 3000)
	_, wideBombHex, _ := writeTestCoverFile(t, coverDir, wideBomb)
	if _, err := cat.OpenCoverImage(wideBombHex, 1<<20, 4096, 4_000_000); err == nil || !strings.Contains(err.Error(), "dimensions") {
		t.Fatalf("oversized pixels err = %v, want dimensions limit error", err)
	}

	// Missing cover returns store.ErrNotFound without HTTP.
	missing := sha256.Sum256([]byte("does-not-exist"))
	if _, err := cat.OpenCoverImage(hex.EncodeToString(missing[:]), 1<<20, 4096, 16_000_000); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing cover err = %v, want ErrNotFound", err)
	}

	// Symlinked cover file rejected by OpenCoverFile.
	symSHA := sha256.Sum256([]byte("symlink-cover"))
	symHex := hex.EncodeToString(symSHA[:])
	symDir := filepath.Join(coverDir, symHex[:2])
	ok(t, os.MkdirAll(symDir, 0755))
	ok(t, os.Symlink(validPath, filepath.Join(symDir, symHex+".jpg")))
	if _, err := cat.OpenCoverImage(symHex, 1<<20, 4096, 16_000_000); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("symlink cover err = %v, want ErrNotFound", err)
	}

	// Invalid limits rejected.
	if _, err := cat.OpenCoverImage(validHex, 0, 100, 10000); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("zero maxBytes err = %v, want ErrInvalid", err)
	}

	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("OpenCoverImage made %d outbound HTTP calls, want 0", got)
	}
}

func TestCoverRevisionBumpsOnLocalCoverWriteAndCache(t *testing.T) {
	var nilCat *Catalog
	if got := nilCat.CoverRevision(); got != 0 {
		t.Fatalf("nil Catalog.CoverRevision() = %d, want 0", got)
	}

	coverDir := t.TempDir()
	st, err := store.Open(t.TempDir(), store.Options{})
	ok(t, err)
	t.Cleanup(func() { _ = st.Close() })

	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	for y := range 300 {
		for x := range 200 {
			img.SetRGBA(x, y, color.RGBA{R: 60, G: 110, B: 170, A: 255})
		}
	}
	ok(t, png.Encode(&pngBuf, img))
	validPNG := pngBuf.Bytes()

	cat := New(st, service.New(st, service.Options{}), Options{
		CoverDir:         coverDir,
		CoversBaseURL:    "https://covers.example.test",
		AllowedHosts:     []string{"covers.example.test"},
		RemoteRatePerSec: 1000,
		HTTPClient: &http.Client{
			Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
				return mockResp(http.StatusOK, "image/png", validPNG), nil
			}),
		},
	})

	rev0 := cat.CoverRevision()
	if rev0 != 0 {
		t.Fatalf("initial CoverRevision() = %d, want 0", rev0)
	}

	// No-op RefreshCoverCache must not bump CoverRevision.
	cat.RefreshCoverCache()
	if rev := cat.CoverRevision(); rev != rev0 {
		t.Fatalf("no-op RefreshCoverCache changed CoverRevision: %d -> %d", rev0, rev)
	}

	// Writing a cover locally via ResolveCover bumps CoverRevision.
	w, err := st.PutWork(model.Work{Title: "Rev Test"})
	ok(t, err)
	ed, err := st.PutEdition(model.Edition{WorkID: w.ID, Title: "Rev Test", OpenLibraryCoverID: 12345})
	ok(t, err)
	res, err := cat.ResolveCover(context.Background(), ed.ID)
	ok(t, err)
	if res.ContentType != "image/jpeg" {
		t.Fatalf("ResolveCover content type = %q, want image/jpeg", res.ContentType)
	}
	rev1 := cat.CoverRevision()
	if rev1 <= rev0 {
		t.Fatalf("CoverRevision did not bump after ResolveCover write: rev0=%d rev1=%d", rev0, rev1)
	}

	// External cover discovered by OpenCoverFile self-heals and bumps CoverRevision.
	_, extHex, _ := writeTestCoverFile(t, coverDir, []byte("external-cover-bytes"))
	f, _, found := cat.OpenCoverFile(extHex)
	if !found {
		t.Fatal("OpenCoverFile did not find external cover")
	}
	_ = f.Close()
	rev2 := cat.CoverRevision()
	if rev2 <= rev1 {
		t.Fatalf("CoverRevision did not bump after OpenCoverFile self-heal: rev1=%d rev2=%d", rev1, rev2)
	}

	// External cover discovered by RefreshCoverCache bumps CoverRevision.
	writeTestCoverFile(t, coverDir, []byte("refreshed-cover-bytes"))
	cat.RefreshCoverCache()
	rev3 := cat.CoverRevision()
	if rev3 <= rev2 {
		t.Fatalf("CoverRevision did not bump after RefreshCoverCache discovered new cover: rev2=%d rev3=%d", rev2, rev3)
	}

	// Subsequent no-op RefreshCoverCache does not bump CoverRevision.
	cat.RefreshCoverCache()
	if rev := cat.CoverRevision(); rev != rev3 {
		t.Fatalf("no-op RefreshCoverCache after scan changed CoverRevision: %d -> %d", rev3, rev)
	}

	// Cover removed on disk and discovered by RefreshCoverCache bumps CoverRevision.
	_, rmHex, rmPath := writeTestCoverFile(t, coverDir, []byte("refresh-removed-cover"))
	cat.RefreshCoverCache()
	rev4 := cat.CoverRevision()
	if rev4 <= rev3 {
		t.Fatalf("CoverRevision did not bump after RefreshCoverCache added rm cover: rev3=%d rev4=%d", rev3, rev4)
	}
	ok(t, os.Remove(rmPath))
	cat.RefreshCoverCache()
	rev5 := cat.CoverRevision()
	if rev5 <= rev4 {
		t.Fatalf("CoverRevision did not bump after RefreshCoverCache removed %s: rev4=%d rev5=%d", rmHex, rev4, rev5)
	}
	if rmSHA, parsed := parseCoverDigest(rmHex); !parsed || cat.HasCover(rmSHA) {
		t.Fatalf("removed cover %s still present after RefreshCoverCache", rmHex)
	}

	// Subsequent no-op RefreshCoverCache after removal does not bump CoverRevision.
	cat.RefreshCoverCache()
	if rev := cat.CoverRevision(); rev != rev5 {
		t.Fatalf("no-op RefreshCoverCache after removal changed CoverRevision: %d -> %d", rev5, rev)
	}

	// Same-count replacement (one removed, one added) in RefreshCoverCache bumps CoverRevision.
	_, swapOldHex, swapOldPath := writeTestCoverFile(t, coverDir, []byte("swap-old-cover"))
	cat.RefreshCoverCache()
	rev6 := cat.CoverRevision()
	if rev6 <= rev5 {
		t.Fatalf("CoverRevision did not bump after RefreshCoverCache added swapOld: rev5=%d rev6=%d", rev5, rev6)
	}
	ok(t, os.Remove(swapOldPath))
	writeTestCoverFile(t, coverDir, []byte("swap-new-cover"))
	cat.RefreshCoverCache()
	rev7 := cat.CoverRevision()
	if rev7 <= rev6 {
		t.Fatalf("CoverRevision did not bump after RefreshCoverCache swapped %s: rev6=%d rev7=%d", swapOldHex, rev6, rev7)
	}

	// Direct forgetCoverIfOlder bumps CoverRevision only when deleting an existing entry.
	forgetSHA, forgetHex, forgetPath := writeTestCoverFile(t, coverDir, []byte("forget-cover-bytes"))
	cat.RefreshCoverCache()
	rev8 := cat.CoverRevision()
	if !cat.HasCover(forgetSHA) {
		t.Fatalf("expected %s to be cached before forgetCoverIfOlder", forgetHex)
	}
	// Stale preGen must not delete or bump CoverRevision.
	cat.forgetCoverIfOlder(forgetSHA, 0)
	if rev := cat.CoverRevision(); rev != rev8 {
		t.Fatalf("stale forgetCoverIfOlder changed CoverRevision: %d -> %d", rev8, rev)
	}
	if !cat.HasCover(forgetSHA) {
		t.Fatalf("stale forgetCoverIfOlder removed %s", forgetHex)
	}
	// Current preGen deletes the entry and bumps CoverRevision.
	cat.forgetCoverIfOlder(forgetSHA, cat.coverGenSnapshot())
	rev9 := cat.CoverRevision()
	if rev9 <= rev8 {
		t.Fatalf("CoverRevision did not bump after forgetCoverIfOlder removed %s: rev8=%d rev9=%d", forgetHex, rev8, rev9)
	}
	if cat.HasCover(forgetSHA) {
		t.Fatalf("forgetCoverIfOlder did not remove %s", forgetHex)
	}
	// Calling forgetCoverIfOlder again on an absent entry must not bump CoverRevision.
	cat.forgetCoverIfOlder(forgetSHA, cat.coverGenSnapshot())
	if rev := cat.CoverRevision(); rev != rev9 {
		t.Fatalf("repeated forgetCoverIfOlder on absent entry changed CoverRevision: %d -> %d", rev9, rev)
	}

	// OpenCoverFile observing an unlinked cached file calls forgetCoverIfOlder and bumps CoverRevision.
	ok(t, os.Remove(forgetPath))
	_, openRmHex, openRmPath := writeTestCoverFile(t, coverDir, []byte("open-removed-cover"))
	cat.RefreshCoverCache()
	rev10 := cat.CoverRevision()
	ok(t, os.Remove(openRmPath))
	if f, _, found := cat.OpenCoverFile(openRmHex); found {
		_ = f.Close()
		t.Fatalf("OpenCoverFile unexpectedly found unlinked cover %s", openRmHex)
	}
	rev11 := cat.CoverRevision()
	if rev11 <= rev10 {
		t.Fatalf("CoverRevision did not bump after OpenCoverFile observed removal of %s: rev10=%d rev11=%d", openRmHex, rev10, rev11)
	}
}

type genericImage struct {
	image.Image
}

func makeTestYCbCr(rect image.Rectangle, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	img := image.NewYCbCr(rect, ratio)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			yi := img.YOffset(x, y)
			ci := img.COffset(x, y)
			img.Y[yi] = uint8((x*17 + y*31) & 0xff)
			img.Cb[ci] = uint8((x*7 + y*13 + 64) & 0xff)
			img.Cr[ci] = uint8((x*11 + y*5 + 128) & 0xff)
		}
	}
	return img
}

func TestScaleImageConcreteFastPathsAndAllocs(t *testing.T) {
	ycbcr := makeTestYCbCr(image.Rect(3, 5, 19, 25), image.YCbCrSubsampleRatio420)
	ycbcr1x1 := makeTestYCbCr(image.Rect(4, 6, 5, 7), image.YCbCrSubsampleRatio420)

	rgba := image.NewRGBA(image.Rect(2, 4, 18, 22))
	nrgba := image.NewNRGBA(image.Rect(1, 3, 17, 21))
	for y := range 18 {
		for x := range 16 {
			a := uint8((x*13 + y*19) & 0xff)
			nrgba.SetNRGBA(x+1, y+3, color.NRGBA{
				R: uint8((x * 16) & 0xff),
				G: uint8((y * 14) & 0xff),
				B: uint8(((x + y) * 9) & 0xff),
				A: a,
			})
			// Valid premultiplied RGBA plus semi-transparent and transparent cases.
			c := nrgba.NRGBAAt(x+1, y+3)
			rgba.SetRGBA(x+2, y+4, color.RGBA{
				R: uint8(uint32(c.R) * uint32(c.A) / 255),
				G: uint8(uint32(c.G) * uint32(c.A) / 255),
				B: uint8(uint32(c.B) * uint32(c.A) / 255),
				A: c.A,
			})
		}
	}
	nrgba1x1 := image.NewNRGBA(image.Rect(9, 11, 10, 12))
	nrgba1x1.SetNRGBA(9, 11, color.NRGBA{R: 20, G: 180, B: 220, A: 128})

	for _, tc := range []struct {
		name string
		src  image.Image
		w, h int
	}{
		{"YCbCr 420 non-zero bounds", ycbcr, 37, 29},
		{"YCbCr 1x1 non-zero bounds", ycbcr1x1, 7, 5},
		{"RGBA semi-transparent non-zero bounds", rgba, 31, 27},
		{"NRGBA semi-transparent non-zero bounds", nrgba, 31, 27},
		{"NRGBA 1x1 semi-transparent", nrgba1x1, 9, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScaleImage(tc.src, tc.w, tc.h)
			want := ScaleImage(genericImage{tc.src}, tc.w, tc.h)
			if !bytes.Equal(got.Pix, want.Pix) {
				for y := range tc.h {
					for x := range tc.w {
						gp, wp := got.RGBAAt(x, y), want.RGBAAt(x, y)
						if gp != wp {
							t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, gp, wp)
						}
					}
				}
			}
		})
	}

	// Verify O(1) heap allocations (no per-pixel interface boxing) for concrete fast paths.
	allocCases := []struct {
		name string
		src  image.Image
	}{
		{"YCbCr", makeTestYCbCr(image.Rect(0, 0, 240, 360), image.YCbCrSubsampleRatio420)},
		{"RGBA", image.NewRGBA(image.Rect(0, 0, 240, 360))},
		{"NRGBA", image.NewNRGBA(image.Rect(0, 0, 240, 360))},
	}
	for _, tc := range allocCases {
		t.Run("allocs/"+tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(5, func() {
				out := ScaleImage(tc.src, 120, 90)
				if out.Bounds().Empty() {
					t.Fatal("unexpected empty output")
				}
			})
			t.Logf("ScaleImage %s 240x360->120x90: %.1f allocs/run", tc.name, allocs)
			if allocs > 4 {
				t.Fatalf("ScaleImage %s allocated %.1f times/run, want <= 4", tc.name, allocs)
			}
		})
	}
}

func BenchmarkScaleImageYCbCr1200x630(b *testing.B) {
	src := makeTestYCbCr(image.Rect(0, 0, 360, 540), image.YCbCrSubsampleRatio420)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = ScaleImage(src, 1200, 630)
	}
}
