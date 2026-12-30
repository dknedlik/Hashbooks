package store

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"hashbooks/internal/model"
)

// TOTPKey loads or provisions the private key used to seal enrollment secrets.
// It is kept outside snapshots and the WAL.
func (s *Store) TOTPKey() ([32]byte, error) {
	var zero [32]byte
	if !s.enterOp() {
		return zero, os.ErrClosed
	}
	defer s.leaveOp()
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	key, err := s.totpKey()
	if err == nil && !s.totpKeySynced {
		err = syncDir(s.dir)
		s.totpKeySynced = err == nil
	}
	return key, err
}

func (s *Store) totpKey() ([32]byte, error) {
	var key [32]byte
	path := filepath.Join(s.dir, "totp.key")
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) != len(key) {
			return key, ErrCorrupt
		}
		copy(key[:], data)
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	s.totpKeySynced = false
	if _, err := rand.Read(key[:]); err != nil {
		return key, err
	}
	f, err := os.CreateTemp(s.dir, "totp-key-*")
	if err != nil {
		return key, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(key[:])
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return key, err
	}
	if err := os.Link(f.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return s.totpKey()
		}
		return key, err
	}
	return key, nil
}

func normalizeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func (s *Store) isUserErased(id uint32) bool {
	s.accountsMu.RLock()
	erased := exists(id, len(s.users)) && s.users[id].Erased
	s.accountsMu.RUnlock()
	return erased
}

func (s *Store) userErased(id uint32) bool {
	return exists(id, len(s.users)) && s.users[id].Erased
}

func erasedOwnerErr(m mutation) error {
	if m.mode == recovery {
		return ErrCorrupt
	}
	return ErrNotFound
}

func (s *Store) CreateUser(u model.User) (model.User, error) {
	if u.ID != 0 {
		return model.User{}, ErrInvalid
	}
	return s.writeUser(opUser, u)
}

func (s *Store) UpdateUser(u model.User) (model.User, error) {
	if u.ID == 0 {
		return model.User{}, ErrInvalid
	}
	return s.writeUser(opUpdateUser, u)
}

func (s *Store) writeUser(op byte, u model.User) (model.User, error) {
	u = cloneUser(u)
	if err := s.put(op, &u); err != nil {
		return model.User{}, err
	}
	return cloneUser(u), nil
}

func (s *Store) putUser(op byte, u *model.User, m mutation) error {
	updating := op == opUpdateUser
	if updating {
		if !exists(u.ID, len(s.users)) {
			return ErrNotFound
		}
		old := s.users[u.ID]
		if old.Erased {
			return erasedOwnerErr(m)
		}
		if u.Erased || u.ErasedAt != 0 {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
		if model.IsReservedHandle(u.Handle) {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
		if u.Key != "" && u.Key != old.Key {
			return ErrInvalid
		}
		u.Key, u.CreatedAt = old.Key, old.CreatedAt
	} else {
		if err := m.assignID(&u.ID, len(s.users)); err != nil {
			return err
		}
		if uint64(u.ID) < uint64(len(s.users)) {
			return ErrConflict
		}
		if u.Erased {
			if m.mode != recovery || !m.fromSnapshotV2 || u.ErasedAt <= 0 || u.Handle != model.ErasedHandle(u.ID) {
				if m.mode == recovery {
					return ErrCorrupt
				}
				return ErrInvalid
			}
		} else {
			if u.ErasedAt != 0 || model.IsReservedHandle(u.Handle) {
				if m.mode == recovery {
					return ErrCorrupt
				}
				return ErrInvalid
			}
		}
	}
	if m.mode != publishing {
		slices.SortStableFunc(u.YearlyGoals, func(a, b model.YearlyGoal) int { return cmp.Compare(a.Year, b.Year) })
	}
	if err := u.Validate(); err != nil {
		return invalid(err)
	}
	handle, email := normalizeName(u.Handle), normalizeName(u.Email)
	if id := s.userKeys[u.Key]; id != 0 && id != u.ID {
		return ErrConflict
	}
	if !u.Erased {
		if id := s.handles[handle]; id != 0 && id != u.ID {
			return ErrConflict
		}
		if email != "" {
			if id := s.emails[email]; id != 0 && id != u.ID {
				return ErrConflict
			}
		}
	}
	if err := s.commit(op, u, m); err != nil || m.mode == staging {
		return err
	}
	var addedHot *userSlot
	s.accountsMu.Lock()
	// Publish the new library and account together.
	if !updating {
		var slot *userSlot
		if u.Erased {
			slot = newColdUserSlot(u.ID)
			slot.erased = true
			slot.erasedAtomic.Store(true)
		} else if s.loadingSnapshotV2 {
			slot = newColdUserSlot(u.ID)
		} else {
			slot = newHotUserSlot(u.ID, newUserLibrary())
			if s.opts.UserIdleTTL > 0 {
				slot.lastAccess.Store(s.nowMono())
			}
			addedHot = slot
		}
		s.libsMu.Lock()
		s.libs = append(s.libs, slot)
		s.libsMu.Unlock()
	} else {
		old := s.users[u.ID]
		delete(s.handles, normalizeName(old.Handle))
		delete(s.emails, normalizeName(old.Email))
	}
	if !u.Erased && email != "" {
		s.emails[email] = u.ID
	}
	saveValue(&s.users, u.ID, *u)
	s.usersCount.Store(int64(len(s.users) - 1))
	s.userKeys[u.Key] = u.ID
	if !u.Erased {
		s.handles[handle] = u.ID
	}
	s.applied(m)
	s.accountsMu.Unlock()
	if addedHot != nil {
		s.lruAdd(addedHot)
		s.maybeNudgeEvictor()
	}
	return nil
}

func (s *Store) GetUser(id uint32) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(id)
}

func (s *Store) FindUserByKey(key string) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(s.userKeys[key])
}

func (s *Store) FindUserByHandle(handle string) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(s.handles[normalizeName(handle)])
}

func (s *Store) FindUserByEmail(email string) (model.User, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	return s.getUser(s.emails[normalizeName(email)])
}

func (s *Store) getUser(id uint32) (model.User, bool) {
	if !exists(id, len(s.users)) {
		return model.User{}, false
	}
	return cloneUser(s.users[id]), true
}

func cloneUser(u model.User) model.User {
	u.PasswordHash = slices.Clone(u.PasswordHash)
	u.TOTPSecretEnc = slices.Clone(u.TOTPSecretEnc)
	u.YearlyGoals = slices.Clone(u.YearlyGoals)
	return u
}

type identityKey struct{ provider, subject string }

type authIdentityDelete struct {
	provider, subject string
}

func (s *Store) PutAuthIdentity(id model.AuthIdentity) error {
	return s.put(opAuthIdentity, &id)
}

func (s *Store) DeleteAuthIdentity(provider, subjectID string) error {
	return s.put(opDeleteAuthIdentity, &authIdentityDelete{provider: provider, subject: subjectID})
}

func (s *Store) FindAuthIdentity(provider, subjectID string) (model.AuthIdentity, bool) {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	id, ok := s.identities[identityKey{provider, subjectID}]
	return id, ok
}

func (s *Store) ListAuthIdentities(userID uint32) []model.AuthIdentity {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	ids := make([]model.AuthIdentity, 0, len(s.identitiesByUser[userID]))
	for _, key := range s.identitiesByUser[userID] {
		if id, ok := s.identities[key]; ok {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b model.AuthIdentity) int {
		if order := cmp.Compare(a.Provider, b.Provider); order != 0 {
			return order
		}
		return cmp.Compare(a.SubjectID, b.SubjectID)
	})
	return ids
}

func (s *Store) putIdentity(id *model.AuthIdentity, m mutation) error {
	if !exists(id.UserID, len(s.users)) {
		return ErrNotFound
	}
	if s.users[id.UserID].Erased {
		return erasedOwnerErr(m)
	}
	if err := id.Validate(); err != nil {
		return invalid(err)
	}
	key := identityKey{id.Provider, id.SubjectID}
	if old, ok := s.identities[key]; ok && old.UserID != id.UserID {
		return ErrConflict
	}
	if err := s.commit(opAuthIdentity, id, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if old, ok := s.identities[key]; ok && old.UserID != id.UserID {
		s.identitiesByUser[old.UserID] = slices.DeleteFunc(s.identitiesByUser[old.UserID], func(k identityKey) bool { return k == key })
	}
	if old, ok := s.identities[key]; !ok || old.UserID != id.UserID {
		s.identitiesByUser[id.UserID] = append(s.identitiesByUser[id.UserID], key)
	}
	s.identities[key] = *id
	s.applied(m)
	return nil
}

func (s *Store) deleteAuthIdentity(v *authIdentityDelete, m mutation) error {
	if strings.TrimSpace(v.provider) == "" || strings.TrimSpace(v.subject) == "" {
		return ErrInvalid
	}
	key := identityKey{v.provider, v.subject}
	old, ok := s.identities[key]
	if !ok {
		return ErrNotFound
	}
	if s.userErased(old.UserID) {
		return erasedOwnerErr(m)
	}
	if err := s.commit(opDeleteAuthIdentity, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	delete(s.identities, key)
	remaining := slices.DeleteFunc(s.identitiesByUser[old.UserID], func(k identityKey) bool { return k == key })
	if len(remaining) == 0 {
		delete(s.identitiesByUser, old.UserID)
	} else {
		s.identitiesByUser[old.UserID] = remaining
	}
	s.applied(m)
	return nil
}

// Keep touch timestamps separate from the durable record used in snapshots.
type sessionState struct {
	model.Session
	lastSeen atomic.Int64
}

type sessionDelete struct {
	hash [32]byte
	user uint32
}

func (s *Store) PutSession(session model.Session) error {
	return s.put(opSessionPut, &session)
}

func (s *Store) GetSession(tokenHash [32]byte, now int64) (model.Session, bool) {
	s.accountsMu.RLock()
	st := s.sessions[tokenHash]
	if st == nil || now >= st.ExpiresAt || !exists(st.UserID, len(s.users)) || s.users[st.UserID].Erased {
		s.accountsMu.RUnlock()
		return model.Session{}, false
	}
	sess := st.Session
	sess.LastSeenAt = max(sess.LastSeenAt, st.lastSeen.Load())
	s.accountsMu.RUnlock()
	return sess, true
}

func (s *Store) session(hash [32]byte) (model.Session, int64, bool) {
	s.accountsMu.RLock()
	st := s.sessions[hash]
	if st == nil {
		s.accountsMu.RUnlock()
		return model.Session{}, 0, false
	}
	sess := st.Session
	lastSeen := st.lastSeen.Load()
	s.accountsMu.RUnlock()
	return sess, lastSeen, true
}

func (s *Store) TouchSession(tokenHash [32]byte, now int64) {
	s.accountsMu.RLock()
	if st := s.sessions[tokenHash]; st != nil && now < st.ExpiresAt {
		for {
			cur := st.lastSeen.Load()
			if now <= cur {
				break
			}
			if st.lastSeen.CompareAndSwap(cur, now) {
				break
			}
		}
	}
	s.accountsMu.RUnlock()
}

func (s *Store) DeleteSession(tokenHash [32]byte) error {
	return s.put(opSessionDelete, &sessionDelete{hash: tokenHash})
}

func (s *Store) DeleteUserSessions(userID uint32) error {
	return s.put(opDeleteUserSessions, &sessionDelete{user: userID})
}

func (s *Store) putSession(v *model.Session, m mutation) error {
	if !exists(v.UserID, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.UserID].Erased {
		return erasedOwnerErr(m)
	}
	if v.ExpiresAt <= 0 {
		return ErrInvalid
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if old, _, ok := s.session(v.TokenHash); ok {
		if old.UserID != v.UserID {
			return ErrConflict
		}
		v.LastSeenAt = max(v.LastSeenAt, old.LastSeenAt)
	}
	if err := s.commit(opSessionPut, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	next := &sessionState{Session: *v}
	lastSeen := v.LastSeenAt
	if old := s.sessions[v.TokenHash]; old != nil {
		lastSeen = max(lastSeen, old.lastSeen.Load())
	}
	next.lastSeen.Store(lastSeen)
	s.sessions[v.TokenHash] = next
	s.applied(m)
	return nil
}

func (s *Store) deleteSessions(op byte, v *sessionDelete, m mutation) error {
	if op == opDeleteUserSessions {
		if !exists(v.user, len(s.users)) {
			return ErrNotFound
		}
		if s.users[v.user].Erased {
			return erasedOwnerErr(m)
		}
	} else if old, _, ok := s.session(v.hash); !ok {
		if m.mode == staging {
			return errNoChange
		}
		return nil
	} else if s.userErased(old.UserID) {
		return erasedOwnerErr(m)
	}
	if err := s.commit(op, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if op == opSessionDelete {
		delete(s.sessions, v.hash)
	} else {
		for hash, session := range s.sessions {
			if session.UserID == v.user {
				delete(s.sessions, hash)
			}
		}
	}
	s.applied(m)
	return nil
}

type accessTokenState struct {
	model.AccessToken
	lastUsed atomic.Int64
}

func (t *accessTokenState) current() model.AccessToken {
	out := t.AccessToken
	if !out.IsScrubbed() {
		out.LastUsedAt = max(out.LastUsedAt, t.lastUsed.Load())
	}
	return out
}

type tokenRevocation struct {
	user, id uint32
	at       int64
}

type tokenScrub struct {
	user, id uint32
	at       int64
}

func (s *Store) PutAccessToken(t model.AccessToken) (model.AccessToken, error) {
	if err := s.put(opAccessToken, &t); err != nil {
		return model.AccessToken{}, err
	}
	return t, nil
}

func (s *Store) GetAccessToken(tokenHash [32]byte) (model.AccessToken, bool) {
	if tokenHash == [32]byte{} {
		return model.AccessToken{}, false
	}
	s.accountsMu.RLock()
	id := s.tokenIDs[tokenHash]
	if !exists(id, len(s.tokens)) || s.tokens[id] == nil {
		s.accountsMu.RUnlock()
		return model.AccessToken{}, false
	}
	tok := s.tokens[id].current()
	if !exists(tok.UserID, len(s.users)) || s.users[tok.UserID].Erased || tok.IsScrubbed() {
		s.accountsMu.RUnlock()
		return model.AccessToken{}, false
	}
	s.accountsMu.RUnlock()
	return tok, true
}

func (s *Store) ListAccessTokens(userID uint32) []model.AccessToken {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	tokens := make([]model.AccessToken, 0, len(s.tokensByUser[userID]))
	for _, id := range s.tokensByUser[userID] {
		if exists(id, len(s.tokens)) && s.tokens[id] != nil {
			tokens = append(tokens, s.tokens[id].current())
		}
	}
	return tokens
}

func (s *Store) TouchAccessToken(tokenHash [32]byte, now int64) {
	if tokenHash == [32]byte{} {
		return
	}
	s.accountsMu.RLock()
	if id := s.tokenIDs[tokenHash]; exists(id, len(s.tokens)) {
		if st := s.tokens[id]; st != nil && !st.IsScrubbed() && exists(st.UserID, len(s.users)) && !s.users[st.UserID].Erased {
			for {
				cur := st.lastUsed.Load()
				if now <= cur {
					break
				}
				if st.lastUsed.CompareAndSwap(cur, now) {
					break
				}
			}
		}
	}
	s.accountsMu.RUnlock()
}

func (s *Store) RevokeAccessToken(userID, tokenID uint32, revokedAt int64) error {
	return s.put(opRevokeAccessToken, &tokenRevocation{userID, tokenID, revokedAt})
}

func (s *Store) ScrubAccessToken(userID, tokenID uint32, at int64) error {
	return s.put(opScrubAccessToken, &tokenScrub{user: userID, id: tokenID, at: at})
}

func (s *Store) putToken(v *model.AccessToken, m mutation) error {
	if !exists(v.UserID, len(s.users)) {
		return ErrNotFound
	}
	scrubbed := v.IsScrubbed()
	snapshotRecovery := m.mode == recovery && m.fromSnapshot
	if s.users[v.UserID].Erased && (!snapshotRecovery || !scrubbed) {
		return erasedOwnerErr(m)
	}
	if scrubbed && !snapshotRecovery {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrInvalid
	}
	if err := m.assignID(&v.ID, len(s.tokens)); err != nil {
		return err
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	updating := exists(v.ID, len(s.tokens))
	if updating {
		old := s.tokens[v.ID]
		if old.IsScrubbed() {
			if m.mode == recovery {
				return ErrCorrupt
			}
			return ErrInvalid
		}
		if old.UserID != v.UserID {
			return ErrForbidden
		}
		v.LastUsedAt = max(v.LastUsedAt, old.LastUsedAt)
		if old.RevokedAt != 0 {
			v.RevokedAt = old.RevokedAt
		}
	}
	if !scrubbed {
		if id := s.tokenIDs[v.TokenHash]; id != 0 && id != v.ID {
			return ErrConflict
		}
	}
	if err := s.commit(opAccessToken, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	next := &accessTokenState{AccessToken: *v}
	lastUsed := v.LastUsedAt
	if updating {
		old := s.tokens[v.ID]
		if old.TokenHash != [32]byte{} {
			delete(s.tokenIDs, old.TokenHash)
		}
		lastUsed = max(lastUsed, old.lastUsed.Load())
	} else {
		s.tokensByUser[v.UserID] = append(s.tokensByUser[v.UserID], v.ID)
	}
	if scrubbed {
		next.lastUsed.Store(0)
	} else {
		next.lastUsed.Store(lastUsed)
	}
	saveValue(&s.tokens, v.ID, next)
	*v = next.current()
	if !scrubbed {
		s.tokenIDs[v.TokenHash] = v.ID
	}
	s.applied(m)
	return nil
}

func (s *Store) revokeToken(v *tokenRevocation, m mutation) error {
	if !exists(v.user, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.user].Erased {
		return erasedOwnerErr(m)
	}
	if !exists(v.id, len(s.tokens)) || s.tokens[v.id] == nil {
		return ErrNotFound
	}
	if s.tokens[v.id].UserID != v.user {
		return ErrForbidden
	}
	if s.tokens[v.id].IsScrubbed() {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrInvalid
	}
	if v.at <= 0 {
		return ErrInvalid
	}
	if err := s.commit(opRevokeAccessToken, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	s.tokens[v.id].RevokedAt = v.at
	s.applied(m)
	return nil
}

func (s *Store) scrubToken(v *tokenScrub, m mutation) error {
	if !exists(v.user, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.user].Erased {
		return erasedOwnerErr(m)
	}
	if !exists(v.id, len(s.tokens)) || s.tokens[v.id] == nil {
		return ErrNotFound
	}
	if s.tokens[v.id].UserID != v.user {
		return ErrForbidden
	}
	if v.at <= 0 {
		return ErrInvalid
	}
	if err := s.commit(opScrubAccessToken, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	s.scrubTokenSlotLocked(v.id, v.at)
	s.applied(m)
	return nil
}

func (s *Store) scrubTokenSlotLocked(id uint32, at int64) {
	old := s.tokens[id]
	if old == nil {
		return
	}
	if old.TokenHash != [32]byte{} {
		delete(s.tokenIDs, old.TokenHash)
	}
	revokedAt := old.RevokedAt
	if revokedAt == 0 {
		revokedAt = at
	}
	next := &accessTokenState{
		AccessToken: model.AccessToken{
			ID:         old.ID,
			UserID:     old.UserID,
			Scopes:     old.Scopes,
			CreatedAt:  old.CreatedAt,
			RevokedAt:  revokedAt,
			Label:      "",
			TokenHash:  [32]byte{},
			LastUsedAt: 0,
		},
	}
	next.lastUsed.Store(0)
	s.tokens[id] = next
}

// --- Share Links (opShareLink = 32, opDeleteShareLink = 33) ---

type shareLinkPut struct {
	link model.ShareLink
	now  int64
}

type shareLinkRegenerate struct {
	user, id uint32
	newHash  [32]byte
	now      int64
	result   model.ShareLink
}

type shareLinkDelete struct {
	user, id uint32
}

func (s *Store) PutShareLink(link model.ShareLink, now int64) (model.ShareLink, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if link.ID == 0 && link.Rev == 0 {
		link.Rev = 1
	}
	req := shareLinkPut{link: link, now: now}
	if err := s.put(opShareLink, &req); err != nil {
		return model.ShareLink{}, err
	}
	return req.link, nil
}

func (s *Store) RegenerateShareLink(userID, id uint32, newTokenHash [32]byte, now int64) (model.ShareLink, error) {
	if userID == 0 {
		return model.ShareLink{}, ErrNotFound
	}
	if id == 0 || newTokenHash == [32]byte{} {
		return model.ShareLink{}, ErrInvalid
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	req := shareLinkRegenerate{user: userID, id: id, newHash: newTokenHash, now: now}
	if err := s.put(opShareLink, &req); err != nil {
		return model.ShareLink{}, err
	}
	return req.result, nil
}

func (s *Store) DeleteShareLink(userID, id uint32) error {
	if userID == 0 {
		return ErrNotFound
	}
	if id == 0 {
		return ErrInvalid
	}
	return s.put(opDeleteShareLink, &shareLinkDelete{user: userID, id: id})
}

func (s *Store) LookupShareLink(tokenHash [32]byte, now int64) (model.ShareLink, bool) {
	if tokenHash == [32]byte{} {
		return model.ShareLink{}, false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	s.accountsMu.RLock()
	link, ok := s.shareLinks[tokenHash]
	if !ok || subtle.ConstantTimeCompare(link.TokenHash[:], tokenHash[:]) != 1 {
		s.accountsMu.RUnlock()
		return model.ShareLink{}, false
	}
	if !exists(link.UserID, len(s.users)) || s.users[link.UserID].Erased {
		s.accountsMu.RUnlock()
		return model.ShareLink{}, false
	}
	if link.ExpiresAt != 0 && now >= link.ExpiresAt {
		s.accountsMu.RUnlock()
		return model.ShareLink{}, false
	}
	s.accountsMu.RUnlock()
	return link, true
}

func (s *Store) ListShareLinks(userID uint32, now int64) []model.ShareLink {
	s.accountsMu.RLock()
	defer s.accountsMu.RUnlock()
	if !exists(userID, len(s.users)) || s.users[userID].Erased {
		return nil
	}
	ids := s.shareLinksByUser[userID]
	if len(ids) == 0 {
		return nil
	}
	out := make([]model.ShareLink, 0, len(ids))
	for _, id := range ids {
		hash, ok := s.shareLinksByID[id]
		if !ok {
			continue
		}
		link, ok := s.shareLinks[hash]
		if !ok {
			continue
		}
		if now > 0 && link.ExpiresAt != 0 && now >= link.ExpiresAt {
			continue
		}
		out = append(out, link)
	}
	slices.SortFunc(out, func(a, b model.ShareLink) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func shareLinkExpired(l model.ShareLink, now int64) bool {
	return now > 0 && l.ExpiresAt != 0 && now >= l.ExpiresAt
}

func (s *Store) deleteShareLinkByIDLocked(id uint32) {
	hash, ok := s.shareLinksByID[id]
	if !ok {
		return
	}
	link := s.shareLinks[hash]
	delete(s.shareLinks, hash)
	delete(s.shareLinksByID, id)
	remaining := slices.DeleteFunc(s.shareLinksByUser[link.UserID], func(v uint32) bool { return v == id })
	if len(remaining) == 0 {
		delete(s.shareLinksByUser, link.UserID)
	} else {
		s.shareLinksByUser[link.UserID] = remaining
	}
}

func (s *Store) deleteUserShareLinksLocked(userID uint32) {
	for _, id := range s.shareLinksByUser[userID] {
		if hash, ok := s.shareLinksByID[id]; ok {
			delete(s.shareLinks, hash)
			delete(s.shareLinksByID, id)
		}
	}
	delete(s.shareLinksByUser, userID)
}

func (s *Store) putShareLink(v *model.ShareLink, now int64, m mutation) error {
	if !exists(v.UserID, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.UserID].Erased {
		return erasedOwnerErr(m)
	}
	var creating bool
	if m.mode == recovery || m.mode == publishing {
		if v.ID == 0 {
			return ErrInvalid
		}
		if oldHash, ok := s.shareLinksByID[v.ID]; ok {
			old := s.shareLinks[oldHash]
			if old.UserID != v.UserID {
				return ErrForbidden
			}
		} else {
			creating = true
		}
	} else if v.ID == 0 {
		creating = true
		if s.shareLinkSeq == ^uint32(0) {
			return fmt.Errorf("%w: share link ID space exhausted", ErrInvalid)
		}
		v.ID = s.shareLinkSeq + 1
		if v.Rev == 0 {
			v.Rev = 1
		}
	} else {
		oldHash, ok := s.shareLinksByID[v.ID]
		if !ok {
			return ErrNotFound
		}
		old := s.shareLinks[oldHash]
		if old.UserID != v.UserID {
			return ErrForbidden
		}
		if shareLinkExpired(old, now) {
			return ErrNotFound
		}
	}
	if err := v.Validate(); err != nil {
		return invalid(err)
	}
	if m.mode != recovery && shareLinkExpired(*v, now) {
		return ErrInvalid
	}
	if existing, ok := s.shareLinks[v.TokenHash]; ok && existing.ID != v.ID {
		return ErrConflict
	}
	if creating && m.mode != recovery && m.mode != publishing {
		userActive := 0
		for _, id := range s.shareLinksByUser[v.UserID] {
			if hash, ok := s.shareLinksByID[id]; ok {
				if link, ok := s.shareLinks[hash]; ok && !shareLinkExpired(link, now) {
					userActive++
				}
			}
		}
		if userActive >= model.MaxUserShareLinks {
			return ErrConflict
		}
		globalActive := 0
		for _, link := range s.shareLinks {
			if !shareLinkExpired(link, now) {
				globalActive++
			}
		}
		if globalActive >= model.MaxGlobalShareLinks {
			return ErrConflict
		}
	}
	if err := s.commit(opShareLink, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if oldHash, ok := s.shareLinksByID[v.ID]; ok {
		delete(s.shareLinks, oldHash)
	} else {
		s.shareLinksByUser[v.UserID] = append(s.shareLinksByUser[v.UserID], v.ID)
	}
	s.shareLinks[v.TokenHash] = *v
	s.shareLinksByID[v.ID] = v.TokenHash
	if v.ID > s.shareLinkSeq {
		s.shareLinkSeq = v.ID
	}
	s.applied(m)
	return nil
}

func (s *Store) regenerateShareLink(v *shareLinkRegenerate, m mutation) error {
	if !exists(v.user, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.user].Erased {
		return erasedOwnerErr(m)
	}
	if v.id == 0 || v.newHash == [32]byte{} {
		return ErrInvalid
	}
	oldHash, ok := s.shareLinksByID[v.id]
	if !ok {
		return ErrNotFound
	}
	old := s.shareLinks[oldHash]
	if old.UserID != v.user {
		return ErrForbidden
	}
	if shareLinkExpired(old, v.now) {
		return ErrNotFound
	}
	if existing, ok := s.shareLinks[v.newHash]; ok && existing.ID != v.id {
		return ErrConflict
	}
	if old.Rev == ^uint32(0) {
		return ErrInvalid
	}
	next := old
	next.TokenHash = v.newHash
	next.Rev = old.Rev + 1
	if err := next.Validate(); err != nil {
		return invalid(err)
	}
	v.result = next
	if err := s.commit(opShareLink, &v.result, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	delete(s.shareLinks, oldHash)
	s.shareLinks[v.result.TokenHash] = v.result
	s.shareLinksByID[v.id] = v.result.TokenHash
	s.applied(m)
	return nil
}

func (s *Store) deleteShareLink(v *shareLinkDelete, m mutation) error {
	if !exists(v.user, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.user].Erased {
		return erasedOwnerErr(m)
	}
	if v.id == 0 {
		if m.mode != recovery {
			return ErrInvalid
		}
	} else {
		hash, ok := s.shareLinksByID[v.id]
		if !ok {
			if m.mode == recovery && v.id <= s.shareLinkSeq {
				return nil
			}
			return ErrNotFound
		}
		if s.shareLinks[hash].UserID != v.user {
			return ErrForbidden
		}
	}
	if err := s.commit(opDeleteShareLink, v, m); err != nil || m.mode == staging {
		return err
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if v.id == 0 {
		s.deleteUserShareLinksLocked(v.user)
	} else {
		s.deleteShareLinkByIDLocked(v.id)
	}
	s.applied(m)
	return nil
}

// --- Atomic Account Erasure (opEraseUser = 34) ---

type userErase struct {
	user     uint32
	at       int64
	eraseLSN uint64 // transient output populated on publication (not serialized)
}

// EraseUser atomically erases userID in a single WAL frame (opEraseUser) and
// durably updates erasure.barrier so pre-erasure snapshot.prev.bin checkpoints
// cannot resurrect the erased user. If opEraseUser commits durably to the WAL
// but persisting erasure.barrier fails, EraseUser returns an error wrapping
// ErrBarrierSync.
func (s *Store) EraseUser(userID uint32, now int64) error {
	if userID == 0 {
		return ErrNotFound
	}
	if now <= 0 {
		return ErrInvalid
	}
	if !s.enterOp() {
		return os.ErrClosed
	}
	defer s.leaveOp()
	req := userErase{user: userID, at: now}
	if err := s.putForUserAdmitted(opEraseUser, &req, 0); err != nil {
		return err
	}
	if err := s.syncErasureBarrier(req.eraseLSN); err != nil {
		return fmt.Errorf("%w: %w", ErrBarrierSync, err)
	}
	return nil
}

func (s *Store) eraseUser(v *userErase, m mutation) error {
	if !exists(v.user, len(s.users)) {
		return ErrNotFound
	}
	if s.users[v.user].Erased {
		return erasedOwnerErr(m)
	}
	if v.at <= 0 {
		if m.mode == recovery {
			return ErrCorrupt
		}
		return ErrInvalid
	}
	if err := s.commit(opEraseUser, v, m); err != nil || m.mode == staging {
		return err
	}

	uid := v.user
	slot := s.libs[uid]
	// Lock order: walMu (held by caller) -> slot.mu -> catalogMu -> accountsMu -> slot.stateMu -> leaf locks.
	// Taking slot.mu BEFORE catalogMu and accountsMu prevents deadlock against
	// ViewLibrary callbacks holding slot.mu.RLock() while reading catalogMu/accountsMu.
	slot.mu.Lock()
	s.catalogMu.Lock()
	s.accountsMu.Lock()

	// 1. Delete all sessions for uid.
	for hash, sess := range s.sessions {
		if sess.UserID == uid {
			delete(s.sessions, hash)
		}
	}
	// 2. Delete all share links and catalog submissions for uid.
	s.deleteUserShareLinksLocked(uid)
	s.deleteUserCatalogSubmissionsLocked(uid)
	// 3. Scrub all user-local works and editions owned by uid.
	s.scrubUserCatalogLocked(uid)
	// 4. Delete all OAuth identities for uid.
	for _, key := range s.identitiesByUser[uid] {
		delete(s.identities, key)
	}
	delete(s.identitiesByUser, uid)
	// 5. Scrub all access tokens for uid (preserving dense s.tokens slots).
	for _, tid := range s.tokensByUser[uid] {
		if exists(tid, len(s.tokens)) && s.tokens[tid] != nil {
			s.scrubTokenSlotLocked(tid, v.at)
		}
	}
	// 6. Tombstone s.users[uid].
	old := s.users[uid]
	delete(s.handles, normalizeName(old.Handle))
	delete(s.emails, normalizeName(old.Email))
	s.users[uid] = model.User{
		ID:        old.ID,
		Key:       old.Key,
		Handle:    model.ErasedHandle(uid),
		CreatedAt: old.CreatedAt,
		Erased:    true,
		ErasedAt:  v.at,
	}

	// 7. Advance LSN and deterministically retire the user's library slot exactly once.
	var eraseLSN uint64
	if m.mode == recovery {
		eraseLSN = m.lsn
	} else {
		eraseLSN = s.lsn.Add(1)
	}
	v.eraseLSN = eraseLSN
	s.retireUserLibraryLocked(uid, slot, eraseLSN)
	s.advanceLastErasureLSN(eraseLSN)

	s.accountsMu.Unlock()
	s.catalogMu.Unlock()
	slot.mu.Unlock()
	return nil
}

// retireUserLibraryLocked deterministically retires uid's library counts into
// erasedBooks/erasedReads/erasedLogs/erasedJobs and tears down slot state.
// Caller MUST hold walMu (or single-threaded recovery), slot.mu.Lock(), and
// accountsMu.Lock(), and MUST only invoke this once on the old.Erased false->true edge.
func (s *Store) retireUserLibraryLocked(uid uint32, slot *userSlot, eraseLSN uint64) {
	slot.stateMu.Lock()

	var books, reads, logs, jobs uint64
	if slot.state == stateHot && slot.lib != nil {
		books = uint64(len(slot.lib.books) - 1)
		reads = uint64(len(slot.lib.reads) - 1)
		logs = uint64(len(slot.lib.logs) - 1)
		jobs = uint64(len(slot.lib.jobs))
		s.genMu.Lock()
		delete(s.activeGens, uid)
		s.genMu.Unlock()
	} else {
		s.genMu.Lock()
		if desc, ok := s.activeGens[uid]; ok && desc.gen != 0 {
			books = uint64(desc.bookCount)
			reads = uint64(desc.readCount)
			logs = uint64(desc.logCount)
			jobs = uint64(desc.jobCount)
		}
		delete(s.activeGens, uid)
		s.genMu.Unlock()
	}

	s.erasedBooks += books
	s.erasedReads += reads
	s.erasedLogs += logs
	s.erasedJobs += jobs

	slot.erased = true
	slot.erasedAtomic.Store(true)
	slot.flushSeq++
	if eraseLSN > slot.lastMutLSN.Load() {
		slot.lastMutLSN.Store(eraseLSN)
	}
	if slot.dirty {
		slot.dirty = false
		s.dirtyMu.Lock()
		delete(s.dirtyUsers, uid)
		s.dirtyUsersAtomic.Store(int64(len(s.dirtyUsers)))
		s.dirtyMu.Unlock()
	}
	slot.activeImportCount.Store(0)
	s.setActiveImportIndex(uid, false)

	if slot.state == stateHot {
		s.lruRemove(slot)
		if slot.pins == 0 {
			slot.lib = nil
			slot.state = stateCold
		} else {
			// Replace with an empty clean library so any already-pinned goroutine
			// cannot nil-deref; unpinLibrary drops it to stateCold when pins == 0.
			slot.lib = newUserLibrary()
		}
	}

	slot.stateMu.Unlock()
}
