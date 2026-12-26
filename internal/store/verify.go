package store

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"

	"hashbooks/internal/model"
)

// VerifyInvariants checks the store's in-memory indexes against their records.
// Cold users are pre-hydrated and pinned outside walMu so lock order never
// deadlocks against ViewLibrary callbacks acquiring catalogMu/accountsMu.
// Like other methods taking walMu, it must not be called from a LibraryView callback.
func (s *Store) VerifyInvariants() error {
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()

	var pinned []*userSlot
	defer func() {
		for _, slot := range pinned {
			s.unpinLibrary(slot)
		}
	}()

	for {
		s.libsMu.RLock()
		n := len(s.libs)
		s.libsMu.RUnlock()

		for uid := uint32(len(pinned) + 1); int(uid) < n; uid++ {
			slot, err := s.pinHotLibrary(uid)
			if err != nil {
				return err
			}
			pinned = append(pinned, slot)
		}

		s.walMu.Lock()
		s.libsMu.RLock()
		curN := len(s.libs)
		s.libsMu.RUnlock()
		if curN > len(pinned)+1 {
			s.walMu.Unlock()
			continue
		}
		err := s.verifyInvariantsLocked()
		s.walMu.Unlock()
		return err
	}
}

func (s *Store) verifyInvariantsLocked() error {
	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	s.libsMu.RLock()
	defer s.libsMu.RUnlock()

	for _, verify := range []func() error{s.verifyCatalog, s.verifyAccounts, s.verifyLibraries, s.search.verify} {
		if err := verify(); err != nil {
			return err
		}
	}
	return nil
}

func invariant(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

func inSpan(off, size uint32, n int) bool {
	end := uint64(off) + uint64(size)
	return end <= uint64(n) && end <= math.MaxUint32
}

func verifyHash(name string, h idHash, n, count int, optional bool, key func(uint32) []byte) error {
	if len(h) != 0 && len(h)&(len(h)-1) != 0 {
		return invariant("%s hash capacity %d", name, len(h))
	}
	seen := make([]bool, n)
	used := 0
	for slot, id := range h {
		if id == 0 {
			continue
		}
		if !exists(id, n) || seen[id] || (optional && len(key(id)) == 0) {
			return invariant("%s hash slot %d has invalid or repeated ID %d", name, slot, id)
		}
		seen[id] = true
		used++
	}
	if used != count || used > len(h)/2 {
		return invariant("%s hash count %d, recorded %d, capacity %d", name, used, count, len(h))
	}
	for i := 1; i < n; i++ {
		id := uint32(i)
		value := key(id)
		if optional && len(value) == 0 {
			continue
		}
		if !seen[id] || h.find(string(value), key) != id {
			return invariant("%s hash cannot resolve ID %d", name, id)
		}
	}
	return nil
}

func (s *Store) verifyCatalog() error {
	if len(s.works) == 0 || len(s.authors) == 0 || len(s.editions) == 0 ||
		len(s.workEdHead) != len(s.works) || len(s.edNext) != len(s.editions) {
		return invariant("catalog slot or edition link dimensions")
	}
	for i, a := range s.authors[1:] {
		if !inSpan(a.off, a.len, len(s.authorText)) {
			return invariant("author %d text span", i+1)
		}
	}
	for i, w := range s.works[1:] {
		if !inSpan(w.keyOff, w.keyLen, len(s.workText)) || !inSpan(w.titleOff, w.titleLen, len(s.workText)) {
			return invariant("work %d text span", i+1)
		}
		off, n := w.authOff, uint32(w.authLen)
		if n == math.MaxUint16 {
			if !inSpan(off, 1, len(s.workAuthors)) {
				return invariant("work %d extended author count offset", i+1)
			}
			off, n = off+1, s.workAuthors[off]
			if n < math.MaxUint16 {
				return invariant("work %d extended author count %d", i+1, n)
			}
		}
		if !inSpan(off, n, len(s.workAuthors)) || (!w.hasAuthors() && n != 0) {
			return invariant("work %d author span", i+1)
		}
		for _, id := range s.workAuthors[off : off+n] {
			if !exists(id, len(s.authors)) {
				return invariant("work %d references author %d", i+1, id)
			}
		}
	}
	if err := verifyHash("work key", s.workKeyHash, len(s.works), s.workKeyCount, true, s.workKeyBytes); err != nil {
		return err
	}
	if err := verifyHash("author", s.authorHash, len(s.authors), len(s.authors)-1, false, s.workAuthorBytes); err != nil {
		return err
	}
	for i, e := range s.editions[1:] {
		if !exists(e.workID, len(s.works)) {
			return invariant("edition %d references work %d", i+1, e.workID)
		}
		for field, span := range e.text {
			if !inSpan(span.off, span.len, len(s.editionText)) {
				return invariant("edition %d text span %d", i+1, field)
			}
		}
	}
	if err := verifyLinks("work editions", len(s.works), len(s.editions), s.edNext,
		func(i int) childEnds { return childEnds{first: s.workEdHead[i]} },
		func(parent, child uint32) bool { return s.editions[child].workID == parent }, false); err != nil {
		return err
	}
	for i, name := range [...]string{"ISBN13", "ISBN10", "ASIN", "OpenLibraryKey", "GoodreadsID"} {
		if err := verifyHash(name, s.editionIDs[i], len(s.editions), s.editionIDCounts[i], true, s.editionKey(i)); err != nil {
			return err
		}
	}
	return nil
}

func verifyIndex[R any, K comparable](name string, records []R, index map[K]uint32, key func(R) K, optional bool) error {
	var zero K
	count := 0
	for i, r := range records[1:] {
		k := key(r)
		if optional && k == zero {
			continue
		}
		if index[k] != uint32(i+1) {
			return invariant("%s index cannot resolve ID %d", name, i+1)
		}
		count++
	}
	if count != len(index) {
		return invariant("%s index count %d, expected %d", name, len(index), count)
	}
	return nil
}

func verifyOwners[K comparable](name string, byUser map[uint32][]K, users, count int, owner func(K) uint32) error {
	seen := make(map[K]bool, count)
	for user, keys := range byUser {
		if !exists(user, users) {
			return invariant("%s index references user %d", name, user)
		}
		for _, key := range keys {
			if seen[key] || owner(key) != user {
				return invariant("%s index for user %d has invalid or repeated key %v", name, user, key)
			}
			seen[key] = true
		}
	}
	if len(seen) != count {
		return invariant("%s index covers %d of %d records", name, len(seen), count)
	}
	return nil
}

func (s *Store) verifyAccounts() error {
	if len(s.users) == 0 || len(s.tokens) == 0 {
		return invariant("missing account sentinels")
	}
	for i, u := range s.users[1:] {
		if u.ID != uint32(i+1) {
			return invariant("user slot %d contains ID %d", i+1, u.ID)
		}
	}
	for _, idx := range []struct {
		name string
		data map[string]uint32
		key  func(model.User) string
	}{
		{"user key", s.userKeys, func(u model.User) string { return u.Key }},
		{"handle", s.handles, func(u model.User) string { return normalizeName(u.Handle) }},
		{"email", s.emails, func(u model.User) string { return normalizeName(u.Email) }},
	} {
		if err := verifyIndex(idx.name, s.users, idx.data, idx.key, idx.name == "email"); err != nil {
			return err
		}
	}
	if err := verifyOwners("identity", s.identitiesByUser, len(s.users), len(s.identities), func(k identityKey) uint32 {
		id := s.identities[k]
		if id.Provider != k.provider || id.SubjectID != k.subject {
			return 0
		}
		return id.UserID
	}); err != nil {
		return err
	}
	for i, token := range s.tokens[1:] {
		if token == nil {
			return invariant("token slot %d is nil", i+1)
		}
		if token.ID != uint32(i+1) {
			return invariant("token slot %d contains ID %d", i+1, token.ID)
		}
	}
	if err := verifyIndex("token ID", s.tokens, s.tokenIDs, func(t *accessTokenState) [32]byte { return t.TokenHash }, false); err != nil {
		return err
	}
	return verifyOwners("token", s.tokensByUser, len(s.users), len(s.tokens)-1, func(id uint32) uint32 {
		if !exists(id, len(s.tokens)) || s.tokens[id] == nil {
			return 0
		}
		return s.tokens[id].UserID
	})
}

const (
	idBitsetDenseLimit = 1 << 20 // 1,048,576 IDs -> at most 128 KiB dense
	idBitsetInitWords  = 4096    // 32 KiB initial dense slice
)

// idBitset tracks seen 1-based uint32 IDs in compact pointer-free []uint64 words
// (grown on demand up to idBitsetDenseLimit) and falls back to on-demand 4096-bit
// chunks for larger maxID so forged sparse files with huge maxID cannot trigger
// OOM preallocation before real records are decoded (Astra M1).
type idBitset struct {
	words  []uint64
	chunks map[uint32]*[64]uint64
	count  uint64
	maxID  uint32
}

func newIDBitset(maxID uint32) idBitset {
	if maxID == 0 {
		return idBitset{}
	}
	if maxID > idBitsetDenseLimit {
		return idBitset{maxID: maxID}
	}
	wantWords := int((uint64(maxID) + 64) / 64)
	return idBitset{words: make([]uint64, min(wantWords, idBitsetInitWords)), maxID: maxID}
}

func (b *idBitset) add(id uint32) bool {
	if id == 0 || id > b.maxID {
		return false
	}
	if b.maxID > idBitsetDenseLimit {
		chunkIdx := id >> 12
		wordIdx := (id >> 6) & 63
		mask := uint64(1) << (id & 63)
		if b.chunks == nil {
			b.chunks = make(map[uint32]*[64]uint64)
		}
		ch := b.chunks[chunkIdx]
		if ch == nil {
			ch = new([64]uint64)
			b.chunks[chunkIdx] = ch
		}
		if ch[wordIdx]&mask != 0 {
			return false
		}
		ch[wordIdx] |= mask
		b.count++
		return true
	}
	w := int(id >> 6)
	if w >= len(b.words) {
		maxWords := int((uint64(b.maxID) + 64) / 64)
		need := w + 1
		newLen := min(max(len(b.words)*2, need), maxWords)
		grown := make([]uint64, newLen)
		copy(grown, b.words)
		b.words = grown
	}
	mask := uint64(1) << (id & 63)
	if b.words[w]&mask != 0 {
		return false
	}
	b.words[w] |= mask
	b.count++
	return true
}

func (b *idBitset) complete() bool {
	return b.count == uint64(b.maxID)
}

func verifyUserIDs[R any](name string, seen *idBitset, records []R, user uint32, start int, ids func(R) (uint32, uint32)) error {
	if len(records) < start {
		return invariant("user %d missing %s sentinel", user, name)
	}
	var prev uint32
	for i := start; i < len(records); i++ {
		id, owner := ids(records[i])
		if id <= prev || owner != user || !seen.add(id) {
			return invariant("user %d %s local slot %d has invalid or duplicate ID %d", user, name, i, id)
		}
		prev = id
	}
	return nil
}

func (s *Store) verifyLibraries() error {
	if len(s.libs) != len(s.users) {
		return invariant("library/user count mismatch")
	}
	// Pre-check totals before allocating bitsets so a corrupt max*ID cannot OOM.
	var totals [4]uint64
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if slot == nil {
			return invariant("user %d missing slot", user)
		}
		slot.mu.RLock()
		lib := slot.lib
		if lib == nil || len(lib.books) < 1 || len(lib.reads) < 1 || len(lib.logs) < 1 {
			slot.mu.RUnlock()
			return invariant("user %d missing library or sentinels", user)
		}
		totals[0] += uint64(len(lib.books) - 1)
		totals[1] += uint64(len(lib.reads) - 1)
		totals[2] += uint64(len(lib.logs) - 1)
		totals[3] += uint64(len(lib.jobs))
		slot.mu.RUnlock()
	}
	maxIDs := [4]uint32{s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID}
	names := [4]string{"book", "read", "log", "job"}
	for i := range totals {
		if totals[i] != uint64(maxIDs[i]) {
			return invariant("%s ID coverage mismatch: %d records, maxID %d", names[i], totals[i], maxIDs[i])
		}
	}
	books := newIDBitset(s.maxBookID)
	reads := newIDBitset(s.maxReadID)
	logs := newIDBitset(s.maxLogID)
	jobs := newIDBitset(s.maxJobID)
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		slot.mu.RLock()
		err := s.verifyLibrary(user, slot.lib, slot.activeImportCount.Load(), &books, &reads, &logs, &jobs)
		slot.mu.RUnlock()
		if err != nil {
			return err
		}
	}
	for i, bs := range []*idBitset{&books, &reads, &logs, &jobs} {
		if !bs.complete() {
			return invariant("%s ID coverage incomplete: %d of %d", names[i], bs.count, bs.maxID)
		}
	}
	return nil
}

// verifyLibrariesStreaming verifies all user libraries for offline read-only VerifyBackup
// in O(1) user memory for untouched cold users, combined with global ID bitsets.
func (s *Store) verifyLibrariesStreaming() error {
	if len(s.libs) != len(s.users) {
		return invariant("library/user count mismatch")
	}
	// Pre-check totals and on-disk cold file sizes BEFORE allocating bitsets so a
	// forged tiny manifest with huge counts or huge byteLen cannot OOM (P9).
	var totals [4]uint64
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if slot == nil {
			return invariant("user %d missing slot", user)
		}
		if slot.state == stateHot {
			lib := slot.lib
			if lib == nil || len(lib.books) < 1 || len(lib.reads) < 1 || len(lib.logs) < 1 {
				return invariant("user %d missing library or sentinels", user)
			}
			totals[0] += uint64(len(lib.books) - 1)
			totals[1] += uint64(len(lib.reads) - 1)
			totals[2] += uint64(len(lib.logs) - 1)
			totals[3] += uint64(len(lib.jobs))
		} else if desc, ok := s.currentGens[user]; ok && desc.gen != 0 {
			if !validUserGenByteBounds(desc) {
				return invariant("user %d manifest counts exceed byteLen %d", user, desc.byteLen)
			}
			path := userGenPath(s.dir, user, desc.gen)
			fi, err := os.Lstat(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("%w %q", errMissingUserGen, path)
				}
				return err
			}
			if !fi.Mode().IsRegular() || uint64(fi.Size()) != desc.byteLen {
				return invariant("user %d generation file size mismatch", user)
			}
			totals[0] += uint64(desc.bookCount)
			totals[1] += uint64(desc.readCount)
			totals[2] += uint64(desc.logCount)
			totals[3] += uint64(desc.jobCount)
		}
	}
	maxIDs := [4]uint32{s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID}
	names := [4]string{"book", "read", "log", "job"}
	for i := range totals {
		if totals[i] != uint64(maxIDs[i]) {
			return invariant("%s ID coverage mismatch: %d records, maxID %d", names[i], totals[i], maxIDs[i])
		}
	}
	books := newIDBitset(s.maxBookID)
	reads := newIDBitset(s.maxReadID)
	logs := newIDBitset(s.maxLogID)
	jobs := newIDBitset(s.maxJobID)
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if slot.state == stateHot {
			if err := s.verifyLibrary(user, slot.lib, slot.activeImportCount.Load(), &books, &reads, &logs, &jobs); err != nil {
				return err
			}
			continue
		}
		desc, ok := s.currentGens[user]
		if !ok || desc.gen == 0 {
			if slot.activeImportCount.Load() != 0 {
				return invariant("user %d empty cold library has nonzero activeImportCount", user)
			}
			continue
		}
		path := userGenPath(s.dir, user, desc.gen)
		lib, err := readUserGenFileDesc(path, desc, s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID, s.checkWorkEdition)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w %q", errMissingUserGen, path)
			}
			return err
		}
		if err := s.verifyLibrary(user, lib, desc.activeImportCount, &books, &reads, &logs, &jobs); err != nil {
			return err
		}
		// lib goes out of scope immediately so GC reclaims it before the next user.
	}
	for i, bs := range []*idBitset{&books, &reads, &logs, &jobs} {
		if !bs.complete() {
			return invariant("%s ID coverage incomplete: %d of %d", names[i], bs.count, bs.maxID)
		}
	}
	return nil
}

func (s *Store) verifyLibrary(user uint32, lib *userLibrary, expectedActiveImports uint32, books, reads, logs, jobs *idBitset) error {
	for _, err := range []error{
		verifyUserIDs("book", books, lib.books, user, 1, func(b model.UserBook) (uint32, uint32) { return b.ID, b.UserID }),
		verifyUserIDs("read", reads, lib.reads, user, 1, func(r model.ReadThrough) (uint32, uint32) { return r.ID, r.UserID }),
		verifyUserIDs("log", logs, lib.logs, user, 1, func(p model.ProgressLog) (uint32, uint32) { return p.ID, user }),
		verifyUserIDs("job", jobs, lib.jobs, user, 0, func(j model.ImportJob) (uint32, uint32) { return j.ID, j.UserID }),
	} {
		if err != nil {
			return err
		}
	}
	if err := s.verifyLibraryCatalogRefsLocked(lib); err != nil {
		return err
	}
	var actualActive uint32
	for i := range lib.jobs {
		if isActiveImportStatus(lib.jobs[i].Status) {
			actualActive++
		}
	}
	if actualActive != expectedActiveImports {
		return invariant("user %d activeImportCount %d, expected %d", user, expectedActiveImports, actualActive)
	}
	if err := verifyIndex("library book by work", lib.books, lib.byWork, func(b model.UserBook) uint32 { return b.WorkID }, false); err != nil {
		return err
	}
	if err := lib.bookReads.verify("book reads", len(lib.books), len(lib.reads), func(p, c uint32) bool {
		return lib.reads[c].UserBookID == lib.books[p].ID
	}); err != nil {
		return err
	}
	if err := lib.readLogs.verify("read logs", len(lib.reads), len(lib.logs), func(p, c uint32) bool {
		return lib.logs[c].ReadThroughID == lib.reads[p].ID
	}); err != nil {
		return err
	}
	// Import rows are stored as job -> row index -> record.
	for job, rows := range lib.rows {
		if _, found := lib.jobIndex(job); !found || len(rows) == 0 {
			return invariant("user %d has orphan or empty import row bucket %d", user, job)
		}
		for index, row := range rows {
			if row.UserID != user || row.JobID != job || row.RowIndex != index {
				return invariant("user %d job %d row %d has mismatched keys", user, job, index)
			}
		}
	}
	if len(lib.smartShelves) > model.MaxSmartShelves {
		return invariant("user %d has %d smart shelves (max %d)", user, len(lib.smartShelves), model.MaxSmartShelves)
	}
	seenSmartID := make(map[uint32]bool, len(lib.smartShelves))
	seenSmartName := make(map[string]bool, len(lib.smartShelves))
	for _, sh := range lib.smartShelves {
		if sh.ID == 0 || sh.ID > lib.nextSmartShelf || seenSmartID[sh.ID] {
			return invariant("user %d has invalid or duplicate smart shelf ID %d", user, sh.ID)
		}
		if err := sh.Validate(); err != nil {
			return invariant("user %d smart shelf %d invalid: %v", user, sh.ID, err)
		}
		name := normalizeName(sh.Name)
		if seenSmartName[name] {
			return invariant("user %d has duplicate smart shelf name %q", user, sh.Name)
		}
		seenSmartID[sh.ID] = true
		seenSmartName[name] = true
	}
	return nil
}

func (c children) verify(name string, parents, count int, belongs func(uint32, uint32) bool) error {
	if len(c.ends) != parents && (parents != 1 || len(c.ends) != 0) {
		return invariant("%s parent link count", name)
	}
	return verifyLinks(name, parents, count, c.next, func(i int) childEnds { return c.ends[i] }, belongs, true)
}

func verifyLinks(name string, parents, count int, next []uint32, ends func(int) childEnds, belongs func(uint32, uint32) bool, checkLast bool) error {
	if len(next) != count && (count != 1 || len(next) != 0) {
		return invariant("%s child link count", name)
	}
	seen := make([]bool, count)
	visited := 0
	for i := 1; i < parents; i++ {
		link := ends(i)
		var last uint32
		for id := link.first; id != 0; id = next[id] {
			if !exists(id, count) || seen[id] || !belongs(uint32(i), id) {
				return invariant("%s parent %d has invalid or repeated child %d", name, i, id)
			}
			seen[id] = true
			visited++
			last = id
		}
		if checkLast && last != link.last {
			return invariant("%s parent %d tail %d, expected %d", name, i, link.last, last)
		}
	}
	if visited != count-1 {
		return invariant("%s visited %d of %d children", name, visited, count-1)
	}
	return nil
}

func (x *searchIndex) verify() error {
	var previous []byte
	var postOff uint32
	for i, term := range x.baseVocab {
		if !inSpan(term.termOff, uint32(term.termLen), len(x.baseVocabBytes)) ||
			term.postOff < postOff || uint64(term.postOff) > uint64(len(x.basePostings)) {
			return invariant("search vocabulary slot %d offsets", i)
		}
		value := x.term(term)
		if i != 0 && bytes.Compare(previous, value) >= 0 {
			return invariant("search vocabulary out of order at slot %d", i)
		}
		previous, postOff = value, term.postOff
	}
	for i := 1; i < len(x.baseExactTitle); i++ {
		if x.baseExactTitle[i-1].hash > x.baseExactTitle[i].hash {
			return invariant("search exact-title hashes out of order at slot %d", i)
		}
	}
	for i, entry := range x.baseHighDFIdx {
		if uint64(entry.vocabIdx) >= uint64(len(x.baseVocab)) ||
			!inSpan(entry.off, uint32(entry.n), len(x.baseHighDF)) ||
			(i != 0 && x.baseHighDFIdx[i-1].vocabIdx >= entry.vocabIdx) {
			return invariant("search high-frequency index slot %d", i)
		}
	}
	for i := 1; i < len(x.baseEytz); i++ {
		e := x.baseEytz[i]
		if uint64(e.baseIdx) >= uint64(len(x.baseVocab)) {
			return invariant("search Eytzinger slot %d references vocabulary %d", i, e.baseIdx)
		}
		v := x.baseVocab[e.baseIdx]
		if e.termOff != v.termOff || e.termLen != v.termLen {
			return invariant("search Eytzinger slot %d term differs from vocabulary", i)
		}
	}
	return nil
}
