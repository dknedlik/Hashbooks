package service_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

const password = "test password"

var testNow = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

type fixture struct {
	s            *service.Service
	st           *store.Store
	now          *time.Time
	alice, bob   model.User
	work         model.Work
	print, audio model.Edition
	sibling      model.Work
}

func must[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// check lets tests pass multi-valued calls directly.
func check[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		return must(t, value, err)
	}
}

func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	now := testNow
	st := check(store.Open(t.TempDir(), store.Options{}))(t)
	t.Cleanup(func() { wantErr(t, st.Close(), nil) })
	s := service.New(st, service.Options{Now: func() time.Time { return now }, PBKDF2Iterations: 2, SessionTTL: time.Hour})
	alice := check(s.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.com", Password: password}))(t)
	bob := check(s.RegisterLocal(service.RegisterInput{Handle: "bob", Email: "bob@example.com", Password: password}))(t)
	work := check(st.PutWork(model.Work{
		Key: "night", Title: "The Long Night", Authors: []string{"R. K. Starr"},
		MedianPages:    200,
		ReadingProfile: model.DemandDemanding | model.PacePropulsive | model.ContinuityCumulative,
		ToneMask:       model.ToneAtmospheric | model.ToneTense,
		GenreThemes:    model.GenreFiction | model.GenreMystery,
	}))(t)
	sibling := check(st.PutWork(model.Work{
		Key: "stars", Title: "Distant Stars", Authors: work.Authors,
		ReadingProfile: work.ReadingProfile,
		ToneMask:       model.ToneAtmospheric,
		GenreThemes:    model.GenreFiction | model.GenreMystery,
	}))(t)
	print := check(st.PutEdition(model.Edition{
		WorkID: work.ID, Title: "Night Illustrated", Format: model.FormatHardcover,
		ISBN13: "9781234567890",
	}))(t)
	audio := check(st.PutEdition(model.Edition{
		WorkID: work.ID, Format: model.FormatAudiobook, AudioSeconds: 3600, ASIN: "B012345678",
	}))(t)
	return fixture{s, st, &now, alice, bob, work, print, audio, sibling}
}

func TestPasswordHash(t *testing.T) {
	f := newFixture(t)
	a := check(f.s.HashPassword(password))(t)
	b := check(f.s.HashPassword(password))(t)
	if len(a) != 53 || a[0] != 1 || binary.BigEndian.Uint32(a[1:5]) != 2 || bytes.Equal(a[5:21], b[5:21]) {
		t.Fatalf("unexpected stored password format")
	}
	if !service.VerifyPassword(a, password) || service.VerifyPassword(a, "wrong password") {
		t.Fatal("password verification failed")
	}
	binary.BigEndian.PutUint32(a[1:5], ^uint32(0))
	if service.VerifyPassword(a, password) || service.VerifyPassword(a[:1], password) {
		t.Fatal("accepted invalid password hash")
	}
	for _, invalid := range []string{"short", strings.Repeat("x", 257)} {
		_, err := f.s.HashPassword(invalid)
		wantErr(t, err, service.ErrInvalid)
	}
}

func TestTOTP(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, v := range []struct {
		at   int64
		code string
	}{{59, "287082"}, {1111111109, "081804"}, {1234567890, "005924"}, {20000000000, "353130"}} {
		at := time.Unix(v.at, 0)
		if code := service.TOTPCode(secret, at); code != v.code ||
			func() bool { _, ok := service.VerifyTOTP(secret, code, at.Add(-30*time.Second)); return !ok }() ||
			func() bool { _, ok := service.VerifyTOTP(secret, code, at.Add(30*time.Second)); return !ok }() ||
			func() bool { _, ok := service.VerifyTOTP(secret, code, at.Add(60*time.Second)); return ok }() {
			t.Fatalf("unexpected TOTP for %d: %s", v.at, code)
		}
	}
	uri := check(url.Parse(service.TOTPProvisioningURI("Page Zero", "a/b@example.com", secret)))(t)
	if uri.Scheme != "otpauth" || uri.Host != "totp" || uri.Path != "/Page Zero:a/b@example.com" ||
		uri.Query().Get("issuer") != "Page Zero" || uri.Query().Get("secret") != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" {
		t.Fatalf("unexpected provisioning URI %s", uri)
	}
	generated := check(service.GenerateTOTPSecret())(t)
	if len(generated) != 20 {
		t.Fatal("invalid generated secret")
	}
}

func TestLocalAuthAndSessions(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.RegisterLocal(service.RegisterInput{Handle: "invalid/name", Email: "valid@example.com", Password: password})
	wantErr(t, err, service.ErrInvalid)
	_, err = f.s.RegisterLocal(service.RegisterInput{Handle: "ALICE", Email: "other@example.com", Password: password})
	wantErr(t, err, service.ErrConflict)
	if !strings.HasPrefix(f.alice.Key, "usr_") || len(f.alice.Key) != 36 || f.alice.PasswordHash != nil {
		t.Fatal("unsafe registration result")
	}
	secret := check(service.GenerateTOTPSecret())(t)
	code := service.TOTPCode(secret, *f.now)
	wantErr(t, f.s.EnableTOTP(f.alice.ID, secret, "invalid"), service.ErrUnauthorized)
	wantErr(t, f.s.EnableTOTP(f.alice.ID, secret, code), nil)
	_, err = f.s.LoginLocal("alice", "wrong password", code)
	wantErr(t, err, service.ErrUnauthorized)
	_, err = f.s.LoginLocal("alice", password, "")
	wantErr(t, err, service.ErrTOTPRequired)
	_, err = f.s.LoginLocal("alice", password, "abc123")
	wantErr(t, err, service.ErrUnauthorized)
	// Replaying the enrollment TOTP code in the same step must fail.
	_, err = f.s.LoginLocal("alice", password, code)
	wantErr(t, err, service.ErrUnauthorized)
	*f.now = f.now.Add(30 * time.Second)
	loginCode := service.TOTPCode(secret, *f.now)
	login := check(f.s.LoginLocal("ALICE@EXAMPLE.COM", password, loginCode))(t)
	// Replaying the login TOTP code in the same step must also fail.
	_, err = f.s.LoginLocal("alice", password, loginCode)
	wantErr(t, err, service.ErrUnauthorized)
	if login.User.ID != f.alice.ID || login.User.PasswordHash != nil || login.User.TOTPSecretEnc != nil ||
		login.Session.TokenHash != sha256.Sum256([]byte(login.SessionToken)) {
		t.Fatalf("unexpected login result: %v", login.User.ID)
	}
	csrf := service.SignCSRF(login.Session.CSRFSecret, "/books/add")
	if !service.VerifyCSRF(login.Session.CSRFSecret, "/books/add", csrf) ||
		service.VerifyCSRF(login.Session.CSRFSecret, "/logout", csrf) ||
		service.VerifyCSRF([32]byte{}, "/books/add", csrf) {
		t.Fatal("CSRF token failed action or session binding")
	}
	lsn := f.st.LSN()
	*f.now = f.now.Add(time.Minute)
	sess, user, err := f.s.AuthenticateSession(login.SessionToken)
	wantErr(t, err, nil)
	if user.ID != f.alice.ID || user.PasswordHash != nil || user.TOTPSecretEnc != nil ||
		sess.LastSeenAt != f.now.Unix() || f.st.LSN() != lsn {
		t.Fatal("incorrect session authentication or durable touch")
	}
	*f.now = f.now.Add(time.Hour)
	_, _, err = f.s.AuthenticateSession(login.SessionToken)
	wantErr(t, err, service.ErrUnauthorized)
	wantErr(t, f.s.DisableTOTP(f.alice.ID, "bad password"), service.ErrUnauthorized)
	wantErr(t, f.s.DisableTOTP(f.alice.ID, password), nil)
	login = check(f.s.LoginLocal("alice", password, ""))(t)
	wantErr(t, f.s.ChangePassword(f.alice.ID, password, "new password"), nil)
	_, _, err = f.s.AuthenticateSession(login.SessionToken)
	wantErr(t, err, service.ErrUnauthorized)
	_, err = f.s.LoginLocal("alice", password, "")
	wantErr(t, err, service.ErrUnauthorized)
	login = check(f.s.LoginLocal("alice", "new password", ""))(t)
	wantErr(t, f.s.Logout(login.SessionToken), nil)
	raw, _, err := f.s.CreateSession(f.alice.ID)
	wantErr(t, err, nil)
	wantErr(t, f.s.LogoutAll(f.alice.ID), nil)
	_, _, err = f.s.AuthenticateSession(raw)
	wantErr(t, err, service.ErrUnauthorized)
}

func TestOAuthLinkingAndProfile(t *testing.T) {
	f := newFixture(t)
	// Unverified local email (f.alice) must not block or pre-hijack a new verified OAuth account.
	unverifiedCollision := service.OAuthProfile{Provider: "oidc", SubjectID: "isolated-subject", Email: f.alice.Email, EmailVerified: true}
	iso := check(f.s.LoginOrRegisterOAuth(unverifiedCollision))(t)
	if iso.User.ID == f.alice.ID || iso.User.Email != "" || iso.User.EmailVerified {
		t.Fatalf("expected isolated account without squatted email, got %+v", iso.User)
	}
	// Unverified provider email must not be claimed on a new account.
	unverifiedProv := service.OAuthProfile{Provider: "oidc", SubjectID: "unverified-prov", Email: "unverified@example.com", EmailVerified: false}
	up := check(f.s.LoginOrRegisterOAuth(unverifiedProv))(t)
	if up.User.Email != "" || up.User.EmailVerified {
		t.Fatalf("expected unverified provider email ignored, got %+v", up.User)
	}
	// Verified OAuth signup claims its verified email; a second provider with that verified email requires explicit linking.
	in := service.OAuthProfile{Provider: "oidc", SubjectID: "new", DisplayName: " Alice!! ", Email: "new@example.com", EmailVerified: true}
	newLogin := check(f.s.LoginOrRegisterOAuth(in))(t)
	if newLogin.User.Handle != "alice-2" || !newLogin.User.EmailVerified || newLogin.User.Email != "new@example.com" {
		t.Fatalf("OAuth profile = %+v", newLogin.User)
	}
	secondProv := service.OAuthProfile{Provider: "github", SubjectID: "gh-new", Email: "new@example.com", EmailVerified: true}
	_, err := f.s.LoginOrRegisterOAuth(secondProv)
	wantErr(t, err, service.ErrAccountLinkRequired)
	wantErr(t, f.s.LinkOAuthIdentity(newLogin.User.ID, secondProv), nil)
	wantErr(t, f.s.LinkOAuthIdentity(f.bob.ID, secondProv), service.ErrConflict)
	secondProv.Email = f.bob.Email
	*f.now = f.now.Add(time.Minute)
	login := check(f.s.LoginOrRegisterOAuth(secondProv))(t)
	stored, ok := f.st.FindAuthIdentity(secondProv.Provider, secondProv.SubjectID)
	if !ok || stored.LastLoginAt != f.now.Unix() || login.User.ID != newLogin.User.ID {
		t.Fatal("OAuth did not resolve immutable subject")
	}
	goal := model.YearlyGoal{Year: 2026, Books: 12}
	u := check(f.s.UpdateProfile(newLogin.User.ID, service.UpdateProfileInput{
		Handle: "a-reader", Email: "changed@example.com", DisplayName: " Reader ", YearlyGoals: []model.YearlyGoal{goal},
	}))(t)
	if u.DisplayName != "Reader" || u.Key != newLogin.User.Key || u.EmailVerified || !slices.Equal(u.YearlyGoals, []model.YearlyGoal{goal}) {
		t.Fatalf("profile = %+v", u)
	}
}

func TestTOTPEnrollmentSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	opts := service.Options{PBKDF2Iterations: 2, Now: func() time.Time { return testNow }}
	st := check(store.Open(dir, store.Options{}))(t)
	s := service.New(st, opts)
	u := check(s.RegisterLocal(service.RegisterInput{Handle: "alice", Email: "alice@example.com", Password: password}))(t)
	secret := check(service.GenerateTOTPSecret())(t)
	code := service.TOTPCode(secret, testNow)
	wantErr(t, s.EnableTOTP(u.ID, secret, code), nil)
	stored, ok := st.GetUser(u.ID)
	if !ok || len(stored.TOTPSecretEnc) <= len(secret) || bytes.Contains(stored.TOTPSecretEnc, secret) {
		t.Fatal("enrollment secret was not sealed")
	}
	wantErr(t, st.Close(), nil)
	st = check(store.Open(dir, store.Options{}))(t)
	t.Cleanup(func() { wantErr(t, st.Close(), nil) })
	login := check(service.New(st, opts).LoginLocal("alice", password, code))(t)
	if login.User.ID != u.ID || login.User.TOTPSecretEnc != nil {
		t.Fatal("incorrect user or exposed enrollment secret")
	}
}

func TestMCPTokenIsolationAndScopes(t *testing.T) {
	f := newFixture(t)
	raw, tok, err := f.s.CreateAccessToken(f.alice.ID, "Reader", model.ScopeRead)
	wantErr(t, err, nil)
	if !strings.HasPrefix(raw, "hb_") || len(raw) != 46 || tok.TokenHash != sha256.Sum256([]byte(raw)) {
		t.Fatal("invalid opaque token")
	}
	_, _, err = f.s.AuthenticateToken(strings.TrimPrefix(raw, "hb_"), model.ScopeRead)
	wantErr(t, err, service.ErrUnauthorized)
	// Legacy pz_ tokens persisted in existing stores remain valid.
	legacyRaw := "pz_" + strings.TrimPrefix(raw, "hb_")
	legacyTok, err := f.st.PutAccessToken(model.AccessToken{
		UserID: f.alice.ID, TokenHash: sha256.Sum256([]byte(legacyRaw)),
		Label: "Legacy", Scopes: model.ScopeRead, CreatedAt: f.now.Unix(),
	})
	wantErr(t, err, nil)
	gotLegacy, _, err := f.s.AuthenticateToken(legacyRaw, model.ScopeRead)
	wantErr(t, err, nil)
	if gotLegacy.ID != legacyTok.ID {
		t.Fatal("legacy pz_ token failed to authenticate")
	}
	wantErr(t, f.s.RevokeAccessToken(f.alice.ID, legacyTok.ID), nil)
	_, _, err = f.s.AuthenticateToken(raw, model.ScopeRead|model.ScopeWrite)
	wantErr(t, err, service.ErrScopeDenied)
	*f.now = f.now.Add(time.Minute)
	lsn := f.st.LSN()
	tok, u, err := f.s.AuthenticateToken(raw, model.ScopeRead)
	wantErr(t, err, nil)
	if u.ID != f.alice.ID || u.PasswordHash != nil || tok.LastUsedAt != f.now.Unix() || lsn != f.st.LSN() {
		t.Fatal("incorrect token authentication or durable touch")
	}
	if len(check(f.s.ListAccessTokens(f.bob.ID))(t)) != 0 {
		t.Fatal("token leaked to another user")
	}
	wantErr(t, f.s.RevokeAccessToken(f.bob.ID, tok.ID), service.ErrForbidden)
	wantErr(t, f.s.RevokeAccessToken(f.alice.ID, tok.ID), nil)
	_, _, err = f.s.AuthenticateToken(raw, model.ScopeRead)
	wantErr(t, err, service.ErrUnauthorized)
}

func TestReadingWorkflowAndDetail(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.HasUserBook || detail.Work.ID != wid || len(detail.Editions) != 2 ||
		len(detail.SimilarWorks) == 0 || detail.SimilarWorks[0].Work.ID != f.sibling.ID || detail.SimilarWorks[0].Score != 18 {
		t.Fatalf("catalog detail = %+v", detail)
	}
	book := check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, Status: model.StatusReading}))(t)
	_, err := f.s.StartReRead(uid, wid, 0, 0)
	wantErr(t, err, service.ErrConflict)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusPaused, 0, 0))(t)
	p := check(f.s.LogProgress(uid, wid, service.LogProgressInput{Unit: model.UnitPages, Value: 50, Note: "private progress"}))(t)
	if p.EstimatedPercent != 25 || p.EstimatedPages != 50 {
		t.Fatalf("page progress = %+v", p)
	}
	rating, review, spoiler := model.Rating(17), "Great,\n\"twisty\".", true
	b, first, err := f.s.FinishBook(uid, wid, service.FinishBookInput{Rating: &rating, ReviewText: &review, ReviewHasSpoilers: &spoiler})
	wantErr(t, err, nil)
	if b.ID != book.ID || b.Status != model.StatusFinished || b.Rating != rating || !b.ReviewHasSpoilers ||
		first.StartedDate != 20260302 || first.EndedDate != 20260302 || first.ID != p.ReadThroughID {
		t.Fatalf("finish = %+v %+v", b, first)
	}
	r := check(f.s.StartReRead(uid, wid, f.audio.ID, 20260301))(t)
	p = check(f.s.LogProgress(uid, wid, service.LogProgressInput{Unit: model.UnitAudioSeconds, Value: 1800}))(t)
	if p.ReadThroughID != r.ID || p.EstimatedPercent != 50 || p.EstimatedPages != 100 {
		t.Fatalf("audio progress = %+v", p)
	}
	b, dnf, err := f.s.MarkDNF(uid, wid, service.MarkDNFInput{DNFPercent: 50, DNFReason: "Personal reason"})
	wantErr(t, err, nil)
	if b.Status != model.StatusDNF || dnf.ID != r.ID || dnf.Outcome != model.OutcomeDNF {
		t.Fatalf("DNF = %+v %+v", b, dnf)
	}
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if !detail.HasUserBook || len(detail.ReadThroughs) != 2 || detail.ReadThroughs[0].ReadThrough != first ||
		detail.ReadThroughs[1].DNFReason != "Personal reason" || detail.UserBookText.ReviewText != review ||
		detail.ReadThroughs[0].ProgressLogs[0].Note != "private progress" {
		t.Fatalf("history = %+v", detail)
	}
	other := check(f.s.GetBookDetail(f.bob.ID, wid))(t)
	if other.HasUserBook || len(other.ReadThroughs) != 0 || other.UserBookText != (model.UserBookText{}) {
		t.Fatal("personal book data leaked")
	}
	_, err = f.s.LogProgress(f.bob.ID, wid, service.LogProgressInput{Unit: model.UnitPages, Value: 50})
	wantErr(t, err, service.ErrNotFound)
	_, err = f.s.GetBookDetail(0, wid)
	wantErr(t, err, service.ErrNotFound)
}

func TestTransitionsValidateBeforeWriting(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	other := check(f.st.PutEdition(model.Edition{WorkID: f.sibling.ID}))(t)
	_, err := f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: other.ID, Status: model.StatusReading})
	wantErr(t, err, service.ErrInvalid)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid}))(t)
	_, err = f.s.LogProgress(uid, wid, service.LogProgressInput{Unit: model.UnitPercent, Value: 101})
	wantErr(t, err, service.ErrInvalid)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusReading, 0, 20260301))(t)
	_, _, err = f.s.FinishBook(uid, wid, service.FinishBookInput{EndedDate: 20260228})
	wantErr(t, err, service.ErrInvalid)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, 0, 20260302))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusDNF, 0, 20260302))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusTBR, 0, 0))(t)
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.Status != model.StatusTBR || len(detail.ReadThroughs) != 2 ||
		detail.ReadThroughs[0].Outcome != model.OutcomeFinished || detail.ReadThroughs[1].Outcome != model.OutcomeDNF {
		t.Fatalf("transitions = %+v", detail)
	}
}

func TestShelvesOverridesAndListBooks(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	shelf := check(f.s.CreateShelf(uid, "  Short  List "))(t)
	_, err := f.s.CreateShelf(uid, "short list")
	wantErr(t, err, service.ErrConflict)
	_, err = f.s.AddBook(uid, service.AddBookInput{WorkID: wid, Shelves: 2})
	wantErr(t, err, service.ErrInvalid)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Shelves: 1}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.sibling.ID}))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, 0, 20251231))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, 0, 20260201))(t)
	_ = check(f.s.SetOwnedFormats(uid, wid, model.OwnHardcover|model.OwnAudiobook))(t)
	_ = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{Rating: 18, ReviewText: "text", PrivateNotes: "secret notes"}))(t)
	filter := service.BooksFilter{
		ShelfSlot: int(shelf.Slot), Format: f.print.Format, YearFinished: 2025,
		GenreThemeInclude: model.GenreMystery,
		ProfileInclude:    model.ProfileFilterDemandDemanding | model.ProfileFilterPacePropulsive,
		ToneInclude:       model.ToneAtmospheric,
		MinRating:         16, MaxRating: 20,
		Query: "iLLUs starr night", Sort: "finished_desc", Limit: 1,
	}
	page := check(f.s.ListBooks(uid, filter))(t)
	if page.Total != 1 || len(page.Books) != 1 || page.Books[0].LastFinished != 20260201 {
		t.Fatalf("filtered page = %+v", page)
	}
	_ = check(f.s.SetOverrides(uid, wid, service.OverridesInput{
		ProfileOverrideMask: model.ProfileOverrideDemand | model.ProfileOverridePace,
		ProfileOverride:     model.DemandAccessible | model.PaceUnhurried,
		ToneOverridden:      true,
		ToneOverride:        model.ToneWitty,
	}))(t)
	if check(f.s.ListBooks(uid, filter))(t).Total != 0 {
		t.Fatal("list ignored overrides")
	}
	_ = check(f.s.RenameShelf(uid, shelf.Slot, "Favorites"))(t)
	_, err = f.s.SetBookShelves(uid, wid, 2)
	wantErr(t, err, service.ErrInvalid)
	wantErr(t, f.s.DeleteShelf(f.bob.ID, shelf.Slot), service.ErrNotFound)
	wantErr(t, f.s.DeleteShelf(uid, shelf.Slot), nil)
	if check(f.s.GetBookDetail(uid, wid))(t).UserBook.Shelves != 0 {
		t.Fatal("shelf deletion left a book bit set")
	}
	page = check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Sort: "title_asc", Offset: 1, Limit: 1}))(t)
	if page.Total != 2 || len(page.Books) != 1 || page.Books[0].Work.ID != wid {
		t.Fatalf("paginated page = %+v", page)
	}
	for i := range 64 {
		if got := check(f.s.CreateShelf(uid, fmt.Sprintf("shelf %d", i)))(t); int(got.Slot) != i {
			t.Fatalf("slot = %d, want %d", got.Slot, i)
		}
	}
	_, err = f.s.CreateShelf(uid, "too many")
	wantErr(t, err, service.ErrConflict)
}

func TestConcurrentReread(t *testing.T) {
	f := newFixture(t)
	_ = check(f.s.AddBook(f.alice.ID, service.AddBookInput{WorkID: f.work.ID}))(t)
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for range cap(results) {
		wg.Go(func() {
			_, err := f.s.StartReRead(f.alice.ID, f.work.ID, 0, 0)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			wantErr(t, err, service.ErrConflict)
		}
	}
	if successes != 1 {
		t.Fatalf("started %d rereads", successes)
	}
}

func TestAnalyticsAcrossYearsAndRereads(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.UpdateProfile(uid, service.UpdateProfileInput{
		Handle: f.alice.Handle, Email: f.alice.Email,
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 4, Pages: 500}, {Year: 2028, Books: 12}},
	}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20251230,
	}))(t)
	log := func(year int, month time.Month, day int, value uint32) {
		_ = check(f.s.LogProgress(uid, wid, service.LogProgressInput{
			Unit: model.UnitPages, Value: value, LoggedAt: time.Date(year, month, day, 12, 0, 0, 0, time.UTC).Unix(),
		}))(t)
	}
	log(2025, time.December, 31, 40)
	log(2026, time.January, 1, 70)
	log(2026, time.February, 28, 65)
	log(2026, time.March, 1, 100)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, 0, 20260302))(t)
	_ = check(f.s.StartReRead(uid, wid, f.audio.ID, 20260301))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, f.audio.ID, 20260302))(t)
	_, _, err := f.s.MarkDNF(uid, wid, service.MarkDNFInput{EditionID: f.print.ID, EndedDate: 20260202, DNFPercent: 25})
	wantErr(t, err, nil)
	_ = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{Rating: 17}))(t)
	_ = check(f.s.SetOverrides(uid, wid, service.OverridesInput{
		ProfileOverrideMask: model.ProfileOverridePace,
		ProfileOverride:     model.PaceUnhurried,
		ToneOverridden:      true,
		ToneOverride:        0,
	}))(t)
	// Imported, undated finish contributes to all-time books only.
	b := check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.sibling.ID, Status: model.StatusFinished}))(t)
	_ = check(f.st.PutReadThrough(uid, model.ReadThrough{UserBookID: b.ID, WorkID: b.WorkID, Outcome: model.OutcomeFinished}))(t)
	stats := check(f.s.GetStats(uid, service.StatsFilter{Year: 2026, ShelfSlot: -1}))(t)
	if stats.BooksFinished != 2 || stats.Pages != 315 || stats.AudioMinutes != 60 ||
		stats.Monthly[0].Pages != 30 || stats.Monthly[1].Pages != 50 || stats.Monthly[2].Pages != 235 ||
		stats.Monthly[2].BooksFinished != 2 || stats.GoalProgress == nil || stats.GoalProgress.Target.Books != 4 ||
		stats.GoalProgress.Pages != 315 || stats.RatedCount != 1 || stats.RatingHistogram[17] != 1 || stats.AverageRating != 4.25 ||
		stats.FormatCounts[model.FormatAudiobook] != 1 || stats.FormatCounts[model.FormatHardcover] != 1 ||
		stats.ToneCounts[0] != 0 || stats.ProfileCounts[model.AxisPace].ExtremeA != 1 ||
		stats.KindCounts[0] != 1 ||
		len(stats.Heatmap) != 365 ||
		!slices.Equal(stats.AvailableYears, []int{2028, 2026, 2025}) {
		t.Fatalf("stats = %+v, heatmap length = %d", stats, len(stats.Heatmap))
	}
	leap := check(f.s.GetStats(uid, service.StatsFilter{Year: 2028, ShelfSlot: -1}))(t)
	if len(leap.Heatmap) != 366 || leap.Heatmap[59].Date != 20280229 || leap.BooksFinished != 0 {
		t.Fatal("bad leap-year heatmap")
	}
	all := check(f.s.GetStats(uid, service.StatsFilter{ShelfSlot: -1}))(t)
	if all.BooksFinished != 3 || all.Pages != 355 || all.Heatmap[364].Date != 20260302 {
		t.Fatalf("all-time totals = %d books, %d pages", all.BooksFinished, all.Pages)
	}
	audio := check(f.s.GetStats(uid, service.StatsFilter{Year: 2026, ShelfSlot: -1, Format: model.FormatAudiobook}))(t)
	if audio.BooksFinished != 1 || audio.AudioMinutes != 60 || audio.FormatCounts[model.FormatHardcover] != 0 {
		t.Fatal("format filter ignored read-through editions")
	}
}

func TestExports(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	rawSecret := check(service.GenerateTOTPSecret())(t)
	wantErr(t, f.s.EnableTOTP(uid, rawSecret, service.TOTPCode(rawSecret, *f.now)), nil)
	_ = check(f.s.CreateShelf(uid, "Shelf One"))(t)
	_ = check(f.s.SaveSmartShelf(uid, model.SmartShelf{Name: "Owned Classics", ShelfSlot: -1, OwnedOnly: true}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Shelves: 1, OwnedFormats: model.OwnHardcover | model.OwnEbook}))(t)
	_ = check(f.s.AddBook(f.bob.ID, service.AddBookInput{WorkID: f.sibling.ID}))(t)
	_ = check(f.s.LogProgress(uid, wid, service.LogProgressInput{Unit: model.UnitPercent, Value: 10, Note: "log note"}))(t)
	_ = check(f.s.UpdateStatus(uid, wid, model.StatusFinished, 0, 0))(t)
	_, _, err := f.s.MarkDNF(uid, wid, service.MarkDNFInput{DNFReason: "=DNF reason"})
	wantErr(t, err, nil)
	review := "Café, \"quoted\"\r\nreview"
	translator := "Robin Buss"
	_ = check(f.s.RateAndReview(uid, wid, service.RateReviewInput{ReviewText: review, PrivateNotes: "private notes", Rating: 19, Translator: &translator}))(t)
	_ = check(f.s.SetOverrides(uid, wid, service.OverridesInput{
		ProfileOverrideMask: model.ProfileOverrideDemand,
		ProfileOverride:     model.DemandAccessible,
		ToneOverridden:      true,
		ToneOverride:        model.ToneWitty,
	}))(t)
	var output bytes.Buffer
	wantErr(t, f.s.ExportJSON(uid, &output), nil)
	var data struct {
		User         map[string]json.RawMessage
		SmartShelves []model.SmartShelf `json:"smart_shelves"`
		Books        []struct {
			Work         model.Work
			Text         model.UserBookText          `json:"text"`
			ReadThroughs []service.ReadThroughDetail `json:"read_throughs"`
		}
	}
	wantErr(t, json.Unmarshal(output.Bytes(), &data), nil)
	if len(data.User) != 9 ||
		string(data.User["email_verified"]) != "false" ||
		string(data.User["has_password"]) != "true" ||
		string(data.User["totp_enabled"]) != "true" ||
		len(data.SmartShelves) != 1 || data.SmartShelves[0].Name != "Owned Classics" ||
		len(data.Books) != 1 || data.Books[0].Work.ID != wid ||
		data.Books[0].Text.Translator != "Robin Buss" ||
		strings.Contains(strings.ToLower(output.String()), "password_hash") ||
		strings.Contains(strings.ToLower(output.String()), "totp_secret") ||
		data.Books[0].ReadThroughs[0].ProgressLogs[0].Note != "log note" ||
		data.Books[0].ReadThroughs[1].DNFReason != "=DNF reason" {
		t.Fatalf("unexpected JSON export %s", &output)
	}
	output.Reset()
	wantErr(t, f.s.ExportCSV(uid, &output), nil)
	rows := check(csv.NewReader(&output).ReadAll())(t)
	if len(rows) != 2 || len(rows[0]) != 26 ||
		rows[0][14] != "translator" || rows[0][16] != "reading_profile" || rows[0][17] != "tone" || rows[0][18] != "genre_themes" ||
		rows[0][23] != "owned_formats" || rows[0][24] != "dnf_reason" || rows[0][25] != "started_date" ||
		rows[1][2] != f.print.ISBN13 || rows[1][7] != "4.75" || rows[1][8] != "1" ||
		rows[1][9] != "2026-03-02" || rows[1][10] != "Shelf One" ||
		rows[1][11] != strings.ReplaceAll(review, "\r\n", "\n") || rows[1][12] != "private notes" ||
		rows[1][14] != "Robin Buss" ||
		rows[1][16] != "demand=accessible; pace=propulsive; continuity=cumulative" ||
		rows[1][17] != "witty" ||
		rows[1][18] != "fiction; mystery" ||
		rows[1][19] != "demand" || rows[1][20] != "demand=accessible" ||
		rows[1][21] != "true" || rows[1][22] != "witty" ||
		rows[1][23] != "hardcover; ebook" || rows[1][24] != "'=DNF reason" ||
		rows[1][25] != "2026-03-02" {
		t.Fatalf("CSV export = %q", rows)
	}
	wantErr(t, f.s.ExportJSON(0, io.Discard), service.ErrNotFound)
	wantErr(t, f.s.ExportCSV(0, io.Discard), service.ErrNotFound)
	wantErr(t, f.s.ExportJSON(uid, brokenWriter{}), io.ErrClosedPipe)
	wantErr(t, f.s.ExportCSV(uid, brokenWriter{}), io.ErrClosedPipe)
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestExportWriterCanReenterLibrary(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid}))(t)
	for _, export := range []func(uint32, io.Writer) error{f.s.ExportJSON, f.s.ExportCSV} {
		var once sync.Once
		wantErr(t, export(uid, writerFunc(func(p []byte) (int, error) {
			once.Do(func() { _ = check(f.s.SetOwnedFormats(uid, wid, model.OwnPrint))(t) })
			return len(p), nil
		})), nil)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestMergeImportedBookReconcileActiveAndUndatedReads(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	ctx := t.Context()

	// 1. Active in-progress read is closed when import sets StatusFinished, unblocking StartReRead.
	_ = check(f.s.AddBook(uid, service.AddBookInput{
		WorkID: wid, EditionID: f.print.ID, Status: model.StatusReading, StartedDate: 20260301,
	}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wid, EditionID: f.print.ID, Status: model.StatusFinished},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20260302}},
	}), nil)
	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.Status != model.StatusFinished || len(detail.ReadThroughs) != 1 ||
		detail.ReadThroughs[0].Outcome != model.OutcomeFinished || detail.ReadThroughs[0].EndedDate != 20260302 {
		t.Fatalf("reconciled finished = %+v", detail.ReadThroughs)
	}
	_ = check(f.s.StartReRead(uid, wid, f.audio.ID, 20260303))(t)

	// 2. Active in-progress read is closed when import sets StatusDNF, unblocking StartReRead.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wid, EditionID: f.audio.ID, Status: model.StatusDNF},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeDNF, EndedDate: 20260304}},
	}), nil)
	detail = check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.Status != model.StatusDNF || len(detail.ReadThroughs) != 2 ||
		detail.ReadThroughs[1].Outcome != model.OutcomeDNF || detail.ReadThroughs[1].EndedDate != 20260304 {
		t.Fatalf("reconciled DNF = %+v", detail.ReadThroughs)
	}
	_ = check(f.s.StartReRead(uid, wid, f.print.ID, 20260305))(t)

	// 3. Avoid double-counting finishes when a later export adds dates or replays undated counts.
	wid2 := f.sibling.ID
	// Initial import: 1 undated finish.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wid2, Status: model.StatusFinished},
		UndatedFinishes: 1,
	}), nil)
	// Later export: 1 dated finish + 1 undated finish (totalDesiredFinishes = 2).
	// Existing 1 undated + newly added 1 dated = 2 finishes; must NOT append another undated finish.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wid2, Status: model.StatusFinished},
		Reads:           []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250501}},
		UndatedFinishes: 1,
	}), nil)
	detail2 := check(f.s.GetBookDetail(uid, wid2))(t)
	if len(detail2.ReadThroughs) != 2 {
		t.Fatalf("after adding dated finish, reads = %d, want 2", len(detail2.ReadThroughs))
	}
	// Replay with 2 undated finishes when 2 finishes already exist: must NOT append more.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wid2, Status: model.StatusFinished},
		UndatedFinishes: 2,
	}), nil)
	detail2 = check(f.s.GetBookDetail(uid, wid2))(t)
	if len(detail2.ReadThroughs) != 2 {
		t.Fatalf("after undated replay, reads = %d, want 2", len(detail2.ReadThroughs))
	}

	// 4. Extreme UndatedFinishes in MergeImportedBook is safely capped at 100.
	w3 := check(f.st.PutWork(model.Work{Key: "capped", Title: "Capped Book", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: w3.ID, Status: model.StatusFinished},
		UndatedFinishes: math.MaxUint32,
	}), nil)
	detail3 := check(f.s.GetBookDetail(uid, w3.ID))(t)
	if len(detail3.ReadThroughs) != 100 {
		t.Fatalf("capped reads = %d, want 100", len(detail3.ReadThroughs))
	}
}

func TestMergeImportedBookCrossImportHardening(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	ctx := t.Context()

	// Case A: Goodreads finish (no start date) enriched in place by StoryGraph (with start date).
	wA := check(f.st.PutWork(model.Work{Key: "case-a", Title: "Case A", Authors: []string{"Author"}}))(t)
	edA := check(f.st.PutEdition(model.Edition{WorkID: wA.ID, Format: model.FormatPaperback}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:    model.UserBook{WorkID: wA.ID, EditionID: edA.ID, Status: model.StatusFinished, Rating: 16, AddedAt: 1700000000, OwnedFormats: model.OwnPaperback},
		Text:    model.UserBookText{PrivateNotes: "GR private note"},
		Reads:   []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240510}},
		Shelves: []string{"favorites"},
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book: model.UserBook{
			WorkID: wA.ID, EditionID: edA.ID, Status: model.StatusTBR, Rating: 17, AddedAt: 1600000000,
			OwnedFormats:        model.OwnEbook,
			ProfileOverrideMask: model.ProfileOverrideDemand | model.ProfileOverridePace,
			ProfileOverride:     model.DemandAccessible | model.PacePropulsive,
			ToneOverridden:      true, ToneOverride: model.ToneAtmospheric,
		},
		Text:    model.UserBookText{ReviewText: "SG review", ContentWarningNote: "spoilers", Translator: "Robin Buss"},
		Reads:   []model.ReadThrough{{Outcome: model.OutcomeFinished, StartedDate: 20240501, EndedDate: 20240510}},
		Shelves: []string{"audio-picks"},
	}), nil)
	dA := check(f.s.GetBookDetail(uid, wA.ID))(t)
	if len(dA.ReadThroughs) != 1 || dA.ReadThroughs[0].StartedDate != 20240501 || dA.ReadThroughs[0].EndedDate != 20240510 {
		t.Fatalf("Case A reads = %+v", dA.ReadThroughs)
	}
	if dA.UserBook.Status != model.StatusFinished || dA.UserBook.Rating != 17 || dA.UserBook.AddedAt != 1600000000 ||
		dA.UserBook.OwnedFormats != model.OwnPaperback|model.OwnEbook ||
		dA.UserBook.ProfileOverrideMask != (model.ProfileOverrideDemand|model.ProfileOverridePace) ||
		dA.UserBook.ProfileOverride != (model.DemandAccessible|model.PacePropulsive) ||
		!dA.UserBook.ToneOverridden || dA.UserBook.ToneOverride != model.ToneAtmospheric ||
		dA.UserBookText.PrivateNotes != "GR private note" || dA.UserBookText.ReviewText != "SG review" ||
		dA.UserBookText.ContentWarningNote != "spoilers" || dA.UserBookText.Translator != "Robin Buss" || len(dA.Shelves) != 2 {
		t.Fatalf("Case A merge = %+v, text = %+v, shelves = %+v", dA.UserBook, dA.UserBookText, dA.Shelves)
	}

	// Case B: Goodreads re-imported over StoryGraph does not duplicate or strip StartedDate.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wA.ID, EditionID: edA.ID, Status: model.StatusReading, Rating: 16, AddedAt: 1800000000},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240510}},
	}), nil)
	dA = check(f.s.GetBookDetail(uid, wA.ID))(t)
	if len(dA.ReadThroughs) != 1 || dA.ReadThroughs[0].StartedDate != 20240501 ||
		dA.UserBook.Status != model.StatusFinished || dA.UserBook.Rating != 17 || dA.UserBook.AddedAt != 1600000000 {
		t.Fatalf("Case B replay = %+v, reads = %+v", dA.UserBook, dA.ReadThroughs)
	}

	// Genuine re-read on a different end date creates a 2nd read-through.
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wA.ID, EditionID: edA.ID, Status: model.StatusFinished},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, StartedDate: 20250101, EndedDate: 20250110}},
	}), nil)
	dA = check(f.s.GetBookDetail(uid, wA.ID))(t)
	if len(dA.ReadThroughs) != 2 {
		t.Fatalf("genuine re-read count = %d, want 2: %+v", len(dA.ReadThroughs), dA.ReadThroughs)
	}

	// Case C: Undated Goodreads finish upgraded in place by dated StoryGraph finish (count stays 1).
	wC := check(f.st.PutWork(model.Work{Key: "case-c", Title: "Case C", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wC.ID, Status: model.StatusFinished, Rating: 14}, // 3.5 stars
		UndatedFinishes: 1,
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wC.ID, Status: model.StatusFinished, Rating: 15}, // 3.75 stars
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, StartedDate: 20240601, EndedDate: 20240610}},
	}), nil)
	dC := check(f.s.GetBookDetail(uid, wC.ID))(t)
	if len(dC.ReadThroughs) != 1 || dC.ReadThroughs[0].StartedDate != 20240601 || dC.ReadThroughs[0].EndedDate != 20240610 ||
		dC.UserBook.Rating != 15 {
		t.Fatalf("Case C = %+v, reads = %+v", dC.UserBook, dC.ReadThroughs)
	}

	// Wildly different quarter-star rating must NOT clobber 5.0 (20).
	wR := check(f.st.PutWork(model.Work{Key: "rating", Title: "Rating Guard", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book: model.UserBook{WorkID: wR.ID, Status: model.StatusPaused, Rating: 20},
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book: model.UserBook{WorkID: wR.ID, Status: model.StatusReading, Rating: 13}, // 3.25 stars
	}), nil)
	dR := check(f.s.GetBookDetail(uid, wR.ID))(t)
	if dR.UserBook.Rating != 20 || dR.UserBook.Status != model.StatusPaused {
		t.Fatalf("rating/status guard failed: %+v", dR.UserBook)
	}

	// Case A when Goodreads had 1 dated finish (20240510) + 1 undated finish, and StoryGraph has 2 dated finishes.
	wM := check(f.st.PutWork(model.Work{Key: "mixed", Title: "Mixed", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wM.ID, Status: model.StatusFinished},
		Reads:           []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20240510}},
		UndatedFinishes: 1,
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book: model.UserBook{WorkID: wM.ID, Status: model.StatusFinished},
		Reads: []model.ReadThrough{
			{Outcome: model.OutcomeFinished, StartedDate: 20250201, EndedDate: 20250214},
			{Outcome: model.OutcomeFinished, StartedDate: 20240501, EndedDate: 20240510},
		},
	}), nil)
	dM := check(f.s.GetBookDetail(uid, wM.ID))(t)
	if len(dM.ReadThroughs) != 2 {
		t.Fatalf("mixed enrichment count = %d, want 2: %+v", len(dM.ReadThroughs), dM.ReadThroughs)
	}
	var gotFirst, gotSecond bool
	for _, rt := range dM.ReadThroughs {
		if rt.StartedDate == 20240501 && rt.EndedDate == 20240510 {
			gotFirst = true
		}
		if rt.StartedDate == 20250201 && rt.EndedDate == 20250214 {
			gotSecond = true
		}
	}
	if !gotFirst || !gotSecond {
		t.Fatalf("mixed enrichment did not preserve both enriched dates: %+v", dM.ReadThroughs)
	}
}

func TestLogProgressAutoFinish(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	// 1. Auto-finish at 100% (and < 100% stays reading).
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: f.work.ID, EditionID: f.print.ID, Status: model.StatusReading}))(t)
	pMid := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPercent, Value: 99}))(t)
	if pMid.AutoFinished {
		t.Fatalf("expected AutoFinished=false at 99%%")
	}
	dMid := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dMid.UserBook.Status != model.StatusReading {
		t.Fatalf("status at 99%% = %v, want reading", dMid.UserBook.Status)
	}
	pDone := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPercent, Value: 100}))(t)
	if !pDone.AutoFinished {
		t.Fatalf("expected AutoFinished=true at 100%%")
	}
	dDone := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dDone.UserBook.Status != model.StatusFinished || dDone.ReadThroughs[0].Outcome != model.OutcomeFinished || dDone.ReadThroughs[0].EndedDate != 20260302 {
		t.Fatalf("auto-finish at 100%% failed: status=%v reads=%+v", dDone.UserBook.Status, dDone.ReadThroughs)
	}

	// 2. Auto-finish at pages >= PageCount, clamping EndedDate if StartedDate is in the future.
	pagedEd := check(f.st.PutEdition(model.Edition{WorkID: f.work.ID, Title: "Paged", Format: model.FormatPaperback, PageCount: 200}))(t)
	_ = check(f.s.StartReRead(uid, f.work.ID, pagedEd.ID, 20260310))(t)
	pPages := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitPages, Value: 200}))(t)
	if !pPages.AutoFinished {
		t.Fatalf("expected AutoFinished=true at PageCount")
	}
	dPages := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dPages.UserBook.Status != model.StatusFinished || dPages.ReadThroughs[1].Outcome != model.OutcomeFinished || dPages.ReadThroughs[1].EndedDate != 20260310 {
		t.Fatalf("auto-finish at PageCount failed: status=%v reads=%+v", dPages.UserBook.Status, dPages.ReadThroughs)
	}

	// 3. Auto-finish at seconds >= AudioSeconds (audio edition has 3600 seconds).
	_ = check(f.s.StartReRead(uid, f.work.ID, f.audio.ID, 20260301))(t)
	pAudio := check(f.s.LogProgress(uid, f.work.ID, service.LogProgressInput{Unit: model.UnitAudioSeconds, Value: 3600}))(t)
	if !pAudio.AutoFinished {
		t.Fatalf("expected AutoFinished=true at AudioSeconds")
	}
	dAudio := check(f.s.GetBookDetail(uid, f.work.ID))(t)
	if dAudio.UserBook.Status != model.StatusFinished || dAudio.ReadThroughs[2].Outcome != model.OutcomeFinished {
		t.Fatalf("auto-finish at AudioSeconds failed: status=%v reads=%+v", dAudio.UserBook.Status, dAudio.ReadThroughs)
	}
}

func TestSmartShelvesAndCollectionFilters(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID

	add := func(key, title, author, series, pos string, year int16, pages uint32, owned model.OwnedFormats, rating model.Rating) uint32 {
		w := check(f.st.PutWork(model.Work{Key: key, Title: title, Authors: []string{author}, Year: year, MedianPages: pages}))(t)
		ed := check(f.st.PutEdition(model.Edition{WorkID: w.ID, Title: title, Format: model.FormatPaperback, PageCount: pages, PublishYear: year}))(t)
		if series != "" {
			wantErr(t, f.st.PutWorkMeta(model.WorkMeta{WorkID: w.ID, SeriesName: series, SeriesPosition: pos}), nil)
		}
		_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: w.ID, EditionID: ed.ID, Status: model.StatusFinished, OwnedFormats: owned}))(t)
		if rating > 0 {
			_ = check(f.s.RateAndReview(uid, w.ID, service.RateReviewInput{Rating: rating}))(t)
		}
		return w.ID
	}

	b3 := add("s3", "Twenty Years After", "Alexandre Dumas", "Musketeers", "2", 1845, 700, model.OwnPaperback, 16)
	b1 := add("s1", "The Three Musketeers", "Alexandre Dumas", "Musketeers", "1", 1844, 600, model.OwnHardcover, 20)
	bUnnum := add("su", "Musketeers Companion", "Alexandre Dumas", "Musketeers", "", 1850, 220, 0, 12)
	bOther := add("so", "Modern Short Story", "Jane Doe", "", "", 2020, 180, 0, 18)

	// Series filter sorts #1, #2, then unnumbered by default when Sort == "".
	res := check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, Series: "musketeers"}))(t)
	if res.Total != 3 || res.Books[0].Work.ID != b1 || res.Books[1].Work.ID != b3 || res.Books[2].Work.ID != bUnnum {
		t.Fatalf("series order mismatch: %+v", res.Books)
	}

	// Author + OwnedOnly + MinPages + MaxPubYear filters.
	smart := check(f.s.SaveSmartShelf(uid, model.SmartShelf{
		Name:       "Owned Dumas Classics",
		ShelfSlot:  -1,
		Author:     "dumas",
		OwnedOnly:  true,
		MinPages:   500,
		MaxPubYear: 1900,
	}))(t)
	listed := check(f.s.ListSmartShelves(uid))(t)
	if len(listed) != 1 || listed[0].ID != smart.ID {
		t.Fatalf("ListSmartShelves = %+v", listed)
	}
	res = check(f.s.ListBooks(uid, service.SmartShelfFilter(smart)))(t)
	if res.Total != 2 || res.Books[0].Work.ID != b1 && res.Books[1].Work.ID != b1 {
		t.Fatalf("smart shelf filter mismatch: total=%d", res.Total)
	}

	// MaxPages excludes books over limit.
	res = check(f.s.ListBooks(uid, service.BooksFilter{ShelfSlot: -1, MaxPages: 250}))(t)
	if res.Total != 2 || (res.Books[0].Work.ID != bOther && res.Books[1].Work.ID != bOther) {
		t.Fatalf("MaxPages mismatch: total=%d", res.Total)
	}

	wantErr(t, f.s.DeleteSmartShelf(uid, smart.ID), nil)
	if len(check(f.s.ListSmartShelves(uid))(t)) != 0 {
		t.Fatalf("expected smart shelf deleted")
	}
}

func TestMergeAndProgressEdgeCases(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	uid := f.alice.ID

	// 1. Existing Finished book + incoming Reading row with in-progress read stays Finished and keeps StartReRead unblocked.
	wFin := check(f.st.PutWork(model.Work{Key: "fin-guard", Title: "Already Finished", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wFin.ID, Status: model.StatusFinished},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeFinished, EndedDate: 20250110}},
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:  model.UserBook{WorkID: wFin.ID, Status: model.StatusReading},
		Reads: []model.ReadThrough{{Outcome: model.OutcomeInProgress, StartedDate: 20250201}},
	}), nil)
	dFin := check(f.s.GetBookDetail(uid, wFin.ID))(t)
	if dFin.UserBook.Status != model.StatusFinished {
		t.Fatalf("status = %v, want Finished", dFin.UserBook.Status)
	}
	for _, rt := range dFin.ReadThroughs {
		if rt.Outcome == model.OutcomeInProgress {
			t.Fatalf("unexpected OutcomeInProgress read-through on Finished book: %+v", dFin.ReadThroughs)
		}
	}
	_ = check(f.s.StartReRead(uid, wFin.ID, 0, 20260301))(t)

	// 2. 1 existing undated finish + 2 incoming dated finishes -> exactly 2 dated finishes (not 3).
	wUp := check(f.st.PutWork(model.Work{Key: "upgrade-undated", Title: "Upgrade Undated", Authors: []string{"Author"}}))(t)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book:            model.UserBook{WorkID: wUp.ID, Status: model.StatusFinished},
		UndatedFinishes: 1,
	}), nil)
	wantErr(t, f.s.MergeImportedBook(ctx, uid, service.ImportedBook{
		Book: model.UserBook{WorkID: wUp.ID, Status: model.StatusFinished},
		Reads: []model.ReadThrough{
			{Outcome: model.OutcomeFinished, StartedDate: 20240101, EndedDate: 20240115},
			{Outcome: model.OutcomeFinished, StartedDate: 20250201, EndedDate: 20250214},
		},
	}), nil)
	dUp := check(f.s.GetBookDetail(uid, wUp.ID))(t)
	if len(dUp.ReadThroughs) != 2 {
		t.Fatalf("got %d read-throughs, want 2: %+v", len(dUp.ReadThroughs), dUp.ReadThroughs)
	}
	for _, rt := range dUp.ReadThroughs {
		if rt.Outcome != model.OutcomeFinished || rt.StartedDate == 0 || rt.EndedDate == 0 {
			t.Fatalf("expected both read-throughs to be dated finishes, got %+v", dUp.ReadThroughs)
		}
	}

	// 3. Backdated LogProgress with UnitPercent: 100 and no active read preserves historical StartedDate and EndedDate.
	wBack := check(f.st.PutWork(model.Work{Key: "backdated", Title: "Backdated Read", Authors: []string{"Author"}}))(t)
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wBack.ID, Status: model.StatusTBR}))(t)
	histTime := time.Date(2024, time.November, 5, 18, 30, 0, 0, time.UTC)
	res := check(f.s.LogProgress(uid, wBack.ID, service.LogProgressInput{
		Unit:     model.UnitPercent,
		Value:    100,
		LoggedAt: histTime.Unix(),
	}))(t)
	if !res.AutoFinished {
		t.Fatalf("expected AutoFinished=true for backdated 100%% log")
	}
	dBack := check(f.s.GetBookDetail(uid, wBack.ID))(t)
	if dBack.UserBook.Status != model.StatusFinished || len(dBack.ReadThroughs) != 1 ||
		dBack.ReadThroughs[0].StartedDate != 20241105 || dBack.ReadThroughs[0].EndedDate != 20241105 {
		t.Fatalf("backdated auto-finish mismatch: status=%v reads=%+v", dBack.UserBook.Status, dBack.ReadThroughs)
	}
}

func TestSimilarWorksIgnoresUnknownFacets(t *testing.T) {
	f := newFixture(t)
	uid := f.alice.ID
	a := check(f.st.PutWork(model.Work{Key: "sim-a", Title: "Unknown Facets One", Authors: []string{"Shared Name"}, ReadingProfile: 0}))(t)
	b := check(f.st.PutWork(model.Work{Key: "sim-b", Title: "Unknown Facets Two", Authors: []string{"Shared Name"}, ReadingProfile: 0}))(t)
	c := check(f.st.PutWork(model.Work{Key: "sim-c", Title: "Known Facets Three", Authors: []string{"Shared Name"}, ReadingProfile: model.PaceUnhurried | model.ContinuityCumulative}))(t)
	d := check(f.st.PutWork(model.Work{Key: "sim-d", Title: "Known Facets Four", Authors: []string{"Shared Name"}, ReadingProfile: model.PaceUnhurried | model.ContinuityCumulative}))(t)
	_ = uid

	simUnknown := f.s.SimilarWorks(a.ID, 10)
	for _, sw := range simUnknown {
		if sw.Work.ID == b.ID && sw.Score != 2 {
			t.Fatalf("unknown profile awarded points: score = %d, want 2 (author only)", sw.Score)
		}
	}
	simKnown := f.s.SimilarWorks(c.ID, 10)
	for _, sw := range simKnown {
		if sw.Work.ID == d.ID && sw.Score != 6 {
			t.Fatalf("matching known facets score = %d, want 6 (2 pace + 2 continuity + 2 author)", sw.Score)
		}
	}
}

func TestExportJSONOmitsSeedPopularity(t *testing.T) {
	f := newFixture(t)
	w := check(f.st.PutWork(model.Work{Key: "pop-work", Title: "Popular Book", Authors: []string{"Famous Author"}, SeedPopularity: 42000}))(t)
	_ = check(f.s.AddBook(f.alice.ID, service.AddBookInput{WorkID: w.ID, Status: model.StatusTBR}))(t)
	var out bytes.Buffer
	wantErr(t, f.s.ExportJSON(f.alice.ID, &out), nil)
	if strings.Contains(out.String(), "SeedPopularity") || strings.Contains(out.String(), "seed_popularity") || strings.Contains(out.String(), "42000") {
		t.Fatalf("ExportJSON leaked internal SeedPopularity: %s", out.String())
	}
}

func TestMergeImportedBookKeepUnresolvedEdition(t *testing.T) {
	f := newFixture(t)
	uid, wid := f.alice.ID, f.work.ID
	_ = check(f.s.AddBook(uid, service.AddBookInput{WorkID: wid, EditionID: f.print.ID, Status: model.StatusTBR}))(t)

	err := f.s.MergeImportedBook(t.Context(), uid, service.ImportedBook{
		Book:                  model.UserBook{WorkID: wid, EditionID: 0, Status: model.StatusFinished},
		Reads:                 []model.ReadThrough{{Outcome: model.OutcomeFinished, StartedDate: 20250101, EndedDate: 20250110}},
		KeepUnresolvedEdition: true,
	})
	wantErr(t, err, nil)

	detail := check(f.s.GetBookDetail(uid, wid))(t)
	if detail.UserBook.EditionID != f.print.ID {
		t.Fatalf("UserBook.EditionID changed = %d, want %d", detail.UserBook.EditionID, f.print.ID)
	}
	if len(detail.ReadThroughs) != 1 || detail.ReadThroughs[0].EditionID != 0 {
		t.Fatalf("unresolved read should keep EditionID=0, got %+v", detail.ReadThroughs)
	}
}
