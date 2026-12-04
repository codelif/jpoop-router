package store

import (
	"context"
	"database/sql"
	"net"
	"strconv"
	"strings"
	"time"
)

// Client is a downstream device seen on the LAN.
type Client struct {
	MAC         string `json:"mac"`
	Hostname    string `json:"hostname"`
	Label       string `json:"label,omitempty"`
	IP          string `json:"ip"`
	FirstSeenAt int64  `json:"first_seen_at"`
	LastSeenAt  int64  `json:"last_seen_at"`
	Blocked     bool   `json:"blocked"`

	// DailyLimit is this device's own allowance in bytes. Nil takes the site
	// default; zero means it is never capped.
	DailyLimit *int64 `json:"daily_limit"`
	// Uncapped exempts the device from the allowance while remembering
	// whatever DailyLimit was set alongside it.
	Uncapped bool `json:"uncapped"`

	// RateDown and RateUp cap the device's speed in bits per second; nil is
	// no cap.
	RateDown *int64 `json:"rate_down"`
	RateUp   *int64 `json:"rate_up"`

	// Live rates, filled from the daemon's in-memory counters rather than
	// the database.
	RxBps int64 `json:"rx_bps"`
	TxBps int64 `json:"tx_bps"`

	TodayRx int64 `json:"today_rx"`
	TodayTx int64 `json:"today_tx"`
	Online  bool  `json:"online"`

	// Derived from the allowance policy rather than stored, and filled in
	// where the policy is known — see the snapshot builder. LimitBytes is
	// zero when the device is uncapped.
	LimitBytes    int64 `json:"limit_bytes"`
	OverAllowance bool  `json:"over_allowance"`
}

// Lease is one DHCP lease as read from the server's lease file.
type Lease struct {
	MAC       string
	IP        string
	Hostname  string
	ExpiresAt int64
}

// NormalizeMAC lowercases and validates a hardware address so the same device
// cannot appear twice under different spellings.
func NormalizeMAC(value string) string {
	parsed, err := net.ParseMAC(strings.TrimSpace(value))
	if err != nil {
		return ""
	}
	return parsed.String()
}

// ObserveLeases records the currently leased devices, inserting newly seen
// ones and refreshing the rest.
func (s *Store) ObserveLeases(ctx context.Context, leases []Lease) error {
	if len(leases) == 0 {
		return nil
	}
	now := s.unix()
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, lease := range leases {
			mac := NormalizeMAC(lease.MAC)
			if mac == "" {
				continue
			}
			hostname := Clean(lease.Hostname, 64)
			if hostname == "" || hostname == "*" {
				hostname = "unknown"
			}
			// Hostname and address are refreshed on every observation, but
			// first_seen_at is deliberately never overwritten: it is what
			// distinguishes a device that has been here for months from one
			// that appeared five minutes ago.
			_, err := tx.ExecContext(ctx, `
				INSERT INTO clients(mac, hostname, ip, first_seen_at, last_seen_at)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(mac) DO UPDATE SET
					hostname = excluded.hostname,
					ip = excluded.ip,
					last_seen_at = excluded.last_seen_at`,
				mac, hostname, Clean(lease.IP, 45), now, now)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// ClientDelta is per-device traffic measured since the previous sample.
type ClientDelta struct {
	MAC string
	Rx  int64
	Tx  int64
}

// AddClientUsage accumulates per-device daily traffic.
func (s *Store) AddClientUsage(ctx context.Context, deltas []ClientDelta, at time.Time) error {
	if len(deltas) == 0 {
		return nil
	}
	day := Day(at)
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, delta := range deltas {
			if delta.Rx == 0 && delta.Tx == 0 {
				continue
			}
			mac := NormalizeMAC(delta.MAC)
			if mac == "" {
				continue
			}
			// A device can send traffic before its lease file entry is
			// flushed, so make sure the parent row exists first; the foreign
			// key would otherwise reject the usage row.
			now := s.unix()
			_, err := tx.ExecContext(ctx, `
				INSERT INTO clients(mac, hostname, ip, first_seen_at, last_seen_at)
				VALUES (?, 'unknown', '', ?, ?)
				ON CONFLICT(mac) DO UPDATE SET last_seen_at = excluded.last_seen_at`,
				mac, now, now)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO client_usage_daily(mac, day, rx_bytes, tx_bytes)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(mac, day) DO UPDATE SET
					rx_bytes = rx_bytes + excluded.rx_bytes,
					tx_bytes = tx_bytes + excluded.tx_bytes`,
				mac, day, delta.Rx, delta.Tx)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Clients returns devices seen within the given window, busiest first.
func (s *Store) Clients(ctx context.Context, seenWithin time.Duration) ([]Client, error) {
	cutoff := s.now().Add(-seenWithin).Unix()
	today := Day(s.now())

	rows, err := s.db.QueryContext(ctx, `
		SELECT c.mac, c.hostname, c.label, c.ip, c.first_seen_at, c.last_seen_at,
			c.blocked, c.daily_limit_bytes, c.uncapped, c.rate_down_bps, c.rate_up_bps,
			COALESCE(u.rx_bytes, 0), COALESCE(u.tx_bytes, 0)
		FROM clients c
		LEFT JOIN client_usage_daily u ON u.mac = c.mac AND u.day = ?
		WHERE c.last_seen_at >= ?
		ORDER BY (COALESCE(u.rx_bytes, 0) + COALESCE(u.tx_bytes, 0)) DESC, c.hostname`,
		today, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var clients []Client
	for rows.Next() {
		var (
			client   Client
			label    sql.NullString
			hostname sql.NullString
			ip       sql.NullString
			limit    sql.NullInt64
			down, up sql.NullInt64
		)
		err := rows.Scan(&client.MAC, &hostname, &label, &ip,
			&client.FirstSeenAt, &client.LastSeenAt, &client.Blocked,
			&limit, &client.Uncapped, &down, &up,
			&client.TodayRx, &client.TodayTx)
		if err != nil {
			return nil, err
		}
		client.Hostname = nullString(hostname)
		client.Label = nullString(label)
		client.IP = nullString(ip)
		if limit.Valid {
			value := limit.Int64
			client.DailyLimit = &value
		}
		client.RateDown = nullablePositive(down)
		client.RateUp = nullablePositive(up)
		clients = append(clients, client)
	}
	return clients, rows.Err()
}

// LabelClient sets an operator-assigned name, which survives the DHCP
// hostname changing and is far more useful than "android-3f2a1b".
func (s *Store) LabelClient(ctx context.Context, mac, label, actor string) error {
	normalized := NormalizeMAC(mac)
	if normalized == "" {
		return ErrNotFound
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE clients SET label = ? WHERE mac = ?`, Clean(label, 64), normalized)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return ErrNotFound
		}
		return addEventTx(ctx, tx, s.unix(), LevelInfo, "clients",
			"Labelled "+normalized+" as "+Clean(label, 64), 0, actor)
	})
}

// BlockClient denies or restores a device's access to everything beyond the
// router.
func (s *Store) BlockClient(ctx context.Context, mac string, blocked bool, actor string) error {
	normalized := NormalizeMAC(mac)
	if normalized == "" {
		return ErrNotFound
	}
	verb := "Unblocked "
	if blocked {
		verb = "Blocked "
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE clients SET blocked = ? WHERE mac = ?`, blocked, normalized)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return ErrNotFound
		}
		// Warning rather than info: this one cuts a device off the network,
		// and an operator reading the log later wants it to stand out.
		return addEventTx(ctx, tx, s.unix(), LevelWarning, "clients",
			verb+normalized, 0, actor)
	})
}

// BlockedMACs lists the devices currently denied forwarding, for the packet
// filter to deny.
func (s *Store) BlockedMACs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT mac FROM clients WHERE blocked = 1 ORDER BY mac`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var macs []string
	for rows.Next() {
		var mac string
		if err := rows.Scan(&mac); err != nil {
			return nil, err
		}
		macs = append(macs, mac)
	}
	return macs, rows.Err()
}

// PruneClients forgets devices not seen for the retention window, along with
// their usage history.
func (s *Store) PruneClients(ctx context.Context, retainDays int) (int64, error) {
	if retainDays <= 0 {
		retainDays = 90
	}
	cutoff := s.unix() - int64(retainDays)*86400
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM clients WHERE last_seen_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// SetClientRates caps a device's speed in bits per second; nil or zero lifts
// that direction's cap.
func (s *Store) SetClientRates(ctx context.Context, mac string, down, up *int64, actor string) error {
	normalized := NormalizeMAC(mac)
	if normalized == "" {
		return ErrNotFound
	}
	down, up = positive(down), positive(up)
	return s.tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE clients SET rate_down_bps = ?, rate_up_bps = ? WHERE mac = ?`,
			nullableLimit(down), nullableLimit(up), normalized)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return ErrNotFound
		}
		return addEventTx(ctx, tx, s.unix(), LevelInfo, "clients",
			"Set the speed of "+normalized+" to "+describeRate(down)+" down, "+
				describeRate(up)+" up", 0, actor)
	})
}

// RatedClient is a device with a speed cap in at least one direction.
type RatedClient struct {
	MAC      string
	Down, Up int64 // bits per second, 0 when that direction is uncapped
}

// RatedClients lists every device with a speed cap, for the shaper.
func (s *Store) RatedClients(ctx context.Context) ([]RatedClient, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT mac, COALESCE(rate_down_bps, 0), COALESCE(rate_up_bps, 0)
		FROM clients
		WHERE rate_down_bps > 0 OR rate_up_bps > 0
		ORDER BY mac`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rated []RatedClient
	for rows.Next() {
		var c RatedClient
		if err := rows.Scan(&c.MAC, &c.Down, &c.Up); err != nil {
			return nil, err
		}
		rated = append(rated, c)
	}
	return rated, rows.Err()
}

func positive(v *int64) *int64 {
	if v == nil || *v <= 0 {
		return nil
	}
	return v
}

func nullablePositive(v sql.NullInt64) *int64 {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	value := v.Int64
	return &value
}

func describeRate(v *int64) string {
	switch {
	case v == nil:
		return "unlimited"
	case *v >= 1e6:
		return strconv.FormatFloat(float64(*v)/1e6, 'f', -1, 64) + " Mbit/s"
	default:
		return strconv.FormatFloat(float64(*v)/1e3, 'f', -1, 64) + " kbit/s"
	}
}
