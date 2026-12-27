package web

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"hashbooks/internal/service"
)

const (
	providerGoogle = "google"
	providerGitHub = "github"
	providerApple  = "apple"

	oauthStateTTL   = 10 * time.Minute
	maxOAuthRespLen = 1 << 20
)

// OAuthConfig configures a standard OAuth 2.0 / OIDC authorization-code provider.
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	AuthURL      string
	TokenURL     string
	UserInfoURL  string
	EmailsURL    string // optional (GitHub /user/emails)
}

func (c OAuthConfig) enabled() bool {
	return strings.TrimSpace(c.ClientID) != "" && strings.TrimSpace(c.ClientSecret) != ""
}

// AppleOAuthConfig configures Sign in with Apple (ES256 client_secret + RS256 id_token via JWKS).
type AppleOAuthConfig struct {
	ClientID      string
	TeamID        string
	KeyID         string
	PrivateKeyPEM string
	AuthURL       string
	TokenURL      string
	JWKSURL       string
}

func (c AppleOAuthConfig) enabled() bool {
	return strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.TeamID) != "" &&
		strings.TrimSpace(c.KeyID) != "" &&
		strings.TrimSpace(c.PrivateKeyPEM) != ""
}

type oauthState struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Verifier string `json:"v"`
	Nonce    string `json:"n,omitempty"`
	Mode     string `json:"m"` // "login" or "link"
	UserID   uint32 `json:"u,omitempty"`
	Exp      int64  `json:"e"`
}

type oauthProviderButton struct {
	ID    string
	Label string
}

type appleJWKSCache struct {
	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	expires time.Time
}

func (s *Server) enabledProviders() []oauthProviderButton {
	var out []oauthProviderButton
	if s.opts.Google.enabled() {
		out = append(out, oauthProviderButton{ID: providerGoogle, Label: "Google"})
	}
	if s.opts.GitHub.enabled() {
		out = append(out, oauthProviderButton{ID: providerGitHub, Label: "GitHub"})
	}
	if s.opts.Apple.enabled() {
		out = append(out, oauthProviderButton{ID: providerApple, Label: "Apple"})
	}
	return out
}

func (s *Server) oauthCookieName() string {
	if s.opts.InsecureHTTP {
		return "oauth_state"
	}
	return "__Host-oauth"
}

func (s *Server) signOAuthState(st oauthState) (string, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.oauthKey[:])
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

func (s *Server) verifyOAuthState(cookieVal, provider, queryState string) (oauthState, error) {
	payload, sig, ok := strings.Cut(cookieVal, ".")
	if !ok || payload == "" || sig == "" {
		return oauthState{}, errors.New("malformed oauth state cookie")
	}
	mac := hmac.New(sha256.New, s.oauthKey[:])
	mac.Write([]byte(payload))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return oauthState{}, errors.New("invalid oauth state signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return oauthState{}, err
	}
	var st oauthState
	if err := json.Unmarshal(raw, &st); err != nil {
		return oauthState{}, err
	}
	if s.now().Unix() > st.Exp {
		return oauthState{}, errors.New("oauth state expired")
	}
	if st.Provider != provider {
		return oauthState{}, errors.New("oauth provider mismatch")
	}
	if queryState == "" || subtle.ConstantTimeCompare([]byte(st.State), []byte(queryState)) != 1 {
		return oauthState{}, errors.New("oauth state mismatch")
	}
	return st, nil
}

func (s *Server) setOAuthCookie(w http.ResponseWriter, provider, value string) {
	sameSite := http.SameSiteLaxMode
	if provider == providerApple && !s.opts.InsecureHTTP {
		sameSite = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.oauthCookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   int(oauthStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: sameSite,
	})
}

func (s *Server) clearOAuthCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.oauthCookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !s.opts.InsecureHTTP,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) oauthRedirectURI(r *http.Request, provider string) string {
	if s.opts.BaseURL != "" {
		return strings.TrimRight(s.opts.BaseURL, "/") + "/auth/" + provider + "/callback"
	}
	scheme := "https"
	if s.opts.InsecureHTTP {
		scheme = "http"
	}
	return scheme + "://" + r.Host + "/auth/" + provider + "/callback"
}

func randomURLString(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	if !s.allowRate(r, true) {
		s.renderError(w, r, http.StatusTooManyRequests, "Too many requests. Please wait a moment and try again.")
		return
	}
	if !s.requireAnonCSRF(w, r) {
		return
	}
	s.startOAuthFlow(w, r, r.PathValue("provider"), "login", 0)
}

func (s *Server) handleOAuthLinkStart(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	provider := r.PathValue("provider")
	if !s.requireCSRF(w, r, sess, "link:"+provider) {
		return
	}
	s.startOAuthFlow(w, r, provider, "link", user.ID)
}

func (s *Server) startOAuthFlow(w http.ResponseWriter, r *http.Request, provider, mode string, userID uint32) {
	stateVal, err := randomURLString(24)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Failed to initiate sign-in.")
		return
	}
	verifier, err := randomURLString(32)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Failed to initiate sign-in.")
		return
	}
	nonce := ""
	if provider == providerApple {
		nonce, err = randomURLString(24)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, "Failed to initiate sign-in.")
			return
		}
	}
	signed, err := s.signOAuthState(oauthState{
		Provider: provider,
		State:    stateVal,
		Verifier: verifier,
		Nonce:    nonce,
		Mode:     mode,
		UserID:   userID,
		Exp:      s.now().Add(oauthStateTTL).Unix(),
	})
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "Failed to initiate sign-in.")
		return
	}
	redirectURI := s.oauthRedirectURI(r, provider)
	challenge := pkceChallenge(verifier)

	var target string
	switch provider {
	case providerGoogle:
		cfg := s.opts.Google
		if !cfg.enabled() {
			s.renderError(w, r, http.StatusNotFound, "Google sign-in is not configured.")
			return
		}
		authURL := firstNonEmpty(cfg.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth")
		q := url.Values{
			"client_id":             {cfg.ClientID},
			"redirect_uri":          {redirectURI},
			"response_type":         {"code"},
			"scope":                 {"openid email profile"},
			"state":                 {stateVal},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}
		target = authURL + "?" + q.Encode()
	case providerGitHub:
		cfg := s.opts.GitHub
		if !cfg.enabled() {
			s.renderError(w, r, http.StatusNotFound, "GitHub sign-in is not configured.")
			return
		}
		authURL := firstNonEmpty(cfg.AuthURL, "https://github.com/login/oauth/authorize")
		q := url.Values{
			"client_id":             {cfg.ClientID},
			"redirect_uri":          {redirectURI},
			"scope":                 {"read:user user:email"},
			"state":                 {stateVal},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}
		target = authURL + "?" + q.Encode()
	case providerApple:
		cfg := s.opts.Apple
		if !cfg.enabled() {
			s.renderError(w, r, http.StatusNotFound, "Apple sign-in is not configured.")
			return
		}
		authURL := firstNonEmpty(cfg.AuthURL, "https://appleid.apple.com/auth/authorize")
		q := url.Values{
			"client_id":             {cfg.ClientID},
			"redirect_uri":          {redirectURI},
			"response_type":         {"code"},
			"response_mode":         {"form_post"},
			"scope":                 {"name email"},
			"state":                 {stateVal},
			"nonce":                 {nonce},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}
		target = authURL + "?" + q.Encode()
	default:
		s.renderError(w, r, http.StatusNotFound, "Unknown sign-in provider.")
		return
	}

	s.setOAuthCookie(w, provider, signed)
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	if provider == providerApple && r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.renderError(w, r, http.StatusMethodNotAllowed, "Apple callback requires POST.")
		return
	}
	if provider != providerApple && r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.renderError(w, r, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "Invalid callback form data.")
		return
	}
	s.clearOAuthCookie(w)

	cookie, err := r.Cookie(s.oauthCookieName())
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "Missing OAuth state cookie. Please try signing in again.")
		return
	}
	queryState := r.Form.Get("state")
	st, err := s.verifyOAuthState(cookie.Value, provider, queryState)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, "Invalid or expired sign-in state. Please try again.")
		return
	}
	if oauthErr := r.Form.Get("error"); oauthErr != "" {
		s.setFlash(w, "err", "Sign-in was cancelled or denied by "+provider+".")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	code := r.Form.Get("code")
	if code == "" {
		s.renderError(w, r, http.StatusBadRequest, "Missing authorization code.")
		return
	}
	redirectURI := s.oauthRedirectURI(r, provider)

	var profile service.OAuthProfile
	switch provider {
	case providerGoogle:
		profile, err = s.exchangeGoogle(r, code, st.Verifier, redirectURI)
	case providerGitHub:
		profile, err = s.exchangeGitHub(r, code, st.Verifier, redirectURI)
	case providerApple:
		profile, err = s.exchangeApple(r, code, st.Verifier, st.Nonce, redirectURI, r.Form.Get("user"))
	default:
		s.renderError(w, r, http.StatusNotFound, "Unknown sign-in provider.")
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusBadGateway, "Could not complete sign-in with "+provider+": "+err.Error())
		return
	}

	if st.Mode == "link" {
		if provider == providerApple {
			// Browsers omit SameSite=Lax session cookies on Apple's cross-site form_post.
			// Stage the verified identity server-side and redirect to a same-origin GET
			// confirmation page where the session cookie IS present.
			if st.UserID == 0 {
				s.renderError(w, r, http.StatusBadRequest, "Invalid link state.")
				return
			}
			nonce, err := s.stageOAuthLink(stagedOAuthLink{
				provider:       profile.Provider,
				subjectID:      profile.SubjectID,
				email:          profile.Email,
				displayName:    profile.DisplayName,
				emailVerified:  profile.EmailVerified,
				expectedUserID: st.UserID,
				expires:        s.now().Add(stagedLinkTTL),
			})
			if err != nil {
				s.renderError(w, r, http.StatusInternalServerError, "Could not stage Apple account link.")
				return
			}
			http.Redirect(w, r, "/settings/link/complete?nonce="+url.QueryEscape(nonce), http.StatusSeeOther)
			return
		}
		_, user, ok := s.currentSession(r)
		if !ok || user.ID != st.UserID {
			s.setFlash(w, "err", "Please sign in again before linking an account.")
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if err := s.svc.LinkOAuthIdentity(user.ID, profile); err != nil {
			if errors.Is(err, service.ErrConflict) {
				s.setFlash(w, "err", "That "+provider+" account is already linked to another HashBooks account.")
			} else {
				s.setFlash(w, "err", "Could not link "+provider+" account.")
			}
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
			return
		}
		s.setFlash(w, "msg", "Linked your "+provider+" account.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}

	// Enforce TOTP MFA for existing OAuth-linked accounts before issuing a session.
	if existingID, found := s.st.FindAuthIdentity(profile.Provider, profile.SubjectID); found {
		if fullUser, ok := s.st.GetUser(existingID.UserID); ok && !fullUser.Erased && len(fullUser.TOTPSecretEnc) != 0 {
			nonce, err := s.storePendingOAuth2FA(fullUser.ID)
			if err != nil {
				s.renderError(w, r, http.StatusInternalServerError, "Could not start two-factor verification.")
				return
			}
			http.Redirect(w, r, "/login?totp_challenge="+url.QueryEscape(nonce), http.StatusSeeOther)
			return
		}
	}

	res, err := s.svc.LoginOrRegisterOAuth(profile)
	if err != nil {
		if errors.Is(err, service.ErrAccountLinkRequired) {
			s.renderError(w, r, http.StatusConflict, "An account with that verified email already exists. Sign in to that account first and link "+provider+" from Settings.")
			return
		}
		s.renderError(w, r, http.StatusInternalServerError, "Could not create or load account.")
		return
	}
	// Defense in depth in case TOTP was enrolled concurrently.
	if fullUser, ok := s.st.GetUser(res.User.ID); ok && !fullUser.Erased && len(fullUser.TOTPSecretEnc) != 0 {
		_ = s.svc.Logout(res.SessionToken)
		nonce, err := s.storePendingOAuth2FA(fullUser.ID)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, "Could not start two-factor verification.")
			return
		}
		http.Redirect(w, r, "/login?totp_challenge="+url.QueryEscape(nonce), http.StatusSeeOther)
		return
	}
	s.setSessionCookie(w, res.SessionToken)
	http.Redirect(w, r, "/shelf", http.StatusSeeOther)
}

func (s *Server) storePendingOAuth2FA(userID uint32) (string, error) {
	nonce, err := randomURLString(24)
	if err != nil {
		return "", err
	}
	now := s.now()
	s.oauth2FAMu.Lock()
	defer s.oauth2FAMu.Unlock()
	if u, ok := s.st.GetUser(userID); !ok || u.Erased {
		return "", service.ErrNotFound
	}
	if len(s.oauth2FAPending) >= maxPendingOAuth2FA {
		for k, v := range s.oauth2FAPending {
			if now.After(v.expires) {
				delete(s.oauth2FAPending, k)
			}
		}
		if len(s.oauth2FAPending) >= maxPendingOAuth2FA {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.oauth2FAPending {
				if oldestKey == "" || v.expires.Before(oldestExp) {
					oldestKey, oldestExp = k, v.expires
				}
			}
			delete(s.oauth2FAPending, oldestKey)
		}
	}
	s.oauth2FAPending[nonce] = pendingOAuth2FA{userID: userID, expires: now.Add(oauth2FAPendingTTL)}
	return nonce, nil
}

func (s *Server) stageOAuthLink(entry stagedOAuthLink) (string, error) {
	nonce, err := randomURLString(24)
	if err != nil {
		return "", err
	}
	now := s.now()
	s.stagedLinksMu.Lock()
	defer s.stagedLinksMu.Unlock()
	if u, ok := s.st.GetUser(entry.expectedUserID); !ok || u.Erased {
		return "", service.ErrNotFound
	}
	if len(s.stagedLinks) >= maxStagedLinks {
		for k, v := range s.stagedLinks {
			if now.After(v.expires) {
				delete(s.stagedLinks, k)
			}
		}
		if len(s.stagedLinks) >= maxStagedLinks {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.stagedLinks {
				if oldestKey == "" || v.expires.Before(oldestExp) {
					oldestKey, oldestExp = k, v.expires
				}
			}
			delete(s.stagedLinks, oldestKey)
		}
	}
	s.stagedLinks[nonce] = entry
	return nonce, nil
}

func (s *Server) handleOAuthLinkCompleteGet(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	nonce := strings.TrimSpace(r.URL.Query().Get("nonce"))
	if nonce == "" {
		s.setFlash(w, "err", "Missing account link token.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	now := s.now()
	s.stagedLinksMu.Lock()
	staged, exists := s.stagedLinks[nonce]
	if exists && now.After(staged.expires) {
		delete(s.stagedLinks, nonce)
		exists = false
	}
	s.stagedLinksMu.Unlock()
	if !exists {
		s.setFlash(w, "err", "Account link session expired. Please try linking again.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if staged.expectedUserID != user.ID {
		s.renderError(w, r, http.StatusForbidden, "This account link belongs to a different signed-in user.")
		return
	}
	data := struct {
		pageBase
		Nonce    string
		Provider string
		Email    string
	}{
		pageBase: s.baseData(w, r, "Confirm Account Link — HashBooks", "settings", &user, &sess, "logout", "link:complete"),
		Nonce:    nonce,
		Provider: staged.provider,
		Email:    staged.email,
	}
	s.render(w, "link_complete.html", http.StatusOK, data)
}

func (s *Server) handleOAuthLinkCompletePost(w http.ResponseWriter, r *http.Request) {
	sess, user, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !s.requireCSRF(w, r, sess, "link:complete") {
		return
	}
	nonce := strings.TrimSpace(r.FormValue("nonce"))
	now := s.now()
	s.stagedLinksMu.Lock()
	staged, exists := s.stagedLinks[nonce]
	if exists {
		delete(s.stagedLinks, nonce)
	}
	s.stagedLinksMu.Unlock()
	if !exists || now.After(staged.expires) {
		s.setFlash(w, "err", "Account link session expired. Please try linking again.")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if staged.expectedUserID != user.ID {
		s.renderError(w, r, http.StatusForbidden, "This account link belongs to a different signed-in user.")
		return
	}
	profile := service.OAuthProfile{
		Provider:      staged.provider,
		SubjectID:     staged.subjectID,
		Email:         staged.email,
		EmailVerified: staged.emailVerified,
		DisplayName:   staged.displayName,
	}
	if err := s.svc.LinkOAuthIdentity(user.ID, profile); err != nil {
		if errors.Is(err, service.ErrConflict) {
			s.setFlash(w, "err", "That "+staged.provider+" account is already linked to another HashBooks account.")
		} else {
			s.setFlash(w, "err", "Could not link "+staged.provider+" account.")
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "msg", "Linked your "+staged.provider+" account.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) httpClient() *http.Client {
	if s.opts.HTTPClient != nil {
		return s.opts.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (s *Server) oauthPostForm(r *http.Request, endpoint string, form url.Values, dst any) error {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthRespLen))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, dst)
}

func (s *Server) oauthGetJSON(r *http.Request, endpoint, accessToken string, dst any) error {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "HashBooks/0.1 (+https://hashbooks.org)")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthRespLen))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("userinfo endpoint returned HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, dst)
}

func (s *Server) exchangeGoogle(r *http.Request, code, verifier, redirectURI string) (service.OAuthProfile, error) {
	cfg := s.opts.Google
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	err := s.oauthPostForm(r, firstNonEmpty(cfg.TokenURL, "https://oauth2.googleapis.com/token"), url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}, &tok)
	if err != nil || tok.AccessToken == "" {
		return service.OAuthProfile{}, errors.New("failed to exchange Google token")
	}
	var info struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := s.oauthGetJSON(r, firstNonEmpty(cfg.UserInfoURL, "https://openidconnect.googleapis.com/v1/userinfo"), tok.AccessToken, &info); err != nil {
		return service.OAuthProfile{}, err
	}
	if info.Sub == "" {
		return service.OAuthProfile{}, errors.New("missing Google subject")
	}
	return service.OAuthProfile{
		Provider:      providerGoogle,
		SubjectID:     info.Sub,
		Email:         info.Email,
		EmailVerified: info.EmailVerified,
		DisplayName:   info.Name,
	}, nil
}

func (s *Server) exchangeGitHub(r *http.Request, code, verifier, redirectURI string) (service.OAuthProfile, error) {
	cfg := s.opts.GitHub
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	err := s.oauthPostForm(r, firstNonEmpty(cfg.TokenURL, "https://github.com/login/oauth/access_token"), url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}, &tok)
	if err != nil || tok.AccessToken == "" {
		return service.OAuthProfile{}, errors.New("failed to exchange GitHub token")
	}
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := s.oauthGetJSON(r, firstNonEmpty(cfg.UserInfoURL, "https://api.github.com/user"), tok.AccessToken, &user); err != nil {
		return service.OAuthProfile{}, err
	}
	if user.ID == 0 {
		return service.OAuthProfile{}, errors.New("missing GitHub user id")
	}
	email, verified := "", false
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := s.oauthGetJSON(r, firstNonEmpty(cfg.EmailsURL, "https://api.github.com/user/emails"), tok.AccessToken, &emails); err == nil {
		for _, e := range emails {
			if e.Primary && e.Verified {
				email, verified = e.Email, true
				break
			}
		}
		if email == "" {
			for _, e := range emails {
				if e.Verified {
					email, verified = e.Email, true
					break
				}
			}
		}
	}
	return service.OAuthProfile{
		Provider:      providerGitHub,
		SubjectID:     strconv.FormatInt(user.ID, 10),
		Email:         email,
		EmailVerified: verified,
		DisplayName:   firstNonEmpty(user.Name, user.Login),
	}, nil
}

func (s *Server) exchangeApple(r *http.Request, code, verifier, expectedNonce, redirectURI, rawUserJSON string) (service.OAuthProfile, error) {
	cfg := s.opts.Apple
	clientSecret, err := signAppleClientSecret(cfg, s.now())
	if err != nil {
		return service.OAuthProfile{}, err
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	err = s.oauthPostForm(r, firstNonEmpty(cfg.TokenURL, "https://appleid.apple.com/auth/token"), url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {cfg.ClientID},
		"client_secret": {clientSecret},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}, &tok)
	if err != nil || tok.IDToken == "" {
		return service.OAuthProfile{}, errors.New("failed to exchange Apple token")
	}
	claims, err := s.verifyAppleIDToken(r, tok.IDToken, expectedNonce)
	if err != nil {
		return service.OAuthProfile{}, err
	}
	displayName := ""
	if rawUserJSON != "" {
		var u struct {
			Name struct {
				FirstName string `json:"firstName"`
				LastName  string `json:"lastName"`
			} `json:"name"`
		}
		if json.Unmarshal([]byte(rawUserJSON), &u) == nil {
			displayName = strings.TrimSpace(u.Name.FirstName + " " + u.Name.LastName)
		}
	}
	return service.OAuthProfile{
		Provider:      providerApple,
		SubjectID:     claims.Sub,
		Email:         claims.Email,
		EmailVerified: claims.emailVerified(),
		DisplayName:   displayName,
	}, nil
}

func signAppleClientSecret(cfg AppleOAuthConfig, now time.Time) (string, error) {
	key, err := parseECPrivateKey(cfg.PrivateKeyPEM)
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]string{
		"alg": "ES256",
		"kid": cfg.KeyID,
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{
		"iss": cfg.TeamID,
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
		"aud": "https://appleid.apple.com",
		"sub": cfg.ClientID,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	rv, sv, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	// ES256 signature is fixed 64 bytes: 32-byte R || 32-byte S.
	var sig [64]byte
	rv.FillBytes(sig[:32])
	sv.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

func parseECPrivateKey(pemText string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("invalid Apple private key PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ecKey, ok := key.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("apple private key is not ECDSA")
		}
		return ecKey, nil
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

type appleClaims struct {
	Iss           string `json:"iss"`
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	Exp           int64  `json:"exp"`
	Nonce         string `json:"nonce"`
	Email         string `json:"email"`
	EmailVerified any    `json:"email_verified"`
}

func (c appleClaims) emailVerified() bool {
	switch v := c.EmailVerified.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	default:
		return false
	}
}

func (s *Server) verifyAppleIDToken(r *http.Request, idToken, expectedNonce string) (appleClaims, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return appleClaims{}, errors.New("malformed Apple id_token")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return appleClaims{}, err
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "RS256" || hdr.Kid == "" {
		return appleClaims{}, errors.New("unsupported Apple id_token header")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return appleClaims{}, err
	}
	pub, err := s.fetchApplePublicKey(r, hdr.Kid)
	if err != nil {
		return appleClaims{}, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return appleClaims{}, errors.New("invalid Apple id_token signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return appleClaims{}, err
	}
	var claims appleClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return appleClaims{}, err
	}
	if claims.Iss != "https://appleid.apple.com" || claims.Aud != s.opts.Apple.ClientID || claims.Sub == "" {
		return appleClaims{}, errors.New("invalid Apple id_token claims")
	}
	if s.now().Unix() >= claims.Exp {
		return appleClaims{}, errors.New("apple id_token expired")
	}
	if expectedNonce != "" && subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return appleClaims{}, errors.New("apple id_token nonce mismatch")
	}
	return claims, nil
}

func (s *Server) fetchApplePublicKey(r *http.Request, kid string) (*rsa.PublicKey, error) {
	now := s.now()
	s.appleJWKS.mu.Lock()
	if s.appleJWKS.keys != nil && now.Before(s.appleJWKS.expires) {
		if pub, ok := s.appleJWKS.keys[kid]; ok {
			s.appleJWKS.mu.Unlock()
			return pub, nil
		}
	}
	s.appleJWKS.mu.Unlock()

	endpoint := firstNonEmpty(s.opts.Apple.JWKSURL, "https://appleid.apple.com/auth/keys")
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthRespLen))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apple JWKS returned HTTP %d", resp.StatusCode)
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, err
	}
	parsed := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(nb) == 0 || len(eb) == 0 {
			continue
		}
		eVal := int(new(big.Int).SetBytes(eb).Int64())
		if eVal <= 1 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eVal}
	}
	s.appleJWKS.mu.Lock()
	s.appleJWKS.keys = parsed
	s.appleJWKS.expires = now.Add(time.Hour)
	s.appleJWKS.mu.Unlock()
	pub, ok := parsed[kid]
	if !ok {
		return nil, errors.New("apple JWKS key not found")
	}
	return pub, nil
}
