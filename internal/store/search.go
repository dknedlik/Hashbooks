package store

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"hashbooks/internal/model"
)

const (
	searchDeltaLimit   = 4096
	searchPrefixLimit  = 128
	maxScoreCandidates = 4096
	postingSkipStride  = 128
	highDFThreshold    = 4096
	highDFTopK         = 64
	eytzBlock          = 64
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

type highDFEntry struct {
	vocabIdx uint32
	off      uint32
	n        uint16
	_        uint16
}

type eytzEntry struct {
	termOff uint32
	baseIdx uint32
	termLen uint16
	_       uint16
}

type searchIndex struct {
	basePostings    []byte
	baseSkips       []postSkip
	baseVocab       []vocabEntry
	baseVocabBytes  []byte
	baseEytz        []eytzEntry
	baseHighDFIdx   []highDFEntry
	baseHighDF      []uint32
	baseExactTitle  []titleHashEntry
	baseTitleHeads  []uint32
	baseDocs        uint32
	deltaAdd        map[string][]uint32
	deltaExactTitle map[uint64][]uint32
	overridden      map[uint32]struct{}
	deltaVocabBytes uint64
	deltaPostingEst uint64
	deltaDocs       int
}

func eastern(r rune) bool {
	return r >= utf8.RuneSelf && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
}

func normalizeRune(r rune) rune {
	r = unicode.ToLower(r)
	switch r {
	case 'ā', 'á', 'à', 'â', 'ä', 'ã', 'å', 'ă', 'ą', 'ǎ':
		return 'a'
	case 'أ', 'إ', 'آ', 'ٱ':
		return 'ا'
	case 'ē', 'é', 'è', 'ê', 'ë', 'ĕ', 'ė', 'ę', 'ě':
		return 'e'
	case 'ī', 'í', 'ì', 'î', 'ï', 'ĩ', 'ĭ', 'į', 'ı':
		return 'i'
	case 'ō', 'ó', 'ò', 'ô', 'ö', 'õ', 'ø', 'ŏ', 'ő', 'ǒ':
		return 'o'
	case 'ū', 'ú', 'ù', 'û', 'ü', 'ũ', 'ŭ', 'ů', 'ű', 'ų', 'ǔ':
		return 'u'
	case 'ñ', 'ń', 'ņ', 'ň':
		return 'n'
	case 'ç', 'ć', 'ĉ', 'ċ', 'č':
		return 'c'
	case 'ý', 'ÿ', 'ŷ':
		return 'y'
	case 'ĺ', 'ļ', 'ľ', 'ŀ', 'ł':
		return 'l'
	case 'đ', 'ð', 'ď':
		return 'd'
	case 'ś', 'ŝ', 'ş', 'š', 'ș':
		return 's'
	case 'ź', 'ż', 'ž':
		return 'z'
	case 'ŕ', 'ŗ', 'ř':
		return 'r'
	case 'ţ', 'ť', 'ŧ', 'ț':
		return 't'
	case 'ĝ', 'ğ', 'ġ', 'ģ':
		return 'g'
	case 'ĥ', 'ħ':
		return 'h'
	case 'ĵ':
		return 'j'
	case 'ķ':
		return 'k'
	case 'ŵ':
		return 'w'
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
			case c == '\'', c == '`':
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

		r, width := decodeRune(s[i:])
		i += width
		switch {
		case r == 'ـ', unicode.Is(unicode.Mn, r):
			continue
		case r == '’', r == '‘', r == 'ʼ':
			if previous == 'e' {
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

// eachWorkTitle yields the canonical title and distinct nonempty global edition titles.
func (s *Store) eachWorkTitle(id uint32, yield func([]byte)) {
	if s.works[id].isScrubbed() || s.workOwners[id] != 0 {
		return
	}
	title := s.workTitleBytes(id)
	yield(title)
	var local [4][]byte
	local[0] = title
	seen := local[:1]
	var overflow map[string]struct{}
	for ed := s.workEdHead[id]; ed != 0; ed = s.edNext[ed] {
		if s.editions[ed].isScrubbed() || s.editionOwners[ed] != 0 {
			continue
		}
		title = s.editionBytes(ed, edTitle)
		if len(title) == 0 {
			continue
		}
		if overflow == nil {
			if slices.ContainsFunc(seen, func(t []byte) bool { return bytes.Equal(title, t) }) {
				continue
			}
			if len(seen) < len(local) {
				seen = append(seen, title)
				yield(title)
				continue
			}
			overflow = make(map[string]struct{}, len(local)+1)
			for _, t := range seen {
				overflow[string(t)] = struct{}{}
			}
		}
		if _, ok := overflow[string(title)]; !ok {
			overflow[string(title)] = struct{}{}
			yield(title)
		}
	}
}

type searchDoc struct {
	terms   []string
	titles  []uint64
	existed bool
}

func (s *Store) searchDoc(id uint32) searchDoc {
	doc := searchDoc{existed: true}
	var buf [256]byte
	s.eachWorkTitle(id, func(raw []byte) {
		title := string(normalize(buf[:], raw))
		doc.titles = append(doc.titles, titleHash(title))
		doc.terms = appendTokens(doc.terms, title)
	})
	for _, author := range s.authorIDs(s.works[id]) {
		doc.terms = appendTokens(doc.terms, string(normalize(buf[:], s.workAuthorBytes(author))))
	}
	slices.Sort(doc.terms)
	slices.Sort(doc.titles)
	doc.terms = slices.Compact(doc.terms)
	doc.titles = slices.Compact(doc.titles)
	return doc
}

func (s *Store) previousSearchDoc(id uint32) searchDoc {
	if !exists(id, len(s.works)) {
		return searchDoc{}
	}
	if _, overridden := s.search.overridden[id]; id <= s.search.baseDocs && !overridden {
		return searchDoc{existed: true}
	}
	return s.searchDoc(id)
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
	ids, existed := x.deltaAdd[term]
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
	if !existed {
		x.deltaVocabBytes += uint64(len(term))
	}
	x.deltaPostingEst += 5
}

// Live updates hold walMu and searchMu.
func (s *Store) updateSearch(id uint32, old searchDoc) bool {
	x := &s.search
	if !old.existed {
		x.deltaDocs++
	} else if id <= x.baseDocs {
		if _, seen := x.overridden[id]; !seen {
			x.overridden[id] = struct{}{}
			x.deltaDocs++
		}
	}
	for _, hash := range old.titles {
		ids := x.deltaExactTitle[hash]
		if i := slices.Index(ids, id); i >= 0 {
			if len(ids) == 1 {
				delete(x.deltaExactTitle, hash)
			} else {
				x.deltaExactTitle[hash] = slices.Delete(ids, i, i+1)
			}
		}
	}
	for _, term := range old.terms {
		ids := x.deltaAdd[term]
		if i, ok := slices.BinarySearch(ids, id); ok {
			if x.deltaPostingEst >= 5 {
				x.deltaPostingEst -= 5
			}
			if len(ids) == 1 {
				delete(x.deltaAdd, term)
				if x.deltaVocabBytes >= uint64(len(term)) {
					x.deltaVocabBytes -= uint64(len(term))
				}
			} else {
				x.deltaAdd[strings.Clone(term)] = slices.Delete(ids, i, i+1)
			}
		}
	}
	doc := s.searchDoc(id)
	for _, hash := range doc.titles {
		x.deltaExactTitle[hash] = append(x.deltaExactTitle[hash], id)
	}
	for _, term := range doc.terms {
		x.add(term, id)
	}
	if s.repackCapturing {
		if s.repackTouched == nil {
			s.repackTouched = make(map[uint32]struct{})
		}
		s.repackTouched[id] = struct{}{}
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
	if len(x.deltaExactTitle) == 0 && len(x.overridden) == 0 {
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

// The table points to the first entry for each hash in the sorted title arena.
func (x *searchIndex) indexTitleHashes() {
	if len(x.baseExactTitle) == 0 {
		return
	}
	groups := 1
	for i := 1; i < len(x.baseExactTitle); i++ {
		if x.baseExactTitle[i-1].hash != x.baseExactTitle[i].hash {
			groups++
		}
	}
	size := 1
	for size/2 < groups {
		size *= 2
	}
	x.baseTitleHeads = make([]uint32, size)
	for i, entry := range x.baseExactTitle {
		if i == 0 || x.baseExactTitle[i-1].hash != entry.hash {
			x.baseTitleHeads[x.titleProbe(entry.hash)] = uint32(i + 1)
		}
	}
}

func (x *searchIndex) titleProbe(hash uint64) int {
	mask := len(x.baseTitleHeads) - 1
	for i := int(hash) & mask; ; i = (i + 1) & mask {
		head := x.baseTitleHeads[i]
		if head == 0 || x.baseExactTitle[head-1].hash == hash {
			return i
		}
	}
}

func (x *searchIndex) exactTitles(hash uint64) []uint32 {
	ids := slices.Clone(x.deltaExactTitle[hash])
	if len(x.baseTitleHeads) != 0 {
		if head := x.baseTitleHeads[x.titleProbe(hash)]; head != 0 {
			for _, entry := range x.baseExactTitle[head-1:] {
				if entry.hash != hash {
					break
				}
				if _, removed := x.overridden[entry.workID]; !removed {
					ids = append(ids, entry.workID)
				}
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// Incremental repacks copy unchanged compressed lists. A full rebuild here
// would repeatedly tokenize the entire catalog while importing new works.
func (s *Store) repackSearch() error {
	return s.repackSearchInternal(true)
}

// triggerSearchRepack schedules a single background goroutine to run
// maybeRepackSearchOutsideWAL outside walMu so catalog/edition writes never
// stall WAL writers (M7). Shutdown drains cleanly via opWG and sidecarWG.
func (s *Store) triggerSearchRepack() {
	if !s.repackRunning.CompareAndSwap(false, true) {
		return
	}
	if !s.enterOp() {
		s.repackRunning.Store(false)
		return
	}
	s.sidecarWG.Add(1)
	go func() {
		defer s.leaveOp()
		defer s.sidecarWG.Done()
		for {
			if err := s.maybeRepackSearchOutsideWAL(); err != nil {
				s.recordBgErr(err)
				s.repackRunning.Store(false)
				return
			}
			s.repackRunning.Store(false)
			if s.closing.Load() {
				return
			}
			s.searchMu.RLock()
			needMore := s.search.deltaDocs >= searchDeltaLimit
			s.searchMu.RUnlock()
			if !needMore || !s.repackRunning.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// maybeRepackSearchOutsideWAL repacks the search index without holding walMu or
// holding searchMu.Lock() across the posting rebuild (M1/M7).
func (s *Store) maybeRepackSearchOutsideWAL() error {
	return s.repackSearchInternal(false)
}

// repackSearchInternal executes a 3-phase lock-minimized search repack:
//   - Phase 1 (brief searchMu.Lock -> catalogMu.RLock): capture immutable base
//     slice headers, clone the small delta maps, record docs count, and enable
//     repackCapturing to track any concurrent work/edition updates.
//   - Phase 2 (ZERO searchMu/walMu held): build the repacked searchIndex from
//     the captured snapshot outside searchMu.Lock() so catalog and library
//     writers continue uninterrupted.
//   - Phase 3 (brief searchMu.Lock -> catalogMu.RLock): reconcile only the
//     workIDs modified during Phase 2 into next's delta maps and swap s.search.
func (s *Store) repackSearchInternal(force bool) error {
	s.repackMu.Lock()
	defer s.repackMu.Unlock()

	// Phase 1: brief capture under searchMu.Lock -> catalogMu.RLock.
	s.searchMu.Lock()
	if !force && s.search.deltaDocs < searchDeltaLimit {
		s.searchMu.Unlock()
		return nil
	}
	s.catalogMu.RLock()
	docs := uint32(len(s.works) - 1)
	s.catalogMu.RUnlock()

	snap := searchIndex{
		basePostings:    s.search.basePostings,
		baseSkips:       s.search.baseSkips,
		baseVocab:       s.search.baseVocab,
		baseVocabBytes:  s.search.baseVocabBytes,
		baseEytz:        s.search.baseEytz,
		baseHighDFIdx:   s.search.baseHighDFIdx,
		baseHighDF:      s.search.baseHighDF,
		baseExactTitle:  s.search.baseExactTitle,
		baseTitleHeads:  s.search.baseTitleHeads,
		baseDocs:        s.search.baseDocs,
		deltaDocs:       s.search.deltaDocs,
		deltaAdd:        make(map[string][]uint32, len(s.search.deltaAdd)),
		deltaExactTitle: make(map[uint64][]uint32, len(s.search.deltaExactTitle)),
		overridden:      make(map[uint32]struct{}, len(s.search.overridden)),
	}
	for term, ids := range s.search.deltaAdd {
		snap.deltaAdd[term] = slices.Clone(ids)
	}
	for hash, ids := range s.search.deltaExactTitle {
		snap.deltaExactTitle[hash] = slices.Clone(ids)
	}
	for id := range s.search.overridden {
		snap.overridden[id] = struct{}{}
	}
	faultFn := s.fault
	s.repackCapturing = true
	s.repackTouched = nil
	s.searchMu.Unlock()

	finished := false
	defer func() {
		if !finished {
			s.searchMu.Lock()
			s.repackCapturing = false
			s.repackTouched = nil
			s.searchMu.Unlock()
		}
	}()

	// Phase 2: build repacked index outside searchMu and walMu.
	if faultFn != nil {
		if err := faultFn("repack.build"); err != nil {
			return err
		}
	}
	next, err := s.buildRepackedSearchFromSnapshot(&snap, docs, true)
	if err != nil {
		return err
	}

	// Phase 3: brief reconcile & swap under searchMu.Lock -> catalogMu.RLock.
	s.searchMu.Lock()
	s.catalogMu.RLock()
	touched := s.repackTouched
	s.repackCapturing = false
	s.repackTouched = nil
	if len(touched) > 0 {
		ids := slices.Sorted(maps.Keys(touched))
		for _, id := range ids {
			if !exists(id, len(s.works)) {
				continue
			}
			if id <= next.baseDocs {
				next.overridden[id] = struct{}{}
			}
			next.deltaDocs++
			doc := s.searchDoc(id)
			for _, hash := range doc.titles {
				next.deltaExactTitle[hash] = append(next.deltaExactTitle[hash], id)
			}
			for _, term := range doc.terms {
				next.add(term, id)
			}
		}
		if len(next.baseHighDFIdx) > 0 {
			kept := next.baseHighDFIdx[:0]
			for _, e := range next.baseHighDFIdx {
				stale := e.n == 0
				if !stale {
					for _, id := range next.baseHighDF[e.off : e.off+uint32(e.n)] {
						if _, ok := touched[id]; ok {
							stale = true
							break
						}
					}
				}
				if !stale && len(snap.overridden) == 0 {
					if old, found := snap.findVocab(string(next.term(next.baseVocab[e.vocabIdx]))); found {
						for _, id := range snap.highDFPosting(old) {
							if _, ok := touched[id]; ok {
								stale = true
								break
							}
						}
					}
				}
				if !stale {
					kept = append(kept, e)
				}
			}
			next.baseHighDFIdx = kept
			if len(next.baseHighDFIdx) == 0 {
				next.baseHighDF = nil
			}
		}
	}
	s.catalogMu.RUnlock()
	s.search = next
	finished = true
	s.searchMu.Unlock()
	return nil
}

func (s *Store) buildRepackedSearchFromSnapshot(x *searchIndex, docs uint32, lockCatalog bool) (searchIndex, error) {
	keys := make([]string, 0, len(x.deltaAdd))
	size, terms, termBytes := len(x.basePostings), len(x.baseVocab), len(x.baseVocabBytes)
	for term, ids := range x.deltaAdd {
		keys = append(keys, term)
		size += len(ids)
		if _, found := x.findVocab(term); !found {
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
			if err := next.copyPosting(x, at); err != nil {
				return searchIndex{}, err
			}
			continue
		}
		off := len(next.basePostings)
		var prev, count uint32
		for p := x.livePosting(at, delta); p.id != 0; p.next(x.overridden) {
			if err := next.appendDelta(p.id, prev, count); err != nil {
				return searchIndex{}, err
			}
			prev = p.id
			count++
		}
		if count > 0 {
			if err := next.addVocab(term, off, count); err != nil {
				return searchIndex{}, err
			}
		}
	}
	next.buildVocabRouting()
	if err := s.buildHighDF(&next, x, lockCatalog); err != nil {
		return searchIndex{}, err
	}
	next.indexTitleHashes()
	return next, nil
}

func newSearchIndex(docs uint32, terms, termBytes, postings int) searchIndex {
	return searchIndex{
		baseDocs: docs, baseVocab: make([]vocabEntry, 0, terms),
		baseVocabBytes: make([]byte, 0, termBytes), basePostings: make([]byte, 0, postings),
		deltaAdd: make(map[string][]uint32), deltaExactTitle: make(map[uint64][]uint32), overridden: make(map[uint32]struct{}),
	}
}

func (x *searchIndex) addVocab(term []byte, off int, count uint32) error {
	termOff := len(x.baseVocabBytes)
	if uint64(termOff)+uint64(len(term)) > math.MaxUint32 || uint64(len(x.basePostings)) > math.MaxUint32 {
		return errSearchArenaFull
	}
	x.baseVocabBytes = append(x.baseVocabBytes, term...)
	x.baseVocab = append(x.baseVocab, vocabEntry{
		termOff: uint32(termOff), termLen: uint16(len(term)), postOff: uint32(off), docCount: count,
	})
	return nil
}

func (x *searchIndex) appendDelta(id, prev, count uint32) error {
	if count != 0 && count%postingSkipStride == 0 {
		if uint64(len(x.basePostings)) > math.MaxUint32 {
			return errSearchArenaFull
		}
		x.baseSkips = append(x.baseSkips, postSkip{uint32(len(x.basePostings)), prev})
	}
	x.basePostings = binary.AppendUvarint(x.basePostings, uint64(id-prev))
	return nil
}

func (x *searchIndex) copyPosting(src *searchIndex, at int) error {
	off := len(x.basePostings)
	raw := src.posting(at)
	entry := src.baseVocab[at]
	if uint64(off)+uint64(len(raw)) > math.MaxUint32 {
		return errSearchArenaFull
	}
	x.basePostings = append(x.basePostings, raw...)
	if err := x.addVocab(src.term(entry), off, entry.docCount); err != nil {
		return err
	}
	for _, skip := range src.postingSkips(at, len(raw)) {
		x.baseSkips = append(x.baseSkips, postSkip{uint32(off) + (skip.off - entry.postOff), skip.id})
	}
	return nil
}

func (s *Store) publishSearch(next searchIndex, prev *searchIndex) error {
	next.buildVocabRouting()
	if err := s.buildHighDF(&next, prev, false); err != nil {
		return err
	}
	next.indexTitleHashes()
	s.searchMu.Lock()
	s.search = next
	s.searchMu.Unlock()
	return nil
}

func (x *searchIndex) findVocab(term string) (int, bool) {
	lo := 0
	hi := len(x.baseVocab)
	if len(x.baseEytz) > 1 {
		for k := 1; k < len(x.baseEytz); {
			e := x.baseEytz[k]
			key := string(x.baseVocabBytes[e.termOff : e.termOff+uint32(e.termLen)])
			switch {
			case key < term:
				lo = int(e.baseIdx)
				k = 2*k + 1
			case key > term:
				k *= 2
			default:
				return int(e.baseIdx), true
			}
		}
		hi = min(hi, lo+eytzBlock)
	}
	i := lo + sort.Search(hi-lo, func(i int) bool { return string(x.term(x.baseVocab[lo+i])) >= term })
	return i, i < len(x.baseVocab) && string(x.term(x.baseVocab[i])) == term
}

func (x *searchIndex) highDFPosting(at int) []uint32 {
	idx := uint32(at)
	i, ok := slices.BinarySearchFunc(x.baseHighDFIdx, idx, func(e highDFEntry, idx uint32) int {
		return cmp.Compare(e.vocabIdx, idx)
	})
	if !ok {
		return nil
	}
	e := x.baseHighDFIdx[i]
	return x.baseHighDF[e.off : e.off+uint32(e.n)]
}

func (x *searchIndex) cachedCandidates(top []uint32, term string, limit int) []uint32 {
	if limit <= 0 || len(top) < limit {
		return nil
	}
	var survivors [highDFTopK]uint32
	n := 0
	for _, id := range top {
		if id == 0 {
			continue
		}
		if _, removed := x.overridden[id]; !removed {
			if n == len(survivors) {
				break
			}
			survivors[n] = id
			n++
		}
	}
	// At least limit untouched exact matches must outrank every omitted
	// base hit and every prefix-only hit. Delta hits can only raise the cutoff.
	if n < limit {
		return nil
	}
	delta := x.deltaAdd[term]
	ids := make([]uint32, 0, n+len(delta))
	return append(append(ids, survivors[:n]...), delta...)
}

type queryTerm struct {
	term, prefixEnd string
}

type candidateSet struct {
	exact    livePosts
	prefixes []livePosts
	count    uint64 // upper bound used to pick the intersection driver
}

func (x *searchIndex) candidates(q *queryTerm, at int, found, last bool, prefixLimit int) candidateSet {
	term := q.term
	exact := -1
	delta := x.deltaAdd[term]
	set := candidateSet{count: uint64(len(delta))}
	if found {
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
	for len(set.prefixes) < prefixLimit {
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

func (x *searchIndex) isHighDF(term string, at int, found bool) bool {
	delta := x.deltaAdd[term]
	if !found {
		return len(delta) > highDFThreshold
	}
	base := uint64(x.baseVocab[at].docCount)
	if len(x.overridden) == 0 {
		return base+uint64(len(delta)) > highDFThreshold
	}
	if base+uint64(len(delta)) <= highDFThreshold {
		return false
	}
	if base > uint64(len(x.overridden))+highDFThreshold {
		return true
	}
	// Exact count only in the rare boundary band with overridden base docs.
	count := 0
	for p := x.livePosting(at, delta); p.id != 0; p.next(x.overridden) {
		count++
		if count > highDFThreshold {
			return true
		}
	}
	return false
}

func (s *Store) searchCandidates(terms []queryTerm, phrase []byte, limit int) (ids, exact []uint32) {
	x := &s.search
	capacity := math.MaxInt
	if limit > 0 {
		exact = x.exactTitles(titleHash(phrase))
		capacity = maxScoreCandidates
	}
	if len(terms) == 1 {
		term := terms[0].term
		at, found := x.findVocab(term)
		prefixLimit := searchPrefixLimit
		if x.isHighDF(term, at, found) {
			if found && x.baseVocab[at].docCount > highDFThreshold && limit > 0 && limit <= highDFTopK {
				if ids := x.cachedCandidates(x.highDFPosting(at), term, limit); ids != nil {
					return ids, exact
				}
			}
			capacity = math.MaxInt
			prefixLimit = math.MaxInt
		}
		set := x.candidates(&terms[0], at, found, true, prefixLimit)
		return set.collect(capacity, x.overridden), exact
	}
	sets := make([]candidateSet, len(terms))
	for i := range terms {
		at, found := x.findVocab(terms[i].term)
		set := x.candidates(&terms[i], at, found, i == len(terms)-1, searchPrefixLimit)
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
	rank [6]int // phrase, exact tokens, cross-field, title coverage, seed popularity, negative title length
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

func keepHit(hits []searchHit, hit searchHit) []searchHit {
	if len(hits) < cap(hits) {
		hits = append(hits, hit)
		if len(hits) == cap(hits) {
			for i := len(hits)/2 - 1; i >= 0; i-- {
				siftHit(hits, i)
			}
		}
	} else if compareHits(hit, hits[0]) > 0 {
		hits[0] = hit
		siftHit(hits, 0)
	}
	return hits
}

func plainWord(phrase []byte, terms []queryTerm) bool {
	r, _ := utf8.DecodeRune(phrase)
	return len(terms) == 1 && terms[0].prefixEnd == "" && !eastern(r)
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
	var best searchHit
	var found bool
	s.eachWorkTitle(id, func(raw []byte) {
		hit, ok := s.scoreTitle(id, raw, phrase, terms, singleWord, title, author, matched)
		if ok && (!found || compareHits(hit, best) > 0) {
			best, found = hit, true
		}
	})
	return best, found
}

func (s *Store) scoreTitle(id uint32, rawTitle, phrase []byte, terms []queryTerm, singleWord bool, title, author, matched []byte) (searchHit, bool) {
	hit := searchHit{id: id}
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
	hit.rank[4] = int(s.works[id].popularity)
	hit.rank[5] = -utf8.RuneCount(rawTitle)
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
					matched[i] |= field | 4 | field<<3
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
	if len(terms) == 1 {
		if fields := matched[0] >> 3; fields != 0 {
			// Prefixes in other fields cannot change an exact match's score.
			matched[0] = fields | 4
		} else {
			// Keep every prefix-only phrase tier below every exact tier.
			hit.rank[0] -= 4
		}
	}
	var fields byte
	for _, m := range matched {
		if m == 0 {
			return hit, false
		}
		fields |= m & 3
		hit.rank[1] += int(m >> 2 & 1)
		hit.rank[3] += int(m & 1)
	}
	if fields == 3 {
		hit.rank[2] = 1
	}
	return hit, true
}

// SearchWorkIDs appends up to limit ranked work IDs matching query to dst in
// the exact same order as SearchWorks, reusing dst capacity and avoiding
// model.Work allocations. A query without tokens returns IDs 1..min(limit, len(works)-1)
// (or all works when limit <= 0).
func (s *Store) SearchWorkIDs(query string, limit int, dst []uint32) []uint32 {
	return s.searchWorkIDs(query, limit, dst, nil)
}

// SearchWorks matches every query token across title and authors. With a positive
// limit it scores exact titles and up to maxScoreCandidates posting candidates,
// except that single high-frequency terms are ranked across all exact matches.
// A query without tokens returns works in ID order.
func (s *Store) SearchWorks(query string, limit int) []model.Work {
	var idBuf [32]uint32
	var found []model.Work
	s.searchWorkIDs(query, limit, idBuf[:0], func(ids []uint32) {
		if len(ids) == 0 {
			return
		}
		found = make([]model.Work, len(ids))
		for i, id := range ids {
			found[i], _ = s.getWorkForUserLocked(id, 0)
		}
	})
	return found
}

func (s *Store) listWorkIDs(limit int, dst []uint32, onLocked func([]uint32)) []uint32 {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	if len(s.works) <= 1 {
		return dst
	}
	base := len(dst)
	if limit > 0 {
		dst = slices.Grow(dst, min(limit, len(s.works)-1))
	} else {
		dst = slices.Grow(dst, len(s.works)-1)
	}
	for i := 1; i < len(s.works); i++ {
		id := uint32(i)
		if s.works[id].isScrubbed() || s.workOwners[id] != 0 {
			continue
		}
		dst = append(dst, id)
		if limit > 0 && len(dst)-base >= limit {
			break
		}
	}
	if len(dst) > base && onLocked != nil {
		onLocked(dst[base:])
	}
	return dst
}

func (s *Store) searchWorkIDs(query string, limit int, dst []uint32, onLocked func([]uint32)) []uint32 {
	if query == "" {
		return s.listWorkIDs(limit, dst, onLocked)
	}
	var phraseBuf [256]byte
	phrase := normalize(phraseBuf[:], query)
	if len(phrase) == 0 {
		return s.listWorkIDs(limit, dst, onLocked)
	}
	var tokenBuf [8]string
	tokens := appendTokens(tokenBuf[:0], string(phrase))
	if len(tokens) == 0 {
		return s.listWorkIDs(limit, dst, onLocked)
	}
	var termBuf [8]queryTerm
	var terms []queryTerm
	if len(tokens) <= len(termBuf) {
		terms = termBuf[:len(tokens)]
	} else {
		terms = make([]queryTerm, len(tokens))
	}
	for i, term := range tokens {
		if len(term) > math.MaxUint16 {
			return dst
		}
		terms[i].term = term
	}
	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	ids, exact := s.searchCandidates(terms, phrase, limit)
	count := len(ids) + len(exact)
	if count == 0 {
		return dst
	}

	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	if limit <= 0 || limit > count {
		limit = count
	}
	hits := make([]searchHit, 0, limit)
	var matchedBuf [16]byte
	var matched []byte
	if len(terms) <= len(matchedBuf) {
		matched = matchedBuf[:len(terms)]
	} else {
		matched = make([]byte, len(terms))
	}
	var title, author [256]byte
	singleWord := plainWord(phrase, terms)
	consider := func(id uint32, exactOnly bool) bool {
		if !exists(id, len(s.works)) || s.works[id].isScrubbed() || s.workOwners[id] != 0 {
			return false
		}
		hit, ok := s.scoreWork(id, phrase, terms, singleWord, title[:], author[:], matched)
		if !ok || (exactOnly && hit.rank[0] != 3) {
			return false
		}
		hits = keepHit(hits, hit)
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
	if len(hits) > 0 {
		base := len(dst)
		dst = slices.Grow(dst, len(hits))
		for _, hit := range hits {
			dst = append(dst, hit.id)
		}
		if onLocked != nil {
			onLocked(dst[base:])
		}
	}
	return dst
}

func identityMainTitle(s string) string {
	s = model.NormalizeWhitespace(s)
	lower := strings.ToLower(s)
	cut := len(s)
	for _, sep := range []string{":", ", or ", ", or,", "; or ", "; or,", " or,"} {
		if idx := strings.Index(lower, sep); idx > 0 && idx < cut {
			cut = idx
		}
	}
	return strings.TrimSpace(s[:cut])
}

func (s *Store) authorMatchesHint(workID uint32, queryTokens map[string]struct{}) bool {
	if len(queryTokens) == 0 {
		return true
	}
	var buf [256]byte
	for _, authID := range s.authorIDs(s.works[workID]) {
		tokens := appendTokens(nil, string(normalize(buf[:], s.workAuthorBytes(authID))))
		for _, tok := range tokens {
			if _, ok := queryTokens[tok]; ok {
				return true
			}
		}
	}
	return false
}

func (s *Store) matchesIdentityTitle(workID uint32, normFull, normMain []byte) bool {
	var buf [256]byte
	matched := false
	s.eachWorkTitle(workID, func(raw []byte) {
		if matched {
			return
		}
		full := normalize(buf[:], raw)
		if bytes.Equal(full, normFull) || (len(normMain) > 0 && bytes.Equal(full, normMain)) {
			matched = true
			return
		}
		main := normalize(buf[:], identityMainTitle(string(raw)))
		if len(main) > 0 && (bytes.Equal(main, normFull) || (len(normMain) > 0 && bytes.Equal(main, normMain))) {
			matched = true
		}
	})
	return matched
}

// FindWorksByIdentity resolves candidate works by normalized canonical or
// edition title (exact or main title before subtitle separators) and optional
// author hints. It always gathers candidates from both exact-title hashes and
// main-title exact posting intersections (no prefix expansion, no high-DF
// top-K truncation, no relevance ranking) so import deduplication sees all
// exact and subtitled candidates before resolving ambiguity.
func (s *Store) FindWorksByIdentity(title string, authors []string, limit int) []model.Work {
	normFull := normalize(nil, title)
	if len(normFull) == 0 {
		return nil
	}
	mainStr := identityMainTitle(title)
	normMain := normalize(nil, mainStr)

	var buf [256]byte
	var authorHint map[string]struct{}
	var authorTokens []string
	if len(authors) > 0 {
		authorHint = make(map[string]struct{}, len(authors)*2)
		for _, a := range authors {
			for _, tok := range appendTokens(nil, string(normalize(buf[:], a))) {
				if _, seen := authorHint[tok]; !seen {
					authorHint[tok] = struct{}{}
					authorTokens = append(authorTokens, tok)
				}
			}
		}
	}

	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()

	x := &s.search
	ids := x.exactTitles(titleHash(normFull))
	if len(normMain) > 0 && !bytes.Equal(normMain, normFull) {
		ids = append(ids, x.exactTitles(titleHash(normMain))...)
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}

	var matched []uint32
	var seen map[uint32]struct{}
	addMatch := func(id uint32) {
		if seen == nil {
			seen = make(map[uint32]struct{}, len(ids)+4)
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		matched = append(matched, id)
	}
	for _, id := range ids {
		if exists(id, len(s.works)) && !s.works[id].isScrubbed() && s.workOwners[id] == 0 && s.authorMatchesHint(id, authorHint) {
			addMatch(id)
		}
	}

	// Always include main-title candidates from exact posting intersections so
	// subtitled works (e.g. "Chronicle: Part One" when importing "Chronicle:
	// Part Two" alongside "Chronicle") are never suppressed by exact-title hits.
	mainTokens := appendTokens(nil, string(normMain))
	if len(mainTokens) > 0 {
		valid := true
		for _, t := range mainTokens {
			if len(t) > math.MaxUint16 {
				valid = false
				break
			}
		}
		if valid {
			type exactPosting struct {
				p     livePosts
				count uint64
			}
			intersect := func(extraTok string) {
				queryTokens := make([]string, 0, len(mainTokens)+1)
				queryTokens = append(queryTokens, mainTokens...)
				if extraTok != "" {
					queryTokens = append(queryTokens, extraTok)
				}
				slices.Sort(queryTokens)
				queryTokens = slices.Compact(queryTokens)

				posts := make([]exactPosting, 0, len(queryTokens))
				for _, t := range queryTokens {
					at, found := x.findVocab(t)
					delta := x.deltaAdd[t]
					exactIdx := -1
					count := uint64(len(delta))
					if found {
						exactIdx = at
						count += uint64(x.baseVocab[at].docCount)
					}
					p := x.livePosting(exactIdx, delta)
					if p.id == 0 {
						return
					}
					posts = append(posts, exactPosting{p: p, count: count})
				}
				slices.SortFunc(posts, func(a, b exactPosting) int { return cmp.Compare(a.count, b.count) })
			nextCand:
				for target := uint32(1); target != 0; {
					id := posts[0].p.advance(target, x.overridden)
					if id == 0 {
						break
					}
					for i := 1; i < len(posts); i++ {
						next := posts[i].p.advance(id, x.overridden)
						if next == 0 {
							break nextCand
						}
						if next != id {
							target = next
							continue nextCand
						}
					}
					if _, dup := seen[id]; !dup && exists(id, len(s.works)) &&
						!s.works[id].isScrubbed() && s.workOwners[id] == 0 &&
						s.authorMatchesHint(id, authorHint) &&
						s.matchesIdentityTitle(id, normFull, normMain) {
						addMatch(id)
					}
					target = id + 1
				}
			}
			if len(authorTokens) == 0 {
				intersect("")
			} else {
				for _, authTok := range authorTokens {
					if len(authTok) <= math.MaxUint16 {
						intersect(authTok)
					}
				}
			}
		}
	}

	if len(matched) == 0 {
		return nil
	}
	slices.Sort(matched)
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	found := make([]model.Work, len(matched))
	for i, id := range matched {
		found[i], _ = s.getWorkForUserLocked(id, 0)
	}
	return found
}
