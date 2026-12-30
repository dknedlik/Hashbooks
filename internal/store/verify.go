package store

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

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

	var nextUID uint32 = 1
	for {
		s.libsMu.RLock()
		n := len(s.libs)
		s.libsMu.RUnlock()

		for ; int(nextUID) < n; nextUID++ {
			slot, err := s.pinHotLibrary(nextUID)
			if err != nil {
				if errors.Is(err, ErrNotFound) && s.isUserErased(nextUID) {
					continue
				}
				return err
			}
			pinned = append(pinned, slot)
		}

		s.walMu.Lock()
		s.libsMu.RLock()
		curN := len(s.libs)
		s.libsMu.RUnlock()
		if curN > int(nextUID) {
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
		len(s.workEdHead) != len(s.works) || len(s.referenceEditionID) != len(s.works) ||
		len(s.edNext) != len(s.editions) ||
		len(s.workAliasHead) != len(s.works) || len(s.mergedAliases) == 0 ||
		len(s.mergedAliasNext) != len(s.mergedAliases) {
		return invariant("catalog slot, edition link, reference map, or alias dimensions")
	}
	if s.mergedAliases[0] != (mergedAlias{}) || s.mergedAliasNext[0] != 0 || s.referenceEditionID[0] != 0 {
		return invariant("merged alias or reference edition sentinel corrupted")
	}
	for i, a := range s.authors[1:] {
		if !inSpan(a.off, a.len, len(s.authorText)) {
			return invariant("author %d text span", i+1)
		}
	}
	for i, w := range s.works[1:] {
		wid := uint32(i + 1)
		if w.isScrubbed() {
			if w != (workSlot{}) || s.workOwners[wid] != 0 || s.workEdHead[wid] != 0 ||
				s.workAliasHead[wid] != 0 || s.referenceEditionID[wid] != 0 {
				return invariant("scrubbed work %d retains non-zero slot, owner, or links", wid)
			}
			if _, hasMeta := s.workMeta[wid]; hasMeta {
				return invariant("scrubbed work %d retains workMeta", wid)
			}
			if _, hasPrivAuth := s.privateWorkAuthors[wid]; hasPrivAuth {
				return invariant("scrubbed work %d retains private authors", wid)
			}
			continue
		}
		if w.flags&^workSlotFlagsMask != 0 {
			return invariant("work %d has invalid flags 0x%x", wid, w.flags)
		}
		if !inSpan(w.keyOff, w.keyLen, len(s.workText)) || !inSpan(w.titleOff, w.titleLen, len(s.workText)) {
			return invariant("work %d text span", wid)
		}
		owner := s.workOwners[wid]
		if owner != 0 {
			if !exists(owner, len(s.users)) || s.users[owner].Erased {
				return invariant("user-local work %d references unknown or erased user %d", wid, owner)
			}
			if w.coverLocked() {
				return invariant("user-local work %d has cover lock set", wid)
			}
			if s.workAliasHead[wid] != 0 {
				return invariant("user-local work %d retains merged aliases", wid)
			}
			if w.authOff != 0 || w.authLen != 0 {
				return invariant("user-local work %d references global workAuthors arena", wid)
			}
			if !w.hasAuthors() && len(s.privateWorkAuthors[wid]) != 0 {
				return invariant("user-local work %d has private authors without hasAuthors flag", wid)
			}
		}
		if w.keyLen != 0 {
			k := string(s.workKeyBytes(wid))
			if model.CanonicalWorkKey(k) != k {
				return invariant("work %d has unnormalized OL key %q", wid, k)
			}
			if (strings.HasPrefix(k, "loc:") || strings.HasPrefix(k, "se:")) && !model.IsValidNonOLWorkKey(k) {
				return invariant("work %d has invalid non-OL key %q", wid, k)
			}
		}
		if owner == 0 {
			off, n := w.authOff, uint32(w.authLen)
			if n == math.MaxUint16 {
				if !inSpan(off, 1, len(s.workAuthors)) {
					return invariant("work %d extended author count offset", wid)
				}
				off, n = off+1, s.workAuthors[off]
				if n < math.MaxUint16 {
					return invariant("work %d extended author count %d", wid, n)
				}
			}
			if !inSpan(off, n, len(s.workAuthors)) || (!w.hasAuthors() && n != 0) {
				return invariant("work %d author span", wid)
			}
			for _, id := range s.workAuthors[off : off+n] {
				if !exists(id, len(s.authors)) {
					return invariant("work %d references author %d", wid, id)
				}
			}
		}
	}
	for wid, authors := range s.privateWorkAuthors {
		if !exists(wid, len(s.works)) || s.works[wid].isScrubbed() || s.workOwners[wid] == 0 || !s.works[wid].hasAuthors() || len(authors) == 0 {
			return invariant("privateWorkAuthors entry for work %d is invalid", wid)
		}
	}
	for wid, owner := range s.workOwners {
		if !exists(wid, len(s.works)) || s.works[wid].isScrubbed() || owner == 0 || !exists(owner, len(s.users)) || s.users[owner].Erased {
			return invariant("workOwners entry (%d -> %d) invalid", wid, owner)
		}
	}
	if err := verifyOwners("user-local work", s.userOwnedWorks, len(s.users), len(s.workOwners), func(wid uint32) uint32 {
		return s.workOwners[wid]
	}); err != nil {
		return err
	}
	for wid := range s.workMeta {
		if !exists(wid, len(s.works)) || s.works[wid].isScrubbed() {
			return invariant("workMeta references unknown or scrubbed work %d", wid)
		}
	}
	if err := verifyHash("work key", s.workKeyHash, len(s.works), s.workKeyCount, true, s.globalWorkKeyBytes); err != nil {
		return err
	}
	if err := verifyHash("author", s.authorHash, len(s.authors), len(s.authors)-1, false, s.workAuthorBytes); err != nil {
		return err
	}
	liveAliases := 0
	for i, a := range s.mergedAliases[1:] {
		aid := uint32(i + 1)
		if a.targetWorkID == 0 {
			if a.keyOff != 0 || a.keyLen != 0 || s.mergedAliasNext[aid] != 0 {
				return invariant("tombstoned merged alias %d retains span or link", aid)
			}
			continue
		}
		if !exists(a.targetWorkID, len(s.works)) || s.works[a.targetWorkID].isScrubbed() || s.workOwners[a.targetWorkID] != 0 {
			return invariant("merged alias %d references unknown, scrubbed, or user-local work %d", aid, a.targetWorkID)
		}
		if a.keyLen == 0 || !inSpan(a.keyOff, a.keyLen, len(s.mergedAliasText)) {
			return invariant("merged alias %d text span", aid)
		}
		k := string(s.mergedAliasKeyBytes(aid))
		if !model.IsValidOLWorkKey(k) && !model.IsValidNonOLWorkKey(k) {
			return invariant("merged alias %d has invalid key %q", aid, k)
		}
		if s.workKeyHash.find(k, s.globalWorkKeyBytes) != 0 {
			return invariant("merged alias %d key %q collides with canonical work key", aid, k)
		}
		liveAliases++
	}
	if liveAliases != s.mergedAliasCount {
		return invariant("merged alias live count %d, recorded %d", liveAliases, s.mergedAliasCount)
	}
	if err := verifyHash("merged alias", s.mergedAliasHash, len(s.mergedAliases), s.mergedAliasCount, true, s.mergedAliasKeyBytes); err != nil {
		return err
	}
	seenAlias := make([]bool, len(s.mergedAliases))
	visitedAliases := 0
	for wid := 1; wid < len(s.works); wid++ {
		for aid := s.workAliasHead[wid]; aid != 0; aid = s.mergedAliasNext[aid] {
			if !exists(aid, len(s.mergedAliases)) || seenAlias[aid] ||
				s.mergedAliases[aid].targetWorkID != uint32(wid) || s.mergedAliases[aid].keyLen == 0 {
				return invariant("work %d alias reverse list has invalid, dead, or repeated node %d", wid, aid)
			}
			seenAlias[aid] = true
			visitedAliases++
		}
	}
	if visitedAliases != s.mergedAliasCount {
		return invariant("merged alias reverse lists cover %d of %d live aliases", visitedAliases, s.mergedAliasCount)
	}
	scrubbedEditions := 0
	for i, e := range s.editions[1:] {
		eid := uint32(i + 1)
		if e.isScrubbed() {
			if e != (editionSlot{}) || s.edNext[eid] != 0 || s.editionOwners[eid] != 0 {
				return invariant("scrubbed edition %d retains non-zero slot, link, or owner", eid)
			}
			if _, hasCov := s.editionCovers[eid]; hasCov {
				return invariant("scrubbed edition %d retains cover hash", eid)
			}
			if _, hasContrib := s.editionContribs[eid]; hasContrib {
				return invariant("scrubbed edition %d retains contributors", eid)
			}
			scrubbedEditions++
			continue
		}
		if !exists(e.workID, len(s.works)) || s.works[e.workID].isScrubbed() {
			return invariant("edition %d references unknown or scrubbed work %d", eid, e.workID)
		}
		eOwner := s.editionOwners[eid]
		if eOwner != 0 && (!exists(eOwner, len(s.users)) || s.users[eOwner].Erased) {
			return invariant("user-local edition %d references unknown or erased user %d", eid, eOwner)
		}
		wOwner := s.workOwners[e.workID]
		if wOwner != 0 && eOwner != wOwner {
			return invariant("edition %d owner %d mismatches user-local work %d owner %d", eid, eOwner, e.workID, wOwner)
		}
		if wOwner == 0 && eOwner != 0 && e.flags&model.EditionFlagReference != 0 {
			return invariant("user-local edition %d on global work %d has EditionFlagReference", eid, e.workID)
		}
		if e.flags&^model.EditionFlagsAllMask != 0 ||
			e.flags&(model.EditionFlagReference|model.EditionFlagDelta) == (model.EditionFlagReference|model.EditionFlagDelta) {
			return invariant("edition %d has invalid flags 0x%x", eid, e.flags)
		}
		if e.flags&model.EditionFlagReference != 0 && s.referenceEditionID[e.workID] != eid {
			return invariant("work %d referenceEditionID %d does not match reference edition %d", e.workID, s.referenceEditionID[e.workID], eid)
		}
		for field, span := range e.text {
			if !inSpan(span.off, span.len, len(s.editionText)) {
				return invariant("edition %d text span %d", eid, field)
			}
		}
	}
	for eid, owner := range s.editionOwners {
		if !exists(eid, len(s.editions)) || s.editions[eid].isScrubbed() || owner == 0 || !exists(owner, len(s.users)) || s.users[owner].Erased {
			return invariant("editionOwners entry (%d -> %d) invalid", eid, owner)
		}
	}
	if err := verifyOwners("user-local edition", s.userOwnedEditions, len(s.users), len(s.editionOwners), func(eid uint32) uint32 {
		return s.editionOwners[eid]
	}); err != nil {
		return err
	}
	for wid := 1; wid < len(s.works); wid++ {
		refID := s.referenceEditionID[wid]
		if refID == 0 {
			continue
		}
		if !exists(refID, len(s.editions)) ||
			s.editions[refID].isScrubbed() ||
			s.editions[refID].workID != uint32(wid) ||
			s.editions[refID].flags&model.EditionFlagReference == 0 {
			return invariant("work %d referenceEditionID %d is invalid or not a reference edition", wid, refID)
		}
	}
	if err := verifyWorkEditionLinks(s.works, s.editions, s.workEdHead, s.edNext, scrubbedEditions); err != nil {
		return err
	}
	for i, name := range [...]string{"ISBN13", "ISBN10", "ASIN", "OpenLibraryKey", "GoodreadsID"} {
		if err := verifyHash(name, s.editionIDs[i], len(s.editions), s.editionIDCounts[i], true, s.globalEditionKey(i)); err != nil {
			return err
		}
	}
	return s.verifyAliasesAndOverridesLocked()
}

func verifyWorkEditionLinks(works []workSlot, editions []editionSlot, workEdHead, edNext []uint32, scrubbedEditions int) error {
	if len(edNext) != len(editions) {
		return invariant("work editions child link count")
	}
	seen := make([]bool, len(editions))
	visited := 0
	for wid := 1; wid < len(works); wid++ {
		for eid := workEdHead[wid]; eid != 0; eid = edNext[eid] {
			if !exists(eid, len(editions)) || seen[eid] || editions[eid].isScrubbed() || editions[eid].workID != uint32(wid) {
				return invariant("work editions parent %d has invalid, scrubbed, or repeated child %d", wid, eid)
			}
			seen[eid] = true
			visited++
		}
	}
	want := len(editions) - 1 - scrubbedEditions
	if visited != want {
		return invariant("work editions visited %d of %d live children", visited, want)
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
		uid := uint32(i + 1)
		if u.ID != uid {
			return invariant("user slot %d contains ID %d", uid, u.ID)
		}
		if err := u.Validate(); err != nil {
			return invariant("user %d invalid: %v", uid, err)
		}
		if u.Erased {
			if u.ErasedAt <= 0 || u.Handle != model.ErasedHandle(uid) {
				return invariant("erased user %d has invalid erased metadata", uid)
			}
			if u.Email != "" || u.EmailVerified || u.DisplayName != "" ||
				len(u.PasswordHash) != 0 || len(u.TOTPSecretEnc) != 0 || len(u.YearlyGoals) != 0 {
				return invariant("erased user %d retains PII or credentials", uid)
			}
			if len(s.identitiesByUser[uid]) != 0 {
				return invariant("erased user %d retains %d auth identities", uid, len(s.identitiesByUser[uid]))
			}
			if len(s.shareLinksByUser[uid]) != 0 {
				return invariant("erased user %d retains %d share links", uid, len(s.shareLinksByUser[uid]))
			}
			if len(s.submissionsByUser[uid]) != 0 {
				return invariant("erased user %d retains %d catalog submissions", uid, len(s.submissionsByUser[uid]))
			}
			if len(s.userOwnedWorks[uid]) != 0 {
				return invariant("erased user %d retains %d user-local works", uid, len(s.userOwnedWorks[uid]))
			}
			if len(s.userOwnedEditions[uid]) != 0 {
				return invariant("erased user %d retains %d user-local editions", uid, len(s.userOwnedEditions[uid]))
			}
		} else {
			if u.ErasedAt != 0 || model.IsReservedHandle(u.Handle) {
				return invariant("live user %d has erased timestamp or reserved handle", uid)
			}
		}
	}
	for _, idx := range []struct {
		name     string
		data     map[string]uint32
		key      func(model.User) string
		optional bool
	}{
		{"user key", s.userKeys, func(u model.User) string { return u.Key }, false},
		{"handle", s.handles, func(u model.User) string {
			if u.Erased {
				return ""
			}
			return normalizeName(u.Handle)
		}, true},
		{"email", s.emails, func(u model.User) string {
			if u.Erased {
				return ""
			}
			return normalizeName(u.Email)
		}, true},
	} {
		if err := verifyIndex(idx.name, s.users, idx.data, idx.key, idx.optional); err != nil {
			return err
		}
	}
	for hash, sess := range s.sessions {
		if sess == nil || sess.TokenHash != hash || !exists(sess.UserID, len(s.users)) || s.users[sess.UserID].Erased {
			return invariant("session references invalid or erased user")
		}
	}
	if err := verifyOwners("identity", s.identitiesByUser, len(s.users), len(s.identities), func(k identityKey) uint32 {
		id := s.identities[k]
		if id.Provider != k.provider || id.SubjectID != k.subject {
			return 0
		}
		if !exists(id.UserID, len(s.users)) || s.users[id.UserID].Erased {
			return 0
		}
		return id.UserID
	}); err != nil {
		return err
	}
	liveTokenCount := 0
	for i, token := range s.tokens[1:] {
		tid := uint32(i + 1)
		if token == nil {
			return invariant("token slot %d is nil", tid)
		}
		if token.ID != tid {
			return invariant("token slot %d contains ID %d", tid, token.ID)
		}
		if !exists(token.UserID, len(s.users)) {
			return invariant("token %d references unknown user %d", tid, token.UserID)
		}
		cur := token.current()
		if err := cur.Validate(); err != nil {
			return invariant("token %d invalid: %v", tid, err)
		}
		if token.IsScrubbed() {
			if token.lastUsed.Load() != 0 {
				return invariant("scrubbed token %d has nonzero atomic lastUsed", tid)
			}
			continue
		}
		if s.users[token.UserID].Erased {
			return invariant("erased user %d retains unscrubbed token %d", token.UserID, tid)
		}
		if s.tokenIDs[token.TokenHash] != tid {
			return invariant("token ID index cannot resolve ID %d", tid)
		}
		liveTokenCount++
	}
	if len(s.tokenIDs) != liveTokenCount {
		return invariant("token ID index count %d, expected %d", len(s.tokenIDs), liveTokenCount)
	}
	if err := verifyOwners("token", s.tokensByUser, len(s.users), len(s.tokens)-1, func(id uint32) uint32 {
		if !exists(id, len(s.tokens)) || s.tokens[id] == nil {
			return 0
		}
		return s.tokens[id].UserID
	}); err != nil {
		return err
	}
	if len(s.shareLinksByID) != len(s.shareLinks) {
		return invariant("share link ID index count %d, expected %d", len(s.shareLinksByID), len(s.shareLinks))
	}
	for hash, link := range s.shareLinks {
		if link.ID == 0 || link.ID > s.shareLinkSeq || link.TokenHash != hash {
			return invariant("share link %d has invalid ID, seq, or hash", link.ID)
		}
		if err := link.Validate(); err != nil {
			return invariant("share link %d invalid: %v", link.ID, err)
		}
		if !exists(link.UserID, len(s.users)) || s.users[link.UserID].Erased {
			return invariant("share link %d references invalid or erased user %d", link.ID, link.UserID)
		}
		if s.shareLinksByID[link.ID] != hash {
			return invariant("share link ID index cannot resolve ID %d", link.ID)
		}
	}
	if err := verifyOwners("share link", s.shareLinksByUser, len(s.users), len(s.shareLinks), func(id uint32) uint32 {
		hash, ok := s.shareLinksByID[id]
		if !ok {
			return 0
		}
		link, ok := s.shareLinks[hash]
		if !ok || link.ID != id {
			return 0
		}
		return link.UserID
	}); err != nil {
		return err
	}
	return s.verifyCatalogSubmissionsLocked()
}

func (s *Store) verifyCatalogSubmissionsLocked() error {
	if len(s.submissions) > s.maxTotalSubmissions() {
		return invariant("catalog submissions count %d exceeds limit %d", len(s.submissions), s.maxTotalSubmissions())
	}
	nextSub := s.peekNextSubmissionID()
	var openUserCounts map[uint32]int
	var openAutoCounts map[uint32]int
	var seenOpen map[openSubmissionKey]uint32
	for id, sub := range s.submissions {
		if id == 0 || id == math.MaxUint32 || sub.ID != id || sub.ID >= nextSub {
			return invariant("catalog submission %d has invalid ID or exceeds nextSubmissionID %d", id, nextSub)
		}
		if err := sub.Validate(); err != nil {
			return invariant("catalog submission %d invalid: %v", id, err)
		}
		if !exists(sub.UserID, len(s.users)) || s.users[sub.UserID].Erased {
			return invariant("catalog submission %d references invalid or erased user %d", id, sub.UserID)
		}
		if err := s.validateSubmissionCatalogRefsLocked(sub.UserID, sub.WorkID, sub.EditionID); err != nil {
			return invariant("catalog submission %d catalog ref invalid: %v", id, err)
		}
		if sub.Status == model.SubmissionOpen {
			if seenOpen == nil {
				seenOpen = make(map[openSubmissionKey]uint32)
			}
			key := makeOpenSubmissionKey(sub)
			if prevID, dup := seenOpen[key]; dup {
				return invariant("duplicate open catalog submission %d duplicates %d", id, prevID)
			}
			seenOpen[key] = id
			if sub.Kind == model.SubmissionUnverifiedISBNAlias {
				if openAutoCounts == nil {
					openAutoCounts = make(map[uint32]int)
				}
				openAutoCounts[sub.UserID]++
				if openAutoCounts[sub.UserID] > MaxOpenAutoEvidenceSubmissions {
					return invariant("user %d open auto-evidence submissions %d exceed cap %d", sub.UserID, openAutoCounts[sub.UserID], MaxOpenAutoEvidenceSubmissions)
				}
			} else {
				if openUserCounts == nil {
					openUserCounts = make(map[uint32]int)
				}
				openUserCounts[sub.UserID]++
				if openUserCounts[sub.UserID] > MaxOpenUserSubmissions {
					return invariant("user %d open user submissions %d exceed cap %d", sub.UserID, openUserCounts[sub.UserID], MaxOpenUserSubmissions)
				}
			}
		}
	}
	return verifyOwners("catalog submission", s.submissionsByUser, len(s.users), len(s.submissions), func(id uint32) uint32 {
		sub, ok := s.submissions[id]
		if !ok || sub.ID != id {
			return 0
		}
		return sub.UserID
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
	erased := [4]uint64{s.erasedBooks, s.erasedReads, s.erasedLogs, s.erasedJobs}
	maxIDs := [4]uint32{s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID}
	names := [4]string{"book", "read", "log", "job"}
	for i := range erased {
		if erased[i] > uint64(maxIDs[i]) {
			return invariant("%s erased count %d exceeds maxID %d", names[i], erased[i], maxIDs[i])
		}
	}
	// Pre-check totals before allocating bitsets so a corrupt max*ID cannot OOM.
	var totals [4]uint64
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if slot == nil {
			return invariant("user %d missing slot", user)
		}
		if s.users[user].Erased {
			slot.mu.RLock()
			slot.stateMu.Lock()
			slotErased := slot.erased
			slotDirty := slot.dirty
			lib := slot.lib
			slot.stateMu.Unlock()
			hasState := lib != nil && lib.hasPersistedState()
			slot.mu.RUnlock()
			if !slotErased || slotDirty || hasState || slot.activeImportCount.Load() != 0 {
				return invariant("erased user %d retains library or dirty state", user)
			}
			continue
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
	for i := range totals {
		if totals[i]+erased[i] != uint64(maxIDs[i]) {
			return invariant("%s ID coverage mismatch: %d live + %d erased, maxID %d", names[i], totals[i], erased[i], maxIDs[i])
		}
	}
	books := newIDBitset(s.maxBookID)
	reads := newIDBitset(s.maxReadID)
	logs := newIDBitset(s.maxLogID)
	jobs := newIDBitset(s.maxJobID)
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if s.users[user].Erased {
			continue
		}
		slot.mu.RLock()
		err := s.verifyLibrary(user, slot.lib, slot.activeImportCount.Load(), &books, &reads, &logs, &jobs)
		slot.mu.RUnlock()
		if err != nil {
			return err
		}
	}
	for i, bs := range []*idBitset{&books, &reads, &logs, &jobs} {
		if bs.count+erased[i] != uint64(bs.maxID) {
			return invariant("%s ID coverage incomplete: %d live + %d erased of %d", names[i], bs.count, erased[i], bs.maxID)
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
	erased := [4]uint64{s.erasedBooks, s.erasedReads, s.erasedLogs, s.erasedJobs}
	maxIDs := [4]uint32{s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID}
	names := [4]string{"book", "read", "log", "job"}
	for i := range erased {
		if erased[i] > uint64(maxIDs[i]) {
			return invariant("%s erased count %d exceeds maxID %d", names[i], erased[i], maxIDs[i])
		}
	}
	// Pre-check totals and on-disk cold file sizes BEFORE allocating bitsets so a
	// forged tiny manifest with huge counts or huge byteLen cannot OOM (P9).
	var totals [4]uint64
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if slot == nil {
			return invariant("user %d missing slot", user)
		}
		// Check Erased FIRST before inspecting s.currentGens[user] so post-erasure
		// pre-compact VerifyBackup() succeeds without double-counting retired gens.
		if s.users[user].Erased {
			if slot.activeImportCount.Load() != 0 || (slot.lib != nil && slot.lib.hasPersistedState()) {
				return invariant("erased user %d retains library or import state", user)
			}
			continue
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
	for i := range totals {
		if totals[i]+erased[i] != uint64(maxIDs[i]) {
			return invariant("%s ID coverage mismatch: %d live + %d erased, maxID %d", names[i], totals[i], erased[i], maxIDs[i])
		}
	}
	books := newIDBitset(s.maxBookID)
	reads := newIDBitset(s.maxReadID)
	logs := newIDBitset(s.maxLogID)
	jobs := newIDBitset(s.maxJobID)
	for i, slot := range s.libs[1:] {
		user := uint32(i + 1)
		if s.users[user].Erased {
			continue
		}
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
		lib, err := readUserGenFileDesc(path, desc, s.maxBookID, s.maxReadID, s.maxLogID, s.maxJobID, func(work, ed uint32) error {
			return s.checkWorkEditionForUser(user, work, ed)
		})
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
		if bs.count+erased[i] != uint64(bs.maxID) {
			return invariant("%s ID coverage incomplete: %d live + %d erased of %d", names[i], bs.count, erased[i], bs.maxID)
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
	if err := s.verifyLibraryCatalogRefsLocked(user, lib); err != nil {
		return err
	}
	for _, b := range lib.books[1:] {
		if err := b.Validate(); err != nil {
			return invariant("user %d book %d invalid: %v", user, b.ID, err)
		}
	}
	for _, r := range lib.reads[1:] {
		if err := r.Validate(); err != nil {
			return invariant("user %d read %d invalid: %v", user, r.ID, err)
		}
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
	for readID, tr := range lib.readTranslators {
		if _, found := lib.readIndex(readID); !found {
			return invariant("user %d has orphan read translator for read %d", user, readID)
		}
		if strings.TrimSpace(tr) == "" || len(tr) > model.MaxTranslatorBytes {
			return invariant("user %d has empty or oversized read translator for read %d", user, readID)
		}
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
