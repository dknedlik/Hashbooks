package store

import (
	"bytes"
	"math"
	"runtime"
	"slices"
	"sync"
)

type termOccurrence struct {
	off, id uint32
	len     uint16
}

type termBuffer struct {
	text []byte
	rows []termOccurrence
}

func (b *termBuffer) add(term []byte, id uint32) {
	off := len(b.text)
	if uint64(off)+uint64(len(term)) > math.MaxUint32 {
		panic("search token buffer exceeds uint32 arena capacity")
	}
	b.text = append(b.text, term...)
	b.rows = append(b.rows, termOccurrence{uint32(off), id, uint16(len(term))})
}

// walMu freezes catalog writes during a rebuild. Open has exclusive access
// before publication. Workers write disjoint buffers in each phase.
func (s *Store) rebuildSearch() {
	docs := len(s.works) - 1
	workers := 1
	if docs >= searchDeltaLimit {
		workers = min(runtime.GOMAXPROCS(0), 16)
	}
	buffers := make([]termBuffer, workers*workers)
	workerTitles := make([][]titleHashEntry, workers)
	runSearchWorkers(workers, func(w int) {
		start := int(int64(w) * int64(docs) / int64(workers))
		end := int(int64(w+1) * int64(docs) / int64(workers))
		local := buffers[w*workers : (w+1)*workers]
		titles := make([]titleHashEntry, 0, end-start)
		var title, author [256]byte
		for i := start; i < end; i++ {
			id := uint32(i + 1)
			emit := func(term []byte) {
				if len(term) <= math.MaxUint16 {
					p := fnv64a(term) % uint64(workers)
					local[p].add(term, id)
				}
			}
			s.eachWorkTitle(id, func(raw []byte) {
				name := normalize(title[:], raw)
				titles = append(titles, titleHashEntry{titleHash(name), id})
				eachToken(name, emit)
			})
			for _, auth := range s.authorIDs(s.works[id]) {
				eachToken(normalize(author[:], s.workAuthorBytes(auth)), emit)
			}
		}
		workerTitles[w] = titles
	})

	shards := make([]searchIndex, workers)
	runSearchWorkers(workers, func(p int) {
		shards[p] = packSearchShard(buffers, p, workers)
	})

	var next searchIndex
	if workers == 1 {
		next = shards[0]
		next.baseDocs = uint32(docs)
	} else {
		next = mergeSearchShards(shards, uint32(docs))
	}
	titles := workerTitles[0]
	if workers > 1 {
		titles = slices.Concat(workerTitles...)
	}
	slices.SortFunc(titles, compareTitleHashes)
	next.baseExactTitle = slices.Compact(titles)
	s.publishSearch(next)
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

func packSearchShard(buffers []termBuffer, shard, stride int) searchIndex {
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
					panic("search vocabulary exceeds uint32 arena capacity")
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
		panic("search postings exceed arena capacity")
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
			next.appendDelta(id, prev, uint32(i))
			prev = id
		}
		next.addVocab(term.bytes(text), off, term.count)
	}
	return next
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

func mergeSearchShards(shards []searchIndex, docs uint32) searchIndex {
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
		panic("search index exceeds uint32 arena capacity")
	}
	next := newSearchIndex(docs, terms, text, postings)
	for i := len(queue)/2 - 1; i >= 0; i-- {
		siftVocab(queue, i)
	}
	for len(queue) > 0 {
		cur := &queue[0]
		x := &shards[cur.shard]
		next.copyPosting(x, cur.idx)
		cur.idx++
		if cur.idx == len(x.baseVocab) {
			queue[0] = queue[len(queue)-1]
			queue = queue[:len(queue)-1]
		} else {
			cur.term = x.term(x.baseVocab[cur.idx])
		}
		siftVocab(queue, 0)
	}
	return next
}
