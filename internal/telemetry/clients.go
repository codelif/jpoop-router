package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ClientCounters is one downstream device's cumulative forwarded traffic.
type ClientCounters struct {
	IP        netip.Addr
	RxBytes   int64
	TxBytes   int64
	RxPackets int64
	TxPackets int64
}

// ClientRates is a device's measured throughput over one interval.
type ClientRates struct {
	IP    netip.Addr
	RxBps int64
	TxBps int64
	Rx    int64
	Tx    int64
}

// ClientMeter measures per-device traffic using nftables counter maps.
//
// The kernel already sees every forwarded packet, so a counter keyed on the
// downstream address costs essentially nothing and is exact. The alternative —
// sampling conntrack or parsing per-flow accounting from userspace — is both
// heavier and lossy for short flows.
//
// Two maps are used because a single counter cannot distinguish direction:
// one is keyed on the source address for upload, the other on the destination
// for download.
type ClientMeter struct {
	mu       sync.Mutex
	table    string
	previous map[netip.Addr]ClientCounters
	lastAt   time.Time
	runner   Runner
}

// Runner executes a command. Injected so tests can drive the meter without a
// live nftables.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		// The exit status alone ("exit status 1") is useless for diagnosing
		// an nft failure; the reason is always on stderr.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%w: %s", err, shorten(string(exitErr.Stderr), 200))
		}
		return nil, err
	}
	return output, nil
}

// NewClientMeter builds a meter reading the given nftables table.
func NewClientMeter(table string, runner Runner) *ClientMeter {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &ClientMeter{
		table:    table,
		previous: map[netip.Addr]ClientCounters{},
		runner:   runner,
	}
}

// nftJSON is the subset of `nft -j list` output we care about.
type nftJSON struct {
	Nftables []struct {
		Set *struct {
			Family string `json:"family"`
			Table  string `json:"table"`
			Name   string `json:"name"`
			Elem   []any  `json:"elem"`
		} `json:"set,omitempty"`
	} `json:"nftables"`
}

// Sample reads the counter maps and returns per-device rates since the last
// call. The first call establishes a baseline and reports no traffic.
func (m *ClientMeter) Sample(ctx context.Context) ([]ClientRates, error) {
	current, err := m.read(ctx)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(m.lastAt).Seconds()
	previous := m.previous
	m.previous = current
	m.lastAt = now

	if len(previous) == 0 || elapsed <= 0 {
		return nil, nil
	}

	rates := make([]ClientRates, 0, len(current))
	for addr, counters := range current {
		before, seen := previous[addr]
		if !seen {
			// A device that appeared since the last sample has no baseline;
			// counting its total as one interval's traffic would report an
			// enormous spike.
			continue
		}
		// nftables counters reset when the ruleset is reloaded, which happens
		// on every egress mode change. A decrease means exactly that.
		if counters.RxBytes < before.RxBytes || counters.TxBytes < before.TxBytes {
			continue
		}
		rx := counters.RxBytes - before.RxBytes
		tx := counters.TxBytes - before.TxBytes
		if rx == 0 && tx == 0 {
			continue
		}
		rates = append(rates, ClientRates{
			IP:    addr,
			Rx:    rx,
			Tx:    tx,
			RxBps: int64(float64(rx*8) / elapsed),
			TxBps: int64(float64(tx*8) / elapsed),
		})
	}
	return rates, nil
}

// Reset discards the baseline, so the next sample starts fresh. Called after
// the ruleset is reloaded.
func (m *ClientMeter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.previous = map[netip.Addr]ClientCounters{}
	m.lastAt = time.Time{}
}

// read fetches both counter sets.
func (m *ClientMeter) read(ctx context.Context) (map[netip.Addr]ClientCounters, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	output, err := m.runner.Run(ctx, "nft", "-j", "list", "table", "ip", m.table)
	if err != nil {
		return nil, fmt.Errorf("telemetry: reading client counters: %w", err)
	}
	return parseCounterSets(output)
}

// parseCounterSets extracts per-address counters from `nft -j` output.
//
// Each element arrives as {"elem": {"val": "10.0.0.1", "counter": {...}}}
// inside a set object, and the two sets are distinguished by name.
func parseCounterSets(data []byte) (map[netip.Addr]ClientCounters, error) {
	var parsed nftJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("telemetry: parsing nft output: %w", err)
	}

	counters := map[netip.Addr]ClientCounters{}
	for _, item := range parsed.Nftables {
		block := item.Set
		if block == nil {
			continue
		}
		download := block.Name == SetClientDownload
		upload := block.Name == SetClientUpload
		if !download && !upload {
			continue
		}
		for _, raw := range block.Elem {
			addr, bytes, packets, ok := parseCounterElement(raw)
			if !ok {
				continue
			}
			entry := counters[addr]
			entry.IP = addr
			if download {
				entry.RxBytes = bytes
				entry.RxPackets = packets
			} else {
				entry.TxBytes = bytes
				entry.TxPackets = packets
			}
			counters[addr] = entry
		}
	}
	return counters, nil
}

// parseCounterElement decodes one {"elem": {"val": "10.0.0.1", "counter": …}}.
func parseCounterElement(raw any) (addr netip.Addr, bytes, packets int64, ok bool) {
	outer, isObject := raw.(map[string]any)
	if !isObject {
		return addr, 0, 0, false
	}
	// Elements of a set carrying a stateful expression are wrapped once more
	// than plain ones: the value and its counter travel together under "elem".
	element, isObject := outer["elem"].(map[string]any)
	if !isObject {
		return addr, 0, 0, false
	}
	key, isString := element["val"].(string)
	if !isString {
		return addr, 0, 0, false
	}
	parsedAddr, err := netip.ParseAddr(key)
	if err != nil {
		return addr, 0, 0, false
	}

	counter, isObject := element["counter"].(map[string]any)
	if !isObject {
		return addr, 0, 0, false
	}
	if value, isNumber := counter["bytes"].(float64); isNumber {
		bytes = int64(value)
	}
	if value, isNumber := counter["packets"].(float64); isNumber {
		packets = int64(value)
	}
	return parsedAddr, bytes, packets, true
}

// Names of the nftables objects the meter reads. The converge step creates
// them; see internal/converge.
const (
	// SetClientDownload is keyed on destination address: traffic to a device.
	SetClientDownload = "client_download"
	// SetClientUpload is keyed on source address: traffic from a device.
	SetClientUpload = "client_upload"
)

func shorten(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return strings.ToValidUTF8(value[:limit], "")
	}
	return value
}
