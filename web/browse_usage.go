package web

import (
	"context"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/store"
)

// usageMeter accounts for what the file browser serves and enforces the daily
// budget.
//
// The budget applies only to the relayed path, and that distinction is the
// whole design. A LAN client reading a campus file server through this router
// never touches the uplink: the router pulls from the campus and pushes to the
// campus, both legs inside the same network, costing no quota. A visitor
// arriving through the relay makes the router pull the same bytes and then
// push every one of them back out over a metered wireless link. One of those
// is free and the other is the most expensive thing this router does.
//
// Counting happens in memory and is flushed on an interval, because a download
// generates thousands of counter updates and the database tolerates one
// writer.
type usageMeter struct {
	mu sync.Mutex
	// pending is what has not yet been written down, keyed by host and path.
	pending map[usageKey]*usageTotals
	// relayedToday is the running total the budget is measured against. It is
	// seeded from the database at startup so that restarting the console does
	// not hand the day a second allowance.
	relayedToday int64
	day          string
	seeded       bool

	budget int64
	client *ipc.Client
	now    func() time.Time
}

type usageKey struct {
	host    string
	relayed bool
}

type usageTotals struct {
	bytes    int64
	requests int64
}

func newUsageMeter(client *ipc.Client, budget int64) *usageMeter {
	meter := &usageMeter{
		pending: map[usageKey]*usageTotals{},
		budget:  budget,
		client:  client,
		now:     time.Now,
	}
	meter.day = store.Day(meter.now())
	return meter
}

// Seed sets the day's relayed total from what the daemon has recorded.
func (m *usageMeter) Seed(total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollDayLocked()
	m.seeded = true
	if total > m.relayedToday {
		m.relayedToday = total
	}
}

// Exhausted reports whether the relayed budget is spent.
//
// LAN requests never consult this: refusing them would be refusing traffic
// that costs nothing, which would make the router look broken to the people
// standing next to it in order to protect a quota they are not spending.
func (m *usageMeter) Exhausted(relayed bool) bool {
	if !relayed || m.budget <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollDayLocked()
	return m.relayedToday >= m.budget
}

// Remaining reports how much of the budget is left, and whether there is one.
func (m *usageMeter) Remaining() (used, budget int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollDayLocked()
	return m.relayedToday, m.budget
}

// Record adds bytes served. Called as a transfer proceeds, not only when it
// finishes, so a download abandoned halfway still counts what it cost.
func (m *usageMeter) Record(host string, relayed bool, bytes int64, requests int64) {
	if bytes <= 0 && requests <= 0 {
		return
	}
	key := usageKey{host: host, relayed: relayed}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollDayLocked()

	totals, ok := m.pending[key]
	if !ok {
		totals = &usageTotals{}
		m.pending[key] = totals
	}
	totals.bytes += bytes
	totals.requests += requests
	if relayed {
		m.relayedToday += bytes
	}
}

// rollDayLocked resets the running total when the calendar day turns over.
// Local day, because that is what a quota reset follows.
func (m *usageMeter) rollDayLocked() {
	today := store.Day(m.now())
	if today == m.day {
		return
	}
	m.day = today
	m.relayedToday = 0
	m.seeded = false
}

// Flush writes pending totals to the daemon and reconciles the running total
// with what was recorded.
func (m *usageMeter) Flush(ctx context.Context) error {
	m.mu.Lock()
	m.rollDayLocked()
	if len(m.pending) == 0 && m.seeded {
		m.mu.Unlock()
		return nil
	}
	day := m.day
	entries := make([]usageEntry, 0, len(m.pending))
	for key, totals := range m.pending {
		entries = append(entries, usageEntry{
			Day:      day,
			Host:     key.host,
			Relayed:  key.relayed,
			Bytes:    totals.bytes,
			Requests: totals.requests,
		})
	}
	clear(m.pending)
	m.mu.Unlock()

	var result struct {
		RelayedToday int64 `json:"relayed_today"`
	}
	err := m.client.Call(ctx, ipc.MethodFileserverUsage,
		map[string]any{"entries": entries}, &result)
	if err != nil {
		// Put the totals back rather than losing them: the budget is only
		// meaningful if what it counts survives a daemon restart.
		m.mu.Lock()
		if day == m.day {
			for _, entry := range entries {
				key := usageKey{host: entry.Host, relayed: entry.Relayed}
				totals, ok := m.pending[key]
				if !ok {
					totals = &usageTotals{}
					m.pending[key] = totals
				}
				totals.bytes += entry.Bytes
				totals.requests += entry.Requests
			}
		}
		m.mu.Unlock()
		return err
	}

	m.mu.Lock()
	if day == m.day {
		m.seeded = true
		if result.RelayedToday > m.relayedToday {
			m.relayedToday = result.RelayedToday
		}
	}
	m.mu.Unlock()
	return nil
}

type usageEntry struct {
	Day      string `json:"day"`
	Host     string `json:"host"`
	Relayed  bool   `json:"relayed"`
	Bytes    int64  `json:"bytes"`
	Requests int64  `json:"requests"`
}

// countingWriter tallies what actually reached the socket.
//
// Wrapping the response writer rather than trusting Content-Length is what
// makes a cancelled download count only the part that was paid for, which on a
// link this slow is most of them.
type countingWriter struct {
	inner   interface{ Write([]byte) (int, error) }
	written int64
	// report is called as bytes accumulate so a long transfer is accounted
	// for while it runs, not only if it completes.
	report    func(int64)
	unflushed int64
}

const usageReportThreshold = 4 << 20

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.inner.Write(p)
	w.written += int64(n)
	w.unflushed += int64(n)
	if w.unflushed >= usageReportThreshold && w.report != nil {
		w.report(w.unflushed)
		w.unflushed = 0
	}
	return n, err
}

// Done reports whatever has not been reported yet.
func (w *countingWriter) Done() int64 {
	if w.unflushed > 0 && w.report != nil {
		w.report(w.unflushed)
		w.unflushed = 0
	}
	return w.written
}
