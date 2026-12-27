package service

import (
	"strings"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// DisplayTitle returns the preferred display title for a work given its
// selected edition.
func DisplayTitle(workTitle string, ed model.Edition) string {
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

// DisplayTitleForWork returns the preferred display title for a work, trying
// DisplayTitle with preferred first. If that still equals workTitle and either
// workTitle uses a non-Latin script or preferred.ID == 0, it scans eds
// preferring an English-language edition, then a non-empty Latin-script edition
// title (when workTitle is non-Latin), without altering preferred.
func DisplayTitleForWork(workTitle string, preferred model.Edition, eds []model.Edition) string {
	if got := DisplayTitle(workTitle, preferred); got != workTitle {
		return got
	}
	nonLatin := hasNonLatinScript(workTitle)
	if !nonLatin && preferred.ID != 0 {
		return workTitle
	}
	var latinFallback string
	for _, ed := range eds {
		edTitle := strings.TrimSpace(ed.Title)
		if edTitle == "" || strings.EqualFold(edTitle, strings.TrimSpace(workTitle)) {
			continue
		}
		if isEnglishLang(ed.Language) {
			return edTitle
		}
		if latinFallback == "" && nonLatin && !hasNonLatinScript(edTitle) {
			latinFallback = edTitle
		}
	}
	if latinFallback != "" {
		return latinFallback
	}
	return workTitle
}

func displayTitleFromCatalog(cv store.CatalogView, work model.Work, ed model.Edition) string {
	title := DisplayTitle(work.Title, ed)
	if title == work.Title && (ed.ID == 0 || hasNonLatinScript(work.Title)) {
		return DisplayTitleForWork(work.Title, ed, cv.ListEditions(work.ID))
	}
	return title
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
