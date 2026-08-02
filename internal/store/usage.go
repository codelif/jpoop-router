package store

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

// Runtime keys owned by WAN accounting.
const (
	RuntimeWANBootID   = "wan_boot_id"
	RuntimeWANRxBytes  = "wan_rx_bytes"
	RuntimeWANTxBytes  = "wan_tx_bytes"
	RuntimeWANSampleAt = "wan_sample_at"
	RuntimeWANRxBps    = "wan_rx_bps"
	RuntimeWANTxBps    = "wan_tx_bps"
	RuntimeWANUp       = "wan_available"
)

// Counters is a point-in-time reading of an interface's byte counters.
type Counters struct {
	Rx int64
	Tx int64
	// BootID identifies the running kernel. Interface counters restart at
	// zero on reboot and on driver reload, so a delta is only meaningful
	// when it is measured against a reading from the same boot.
	BootID string
	At     time.Time
}

// UsageDelta is the traffic attributed by one sample.
type UsageDelta struct {
	Rx       int64 `json:"rx"`
	Tx       int64 `json:"tx"`
	RxBps    int64 `json:"rx_bps"`
	TxBps    int64 `json:"tx_bps"`
	Rebooted bool  `json:"rebooted"`
}

// SampleWAN records a WAN counter reading, attributing the delta since the
// previous reading to whichever credential currently holds the portal session.
//
// A counter that moved backwards, or a reading from a different boot, yields a
// zero delta rather than a bogus one: a wrapped or reset counter would
// otherwise be charged as a huge burst of traffic.
func (s *Store) SampleWAN(ctx context.Context, counters Counters) (UsageDelta, error) {
	var delta UsageDelta

	err := s.tx(ctx, func(tx *sql.Tx) error {
		previousBoot, err := runtimeTx(ctx, tx, RuntimeWANBootID, "")
		if err != nil {
			return err
		}
		previousRx, err := runtimeInt(ctx, tx, RuntimeWANRxBytes, counters.Rx)
		if err != nil {
			return err
		}
		previousTx, err := runtimeInt(ctx, tx, RuntimeWANTxBytes, counters.Tx)
		if err != nil {
			return err
		}
		now := counters.At.Unix()
		previousAt, err := runtimeInt(ctx, tx, RuntimeWANSampleAt, now)
		if err != nil {
			return err
		}

		sameBoot := previousBoot == "" || previousBoot == counters.BootID
		monotonic := counters.Rx >= previousRx && counters.Tx >= previousTx
		delta.Rebooted = previousBoot != "" && previousBoot != counters.BootID

		if sameBoot && monotonic && previousBoot != "" {
			delta.Rx = counters.Rx - previousRx
			delta.Tx = counters.Tx - previousTx
		}

		elapsed := max(now-previousAt, 1)
		delta.RxBps = delta.Rx * 8 / elapsed
		delta.TxBps = delta.Tx * 8 / elapsed

		if delta.Rx > 0 || delta.Tx > 0 {
			active, err := runtimeTx(ctx, tx, RuntimeActiveCredential, "")
			if err != nil {
				return err
			}
			if id, convErr := strconv.ParseInt(active, 10, 64); convErr == nil && id > 0 {
				// The foreign key would reject a vanished credential, so
				// check rather than let the whole sample fail.
				var exists int
				err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM credentials WHERE id = ?`, id).Scan(&exists)
				if err != nil {
					return err
				}
				if exists > 0 {
					_, err = tx.ExecContext(ctx, `
						INSERT INTO usage_daily(credential_id, day, rx_bytes, tx_bytes)
						VALUES (?, ?, ?, ?)
						ON CONFLICT(credential_id, day) DO UPDATE SET
							rx_bytes = rx_bytes + excluded.rx_bytes,
							tx_bytes = tx_bytes + excluded.tx_bytes`,
						id, Day(counters.At), delta.Rx, delta.Tx)
					if err != nil {
						return err
					}
				}
			}
		}

		for key, value := range map[string]string{
			RuntimeWANBootID:   counters.BootID,
			RuntimeWANRxBytes:  strconv.FormatInt(counters.Rx, 10),
			RuntimeWANTxBytes:  strconv.FormatInt(counters.Tx, 10),
			RuntimeWANSampleAt: strconv.FormatInt(now, 10),
			RuntimeWANRxBps:    strconv.FormatInt(delta.RxBps, 10),
			RuntimeWANTxBps:    strconv.FormatInt(delta.TxBps, 10),
			RuntimeWANUp:       "1",
		} {
			if err := setRuntimeTx(ctx, tx, key, value); err != nil {
				return err
			}
		}

		if delta.Rebooted {
			return addEventTx(ctx, tx, now, LevelInfo, "usage",
				"WAN counters restarted after reboot", 0, "")
		}
		return nil
	})
	return delta, err
}

// MarkWANUnavailable records that the uplink counters could not be read.
func (s *Store) MarkWANUnavailable(ctx context.Context) error {
	return s.SetRuntime(ctx, RuntimeWANUp, "0")
}

// UsageRow is one day's traffic for one credential.
type UsageRow struct {
	Day      string `json:"day"`
	Username string `json:"username"`
	RxBytes  int64  `json:"rx_bytes"`
	TxBytes  int64  `json:"tx_bytes"`
}

// Usage returns daily per-credential totals, newest first.
func (s *Store) Usage(ctx context.Context, limit int) ([]UsageRow, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.day, c.username, u.rx_bytes, u.tx_bytes
		FROM usage_daily u
		JOIN credentials c ON c.id = u.credential_id
		ORDER BY u.day DESC, c.position, c.id
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var usage []UsageRow
	for rows.Next() {
		var row UsageRow
		if err := rows.Scan(&row.Day, &row.Username, &row.RxBytes, &row.TxBytes); err != nil {
			return nil, err
		}
		usage = append(usage, row)
	}
	return usage, rows.Err()
}

// Sample is a one-minute rollup of router telemetry.
type Sample struct {
	At            int64 `json:"at"`
	RxBps         int64 `json:"rx_bps"`
	TxBps         int64 `json:"tx_bps"`
	SignalDBm     int64 `json:"signal_dbm,omitempty"`
	LatencyUs     int64 `json:"latency_us,omitempty"`
	TemperatureMC int64 `json:"temperature_mc,omitempty"`
}

// AddSample stores a one-minute rollup.
//
// The per-second series the dashboard animates lives in memory in the daemon;
// persisting it would be a great deal of disk churn for data nobody reads
// after the page closes.
func (s *Store) AddSample(ctx context.Context, sample Sample) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO samples(at, rx_bps, tx_bps, signal_dbm, latency_us, temperature_mc)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(at) DO UPDATE SET
			rx_bps = excluded.rx_bps, tx_bps = excluded.tx_bps,
			signal_dbm = excluded.signal_dbm, latency_us = excluded.latency_us,
			temperature_mc = excluded.temperature_mc`,
		sample.At, sample.RxBps, sample.TxBps,
		nullable(sample.SignalDBm), nullable(sample.LatencyUs),
		nullable(sample.TemperatureMC))
	return err
}

// Samples returns rollups newer than since, oldest first.
func (s *Store) Samples(ctx context.Context, since time.Time, limit int) ([]Sample, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1440
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT at, rx_bps, tx_bps, signal_dbm, latency_us, temperature_mc
		FROM samples WHERE at >= ? ORDER BY at ASC LIMIT ?`, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var samples []Sample
	for rows.Next() {
		var (
			sample      Sample
			signal      sql.NullInt64
			latency     sql.NullInt64
			temperature sql.NullInt64
		)
		err := rows.Scan(&sample.At, &sample.RxBps, &sample.TxBps,
			&signal, &latency, &temperature)
		if err != nil {
			return nil, err
		}
		sample.SignalDBm = nullInt(signal)
		sample.LatencyUs = nullInt(latency)
		sample.TemperatureMC = nullInt(temperature)
		samples = append(samples, sample)
	}
	return samples, rows.Err()
}

// PruneSamples drops rollups older than the retention window.
func (s *Store) PruneSamples(ctx context.Context, retainDays int) (int64, error) {
	if retainDays <= 0 {
		retainDays = 14
	}
	cutoff := s.unix() - int64(retainDays)*86400
	result, err := s.db.ExecContext(ctx, `DELETE FROM samples WHERE at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func runtimeInt(ctx context.Context, db execer, key string, fallback int64) (int64, error) {
	raw, err := runtimeTx(ctx, db, key, "")
	if err != nil || raw == "" {
		return fallback, err
	}
	value, convErr := strconv.ParseInt(raw, 10, 64)
	if convErr != nil {
		return fallback, nil
	}
	return value, nil
}

func nullable(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}
