package store

import (
	"bytes"
	"cmp"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"pagezero/internal/model"
)

const (
	searchDeltaLimit   = 4096
	searchPrefixLimit  = 128
	maxScoreCandidates = 4096
)

type vocabEntry struct {
	termOff uint32
	postOff uint32
	postLen uint32
	termLen uint16
	_       uint16
}

type titleHashEntry struct {
	hash   uint64
	workID uint32
}

type searchIndex struct {
	basePostings    []uint32
	baseVocab       []vocabEntry
	baseVocabBytes  []byte
	baseExactTitle  []titleHashEntry
	baseDocs        uint32
	deltaAdd        map[string][]uint32
	deltaExactTitle map[uint64][]uint32
	overridden      map[uint32]struct{}
	deltaDocs       int
}

func eastern(r rune) bool {
	return r >= utf8.RuneSelf && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
}

func normalizeRune(r rune) rune {
	r = unicode.ToLower(r)
	switch r {
	case 'á', 'à', 'â', 'ä', 'ã', 'å':
		return 'a'
	case 'أ', 'إ', 'آ', 'ٱ':
		return 'ا'
	case 'é', 'è', 'ê', 'ë':
		return 'e'
	case 'í', 'ì', 'î', 'ï', 'ı':
		return 'i'
	case 'ó', 'ò', 'ô', 'ö', 'õ', 'ø':
		return 'o'
	case 'ú', 'ù', 'û', 'ü':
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

func normalize(dst []byte, s string) []byte {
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
				if previous != 'w' {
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
			if previous != 'w' {
				previous = 0
			}
			continue
		}
		r = normalizeRune(r)
		var kind byte
		switch {
		case eastern(r):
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

func eachToken(phrase string, yield func(string)) {
	for phrase != "" {
		var field string
		field, phrase, _ = strings.Cut(phrase, " ")
		if field[0] < utf8.RuneSelf {
			yield(field)
			continue
		}
		r, width := utf8.DecodeRuneInString(field)
		if !eastern(r) || width == len(field) {
			yield(field)
			continue
		}
		for start, middle := 0, width; middle < len(field); {
			_, width = utf8.DecodeRuneInString(field[middle:])
			yield(field[start : middle+width])
			start, middle = middle, middle+width
		}
	}
}

func appendTokens(dst []string, phrase string) []string {
	eachToken(phrase, func(term string) { dst = append(dst, term) })
	return dst
}

func tokenize(s string) []string { return appendTokens(nil, string(normalize(nil, s))) }

func workTokens(dst []string, title string, authors []string) []string {
	dst = appendTokens(dst[:0], title)
	for _, author := range authors {
		dst = appendTokens(dst, string(normalize(nil, author)))
	}
	slices.Sort(dst)
	return slices.Compact(dst)
}

// titleHash hashes space-separated normalized tokens using FNV-1a.
func titleHash(phrase string) uint64 {
	const prime = 1099511628211
	h := uint64(14695981039346656037)
	space := false
	eachToken(phrase, func(term string) {
		if space {
			h = (h ^ ' ') * prime
		}
		space = true
		for i := range len(term) {
			h = (h ^ uint64(term[i])) * prime
		}
	})
	return h
}

func (x *searchIndex) add(term string, id uint32) {
	if len(term) > math.MaxUint16 {
		return
	}
	ids := x.deltaAdd[term]
	i := len(ids)
	if i > 0 && ids[i-1] >= id {
		var found bool
		i, found = slices.BinarySearch(ids, id)
		if found {
			return
		}
	}
	// Map assignment can replace the stored key, so clone on updates too.
	// This keeps dictionary keys from retaining the full normalized text.
	x.deltaAdd[strings.Clone(term)] = slices.Insert(ids, i, id)
}

func (s *Store) buildSearch() {
	x := &s.search
	x.deltaAdd = make(map[string][]uint32)
	x.deltaExactTitle = make(map[uint64][]uint32)
	x.overridden = make(map[uint32]struct{})
	x.baseExactTitle = make([]titleHashEntry, 0, len(s.works)-1)
	var tokens []string
	for _, w := range s.works[1:] {
		title := string(normalize(nil, w.Title))
		x.baseExactTitle = append(x.baseExactTitle, titleHashEntry{titleHash(title), w.ID})
		tokens = workTokens(tokens, title, w.Authors)
		for _, term := range tokens {
			x.add(term, w.ID)
		}
	}
	slices.SortFunc(x.baseExactTitle, compareTitleHashes)
	s.repackSearch()
}

// walMu serializes live changes and repacks. Open builds before publication.
func (s *Store) updateSearch(old, w model.Work) {
	s.searchMu.Lock()
	x := &s.search
	if old.ID == 0 {
		x.deltaDocs++
	} else {
		if old.ID <= x.baseDocs {
			if _, seen := x.overridden[old.ID]; !seen {
				x.overridden[old.ID] = struct{}{}
				x.deltaDocs++
			}
		}
		title := string(normalize(nil, old.Title))
		hash := titleHash(title)
		ids := x.deltaExactTitle[hash]
		if i := slices.Index(ids, old.ID); i >= 0 {
			if len(ids) == 1 {
				delete(x.deltaExactTitle, hash)
			} else {
				x.deltaExactTitle[hash] = slices.Delete(ids, i, i+1)
			}
		}
		for _, term := range workTokens(nil, title, old.Authors) {
			ids := x.deltaAdd[term]
			if i, ok := slices.BinarySearch(ids, old.ID); ok {
				if len(ids) == 1 {
					delete(x.deltaAdd, term)
				} else {
					x.deltaAdd[strings.Clone(term)] = slices.Delete(ids, i, i+1)
				}
			}
		}
	}
	title := string(normalize(nil, w.Title))
	hash := titleHash(title)
	x.deltaExactTitle[hash] = append(x.deltaExactTitle[hash], w.ID)
	for _, term := range workTokens(nil, title, w.Authors) {
		x.add(term, w.ID)
	}
	repack := x.deltaDocs >= searchDeltaLimit
	s.searchMu.Unlock()
	if repack {
		s.repackSearch()
	}
}

func (x *searchIndex) term(entry vocabEntry) []byte {
	return x.baseVocabBytes[entry.termOff : entry.termOff+uint32(entry.termLen)]
}

func (x *searchIndex) posting(entry vocabEntry) []uint32 {
	return x.basePostings[entry.postOff : entry.postOff+entry.postLen]
}

// appendLive appends up to n IDs from two sorted posting lists.
func (x *searchIndex) appendLive(dst, base, delta []uint32, n int) []uint32 {
	if len(x.overridden) == 0 && (len(base) == 0 || len(delta) == 0 || base[len(base)-1] < delta[0]) {
		take := min(n, len(base))
		return append(append(dst, base[:take]...), delta[:min(n-take, len(delta))]...)
	}
	start := len(dst)
	for _, id := range base {
		if len(dst)-start == n {
			return dst
		}
		if _, removed := x.overridden[id]; removed {
			continue
		}
		for len(delta) > 0 && delta[0] < id {
			dst, delta = append(dst, delta[0]), delta[1:]
			if len(dst)-start == n {
				return dst
			}
		}
		dst = append(dst, id)
	}
	return append(dst, delta[:min(n-(len(dst)-start), len(delta))]...)
}

func compareTitleHashes(a, b titleHashEntry) int { return cmp.Compare(a.hash, b.hash) }

func (x *searchIndex) repackExactTitles(docs uint32) []titleHashEntry {
	if len(x.deltaExactTitle) == 0 {
		return x.baseExactTitle
	}
	delta := make([]titleHashEntry, 0, x.deltaDocs)
	for hash, ids := range x.deltaExactTitle {
		for _, id := range ids {
			delta = append(delta, titleHashEntry{hash, id})
		}
	}
	slices.SortFunc(delta, compareTitleHashes)
	base := make([]titleHashEntry, 0, docs)
	for _, entry := range x.baseExactTitle {
		if _, removed := x.overridden[entry.workID]; removed {
			continue
		}
		for len(delta) > 0 && delta[0].hash < entry.hash {
			base, delta = append(base, delta[0]), delta[1:]
		}
		base = append(base, entry)
	}
	return append(base, delta...)
}

func (x *searchIndex) exactTitles(hash uint64) []uint32 {
	at := sort.Search(len(x.baseExactTitle), func(i int) bool { return x.baseExactTitle[i].hash >= hash })
	ids := slices.Clone(x.deltaExactTitle[hash])
	for _, entry := range x.baseExactTitle[at:] {
		if entry.hash != hash {
			break
		}
		if _, removed := x.overridden[entry.workID]; !removed {
			ids = append(ids, entry.workID)
		}
	}
	slices.Sort(ids)
	return ids
}

func (s *Store) repackSearch() {
	x := &s.search
	docs := uint32(len(s.works) - 1)
	if docs == x.baseDocs && x.deltaDocs == 0 {
		return
	}
	keys := make([]string, 0, len(x.deltaAdd))
	size, terms, termBytes := len(x.basePostings), len(x.baseVocab), len(x.baseVocabBytes)
	for term, ids := range x.deltaAdd {
		keys = append(keys, term)
		size += len(ids)
		if i := x.lowerBound(term); i == len(x.baseVocab) || string(x.term(x.baseVocab[i])) != term {
			terms++
			termBytes += len(term)
		}
	}
	slices.Sort(keys)
	next := searchIndex{
		baseDocs: docs, baseVocab: make([]vocabEntry, 0, terms), basePostings: make([]uint32, 0, size),
		baseVocabBytes: make([]byte, 0, termBytes), baseExactTitle: x.repackExactTitles(docs),
		deltaAdd: make(map[string][]uint32), deltaExactTitle: make(map[uint64][]uint32), overridden: make(map[uint32]struct{}),
	}
	base := x.baseVocab
	for len(base) > 0 || len(keys) > 0 {
		var entry vocabEntry
		var term []byte
		if len(base) > 0 && (len(keys) == 0 || string(x.term(base[0])) <= keys[0]) {
			entry, base = base[0], base[1:]
			term = x.term(entry)
		} else {
			term = []byte(keys[0])
		}
		var delta []uint32
		if len(keys) > 0 && keys[0] == string(term) {
			delta, keys = x.deltaAdd[keys[0]], keys[1:]
		}
		off := len(next.basePostings)
		next.basePostings = x.appendLive(next.basePostings, x.posting(entry), delta, math.MaxInt)
		if n := len(next.basePostings) - off; n > 0 {
			termOff := len(next.baseVocabBytes)
			if uint64(termOff)+uint64(len(term)) > math.MaxUint32 || uint64(len(next.basePostings)) > math.MaxUint32 {
				panic("search index exceeds uint32 arena capacity")
			}
			next.baseVocabBytes = append(next.baseVocabBytes, term...)
			next.baseVocab = append(next.baseVocab, vocabEntry{
				termOff: uint32(termOff), termLen: uint16(len(term)), postOff: uint32(off), postLen: uint32(n),
			})
		}
	}
	s.searchMu.Lock()
	s.search = next
	s.searchMu.Unlock()
}

func (x *searchIndex) lowerBound(term string) int {
	return sort.Search(len(x.baseVocab), func(i int) bool { return string(x.term(x.baseVocab[i])) >= term })
}

type queryTerm struct {
	term, prefixEnd string
}

func (x *searchIndex) candidates(q *queryTerm, last bool, limit int) []uint32 {
	term := q.term
	at := x.lowerBound(term)
	base := x.baseVocab[at:]
	var ids []uint32
	if len(base) > 0 && string(x.term(base[0])) == term {
		ids, base = x.posting(base[0]), base[1:]
	}
	delta := x.deltaAdd[term]
	owned := len(x.overridden) != 0 || len(delta) != 0
	if owned {
		ids = x.appendLive(nil, ids, delta, limit)
	}
	ids = ids[:min(len(ids), limit)]
	if (!last && len(ids) > 0) || utf8.RuneCountInString(term) < 3 {
		return ids
	}
	if r, _ := utf8.DecodeRuneInString(term); eastern(r) {
		return ids
	}
	var keys []string
	for key := range x.deltaAdd {
		if key != term && strings.HasPrefix(key, term) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	var end []byte
	for expanded := 0; expanded < searchPrefixLimit; {
		var entry vocabEntry
		var word []byte
		hasBase := len(base) > 0 && bytes.HasPrefix(x.term(base[0]), []byte(term))
		if hasBase && (len(keys) == 0 || string(x.term(base[0])) <= keys[0]) {
			entry, base = base[0], base[1:]
			word = x.term(entry)
		} else if len(keys) > 0 {
			word = []byte(keys[0])
		} else {
			break
		}
		var delta []uint32
		if len(keys) > 0 && keys[0] == string(word) {
			delta, keys = x.deltaAdd[keys[0]], keys[1:]
		}
		if len(ids) == limit {
			// Prefixes can still affect how the selected works score.
			var scratch [1]uint32
			if len(x.appendLive(scratch[:0], x.posting(entry), delta, 1)) == 0 {
				continue
			}
		} else {
			if !owned {
				ids, owned = slices.Clone(ids), true
			}
			n := len(ids)
			ids = x.appendLive(ids, x.posting(entry), delta, limit)
			if len(ids) == n {
				continue
			}
			if len(ids) >= limit {
				slices.Sort(ids)
				ids = slices.Compact(ids)
				ids = ids[:min(len(ids), limit)]
			}
		}
		end = word
		expanded++
	}
	if end != nil {
		q.prefixEnd = string(end)
		if owned && len(ids) < limit {
			slices.Sort(ids)
			ids = slices.Compact(ids)
		}
	}
	return ids
}

func (s *Store) searchCandidates(terms []queryTerm, phrase string, limit int) (ids, exact []uint32) {
	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	if limit > 0 {
		exact = s.search.exactTitles(titleHash(phrase))
	}
	cap := math.MaxInt
	if limit > 0 {
		cap = maxScoreCandidates
	}
	if len(terms) == 1 {
		// A borrowed slice always points into the immutable base.
		return s.search.candidates(&terms[0], true, cap), exact
	}
	sets := make([][]uint32, len(terms))
	for i := range terms {
		sets[i] = s.search.candidates(&terms[i], i == len(terms)-1, math.MaxInt)
		if len(sets[i]) == 0 {
			return nil, exact
		}
	}
	slices.SortFunc(sets, func(a, b []uint32) int { return cmp.Compare(len(a), len(b)) })
	ids = make([]uint32, 0, min(len(sets[0]), cap))
nextID:
	for _, id := range sets[0] {
		for i := 1; i < len(sets); i++ {
			at, found := slices.BinarySearch(sets[i], id)
			if at == len(sets[i]) {
				return ids, exact
			}
			sets[i] = sets[i][at:]
			if !found {
				continue nextID
			}
		}
		ids = append(ids, id)
		if len(ids) == cap {
			break
		}
	}
	return ids, exact
}

type searchHit struct {
	id   uint32
	rank [5]int // phrase, exact tokens, cross-field, title coverage, negative title length
}

func compareHits(a, b searchHit) int {
	for i, v := range a.rank {
		if v != b.rank[i] {
			return cmp.Compare(v, b.rank[i])
		}
	}
	return cmp.Compare(b.id, a.id)
}

// siftHit restores the min-heap after replacing a hit with a better one.
func siftHit(hits []searchHit, i int) {
	for child := 2*i + 1; child < len(hits); child = 2*i + 1 {
		if child+1 < len(hits) && compareHits(hits[child+1], hits[child]) < 0 {
			child++
		}
		if compareHits(hits[i], hits[child]) <= 0 {
			return
		}
		hits[i], hits[child] = hits[child], hits[i]
		i = child
	}
}

func hasWord(text, word []byte) bool {
	for start := 0; ; {
		i := bytes.Index(text[start:], word)
		if i < 0 {
			return false
		}
		i += start
		end := i + len(word)
		if (i == 0 || text[i-1] == ' ') && (end == len(text) || text[end] == ' ') {
			return true
		}
		start = i + 1
	}
}

func scoreWork(w model.Work, phrase []byte, terms []queryTerm, singleWord bool, title, author []byte, matched []byte) (searchHit, bool) {
	hit := searchHit{id: w.ID}
	name := normalize(title, w.Title)
	switch {
	case bytes.Equal(name, phrase):
		hit.rank[0] = 3
	case bytes.HasPrefix(name, phrase):
		hit.rank[0] = 2
	case bytes.Contains(name, phrase):
		hit.rank[0] = 1
	}
	hit.rank[4] = -utf8.RuneCountInString(w.Title)
	if singleWord {
		inTitle := hasWord(name, phrase)
		var inAuthor bool
		for _, a := range w.Authors {
			if hasWord(normalize(author, a), phrase) {
				inAuthor = true
				break
			}
		}
		if inTitle {
			hit.rank[3] = 1
			if inAuthor {
				hit.rank[2] = 1
			}
		}
		hit.rank[1] = 1
		return hit, inTitle || inAuthor
	}

	clear(matched)
	recordMatches := func(text string, field byte) {
		eachToken(text, func(word string) {
			for i, q := range terms {
				if word == q.term {
					matched[i] |= field | 4
				} else if word <= q.prefixEnd && strings.HasPrefix(word, q.term) {
					matched[i] |= field
				}
			}
		})
	}
	recordMatches(string(name), 1)
	for _, a := range w.Authors {
		recordMatches(string(normalize(author, a)), 2)
	}
	var fields byte
	for _, m := range matched {
		if m == 0 {
			return hit, false
		}
		fields |= m & 3
		hit.rank[1] += int(m >> 2)
		hit.rank[3] += int(m & 1)
	}
	if fields == 3 {
		hit.rank[2] = 1
	}
	return hit, true
}

// SearchWorks matches every query token across title and authors. With a positive
// limit it scores exact titles and up to maxScoreCandidates posting candidates.
// A query without tokens returns works in ID order.
func (s *Store) SearchWorks(query string, limit int) []model.Work {
	phrase := normalize(nil, query)
	normalized := string(phrase)
	tokens := appendTokens(nil, normalized)
	if len(tokens) == 0 {
		s.catalogMu.RLock()
		defer s.catalogMu.RUnlock()
		works := s.works[1:]
		if limit > 0 && limit < len(works) {
			works = works[:limit]
		}
		if len(works) == 0 {
			return nil
		}
		found := make([]model.Work, len(works))
		for i, w := range works {
			found[i] = cloneWork(w)
		}
		return found
	}
	terms := make([]queryTerm, len(tokens))
	for i, term := range tokens {
		if len(term) > math.MaxUint16 {
			return nil
		}
		terms[i].term = term
	}
	ids, exact := s.searchCandidates(terms, normalized, limit)
	count := len(ids) + len(exact)
	if count == 0 {
		return nil
	}

	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	if limit <= 0 || limit > count {
		limit = count
	}
	hits := make([]searchHit, 0, limit)
	matched := make([]byte, len(terms))
	var title, author [256]byte
	r, _ := utf8.DecodeRune(phrase)
	singleWord := len(terms) == 1 && terms[0].prefixEnd == "" && !eastern(r)
	consider := func(id uint32, exactOnly bool) bool {
		if !exists(id, len(s.works)) {
			return false
		}
		hit, ok := scoreWork(s.works[id], phrase, terms, singleWord, title[:], author[:], matched)
		if !ok || (exactOnly && hit.rank[0] != 3) {
			return false
		}
		if len(hits) < limit {
			hits = append(hits, hit)
			if len(hits) == limit && limit < count {
				for i := limit/2 - 1; i >= 0; i-- {
					siftHit(hits, i)
				}
			}
		} else if compareHits(hit, hits[0]) > 0 {
			hits[0] = hit
			siftHit(hits, 0)
		}
		return true
	}
	verified := exact[:0]
	for _, id := range exact {
		if consider(id, true) {
			verified = append(verified, id)
		}
	}
	for _, id := range ids {
		if _, alreadyScored := slices.BinarySearch(verified, id); !alreadyScored {
			consider(id, false)
		}
	}
	slices.SortFunc(hits, func(a, b searchHit) int { return compareHits(b, a) })
	var found []model.Work
	if len(hits) > 0 {
		found = make([]model.Work, len(hits))
		for i, hit := range hits {
			found[i] = cloneWork(s.works[hit.id])
		}
	}
	return found
}
