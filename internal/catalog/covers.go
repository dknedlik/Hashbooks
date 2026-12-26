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
	"image/color"
	"image/jpeg"
	_ "image/png" // Register PNG covers with image.Decode.
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/store"
)

const (
	coverQueueTimeout = 20 * time.Second
	previewMaxWidth   = 160
	previewJPEGQual   = 80
)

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
	if c.opts.DisableRemote {
		return nil, errOffline
	}
	key := fmt.Sprintf("preview:%d", coverID)
	data, err := c.previews.do(ctx, key, func(flightCtx context.Context) ([]byte, error) {
		if cached, ok := c.cachedPreview(coverID); ok {
			return cached, nil
		}
		release, err := c.acquireCoverSlot(flightCtx)
		if err != nil {
			return nil, err
		}
		defer release()

		coverCtx, cancel := context.WithTimeout(flightCtx, c.opts.CoverTimeout)
		defer cancel()
		path := fmt.Sprintf("/b/id/%d-S.jpg?default=false", coverID)
		raw, err := c.fetch(coverCtx, c.opts.CoversBaseURL, path, c.opts.CoverTimeout, maxCover)
		if err != nil {
			if coverCtx.Err() != nil {
				return nil, coverCtx.Err()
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
		encoded, ok, err := encodeCoverJPEG(raw, previewMaxWidth, previewJPEGQual)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, store.ErrNotFound
		}
		c.rememberPreview(coverID, encoded)
		return encoded, nil
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (c *Catalog) acquireCoverSlot(ctx context.Context) (func(), error) {
	queueCtx, cancelQueue := context.WithTimeout(ctx, coverQueueTimeout)
	defer cancelQueue()
	select {
	case c.coverSlots <- struct{}{}:
		return func() { <-c.coverSlots }, nil
	case <-queueCtx.Done():
		return nil, queueCtx.Err()
	}
}

func encodeCoverJPEG(raw []byte, maxWidth, quality int) ([]byte, bool, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "jpeg" && format != "png") ||
		cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16_000_000 {
		return nil, false, nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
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
	return out, true
}

// RefreshCoverCache scans CoverDir once and rebuilds the in-memory set of
// existing content-addressed cover files. Only regular, non-symlink
// <CoverDir>/<xx>/<64-lowercase-hex>.jpg files inside non-symlink two-hex-char
// shard directories are indexed.
func (c *Catalog) RefreshCoverCache() {
	found := make(map[[32]byte]struct{})
	if c.opts.CoverDir != "" {
		shards, err := os.ReadDir(c.opts.CoverDir)
		if err == nil {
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
					if !ok || sha == [32]byte{} {
						continue
					}
					found[sha] = struct{}{}
				}
			}
		}
	}
	c.coverMu.Lock()
	c.coverExists = found
	c.coverMu.Unlock()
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

func (c *Catalog) rememberCover(sha [32]byte) {
	if sha == [32]byte{} || c.opts.CoverDir == "" {
		return
	}
	c.coverMu.Lock()
	if c.coverExists == nil {
		c.coverExists = make(map[[32]byte]struct{})
	}
	c.coverExists[sha] = struct{}{}
	c.coverMu.Unlock()
}

func (c *Catalog) forgetCover(sha [32]byte) {
	if sha == [32]byte{} {
		return
	}
	c.coverMu.Lock()
	delete(c.coverExists, sha)
	c.coverMu.Unlock()
}

func (c *Catalog) CoverFilePath(digest string) (string, bool) {
	if c.opts.CoverDir == "" {
		return "", false
	}
	sha, ok := parseCoverDigest(digest)
	if !ok {
		return "", false
	}
	dir := filepath.Join(c.opts.CoverDir, digest[:2])
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		if c.HasCover(sha) {
			c.forgetCover(sha)
		}
		return "", false
	}
	path := filepath.Join(dir, digest+".jpg")
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		if c.HasCover(sha) {
			c.forgetCover(sha)
		}
		return "", false
	}
	if !c.HasCover(sha) {
		c.rememberCover(sha)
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

func (c *Catalog) ResolveCover(ctx context.Context, editionID uint32) (CoverResult, error) {
	ed, ok := c.st.GetEdition(editionID)
	if !ok {
		return CoverResult{}, store.ErrNotFound
	}
	if result, ok := c.cachedCover(ed.CoverSHA256); ok {
		return result, nil
	}
	var siblings []model.Edition
	if ed.CoverSHA256 == [32]byte{} && ed.OpenLibraryCoverID == 0 {
		for _, sibling := range c.st.ListEditions(ed.WorkID) {
			if sibling.ID != ed.ID {
				if result, ok := c.cachedCover(sibling.CoverSHA256); ok {
					return result, nil
				}
				if len(coverPaths(sibling)) > 0 {
					siblings = append(siblings, sibling)
				}
			}
		}
	}
	work, _ := c.st.GetWork(ed.WorkID)
	if !c.opts.DisableRemote {
		for _, candidate := range append(siblings, ed) {
			result, ok, err := c.resolveRemoteCover(ctx, candidate)
			if ok || err != nil {
				return result, err
			}
		}
		if model.NormalizeOLWorkKey(work.Key) != "" && ed.OpenLibraryCoverID == 0 {
			coverID, err := c.lazyWorkCoverID(ctx, work)
			if err != nil {
				return CoverResult{}, err
			}
			if coverID > 0 {
				c.persistCoverID(ed.ID, coverID)
				ed.OpenLibraryCoverID = coverID
				result, ok, err := c.resolveRemoteCover(ctx, ed)
				if ok || err != nil {
					return result, err
				}
			}
		}
	}
	return CoverResult{SVGFallback: RenderFallbackSVG(first(ed.Title, work.Title), work.Authors, work.ID, ed.Format),
		ContentType: "image/svg+xml"}, nil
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
	workKey := model.NormalizeOLWorkKey(work.Key)
	if workKey == "" {
		return 0, nil
	}
	return c.workCovers.do(ctx, workKey, func(flightCtx context.Context) (uint32, error) {
		if c.opts.OLArchive != nil {
			if workNum, ok := olarchive.ParseOLWorkNum(workKey); ok {
				if rec, found, err := c.opts.OLArchive.LookupWork(workNum); err == nil && found {
					if rec.CoverID != 0 {
						return rec.CoverID, nil
					}
					for _, ed := range rec.Editions {
						if ed.CoverID != 0 {
							return ed.CoverID, nil
						}
					}
				}
			}
		}
		var ol olBook
		err := c.getJSON(flightCtx, workKey+".json", &ol)
		if err != nil {
			return 0, flightCtx.Err()
		}
		return firstCover(ol.Covers), nil
	})
}

func (c *Catalog) persistCoverID(editionID, coverID uint32) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, ok := c.st.GetEdition(editionID)
	if !ok || current.OpenLibraryCoverID != 0 {
		return
	}
	current.OpenLibraryCoverID = coverID
	_, _ = c.st.PutEdition(current)
}

func (c *Catalog) resolveRemoteCover(ctx context.Context, ed model.Edition) (CoverResult, bool, error) {
	paths := coverPaths(ed)
	if len(paths) == 0 {
		return CoverResult{}, false, nil
	}
	for _, path := range paths {
		digest, err := c.covers.do(ctx, path, func(flightCtx context.Context) ([32]byte, error) {
			if current, ok := c.st.GetEdition(ed.ID); ok && slices.Contains(coverPaths(current), path) {
				if _, ok := c.cachedCover(current.CoverSHA256); ok {
					return current.CoverSHA256, nil
				}
			}
			digest, err := c.downloadCover(flightCtx, path)
			if err != nil || digest == ([32]byte{}) {
				return digest, err
			}
			return c.recordCover(ed.ID, path, digest)
		})
		if err != nil {
			return CoverResult{}, false, err
		}
		if digest == ([32]byte{}) {
			continue
		}
		// Followers can refer to a different edition with the same upstream cover.
		digest, err = c.recordCover(ed.ID, path, digest)
		result, ok := c.cachedCover(digest)
		return result, ok, err
	}
	return CoverResult{}, false, nil
}

func (c *Catalog) recordCover(editionID uint32, path string, digest [32]byte) ([32]byte, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, found := c.st.GetEdition(editionID)
	if found && slices.Contains(coverPaths(current), path) && current.CoverSHA256 != digest {
		if _, cached := c.cachedCover(current.CoverSHA256); cached {
			return current.CoverSHA256, nil
		}
		current.CoverSHA256 = digest
		_, err := c.st.PutEdition(current)
		return digest, err
	}
	return digest, nil
}

func (c *Catalog) downloadCover(ctx context.Context, path string) ([32]byte, error) {
	var zero [32]byte
	// Wait on the dedicated cover semaphore with a generous queue timeout so
	// bursty shelf loads do not expire before acquiring a download slot.
	release, err := c.acquireCoverSlot(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	coverCtx, cancel := context.WithTimeout(ctx, c.opts.CoverTimeout)
	defer cancel()
	raw, err := c.fetch(coverCtx, c.opts.CoversBaseURL, path, c.opts.CoverTimeout, maxCover)
	if err != nil {
		if coverCtx.Err() != nil {
			return zero, coverCtx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return zero, err
		}
		return zero, nil
	}
	encodedBytes, ok, err := encodeCoverJPEG(raw, 360, 82)
	if err != nil || !ok {
		return zero, err
	}
	digest := sha256.Sum256(encodedBytes)
	if _, ok := c.cachedCover(digest); ok {
		return digest, nil
	}
	hex := hex.EncodeToString(digest[:])
	dir := filepath.Join(c.opts.CoverDir, hex[:2])
	if err := os.MkdirAll(dir, 0755); err != nil {
		return zero, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return zero, errors.New("invalid cover cache directory")
	}
	if err := writeCover(dir, hex+".jpg", encodedBytes); err != nil {
		return zero, err
	}
	c.rememberCover(digest)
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

func scaleCover(src image.Image, width, height int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	b := src.Bounds()
	dx, dy := float64(b.Dx())/float64(width), float64(b.Dy())/float64(height)
	for y := range height {
		sy := (float64(y)+0.5)*dy - 0.5
		y0 := int(sy) + b.Min.Y
		fy := sy - float64(int(sy))
		for x := range width {
			sx := (float64(x)+0.5)*dx - 0.5
			x0 := int(sx) + b.Min.X
			fx := sx - float64(int(sx))
			x1, y1 := min(x0+1, b.Max.X-1), min(y0+1, b.Max.Y-1)
			r0, g0, b0, a0 := src.At(x0, y0).RGBA()
			r1, g1, b1, a1 := src.At(x1, y0).RGBA()
			r2, g2, b2, a2 := src.At(x0, y1).RGBA()
			r3, g3, b3, a3 := src.At(x1, y1).RGBA()
			blend := func(a, b, c, d uint32) uint8 {
				top := float64(a)*(1-fx) + float64(b)*fx
				bottom := float64(c)*(1-fx) + float64(d)*fx
				return uint8((top*(1-fy) + bottom*fy) / 257)
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: blend(r0+65535-a0, r1+65535-a1, r2+65535-a2, r3+65535-a3),
				G: blend(g0+65535-a0, g1+65535-a1, g2+65535-a2, g3+65535-a3),
				B: blend(b0+65535-a0, b1+65535-a1, b2+65535-a2, b3+65535-a3),
				A: 255,
			})
		}
	}
	return dst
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
