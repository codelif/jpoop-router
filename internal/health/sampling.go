package health

import (
	"context"
	"maps"
	"net/netip"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// Point is one per-second telemetry reading.
type Point struct {
	At            int64 `json:"at"`
	RxBps         int64 `json:"rx_bps"`
	TxBps         int64 `json:"tx_bps"`
	SignalDBm     int   `json:"signal_dbm,omitempty"`
	TemperatureMC int64 `json:"temperature_mc,omitempty"`
}

// Ring is a fixed-size circular buffer of recent points.
//
// The dashboard's live chart needs a few hundred recent samples and nothing
// older. A ring gives that in constant memory with no allocation per sample
// and no pruning pass.
type Ring struct {
	mu     sync.RWMutex
	points []Point
	next   int
	filled bool
}

// NewRing builds a ring holding size points.
func NewRing(size int) *Ring {
	if size <= 0 {
		size = 600
	}
	return &Ring{points: make([]Point, size)}
}

// Add appends a point, overwriting the oldest when full.
func (r *Ring) Add(point Point) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.points[r.next] = point
	r.next = (r.next + 1) % len(r.points)
	if r.next == 0 {
		r.filled = true
	}
}

// Points returns the buffer oldest-first.
func (r *Ring) Points() []Point {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if !r.filled {
		out := make([]Point, r.next)
		copy(out, r.points[:r.next])
		return out
	}
	out := make([]Point, 0, len(r.points))
	out = append(out, r.points[r.next:]...)
	out = append(out, r.points[:r.next]...)
	return out
}

// Since returns points newer than the given unix timestamp.
func (r *Ring) Since(at int64) []Point {
	all := r.Points()
	for i, point := range all {
		if point.At > at {
			return all[i:]
		}
	}
	return nil
}

// sample reads counters and updates the live series. This runs every second,
// so it must do no work beyond reading the kernel and arithmetic — no network
// calls, no process spawns, and no writes to the database.
func (s *Supervisor) sample(ctx context.Context) {
	uplink := s.cfg.Uplink.Interface

	counters, err := s.links.Counters(uplink)
	if err != nil {
		s.store.MarkWANUnavailable(ctx)
		return
	}

	bootID, _ := telemetry.ReadBootID("")
	delta, err := s.store.SampleWAN(ctx, store.Counters{
		Rx:     counters.RxBytes,
		Tx:     counters.TxBytes,
		BootID: bootID,
		At:     time.Now(),
	})
	if err != nil {
		s.log.Debug("sampling wan counters", "error", err)
		return
	}

	point := Point{
		At:    time.Now().Unix(),
		RxBps: delta.RxBps,
		TxBps: delta.TxBps,
	}

	if s.wireless != nil {
		if wireless, err := s.wireless.Read(uplink); err == nil {
			point.SignalDBm = wireless.SignalDBm
			s.observeRadio(ctx, wireless)
		}
	}
	point.TemperatureMC = s.readTemperature()

	s.history.Add(point)

	s.mu.Lock()
	s.state.RxBps = delta.RxBps
	s.state.TxBps = delta.TxBps
	s.mu.Unlock()

	s.sampleClients(ctx)
}

// temperatureCache avoids re-reading the thermal zone every second; it changes
// slowly and the read is a syscall on a path that runs at 1 Hz.
type temperatureCache struct {
	mu    sync.Mutex
	value int64
	at    time.Time
}

var thermal temperatureCache

func (s *Supervisor) readTemperature() int64 {
	thermal.mu.Lock()
	defer thermal.mu.Unlock()
	if time.Since(thermal.at) < 5*time.Second {
		return thermal.value
	}
	thermal.value = telemetry.ReadSystem("").TemperatureMC
	thermal.at = time.Now()
	return thermal.value
}

// sampleClients attributes per-device traffic from the nftables counters.
func (s *Supervisor) sampleClients(ctx context.Context) {
	if s.meter == nil {
		return
	}
	rates, err := s.meter.Sample(ctx)
	if err != nil || len(rates) == 0 {
		return
	}

	// Counters are keyed by address; the database is keyed by hardware
	// address, because addresses churn while a device stays the same.
	byAddress := s.leaseIndex()
	deltas := make([]store.ClientDelta, 0, len(rates))
	live := make(map[string]telemetry.ClientRates, len(rates))

	for _, rate := range rates {
		mac, ok := byAddress[rate.IP]
		if !ok {
			continue
		}
		deltas = append(deltas, store.ClientDelta{MAC: mac, Rx: rate.Rx, Tx: rate.Tx})
		live[mac] = rate
	}

	if len(deltas) > 0 {
		if err := s.store.AddClientUsage(ctx, deltas, time.Now()); err != nil {
			s.log.Debug("recording client usage", "error", err)
		}
	}

	s.liveMu.Lock()
	s.liveClients = live
	s.liveMu.Unlock()

	// A device that has just crossed its allowance should lose forwarding now,
	// not at the next health cycle — thirty seconds is a great deal of traffic
	// on a link this small. This is also what lifts the cap at midnight, when
	// the day's usage rows stop matching and the set empties itself.
	s.syncDenied(ctx)
}

// LiveClientRates returns the most recent per-device throughput.
func (s *Supervisor) LiveClientRates() map[string]telemetry.ClientRates {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return maps.Clone(s.liveClients)
}

func (s *Supervisor) leaseIndex() map[netip.Addr]string {
	s.leaseMu.RLock()
	defer s.leaseMu.RUnlock()
	index := make(map[netip.Addr]string, len(s.leases))
	for _, lease := range s.leases {
		addr, err := netip.ParseAddr(lease.IP)
		if err != nil {
			continue
		}
		index[addr] = lease.MAC
	}
	return index
}

// SetLeases records the current DHCP leases, called by the lease watcher.
func (s *Supervisor) SetLeases(ctx context.Context, leases []telemetry.Lease) {
	s.leaseMu.Lock()
	s.leases = leases
	s.leaseMu.Unlock()

	converted := make([]store.Lease, 0, len(leases))
	for _, lease := range leases {
		converted = append(converted, store.Lease{
			MAC:       lease.MAC,
			IP:        lease.IP,
			Hostname:  lease.Hostname,
			ExpiresAt: lease.ExpiresAt,
		})
	}
	if err := s.store.ObserveLeases(ctx, converted); err != nil {
		s.log.Debug("recording leases", "error", err)
	}
	s.notify()
}

// Leases returns the currently known DHCP leases.
func (s *Supervisor) Leases() []telemetry.Lease {
	s.leaseMu.RLock()
	defer s.leaseMu.RUnlock()
	return append([]telemetry.Lease(nil), s.leases...)
}

// rollup persists a one-minute average of the live series.
//
// Writing the per-second series to disk would be 86,400 rows a day for data
// whose only consumer is a chart covering the last few minutes. A minute-level
// rollup keeps a fortnight of history in a few thousand rows.
func (s *Supervisor) rollup(ctx context.Context) {
	points := s.history.Since(time.Now().Add(-time.Minute).Unix())
	if len(points) == 0 {
		return
	}

	var sample store.Sample
	var signalSum, signalCount int64
	for _, point := range points {
		sample.RxBps += point.RxBps
		sample.TxBps += point.TxBps
		if point.SignalDBm != 0 {
			signalSum += int64(point.SignalDBm)
			signalCount++
		}
		if point.TemperatureMC != 0 {
			sample.TemperatureMC = point.TemperatureMC
		}
	}
	count := int64(len(points))
	sample.At = time.Now().Truncate(time.Minute).Unix()
	sample.RxBps /= count
	sample.TxBps /= count
	if signalCount > 0 {
		sample.SignalDBm = signalSum / signalCount
	}

	state := s.State()
	sample.LatencyUs = state.TunnelLatency

	if err := s.store.AddSample(ctx, sample); err != nil {
		s.log.Debug("recording a telemetry rollup", "error", err)
	}
}

// maintenance prunes history and backs up the database.
func (s *Supervisor) maintenance(ctx context.Context) {
	if removed, err := s.store.PruneEvents(ctx, 90); err == nil && removed > 0 {
		s.log.Info("pruned old events", "count", removed)
	}
	if removed, err := s.store.PruneSamples(ctx, 14); err == nil && removed > 0 {
		s.log.Debug("pruned old telemetry samples", "count", removed)
	}
	if removed, err := s.store.PruneTelemetry(ctx); err == nil && removed > 0 {
		s.log.Debug("pruned old link telemetry", "count", removed)
	}
	if removed, err := s.store.PruneClients(ctx, 90); err == nil && removed > 0 {
		s.log.Info("forgot long-absent clients", "count", removed)
	}
	if removed, err := s.store.PruneSessions(ctx); err == nil && removed > 0 {
		s.log.Debug("pruned expired sessions", "count", removed)
	}
	// One row per host per day per path, so a longer window than the samples:
	// this is the series an operator looks at to decide whether the public
	// file browser is worth what it costs, and a fortnight is not enough of it
	// to tell.
	if err := s.store.PruneFileserverUsage(ctx, 400); err != nil {
		s.log.Debug("pruning file browser usage", "error", err)
	}
}
