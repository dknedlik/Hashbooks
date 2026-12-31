package service

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// DisplayTitle returns the preferred display title for a work given its
// selected edition.
//
// For non-Latin work titles, it translates via an English or Latin-script
// edition title with edition noise stripped (rejecting conflicting volumes or
// compilation/derivative editions). For Latin-script work titles, it preserves
// workTitle (with anchored trailing edition/imprint noise stripped via
// StripEditionNoise) unless workTitle carries reliable foreign-language
// evidence and ed is a clean, non-cluttered, non-conflicting English
// translation title.
func DisplayTitle(workTitle string, ed model.Edition) string {
	trimmedWork := strings.TrimSpace(workTitle)
	edTitle := strings.TrimSpace(ed.Title)
	if edTitle == "" || strings.EqualFold(edTitle, trimmedWork) {
		return cleanLatinWorkTitle(workTitle)
	}
	if hasNonLatinScript(workTitle) {
		if isEnglishLang(ed.Language) || !hasNonLatinScript(edTitle) {
			cleaned := StripEditionNoise(edTitle)
			if cleaned == "" {
				cleaned = edTitle
			}
			if hasConflictingVolumeOrCompilation(trimmedWork, cleaned) {
				return workTitle
			}
			return cleaned
		}
		return workTitle
	}
	if !isEnglishLang(ed.Language) || !looksForeignLatinTitle(trimmedWork) {
		return cleanLatinWorkTitle(workTitle)
	}
	return acceptLatinEnglishDisplayTitle(workTitle, trimmedWork, edTitle)
}

func cleanLatinWorkTitle(workTitle string) string {
	if hasNonLatinScript(workTitle) {
		return workTitle
	}
	stripped := StripEditionNoise(workTitle)
	if stripped == workTitle {
		return workTitle
	}
	if cleaned := strings.TrimSpace(stripped); cleaned != "" {
		return cleaned
	}
	return workTitle
}

func acceptLatinEnglishDisplayTitle(workTitle, trimmedWork, edTitle string) string {
	if StripEditionNoise(edTitle) != edTitle ||
		isEditionClutterOf(trimmedWork, edTitle) ||
		isConflictingOrDerivativeTitle(trimmedWork, edTitle) {
		return cleanLatinWorkTitle(workTitle)
	}
	return edTitle
}

// DisplayTitleForWork returns the preferred display title for a work, trying
// DisplayTitle with preferred first. If that still yields the work title
// (original or edition-noise-stripped) and either workTitle uses a non-Latin
// script or preferred.ID == 0, it scans eds preferring a clean English-language
// edition, then a cleaned English edition or Latin-script edition (when
// workTitle is non-Latin), without altering preferred.
func DisplayTitleForWork(workTitle string, preferred model.Edition, eds []model.Edition) string {
	cleanedWork := cleanLatinWorkTitle(workTitle)
	if got := DisplayTitle(workTitle, preferred); got != workTitle && got != cleanedWork {
		return got
	}
	return displayTitleFromEditions(workTitle, preferred, eds)
}

// displayTitleFromEditions performs the sibling-edition scan after
// DisplayTitle(workTitle, preferred) has already returned workTitle.
func displayTitleFromEditions(workTitle string, preferred model.Edition, eds []model.Edition) string {
	nonLatin := hasNonLatinScript(workTitle)
	if !nonLatin && preferred.ID != 0 {
		return cleanLatinWorkTitle(workTitle)
	}
	trimmedWork := strings.TrimSpace(workTitle)
	if nonLatin {
		var noisyEnglish, cleanLatin, noisyLatin string
		for _, ed := range eds {
			edTitle := strings.TrimSpace(ed.Title)
			if edTitle == "" || strings.EqualFold(edTitle, trimmedWork) {
				continue
			}
			cleaned := StripEditionNoise(edTitle)
			noisy := cleaned != edTitle
			if cleaned == "" {
				cleaned = edTitle
			}
			if hasConflictingVolumeOrCompilation(trimmedWork, cleaned) {
				continue
			}
			if isEnglishLang(ed.Language) {
				if !noisy {
					return edTitle
				}
				if noisyEnglish == "" {
					noisyEnglish = cleaned
				}
				continue
			}
			if !hasNonLatinScript(edTitle) {
				if !noisy {
					if cleanLatin == "" {
						cleanLatin = edTitle
					}
				} else if noisyLatin == "" {
					noisyLatin = cleaned
				}
			}
		}
		switch {
		case noisyEnglish != "":
			return noisyEnglish
		case cleanLatin != "":
			return cleanLatin
		case noisyLatin != "":
			return noisyLatin
		default:
			return workTitle
		}
	}
	cleanedWork := cleanLatinWorkTitle(workTitle)
	trimmedClean := strings.TrimSpace(cleanedWork)
	foreignWork := looksForeignLatinTitle(trimmedWork) || hasNonEnglishMatchingEdition(trimmedClean, eds)
	if !foreignWork {
		return cleanedWork
	}
	for _, ed := range eds {
		edTitle := strings.TrimSpace(ed.Title)
		if edTitle == "" || strings.EqualFold(edTitle, trimmedWork) || !isEnglishLang(ed.Language) {
			continue
		}
		if got := acceptLatinEnglishDisplayTitle(workTitle, trimmedWork, edTitle); got != workTitle && got != cleanedWork {
			return got
		}
	}
	return cleanedWork
}

// displayTitleFromCatalog resolves the display title strictly against global L1
// editions (used by public/anonymous/share paths).
func displayTitleFromCatalog(cv store.CatalogView, work model.Work, ed model.Edition) string {
	return displayTitleFromCatalogForUser(cv, 0, work, ed)
}

func displayTitleFromCatalogForUser(cv store.CatalogView, viewerID uint32, work model.Work, ed model.Edition) string {
	title := DisplayTitle(work.Title, ed)
	cleanedWork := cleanLatinWorkTitle(work.Title)
	if (title == work.Title || title == cleanedWork) && (ed.ID == 0 || hasNonLatinScript(work.Title)) {
		return displayTitleFromEditions(work.Title, ed, cv.ListEditionsForUser(work.ID, viewerID))
	}
	return title
}

func isEditionClutterOf(workTitle, edTitle string) bool {
	workNorm := normalizeCompareText(workTitle)
	if workNorm == "" {
		return false
	}
	edNorm := normalizeCompareText(edTitle)
	if edNorm == workNorm {
		return true
	}
	workCore := stripLeadingArticle(workNorm)
	if workCore != "" && workCore == stripLeadingArticle(edNorm) {
		return true
	}
	if base, refs := SplitTitleSeries(edTitle); len(refs) > 0 {
		baseNorm := normalizeCompareText(base)
		if baseNorm == workNorm || (workCore != "" && stripLeadingArticle(baseNorm) == workCore) {
			return true
		}
	}
	return startsWithWorkTitlePlusDelimiter(edTitle, workTitle)
}

func stripLeadingArticle(norm string) string {
	for _, prefix := range [...]string{"the ", "a ", "an "} {
		if strings.HasPrefix(norm, prefix) {
			return norm[len(prefix):]
		}
	}
	return norm
}

// startsWithWorkTitlePlusDelimiter reports whether edTitle begins with
// workTitle (case-folded rune-by-rune) followed immediately by optional
// whitespace and a subtitle/clutter delimiter (":", ",", "-", "—", "–", "(",
// "[", "/", "|", ";").
func startsWithWorkTitlePlusDelimiter(edTitle, workTitle string) bool {
	if workTitle == "" {
		return false
	}
	ei, wi := 0, 0
	for wi < len(workTitle) {
		wr, wSize := utf8.DecodeRuneInString(workTitle[wi:])
		wi += wSize
		if ei >= len(edTitle) {
			return false
		}
		er, eSize := utf8.DecodeRuneInString(edTitle[ei:])
		ei += eSize
		if unicode.ToLower(er) != unicode.ToLower(wr) {
			return false
		}
	}
	rest := edTitle[ei:]
	if rest == "" {
		return true
	}
	sawSpace := false
	for rest != "" {
		r, size := utf8.DecodeRuneInString(rest)
		if !unicode.IsSpace(r) {
			break
		}
		sawSpace = true
		rest = rest[size:]
	}
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	switch r {
	case ':', ',', ';', '(', '[', '\u2014', '\u2013', '|':
		return true
	case '-', '/':
		return sawSpace
	default:
		return false
	}
}

func isEnglishLang(lang string) bool {
	s := strings.TrimSpace(lang)
	return strings.EqualFold(s, "eng") ||
		strings.EqualFold(s, "en") ||
		strings.EqualFold(s, "en-us") ||
		strings.EqualFold(s, "en-gb")
}

func hasNonLatinScript(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return true
		}
	}
	return false
}

// hasNonEnglishMatchingEdition reports whether eds includes a non-English
// edition whose title matches workTitle, providing direct metadata evidence
// that a Latin-script canonical workTitle is foreign-language.
func hasNonEnglishMatchingEdition(trimmedWork string, eds []model.Edition) bool {
	workNorm := normalizeCompareText(trimmedWork)
	if workNorm == "" {
		return false
	}
	for _, ed := range eds {
		lang := strings.TrimSpace(ed.Language)
		if lang == "" || isEnglishLang(lang) {
			continue
		}
		edTitle := strings.TrimSpace(ed.Title)
		if edTitle == "" {
			continue
		}
		if strings.EqualFold(edTitle, trimmedWork) || normalizeCompareText(edTitle) == workNorm {
			return true
		}
	}
	return false
}

// looksForeignLatinTitle reports whether a Latin-script title carries positive
// linguistic evidence of being non-English (foreign function words, foreign
// elisions, or non-English Latin characters without English function words).
func looksForeignLatinTitle(title string) bool {
	var words []string
	var cur strings.Builder
	hasForeignElision := false
	hasForeignChar := false

	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}

	for _, r := range title {
		switch {
		case r == '\'' || r == '\u2019' || r == '\u2018':
			if cur.Len() > 0 {
				switch cur.String() {
				case "l", "d", "qu", "dell", "nell", "sull", "all", "un":
					hasForeignElision = true
				}
			}
			flush()
		case unicode.IsLetter(r):
			lr := unicode.ToLower(r)
			if isForeignLatinRune(lr) {
				hasForeignChar = true
			}
			cur.WriteRune(lr)
		default:
			flush()
		}
	}
	flush()

	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		if _, isEng := englishTitleStopwords[w]; isEng {
			return false
		}
	}
	if hasForeignElision || hasForeignChar {
		return true
	}
	for i, w := range words {
		if _, ok := foreignLatinTitleWords[w]; ok {
			return true
		}
		if i == 0 && w == "die" && len(words) >= 2 {
			if _, engNext := englishAfterDieWords[words[1]]; !engNext {
				return true
			}
		}
	}
	return false
}

func isForeignLatinRune(r rune) bool {
	switch r {
	case 'ß', 'ñ', 'ç', 'ł', 'ø', 'ð', 'þ',
		'ğ', 'ş', 'ı', 'č', 'š', 'ž', 'ř', 'ů', 'ě',
		'ő', 'ű', 'ą', 'ę', 'ć', 'ń', 'ś', 'ź', 'ż',
		'ă', 'ș', 'ț', 'ã', 'õ', 'ä', 'ö', 'ü':
		return true
	default:
		return false
	}
}

var englishTitleStopwords = map[string]struct{}{
	"the": {}, "and": {}, "with": {}, "from": {}, "this": {}, "that": {},
	"your": {}, "our": {}, "their": {}, "about": {}, "into": {}, "through": {},
	"without": {}, "between": {}, "against": {}, "for": {}, "of": {},
}

var englishAfterDieWords = map[string]struct{}{
	"hard": {}, "young": {}, "fast": {}, "alone": {}, "trying": {},
	"first": {}, "last": {}, "tomorrow": {}, "another": {}, "now": {},
	"here": {}, "in": {}, "on": {}, "by": {}, "to": {}, "at": {},
}

var foreignLatinTitleWords = map[string]struct{}{
	// French
	"le": {}, "la": {}, "les": {}, "des": {}, "du": {}, "une": {}, "et": {},
	"aux": {}, "sur": {}, "dans": {}, "avec": {}, "pour": {}, "sans": {},
	"sous": {}, "chez": {}, "entre": {}, "qui": {}, "que": {}, "est": {},
	"sont": {}, "tous": {}, "toutes": {}, "trois": {}, "quatre": {},
	"petit": {}, "petite": {}, "mon": {}, "mes": {}, "ses": {},
	"notre": {}, "votre": {}, "leur": {}, "leurs": {}, "de": {},
	// German
	"der": {}, "das": {}, "ein": {}, "eine": {}, "einer": {}, "eines": {},
	"einem": {}, "einen": {}, "und": {}, "von": {}, "vom": {}, "zum": {},
	"zur": {}, "aus": {}, "über": {}, "für": {}, "gegen": {}, "nach": {},
	"ohne": {}, "durch": {}, "zwischen": {}, "nicht": {}, "nichts": {},
	"im": {}, "auf": {}, "bei": {}, "beim": {},
	// Spanish / Portuguese
	"el": {}, "los": {}, "las": {}, "del": {}, "una": {}, "unos": {}, "unas": {},
	"por": {}, "para": {}, "sobre": {}, "hacia": {}, "contra": {}, "como": {},
	"pero": {}, "más": {}, "años": {}, "tiempo": {}, "cien": {}, "donde": {},
	"cuando": {}, "dos": {}, "uma": {}, "umas": {}, "uns": {}, "pelo": {},
	"pela": {}, "com": {}, "sem": {}, "não": {}, "são": {},
	// Italian
	"il": {}, "gli": {}, "della": {}, "dello": {}, "delle": {}, "degli": {},
	"nel": {}, "nella": {}, "nello": {}, "nelle": {}, "sul": {}, "sulla": {},
	"alla": {}, "allo": {}, "alle": {}, "dagli": {}, "che": {}, "chi": {},
	"più": {}, "senza": {},
	// Dutch
	"het": {}, "een": {}, "voor": {}, "naar": {}, "door": {}, "uit": {},
	"onder": {}, "tussen": {}, "zonder": {},
	// Scandinavian
	"och": {}, "det": {}, "ett": {}, "som": {}, "för": {}, "från": {},
	"på": {}, "ikke": {}, "og": {}, "med": {}, "hos": {}, "til": {},
	// Polish / Czech / Hungarian / Turkish / Romanian
	"przez": {}, "jest": {}, "nie": {}, "pod": {}, "nad": {}, "egy": {},
	"és": {}, "bir": {}, "ve": {}, "și": {},
}

func isConflictingOrDerivativeTitle(workTitle, edTitle string) bool {
	if hasConflictingVolumeOrCompilation(workTitle, edTitle) {
		return true
	}
	workBase, _ := SplitTitleSeries(workTitle)
	edBase, _ := SplitTitleSeries(edTitle)
	workNorm := normalizeCompareText(workBase)
	edNorm := normalizeCompareText(edBase)
	workCore := stripLeadingArticle(workNorm)
	edCore := stripLeadingArticle(edNorm)
	if workCore != "" && edCore != "" && workCore != edCore {
		workForeignCore := stripLeadingForeignArticle(workNorm)
		// Allow exact cognate translations that differ only by a leading foreign article
		// (e.g. "El Aleph" -> "The Aleph", "Der Idiot" -> "The Idiot").
		if workForeignCore == edCore {
			return false
		}
		if containsWholePhrase(edCore, workCore) || containsWholePhrase(workCore, edCore) {
			return true
		}
		if workForeignCore != "" && workForeignCore != workCore {
			if containsWholePhrase(edCore, workForeignCore) || containsWholePhrase(workForeignCore, edCore) {
				return true
			}
		}
	}
	return false
}

func hasConflictingVolumeOrCompilation(workTitle, edTitle string) bool {
	workVols := extractVolumeTokens(workTitle)
	edVols := extractVolumeTokens(edTitle)
	if !slices.Equal(workVols, edVols) {
		return true
	}
	workNorm := normalizeCompareText(workTitle)
	edNorm := normalizeCompareText(edTitle)
	for _, marker := range compilationOrDerivativeMarkers {
		if containsWholePhrase(edNorm, marker) && !containsWholePhrase(workNorm, marker) {
			return true
		}
	}
	return false
}

var compilationOrDerivativeMarkers = [...]string{
	"box set",
	"boxed set",
	"omnibus",
	"trilogy",
	"quartet",
	"complete series",
	"complete works",
	"collected works",
	"anthology",
	"companion",
	"study guide",
	"reading guide",
	"encyclopedia",
	"handbook",
	"workbook",
	"summary",
	"coloring book",
	"cookbook",
	"prequel",
	"sequel",
}

func extractVolumeTokens(title string) []string {
	base, refs := SplitTitleSeries(title)
	var vols []string
	for _, ref := range refs {
		if ref.Number != "" {
			vols = append(vols, ref.Number)
		}
	}
	fields := strings.Fields(normalizeCompareText(base))
	for i := 0; i < len(fields)-1; i++ {
		switch fields[i] {
		case "book", "vol", "volume", "part", "pt", "tome", "no", "number", "bk":
			if num, ok := normalizeVolumeToken(fields[i+1], true); ok {
				vols = append(vols, num)
			}
		}
	}
	if len(fields) >= 2 && len(vols) == 0 {
		if num, ok := normalizeVolumeToken(fields[len(fields)-1], false); ok {
			vols = append(vols, num)
		}
	}
	return vols
}

func normalizeVolumeToken(tok string, allowOneAndWords bool) (string, bool) {
	if isSeriesNumber(tok) {
		// Ignore 4-digit years like "1984" or "2001" as bare trailing volume numbers.
		if !allowOneAndWords && len(tok) >= 4 {
			return "", false
		}
		return tok, true
	}
	switch tok {
	case "ii":
		return "2", true
	case "iii":
		return "3", true
	case "iv":
		return "4", true
	case "v":
		return "5", true
	case "vi":
		return "6", true
	case "vii":
		return "7", true
	case "viii":
		return "8", true
	case "ix":
		return "9", true
	case "x":
		return "10", true
	}
	if !allowOneAndWords {
		return "", false
	}
	switch tok {
	case "i", "one":
		return "1", true
	case "two":
		return "2", true
	case "three":
		return "3", true
	case "four":
		return "4", true
	case "five":
		return "5", true
	case "six":
		return "6", true
	case "seven":
		return "7", true
	case "eight":
		return "8", true
	case "nine":
		return "9", true
	case "ten":
		return "10", true
	default:
		return "", false
	}
}

func stripLeadingForeignArticle(norm string) string {
	for _, prefix := range [...]string{
		"le ", "la ", "les ", "el ", "los ", "las ",
		"il ", "lo ", "gli ", "der ", "die ", "das ", "het ",
	} {
		if strings.HasPrefix(norm, prefix) {
			return norm[len(prefix):]
		}
	}
	return norm
}

// containsWholePhrase reports whether needle occurs in haystack bounded by
// ASCII spaces or string edges in strictly O(len(haystack)+len(needle)) time.
func containsWholePhrase(haystack, needle string) bool {
	if needle == "" || len(needle) > len(haystack) {
		return false
	}
	if strings.IndexByte(needle, ' ') < 0 {
		for i := 0; i < len(haystack); {
			for i < len(haystack) && haystack[i] == ' ' {
				i++
			}
			start := i
			for i < len(haystack) && haystack[i] != ' ' {
				i++
			}
			if haystack[start:i] == needle {
				return true
			}
		}
		return false
	}
	var stackLPS [64]int
	var lps []int
	if len(needle) <= len(stackLPS) {
		lps = stackLPS[:len(needle)]
	} else {
		lps = make([]int, len(needle))
	}
	for i, j := 1, 0; i < len(needle); {
		if needle[i] == needle[j] {
			j++
			lps[i] = j
			i++
		} else if j > 0 {
			j = lps[j-1]
		} else {
			i++
		}
	}
	for i, j := 0, 0; i < len(haystack); {
		if haystack[i] == needle[j] {
			i++
			j++
			if j == len(needle) {
				start := i - len(needle)
				leftOK := start == 0 || haystack[start-1] == ' '
				rightOK := i == len(haystack) || haystack[i] == ' '
				if leftOK && rightOK {
					return true
				}
				j = lps[j-1]
			}
		} else if j > 0 {
			j = lps[j-1]
		} else {
			i++
		}
	}
	return false
}
