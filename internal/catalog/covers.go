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
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"pagezero/internal/model"
	"pagezero/internal/store"
)

type CoverResult struct {
	FilePath    string
	SHA256Hex   string
	SVGFallback []byte
	ContentType string
}

func (c *Catalog) CoverFilePath(digest string) (string, bool) {
	if len(digest) != 64 || strings.ContainsFunc(digest, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) {
		return "", false
	}
	dir := filepath.Join(c.opts.CoverDir, digest[:2])
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	path := filepath.Join(dir, digest+".jpg")
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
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
				if sibling.OpenLibraryCoverID > 0 {
					siblings = append(siblings, sibling)
				}
			}
		}
	}
	if !c.opts.DisableRemote {
		for _, candidate := range append(siblings, ed) {
			result, ok, err := c.resolveRemoteCover(ctx, candidate)
			if ok || err != nil {
				return result, err
			}
		}
	}
	work, _ := c.st.GetWork(ed.WorkID)
	return CoverResult{SVGFallback: RenderFallbackSVG(first(ed.Title, work.Title), work.Authors, work.ID, ed.Format),
		ContentType: "image/svg+xml"}, nil
}

func coverRequest(ed model.Edition) string {
	if ed.OpenLibraryCoverID > 0 {
		return fmt.Sprintf("/b/id/%d-M.jpg?default=false", ed.OpenLibraryCoverID)
	}
	if isbn := validISBN(ed.ISBN13); isbn != "" {
		return "/b/isbn/" + isbn + "-M.jpg?default=false"
	}
	return ""
}

func (c *Catalog) resolveRemoteCover(ctx context.Context, ed model.Edition) (CoverResult, bool, error) {
	path := coverRequest(ed)
	if path == "" {
		return CoverResult{}, false, nil
	}
	digest, err := c.covers.do(ctx, path, func(flightCtx context.Context) ([32]byte, error) {
		if current, ok := c.st.GetEdition(ed.ID); ok && coverRequest(current) == path {
			if _, ok := c.cachedCover(current.CoverSHA256); ok {
				return current.CoverSHA256, nil
			}
		}
		coverCtx, cancel := context.WithTimeout(flightCtx, c.opts.CoverTimeout)
		defer cancel()
		digest, err := c.downloadCover(coverCtx, path)
		if err != nil || digest == ([32]byte{}) {
			return digest, err
		}
		return c.recordCover(ed.ID, path, digest)
	})
	if err != nil || digest == ([32]byte{}) {
		return CoverResult{}, false, err
	}
	// Followers can refer to a different edition with the same upstream cover.
	digest, err = c.recordCover(ed.ID, path, digest)
	result, ok := c.cachedCover(digest)
	return result, ok, err
}

func (c *Catalog) recordCover(editionID uint32, path string, digest [32]byte) ([32]byte, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	current, found := c.st.GetEdition(editionID)
	if found && coverRequest(current) == path && current.CoverSHA256 != digest {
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
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	raw, err := c.fetch(ctx, c.opts.CoversBaseURL, path, c.opts.CoverTimeout, maxCover)
	if err != nil {
		return zero, ctx.Err()
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "jpeg" && format != "png") ||
		cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16_000_000 {
		return zero, nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return zero, nil
	}
	if cfg.Width > 360 {
		img = scaleCover(img, 360, max(1, cfg.Height*360/cfg.Width))
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 82}); err != nil {
		return zero, err
	}
	digest := sha256.Sum256(encoded.Bytes())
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
	if err := writeCover(dir, hex+".jpg", encoded.Bytes()); err != nil {
		return zero, err
	}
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
