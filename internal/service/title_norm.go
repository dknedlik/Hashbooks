package service

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TitleSeriesRef represents a parsed series name and volume/position number
// extracted from a title without mutating the source string.
type TitleSeriesRef struct {
	Name   string
	Number string
}

// SplitTitleSeries extracts trailing series/volume markers (such as
// "(Dune Chronicles #1)", "(Mistborn, Book 2)", "(Series A #1; Series B #2)",
// or trailing " #3") in strictly linear time without backtracking regexes.
// It preserves all volume numbers as identity evidence and never strips
// edition/imprint noise.
func SplitTitleSeries(title string) (string, []TitleSeriesRef) {
	var refs []TitleSeriesRef
	end := trimRightSpaceOffset(title, len(title))
	firstAlnumEnd := firstAlnumEndOffset(title[:end])
	stripped := false

	for end > 0 && title[end-1] == ')' {
		open := findMatchingOpen(title, end-1, '(', ')')
		if open < 0 || open+1 >= end-1 {
			break
		}
		group := title[open+1 : end-1]
		parsed, ok := parseSeriesGroup(group)
		if !ok || len(parsed) == 0 {
			break
		}
		nextEnd := trimRightSpaceOffset(title, open)
		if firstAlnumEnd < 0 || firstAlnumEnd > nextEnd {
			break
		}
		for i := len(parsed) - 1; i >= 0; i-- {
			refs = append(refs, parsed[i])
		}
		end = nextEnd
		stripped = true
	}

	// Check for a trailing " #N" series number in O(length of number).
	i := end
	for i > 0 {
		c := title[i-1]
		if (c >= '0' && c <= '9') || c == '.' || c == '/' {
			i--
			continue
		}
		break
	}
	if i < end && i >= 2 && title[i-1] == '#' {
		r, _ := utf8.DecodeLastRuneInString(title[:i-1])
		if unicode.IsSpace(r) && isSeriesNumber(title[i:end]) {
			nextEnd := trimRightSpaceOffset(title, i-1)
			if firstAlnumEnd >= 0 && firstAlnumEnd <= nextEnd {
				refs = append(refs, TitleSeriesRef{Number: title[i:end]})
				end = nextEnd
				stripped = true
			}
		}
	}

	slices.Reverse(refs)
	if !stripped {
		return title, nil
	}
	return strings.TrimSpace(title[:end]), refs
}

const (
	maxNoiseGroupBytes  = 256
	maxNoiseGroupTokens = 24
	maxNoiseTokenBytes  = 64
	maxNoiseSegments    = 6
)

// HasEditionNoise reports whether title carries anchored trailing edition or
// imprint noise that StripEditionNoise removes.
func HasEditionNoise(title string) bool {
	return StripEditionNoise(title) != title
}

// StripEditionNoise removes anchored trailing edition/imprint qualifiers
// (such as "(Penguin Classics)", "Barnes & Noble Classics Edition",
// ": 50th Anniversary Edition", or "[Unabridged]") in strictly linear time
// using Unicode-safe byte offsets on the original string.
//
// It never mutates stored titles, never strips trailing series references such
// as "(Dune Chronicles #1)", restricts delimiter and unpunctuated suffix matching
// to top-level boundaries, preserves unmatched parenthesized groups, and guards
// against over-stripping real titles.
func StripEditionNoise(title string) string {
	end := trimRightSpaceOffset(title, len(title))
	if end == 0 {
		return title
	}
	s := title[:end]

	// Single O(n) forward pass: compute meaningful-prefix boundaries, tokens with
	// top-level flags, top-level delimiters, and matched top-level bracket groups.
	firstAlnumEnd := -1
	firstContentEnd := -1
	var toks []spanToken
	var delims []delimSpan
	var groups []bracketGroup
	var parenStack []int
	var bracketStack []int

	inTok := false
	tokStart := 0
	tokTopLevel := true
	prevIsSpace := false

	finishTok := func(pos int) {
		if !inTok {
			return
		}
		toks = append(toks, spanToken{start: tokStart, end: pos, topLevel: tokTopLevel})
		if firstContentEnd < 0 && isContentToken(s[tokStart:pos]) {
			firstContentEnd = pos
		}
		inTok = false
	}

	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if firstAlnumEnd < 0 && (unicode.IsLetter(r) || unicode.IsNumber(r)) {
			firstAlnumEnd = i + size
		}

		if unicode.IsSpace(r) {
			finishTok(i)
			prevIsSpace = true
			i += size
			continue
		}

		if !inTok {
			tokStart = i
			tokTopLevel = len(parenStack) == 0 && len(bracketStack) == 0
			inTok = true
		}

		switch r {
		case '(':
			tokTopLevel = false
			parenStack = append(parenStack, i)
		case ')':
			tokTopLevel = false
			if len(parenStack) > 0 {
				open := parenStack[len(parenStack)-1]
				parenStack = parenStack[:len(parenStack)-1]
				if len(parenStack) == 0 && len(bracketStack) == 0 {
					groups = append(groups, bracketGroup{open: open, close: i, openCh: '('})
				}
			}
		case '[':
			tokTopLevel = false
			bracketStack = append(bracketStack, i)
		case ']':
			tokTopLevel = false
			if len(bracketStack) > 0 {
				open := bracketStack[len(bracketStack)-1]
				bracketStack = bracketStack[:len(bracketStack)-1]
				if len(parenStack) == 0 && len(bracketStack) == 0 {
					groups = append(groups, bracketGroup{open: open, close: i, openCh: '['})
				}
			}
		default:
			if len(parenStack) == 0 && len(bracketStack) == 0 {
				switch r {
				case ':', ',', '|', '\u2014', '\u2013':
					delims = append(delims, delimSpan{start: i, end: i + size, firstTok: len(toks)})
				case '-', '/':
					// Require whitespace before '-' or '/' so hyphenated words like
					// "Tie-in", "Sci-Fi", or "Catch-22" are never split.
					if prevIsSpace {
						delims = append(delims, delimSpan{start: i, end: i + size, firstTok: len(toks)})
					}
				}
			} else {
				tokTopLevel = false
			}
		}

		prevIsSpace = false
		i += size
	}
	finishTok(len(s))

	groupIdx := len(groups) - 1
	delimIdx := len(delims) - 1
	tokIdx := len(toks)
	stripped := false

	for end > 0 {
		for groupIdx >= 0 && groups[groupIdx].close >= end {
			groupIdx--
		}
		for delimIdx >= 0 && delims[delimIdx].end > end {
			delimIdx--
		}
		for tokIdx > 0 && toks[tokIdx-1].start >= end {
			tokIdx--
		}
		if tokIdx > 0 && toks[tokIdx-1].end > end {
			toks[tokIdx-1].end = end
		}

		// Step 1: trailing matched top-level parenthesized (...) or bracketed [...] edition noise.
		if groupIdx >= 0 && groups[groupIdx].close == end-1 {
			g := groups[groupIdx]
			if g.open+1 < g.close {
				inner := title[g.open+1 : g.close]
				// Never strip series tags such as "(Dune Chronicles #1)".
				if g.openCh == '(' {
					if _, isSeries := parseSeriesGroup(inner); isSeries {
						break
					}
				}
				if isEditionNoiseGroup(inner) {
					nextEnd := trimRightSpaceOffset(title, g.open)
					if firstAlnumEnd >= 0 && firstAlnumEnd <= nextEnd {
						end = nextEnd
						stripped = true
						continue
					}
				}
			}
		}

		// Step 2: trailing top-level delimiter-separated edition/imprint suffix
		// (":", " - ", " — ", " – ", ",", " / ", " | ").
		if delimIdx >= 0 {
			d := delims[delimIdx]
			if tokIdx-d.firstTok <= maxNoiseGroupTokens {
				rhsStart := d.end
				rhsFirstTok := d.firstTok
				if d.firstTok < tokIdx {
					if toks[d.firstTok].end <= d.end {
						rhsFirstTok = d.firstTok + 1
						if rhsFirstTok < tokIdx {
							rhsStart = max(rhsStart, toks[rhsFirstTok].start)
						} else {
							rhsStart = end
						}
					} else {
						rhsStart = max(rhsStart, toks[d.firstTok].start)
					}
				}
				rhsTopLevel := true
				for j := rhsFirstTok; j < tokIdx; j++ {
					if !toks[j].topLevel {
						rhsTopLevel = false
						break
					}
				}
				if rhsTopLevel && rhsStart < end && end-rhsStart <= maxNoiseGroupBytes {
					if isEditionNoiseGroup(title[rhsStart:end]) {
						nextEnd := trimRightSpaceOffset(title, d.start)
						if firstAlnumEnd >= 0 && firstAlnumEnd <= nextEnd {
							end = nextEnd
							stripped = true
							continue
						}
					}
				}
			}
		}

		// Step 3: trailing top-level unpunctuated multi-word edition/imprint suffix
		// (e.g. "Pride and Prejudice Barnes & Noble Classics Edition").
		if tokIdx >= 3 {
			maxK := min(7, tokIdx-1)
			for j := 1; j <= maxK; j++ {
				t := toks[tokIdx-j]
				if !t.topLevel || t.end-t.start > maxNoiseTokenBytes {
					maxK = j - 1
					break
				}
			}
			matched := false
			for k := maxK; k >= 2; k-- {
				start := toks[tokIdx-k].start
				if end-start > maxNoiseGroupBytes {
					continue
				}
				if isUnpunctuatedEditionNoiseSuffix(title[start:end]) {
					nextEnd := toks[tokIdx-k-1].end
					if firstContentEnd >= 0 && firstContentEnd <= nextEnd {
						end = nextEnd
						tokIdx -= k
						stripped = true
						matched = true
						break
					}
				}
			}
			if matched {
				continue
			}
		}

		break
	}

	if !stripped {
		return title
	}
	return strings.TrimSpace(title[:end])
}

// NormalizeTitleForCompare returns a lowercased, punctuation-normalized form
// of title after stripping anchored edition noise, suitable for clean
// linear-time title comparison without stripping series markers.
func NormalizeTitleForCompare(title string) string {
	cleaned := StripEditionNoise(title)
	return normalizeCompareText(cleaned)
}

func normalizeCompareText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		switch {
		case r == '&':
			if !lastSpace {
				b.WriteByte(' ')
			}
			b.WriteString("and")
			lastSpace = false
		case r == '\'' || r == '\u2019' || r == '\u2018' || r == '`':
			// Collapse apostrophes so "World's" == "Worlds" and "Collector's" == "Collectors".
			continue
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		default:
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func trimRightSpaceOffset(s string, end int) int {
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return end
}

func findMatchingOpen(s string, closeIdx int, openCh, closeCh byte) int {
	for i := closeIdx - 1; i >= 0; i-- {
		if s[i] == closeCh {
			return -1
		}
		if s[i] == openCh {
			return i
		}
	}
	return -1
}

// firstAlnumEndOffset returns the byte end offset of the first letter or digit
// rune in s, or -1 if s contains no letters or digits.
func firstAlnumEndOffset(s string) int {
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return i + utf8.RuneLen(r)
		}
	}
	return -1
}

// isContentToken reports whether tok normalizes to a non-article content word,
// guarding against stripping titles like "The Illustrated Edition".
func isContentToken(tok string) bool {
	norm := normalizeCompareText(tok)
	switch norm {
	case "", "the", "a", "an":
		return false
	default:
		return true
	}
}

func parseSeriesGroup(group string) ([]TitleSeriesRef, bool) {
	var parts []string
	// Split on ';' and '|', then split multi-series comma lists like "Series A, #1, Series B, #2".
	start := 0
	for i := 0; i <= len(group); i++ {
		if i == len(group) || group[i] == ';' || group[i] == '|' {
			seg := strings.TrimSpace(group[start:i])
			if seg != "" {
				parts = appendSeriesCommaParts(parts, seg)
			}
			start = i + 1
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	refs := make([]TitleSeriesRef, 0, len(parts))
	for _, part := range parts {
		ref, ok := parseSeriesPart(part)
		if !ok {
			return nil, false
		}
		refs = append(refs, ref)
	}
	return refs, true
}

// appendSeriesCommaParts splits "Series A, #1, Series B, #2" into individual
// parts in O(n) while keeping "Series A, #1" intact.
func appendSeriesCommaParts(dst []string, seg string) []string {
	// Only split on commas that immediately follow a "#<num>" token when another '#' appears later.
	if strings.Count(seg, "#") < 2 {
		return append(dst, seg)
	}
	start := 0
	for i := 0; i < len(seg); i++ {
		if seg[i] != '#' {
			continue
		}
		j := i + 1
		for j < len(seg) && seg[j] == ' ' {
			j++
		}
		numStart := j
		for j < len(seg) {
			c := seg[j]
			if (c >= '0' && c <= '9') || c == '.' || c == '/' || c == '-' {
				j++
				continue
			}
			break
		}
		if j > numStart && isSeriesNumber(seg[numStart:j]) {
			k := j
			for k < len(seg) && seg[k] == ' ' {
				k++
			}
			if k < len(seg) && seg[k] == ',' {
				if piece := strings.TrimSpace(seg[start:k]); piece != "" {
					dst = append(dst, piece)
				}
				start = k + 1
				i = k
			}
		}
	}
	if tail := strings.TrimSpace(seg[start:]); tail != "" {
		dst = append(dst, tail)
	}
	return dst
}

func parseSeriesPart(part string) (TitleSeriesRef, bool) {
	part = strings.TrimSpace(part)
	if part == "" {
		return TitleSeriesRef{}, false
	}

	// Form 1: "<series> #<num>" or "<series>, #<num>" or "#<num>".
	if hash := strings.LastIndexByte(part, '#'); hash >= 0 {
		num := strings.TrimSpace(part[hash+1:])
		if isSeriesNumber(num) {
			name := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(part[:hash]), ","))
			return TitleSeriesRef{Name: collapseSpaces(name), Number: num}, true
		}
	}

	// Form 2: "<series>, Book <num>" / "<series> Vol. <num>" / "Book <num>".
	toks := scanWhitespaceTokens(part)
	if len(toks) >= 2 {
		numTok := part[toks[len(toks)-1].start:toks[len(toks)-1].end]
		if isSeriesNumber(numTok) {
			kw := strings.ToLower(part[toks[len(toks)-2].start:toks[len(toks)-2].end])
			kw = strings.TrimRight(kw, ".:")
			switch kw {
			case "book", "vol", "volume", "part", "pt", "no", "number", "bk":
				name := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(part[:toks[len(toks)-2].start]), ","))
				return TitleSeriesRef{Name: collapseSpaces(name), Number: numTok}, true
			}
		}
	}

	return TitleSeriesRef{}, false
}

func isSeriesNumber(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return false
	}
	seenDot := false
	seenSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c == '.':
			if seenDot || i == len(s)-1 || s[i+1] < '0' || s[i+1] > '9' {
				return false
			}
			seenDot = true
		case c == '/' || c == '-':
			if seenSep || i == len(s)-1 || s[i+1] < '0' || s[i+1] > '9' {
				return false
			}
			seenSep = true
			seenDot = false
		default:
			return false
		}
	}
	return true
}

type spanToken struct {
	start    int
	end      int
	topLevel bool
}

type delimSpan struct {
	start    int
	end      int
	firstTok int
}

type bracketGroup struct {
	open   int
	close  int
	openCh byte
}

func scanWhitespaceTokens(s string) []spanToken {
	var toks []spanToken
	inTok := false
	tokStart := 0
	for i, r := range s {
		if unicode.IsSpace(r) {
			if inTok {
				toks = append(toks, spanToken{start: tokStart, end: i})
				inTok = false
			}
		} else if !inTok {
			tokStart = i
			inTok = true
		}
	}
	if inTok {
		toks = append(toks, spanToken{start: tokStart, end: len(s)})
	}
	return toks
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// isEditionNoiseGroup reports whether s (inside parens/brackets or after a
// delimiter) consists solely of recognized edition/imprint noise segments.
func isEditionNoiseGroup(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxNoiseGroupBytes {
		return false
	}
	if isSingleEditionNoisePhrase(s) {
		return true
	}
	// Allow comma/semicolon/pipe/dash-separated compound noise like
	// "Penguin Classics, Unabridged" or "Penguin Classics, 2003".
	var parts [maxNoiseSegments]string
	partCount := 0
	start := 0
	for i := 0; i <= len(s); i++ {
		isSep := i == len(s) || s[i] == ',' || s[i] == ';' || s[i] == '|'
		if !isSep && s[i] == '-' && i > 0 && i+1 < len(s) && s[i-1] == ' ' && s[i+1] == ' ' {
			isSep = true
		}
		if isSep {
			if piece := strings.TrimSpace(s[start:i]); piece != "" {
				if partCount >= maxNoiseSegments {
					return false
				}
				parts[partCount] = piece
				partCount++
			}
			start = i + 1
		}
	}
	if partCount < 2 {
		return false
	}
	hasNoise := false
	for idx := range partCount {
		p := parts[idx]
		if isSingleEditionNoisePhrase(p) {
			hasNoise = true
			continue
		}
		// Permit a trailing 4-digit publication year only when preceded by edition noise
		// (e.g. "(Penguin Classics, 2003)").
		if idx == partCount-1 && hasNoise && isFourDigitYear(p) {
			continue
		}
		return false
	}
	return hasNoise
}

func isFourDigitYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := range 4 {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s[0] == '1' || s[0] == '2'
}

func isSingleEditionNoisePhrase(raw string) bool {
	norm := normalizeNoiseKey(raw)
	if norm == "" {
		return false
	}
	if _, ok := editionNoisePhrases[norm]; ok {
		return true
	}
	return isDynamicEditionPhrase(norm)
}

// isUnpunctuatedEditionNoiseSuffix only matches explicit multi-word imprint or
// edition phrases so unpunctuated single words (like "Unabridged" or "Classics")
// are never stripped from real titles.
func isUnpunctuatedEditionNoiseSuffix(raw string) bool {
	norm := normalizeNoiseKey(raw)
	if norm == "" || !strings.ContainsRune(norm, ' ') {
		return false
	}
	if _, ok := unpunctuatedEditionNoisePhrases[norm]; ok {
		return true
	}
	return isDynamicEditionPhrase(norm)
}

func normalizeNoiseKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		switch {
		case r == '(' || r == ')' || r == '[' || r == ']':
			return ""
		case r == '&':
			if !lastSpace {
				b.WriteByte(' ')
			}
			b.WriteString("and")
			lastSpace = false
		case r == '\'' || r == '\u2019' || r == '\u2018':
			continue
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		default:
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// isDynamicEditionPhrase matches ordinal edition/anniversary patterns such as
// "10th anniversary edition", "50th anniversary", "2nd edition", "25th anniversary deluxe edition".
func isDynamicEditionPhrase(norm string) bool {
	fields := strings.Fields(norm)
	if len(fields) < 2 || len(fields) > 5 {
		return false
	}
	if !isOrdinalToken(fields[0]) {
		return false
	}
	rest := strings.Join(fields[1:], " ")
	switch rest {
	case "edition",
		"ed",
		"anniversary",
		"anniversary edition",
		"anniversary deluxe edition",
		"anniversary illustrated edition",
		"anniversary collector edition",
		"anniversary collectors edition",
		"anniversary special edition",
		"anniversary revised edition",
		"printing":
		return true
	}
	return false
}

func isOrdinalToken(tok string) bool {
	switch tok {
	case "first", "second", "third", "fourth", "fifth",
		"sixth", "seventh", "eighth", "ninth", "tenth",
		"twentieth", "twenty fifth", "fiftieth", "hundredth":
		return true
	}
	if len(tok) < 3 {
		return false
	}
	suf := tok[len(tok)-2:]
	if suf != "st" && suf != "nd" && suf != "rd" && suf != "th" {
		return false
	}
	digits := tok[:len(tok)-2]
	if len(digits) == 0 || len(digits) > 4 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// unpunctuatedEditionNoisePhrases are multi-word explicit imprint and edition
// phrases safe to strip even without a punctuation delimiter.
var unpunctuatedEditionNoisePhrases = map[string]struct{}{
	// Major classics imprints
	"barnes and noble classics":               {},
	"barnes and noble classics edition":       {},
	"barnes and noble classics series":        {},
	"barnes and noble collectible edition":    {},
	"barnes and noble collectible editions":   {},
	"b and n classics":                        {},
	"b and n exclusive edition":               {},
	"penguin classics":                        {},
	"penguin classics edition":                {},
	"penguin classics deluxe edition":         {},
	"penguin modern classics":                 {},
	"penguin english library":                 {},
	"penguin popular classics":                {},
	"penguin clothbound classics":             {},
	"penguin deluxe edition":                  {},
	"penguin twentieth century classics":      {},
	"penguin 20th century classics":           {},
	"oxford worlds classics":                  {},
	"oxford classics":                         {},
	"bantam classics":                         {},
	"bantam classic":                          {},
	"modern library classics":                 {},
	"modern library paperback classics":       {},
	"signet classics":                         {},
	"signet classic":                          {},
	"wordsworth classics":                     {},
	"wordsworth editions":                     {},
	"everymans library":                       {},
	"everymans library classics":              {},
	"everymans library contemporary classics": {},
	"everymans library pocket poets":          {},
	"everyman classics":                       {},
	"everyman paperbacks":                     {},
	"vintage modern classics":                 {},
	"harper perennial":                        {},
	"harper perennial modern classics":        {},
	"harper perennial olive editions":         {},
	"harpercollins classics":                  {},
	"harper classics":                         {},
	"dover thrift edition":                    {},
	"dover thrift editions":                   {},
	"dover evergreen classics":                {},
	"norton critical edition":                 {},
	"norton critical editions":                {},
	"a norton critical edition":               {},
	"nyrb classics":                           {},
	"new york review books classics":          {},
	"loeb classical library":                  {},
	"broadview editions":                      {},
	"broadview literary texts":                {},
	"hackett classics":                        {},
	"picador classic":                         {},
	"picador classics":                        {},
	"picador modern classics":                 {},
	"collins classics":                        {},
	"william collins classics":                {},
	"alma classics":                           {},
	"pushkin collection":                      {},
	"pushkin classics":                        {},
	"macmillan collectors library":            {},
	"puffin classics":                         {},
	"scholastic classics":                     {},
	"sterling unabridged classics":            {},
	"canterbury classics":                     {},
	"chiltern classic":                        {},
	"chiltern classics":                       {},
	"arcturus classics":                       {},
	"flame tree collections":                  {},
	"knickerbocker classics":                  {},
	"signature classics":                      {},
	"warbler classics":                        {},
	"mint editions":                           {},
	"standard ebooks":                         {},
	"tor essentials":                          {},
	"sf masterworks":                          {},
	"s f masterworks":                         {},
	"fantasy masterworks":                     {},
	"gollancz sf masterworks":                 {},

	// Explicit edition qualifiers
	"anniversary edition":             {},
	"centennial edition":              {},
	"centenary edition":               {},
	"commemorative edition":           {},
	"jubilee edition":                 {},
	"revised edition":                 {},
	"revised and updated":             {},
	"revised and updated edition":     {},
	"revised and expanded":            {},
	"revised and expanded edition":    {},
	"updated edition":                 {},
	"expanded edition":                {},
	"new and revised edition":         {},
	"newly revised edition":           {},
	"newly revised and updated":       {},
	"unabridged edition":              {},
	"complete and unabridged":         {},
	"complete and unabridged edition": {},
	"abridged edition":                {},
	"collectors edition":              {},
	"collector edition":               {},
	"royal collectors edition":        {},
	"deluxe edition":                  {},
	"deluxe illustrated edition":      {},
	"special edition":                 {},
	"special illustrated edition":     {},
	"limited edition":                 {},
	"signed edition":                  {},
	"signature edition":               {},
	"gift edition":                    {},
	"exclusive edition":               {},
	"definitive edition":              {},
	"critical edition":                {},
	"annotated edition":               {},
	"illustrated edition":             {},
	"complete edition":                {},
	"classic edition":                 {},
	"classics edition":                {},
	"pocket edition":                  {},
	"library edition":                 {},
	"book club edition":               {},
	"reissue edition":                 {},
	"reprint edition":                 {},
	"export edition":                  {},
	"international edition":           {},
	"uk edition":                      {},
	"us edition":                      {},
	"american edition":                {},
	"british edition":                 {},
	"student edition":                 {},
	"school edition":                  {},
	"study edition":                   {},
	"teachers edition":                {},
	"reading group edition":           {},
	"academic edition":                {},
	"new edition":                     {},
	"authors preferred edition":       {},
	"authors definitive edition":      {},
	"large print edition":             {},
	"large type edition":              {},
	"hardcover edition":               {},
	"paperback edition":               {},
	"trade paperback":                 {},
	"mass market paperback":           {},
	"kindle edition":                  {},
	"ebook edition":                   {},
	"e book edition":                  {},
	"audio edition":                   {},
	"audiobook edition":               {},
	"movie tie in":                    {},
	"movie tie in edition":            {},
	"film tie in":                     {},
	"film tie in edition":             {},
	"tv tie in":                       {},
	"tv tie in edition":               {},
	"media tie in":                    {},
	"media tie in edition":            {},
	"netflix tie in":                  {},
	"netflix tie in edition":          {},
	"motion picture tie in":           {},
	"tie in edition":                  {},
}

// editionNoisePhrases includes all unpunctuated phrases plus single-word or
// bracketed/delimited qualifiers (such as "(Unabridged)", "(Annotated)", "[Large Print]").
var editionNoisePhrases = func() map[string]struct{} {
	m := make(map[string]struct{}, len(unpunctuatedEditionNoisePhrases)+32)
	for k := range unpunctuatedEditionNoisePhrases {
		m[k] = struct{}{}
	}
	for _, extra := range []string{
		"unabridged",
		"abridged",
		"revised",
		"annotated",
		"illustrated",
		"reissue",
		"reprint",
		"large print",
		"large type",
		"hardcover",
		"paperback",
		"mass market",
		"audiobook",
		"audio cd",
		"mp3 cd",
		"board book",
		"bce",
		"tie in",
		"bonus content",
		"with bonus content",
		"modern classics",
		"modern library",
		"the modern library",
		"vintage classics",
		"vintage international",
		"vintage books",
		"vintage contemporaries",
		"library of america",
		"the library of america",
		"folio society",
		"the folio society",
		"b and n exclusive",
		"now a major motion picture",
		"new translation",
		"newly translated",
	} {
		m[extra] = struct{}{}
	}
	return m
}()
