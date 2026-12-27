package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

func newPhase4Env(t *testing.T) (*store.Store, *Service, *time.Time, model.User) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	svc := New(st, Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	u, err := svc.RegisterLocal(RegisterInput{
		Handle:      "alice",
		DisplayName: "Alice Reader",
		Email:       "alice@example.com",
		Password:    "password1234",
	})
	if err != nil {
		t.Fatalf("RegisterLocal: %v", err)
	}
	return st, svc, &now, u
}

func TestPhase4EraseAccountAndLiveOwnerEnforcement(t *testing.T) {
	st, svc, now, alice := newPhase4Env(t)

	// Add catalog work/edition + book + import job + OAuth + TOTP + sessions + tokens + share links.
	work, err := st.PutWork(model.Work{Key: "w1", Title: "Dune", Authors: []string{"Frank Herbert"}, Year: 1965, MedianPages: 412})
	if err != nil {
		t.Fatalf("PutWork: %v", err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: work.ID, Format: model.FormatPrint, PageCount: 412})
	if err != nil {
		t.Fatalf("PutEdition: %v", err)
	}
	if _, err := svc.AddBook(alice.ID, AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook: %v", err)
	}
	job, err := st.PutImportJob(alice.ID, model.ImportJob{
		UserID:    alice.ID,
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportCompleted,
		TotalRows: 1,
		CreatedAt: now.Unix(),
	})
	if err != nil {
		t.Fatalf("PutImportJob: %v", err)
	}

	// Verify UserImportJobIDs before erasure.
	if got := svc.UserImportJobIDs(alice.ID); len(got) != 1 || got[0] != job.ID {
		t.Fatalf("UserImportJobIDs = %v, want [%d]", got, job.ID)
	}

	// Verify ReverifyPassword.
	if err := svc.ReverifyPassword(alice.ID, "wrongpassword"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ReverifyPassword wrong = %v, want ErrUnauthorized", err)
	}
	if err := svc.ReverifyPassword(alice.ID, "password1234"); err != nil {
		t.Fatalf("ReverifyPassword valid = %v, want nil", err)
	}

	// Enable TOTP and verify a code to populate totpSteps[alice.ID].
	totpSecret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	if err := svc.EnableTOTP(alice.ID, totpSecret, TOTPCode(totpSecret, *now)); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	svc.totpMu.Lock()
	_, hadStep := svc.totpSteps[alice.ID]
	svc.totpMu.Unlock()
	if !hadStep {
		t.Fatal("expected totpSteps entry after EnableTOTP")
	}

	// Link OAuth identity.
	if err := svc.LinkOAuthIdentity(alice.ID, OAuthProfile{
		Provider: "github", SubjectID: "gh-123", Email: "alice@example.com", EmailVerified: true,
	}); err != nil {
		t.Fatalf("LinkOAuthIdentity: %v", err)
	}

	// Create session, access tokens (including ScopeShare), and share link.
	sessRaw, _, err := svc.CreateSession(alice.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessHash := sha256.Sum256([]byte(sessRaw))

	readTokRaw, _, err := svc.CreateAccessToken(alice.ID, "read-only", model.ScopeRead)
	if err != nil {
		t.Fatalf("CreateAccessToken read: %v", err)
	}
	shareTokRaw, _, err := svc.CreateAccessToken(alice.ID, "share-bot", model.ScopeRead|model.ScopeShare)
	if err != nil {
		t.Fatalf("CreateAccessToken share: %v", err)
	}
	if _, _, err := svc.CreateAccessToken(alice.ID, "bad-scope", model.TokenScope(0x80)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateAccessToken invalid scope = %v, want ErrInvalid", err)
	}
	if _, _, err := svc.AuthenticateToken(readTokRaw, model.ScopeShare); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("AuthenticateToken ScopeShare with read token = %v, want ErrScopeDenied", err)
	}
	if _, _, err := svc.AuthenticateToken(shareTokRaw, model.ScopeShare); err != nil {
		t.Fatalf("AuthenticateToken ScopeShare with share token = %v, want nil", err)
	}

	linkView, shareRaw, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind:       model.ShareKindFavorites,
		Title:      "My Favs",
		ShowHandle: true,
	})
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	target, ok := svc.ResolveShareLink(shareRaw)
	if !ok || target.Link.ID != linkView.ID || target.OwnerHandle != "alice" {
		t.Fatalf("ResolveShareLink before erase = (%+v, %v)", target, ok)
	}

	// Verify HandleRevision bumps only when handle changes.
	rev0 := svc.HandleRevision()
	if _, err := svc.UpdateProfile(alice.ID, UpdateProfileInput{
		Handle: "alice", DisplayName: "Alice R.", Email: "alice@example.com",
	}); err != nil {
		t.Fatalf("UpdateProfile same handle: %v", err)
	}
	if svc.HandleRevision() != rev0 {
		t.Fatalf("HandleRevision bumped on unchanged handle: %d != %d", svc.HandleRevision(), rev0)
	}
	if _, err := svc.UpdateProfile(alice.ID, UpdateProfileInput{
		Handle: "alice-renamed", DisplayName: "Alice R.", Email: "alice@example.com",
	}); err != nil {
		t.Fatalf("UpdateProfile new handle: %v", err)
	}
	if svc.HandleRevision() != rev0+1 {
		t.Fatalf("HandleRevision = %d, want %d", svc.HandleRevision(), rev0+1)
	}

	// Verify reserved handles rejected in RegisterLocal, UpdateProfile, and LoginOrRegisterOAuth.
	for _, bad := range []string{"~deleted-1", "~DELETED-42", "  ~deleted-9  "} {
		if _, err := svc.RegisterLocal(RegisterInput{
			Handle: bad, Email: "bad@example.com", Password: "password1234",
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("RegisterLocal(%q) = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.UpdateProfile(alice.ID, UpdateProfileInput{
			Handle: bad, DisplayName: "Bad", Email: "alice@example.com",
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("UpdateProfile(%q) = %v, want ErrInvalid", bad, err)
		}
	}
	oauthRes, err := svc.LoginOrRegisterOAuth(OAuthProfile{
		Provider: "google", SubjectID: "g-reserved", DisplayName: "~deleted-7", Email: "oauth@example.com", EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("LoginOrRegisterOAuth: %v", err)
	}
	if model.IsReservedHandle(oauthRes.User.Handle) {
		t.Fatalf("LoginOrRegisterOAuth produced reserved handle %q", oauthRes.User.Handle)
	}
	// OAuth-only user has no password: ReverifyPassword must return ErrUnauthorized.
	if err := svc.ReverifyPassword(oauthRes.User.ID, "password1234"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ReverifyPassword OAuth-only = %v, want ErrUnauthorized", err)
	}

	// Execute EraseAccount.
	if err := svc.EraseAccount(alice.ID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}
	if err := svc.EraseAccount(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second EraseAccount = %v, want ErrNotFound", err)
	}

	// totpSteps purged.
	svc.totpMu.Lock()
	_, stillHasStep := svc.totpSteps[alice.ID]
	svc.totpMu.Unlock()
	if stillHasStep {
		t.Fatal("totpSteps[alice.ID] was not purged by EraseAccount")
	}

	// Live-owner enforcement across every boundary.
	if _, err := svc.user(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("svc.user(erased) = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.AuthenticateToken(shareTokRaw, model.ScopeRead); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("AuthenticateToken(erased) = %v, want ErrUnauthorized", err)
	}
	if _, _, err := svc.AuthenticateSession(sessRaw); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("AuthenticateSession(erased) = %v, want ErrUnauthorized", err)
	}
	if _, ok := st.GetSession(sessHash, now.Unix()); ok {
		t.Fatal("st.GetSession succeeded for erased user")
	}
	if _, _, err := svc.CreateSession(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateSession(erased) = %v, want ErrNotFound", err)
	}
	if _, err := svc.LoginLocal("alice@example.com", "password1234", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("LoginLocal(erased email) = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.LoginLocal("alice-renamed", "password1234", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("LoginLocal(erased handle) = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.GetBookDetail(alice.ID, work.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBookDetail(erased) = %v, want ErrNotFound", err)
	}
	var buf bytes.Buffer
	if err := svc.ExportJSON(alice.ID, &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ExportJSON(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.ExportCSV(alice.ID, &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ExportCSV(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.ExportReadsCSV(alice.ID, &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ExportReadsCSV(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.ExportNotesCSV(alice.ID, &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ExportNotesCSV(erased) = %v, want ErrNotFound", err)
	}
	if _, err := svc.ListShareLinks(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListShareLinks(erased) = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{Kind: model.ShareKindFavorites}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateShareLink(erased) = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.RegenerateShareLink(alice.ID, linkView.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RegenerateShareLink(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.RevokeShareLink(alice.ID, linkView.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RevokeShareLink(erased) = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.CreateAccessToken(alice.ID, "post-erase", model.ScopeRead); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateAccessToken(erased) = %v, want ErrNotFound", err)
	}
	if _, err := svc.ListAccessTokens(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAccessTokens(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.LinkOAuthIdentity(alice.ID, OAuthProfile{Provider: "github", SubjectID: "gh-new"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LinkOAuthIdentity(erased) = %v, want ErrNotFound", err)
	}
	if err := svc.ReverifyPassword(alice.ID, "password1234"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReverifyPassword(erased) = %v, want ErrNotFound", err)
	}
	if got := svc.UserImportJobIDs(alice.ID); got != nil {
		t.Fatalf("UserImportJobIDs(erased) = %v, want nil", got)
	}
	if _, ok := svc.ResolveShareLink(shareRaw); ok {
		t.Fatal("ResolveShareLink succeeded for erased user")
	}
	if _, _, err := svc.BuildShareProjection(target); !errors.Is(err, ErrNotFound) {
		t.Fatalf("BuildShareProjection(erased) = %v, want ErrNotFound", err)
	}
	// Attempting EnableTOTP on erased user must fail and NOT re-insert totpSteps.
	*now = now.Add(time.Minute)
	if err := svc.EnableTOTP(alice.ID, totpSecret, TOTPCode(totpSecret, *now)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("EnableTOTP(erased) = %v, want ErrNotFound", err)
	}
	svc.totpMu.Lock()
	_, reinserted := svc.totpSteps[alice.ID]
	svc.totpMu.Unlock()
	if reinserted {
		t.Fatal("EnableTOTP reinserted totpSteps for erased user")
	}
}

func TestPhase4EraseAccountBarrierFailureStillCleansUp(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	svc := New(st, Options{
		Now:              func() time.Time { return now },
		PBKDF2Iterations: 1000,
	})
	alice, err := svc.RegisterLocal(RegisterInput{
		Handle:      "alice",
		DisplayName: "Alice Reader",
		Email:       "alice@example.com",
		Password:    "password1234",
	})
	if err != nil {
		t.Fatalf("RegisterLocal: %v", err)
	}
	totpSecret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	if err := svc.EnableTOTP(alice.ID, totpSecret, TOTPCode(totpSecret, now)); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	svc.totpMu.Lock()
	_, hadStep := svc.totpSteps[alice.ID]
	svc.totpMu.Unlock()
	if !hadStep {
		t.Fatal("expected totpSteps entry after EnableTOTP")
	}
	rev0 := svc.HandleRevision()

	// Force syncErasureBarrier to fail after opEraseUser commits and tombstones alice.
	blocker := filepath.Join(dir, "erasure.barrier.tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatalf("Mkdir blocker: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(blocker) })

	err = svc.EraseAccount(alice.ID)
	if err == nil {
		t.Fatal("EraseAccount succeeded despite blocked erasure.barrier.tmp")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("erase account %d:", alice.ID)) {
		t.Fatalf("expected wrapped erase account error, got: %v", err)
	}
	if u, ok := st.GetUser(alice.ID); !ok || !u.Erased {
		t.Fatalf("expected erased tombstone, got ok=%v erased=%v", ok, u.Erased)
	}
	svc.totpMu.Lock()
	_, stillHasStep := svc.totpSteps[alice.ID]
	svc.totpMu.Unlock()
	if stillHasStep {
		t.Fatal("totpSteps[alice.ID] was not purged after barrier sync failure")
	}
	if got := svc.HandleRevision(); got != rev0+1 {
		t.Fatalf("HandleRevision = %d, want %d", got, rev0+1)
	}
	if _, err := svc.user(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("svc.user(erased) = %v, want ErrNotFound", err)
	}
}

func TestPhase4EraseAccountConcurrentRaces(t *testing.T) {
	_, svc, _, alice := newPhase4Env(t)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := range 20 {
			_, _, _ = svc.CreateAccessToken(alice.ID, fmt.Sprintf("tok-%d", i), model.ScopeRead|model.ScopeShare)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			_, _, _ = svc.CreateShareLink(alice.ID, CreateShareLinkInput{
				Kind: model.ShareKindWrapYear, Year: uint16(2000 + i),
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			_ = svc.LinkOAuthIdentity(alice.ID, OAuthProfile{
				Provider: "github", SubjectID: fmt.Sprintf("sub-%d", i),
			})
		}
	}()
	go func() {
		defer wg.Done()
		if err := svc.EraseAccount(alice.ID); err != nil {
			t.Errorf("EraseAccount: %v", err)
		}
	}()
	wg.Wait()

	if _, err := svc.user(alice.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("user still live after concurrent erase: %v", err)
	}
	if links := svc.st.ListShareLinks(alice.ID, svc.now().Unix()); len(links) != 0 {
		t.Fatalf("expected 0 share links after erase, got %d", len(links))
	}
	if ids := svc.st.ListAuthIdentities(alice.ID); len(ids) != 0 {
		t.Fatalf("expected 0 auth identities after erase, got %d", len(ids))
	}
}

func TestPhase4ShareLinksCRUDTokenValidationAndZeroHydration(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	svc := New(st, Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})

	alice, err := svc.RegisterLocal(RegisterInput{Handle: "alice", Email: "alice@example.com", Password: "password1234"})
	if err != nil {
		t.Fatalf("RegisterLocal alice: %v", err)
	}
	bob, err := svc.RegisterLocal(RegisterInput{Handle: "bob", Email: "bob@example.com", Password: "password1234"})
	if err != nil {
		t.Fatalf("RegisterLocal bob: %v", err)
	}

	// Strict 22-char base64url validation.
	validTok, validHash, err := generateShareToken()
	if err != nil {
		t.Fatalf("generateShareToken: %v", err)
	}
	if len(validTok) != 22 {
		t.Fatalf("token length = %d, want 22", len(validTok))
	}
	gotHash, ok := DecodeShareToken(validTok)
	if !ok || gotHash != validHash {
		t.Fatalf("DecodeShareToken valid failed: ok=%v", ok)
	}

	// Non-canonical trailing bits: 16 bytes = 128 bits, 22 chars = 132 bits; low 4 bits of char 21 must be 0.
	// Encode 16 zero bytes -> "AAAAAAAAAAAAAAAAAAAAAA" (char 21 = 'A', value 0).
	// Changing char 21 to 'B' (value 1) has non-zero unused trailing bits!
	nonCanonical := "AAAAAAAAAAAAAAAAAAAAAB"
	if _, ok := DecodeShareToken(nonCanonical); ok {
		t.Fatalf("DecodeShareToken accepted non-canonical trailing bits %q", nonCanonical)
	}
	for _, bad := range []string{
		"",
		"short",
		validTok + "A",
		validTok[:21],
		validTok[:20] + "==",
		strings.Repeat("+", 22),
		strings.Repeat("/", 22),
		validTok[:21] + "\n",
		" " + validTok[:21],
	} {
		if _, ok := DecodeShareToken(bad); ok {
			t.Fatalf("DecodeShareToken accepted invalid token %q", bad)
		}
	}

	// Invalid CreateShareLink inputs.
	badInputs := []CreateShareLinkInput{
		{Kind: 0},
		{Kind: model.ShareKind(99)},
		{Kind: model.ShareKindWrapYear, Year: 0},
		{Kind: model.ShareKindWrapYear, Year: 10000},
		{Kind: model.ShareKindWrapYear, Year: 2025, Month: 1},
		{Kind: model.ShareKindWrapMonth, Year: 2025, Month: 0},
		{Kind: model.ShareKindWrapMonth, Year: 2025, Month: 13},
		{Kind: model.ShareKindFavorites, Year: 2025},
		{Kind: model.ShareKindFavorites, Month: 3},
		{Kind: model.ShareKindFavorites, Title: strings.Repeat("x", model.MaxShareTitleBytes+1)},
		{Kind: model.ShareKindFavorites, Title: "bad\ntitle"},
		{Kind: model.ShareKindFavorites, ExpiresAt: -1},
		{Kind: model.ShareKindFavorites, ExpiresAt: now.Unix()},
	}
	for i, in := range badInputs {
		if _, _, err := svc.CreateShareLink(alice.ID, in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad input %d (%+v): err = %v, want ErrInvalid", i, in, err)
		}
	}

	// Create link, verify ShareLinkView strips TokenHash & UserID.
	v1, raw1, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind:       model.ShareKindWrapYear,
		Year:       2025,
		Title:      "My 2025 Wrap",
		ShowHandle: false,
	})
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if v1.ID == 0 || v1.Rev != 1 || v1.ShowHandle {
		t.Fatalf("unexpected ShareLinkView: %+v", v1)
	}
	viewJSON, err := json.Marshal(v1)
	if err != nil {
		t.Fatalf("json.Marshal(ShareLinkView): %v", err)
	}
	if strings.Contains(strings.ToLower(string(viewJSON)), "token") || strings.Contains(string(viewJSON), raw1) {
		t.Fatalf("ShareLinkView leaked token data: %s", string(viewJSON))
	}

	// Resolve with ShowHandle=false omits OwnerHandle.
	t1, ok := svc.ResolveShareLink(raw1)
	if !ok || t1.OwnerHandle != "" || t1.UserID != alice.ID || t1.Link.Rev != 1 {
		t.Fatalf("ResolveShareLink(raw1) = (%+v, %v)", t1, ok)
	}

	// Regenerate rejects id==0 and cross-user; rotates token & bumps Rev.
	if _, _, err := svc.RegenerateShareLink(alice.ID, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("RegenerateShareLink(id=0) = %v, want ErrInvalid", err)
	}
	if _, _, err := svc.RegenerateShareLink(bob.ID, v1.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RegenerateShareLink(cross-user) = %v, want ErrForbidden", err)
	}
	v1Regen, raw1New, err := svc.RegenerateShareLink(alice.ID, v1.ID)
	if err != nil {
		t.Fatalf("RegenerateShareLink: %v", err)
	}
	if v1Regen.ID != v1.ID || v1Regen.Rev != 2 || raw1New == raw1 {
		t.Fatalf("RegenerateShareLink result = %+v (same raw=%v)", v1Regen, raw1New == raw1)
	}
	if _, ok := svc.ResolveShareLink(raw1); ok {
		t.Fatal("old share token still resolved after regeneration")
	}
	if t1New, ok := svc.ResolveShareLink(raw1New); !ok || t1New.Link.Rev != 2 {
		t.Fatalf("new share token resolve = (%+v, %v)", t1New, ok)
	}

	// Revoke rejects id==0 and cross-user.
	if err := svc.RevokeShareLink(alice.ID, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("RevokeShareLink(id=0) = %v, want ErrInvalid", err)
	}
	if err := svc.RevokeShareLink(bob.ID, v1.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RevokeShareLink(cross-user) = %v, want ErrForbidden", err)
	}

	// Expiry link.
	vExp, rawExp, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind:       model.ShareKindWrapMonth,
		Year:       2025,
		Month:      12,
		ShowHandle: true,
		ExpiresAt:  now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("CreateShareLink expiring: %v", err)
	}
	if tExp, ok := svc.ResolveShareLink(rawExp); !ok || tExp.OwnerHandle != "alice" {
		t.Fatalf("ResolveShareLink expiring before TTL = (%+v, %v)", tExp, ok)
	}

	// Revoke v1, keep vExp, then test quota (MaxUserShareLinks = 16).
	if err := svc.RevokeShareLink(alice.ID, v1.ID); err != nil {
		t.Fatalf("RevokeShareLink: %v", err)
	}
	if _, ok := svc.ResolveShareLink(raw1New); ok {
		t.Fatal("revoked share token still resolved")
	}
	for i := 1; i < model.MaxUserShareLinks; i++ {
		if _, _, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
			Kind: model.ShareKindWrapYear, Year: uint16(2000 + i),
		}); err != nil {
			t.Fatalf("CreateShareLink #%d: %v", i+1, err)
		}
	}
	if _, _, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind: model.ShareKindFavorites,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("17th CreateShareLink = %v, want ErrConflict", err)
	}

	// Advance past expiry: vExp expires, freeing 1 slot!
	now = now.Add(2 * time.Hour)
	if _, ok := svc.ResolveShareLink(rawExp); ok {
		t.Fatal("expired share token resolved after expiry")
	}
	listAfterExp, err := svc.ListShareLinks(alice.ID)
	if err != nil {
		t.Fatalf("ListShareLinks: %v", err)
	}
	for _, item := range listAfterExp {
		if item.ID == vExp.ID {
			t.Fatal("expired link still present in ListShareLinks")
		}
	}
	activeView, activeRaw, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind: model.ShareKindFavorites, ShowHandle: true,
	})
	if err != nil {
		t.Fatalf("CreateShareLink after expiry freed slot: %v", err)
	}

	// Compact and reopen store so all users start cold (0 resident, 0 hydrations).
	if err := st.CompactForce(); err != nil {
		t.Fatalf("CompactForce: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := store.Open(dir, store.Options{DisableSync: true})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	svc2 := New(st2, Options{Now: func() time.Time { return now }, PBKDF2Iterations: 1000})

	beforeStats := st2.Stats()
	if beforeStats.ResidentUsers != 0 || beforeStats.HydrationsTotal != 0 {
		t.Fatalf("expected cold store after reopen, got resident=%d hydrations=%d", beforeStats.ResidentUsers, beforeStats.HydrationsTotal)
	}

	// Invalid, malformed, expired, revoked, AND valid ResolveShareLink must perform ZERO PZU1 hydrations!
	unknownTok, _, _ := generateShareToken()
	if _, ok := svc2.ResolveShareLink("not-a-valid-token"); ok {
		t.Fatal("malformed token resolved")
	}
	if _, ok := svc2.ResolveShareLink(unknownTok); ok {
		t.Fatal("unknown token resolved")
	}
	if _, ok := svc2.ResolveShareLink(rawExp); ok {
		t.Fatal("expired token resolved")
	}
	if _, ok := svc2.ResolveShareLink(raw1New); ok {
		t.Fatal("revoked token resolved")
	}
	resolved, ok := svc2.ResolveShareLink(activeRaw)
	if !ok || resolved.Link.ID != activeView.ID || resolved.OwnerHandle != "alice" {
		t.Fatalf("active token resolve after reopen = (%+v, %v)", resolved, ok)
	}
	afterStats := st2.Stats()
	if afterStats.HydrationsTotal != 0 || afterStats.ResidentUsers != 0 {
		t.Fatalf("ResolveShareLink hydrated PZU1: resident=%d hydrations=%d", afterStats.ResidentUsers, afterStats.HydrationsTotal)
	}
}

func TestPhase4BuildShareProjectionAllowlistAndDeterminism(t *testing.T) {
	st, svc, now, alice := newPhase4Env(t)
	_ = now

	const (
		secretReview     = "SECRET_REVIEW_LEAK_MARKER"
		secretPrivate    = "SECRET_PRIVATE_NOTE_MARKER"
		secretCW         = "SECRET_CW_MARKER"
		secretDNF        = "SECRET_DNF_REASON_MARKER"
		secretReflection = "SECRET_REFLECTION_MARKER"
		secretNote       = "SECRET_PROGRESS_NOTE_MARKER"
		secretLocation   = "SECRET_LOCATION_MARKER"
	)

	coverA := sha256.Sum256([]byte("cover-a"))
	coverB := sha256.Sum256([]byte("cover-b"))
	coverC := sha256.Sum256([]byte("cover-c"))

	// Create 50 works to verify wrap HTML cap (48) and card cap (4), plus 30 favorites to verify favorites HTML cap (24) and card cap (4).
	works := make([]model.Work, 0, 52)
	eds := make([]model.Edition, 0, 52)
	for i := range 52 {
		year := int16(1950 + i)
		if i == 0 {
			year = 1890 // 19th century
		}
		if i == 1 {
			year = 2020 // 21st century
		}
		w, err := st.PutWork(model.Work{
			Key:         fmt.Sprintf("w-%d", i),
			Title:       fmt.Sprintf("Book %02d", i),
			Authors:     []string{fmt.Sprintf("Author %02d", i)},
			Year:        year,
			MedianPages: 200 + uint32(i)*5,
		})
		if err != nil {
			t.Fatalf("PutWork %d: %v", i, err)
		}
		var cov [32]byte
		switch i {
		case 0:
			cov = coverA
		case 1:
			cov = coverB
		case 2:
			cov = coverC
		}
		e, err := st.PutEdition(model.Edition{
			WorkID:      w.ID,
			Format:      model.FormatPrint,
			PageCount:   w.MedianPages,
			CoverSHA256: cov,
		})
		if err != nil {
			t.Fatalf("PutEdition %d: %v", i, err)
		}
		works = append(works, w)
		eds = append(eds, e)
	}

	// Finish 50 books in 2025 (first 3 in Jan 2025, rest spread across 2025).
	refl := secretReflection
	for i := range 50 {
		month := uint32(1)
		day := uint32(i + 1)
		if i >= 3 {
			month = uint32(2 + (i-3)%10)
			day = uint32(1 + (i-3)%20)
		}
		endDate := model.Date(2025*10000 + month*100 + day)
		if _, err := svc.AddBook(alice.ID, AddBookInput{WorkID: works[i].ID, EditionID: eds[i].ID, Status: model.StatusTBR}); err != nil {
			t.Fatalf("AddBook %d: %v", i, err)
		}
		rating := model.Rating(16) // 4.0
		if i == 0 {
			rating = 20 // 5.0
		}
		if _, _, err := svc.FinishBook(alice.ID, works[i].ID, FinishBookInput{
			StartedDate: endDate,
			EndedDate:   endDate,
			Rating:      &rating,
			Reflection:  &refl,
		}); err != nil {
			t.Fatalf("FinishBook %d: %v", i, err)
		}
	}

	// Attach all sensitive private fields to book 0.
	if _, err := svc.RateAndReview(alice.ID, works[0].ID, RateReviewInput{
		Rating:             20,
		ReviewText:         secretReview,
		PrivateNotes:       secretPrivate,
		ContentWarningNote: secretCW,
	}); err != nil {
		t.Fatalf("RateAndReview: %v", err)
	}
	if _, err := svc.AddNote(alice.ID, AddNoteInput{
		WorkID:   works[0].ID,
		Kind:     model.NoteThought,
		Location: secretLocation,
		Text:     secretNote,
	}); err != nil {
		t.Fatalf("AddNote: %v", err)
	}

	// Book 50: DNF in Jan 2025 with secret DNF reason.
	if _, err := svc.AddBook(alice.ID, AddBookInput{WorkID: works[50].ID, EditionID: eds[50].ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook DNF: %v", err)
	}
	if _, _, err := svc.MarkDNF(alice.ID, works[50].ID, MarkDNFInput{
		EndedDate:  20250115,
		DNFKind:    model.DNFHard,
		DNFPercent: 30,
		DNFReason:  secretDNF,
	}); err != nil {
		t.Fatalf("MarkDNF: %v", err)
	}

	// Book 51: soft-deleted finished book (must NOT appear in share projections).
	if _, err := svc.AddBook(alice.ID, AddBookInput{WorkID: works[51].ID, EditionID: eds[51].ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook removed: %v", err)
	}
	r20 := model.Rating(20)
	if _, _, err := svc.FinishBook(alice.ID, works[51].ID, FinishBookInput{StartedDate: 20250120, EndedDate: 20250120, Rating: &r20}); err != nil {
		t.Fatalf("FinishBook removed: %v", err)
	}
	if err := svc.RemoveBook(alice.ID, works[51].ID, false); err != nil {
		t.Fatalf("RemoveBook: %v", err)
	}

	// Set pinned FavoriteRank 1..2 and 26 hearted unranked favorites (total 28).
	if _, err := svc.SetFavorite(alice.ID, works[2].ID, true, 1); err != nil {
		t.Fatalf("SetFavorite rank 1: %v", err)
	}
	if _, err := svc.SetFavorite(alice.ID, works[0].ID, true, 2); err != nil {
		t.Fatalf("SetFavorite rank 2: %v", err)
	}
	for i := 3; i < 29; i++ {
		if _, err := svc.SetFavorite(alice.ID, works[i].ID, true, 0); err != nil {
			t.Fatalf("SetFavorite %d: %v", i, err)
		}
	}

	// Capture expected libraryVersion from ViewLibrary.
	var wantVer uint64
	if err := st.ViewLibrary(alice.ID, func(v store.LibraryView) error {
		wantVer = v.Version()
		return nil
	}); err != nil {
		t.Fatalf("ViewLibrary: %v", err)
	}

	checkNoSecretLeak := func(name string, proj ShareProjection) {
		t.Helper()
		raw, err := json.Marshal(proj)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		s := string(raw)
		for _, forbidden := range []string{
			"alice@example.com",
			secretReview,
			secretPrivate,
			secretCW,
			secretDNF,
			secretReflection,
			secretNote,
			secretLocation,
		} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("%s leaked forbidden data %q in JSON: %s", name, forbidden, s)
			}
		}
	}

	// 1. WrapYear (ShowHandle=false).
	_, rawYear, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind: model.ShareKindWrapYear, Year: 2025, Title: "2025 Reading", ShowHandle: false,
	})
	if err != nil {
		t.Fatalf("CreateShareLink WrapYear: %v", err)
	}
	targetYear, ok := svc.ResolveShareLink(rawYear)
	if !ok {
		t.Fatal("ResolveShareLink WrapYear failed")
	}
	projYear, libVer, err := svc.BuildShareProjection(targetYear)
	if err != nil {
		t.Fatalf("BuildShareProjection WrapYear: %v", err)
	}
	if libVer != wantVer {
		t.Fatalf("WrapYear libraryVersion = %d, want %d", libVer, wantVer)
	}
	if projYear.OwnerHandle != "" {
		t.Fatalf("WrapYear ShowHandle=false leaked OwnerHandle %q", projYear.OwnerHandle)
	}
	if projYear.BooksFinished != 50 || projYear.TotalBooks != 50 {
		t.Fatalf("WrapYear finished=%d total=%d, want 50/50", projYear.BooksFinished, projYear.TotalBooks)
	}
	if len(projYear.Books) != MaxShareWrapBooks {
		t.Fatalf("WrapYear Books len = %d, want %d", len(projYear.Books), MaxShareWrapBooks)
	}
	if len(projYear.CardBooks) != MaxShareCardCoverBooks {
		t.Fatalf("WrapYear CardBooks len = %d, want %d", len(projYear.CardBooks), MaxShareCardCoverBooks)
	}
	// First 3 card covers must be the 3 works with cached covers, with book 0 (5.0 rating) first!
	if projYear.CardBooks[0].WorkID != works[0].ID {
		t.Fatalf("WrapYear CardBooks[0].WorkID = %d, want %d (highest-rated with cover)", projYear.CardBooks[0].WorkID, works[0].ID)
	}
	if len(projYear.PubCenturies) != 3 {
		t.Fatalf("WrapYear PubCenturies = %+v, want 3 centuries (19th, 20th, 21st)", projYear.PubCenturies)
	}
	checkNoSecretLeak("WrapYear", projYear)

	// 2. WrapMonth (Jan 2025, ShowHandle=true).
	_, rawMonth, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind: model.ShareKindWrapMonth, Year: 2025, Month: 1, ShowHandle: true,
	})
	if err != nil {
		t.Fatalf("CreateShareLink WrapMonth: %v", err)
	}
	targetMonth, ok := svc.ResolveShareLink(rawMonth)
	if !ok {
		t.Fatal("ResolveShareLink WrapMonth failed")
	}
	projMonth, _, err := svc.BuildShareProjection(targetMonth)
	if err != nil {
		t.Fatalf("BuildShareProjection WrapMonth: %v", err)
	}
	if projMonth.OwnerHandle != "alice" {
		t.Fatalf("WrapMonth OwnerHandle = %q, want alice", projMonth.OwnerHandle)
	}
	if projMonth.BooksFinished != 3 || len(projMonth.Books) != 3 || len(projMonth.CardBooks) != 3 {
		t.Fatalf("WrapMonth finished=%d books=%d card=%d, want 3/3/3", projMonth.BooksFinished, len(projMonth.Books), len(projMonth.CardBooks))
	}
	checkNoSecretLeak("WrapMonth", projMonth)

	// 3. Favorites: FavoriteRank 1..2 first, then fallback to hearted favorites up to 24 HTML / 4 Card.
	_, rawFav, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind: model.ShareKindFavorites, Title: "All-Time Favs", ShowHandle: true,
	})
	if err != nil {
		t.Fatalf("CreateShareLink Favorites: %v", err)
	}
	targetFav, ok := svc.ResolveShareLink(rawFav)
	if !ok {
		t.Fatal("ResolveShareLink Favorites failed")
	}
	projFav, _, err := svc.BuildShareProjection(targetFav)
	if err != nil {
		t.Fatalf("BuildShareProjection Favorites: %v", err)
	}
	if projFav.TotalBooks != 28 || len(projFav.Books) != MaxShareFavoriteBooks || len(projFav.CardBooks) != MaxShareCardCoverBooks {
		t.Fatalf("Favorites total=%d books=%d card=%d, want 28/%d/%d", projFav.TotalBooks, len(projFav.Books), len(projFav.CardBooks), MaxShareFavoriteBooks, MaxShareCardCoverBooks)
	}
	if projFav.CardBooks[0].WorkID != works[2].ID || projFav.CardBooks[0].FavoriteRank != 1 {
		t.Fatalf("Favorites CardBooks[0] = %+v, want work %d rank 1", projFav.CardBooks[0], works[2].ID)
	}
	if projFav.CardBooks[1].WorkID != works[0].ID || projFav.CardBooks[1].FavoriteRank != 2 {
		t.Fatalf("Favorites CardBooks[1] = %+v, want work %d rank 2", projFav.CardBooks[1], works[0].ID)
	}
	if projFav.CardBooks[2].FavoriteRank != 0 || projFav.CardBooks[3].FavoriteRank != 0 {
		t.Fatalf("Favorites CardBooks[2..3] should fall back to hearted favorites: %+v", projFav.CardBooks[2:])
	}
	checkNoSecretLeak("Favorites", projFav)

	// Mutating library bumps libraryVersion observed by BuildShareProjection.
	if _, err := svc.SetFavorite(alice.ID, works[1].ID, true, 3); err != nil {
		t.Fatalf("SetFavorite rank 3: %v", err)
	}
	_, libVer2, err := svc.BuildShareProjection(targetFav)
	if err != nil {
		t.Fatalf("BuildShareProjection after mutation: %v", err)
	}
	if libVer2 <= libVer {
		t.Fatalf("libraryVersion did not advance: %d <= %d", libVer2, libVer)
	}
}

func TestPhase4ExportJSONPortabilityAndAllowlist(t *testing.T) {
	st, svc, now, alice := newPhase4Env(t)

	// Mark email verified and enable TOTP.
	uFull, ok := st.GetUser(alice.ID)
	if !ok {
		t.Fatal("GetUser failed")
	}
	uFull.EmailVerified = true
	if _, err := st.UpdateUser(uFull); err != nil {
		t.Fatalf("UpdateUser EmailVerified: %v", err)
	}
	totpSecret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	if err := svc.EnableTOTP(alice.ID, totpSecret, TOTPCode(totpSecret, *now)); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	uFull, _ = st.GetUser(alice.ID)

	// Link OAuth identity with a secret subject ID.
	const secretOAuthSub = "oauth-subject-secret-99999"
	if err := svc.LinkOAuthIdentity(alice.ID, OAuthProfile{
		Provider: "github", SubjectID: secretOAuthSub, Email: "alice-gh@example.com",
	}); err != nil {
		t.Fatalf("LinkOAuthIdentity: %v", err)
	}

	// Create active token, revoked token, and scrubbed token.
	activeTokRaw, activeTok, err := svc.CreateAccessToken(alice.ID, "mcp-share", model.ScopeRead|model.ScopeShare)
	if err != nil {
		t.Fatalf("CreateAccessToken active: %v", err)
	}
	revokedTokRaw, revokedTok, err := svc.CreateAccessToken(alice.ID, "old-cli", model.ScopeWrite)
	if err != nil {
		t.Fatalf("CreateAccessToken revoked: %v", err)
	}
	if err := svc.RevokeAccessToken(alice.ID, revokedTok.ID); err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}
	scrubbedTokRaw, scrubbedTok, err := svc.CreateAccessToken(alice.ID, "to-scrub", model.ScopeRead)
	if err != nil {
		t.Fatalf("CreateAccessToken scrubbed: %v", err)
	}
	if err := st.ScrubAccessToken(alice.ID, scrubbedTok.ID, now.Unix()); err != nil {
		t.Fatalf("ScrubAccessToken: %v", err)
	}

	// Create share link.
	shareView, shareRaw, err := svc.CreateShareLink(alice.ID, CreateShareLinkInput{
		Kind:       model.ShareKindWrapYear,
		Year:       2025,
		Title:      "2025 Highlights",
		ShowHandle: true,
		ExpiresAt:  now.Add(24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	shareTarget, _ := svc.ResolveShareLink(shareRaw)

	// Create import job with internal server path/error and raw CSV JSON row.
	const (
		secretImportErr = "/var/lib/hashbooks/imports/job-1.csv: internal decode failure"
		secretRawCSV    = `{"Title":"Secret","PrivateCol":"SECRET_RAW_CSV_PAYLOAD"}`
	)
	job, err := st.PutImportJob(alice.ID, model.ImportJob{
		UserID:          alice.ID,
		Source:          model.ImportStoryGraphCSV,
		Status:          model.ImportFailed,
		TotalRows:       10,
		MatchedRows:     7,
		NeedsReviewRows: 2,
		SkippedRows:     1,
		ErrorText:       secretImportErr,
		CreatedAt:       now.Unix() - 100,
		CompletedAt:     now.Unix() - 10,
	})
	if err != nil {
		t.Fatalf("PutImportJob: %v", err)
	}
	if err := st.PutImportRow(alice.ID, model.ImportRow{
		JobID:    job.ID,
		RowIndex: 0,
		UserID:   alice.ID,
		Status:   model.ImportRowUnmatched,
		RawTitle: "Secret",
		RawJSON:  secretRawCSV,
	}); err != nil {
		t.Fatalf("PutImportRow: %v", err)
	}

	var buf bytes.Buffer
	if err := svc.ExportJSONWithOptions(alice.ID, &buf, ExportJSONOptions{IncludeRemoved: true}); err != nil {
		t.Fatalf("ExportJSONWithOptions: %v", err)
	}
	rawJSON := buf.String()

	var parsed struct {
		User struct {
			Key           string `json:"key"`
			Handle        string `json:"handle"`
			EmailVerified bool   `json:"email_verified"`
			HasPassword   bool   `json:"has_password"`
			TOTPEnabled   bool   `json:"totp_enabled"`
		} `json:"user"`
		AuthIdentities []map[string]any `json:"auth_identities"`
		AccessTokens   []struct {
			ID         uint32   `json:"id"`
			Label      string   `json:"label"`
			Scopes     []string `json:"scopes"`
			CreatedAt  int64    `json:"created_at"`
			LastUsedAt int64    `json:"last_used_at"`
			RevokedAt  int64    `json:"revoked_at"`
		} `json:"access_tokens"`
		ShareLinks []struct {
			ID         uint32 `json:"id"`
			Kind       string `json:"kind"`
			Year       uint16 `json:"year"`
			Title      string `json:"title"`
			ShowHandle bool   `json:"show_handle"`
			CreatedAt  int64  `json:"created_at"`
			ExpiresAt  int64  `json:"expires_at"`
		} `json:"share_links"`
		ImportJobs []struct {
			ID              uint32 `json:"id"`
			Source          string `json:"source"`
			Status          string `json:"status"`
			TotalRows       uint32 `json:"total_rows"`
			MatchedRows     uint32 `json:"matched_rows"`
			NeedsReviewRows uint32 `json:"needs_review_rows"`
			SkippedRows     uint32 `json:"skipped_rows"`
			CreatedAt       int64  `json:"created_at"`
			CompletedAt     int64  `json:"completed_at"`
		} `json:"import_jobs"`
	}
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal export: %v\n%s", err, rawJSON)
	}

	if !parsed.User.EmailVerified || !parsed.User.HasPassword || !parsed.User.TOTPEnabled {
		t.Fatalf("user flags = %+v, want all true", parsed.User)
	}
	if len(parsed.AuthIdentities) != 1 || parsed.AuthIdentities[0]["provider"] != "github" || parsed.AuthIdentities[0]["provider_email"] != "alice-gh@example.com" {
		t.Fatalf("auth_identities = %+v", parsed.AuthIdentities)
	}
	if _, leaked := parsed.AuthIdentities[0]["subject_id"]; leaked {
		t.Fatalf("auth_identities leaked subject_id: %+v", parsed.AuthIdentities[0])
	}
	if len(parsed.AccessTokens) != 2 {
		t.Fatalf("access_tokens len = %d, want 2 (scrubbed excluded)", len(parsed.AccessTokens))
	}
	if parsed.AccessTokens[0].ID != activeTok.ID || strings.Join(parsed.AccessTokens[0].Scopes, ",") != "read,share" || parsed.AccessTokens[0].RevokedAt != 0 {
		t.Fatalf("access_tokens[0] = %+v", parsed.AccessTokens[0])
	}
	if parsed.AccessTokens[1].ID != revokedTok.ID || strings.Join(parsed.AccessTokens[1].Scopes, ",") != "write" || parsed.AccessTokens[1].RevokedAt == 0 {
		t.Fatalf("access_tokens[1] = %+v", parsed.AccessTokens[1])
	}
	if len(parsed.ShareLinks) != 1 || parsed.ShareLinks[0].ID != shareView.ID || parsed.ShareLinks[0].Kind != "wrap_year" || parsed.ShareLinks[0].Year != 2025 || !parsed.ShareLinks[0].ShowHandle {
		t.Fatalf("share_links = %+v", parsed.ShareLinks)
	}
	if len(parsed.ImportJobs) != 1 || parsed.ImportJobs[0].ID != job.ID || parsed.ImportJobs[0].Source != "storygraph_csv" ||
		parsed.ImportJobs[0].Status != "failed" || parsed.ImportJobs[0].TotalRows != 10 || parsed.ImportJobs[0].MatchedRows != 7 ||
		parsed.ImportJobs[0].NeedsReviewRows != 2 || parsed.ImportJobs[0].SkippedRows != 1 {
		t.Fatalf("import_jobs = %+v", parsed.ImportJobs)
	}

	// Assert ZERO secrets, hashes, raw tokens, OAuth subjects, raw CSV JSON, paths, or error strings appear anywhere in the export.
	forbiddenSubstrings := []string{
		"password_hash",
		"totp_secret",
		"token_hash",
		"error_text",
		"raw_json",
		base64.StdEncoding.EncodeToString(uFull.PasswordHash),
		base64.StdEncoding.EncodeToString(uFull.TOTPSecretEnc),
		base64.StdEncoding.EncodeToString(activeTok.TokenHash[:]),
		hex.EncodeToString(activeTok.TokenHash[:]),
		base64.StdEncoding.EncodeToString(shareTarget.TokenHash[:]),
		hex.EncodeToString(shareTarget.TokenHash[:]),
		activeTokRaw,
		revokedTokRaw,
		scrubbedTokRaw,
		shareRaw,
		secretOAuthSub,
		secretImportErr,
		"/var/lib/hashbooks",
		"SECRET_RAW_CSV_PAYLOAD",
	}
	for _, forbidden := range forbiddenSubstrings {
		if forbidden != "" && strings.Contains(rawJSON, forbidden) {
			t.Fatalf("ExportJSON leaked forbidden string %q", forbidden)
		}
	}
}

func TestPhase4SafeCSVCellHardening(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"plain", "plain"},
		{"  plain", "  plain"},
		{"normal\nline2", "normal\nline2"},
		{"=1+1", "'=1+1"},
		{"+1", "'+1"},
		{"-1", "'-1"},
		{"@SUM(A1)", "'@SUM(A1)"},
		{"\n=cmd", "'\n=cmd"},
		{"  +1", "'  +1"},
		{"\t@SUM", "'\t@SUM"},
		{"\r\n-1", "'\r\n-1"},
		{" \t\r\n=cmd|' /C calc'!A0", "' \t\r\n=cmd|' /C calc'!A0"},
		{"   -100", "'   -100"},
		{"  @HYPERLINK", "'  @HYPERLINK"},
		{"\nplain", "'\nplain"},
		{"\v=1+1", "'\v=1+1"},
		{"\f+1", "'\f+1"},
		{"\u00a0=1+1", "'\u00a0=1+1"},
		{"\u3000-1", "'\u3000-1"},
		{"\ufeff=1+1", "'\ufeff=1+1"},
		{"\ufeff\u00a0 \v\f@SUM(A1)", "'\ufeff\u00a0 \v\f@SUM(A1)"},
		{"\u00a0plain", "\u00a0plain"},
		{"\ufeffplain", "\ufeffplain"},
	}
	for _, tc := range cases {
		if got := safeCSVCell(tc.in); got != tc.want {
			t.Fatalf("safeCSVCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// End-to-end verification across ExportCSV, ExportReadsCSV, and ExportNotesCSV.
	st, svc, _, alice := newPhase4Env(t)
	work, err := st.PutWork(model.Work{Key: "csv-w1", Title: "\n=cmd", Authors: []string{"  +1"}})
	if err != nil {
		t.Fatalf("PutWork: %v", err)
	}
	ed, err := st.PutEdition(model.Edition{WorkID: work.ID, Format: model.FormatPrint, PageCount: 100})
	if err != nil {
		t.Fatalf("PutEdition: %v", err)
	}
	if _, err := svc.AddBook(alice.ID, AddBookInput{WorkID: work.ID, EditionID: ed.ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook: %v", err)
	}
	if _, err := svc.RateAndReview(alice.ID, work.ID, RateReviewInput{
		ReviewText:   "\t@SUM",
		PrivateNotes: "\r\n-1",
	}); err != nil {
		t.Fatalf("RateAndReview: %v", err)
	}
	csvRefl := "\r\n-1"
	if _, _, err := svc.MarkDNF(alice.ID, work.ID, MarkDNFInput{
		EndedDate:  20250110,
		DNFKind:    model.DNFSoft,
		DNFReason:  "  +1",
		Reflection: &csvRefl,
	}); err != nil {
		t.Fatalf("MarkDNF: %v", err)
	}
	if _, err := svc.AddNote(alice.ID, AddNoteInput{
		WorkID:   work.ID,
		Kind:     model.NoteQuote,
		Location: "\t@SUM",
		Text:     "\n=cmd",
	}); err != nil {
		t.Fatalf("AddNote: %v", err)
	}

	var csvBuf bytes.Buffer
	if err := svc.ExportCSV(alice.ID, &csvBuf); err != nil {
		t.Fatalf("ExportCSV: %v", err)
	}
	if !strings.Contains(csvBuf.String(), "\"'\r\n-1\"") {
		t.Fatalf("ExportCSV raw bytes missing neutralized CRLF cell: %q", csvBuf.String())
	}
	rows, err := csv.NewReader(&csvBuf).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("ExportCSV rows=%d err=%v", len(rows), err)
	}
	// title(0), authors(1), review(11), private_notes(12), dnf_reason(22)
	// Note: encoding/csv.Reader normalizes embedded CRLF to LF inside quoted fields.
	if rows[1][0] != "'\n=cmd" || rows[1][1] != "'  +1" || rows[1][11] != "'\t@SUM" || rows[1][12] != "'\n-1" || rows[1][22] != "'  +1" {
		t.Fatalf("ExportCSV neutralization mismatch: %q", rows[1])
	}

	var readsBuf bytes.Buffer
	if err := svc.ExportReadsCSV(alice.ID, &readsBuf); err != nil {
		t.Fatalf("ExportReadsCSV: %v", err)
	}
	if !strings.Contains(readsBuf.String(), "\"'\r\n-1\"") {
		t.Fatalf("ExportReadsCSV raw bytes missing neutralized CRLF cell: %q", readsBuf.String())
	}
	rRows, err := csv.NewReader(&readsBuf).ReadAll()
	if err != nil || len(rRows) != 2 {
		t.Fatalf("ExportReadsCSV rows=%d err=%v", len(rRows), err)
	}
	// title(1), authors(2), dnf_reason(12), reflection(16)
	if rRows[1][1] != "'\n=cmd" || rRows[1][2] != "'  +1" || rRows[1][12] != "'  +1" || rRows[1][16] != "'\n-1" {
		t.Fatalf("ExportReadsCSV neutralization mismatch: %q", rRows[1])
	}

	var notesBuf bytes.Buffer
	if err := svc.ExportNotesCSV(alice.ID, &notesBuf); err != nil {
		t.Fatalf("ExportNotesCSV: %v", err)
	}
	nRows, err := csv.NewReader(&notesBuf).ReadAll()
	if err != nil || len(nRows) != 2 {
		t.Fatalf("ExportNotesCSV rows=%d err=%v", len(nRows), err)
	}
	// title(1), authors(2), location(9), text(10)
	// AddNote trims outer whitespace on location/text, leaving formula prefixes neutralized.
	if nRows[1][1] != "'\n=cmd" || nRows[1][2] != "'  +1" || nRows[1][9] != "'@SUM" || nRows[1][10] != "'=cmd" {
		t.Fatalf("ExportNotesCSV neutralization mismatch: %q", nRows[1])
	}
}
