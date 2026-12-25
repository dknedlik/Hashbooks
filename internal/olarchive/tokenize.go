package olarchive

import (
	"unicode"
	"unicode/utf8"
)

func isEastern(r rune) bool {
	return r >= utf8.RuneSelf && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
}

func normalizeRune(r rune) rune {
	r = unicode.ToLower(r)
	switch r {
	case 'ā', 'á', 'à', 'â', 'ä', 'ã', 'å':
		return 'a'
	case 'أ', 'إ', 'آ', 'ٱ':
		return 'ا'
	case 'ē', 'é', 'è', 'ê', 'ë':
		return 'e'
	case 'ī', 'í', 'ì', 'î', 'ï', 'ı':
		return 'i'
	case 'ō', 'ó', 'ò', 'ô', 'ö', 'õ', 'ø':
		return 'o'
	case 'ū', 'ú', 'ù', 'û', 'ü':
		return 'u'
	case 'ñ', 'ň':
		return 'n'
	case 'ç', 'č', 'ć':
		return 'c'
	case 'ý', 'ÿ':
		return 'y'
	case 'ł':
		return 'l'
	case 'đ', 'ð', 'ď':
		return 'd'
	case 'š', 'ş':
		return 's'
	case 'ž':
		return 'z'
	case 'ř':
		return 'r'
	case 'ť':
		return 't'
	case 'ğ':
		return 'g'
	case 'ى', 'ئ':
		return 'ي'
	case 'ة':
		return 'ه'
	case 'ؤ':
		return 'و'
	}
	return r
}

// normalizeText folds ASCII case, strips combining marks, folds common Latin/Arabic
// diacritics, and splits CJK/Thai runs from Latin/numeric tokens.
func normalizeText(dst []byte, s string) []byte {
	dst = dst[:0]
	var previous byte
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++
			switch {
			case c >= 'A' && c <= 'Z':
				c += 'a' - 'A'
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			case c == '\'':
				if previous == 'e' {
					previous = 0
				}
				continue
			default:
				previous = 0
				continue
			}
			if previous != 'w' && len(dst) != 0 {
				dst = append(dst, ' ')
			}
			dst = append(dst, c)
			previous = 'w'
			continue
		}

		r, width := utf8.DecodeRuneInString(s[i:])
		i += width
		switch {
		case r == 'ـ', unicode.Is(unicode.Mn, r):
			continue
		case r == '’', r == 'ʼ':
			if previous == 'e' {
				previous = 0
			}
			continue
		}
		r = normalizeRune(r)
		var kind byte
		switch {
		case isEastern(r):
			kind = 'e'
		case unicode.IsLetter(r), unicode.IsDigit(r):
			kind = 'w'
		}
		if kind != 0 {
			if previous != kind && len(dst) != 0 {
				dst = append(dst, ' ')
			}
			switch r {
			case 'ß':
				dst = append(dst, "ss"...)
			case 'æ':
				dst = append(dst, "ae"...)
			case 'œ':
				dst = append(dst, "oe"...)
			case 'þ':
				dst = append(dst, "th"...)
			default:
				dst = utf8.AppendRune(dst, r)
			}
		}
		previous = kind
	}
	return dst
}

// eachTokenSpan yields [start, end) byte offsets of normalized whitespace-separated
// tokens, using bigrams for CJK/Thai runs.
func eachTokenSpan(phrase []byte, yield func(start, end int)) {
	pos := 0
	for pos < len(phrase) {
		start := pos
		for pos < len(phrase) && phrase[pos] != ' ' {
			pos++
		}
		end := pos
		if pos < len(phrase) {
			pos++
		}
		if start == end {
			continue
		}
		if phrase[start] < utf8.RuneSelf {
			if end-start <= MaxTermLen {
				yield(start, end)
			}
			continue
		}
		r, width := utf8.DecodeRune(phrase[start:end])
		if !isEastern(r) || width == end-start {
			if end-start <= MaxTermLen {
				yield(start, end)
			}
			continue
		}
		for s, m := start, start+width; m < end; {
			_, w := utf8.DecodeRune(phrase[m:end])
			if m+w-s <= MaxTermLen {
				yield(s, m+w)
			}
			s, m = m, m+w
		}
	}
}

// eachToken emits normalized whitespace-separated tokens, using bigrams for CJK/Thai runs.
func eachToken(phrase []byte, yield func([]byte)) {
	eachTokenSpan(phrase, func(start, end int) {
		yield(phrase[start:end])
	})
}
