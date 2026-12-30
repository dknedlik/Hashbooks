package store

import (
	"encoding/binary"
	"math"
	"math/bits"
	"unicode/utf8"
	"unsafe"

	"hashbooks/internal/model"
)

const (
	// defaultAliasChunkMaxBytes caps each opISBNAliasChunk and opTitleAliasChunk
	// payload at 2 MiB — well below the 16 MiB maxPayload frame limit.
	defaultAliasChunkMaxBytes = 2 << 20

	// MaxTitleAliasTitleBytes bounds normalized title byte length in opTitleAliasChunk.
	MaxTitleAliasTitleBytes = 4096
	// MaxTitleAliasAuthorBytes bounds normalized author byte length in opTitleAliasChunk.
	MaxTitleAliasAuthorBytes = 1024
)

// isbnAliasEntry is a pointer-free sorted lookup entry mapping canonical ISBN-13 -> WorkID.
type isbnAliasEntry struct {
	isbn13 uint64
	workID uint32
	_      uint32
}

var _ [16]byte = [unsafe.Sizeof(isbnAliasEntry{})]byte{}

// titleAliasEntry is a pointer-free bucket-chained title alias entry referencing
// contiguous byte spans inside Store.titleAliasArena.
type titleAliasEntry struct {
	titleOff uint32
	authOff  uint32
	workID   uint32
	next     uint32 // 1-based index into Store.titleAliases; 0 ends chain.
	titleLen uint16
	authLen  uint16
	kind     model.TitleAliasKind
	_        [3]byte
}

var _ [24]byte = [unsafe.Sizeof(titleAliasEntry{})]byte{}

func (s *Store) aliasChunkMaxBytes() int {
	if s.aliasChunkLimit > 0 && s.aliasChunkLimit <= defaultAliasChunkMaxBytes {
		return s.aliasChunkLimit
	}
	return defaultAliasChunkMaxBytes
}

func (s *Store) lookupISBNAliasLocked(isbn13 uint64) (uint32, bool) {
	entries := s.isbnAliases
	if len(entries) == 0 {
		return 0, false
	}
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].isbn13 < isbn13 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(entries) && entries[lo].isbn13 == isbn13 {
		return entries[lo].workID, true
	}
	return 0, false
}

// rebuildTitleAliasIndex builds the in-memory FNV-64a bucket table over
// s.titleAliases (entries 1..len-1). Never serialized on disk.
func (s *Store) rebuildTitleAliasIndex() {
	n := len(s.titleAliases) - 1
	if n <= 0 {
		s.titleAliasBuckets = nil
		return
	}
	// Power-of-two bucket count >= max(16, n) for short average chain length.
	capPow2 := 16
	if n > capPow2 {
		shift := bits.Len(uint(n - 1))
		if shift < bits.UintSize-1 {
			capPow2 = 1 << shift
		} else {
			capPow2 = 1 << (bits.UintSize - 2)
		}
	}
	buckets := make([]uint32, capPow2)
	mask := uint64(capPow2 - 1)
	arena := s.titleAliasArena
	// Insert in reverse index order so bucket chains preserve original order.
	for idx := len(s.titleAliases) - 1; idx >= 1; idx-- {
		e := &s.titleAliases[idx]
		title := arena[e.titleOff : e.titleOff+uint32(e.titleLen)]
		b := fnv64a(title) & mask
		e.next = buckets[b]
		buckets[b] = uint32(idx)
	}
	s.titleAliasBuckets = buckets
}

func (s *Store) workKeyExistsLocked(key string) bool {
	if key == "" {
		return false
	}
	return s.workKeyHash.find(key, s.workKeyBytes) != 0 ||
		s.mergedAliasHash.find(key, s.mergedAliasKeyBytes) != 0
}

func (s *Store) isKeyOverrideTargetLocked(key string) bool {
	if key == "" || len(s.keyOverrides) == 0 {
		return false
	}
	for i := range s.keyOverrides {
		if s.keyOverrides[i].ToKey == key {
			return true
		}
	}
	return false
}

func (s *Store) addKeyOverrideRecovery(ov model.KeyOverride) error {
	if !s.workKeyExistsLocked(ov.ToKey) {
		return ErrCorrupt
	}
	if s.keyOverrideByFrom == nil {
		s.keyOverrideByFrom = make(map[string]uint32)
	}
	if _, dup := s.keyOverrideByFrom[ov.FromKey]; dup {
		return ErrCorrupt
	}
	if uint64(len(s.keyOverrides)) >= math.MaxUint32 {
		return ErrCorrupt
	}
	idx := uint32(len(s.keyOverrides))
	s.keyOverrides = append(s.keyOverrides, ov)
	s.keyOverrideByFrom[ov.FromKey] = idx
	return nil
}

func decodeKeyOverrideRecord(payload []byte) (model.KeyOverride, error) {
	var ov model.KeyOverride
	c := codec{src: payload, decoding: true}
	c.keyOverrideUnique(&ov)
	if c.bad || ov.Validate() != nil {
		return model.KeyOverride{}, ErrCorrupt
	}
	return ov, nil
}

// decodeISBNAliasChunk validates a binary opISBNAliasChunk payload.
// When dst is non-nil, decoded entries are appended to *dst.
// When dst is nil, validation runs in O(1) RAM (structural verification mode).
func decodeISBNAliasChunk(payload []byte, workCount uint32, prevISBN13 *uint64, dst *[]isbnAliasEntry) error {
	if len(payload) == 0 || len(payload) > defaultAliasChunkMaxBytes {
		return ErrCorrupt
	}
	count, n := binary.Uvarint(payload)
	if n <= 0 || count == 0 {
		return ErrCorrupt
	}
	rest := payload[n:]
	// Each entry consumes at least 2 bytes (uvarint delta/isbn13 + uvarint workID).
	if count > uint64(len(rest))/2 {
		return ErrCorrupt
	}
	if dst != nil {
		if uint64(len(*dst))+count > math.MaxInt {
			return ErrCorrupt
		}
		// Only perform a small capped initial prealloc; subsequent growth relies
		// on append's amortized O(N) doubling so many small chunks stay O(N).
		if *dst == nil {
			*dst = make([]isbnAliasEntry, 0, capPrealloc(count))
		}
	}
	var prev uint64
	if prevISBN13 != nil {
		prev = *prevISBN13
	}
	for i := range count {
		val, vn := binary.Uvarint(rest)
		if vn <= 0 {
			return ErrCorrupt
		}
		rest = rest[vn:]
		var isbn13 uint64
		if i == 0 {
			isbn13 = val
			if prev != 0 && isbn13 <= prev {
				return ErrCorrupt
			}
		} else {
			if val == 0 || val > math.MaxUint64-prev {
				return ErrCorrupt
			}
			isbn13 = prev + val
		}
		if !model.ValidISBN13Uint64(isbn13) {
			return ErrCorrupt
		}
		wid, wn := binary.Uvarint(rest)
		if wn <= 0 || wid == 0 || wid > uint64(workCount) {
			return ErrCorrupt
		}
		rest = rest[wn:]
		prev = isbn13
		if dst != nil {
			*dst = append(*dst, isbnAliasEntry{isbn13: isbn13, workID: uint32(wid)})
		}
	}
	if len(rest) != 0 {
		return ErrCorrupt
	}
	if prevISBN13 != nil {
		*prevISBN13 = prev
	}
	return nil
}

// decodeTitleAliasChunk validates a binary opTitleAliasChunk payload.
// When dstArena and dstEntries are non-nil, decoded entries are appended (with a
// zero sentinel at index 0 of *dstEntries). When nil, validation runs in O(1) RAM.
func decodeTitleAliasChunk(payload []byte, workCount uint32, dstArena *[]byte, dstEntries *[]titleAliasEntry) error {
	if len(payload) == 0 || len(payload) > defaultAliasChunkMaxBytes {
		return ErrCorrupt
	}
	count, n := binary.Uvarint(payload)
	if n <= 0 || count == 0 {
		return ErrCorrupt
	}
	rest := payload[n:]
	// Each entry consumes at least 5 bytes: workID (>=1) + kind (1) + titleLen (1) + title (>=1) + authLen (1).
	if count > uint64(len(rest))/5 {
		return ErrCorrupt
	}
	if dstEntries != nil {
		if len(*dstEntries) == 0 {
			*dstEntries = append(*dstEntries, titleAliasEntry{})
		}
		if uint64(len(*dstEntries))+count > math.MaxUint32 {
			return ErrCorrupt
		}
	}
	for range count {
		wid, wn := binary.Uvarint(rest)
		if wn <= 0 || wid == 0 || wid > uint64(workCount) {
			return ErrCorrupt
		}
		rest = rest[wn:]
		if len(rest) == 0 {
			return ErrCorrupt
		}
		kind := model.TitleAliasKind(rest[0])
		if !kind.Valid() {
			return ErrCorrupt
		}
		rest = rest[1:]

		tLen, tn := binary.Uvarint(rest)
		if tn <= 0 || tLen == 0 || tLen > MaxTitleAliasTitleBytes || tLen > uint64(len(rest)-tn) {
			return ErrCorrupt
		}
		titleBytes := rest[tn : tn+int(tLen)]
		rest = rest[tn+int(tLen):]
		if !utf8.Valid(titleBytes) {
			return ErrCorrupt
		}

		aLen, an := binary.Uvarint(rest)
		if an <= 0 || aLen > MaxTitleAliasAuthorBytes || aLen > uint64(len(rest)-an) {
			return ErrCorrupt
		}
		authBytes := rest[an : an+int(aLen)]
		rest = rest[an+int(aLen):]
		if aLen > 0 && !utf8.Valid(authBytes) {
			return ErrCorrupt
		}

		if dstArena != nil && dstEntries != nil {
			arenaLen := uint64(len(*dstArena))
			if arenaLen+tLen+aLen > math.MaxUint32 {
				return ErrCorrupt
			}
			titleOff := uint32(arenaLen)
			*dstArena = append(*dstArena, titleBytes...)
			var authOff uint32
			if aLen > 0 {
				authOff = uint32(len(*dstArena))
				*dstArena = append(*dstArena, authBytes...)
			}
			*dstEntries = append(*dstEntries, titleAliasEntry{
				titleOff: titleOff,
				authOff:  authOff,
				workID:   uint32(wid),
				titleLen: uint16(tLen),
				authLen:  uint16(aLen),
				kind:     kind,
			})
		}
	}
	if len(rest) != 0 {
		return ErrCorrupt
	}
	return nil
}

func writeISBNAliasChunks(w *snapshotWriter, entries []isbnAliasEntry, maxChunkBytes int) {
	if len(entries) == 0 || w.err != nil {
		return
	}
	if maxChunkBytes <= 0 || maxChunkBytes > defaultAliasChunkMaxBytes {
		maxChunkBytes = defaultAliasChunkMaxBytes
	}
	var (
		entriesBuf  []byte
		payloadBuf  []byte
		chunkCount  uint64
		prevInChunk uint64
	)
	flush := func() {
		if chunkCount == 0 || w.err != nil {
			return
		}
		payloadBuf = binary.AppendUvarint(payloadBuf[:0], chunkCount)
		payloadBuf = append(payloadBuf, entriesBuf...)
		w.rawRecord(opISBNAliasChunk, payloadBuf)
		entriesBuf = entriesBuf[:0]
		chunkCount = 0
		prevInChunk = 0
	}
	for _, e := range entries {
		if w.err != nil {
			return
		}
		val := e.isbn13
		if chunkCount > 0 {
			if e.isbn13 <= prevInChunk {
				w.err = ErrCorrupt
				return
			}
			val = e.isbn13 - prevInChunk
		}
		entrySize := int(uvarintLen(val) + uvarintLen(uint64(e.workID)))
		if chunkCount > 0 && int(uvarintLen(chunkCount+1))+len(entriesBuf)+entrySize > maxChunkBytes {
			flush()
			val = e.isbn13
		}
		entriesBuf = binary.AppendUvarint(entriesBuf, val)
		entriesBuf = binary.AppendUvarint(entriesBuf, uint64(e.workID))
		prevInChunk = e.isbn13
		chunkCount++
	}
	flush()
}

func writeTitleAliasChunks(w *snapshotWriter, arena []byte, entries []titleAliasEntry, maxChunkBytes int) {
	if len(entries) <= 1 || w.err != nil {
		return
	}
	if maxChunkBytes <= 0 || maxChunkBytes > defaultAliasChunkMaxBytes {
		maxChunkBytes = defaultAliasChunkMaxBytes
	}
	var (
		entriesBuf []byte
		payloadBuf []byte
		chunkCount uint64
	)
	flush := func() {
		if chunkCount == 0 || w.err != nil {
			return
		}
		payloadBuf = binary.AppendUvarint(payloadBuf[:0], chunkCount)
		payloadBuf = append(payloadBuf, entriesBuf...)
		w.rawRecord(opTitleAliasChunk, payloadBuf)
		entriesBuf = entriesBuf[:0]
		chunkCount = 0
	}
	for i := 1; i < len(entries); i++ {
		if w.err != nil {
			return
		}
		e := entries[i]
		title := arena[e.titleOff : e.titleOff+uint32(e.titleLen)]
		auth := arena[e.authOff : e.authOff+uint32(e.authLen)]
		entrySize := int(uvarintLen(uint64(e.workID))) + 1 +
			int(uvarintLen(uint64(len(title)))) + len(title) +
			int(uvarintLen(uint64(len(auth)))) + len(auth)
		if chunkCount > 0 && int(uvarintLen(chunkCount+1))+len(entriesBuf)+entrySize > maxChunkBytes {
			flush()
		}
		entriesBuf = binary.AppendUvarint(entriesBuf, uint64(e.workID))
		entriesBuf = append(entriesBuf, byte(e.kind))
		entriesBuf = binary.AppendUvarint(entriesBuf, uint64(len(title)))
		entriesBuf = append(entriesBuf, title...)
		entriesBuf = binary.AppendUvarint(entriesBuf, uint64(len(auth)))
		entriesBuf = append(entriesBuf, auth...)
		chunkCount++
	}
	flush()
}

func writeKeyOverrides(w *snapshotWriter, overrides []model.KeyOverride) {
	for i := range overrides {
		if w.err != nil {
			return
		}
		ov := overrides[i]
		w.record(opKeyOverride, &ov)
	}
}

// checkISBNStringAliasConflictLocked reports whether rawISBN parses to a valid
// canonical ISBN-13 owned by a work other than workID in immutable isbn_aliases.
func (s *Store) checkISBNStringAliasConflictLocked(workID uint32, rawISBN string) (canon13 uint64, aliasWork uint32, conflict bool) {
	if rawISBN == "" || len(s.isbnAliases) == 0 {
		return 0, 0, false
	}
	if c, ok := model.CanonicalISBN13Uint64(rawISBN); ok {
		if aw, found := s.lookupISBNAliasLocked(c); found && aw != workID {
			return c, aw, true
		}
	}
	return 0, 0, false
}

// verifyISBNAliasEditionOwnershipLocked enforces unified ISBN-13 ownership
// between concrete editions and immutable isbn_aliases. Pre-existing legacy
// concrete-to-concrete cross-format ISBN-10/ISBN-13 pairs across works remain
// tolerated during recovery/verification for backwards upgrade compatibility.
func (s *Store) verifyISBNAliasEditionOwnershipLocked() error {
	if len(s.isbnAliases) == 0 {
		return nil
	}
	for i, e := range s.editions[1:] {
		eid := uint32(i + 1)
		if e.isScrubbed() || s.editionOwners[eid] != 0 {
			continue
		}
		if isbn13 := string(s.editionBytes(eid, edISBN13)); isbn13 != "" {
			if _, aliasWork, conflict := s.checkISBNStringAliasConflictLocked(e.workID, isbn13); conflict {
				return invariant("edition %d ISBN13 %q conflicts with isbn_alias for work %d (edition work %d)", eid, isbn13, aliasWork, e.workID)
			}
		}
		if isbn10 := string(s.editionBytes(eid, edISBN10)); isbn10 != "" {
			if _, aliasWork, conflict := s.checkISBNStringAliasConflictLocked(e.workID, isbn10); conflict {
				return invariant("edition %d ISBN10 %q conflicts with isbn_alias for work %d (edition work %d)", eid, isbn10, aliasWork, e.workID)
			}
		}
	}
	return nil
}

// verifyAliasAndOverrideTargetsLocked verifies during normal snapshot load (and
// full invariant checks) that every isbn_alias, title_alias, and key_override
// targets an existing, non-scrubbed, global L1 work.
func (s *Store) verifyAliasAndOverrideTargetsLocked() error {
	for i, e := range s.isbnAliases {
		if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() || s.workOwners[e.workID] != 0 {
			return invariant("isbn_alias %d references unknown, scrubbed, or user-local work %d", i, e.workID)
		}
	}
	for idx := 1; idx < len(s.titleAliases); idx++ {
		e := s.titleAliases[idx]
		if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() || s.workOwners[e.workID] != 0 {
			return invariant("title_alias %d references unknown, scrubbed, or user-local work %d", idx, e.workID)
		}
	}
	for i, ov := range s.keyOverrides {
		if !s.workKeyExistsLocked(ov.ToKey) {
			return invariant("key_override %d ToKey %q does not resolve to an existing global work", i, ov.ToKey)
		}
	}
	return nil
}

func (s *Store) verifyAliasesAndOverridesLocked() error {
	// 1. Verify isbn_aliases: strictly increasing, valid ISBN-13, valid workID.
	var prevISBN uint64
	for i, e := range s.isbnAliases {
		if !model.ValidISBN13Uint64(e.isbn13) {
			return invariant("isbn_alias %d has invalid ISBN13 %d", i, e.isbn13)
		}
		if i > 0 && e.isbn13 <= prevISBN {
			return invariant("isbn_alias %d (%d) is not strictly greater than previous (%d)", i, e.isbn13, prevISBN)
		}
		if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() || s.workOwners[e.workID] != 0 {
			return invariant("isbn_alias %d references unknown, scrubbed, or user-local work %d", i, e.workID)
		}
		prevISBN = e.isbn13
	}

	// 2. Verify title_aliases: sentinel, spans, UTF-8, valid kind/workID, and hash bucket chains.
	if len(s.titleAliases) == 0 {
		if len(s.titleAliasArena) != 0 || len(s.titleAliasBuckets) != 0 {
			return invariant("empty title_aliases retains arena or buckets")
		}
	} else {
		if s.titleAliases[0] != (titleAliasEntry{}) {
			return invariant("title_aliases sentinel corrupted")
		}
		live := len(s.titleAliases) - 1
		if live == 0 {
			if len(s.titleAliasArena) != 0 || len(s.titleAliasBuckets) != 0 {
				return invariant("sentinel-only title_aliases retains arena or buckets")
			}
		} else {
			if len(s.titleAliasBuckets) == 0 || len(s.titleAliasBuckets)&(len(s.titleAliasBuckets)-1) != 0 {
				return invariant("title_aliases bucket capacity %d is not a positive power of two", len(s.titleAliasBuckets))
			}
			for idx := 1; idx < len(s.titleAliases); idx++ {
				e := s.titleAliases[idx]
				if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() || s.workOwners[e.workID] != 0 {
					return invariant("title_alias %d references unknown, scrubbed, or user-local work %d", idx, e.workID)
				}
				if !e.kind.Valid() {
					return invariant("title_alias %d has invalid kind %d", idx, e.kind)
				}
				if e.titleLen == 0 || int(e.titleLen) > MaxTitleAliasTitleBytes {
					return invariant("title_alias %d has invalid title length %d", idx, e.titleLen)
				}
				if int(e.authLen) > MaxTitleAliasAuthorBytes {
					return invariant("title_alias %d has invalid author length %d", idx, e.authLen)
				}
				if !inSpan(e.titleOff, uint32(e.titleLen), len(s.titleAliasArena)) ||
					!inSpan(e.authOff, uint32(e.authLen), len(s.titleAliasArena)) {
					return invariant("title_alias %d arena span out of bounds", idx)
				}
				titleBytes := s.titleAliasArena[e.titleOff : e.titleOff+uint32(e.titleLen)]
				authBytes := s.titleAliasArena[e.authOff : e.authOff+uint32(e.authLen)]
				if !utf8.Valid(titleBytes) || (e.authLen > 0 && !utf8.Valid(authBytes)) {
					return invariant("title_alias %d has invalid UTF-8", idx)
				}
			}
			mask := uint64(len(s.titleAliasBuckets) - 1)
			seen := make([]bool, len(s.titleAliases))
			visited := 0
			for b, head := range s.titleAliasBuckets {
				for idx := head; idx != 0; idx = s.titleAliases[idx].next {
					if int(idx) >= len(s.titleAliases) || seen[idx] {
						return invariant("title_alias bucket %d has invalid or cyclic entry %d", b, idx)
					}
					e := s.titleAliases[idx]
					titleBytes := s.titleAliasArena[e.titleOff : e.titleOff+uint32(e.titleLen)]
					if fnv64a(titleBytes)&mask != uint64(b) {
						return invariant("title_alias entry %d is in wrong hash bucket %d", idx, b)
					}
					seen[idx] = true
					visited++
				}
			}
			if visited != live {
				return invariant("title_alias hash buckets cover %d of %d entries", visited, live)
			}
		}
	}

	// 3. Verify key_overrides: valid, unique FromKey, existing ToKey, exact index match.
	if len(s.keyOverrideByFrom) != len(s.keyOverrides) {
		return invariant("key_override index count %d != slice len %d", len(s.keyOverrideByFrom), len(s.keyOverrides))
	}
	for i, ov := range s.keyOverrides {
		if err := ov.Validate(); err != nil {
			return invariant("key_override %d invalid: %v", i, err)
		}
		idx, ok := s.keyOverrideByFrom[ov.FromKey]
		if !ok || idx != uint32(i) {
			return invariant("key_override %d FromKey %q index mismatch", i, ov.FromKey)
		}
		if !s.workKeyExistsLocked(ov.ToKey) {
			return invariant("key_override %d ToKey %q does not resolve to an existing work", i, ov.ToKey)
		}
	}

	// 4. Verify unified ISBN-13 ownership across concrete editions and isbn_aliases.
	return s.verifyISBNAliasEditionOwnershipLocked()
}
