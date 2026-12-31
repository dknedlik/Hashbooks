package catalog

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
)

func foldRune(r rune) (string, bool) {
	switch r {
	case 'à', 'á', 'â', 'ã', 'ä', 'å', 'ā', 'ă', 'ą', 'ǎ':
		return "a", true
	case 'æ':
		return "ae", true
	case 'ç', 'ć', 'ĉ', 'ċ', 'č':
		return "c", true
	case 'ď', 'đ', 'ð':
		return "d", true
	case 'è', 'é', 'ê', 'ë', 'ē', 'ĕ', 'ė', 'ę', 'ě':
		return "e", true
	case 'ĝ', 'ğ', 'ġ', 'ģ':
		return "g", true
	case 'ĥ', 'ħ':
		return "h", true
	case 'ì', 'í', 'î', 'ï', 'ĩ', 'ī', 'ĭ', 'į', 'ı':
		return "i", true
	case 'ĵ':
		return "j", true
	case 'ķ':
		return "k", true
	case 'ĺ', 'ļ', 'ľ', 'ŀ', 'ł':
		return "l", true
	case 'ñ', 'ń', 'ņ', 'ň':
		return "n", true
	case 'ò', 'ó', 'ô', 'õ', 'ö', 'ø', 'ō', 'ŏ', 'ő', 'ǒ':
		return "o", true
	case 'œ':
		return "oe", true
	case 'ŕ', 'ŗ', 'ř':
		return "r", true
	case 'ś', 'ŝ', 'ş', 'š', 'ș':
		return "s", true
	case 'ß':
		return "ss", true
	case 'ţ', 'ť', 'ŧ', 'ț':
		return "t", true
	case 'ù', 'ú', 'û', 'ü', 'ũ', 'ū', 'ŭ', 'ů', 'ű', 'ų', 'ǔ':
		return "u", true
	case 'ŵ':
		return "w", true
	case 'ý', 'ÿ', 'ŷ':
		return "y", true
	case 'ź', 'ż', 'ž':
		return "z", true
	case 'þ':
		return "th", true
	default:
		return "", false
	}
}

// FoldMatch folds case, diacritics, apostrophes (without inserting spaces),
// and punctuation for deterministic title/author alias indexing and matching.
func FoldMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case '\'', '\u2019', '\u2018', '\u02bc', '`':
			continue
		}
		if rep, ok := foldRune(r); ok {
			b.WriteString(rep)
			lastSpace = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func foldMatch(s string) string { return FoldMatch(s) }

var (
	reAltTitleSep            = regexp.MustCompile(`(?i)(?:[:;,]\s*or(?:,|\s+)|\s+or,)`)
	reDerivativeTitle        = regexp.MustCompile(`(?i)\[\s*adaptation\s*\]|\(\s*adaptation\s*\)|\b(?:adapted by|abridged adaptation|retold by|graphic novel adaptation|sparknotes|cliffsnotes|study guide|summary (?:and|&) analysis)\b`)
	reStrictDerivativeTitle  = regexp.MustCompile(`(?i)\b(?:manga|graphic novels?|comics?|retelling|retold by|study guides?|sparknotes|cliffsnotes|summary (?:and|&) analysis)\b|(?:[:(\[]\s*(?:a\s+)?(?:summary|analysis|adaptation|retelling|abridged)\b)`)
	reStrictDerivativeFormat = regexp.MustCompile(`(?i)\b(?:manga|graphic novels?|comics?)\b`)
	reGenericSubtitleDesc    = regexp.MustCompile(`(?i)\s*(?::|,)\s*(?:a\s+)?(?:novel|memoir|thriller|mystery|story|stories|romance|biography|autobiography|play|poems|poetry|essays|history|guide|chronicle|fable|tale|novella|short\s+stories|graphic\s+novel)\s*$`)
	reOmnibusOrCollMarker    = regexp.MustCompile(`(?i)\b(?:omnibus|box(?:ed)?\s+set|trilogy|tetralogy|anthology|complete\s+(?:works|series|novels|stories|collection|poems|tales)|collected\s+(?:works|stories|poems|essays|novels)|bind-?up|compendium)\b`)
	reVolumeMarker           = regexp.MustCompile(`(?i)(?:\b(?:vol(?:ume)?|book|bk|part|pt|tome|issue)\s*\.?\s*(?:\d+|[ivx]{1,4}|one|two|three|four|five|six|seven|eight|nine|ten)\b|#\s*\d+(?:\.\d+)?)`)
	reDArtagnanDerivative    = regexp.MustCompile(`\b(?:manga|graphic novel|comics?|adaptation|retelling|abridged|study guide|sparknotes|cliffsnotes|summary|analysis)\b`)
)

func hasASCIIFoldPrefix(s, sep string) bool {
	if len(s) < len(sep) {
		return false
	}
	for i := range len(sep) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != sep[i] {
			return false
		}
	}
	return true
}

// MainTitle returns the title segment before ":", ", or ", ", or,", "; or ",
// "; or,", or " or,".
func MainTitle(s string) string {
	s = model.NormalizeWhitespace(s)
	for i := range s {
		if i == 0 {
			continue
		}
		rest := s[i:]
		for _, sep := range []string{":", ", or ", ", or,", "; or ", "; or,", " or,"} {
			if hasASCIIFoldPrefix(rest, sep) {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

func mainTitle(s string) string { return MainTitle(s) }

// CleanSearchTitle strips trailing balanced (...) and [...] qualifiers from a
// title while preserving the original core title if stripping would leave it empty.
func CleanSearchTitle(s string) string {
	orig := model.NormalizeWhitespace(s)
	if orig == "" {
		return ""
	}
	cur := orig
	for len(cur) > 0 {
		last := cur[len(cur)-1]
		var openCh byte
		switch last {
		case ')':
			openCh = '('
		case ']':
			openCh = '['
		default:
			return cur
		}
		depth := 0
		openIdx := -1
		for i := len(cur) - 1; i >= 0; i-- {
			switch cur[i] {
			case last:
				depth++
			case openCh:
				depth--
				if depth == 0 {
					openIdx = i
				}
			}
			if openIdx >= 0 {
				break
			}
		}
		if openIdx <= 0 {
			break
		}
		next := strings.TrimSpace(cur[:openIdx])
		if next == "" {
			break
		}
		cur = next
	}
	return cur
}

func cleanSearchTitle(s string) string { return CleanSearchTitle(s) }

// AlternateTitles extracts alternate titles appearing after separators such as
// ": Or,", ": or ", "; or ", ", or,", or " or,".
func AlternateTitles(s string) []string {
	cleaned := CleanSearchTitle(s)
	if cleaned == "" {
		return nil
	}
	matches := reAltTitleSep.FindAllStringIndex(cleaned, -1)
	if len(matches) == 0 {
		return nil
	}
	mainFold := FoldMatch(MainTitle(cleaned))
	seen := make(map[string]bool, len(matches)+1)
	if mainFold != "" {
		seen[mainFold] = true
	}
	var out []string
	for i, loc := range matches {
		start := loc[1]
		end := len(cleaned)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		part := strings.Trim(cleaned[start:end], " \t\r\n,;:-–—")
		part = CleanSearchTitle(part)
		part = strings.Trim(part, " \t\r\n,;:-–—")
		if part == "" {
			continue
		}
		f := FoldMatch(part)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, part)
	}
	return out
}

func alternateTitles(s string) []string { return AlternateTitles(s) }

// FoldedAlternateTitles returns deduplicated folded alternate titles.
func FoldedAlternateTitles(s string) []string {
	alts := AlternateTitles(s)
	if len(alts) == 0 {
		return nil
	}
	out := make([]string, 0, len(alts))
	for _, alt := range alts {
		if fa := FoldMatch(alt); fa != "" && !slices.Contains(out, fa) {
			out = append(out, fa)
		}
	}
	return out
}

const minLeadingTheResidualRunes = 3

// StripLeadingTheFolded strips a leading "the " from an already-folded string
// only when at least 3 runes remain.
func StripLeadingTheFolded(folded string) (string, bool) {
	rest, ok := strings.CutPrefix(folded, "the ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if utf8.RuneCountInString(rest) < minLeadingTheResidualRunes {
		return "", false
	}
	return rest, true
}

// StripGenericSubtitleDescriptor removes trailing generic literary-form subtitles
// (e.g. ": A Novel", ": A Memoir") when at least 3 folded runes remain, while
// explicitly preserving ": A Graphic Novel" so derivative guards stay intact.
func StripGenericSubtitleDescriptor(title string) (string, bool) {
	s := model.NormalizeWhitespace(title)
	loc := reGenericSubtitleDesc.FindStringIndex(s)
	if loc == nil {
		return s, false
	}
	if strings.Contains(strings.ToLower(s[loc[0]:loc[1]]), "graphic novel") {
		return s, false
	}
	base := strings.TrimSpace(s[:loc[0]])
	if utf8.RuneCountInString(FoldMatch(base)) < 3 {
		return s, false
	}
	return base, true
}

// NormalizeSubtitleLeadingThe removes a leading "the " immediately after ":"
// in a title subtitle when at least 3 folded runes remain in the subtitle.
func NormalizeSubtitleLeadingThe(title string) (string, bool) {
	s := model.NormalizeWhitespace(title)
	main, sub, ok := strings.Cut(s, ":")
	if !ok {
		return s, false
	}
	main = strings.TrimSpace(main)
	sub = strings.TrimSpace(sub)
	if len(sub) > 4 && strings.EqualFold(sub[:4], "the ") {
		rest := strings.TrimSpace(sub[4:])
		if utf8.RuneCountInString(FoldMatch(rest)) >= 3 {
			return main + ": " + rest, true
		}
	}
	return s, false
}

// FoldDeOfCanonical normalizes standalone "de" and "of" particles to "of" in an
// already-folded title when at least two non-particle content tokens remain.
func FoldDeOfCanonical(folded string) (string, bool) {
	fields := strings.Fields(folded)
	if len(fields) < 3 {
		return "", false
	}
	hasParticle := false
	contentTokens := 0
	for i, f := range fields {
		switch f {
		case "de", "of":
			fields[i] = "of"
			hasParticle = true
		case "the", "a", "an", "la", "le", "les", "el", "los", "las":
		default:
			contentTokens++
		}
	}
	if !hasParticle || contentTokens < 2 {
		return "", false
	}
	return strings.Join(fields, " "), true
}

// InlineSubtitleFolded returns the folded subtitle segment after ":" (excluding
// generic literary-form descriptors such as ": A Novel").
func InlineSubtitleFolded(rawTitle string) string {
	s := model.NormalizeWhitespace(rawTitle)
	if stripped, ok := StripGenericSubtitleDescriptor(s); ok {
		s = stripped
	}
	_, sub, ok := strings.Cut(s, ":")
	if !ok {
		return ""
	}
	return FoldMatch(sub)
}

// StripAuthorHonorific removes a single leading honorific title (such as "Sir",
// "Dr.", "Lord", "Lady", "St.") without touching generational suffixes.
func StripAuthorHonorific(author string) string {
	s := model.NormalizeWhitespace(author)
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return s
	}
	firstTok := strings.TrimRight(strings.ToLower(fields[0]), ".")
	switch firstTok {
	case "sir", "dr", "prof", "lord", "lady", "st", "saint", "rev", "reverend",
		"bishop", "father", "fr", "brother", "sister", "gen", "general",
		"capt", "captain", "col", "colonel", "admiral", "dame", "king", "queen", "prince", "princess":
		return strings.Join(fields[1:], " ")
	default:
		return s
	}
}

// AuthorGenerationalSuffix returns generational markers distinguishing parent/child authors.
func AuthorGenerationalSuffix(tokens []string) string {
	for _, tok := range tokens {
		switch tok {
		case "fils", "jr", "sr", "ii", "iii":
			return tok
		}
	}
	return ""
}

func authorGenerationalSuffix(tokens []string) string { return AuthorGenerationalSuffix(tokens) }

func isSingleInitialName(tokens []string) bool {
	return len(tokens) == 2 && utf8.RuneCountInString(tokens[0]) == 1
}

// HasCorroboratingFullAuthor reports whether at least one author has a non-initial full name.
func HasCorroboratingFullAuthor(authors []string) bool {
	for _, a := range authors {
		fa := FoldMatch(a)
		if fa == "" {
			continue
		}
		toks := strings.Fields(fa)
		if len(toks) == 0 || isSingleInitialName(toks) || (len(toks) == 1 && utf8.RuneCountInString(toks[0]) < 2) {
			continue
		}
		return true
	}
	return false
}

func middleTokenCompatible(a, b string) bool {
	if a == b {
		return true
	}
	if utf8.RuneCountInString(a) == 1 {
		return strings.HasPrefix(b, a)
	}
	if utf8.RuneCountInString(b) == 1 {
		return strings.HasPrefix(a, b)
	}
	return false
}

// AuthorPairFullNameMatch checks corroborating full-name author equality while
// rejecting initial-only names and generational suffix mismatches (e.g., Dumas
// vs Dumas fils).
func AuthorPairFullNameMatch(a, b string) bool {
	fa, fb := FoldMatch(a), FoldMatch(b)
	if fa == "" || fb == "" {
		return false
	}
	ta, tb := strings.Fields(fa), strings.Fields(fb)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	if isSingleInitialName(ta) || isSingleInitialName(tb) {
		return false
	}
	if (len(ta) == 1 && utf8.RuneCountInString(ta[0]) < 2) ||
		(len(tb) == 1 && utf8.RuneCountInString(tb[0]) < 2) {
		return false
	}
	if fa == fb {
		return true
	}
	if len(ta) < 2 || len(tb) < 2 ||
		utf8.RuneCountInString(ta[0]) < 2 || utf8.RuneCountInString(tb[0]) < 2 {
		return false
	}
	if AuthorGenerationalSuffix(ta) != AuthorGenerationalSuffix(tb) {
		return false
	}
	short, long := ta, tb
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) >= 2 && slices.Equal(short, long[:len(short)]) {
		return true
	}
	if ta[0] != tb[0] || ta[len(ta)-1] != tb[len(tb)-1] {
		return false
	}
	midA, midB := ta[1:len(ta)-1], tb[1:len(tb)-1]
	if len(midA) == 0 || len(midB) == 0 {
		return true
	}
	if len(midA) != len(midB) {
		shortMid, longMid := midA, midB
		if len(shortMid) > len(longMid) {
			shortMid, longMid = longMid, shortMid
		}
		j := 0
		for _, tok := range longMid {
			if j < len(shortMid) && middleTokenCompatible(shortMid[j], tok) {
				j++
			}
		}
		return j == len(shortMid)
	}
	for i := range midA {
		if !middleTokenCompatible(midA[i], midB[i]) {
			return false
		}
	}
	return true
}

func authorPairFullNameMatch(a, b string) bool { return AuthorPairFullNameMatch(a, b) }

// AuthorsFullNameMatch reports whether any pair of authors satisfies AuthorPairFullNameMatch.
func AuthorsFullNameMatch(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, xa := range a {
		for _, xb := range b {
			if AuthorPairFullNameMatch(xa, xb) {
				return true
			}
		}
	}
	return false
}

// IsDerivativeTitle conservatively detects adaptation, study-guide, and summary titles.
func IsDerivativeTitle(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return reDerivativeTitle.MatchString(s)
}

func isDerivativeTitle(s string) bool { return IsDerivativeTitle(s) }

// IsStrictDerivativeTitle reports whether s indicates a manga, graphic-novel,
// adaptation, retelling, study-guide, summary, or abridged derivative.
func IsStrictDerivativeTitle(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return IsDerivativeTitle(s) || reStrictDerivativeTitle.MatchString(s) || detectAbridgedTitle(s) == model.AbridgedYes
}

// IsStrictDerivativeFormat reports whether a format string indicates a manga,
// graphic-novel, comic, or abridged derivative.
func IsStrictDerivativeFormat(s string) bool {
	s = model.NormalizeWhitespace(s)
	if s == "" {
		return false
	}
	return reStrictDerivativeFormat.MatchString(s) || detectAbridgedMetadata(s) == model.AbridgedYes
}

// HasOmnibusOrVolumeMarker reports whether raw title or format carries omnibus,
// collection, or volume/part numbering signals that must not be stripped away
// during fallback matching.
func HasOmnibusOrVolumeMarker(rawTitle, rawFormat string) bool {
	return reOmnibusOrCollMarker.MatchString(rawTitle) ||
		reOmnibusOrCollMarker.MatchString(rawFormat) ||
		reVolumeMarker.MatchString(rawTitle)
}

// CanonicalISBNPair normalizes any raw ISBN-10/13 string into (isbn13, isbn10, ok).
// For 979-prefixed ISBN-13s, isbn10 is "".
func CanonicalISBNPair(raw string) (isbn13, isbn10 string, ok bool) {
	if n13, valid := model.NormalizeISBN13(raw); valid {
		n10, _ := model.ISBN13To10(n13)
		return n13, n10, true
	}
	if n10, valid := model.NormalizeISBN10(raw); valid {
		n13, _ := model.ISBN10To13(n10)
		return n13, n10, true
	}
	return "", "", false
}

// Explicit D'Artagnan Romances canonical keys and split-key mappings.
const (
	ThreeMusketeersKey    = "/works/OL36861W"
	TwentyYearsAfterKey   = "/works/OL36462W"
	VicomteBragelonneKey  = "/works/OL36738W"
	ManInTheIronMaskKey   = "/works/OL36371W"
	LouiseDeLaValliereKey = "/works/OL36787W"
)

// DArtagnanTitleMapping defines an explicit author/title alias entry for D'Artagnan trilogy volumes.
type DArtagnanTitleMapping struct {
	Author    string
	Title     string
	TargetKey string
	Rule      string
}

// DArtagnanKeyOverride defines an explicit split-work canonical key override.
type DArtagnanKeyOverride struct {
	FromKey string
	ToKey   string
	Rule    string
}

var dArtagnanTitles = []DArtagnanTitleMapping{
	{Author: "alexandre dumas", Title: "the three musketeers", TargetKey: ThreeMusketeersKey, Rule: "dartagnan_three_musketeers"},
	{Author: "alexandre dumas", Title: "les trois mousquetaires", TargetKey: ThreeMusketeersKey, Rule: "dartagnan_three_musketeers"},
	{Author: "alexandre dumas", Title: "twenty years after", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "twenty years after a sequel to the three musketeers", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "vingt ans apres", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "blood royal", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "blood royal or the son of milady", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "blood royal the son of milady", TargetKey: TwentyYearsAfterKey, Rule: "dartagnan_twenty_years_after"},
	{Author: "alexandre dumas", Title: "the vicomte de bragelonne", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte of bragelonne", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte de bragelonne ten years later", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte of bragelonne ten years later", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte de bragelonne or ten years later", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte of bragelonne or ten years later", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte de bragelonne louise de la valliere", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte of bragelonne louise de la valliere", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte de bragelonne the man in the iron mask", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the vicomte of bragelonne the man in the iron mask", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "ten years later", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "le vicomte de bragelonne", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "le vicomte de bragelonne ou dix ans plus tard", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "le vicomte de bragelonne dix ans plus tard", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "louise de la valliere", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "louise de la valliere or the love of bragelonne", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "the man in the iron mask", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
	{Author: "alexandre dumas", Title: "le masque de fer", TargetKey: VicomteBragelonneKey, Rule: "dartagnan_vicomte_bragelonne"},
}

var dArtagnanKeyOverrides = []DArtagnanKeyOverride{
	{FromKey: ManInTheIronMaskKey, ToKey: VicomteBragelonneKey, Rule: "dartagnan_split_key"},
	{FromKey: LouiseDeLaValliereKey, ToKey: VicomteBragelonneKey, Rule: "dartagnan_split_key"},
}

// DArtagnanTitleAliases returns a copy of all explicit D'Artagnan author/title mappings.
func DArtagnanTitleAliases() []DArtagnanTitleMapping {
	return slices.Clone(dArtagnanTitles)
}

// DArtagnanKeyOverrides returns a copy of all explicit split-work canonical overrides.
func DArtagnanKeyOverrides() []DArtagnanKeyOverride {
	return slices.Clone(dArtagnanKeyOverrides)
}

// RecombineDumasAuthorParts rejoins comma-split author names like "Dumas, Alexandre"
// or "Alexandre Dumas, père".
func RecombineDumasAuthorParts(parts []string, sep string) []string {
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		f := FoldMatch(p)
		if f == "" {
			continue
		}
		if len(out) > 0 {
			switch f {
			case "fils", "jr", "pere", "sr":
				out[len(out)-1] += sep + p
				continue
			}
			if FoldMatch(out[len(out)-1]) == "dumas" && slices.Contains(strings.Fields(f), "alexandre") {
				out[len(out)-1] += sep + p
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

// IsAlexandreDumas reports whether raw/parsed authors include Alexandre Dumas
// (excluding Alexandre Dumas fils / jr).
func IsAlexandreDumas(rawAuthors string, parsedAuthors []string) bool {
	var candidates []string
	if strings.TrimSpace(rawAuthors) != "" {
		candidates = RecombineDumasAuthorParts(strings.Split(rawAuthors, ","), " ")
	} else {
		candidates = RecombineDumasAuthorParts(parsedAuthors, " ")
	}
	for _, a := range candidates {
		f := FoldMatch(a)
		if f == "" {
			continue
		}
		toks := strings.Fields(f)
		if slices.Contains(toks, "fils") || slices.Contains(toks, "jr") {
			continue
		}
		if slices.Contains(toks, "alexandre") && slices.Contains(toks, "dumas") {
			return true
		}
	}
	return false
}

// IsDArtagnanExcludedDerivative reports whether raw/cleaned titles, format, or
// abridgement state mark an excluded derivative for D'Artagnan canonical rules.
func IsDArtagnanExcludedDerivative(rawTitle, workTitle, rawFormat string, abridged model.AbridgedState) bool {
	if abridged == model.AbridgedYes {
		return true
	}
	for _, raw := range []string{rawTitle, workTitle, rawFormat} {
		if raw == "" {
			continue
		}
		if IsDerivativeTitle(raw) {
			return true
		}
		if f := FoldMatch(raw); f != "" && reDArtagnanDerivative.MatchString(f) {
			return true
		}
	}
	return false
}

// DArtagnanSplitKeyTarget maps split OL keys to canonical /works/OL36738W.
func DArtagnanSplitKeyTarget(key string) string {
	switch model.NormalizeOLWorkKey(key) {
	case ManInTheIronMaskKey, LouiseDeLaValliereKey:
		return VicomteBragelonneKey
	default:
		return ""
	}
}

// IsDArtagnanCanonicalKey reports whether key is one of the 3 canonical trilogy volumes.
func IsDArtagnanCanonicalKey(key string) bool {
	switch model.NormalizeOLWorkKey(key) {
	case ThreeMusketeersKey, TwentyYearsAfterKey, VicomteBragelonneKey:
		return true
	default:
		return false
	}
}

// DArtagnanTitleCanonicalKey returns the canonical trilogy key for an exact D'Artagnan title.
func DArtagnanTitleCanonicalKey(title string) string {
	folded := FoldMatch(CleanSearchTitle(title))
	for _, m := range dArtagnanTitles {
		if folded == m.Title {
			return m.TargetKey
		}
	}
	return ""
}
