// Package health keeps the router working without supervision.
//
// The previous implementation ran as a systemd timer every thirty seconds,
// cold-starting a Python interpreter each time — roughly 2,900 process spawns
// a day to answer questions the kernel can answer in microseconds. This is a
// resident loop instead, which additionally lets it react to a link going down
// the moment the kernel says so rather than up to thirty seconds later.
//
// The controlling principle is fail-open. Every failure path must end with
// clients able to reach the internet by the most direct route available. A
// router that protects traffic it can no longer carry is worse than one that
// carries it unprotected.
package health

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/captive"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/egress"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// Runtime keys the supervisor maintains.
const (
	RuntimeCaptiveOnline   = "captive_online"
	RuntimeCaptiveCheckAt  = "captive_check_at"
	RuntimeTunnelHealthy   = "tunnel_healthy"
	RuntimeTunnelEgress    = "tunnel_egress"
	RuntimeTunnelLatencyUs = "tunnel_latency_us"
	RuntimeTunnelCheckAt   = "tunnel_check_at"
	RuntimeTunnelFailures  = "tunnel_failures"
	RuntimeEffectiveMode   = "effective_egress_mode"
	RuntimeIntercepting    = "intercepting"
	RuntimeLastCycleAt     = "last_cycle_at"

	// SettingEgressMode is the operator's requested mode, which differs from
	// the effective mode whenever the tunnel is unhealthy and we have failed
	// open.
	SettingEgressMode = "egress_mode"
)

// Supervisor runs the health loop.
type Supervisor struct {
	cfg     *config.Config
	store   *store.Store
	egress  *egress.Controller
	captive captive.Driver
	prober  *captive.Prober
	log     *slog.Logger

	links    *telemetry.LinkReader
	wireless *telemetry.WirelessReader
	meter    *telemetry.ClientMeter

	// history is the per-second series the dashboard animates. It lives in
	// memory because persisting a sample per second would be a great deal of
	// disk churn for data nobody reads once the page closes.
	history *Ring

	mu           sync.RWMutex
	state        State
	captiveFails int

	// appliedRuleset is the digest of the ruleset last installed. The
	// configuration can change the rules without changing the mode — a new
	// bypass prefix, the NTP redirects — and a mode that never flips would
	// otherwise leave those changes rendered but never applied. Empty after a
	// restart, so the first cycle re-applies once and settles.
	appliedRuleset string

	leaseMu sync.RWMutex
	leases  []telemetry.Lease

	liveMu      sync.RWMutex
	liveClients map[string]telemetry.ClientRates

	trigger chan reason
	// subscribers receive a nudge whenever state changes, so the console can
	// push an update instead of polling.
	subscribers map[chan struct{}]struct{}
	subMu       sync.Mutex
}

// reason explains why a cycle was requested, for the log.
type reason string

const (
	reasonTick    reason = "tick"
	reasonLinkUp  reason = "link-up"
	reasonManual  reason = "manual"
	reasonModeSet reason = "mode-change"
	reasonStartup reason = "startup"
)

// State is the supervisor's view of the router.
type State struct {
	CaptiveOnline  bool      `json:"captive_online"`
	CaptiveChecked time.Time `json:"captive_checked"`
	TunnelHealthy  bool      `json:"tunnel_healthy"`
	TunnelEgress   string    `json:"tunnel_egress,omitempty"`
	TunnelLatency  int64     `json:"tunnel_latency_us,omitempty"`
	TunnelFailures int       `json:"tunnel_failures"`
	RequestedMode  string    `json:"requested_mode"`
	EffectiveMode  string    `json:"effective_mode"`
	Intercepting   bool      `json:"intercepting"`
	LastCycle      time.Time `json:"last_cycle"`
	LastError      string    `json:"last_error,omitempty"`

	RxBps int64 `json:"rx_bps"`
	TxBps int64 `json:"tx_bps"`
}

// Options configures a Supervisor.
type Options struct {
	Config   *config.Config
	Store    *store.Store
	Egress   *egress.Controller
	Captive  captive.Driver
	Links    *telemetry.LinkReader
	Wireless *telemetry.WirelessReader
	Meter    *telemetry.ClientMeter
	Logger   *slog.Logger
}

// New builds a supervisor.
func New(opts Options) *Supervisor {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Supervisor{
		cfg:     opts.Config,
		store:   opts.Store,
		egress:  opts.Egress,
		captive: opts.Captive,
		prober: captive.NewProber(
			opts.Config.Captive.ProbeURL,
			opts.Config.Captive.ProbeTimeout.Or(10*time.Second),
		),
		links:       opts.Links,
		wireless:    opts.Wireless,
		meter:       opts.Meter,
		log:         logger,
		history:     NewRing(900), // fifteen minutes at one sample per second
		trigger:     make(chan reason, 8),
		subscribers: map[chan struct{}]struct{}{},
	}
}

// State returns the current view.
func (s *Supervisor) State() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

// History returns the in-memory per-second series.
func (s *Supervisor) History() []Point { return s.history.Points() }

// HistorySince returns only the points newer than the given unix second, for
// a caller that already holds everything up to it.
func (s *Supervisor) HistorySince(at int64) []Point { return s.history.Since(at) }

// Subscribe returns a channel nudged whenever state changes.
func (s *Supervisor) Subscribe() (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	s.subMu.Lock()
	s.subscribers[channel] = struct{}{}
	s.subMu.Unlock()

	return channel, func() {
		s.subMu.Lock()
		delete(s.subscribers, channel)
		close(channel)
		s.subMu.Unlock()
	}
}

func (s *Supervisor) notify() {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for channel := range s.subscribers {
		select {
		case channel <- struct{}{}:
		default:
			// A subscriber that has not drained its nudge will see the next
			// one; these are edge signals, not a queue.
		}
	}
}

// Trigger requests an immediate health cycle.
func (s *Supervisor) Trigger() {
	select {
	case s.trigger <- reasonManual:
	default:
	}
}

// Run drives the supervisor until the context is cancelled.
//
// Two cadences run concurrently: a fast sampling tick that only reads counters,
// and a slower health cycle that may reconfigure the network. Separating them
// means the dashboard gets smooth per-second throughput without provoking a
// captive portal login attempt every second.
func (s *Supervisor) Run(ctx context.Context) error {
	sampleInterval := time.Second
	healthInterval := s.cfg.Captive.ProbeInterval.Or(30 * time.Second)

	sampleTicker := time.NewTicker(sampleInterval)
	defer sampleTicker.Stop()
	healthTicker := time.NewTicker(healthInterval)
	defer healthTicker.Stop()

	rollupTicker := time.NewTicker(time.Minute)
	defer rollupTicker.Stop()

	maintenanceTicker := time.NewTicker(6 * time.Hour)
	defer maintenanceTicker.Stop()

	// Watch for link state changes so a reconnecting uplink is noticed
	// immediately rather than at the next scheduled cycle.
	linkEvents := s.watchLinks(ctx)

	s.runCycle(ctx, reasonStartup)

	var backoffUntil time.Time

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-sampleTicker.C:
			s.sample(ctx)

		case <-rollupTicker.C:
			s.rollup(ctx)

		case <-maintenanceTicker.C:
			s.maintenance(ctx)

		case <-healthTicker.C:
			// When everything has been failing, back off rather than
			// hammering an unreachable portal every thirty seconds.
			if time.Now().Before(backoffUntil) {
				continue
			}
			backoffUntil = s.runCycle(ctx, reasonTick)

		case why := <-s.trigger:
			backoffUntil = s.runCycle(ctx, why)

		case event := <-linkEvents:
			if event {
				s.log.Info("uplink came up; checking connectivity immediately")
				backoffUntil = s.runCycle(ctx, reasonLinkUp)
			} else {
				s.log.Warn("uplink went down")
				s.recordLinkDown(ctx)
			}
		}
	}
}

// runCycle performs one full health evaluation and returns a time before which
// the next scheduled cycle should be skipped.
func (s *Supervisor) runCycle(ctx context.Context, why reason) time.Time {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	started := time.Now()
	s.log.Debug("health cycle starting", "reason", string(why))

	defer func() {
		s.mu.Lock()
		s.state.LastCycle = started
		s.mu.Unlock()
		s.store.SetRuntime(ctx, RuntimeLastCycleAt,
			fmt.Sprint(started.Unix()))
		s.notify()
	}()

	online := s.ensureCaptive(ctx)
	if !online {
		// No internet at all. Interception must come down: leaving clients
		// pointed at a proxy that cannot reach its server means they cannot
		// even see the portal to authenticate against.
		s.failOpen(ctx, "no upstream connectivity")
		s.captiveFails++
		return time.Now().Add(s.backoff())
	}
	s.captiveFails = 0

	requested := s.requestedMode(ctx)
	if requested == string(config.EgressNative) {
		s.applyNative(ctx, "native mode is selected")
		return time.Time{}
	}

	s.ensureTunnel(ctx)
	return time.Time{}
}

// backoff grows the interval between cycles while everything is failing.
func (s *Supervisor) backoff() time.Duration {
	base := s.cfg.Captive.ProbeInterval.Or(30 * time.Second)
	maximum := s.cfg.Captive.MaxBackoff.Or(10 * time.Minute)
	if s.captiveFails <= 1 {
		return 0
	}
	// Exponential, capped. A portal outage lasting hours should not generate
	// thousands of pointless login attempts.
	factor := math.Pow(2, float64(min(s.captiveFails-1, 8)))
	delay := time.Duration(float64(base) * factor)
	return min(delay, maximum)
}

// ensureCaptive makes sure the router has real internet access, logging in if
// the portal has expired.
func (s *Supervisor) ensureCaptive(ctx context.Context) bool {
	online := s.prober.Online(ctx)
	now := time.Now()

	s.store.SetRuntime(ctx, RuntimeCaptiveCheckAt, fmt.Sprint(now.Unix()))

	if online {
		s.setCaptive(ctx, true)
		s.store.TouchActive(ctx)
		return true
	}

	// The portal intercepts by answering requests it did not originate, so a
	// failed probe means we are behind it again. Interception must come down
	// before attempting a login, or the login request itself gets tunnelled
	// into a proxy that cannot reach anything.
	s.failOpen(ctx, "captive session expired")
	s.setCaptive(ctx, false)

	if s.attemptLogin(ctx) {
		s.setCaptive(ctx, true)
		return true
	}
	return false
}

// attemptLogin tries each enabled credential in turn.
func (s *Supervisor) attemptLogin(ctx context.Context) bool {
	candidates, err := s.store.LoginOrder(ctx)
	if err != nil {
		s.log.Error("could not read credentials", "error", err)
		s.store.AddEvent(ctx, store.LevelError, "captive",
			"Could not read stored credentials", 0, "")
		return false
	}
	if len(candidates) == 0 {
		s.store.AddEvent(ctx, store.LevelError, "captive",
			"No enabled captive credentials are available", 0, "")
		return false
	}

	client := captive.Client(s.cfg.Captive.LoginTimeout.Or(15 * time.Second))
	retry := s.cfg.Captive.RetryCooldown.Or(5 * time.Minute)
	transient := s.cfg.Captive.ErrorCooldown.Or(time.Minute)

	var skipped int
	for _, candidate := range candidates {
		if remaining := store.Cooldown(candidate.Credential, time.Now(), retry, transient); remaining > 0 {
			skipped++
			continue
		}

		s.store.RecordAttempt(ctx, candidate.ID)
		result := s.captive.Login(ctx, client, candidate.Username, candidate.Password)

		if result.Outcome == captive.OutcomeAccepted {
			// The portal claiming success is not the same as having
			// internet: some gateways answer optimistically and only then
			// bind the session. Confirm before believing it.
			if !s.confirmOnline(ctx) {
				s.store.RecordFailure(ctx, candidate.ID, store.StatusPortalError,
					"portal reported success but connectivity did not follow")
				continue
			}
			switched, err := s.store.RecordSuccess(ctx, candidate.ID)
			if err != nil {
				s.log.Error("recording a successful login", "error", err)
			}
			message := "Captive login succeeded with " + candidate.Username
			if switched {
				message = "Captive login switched to " + candidate.Username
			}
			s.store.AddEvent(ctx, store.LevelInfo, "captive", message, candidate.ID, "")
			return true
		}

		status := outcomeToStatus(result.Outcome)
		s.store.RecordFailure(ctx, candidate.ID, status, result.Message)

		level := store.LevelWarning
		if !result.Outcome.Terminal() {
			level = store.LevelError
		}
		s.store.AddEvent(ctx, level, "credentials",
			candidate.Username+": "+result.Message, candidate.ID, "")

		// A transport failure is not a verdict on this account — the gateway
		// is unreachable for every account. Walking the rest of the list would
		// mark a dozen healthy credentials as failed and put all of them into
		// cooldown, so the next cycle has nothing left to try. Stop here and
		// let the caller's backoff handle it.
		if result.Outcome == captive.OutcomeNetworkError {
			s.log.Warn("the campus gateway is unreachable; not trying further credentials",
				"error", result.Message)
			s.store.AddEvent(ctx, store.LevelError, "captive",
				"The campus gateway is unreachable: "+result.Message, 0, "")
			return false
		}
	}

	if skipped == len(candidates) {
		// Everything is in cooldown; that is the retry policy working, not a
		// new failure, so it does not deserve an error event of its own.
		s.log.Info("every credential is in cooldown", "count", skipped)
		return false
	}
	s.store.AddEvent(ctx, store.LevelError, "captive",
		"Captive login failed for all enabled credentials", 0, "")
	return false
}

// ReleaseSession signs the given credential out of the captive portal.
//
// This exists so that an account can be freed for use somewhere else: the
// gateway grants one session per account, and until this router gives its
// session up, signing in on a phone across campus is refused. Only the device
// that opened a session can end it, so this works precisely because the router
// is the one holding it.
//
// The runtime pointers are cleared whatever the portal says. A gateway that
// will not take the logout is worth reporting, but the operator has already
// decided this account is not ours to hold, and leaving the router believing
// it still owns a session it has disowned is worse than a stale session
// upstream — which the portal will time out on its own anyway.
func (s *Supervisor) ReleaseSession(ctx context.Context, id int64) error {
	cred, err := s.store.Credential(ctx, id)
	if err != nil {
		return err
	}

	client := captive.Client(s.cfg.Captive.LoginTimeout.Or(15 * time.Second))
	logoutErr := s.captive.Logout(ctx, client, cred.Username)

	if clearErr := s.store.ClearActiveCredential(ctx); clearErr != nil {
		s.log.Error("clearing the active credential", "error", clearErr)
	}

	if logoutErr != nil {
		s.log.Warn("the portal did not confirm the sign-out",
			"credential", cred.Username, "error", logoutErr)
		s.store.AddEvent(ctx, store.LevelWarning, "captive",
			"The portal did not confirm signing "+cred.Username+" out: "+logoutErr.Error(),
			id, "")
	} else {
		s.store.AddEvent(ctx, store.LevelInfo, "captive",
			"Signed "+cred.Username+" out of the campus portal", id, "")
	}

	// The router has just given up its own internet access. Take the next
	// credential immediately rather than waiting out the probe interval.
	s.Trigger()
	return logoutErr
}

// confirmOnline re-probes a few times after a reported login success.
func (s *Supervisor) confirmOnline(ctx context.Context) bool {
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Second):
			}
		}
		if s.prober.Online(ctx) {
			return true
		}
	}
	return false
}

// ensureTunnel brings up tunnelled egress, or fails open if it cannot.
func (s *Supervisor) ensureTunnel(ctx context.Context) {
	// Before probing, make sure there is something to probe. The check dials
	// the tunnel's own inbound, so a stopped tunnel fails it every time — and
	// the only code that starts the tunnel runs after the check passes. Left
	// as it was, the first fail-open was permanent: the router would report
	// "xray requested, native effective" for ever, with a healthy uplink and
	// nothing obviously wrong.
	//
	// This is also the recovery path after a restart, since routerd stops the
	// tunnel when it fails open and does not remember that it did.
	if started, err := s.egress.EnsureTunnelRunning(ctx); err != nil {
		s.log.Error("starting the tunnel", "error", err)
		s.store.AddEvent(ctx, store.LevelError, "egress",
			"Could not start the tunnel: "+err.Error(), 0, "")
	} else if started {
		s.log.Info("started the tunnel process before probing it")
		// Give it a moment to bind its inbound; probing immediately would
		// count a failure against a process that is still starting.
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}

	probe := s.egress.ProbeTunnel(ctx)
	now := time.Now()

	s.store.SetRuntime(ctx, RuntimeTunnelCheckAt, fmt.Sprint(now.Unix()))
	s.store.SetRuntime(ctx, RuntimeTunnelEgress, probe.EgressIP)
	if probe.Latency > 0 {
		s.store.SetRuntime(ctx, RuntimeTunnelLatencyUs,
			fmt.Sprint(probe.Latency.Microseconds()))
	}

	if probe.Healthy {
		s.mu.Lock()
		s.state.TunnelHealthy = true
		s.state.TunnelEgress = probe.EgressIP
		s.state.TunnelLatency = probe.Latency.Microseconds()
		s.state.TunnelFailures = 0
		s.state.LastError = ""
		s.mu.Unlock()
		s.store.SetRuntime(ctx, RuntimeTunnelFailures, "0")

		s.store.Transition(ctx, RuntimeTunnelHealthy, "1",
			store.LevelInfo, "egress", "Tunnel is healthy")

		desired := s.egress.Digest(true)
		if !s.egress.InterceptActive(ctx) || s.appliedRuleset != desired {
			if err := s.egress.Apply(ctx, egress.ModeTunnelled); err != nil {
				s.log.Error("enabling tunnelled egress", "error", err)
				s.store.AddEvent(ctx, store.LevelError, "egress",
					"Could not enable tunnelled routing: "+err.Error(), 0, "")
				s.failOpen(ctx, "could not enable interception")
				return
			}
			s.store.AddEvent(ctx, store.LevelInfo, "egress",
				"Transparent routing enabled", 0, "")
			// The ruleset was replaced, which zeroes the per-device counters.
			s.meter.Reset()
			s.appliedRuleset = desired
		}
		s.setEffectiveMode(ctx, string(egress.ModeTunnelled), true)
		return
	}

	// A check that answered through the tunnel without naming an address
	// proves the tunnel is carrying traffic — see egress.Probe.Inconclusive.
	// It leaves the egress address unconfirmed, so it cannot count as health
	// either: the failure counter is left exactly where it was, and the next
	// cycle decides. Counting it as a failure is what fails a working router
	// open the moment its check endpoint starts rate-limiting.
	if probe.Inconclusive {
		s.mu.Lock()
		s.state.LastError = probe.Err.Error()
		s.mu.Unlock()
		s.log.Warn("tunnel check did not report an address; tunnel carried the "+
			"request, so interception stays", "error", probe.Err)
		return
	}

	// A single failed probe is not enough: a transient packet loss on a
	// campus link is common, and tearing down the tunnel on every blip would
	// flap the whole network.
	s.mu.Lock()
	s.state.TunnelFailures++
	failures := s.state.TunnelFailures
	s.state.TunnelHealthy = false
	s.state.TunnelEgress = probe.EgressIP
	if probe.Err != nil {
		s.state.LastError = probe.Err.Error()
	}
	s.mu.Unlock()
	s.store.SetRuntime(ctx, RuntimeTunnelFailures, fmt.Sprint(failures))

	threshold := max(s.cfg.Egress.Xray.FailureThreshold, 1)
	if failures < threshold {
		s.log.Warn("tunnel probe failed",
			"failures", failures, "threshold", threshold, "error", probe.Err)
		return
	}

	detail := "the tunnel stopped carrying traffic"
	if probe.Err != nil {
		detail = probe.Err.Error()
	}
	s.failOpen(ctx, detail)
}

// failOpen removes interception so clients reach the internet directly.
//
// This is the single most important behaviour in the package. Whatever has
// gone wrong, the outcome must be a working network: an unprotected client is
// recoverable, a client with no connectivity at all cannot even be used to fix
// the problem.
func (s *Supervisor) failOpen(ctx context.Context, why string) {
	if !s.egress.InterceptActive(ctx) {
		s.setEffectiveMode(ctx, string(egress.ModeNative), false)
		return
	}

	if err := s.egress.Apply(ctx, egress.ModeNative); err != nil {
		// Even this failing is worth surfacing loudly: it means clients may
		// be stranded, which is the one outcome the design exists to prevent.
		s.log.Error("could not fail open", "error", err, "reason", why)
		s.store.AddEvent(ctx, store.LevelError, "egress",
			"Could not remove transparent routing: "+err.Error(), 0, "")
		return
	}
	s.meter.Reset()
	s.appliedRuleset = s.egress.Digest(false)

	changed, _ := s.store.Transition(ctx, RuntimeTunnelHealthy, "0",
		store.LevelWarning, "egress", "Failing open to direct routing: "+why)
	if !changed {
		s.store.AddEvent(ctx, store.LevelWarning, "egress",
			"Failing open to direct routing: "+why, 0, "")
	}
	s.setEffectiveMode(ctx, string(egress.ModeNative), false)
}

// applyNative puts the router into operator-selected native mode.
//
// Applied only when something differs. This runs on every cycle while native
// mode is selected, and re-applying the ruleset replaces the table — which
// zeroes the per-device counters, so an unconditional apply quietly discarded
// a sample of every device's accounting every thirty seconds.
func (s *Supervisor) applyNative(ctx context.Context, why string) {
	desired := s.egress.Digest(false)
	if s.appliedRuleset == desired && !s.egress.InterceptActive(ctx) {
		s.setEffectiveMode(ctx, string(egress.ModeNative), false)
		return
	}

	if err := s.egress.Apply(ctx, egress.ModeNative); err != nil {
		s.log.Error("applying native mode", "error", err)
		s.store.AddEvent(ctx, store.LevelError, "egress",
			"Could not apply native routing: "+err.Error(), 0, "")
		return
	}
	s.meter.Reset()
	s.appliedRuleset = s.egress.Digest(false)
	s.setEffectiveMode(ctx, string(egress.ModeNative), false)
	s.store.Transition(ctx, RuntimeEffectiveMode, string(egress.ModeNative),
		store.LevelInfo, "egress", "Native routing active: "+why)
}

// ReapplyRuleset re-installs the packet filter in whatever mode is currently
// effective.
//
// For changes that alter the ruleset without altering the mode — blocking a
// device is the one that exists today. It reads the effective mode rather than
// the requested one, so re-applying while failed open does not quietly drag the
// router back into tunnelling a tunnel that is still broken.
func (s *Supervisor) ReapplyRuleset(ctx context.Context) error {
	s.mu.Lock()
	tunnelling := s.state.EffectiveMode == string(egress.ModeTunnelled)
	s.mu.Unlock()

	mode := egress.ModeNative
	if tunnelling {
		mode = egress.ModeTunnelled
	}
	if err := s.egress.Apply(ctx, mode); err != nil {
		return err
	}

	// Applying replaces the table, which zeroes the per-device counters. The
	// meter has to be told, or the next sample reads the reset as an enormous
	// negative delta.
	s.meter.Reset()
	s.appliedRuleset = s.egress.Digest(tunnelling)
	return nil
}

// SetMode records an operator's requested egress mode and applies it.
func (s *Supervisor) SetMode(ctx context.Context, mode string, actor string) error {
	switch config.EgressMode(mode) {
	case config.EgressNative, config.EgressXray:
	default:
		return fmt.Errorf("unknown egress mode %q", mode)
	}

	previous, _ := s.store.Setting(ctx, SettingEgressMode, string(config.EgressXray))
	if err := s.store.SetSetting(ctx, SettingEgressMode, mode); err != nil {
		return err
	}
	if previous != mode {
		s.store.AddEvent(ctx, store.LevelWarning, "admin",
			"Changed egress mode to "+mode, 0, actor)
	}

	s.mu.Lock()
	s.state.RequestedMode = mode
	s.mu.Unlock()

	select {
	case s.trigger <- reasonModeSet:
	default:
	}
	return nil
}

// RestartTunnel restarts the tunnel process and re-evaluates.
func (s *Supervisor) RestartTunnel(ctx context.Context, actor string) error {
	requested := s.requestedMode(ctx)
	if requested == string(config.EgressNative) {
		return errors.New("the tunnel is disabled in native mode")
	}

	// Interception comes down first: restarting the process underneath live
	// interception strands every client for the duration.
	s.failOpen(ctx, "restarting the tunnel")

	if err := s.egress.Apply(ctx, egress.ModeTunnelled); err != nil {
		return fmt.Errorf("restarting the tunnel: %w", err)
	}
	s.store.AddEvent(ctx, store.LevelWarning, "admin", "Restarted the tunnel", 0, actor)

	s.mu.Lock()
	s.state.TunnelFailures = 0
	s.mu.Unlock()

	select {
	case s.trigger <- reasonManual:
	default:
	}
	return nil
}

func (s *Supervisor) requestedMode(ctx context.Context) string {
	mode, err := s.store.Setting(ctx, SettingEgressMode, string(s.cfg.Egress.Mode))
	if err != nil {
		return string(s.cfg.Egress.Mode)
	}
	s.mu.Lock()
	s.state.RequestedMode = mode
	s.mu.Unlock()
	return mode
}

func (s *Supervisor) setCaptive(ctx context.Context, online bool) {
	s.mu.Lock()
	s.state.CaptiveOnline = online
	s.state.CaptiveChecked = time.Now()
	s.mu.Unlock()

	value := "0"
	level, message := store.LevelWarning, "Captive session expired"
	if online {
		value, level, message = "1", store.LevelInfo, "Captive session is online"
	}
	s.store.Transition(ctx, RuntimeCaptiveOnline, value, level, "captive", message)
}

func (s *Supervisor) setEffectiveMode(ctx context.Context, mode string, intercepting bool) {
	s.mu.Lock()
	s.state.EffectiveMode = mode
	s.state.Intercepting = intercepting
	s.mu.Unlock()

	s.store.SetRuntime(ctx, RuntimeEffectiveMode, mode)
	if intercepting {
		s.store.SetRuntime(ctx, RuntimeIntercepting, "1")
	} else {
		s.store.SetRuntime(ctx, RuntimeIntercepting, "0")
	}
}

func (s *Supervisor) recordLinkDown(ctx context.Context) {
	s.setCaptive(ctx, false)
	s.store.MarkWANUnavailable(ctx)
	s.notify()
}

func outcomeToStatus(outcome captive.Outcome) string {
	switch outcome {
	case captive.OutcomeQuotaExceeded:
		return store.StatusQuotaExceeded
	case captive.OutcomeTimeExpired:
		return store.StatusTimeExpired
	case captive.OutcomeSessionLimit:
		return store.StatusSessionLimit
	case captive.OutcomeAccountLocked:
		return store.StatusAccountLocked
	case captive.OutcomeRejected:
		return store.StatusRejected
	case captive.OutcomeNetworkError:
		return store.StatusNetworkError
	default:
		// Genuinely unclassifiable: the portal answered with something no
		// phrase in the driver recognises. Worth an operator's attention,
		// which is exactly why everything else above has been taken out of it.
		return store.StatusPortalError
	}
}
