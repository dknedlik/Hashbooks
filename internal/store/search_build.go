package store

import (
	"bytes"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
)

var errSearchArenaFull = fmt.Errorf("%w: search index exceeds uint32 arena capacity", ErrInvalid)

func (s *Store) searchArenaMax() uint64 {
	if s.searchArenaLimit != 0 {
		return s.searchArenaLimit
	}
	return math.MaxUint32
}

// checkSearchAdmission conservatively verifies that adding extraBytes of
// search-indexed text will not push the base+delta search arenas past uint32
// capacity. Callers hold walMu and must invoke this before WAL append.
func (s *Store) checkSearchAdmission(extraBytes uint64) error {
	limit := s.searchArenaMax()
	s.searchMu.RLock()
	vocab := uint64(len(s.search.baseVocabBytes)) + s.search.deltaVocabBytes
	postings := uint64(len(s.search.basePostings)) + s.search.deltaPostingEst
	s.searchMu.RUnlock()
	if extraBytes > limit/5 || vocab+2*extraBytes > limit || postings+5*extraBytes > limit {
		return errSearchArenaFull
	}
	return nil
}

type termOccurrence struct {
	off, id uint32
	len     uint16
}

type termBuffer struct {
	text []byte
	rows []termOccurrence
}

func (b *termBuffer) add(term []byte, id uint32) error {
	off := len(b.text)
	if uint64(off)+uint64(len(term)) > math.MaxUint32 {
		return errSearchArenaFull
	}
	b.text = append(b.text, term...)
	b.rows = append(b.rows, termOccurrence{uint32(off), id, uint16(len(term))})
	return nil
}

// walMu freezes catalog writes during a rebuild. Open has exclusive access
// before publication. Workers write disjoint buffers in each phase.
func (s *Store) rebuildSearch() error {
	docs := len(s.works) - 1
	workers := 1
	if docs >= searchDeltaLimit {
		workers = min(runtime.GOMAXPROCS(0), 16)
	}
	buffers := make([]termBuffer, workers*workers)
	workerTitles := make([][]titleHashEntry, workers)
	workerErrs := make([]error, workers)
	runSearchWorkers(workers, func(w int) {
		start := int(int64(w) * int64(docs) / int64(workers))
		end := int(int64(w+1) * int64(docs) / int64(workers))
		local := buffers[w*workers : (w+1)*workers]
		titles := make([]titleHashEntry, 0, end-start)
		var title, author [256]byte
		var firstErr error
		for i := start; i < end && firstErr == nil; i++ {
			id := uint32(i + 1)
			if s.works[id].isScrubbed() || s.workOwners[id] != 0 {
				continue
			}
			emit := func(term []byte) {
				if firstErr != nil || len(term) > math.MaxUint16 {
					return
				}
				p := fnv64a(term) % uint64(workers)
				if err := local[p].add(term, id); err != nil {
					firstErr = err
				}
			}
			s.eachWorkTitle(id, func(raw []byte) {
				if firstErr != nil {
					return
				}
				name := normalize(title[:], raw)
				titles = append(titles, titleHashEntry{titleHash(name), id})
				eachToken(name, emit)
			})
			for _, auth := range s.authorIDs(s.works[id]) {
				if firstErr != nil {
					break
				}
				eachToken(normalize(author[:], s.workAuthorBytes(auth)), emit)
			}
		}
		workerErrs[w] = firstErr
		workerTitles[w] = titles
	})
	for _, err := range workerErrs {
		if err != nil {
			return err
		}
	}

	shards := make([]searchIndex, workers)
	runSearchWorkers(workers, func(p int) {
		shards[p], workerErrs[p] = packSearchShard(buffers, p, workers)
	})
	for _, err := range workerErrs {
		if err != nil {
			return err
		}
	}

	var next searchIndex
	if workers == 1 {
		next = shards[0]
		next.baseDocs = uint32(docs)
	} else {
		var err error
		next, err = mergeSearchShards(shards, uint32(docs))
		if err != nil {
			return err
		}
	}
	titles := workerTitles[0]
	if workers > 1 {
		titles = slices.Concat(workerTitles...)
	}
	slices.SortFunc(titles, compareTitleHashes)
	next.baseExactTitle = slices.Compact(titles)
	if err := s.publishSearch(next, nil); err != nil {
		return err
	}
	return nil
}

func (x *searchIndex) buildVocabRouting() {
	if len(x.baseVocab) == 0 {
		return
	}
	x.baseEytz = make([]eytzEntry, (len(x.baseVocab)-1)/eytzBlock+2)
	at := 0
	var fill func(int)
	fill = func(k int) {
		if k < len(x.baseEytz) {
			fill(2 * k)
			e := x.baseVocab[at]
			x.baseEytz[k] = eytzEntry{termOff: e.termOff, baseIdx: uint32(at), termLen: e.termLen}
			at += eytzBlock
			fill(2*k + 1)
		}
	}
	fill(1)
}

func (s *Store) buildHighDF(x, prev *searchIndex, lockCatalog bool) error {
	for i, e := range x.baseVocab {
		if e.docCount > highDFThreshold {
			off := uint64(len(x.baseHighDFIdx)) * highDFTopK
			if uint64(i) > math.MaxUint32 || off+highDFTopK > math.MaxUint32 {
				return errSearchArenaFull
			}
			x.baseHighDFIdx = append(x.baseHighDFIdx, highDFEntry{vocabIdx: uint32(i), off: uint32(off), n: highDFTopK})
		}
	}
	x.baseHighDF = make([]uint32, len(x.baseHighDFIdx)*highDFTopK)
	workers := min(len(x.baseHighDFIdx), runtime.GOMAXPROCS(0), 16)
	runSearchWorkers(workers, func(worker int) {
		for i := worker; i < len(x.baseHighDFIdx); i += workers {
			e := x.baseHighDFIdx[i]
			at := int(e.vocabIdx)
			phrase := x.term(x.baseVocab[at])
			terms := [...]queryTerm{{term: string(phrase)}}
			singleWord := plainWord(phrase, terms[:])
			var title, author [256]byte
			var matched [1]byte
			var heap [highDFTopK]searchHit
			hits := heap[:0]
			var checkCached, cachedMiss bool
			offer := func(id uint32) {
				if id == 0 || !exists(id, len(s.works)) || s.works[id].isScrubbed() || s.workOwners[id] != 0 {
					if checkCached {
						cachedMiss = true
					}
					return
				}
				if hit, ok := s.scoreWork(id, phrase, terms[:], singleWord, title[:], author[:], matched[:]); ok {
					hits = keepHit(hits, hit)
				} else if checkCached {
					cachedMiss = true
				}
			}
			var chunk [64]uint32
			chunkN := 0
			flushChunk := func() {
				if chunkN == 0 {
					return
				}
				s.catalogMu.RLock()
				for _, id := range chunk[:chunkN] {
					offer(id)
				}
				s.catalogMu.RUnlock()
				chunkN = 0
			}
			enqueue := func(id uint32) {
				if !lockCatalog {
					offer(id)
					return
				}
				chunk[chunkN] = id
				chunkN++
				if chunkN == len(chunk) {
					flushChunk()
				}
			}
			var cached []uint32
			if prev != nil && len(prev.overridden) == 0 {
				if old, found := prev.findVocab(terms[0].term); found {
					cached = prev.highDFPosting(old)
				}
			}
			useFastPath := false
			if len(cached) == highDFTopK {
				// In an append-only repack the old cutoff still bounds every
				// omitted work only if every previous cached candidate still
				// matches the live catalog. Score cached candidates first and
				// fall back immediately to a full posting scan if any fail.
				checkCached = true
				for _, id := range cached {
					enqueue(id)
				}
				flushChunk()
				checkCached = false
				if !cachedMiss && len(hits) == len(cached) {
					useFastPath = true
					for _, id := range prev.deltaAdd[terms[0].term] {
						enqueue(id)
					}
					flushChunk()
				} else {
					hits = heap[:0]
				}
			}
			if !useFastPath {
				for p := (postIter{raw: x.posting(at)}); p.next(); {
					enqueue(p.id)
				}
				flushChunk()
			}
			slices.SortFunc(hits, func(a, b searchHit) int { return compareHits(b, a) })
			x.baseHighDFIdx[i].n = uint16(len(hits))
			for j, hit := range hits {
				x.baseHighDF[int(e.off)+j] = hit.id
			}
		}
	})
	kept := x.baseHighDFIdx[:0]
	for _, e := range x.baseHighDFIdx {
		if e.n > 0 {
			kept = append(kept, e)
		}
	}
	x.baseHighDFIdx = kept
	if len(x.baseHighDFIdx) == 0 {
		x.baseHighDF = nil
	}
	return nil
}

func runSearchWorkers(n int, run func(int)) {
	if n == 1 {
		run(0)
		return
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { run(i) })
	}
	wg.Wait()
}

type rebuildTerm struct {
	textSpan
	next, last, count, start uint32
}

func packSearchShard(buffers []termBuffer, shard, stride int) (searchIndex, error) {
	var text []byte
	terms := make([]rebuildTerm, 1)
	heads := make(map[uint64]uint32)
	var total uint64
	for b := shard; b < len(buffers); b += stride {
		buf := &buffers[b]
		for i := range buf.rows {
			row := &buf.rows[i]
			word := buf.text[row.off : row.off+uint32(row.len)]
			hash := fnv64a(word)
			head := heads[hash]
			id := head
			for id != 0 && !bytes.Equal(terms[id].bytes(text), word) {
				id = terms[id].next
			}
			if id == 0 {
				if uint64(len(text))+uint64(len(word)) > math.MaxUint32 {
					return searchIndex{}, errSearchArenaFull
				}
				id = uint32(len(terms))
				terms = append(terms, rebuildTerm{textSpan: textSpan{uint32(len(text)), uint32(len(word))}, next: head})
				heads[hash] = id
				text = append(text, word...)
			}
			term := &terms[id]
			if row.id == term.last {
				row.id = 0
				continue
			}
			term.last = row.id
			term.count++
			total++
			row.off = id
		}
		buf.text = nil
	}
	// Worker ranges and each worker's stream are ordered by work ID, so
	// aggregating in worker order gives sorted postings with adjacent duplicates.
	if total > math.MaxUint32 || total > uint64(math.MaxInt) {
		return searchIndex{}, errSearchArenaFull
	}
	var offset uint32
	for i := 1; i < len(terms); i++ {
		terms[i].start = offset
		offset += terms[i].count
	}
	ids := make([]uint32, int(total))
	for b := shard; b < len(buffers); b += stride {
		for _, row := range buffers[b].rows {
			if row.id != 0 {
				term := &terms[row.off]
				ids[term.start] = row.id
				term.start++
			}
		}
		buffers[b].rows = nil
	}
	terms = terms[1:]
	slices.SortFunc(terms, func(a, b rebuildTerm) int { return bytes.Compare(a.bytes(text), b.bytes(text)) })
	next := newSearchIndex(0, len(terms), len(text), len(ids))
	for _, term := range terms {
		off := len(next.basePostings)
		var prev uint32
		for i, id := range ids[term.start-term.count : term.start] {
			if err := next.appendDelta(id, prev, uint32(i)); err != nil {
				return searchIndex{}, err
			}
			prev = id
		}
		if err := next.addVocab(term.bytes(text), off, term.count); err != nil {
			return searchIndex{}, err
		}
	}
	return next, nil
}

type vocabCursor struct {
	term       []byte
	shard, idx int
}

func siftVocab(queue []vocabCursor, i int) {
	for child := 2*i + 1; child < len(queue); child = 2*i + 1 {
		if child+1 < len(queue) && bytes.Compare(queue[child+1].term, queue[child].term) < 0 {
			child++
		}
		if bytes.Compare(queue[i].term, queue[child].term) <= 0 {
			break
		}
		queue[child], queue[i] = queue[i], queue[child]
		i = child
	}
}

func mergeSearchShards(shards []searchIndex, docs uint32) (searchIndex, error) {
	var terms, text, postings int
	queue := make([]vocabCursor, 0, len(shards))
	for i := range shards {
		x := &shards[i]
		terms += len(x.baseVocab)
		text += len(x.baseVocabBytes)
		postings += len(x.basePostings)
		if len(x.baseVocab) > 0 {
			queue = append(queue, vocabCursor{term: x.term(x.baseVocab[0]), shard: i})
		}
	}
	if uint64(text) > math.MaxUint32 || uint64(postings) > math.MaxUint32 {
		return searchIndex{}, errSearchArenaFull
	}
	next := newSearchIndex(docs, terms, text, postings)
	for i := len(queue)/2 - 1; i >= 0; i-- {
		siftVocab(queue, i)
	}
	for len(queue) > 0 {
		cur := &queue[0]
		x := &shards[cur.shard]
		if err := next.copyPosting(x, cur.idx); err != nil {
			return searchIndex{}, err
		}
		cur.idx++
		if cur.idx == len(x.baseVocab) {
			queue[0] = queue[len(queue)-1]
			queue = queue[:len(queue)-1]
		} else {
			cur.term = x.term(x.baseVocab[cur.idx])
		}
		siftVocab(queue, 0)
	}
	return next, nil
}
