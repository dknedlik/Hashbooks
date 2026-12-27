package web

import (
	"strings"
	"unicode"

	"hashbooks/internal/model"
)

func displayTitle(workTitle string, ed model.Edition) string {
	edTitle := strings.TrimSpace(ed.Title)
	if edTitle == "" || strings.EqualFold(edTitle, strings.TrimSpace(workTitle)) {
		return workTitle
	}
	if isEnglishLang(ed.Language) {
		return edTitle
	}
	if hasNonLatinScript(workTitle) && !hasNonLatinScript(edTitle) {
		return edTitle
	}
	return workTitle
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
