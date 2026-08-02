package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// LegacyReport summarises what a migration did or would do.
type LegacyReport struct {
	Credentials  int      `json:"credentials"`
	UsageRows    int      `json:"usage_rows"`
	Events       int      `json:"events"`
	RuntimeKeys  int      `json:"runtime_keys"`
	SettingsKeys int      `json:"settings_keys"`
	Warnings     []string `json:"warnings,omitempty"`
	DryRun       bool     `json:"dry_run"`
}

// ImportLegacy migrates the previous implementation's database.
//
// Credential IDs are preserved deliberately. Usage and events reference them,
// and renumbering would either break those references or silently reattribute
// months of traffic to the wrong account — which is precisely the history the
// old schema went to some trouble to keep honest.
//
// Passwords arrive as plaintext, because that is how the old schema stored
// them; they are encrypted on the way in.
func (s *Store) ImportLegacy(ctx context.Context, path string, dryRun bool) (*LegacyReport, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// Read-only and immutable: the old database may still be open by the
	// running Python service, and this must not disturb it or acquire a lock
	// that would.
	legacy, err := sql.Open("sqlite",
		path+"?_pragma=query_only(true)&mode=ro&immutable=1")
	if err != nil {
		return nil, fmt.Errorf("migrate: opening the previous database: %w", err)
	}
	defer legacy.Close()

	if err := legacy.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("migrate: opening the previous database: %w", err)
	}

	report := &LegacyReport{DryRun: dryRun}

	existing, err := s.countCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if existing > 0 && !dryRun {
		return nil, errors.New(
			"migrate: this database already has credentials; " +
				"migration only runs into an empty one")
	}

	credentials, err := readLegacyCredentials(ctx, legacy)
	if err != nil {
		return nil, err
	}
	report.Credentials = len(credentials)

	usage, err := readLegacyUsage(ctx, legacy)
	if err != nil {
		return nil, err
	}
	report.UsageRows = len(usage)

	events, err := readLegacyEvents(ctx, legacy)
	if err != nil {
		return nil, err
	}
	report.Events = len(events)

	runtime, err := readLegacyKeyValue(ctx, legacy, "runtime")
	if err != nil {
		return nil, err
	}
	report.RuntimeKeys = len(runtime)

	settings, err := readLegacyKeyValue(ctx, legacy, "settings")
	if err != nil {
		return nil, err
	}

	if dryRun {
		return report, nil
	}

	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, credential := range credentials {
			sealed, err := s.sealer.Seal(credential.password, credential.username)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO credentials
					(id, username, secret, enabled, archived, position,
					 created_at, updated_at, last_attempt_at, last_success_at,
					 last_failure_at, last_status, last_error)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				credential.id, credential.username, sealed,
				credential.enabled, credential.archived, credential.position,
				credential.createdAt, credential.updatedAt,
				nullableInt(credential.lastAttempt), nullableInt(credential.lastSuccess),
				nullableInt(credential.lastFailure),
				credential.lastStatus, nullableText(credential.lastError))
			if err != nil {
				return fmt.Errorf("migrate: credential %q: %w", credential.username, err)
			}
		}

		for _, row := range usage {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO usage_daily(credential_id, day, rx_bytes, tx_bytes)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(credential_id, day) DO UPDATE SET
					rx_bytes = excluded.rx_bytes, tx_bytes = excluded.tx_bytes`,
				row.credentialID, row.day, row.rx, row.tx)
			if err != nil {
				return fmt.Errorf("migrate: usage for %s: %w", row.day, err)
			}
		}

		for _, event := range events {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO events(created_at, level, component, message, credential_id, actor)
				VALUES (?, ?, ?, ?, ?, ?)`,
				event.createdAt, event.level, event.component, event.message,
				nullableInt(event.credentialID), nullableText(event.actor))
			if err != nil {
				return fmt.Errorf("migrate: event: %w", err)
			}
		}

		// Runtime values carry the active credential and the WAN counter
		// baseline. Without them the first sample after migration would treat
		// the entire lifetime counter as one interval's traffic.
		for key, value := range runtime {
			if err := setRuntimeTx(ctx, tx, key, value); err != nil {
				return err
			}
		}

		// The old schema called the egress setting vpn_mode, with "auto"
		// meaning tunnelled.
		if mode, ok := settings["vpn_mode"]; ok {
			translated := "xray"
			if mode == "native" {
				translated = "native"
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO settings(key, value) VALUES ('egress_mode', ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, translated)
			if err != nil {
				return err
			}
			report.SettingsKeys++
		}

		return addEventTx(ctx, tx, s.unix(), LevelInfo, "system",
			fmt.Sprintf("Migrated %d credentials and %d usage rows from the previous database",
				len(credentials), len(usage)), 0, "migration")
	})
	if err != nil {
		return report, err
	}
	return report, nil
}

func (s *Store) countCredentials(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM credentials`).Scan(&count)
	return count, err
}

type legacyCredential struct {
	id          int64
	username    string
	password    string
	enabled     int
	archived    int
	position    int
	createdAt   int64
	updatedAt   int64
	lastAttempt sql.NullInt64
	lastSuccess sql.NullInt64
	lastFailure sql.NullInt64
	lastStatus  string
	lastError   sql.NullString
}

func readLegacyCredentials(ctx context.Context, db *sql.DB) ([]legacyCredential, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, username, password, enabled, archived, position,
		       created_at, updated_at, last_attempt_at, last_success_at,
		       last_failure_at, last_status, last_error
		FROM credentials ORDER BY position, id`)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading credentials: %w", err)
	}
	defer rows.Close()

	var credentials []legacyCredential
	for rows.Next() {
		var c legacyCredential
		err := rows.Scan(&c.id, &c.username, &c.password, &c.enabled, &c.archived,
			&c.position, &c.createdAt, &c.updatedAt, &c.lastAttempt, &c.lastSuccess,
			&c.lastFailure, &c.lastStatus, &c.lastError)
		if err != nil {
			return nil, err
		}
		credentials = append(credentials, c)
	}
	return credentials, rows.Err()
}

type legacyUsage struct {
	credentialID int64
	day          string
	rx           int64
	tx           int64
}

func readLegacyUsage(ctx context.Context, db *sql.DB) ([]legacyUsage, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT credential_id, day, rx_bytes, tx_bytes FROM usage_daily`)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading usage: %w", err)
	}
	defer rows.Close()

	var usage []legacyUsage
	for rows.Next() {
		var row legacyUsage
		if err := rows.Scan(&row.credentialID, &row.day, &row.rx, &row.tx); err != nil {
			return nil, err
		}
		usage = append(usage, row)
	}
	return usage, rows.Err()
}

type legacyEvent struct {
	createdAt    int64
	level        string
	component    string
	message      string
	credentialID sql.NullInt64
	actor        sql.NullString
}

func readLegacyEvents(ctx context.Context, db *sql.DB) ([]legacyEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT created_at, level, component, message, credential_id, actor
		FROM events ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading events: %w", err)
	}
	defer rows.Close()

	var events []legacyEvent
	for rows.Next() {
		var event legacyEvent
		err := rows.Scan(&event.createdAt, &event.level, &event.component,
			&event.message, &event.credentialID, &event.actor)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func readLegacyKeyValue(ctx context.Context, db *sql.DB, table string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM `+table)
	if err != nil {
		// Neither table is essential to a working migration.
		return map[string]string{}, nil
	}
	defer rows.Close()

	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		values[key] = value
	}
	return values, rows.Err()
}

func nullableInt(value sql.NullInt64) any {
	if !value.Valid || value.Int64 == 0 {
		return nil
	}
	return value.Int64
}

func nullableText(value sql.NullString) any {
	if !value.Valid || value.String == "" {
		return nil
	}
	return value.String
}
