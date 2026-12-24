package model

import (
	"errors"
	"strings"
)

type TokenScope uint8

const (
	ScopeRead TokenScope = 1 << iota
	ScopeWrite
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
	if t.UserID == 0 || t.TokenHash == [32]byte{} || t.Scopes == 0 || t.Scopes & ^(ScopeRead|ScopeWrite) != 0 {
		return errors.New("invalid access token owner, hash, or scope")
	}
	return nil
}

func (s UserShelf) Validate() error {
	if s.Slot >= 64 || strings.TrimSpace(s.Name) == "" {
		return errors.New("invalid shelf slot or name")
	}
	return nil
}
