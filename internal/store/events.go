package store

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
)

// Event severity levels.
const (
	LevelInfo    = "info"
	LevelWarning = "warning"
	LevelError   = "error"
)

// Event is one entry in the audit and health log.
type Event struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"created_at"`
	Level     string `json:"level"`
	Component string `json:"component"`
	Message   string `json:"message"`
	Username  string `json:"username,omitempty"`
	Actor     string `json:"actor,omitempty"`
}

var whitespace = regexp.MustCompile(`\s+`)

// Clean collapses whitespace and truncates, so a multi-line portal error or a
// hostile hostname cannot smear the log or blow up a row.
func Clean(value string, limit int) string {
	if value == "" {
		return ""
	}
	value = whitespace.ReplaceAllString(value, " ")
	value = strings.TrimSpace(value)
	if len(value) > limit {
		// Trim to a rune boundary so truncation cannot emit invalid UTF-8.
		value = strings.ToValidUTF8(value[:limit], "")
	}
	return value
}

// AddEvent records an event.
func (s *Store) AddEvent(ctx context.Context, level, component, message string, credentialID int64, actor string) error {
	return addEventTx(ctx, s.db, s.unix(), level, component, message, credentialID, actor)
}

func addEventTx(ctx context.Context, db execer, at int64, level, component, message string, credentialID int64, actor string) error {
	var credential any
	if credentialID > 0 {
		credential = credentialID
	}
	var recordedActor any
	if cleaned := Clean(actor, 100); cleaned != "" {
		recordedActor = cleaned
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO events(created_at, level, component, message, credential_id, actor)
		VALUES (?, ?, ?, ?, ?, ?)`,
		at, level, component, Clean(message, 300), credential, recordedActor)
	return err
}

// Transition records an event only when a tracked value actually changes.
//
// The health loop evaluates the same conditions every few seconds; logging
// unconditionally would bury the moments that matter under thousands of
// identical lines. Only edges are interesting.
func (s *Store) Transition(ctx context.Context, key, value, level, component, message string) (changed bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		previous, err := runtimeTx(ctx, tx, key, "")
		if err != nil {
			return err
		}
		if err := setRuntimeTx(ctx, tx, key, value); err != nil {
			return err
		}
		// An unset key is the daemon's first observation, not a transition:
		// treating it as one would log a burst of noise at every restart.
		if previous == "" || previous == value {
			return nil
		}
		changed = true
		return addEventTx(ctx, tx, s.unix(), level, component, message, 0, "")
	})
	return changed, err
}

// Events returns the most recent events, newest first.
func (s *Store) Events(ctx context.Context, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.created_at, e.level, e.component, e.message, e.actor, c.username
		FROM events e
		LEFT JOIN credentials c ON c.id = e.credential_id
		ORDER BY e.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var (
			event    Event
			actor    sql.NullString
			username sql.NullString
		)
		err := rows.Scan(&event.ID, &event.CreatedAt, &event.Level,
			&event.Component, &event.Message, &actor, &username)
		if err != nil {
			return nil, err
		}
		event.Actor = nullString(actor)
		event.Username = nullString(username)
		events = append(events, event)
	}
	return events, rows.Err()
}

// EventsSince returns events newer than the given ID, oldest first, for the
// console's live stream to catch up without refetching the whole log.
func (s *Store) EventsSince(ctx context.Context, afterID int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.created_at, e.level, e.component, e.message, e.actor, c.username
		FROM events e
		LEFT JOIN credentials c ON c.id = e.credential_id
		WHERE e.id > ?
		ORDER BY e.id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var (
			event    Event
			actor    sql.NullString
			username sql.NullString
		)
		err := rows.Scan(&event.ID, &event.CreatedAt, &event.Level,
			&event.Component, &event.Message, &actor, &username)
		if err != nil {
			return nil, err
		}
		event.Actor = nullString(actor)
		event.Username = nullString(username)
		events = append(events, event)
	}
	return events, rows.Err()
}

// PruneEvents deletes events older than the retention window and returns how
// many rows went away.
func (s *Store) PruneEvents(ctx context.Context, retainDays int) (int64, error) {
	if retainDays <= 0 {
		retainDays = 90
	}
	cutoff := s.unix() - int64(retainDays)*86400
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM events WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
