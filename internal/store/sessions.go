package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

// Session is an authenticated console session.
type Session struct {
	ID         string `json:"id"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	ExpiresAt  int64  `json:"expires_at"`
	Source     string `json:"source,omitempty"`
	UserAgent  string `json:"user_agent,omitempty"`
	CSRFToken  string `json:"-"`
}

// ErrSessionInvalid is returned for an unknown, expired, or revoked session.
var ErrSessionInvalid = errors.New("store: session is not valid")

// hashToken derives the stored form of a session token.
//
// The cookie holds the token; the database holds only its hash. A stolen
// database backup therefore cannot be replayed as a live session, exactly as
// with a password digest.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// CreateSession issues a new session, returning the token to place in a
// cookie. The token is never stored and cannot be recovered afterwards.
func (s *Store) CreateSession(ctx context.Context, ttl time.Duration, source, userAgent string) (token string, session Session, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", Session{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)

	csrf := make([]byte, 32)
	if _, err := rand.Read(csrf); err != nil {
		return "", Session{}, err
	}

	now := s.now()
	session = Session{
		ID:         hashToken(token),
		CreatedAt:  now.Unix(),
		LastSeenAt: now.Unix(),
		ExpiresAt:  now.Add(ttl).Unix(),
		Source:     Clean(source, 64),
		UserAgent:  Clean(userAgent, 160),
		CSRFToken:  base64.RawURLEncoding.EncodeToString(csrf),
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO sessions(id, created_at, last_seen_at, expires_at, source, user_agent, csrf_token)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		session.ID, session.CreatedAt, session.LastSeenAt, session.ExpiresAt,
		session.Source, session.UserAgent, session.CSRFToken)
	if err != nil {
		return "", Session{}, err
	}
	return token, session, nil
}

// LookupSession validates a token and refreshes its last-seen time.
//
// idleTimeout expires a session that has simply been left open, independent of
// its absolute lifetime, so an abandoned browser tab on a shared machine stops
// being a way in.
func (s *Store) LookupSession(ctx context.Context, token string, idleTimeout time.Duration) (Session, error) {
	if token == "" {
		return Session{}, ErrSessionInvalid
	}
	id := hashToken(token)
	now := s.now()

	var session Session
	var source, userAgent sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, created_at, last_seen_at, expires_at, source, user_agent, csrf_token
		FROM sessions WHERE id = ?`, id).Scan(
		&session.ID, &session.CreatedAt, &session.LastSeenAt, &session.ExpiresAt,
		&source, &userAgent, &session.CSRFToken)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionInvalid
	}
	if err != nil {
		return Session{}, err
	}
	session.Source = nullString(source)
	session.UserAgent = nullString(userAgent)

	if now.Unix() >= session.ExpiresAt {
		s.RevokeSession(ctx, id)
		return Session{}, ErrSessionInvalid
	}
	if idleTimeout > 0 && now.Sub(time.Unix(session.LastSeenAt, 0)) > idleTimeout {
		s.RevokeSession(ctx, id)
		return Session{}, ErrSessionInvalid
	}

	// Only write when the timestamp would actually move, so an open dashboard
	// polling every second does not turn into a write per second.
	if now.Unix() > session.LastSeenAt {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE sessions SET last_seen_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
			return Session{}, err
		}
		session.LastSeenAt = now.Unix()
	}
	return session, nil
}

// CheckCSRF compares a submitted CSRF token against the session's, in constant
// time.
func (session Session) CheckCSRF(submitted string) bool {
	if session.CSRFToken == "" || submitted == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(session.CSRFToken), []byte(submitted)) == 1
}

// SessionID returns the stored ID a raw token maps to, so a caller can tell
// whether an ID from Sessions names its own session without ever being handed
// another session's token.
func (s *Store) SessionID(token string) string {
	if token == "" {
		return ""
	}
	return hashToken(token)
}

// RevokeSession deletes one session by its stored ID.
func (s *Store) RevokeSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// RevokeSessionToken deletes the session identified by a raw token.
func (s *Store) RevokeSessionToken(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	return s.RevokeSession(ctx, hashToken(token))
}

// RevokeAllSessions signs every console session out. Called on password
// change, and available to the operator directly.
func (s *Store) RevokeAllSessions(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM sessions`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Sessions lists live sessions so the operator can see what else is signed in.
func (s *Store) Sessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, created_at, last_seen_at, expires_at, source, user_agent
		FROM sessions WHERE expires_at > ? ORDER BY last_seen_at DESC`, s.unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var (
			session   Session
			source    sql.NullString
			userAgent sql.NullString
		)
		err := rows.Scan(&session.ID, &session.CreatedAt, &session.LastSeenAt,
			&session.ExpiresAt, &source, &userAgent)
		if err != nil {
			return nil, err
		}
		session.Source = nullString(source)
		session.UserAgent = nullString(userAgent)
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

// PruneSessions deletes expired sessions.
func (s *Store) PruneSessions(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE expires_at < ?`, s.unix())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
