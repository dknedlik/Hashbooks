package store

import (
	"bytes"
	"cmp"
	"encoding/binary"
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
	postingSkipStride  = 128
)

type vocabEntry struct {
	termOff  uint32
	postOff  uint32
	docCount uint32
	termLen  uint16
	_        uint16
}

type titleHashEntry struct {
	hash   uint64
	workID uint32
}

type searchIndex struct {
	basePostings    []byte
	baseSkips       []postSkip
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

func normalize[T ~string | ~[]byte](dst []byte, s T) []byte {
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

		r, width := decodeRune(s[i:])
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

func decodeRune[T ~string | ~[]byte](s T) (rune, int) {
	// DecodeRuneInString reads at most UTFMax bytes.
	return utf8.DecodeRuneInString(string(s[:min(len(s), utf8.UTFMax)]))
}

func eachToken[T ~string | ~[]byte](phrase T, yield func(T)) {
	for len(phrase) > 0 {
		i := 0
		for i < len(phrase) && phrase[i] != ' ' {
			i++
		}
		field := phrase[:i]
		phrase = phrase[min(i+1, len(phrase)):]
		if field[0] < utf8.RuneSelf {
			yield(field)
			continue
		}
		r, width := decodeRune(field)
		if !eastern(r) || width == len(field) {
			yield(field)
			continue
		}
		for start, middle := 0, width; middle < len(field); {
			_, width = decodeRune(field[middle:])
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
func titleHash[T ~string | ~[]byte](phrase T) uint64 {
	h := uint64(fnvOffset)
	space := false
	eachToken(phrase, func(term T) {
		if space {
			h = (h ^ ' ') * fnvPrime
		}
		space = true
		for i := range len(term) {
			h = (h ^ uint64(term[i])) * fnvPrime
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

// Live updates hold walMu and searchMu.
func (s *Store) updateSearch(old, w model.Work) bool {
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
	return x.deltaDocs >= searchDeltaLimit
}

func (x *searchIndex) term(entry vocabEntry) []byte {
	return x.baseVocabBytes[entry.termOff : entry.termOff+uint32(entry.termLen)]
}

func (x *searchIndex) posting(i int) []byte {
	end := uint32(len(x.basePostings))
	if i+1 < len(x.baseVocab) {
		end = x.baseVocab[i+1].postOff
	}
	return x.basePostings[x.baseVocab[i].postOff:end]
}

// Checkpoints are sparse and sorted by byte offset across all posting lists.
type postSkip struct {
	off, id uint32 // offset of the next delta and the preceding work ID
}

func (x *searchIndex) postingSkips(i int, size int) []postSkip {
	entry := x.baseVocab[i]
	if entry.docCount <= postingSkipStride {
		return nil
	}
	start := sort.Search(len(x.baseSkips), func(j int) bool { return x.baseSkips[j].off > entry.postOff })
	endOff := entry.postOff + uint32(size)
	end := sort.Search(len(x.baseSkips)-start, func(j int) bool { return x.baseSkips[start+j].off >= endOff })
	return x.baseSkips[start : start+end]
}

type postIter struct {
	raw []byte
	id  uint32
}

func (p *postIter) next() bool {
	if len(p.raw) == 0 {
		return false
	}
	delta, n := uint64(p.raw[0]), 1
	if delta >= 128 {
		delta, n = binary.Uvarint(p.raw)
	}
	p.raw = p.raw[n:]
	p.id += uint32(delta)
	return true
}

type livePosts struct {
	base  postIter
	skips []postSkip
	end   uint32
	delta []uint32
	id    uint32
}

func (x *searchIndex) livePosting(at int, delta []uint32) livePosts {
	p := livePosts{delta: delta}
	if at >= 0 {
		p.base.raw = x.posting(at)
		p.end = x.baseVocab[at].postOff + uint32(len(p.base.raw))
		p.skips = x.postingSkips(at, len(p.base.raw))
	}
	p.next(x.overridden)
	return p
}

func (p *livePosts) next(removed map[uint32]struct{}) {
	if p.id == p.base.id {
		for {
			if !p.base.next() {
				p.base.id = 0
				break
			}
			if _, skip := removed[p.base.id]; !skip {
				break
			}
		}
	}
	p.id = p.base.id
	if len(p.delta) > 0 && (p.id == 0 || p.delta[0] <= p.id) {
		p.id, p.delta = p.delta[0], p.delta[1:]
	}
}

func compareTitleHashes(a, b titleHashEntry) int {
	if a.hash != b.hash {
		return cmp.Compare(a.hash, b.hash)
	}
	return cmp.Compare(a.workID, b.workID)
}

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
		for len(delta) > 0 && compareTitleHashes(delta[0], entry) < 0 {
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

// Incremental repacks copy unchanged compressed lists. A full rebuild here
// would repeatedly tokenize the entire catalog while importing new works.
func (s *Store) repackSearch() {
	x := &s.search
	docs := uint32(len(s.works) - 1)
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
	next := newSearchIndex(docs, terms, termBytes, size)
	next.baseExactTitle = x.repackExactTitles(docs)
	for i := 0; i < len(x.baseVocab) || len(keys) > 0; {
		at := -1
		var term []byte
		if i < len(x.baseVocab) && (len(keys) == 0 || string(x.term(x.baseVocab[i])) <= keys[0]) {
			at, term = i, x.term(x.baseVocab[i])
			i++
		} else {
			term = []byte(keys[0])
		}
		var delta []uint32
		if len(keys) > 0 && keys[0] == string(term) {
			delta, keys = x.deltaAdd[keys[0]], keys[1:]
		}
		if at >= 0 && len(delta) == 0 && len(x.overridden) == 0 {
			next.copyPosting(x, at)
			continue
		}
		off := len(next.basePostings)
		var prev, count uint32
		for p := x.livePosting(at, delta); p.id != 0; p.next(x.overridden) {
			next.appendDelta(p.id, prev, count)
			prev = p.id
			count++
		}
		if count > 0 {
			next.addVocab(term, off, count)
		}
	}
	s.publishSearch(next)
}

func newSearchIndex(docs uint32, terms, termBytes, postings int) searchIndex {
	return searchIndex{
		baseDocs: docs, baseVocab: make([]vocabEntry, 0, terms),
		baseVocabBytes: make([]byte, 0, termBytes), basePostings: make([]byte, 0, postings),
		deltaAdd: make(map[string][]uint32), deltaExactTitle: make(map[uint64][]uint32), overridden: make(map[uint32]struct{}),
	}
}

func (x *searchIndex) addVocab(term []byte, off int, count uint32) {
	termOff := len(x.baseVocabBytes)
	if uint64(termOff)+uint64(len(term)) > math.MaxUint32 || uint64(len(x.basePostings)) > math.MaxUint32 {
		panic("search index exceeds uint32 arena capacity")
	}
	x.baseVocabBytes = append(x.baseVocabBytes, term...)
	x.baseVocab = append(x.baseVocab, vocabEntry{
		termOff: uint32(termOff), termLen: uint16(len(term)), postOff: uint32(off), docCount: count,
	})
}

func (x *searchIndex) appendDelta(id, prev, count uint32) {
	if count != 0 && count%postingSkipStride == 0 {
		if uint64(len(x.basePostings)) > math.MaxUint32 {
			panic("search postings exceed uint32 arena capacity")
		}
		x.baseSkips = append(x.baseSkips, postSkip{uint32(len(x.basePostings)), prev})
	}
	x.basePostings = binary.AppendUvarint(x.basePostings, uint64(id-prev))
}

func (x *searchIndex) copyPosting(src *searchIndex, at int) {
	off := len(x.basePostings)
	raw := src.posting(at)
	entry := src.baseVocab[at]
	x.basePostings = append(x.basePostings, raw...)
	x.addVocab(src.term(entry), off, entry.docCount)
	for _, skip := range src.postingSkips(at, len(raw)) {
		x.baseSkips = append(x.baseSkips, postSkip{uint32(off) + (skip.off - entry.postOff), skip.id})
	}
}

func (s *Store) publishSearch(next searchIndex) {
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

type candidateSet struct {
	exact    livePosts
	prefixes []livePosts
	count    uint64 // upper bound used to pick the intersection driver
}

func (x *searchIndex) candidates(q *queryTerm, last bool) candidateSet {
	term := q.term
	at := x.lowerBound(term)
	exact := -1
	delta := x.deltaAdd[term]
	set := candidateSet{count: uint64(len(delta))}
	if at < len(x.baseVocab) && string(x.term(x.baseVocab[at])) == term {
		exact = at
		set.count += uint64(x.baseVocab[at].docCount)
		at++
	}
	set.exact = x.livePosting(exact, delta)
	if (!last && set.exact.id != 0) || utf8.RuneCountInString(term) < 3 {
		return set
	}
	if r, _ := utf8.DecodeRuneInString(term); eastern(r) {
		return set
	}
	var keys []string
	for key := range x.deltaAdd {
		if key != term && strings.HasPrefix(key, term) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	var end []byte
	for len(set.prefixes) < searchPrefixLimit {
		entry := -1
		var word []byte
		hasBase := at < len(x.baseVocab) && bytes.HasPrefix(x.term(x.baseVocab[at]), []byte(term))
		if hasBase && (len(keys) == 0 || string(x.term(x.baseVocab[at])) <= keys[0]) {
			entry, word = at, x.term(x.baseVocab[at])
			at++
		} else if len(keys) > 0 {
			word = []byte(keys[0])
		} else {
			break
		}
		var delta []uint32
		if len(keys) > 0 && keys[0] == string(word) {
			delta, keys = x.deltaAdd[keys[0]], keys[1:]
		}
		p := x.livePosting(entry, delta)
		if p.id != 0 {
			set.prefixes = append(set.prefixes, p)
			set.count += uint64(len(delta))
			if entry >= 0 {
				set.count += uint64(x.baseVocab[entry].docCount)
			}
			end = word
		}
	}
	q.prefixEnd = string(end)
	return set
}

func (p *livePosts) advance(target uint32, removed map[uint32]struct{}) uint32 {
	if p.id == 0 || p.id >= target {
		return p.id
	}
	if len(p.delta) != 0 {
		for p.id != 0 && p.id < target {
			p.next(removed)
		}
		return p.id
	}
	if len(p.skips) != 0 && target-p.id > postingSkipStride {
		i := sort.Search(len(p.skips), func(i int) bool { return p.skips[i].id >= target })
		if i > 0 && p.skips[i-1].id > p.base.id && p.base.id != 0 {
			skip := p.skips[i-1]
			p.base.id = skip.id
			p.base.raw = p.base.raw[len(p.base.raw)-int(p.end-skip.off):]
		}
	}
	for p.base.id != 0 {
		if p.base.id >= target {
			if _, skip := removed[p.base.id]; !skip {
				p.id = p.base.id
				return p.id
			}
		}
		if !p.base.next() {
			p.base.id = 0
		}
	}
	p.id = 0
	return 0
}

func (set *candidateSet) advance(target uint32, removed map[uint32]struct{}) uint32 {
	id := set.exact.advance(target, removed)
	for i := range set.prefixes {
		if next := set.prefixes[i].advance(target, removed); next != 0 && (id == 0 || next < id) {
			id = next
		}
	}
	return id
}

func (set *candidateSet) collect(limit int, removed map[uint32]struct{}) []uint32 {
	ids := make([]uint32, 0, min(uint64(limit), set.count))
	appendPosting := func(p livePosts) {
		for ; p.id != 0 && len(ids) < limit; p.next(removed) {
			ids = append(ids, p.id)
		}
	}
	appendPosting(set.exact)
	for _, p := range set.prefixes {
		if len(ids) == limit {
			break
		}
		appendPosting(p)
		if len(ids) == limit {
			slices.Sort(ids)
			ids = slices.Compact(ids)
		}
	}
	if len(set.prefixes) != 0 {
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

func (s *Store) searchCandidates(terms []queryTerm, phrase []byte, limit int) (ids, exact []uint32) {
	x := &s.search
	capacity := math.MaxInt
	if limit > 0 {
		exact = x.exactTitles(titleHash(phrase))
		capacity = maxScoreCandidates
	}
	if len(terms) == 1 {
		set := x.candidates(&terms[0], true)
		return set.collect(capacity, x.overridden), exact
	}
	sets := make([]candidateSet, len(terms))
	for i := range terms {
		set := x.candidates(&terms[i], i == len(terms)-1)
		if set.exact.id == 0 && len(set.prefixes) == 0 {
			return nil, exact
		}
		sets[i] = set
	}
	slices.SortFunc(sets, func(a, b candidateSet) int { return cmp.Compare(a.count, b.count) })
	ids = make([]uint32, 0, min(uint64(capacity), sets[0].count))
nextID:
	for target := uint32(1); target != 0; {
		id := sets[0].advance(target, x.overridden)
		if id == 0 {
			break
		}
		for i := 1; i < len(sets); i++ {
			next := sets[i].advance(id, x.overridden)
			if next == 0 {
				return ids, exact
			}
			if next != id {
				target = next
				continue nextID
			}
		}
		ids = append(ids, id)
		if len(ids) == capacity {
			break
		}
		target = id + 1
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

func (s *Store) scoreWork(id uint32, phrase []byte, terms []queryTerm, singleWord bool, title, author []byte, matched []byte) (searchHit, bool) {
	hit := searchHit{id: id}
	rawTitle := s.workTitleBytes(id)
	name := normalize(title, rawTitle)
	authors := s.authorIDs(s.works[id])
	switch {
	case bytes.Equal(name, phrase):
		hit.rank[0] = 3
	case bytes.HasPrefix(name, phrase):
		hit.rank[0] = 2
	case bytes.Contains(name, phrase):
		hit.rank[0] = 1
	}
	hit.rank[4] = -utf8.RuneCount(rawTitle)
	if singleWord {
		inTitle := hasWord(name, phrase)
		var inAuthor bool
		for _, a := range authors {
			if hasWord(normalize(author, s.workAuthorBytes(a)), phrase) {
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
	recordMatches := func(text []byte, field byte) {
		eachToken(text, func(word []byte) {
			for i, q := range terms {
				if string(word) == q.term {
					matched[i] |= field | 4
				} else if string(word) <= q.prefixEnd && bytes.HasPrefix(word, []byte(q.term)) {
					matched[i] |= field
				}
			}
		})
	}
	recordMatches(name, 1)
	for _, a := range authors {
		recordMatches(normalize(author, s.workAuthorBytes(a)), 2)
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
	tokens := appendTokens(nil, string(phrase))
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
		for i := range works {
			found[i], _ = s.getWork(uint32(i + 1))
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
	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	ids, exact := s.searchCandidates(terms, phrase, limit)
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
		hit, ok := s.scoreWork(id, phrase, terms, singleWord, title[:], author[:], matched)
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
			found[i], _ = s.getWork(hit.id)
		}
	}
	return found
}
