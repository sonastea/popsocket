package popsocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sonastea/popsocket/pkg/db"
)

type SessionStore interface {
	Find(ctx context.Context, sid string) (Session, error)
	IsValid(ctx context.Context, sid string, userID int32) (bool, error)
	UserFromDiscordID(ctx context.Context, discordID string) (int32, error)
}

type sessionStore struct {
	db db.DB
}

type User struct {
	DiscordID *string `json:"discordId,omitempty"`
	ID        int32   `json:"id,omitempty"`
}

type Passport struct {
	User User `json:"user"`
}

type SessionData struct {
	Passport Passport `json:"passport"`
}

type Session struct {
	ExpiresAt time.Time   `json:"expiresAt"`
	Data      SessionData `json:"data"`
	SID       string      `json:"sid"`
}

const (
	SESSION_EXPIRED        = "session has expired, please log in again"
	SESSION_ERROR          = "unexpected error with your session, please log in again"
	SESSION_UNAUTHORIZED   = "unauthorized: missing or invalid session"
	SESSION_MISSING_COOKIE = "missing session cookie in request headers"
)

// NewSessionStore creates a new instance of sessionStore.
func NewSessionStore(db db.DB) *sessionStore {
	return &sessionStore{db: db}
}

// Find queries the database for a session matching the sid and populates
// the context with the client's userIDKey and discordIDKey.
func (ss *sessionStore) Find(ctx context.Context, sid string) (Session, error) {
	var session Session
	var jsonData []byte

	query := `SELECT s.sid, s.data, s."expiresAt" FROM "Session" s WHERE s.sid = $1`
	err := ss.db.QueryRow(ctx, query, sid).Scan(&session.SID, &jsonData, &session.ExpiresAt)
	if err != nil {
		if db.IsNoRows(err) {
			// A missing session is expected for stale or invalid cookies,
			// not a server fault worth logging at error level.
			return Session{}, errors.New(SESSION_UNAUTHORIZED)
		}
		Logger().Error(fmt.Sprintf("%+v", err))
		return Session{}, err
	}

	if time.Now().After(session.ExpiresAt) {
		return Session{}, errors.New(SESSION_EXPIRED)
	}

	err = json.Unmarshal(jsonData, &session.Data)
	if err != nil {
		Logger().Error(fmt.Sprintf("SessionStore.Find Unmarshal Error: %s", err.Error()))
		return Session{}, errors.New(SESSION_ERROR)
	}

	return session, nil
}

// IsValid reports whether the session exists, hasn't expired and
// belongs to a user that isn't banned.
func (ss *sessionStore) IsValid(ctx context.Context, sid string, userID int32) (bool, error) {
	var expiresAt time.Time
	var banned bool

	query := `SELECT s."expiresAt", u.status = 'BANNED'
		FROM "Session" s JOIN "User" u ON u.id = $2 WHERE s.sid = $1`
	err := ss.db.QueryRow(ctx, query, sid, userID).Scan(&expiresAt, &banned)
	if err != nil {
		if db.IsNoRows(err) {
			return false, nil // Consider a missing session or user as invalid.
		}
		Logger().Debug(fmt.Sprintf("%+v", err))
		return false, err
	}

	return !banned && time.Now().Before(expiresAt), nil
}

// UserFromDiscordID finds the client's user id to fulfill the client's id field.
// Every client has a local account with kpopppop regardless of the user's login method.
// Therefore, we use client.ID() because their userID should always be present.
func (ss *sessionStore) UserFromDiscordID(ctx context.Context, discordID string) (int32, error) {
	var userID int32
	query := `SELECT "userId" FROM "DiscordUser" WHERE "discordId" = $1`

	err := ss.db.QueryRow(ctx, query, discordID).Scan(&userID)
	if err != nil {
		return 0, errors.New(SESSION_UNAUTHORIZED)
	}

	return userID, nil
}
