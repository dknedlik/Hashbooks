package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

type importIDClass string

const (
	idClassNone            importIDClass = "none"
	idClassUnsupportedASIN importIDClass = "unsupported_asin"
	idClassInvalid         importIDClass = "invalid"
	idClassRowConflict     importIDClass = "row_conflict"
	idClassValidISBN       importIDClass = "valid_isbn"
)

type classifiedImportIDs struct {
	class           importIDClass
	isbn13          string
	isbn10          string
	isbn13Num       uint64
	asin            string
	goodreadsID     string
	disagreement    bool
	disagreementMsg string
}

type resolveContext struct {
	workTitle           string
	exactTitle          string
	subNormVars         []string
	rawAuthors          []string
	foldedAuthors       []string
	noHonAuthors        []string
	isDeriv             bool
	strippedDerivMarker bool
	isOmniOrVol         bool
	isDumas             bool
	querySub            string
}

type titleResolveOutcome struct {
	status model.ImportRowStatus // 0 (Pending) = unresolved, Matched, Ambiguous
	workID uint32
	method string
}

type userLocalWorkPair struct {
	work model.Work
	ed   model.Edition
}

// Step 0: classify raw Goodreads/StoryGraph identifiers into none,
// unsupported_asin, invalid, row_conflict (>=2 distinct valid ISBN-13s), or valid_isbn.
func classifyImportIdentifiers(data importData) classifiedImportIDs {
	out := classifiedImportIDs{
		class:       idClassNone,
		goodreadsID: strings.TrimSpace(data.Edition.GoodreadsID),
	}

	var rawIDs []string
	addRaw := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" {
			rawIDs = append(rawIDs, s)
		}
	}
	if data.RawISBN10 != "" || data.RawISBN13 != "" {
		addRaw(data.RawISBN10)
		addRaw(data.RawISBN13)
	} else if data.RawISBN != "" {
		addRaw(data.RawISBN)
	}
	// Also include edition-level ISBNs/ASIN in case importData was constructed directly.
	if data.Edition.ISBN10 != "" {
		addRaw(data.Edition.ISBN10)
	}
	if data.Edition.ISBN13 != "" {
		addRaw(data.Edition.ISBN13)
	}
	if data.Edition.ASIN != "" {
		addRaw(data.Edition.ASIN)
	}

	var (
		hasAny       bool
		valid13s     []string
		valid10s     []string
		asinVal      string
		invalidCount int
	)
	for _, raw := range rawIDs {
		cleaned := model.CleanISBN(raw)
		if cleaned == "" {
			continue
		}
		hasAny = true
		if n13, n10, ok := CanonicalISBNPair(cleaned); ok {
			if !slices.Contains(valid13s, n13) {
				valid13s = append(valid13s, n13)
			}
			if n10 != "" && !slices.Contains(valid10s, n10) {
				valid10s = append(valid10s, n10)
			}
		} else if a := asin(cleaned); a != "" {
			if asinVal == "" {
				asinVal = a
			}
		} else {
			invalidCount++
		}
	}
	out.asin = first(asinVal, asin(data.Edition.ASIN))

	if !hasAny {
		return out
	}
	if len(valid13s) == 0 && len(valid10s) == 0 {
		if out.asin != "" {
			out.class = idClassUnsupportedASIN
		} else if invalidCount > 0 {
			out.class = idClassInvalid
		}
		return out
	}
	if len(valid13s) > 1 {
		sort.Strings(valid13s)
		out.class = idClassRowConflict
		out.disagreement = true
		out.disagreementMsg = "row_isbn_mismatch:" + strings.Join(valid13s, ",")
		return out
	}
	out.class = idClassValidISBN
	out.isbn13 = valid13s[0]
	if len(valid10s) > 0 {
		out.isbn10 = valid10s[0]
	} else {
		out.isbn10, _ = model.ISBN13To10(out.isbn13)
	}
	out.isbn13Num, _ = strconv.ParseUint(out.isbn13, 10, 64)
	return out
}

func prepareResolveContext(data importData) resolveContext {
	workTitle := model.NormalizeWhitespace(data.Work.Title)
	abridged := data.Edition.Abridged
	if abridged == model.AbridgedUnknown {
		abridged = detectAbridgedTitle(data.RawTitle)
	}

	rawAuthors := cleanStrings(data.Work.Authors)
	rawAuthorsStr := strings.TrimSpace(data.RawAuthors)
	if rawAuthorsStr == "" {
		rawAuthorsStr = strings.Join(rawAuthors, ", ")
	}
	var foldedAuthors, noHonAuthors []string
	for _, a := range rawAuthors {
		if fa := FoldMatch(a); fa != "" && !slices.Contains(foldedAuthors, fa) {
			foldedAuthors = append(foldedAuthors, fa)
		}
		if nh := FoldMatch(StripAuthorHonorific(a)); nh != "" && !slices.Contains(noHonAuthors, nh) {
			noHonAuthors = append(noHonAuthors, nh)
		}
	}

	isDeriv := IsStrictDerivativeTitle(data.RawTitle) ||
		IsStrictDerivativeTitle(workTitle) ||
		IsStrictDerivativeFormat(data.RawFormat) ||
		IsDArtagnanExcludedDerivative(data.RawTitle, workTitle, data.RawFormat, abridged)
	strippedDerivMarker := (IsStrictDerivativeTitle(data.RawTitle) && !IsStrictDerivativeTitle(workTitle)) ||
		(IsDArtagnanExcludedDerivative(data.RawTitle, "", "", model.AbridgedUnknown) && !IsDArtagnanExcludedDerivative("", workTitle, "", model.AbridgedUnknown))
	isOmniOrVol := HasOmnibusOrVolumeMarker(data.RawTitle, data.RawFormat)
	isDumas := IsAlexandreDumas(rawAuthorsStr, rawAuthors)
	querySub := InlineSubtitleFolded(workTitle)

	exactTitle := FoldMatch(workTitle)
	var subNormVars []string
	addSub := func(s string) {
		f := FoldMatch(s)
		if f != "" && f != exactTitle && !slices.Contains(subNormVars, f) {
			subNormVars = append(subNormVars, f)
		}
	}
	if cleaned := CleanSearchTitle(workTitle); cleaned != workTitle {
		addSub(cleaned)
	}
	if noNoise := service.StripEditionNoise(workTitle); noNoise != workTitle {
		addSub(noNoise)
	}
	if noDesc, ok := StripGenericSubtitleDescriptor(workTitle); ok {
		addSub(noDesc)
	}
	if noSubThe, ok := NormalizeSubtitleLeadingThe(workTitle); ok {
		addSub(noSubThe)
	}
	if strippedLeading, ok := StripLeadingTheFolded(exactTitle); ok {
		addSub(strippedLeading)
	}

	return resolveContext{
		workTitle:           workTitle,
		exactTitle:          exactTitle,
		subNormVars:         subNormVars,
		rawAuthors:          rawAuthors,
		foldedAuthors:       foldedAuthors,
		noHonAuthors:        noHonAuthors,
		isDeriv:             isDeriv,
		strippedDerivMarker: strippedDerivMarker,
		isOmniOrVol:         isOmniOrVol,
		isDumas:             isDumas,
		querySub:            querySub,
	}
}

func appendDisagreementMsg(base, extra string) string {
	if extra == "" {
		return base
	}
	if base == "" {
		return extra
	}
	if strings.Contains(base, extra) {
		return base
	}
	out := base + ";" + extra
	if len(out) > 256 {
		return out[:256]
	}
	return out
}

func isDArtagnanAliasKind(k model.TitleAliasKind) bool {
	return k >= model.TitleAliasDArtagnanThreeMusketeers && k <= model.TitleAliasDArtagnanVicomteBragelonne
}

func bytesInStrings(b []byte, list []string) bool {
	for _, s := range list {
		if len(s) == len(b) && string(b) == s {
			return true
		}
	}
	return false
}

func keyOverrideGuardPasses(ov model.KeyOverride, rc resolveContext) bool {
	if ov.ExcludesDerivative && rc.isDeriv {
		return false
	}
	if ov.RequiresAuthor != "" {
		req := FoldMatch(ov.RequiresAuthor)
		if req == "alexandre dumas" {
			if !rc.isDumas {
				return false
			}
		} else if req != "" {
			matched := false
			for _, fa := range rc.foldedAuthors {
				if fa == req {
					matched = true
					break
				}
			}
			if !matched {
				for _, nh := range rc.noHonAuthors {
					if AuthorPairFullNameMatch(nh, req) {
						matched = true
						break
					}
				}
			}
			if !matched {
				return false
			}
		}
	}
	return true
}

// resolveKeyWithOverrides evaluates CatalogView.LookupKeyOverride on rawKey
// BEFORE merged-key canonicalization (Astra P1 #13). If a conditional override
// exists for rawKey and its author/derivative guard FAILS, merged-key fallback
// is explicitly blocked: only a global work whose canonical Work.Key equals
// rawKey may match.
func resolveKeyWithOverrides(cv store.CatalogView, rawKey string, rc resolveContext) (workID uint32, rule string, ok bool) {
	normKey := model.NormalizeWorkKey(rawKey)
	if normKey == "" {
		normKey = strings.TrimSpace(rawKey)
	}
	if normKey == "" {
		return 0, "", false
	}

	if ov, hasOv := cv.LookupKeyOverride(normKey); hasOv {
		if keyOverrideGuardPasses(ov, rc) {
			if tid, found := cv.LookupWorkByKeyOrAlias(ov.ToKey); found {
				return tid, ov.Rule, true
			}
			return 0, "", false
		}
		// Guard failed: NEVER fall through to merged_keys canonicalization!
		// Allow match ONLY if normKey is an unmerged canonical work of its own.
		if id, found := cv.LookupWorkByKeyOrAlias(normKey); found {
			if w, wok := cv.GetWork(id); wok && model.CanonicalWorkKey(w.Key) == normKey {
				return id, "", true
			}
		}
		return 0, "", false
	}

	// Unseeded stores without explicit key_overrides still respect D'Artagnan split-key
	// redirection when author/derivative guards pass.
	if cv.KeyOverrideCount() == 0 && rc.isDumas && !rc.isDeriv {
		if target := DArtagnanSplitKeyTarget(normKey); target != "" {
			if tid, found := cv.LookupWorkByKeyOrAlias(target); found {
				return tid, "dartagnan_split_key", true
			}
		}
	}

	id, found := cv.LookupWorkByKeyOrAlias(normKey)
	return id, "", found
}

// applyOverrideToResolvedWork checks whether a work already resolved in L1 has
// a conditional key_override on its canonical Work.Key whose guard passes.
func applyOverrideToResolvedWork(cv store.CatalogView, workID uint32, rc resolveContext) (uint32, string) {
	w, ok := cv.GetWork(workID)
	if !ok || w.Key == "" {
		return workID, ""
	}
	if ov, hasOv := cv.LookupKeyOverride(w.Key); hasOv {
		if keyOverrideGuardPasses(ov, rc) {
			if tid, found := cv.LookupWorkByKeyOrAlias(ov.ToKey); found {
				return tid, ov.Rule
			}
		}
		return workID, ""
	}
	if cv.KeyOverrideCount() == 0 && rc.isDumas && !rc.isDeriv {
		if target := DArtagnanSplitKeyTarget(w.Key); target != "" {
			if tid, found := cv.LookupWorkByKeyOrAlias(target); found && tid != workID {
				return tid, "dartagnan_split_key"
			}
		}
	}
	return workID, ""
}

func authorsCompatibleWithWork(rowNoHon []string, workAuthors []string) bool {
	if len(workAuthors) == 0 || len(rowNoHon) == 0 {
		return true
	}
	workNoHon := make([]string, 0, len(workAuthors))
	for _, a := range workAuthors {
		if nh := FoldMatch(StripAuthorHonorific(a)); nh != "" && !slices.Contains(workNoHon, nh) {
			workNoHon = append(workNoHon, nh)
		}
	}
	if len(workNoHon) == 0 {
		return true
	}
	for _, ra := range rowNoHon {
		for _, wa := range workNoHon {
			if AuthorPairFullNameMatch(ra, wa) {
				return true
			}
		}
	}
	for _, ra := range rowNoHon {
		rt := strings.Fields(ra)
		if len(rt) == 0 {
			continue
		}
		rLast := rt[len(rt)-1]
		for _, wa := range workNoHon {
			wt := strings.Fields(wa)
			if len(wt) > 0 && wt[len(wt)-1] == rLast {
				return true
			}
		}
	}
	return false
}

func finalizeWorkSet(found map[uint32]struct{}, method string) titleResolveOutcome {
	switch len(found) {
	case 0:
		return titleResolveOutcome{}
	case 1:
		for id := range found {
			return titleResolveOutcome{
				status: model.ImportRowMatched,
				workID: id,
				method: method,
			}
		}
	}
	return titleResolveOutcome{
		status: model.ImportRowAmbiguous,
		method: "ambiguous",
	}
}

func workHasConflictingSubtitleInView(cv store.CatalogView, workID uint32, querySub string) bool {
	if querySub == "" {
		return false
	}
	w, ok := cv.GetWork(workID)
	if !ok {
		return false
	}
	candSub := InlineSubtitleFolded(w.Title)
	return candSub != "" && candSub != querySub
}

// matchTitleAliases aggregates distinct candidate WorkIDs across all supplied
// normTitles at a single (canonicalOnly, expandedAuthor) tier before deciding
// resolved vs ImportRowAmbiguous.
func matchTitleAliases(
	cv store.CatalogView,
	rc resolveContext,
	normTitles []string,
	canonicalOnly bool,
	expandedAuthor bool,
	checkSubConflict bool,
	method string,
) titleResolveOutcome {
	if len(normTitles) == 0 {
		return titleResolveOutcome{}
	}
	if expandedAuthor {
		if !HasCorroboratingFullAuthor(rc.noHonAuthors) {
			return titleResolveOutcome{}
		}
	} else if len(rc.foldedAuthors) == 0 {
		return titleResolveOutcome{}
	}

	var found map[uint32]struct{}
	for _, normTitle := range normTitles {
		if normTitle == "" {
			continue
		}
		cv.LookupTitleAliases(normTitle, func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
			if canonicalOnly {
				if kind != model.TitleAliasCanonical {
					return true
				}
			} else if kind == model.TitleAliasCanonical || isDArtagnanAliasKind(kind) {
				return true
			}
			if expandedAuthor {
				if len(normAuthor) == 0 {
					return true
				}
				candNoHon := FoldMatch(StripAuthorHonorific(string(normAuthor)))
				if candNoHon == "" {
					return true
				}
				matched := false
				for _, ra := range rc.noHonAuthors {
					if AuthorPairFullNameMatch(ra, candNoHon) {
						matched = true
						break
					}
				}
				if !matched {
					return true
				}
			} else if !bytesInStrings(normAuthor, rc.foldedAuthors) {
				return true
			}
			if canonicalOnly && checkSubConflict && workHasConflictingSubtitleInView(cv, workID, rc.querySub) {
				return true
			}
			effID := workID
			if canonicalOnly {
				effID, _ = applyOverrideToResolvedWork(cv, workID, rc)
			}
			if found == nil {
				found = make(map[uint32]struct{}, 2)
			}
			found[effID] = struct{}{}
			return true
		})
	}
	return finalizeWorkSet(found, method)
}

// resolveTitleAliasesV2InView runs the exact deterministic 7-step resolver2b
// ladder against CatalogView.LookupTitleAliases. Any step yielding >=2 distinct
// WorkIDs returns ImportRowAmbiguous (never breaking ties by hash order or SeedPopularity).
func resolveTitleAliasesV2InView(cv store.CatalogView, rc resolveContext) titleResolveOutcome {
	if len(rc.foldedAuthors) == 0 || rc.exactTitle == "" || rc.strippedDerivMarker {
		return titleResolveOutcome{}
	}

	// Step 1: D'Artagnan title aliases (kinds 6..8, Alexandre Dumas non-derivative only).
	if rc.isDumas && !rc.isDeriv {
		var found map[uint32]struct{}
		collectDArtagnan := func(vt string) {
			if vt == "" {
				return
			}
			cv.LookupTitleAliases(vt, func(normAuthor []byte, workID uint32, kind model.TitleAliasKind) bool {
				if !isDArtagnanAliasKind(kind) || string(normAuthor) != "alexandre dumas" {
					return true
				}
				if found == nil {
					found = make(map[uint32]struct{}, 2)
				}
				found[workID] = struct{}{}
				return true
			})
		}
		collectDArtagnan(rc.exactTitle)
		if res := finalizeWorkSet(found, "dartagnan_title_alias"); res.status != 0 {
			return res
		}
		for _, vt := range rc.subNormVars {
			collectDArtagnan(vt)
		}
		if res := finalizeWorkSet(found, "dartagnan_title_alias"); res.status != 0 {
			return res
		}
	}

	exact := []string{rc.exactTitle}

	// Step 2: Exact canonical (norm_author, norm_title).
	if res := matchTitleAliases(cv, rc, exact, true, false, false, "unique_canonical_title_author"); res.status != 0 {
		return res
	}

	// Step 3: Exact non-canonical alias (skipped when derivative).
	if !rc.isDeriv {
		if res := matchTitleAliases(cv, rc, exact, false, false, false, "validated_title_alias"); res.status != 0 {
			return res
		}
	}

	// Step 4: Expanded-author canonical (honorific-stripped full-name author match).
	if res := matchTitleAliases(cv, rc, exact, true, true, false, "canonical_expanded_author"); res.status != 0 {
		return res
	}

	// Step 5: Expanded-author non-canonical alias (skipped when derivative).
	if !rc.isDeriv {
		if res := matchTitleAliases(cv, rc, exact, false, true, false, "alias_expanded_author"); res.status != 0 {
			return res
		}
	}

	// Step 6 & 7: Conservative subtitle/edition-noise/leading-"the" variants and
	// subtitle_main_title_fallback (skipped when derivative or omnibus/volume).
	if !rc.isDeriv && !rc.isOmniOrVol {
		// Step 6: Aggregate distinct WorkIDs across ALL equivalent subtitle/noise/
		// leading-"the" variants at each precedence tier before deciding resolved vs Ambiguous.
		if res := matchTitleAliases(cv, rc, rc.subNormVars, true, false, false, "subtitle_normalized_canonical"); res.status != 0 {
			return res
		}
		if res := matchTitleAliases(cv, rc, rc.subNormVars, false, false, false, "subtitle_normalized_alias"); res.status != 0 {
			return res
		}
		if res := matchTitleAliases(cv, rc, rc.subNormVars, true, true, false, "subtitle_normalized_canonical"); res.status != 0 {
			return res
		}
		if res := matchTitleAliases(cv, rc, rc.subNormVars, false, true, false, "subtitle_normalized_alias"); res.status != 0 {
			return res
		}

		// Step 7: subtitle_main_title_fallback (>= 5 runes, optional leading "the " >= 5 runes,
		// blocked by dumasSubReject and conflicting candidate subtitles).
		mainRaw := MainTitle(CleanSearchTitle(rc.workTitle))
		fMain := FoldMatch(mainRaw)
		dumasSubReject := rc.isDumas && DArtagnanTitleCanonicalKey(fMain) != "" && DArtagnanTitleCanonicalKey(rc.exactTitle) == ""
		if !dumasSubReject && fMain != "" && fMain != rc.exactTitle && utf8.RuneCountInString(fMain) >= 5 {
			mainVars := []string{fMain}
			if st, ok := StripLeadingTheFolded(fMain); ok && utf8.RuneCountInString(st) >= 5 {
				mainVars = append(mainVars, st)
			}
			if res := matchTitleAliases(cv, rc, mainVars, true, false, true, "subtitle_main_title_fallback"); res.status != 0 {
				return res
			}
			if res := matchTitleAliases(cv, rc, mainVars, true, true, true, "subtitle_main_title_fallback"); res.status != 0 {
				return res
			}
		}
	}

	return titleResolveOutcome{}
}

// resolveTitleUnseededFallback provides a clean, compact L1 title+author scan
// for unseeded unit-test stores (cv.TitleAliasCount() == 0) that populate a
// handful of works via PutWork/PutEdition without building a Golden v2 snapshot.
func (c *Catalog) resolveTitleUnseededFallback(data importData, rc resolveContext, idInfo classifiedImportIDs) titleResolveOutcome {
	if rc.exactTitle == "" || rc.strippedDerivMarker {
		return titleResolveOutcome{}
	}
	hasUnresolvedID := idInfo.class == idClassValidISBN || idInfo.class == idClassUnsupportedASIN
	if hasUnresolvedID && (!HasCorroboratingFullAuthor(rc.noHonAuthors) || rc.isDeriv) {
		return titleResolveOutcome{}
	}

	// 1. Explicit D'Artagnan canonical key check (Alexandre Dumas non-derivative).
	if rc.isDumas && !rc.isDeriv {
		if targetKey := DArtagnanTitleCanonicalKey(rc.workTitle); targetKey != "" {
			if w, ok := c.lookupWorkByKeyOrAlias(targetKey); ok && w.ID != 0 {
				return titleResolveOutcome{
					status: model.ImportRowMatched,
					workID: w.ID,
					method: "dartagnan_title_alias",
				}
			}
		}
	}

	if rc.isDeriv {
		return titleResolveOutcome{}
	}
	if len(rc.foldedAuthors) == 0 {
		// Authorless queries on unseeded stores only match a single exact title work
		// (collisions stay ImportRowAmbiguous).
		works := c.st.FindWorksByIdentity(rc.workTitle, nil, 0)
		found := make(map[uint32]struct{}, len(works))
		for _, w := range works {
			if FoldMatch(w.Title) == rc.exactTitle {
				found[w.ID] = struct{}{}
			}
		}
		return finalizeWorkSet(found, "unique_canonical_title_author")
	}

	// Gather candidate global works via store indexes.
	seen := make(map[uint32]bool)
	var pool []model.Work
	add := func(works []model.Work) {
		for _, w := range works {
			if w.ID == 0 || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			pool = append(pool, w)
		}
	}
	cleaned, queryRefs := parseTitleAndSeries(data.Work.Title)
	querySeries := collectSeriesPairs(data.Series, data.SeriesNumbers, queryRefs)
	add(c.st.FindWorksByIdentity(rc.workTitle, rc.rawAuthors, 0))
	if cleaned != "" && cleaned != rc.workTitle {
		add(c.st.FindWorksByIdentity(cleaned, rc.rawAuthors, 0))
	}
	if noThe, ok := StripLeadingTheFolded(rc.exactTitle); ok {
		add(c.st.FindWorksByIdentity(noThe, rc.rawAuthors, 0))
	}
	anchor := first(MainTitle(CleanSearchTitle(rc.workTitle)), rc.workTitle)
	add(c.st.SearchWorks(model.NormalizeWhitespace(anchor+" "+rc.rawAuthors[0]), 25))
	add(c.st.SearchWorks(rc.rawAuthors[0], 25))

	if len(pool) == 0 {
		return titleResolveOutcome{}
	}

	blockDArtagnan := rc.isDumas && DArtagnanTitleCanonicalKey(rc.workTitle) == ""
	dumasSubReject := rc.isDumas && DArtagnanTitleCanonicalKey(MainTitle(CleanSearchTitle(rc.workTitle))) != "" && DArtagnanTitleCanonicalKey(rc.workTitle) == ""

	workNoHonAuthors := func(w model.Work) []string {
		out := make([]string, 0, len(w.Authors))
		for _, a := range w.Authors {
			if nh := FoldMatch(StripAuthorHonorific(a)); nh != "" && !slices.Contains(out, nh) {
				out = append(out, nh)
			}
		}
		return out
	}
	authorMatches := func(w model.Work) bool {
		if len(w.Authors) == 0 {
			return false
		}
		wNoHon := workNoHonAuthors(w)
		for _, ra := range rc.noHonAuthors {
			for _, wa := range wNoHon {
				if AuthorPairFullNameMatch(ra, wa) {
					return true
				}
			}
		}
		return false
	}

	candOK := func(w model.Work) bool {
		if blockDArtagnan && IsDArtagnanCanonicalKey(w.Key) {
			return false
		}
		if !rc.isDeriv && IsStrictDerivativeTitle(w.Title) {
			return false
		}
		if !authorMatches(w) {
			return false
		}
		_, candRefs := parseTitleAndSeries(w.Title)
		if seriesPairsConflict(querySeries, c.workSeriesPairs(w.ID)) ||
			seriesPairsConflict(querySeries, collectSeriesPairs(nil, nil, candRefs)) {
			return false
		}
		return true
	}

	workTitles := func(w model.Work) []string {
		titles := []string{w.Title}
		for _, ed := range c.st.ListEditions(w.ID) {
			if ed.Title != "" && ed.Title != w.Title && !IsStrictDerivativeTitle(ed.Title) {
				titles = append(titles, ed.Title)
			}
		}
		return titles
	}

	// Exact title pass.
	exactSet := make(map[uint32]struct{})
	for _, w := range pool {
		if !candOK(w) {
			continue
		}
		for _, t := range workTitles(w) {
			if FoldMatch(t) == rc.exactTitle {
				exactSet[w.ID] = struct{}{}
				break
			}
		}
	}
	if len(exactSet) > 0 {
		return finalizeWorkSet(exactSet, "unique_canonical_title_author")
	}

	if rc.isDeriv || rc.isOmniOrVol {
		return titleResolveOutcome{}
	}

	// Conservative subtitle / edition-noise / leading-"the" pass (aggregated across all variants).
	if len(rc.subNormVars) > 0 {
		subSet := make(map[uint32]struct{})
		for _, vt := range rc.subNormVars {
			for _, w := range pool {
				if !candOK(w) {
					continue
				}
				for _, t := range workTitles(w) {
					ft := FoldMatch(t)
					if ft == vt || FoldMatch(service.StripEditionNoise(t)) == vt ||
						FoldMatch(CleanSearchTitle(t)) == vt {
						subSet[w.ID] = struct{}{}
						break
					}
					if st, ok := StripLeadingTheFolded(ft); ok && (st == rc.exactTitle || st == vt) {
						subSet[w.ID] = struct{}{}
						break
					}
				}
			}
		}
		if len(subSet) > 0 {
			return finalizeWorkSet(subSet, "subtitle_normalized_canonical")
		}
	}

	// Leading "the " on candidate side (e.g. query "Oresteia" vs cand "The Oresteia" or vice versa).
	theSet := make(map[uint32]struct{})
	for _, w := range pool {
		if !candOK(w) {
			continue
		}
		for _, t := range workTitles(w) {
			ft := FoldMatch(t)
			if st, ok := StripLeadingTheFolded(ft); ok && st == rc.exactTitle {
				theSet[w.ID] = struct{}{}
				break
			}
		}
	}
	if len(theSet) > 0 {
		return finalizeWorkSet(theSet, "subtitle_normalized_canonical")
	}

	// Main-title fallback (blocked by dumasSubReject and conflicting subtitles).
	fMain := FoldMatch(MainTitle(CleanSearchTitle(rc.workTitle)))
	if !dumasSubReject && fMain != "" && fMain != rc.exactTitle && utf8.RuneCountInString(fMain) >= 5 {
		mainSet := make(map[uint32]struct{})
		for _, w := range pool {
			if !candOK(w) {
				continue
			}
			meta, _ := c.st.GetWorkMeta(w.ID)
			candSub := first(FoldMatch(meta.Subtitle), InlineSubtitleFolded(w.Title))
			if rc.querySub != "" && candSub != "" && candSub != rc.querySub {
				continue
			}
			for _, t := range workTitles(w) {
				ft := FoldMatch(t)
				if ft == fMain {
					mainSet[w.ID] = struct{}{}
					break
				}
				if st, ok := StripLeadingTheFolded(fMain); ok && utf8.RuneCountInString(st) >= 5 && ft == st {
					mainSet[w.ID] = struct{}{}
					break
				}
			}
		}
		if len(mainSet) > 0 {
			return finalizeWorkSet(mainSet, "subtitle_main_title_fallback")
		}
	}

	// Secondary evidence on unseeded stores: de<->of particle folding and ", or," alternate titles.
	qDeOf, hasQDeOf := FoldDeOfCanonical(rc.exactTitle)
	qAlts := FoldedAlternateTitles(rc.workTitle)
	secSet := make(map[uint32]struct{})
	for _, w := range pool {
		if !candOK(w) {
			continue
		}
		matched := false
		for _, t := range workTitles(w) {
			ft := FoldMatch(t)
			if hasQDeOf {
				if cDeOf, ok := FoldDeOfCanonical(ft); ok && cDeOf == qDeOf {
					matched = true
					break
				}
			}
			if slices.Contains(qAlts, ft) {
				matched = true
				break
			}
			if slices.Contains(FoldedAlternateTitles(t), rc.exactTitle) {
				matched = true
				break
			}
		}
		if matched {
			secSet[w.ID] = struct{}{}
		}
	}
	if len(secSet) > 0 {
		return finalizeWorkSet(secSet, "secondary_title_alias")
	}

	return titleResolveOutcome{}
}

func (c *Catalog) resolveTitleOnly(data importData, rc resolveContext, idInfo classifiedImportIDs) titleResolveOutcome {
	var hasGolden bool
	var out titleResolveOutcome
	c.st.ViewCatalog(func(cv store.CatalogView) {
		hasGolden = cv.TitleAliasCount() > 0
		if hasGolden {
			out = resolveTitleAliasesV2InView(cv, rc)
		}
	})
	if hasGolden {
		return out
	}
	return c.resolveTitleUnseededFallback(data, rc, idInfo)
}

func contributorsSubsetOf(want, have []model.Contributor) bool {
	if len(want) == 0 {
		return true
	}
	for _, wc := range want {
		found := false
		for _, hc := range have {
			if strings.EqualFold(wc.Name, hc.Name) && strings.EqualFold(wc.Role, hc.Role) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func hasRichEditionDelta(refEd model.Edition, data importData, idInfo classifiedImportIDs) bool {
	ed := data.Edition
	if idInfo.class == idClassValidISBN && idInfo.isbn13 != "" && idInfo.isbn13 != refEd.ISBN13 {
		return true
	}
	if idInfo.class == idClassUnsupportedASIN && idInfo.asin != "" && idInfo.asin != refEd.ASIN {
		return true
	}
	if ed.Format != model.FormatAudiobook && ed.PageCount != 0 && ed.PageCount != refEd.PageCount {
		return true
	}
	if ed.AudioSeconds != 0 && ed.AudioSeconds != refEd.AudioSeconds {
		return true
	}
	if ed.Publisher != "" && !strings.EqualFold(ed.Publisher, refEd.Publisher) {
		return true
	}
	if ed.PublishYear != 0 && ed.PublishYear != refEd.PublishYear {
		return true
	}
	if ed.Abridged != model.AbridgedUnknown && ed.Abridged != refEd.Abridged {
		return true
	}
	if len(ed.Contributors) > 0 && !contributorsSubsetOf(ed.Contributors, refEd.Contributors) {
		return true
	}
	return false
}

func editionDeltaEqual(a, b model.Edition) bool {
	return a.WorkID == b.WorkID &&
		a.OwnerUserID == b.OwnerUserID &&
		a.Flags == b.Flags &&
		a.Format == b.Format &&
		a.Abridged == b.Abridged &&
		a.ISBN13 == b.ISBN13 &&
		a.ISBN10 == b.ISBN10 &&
		a.ASIN == b.ASIN &&
		a.GoodreadsID == b.GoodreadsID &&
		a.PageCount == b.PageCount &&
		a.AudioSeconds == b.AudioSeconds &&
		a.Publisher == b.Publisher &&
		a.PublishYear == b.PublishYear &&
		slices.Equal(a.Contributors, b.Contributors)
}

// attachToGlobalWork attaches userID to an immutable global L1 work without
// ever mutating global L1 works, global ReferenceEditions, or global aliases:
//   - If the work has a ReferenceEdition (Golden v2) and the CSV row supplies
//     format/translator-only metadata, attaches to ReferenceEdition + FormatOverride.
//   - If the work has a ReferenceEdition (or Golden v2 alias tables) and the row
//     supplies rich edition deltas (distinct ISBN-13/ASIN, PageCount, AudioSeconds,
//     Publisher, PublishYear, Abridged, Contributors), mints or reuses a sparse
//     user-local EditionDelta (OwnerUserID=userID, Flags=EditionFlagDelta, empty CoverSHA256).
//   - On unseeded unit-test works without a ReferenceEdition, picks a matching
//     format edition when no unresolved identifier is present, or attaches work-only.
func (c *Catalog) attachToGlobalWork(userID uint32, work model.Work, data importData, idInfo classifiedImportIDs) (model.Edition, model.Format, bool, error) {
	var (
		refEd     model.Edition
		hasRef    bool
		hasGolden bool
	)
	c.st.ViewCatalog(func(cv store.CatalogView) {
		hasGolden = cv.TitleAliasCount() > 0 || cv.ISBNAliasCount() > 0
		if refID := cv.ReferenceEditionID(work.ID); refID != 0 {
			refEd, hasRef = cv.GetEdition(refID)
		}
	})

	if !hasRef && !hasGolden {
		// Unseeded legacy test store without ReferenceEdition.
		if idInfo.class == idClassValidISBN || idInfo.class == idClassUnsupportedASIN {
			return model.Edition{}, data.Edition.Format, true, nil
		}
		ed := c.pickMatchingFormatEdition(work.ID, data.Edition.Format)
		var fmtOverride model.Format
		if ed.ID == 0 {
			fmtOverride = data.Edition.Format
		}
		return ed, fmtOverride, false, nil
	}

	if userID == 0 || !hasRichEditionDelta(refEd, data, idInfo) {
		var fmtOverride model.Format
		if data.Edition.Format != model.FormatUnknown && data.Edition.Format != refEd.Format {
			fmtOverride = data.Edition.Format
		}
		return refEd, fmtOverride, false, nil
	}

	deltaFormat := data.Edition.Format
	if deltaFormat == model.FormatUnknown {
		deltaFormat = refEd.Format
	}
	delta := model.Edition{
		WorkID:             work.ID,
		OwnerUserID:        userID,
		Flags:              model.EditionFlagDelta,
		Format:             deltaFormat,
		Abridged:           data.Edition.Abridged,
		GoodreadsID:        idInfo.goodreadsID,
		AudioSeconds:       data.Edition.AudioSeconds,
		Publisher:          data.Edition.Publisher,
		PublishYear:        data.Edition.PublishYear,
		Contributors:       slices.Clone(data.Edition.Contributors),
		CoverSHA256:        [32]byte{},
		OpenLibraryCoverID: 0,
	}
	if delta.Format != model.FormatAudiobook {
		delta.PageCount = data.Edition.PageCount
	}
	if idInfo.class == idClassValidISBN {
		delta.ISBN13 = idInfo.isbn13
		delta.ISBN10 = idInfo.isbn10
	}
	if idInfo.asin != "" {
		delta.ASIN = idInfo.asin
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var existing model.Edition
	c.st.ViewCatalog(func(cv store.CatalogView) {
		for _, cand := range cv.ListEditionsForUser(work.ID, userID) {
			if cand.OwnerUserID == userID && cand.Flags == model.EditionFlagDelta && editionDeltaEqual(cand, delta) {
				existing = cand
				break
			}
		}
	})
	if existing.ID != 0 {
		return existing, model.FormatUnknown, false, nil
	}

	saved, err := c.st.PutEdition(delta)
	if err != nil {
		return model.Edition{}, model.FormatUnknown, false, err
	}
	return saved, model.FormatUnknown, false, nil
}

func truncatePayloadField(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func (c *Catalog) enqueueCatalogSubmission(userID uint32, kind model.SubmissionKind, workID, editionID uint32, payload any) {
	if userID == 0 || workID == 0 {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > model.MaxSubmissionPayloadBytes {
		return
	}
	now := c.opts.Now().Unix()
	_, _ = c.st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:      userID,
		Kind:        kind,
		Status:      model.SubmissionOpen,
		WorkID:      workID,
		EditionID:   editionID,
		PayloadJSON: string(raw),
		CreatedAt:   now,
		UpdatedAt:   now,
	})
}

func (c *Catalog) enqueueUnverifiedISBNAliasSubmission(userID, workID uint32, idInfo classifiedImportIDs, data importData, method string) {
	if idInfo.class != idClassValidISBN || idInfo.isbn13 == "" {
		return
	}
	c.enqueueCatalogSubmission(userID, model.SubmissionUnverifiedISBNAlias, workID, 0, struct {
		ISBN13    string `json:"isbn13"`
		ISBN10    string `json:"isbn10,omitempty"`
		RawTitle  string `json:"raw_title,omitempty"`
		RawAuthor string `json:"raw_author,omitempty"`
		Method    string `json:"method,omitempty"`
	}{
		ISBN13:    idInfo.isbn13,
		ISBN10:    idInfo.isbn10,
		RawTitle:  truncatePayloadField(data.RawTitle, 256),
		RawAuthor: truncatePayloadField(data.RawAuthors, 256),
		Method:    method,
	})
}

func (c *Catalog) enqueueNewWorkSubmission(userID, workID, editionID uint32, rawOLKey string, rec olarchive.WorkRecord, isbn13, method string) {
	authors := cleanStrings(rec.Authors)
	if len(authors) > 6 {
		authors = authors[:6]
	}
	for i, a := range authors {
		authors[i] = truncatePayloadField(a, 128)
	}
	c.enqueueCatalogSubmission(userID, model.SubmissionNewWork, workID, editionID, struct {
		OLWorkKey string   `json:"ol_work_key,omitempty"`
		Title     string   `json:"title,omitempty"`
		Authors   []string `json:"authors,omitempty"`
		ISBN13    string   `json:"isbn13,omitempty"`
		Method    string   `json:"method,omitempty"`
	}{
		OLWorkKey: truncatePayloadField(rawOLKey, 64),
		Title:     truncatePayloadField(model.NormalizeWhitespace(rec.Title), 256),
		Authors:   authors,
		ISBN13:    isbn13,
		Method:    method,
	})
}

func authorMatchAnyNoHon(rowNoHon []string, recAuthors []string) bool {
	if len(rowNoHon) == 0 || len(recAuthors) == 0 {
		return false
	}
	for _, ra := range rowNoHon {
		for _, ca := range recAuthors {
			cnh := FoldMatch(StripAuthorHonorific(ca))
			if AuthorPairFullNameMatch(ra, cnh) {
				return true
			}
		}
	}
	return false
}

func surnameShareAny(rowNoHon, recAuthors []string) bool {
	if len(rowNoHon) == 0 || len(recAuthors) == 0 {
		return true
	}
	for _, ra := range rowNoHon {
		rt := strings.Fields(ra)
		if len(rt) == 0 {
			continue
		}
		for _, ca := range recAuthors {
			ct := strings.Fields(FoldMatch(StripAuthorHonorific(ca)))
			if len(ct) > 0 && rt[len(rt)-1] == ct[len(ct)-1] {
				return true
			}
		}
	}
	return false
}

func titleStrongMatch(rowTitle, recTitle string) bool {
	rt := FoldMatch(rowTitle)
	ct := FoldMatch(recTitle)
	if rt == "" || ct == "" {
		return false
	}
	if rt == ct {
		return true
	}
	if sr, ok := StripLeadingTheFolded(rt); ok && sr == ct {
		return true
	}
	if sc, ok := StripLeadingTheFolded(ct); ok && rt == sc {
		return true
	}
	if nr, ok := StripGenericSubtitleDescriptor(rowTitle); ok && FoldMatch(nr) == ct {
		return true
	}
	if er := FoldMatch(service.StripEditionNoise(rowTitle)); er != "" && er == ct {
		return true
	}
	if ec := FoldMatch(service.StripEditionNoise(recTitle)); ec != "" && rt == ec {
		return true
	}
	return false
}

const l2ColdSearchLimit = 200

func (c *Catalog) evalISBNDisagreement(data importData, rc resolveContext, idInfo classifiedImportIDs, targetWork model.Work, baseDisagree bool, baseMsg string) (bool, string) {
	disagree, msg := baseDisagree, baseMsg
	titleRes := c.resolveTitleOnly(data, rc, idInfo)
	if titleRes.status == model.ImportRowMatched && titleRes.workID != targetWork.ID {
		disagree = true
		msg = appendDisagreementMsg(msg, fmt.Sprintf("isbn_vs_title:%d!=%d", targetWork.ID, titleRes.workID))
	} else if titleRes.status == 0 && !authorsCompatibleWithWork(rc.noHonAuthors, targetWork.Authors) {
		disagree = true
		msg = appendDisagreementMsg(msg, "isbn_author_mismatch")
	}
	return disagree, msg
}

// precheckImportDisagreement runs a fast, read-only Step 0 + ISBN disagreement
// check during Pass 1 before ImportRow.RawJSON is persisted (since store.putImportRow
// treats RawJSON as immutable once written).
func (c *Catalog) precheckImportDisagreement(data *importData) {
	idInfo := classifyImportIdentifiers(*data)
	data.IDStatus = string(idInfo.class)
	if idInfo.disagreement {
		data.Disagreement = true
		data.DisagreementMsg = idInfo.disagreementMsg
		return
	}
	if idInfo.class != idClassValidISBN {
		return
	}
	rc := prepareResolveContext(*data)
	var targetWork model.Work
	if m, ok := c.localISBN(idInfo.isbn13); ok {
		c.st.ViewCatalog(func(cv store.CatalogView) {
			effID, _ := applyOverrideToResolvedWork(cv, m.WorkID, rc)
			targetWork, _ = cv.GetWork(effID)
		})
	} else if idInfo.isbn13Num != 0 {
		c.st.ViewCatalog(func(cv store.CatalogView) {
			if wid, ok := cv.LookupISBNAlias(idInfo.isbn13Num); ok {
				effID, _ := applyOverrideToResolvedWork(cv, wid, rc)
				targetWork, _ = cv.GetWork(effID)
			}
		})
	}
	if targetWork.ID != 0 {
		data.Disagreement, data.DisagreementMsg = c.evalISBNDisagreement(*data, rc, idInfo, targetWork, data.Disagreement, data.DisagreementMsg)
		return
	}
	// Only consult L2 ISBN disagreement when Steps 1-3 return unresolved (never on Golden resolved/ambiguous).
	if c.opts.OLArchive == nil {
		return
	}
	if titleRes := c.resolveTitleOnly(*data, rc, idInfo); titleRes.status != 0 {
		return
	}
	if rec, _, ok, err := c.archiveLookupISBNRaw(idInfo.isbn13); err == nil && ok && rec.OLWorkNum != 0 {
		if !surnameShareAny(rc.noHonAuthors, rec.Authors) {
			data.Disagreement = true
			data.DisagreementMsg = appendDisagreementMsg(data.DisagreementMsg, "l2_isbn_author_mismatch")
		}
	}
}

func (c *Catalog) findUserLocalWorkPair(userID uint32, olKey string) (userLocalWorkPair, bool) {
	w, ok := c.st.FindUserWorkByKey(userID, olKey)
	if !ok {
		return userLocalWorkPair{}, false
	}
	var ed model.Edition
	c.st.ViewCatalog(func(cv store.CatalogView) {
		if refID := cv.ReferenceEditionIDForUser(w.ID, userID); refID != 0 {
			ed, _ = cv.GetEditionForUser(refID, userID)
		} else if eds := cv.ListEditionsForUser(w.ID, userID); len(eds) > 0 {
			ed = eds[0]
		}
	})
	return userLocalWorkPair{work: w, ed: ed}, true
}

func privateWorkMatchResult(
	route, method string,
	work model.Work,
	ed model.Edition,
	data importData,
	idInfo classifiedImportIDs,
	disagree bool,
	disagreeMsg string,
) importMatchResult {
	var fmtOv model.Format
	if data.Edition.Format != model.FormatUnknown && ed.Format != model.FormatUnknown && data.Edition.Format != ed.Format {
		fmtOv = data.Edition.Format
	}
	return importMatchResult{
		route:           route,
		method:          method,
		work:            work,
		ed:              ed,
		formatOverride:  fmtOv,
		status:          model.ImportRowMatched,
		idClass:         idInfo.class,
		disagreement:    disagree,
		disagreementMsg: disagreeMsg,
		done:            true,
	}
}

// resolveUserLocalByIdentifier checks userID's private editions ONLY after global
// L1 (Steps 1-3) and Step 4 L2 returned unresolved, so private editions can never
// shadow Golden L1 precedence or D'Artagnan key_overrides. Multi-work matches
// return ImportRowAmbiguous deterministically.
func (c *Catalog) resolveUserLocalByIdentifier(
	userID uint32,
	data importData,
	rc resolveContext,
	idInfo classifiedImportIDs,
) (importMatchResult, error) {
	if userID == 0 {
		return importMatchResult{}, nil
	}
	var isbn13, isbn10 string
	if idInfo.class == idClassValidISBN {
		isbn13, isbn10 = idInfo.isbn13, idInfo.isbn10
	}
	if isbn13 == "" && isbn10 == "" && idInfo.asin == "" && idInfo.goodreadsID == "" {
		return importMatchResult{}, nil
	}
	cands := c.st.FindUserEditionsByIdentifier(userID, isbn13, isbn10, idInfo.asin, idInfo.goodreadsID)
	if len(cands) == 0 {
		return importMatchResult{}, nil
	}
	rowCheckEd := data.Edition
	rowCheckEd.ISBN13, rowCheckEd.ISBN10, rowCheckEd.ASIN = isbn13, isbn10, idInfo.asin

	byWork := make(map[uint32]model.Edition, 2)
	for _, ed := range cands {
		if editionIdentifiersConflict(rowCheckEd, ed) {
			continue
		}
		prev, exists := byWork[ed.WorkID]
		if !exists || (data.Edition.Format != model.FormatUnknown && ed.Format == data.Edition.Format && prev.Format != data.Edition.Format) {
			byWork[ed.WorkID] = ed
		}
	}
	if len(byWork) == 0 {
		return importMatchResult{}, nil
	}
	if len(byWork) > 1 {
		return importMatchResult{
			status:          model.ImportRowAmbiguous,
			method:          "user_local_ambiguous",
			idClass:         idInfo.class,
			disagreement:    idInfo.disagreement,
			disagreementMsg: idInfo.disagreementMsg,
			done:            true,
		}, nil
	}
	var wid uint32
	var matchedEd model.Edition
	for id, ed := range byWork {
		wid, matchedEd = id, ed
	}
	var (
		work   model.Work
		l1Work model.Work
		ovRule string
	)
	c.st.ViewCatalog(func(cv store.CatalogView) {
		w, ok := cv.GetWorkForUser(wid, userID)
		if !ok {
			return
		}
		work = w
		if w.Key != "" {
			if l1ID, rule, ok := resolveKeyWithOverrides(cv, w.Key, rc); ok {
				l1Work, _ = cv.GetWork(l1ID)
				ovRule = rule
			}
		}
	})
	if l1Work.ID != 0 {
		ed, fmtOv, forceWorkOnly, err := c.attachToGlobalWork(userID, l1Work, data, idInfo)
		if err != nil {
			return importMatchResult{}, err
		}
		route := "l1_identifier"
		if ovRule != "" {
			route = "dartagnan"
			if ed.ID == 0 {
				forceWorkOnly = true
			}
		}
		return importMatchResult{
			route:           route,
			method:          first(ovRule, "key_override"),
			work:            l1Work,
			ed:              ed,
			formatOverride:  fmtOv,
			forceWorkOnly:   forceWorkOnly,
			status:          model.ImportRowMatched,
			idClass:         idInfo.class,
			disagreement:    idInfo.disagreement,
			disagreementMsg: idInfo.disagreementMsg,
			done:            true,
		}, nil
	}
	if work.ID == 0 {
		return importMatchResult{}, nil
	}
	return privateWorkMatchResult("l1_identifier", "user_local_edition", work, matchedEd, data, idInfo, idInfo.disagreement, idInfo.disagreementMsg), nil
}

// resolveImportRowV2 executes the clean 4-step Golden v2 CSV import pipeline:
//
//	Step 0: Classify Goodreads/StoryGraph identifiers (none, unsupported_asin,
//	        invalid, row_conflict, valid_isbn).
//	Step 1: Concrete global L1 editions_by_isbn[isbn] (+ ASIN/GoodreadsID),
//	        checking conditional key_overrides BEFORE merged canonicalization.
//	Step 2: Immutable global isbn_aliases[isbn] -> attach via ReferenceEdition
//	        + FormatOverride or user-local sparse EditionDelta.
//	Step 3: Golden title_aliases 7-step deterministic ladder (or compact
//	        unseeded L1 scan when TitleAliasCount()==0), strict ambiguity on
//	        >=2 hits, and best-effort SubmissionUnverifiedISBNAlias for
//	        valid_unknown ISBNs.
//	Step 4: Restricted L2 ol-archive.bin ONLY when Steps 1-3 returned unresolved
//	        (never on resolved or ambiguous), checking key_overrides BEFORE
//	        merged_keys, attaching to L1 if owned, else creating/reusing a private
//	        user-local Work + single ReferenceEdition (zero global L1 mutation,
//	        zero sibling promotion, zero artwork scraping, zero L3 HTTP) and
//	        enqueuing SubmissionNewWork; followed by user-local private edition
//	        reuse if both global L1 and L2 missed.
func (c *Catalog) resolveImportRowV2(userID uint32, data importData, localCache map[string]userLocalWorkPair) (importMatchResult, error) {
	// Step 0: Identifier classification.
	idInfo := classifyImportIdentifiers(data)
	rc := prepareResolveContext(data)

	// Step 1: Concrete global L1 editions_by_isbn[isbn] (+ ASIN / GoodreadsID).
	if idInfo.class == idClassValidISBN || idInfo.asin != "" || idInfo.goodreadsID != "" {
		var (
			primary       model.Edition
			hasPrimary    bool
			conflict      bool
			matchedByISBN bool
		)
		rowCheckEd := data.Edition
		if idInfo.class == idClassValidISBN {
			rowCheckEd.ISBN13 = idInfo.isbn13
			rowCheckEd.ISBN10 = idInfo.isbn10
		} else {
			rowCheckEd.ISBN13 = ""
			rowCheckEd.ISBN10 = ""
		}
		rowCheckEd.ASIN = idInfo.asin
		checkCand := func(cand model.Edition, ok, isISBN bool) {
			if !ok || conflict {
				return
			}
			if editionIdentifiersConflict(rowCheckEd, cand) {
				conflict = true
				return
			}
			if !hasPrimary {
				primary = cand
				hasPrimary = true
				matchedByISBN = isISBN
				return
			}
			if cand.WorkID != primary.WorkID {
				conflict = true
			}
		}
		if idInfo.class == idClassValidISBN {
			if m, ok := c.localISBN(idInfo.isbn13); ok {
				checkCand(m, true, true)
			}
			if idInfo.isbn10 != "" {
				if m, ok := c.localISBN(idInfo.isbn10); ok {
					checkCand(m, true, true)
				}
			}
		}
		if idInfo.asin != "" {
			if m, ok := c.st.FindEditionByASIN(idInfo.asin); ok {
				checkCand(m, true, false)
			}
		}
		if idInfo.goodreadsID != "" {
			if m, ok := c.st.FindEditionByGoodreadsID(idInfo.goodreadsID); ok {
				checkCand(m, true, false)
			}
		}
		if conflict {
			return importMatchResult{status: model.ImportRowAmbiguous, idClass: idInfo.class, done: true}, nil
		}
		if hasPrimary {
			// If matched only via ASIN/GoodreadsID while an explicit valid ISBN resolves
			// in L1 isbn_aliases to a different work, stay Ambiguous instead of silently fusing.
			if !matchedByISBN && idInfo.class == idClassValidISBN && idInfo.isbn13Num != 0 {
				var aliasConflict bool
				c.st.ViewCatalog(func(cv store.CatalogView) {
					if aliasWID, ok := cv.LookupISBNAlias(idInfo.isbn13Num); ok && aliasWID != primary.WorkID {
						aliasConflict = true
					}
				})
				if aliasConflict {
					return importMatchResult{status: model.ImportRowAmbiguous, idClass: idInfo.class, done: true}, nil
				}
			}
			// Check conditional key_overrides BEFORE merged canonicalization.
			var targetWork model.Work
			var overridden bool
			var ovRule string
			c.st.ViewCatalog(func(cv store.CatalogView) {
				effID, rule := applyOverrideToResolvedWork(cv, primary.WorkID, rc)
				if effID != primary.WorkID {
					overridden = true
					ovRule = rule
				}
				targetWork, _ = cv.GetWork(effID)
			})
			if targetWork.ID != 0 {
				disagree, msg := c.evalISBNDisagreement(data, rc, idInfo, targetWork, idInfo.disagreement, idInfo.disagreementMsg)
				if overridden {
					ed, fmtOv, forceWorkOnly, err := c.attachToGlobalWork(userID, targetWork, data, idInfo)
					if err != nil {
						return importMatchResult{}, err
					}
					return importMatchResult{
						route:           "dartagnan",
						method:          first(ovRule, "key_override"),
						work:            targetWork,
						ed:              ed,
						formatOverride:  fmtOv,
						forceWorkOnly:   forceWorkOnly,
						status:          model.ImportRowMatched,
						idClass:         idInfo.class,
						disagreement:    disagree,
						disagreementMsg: msg,
						done:            true,
					}, nil
				}
				return privateWorkMatchResult("l1_identifier", "editions_by_isbn", targetWork, primary, data, idInfo, disagree, msg), nil
			}
		}
	}

	// Step 2: Immutable global isbn_aliases[isbn].
	if idInfo.class == idClassValidISBN && idInfo.isbn13Num != 0 {
		var targetWork model.Work
		var ovRule string
		c.st.ViewCatalog(func(cv store.CatalogView) {
			if wid, ok := cv.LookupISBNAlias(idInfo.isbn13Num); ok {
				effID, rule := applyOverrideToResolvedWork(cv, wid, rc)
				ovRule = rule
				targetWork, _ = cv.GetWork(effID)
			}
		})
		if targetWork.ID != 0 {
			disagree, msg := c.evalISBNDisagreement(data, rc, idInfo, targetWork, idInfo.disagreement, idInfo.disagreementMsg)
			ed, fmtOv, forceWorkOnly, err := c.attachToGlobalWork(userID, targetWork, data, idInfo)
			if err != nil {
				return importMatchResult{}, err
			}
			method := "unambiguous_isbn"
			if ovRule != "" {
				method = ovRule
			}
			return importMatchResult{
				route:           "l1_isbn_alias",
				method:          method,
				work:            targetWork,
				ed:              ed,
				formatOverride:  fmtOv,
				forceWorkOnly:   forceWorkOnly,
				status:          model.ImportRowMatched,
				idClass:         idInfo.class,
				disagreement:    disagree,
				disagreementMsg: msg,
				done:            true,
			}, nil
		}
	}

	// Step 3: Fallthrough to Golden title_aliases (7-step resolver2b ladder) for
	// valid_unknown ISBN, missing, invalid, row_conflict, or unsupported_asin.
	titleRes := c.resolveTitleOnly(data, rc, idInfo)
	if titleRes.status == model.ImportRowAmbiguous {
		// STRICT: never consult Step 4 L2 on Golden ambiguous rows!
		return importMatchResult{
			status:          model.ImportRowAmbiguous,
			method:          "ambiguous",
			idClass:         idInfo.class,
			disagreement:    idInfo.disagreement,
			disagreementMsg: idInfo.disagreementMsg,
			done:            true,
		}, nil
	}
	if titleRes.status == model.ImportRowMatched && titleRes.workID != 0 {
		targetWork, ok := c.st.GetWork(titleRes.workID)
		if ok {
			ed, fmtOv, forceWorkOnly, err := c.attachToGlobalWork(userID, targetWork, data, idInfo)
			if err != nil {
				return importMatchResult{}, err
			}
			// Organic unverified ISBN evidence: never mutate global isbn_aliases;
			// enqueue best-effort SubmissionUnverifiedISBNAlias instead.
			if idInfo.class == idClassValidISBN {
				c.enqueueUnverifiedISBNAliasSubmission(userID, targetWork.ID, idInfo, data, titleRes.method)
			}
			route := "l1_title"
			if titleRes.method == "dartagnan_title_alias" {
				route = "dartagnan"
				if ed.ID == 0 {
					forceWorkOnly = true
				}
			}
			return importMatchResult{
				route:           route,
				method:          titleRes.method,
				work:            targetWork,
				ed:              ed,
				formatOverride:  fmtOv,
				forceWorkOnly:   forceWorkOnly,
				status:          model.ImportRowMatched,
				idClass:         idInfo.class,
				disagreement:    idInfo.disagreement,
				disagreementMsg: idInfo.disagreementMsg,
				done:            true,
			}, nil
		}
	}

	// Step 4: Restricted L2 (ol-archive.bin) ONLY when Steps 1-3 returned unresolved.
	// Zero L3 remote HTTP, zero global L1 mutation, zero sibling promotion, zero artwork scraping.
	if userID != 0 && c.opts.OLArchive != nil {
		res, err := c.resolveStep4RestrictedL2(userID, data, rc, idInfo, localCache)
		if err != nil {
			return importMatchResult{}, err
		}
		if res.done {
			return res, nil
		}
	}

	// User-local private edition reuse ONLY after global L1 and L2 missed.
	if userID != 0 {
		res, err := c.resolveUserLocalByIdentifier(userID, data, rc, idInfo)
		if err != nil {
			return importMatchResult{}, err
		}
		if res.done {
			return res, nil
		}
	}

	return importMatchResult{
		status:          model.ImportRowUnmatched,
		method:          "unresolved",
		idClass:         idInfo.class,
		disagreement:    idInfo.disagreement,
		disagreementMsg: idInfo.disagreementMsg,
		done:            true,
	}, nil
}

func (c *Catalog) resolveStep4RestrictedL2(
	userID uint32,
	data importData,
	rc resolveContext,
	idInfo classifiedImportIDs,
	localCache map[string]userLocalWorkPair,
) (importMatchResult, error) {
	var (
		foundRec   olarchive.WorkRecord
		foundEdNum uint32
		found      bool
		method     string
		route      string
		disagree   = idInfo.disagreement
		disagreeM  = idInfo.disagreementMsg
	)

	// 4a: Raw ISBN-13 lookup in OLA1 archive.
	if idInfo.class == idClassValidISBN && idInfo.isbn13 != "" {
		rec, edNum, ok, err := c.archiveLookupISBNRaw(idInfo.isbn13)
		if err != nil {
			return importMatchResult{}, err
		}
		if ok && rec.OLWorkNum != 0 {
			foundRec = rec
			foundEdNum = edNum
			found = true
			method = "l2_isbn"
			route = "l2_isbn"
			if !surnameShareAny(rc.noHonAuthors, rec.Authors) {
				disagree = true
				disagreeM = appendDisagreementMsg(disagreeM, "l2_isbn_author_mismatch")
			}
		}
	}

	// 4b: Cold title+author search strictly filtered by !IsStrictDerivativeTitle,
	// AuthorPairFullNameMatch, and titleStrongMatch (>1 hit -> ImportRowAmbiguous).
	if !found && len(rc.noHonAuthors) > 0 && rc.workTitle != "" && !rc.isDeriv && !IsStrictDerivativeTitle(rc.workTitle) {
		q := CleanSearchTitle(rc.workTitle) + " " + rc.noHonAuthors[0]
		recs, err := c.archiveSearchColdRaw(q, l2ColdSearchLimit)
		if err != nil {
			return importMatchResult{}, err
		}
		var strong []olarchive.WorkRecord
		seenNum := make(map[uint32]bool)
		for _, rec := range recs {
			if rec.OLWorkNum == 0 || seenNum[rec.OLWorkNum] {
				continue
			}
			if IsStrictDerivativeTitle(rec.Title) {
				continue
			}
			if !authorMatchAnyNoHon(rc.noHonAuthors, rec.Authors) {
				continue
			}
			if titleStrongMatch(rc.workTitle, rec.Title) {
				seenNum[rec.OLWorkNum] = true
				strong = append(strong, rec)
			}
		}
		if len(strong) > 1 {
			return importMatchResult{
				status:          model.ImportRowAmbiguous,
				method:          "l2_ambiguous",
				idClass:         idInfo.class,
				disagreement:    disagree,
				disagreementMsg: disagreeM,
				done:            true,
			}, nil
		}
		if len(strong) == 1 {
			foundRec = strong[0]
			found = true
			method = "l2_cold_title_author"
			route = "l2_title"
		}
	}

	if !found {
		return importMatchResult{}, nil
	}

	rawOLKey := archiveWorkKey(foundRec.OLWorkNum)

	// 4c: Check raw olWorkKey against conditional key_overrides BEFORE merged_keys
	// canonicalization (Astra P1 #13). If L1 already owns this work, attach to it
	// directly with zero duplicate promotions and zero global L1 mutation.
	var (
		l1Work model.Work
		ovRule string
	)
	c.st.ViewCatalog(func(cv store.CatalogView) {
		if wid, rule, ok := resolveKeyWithOverrides(cv, rawOLKey, rc); ok {
			l1Work, _ = cv.GetWork(wid)
			ovRule = rule
		}
	})
	if l1Work.ID != 0 {
		ed, fmtOv, forceWorkOnly, err := c.attachToGlobalWork(userID, l1Work, data, idInfo)
		if err != nil {
			return importMatchResult{}, err
		}
		if idInfo.class == idClassValidISBN {
			c.enqueueUnverifiedISBNAliasSubmission(userID, l1Work.ID, idInfo, data, first(ovRule, method))
		}
		if ovRule != "" {
			route = "dartagnan"
			if ed.ID == 0 {
				forceWorkOnly = true
			}
		}
		return importMatchResult{
			route:           route,
			method:          first(ovRule, method),
			work:            l1Work,
			ed:              ed,
			formatOverride:  fmtOv,
			forceWorkOnly:   forceWorkOnly,
			status:          model.ImportRowMatched,
			idClass:         idInfo.class,
			disagreement:    disagree,
			disagreementMsg: disagreeM,
			done:            true,
		}, nil
	}

	// 4d: Genuinely absent from global L1 -> reuse or create private user-local Work
	// + single user-local ReferenceEdition (empty CoverSHA256, zero sibling promotion,
	// zero artwork scraping, zero global L1 mutation) and enqueue SubmissionNewWork.
	if userID == 0 {
		return importMatchResult{}, nil
	}

	if localCache != nil {
		if pair, ok := localCache[rawOLKey]; ok && pair.work.ID != 0 {
			return privateWorkMatchResult(route, method, pair.work, pair.ed, data, idInfo, disagree, disagreeM), nil
		}
	}

	if pair, ok := c.findUserLocalWorkPair(userID, rawOLKey); ok {
		if localCache != nil {
			localCache[rawOLKey] = pair
		}
		return privateWorkMatchResult(route, method, pair.work, pair.ed, data, idInfo, disagree, disagreeM), nil
	}

	localWork, localEd, localMeta := archiveWorkToUserLocal(userID, foundRec, foundEdNum, data)
	if err := localWork.Validate(); err != nil {
		return importMatchResult{}, nil
	}

	c.writeMu.Lock()
	if pair, ok := c.findUserLocalWorkPair(userID, rawOLKey); ok {
		c.writeMu.Unlock()
		if localCache != nil {
			localCache[rawOLKey] = pair
		}
		return privateWorkMatchResult(route, method, pair.work, pair.ed, data, idInfo, disagree, disagreeM), nil
	}
	savedWork, err := c.st.PutWork(localWork)
	if err != nil {
		c.writeMu.Unlock()
		return importMatchResult{}, err
	}
	if localMeta.Subtitle != "" || localMeta.Description != "" ||
		localMeta.SeriesName != "" || localMeta.SeriesPosition != "" || len(localMeta.Subjects) > 0 {
		localMeta.WorkID = savedWork.ID
		_ = c.st.PutWorkMeta(localMeta)
	}
	localEd.WorkID = savedWork.ID
	savedEd, err := c.st.PutEdition(localEd)
	c.writeMu.Unlock()
	if err != nil {
		return importMatchResult{}, err
	}

	if localCache != nil {
		localCache[rawOLKey] = userLocalWorkPair{work: savedWork, ed: savedEd}
	}

	c.enqueueNewWorkSubmission(userID, savedWork.ID, savedEd.ID, rawOLKey, foundRec, idInfo.isbn13, method)
	return privateWorkMatchResult(route, method, savedWork, savedEd, data, idInfo, disagree, disagreeM), nil
}
