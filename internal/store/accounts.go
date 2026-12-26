package store

import (
	"cmp"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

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
	if id := s.handles[handle]; id != 0 && id != u.ID {
		return ErrConflict
	}
	if id := s.emails[email]; id != 0 && id != u.ID {
		return ErrConflict
	}
	if err := s.commit(op, u, m); err != nil || m.mode == staging {
		return err
	}
	var addedHot *userSlot
	s.accountsMu.Lock()
	// Publish the new library and account together.
	if !updating {
		var slot *userSlot
		if s.loadingSnapshotV2 {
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
	if email != "" {
		s.emails[email] = u.ID
	}
	saveValue(&s.users, u.ID, *u)
	s.usersCount.Store(int64(len(s.users) - 1))
	s.userKeys[u.Key], s.handles[handle] = u.ID, u.ID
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

func (s *Store) PutAuthIdentity(id model.AuthIdentity) error {
	return s.put(opAuthIdentity, &id)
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
	if st == nil || now >= st.ExpiresAt {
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
	} else if _, _, ok := s.session(v.hash); !ok {
		if m.mode == staging {
			return errNoChange
		}
		return nil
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
	out.LastUsedAt = max(out.LastUsedAt, t.lastUsed.Load())
	return out
}

type tokenRevocation struct {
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
	s.accountsMu.RLock()
	id := s.tokenIDs[tokenHash]
	if !exists(id, len(s.tokens)) || s.tokens[id] == nil {
		s.accountsMu.RUnlock()
		return model.AccessToken{}, false
	}
	tok := s.tokens[id].current()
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
	s.accountsMu.RLock()
	if id := s.tokenIDs[tokenHash]; exists(id, len(s.tokens)) {
		if st := s.tokens[id]; st != nil {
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

func (s *Store) putToken(v *model.AccessToken, m mutation) error {
	if !exists(v.UserID, len(s.users)) {
		return ErrNotFound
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
		if old.UserID != v.UserID {
			return ErrForbidden
		}
		v.LastUsedAt = max(v.LastUsedAt, old.LastUsedAt)
		if old.RevokedAt != 0 {
			v.RevokedAt = old.RevokedAt
		}
	}
	if id := s.tokenIDs[v.TokenHash]; id != 0 && id != v.ID {
		return ErrConflict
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
		delete(s.tokenIDs, old.TokenHash)
		lastUsed = max(lastUsed, old.lastUsed.Load())
	} else {
		s.tokensByUser[v.UserID] = append(s.tokensByUser[v.UserID], v.ID)
	}
	next.lastUsed.Store(lastUsed)
	saveValue(&s.tokens, v.ID, next)
	*v = next.current()
	s.tokenIDs[v.TokenHash] = v.ID
	s.applied(m)
	return nil
}

func (s *Store) revokeToken(v *tokenRevocation, m mutation) error {
	if !exists(v.id, len(s.tokens)) || s.tokens[v.id] == nil {
		return ErrNotFound
	}
	if s.tokens[v.id].UserID != v.user {
		return ErrForbidden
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
