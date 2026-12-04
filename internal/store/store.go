// Package store owns the router's persistent state: captive credentials,
// per-credential and per-client traffic accounting, the audit event log, and
// console sessions.
//
// Only the privileged daemon opens this database. The console process reaches
// state through the control socket and never holds a handle here, so a flaw in
// the HTTP or TLS stack cannot read a captive password or forge an audit entry.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver; keeps CGO_ENABLED=0 cross-builds
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("store: not found")

// Store is a handle to the router database.
type Store struct {
	db     *sql.DB
	sealer *Sealer
	now    func() time.Time

	// pinned is the username of the credential the file browser reads with,
	// which no operation here may disable or archive. Set once at startup from
	// configuration; see PinCredential.
	pinned string

	// limits are the site's default daily allowances, which per-row overrides
	// are resolved against. Set once at startup; see SetLimits.
	limits Limits
}

// Options configures Open.
type Options struct {
	// Path is the database file.
	Path string
	// Key is the 32-byte column encryption key. Required unless ReadOnly.
	Key []byte
	// Now overrides the clock. Tests set this; production leaves it nil.
	Now func() time.Time
}

// Open opens (creating if absent) the database at the given path and brings
// its schema up to date.
func Open(opts Options) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o700); err != nil {
		return nil, fmt.Errorf("store: state directory: %w", err)
	}

	// _txlock=immediate makes write transactions take the write lock at BEGIN
	// rather than on first write, which turns SQLITE_BUSY deadlocks between
	// the health loop and an operator action into ordinary lock waits.
	dsn := opts.Path + "?_txlock=immediate&_pragma=busy_timeout(10000)" +
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(on)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	// SQLite tolerates exactly one writer. Serialising here is clearer than
	// scattering retry loops through every caller.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	if err := os.Chmod(opts.Path, 0o600); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: securing database: %w", err)
	}

	store := &Store{db: db, now: opts.Now}
	if store.now == nil {
		store.now = time.Now
	}
	if len(opts.Key) > 0 {
		sealer, err := NewSealer(opts.Key)
		if err != nil {
			db.Close()
			return nil, err
		}
		store.sealer = sealer
	}

	if err := store.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying handle for backup and integrity checks.
func (s *Store) DB() *sql.DB { return s.db }

// Now returns the store's clock.
func (s *Store) Now() time.Time { return s.now() }

func (s *Store) unix() int64 { return s.now().Unix() }

// Day renders a timestamp as a local calendar day. Accounting is bucketed by
// local day because that is what a quota reset follows, not UTC midnight.
func Day(at time.Time) string { return at.Local().Format("2006-01-02") }

// migration is one ordered, idempotent schema step.
type migration struct {
	version int
	name    string
	stmts   []string
}

// migrations must only ever be appended to. Editing a released migration would
// leave already-deployed routers on a schema no later migration expects.
var migrations = []migration{
	{
		version: 1,
		name:    "initial",
		stmts: []string{
			`CREATE TABLE credentials (
				id              INTEGER PRIMARY KEY,
				username        TEXT    NOT NULL UNIQUE,
				secret          BLOB    NOT NULL,
				enabled         INTEGER NOT NULL DEFAULT 1,
				archived        INTEGER NOT NULL DEFAULT 0,
				position        INTEGER NOT NULL,
				created_at      INTEGER NOT NULL,
				updated_at      INTEGER NOT NULL,
				last_attempt_at INTEGER,
				last_success_at INTEGER,
				last_failure_at INTEGER,
				last_status     TEXT    NOT NULL DEFAULT 'unknown',
				last_error      TEXT
			)`,
			`CREATE INDEX credentials_active_idx
				ON credentials(archived, enabled, position)`,

			`CREATE TABLE settings (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			)`,
			`CREATE TABLE runtime (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			)`,

			`CREATE TABLE usage_daily (
				credential_id INTEGER NOT NULL REFERENCES credentials(id),
				day           TEXT    NOT NULL,
				rx_bytes      INTEGER NOT NULL DEFAULT 0,
				tx_bytes      INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (credential_id, day)
			)`,
			`CREATE INDEX usage_daily_day_idx ON usage_daily(day DESC)`,

			`CREATE TABLE events (
				id            INTEGER PRIMARY KEY,
				created_at    INTEGER NOT NULL,
				level         TEXT    NOT NULL,
				component     TEXT    NOT NULL,
				message       TEXT    NOT NULL,
				credential_id INTEGER REFERENCES credentials(id),
				actor         TEXT
			)`,
			`CREATE INDEX events_created_at_idx ON events(created_at DESC, id DESC)`,

			// Clients are keyed by MAC because leases and addresses churn but
			// the hardware address is what an operator recognises.
			`CREATE TABLE clients (
				mac           TEXT PRIMARY KEY,
				hostname      TEXT,
				ip            TEXT,
				label         TEXT,
				first_seen_at INTEGER NOT NULL,
				last_seen_at  INTEGER NOT NULL,
				blocked       INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE client_usage_daily (
				mac      TEXT    NOT NULL REFERENCES clients(mac) ON DELETE CASCADE,
				day      TEXT    NOT NULL,
				rx_bytes INTEGER NOT NULL DEFAULT 0,
				tx_bytes INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (mac, day)
			)`,
			`CREATE INDEX client_usage_daily_day_idx ON client_usage_daily(day DESC)`,

			// Server-side sessions make revocation and "sign out everywhere"
			// possible, which a purely stateless signed cookie cannot offer.
			`CREATE TABLE sessions (
				id           TEXT PRIMARY KEY,
				created_at   INTEGER NOT NULL,
				last_seen_at INTEGER NOT NULL,
				expires_at   INTEGER NOT NULL,
				source       TEXT,
				user_agent   TEXT,
				csrf_token   TEXT NOT NULL
			)`,
			`CREATE INDEX sessions_expires_idx ON sessions(expires_at)`,

			// One-minute rollups drive the dashboard's history charts. The
			// live per-second series is kept in memory in the daemon; writing
			// it here would be a pointless amount of disk churn.
			`CREATE TABLE samples (
				at            INTEGER PRIMARY KEY,
				rx_bps        INTEGER NOT NULL DEFAULT 0,
				tx_bps        INTEGER NOT NULL DEFAULT 0,
				signal_dbm    INTEGER,
				latency_us    INTEGER,
				temperature_mc INTEGER
			)`,

			// Deliberately no seed row for egress_mode. The settings table
			// records what an *operator* chose; seeding it here would make
			// the database shadow the configured default forever, so a site
			// configured for direct routing would come up tunnelled on its
			// very first boot. Absence means "nobody has chosen", and the
			// supervisor falls back to the configured mode.
		},
	},
	{
		version: 2,
		name:    "fileserver",
		stmts: []string{
			// What the public file browser served, per day, split by whether
			// it left the campus.
			//
			// The split is the whole point. A LAN client reading a campus file
			// server through this router never touches the uplink: both legs
			// are campus-internal and cost nothing. A visitor arriving through
			// the relay pulls every byte back out over a metered link in the
			// expensive direction. Summing them into one number would hide the
			// only one worth budgeting against.
			`CREATE TABLE fileserver_usage_daily (
				day        TEXT    NOT NULL,
				host       TEXT    NOT NULL,
				relayed    INTEGER NOT NULL,
				bytes      INTEGER NOT NULL DEFAULT 0,
				requests   INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (day, host, relayed)
			)`,
		},
	},
	{
		version: 3,
		name:    "allowances",
		stmts: []string{
			// Three states, and they are all meaningful. NULL takes the site
			// default from the configuration; 0 means this one is never capped;
			// anything else is an override in bytes.
			//
			// The alternative — a single number with 0 meaning "default" —
			// would have left no way to say "never cap this device", which is
			// exactly what the router's owner wants for their own laptop.
			`ALTER TABLE credentials ADD COLUMN daily_limit_bytes INTEGER`,
			`ALTER TABLE clients ADD COLUMN daily_limit_bytes INTEGER`,

			// The weekdays on which this account's owner needs it themselves.
			// Stored as "mon,wed" rather than as a bitmask so that the column
			// still says what it means when the database is opened by hand.
			`ALTER TABLE credentials ADD COLUMN low_usage_days TEXT NOT NULL DEFAULT ''`,

			// Kept separate from a 0 limit so that switching a device back
			// under the cap restores the number the operator had set, rather
			// than making them type it again.
			`ALTER TABLE clients ADD COLUMN uncapped INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		version: 4,
		name:    "link telemetry",
		stmts: []string{
			// times here are unix milliseconds: a hiccup is a few hundred of
			// them, and seconds would round most of it away
			`CREATE TABLE probes (
				id         INTEGER PRIMARY KEY,
				at         INTEGER NOT NULL,
				kind       TEXT    NOT NULL,
				verdict    TEXT    NOT NULL,
				latency_us INTEGER,
				rounds     INTEGER,
				target     TEXT    NOT NULL DEFAULT '',
				detail     TEXT    NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX probes_at ON probes(at)`,
			`CREATE TABLE link_events (
				id     INTEGER PRIMARY KEY,
				at     INTEGER NOT NULL,
				kind   TEXT    NOT NULL,
				detail TEXT    NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX link_events_at ON link_events(at)`,
			// at is the minute's start in unix seconds
			`CREATE TABLE link_minute (
				at            INTEGER PRIMARY KEY,
				signal_avg    INTEGER,
				signal_min    INTEGER,
				gw_sent       INTEGER NOT NULL DEFAULT 0,
				gw_lost       INTEGER NOT NULL DEFAULT 0,
				gw_rtt_avg_us INTEGER,
				gw_rtt_max_us INTEGER,
				tx_retries    INTEGER,
				beacon_loss   INTEGER,
				rx_bitrate    INTEGER,
				tx_bitrate    INTEGER,
				not_ready_s   INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE TABLE outages (
				id         INTEGER PRIMARY KEY,
				kind       TEXT    NOT NULL,
				started_at INTEGER NOT NULL,
				ended_at   INTEGER,
				cause      TEXT    NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX outages_started ON outages(started_at)`,
		},
	},
	{
		version: 5,
		name:    "device rates",
		stmts: []string{
			// bits per second; null is no cap
			`ALTER TABLE clients ADD COLUMN rate_down_bps INTEGER`,
			`ALTER TABLE clients ADD COLUMN rate_up_bps INTEGER`,
		},
	},
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT    NOT NULL,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: migration table: %w", err)
	}

	var current int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current)
	if err != nil {
		return fmt.Errorf("store: reading schema version: %w", err)
	}

	for _, step := range migrations {
		if step.version <= current {
			continue
		}
		// Each migration is one transaction: a failure halfway leaves the
		// schema exactly where it started rather than in an unnamed state.
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: migration %d: %w", step.version, err)
		}
		for _, stmt := range step.stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("store: migration %d (%s): %w", step.version, step.name, err)
			}
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
			step.version, step.name, s.unix())
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("store: recording migration %d: %w", step.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: committing migration %d: %w", step.version, err)
		}
	}
	return nil
}

// SchemaVersion reports the highest applied migration.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var version int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	return version, err
}

// tx runs fn inside a transaction, rolling back on error or panic.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Setting reads a persistent setting, returning fallback when unset.
func (s *Store) Setting(ctx context.Context, key, fallback string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return value, err
}

// SetSetting writes a persistent setting.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Runtime reads a volatile runtime value.
func (s *Store) Runtime(ctx context.Context, key, fallback string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM runtime WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return value, err
}

// SetRuntime writes a volatile runtime value.
func (s *Store) SetRuntime(ctx context.Context, key, value string) error {
	return setRuntimeTx(ctx, s.db, key, value)
}

// RuntimeAll returns every runtime key, for the status snapshot.
func (s *Store) RuntimeAll(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM runtime`)
	if err != nil {
		return nil, err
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

// execer is satisfied by both *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func setRuntimeTx(ctx context.Context, db execer, key, value string) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO runtime(key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func runtimeTx(ctx context.Context, db execer, key, fallback string) (string, error) {
	var value string
	err := db.QueryRowContext(ctx,
		`SELECT value FROM runtime WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return value, err
}

// nullString converts a nullable column to a plain string.
func nullString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}

// nullInt converts a nullable timestamp column to a plain int64.
func nullInt(value sql.NullInt64) int64 {
	if value.Valid {
		return value.Int64
	}
	return 0
}
