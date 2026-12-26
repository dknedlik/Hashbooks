package web

import (
	"bytes"
	"strconv"
	"sync"

	"hashbooks/internal/model"
)

const (
	svgBufInitCap = 8 << 10
	maxPooledBuf  = 256 << 10
	upperHex      = "0123456789ABCDEF"
)

var (
	ratingText [21]string

	svgBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, svgBufInitCap))
		},
	}
)

func init() {
	for i := range ratingText {
		ratingText[i] = model.Rating(i).String()
	}
}

// formatRating returns the precomputed string for valid ratings 0..20 with zero allocations.
func formatRating(r model.Rating) string {
	if int(r) < len(ratingText) {
		return ratingText[r]
	}
	return r.String()
}

// writeEscapedHTML appends s to b using the exact same byte-for-byte replacements as
// html.EscapeString, with scan-ahead chunk writes and zero allocations on buffered writes.
func writeEscapedHTML(b *bytes.Buffer, s string) {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '&':
			esc = "&amp;"
		case '\'':
			esc = "&#39;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '"':
			esc = "&#34;"
		default:
			continue
		}
		if last < i {
			b.WriteString(s[last:i])
		}
		b.WriteString(esc)
		last = i + 1
	}
	if last < len(s) {
		b.WriteString(s[last:])
	}
}

func isQueryUnescaped(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}

// writeQueryEscaped appends s to b using the exact same byte-for-byte encoding as
// url.QueryEscape, with scan-ahead chunk writes and zero allocations on buffered writes.
func writeQueryEscaped(b *bytes.Buffer, s string) {
	last := 0
	var esc [3]byte
	esc[0] = '%'
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isQueryUnescaped(c) {
			continue
		}
		if last < i {
			b.WriteString(s[last:i])
		}
		if c == ' ' {
			b.WriteByte('+')
		} else {
			esc[1] = upperHex[c>>4]
			esc[2] = upperHex[c&0x0f]
			b.Write(esc[:])
		}
		last = i + 1
	}
	if last < len(s) {
		b.WriteString(s[last:])
	}
}

func writeInt(b *bytes.Buffer, v int64) {
	var tmp [32]byte
	b.Write(strconv.AppendInt(tmp[:0], v, 10))
}

func writeUint(b *bytes.Buffer, v uint64) {
	var tmp [32]byte
	b.Write(strconv.AppendUint(tmp[:0], v, 10))
}

func writeFloat0(b *bytes.Buffer, v float64) {
	var tmp [32]byte
	b.Write(strconv.AppendFloat(tmp[:0], v, 'f', 0, 64))
}

func writeFloat1(b *bytes.Buffer, v float64) {
	var tmp [32]byte
	b.Write(strconv.AppendFloat(tmp[:0], v, 'f', 1, 64))
}

func writeFloat2(b *bytes.Buffer, v float64) {
	var tmp [32]byte
	b.Write(strconv.AppendFloat(tmp[:0], v, 'f', 2, 64))
}

func getSVGBuf() *bytes.Buffer {
	b := svgBufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putSVGBuf(b *bytes.Buffer) {
	if b.Cap() <= maxPooledBuf {
		b.Reset()
		svgBufPool.Put(b)
	}
}
