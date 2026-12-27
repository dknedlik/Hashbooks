package model

import (
	"errors"
	"fmt"
	"strings"
)

type TokenScope uint8

const (
	ScopeRead TokenScope = 1 << iota
	ScopeWrite
	ScopeShare
)

type ShareKind uint8

const (
	ShareKindWrapYear ShareKind = 1 + iota
	ShareKindWrapMonth
	ShareKindFavorites
)

func (k ShareKind) Valid() bool {
	return k >= ShareKindWrapYear && k <= ShareKindFavorites
}

func (k ShareKind) String() string {
	switch k {
	case ShareKindWrapYear:
		return "wrap_year"
	case ShareKindWrapMonth:
		return "wrap_month"
	case ShareKindFavorites:
		return "favorites"
	default:
		return fmt.Sprintf("ShareKind(%d)", k)
	}
}

const (
	MaxUserShareLinks   = 16
	MaxGlobalShareLinks = 10_000
	MaxShareTitleBytes  = 80
)

type YearlyGoal struct {
	Year         uint16
	Books        uint16
	Pages        uint32
	AudioMinutes uint32
}

type User struct {
	ID            uint32
	Key           string
	Handle        string
	DisplayName   string
	Email         string
	EmailVerified bool
	PasswordHash  []byte
	TOTPSecretEnc []byte
	YearlyGoals   []YearlyGoal
	CreatedAt     int64
	Erased        bool
	ErasedAt      int64
}

func IsReservedHandle(h string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(h)), "~deleted-")
}

func ErasedHandle(userID uint32) string {
	return fmt.Sprintf("~deleted-%d", userID)
}

type AuthIdentity struct {
	Provider      string
	SubjectID     string
	UserID        uint32
	ProviderEmail string
	CreatedAt     int64
	LastLoginAt   int64
}

type Session struct {
	TokenHash  [32]byte
	UserID     uint32
	CSRFSecret [32]byte
	CreatedAt  int64
	ExpiresAt  int64
	LastSeenAt int64
}

type AccessToken struct {
	ID         uint32
	TokenHash  [32]byte
	UserID     uint32
	Label      string
	Scopes     TokenScope
	CreatedAt  int64
	LastUsedAt int64
	RevokedAt  int64
}

func (t AccessToken) IsScrubbed() bool {
	return t.RevokedAt != 0 && t.TokenHash == [32]byte{} && t.Label == "" && t.LastUsedAt == 0
}

type ShareLink struct {
	ID         uint32
	TokenHash  [32]byte
	UserID     uint32
	Kind       ShareKind
	Year       uint16
	Month      uint8
	Title      string
	ShowHandle bool
	CreatedAt  int64
	ExpiresAt  int64
	Rev        uint32
}

type UserShelf struct {
	Slot uint8
	Name string
}

func (g YearlyGoal) Validate() error {
	if g.Year == 0 || g.Year > 9999 {
		return errors.New("invalid goal year")
	}
	return nil
}

func (u User) Validate() error {
	if strings.TrimSpace(u.Key) == "" || strings.TrimSpace(u.Handle) == "" {
		return errors.New("user key and handle are required")
	}
	if u.ErasedAt < 0 {
		return errors.New("invalid erased timestamp")
	}
	if !u.Erased && u.ErasedAt != 0 {
		return errors.New("erased_at requires erased user")
	}
	if u.Erased {
		if u.Email != "" || u.EmailVerified || u.DisplayName != "" ||
			len(u.PasswordHash) != 0 || len(u.TOTPSecretEnc) != 0 || len(u.YearlyGoals) != 0 {
			return errors.New("erased user must have cleared PII and credentials")
		}
	}
	for _, goal := range u.YearlyGoals {
		if err := goal.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (a AuthIdentity) Validate() error {
	if a.UserID == 0 || strings.TrimSpace(a.Provider) == "" || strings.TrimSpace(a.SubjectID) == "" {
		return errors.New("invalid auth identity owner, provider, or subject")
	}
	return nil
}

func (s Session) Validate() error {
	if s.UserID == 0 || s.TokenHash == [32]byte{} || s.CSRFSecret == [32]byte{} || s.ExpiresAt <= s.CreatedAt {
		return errors.New("invalid session owner, token, CSRF secret, or expiry")
	}
	return nil
}

func (t AccessToken) Validate() error {
	if t.UserID == 0 || t.Scopes == 0 || t.Scopes & ^(ScopeRead|ScopeWrite|ScopeShare) != 0 {
		return errors.New("invalid access token owner, hash, or scope")
	}
	if t.TokenHash == [32]byte{} && !t.IsScrubbed() {
		return errors.New("invalid access token owner, hash, or scope")
	}
	return nil
}

func (l ShareLink) Validate() error {
	if l.UserID == 0 || l.TokenHash == [32]byte{} || !l.Kind.Valid() || l.Rev == 0 {
		return errors.New("invalid share link owner, hash, kind, or revision")
	}
	if len(l.Title) > MaxShareTitleBytes {
		return errors.New("share link title exceeds max length")
	}
	if l.CreatedAt < 0 || l.ExpiresAt < 0 {
		return errors.New("invalid share link timestamp")
	}
	if l.ExpiresAt != 0 && l.ExpiresAt <= l.CreatedAt {
		return errors.New("share link expiry must follow creation")
	}
	switch l.Kind {
	case ShareKindWrapYear:
		if l.Year == 0 || l.Year > 9999 || l.Month != 0 {
			return errors.New("wrap_year share link requires valid year and zero month")
		}
	case ShareKindWrapMonth:
		if l.Year == 0 || l.Year > 9999 || l.Month < 1 || l.Month > 12 {
			return errors.New("wrap_month share link requires valid year and month 1..12")
		}
	case ShareKindFavorites:
		if l.Year != 0 || l.Month != 0 {
			return errors.New("favorites share link must have zero year and month")
		}
	}
	return nil
}

func (s UserShelf) Validate() error {
	if s.Slot >= 64 || strings.TrimSpace(s.Name) == "" {
		return errors.New("invalid shelf slot or name")
	}
	return nil
}
