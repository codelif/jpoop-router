package store

import (
	"context"
	"database/sql"
	"time"
)

// Probe is one recorded check: the captive probe, the tunnel probe, a login,
// a keepalive.
type Probe struct {
	At        int64  `json:"at"` // unix ms
	Kind      string `json:"kind"`
	Verdict   string `json:"verdict"`
	LatencyUs int64  `json:"latency_us,omitempty"`
	Rounds    int    `json:"rounds,omitempty"`
	Target    string `json:"target,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// LinkEvent is one thing that happened to the uplink.
type LinkEvent struct {
	At     int64  `json:"at"` // unix ms
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// LinkMinute is one minute of uplink quality.
type LinkMinute struct {
	At         int64 `json:"at"` // unix seconds, minute start
	SignalAvg  int64 `json:"signal_avg,omitempty"`
	SignalMin  int64 `json:"signal_min,omitempty"`
	GwSent     int64 `json:"gw_sent"`
	GwLost     int64 `json:"gw_lost"`
	GwRTTAvgUs int64 `json:"gw_rtt_avg_us,omitempty"`
	GwRTTMaxUs int64 `json:"gw_rtt_max_us,omitempty"`
	TxRetries  int64 `json:"tx_retries,omitempty"`
	BeaconLoss int64 `json:"beacon_loss,omitempty"`
	RxBitrate  int64 `json:"rx_bitrate,omitempty"`
	TxBitrate  int64 `json:"tx_bitrate,omitempty"`
	NotReadyS  int64 `json:"not_ready_s"`
}

// Outage is a stretch of time something was broken. EndedAt is zero while it
// still is.
type Outage struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	StartedAt int64  `json:"started_at"` // unix ms
	EndedAt   int64  `json:"ended_at,omitempty"`
	Cause     string `json:"cause,omitempty"`
}

// AddProbe records one check.
func (s *Store) AddProbe(ctx context.Context, probe Probe) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO probes(at, kind, verdict, latency_us, rounds, target, detail)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		probe.At, probe.Kind, probe.Verdict, nullable(probe.LatencyUs),
		nullable(int64(probe.Rounds)), probe.Target, probe.Detail)
	return err
}

// Probes returns checks since the given unix ms, oldest first. a limit keeps
// the newest.
func (s *Store) Probes(ctx context.Context, since int64, limit int) ([]Probe, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
			SELECT at, kind, verdict, latency_us, rounds, target, detail
			FROM probes WHERE at >= ? ORDER BY at DESC LIMIT ?
		) ORDER BY at ASC`, since, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Probe
	for rows.Next() {
		var (
			probe   Probe
			latency sql.NullInt64
			rounds  sql.NullInt64
		)
		if err := rows.Scan(&probe.At, &probe.Kind, &probe.Verdict, &latency,
			&rounds, &probe.Target, &probe.Detail); err != nil {
			return nil, err
		}
		probe.LatencyUs = nullInt(latency)
		probe.Rounds = int(nullInt(rounds))
		out = append(out, probe)
	}
	return out, rows.Err()
}

// AddLinkEvent records something that happened to the uplink.
func (s *Store) AddLinkEvent(ctx context.Context, event LinkEvent) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO link_events(at, kind, detail) VALUES (?, ?, ?)`,
		event.At, event.Kind, event.Detail)
	return err
}

// LinkEvents returns uplink events since the given unix ms, oldest first.
func (s *Store) LinkEvents(ctx context.Context, since int64, limit int) ([]LinkEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
			SELECT at, kind, detail FROM link_events WHERE at >= ?
			ORDER BY at DESC LIMIT ?
		) ORDER BY at ASC`, since, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LinkEvent
	for rows.Next() {
		var event LinkEvent
		if err := rows.Scan(&event.At, &event.Kind, &event.Detail); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

// AddLinkMinute records one minute of uplink quality.
func (s *Store) AddLinkMinute(ctx context.Context, m LinkMinute) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO link_minute(at, signal_avg, signal_min, gw_sent, gw_lost,
			gw_rtt_avg_us, gw_rtt_max_us, tx_retries, beacon_loss,
			rx_bitrate, tx_bitrate, not_ready_s)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(at) DO UPDATE SET
			signal_avg = excluded.signal_avg, signal_min = excluded.signal_min,
			gw_sent = excluded.gw_sent, gw_lost = excluded.gw_lost,
			gw_rtt_avg_us = excluded.gw_rtt_avg_us, gw_rtt_max_us = excluded.gw_rtt_max_us,
			tx_retries = excluded.tx_retries, beacon_loss = excluded.beacon_loss,
			rx_bitrate = excluded.rx_bitrate, tx_bitrate = excluded.tx_bitrate,
			not_ready_s = excluded.not_ready_s`,
		m.At, nullable(m.SignalAvg), nullable(m.SignalMin), m.GwSent, m.GwLost,
		nullable(m.GwRTTAvgUs), nullable(m.GwRTTMaxUs), nullable(m.TxRetries),
		nullable(m.BeaconLoss), nullable(m.RxBitrate), nullable(m.TxBitrate), m.NotReadyS)
	return err
}

// LinkMinutes returns per-minute quality since the given unix second, oldest
// first.
func (s *Store) LinkMinutes(ctx context.Context, since int64, limit int) ([]LinkMinute, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
			SELECT at, signal_avg, signal_min, gw_sent, gw_lost, gw_rtt_avg_us,
				gw_rtt_max_us, tx_retries, beacon_loss, rx_bitrate, tx_bitrate, not_ready_s
			FROM link_minute WHERE at >= ? ORDER BY at DESC LIMIT ?
		) ORDER BY at ASC`, since, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LinkMinute
	for rows.Next() {
		var (
			m                                     LinkMinute
			sigAvg, sigMin, rttAvg, rttMax        sql.NullInt64
			retries, beacon, rxBitrate, txBitrate sql.NullInt64
		)
		if err := rows.Scan(&m.At, &sigAvg, &sigMin, &m.GwSent, &m.GwLost, &rttAvg,
			&rttMax, &retries, &beacon, &rxBitrate, &txBitrate, &m.NotReadyS); err != nil {
			return nil, err
		}
		m.SignalAvg, m.SignalMin = nullInt(sigAvg), nullInt(sigMin)
		m.GwRTTAvgUs, m.GwRTTMaxUs = nullInt(rttAvg), nullInt(rttMax)
		m.TxRetries, m.BeaconLoss = nullInt(retries), nullInt(beacon)
		m.RxBitrate, m.TxBitrate = nullInt(rxBitrate), nullInt(txBitrate)
		out = append(out, m)
	}
	return out, rows.Err()
}

// OpenOutage starts an outage of this kind unless one is already open.
func (s *Store) OpenOutage(ctx context.Context, kind, cause string, at int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO outages(kind, started_at, cause)
		SELECT ?, ?, ? WHERE NOT EXISTS (
			SELECT 1 FROM outages WHERE kind = ? AND ended_at IS NULL)`,
		kind, at, cause, kind)
	return err
}

// CloseOutage ends any open outage of this kind. An empty kind closes every
// open one, which is what a restart does: whatever was open was not watched
// while the daemon was down.
func (s *Store) CloseOutage(ctx context.Context, kind string, at int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE outages SET ended_at = MAX(?, started_at)
		WHERE ended_at IS NULL AND (? = '' OR kind = ?)`, at, kind, kind)
	return err
}

// Outages returns outages that were still going at or started after the given
// unix ms, oldest first.
func (s *Store) Outages(ctx context.Context, since int64, limit int) ([]Outage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
			SELECT id, kind, started_at, ended_at, cause FROM outages
			WHERE started_at >= ? OR ended_at IS NULL OR ended_at >= ?
			ORDER BY started_at DESC LIMIT ?
		) ORDER BY started_at ASC`, since, since, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outage
	for rows.Next() {
		var (
			outage Outage
			ended  sql.NullInt64
		)
		if err := rows.Scan(&outage.ID, &outage.Kind, &outage.StartedAt, &ended, &outage.Cause); err != nil {
			return nil, err
		}
		outage.EndedAt = nullInt(ended)
		out = append(out, outage)
	}
	return out, rows.Err()
}

// PruneTelemetry applies the retention windows: probes a week, link events and
// minutes a month, outages a quarter.
func (s *Store) PruneTelemetry(ctx context.Context) (int64, error) {
	now := s.now()
	day := 24 * time.Hour
	var total int64
	for _, step := range []struct {
		query  string
		cutoff int64
	}{
		{`DELETE FROM probes WHERE at < ?`, now.Add(-7 * day).UnixMilli()},
		{`DELETE FROM link_events WHERE at < ?`, now.Add(-30 * day).UnixMilli()},
		{`DELETE FROM link_minute WHERE at < ?`, now.Add(-30 * day).Unix()},
		{`DELETE FROM outages WHERE ended_at IS NOT NULL AND ended_at < ?`, now.Add(-90 * day).UnixMilli()},
	} {
		result, err := s.db.ExecContext(ctx, step.query, step.cutoff)
		if err != nil {
			return total, err
		}
		removed, _ := result.RowsAffected()
		total += removed
	}
	return total, nil
}

func clampLimit(limit int) int {
	if limit <= 0 || limit > 50000 {
		return 50000
	}
	return limit
}
