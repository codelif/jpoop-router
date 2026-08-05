package web

import (
	"encoding/json"
	"maps"
	"time"

	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/store"
)

// The snapshot, cut into independently-versioned pieces.
//
// The dashboard used to receive the whole thing every second. Almost all of it
// was unchanged from the second before: fifteen minutes of history resent to
// communicate one new point, fifty log lines that had not moved in an hour, a
// device table whose only moving parts were four counters. Cutting it into
// sections lets each one travel at the rate it actually changes.
const (
	secRouter      = "router"
	secHealth      = "health"
	secHistory     = "history"
	secRates       = "rates"
	secUsage       = "usage"
	secUplink      = "uplink"
	secLinks       = "links"
	secClients     = "clients"
	secEvents      = "events"
	secSystem      = "system"
	secCredentials = "credentials"
	secRuntime     = "runtime"
	secServices    = "services"
)

// sectionFloor is the shortest interval at which a section may be re-sent.
//
// A floor, not a schedule: a section that has not changed is never sent at
// all. This only bounds how fast a section that changes constantly — a byte
// counter, a load average — is allowed to spend the uplink.
var sectionFloor = map[string]time.Duration{
	secHistory:     time.Second,
	secHealth:      time.Second,
	secRates:       time.Second,
	secUplink:      2 * time.Second,
	secLinks:       2 * time.Second,
	secClients:     5 * time.Second,
	secEvents:      5 * time.Second,
	secUsage:       10 * time.Second,
	secSystem:      10 * time.Second,
	secCredentials: 10 * time.Second,
	secRuntime:     10 * time.Second,
	secServices:    30 * time.Second,
	// Router identity changes when the configuration does, which the operator
	// causes and which pokes the hub anyway.
	secRouter: time.Minute,
}

// viewSections is what each dashboard view actually renders, taken from the
// views themselves rather than from what the snapshot happens to contain.
//
// Usage, Events, Maintenance and Account load their own data over the JSON API
// — Events.svelte calls api.events(400) directly — so on those views the
// stream carries nothing but the identity the sidebar shows.
var viewSections = map[string][]string{
	"overview": {secRouter, secHealth, secHistory, secRates, secUsage, secUplink, secClients, secEvents, secSystem},
	"clients":  {secRouter, secRates, secUsage, secClients},
	"uplink":   {secRouter, secHistory, secUplink, secLinks},
	// Credentials shows the live session state alongside the rotation, and each
	// account's own recent history, so it needs more than the list itself.
	"credentials": {secRouter, secCredentials, secRuntime, secHealth, secEvents},
	"control":     {secRouter, secHealth, secServices, secSystem},
	"usage":       {secRouter},
	"events":      {secRouter},
	"maintenance": {secRouter},
	"account":     {secRouter},
}

// sectionsFor resolves a view name, falling back to the fullest view so that
// an unknown name degrades to "too much data" rather than to a blank page.
func sectionsFor(view string) []string {
	if sections, ok := viewSections[view]; ok {
		return sections
	}
	return viewSections["overview"]
}

// split cuts a raw snapshot into the sections that travel on the wire.
//
// Two of them are not fields of the snapshot at all. Client rates and today's
// totals live inside each client row, and they move every second, so leaving
// them there would mark the whole device table as changed on every tick —
// several kilobytes to say that one counter advanced. They are lifted out into
// maps keyed by MAC, leaving behind a table of identity that changes when a
// device actually appears, is renamed, or is blocked.
func split(raw json.RawMessage) (map[string]json.RawMessage, []health.Point, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, nil, err
	}

	var points []health.Point
	if encoded, ok := top[secHistory]; ok {
		if err := json.Unmarshal(encoded, &points); err != nil {
			return nil, nil, err
		}
		delete(top, secHistory)
	}

	sections := make(map[string]json.RawMessage, len(top))
	maps.Copy(sections, top)

	// Throughput appears in both health and the newest history point, set from
	// the same measurement in Supervisor.sample. Sending it twice a second is
	// one time too many; the console fills it back in from the point.
	if encoded, ok := sections[secHealth]; ok {
		if trimmed, err := without(encoded, "rx_bps", "tx_bps"); err == nil {
			sections[secHealth] = trimmed
		}
	}

	if encoded, ok := sections[secClients]; ok {
		var clients []store.Client
		if err := json.Unmarshal(encoded, &clients); err != nil {
			return nil, nil, err
		}
		identity, rates, usage, err := splitClients(clients)
		if err != nil {
			return nil, nil, err
		}
		sections[secClients] = identity
		sections[secRates] = rates
		sections[secUsage] = usage
	}

	return sections, points, nil
}

type overviewEvent struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"created_at"`
	Level     string `json:"level"`
	Message   string `json:"message"`
}

func projectOverviewEvents(raw json.RawMessage) (json.RawMessage, error) {
	var events []store.Event
	if err := json.Unmarshal(raw, &events); err != nil {
		return nil, err
	}
	if len(events) > 6 {
		events = events[:6]
	}
	projected := make([]overviewEvent, 0, len(events))
	for _, event := range events {
		projected = append(projected, overviewEvent{
			ID: event.ID, CreatedAt: event.CreatedAt, Level: event.Level, Message: event.Message,
		})
	}
	return json.Marshal(projected)
}

// splitClients separates a device table into what it is, what it is doing, and
// what it has done today.
func splitClients(clients []store.Client) (identity, rates, usage json.RawMessage, err error) {
	// Keyed by MAC rather than by index into the identity table. Indices would
	// be shorter, but they would tie every rate update to the exact table the
	// console last received, and a rate arriving one tick before the device it
	// belongs to would be attributed to the wrong device.
	rateMap := make(map[string][2]int64, len(clients))
	usageMap := make(map[string][2]int64, len(clients))
	stripped := make([]store.Client, 0, len(clients))

	for _, client := range clients {
		if client.RxBps != 0 || client.TxBps != 0 {
			rateMap[client.MAC] = [2]int64{client.RxBps, client.TxBps}
		}
		if client.TodayRx != 0 || client.TodayTx != 0 {
			usageMap[client.MAC] = [2]int64{client.TodayRx, client.TodayTx}
		}
		client.RxBps, client.TxBps = 0, 0
		client.TodayRx, client.TodayTx = 0, 0
		stripped = append(stripped, client)
	}

	if identity, err = json.Marshal(stripped); err != nil {
		return nil, nil, nil, err
	}
	if rates, err = json.Marshal(rateMap); err != nil {
		return nil, nil, nil, err
	}
	if usage, err = json.Marshal(usageMap); err != nil {
		return nil, nil, nil, err
	}
	return identity, rates, usage, nil
}

// without re-encodes a JSON object with the named keys removed. Go marshals
// map keys in sorted order, so the result is stable enough to compare against
// the previous tick byte for byte.
func without(raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	for _, key := range keys {
		delete(object, key)
	}
	return json.Marshal(object)
}

func only(raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	projected := make(map[string]json.RawMessage, len(keys))
	for _, key := range keys {
		if value, ok := object[key]; ok {
			projected[key] = value
		}
	}
	return json.Marshal(projected)
}

// columnar is the history series encoded as parallel arrays.
//
// Only sent on a full sync, where it is the dominant cost: nine hundred
// objects repeating the same five keys is eighty-three kilobytes, and the same
// numbers in five arrays are under thirty. Timestamps become offsets from t0,
// which turns a ten-digit number into at most three.
type columnar struct {
	T0   int64   `json:"t0"`
	At   []int64 `json:"at"`
	Rx   []int64 `json:"rx"`
	Tx   []int64 `json:"tx"`
	Sig  []int   `json:"sig,omitempty"`
	Temp []int64 `json:"temp,omitempty"`
}

// encodeHistory packs a series into columns, dropping the signal and
// temperature columns entirely when the router reports neither.
func encodeHistory(points []health.Point) columnar {
	out := columnar{
		At: make([]int64, len(points)),
		Rx: make([]int64, len(points)),
		Tx: make([]int64, len(points)),
	}
	if len(points) == 0 {
		return out
	}
	out.T0 = points[0].At

	var anySignal, anyTemp bool
	signal := make([]int, len(points))
	temp := make([]int64, len(points))
	for i, point := range points {
		out.At[i] = point.At - out.T0
		out.Rx[i] = point.RxBps
		out.Tx[i] = point.TxBps
		signal[i] = point.SignalDBm
		temp[i] = point.TemperatureMC
		anySignal = anySignal || point.SignalDBm != 0
		anyTemp = anyTemp || point.TemperatureMC != 0
	}
	if anySignal {
		out.Sig = signal
	}
	if anyTemp {
		out.Temp = temp
	}
	return out
}
