package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Credential status values recorded after each login attempt.
//
// These mirror the captive outcomes one for one. The column is free-form TEXT,
// so adding a status needs no migration: rows written before it existed simply
// keep the status they were written with.
const (
	StatusUnknown       = "unknown"
	StatusWorking       = "working"
	StatusRejected      = "rejected"
	StatusQuotaExceeded = "quota_exceeded"
	StatusTimeExpired   = "time_expired"
	StatusSessionLimit  = "session_limit"
	StatusAccountLocked = "account_locked"
	StatusNetworkError  = "network_error"
	StatusPortalError   = "portal_error"
)

// Runtime keys owned by the captive subsystem.
const (
	RuntimeActiveCredential    = "active_credential_id"
	RuntimePreferredCredential = "preferred_credential_id"
	RuntimeSessionStartedAt    = "session_started_at"
)

// Credential is one captive portal login, without its password.
type Credential struct {
	ID            int64  `json:"id"`
	Username      string `json:"username"`
	Enabled       bool   `json:"enabled"`
	Archived      bool   `json:"archived"`
	Position      int    `json:"position"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	LastAttemptAt int64  `json:"last_attempt_at"`
	LastSuccessAt int64  `json:"last_success_at"`
	LastFailureAt int64  `json:"last_failure_at"`
	LastStatus    string `json:"last_status"`
	LastError     string `json:"last_error"`

	// DailyLimit is this account's own allowance in bytes. Nil takes the site
	// default; zero means it is never capped.
	DailyLimit *int64 `json:"daily_limit"`
	// LowUsageDays are the weekdays its owner needs it themselves, stored as
	// "mon,wed". See CredentialLimit for what that costs the router.
	LowUsageDays string `json:"low_usage_days"`

	TodayRx    int64 `json:"today_rx"`
	TodayTx    int64 `json:"today_tx"`
	LifetimeRx int64 `json:"lifetime_rx"`
	LifetimeTx int64 `json:"lifetime_tx"`

	// The four fields below are derived from the allowance policy rather than
	// stored, and are filled in where the policy is known — the snapshot
	// builder, for the same reason CooldownUntil is.
	//
	// LimitBytes is the allowance in force right now: zero when uncapped, and
	// LimitUnusable when the account is inside a low-usage window and must not
	// be used at all.
	LimitBytes int64 `json:"limit_bytes"`
	// LowUsageToday says today is one of this account's low-usage days,
	// whatever the hour; LowUsage says what that means at this moment.
	LowUsageToday  bool          `json:"low_usage_today"`
	LowUsage       LowUsageState `json:"low_usage"`
	AllowanceSpent bool          `json:"allowance_spent"`

	// CooldownUntil is when this credential becomes eligible again, or zero if
	// it already is. It is derived from the retry policy rather than stored,
	// and is filled in where the policy is known — see the snapshot builder.
	// Without it the console cannot explain why a healthy-looking account is
	// being skipped, which is most of what an operator wants to know.
	CooldownUntil int64 `json:"cooldown_until"`
}

const credentialColumns = `
	c.id, c.username, c.enabled, c.archived, c.position,
	c.created_at, c.updated_at, c.last_attempt_at, c.last_success_at,
	c.last_failure_at, c.last_status, c.last_error,
	c.daily_limit_bytes, c.low_usage_days`

// credentialDest returns scan targets for credentialColumns and a function
// that folds the nullable ones into the struct once the row has been read.
//
// Every query over these columns goes through here. They used to each carry
// their own copy of the destination list, which meant adding a column was a
// five-place edit where missing one produced a scan-arity panic at runtime and
// nothing at all at compile time. Callers that select extra columns append
// their own targets to the returned slice.
func credentialDest(cred *Credential) ([]any, func()) {
	var (
		attempt   sql.NullInt64
		success   sql.NullInt64
		failure   sql.NullInt64
		limit     sql.NullInt64
		lastError sql.NullString
	)
	dest := []any{
		&cred.ID, &cred.Username, &cred.Enabled, &cred.Archived, &cred.Position,
		&cred.CreatedAt, &cred.UpdatedAt, &attempt, &success, &failure,
		&cred.LastStatus, &lastError, &limit, &cred.LowUsageDays,
	}
	return dest, func() {
		cred.LastAttemptAt = nullInt(attempt)
		cred.LastSuccessAt = nullInt(success)
		cred.LastFailureAt = nullInt(failure)
		cred.LastError = nullString(lastError)
		if limit.Valid {
			value := limit.Int64
			cred.DailyLimit = &value
		}
	}
}

func scanCredential(scan func(...any) error) (Credential, error) {
	var cred Credential
	dest, finish := credentialDest(&cred)
	if err := scan(dest...); err != nil {
		return Credential{}, err
	}
	finish()
	return cred, nil
}

// Credentials returns every non-archived credential with usage totals and the
// allowance in force attached.
//
// The allowance is resolved here rather than left to callers because this
// query already has today's spend in hand, and because a Credential that
// answers "what is my limit" differently depending on who asked for it is a
// bug waiting to happen. The cooldown is the exception: that one needs the
// retry policy from the configuration, which this package deliberately cannot
// see.
func (s *Store) Credentials(ctx context.Context) ([]Credential, error) {
	now := s.now()
	today := Day(now)
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+credentialColumns+`,
			COALESCE(t.rx_bytes, 0), COALESCE(t.tx_bytes, 0),
			COALESCE(l.rx_bytes, 0), COALESCE(l.tx_bytes, 0)
		FROM credentials c
		LEFT JOIN usage_daily t
			ON t.credential_id = c.id AND t.day = ?
		LEFT JOIN (
			SELECT credential_id, SUM(rx_bytes) rx_bytes, SUM(tx_bytes) tx_bytes
			FROM usage_daily GROUP BY credential_id
		) l ON l.credential_id = c.id
		WHERE c.archived = 0
		ORDER BY c.position, c.id`, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var credentials []Credential
	for rows.Next() {
		var cred Credential
		dest, finish := credentialDest(&cred)
		dest = append(dest,
			&cred.TodayRx, &cred.TodayTx, &cred.LifetimeRx, &cred.LifetimeTx)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		finish()
		s.applyAllowance(&cred, cred.TodayRx+cred.TodayTx, now)
		credentials = append(credentials, cred)
	}
	return credentials, rows.Err()
}

// Credential returns one credential by ID, with today's spend and the
// allowance in force attached.
func (s *Store) Credential(ctx context.Context, id int64) (Credential, error) {
	now := s.now()
	var cred Credential
	row := s.db.QueryRowContext(ctx, `
		SELECT `+credentialColumns+`,
			COALESCE(u.rx_bytes, 0), COALESCE(u.tx_bytes, 0)
		FROM credentials c
		LEFT JOIN usage_daily u ON u.credential_id = c.id AND u.day = ?
		WHERE c.id = ?`, Day(now), id)

	dest, finish := credentialDest(&cred)
	err := row.Scan(append(dest, &cred.TodayRx, &cred.TodayTx)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, ErrNotFound
	}
	if err != nil {
		return Credential{}, err
	}
	finish()
	s.applyAllowance(&cred, cred.TodayRx+cred.TodayTx, now)
	return cred, nil
}

// LoginCandidate is a credential paired with its decrypted password, handed to
// a captive driver for a login attempt.
type LoginCandidate struct {
	Credential
	Password string
}

// LoginOrder returns the enabled credentials to try, starting from the
// preferred one and wrapping around.
//
// Starting at the last credential that worked matters: captive portals commonly
// bind a session to one account, and cycling from the top every time would keep
// re-authenticating as a different user and churning the session.
//
// Two things bend that order. An account inside its low-usage window goes to
// the back, because its owner is in a lab and the router should reach for
// anything else first. An account that has spent today's allowance stays in the
// list with AllowanceSpent set rather than being dropped, so the caller can
// tell "every account is spent" — a state that ends at midnight — apart from
// "there are no accounts", which is a configuration fault.
func (s *Store) LoginOrder(ctx context.Context) ([]LoginCandidate, error) {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+credentialColumns+`, c.secret,
			COALESCE(u.rx_bytes, 0) + COALESCE(u.tx_bytes, 0)
		FROM credentials c
		LEFT JOIN usage_daily u ON u.credential_id = c.id AND u.day = ?
		WHERE c.enabled = 1 AND c.archived = 0
		ORDER BY c.position, c.id`, Day(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		candidates []LoginCandidate
		sealed     [][]byte
	)
	for rows.Next() {
		var (
			cred   Credential
			secret []byte
			spent  int64
		)
		dest, finish := credentialDest(&cred)
		if err := rows.Scan(append(dest, &secret, &spent)...); err != nil {
			return nil, err
		}
		finish()

		s.applyAllowance(&cred, spent, now)
		candidates = append(candidates, LoginCandidate{Credential: cred})
		sealed = append(sealed, secret)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	for i := range candidates {
		password, err := s.sealer.Open(sealed[i], candidates[i].Username)
		if err != nil {
			return nil, fmt.Errorf("credential %q: %w", candidates[i].Username, err)
		}
		candidates[i].Password = password
	}

	preferred, err := s.Runtime(ctx, RuntimePreferredCredential, "")
	if err != nil {
		return nil, err
	}
	wanted := int64(0)
	if preferred != "" {
		wanted, _ = strconv.ParseInt(preferred, 10, 64)
	}

	// Partition first, then rotate inside the ordinary group only. Rotating
	// the combined list instead would let a preferred account drag itself back
	// to the front on the very day it is meant to be left alone.
	//
	// A restrained account is deferred but still offered, because using it
	// sparingly is the point. One inside its window goes to the very back and
	// is left for Available to refuse — kept in the list for the same reason a
	// spent one is, so that "every account is waiting", which ends by itself,
	// stays distinguishable from "there are no accounts", which does not.
	var ordinary, restrained, blackout []LoginCandidate
	for _, candidate := range candidates {
		switch candidate.LowUsage {
		case LowUsageBlackout:
			blackout = append(blackout, candidate)
		case LowUsageRestrained:
			restrained = append(restrained, candidate)
		default:
			ordinary = append(ordinary, candidate)
		}
	}
	ordered := append(rotateTo(ordinary, wanted), rotateTo(restrained, wanted)...)
	return append(ordered, blackout...), nil
}

// rotateTo moves the named credential to the front, wrapping the rest around
// it. An id that is not in the slice leaves the order alone.
func rotateTo(candidates []LoginCandidate, id int64) []LoginCandidate {
	if id == 0 || len(candidates) == 0 {
		return candidates
	}
	start := slices.IndexFunc(candidates, func(c LoginCandidate) bool { return c.ID == id })
	if start <= 0 {
		return candidates
	}
	return append(candidates[start:], candidates[:start]...)
}

// SaveCredentialRequest describes a create-or-update.
type SaveCredentialRequest struct {
	// ID is zero to create.
	ID int64
	// Username is immutable after creation.
	Username string
	// Password is left unchanged on update when empty.
	Password string
	Enabled  bool
}

// SaveCredential creates or updates a credential.
//
// Usernames are immutable because usage history is attributed to them:
// renaming would silently relabel past traffic. Replacing an account means
// archiving the old entry and adding a new one, which keeps both histories.
func (s *Store) SaveCredential(ctx context.Context, req SaveCredentialRequest, actor string) (int64, error) {
	username := Clean(req.Username, 128)
	if username == "" {
		return 0, errors.New("username is required")
	}
	if len(req.Password) > 512 {
		return 0, errors.New("password is too long")
	}

	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.unix()

		if req.ID == 0 {
			if req.Password == "" {
				return errors.New("a password is required for a new credential")
			}
			sealed, err := s.sealer.Seal(req.Password, username)
			if err != nil {
				return err
			}
			var position int
			err = tx.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(position), 0) + 1 FROM credentials`).Scan(&position)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `
				INSERT INTO credentials
					(username, secret, enabled, position, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)`,
				username, sealed, boolToInt(req.Enabled), position, now, now)
			if err != nil {
				if isUniqueViolation(err) {
					return fmt.Errorf("a credential named %q already exists", username)
				}
				return err
			}
			if id, err = result.LastInsertId(); err != nil {
				return err
			}
			return addEventTx(ctx, tx, now, LevelInfo, "admin",
				"Added credential "+username, id, actor)
		}

		existing, err := credentialTx(ctx, tx, req.ID)
		if err != nil {
			return err
		}
		if username != existing.Username {
			return errors.New(
				"usernames are immutable so usage history stays attributable; " +
					"archive this credential and add a replacement instead")
		}
		if existing.Enabled && !req.Enabled {
			enabled, err := enabledCountTx(ctx, tx)
			if err != nil {
				return err
			}
			if enabled <= 1 {
				return errors.New("at least one credential must remain enabled")
			}
			if err := s.checkPinnedTx(ctx, tx, existing.ID, "disabling"); err != nil {
				return err
			}
		}

		id = existing.ID
		if req.Password != "" {
			sealed, err := s.sealer.Seal(req.Password, username)
			if err != nil {
				return err
			}
			// A new password invalidates whatever the portal last told us
			// about this account, including any quota or rejection cooldown.
			_, err = tx.ExecContext(ctx, `
				UPDATE credentials
				SET secret = ?, enabled = ?, updated_at = ?,
					last_status = ?, last_error = NULL, last_failure_at = NULL
				WHERE id = ?`,
				sealed, boolToInt(req.Enabled), now, StatusUnknown, id)
			if err != nil {
				return err
			}
		} else {
			_, err = tx.ExecContext(ctx,
				`UPDATE credentials SET enabled = ?, updated_at = ? WHERE id = ?`,
				boolToInt(req.Enabled), now, id)
			if err != nil {
				return err
			}
		}
		return addEventTx(ctx, tx, now, LevelInfo, "admin",
			"Updated credential "+username, id, actor)
	})
	return id, err
}

// SetCredentialEnabled enables or disables a credential.
func (s *Store) SetCredentialEnabled(ctx context.Context, id int64, enabled bool, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cred, err := credentialTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if cred.Enabled == enabled {
			return nil
		}
		if !enabled {
			count, err := enabledCountTx(ctx, tx)
			if err != nil {
				return err
			}
			if count <= 1 {
				return errors.New("at least one credential must remain enabled")
			}
			if err := s.checkPinnedTx(ctx, tx, id, "disabling"); err != nil {
				return err
			}
		}
		now := s.unix()
		_, err = tx.ExecContext(ctx,
			`UPDATE credentials SET enabled = ?, updated_at = ? WHERE id = ?`,
			boolToInt(enabled), now, id)
		if err != nil {
			return err
		}
		verb := "Disabled"
		if enabled {
			verb = "Enabled"
		}
		return addEventTx(ctx, tx, now, LevelInfo, "admin",
			verb+" credential "+cred.Username, id, actor)
	})
}

// ArchiveCredential retires a credential while preserving its usage history.
func (s *Store) ArchiveCredential(ctx context.Context, id int64, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cred, err := credentialTx(ctx, tx, id)
		if err != nil {
			return err
		}
		active, err := runtimeTx(ctx, tx, RuntimeActiveCredential, "")
		if err != nil {
			return err
		}
		if active == strconv.FormatInt(id, 10) {
			return errors.New(
				"this credential holds the current portal session; " +
					"switch to another one before archiving it")
		}
		if cred.Enabled {
			count, err := enabledCountTx(ctx, tx)
			if err != nil {
				return err
			}
			if count <= 1 {
				return errors.New("at least one credential must remain enabled")
			}
		}
		if err := s.checkPinnedTx(ctx, tx, id, "archiving"); err != nil {
			return err
		}
		now := s.unix()
		_, err = tx.ExecContext(ctx, `
			UPDATE credentials SET archived = 1, enabled = 0, updated_at = ?
			WHERE id = ?`, now, id)
		if err != nil {
			return err
		}
		return addEventTx(ctx, tx, now, LevelWarning, "admin",
			"Archived credential "+cred.Username, id, actor)
	})
}

// ArchivedCredentials returns the retired credentials, newest first.
//
// Archiving used to be a one-way door: an archived row left every query in
// this file and there was no way to see it again, let alone bring it back.
func (s *Store) ArchivedCredentials(ctx context.Context) ([]Credential, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+credentialColumns+`,
			0, 0,
			COALESCE(l.rx_bytes, 0), COALESCE(l.tx_bytes, 0)
		FROM credentials c
		LEFT JOIN (
			SELECT credential_id, SUM(rx_bytes) rx_bytes, SUM(tx_bytes) tx_bytes
			FROM usage_daily GROUP BY credential_id
		) l ON l.credential_id = c.id
		WHERE c.archived = 1
		ORDER BY c.updated_at DESC, c.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	credentials := []Credential{}
	for rows.Next() {
		var cred Credential
		dest, finish := credentialDest(&cred)
		dest = append(dest,
			&cred.TodayRx, &cred.TodayTx, &cred.LifetimeRx, &cred.LifetimeTx)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		finish()
		credentials = append(credentials, cred)
	}
	return credentials, rows.Err()
}

// RestoreCredential returns an archived credential to the rotation.
//
// It comes back disabled and last in the order: it left for a reason, and
// rejoining silently at its old position could hand it the session before
// anyone has looked at it.
func (s *Store) RestoreCredential(ctx context.Context, id int64, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var (
			username string
			archived bool
		)
		err := tx.QueryRowContext(ctx,
			`SELECT username, archived FROM credentials WHERE id = ?`, id).Scan(&username, &archived)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !archived {
			return errors.New("this credential is already in the rotation")
		}

		var position int
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(position), 0) + 1 FROM credentials`).Scan(&position); err != nil {
			return err
		}
		now := s.unix()
		_, err = tx.ExecContext(ctx, `
			UPDATE credentials
			SET archived = 0, enabled = 0, position = ?, updated_at = ?,
				last_status = ?, last_error = NULL, last_failure_at = NULL
			WHERE id = ?`, position, now, StatusUnknown, id)
		if err != nil {
			return err
		}
		return addEventTx(ctx, tx, now, LevelInfo, "admin",
			"Restored credential "+username, id, actor)
	})
}

// ReorderCredentials rewrites the whole login order in one transaction.
//
// The console drags rows around, which produces a new order rather than a
// sequence of swaps; sending it as one write means the list cannot be observed
// half-reordered. The submitted set must match the rotation exactly, so a
// stale page — one that still lists a credential archived in another tab —
// is rejected rather than quietly dropping it to the end.
func (s *Store) ReorderCredentials(ctx context.Context, ids []int64, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM credentials WHERE archived = 0`)
		if err != nil {
			return err
		}
		defer rows.Close()

		current := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			current[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}

		seen := map[int64]bool{}
		for _, id := range ids {
			if !current[id] || seen[id] {
				return errors.New(
					"the order does not match the current rotation; reload and try again")
			}
			seen[id] = true
		}
		if len(seen) != len(current) {
			return errors.New(
				"the order does not match the current rotation; reload and try again")
		}

		// Park everything out of the way first. Positions carry no uniqueness
		// constraint today, but renumbering in place would still walk through
		// states where two rows share one, and this costs a single statement.
		if _, err := tx.ExecContext(ctx,
			`UPDATE credentials SET position = -position - 1 WHERE archived = 0`); err != nil {
			return err
		}
		now := s.unix()
		for index, id := range ids {
			if _, err := tx.ExecContext(ctx,
				`UPDATE credentials SET position = ?, updated_at = ? WHERE id = ?`,
				index+1, now, id); err != nil {
				return err
			}
		}
		return addEventTx(ctx, tx, now, LevelInfo, "admin",
			"Reordered the login rotation", 0, actor)
	})
}

// ClearActiveCredential forgets which credential holds the portal session.
//
// Called once the session has actually been ended upstream, so that nothing
// keeps attributing traffic — or a healthy status — to an account that is no
// longer signed in.
func (s *Store) ClearActiveCredential(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, key := range []string{RuntimeActiveCredential, RuntimeSessionStartedAt} {
			if err := setRuntimeTx(ctx, tx, key, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// MoveCredential shifts a credential one step earlier or later in the order.
func (s *Store) MoveCredential(ctx context.Context, id int64, up bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cred, err := credentialTx(ctx, tx, id)
		if err != nil {
			return err
		}
		comparison, order := "<", "DESC"
		if !up {
			comparison, order = ">", "ASC"
		}
		var (
			otherID       int64
			otherPosition int
		)
		err = tx.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT id, position FROM credentials
			WHERE archived = 0 AND position %s ?
			ORDER BY position %s LIMIT 1`, comparison, order),
			cred.Position).Scan(&otherID, &otherPosition)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // already at the end; not an error
		}
		if err != nil {
			return err
		}
		// A temporary sentinel avoids tripping any future uniqueness
		// constraint on position during the swap.
		if _, err := tx.ExecContext(ctx,
			`UPDATE credentials SET position = -1 WHERE id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE credentials SET position = ? WHERE id = ?`, cred.Position, otherID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE credentials SET position = ? WHERE id = ?`, otherPosition, id)
		return err
	})
}

// PreferCredential nominates the credential to try first at the next login.
func (s *Store) PreferCredential(ctx context.Context, id int64, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cred, err := credentialTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !cred.Enabled {
			return errors.New("enable the credential before preferring it")
		}
		if err := setRuntimeTx(ctx, tx, RuntimePreferredCredential,
			strconv.FormatInt(id, 10)); err != nil {
			return err
		}
		return addEventTx(ctx, tx, s.unix(), LevelInfo, "admin",
			"Set "+cred.Username+" as the next login preference", id, actor)
	})
}

// RecordAttempt timestamps a login attempt about to be made.
func (s *Store) RecordAttempt(ctx context.Context, id int64) error {
	now := s.unix()
	_, err := s.db.ExecContext(ctx,
		`UPDATE credentials SET last_attempt_at = ?, updated_at = ? WHERE id = ?`,
		now, now, id)
	return err
}

// RecordSuccess marks a credential as the one now holding the portal session.
func (s *Store) RecordSuccess(ctx context.Context, id int64) (switched bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.unix()
		_, err := tx.ExecContext(ctx, `
			UPDATE credentials
			SET last_success_at = ?, updated_at = ?, last_status = ?, last_error = NULL
			WHERE id = ?`, now, now, StatusWorking, id)
		if err != nil {
			return err
		}
		previous, err := runtimeTx(ctx, tx, RuntimeActiveCredential, "")
		if err != nil {
			return err
		}
		current := strconv.FormatInt(id, 10)
		switched = previous != current

		for key, value := range map[string]string{
			RuntimeActiveCredential:    current,
			RuntimePreferredCredential: current,
			RuntimeSessionStartedAt:    strconv.FormatInt(now, 10),
		} {
			if err := setRuntimeTx(ctx, tx, key, value); err != nil {
				return err
			}
		}
		return nil
	})
	return switched, err
}

// RecordFailure stores the portal's verdict on a failed attempt.
func (s *Store) RecordFailure(ctx context.Context, id int64, status, message string) error {
	now := s.unix()
	_, err := s.db.ExecContext(ctx, `
		UPDATE credentials
		SET last_failure_at = ?, updated_at = ?, last_status = ?, last_error = ?
		WHERE id = ?`, now, now, status, Clean(message, 300), id)
	return err
}

// TouchActive refreshes the active credential's status after a probe confirms
// the session is still up, without disturbing its first-success timestamp.
func (s *Store) TouchActive(ctx context.Context) error {
	active, err := s.Runtime(ctx, RuntimeActiveCredential, "")
	if err != nil || active == "" {
		return err
	}
	id, err := strconv.ParseInt(active, 10, 64)
	if err != nil {
		return nil
	}
	now := s.unix()
	// The enabled check is what stops a credential the operator has just
	// switched off from being re-marked "working" by the next probe, in the
	// window before the session has actually been released upstream.
	_, err = s.db.ExecContext(ctx, `
		UPDATE credentials
		SET last_status = ?, last_error = NULL,
			last_success_at = COALESCE(last_success_at, ?), updated_at = ?
		WHERE id = ? AND enabled = 1 AND archived = 0`, StatusWorking, now, now, id)
	return err
}

// RetryPolicy is how long each class of failure is left alone.
//
// Two durations rather than one, because the portal's verdicts fall into
// groups that want opposite treatment and used to get the same one.
type RetryPolicy struct {
	// Account applies to verdicts about the account itself that only a human
	// can clear. Retrying these quickly burns attempts and can trip lockout on
	// the gateway side, so they wait.
	Account time.Duration
	// Transient applies to conditions that can end at any moment — including
	// the gateway's login limit, which ends the instant the other device signs
	// out. These want the shortest wait that is not a busy loop.
	Transient time.Duration
}

// Retryable reports whether a status is one that can clear on its own, and so
// is worth trying again shortly rather than waiting out a penalty.
func Retryable(status string) bool {
	switch status {
	case StatusSessionLimit, StatusNetworkError, StatusPortalError:
		return true
	default:
		return false
	}
}

// Cooldown reports how long remains before a credential should be retried.
//
// Three classes, and the middle one is the reason this is not a single number.
// A gateway saying the account is out of data will say it again in five
// seconds and again in five minutes; the only thing that changes it is the
// portal's own reset, so the account waits until midnight rather than being
// asked several thousand more times today. A gateway saying somebody else is
// signed in is telling us about a condition that ends without anybody doing
// anything, so that one is retried hard. Only a wrong password or a locked
// account — the two a human has to fix — get a long penalty, and they get it
// because hammering them is what trips lockout upstream.
func Cooldown(cred Credential, now time.Time, policy RetryPolicy) time.Duration {
	if cred.LastFailureAt == 0 {
		return 0
	}
	failedAt := time.Unix(cred.LastFailureAt, 0)

	var penalty time.Duration
	switch cred.LastStatus {
	case StatusSessionLimit, StatusNetworkError, StatusPortalError:
		penalty = policy.Transient
	case StatusRejected, StatusAccountLocked:
		penalty = policy.Account
	case StatusQuotaExceeded, StatusTimeExpired:
		// The portal's own allowance, not ours. It resets on the calendar, so
		// a failure recorded on an earlier day tells us nothing about today.
		if Day(failedAt) != Day(now) {
			return 0
		}
		return midnightAfter(now).Sub(now)
	default:
		return 0
	}

	elapsed := now.Sub(failedAt)
	if elapsed >= penalty {
		return 0
	}
	return penalty - elapsed
}

// midnightAfter is the start of the next local day, which is when every
// allowance in this system resets.
func midnightAfter(now time.Time) time.Time {
	local := now.Local()
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0,
		local.Location()).AddDate(0, 0, 1)
}

func credentialTx(ctx context.Context, tx *sql.Tx, id int64) (Credential, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+credentialColumns+` FROM credentials c WHERE c.id = ? AND c.archived = 0`, id)
	cred, err := scanCredential(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, ErrNotFound
	}
	return cred, err
}

func enabledCountTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM credentials WHERE enabled = 1 AND archived = 0`).Scan(&count)
	return count, err
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
