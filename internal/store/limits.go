package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Limits are the site's default daily allowances.
//
// They arrive from the configuration rather than being read from here, so this
// package stays free of a config import — the same arrangement PinCredential
// uses for the file browser's account. A zero in any field means uncapped,
// which is what an operator writing "0" in the file asked for.
type Limits struct {
	// Credential is what one captive account may carry in a local day.
	Credential int64
	// Client is what one downstream device may move in a local day.
	Client int64
	// LowUsage is the allowance on an account's low-usage day, before the
	// window below opens.
	LowUsage int64
	// WindowStart and WindowEnd bound the hours an account is not to be used
	// at all on one of its low-usage days, in minutes since local midnight.
	WindowStart int
	WindowEnd   int
}

// LowUsageState is how a low-usage day is constraining an account right now.
type LowUsageState string

// The three periods of a low-usage day. Empty is the ordinary case: not a
// low-usage day, or one whose window has closed for the evening.
const (
	LowUsageNone LowUsageState = ""
	// LowUsageRestrained is before the window opens: a small allowance, and
	// tried last, but usable.
	LowUsageRestrained LowUsageState = "restrained"
	// LowUsageBlackout is inside the window: not to be used at all, and signed
	// out if this router is holding its session.
	//
	// This is stronger than a zero allowance on purpose. The gateway grants one
	// session per account, so an account the router stays signed in with is one
	// its owner cannot sign in with — spending nothing on it would still lock
	// them out of their own account for the whole lab.
	LowUsageBlackout LowUsageState = "blackout"
)

// SetLimits records the site's default allowances.
//
// Called once at startup, alongside PinCredential. The zero value enforces
// nothing, which is what tests that do not care about allowances get.
func (s *Store) SetLimits(limits Limits) { s.limits = limits }

// Limits returns the site's default allowances.
func (s *Store) Limits() Limits { return s.limits }

// weekdayNames are the spellings stored in credentials.low_usage_days, indexed
// by time.Weekday.
var weekdayNames = [7]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseDays reads a stored low-usage day list.
//
// Unrecognised and duplicate entries are dropped rather than rejected: this
// parses a column, and a row that somehow holds nonsense should cost the
// router a forgotten restriction, not a login loop it cannot escape. The
// result comes back in week order whatever order the column was in, so this
// and FormatDays are inverses of each other.
func ParseDays(stored string) []time.Weekday {
	seen := [7]bool{}
	for field := range strings.SplitSeq(stored, ",") {
		name := strings.ToLower(strings.TrimSpace(field))
		for index, candidate := range weekdayNames {
			if name == candidate {
				seen[index] = true
			}
		}
	}
	var days []time.Weekday
	for index, present := range seen {
		if present {
			days = append(days, time.Weekday(index))
		}
	}
	return days
}

// FormatDays renders a low-usage day list for storage, in week order.
func FormatDays(days []time.Weekday) string {
	seen := [7]bool{}
	for _, day := range days {
		if day >= 0 && day < 7 {
			seen[day] = true
		}
	}
	var names []string
	for index, present := range seen {
		if present {
			names = append(names, weekdayNames[index])
		}
	}
	return strings.Join(names, ",")
}

// ParseDayNames converts names supplied by an operator into weekdays,
// refusing anything it does not recognise.
//
// Unlike ParseDays this one is strict, because it is reading a request rather
// than a column: a typo in the console should say so instead of quietly
// leaving a lab day unset.
func ParseDayNames(names []string) ([]time.Weekday, error) {
	var days []time.Weekday
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		matched := false
		for index, candidate := range weekdayNames {
			if name == candidate {
				days = append(days, time.Weekday(index))
				matched = true
				break
			}
		}
		if !matched {
			return nil, errors.New(
				"a low-usage day must be one of sun, mon, tue, wed, thu, fri, sat")
		}
	}
	return days, nil
}

// LowUsageToday reports whether now falls on one of the given days.
func LowUsageToday(days []time.Weekday, now time.Time) bool {
	return slices.Contains(days, now.Local().Weekday())
}

// smallerCap returns the tighter of two allowances, treating 0 as no cap.
//
// Plain min would make an uncapped allowance the tightest one there is, which
// is the opposite of what it means.
func smallerCap(a, b int64) int64 {
	switch {
	case a <= 0:
		return max(b, 0)
	case b <= 0:
		return a
	default:
		return min(a, b)
	}
}

// CredentialLimit resolves what one account may carry right now, and what a
// low-usage day is doing to it.
//
// The three periods are described on config.LimitsConfig. The one worth
// repeating here is the middle: inside the window the limit is reported as -1
// rather than 0, because 0 already means "no cap at all" everywhere else in
// this package and the two must not be confused. Callers should read the state
// rather than the number to decide whether an account may be used.
func (s *Store) CredentialLimit(cred Credential, now time.Time) (limit int64, state LowUsageState) {
	base := s.limits.Credential
	if cred.DailyLimit != nil {
		base = max(*cred.DailyLimit, 0)
	}
	if !LowUsageToday(ParseDays(cred.LowUsageDays), now) {
		return base, LowUsageNone
	}

	local := now.Local()
	minutes := local.Hour()*60 + local.Minute()
	switch {
	case minutes < s.limits.WindowStart:
		return smallerCap(s.limits.LowUsage, base), LowUsageRestrained
	case minutes < s.limits.WindowEnd:
		return LimitUnusable, LowUsageBlackout
	default:
		return base, LowUsageNone
	}
}

// LimitUnusable is the allowance of an account that must not be used at all,
// as distinct from 0, which means it may be used without limit.
const LimitUnusable int64 = -1

// Usable reports whether an account may be signed in with right now.
func (state LowUsageState) Usable() bool { return state != LowUsageBlackout }

// applyAllowance fills a credential's derived allowance fields.
//
// Every query that returns a Credential goes through here, so that a row read
// by the console and the same row read by the login loop cannot disagree about
// whether it may be used.
func (s *Store) applyAllowance(cred *Credential, spent int64, now time.Time) {
	cred.LimitBytes, cred.LowUsage = s.CredentialLimit(*cred, now)
	cred.LowUsageToday = LowUsageToday(ParseDays(cred.LowUsageDays), now)
	cred.AllowanceSpent = cred.LimitBytes > 0 && spent >= cred.LimitBytes
}

// Available reports whether the login loop may reach for this account.
//
// Two quite different reasons to say no — the day's allowance is gone, or its
// owner is in a lab — and neither is a fault, so both are read from here
// rather than inferred from a status the account does not have.
func (c Credential) Available() bool {
	return !c.AllowanceSpent && c.LowUsage.Usable()
}

// ClientLimit resolves what one device may move today, 0 when it is uncapped.
func (s *Store) ClientLimit(client Client) int64 {
	if client.Uncapped {
		return 0
	}
	if client.DailyLimit != nil {
		return max(*client.DailyLimit, 0)
	}
	return s.limits.Client
}

// SetCredentialLimits records an account's own allowance and low-usage days.
//
// A nil limit restores the site default; 0 means this account is never capped.
func (s *Store) SetCredentialLimits(ctx context.Context, id int64, limit *int64, days []time.Weekday, actor string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		cred, err := credentialTx(ctx, tx, id)
		if err != nil {
			return err
		}
		now := s.unix()
		if _, err := tx.ExecContext(ctx, `
			UPDATE credentials
			SET daily_limit_bytes = ?, low_usage_days = ?, updated_at = ?
			WHERE id = ?`,
			nullableLimit(limit), FormatDays(days), now, id); err != nil {
			return err
		}
		return addEventTx(ctx, tx, now, LevelInfo, "admin",
			"Set the allowance for "+cred.Username+" to "+describeLimit(limit)+
				describeDays(days), id, actor)
	})
}

// SetClientLimits records a device's own allowance.
//
// A nil limit restores the site default; uncapped exempts the device from the
// cap entirely while remembering whatever number was set alongside it.
func (s *Store) SetClientLimits(ctx context.Context, mac string, limit *int64, uncapped bool, actor string) error {
	normalized := NormalizeMAC(mac)
	if normalized == "" {
		return ErrNotFound
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE clients SET daily_limit_bytes = ?, uncapped = ?
			WHERE mac = ?`, nullableLimit(limit), boolToInt(uncapped), normalized)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return ErrNotFound
		}
		description := describeLimit(limit)
		if uncapped {
			description = "never capped"
		}
		return addEventTx(ctx, tx, s.unix(), LevelInfo, "clients",
			"Set the allowance for "+normalized+" to "+description, 0, actor)
	})
}

// CredentialSpentToday returns what one account has carried so far today.
func (s *Store) CredentialSpentToday(ctx context.Context, id int64) (int64, error) {
	var spent sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT rx_bytes + tx_bytes FROM usage_daily
		WHERE credential_id = ? AND day = ?`, id, Day(s.now())).Scan(&spent)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return spent.Int64, err
}

// CappedMACs lists devices that have spent today's allowance.
//
// Derived from the current local day's usage rather than from a flag, so it
// empties itself at midnight with nothing scheduled to make that happen — and
// so raising a device's allowance takes effect on the next reading rather than
// needing whatever set the flag to come back and clear it.
func (s *Store) CappedMACs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.mac, c.daily_limit_bytes, u.rx_bytes + u.tx_bytes
		FROM clients c
		JOIN client_usage_daily u ON u.mac = c.mac AND u.day = ?
		WHERE c.uncapped = 0
		ORDER BY c.mac`, Day(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var macs []string
	for rows.Next() {
		var (
			mac   string
			limit sql.NullInt64
			spent int64
		)
		if err := rows.Scan(&mac, &limit, &spent); err != nil {
			return nil, err
		}
		allowance := s.limits.Client
		if limit.Valid {
			allowance = max(limit.Int64, 0)
		}
		if allowance > 0 && spent >= allowance {
			macs = append(macs, mac)
		}
	}
	return macs, rows.Err()
}

// nullableLimit renders an optional override for storage, where NULL means
// "take the site default".
func nullableLimit(limit *int64) any {
	if limit == nil {
		return nil
	}
	return max(*limit, 0)
}

// describeLimit words an allowance for the audit log, which an operator reads
// long after they have forgotten which of the three states they chose.
func describeLimit(limit *int64) string {
	switch {
	case limit == nil:
		return "the site default"
	case *limit <= 0:
		return "no cap"
	default:
		return formatBytes(*limit)
	}
}

// formatBytes renders a size the way the console does, so an event and the
// page it came from quote the same number. Decimal, because that is the
// convention every party that bills for a quota uses.
func formatBytes(value int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB"}
	scaled, unit := float64(value), 0
	for scaled >= 1000 && unit < len(units)-1 {
		scaled /= 1000
		unit++
	}
	if unit == 0 {
		return strconv.FormatInt(value, 10) + " B"
	}
	return strconv.FormatFloat(scaled, 'f', 1, 64) + " " + units[unit]
}

func describeDays(days []time.Weekday) string {
	if len(days) == 0 {
		return ""
	}
	return ", low-usage on " + FormatDays(days)
}
