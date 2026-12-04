package daemon

import (
	"context"
	"slices"
	"time"

	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/store"
)

var cleanVerdicts = map[string]bool{
	"online": true, "healthy": true, "accepted": true, "ack": true, "off": true,
}

func (d *Daemon) handleDiag(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Hours int `json:"hours"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	hours := params.Hours
	if hours <= 0 || hours > 24*30 {
		hours = 24
	}
	now := time.Now()
	since := now.Add(-time.Duration(hours) * time.Hour)

	report := health.DiagReport{
		Now:    now.UnixMilli(),
		Hours:  hours,
		State:  d.supervisor.State(),
		Probes: map[string]health.ProbeStat{},
		Summary: health.DiagSummary{
			OutageCount:    map[string]int{},
			OutageMs:       map[string]int64{},
			LongestOutages: map[string]int64{},
		},
	}
	if d.pingRelay != nil {
		stats := d.pingRelay.Stats()
		report.PingRelay = &stats
	}
	if d.shaper != nil {
		status := d.shaper.Status()
		report.Shaping = &status
	}
	if d.autorate != nil {
		status := d.autorate.Status()
		report.Autorate = &status
	}
	if d.wireless != nil {
		if wireless, err := d.wireless.Read(d.cfg.Uplink.Interface); err == nil {
			report.Wireless = &wireless
		}
	}

	var err error
	if report.Minutes, err = d.store.LinkMinutes(ctx, since.Unix(), 0); err != nil {
		return nil, err
	}
	if report.Outages, err = d.store.Outages(ctx, since.UnixMilli(), 0); err != nil {
		return nil, err
	}
	if report.Events, err = d.store.LinkEvents(ctx, since.UnixMilli(), 0); err != nil {
		return nil, err
	}
	probes, err := d.store.Probes(ctx, since.UnixMilli(), 0)
	if err != nil {
		return nil, err
	}

	summary := &report.Summary
	var rttWeighted, rttAnswered, sigSum, sigN int64
	for _, m := range report.Minutes {
		summary.GatewaySent += m.GwSent
		summary.GatewayLost += m.GwLost
		answered := m.GwSent - m.GwLost
		rttWeighted += m.GwRTTAvgUs * answered
		rttAnswered += answered
		summary.GatewayRTTMax = max(summary.GatewayRTTMax, m.GwRTTMaxUs)
		if m.SignalAvg != 0 {
			sigSum += m.SignalAvg
			sigN++
		}
		if m.SignalMin != 0 && (summary.SignalMin == 0 || m.SignalMin < summary.SignalMin) {
			summary.SignalMin = m.SignalMin
		}
		summary.TxRetries += m.TxRetries
		summary.BeaconLoss += m.BeaconLoss
		summary.NotReadyS += m.NotReadyS
	}
	if rttAnswered > 0 {
		summary.GatewayRTTAvg = rttWeighted / rttAnswered
	}
	if sigN > 0 {
		summary.SignalAvg = sigSum / sigN
	}

	for _, outage := range report.Outages {
		start := max(outage.StartedAt, since.UnixMilli())
		end := outage.EndedAt
		if end == 0 {
			end = now.UnixMilli()
		}
		length := max(end-start, 0)
		summary.OutageCount[outage.Kind]++
		summary.OutageMs[outage.Kind] += length
		summary.LongestOutages[outage.Kind] = max(summary.LongestOutages[outage.Kind], length)
	}

	latencies := map[string][]int64{}
	for _, probe := range probes {
		stat := report.Probes[probe.Kind]
		if stat.Verdicts == nil {
			stat.Verdicts = map[string]int{}
		}
		stat.Count++
		stat.Verdicts[probe.Verdict]++
		report.Probes[probe.Kind] = stat
		if probe.LatencyUs > 0 && cleanVerdicts[probe.Verdict] {
			latencies[probe.Kind] = append(latencies[probe.Kind], probe.LatencyUs)
		}
		if !cleanVerdicts[probe.Verdict] {
			report.Failures = append(report.Failures, probe)
		}
	}
	for kind, values := range latencies {
		slices.Sort(values)
		stat := report.Probes[kind]
		stat.P50Us = values[len(values)/2]
		stat.P95Us = values[min(len(values)*95/100, len(values)-1)]
		stat.MaxUs = values[len(values)-1]
		report.Probes[kind] = stat
	}
	if len(report.Failures) > 50 {
		report.Failures = report.Failures[len(report.Failures)-50:]
	}
	report.Minutes = bucketMinutes(report.Minutes, hours)
	return report, nil
}

// bucketMinutes folds a long window into at most ~720 points, so a week costs
// the same to send and draw as half a day. losses add up, the worst stays the
// worst, and averages are weighted by what they averaged.
func bucketMinutes(minutes []store.LinkMinute, hours int) []store.LinkMinute {
	width := int64((hours*60 + 719) / 720)
	if width <= 1 {
		return minutes
	}
	span := width * 60
	var out []store.LinkMinute
	var sigSum, sigN, rttSum, rttN, rxSum, txSum, bitN int64
	flush := func() {
		if len(out) == 0 {
			return
		}
		b := &out[len(out)-1]
		if sigN > 0 {
			b.SignalAvg = sigSum / sigN
		}
		if rttN > 0 {
			b.GwRTTAvgUs = rttSum / rttN
		}
		if bitN > 0 {
			b.RxBitrate, b.TxBitrate = rxSum/bitN, txSum/bitN
		}
		sigSum, sigN, rttSum, rttN, rxSum, txSum, bitN = 0, 0, 0, 0, 0, 0, 0
	}
	for _, m := range minutes {
		start := m.At - m.At%span
		if len(out) == 0 || out[len(out)-1].At != start {
			flush()
			out = append(out, store.LinkMinute{At: start})
		}
		b := &out[len(out)-1]
		if m.SignalAvg != 0 {
			sigSum += m.SignalAvg
			sigN++
		}
		if m.SignalMin != 0 && (b.SignalMin == 0 || m.SignalMin < b.SignalMin) {
			b.SignalMin = m.SignalMin
		}
		answered := m.GwSent - m.GwLost
		if m.GwRTTAvgUs > 0 && answered > 0 {
			rttSum += m.GwRTTAvgUs * answered
			rttN += answered
		}
		if m.RxBitrate > 0 || m.TxBitrate > 0 {
			rxSum += m.RxBitrate
			txSum += m.TxBitrate
			bitN++
		}
		b.GwSent += m.GwSent
		b.GwLost += m.GwLost
		b.GwRTTMaxUs = max(b.GwRTTMaxUs, m.GwRTTMaxUs)
		b.TxRetries += m.TxRetries
		b.BeaconLoss += m.BeaconLoss
		b.NotReadyS += m.NotReadyS
	}
	flush()
	return out
}
