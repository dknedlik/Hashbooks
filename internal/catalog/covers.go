package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"image"
	"image/jpeg"
	_ "image/png" // Register PNG covers with image.Decode.
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	coverQueueTimeout     = 20 * time.Second
	maxSiblingCoverProbes = 3
	previewMaxWidth       = 160
	previewJPEGQual       = 80
	minCoverWidth         = 150
	minCoverHeight        = 200
	coverNegCacheSize     = 8192
	coverNegTTLNotFound   = 24 * time.Hour
	coverNegTTLTransient  = 5 * time.Minute
)

var (
	coverResolveTimeout = 10 * time.Second
	coverRefetchTimeout = 12 * time.Second
	ErrCoverTransient   = errors.New("transient cover fetch failure")
)

func (c *Catalog) isCoverNegative(path string) bool {
	return c.coverNeg.contains(path, c.opts.Now())
}

func (c *Catalog) rememberCoverNegative(path string, ttl time.Duration) {
	c.coverNeg.add(path, c.opts.Now(), ttl)
}

func (c *Catalog) clearCoverNegative(path string) {
	c.coverNeg.delete(path)
}

func coverErrorNegTTL(err error) (time.Duration, bool) {
	if err == nil || errors.Is(err, errOffline) || errors.Is(err, ErrRemoteCoversDisabled) || errors.Is(err, context.Canceled) {
		return 0, false
	}
	var rw rateWaitError
	if errors.As(err, &rw) {
		return 0, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return coverNegTTLTransient, true
	}
	var st remoteStatus
	if errors.As(err, &st) {
		if st == http.StatusNotFound || st == http.StatusGone {
			return coverNegTTLNotFound, true
		}
		return coverNegTTLTransient, true
	}
	msg := err.Error()
	if strings.Contains(msg, "exceeds size limit") || strings.Contains(msg, "outside the Open Library allowlist") {
		return coverNegTTLNotFound, true
	}
	return coverNegTTLTransient, true
}

type previewEntry struct {
	coverID uint32
	data    []byte
}

func (c *Catalog) cachedPreview(coverID uint32) ([]byte, bool) {
	c.previewMu.Lock()
	defer c.previewMu.Unlock()
	if el := c.previewCache[coverID]; el != nil {
		c.previewLRU.MoveToFront(el)
		return el.Value.(previewEntry).data, true
	}
	return nil, false
}

func (c *Catalog) rememberPreview(coverID uint32, data []byte) {
	c.previewMu.Lock()
	defer c.previewMu.Unlock()
	if el := c.previewCache[coverID]; el != nil {
		el.Value = previewEntry{coverID: coverID, data: data}
		c.previewLRU.MoveToFront(el)
		return
	}
	if c.previewLRU.Len() >= previewCacheSize {
		if last := c.previewLRU.Back(); last != nil {
			delete(c.previewCache, last.Value.(previewEntry).coverID)
			c.previewLRU.Remove(last)
		}
	}
	c.previewCache[coverID] = c.previewLRU.PushFront(previewEntry{coverID: coverID, data: data})
}

// HasCachedPreview reports whether a preview thumbnail for coverID is already
// cached locally in memory (zero network or disk I/O).
func (c *Catalog) HasCachedPreview(coverID uint32) bool {
	if c == nil || coverID == 0 {
		return false
	}
	_, ok := c.cachedPreview(coverID)
	return ok
}

// PreviewCoverByID fetches a small Open Library cover thumbnail (-S.jpg),
// validates and re-encodes it to JPEG (max width 160px, quality 80), and
// caches the bytes in a bounded in-memory LRU without writing to disk.
// Callers must treat the returned slice as immutable.
func (c *Catalog) PreviewCoverByID(ctx context.Context, coverID uint32) ([]byte, error) {
	if coverID == 0 {
		return nil, store.ErrInvalid
	}
	if data, ok := c.cachedPreview(coverID); ok {
		return data, nil
	}
	if err := c.coverOfflineErr(); err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/b/id/%d-S.jpg?default=false", coverID)
	if c.isCoverNegative(path) {
		return nil, store.ErrNotFound
	}
	key := fmt.Sprintf("preview:%d", coverID)
	data, err := c.previews.do(ctx, key, func(flightCtx context.Context) ([]byte, error) {
		if cached, ok := c.cachedPreview(coverID); ok {
			return cached, nil
		}
		if c.isCoverNegative(path) {
			return nil, store.ErrNotFound
		}
		queueCtx, cancelQueue := context.WithTimeout(flightCtx, coverQueueTimeout)
		defer cancelQueue()
		release, err := c.acquireCoverSlot(queueCtx)
		if err != nil {
			return nil, err
		}
		defer release()

		raw, err := c.fetchCover(flightCtx, queueCtx, cancelQueue, path, c.opts.CoverTimeout, maxCover)
		if err != nil {
			if ttl, record := coverErrorNegTTL(err); record && flightCtx.Err() == nil {
				c.rememberCoverNegative(path, ttl)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, err
			}
			var st remoteStatus
			if errors.As(err, &st) && st == http.StatusNotFound {
				return nil, store.ErrNotFound
			}
			return nil, err
		}
		encoded, ok, err := encodeCoverJPEG(raw, previewMaxWidth, previewJPEGQual, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			c.rememberCoverNegative(path, coverNegTTLNotFound)
			return nil, store.ErrNotFound
		}
		c.clearCoverNegative(path)
		c.rememberPreview(coverID, encoded)
		return encoded, nil
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (c *Catalog) acquireCoverSlot(queueCtx context.Context) (func(), error) {
	select {
	case c.coverSlots <- struct{}{}:
		return func() { <-c.coverSlots }, nil
	case <-queueCtx.Done():
		return nil, rateWaitError{err: queueCtx.Err()}
	}
}

func validCoverDimensions(width, height int) bool {
	if width < minCoverWidth || height < minCoverHeight ||
		width > 4096 || height > 4096 || width*height > 16_000_000 {
		return false
	}
	w, h := int64(width), int64(height)
	return w*100 >= h*40 && w*100 <= h*98
}

// isBlankOrPlaceholderCover rejects strictly near-uniform blank white/cream
// page scans while failing open on minimalist, embossed, or low-contrast covers.
func isBlankOrPlaceholderCover(img image.Image) bool {
	if img == nil {
		return true
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return true
	}

	const grid = 128
	// Exclude a 5% outer margin so faint dark scanner edges on otherwise blank
	// scanned pages do not disguise a blank scan.
	xMin := b.Min.X + w/20
	xMax := b.Max.X - w/20
	yMin := b.Min.Y + h/20
	yMax := b.Max.Y - h/20
	if xMax <= xMin {
		xMin, xMax = b.Min.X, b.Max.X
	}
	if yMax <= yMin {
		yMin, yMax = b.Min.Y, b.Max.Y
	}
	iw, ih := xMax-xMin, yMax-yMin

	var (
		n         int
		sumLum    float64
		sumLumSq  float64
		sumChroma float64
		hist      [256]int
	)

	for gy := range grid {
		y := yMin + (gy*ih+ih/2)/grid
		if y >= yMax {
			y = yMax - 1
		}
		for gx := range grid {
			x := xMin + (gx*iw+iw/2)/grid
			if x >= xMax {
				x = xMax - 1
			}
			r, g, bl, _ := img.At(x, y).RGBA()
			r8 := float64(r >> 8)
			g8 := float64(g >> 8)
			b8 := float64(bl >> 8)
			lum := 0.299*r8 + 0.587*g8 + 0.114*b8
			chroma := max(r8, g8, b8) - min(r8, g8, b8)

			n++
			sumLum += lum
			sumLumSq += lum * lum
			sumChroma += chroma
			bin := min(max(int(math.Round(lum)), 0), 255)
			hist[bin]++
		}
	}
	if n == 0 {
		return true
	}

	nf := float64(n)
	meanLum := sumLum / nf
	stddev := math.Sqrt(max(0, sumLumSq/nf-meanLum*meanLum))
	meanChroma := sumChroma / nf

	if meanLum < 230.0 || stddev > 2.0 || meanChroma > 15.0 {
		return false
	}

	half := n / 2
	cum := 0
	medianBin := 0
	for bin, count := range hist {
		cum += count
		if cum > half {
			medianBin = bin
			break
		}
	}
	outliers := 0
	for bin, count := range hist {
		if bin < medianBin-20 || bin > medianBin+20 {
			outliers += count
		}
	}
	return float64(outliers)/nf < 0.0005
}

func encodeCoverJPEG(raw []byte, maxWidth, quality int, enforceCoverDims bool) ([]byte, bool, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "jpeg" && format != "png") ||
		cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16_000_000 {
		return nil, false, nil
	}
	if enforceCoverDims && !validCoverDimensions(cfg.Width, cfg.Height) {
		return nil, false, nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, false, nil
	}
	if enforceCoverDims && isBlankOrPlaceholderCover(img) {
		return nil, false, nil
	}
	if cfg.Width > maxWidth {
		img = scaleCover(img, maxWidth, max(1, cfg.Height*maxWidth/cfg.Width))
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, false, err
	}
	return encoded.Bytes(), true, nil
}

type CoverResult struct {
	FilePath    string
	SHA256Hex   string
	SVGFallback []byte
	ContentType string
	Transient   bool
}

func isLowerHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

func fromLowerHex(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	default:
		return 0, false
	}
}

func parseCoverDigest(digest string) ([32]byte, bool) {
	var out [32]byte
	if len(digest) != 64 {
		return out, false
	}
	for i := range 32 {
		hi, ok1 := fromLowerHex(digest[i*2])
		lo, ok2 := fromLowerHex(digest[i*2+1])
		if !ok1 || !ok2 {
			return [32]byte{}, false
		}
		out[i] = hi<<4 | lo
	}
	if out == [32]byte{} {
		return [32]byte{}, false
	}
	return out, true
}

// RefreshCoverCache scans CoverDir once and rebuilds the in-memory set of
// existing content-addressed cover files. Only regular, non-symlink
// <CoverDir>/<xx>/<64-lowercase-hex>.jpg files inside non-symlink two-hex-char
// shard directories are indexed. Concurrent refreshes are serialized, and any
// cover registered via rememberCover after the scan begins is preserved.
func (c *Catalog) RefreshCoverCache() {
	c.refreshCoverCache(nil)
}

func (c *Catalog) refreshCoverCache(afterScan func()) {
	c.coverRefreshMu.Lock()
	defer c.coverRefreshMu.Unlock()

	c.coverMu.Lock()
	scanStartGen := c.coverGen
	c.coverRefreshActive = true
	c.coverMu.Unlock()

	published := false
	defer func() {
		if !published {
			c.coverMu.Lock()
			c.coverRefreshActive = false
			c.coverMu.Unlock()
		}
	}()

	fresh := make(map[[32]byte]uint64)
	var failedShards [256]bool
	if c.opts.CoverDir != "" {
		shards, err := os.ReadDir(c.opts.CoverDir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return
			}
		} else {
			for _, shard := range shards {
				if shard.Type()&os.ModeType != os.ModeDir {
					continue
				}
				shardName := shard.Name()
				if len(shardName) != 2 || !isLowerHexByte(shardName[0]) || !isLowerHexByte(shardName[1]) {
					continue
				}
				entries, err := os.ReadDir(filepath.Join(c.opts.CoverDir, shardName))
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						hi, _ := fromLowerHex(shardName[0])
						lo, _ := fromLowerHex(shardName[1])
						failedShards[hi<<4|lo] = true
					}
					continue
				}
				for _, ent := range entries {
					if !ent.Type().IsRegular() {
						continue
					}
					digest, ok := strings.CutSuffix(ent.Name(), ".jpg")
					if !ok || len(digest) != 64 || digest[0] != shardName[0] || digest[1] != shardName[1] {
						continue
					}
					sha, ok := parseCoverDigest(digest)
					if !ok {
						continue
					}
					fresh[sha] = scanStartGen
				}
			}
		}
	}
	if afterScan != nil {
		afterScan()
	}
	c.coverMu.Lock()
	for sha, gen := range c.coverExists {
		if failedShards[sha[0]] || gen > scanStartGen {
			fresh[sha] = gen
		}
	}
	for sha, delGen := range c.coverDeleted {
		if delGen > scanStartGen {
			if curGen, ok := fresh[sha]; ok && curGen < delGen {
				delete(fresh, sha)
			}
		}
	}
	clear(c.coverDeleted)
	changed := len(fresh) != len(c.coverExists)
	if !changed {
		for sha := range fresh {
			if _, ok := c.coverExists[sha]; !ok {
				changed = true
				break
			}
		}
	}
	c.coverGen++
	c.coverLastRefreshGen = c.coverGen
	c.coverRefreshActive = false
	c.coverExists = fresh
	if changed {
		c.coverAvailRev.Add(1)
	}
	c.coverMu.Unlock()
	published = true
}

// HasCover reports whether a cover JPEG with the given SHA-256 digest is known
// to exist in the local cover cache directory. It uses an in-memory index
// populated at startup and updated on cover writes, performing zero syscalls
// and zero heap allocations.
func (c *Catalog) HasCover(sha [32]byte) bool {
	if sha == [32]byte{} || c.opts.CoverDir == "" {
		return false
	}
	c.coverMu.RLock()
	_, ok := c.coverExists[sha]
	c.coverMu.RUnlock()
	return ok
}

func (c *Catalog) coverGenSnapshot() uint64 {
	c.coverMu.RLock()
	gen := c.coverGen
	c.coverMu.RUnlock()
	return gen
}

// CoverRevision returns a monotonically increasing counter bumped whenever a
// cover file is newly written, cached, recorded, or removed locally.
func (c *Catalog) CoverRevision() uint64 {
	if c == nil {
		return 0
	}
	return c.coverAvailRev.Load()
}

func (c *Catalog) rememberCover(sha [32]byte) {
	if sha == [32]byte{} || c.opts.CoverDir == "" {
		return
	}
	c.coverMu.Lock()
	if c.coverExists == nil {
		c.coverExists = make(map[[32]byte]uint64)
	}
	c.coverGen++
	c.coverExists[sha] = c.coverGen
	delete(c.coverDeleted, sha)
	c.coverMu.Unlock()
	c.coverAvailRev.Add(1)
}

// rememberCoverFromProbe self-heals coverExists after a successful reader probe
// started at preGen, refusing to resurrect entries evicted after preGen or
// superseded by a completed RefreshCoverCache pass.
func (c *Catalog) rememberCoverFromProbe(sha [32]byte, preGen uint64) {
	if sha == [32]byte{} || c.opts.CoverDir == "" {
		return
	}
	c.coverMu.Lock()
	defer c.coverMu.Unlock()
	if _, exists := c.coverExists[sha]; exists {
		return
	}
	if preGen < c.coverLastRefreshGen {
		return
	}
	if delGen, deleted := c.coverDeleted[sha]; deleted && delGen > preGen {
		return
	}
	if c.coverExists == nil {
		c.coverExists = make(map[[32]byte]uint64)
	}
	c.coverGen++
	c.coverExists[sha] = c.coverGen
	delete(c.coverDeleted, sha)
	c.coverAvailRev.Add(1)
}

func (c *Catalog) forgetCoverIfOlder(sha [32]byte, preGen uint64) {
	if sha == [32]byte{} {
		return
	}
	c.coverMu.Lock()
	if curGen, ok := c.coverExists[sha]; ok && curGen <= preGen {
		delete(c.coverExists, sha)
		c.coverGen++
		if c.coverDeleted == nil {
			c.coverDeleted = make(map[[32]byte]uint64)
		}
		if !c.coverRefreshActive && len(c.coverDeleted) >= 4096 {
			clear(c.coverDeleted)
			c.coverLastRefreshGen = c.coverGen
		}
		c.coverDeleted[sha] = c.coverGen
		c.coverAvailRev.Add(1)
	}
	c.coverMu.Unlock()
}

func isPermanentCoverMiss(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	return strings.Contains(err.Error(), "path escapes from parent")
}

// OpenCoverFile opens a validated cover JPEG strictly inside CoverDir using
// os.OpenRoot, rejecting any symlinked shard directory (relative or absolute,
// in-root or out-of-root) and opening the leaf file with O_NOFOLLOW|O_NONBLOCK
// so symlink and FIFO swaps cannot bypass validation or block.
// On success, the caller owns closing the returned *os.File.
func (c *Catalog) OpenCoverFile(digest string) (*os.File, os.FileInfo, bool) {
	if c.opts.CoverDir == "" {
		return nil, nil, false
	}
	sha, ok := parseCoverDigest(digest)
	if !ok {
		return nil, nil, false
	}
	preGen := c.coverGenSnapshot()
	root, err := os.OpenRoot(c.opts.CoverDir)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return nil, nil, false
	}
	defer func() { _ = root.Close() }()

	shard := digest[:2]
	shardInfo, err := root.Lstat(shard)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return nil, nil, false
	}
	if !shardInfo.IsDir() {
		c.forgetCoverIfOlder(sha, preGen)
		return nil, nil, false
	}
	shardRoot, err := root.OpenRoot(shard)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return nil, nil, false
	}
	defer func() { _ = shardRoot.Close() }()

	openedShardInfo, err := shardRoot.Stat(".")
	if err != nil {
		return nil, nil, false
	}
	if !os.SameFile(shardInfo, openedShardInfo) {
		c.forgetCoverIfOlder(sha, preGen)
		return nil, nil, false
	}
	filename := digest + ".jpg"
	f, err := shardRoot.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return nil, nil, false
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, false
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		c.forgetCoverIfOlder(sha, preGen)
		return nil, nil, false
	}
	lfi, lerr := shardRoot.Lstat(filename)
	if lerr != nil || !lfi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		_ = f.Close()
		if lerr == nil || isPermanentCoverMiss(lerr) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return nil, nil, false
	}
	if !c.HasCover(sha) {
		c.rememberCoverFromProbe(sha, preGen)
	}
	return f, fi, true
}

// OpenCoverImage reads and decodes a locally cached cover image strictly
// inside CoverDir using OpenCoverFile (never invoking ResolveCover or outbound
// HTTP). It rejects files exceeding maxBytes and validates image format and
// dimensions via image.DecodeConfig before calling image.Decode.
func (c *Catalog) OpenCoverImage(digest string, maxBytes int64, maxDim, maxPixels int) (image.Image, error) {
	if c == nil {
		return nil, store.ErrNotFound
	}
	if maxBytes <= 0 || maxDim <= 0 || maxPixels <= 0 {
		return nil, fmt.Errorf("%w: invalid cover image limits", store.ErrInvalid)
	}
	f, fi, ok := c.OpenCoverFile(digest)
	if !ok {
		return nil, store.ErrNotFound
	}
	defer func() { _ = f.Close() }()
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("cover image exceeds %d bytes", maxBytes)
	}
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("cover image exceeds %d bytes", maxBytes)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if format != "jpeg" && format != "png" {
		return nil, fmt.Errorf("unsupported cover image format %q", format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxDim || cfg.Height > maxDim ||
		int64(cfg.Width)*int64(cfg.Height) > int64(maxPixels) {
		return nil, fmt.Errorf("cover image dimensions %dx%d exceed limit", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return img, nil
}

func (c *Catalog) CoverFilePath(digest string) (string, bool) {
	if c.opts.CoverDir == "" {
		return "", false
	}
	sha, ok := parseCoverDigest(digest)
	if !ok {
		return "", false
	}
	preGen := c.coverGenSnapshot()
	dir := filepath.Join(c.opts.CoverDir, digest[:2])
	info, err := os.Lstat(dir)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return "", false
	}
	if !info.IsDir() {
		c.forgetCoverIfOlder(sha, preGen)
		return "", false
	}
	path := filepath.Join(dir, digest+".jpg")
	info, err = os.Lstat(path)
	if err != nil {
		if isPermanentCoverMiss(err) {
			c.forgetCoverIfOlder(sha, preGen)
		}
		return "", false
	}
	if !info.Mode().IsRegular() {
		c.forgetCoverIfOlder(sha, preGen)
		return "", false
	}
	if !c.HasCover(sha) {
		c.rememberCoverFromProbe(sha, preGen)
	}
	return path, true
}

func (c *Catalog) cachedCover(digest [32]byte) (CoverResult, bool) {
	if digest != [32]byte{} {
		hex := hex.EncodeToString(digest[:])
		if path, ok := c.CoverFilePath(hex); ok {
			return CoverResult{FilePath: path, SHA256Hex: hex, ContentType: "image/jpeg"}, true
		}
	}
	return CoverResult{}, false
}

func (c *Catalog) isEditionCoverLocked(ed model.Edition) bool {
	if ed.Flags&model.EditionFlagReference == 0 || ed.WorkID == 0 {
		return false
	}
	var locked bool
	c.st.ViewCatalog(func(cv store.CatalogView) {
		locked = cv.IsWorkCoverLocked(ed.WorkID)
	})
	return locked
}

func (c *Catalog) referenceEdition(workID uint32) (model.Edition, bool) {
	if workID == 0 {
		return model.Edition{}, false
	}
	var refEd model.Edition
	var found bool
	c.st.ViewCatalog(func(cv store.CatalogView) {
		if refID := cv.ReferenceEditionID(workID); refID != 0 {
			refEd, found = cv.GetEdition(refID)
		}
	})
	return refEd, found
}

// LocalCoverResult describes the outcome of local-only cover resolution for an
// edition, without performing any remote HTTP calls or store mutations.
type LocalCoverResult struct {
	CoverResult
	// Inherited is true when FilePath was resolved from a parent work's
	// ReferenceEdition or a legacy sibling rather than the target edition's own
	// CoverSHA256.
	Inherited bool
	// AllowRemote reports whether ResolveCover may attempt remote cover fetching
	// if no local cover file was found.
	AllowRemote bool
	// AllowLegacySiblings reports whether unflagged legacy sibling probing is
	// permitted (unlocked work with no ReferenceEdition).
	AllowLegacySiblings bool
}

// ResolveLocalCover resolves a cover strictly from local disk without making
// any outbound HTTP requests or mutating the store. It is the single source of
// truth for cover-lock, ReferenceEdition inheritance, and legacy sibling rules
// shared by ResolveCover and HTTP local-only cover handlers.
func (c *Catalog) ResolveLocalCover(editionID uint32) (LocalCoverResult, error) {
	ed, ok := c.st.GetEdition(editionID)
	if !ok {
		return LocalCoverResult{}, store.ErrNotFound
	}
	// Own local cached cover always wins first for any edition (reference, delta, or unflagged).
	if result, ok := c.cachedCover(ed.CoverSHA256); ok {
		return LocalCoverResult{CoverResult: result}, nil
	}

	work, _ := c.st.GetWork(ed.WorkID)
	isRef := ed.Flags&model.EditionFlagReference != 0
	isDelta := ed.Flags&model.EditionFlagDelta != 0 && !isRef
	isWorkCoverLocked := work.Flags&model.WorkFlagCoverLocked != 0

	// Locked ReferenceEdition: serve own local cover only; never substitute a
	// sibling, never scrape remote providers, and never mutate the locked edition.
	if isRef && isWorkCoverLocked {
		if ed.CoverSHA256 != [32]byte{} {
			slog.Warn("locked reference cover missing on disk",
				"work_id", ed.WorkID,
				"edition_id", ed.ID,
				"sha256", hex.EncodeToString(ed.CoverSHA256[:]),
			)
		}
		return LocalCoverResult{}, nil
	}

	// Non-reference editions inherit the parent work's ReferenceEdition cover FIRST.
	var hasRef bool
	if !isRef && ed.WorkID != 0 {
		var refEd model.Edition
		refEd, hasRef = c.referenceEdition(ed.WorkID)
		if hasRef && refEd.ID != ed.ID {
			if result, ok := c.cachedCover(refEd.CoverSHA256); ok {
				return LocalCoverResult{CoverResult: result, Inherited: true}, nil
			}
		}
	}

	// Legacy unflagged works (no ReferenceEdition, unlocked): check locally cached
	// sibling covers on the same work before issuing any remote HTTP request.
	allowLegacySiblings := !isRef && !isDelta && !hasRef && !isWorkCoverLocked
	if allowLegacySiblings && ed.WorkID != 0 {
		for _, sibling := range c.st.ListEditions(ed.WorkID) {
			if sibling.ID == ed.ID {
				continue
			}
			if result, ok := c.cachedCover(sibling.CoverSHA256); ok {
				return LocalCoverResult{CoverResult: result, Inherited: true}, nil
			}
		}
	}

	return LocalCoverResult{
		AllowRemote:         !c.DisableRemoteCovers() && !isWorkCoverLocked,
		AllowLegacySiblings: allowLegacySiblings,
	}, nil
}

func (c *Catalog) ResolveCover(ctx context.Context, editionID uint32) (CoverResult, error) {
	local, err := c.ResolveLocalCover(editionID)
	if err != nil {
		return CoverResult{}, err
	}
	if local.FilePath != "" {
		return local.CoverResult, nil
	}

	ed, ok := c.st.GetEdition(editionID)
	if !ok {
		return CoverResult{}, store.ErrNotFound
	}
	work, _ := c.st.GetWork(ed.WorkID)
	fallbackSVG := func(transient bool) CoverResult {
		return CoverResult{
			SVGFallback: RenderFallbackSVG(first(ed.Title, work.Title), work.Authors, work.ID, ed.Format),
			ContentType: "image/svg+xml",
			Transient:   transient,
		}
	}
	if !local.AllowRemote {
		return fallbackSVG(false), nil
	}
	allowLegacySiblings := local.AllowLegacySiblings

	resolveDeadline := time.Now().Add(coverResolveTimeout)
	resolveCtx, cancel := context.WithDeadline(ctx, resolveDeadline)
	defer cancel()
	transient := false
	if result, found, appleTransient, err := c.resolveAppleBooksCover(ctx, resolveCtx, resolveDeadline, ed, work); err != nil {
		return CoverResult{}, err
	} else if found {
		return result, nil
	} else if appleTransient {
		transient = true
	}

	if c.googleBooksEnabled() {
		// If this legacy unflagged edition has no edition-specific cover identifiers,
		// reuse an already-cached sibling cover before issuing a remote Google Books lookup.
		if allowLegacySiblings && ed.OpenLibraryCoverID == 0 && model.ValidISBN(ed.ISBN13) == "" && model.ValidISBN(ed.ISBN10) == "" {
			for _, sibling := range c.st.ListEditions(ed.WorkID) {
				if sibling.ID == ed.ID {
					continue
				}
				if result, ok := c.cachedCover(sibling.CoverSHA256); ok {
					return result, nil
				}
			}
		}
		result, found, gbTransient, err := c.resolveGoogleBooksCover(ctx, resolveCtx, resolveDeadline, ed, work)
		if err != nil {
			return CoverResult{}, err
		}
		if found {
			return result, nil
		}
		if gbTransient {
			transient = true
		}
	}

	var tried []string
	if ed.OpenLibraryCoverID != 0 {
		if resolveCtx.Err() == nil {
			result, found, remTransient, err := c.resolveRemoteCover(ctx, resolveCtx, resolveDeadline, ed, &tried, nil)
			if err != nil {
				return CoverResult{}, err
			}
			if found {
				return result, nil
			}
			if remTransient {
				transient = true
			}
		}
		// Fall back to sibling editions only on legacy unflagged works when this edition's cover ID is missing or invalid.
		if allowLegacySiblings {
			var siblings []model.Edition
			for _, sibling := range c.st.ListEditions(ed.WorkID) {
				if sibling.ID == ed.ID || sibling.Flags&model.EditionFlagReference != 0 {
					continue
				}
				if result, ok := c.cachedCover(sibling.CoverSHA256); ok {
					return result, nil
				}
				if len(coverPaths(sibling)) > 0 {
					siblings = append(siblings, sibling)
				}
			}
			siblingBudget := maxSiblingCoverProbes
			for _, sibling := range siblings {
				if siblingBudget <= 0 || resolveCtx.Err() != nil {
					break
				}
				result, found, remTransient, err := c.resolveRemoteCover(ctx, resolveCtx, resolveDeadline, sibling, &tried, &siblingBudget)
				if err != nil {
					return CoverResult{}, err
				}
				if found {
					return result, nil
				}
				if remTransient {
					transient = true
				}
			}
		}
	} else {
		var siblings []model.Edition
		if allowLegacySiblings {
			for _, sibling := range c.st.ListEditions(ed.WorkID) {
				if sibling.ID == ed.ID || sibling.Flags&model.EditionFlagReference != 0 {
					continue
				}
				if result, ok := c.cachedCover(sibling.CoverSHA256); ok {
					return result, nil
				}
				if len(coverPaths(sibling)) > 0 {
					siblings = append(siblings, sibling)
				}
			}
		}
		if resolveCtx.Err() == nil && len(coverPaths(ed)) > 0 {
			result, found, remTransient, err := c.resolveRemoteCover(ctx, resolveCtx, resolveDeadline, ed, &tried, nil)
			if err != nil {
				return CoverResult{}, err
			}
			if found {
				return result, nil
			}
			if remTransient {
				transient = true
			}
		}
		if allowLegacySiblings {
			siblingBudget := maxSiblingCoverProbes
			for _, sibling := range siblings {
				if siblingBudget <= 0 || resolveCtx.Err() != nil {
					break
				}
				result, found, remTransient, err := c.resolveRemoteCover(ctx, resolveCtx, resolveDeadline, sibling, &tried, &siblingBudget)
				if err != nil {
					return CoverResult{}, err
				}
				if found {
					return result, nil
				}
				if remTransient {
					transient = true
				}
			}
		}
		if resolveCtx.Err() == nil && primaryOLWorkKey(work) != "" {
			coverID, err := c.lazyWorkCoverID(resolveCtx, work)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					return CoverResult{}, err
				}
				transient = true
			} else if coverID > 0 {
				c.persistCoverID(ed.ID, coverID)
				ed.OpenLibraryCoverID = coverID
				if resolveCtx.Err() == nil {
					result, found, remTransient, err := c.resolveRemoteCover(ctx, resolveCtx, resolveDeadline, ed, &tried, nil)
					if err != nil {
						return CoverResult{}, err
					}
					if found {
						return result, nil
					}
					if remTransient {
						transient = true
					}
				}
			}
		}
	}
	if resolveCtx.Err() != nil {
		if ctx.Err() != nil {
			return CoverResult{}, ctx.Err()
		}
		transient = true
	}
	return fallbackSVG(transient), nil
}

func coverPaths(ed model.Edition) []string {
	var paths []string
	add := func(p string) {
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	if ed.OpenLibraryCoverID > 0 {
		add(fmt.Sprintf("/b/id/%d-M.jpg?default=false", ed.OpenLibraryCoverID))
	}
	if isbn := model.ValidISBN(ed.ISBN13); isbn != "" {
		add("/b/isbn/" + isbn + "-M.jpg?default=false")
	}
	if isbn := model.ValidISBN(ed.ISBN10); isbn != "" {
		add("/b/isbn/" + isbn + "-M.jpg?default=false")
	}
	return paths
}

func (c *Catalog) lazyWorkCoverID(ctx context.Context, work model.Work) (uint32, error) {
	lookupWork := work
	if len(lookupWork.MergedOLKeys) == 0 && lookupWork.ID != 0 {
		if stored, ok := c.st.GetWork(lookupWork.ID); ok {
			lookupWork = stored
		}
	}
	workKey := primaryOLWorkKey(lookupWork)
	if workKey == "" {
		return 0, nil
	}
	return c.workCovers.do(ctx, workKey, func(flightCtx context.Context) (uint32, error) {
		if c.opts.OLArchive != nil {
			archWork := lookupWork
			if len(archWork.MergedOLKeys) == 0 {
				if stored, ok := c.lookupWorkByKeyOrAlias(workKey); ok {
					archWork = stored
				}
			}
			if rec, found, err := c.archiveLookupWorkMatch(archWork, archiveRecordHasCover); err == nil && found {
				if coverID := archiveRecordCoverID(rec); coverID != 0 {
					return coverID, nil
				}
			}
		}
		workCtx := flightCtx
		if flightCtx.Value(importLookup{}) == nil {
			var cancel context.CancelFunc
			workCtx, cancel = context.WithTimeout(flightCtx, c.jsonTimeout(flightCtx))
			defer cancel()
		}
		var ol olBook
		err := c.getJSON(workCtx, workKey+".json", &ol)
		if err != nil {
			if workCtx.Err() != nil {
				return 0, workCtx.Err()
			}
			var rw rateWaitError
			if errors.As(err, &rw) {
				return 0, err
			}
			if ttl, record := coverErrorNegTTL(err); record && ttl == coverNegTTLTransient {
				return 0, ErrCoverTransient
			}
			return 0, nil
		}
		return firstCover(ol.Covers), nil
	})
}

func (c *Catalog) persistCoverID(editionID, coverID uint32) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, ok := c.st.GetEdition(editionID)
	if !ok || current.OpenLibraryCoverID != 0 || c.isEditionCoverLocked(current) {
		return
	}
	current.OpenLibraryCoverID = coverID
	_, _ = c.st.PutEdition(current)
}

func (c *Catalog) resolveRemoteCover(
	callerCtx, resolveCtx context.Context,
	resolveDeadline time.Time,
	ed model.Edition,
	tried *[]string,
	probeBudget *int,
) (CoverResult, bool, bool, error) {
	paths := coverPaths(ed)
	if len(paths) == 0 {
		return CoverResult{}, false, false, nil
	}
	transient := false
	for _, path := range paths {
		if resolveCtx.Err() != nil {
			if callerCtx.Err() != nil {
				return CoverResult{}, false, false, callerCtx.Err()
			}
			return CoverResult{}, false, true, nil
		}
		if tried != nil {
			if slices.Contains(*tried, path) {
				continue
			}
			*tried = append(*tried, path)
		}
		if c.isCoverNegative(path) {
			continue
		}
		if probeBudget != nil {
			if *probeBudget <= 0 {
				return CoverResult{}, false, transient, nil
			}
			*probeBudget--
		}
		digest, err := c.covers.do(resolveCtx, path, func(flightCtx context.Context) ([32]byte, error) {
			if !resolveDeadline.IsZero() {
				var cancel context.CancelFunc
				flightCtx, cancel = context.WithDeadline(flightCtx, resolveDeadline)
				defer cancel()
			}
			if current, ok := c.st.GetEdition(ed.ID); ok && slices.Contains(coverPaths(current), path) {
				if _, ok := c.cachedCover(current.CoverSHA256); ok {
					return current.CoverSHA256, nil
				}
			}
			if c.isCoverNegative(path) {
				return [32]byte{}, nil
			}
			digest, err := c.downloadCoverChecked(flightCtx, path)
			if err != nil || digest == ([32]byte{}) {
				return digest, err
			}
			return c.recordCover(ed.ID, path, digest)
		})
		if err != nil {
			if callerCtx.Err() != nil {
				return CoverResult{}, false, false, callerCtx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return CoverResult{}, false, false, err
			}
			if errors.Is(err, ErrCoverTransient) {
				transient = true
				continue
			}
			var rw rateWaitError
			if errors.As(err, &rw) || errors.Is(err, context.DeadlineExceeded) {
				transient = true
				if resolveCtx.Err() != nil || errors.As(err, &rw) {
					return CoverResult{}, false, true, nil
				}
				continue
			}
			return CoverResult{}, false, false, err
		}
		if digest == ([32]byte{}) {
			continue
		}
		// Followers can refer to a different edition with the same upstream cover.
		digest, err = c.recordCover(ed.ID, path, digest)
		result, ok := c.cachedCover(digest)
		return result, ok, false, err
	}
	return CoverResult{}, false, transient, nil
}

func (c *Catalog) recordCover(editionID uint32, path string, digest [32]byte) ([32]byte, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, found := c.st.GetEdition(editionID)
	if found && slices.Contains(coverPaths(current), path) && current.CoverSHA256 != digest {
		if _, cached := c.cachedCover(current.CoverSHA256); cached {
			return current.CoverSHA256, nil
		}
		if c.isEditionCoverLocked(current) {
			return current.CoverSHA256, nil
		}
		current.CoverSHA256 = digest
		_, err := c.st.PutEdition(current)
		if errors.Is(err, store.ErrCoverLocked) {
			if latest, ok := c.st.GetEdition(editionID); ok {
				return latest.CoverSHA256, nil
			}
			return [32]byte{}, nil
		}
		if err == nil {
			c.coverAvailRev.Add(1)
		}
		return digest, err
	}
	return digest, nil
}

func (c *Catalog) recordCoverDigest(editionID uint32, digest [32]byte, force bool) ([32]byte, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, found := c.st.GetEdition(editionID)
	if !found {
		return digest, nil
	}
	if c.isEditionCoverLocked(current) {
		if force {
			return [32]byte{}, store.ErrCoverLocked
		}
		return current.CoverSHA256, nil
	}
	if !force {
		if _, cached := c.cachedCover(current.CoverSHA256); cached {
			return current.CoverSHA256, nil
		}
	}
	if current.CoverSHA256 == digest {
		return digest, nil
	}
	current.CoverSHA256 = digest
	_, err := c.st.PutEdition(current)
	if !force && errors.Is(err, store.ErrCoverLocked) {
		if latest, ok := c.st.GetEdition(editionID); ok {
			return latest.CoverSHA256, nil
		}
		return [32]byte{}, nil
	}
	if err == nil {
		c.coverAvailRev.Add(1)
	}
	return digest, err
}

func (c *Catalog) saveCoverBytes(raw []byte) ([32]byte, bool, error) {
	var zero [32]byte
	encodedBytes, ok, err := encodeCoverJPEG(raw, 360, 82, true)
	if err != nil {
		return zero, false, err
	}
	if !ok {
		return zero, false, nil
	}
	digest := sha256.Sum256(encodedBytes)
	if _, ok := c.cachedCover(digest); ok {
		return digest, true, nil
	}
	hexDigest := hex.EncodeToString(digest[:])
	dir := filepath.Join(c.opts.CoverDir, hexDigest[:2])
	if err := os.MkdirAll(dir, 0755); err != nil {
		return zero, false, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return zero, false, errors.New("invalid cover cache directory")
	}
	if err := writeCover(dir, hexDigest+".jpg", encodedBytes); err != nil {
		return zero, false, err
	}
	c.rememberCover(digest)
	return digest, true, nil
}

func (c *Catalog) downloadCoverChecked(ctx context.Context, path string) ([32]byte, error) {
	var zero [32]byte
	// Wait on the dedicated cover semaphore and cover rate limiter with a
	// shared queue timeout so bursty shelf loads do not burn CoverTimeout or
	// starve behind JSON API calls.
	queueCtx, cancelQueue := context.WithTimeout(ctx, coverQueueTimeout)
	defer cancelQueue()
	release, err := c.acquireCoverSlot(queueCtx)
	if err != nil {
		return zero, err
	}
	defer release()
	raw, err := c.fetchCover(ctx, queueCtx, cancelQueue, path, c.opts.CoverTimeout, maxCover)
	if err != nil {
		ttl, record := coverErrorNegTTL(err)
		if record && ctx.Err() == nil {
			c.rememberCoverNegative(path, ttl)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return zero, err
		}
		var rw rateWaitError
		if errors.As(err, &rw) {
			return zero, err
		}
		if record && ttl == coverNegTTLTransient {
			return zero, ErrCoverTransient
		}
		return zero, nil
	}
	digest, ok, err := c.saveCoverBytes(raw)
	if err != nil {
		return zero, err
	}
	if !ok {
		c.rememberCoverNegative(path, coverNegTTLNotFound)
		return zero, nil
	}
	c.clearCoverNegative(path)
	return digest, nil
}

func writeCover(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".cover-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = f.Chmod(0644)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

// ScaleImage resizes src to width×height using clamped bilinear interpolation
// composited onto an opaque white background. Non-positive target dimensions or
// a nil/empty source image return an empty *image.RGBA.
func ScaleImage(src image.Image, width, height int) *image.RGBA {
	if src == nil || width <= 0 || height <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}
	b := src.Bounds()
	if b.Empty() {
		return image.NewRGBA(image.Rectangle{})
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	ycbcr, isYCbCr := src.(*image.YCbCr)
	rgba, isRGBA := src.(*image.RGBA)
	nrgba, isNRGBA := src.(*image.NRGBA)
	srcW, srcH := b.Dx(), b.Dy()
	maxX, maxY := float64(srcW-1), float64(srcH-1)
	dx, dy := float64(srcW)/float64(width), float64(srcH)/float64(height)
	for y := range height {
		sy := min(max((float64(y)+0.5)*dy-0.5, 0), maxY)
		y0f := math.Floor(sy)
		fy := sy - y0f
		y0 := int(y0f) + b.Min.Y
		y1 := min(y0+1, b.Max.Y-1)
		off := y * dst.Stride
		switch {
		case isYCbCr:
			for x := range width {
				sx := min(max((float64(x)+0.5)*dx-0.5, 0), maxX)
				x0f := math.Floor(sx)
				fx := sx - x0f
				x0 := int(x0f) + b.Min.X
				x1 := min(x0+1, b.Max.X-1)
				r0, g0, b0, a0 := ycbcr.YCbCrAt(x0, y0).RGBA()
				r1, g1, b1, a1 := ycbcr.YCbCrAt(x1, y0).RGBA()
				r2, g2, b2, a2 := ycbcr.YCbCrAt(x0, y1).RGBA()
				r3, g3, b3, a3 := ycbcr.YCbCrAt(x1, y1).RGBA()
				writeBilinearPixel(dst.Pix[off:off+4], r0, g0, b0, a0, r1, g1, b1, a1, r2, g2, b2, a2, r3, g3, b3, a3, fx, fy)
				off += 4
			}
		case isRGBA:
			for x := range width {
				sx := min(max((float64(x)+0.5)*dx-0.5, 0), maxX)
				x0f := math.Floor(sx)
				fx := sx - x0f
				x0 := int(x0f) + b.Min.X
				x1 := min(x0+1, b.Max.X-1)
				r0, g0, b0, a0 := rgba.RGBAAt(x0, y0).RGBA()
				r1, g1, b1, a1 := rgba.RGBAAt(x1, y0).RGBA()
				r2, g2, b2, a2 := rgba.RGBAAt(x0, y1).RGBA()
				r3, g3, b3, a3 := rgba.RGBAAt(x1, y1).RGBA()
				writeBilinearPixel(dst.Pix[off:off+4], r0, g0, b0, a0, r1, g1, b1, a1, r2, g2, b2, a2, r3, g3, b3, a3, fx, fy)
				off += 4
			}
		case isNRGBA:
			for x := range width {
				sx := min(max((float64(x)+0.5)*dx-0.5, 0), maxX)
				x0f := math.Floor(sx)
				fx := sx - x0f
				x0 := int(x0f) + b.Min.X
				x1 := min(x0+1, b.Max.X-1)
				r0, g0, b0, a0 := nrgba.NRGBAAt(x0, y0).RGBA()
				r1, g1, b1, a1 := nrgba.NRGBAAt(x1, y0).RGBA()
				r2, g2, b2, a2 := nrgba.NRGBAAt(x0, y1).RGBA()
				r3, g3, b3, a3 := nrgba.NRGBAAt(x1, y1).RGBA()
				writeBilinearPixel(dst.Pix[off:off+4], r0, g0, b0, a0, r1, g1, b1, a1, r2, g2, b2, a2, r3, g3, b3, a3, fx, fy)
				off += 4
			}
		default:
			for x := range width {
				sx := min(max((float64(x)+0.5)*dx-0.5, 0), maxX)
				x0f := math.Floor(sx)
				fx := sx - x0f
				x0 := int(x0f) + b.Min.X
				x1 := min(x0+1, b.Max.X-1)
				r0, g0, b0, a0 := src.At(x0, y0).RGBA()
				r1, g1, b1, a1 := src.At(x1, y0).RGBA()
				r2, g2, b2, a2 := src.At(x0, y1).RGBA()
				r3, g3, b3, a3 := src.At(x1, y1).RGBA()
				writeBilinearPixel(dst.Pix[off:off+4], r0, g0, b0, a0, r1, g1, b1, a1, r2, g2, b2, a2, r3, g3, b3, a3, fx, fy)
				off += 4
			}
		}
	}
	return dst
}

func blendChannel(c0, c1, c2, c3 uint32, fx, fy float64) uint8 {
	top := float64(c0)*(1-fx) + float64(c1)*fx
	bottom := float64(c2)*(1-fx) + float64(c3)*fx
	v := (top*(1-fy) + bottom*fy) / 257
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func writeBilinearPixel(out []byte, r0, g0, b0, a0, r1, g1, b1, a1, r2, g2, b2, a2, r3, g3, b3, a3 uint32, fx, fy float64) {
	out[0] = blendChannel(r0+65535-a0, r1+65535-a1, r2+65535-a2, r3+65535-a3, fx, fy)
	out[1] = blendChannel(g0+65535-a0, g1+65535-a1, g2+65535-a2, g3+65535-a3, fx, fy)
	out[2] = blendChannel(b0+65535-a0, b1+65535-a1, b2+65535-a2, b3+65535-a3, fx, fy)
	out[3] = 255
}

func scaleCover(src image.Image, width, height int) image.Image {
	return ScaleImage(src, width, height)
}

func RenderFallbackSVG(title string, authors []string, workID uint32, format model.Format) []byte {
	palette := [...]string{"#403d52", "#384a44", "#674650", "#384c60", "#5b4737", "#444c61"}
	bg := palette[((workID*2654435761)>>29)%uint32(len(palette))]
	var out strings.Builder
	fmt.Fprintf(&out, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 360 540" role="img" aria-label="%s"><rect width="360" height="540" fill="%s"/><rect x="17" y="17" width="326" height="506" rx="4" fill="none" stroke="#beab82"/><path d="M36 40v460 M324 40v460 M138 127h84 M138 398h84" fill="none" stroke="#beab82"/><g fill="#fff4db" text-anchor="middle" font-family="Georgia,serif">`, coverText(title, 100), bg)
	lines := coverLines(title)
	for i, line := range lines {
		fmt.Fprintf(&out, `<text x="180" y="%d" font-size="26">%s</text>`, 251+32*i-16*(len(lines)-1), coverText(line, 19))
	}
	fmt.Fprintf(&out, `<text x="180" y="365" font-size="17">%s</text>`, coverText(strings.Join(authors, ", "), 31))
	if format == model.FormatAudiobook {
		out.WriteString(`<text x="180" y="455" font-size="14" letter-spacing="2">AUDIOBOOK</text>`)
	}
	out.WriteString(`</g></svg>`)
	return []byte(out.String())
}

func coverLines(title string) []string {
	const width = 19
	var lines []string
	line := ""
	for _, word := range strings.Fields(title) {
		next := strings.TrimSpace(line + " " + word)
		if line != "" && len([]rune(next)) > width {
			lines = append(lines, line)
			line = word
			if len(lines) == 4 {
				break
			}
		} else {
			line = next
		}
	}
	if len(lines) < 4 && line != "" {
		lines = append(lines, line)
	}
	return lines
}

func coverText(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\ufffe' || r == '\uffff' {
			return ' '
		}
		return r
	}, s)
	runes := []rune(s)
	if len(runes) > maxRunes {
		s = string(runes[:maxRunes-1]) + "…"
	}
	return html.EscapeString(s)
}
