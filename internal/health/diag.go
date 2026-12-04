package health

import (
	"github.com/codelif/pi-router/internal/pingrelay"
	"github.com/codelif/pi-router/internal/shaper"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// DiagReport is everything recorded about the uplink over a window, enough to
// say what a hiccup was without reading logs.
type DiagReport struct {
	Now      int64                `json:"now"`
	Hours    int                  `json:"hours"`
	State    State                `json:"state"`
	Wireless *telemetry.Wireless  `json:"wireless,omitempty"`
	Summary  DiagSummary          `json:"summary"`
	Probes   map[string]ProbeStat `json:"probes"`
	Outages  []store.Outage       `json:"outages"`
	Events   []store.LinkEvent    `json:"events"`
	Minutes  []store.LinkMinute   `json:"minutes"`
	// Failures are the most recent checks that did not come back clean.
	Failures []store.Probe `json:"failures"`
	// PingRelay counts relayed client pings since routerd started.
	PingRelay *pingrelay.Stats `json:"ping_relay,omitempty"`
	// Shaping is the queues as installed now; Autorate is set when the
	// totals move on their own.
	Shaping  *shaper.Status         `json:"shaping,omitempty"`
	Autorate *shaper.AutorateStatus `json:"autorate,omitempty"`
}

// DiagSummary condenses the window into the figures worth glancing at.
type DiagSummary struct {
	GatewaySent    int64            `json:"gateway_sent"`
	GatewayLost    int64            `json:"gateway_lost"`
	GatewayRTTAvg  int64            `json:"gateway_rtt_avg_us"`
	GatewayRTTMax  int64            `json:"gateway_rtt_max_us"`
	SignalAvg      int64            `json:"signal_avg"`
	SignalMin      int64            `json:"signal_min"`
	TxRetries      int64            `json:"tx_retries"`
	BeaconLoss     int64            `json:"beacon_loss"`
	NotReadyS      int64            `json:"not_ready_s"`
	OutageCount    map[string]int   `json:"outage_count"`
	OutageMs       map[string]int64 `json:"outage_ms"`
	LongestOutages map[string]int64 `json:"longest_outage_ms"`
}

// ProbeStat is how one kind of check fared.
type ProbeStat struct {
	Count    int            `json:"count"`
	Verdicts map[string]int `json:"verdicts"`
	P50Us    int64          `json:"p50_us"`
	P95Us    int64          `json:"p95_us"`
	MaxUs    int64          `json:"max_us"`
}
