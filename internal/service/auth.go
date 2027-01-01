package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const maxPasswordIterations = 10_000_000

func HashPassword(password string) ([]byte, error) {
	return hashPassword(password, 210_000)
}

func (s *Service) HashPassword(password string) ([]byte, error) {
	var hash []byte
	var err error
	s.withHashSlot(func() {
		hash, err = hashPassword(password, s.opts.PBKDF2Iterations)
	})
	return hash, err
}

func hashPassword(password string, iterations int) ([]byte, error) {
	if len(password) < 8 || len(password) > 256 || iterations < 1 || iterations > maxPasswordIterations {
		return nil, ErrInvalid
	}
	hash := make([]byte, 53)
	hash[0] = 1
	binary.BigEndian.PutUint32(hash[1:5], uint32(iterations))
	if _, err := rand.Read(hash[5:21]); err != nil {
		return nil, err
	}
	key, err := pbkdf2.Key(sha256.New, password, hash[5:21], iterations, 32)
	if err != nil {
		return nil, err
	}
	copy(hash[21:], key)
	return hash, nil
}

func VerifyPassword(hash []byte, password string) bool {
	if len(hash) != 53 || hash[0] != 1 || len(password) < 8 || len(password) > 256 {
		return false
	}
	iter := binary.BigEndian.Uint32(hash[1:5])
	if iter == 0 || iter > maxPasswordIterations {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, password, hash[5:21], int(iter), 32)
	return err == nil && subtle.ConstantTimeCompare(key, hash[21:]) == 1
}

func GenerateTOTPSecret() ([]byte, error) {
	secret := make([]byte, 20)
	_, err := rand.Read(secret)
	return secret, err
}

func TOTPCode(secret []byte, at time.Time) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 15
	code := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1_000_000)
}

func VerifyTOTP(secret []byte, code string, now time.Time) (int64, bool) {
	if len(secret) == 0 || len(code) != 6 {
		return 0, false
	}
	step, matched := now.Unix()/30, int64(0)
	for _, candidate := range [...]int64{step - 1, step, step + 1} {
		if subtle.ConstantTimeCompare([]byte(TOTPCode(secret, time.Unix(candidate*30, 0))), []byte(code)) == 1 {
			matched = candidate
		}
	}
	return matched, matched != 0
}

func (s *Service) acceptTOTP(userID uint32, secret []byte, code string) bool {
	step, ok := VerifyTOTP(secret, code, s.now())
	if !ok {
		return false
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	if last, exists := s.totpSteps[userID]; exists && step <= last {
		return false
	}
	s.totpSteps[userID] = step
	return true
}

func TOTPProvisioningURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(account)
	if issuer != "" {
		label = url.PathEscape(issuer) + ":" + label
	}
	query := url.Values{"secret": {base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)}}
	if issuer != "" {
		query.Set("issuer", issuer)
	}
	return "otpauth://totp/" + label + "?" + query.Encode()
}

func (s *Service) totpCipher() (cipher.AEAD, error) {
	key, err := s.totpKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

type RegisterInput struct {
	Handle, DisplayName, Email, Password string
}

type UpdateProfileInput struct {
	Handle, DisplayName, Email string
	YearlyGoals                []model.YearlyGoal
}

type AuthResult struct {
	User         model.User
	SessionToken string
	Session      model.Session
}

func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	return len(email) <= 254 && err == nil && addr.Address == email
}

func handleSlug(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if b.Len() == 32 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteByte(byte(r))
		case r == '_', r == '-':
			b.WriteByte(byte(r))
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

func (s *Service) newUser(handle, name, email string) (model.User, error) {
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return model.User{}, err
	}
	return model.User{
		Key: "usr_" + hex.EncodeToString(key[:]), Handle: handle,
		DisplayName: strings.TrimSpace(name), Email: email, CreatedAt: s.now().Unix(),
	}, nil
}

func (s *Service) RegisterLocal(in RegisterInput) (model.User, error) {
	handle := strings.ToLower(strings.TrimSpace(in.Handle))
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if handle == "" || handle != handleSlug(handle) || model.IsReservedHandle(handle) || !validEmail(email) {
		return model.User{}, ErrInvalid
	}
	hash, err := s.HashPassword(in.Password)
	if err != nil {
		return model.User{}, err
	}
	u, err := s.newUser(handle, in.DisplayName, email)
	if err != nil {
		return model.User{}, err
	}
	u.PasswordHash = hash
	s.signup.Lock()
	defer s.signup.Unlock()
	u, err = s.st.CreateUser(u)
	return publicUser(u), err
}

func (s *Service) LoginLocal(emailOrHandle, password, totpCode string) (AuthResult, error) {
	find := s.st.FindUserByHandle
	if strings.Contains(emailOrHandle, "@") {
		find = s.st.FindUserByEmail
	}
	u, ok := find(emailOrHandle)
	if !ok || u.Erased {
		s.verifyPassword(s.dummyHash, password)
		return AuthResult{}, ErrUnauthorized
	}
	if !s.verifyPassword(u.PasswordHash, password) {
		return AuthResult{}, ErrUnauthorized
	}
	defer s.lockUser(u.ID)()
	// Recheck credentials after acquiring the mutation lock.
	current, err := s.user(u.ID)
	if err != nil || subtle.ConstantTimeCompare(current.PasswordHash, u.PasswordHash) != 1 ||
		(!strings.EqualFold(strings.TrimSpace(emailOrHandle), current.Email) &&
			!strings.EqualFold(strings.TrimSpace(emailOrHandle), current.Handle)) {
		return AuthResult{}, ErrUnauthorized
	}
	if len(current.TOTPSecretEnc) != 0 {
		if totpCode == "" {
			return AuthResult{}, ErrTOTPRequired
		}
		secret, err := s.decryptTOTPSecret(current)
		if err != nil {
			return AuthResult{}, err
		}
		if !s.acceptTOTP(current.ID, secret, totpCode) {
			return AuthResult{}, ErrUnauthorized
		}
	}
	return s.authResult(current)
}

func (s *Service) EnableTOTP(userID uint32, secret []byte, verifyCode string) error {
	if len(secret) != 20 {
		return ErrInvalid
	}
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	if len(u.TOTPSecretEnc) != 0 {
		return ErrConflict
	}
	if !s.acceptTOTP(userID, secret, verifyCode) {
		return ErrUnauthorized
	}
	aead, err := s.totpCipher()
	if err != nil {
		return err
	}
	u.TOTPSecretEnc = aead.Seal(nil, nil, secret, []byte(u.Key))
	_, err = s.st.UpdateUser(u)
	return err
}

func (s *Service) decryptTOTPSecret(u model.User) ([]byte, error) {
	if len(u.TOTPSecretEnc) == 0 {
		return nil, ErrUnauthorized
	}
	if len(u.TOTPSecretEnc) == 20 {
		return u.TOTPSecretEnc, nil
	}
	aead, err := s.totpCipher()
	if err != nil {
		return nil, err
	}
	secret, err := aead.Open(nil, nil, u.TOTPSecretEnc, []byte(u.Key))
	if err != nil {
		return nil, ErrUnauthorized
	}
	return secret, nil
}

// VerifyUserTOTP validates a 6-digit RFC 6238 code against the user's enrolled TOTP secret.
func (s *Service) VerifyUserTOTP(userID uint32, totpCode string) error {
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	secret, err := s.decryptTOTPSecret(u)
	if err != nil {
		return err
	}
	if !s.acceptTOTP(u.ID, secret, totpCode) {
		return ErrUnauthorized
	}
	return nil
}

func (s *Service) DisableTOTP(userID uint32, password string) error {
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	if !s.verifyPassword(u.PasswordHash, password) {
		return ErrUnauthorized
	}
	u.TOTPSecretEnc = nil
	_, err = s.st.UpdateUser(u)
	return err
}

// DisableTOTPWithCode disables TOTP for a user (such as an OAuth-only account
// without a local password) after verifying a valid current authenticator code.
func (s *Service) DisableTOTPWithCode(userID uint32, totpCode string) error {
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	secret, err := s.decryptTOTPSecret(u)
	if err != nil {
		return err
	}
	if !s.acceptTOTP(u.ID, secret, totpCode) {
		return ErrUnauthorized
	}
	u.TOTPSecretEnc = nil
	_, err = s.st.UpdateUser(u)
	return err
}

func (s *Service) UpdateProfile(userID uint32, in UpdateProfileInput) (model.User, error) {
	handle := strings.ToLower(strings.TrimSpace(in.Handle))
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if handle == "" || handle != handleSlug(handle) || model.IsReservedHandle(handle) || (email != "" && !validEmail(email)) {
		return model.User{}, ErrInvalid
	}
	years := make(map[uint16]bool, len(in.YearlyGoals))
	for _, goal := range in.YearlyGoals {
		if goal.Validate() != nil || years[goal.Year] {
			return model.User{}, ErrInvalid
		}
		years[goal.Year] = true
	}
	s.signup.Lock()
	defer s.signup.Unlock()
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return model.User{}, err
	}
	oldHandle := u.Handle
	if !strings.EqualFold(u.Email, email) {
		u.EmailVerified = false
	}
	u.Handle, u.DisplayName, u.Email, u.YearlyGoals = handle, strings.TrimSpace(in.DisplayName), email, in.YearlyGoals
	u, err = s.st.UpdateUser(u)
	if err == nil && !strings.EqualFold(oldHandle, u.Handle) {
		s.handleRev.Add(1)
	}
	return publicUser(u), err
}

// UpdateGoals atomically replaces only the user's YearlyGoals without
// requiring callers to supply handle, display name, or email.
func (s *Service) UpdateGoals(userID uint32, goals []model.YearlyGoal) error {
	years := make(map[uint16]bool, len(goals))
	for _, goal := range goals {
		if goal.Validate() != nil || years[goal.Year] {
			return ErrInvalid
		}
		years[goal.Year] = true
	}
	defer s.lockUser(userID)()
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	u.YearlyGoals = append([]model.YearlyGoal(nil), goals...)
	_, err = s.st.UpdateUser(u)
	return err
}

func (s *Service) ChangePassword(userID uint32, oldPassword, newPassword string) error {
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	if !s.verifyPassword(u.PasswordHash, oldPassword) {
		return ErrUnauthorized
	}
	hash, err := s.HashPassword(newPassword)
	if err != nil {
		return err
	}
	defer s.lockUser(userID)()
	current, err := s.user(userID)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(current.PasswordHash, u.PasswordHash) != 1 {
		return ErrConflict
	}
	// Revoke first so a failed write cannot leave sessions valid for a changed password.
	if err := s.st.DeleteUserSessions(userID); err != nil {
		return err
	}
	current.PasswordHash = hash
	_, err = s.st.UpdateUser(current)
	return err
}

type OAuthProfile struct {
	Provider, SubjectID, Email, DisplayName string
	EmailVerified                           bool
}

func (s *Service) LoginOrRegisterOAuth(in OAuthProfile) (AuthResult, error) {
	if strings.TrimSpace(in.Provider) == "" || strings.TrimSpace(in.SubjectID) == "" {
		return AuthResult{}, ErrInvalid
	}
	s.signup.Lock()
	defer s.signup.Unlock()
	if id, ok := s.st.FindAuthIdentity(in.Provider, in.SubjectID); ok {
		defer s.lockUser(id.UserID)()
		u, err := s.user(id.UserID)
		if err != nil {
			return AuthResult{}, err
		}
		id.LastLoginAt = s.now().Unix()
		if err := s.st.PutAuthIdentity(id); err != nil {
			return AuthResult{}, err
		}
		return s.authResult(u)
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email != "" && in.EmailVerified {
		if !validEmail(email) {
			return AuthResult{}, ErrInvalid
		}
		if existing, ok := s.st.FindUserByEmail(email); ok {
			if existing.EmailVerified {
				return AuthResult{}, ErrAccountLinkRequired
			}
			// Existing account has not verified this email; create an isolated account without claiming it.
			email = ""
		}
	} else {
		email = ""
	}
	base := handleSlug(in.DisplayName)
	if base == "" || model.IsReservedHandle(base) {
		local, _, _ := strings.Cut(email, "@")
		base = handleSlug(local)
	}
	if base == "" || model.IsReservedHandle(base) {
		base = "reader"
	}
	u, err := s.newUser(base, in.DisplayName, email)
	if err != nil {
		return AuthResult{}, err
	}
	u.EmailVerified = email != "" && in.EmailVerified
	for n := 2; n <= 1000; n++ {
		u, err = s.st.CreateUser(u)
		if !errors.Is(err, ErrConflict) {
			break
		}
		if email != "" {
			if existing, ok := s.st.FindUserByEmail(email); ok {
				if existing.EmailVerified {
					return AuthResult{}, ErrAccountLinkRequired
				}
				email = ""
			}
		}
		// CreateUser returns a zero value on conflict.
		suffix := "-" + strconv.Itoa(n)
		u, err = s.newUser(strings.TrimRight(base[:min(len(base), 32-len(suffix))], "-_")+suffix, in.DisplayName, email)
		if err != nil {
			return AuthResult{}, err
		}
		u.EmailVerified = email != "" && in.EmailVerified
	}
	if err != nil {
		return AuthResult{}, err
	}
	defer s.lockUser(u.ID)()
	at := s.now().Unix()
	if err := s.st.PutAuthIdentity(model.AuthIdentity{
		Provider: in.Provider, SubjectID: in.SubjectID, UserID: u.ID, ProviderEmail: email,
		CreatedAt: at, LastLoginAt: at,
	}); err != nil {
		return AuthResult{}, err
	}
	return s.authResult(u)
}

func (s *Service) LinkOAuthIdentity(userID uint32, in OAuthProfile) error {
	s.signup.Lock()
	defer s.signup.Unlock()
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return err
	}
	if id, ok := s.st.FindAuthIdentity(in.Provider, in.SubjectID); ok {
		if id.UserID != userID {
			return ErrConflict
		}
		return nil
	}
	return s.st.PutAuthIdentity(model.AuthIdentity{
		Provider: in.Provider, SubjectID: in.SubjectID, UserID: userID,
		ProviderEmail: strings.TrimSpace(in.Email), CreatedAt: s.now().Unix(),
	})
}

func randomToken(prefix string) (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

func (s *Service) authResult(u model.User) (AuthResult, error) {
	token, session, err := s.createSession(u.ID)
	if err != nil {
		return AuthResult{}, err
	}
	return AuthResult{User: publicUser(u), SessionToken: token, Session: session}, nil
}

func (s *Service) CreateSession(userID uint32) (string, model.Session, error) {
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return "", model.Session{}, err
	}
	return s.createSession(userID)
}

func (s *Service) createSession(userID uint32) (string, model.Session, error) {
	raw, err := randomToken("")
	if err != nil {
		return "", model.Session{}, err
	}
	now := s.now()
	session := model.Session{
		UserID: userID, TokenHash: sha256.Sum256([]byte(raw)), CreatedAt: now.Unix(),
		ExpiresAt: now.Add(s.opts.SessionTTL).Unix(), LastSeenAt: now.Unix(),
	}
	if _, err := rand.Read(session.CSRFSecret[:]); err != nil {
		return "", model.Session{}, err
	}
	if err := s.st.PutSession(session); err != nil {
		return "", model.Session{}, err
	}
	return raw, session, nil
}

func (s *Service) AuthenticateSession(rawToken string) (model.Session, model.User, error) {
	hash := sha256.Sum256([]byte(rawToken))
	at := s.now().Unix()
	session, ok := s.st.GetSession(hash, at)
	if !ok {
		return model.Session{}, model.User{}, ErrUnauthorized
	}
	u, err := s.user(session.UserID)
	if err != nil {
		return model.Session{}, model.User{}, ErrUnauthorized
	}
	s.st.TouchSession(hash, at)
	session.LastSeenAt = max(session.LastSeenAt, at)
	return session, publicUser(u), nil
}

func (s *Service) Logout(rawToken string) error {
	return s.st.DeleteSession(sha256.Sum256([]byte(rawToken)))
}

func (s *Service) LogoutAll(userID uint32) error {
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return err
	}
	return s.st.DeleteUserSessions(userID)
}

// SignCSRF produces a per-render randomly XOR-masked HMAC-SHA256 CSRF token
// (mask || (mac ^ mask)) to prevent BREACH compression oracle attacks on gzipped HTML.
func SignCSRF(csrfSecret [32]byte, action string) string {
	mac := hmac.New(sha256.New, csrfSecret[:])
	mac.Write([]byte(action))
	sum := mac.Sum(nil)
	var out [64]byte
	if _, err := rand.Read(out[:32]); err != nil {
		// Fallback to unmasked? Never silently weaken; panic matches crypto/rand failure convention.
		panic("csrf rand failure: " + err.Error())
	}
	for i := range 32 {
		out[32+i] = sum[i] ^ out[i]
	}
	return base64.RawURLEncoding.EncodeToString(out[:])
}

func VerifyCSRF(csrfSecret [32]byte, action, token string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 64 {
		return false
	}
	var recovered [32]byte
	for i := range 32 {
		recovered[i] = raw[32+i] ^ raw[i]
	}
	mac := hmac.New(sha256.New, csrfSecret[:])
	mac.Write([]byte(action))
	return subtle.ConstantTimeCompare(recovered[:], mac.Sum(nil)) == 1
}

func (s *Service) CreateAccessToken(userID uint32, label string, scopes model.TokenScope) (string, model.AccessToken, error) {
	if scopes == 0 || scopes & ^(model.ScopeRead|model.ScopeWrite|model.ScopeShare) != 0 {
		return "", model.AccessToken{}, ErrInvalid
	}
	raw, err := randomToken("hb_")
	if err != nil {
		return "", model.AccessToken{}, err
	}
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return "", model.AccessToken{}, err
	}
	token, err := s.st.PutAccessToken(model.AccessToken{
		UserID: userID, TokenHash: sha256.Sum256([]byte(raw)),
		Label: strings.TrimSpace(label), Scopes: scopes, CreatedAt: s.now().Unix(),
	})
	if err != nil {
		return "", model.AccessToken{}, err
	}
	return raw, token, nil
}

func (s *Service) AuthenticateToken(rawToken string, required model.TokenScope) (model.AccessToken, model.User, error) {
	if !strings.HasPrefix(rawToken, "hb_") && !strings.HasPrefix(rawToken, "pz_") {
		return model.AccessToken{}, model.User{}, ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(rawToken))
	token, ok := s.st.GetAccessToken(hash)
	if !ok || token.RevokedAt != 0 || token.IsScrubbed() {
		return model.AccessToken{}, model.User{}, ErrUnauthorized
	}
	u, err := s.user(token.UserID)
	if err != nil {
		return model.AccessToken{}, model.User{}, ErrUnauthorized
	}
	if token.Scopes&required != required {
		return model.AccessToken{}, model.User{}, ErrScopeDenied
	}
	at := s.now().Unix()
	s.st.TouchAccessToken(hash, at)
	token.LastUsedAt = max(token.LastUsedAt, at)
	return token, publicUser(u), nil
}

func (s *Service) ListAccessTokens(userID uint32) ([]model.AccessToken, error) {
	if _, err := s.user(userID); err != nil {
		return nil, err
	}
	return s.st.ListAccessTokens(userID), nil
}

func (s *Service) RevokeAccessToken(userID, tokenID uint32) error {
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return err
	}
	return s.st.RevokeAccessToken(userID, tokenID, s.now().Unix())
}

// ReverifyPassword validates a live user's current password for sensitive
// operations such as single-use account erasure re-authentication.
func (s *Service) ReverifyPassword(userID uint32, password string) error {
	u, err := s.user(userID)
	if err != nil {
		return err
	}
	if len(u.PasswordHash) == 0 {
		s.verifyPassword(s.dummyHash, password)
		return ErrUnauthorized
	}
	if !s.verifyPassword(u.PasswordHash, password) {
		return ErrUnauthorized
	}
	defer s.lockUser(userID)()
	current, err := s.user(userID)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(current.PasswordHash, u.PasswordHash) != 1 {
		return ErrUnauthorized
	}
	return nil
}

// UserImportJobIDs returns the sorted import job IDs belonging to userID so
// callers (such as web's importQueue) can cancel and purge staged CSV files
// outside s.lockUser before invoking EraseAccount. Returns nil for unknown or
// erased users without hydrating erased slots.
func (s *Service) UserImportJobIDs(userID uint32) []uint32 {
	if _, err := s.user(userID); err != nil {
		return nil
	}
	var ids []uint32
	_ = s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		v.ImportJobs(func(j model.ImportJob) bool {
			ids = append(ids, j.ID)
			return true
		})
		return nil
	})
	slices.Sort(ids)
	return ids
}

// EraseAccount irreversibly erases userID in a single atomic store operation
// (opEraseUser) and purges in-memory TOTP replay state for the user.
// Callers MUST drain any active importQueue workers for userID before calling
// EraseAccount to avoid deadlocking against s.lockUser.
func (s *Service) EraseAccount(userID uint32) error {
	s.signup.Lock()
	defer s.signup.Unlock()
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return err
	}
	err := s.st.EraseUser(userID, s.now().Unix())
	if err != nil {
		// EraseUser commits opEraseUser and tombstones the user before
		// persisting erasure.barrier. Still purge in-memory state if erasure
		// itself already committed before returning the error.
		if u, ok := s.st.GetUser(userID); !ok || !u.Erased {
			return err
		}
	}
	s.totpMu.Lock()
	delete(s.totpSteps, userID)
	s.totpMu.Unlock()
	coverErr := s.removeUserPendingCovers(userID)
	s.handleRev.Add(1)
	if err = errors.Join(err, coverErr); err != nil {
		return fmt.Errorf("erase account %d: %w", userID, err)
	}
	return nil
}
