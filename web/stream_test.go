package web

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/health"
)

// snapshotJSON builds a snapshot the way the daemon would, with the knobs the
// tests need to move.
type snapshotJSON struct {
	rx, tx    int64
	points    []health.Point
	clients   []map[string]any
	events    []map[string]any
	eventNote string
}

func (s snapshotJSON) encode(t *testing.T) json.RawMessage {
	t.Helper()

	clients := s.clients
	if clients == nil {
		clients = []map[string]any{{
			"mac": "aa:bb:cc:dd:ee:01", "hostname": "laptop", "ip": "10.0.0.10",
			"first_seen_at": 1, "last_seen_at": 2, "blocked": false, "online": true,
			"rx_bps": s.rx, "tx_bps": s.tx, "today_rx": s.rx * 10, "today_tx": s.tx * 10,
		}}
	}
	events := s.events
	if events == nil {
		events = []map[string]any{{
			"id": 1, "created_at": 100, "level": "info",
			"component": "health", "message": "steady" + s.eventNote,
		}}
	}

	raw, err := json.Marshal(map[string]any{
		"generated_at": 1000,
		"health": map[string]any{
			"captive_online": true, "effective_mode": "xray",
			"rx_bps": s.rx, "tx_bps": s.tx,
		},
		"system":      map[string]any{"uptime": 42, "model": "Pi 4"},
		"uplink":      map[string]any{"signal_dbm": -55},
		"links":       map[string]any{"wlan0": map[string]any{"rx_bytes": s.rx}},
		"credentials": []map[string]any{{"id": 1, "username": "someone"}},
		"clients":     clients,
		"events":      events,
		"services":    map[string]any{"routerd.service": map[string]any{"active": true}},
		"runtime":     map[string]any{"effective_egress_mode": "xray"},
		"history":     s.points,
		"router":      map[string]any{"hostname": "pi-router", "site": "hostel"},
	})
	if err != nil {
		t.Fatalf("encoding the snapshot: %v", err)
	}
	return raw
}

func points(from, count int64) []health.Point {
	out := make([]health.Point, 0, count)
	for i := range count {
		out = append(out, health.Point{
			At: from + i, RxBps: 1000 + i, TxBps: 500 + i,
			SignalDBm: -55, TemperatureMC: 48000,
		})
	}
	return out
}

func newTestHub() *Hub {
	return NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// mustApply feeds the hub a snapshot, bypassing the rate floors so a test can
// take several ticks without waiting out real seconds.
func mustApply(t *testing.T, hub *Hub, snapshot snapshotJSON) {
	t.Helper()
	if err := hub.apply(snapshot.encode(t), true); err != nil {
		t.Fatalf("applying the snapshot: %v", err)
	}
}

// viewer mimics the console: sections replace what they supersede, history
// appends, and the cursor comes back on the next request.
type viewer struct {
	sections map[string]json.RawMessage
	points   []health.Point
	cur      cursor
	held     map[string]bool
}

func newViewer() *viewer {
	return &viewer{sections: map[string]json.RawMessage{}, held: map[string]bool{}}
}

// pull takes whatever the hub has for this viewer, returning the frame it was
// sent so a test can assert on what did and did not travel.
func (v *viewer) pull(t *testing.T, hub *Hub, want []string) (map[string]json.RawMessage, bool) {
	t.Helper()

	payload, next, full, ok := hub.frame(want, v.held, v.cur)
	if !ok {
		return nil, false
	}

	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("decoding the frame: %v", err)
	}
	if full {
		v.sections = map[string]json.RawMessage{}
		v.points = nil
	}

	for name, raw := range frame {
		switch name {
		case "seq":
		case "history_c":
			var columns columnar
			if err := json.Unmarshal(raw, &columns); err != nil {
				t.Fatalf("decoding the columnar history: %v", err)
			}
			v.points = decodeHistory(columns)
		case secHistory:
			var appended []health.Point
			if err := json.Unmarshal(raw, &appended); err != nil {
				t.Fatalf("decoding the history: %v", err)
			}
			v.points = append(v.points, appended...)
			// The console bounds its series the same way the hub does; without
			// this a long-lived viewer would drift past a fresh one.
			if len(v.points) > historyDepth {
				v.points = v.points[len(v.points)-historyDepth:]
			}
		default:
			v.sections[name] = raw
		}
	}

	v.cur = next
	for _, name := range want {
		v.held[name] = true
	}
	return frame, true
}

// decodeHistory is the console's expansion of the columnar form, in Go, so the
// round trip can be asserted here rather than only in a browser.
func decodeHistory(columns columnar) []health.Point {
	out := make([]health.Point, 0, len(columns.At))
	for i, offset := range columns.At {
		point := health.Point{At: columns.T0 + offset, RxBps: columns.Rx[i], TxBps: columns.Tx[i]}
		if columns.Sig != nil {
			point.SignalDBm = columns.Sig[i]
		}
		if columns.Temp != nil {
			point.TemperatureMC = columns.Temp[i]
		}
		out = append(out, point)
	}
	return out
}

func TestSplitLiftsRatesOutOfTheClientTable(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1234, tx: 567, points: points(100, 3)})

	sections, _, err := split(snapshotJSON{rx: 1234, tx: 567, points: points(100, 3)}.encode(t))
	if err != nil {
		t.Fatalf("splitting: %v", err)
	}

	var rates map[string][2]int64
	if err := json.Unmarshal(sections[secRates], &rates); err != nil {
		t.Fatalf("decoding rates: %v", err)
	}
	if got := rates["aa:bb:cc:dd:ee:01"]; got != [2]int64{1234, 567} {
		t.Errorf("rates = %v, want [1234 567]", got)
	}

	var usage map[string][2]int64
	if err := json.Unmarshal(sections[secUsage], &usage); err != nil {
		t.Fatalf("decoding usage: %v", err)
	}
	if got := usage["aa:bb:cc:dd:ee:01"]; got != [2]int64{12340, 5670} {
		t.Errorf("usage = %v, want [12340 5670]", got)
	}

	// The identity table must carry none of it, or it would be marked changed
	// on every tick and the split would have bought nothing.
	var clients []map[string]any
	if err := json.Unmarshal(sections[secClients], &clients); err != nil {
		t.Fatalf("decoding clients: %v", err)
	}
	for _, field := range []string{"rx_bps", "tx_bps", "today_rx", "today_tx"} {
		if value, ok := clients[0][field]; ok && value != float64(0) {
			t.Errorf("client identity still carries %s = %v", field, value)
		}
	}

	// Throughput lives in the history point; health must not repeat it.
	var state map[string]any
	if err := json.Unmarshal(sections[secHealth], &state); err != nil {
		t.Fatalf("decoding health: %v", err)
	}
	if _, ok := state["rx_bps"]; ok {
		t.Error("health still carries rx_bps")
	}
}

func TestOnlyChangedSectionsTravel(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 5)})

	view := newViewer()
	first, ok := view.pull(t, hub, sectionsFor("overview"))
	if !ok {
		t.Fatal("the first frame carried nothing")
	}
	for _, name := range []string{secRouter, secHealth, secClients, secEvents, secSystem} {
		if _, sent := first[name]; !sent {
			t.Errorf("the first frame is missing %s", name)
		}
	}
	if _, sent := first["history_c"]; !sent {
		t.Error("the first frame did not carry the history in columnar form")
	}

	// A tick in which only throughput moved.
	mustApply(t, hub, snapshotJSON{rx: 2, tx: 2, points: points(105, 1)})
	second, ok := view.pull(t, hub, sectionsFor("overview"))
	if !ok {
		t.Fatal("the second frame carried nothing")
	}

	for _, name := range []string{secRouter, secEvents, secCredentials, secServices, secSystem} {
		if _, sent := second[name]; sent {
			t.Errorf("%s was resent although it had not changed", name)
		}
	}
	if _, sent := second[secHistory]; !sent {
		t.Error("the new history point did not travel")
	}
	if _, sent := second[secRates]; !sent {
		t.Error("the changed client rates did not travel")
	}

	// The whole point of the exercise: a steady tick must be small.
	encoded, _ := json.Marshal(second)
	if len(encoded) > 512 {
		t.Errorf("a steady tick is %d bytes, which is not a delta", len(encoded))
	}
}

func TestResumeMatchesAFullSync(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 900)})

	resuming := newViewer()
	resuming.pull(t, hub, sectionsFor("overview"))

	// Several ticks of drift, with something changing in each.
	for i := range int64(5) {
		mustApply(t, hub, snapshotJSON{
			rx: 10 + i, tx: 20 + i, points: points(1000+i, 1),
			eventNote: fmt.Sprintf(" %d", i),
		})
		resuming.pull(t, hub, sectionsFor("overview"))
	}

	fresh := newViewer()
	fresh.pull(t, hub, sectionsFor("overview"))

	wanted := sectionsFor("overview")
	resumedSections := map[string]json.RawMessage{}
	freshSections := map[string]json.RawMessage{}
	for _, name := range wanted {
		resumedSections[name] = resuming.sections[name]
		freshSections[name] = fresh.sections[name]
	}
	if !maps.EqualFunc(resumedSections, freshSections, func(a, b json.RawMessage) bool {
		return string(a) == string(b)
	}) {
		for name, want := range freshSections {
			if string(resuming.sections[name]) != string(want) {
				t.Errorf("section %s drifted:\n resumed %s\n  fresh  %s",
					name, resuming.sections[name], want)
			}
		}
	}
	if !reflect.DeepEqual(resuming.points, fresh.points) {
		t.Errorf("history drifted: resumed %d points, fresh %d",
			len(resuming.points), len(fresh.points))
	}
}

func TestStaleCursorFallsBackToAFullSync(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 10)})

	// A cursor from a previous process: right shape, wrong boot.
	stale := cursor{boot: hub.boot - 1, seq: 5, at: 105}
	held := map[string]bool{secHealth: true, secHistory: true, secRouter: true}

	payload, next, full, ok := hub.frame(sectionsFor("overview"), held, stale)
	if !ok {
		t.Fatal("a stale cursor got nothing at all")
	}
	if !full {
		t.Error("a stale cursor was answered with a patch rather than a full sync")
	}
	if next.boot != hub.boot {
		t.Errorf("the new cursor kept the stale boot %d", next.boot)
	}

	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("decoding the frame: %v", err)
	}
	if _, sent := frame["history_c"]; !sent {
		t.Error("a stale cursor did not get the history back")
	}
	if _, sent := frame[secHealth]; !sent {
		t.Error("a stale cursor did not get health back")
	}
}

func TestViewScopingLeavesTheQuietViewsQuiet(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 10)})

	view := newViewer()
	if _, ok := view.pull(t, hub, sectionsFor("events")); !ok {
		t.Fatal("the events view got nothing on connect")
	}

	// Everything a busy router does per second, none of which Events renders.
	mustApply(t, hub, snapshotJSON{rx: 99, tx: 99, points: points(110, 1)})
	if frame, ok := view.pull(t, hub, sectionsFor("events")); ok {
		t.Errorf("the events view was sent %v for a tick it does not render", frame)
	}
}

func TestChangingViewCostsOnlyWhatIsMissing(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 10)})

	view := newViewer()
	view.pull(t, hub, sectionsFor("overview"))

	// A view change refreshes the target view's sections. A single cursor cannot
	// prove that sections ignored by the old view stayed current.
	view.held = map[string]bool{}
	frame, ok := view.pull(t, hub, sectionsFor("control"))
	if !ok {
		t.Fatal("switching views got nothing")
	}
	if _, sent := frame[secServices]; !sent {
		t.Error("the section the new view needs did not travel")
	}
	for _, name := range []string{secHealth, secSystem, secRouter} {
		if _, sent := frame[name]; !sent {
			t.Errorf("%s was not refreshed for the new view", name)
		}
	}
}

func TestRateFloorHoldsBackAChattySection(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 3)})

	view := newViewer()
	view.pull(t, hub, sectionsFor("overview"))

	// Not forced this time, so the floors apply. Events has a five second
	// floor and has just been sent, so a changed message must wait.
	changed := snapshotJSON{rx: 1, tx: 1, points: points(103, 1), eventNote: " again"}
	if err := hub.apply(changed.encode(t), false); err != nil {
		t.Fatalf("applying: %v", err)
	}
	frame, _ := view.pull(t, hub, sectionsFor("overview"))
	if _, sent := frame[secEvents]; sent {
		t.Error("events travelled inside its own rate floor")
	}

	// Wind the clock back past the floor and it should go.
	hub.mu.Lock()
	hub.sections[secEvents].emittedAt = time.Now().Add(-time.Minute)
	hub.mu.Unlock()

	if err := hub.apply(changed.encode(t), false); err != nil {
		t.Fatalf("applying: %v", err)
	}
	frame, _ = view.pull(t, hub, sectionsFor("overview"))
	if _, sent := frame[secEvents]; !sent {
		t.Error("events never travelled, even once its floor had passed")
	}
}

func TestSlowViewerCoalescesRatherThanLosingPoints(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 1)})

	view := newViewer()
	view.pull(t, hub, sectionsFor("overview"))

	// Ten ticks pass while this viewer is not reading.
	for i := range int64(10) {
		mustApply(t, hub, snapshotJSON{rx: 2 + i, tx: 2 + i, points: points(101+i, 1)})
	}

	if _, ok := view.pull(t, hub, sectionsFor("overview")); !ok {
		t.Fatal("the slow viewer got nothing")
	}
	if len(view.points) != 11 {
		t.Errorf("the slow viewer has %d points, want 11 — a tick was lost", len(view.points))
	}
	for i, point := range view.points {
		if want := int64(100 + i); point.At != want {
			t.Errorf("point %d is at %d, want %d", i, point.At, want)
		}
	}
}

func TestColumnarHistoryRoundTrips(t *testing.T) {
	original := points(1_700_000_000, 900)
	decoded := decodeHistory(encodeHistory(original))
	if !reflect.DeepEqual(original, decoded) {
		t.Fatal("the columnar history did not survive the round trip")
	}

	asObjects, _ := json.Marshal(original)
	asColumns, _ := json.Marshal(encodeHistory(original))
	if len(asColumns) >= len(asObjects)/2 {
		t.Errorf("columnar is %d bytes against %d for objects, which is not worth the code",
			len(asColumns), len(asObjects))
	}
}

func TestColumnarDropsColumnsThatAreAllZero(t *testing.T) {
	wired := make([]health.Point, 3)
	for i := range wired {
		wired[i] = health.Point{At: int64(i), RxBps: 10, TxBps: 20}
	}
	columns := encodeHistory(wired)
	if columns.Sig != nil || columns.Temp != nil {
		t.Error("a router with no radio and no thermal zone still paid for both columns")
	}
	if !reflect.DeepEqual(decodeHistory(columns), wired) {
		t.Error("dropping the empty columns broke the round trip")
	}
}

func TestParseCursor(t *testing.T) {
	cases := map[string]cursor{
		"12345:67:890": {boot: 12345, seq: 67, at: 890},
		"":             {},
		"nonsense":     {},
		"1:2":          {},
		"a:2:3":        {},
		"1:2:3:4":      {},
	}
	for token, want := range cases {
		if got := parseCursor(token); got != want {
			t.Errorf("parseCursor(%q) = %+v, want %+v", token, got, want)
		}
	}
}

func TestFutureCursorFallsBackToFullSync(t *testing.T) {
	hub := newTestHub()
	mustApply(t, hub, snapshotJSON{rx: 1, tx: 1, points: points(100, 3)})

	cur := cursor{boot: hub.boot, seq: hub.seq + 1, at: 999}
	_, next, full, ok := hub.frame(sectionsFor("overview"), map[string]bool{secRouter: true}, cur)
	if !ok || !full {
		t.Fatal("a future cursor did not force a full sync")
	}
	if next.seq != hub.seq || next.at != 102 {
		t.Fatalf("corrected cursor = %+v", next)
	}
}

func TestUnsubscribeCannotRaceWake(t *testing.T) {
	hub := newTestHub()
	var group sync.WaitGroup
	for range 100 {
		_, unsubscribe := hub.Subscribe()
		group.Add(2)
		go func() { defer group.Done(); hub.wake() }()
		go func() { defer group.Done(); unsubscribe() }()
	}
	group.Wait()
}

func TestAcceptsEncoding(t *testing.T) {
	cases := map[string]bool{
		"gzip":           true,
		"br, gzip;q=1":   true,
		"gzip;q=0":       false,
		"gzip;q=0.0, br": false,
		"br":             false,
		"xgzip":          false,
	}
	for header, want := range cases {
		if got := acceptsEncoding(header, "gzip"); got != want {
			t.Errorf("acceptsEncoding(%q) = %v, want %v", header, got, want)
		}
	}
}
