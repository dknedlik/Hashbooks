package web

import (
	"bytes"
	"container/list"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

// HashBooks Geometric 5x7 Bitmap Font (v1.0)
//
// Origin & License: Original geometric 5x7 ASCII bitmap glyph table authored
// directly for the HashBooks repository and dedicated to the public domain
// under CC0 1.0 Universal (no third-party font files, no external font bytes).
//
// Format: Printable ASCII range 0x20 (' ') through 0x7E ('~') (95 glyphs).
// Each glyph is represented as 7 rows of 5 bits ([7]uint8), where bit 4 (0x10)
// is the leftmost column and bit 0 (0x01) is the rightmost column.
//
// Fallback policy: Common typographic punctuation (smart quotes, dashes,
// ellipsis, non-breaking space) is normalized to ASCII; any remaining
// unsupported rune renders as the '?' fallback glyph.
//
// Reproducible verification: The glyph table lives directly as Go source below
// with no build-time code generator or binary asset required.

const (
	shareCardWidth         = 1200
	shareCardHeight        = 630
	shareCardRendererVer   = uint16(1)
	shareCardMaxCacheBytes = 16 << 20 // 16 MiB
	shareCardMaxEntries    = 512
	shareCardMaxWaiters    = 64
	shareCardWaitTimeout   = 5 * time.Second

	shareCoverMaxBytes  = 4 << 20 // 4 MiB encoded file cap
	shareCoverMaxDim    = 2048    // max width or height
	shareCoverMaxPixels = 4_000_000

	publicShareCSP = "default-src 'self'; script-src 'none'; style-src 'self'; img-src 'self'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'"
)

var (
	errShareGone = errors.New("share link inactive")
	errShareBusy = errors.New("share card renderer busy")
)

var shareCanvasPool = sync.Pool{
	New: func() any {
		return image.NewRGBA(image.Rect(0, 0, shareCardWidth, shareCardHeight))
	},
}

func getShareCanvas() *image.RGBA {
	return shareCanvasPool.Get().(*image.RGBA)
}

func putShareCanvas(img *image.RGBA) {
	if img == nil || img.Bounds().Dx() != shareCardWidth || img.Bounds().Dy() != shareCardHeight {
		return
	}
	shareCanvasPool.Put(img)
}

// shareFont5x7 holds 95 original geometric 5x7 glyphs for ASCII 0x20..0x7E.
var shareFont5x7 = [95][7]uint8{
	// 0x20 ' '
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	// 0x21 '!'
	{0x04, 0x04, 0x04, 0x04, 0x04, 0x00, 0x04},
	// 0x22 '"'
	{0x0A, 0x0A, 0x0A, 0x00, 0x00, 0x00, 0x00},
	// 0x23 '#'
	{0x0A, 0x1F, 0x0A, 0x0A, 0x1F, 0x0A, 0x00},
	// 0x24 '$'
	{0x04, 0x0F, 0x14, 0x0E, 0x05, 0x1E, 0x04},
	// 0x25 '%'
	{0x18, 0x19, 0x02, 0x04, 0x08, 0x13, 0x03},
	// 0x26 '&'
	{0x0C, 0x12, 0x14, 0x08, 0x15, 0x12, 0x0D},
	// 0x27 '\''
	{0x04, 0x04, 0x08, 0x00, 0x00, 0x00, 0x00},
	// 0x28 '('
	{0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	// 0x29 ')'
	{0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
	// 0x2A '*'
	{0x00, 0x04, 0x15, 0x0E, 0x15, 0x04, 0x00},
	// 0x2B '+'
	{0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00},
	// 0x2C ','
	{0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x08},
	// 0x2D '-'
	{0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00},
	// 0x2E '.'
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C},
	// 0x2F '/'
	{0x01, 0x01, 0x02, 0x04, 0x08, 0x10, 0x10},
	// 0x30 '0'
	{0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	// 0x31 '1'
	{0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	// 0x32 '2'
	{0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F},
	// 0x33 '3'
	{0x1F, 0x01, 0x02, 0x06, 0x01, 0x11, 0x0E},
	// 0x34 '4'
	{0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	// 0x35 '5'
	{0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	// 0x36 '6'
	{0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	// 0x37 '7'
	{0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	// 0x38 '8'
	{0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	// 0x39 '9'
	{0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	// 0x3A ':'
	{0x00, 0x04, 0x04, 0x00, 0x04, 0x04, 0x00},
	// 0x3B ';'
	{0x00, 0x04, 0x04, 0x00, 0x04, 0x04, 0x08},
	// 0x3C '<'
	{0x02, 0x04, 0x08, 0x10, 0x08, 0x04, 0x02},
	// 0x3D '='
	{0x00, 0x00, 0x1F, 0x00, 0x1F, 0x00, 0x00},
	// 0x3E '>'
	{0x08, 0x04, 0x02, 0x01, 0x02, 0x04, 0x08},
	// 0x3F '?' (also fallback glyph for unsupported runes)
	{0x0E, 0x11, 0x01, 0x02, 0x04, 0x00, 0x04},
	// 0x40 '@'
	{0x0E, 0x11, 0x17, 0x15, 0x17, 0x10, 0x0E},
	// 0x41 'A'
	{0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	// 0x42 'B'
	{0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	// 0x43 'C'
	{0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	// 0x44 'D'
	{0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	// 0x45 'E'
	{0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	// 0x46 'F'
	{0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	// 0x47 'G'
	{0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	// 0x48 'H'
	{0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	// 0x49 'I'
	{0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	// 0x4A 'J'
	{0x07, 0x02, 0x02, 0x02, 0x12, 0x12, 0x0C},
	// 0x4B 'K'
	{0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	// 0x4C 'L'
	{0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	// 0x4D 'M'
	{0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	// 0x4E 'N'
	{0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	// 0x4F 'O'
	{0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	// 0x50 'P'
	{0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	// 0x51 'Q'
	{0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	// 0x52 'R'
	{0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	// 0x53 'S'
	{0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	// 0x54 'T'
	{0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	// 0x55 'U'
	{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	// 0x56 'V'
	{0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	// 0x57 'W'
	{0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11},
	// 0x58 'X'
	{0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	// 0x59 'Y'
	{0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	// 0x5A 'Z'
	{0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	// 0x5B '['
	{0x0E, 0x08, 0x08, 0x08, 0x08, 0x08, 0x0E},
	// 0x5C '\\'
	{0x10, 0x10, 0x08, 0x04, 0x02, 0x01, 0x01},
	// 0x5D ']'
	{0x0E, 0x02, 0x02, 0x02, 0x02, 0x02, 0x0E},
	// 0x5E '^'
	{0x04, 0x0A, 0x11, 0x00, 0x00, 0x00, 0x00},
	// 0x5F '_'
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F},
	// 0x60 '`'
	{0x08, 0x04, 0x02, 0x00, 0x00, 0x00, 0x00},
	// 0x61 'a'
	{0x00, 0x00, 0x0E, 0x01, 0x0F, 0x11, 0x0F},
	// 0x62 'b'
	{0x10, 0x10, 0x1E, 0x11, 0x11, 0x11, 0x1E},
	// 0x63 'c'
	{0x00, 0x00, 0x0E, 0x11, 0x10, 0x11, 0x0E},
	// 0x64 'd'
	{0x01, 0x01, 0x0F, 0x11, 0x11, 0x11, 0x0F},
	// 0x65 'e'
	{0x00, 0x00, 0x0E, 0x11, 0x1F, 0x10, 0x0E},
	// 0x66 'f'
	{0x06, 0x08, 0x1C, 0x08, 0x08, 0x08, 0x08},
	// 0x67 'g'
	{0x00, 0x00, 0x0F, 0x11, 0x0F, 0x01, 0x0E},
	// 0x68 'h'
	{0x10, 0x10, 0x1E, 0x11, 0x11, 0x11, 0x11},
	// 0x69 'i'
	{0x04, 0x00, 0x0C, 0x04, 0x04, 0x04, 0x0E},
	// 0x6A 'j'
	{0x02, 0x00, 0x06, 0x02, 0x02, 0x12, 0x0C},
	// 0x6B 'k'
	{0x10, 0x10, 0x12, 0x14, 0x18, 0x14, 0x12},
	// 0x6C 'l'
	{0x0C, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	// 0x6D 'm'
	{0x00, 0x00, 0x1A, 0x15, 0x15, 0x15, 0x11},
	// 0x6E 'n'
	{0x00, 0x00, 0x1E, 0x11, 0x11, 0x11, 0x11},
	// 0x6F 'o'
	{0x00, 0x00, 0x0E, 0x11, 0x11, 0x11, 0x0E},
	// 0x70 'p'
	{0x00, 0x00, 0x1E, 0x11, 0x1E, 0x10, 0x10},
	// 0x71 'q'
	{0x00, 0x00, 0x0F, 0x11, 0x0F, 0x01, 0x01},
	// 0x72 'r'
	{0x00, 0x00, 0x16, 0x19, 0x10, 0x10, 0x10},
	// 0x73 's'
	{0x00, 0x00, 0x0F, 0x10, 0x0E, 0x01, 0x1E},
	// 0x74 't'
	{0x08, 0x08, 0x1E, 0x08, 0x08, 0x09, 0x06},
	// 0x75 'u'
	{0x00, 0x00, 0x11, 0x11, 0x11, 0x13, 0x0D},
	// 0x76 'v'
	{0x00, 0x00, 0x11, 0x11, 0x11, 0x0A, 0x04},
	// 0x77 'w'
	{0x00, 0x00, 0x11, 0x11, 0x15, 0x15, 0x0A},
	// 0x78 'x'
	{0x00, 0x00, 0x11, 0x0A, 0x04, 0x0A, 0x11},
	// 0x79 'y'
	{0x00, 0x00, 0x11, 0x11, 0x0F, 0x01, 0x0E},
	// 0x7A 'z'
	{0x00, 0x00, 0x1F, 0x02, 0x04, 0x08, 0x1F},
	// 0x7B '{'
	{0x02, 0x04, 0x04, 0x08, 0x04, 0x04, 0x02},
	// 0x7C '|'
	{0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	// 0x7D '}'
	{0x08, 0x04, 0x04, 0x02, 0x04, 0x04, 0x08},
	// 0x7E '~'
	{0x00, 0x08, 0x15, 0x02, 0x00, 0x00, 0x00},
}

func normalizeCardText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\u2018', '\u2019', '\u2032':
			b.WriteByte('\'')
		case '\u201C', '\u201D', '\u2033':
			b.WriteByte('"')
		case '\u2013', '\u2014', '\u2212':
			b.WriteByte('-')
		case '\u2026':
			b.WriteString("...")
		case '\u00A0', '\t', '\r', '\n':
			b.WriteByte(' ')
		default:
			if r >= 0x20 && r <= 0x7E {
				b.WriteByte(byte(r))
			} else if r == utf8.RuneError {
				b.WriteByte('?')
			} else {
				b.WriteByte('?')
			}
		}
	}
	return b.String()
}

func glyphForByte(ch byte) [7]uint8 {
	if ch < 0x20 || ch > 0x7E {
		return shareFont5x7['?'-0x20]
	}
	return shareFont5x7[ch-0x20]
}

func drawBitmapText(dst *image.RGBA, x, y, scale int, col color.RGBA, text string) {
	if scale <= 0 || text == "" {
		return
	}
	norm := normalizeCardText(text)
	b := dst.Bounds()
	advance := 6 * scale
	curX := x
	for i := range len(norm) {
		g := glyphForByte(norm[i])
		for row := range 7 {
			bits := g[row]
			if bits == 0 {
				continue
			}
			for colIdx := range 5 {
				if bits&(1<<uint(4-colIdx)) == 0 {
					continue
				}
				px0 := curX + colIdx*scale
				py0 := y + row*scale
				for dy := range scale {
					py := py0 + dy
					if py < b.Min.Y || py >= b.Max.Y {
						continue
					}
					for dx := range scale {
						px := px0 + dx
						if px < b.Min.X || px >= b.Max.X {
							continue
						}
						dst.SetRGBA(px, py, col)
					}
				}
			}
		}
		curX += advance
	}
}

func fitBitmapText(text string, maxChars int) string {
	norm := strings.Join(strings.Fields(normalizeCardText(text)), " ")
	if maxChars <= 0 || len(norm) <= maxChars {
		return norm
	}
	if maxChars <= 3 {
		return norm[:maxChars]
	}
	return strings.TrimSpace(norm[:maxChars-3]) + "..."
}

func wrapBitmapText(text string, maxChars, maxLines int) []string {
	norm := normalizeCardText(text)
	words := strings.Fields(norm)
	if len(words) == 0 || maxChars <= 0 || maxLines <= 0 {
		return nil
	}
	var lines []string
	cur := ""
	for _, w := range words {
		if len(w) > maxChars {
			if cur != "" {
				lines = append(lines, cur)
				cur = ""
				if len(lines) == maxLines {
					break
				}
			}
			lines = append(lines, fitBitmapText(w, maxChars))
			if len(lines) == maxLines {
				break
			}
			continue
		}
		cand := w
		if cur != "" {
			cand = cur + " " + w
		}
		if len(cand) <= maxChars {
			cur = cand
		} else {
			lines = append(lines, cur)
			cur = w
			if len(lines) == maxLines {
				break
			}
		}
	}
	if len(lines) < maxLines && cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func fillRect(dst *image.RGBA, r image.Rectangle, col color.RGBA) {
	r = r.Intersect(dst.Bounds())
	if r.Empty() {
		return
	}
	draw.Draw(dst, r, &image.Uniform{C: col}, image.Point{}, draw.Src)
}

func strokeRect(dst *image.RGBA, r image.Rectangle, thick int, col color.RGBA) {
	if thick <= 0 || r.Empty() {
		return
	}
	fillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+thick), col)
	fillRect(dst, image.Rect(r.Min.X, r.Max.Y-thick, r.Max.X, r.Max.Y), col)
	fillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+thick, r.Max.Y), col)
	fillRect(dst, image.Rect(r.Max.X-thick, r.Min.Y, r.Max.X, r.Max.Y), col)
}

func shareDefaultTitle(proj service.ShareProjection) string {
	if t := strings.TrimSpace(proj.Title); t != "" {
		return t
	}
	switch proj.Kind {
	case model.ShareKindWrapYear:
		return fmt.Sprintf("%d Reading Wrap", proj.Year)
	case model.ShareKindWrapMonth:
		return fmt.Sprintf("%s %d Reading Wrap", time.Month(proj.Month).String(), proj.Year)
	case model.ShareKindFavorites:
		return "Favorite Books"
	default:
		return "Reading Share"
	}
}

func shareKindBadge(proj service.ShareProjection) string {
	switch proj.Kind {
	case model.ShareKindWrapYear:
		return fmt.Sprintf("%d YEAR WRAP", proj.Year)
	case model.ShareKindWrapMonth:
		return fmt.Sprintf("%s %d WRAP", strings.ToUpper(time.Month(proj.Month).String()), proj.Year)
	case model.ShareKindFavorites:
		return "FAVORITE BOOKS"
	default:
		return "HASHBOOKS SHARE"
	}
}

func formatCompactNumber(n uint64) string {
	s := strconv.FormatUint(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func drawFallbackCover(dst *image.RGBA, rect image.Rectangle, book service.ShareBook) {
	palette := [...]color.RGBA{
		{0x40, 0x3D, 0x52, 0xFF},
		{0x38, 0x4A, 0x44, 0xFF},
		{0x67, 0x46, 0x50, 0xFF},
		{0x38, 0x4C, 0x60, 0xFF},
		{0x5B, 0x47, 0x37, 0xFF},
		{0x44, 0x4C, 0x61, 0xFF},
	}
	bg := palette[((book.WorkID*2654435761)>>29)%uint32(len(palette))]
	gold := color.RGBA{0xBE, 0xAB, 0x82, 0xFF}
	cream := color.RGBA{0xFF, 0xF4, 0xDB, 0xFF}

	fillRect(dst, rect, bg)
	strokeRect(dst, rect.Inset(8), 2, gold)

	lines := wrapBitmapText(book.Title, 11, 4)
	ty := rect.Min.Y + 40
	for _, line := range lines {
		drawBitmapText(dst, rect.Min.X+16, ty, 2, cream, line)
		ty += 22
	}
	if len(book.Authors) > 0 {
		author := fitBitmapText(strings.Join(book.Authors, ", "), 14)
		drawBitmapText(dst, rect.Min.X+16, rect.Max.Y-44, 1, gold, author)
	}
}

// composeShareCardJPEG renders a 1200x630 JPEG OpenGraph share card purely in Go.
// Covers are read strictly from the local cover cache via OpenCoverImage and
// decoded sequentially (at most one decoded cover in memory at a time).
func composeShareCardJPEG(cat *catalog.Catalog, proj service.ShareProjection) ([]byte, error) {
	jpg, _, err := composeShareCardJPEGTracked(cat, proj)
	return jpg, err
}

func composeShareCardJPEGTracked(cat *catalog.Catalog, proj service.ShareProjection) ([]byte, [][32]byte, error) {
	canvas := getShareCanvas()
	defer putShareCanvas(canvas)

	bgCol := color.RGBA{0xFA, 0xF8, 0xF4, 0xFF}
	surfaceCol := color.RGBA{0xFF, 0xFF, 0xFF, 0xFF}
	borderCol := color.RGBA{0xE1, 0xDB, 0xD0, 0xFF}
	accentCol := color.RGBA{0x2C, 0x55, 0x30, 0xFF}
	accentSoftCol := color.RGBA{0xE6, 0xEF, 0xE7, 0xFF}
	inkCol := color.RGBA{0x1D, 0x1B, 0x18, 0xFF}
	mutedCol := color.RGBA{0x61, 0x5B, 0x52, 0xFF}
	shadowCol := color.RGBA{0xDD, 0xD6, 0xCA, 0xFF}

	// Background & outer frame.
	fillRect(canvas, image.Rect(0, 0, shareCardWidth, shareCardHeight), bgCol)
	fillRect(canvas, image.Rect(0, 0, shareCardWidth, 14), accentCol)
	strokeRect(canvas, image.Rect(24, 32, shareCardWidth-24, shareCardHeight-24), 2, borderCol)

	// Brand mark & kind badge.
	fillRect(canvas, image.Rect(56, 58, 96, 98), accentCol)
	drawBitmapText(canvas, 66, 65, 4, bgCol, "#")
	drawBitmapText(canvas, 112, 68, 3, inkCol, "HASHBOOKS")

	badge := shareKindBadge(proj)
	badgeW := len(badge)*12 + 32
	fillRect(canvas, image.Rect(56, 118, 56+badgeW, 152), accentSoftCol)
	strokeRect(canvas, image.Rect(56, 118, 56+badgeW, 152), 1, accentCol)
	drawBitmapText(canvas, 72, 128, 2, accentCol, badge)

	// Title & optional owner handle.
	titleLines := wrapBitmapText(shareDefaultTitle(proj), 24, 2)
	titleY := 174
	for _, line := range titleLines {
		drawBitmapText(canvas, 56, titleY, 4, inkCol, line)
		titleY += 38
	}
	if proj.OwnerHandle != "" {
		drawBitmapText(canvas, 56, titleY+6, 2, mutedCol, fitBitmapText("@"+proj.OwnerHandle, 34))
	}

	// Stat pills.
	type statPill struct {
		label string
		value string
	}
	var pills []statPill
	if proj.Kind == model.ShareKindFavorites {
		pills = append(pills, statPill{label: "FAVORITES", value: strconv.Itoa(proj.TotalBooks)})
		if proj.RatedCount > 0 {
			pills = append(pills, statPill{label: "AVG RATING", value: fmt.Sprintf("%.1f / 5", proj.AverageRating)})
		}
	} else {
		pills = append(pills, statPill{label: "FINISHED", value: formatCompactNumber(uint64(proj.BooksFinished))})
		if proj.Pages > 0 {
			pills = append(pills, statPill{label: "PAGES", value: formatCompactNumber(proj.Pages)})
		}
		if proj.AudioMinutes > 0 {
			hours := proj.AudioMinutes / 60
			mins := proj.AudioMinutes % 60
			if hours > 0 {
				pills = append(pills, statPill{label: "AUDIO", value: fmt.Sprintf("%dh %dm", hours, mins)})
			} else {
				pills = append(pills, statPill{label: "AUDIO", value: fmt.Sprintf("%dm", mins)})
			}
		}
		if proj.RatedCount > 0 {
			pills = append(pills, statPill{label: "AVG RATING", value: fmt.Sprintf("%.1f / 5", proj.AverageRating)})
		}
	}

	pillW := 180
	pillH := 82
	pillGap := 16
	startX := 56
	startY := 310
	for i, p := range pills {
		if i >= 4 {
			break
		}
		colIdx := i % 2
		rowIdx := i / 2
		px := startX + colIdx*(pillW+pillGap)
		py := startY + rowIdx*(pillH+pillGap)
		r := image.Rect(px, py, px+pillW, py+pillH)
		fillRect(canvas, r, surfaceCol)
		strokeRect(canvas, r, 2, borderCol)
		drawBitmapText(canvas, px+14, py+14, 2, mutedCol, fitBitmapText(p.label, 12))
		drawBitmapText(canvas, px+14, py+42, 3, accentCol, fitBitmapText(p.value, 9))
	}

	// Footer caption.
	drawBitmapText(canvas, 56, shareCardHeight-64, 2, mutedCol, "QUIET, PRIVATE READING LOG")

	// Cover mosaic on the right half: up to 4 covers (2x2 grid), decoded sequentially.
	coverAreaX := 650
	coverAreaY := 64
	coverW := 220
	coverH := 235
	coverGapX := 28
	coverGapY := 28

	cardBooks := proj.CardBooks
	if len(cardBooks) > service.MaxShareCardCoverBooks {
		cardBooks = cardBooks[:service.MaxShareCardCoverBooks]
	}

	var missingCovers [][32]byte
	for i, book := range cardBooks {
		colIdx := i % 2
		rowIdx := i / 2
		cx := coverAreaX + colIdx*(coverW+coverGapX)
		cy := coverAreaY + rowIdx*(coverH+coverGapY)
		slotRect := image.Rect(cx, cy, cx+coverW, cy+coverH)

		// Subtle offset shadow.
		fillRect(canvas, slotRect.Add(image.Pt(6, 6)), shadowCol)

		drawn := false
		if cat != nil {
			for _, candidate := range [2][32]byte{book.CoverSHA256, book.FallbackCoverSHA256} {
				if candidate == ([32]byte{}) {
					continue
				}
				digestHex := hex.EncodeToString(candidate[:])
				srcImg, err := cat.OpenCoverImage(digestHex, shareCoverMaxBytes, shareCoverMaxDim, shareCoverMaxPixels)
				if err == nil && srcImg != nil {
					scaled := catalog.ScaleImage(srcImg, coverW, coverH)
					if !scaled.Bounds().Empty() {
						draw.Draw(canvas, slotRect, scaled, image.Point{}, draw.Src)
						drawn = true
						break
					}
				} else if errors.Is(err, store.ErrNotFound) {
					missingCovers = append(missingCovers, candidate)
				}
			}
		}
		if !drawn {
			drawFallbackCover(canvas, slotRect, book)
		}
		strokeRect(canvas, slotRect, 2, borderCol)
	}

	if len(cardBooks) == 0 {
		emptyRect := image.Rect(coverAreaX, 190, shareCardWidth-64, 410)
		fillRect(canvas, emptyRect, surfaceCol)
		strokeRect(canvas, emptyRect, 2, borderCol)
		drawBitmapText(canvas, emptyRect.Min.X+36, emptyRect.Min.Y+84, 3, mutedCol, "NO BOOKS YET")
		drawBitmapText(canvas, emptyRect.Min.X+36, emptyRect.Min.Y+124, 2, mutedCol, "FINISH OR FAVORITE BOOKS")
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 85}); err != nil {
		return nil, nil, err
	}
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out, missingCovers, nil
}

// ---------- Share Card LRU Cache + Singleflight + Bounded Concurrency ----------

type shareCardKey struct {
	serverBootID   [16]byte
	tokenHash      [32]byte
	shareRev       uint32
	libraryVersion uint64
	handleRev      uint64
	catalogRev     uint64
	coverRev       uint64
	rendererVer    uint16
}

type shareCardEntry struct {
	key       shareCardKey
	userID    uint32
	linkID    uint32
	tokenHash [32]byte
	data      []byte
}

type shareFlightCall struct {
	done chan struct{}
	data []byte
	err  error
}

type shareCardCache struct {
	maxBytes   int
	maxEntries int
	renderSem  chan struct{}

	mu         sync.Mutex
	entries    map[shareCardKey]*list.Element
	lru        *list.List
	totalBytes int

	flightMu sync.Mutex
	flights  map[shareCardKey]*shareFlightCall
	waiters  int
}

func newShareCardCache() *shareCardCache {
	renderCap := max(2, runtime.NumCPU()/2)
	return &shareCardCache{
		maxBytes:   shareCardMaxCacheBytes,
		maxEntries: shareCardMaxEntries,
		renderSem:  make(chan struct{}, renderCap),
		entries:    make(map[shareCardKey]*list.Element),
		lru:        list.New(),
		flights:    make(map[shareCardKey]*shareFlightCall),
	}
}

func (c *shareCardCache) get(key shareCardKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(elem)
	return elem.Value.(*shareCardEntry).data, true
}

func (c *shareCardCache) put(entry shareCardEntry) {
	if len(entry.data) == 0 || len(entry.data) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, exists := c.entries[entry.key]; exists {
		old := elem.Value.(*shareCardEntry)
		c.totalBytes -= len(old.data)
		*old = entry
		c.totalBytes += len(entry.data)
		c.lru.MoveToFront(elem)
	} else {
		e := entry
		elem := c.lru.PushFront(&e)
		c.entries[entry.key] = elem
		c.totalBytes += len(entry.data)
	}
	for c.totalBytes > c.maxBytes || len(c.entries) > c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*shareCardEntry)
		delete(c.entries, old.key)
		c.totalBytes -= len(old.data)
		c.lru.Remove(back)
	}
}

func (c *shareCardCache) purgeUser(userID uint32) {
	if c == nil || userID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for elem := c.lru.Front(); elem != nil; {
		next := elem.Next()
		e := elem.Value.(*shareCardEntry)
		if e.userID == userID {
			delete(c.entries, e.key)
			c.totalBytes -= len(e.data)
			c.lru.Remove(elem)
		}
		elem = next
	}
}

func (c *shareCardCache) purgeLink(userID, linkID uint32) {
	if c == nil || userID == 0 || linkID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for elem := c.lru.Front(); elem != nil; {
		next := elem.Next()
		e := elem.Value.(*shareCardEntry)
		if e.userID == userID && e.linkID == linkID {
			delete(c.entries, e.key)
			c.totalBytes -= len(e.data)
			c.lru.Remove(elem)
		}
		elem = next
	}
}

func (c *shareCardCache) purgeToken(tokenHash [32]byte) {
	if c == nil || tokenHash == ([32]byte{}) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for elem := c.lru.Front(); elem != nil; {
		next := elem.Next()
		e := elem.Value.(*shareCardEntry)
		if e.tokenHash == tokenHash {
			delete(c.entries, e.key)
			c.totalBytes -= len(e.data)
			c.lru.Remove(elem)
		}
		elem = next
	}
}

func (c *shareCardCache) getOrRender(ctx context.Context, key shareCardKey, render func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, ok := c.get(key); ok {
		return data, nil
	}

	c.flightMu.Lock()
	if call, ok := c.flights[key]; ok {
		if c.waiters >= shareCardMaxWaiters {
			c.flightMu.Unlock()
			return nil, errShareBusy
		}
		c.waiters++
		c.flightMu.Unlock()
		defer func() {
			c.flightMu.Lock()
			c.waiters--
			c.flightMu.Unlock()
		}()
		timer := time.NewTimer(shareCardWaitTimeout)
		defer timer.Stop()
		select {
		case <-call.done:
			return call.data, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errShareBusy
		}
	}
	if c.waiters >= shareCardMaxWaiters {
		c.flightMu.Unlock()
		return nil, errShareBusy
	}
	call := &shareFlightCall{done: make(chan struct{})}
	c.flights[key] = call
	c.waiters++
	c.flightMu.Unlock()

	defer func() {
		c.flightMu.Lock()
		delete(c.flights, key)
		c.waiters--
		c.flightMu.Unlock()
		close(call.done)
	}()

	// Acquire bounded render concurrency slot with bounded wait timeout.
	timer := time.NewTimer(shareCardWaitTimeout)
	select {
	case c.renderSem <- struct{}{}:
		timer.Stop()
	case <-ctx.Done():
		timer.Stop()
		call.err = ctx.Err()
		return nil, call.err
	case <-timer.C:
		call.err = errShareBusy
		return nil, call.err
	}
	defer func() { <-c.renderSem }()

	// Re-check cache after acquiring semaphore in case another render populated it.
	if data, ok := c.get(key); ok {
		call.data = data
		return data, nil
	}

	data, err := render(ctx)
	call.data = data
	call.err = err
	return data, err
}

// ---------- Path Redaction & Canonical Origin Helpers ----------

// RedactSharePath replaces the secret capability token in /s/<token> or
// /s/<token>/... paths with [redacted] so share tokens never leak into logs.
func RedactSharePath(rawPath string) string {
	pathPart, query, hasQuery := strings.Cut(rawPath, "?")
	if !strings.HasPrefix(pathPart, "/s/") || len(pathPart) <= 3 {
		return rawPath
	}
	rest := pathPart[3:]
	var redacted string
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		redacted = "/s/[redacted]" + rest[idx:]
	} else {
		redacted = "/s/[redacted]"
	}
	if hasQuery {
		return redacted + "?" + query
	}
	return redacted
}

func (s *Server) canonicalBaseURL() (string, bool) {
	raw := strings.TrimSpace(s.opts.BaseURL)
	if raw == "" {
		return "", false
	}
	if strings.ContainsAny(raw, " \t\r\n'\"<>") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}
	base := scheme + "://" + u.Host + strings.TrimRight(u.Path, "/")
	return strings.TrimRight(base, "/"), true
}

// ---------- Pre-Routing Always-Strict /s/* Dispatcher ----------

func setPublicShareHeaders(h http.Header) {
	h.Set("Content-Security-Policy", publicShareCSP)
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
}

func (s *Server) servePublicStaticError(w http.ResponseWriter, r *http.Request, status int, p *staticPage) {
	useGzip := r.Method != http.MethodHead && len(p.gz) > 0 && len(r.Header["Accept-Encoding"]) > 0 && acceptsGzip(r)
	body := p.raw
	lenStr := p.lenRawStr
	h := w.Header()
	setPublicShareHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	if useGzip {
		body = p.gz
		lenStr = p.lenGzStr
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", lenStr)
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) servePublicStatic404(w http.ResponseWriter, r *http.Request) {
	s.servePublicStaticError(w, r, http.StatusNotFound, &s.static404[1])
}

func (s *Server) servePublicStatic429(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "1")
	s.servePublicStaticError(w, r, http.StatusTooManyRequests, &s.static429[1])
}

func parsePublicSharePath(urlPath string) (rawToken string, isCard bool, ok bool) {
	if !strings.HasPrefix(urlPath, "/s/") {
		return "", false, false
	}
	rest := strings.TrimPrefix(urlPath, "/s/")
	if rest == "" {
		return "", false, false
	}
	if tok, found := strings.CutSuffix(rest, "/card.jpg"); found {
		if tok == "" || strings.ContainsRune(tok, '/') {
			return "", true, false
		}
		return tok, true, true
	}
	if strings.ContainsRune(rest, '/') {
		return "", false, false
	}
	return rest, false, true
}

// servePublicShare handles all /s and /s/* requests strictly BEFORE cookie
// middleware, general rate limiting, or mux routing. It never reads cookies,
// never performs session lookups, and never emits Vary: Cookie or <script>.
func (s *Server) servePublicShare(w http.ResponseWriter, r *http.Request) {
	setPublicShareHeaders(w.Header())

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	rawToken, isCard, pathOK := parsePublicSharePath(r.URL.Path)

	// Dedicated IP rate limiter for /s/* (tighter burst/rate for card.jpg).
	if !s.opts.DisableRateLimit {
		ip := s.clientIP(r)
		var allowed bool
		if isCard {
			allowed = s.shareCardLimit.allow(ip)
		} else {
			allowed = s.shareLimit.allow(ip)
		}
		if !allowed {
			s.servePublicStatic429(w, r)
			return
		}
	}

	if !pathOK {
		s.servePublicStatic404(w, r)
		return
	}

	target, ok := s.svc.ResolveShareLink(rawToken)
	if !ok {
		s.servePublicStatic404(w, r)
		return
	}

	if isCard {
		s.servePublicShareCard(w, r, rawToken, target)
		return
	}
	s.servePublicSharePage(w, r, rawToken, target)
}

type sharePageBookView struct {
	Title       string
	Authors     string
	Year        string
	Rating      string
	Format      string
	CoverURL    string
	FallbackTag string
}

type sharePageData struct {
	PageTitle      string
	Heading        string
	KindBadge      string
	Description    string
	OwnerHandle    string
	RawToken       string
	CanonicalURL   string
	OGImageURL     string
	CardPath       string
	IsFavorites    bool
	BooksFinished  uint32
	PagesFormatted string
	AudioFormatted string
	AvgRating      string
	RatedCount     uint32
	TotalBooks     int
	Books          []sharePageBookView
}

func formatShareAudioMinutes(mins uint64) string {
	h := mins / 60
	m := mins % 60
	if h > 0 && m > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dm", m)
}

func (s *Server) servePublicSharePage(w http.ResponseWriter, r *http.Request, rawToken string, target service.ShareTarget) {
	proj, _, err := s.svc.BuildShareProjection(target)
	if err != nil {
		s.servePublicStatic404(w, r)
		return
	}
	// Re-verify link is still active after projection build.
	if cur, stillOK := s.svc.ResolveShareLink(rawToken); !stillOK || cur.TokenHash != target.TokenHash || cur.Link.Rev != target.Link.Rev {
		s.servePublicStatic404(w, r)
		return
	}

	heading := shareDefaultTitle(proj)
	var desc string
	if proj.Kind != model.ShareKindFavorites {
		parts := []string{fmt.Sprintf("%d books finished", proj.BooksFinished)}
		if proj.Pages > 0 {
			parts = append(parts, formatCompactNumber(proj.Pages)+" pages")
		}
		if proj.AudioMinutes > 0 {
			parts = append(parts, formatShareAudioMinutes(proj.AudioMinutes))
		}
		desc = strings.Join(parts, " · ")
	} else if proj.TotalBooks == 1 {
		desc = "1 favorite book on HashBooks"
	} else {
		desc = fmt.Sprintf("%d favorite books on HashBooks", proj.TotalBooks)
	}

	var canonicalURL, ogImageURL string
	if base, ok := s.canonicalBaseURL(); ok {
		canonicalURL = base + "/s/" + rawToken
		ogImageURL = base + "/s/" + rawToken + "/card.jpg"
	}

	books := make([]sharePageBookView, 0, len(proj.Books))
	for _, b := range proj.Books {
		var coverURL string
		for _, candidate := range [2][32]byte{b.CoverSHA256, b.FallbackCoverSHA256} {
			if candidate == ([32]byte{}) {
				continue
			}
			hexDigest := hex.EncodeToString(candidate[:])
			if f, _, found := s.cat.OpenCoverFile(hexDigest); found {
				_ = f.Close()
				coverURL = "/covers/" + hexDigest + ".jpg"
				break
			}
		}
		var yr string
		if b.WorkYear != 0 {
			yr = formatYear(b.WorkYear)
		}
		books = append(books, sharePageBookView{
			Title:       b.Title,
			Authors:     strings.Join(b.Authors, ", "),
			Year:        yr,
			Rating:      ratingLabel(b.Rating),
			Format:      formatLabel(b.Format),
			CoverURL:    coverURL,
			FallbackTag: fitBitmapText(b.Title, 28),
		})
	}

	var pagesStr, audioStr, avgStr string
	if proj.Pages > 0 {
		pagesStr = formatCompactNumber(proj.Pages)
	}
	if proj.AudioMinutes > 0 {
		audioStr = formatShareAudioMinutes(proj.AudioMinutes)
	}
	if proj.RatedCount > 0 {
		avgStr = fmt.Sprintf("%.1f", proj.AverageRating)
	}

	data := sharePageData{
		PageTitle:      heading + " — HashBooks",
		Heading:        heading,
		KindBadge:      shareKindBadge(proj),
		Description:    desc,
		OwnerHandle:    proj.OwnerHandle,
		RawToken:       rawToken,
		CanonicalURL:   canonicalURL,
		OGImageURL:     ogImageURL,
		CardPath:       "/s/" + rawToken + "/card.jpg",
		IsFavorites:    proj.Kind == model.ShareKindFavorites,
		BooksFinished:  proj.BooksFinished,
		PagesFormatted: pagesStr,
		AudioFormatted: audioStr,
		AvgRating:      avgStr,
		RatedCount:     proj.RatedCount,
		TotalBooks:     proj.TotalBooks,
		Books:          books,
	}

	t, ok := s.pages["share.html"]
	if !ok {
		http.Error(w, "share template not found", http.StatusInternalServerError)
		return
	}
	buf := getRenderBuf()
	defer putRenderBuf(buf)
	if err := t.ExecuteTemplate(buf, "share", data); err != nil {
		http.Error(w, "share render error", http.StatusInternalServerError)
		return
	}

	withGzip(w, r, func(gw http.ResponseWriter, gr *http.Request) {
		gw.Header().Set("Content-Type", "text/html; charset=utf-8")
		gw.Header().Set("Vary", "Accept-Encoding")
		gw.WriteHeader(http.StatusOK)
		if gr.Method != http.MethodHead {
			_, _ = gw.Write(buf.Bytes())
		}
	})
}

func (s *Server) servePublicShareCard(w http.ResponseWriter, r *http.Request, rawToken string, target service.ShareTarget) {
	libVer := s.st.UserLibraryVersion(target.UserID)
	key := shareCardKey{
		serverBootID:   s.st.ServerBootID(),
		tokenHash:      target.TokenHash,
		shareRev:       target.Link.Rev,
		libraryVersion: libVer,
		handleRev:      s.svc.HandleRevision(),
		catalogRev:     s.st.CatalogRevision(),
		coverRev:       s.cat.CoverRevision(),
		rendererVer:    shareCardRendererVer,
	}

	data, err := s.shareCards.getOrRender(r.Context(), key, func(_ context.Context) ([]byte, error) {
		proj, projLibVer, err := s.svc.BuildShareProjection(target)
		if err != nil {
			if errors.Is(err, service.ErrNotFound) || errors.Is(err, store.ErrNotFound) {
				return nil, errShareGone
			}
			return nil, err
		}
		jpg, missingCovers, err := composeShareCardJPEGTracked(s.cat, proj)
		if err != nil {
			return nil, err
		}
		afterCoverRev := s.cat.CoverRevision()
		// Re-validate active link BEFORE publishing cache entry (defeats stale
		// render reinsertion after revoke, regenerate, expiry, or account erasure).
		cur, stillActive := s.svc.ResolveShareLink(rawToken)
		if !stillActive || cur.TokenHash != target.TokenHash || cur.UserID != target.UserID || cur.Link.Rev != target.Link.Rev {
			s.shareCards.purgeToken(target.TokenHash)
			return nil, errShareGone
		}
		// Refresh coverRev after composeShareCardJPEGTracked so self-healed
		// OpenCoverImage probes do not store the JPEG under a stale coverRev.
		// Skip storing only if one of this card's previously missing covers
		// became available mid-render (or another concurrent mutation occurred).
		coverArrivedMidRender := false
		if afterCoverRev != key.coverRev && s.cat != nil {
			for _, digest := range missingCovers {
				if s.cat.HasCover(digest) {
					coverArrivedMidRender = true
					break
				}
			}
		}
		finalKey := key
		finalKey.libraryVersion = projLibVer
		finalKey.coverRev = afterCoverRev
		if !coverArrivedMidRender &&
			s.st.UserLibraryVersion(target.UserID) == projLibVer &&
			s.svc.HandleRevision() == key.handleRev &&
			s.st.CatalogRevision() == key.catalogRev &&
			s.cat.CoverRevision() == afterCoverRev {
			s.shareCards.put(shareCardEntry{
				key:       finalKey,
				userID:    target.UserID,
				linkID:    target.Link.ID,
				tokenHash: target.TokenHash,
				data:      jpg,
			})
		}
		return jpg, nil
	})
	if err != nil {
		if errors.Is(err, errShareGone) {
			s.servePublicStatic404(w, r)
			return
		}
		if errors.Is(err, errShareBusy) {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	h := w.Header()
	setPublicShareHeaders(h)
	h.Set("Content-Type", "image/jpeg")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// ---------- Authenticated Share Link Management (POST /share) ----------

func shareLinkDisplayLabel(l service.ShareLinkView) string {
	if strings.TrimSpace(l.Title) != "" {
		return l.Title
	}
	switch l.Kind {
	case model.ShareKindWrapYear:
		return fmt.Sprintf("%d Reading Wrap", l.Year)
	case model.ShareKindWrapMonth:
		return fmt.Sprintf("%s %d Reading Wrap", time.Month(l.Month).String(), l.Year)
	case model.ShareKindFavorites:
		return "Favorite Books"
	default:
		return "Share Link"
	}
}

func (s *Server) handleSharePost(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.checkOrigin(r) {
		s.renderError(w, r, http.StatusForbidden, "Cross-site request blocked.")
		return
	}
	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderError(w, r, http.StatusRequestEntityTooLarge, "Request exceeds size limit.")
			return
		}
		s.renderError(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	action := strings.TrimSpace(r.FormValue("action"))
	var csrfAction string
	switch action {
	case "create":
		csrfAction = "share:create"
	case "regenerate":
		csrfAction = "share:regenerate"
	case "revoke":
		csrfAction = "share:revoke"
	default:
		s.renderError(w, r, http.StatusBadRequest, "Invalid share action.")
		return
	}
	if !s.requireCSRF(w, r, sess, csrfAction) {
		return
	}
	switch action {
	case "create":
		baseURL, ok := s.canonicalBaseURL()
		if !ok {
			s.renderError(w, r, http.StatusBadRequest, "Public share links require a configured BaseURL.")
			return
		}
		var kind model.ShareKind
		switch strings.TrimSpace(r.FormValue("kind")) {
		case "wrap_year":
			kind = model.ShareKindWrapYear
		case "wrap_month":
			kind = model.ShareKindWrapMonth
		case "favorites":
			kind = model.ShareKindFavorites
		default:
			s.setFlash(w, "err", "Invalid share kind.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		var year uint16
		var month uint8
		if kind == model.ShareKindWrapYear || kind == model.ShareKindWrapMonth {
			rawYear := strings.TrimSpace(r.FormValue("year"))
			if rawYear == "" {
				year = uint16(s.now().Year())
			} else {
				y, err := strconv.ParseUint(rawYear, 10, 16)
				if err != nil || y == 0 || y > 9999 {
					s.setFlash(w, "err", "Invalid share year.")
					http.Redirect(w, r, "/settings", http.StatusSeeOther)
					return
				}
				year = uint16(y)
			}
		}
		if kind == model.ShareKindWrapMonth {
			rawMonth := strings.TrimSpace(r.FormValue("month"))
			if rawMonth == "" {
				month = uint8(s.now().Month())
			} else {
				m, err := strconv.ParseUint(rawMonth, 10, 8)
				if err != nil || m < 1 || m > 12 {
					s.setFlash(w, "err", "Invalid share month.")
					http.Redirect(w, r, "/settings", http.StatusSeeOther)
					return
				}
				month = uint8(m)
			}
		}
		var expiresAt int64
		if rawDays := strings.TrimSpace(r.FormValue("expires_days")); rawDays != "" && rawDays != "0" {
			days, err := strconv.ParseUint(rawDays, 10, 16)
			if err != nil || days == 0 || days > 3650 {
				s.setFlash(w, "err", "Expiry days must be between 1 and 3650.")
				http.Redirect(w, r, "/settings", http.StatusSeeOther)
				return
			}
			expiresAt = s.now().Add(time.Duration(days) * 24 * time.Hour).Unix()
		}
		showHandle := r.FormValue("show_handle") == "1" || r.FormValue("show_handle") == "on" || r.FormValue("show_handle") == "true"
		link, rawToken, err := s.svc.CreateShareLink(user.ID, service.CreateShareLinkInput{
			Kind:       kind,
			Year:       year,
			Month:      month,
			Title:      r.FormValue("title"),
			ShowHandle: showHandle,
			ExpiresAt:  expiresAt,
		})
		if err != nil {
			s.setFlash(w, "err", "Could not create share link. Check parameters and active link limit.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		s.storeOneTimeShareURL(w, user.ID, shareLinkDisplayLabel(link), baseURL+"/s/"+rawToken)
		http.Redirect(w, r, "/settings", http.StatusSeeOther)

	case "regenerate":
		baseURL, ok := s.canonicalBaseURL()
		if !ok {
			s.renderError(w, r, http.StatusBadRequest, "Public share links require a configured BaseURL.")
			return
		}
		id, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("id")), 10, 32)
		if err != nil || id == 0 {
			s.renderError(w, r, http.StatusBadRequest, "Invalid share link identifier.")
			return
		}
		link, rawToken, err := s.svc.RegenerateShareLink(user.ID, uint32(id))
		if err != nil {
			if errors.Is(err, service.ErrNotFound) {
				s.renderError(w, r, http.StatusNotFound, "Share link not found.")
				return
			}
			s.setFlash(w, "err", "Could not regenerate share link.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		s.shareCards.purgeLink(user.ID, uint32(id))
		s.storeOneTimeShareURL(w, user.ID, shareLinkDisplayLabel(link), baseURL+"/s/"+rawToken)
		http.Redirect(w, r, "/settings", http.StatusSeeOther)

	case "revoke":
		id, err := strconv.ParseUint(strings.TrimSpace(r.FormValue("id")), 10, 32)
		if err != nil || id == 0 {
			s.renderError(w, r, http.StatusBadRequest, "Invalid share link identifier.")
			return
		}
		if err := s.svc.RevokeShareLink(user.ID, uint32(id)); err != nil {
			if errors.Is(err, service.ErrNotFound) {
				s.renderError(w, r, http.StatusNotFound, "Share link not found.")
				return
			}
			s.setFlash(w, "err", "Could not revoke share link.")
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		s.shareCards.purgeLink(user.ID, uint32(id))
		s.setFlash(w, "msg", "Share link revoked.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)

	default:
		s.renderError(w, r, http.StatusBadRequest, "Invalid share action.")
	}
}
