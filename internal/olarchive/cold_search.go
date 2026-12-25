package olarchive

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"slices"
)

const maxQueryTokens = 16

type postingList struct {
	docCount  uint32
	truncated bool
	items     []compactPosting // sorted ascending by olWorkNum
}

func readVocabEntryAt(page *[PageBytes]byte, idx int) (term []byte, postOff uint64, postLen, docCount uint32, err error) {
	return readVocabEntryAtBytes(page[:], idx)
}

func readVocabEntryAtBytes(page []byte, idx int) (term []byte, postOff uint64, postLen, docCount uint32, err error) {
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if idx < 0 || idx >= cnt {
		return nil, 0, 0, 0, fmt.Errorf("%w: vocab index %d out of range %d", ErrCorrupt, idx, cnt)
	}
	dirOff := pageHeaderBytes + idx*2
	if dirOff+2 > PageBytes-pageTrailerBytes {
		return nil, 0, 0, 0, fmt.Errorf("%w: vocab directory out of bounds", ErrCorrupt)
	}
	pos := int(binary.LittleEndian.Uint16(page[dirOff : dirOff+2]))
	if pos < pageHeaderBytes+cnt*2 || pos+vocabFixedBytes > PageBytes-pageTrailerBytes {
		return nil, 0, 0, 0, fmt.Errorf("%w: vocab entry offset %d out of bounds", ErrCorrupt, pos)
	}
	postOff = binary.LittleEndian.Uint64(page[pos : pos+8])
	postLen = binary.LittleEndian.Uint32(page[pos+8 : pos+12])
	docCount = binary.LittleEndian.Uint32(page[pos+12 : pos+16])
	termLen := int(binary.LittleEndian.Uint16(page[pos+16 : pos+18]))
	if termLen == 0 || pos+vocabFixedBytes+termLen > PageBytes-pageTrailerBytes {
		return nil, 0, 0, 0, fmt.Errorf("%w: vocab term length %d out of bounds", ErrCorrupt, termLen)
	}
	term = page[pos+18 : pos+18+termLen]
	return term, postOff, postLen, docCount, nil
}

func (r *Reader) lookupTermLocked(term []byte) (postOff uint64, postLen, docCount uint32, ok bool, err error) {
	numPages := len(r.vocabOff) - 1
	if numPages <= 0 || bytes.Compare(r.vocabFence(0), term) > 0 {
		return 0, 0, 0, false, nil
	}
	lo, hi := 0, numPages
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bytes.Compare(r.vocabFence(mid), term) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pageIdx := lo - 1

	page, pb, err := r.readPageAtLocked(r.header.ColdVocab.Offset, pageIdx)
	if err != nil {
		return 0, 0, 0, false, err
	}
	cnt := int(binary.LittleEndian.Uint16(page[0:2]))
	if cnt <= 0 {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, 0, false, fmt.Errorf("%w: empty vocab page %d", ErrCorrupt, pageIdx)
	}

	lo, hi = 0, cnt
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		t, _, _, _, e := readVocabEntryAtBytes(page, mid)
		if e != nil {
			if pb != nil {
				r.pagePool.Put(pb)
			}
			return 0, 0, 0, false, e
		}
		if bytes.Compare(t, term) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= cnt {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, 0, false, nil
	}
	t, pOff, pLen, dCnt, err := readVocabEntryAtBytes(page, lo)
	if err != nil {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, 0, false, err
	}
	if !bytes.Equal(t, term) {
		if pb != nil {
			r.pagePool.Put(pb)
		}
		return 0, 0, 0, false, nil
	}
	if pb != nil {
		r.pagePool.Put(pb)
	}
	return pOff, pLen, dCnt, true, nil
}

func (r *Reader) readPostingListLocked(postOff uint64, postLen uint32) (postingList, error) {
	ps := r.header.ColdPostings
	if postLen < postingHeaderBytes+postingTrailerBytes {
		return postingList{}, fmt.Errorf("%w: posting list too short (%d bytes)", ErrCorrupt, postLen)
	}
	if postOff < ps.Offset || postOff > ps.Offset+ps.Length || uint64(postLen) > ps.Offset+ps.Length-postOff {
		return postingList{}, fmt.Errorf("%w: posting list out of bounds", ErrCorrupt)
	}
	var buf []byte
	if r.mmap != nil {
		buf = r.mmap[postOff : postOff+uint64(postLen)]
	} else {
		sb := r.getScratch(&r.blkScratchPool, int(postLen))
		defer r.putScratch(&r.blkScratchPool, sb)
		buf = sb.b
		if _, err := r.f.ReadAt(buf, int64(postOff)); err != nil {
			return postingList{}, fmt.Errorf("%w: read posting list: %v", ErrCorrupt, err)
		}
	}
	return decodePostingList(buf)
}

func decodePostingList(buf []byte) (postingList, error) {
	if len(buf) < postingHeaderBytes+postingTrailerBytes {
		return postingList{}, fmt.Errorf("%w: posting list too short", ErrCorrupt)
	}
	body := buf[:len(buf)-postingTrailerBytes]
	wantCRC := binary.LittleEndian.Uint32(buf[len(buf)-postingTrailerBytes:])
	gotCRC := crc32.ChecksumIEEE(body)
	if wantCRC != gotCRC {
		return postingList{}, fmt.Errorf("%w: posting list CRC mismatch (got %08x, want %08x)", ErrCorrupt, gotCRC, wantCRC)
	}
	docCount := binary.LittleEndian.Uint32(body[0:4])
	rawLen := binary.LittleEndian.Uint32(body[4:8])
	flags := binary.LittleEndian.Uint32(body[8:12])
	raw := body[postingHeaderBytes:]
	if uint32(len(raw)) != rawLen {
		return postingList{}, fmt.Errorf("%w: posting list length mismatch", ErrCorrupt)
	}

	// Each posting takes at least 2 bytes (delta uvarint + popularity uvarint).
	// Reject forged docCount headers before allocating the slice.
	if uint64(docCount) > uint64(len(raw))/2 {
		return postingList{}, fmt.Errorf("%w: posting docCount %d exceeds payload bounds (%d bytes)", ErrCorrupt, docCount, len(raw))
	}

	items := make([]compactPosting, docCount)
	var prev uint32
	for i := range docCount {
		delta, n := binary.Uvarint(raw)
		if n <= 0 {
			return postingList{}, fmt.Errorf("%w: bad posting delta varint", ErrCorrupt)
		}
		raw = raw[n:]
		pop, n := binary.Uvarint(raw)
		if n <= 0 {
			return postingList{}, fmt.Errorf("%w: bad posting popularity varint", ErrCorrupt)
		}
		raw = raw[n:]
		if i > 0 && delta == 0 {
			return postingList{}, fmt.Errorf("%w: non-ascending posting work ID", ErrCorrupt)
		}
		if delta > uint64(math.MaxUint32-prev) {
			return postingList{}, fmt.Errorf("%w: posting work ID overflow", ErrCorrupt)
		}
		if pop > math.MaxUint16 {
			return postingList{}, fmt.Errorf("%w: posting popularity overflow", ErrCorrupt)
		}
		workNum := prev + uint32(delta)
		prev = workNum
		items[i] = compactPosting{
			olWorkNum: workNum,
			seedPop:   uint16(pop),
		}
	}
	if len(raw) != 0 {
		return postingList{}, fmt.Errorf("%w: trailing bytes in posting list", ErrCorrupt)
	}
	return postingList{
		docCount:  docCount,
		truncated: flags&postingFlagTrunc != 0,
		items:     items,
	}, nil
}

// SearchColdHits searches the optional cold inverted index and returns ranked work hits.
// If the archive was built with DisableColdIndex, or if any query token is absent from
// the vocabulary, it returns (nil, nil). Returns ErrClosed if the reader has been closed.
func (r *Reader) SearchColdHits(query string, limit int) ([]ColdHit, error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return nil, ErrClosed
	}
	hits, err := r.searchColdHitsLocked(query, limit)
	r.closeMu.RUnlock()
	return hits, err
}

func (r *Reader) searchColdHitsLocked(query string, limit int) ([]ColdHit, error) {
	if !r.header.HasColdIndex() || limit <= 0 || len(r.vocabOff) <= 1 {
		return nil, nil
	}

	var normStack [128]byte
	var norm []byte
	if len(query) <= len(normStack) {
		norm = normalizeText(normStack[:0], query)
	} else {
		norm = normalizeText(nil, query)
	}
	var tokSpans [maxQueryTokens][2]int
	tokCount := 0
	eachTokenSpan(norm, func(start, end int) {
		if tokCount >= maxQueryTokens {
			return
		}
		tok := norm[start:end]
		for i := range tokCount {
			if bytes.Equal(tok, norm[tokSpans[i][0]:tokSpans[i][1]]) {
				return
			}
		}
		tokSpans[tokCount] = [2]int{start, end}
		tokCount++
	})
	if tokCount == 0 {
		return nil, nil
	}

	type termMeta struct {
		postOff  uint64
		postLen  uint32
		docCount uint32
	}
	var metaBuf [maxQueryTokens]termMeta
	metas := metaBuf[:0]
	for i := range tokCount {
		tok := norm[tokSpans[i][0]:tokSpans[i][1]]
		pOff, pLen, dCnt, ok, err := r.lookupTermLocked(tok)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		metas = append(metas, termMeta{postOff: pOff, postLen: pLen, docCount: dCnt})
	}

	// Process smallest posting lists first for minimal memory & fast intersection.
	slices.SortFunc(metas, func(a, b termMeta) int {
		return cmp.Compare(a.docCount, b.docCount)
	})

	lists := make([]postingList, len(metas))
	for i, m := range metas {
		pl, err := r.readPostingListLocked(m.postOff, m.postLen)
		if err != nil {
			return nil, err
		}
		lists[i] = pl
	}

	// Exact (non-truncated) lists form the AND intersection base.
	// Truncated high-DF lists boost matching candidates without dropping obscure works.
	var exact []postingList
	var truncated []postingList
	for _, pl := range lists {
		if pl.truncated {
			truncated = append(truncated, pl)
		} else {
			exact = append(exact, pl)
		}
	}

	var base []compactPosting
	var baseScore uint32
	if len(exact) > 0 {
		base = exact[0].items
		baseScore = 1
		for _, pl := range exact[1:] {
			base = intersectPostings(base, pl.items)
			baseScore++
			if len(base) == 0 {
				return nil, nil
			}
		}
	} else {
		// All query tokens were truncated high-DF terms: intersect them directly.
		base = truncated[0].items
		baseScore = 1
		for _, pl := range truncated[1:] {
			base = intersectPostings(base, pl.items)
			baseScore++
			if len(base) == 0 {
				return nil, nil
			}
		}
		truncated = nil
	}

	hits := make([]ColdHit, len(base))
	for i, p := range base {
		hits[i] = ColdHit{
			OLWorkNum:      p.olWorkNum,
			SeedPopularity: p.seedPop,
			Score:          baseScore,
		}
	}

	// Add score bonuses for any truncated high-DF terms that also matched.
	for _, pl := range truncated {
		i, j := 0, 0
		for i < len(hits) && j < len(pl.items) {
			switch {
			case hits[i].OLWorkNum < pl.items[j].olWorkNum:
				i++
			case hits[i].OLWorkNum > pl.items[j].olWorkNum:
				j++
			default:
				hits[i].Score++
				i++
				j++
			}
		}
	}

	slices.SortFunc(hits, func(a, b ColdHit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.SeedPopularity, a.SeedPopularity); c != 0 {
			return c
		}
		return cmp.Compare(a.OLWorkNum, b.OLWorkNum)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// SearchCold searches the optional cold inverted index and materializes up to limit WorkRecords.
// Holds a single closeMu.RLock across the cold index lookup and work fetches.
func (r *Reader) SearchCold(query string, limit int) ([]WorkRecord, error) {
	r.closeMu.RLock()
	if r.closed {
		r.closeMu.RUnlock()
		return nil, ErrClosed
	}
	hits, err := r.searchColdHitsLocked(query, limit)
	if err != nil || len(hits) == 0 {
		r.closeMu.RUnlock()
		return nil, err
	}
	out := make([]WorkRecord, 0, len(hits))
	for _, h := range hits {
		rec, ok, err := r.lookupWorkLocked(h.OLWorkNum)
		if err != nil {
			r.closeMu.RUnlock()
			return nil, err
		}
		if ok {
			out = append(out, rec)
		}
	}
	r.closeMu.RUnlock()
	return out, nil
}

func intersectPostings(a, b []compactPosting) []compactPosting {
	out := make([]compactPosting, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i].olWorkNum < b[j].olWorkNum:
			i++
		case a[i].olWorkNum > b[j].olWorkNum:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

func verifyColdSections(f *os.File, h Header) error {
	ps := h.ColdPostings
	vs := h.ColdVocab
	if vs.Length == 0 {
		if h.TermCount != 0 || ps.Length != 0 {
			return fmt.Errorf("%w: empty ColdVocab with nonzero terms/postings", ErrCorrupt)
		}
		return nil
	}

	// Stream ColdPostings section CRC32 and track valid posting offsets.
	postCRC := crc32.NewIEEE()
	validPost := make(map[uint64]uint32)
	off := ps.Offset
	end := off + ps.Length
	for off < end {
		if end-off < postingHeaderBytes+postingTrailerBytes {
			return fmt.Errorf("%w: truncated posting list in ColdPostings", ErrCorrupt)
		}
		var hdr [postingHeaderBytes]byte
		if _, err := f.ReadAt(hdr[:], int64(off)); err != nil {
			return err
		}
		rawLen := binary.LittleEndian.Uint32(hdr[4:8])
		totalLen := uint64(postingHeaderBytes) + uint64(rawLen) + uint64(postingTrailerBytes)
		if totalLen > end-off {
			return fmt.Errorf("%w: posting list extends past ColdPostings", ErrCorrupt)
		}
		buf := make([]byte, totalLen)
		if _, err := f.ReadAt(buf, int64(off)); err != nil {
			return err
		}
		pl, err := decodePostingList(buf)
		if err != nil {
			return fmt.Errorf("ColdPostings offset %d: %w", off, err)
		}
		validPost[off] = pl.docCount
		_, _ = postCRC.Write(buf)
		off += totalLen
	}
	if postCRC.Sum32() != ps.CRC32 {
		return fmt.Errorf("%w: ColdPostings section CRC mismatch", ErrCorrupt)
	}

	// Stream ColdVocab pages: verify page CRCs, ascending terms, posting references, and section CRC32.
	vocabCRC := crc32.NewIEEE()
	pages := pageCount(vs.Length)
	var page [PageBytes]byte
	var prevTerm string
	var totalTerms uint64
	for i := range pages {
		poff := int64(vs.Offset) + int64(i)*PageBytes
		if _, err := f.ReadAt(page[:], poff); err != nil {
			return err
		}
		if err := verifyPageCRC(&page); err != nil {
			return fmt.Errorf("ColdVocab page %d: %w", i, err)
		}
		_, _ = vocabCRC.Write(page[:])
		cnt := int(binary.LittleEndian.Uint16(page[0:2]))
		if cnt <= 0 {
			return fmt.Errorf("%w: empty ColdVocab page %d", ErrCorrupt, i)
		}
		for j := range cnt {
			term, pOff, _, dCnt, err := readVocabEntryAt(&page, j)
			if err != nil {
				return fmt.Errorf("ColdVocab page %d entry %d: %w", i, j, err)
			}
			ts := string(term)
			if totalTerms > 0 && ts <= prevTerm {
				return fmt.Errorf("%w: ColdVocab not strictly ascending (%q after %q)", ErrCorrupt, ts, prevTerm)
			}
			gotDCnt, ok := validPost[pOff]
			if !ok || gotDCnt != dCnt {
				return fmt.Errorf("%w: ColdVocab term %q points to invalid posting %d", ErrCorrupt, ts, pOff)
			}
			prevTerm = ts
			totalTerms++
		}
	}
	if vocabCRC.Sum32() != vs.CRC32 {
		return fmt.Errorf("%w: ColdVocab section CRC mismatch", ErrCorrupt)
	}
	if totalTerms != h.TermCount {
		return fmt.Errorf("%w: ColdVocab term count %d != header %d", ErrCorrupt, totalTerms, h.TermCount)
	}
	return nil
}
