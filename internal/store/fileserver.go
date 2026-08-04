package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PinCredential names the credential the file browser reads with.
//
// The pin lives here rather than being checked by the caller because it is an
// invariant of the credential set, and its siblings — "at least one credential
// must remain enabled", "a credential holding the portal session cannot be
// archived" — already live beside the operations they constrain. A check made
// in a handler is a check that the next handler forgets.
//
// Empty unpins, which is what a site with no router-authenticated host has.
func (s *Store) PinCredential(username string) {
	s.pinned = Clean(username, 128)
}

// Pinned returns the pinned username, empty when none is set.
func (s *Store) Pinned() string { return s.pinned }

// errPinned explains why a credential cannot be taken away.
//
// It names the consequence rather than the mechanism: the operator changing a
// credential is not thinking about the file browser, and "this is pinned" does
// not tell them what breaks.
func (s *Store) errPinned(verb string) error {
	return fmt.Errorf(
		"%s is the account the file browser reads %s with; %s it would leave "+
			"the browser unable to open anything. Point fileserver.account at "+
			"another credential first",
		s.pinned, "fileserver", verb)
}

// checkPinnedTx refuses a change that would take the file browser's account
// out of service.
func (s *Store) checkPinnedTx(ctx context.Context, tx *sql.Tx, id int64, verb string) error {
	if s.pinned == "" {
		return nil
	}
	var username string
	err := tx.QueryRowContext(ctx,
		`SELECT username FROM credentials WHERE id = ?`, id).Scan(&username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if username == s.pinned {
		return s.errPinned(verb)
	}
	return nil
}

// NamedLogin returns one credential with its password decrypted, by username.
//
// This is the only way the file browser's account reaches the console process,
// and it is deliberately narrow: it takes a username rather than returning a
// set, so a compromised console cannot walk the credential pool by calling it
// repeatedly with different arguments — the daemon supplies the name from its
// own configuration, not from the request.
func (s *Store) NamedLogin(ctx context.Context, username string) (LoginCandidate, error) {
	username = Clean(username, 128)
	if username == "" {
		return LoginCandidate{}, errors.New("a username is required")
	}

	var (
		cred      Credential
		attempt   sql.NullInt64
		success   sql.NullInt64
		failure   sql.NullInt64
		lastError sql.NullString
		secret    []byte
	)
	row := s.db.QueryRowContext(ctx, `
		SELECT `+credentialColumns+`, c.secret
		FROM credentials c
		WHERE c.username = ? AND c.archived = 0`, username)
	err := row.Scan(
		&cred.ID, &cred.Username, &cred.Enabled, &cred.Archived, &cred.Position,
		&cred.CreatedAt, &cred.UpdatedAt, &attempt, &success, &failure,
		&cred.LastStatus, &lastError, &secret,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return LoginCandidate{}, ErrNotFound
	}
	if err != nil {
		return LoginCandidate{}, err
	}
	cred.LastAttemptAt = nullInt(attempt)
	cred.LastSuccessAt = nullInt(success)
	cred.LastFailureAt = nullInt(failure)
	cred.LastError = nullString(lastError)

	password, err := s.sealer.Open(secret, cred.Username)
	if err != nil {
		return LoginCandidate{}, fmt.Errorf("credential %q: %w", cred.Username, err)
	}
	return LoginCandidate{Credential: cred, Password: password}, nil
}

// FileserverUsage is what the browser served on one day.
type FileserverUsage struct {
	Day  string `json:"day"`
	Host string `json:"host"`
	// Relayed is true for bytes that left the campus through the relay, which
	// are the only ones that cost uplink quota.
	Relayed  bool  `json:"relayed"`
	Bytes    int64 `json:"bytes"`
	Requests int64 `json:"requests"`
}

// AddFileserverUsage folds a batch of served bytes into the daily totals.
//
// Called on a flush interval rather than per request: a download is one row's
// worth of information however many times the counter ticks during it, and the
// database tolerates exactly one writer.
func (s *Store) AddFileserverUsage(ctx context.Context, entries []FileserverUsage) error {
	if len(entries) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.unix()
		for _, entry := range entries {
			if entry.Bytes <= 0 && entry.Requests <= 0 {
				continue
			}
			day := entry.Day
			if day == "" {
				day = Day(s.now())
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO fileserver_usage_daily
					(day, host, relayed, bytes, requests, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(day, host, relayed) DO UPDATE SET
					bytes      = bytes + excluded.bytes,
					requests   = requests + excluded.requests,
					updated_at = excluded.updated_at`,
				day, Clean(entry.Host, 64), boolToInt(entry.Relayed),
				entry.Bytes, entry.Requests, now)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// FileserverRelayedToday returns the bytes served over the relay so far today,
// across every host.
//
// The daemon hands this to the console at startup so a restart does not reset
// the day's budget — the counter is aggregated in memory between flushes, and
// without this a console that restarted at noon would spend the allowance
// twice.
func (s *Store) FileserverRelayedToday(ctx context.Context) (int64, error) {
	var total sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT SUM(bytes) FROM fileserver_usage_daily
		WHERE day = ? AND relayed = 1`, Day(s.now())).Scan(&total)
	if err != nil {
		return 0, err
	}
	return total.Int64, nil
}

// FileserverUsageDays returns per-day totals, most recent first.
func (s *Store) FileserverUsageDays(ctx context.Context, limit int) ([]FileserverUsage, error) {
	if limit <= 0 || limit > 400 {
		limit = 60
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT day, host, relayed, bytes, requests
		FROM fileserver_usage_daily
		ORDER BY day DESC, host
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var usage []FileserverUsage
	for rows.Next() {
		var entry FileserverUsage
		var relayed int
		if err := rows.Scan(&entry.Day, &entry.Host, &relayed,
			&entry.Bytes, &entry.Requests); err != nil {
			return nil, err
		}
		entry.Relayed = relayed != 0
		usage = append(usage, entry)
	}
	return usage, rows.Err()
}

// PruneFileserverUsage drops daily rows older than the retention window,
// alongside the other pruners the daemon runs every six hours.
func (s *Store) PruneFileserverUsage(ctx context.Context, keepDays int) error {
	if keepDays <= 0 {
		keepDays = 120
	}
	cutoff := Day(s.now().AddDate(0, 0, -keepDays))
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM fileserver_usage_daily WHERE day < ?`, cutoff)
	return err
}
