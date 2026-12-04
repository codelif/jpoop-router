package shaper

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os/exec"
	"sync"
	"time"
)

// Autorate keeps the shaped totals just under what the uplink carries now.
//
// Shaping only helps while the router is the bottleneck. Set the total too
// high and the queue moves back to campus, where nobody shares it fairly;
// too low and bandwidth is thrown away. The uplink's real rate moves with the
// radio and with everyone else on the access point, so no single number is
// right for long.
//
// The signal is latency under load, the same one cake-autorate uses: every
// second, time a TCP handshake to Reflector. A handshake is two tiny packets
// that wait behind whatever is queued on the path, so when it slows while a
// direction is busy, that direction's total comes down. When it stays fast
// under load, the total creeps back up.
type Autorate struct {
	Shaper    *Shaper
	Reflector string
	DownMin   int64
	DownMax   int64
	UpMin     int64
	UpMax     int64
	Log       *slog.Logger

	mu     sync.Mutex
	status AutorateStatus
}

// AutorateStatus is the controller's view, for diagnostics.
type AutorateStatus struct {
	BaselineUs int64 `json:"baseline_us"`
	LastUs     int64 `json:"last_us"`
	Cuts       int64 `json:"cuts"`
	Failures   int64 `json:"failures"`
}

const (
	// a handshake this much slower than the baseline is a queue building
	bloatThreshold = 20 * time.Millisecond
	// cut to this fraction of what actually got through
	cutFactor = 0.9
	// and wait this long before judging again, so the cut can show
	cutHold = 3 * time.Second
	// growth per second while loaded and fast, and while idle
	growLoaded = 1.04
	growIdle   = 1.01
)

func (a *Autorate) Status() AutorateStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

// Run adjusts until ctx ends, then puts the ceilings back so a stopped
// controller never leaves the LAN throttled at its last low.
func (a *Autorate) Run(ctx context.Context) {
	defer a.Shaper.SetTotals(context.WithoutCancel(ctx), a.DownMax, a.UpMax)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var (
		baseline  time.Duration
		recent    [3]bool
		tick      int
		lastBytes [2]int64
		lastAt    time.Time
		holdUntil time.Time
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		rtt, err := a.probe(ctx)
		if err != nil {
			a.mu.Lock()
			a.status.Failures++
			a.mu.Unlock()
			continue
		}
		// the baseline falls at once and rises slowly, so it tracks the
		// path's floor and not the queue sitting on top of it; slowly rising
		// still lets it follow a route that really did get longer
		if baseline == 0 || rtt < baseline {
			baseline = rtt
		} else {
			baseline += (rtt - baseline) / 300
		}
		recent[tick%len(recent)] = rtt-baseline > bloatThreshold
		tick++
		bloated := 0
		for _, b := range recent {
			if b {
				bloated++
			}
		}

		a.mu.Lock()
		a.status.BaselineUs = baseline.Microseconds()
		a.status.LastUs = rtt.Microseconds()
		a.mu.Unlock()

		now := time.Now()
		counts, ok := a.bytes(ctx)
		if !ok {
			continue
		}
		elapsed := now.Sub(lastAt).Seconds()
		prev := lastBytes
		lastBytes, lastAt = counts, now
		if elapsed <= 0 || elapsed > 5 || prev == [2]int64{} {
			continue
		}

		live := [2]int64{}
		live[0], live[1] = a.Shaper.Live()
		next := live
		limits := [2][2]int64{{a.DownMin, a.DownMax}, {a.UpMin, a.UpMax}}
		cut := false
		for i := range 2 {
			low, high := limits[i][0], limits[i][1]
			if high <= 0 || live[i] <= 0 {
				continue
			}
			achieved := float64(counts[i]-prev[i]) * 8 / elapsed
			load := achieved / float64(live[i])
			switch {
			case bloated >= 2 && load > 0.5 && now.After(holdUntil):
				next[i] = max(low, int64(min(float64(live[i]), achieved)*cutFactor))
				cut = true
			case bloated == 0 && load > 0.75:
				next[i] = min(high, int64(float64(live[i])*growLoaded))
			case bloated == 0 && load < 0.3:
				next[i] = min(high, int64(float64(live[i])*growIdle))
			}
		}
		if cut {
			holdUntil = now.Add(cutHold)
			a.mu.Lock()
			a.status.Cuts++
			a.mu.Unlock()
		}
		if next == live {
			continue
		}
		if err := a.Shaper.SetTotals(ctx, next[0], next[1]); err != nil {
			a.log().Warn("autorate could not move the totals", "error", err)
			continue
		}
		if cut {
			a.log().Debug("autorate cut", "rtt", rtt, "baseline", baseline,
				"down", next[0], "up", next[1])
		}
	}
}

func (a *Autorate) probe(ctx context.Context) (time.Duration, error) {
	dialer := net.Dialer{Timeout: time.Second}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp4", a.Reflector)
	if err != nil {
		return 0, err
	}
	rtt := time.Since(start)
	conn.Close()
	return rtt, nil
}

// bytes reads how much has passed through each direction's total class.
func (a *Autorate) bytes(ctx context.Context) ([2]int64, bool) {
	var out [2]int64
	for i, d := range directions(a.Shaper.LAN, a.Shaper.IFB) {
		raw, err := exec.CommandContext(ctx, tcBinary(), "-s", "-j", "class", "show",
			"dev", d.dev, "classid", "1:1").Output()
		if err != nil {
			return out, false
		}
		var classes []struct {
			Handle string `json:"handle"`
			Stats  struct {
				Bytes int64 `json:"bytes"`
			} `json:"stats"`
		}
		if json.Unmarshal(raw, &classes) != nil {
			return out, false
		}
		found := false
		for _, c := range classes {
			if c.Handle == "1:1" {
				out[i], found = c.Stats.Bytes, true
			}
		}
		if !found {
			return out, false
		}
	}
	return out, true
}

func (a *Autorate) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}
