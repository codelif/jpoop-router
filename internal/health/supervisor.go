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
//
// The second principle is that nothing already running gets cut. Flows are
// pinned to the path they started on (see egress.RenderRuleset), failing open
// only steers new ones, and nothing fails open over a fault that direct
// routing would suffer from just the same.
package health

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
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
	// RuntimeGatewayReachable dedupes "gateway unreachable" events, which
	// would otherwise land every few seconds while the ladder retries
	RuntimeGatewayReachable = "gateway_reachable"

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

	// retryBursts counts consecutive cycles that failed only on conditions
	// which end by themselves, and so were retried immediately instead of
	// backed off. Capped, because a gateway stuck on "login limit" would
	// otherwise turn a five-second courtesy into a permanent poll.
	retryBursts int
	retryTimer  *time.Timer

	// unreachableFails counts cycles in a row where the gateway could not be
	// reached at all. those retry on their own short ladder, since waiting
	// ten minutes for a gateway that came back after five seconds is the
	// "switching takes minutes" the operator kept seeing.
	unreachableFails int

	// uplink is the last readiness the link watcher saw.
	uplink      telemetry.Readiness
	uplinkReady bool
	uplinkSeen  bool

	// lastTunnelProbe paces the tunnel check, which has its own interval:
	// the captive check runs far more often than the egress check endpoint
	// would tolerate being asked.
	lastTunnelProbe time.Time

	minute minute
	radio  radioState

	// appliedRuleset is the digest of the ruleset last installed. The
	// configuration can change the rules without changing the mode — a new
	// bypass prefix, the NTP redirects, a device running out of allowance — and
	// a mode that never flips would otherwise leave those changes rendered but
	// never applied. Empty after a restart, so the first cycle re-applies once
	// and settles.
	//
	// Guarded by mu: the health loop writes it, and so does an operator
	// blocking a device on the socket goroutine. Reach it through
	// appliedDigest and setAppliedDigest rather than directly.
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
	reasonRetry   reason = "retry"
	// reasonSwitch: a session was just given up on purpose, so the next
	// login goes ahead without first asking whether we are online.
	reasonSwitch reason = "switch"
	// reasonSessionLost: the portal itself said our session is gone.
	reasonSessionLost reason = "session-lost"
)

// maxUnreachableRetry caps the retry ladder for an unreachable gateway.
const maxUnreachableRetry = 30 * time.Second

// maxRetryBursts caps how many cycles in a row may skip the backoff because
// the failure looked like it would clear on its own. About a minute of trying
// at the transient cooldown, after which the ordinary backoff takes over —
// long enough to ride out a device signing out, short of a busy loop.
const maxRetryBursts = 12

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

	// CaptiveVerdict is the last connectivity check's conclusion.
	CaptiveVerdict string              `json:"captive_verdict,omitempty"`
	UplinkReady    bool                `json:"uplink_ready"`
	Uplink         telemetry.Readiness `json:"uplink"`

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
			[]string{opts.Config.Captive.ProbeURL, opts.Config.Captive.ProbeAltURL},
			opts.Config.Captive.ProbeTimeout.Or(10*time.Second),
			opts.Config.Captive.ProbeRounds,
			opts.Config.Captive.ProbeSpacing.Or(2*time.Second),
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
	state := s.state
	state.Uplink = s.uplink
	state.UplinkReady = s.uplinkReady
	return state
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
func (s *Supervisor) Trigger() { s.request(reasonManual) }

func (s *Supervisor) request(why reason) {
	select {
	case s.trigger <- why:
	default:
	}
}

// appliedDigest returns the digest of the ruleset last installed.
func (s *Supervisor) appliedDigest() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.appliedRuleset
}

// setAppliedDigest records the digest of the ruleset just installed.
func (s *Supervisor) setAppliedDigest(digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appliedRuleset = digest
}

// scheduleRetry asks for another cycle after the given delay.
//
// The health ticker runs on its own slow cadence and the backoff can only
// make it slower — nothing in Run brings a cycle *forward*. Without this, a
// five-second cooldown would mean "at the next thirty-second tick", which is
// not what anybody configuring five seconds is asking for.
func (s *Supervisor) scheduleRetry(after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retryTimer != nil {
		s.retryTimer.Stop()
	}
	s.retryTimer = time.AfterFunc(after, func() {
		select {
		case s.trigger <- reasonRetry:
		default:
		}
	})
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
	// whatever was open when the daemon stopped was not watched since
	s.store.CloseOutage(ctx, "", time.Now().UnixMilli())

	linkEvents := s.watchLinks(ctx)
	go s.keepalive(ctx)
	go s.pingGateway(ctx)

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
			s.flushMinute(ctx)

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

		case event, ok := <-linkEvents:
			if !ok {
				linkEvents = nil
				continue
			}
			s.recordLinkEvent(ctx, event)
			if event.ready {
				s.log.Info("uplink is ready; checking connectivity immediately",
					"address", event.state.Address, "gateway", event.state.Gateway)
				s.unreachableFails = 0
				backoffUntil = s.runCycle(ctx, reasonLinkUp)
			} else {
				s.log.Warn("uplink lost its address or route",
					"up", event.state.Up, "address", event.state.Address)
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

	online, pass := s.ensureCaptive(ctx, why)
	if !online {
		// Deliberately no fail-open here. Without a session the campus lets
		// nothing out, so direct routing reaches exactly as far as the tunnel
		// does, and flipping would only cut every flow on the LAN. Clients
		// can still see the portal: it is in the bypass set.
		switch {
		case !s.uplinkIsReady():
			// the watcher calls the next cycle the moment the route is back
			s.retryBursts = 0
			return time.Time{}

		case pass.unreachable:
			s.unreachableFails++
			_, transient := s.cfg.Captive.Cooldowns()
			delay := transient << min(s.unreachableFails-1, 6)
			s.scheduleRetry(min(delay, maxUnreachableRetry))
			return time.Time{}

		case pass.retryable && s.retryBursts < maxRetryBursts:
			// A pass that failed only on conditions which end by themselves,
			// the gateway's login limit is the one that happens, is worth
			// coming straight back to.
			s.retryBursts++
			_, transient := s.cfg.Captive.Cooldowns()
			s.scheduleRetry(transient)
			return time.Time{}
		}

		s.retryBursts = 0
		s.captiveFails++
		return time.Now().Add(s.backoff())
	}
	s.unreachableFails = 0
	s.captiveFails = 0
	s.retryBursts = 0

	// A credential that spends its allowance mid-session, or whose low-usage
	// window opens while it is signed in, would otherwise keep the session
	// forever: the probe goes on succeeding, so nothing ever looks for a
	// different account. Handing the session on is the only thing that makes
	// either rule bind at all.
	s.releaseUnavailableSession(ctx)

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
func (s *Supervisor) ensureCaptive(ctx context.Context, why reason) (bool, loginPass) {
	var check captive.Check
	switch why {
	case reasonSwitch, reasonSessionLost:
		// we already know: asking would only add the probe's round trip to
		// the time every client spends offline
		check = captive.Check{Verdict: captive.VerdictCaptive, Detail: "the session was " + string(why)}
	default:
		check = s.prober.Check(ctx)
		s.recordProbe(ctx, "captive", check)
	}
	s.store.SetRuntime(ctx, RuntimeCaptiveCheckAt, fmt.Sprint(time.Now().Unix()))

	s.mu.Lock()
	s.state.CaptiveVerdict = string(check.Verdict)
	s.mu.Unlock()

	if check.Verdict == captive.VerdictOnline {
		s.setCaptive(ctx, true, "")
		s.store.TouchActive(ctx)
		return true, loginPass{}
	}

	message := "Captive session expired"
	if check.Verdict == captive.VerdictUnreachable {
		message = "Upstream connectivity lost: " + check.Detail
	}
	s.setCaptive(ctx, false, message)

	if !s.uplinkIsReady() {
		// no address or no route: every login would fail with "network is
		// unreachable", and that used to be charged to the accounts
		return false, loginPass{}
	}

	// The router's own requests are never tunnelled, so a login needs no
	// change to client routing first. It used to fail open here, cutting
	// every client flow, for nothing.
	pass := s.attemptLogin(ctx)
	if pass.ok {
		s.setCaptive(ctx, true, "")
		return true, pass
	}
	return false, pass
}

// loginPass is what one walk through the credentials concluded.
type loginPass struct {
	ok bool
	// retryable: every account reached failed on something that ends by
	// itself
	retryable bool
	// unreachable: the gateway could not be reached, so no account was
	// judged at all
	unreachable bool
}

// attemptLogin tries each enabled credential in turn.
//
// The second return value says whether the pass failed only for reasons that
// can clear on their own — a login limit, a portal that answered badly. The
// caller uses it to decide between trying again in seconds and backing off,
// because those two cases used to be indistinguishable from up here and both
// got the exponential backoff.
func (s *Supervisor) attemptLogin(ctx context.Context) loginPass {
	candidates, err := s.store.LoginOrder(ctx)
	if err != nil {
		s.log.Error("could not read credentials", "error", err)
		s.store.AddEvent(ctx, store.LevelError, "captive",
			"Could not read stored credentials", 0, "")
		return loginPass{}
	}
	if len(candidates) == 0 {
		s.store.AddEvent(ctx, store.LevelError, "captive",
			"No enabled captive credentials are available", 0, "")
		return loginPass{}
	}

	client := captive.Client(s.cfg.Captive.LoginTimeout.Or(15 * time.Second))
	account, transient := s.cfg.Captive.Cooldowns()
	policy := store.RetryPolicy{Account: account, Transient: transient}

	var skipped, tried, transientFailures int
	for _, candidate := range candidates {
		// An account that has spent the allowance this router gives it, or that
		// is inside a low-usage window, is not a failure to record — nothing is
		// wrong with either, and both come back by themselves. Skipping them
		// here rather than filtering them out of LoginOrder keeps the count
		// below honest.
		if !candidate.Available() {
			skipped++
			continue
		}
		if remaining := store.Cooldown(candidate.Credential, time.Now(), policy); remaining > 0 {
			skipped++
			continue
		}

		started := time.Now()
		result := s.captive.Login(ctx, client, candidate.Username, candidate.Password)
		s.recordLogin(ctx, candidate.Username, result, time.Since(started))

		// A transport failure is not a verdict on this account: the gateway
		// is unreachable for every account. It is not charged to this one,
		// and the rest of the list is not walked, or a dozen healthy
		// credentials end up in cooldown with nothing left to try.
		if result.Outcome == captive.OutcomeNetworkError {
			s.log.Warn("the campus gateway is unreachable; not trying further credentials",
				"error", result.Message)
			s.store.Transition(ctx, RuntimeGatewayReachable, "0", store.LevelWarning, "captive",
				"The campus gateway is unreachable: "+result.Message)
			return loginPass{unreachable: true}
		}
		s.store.Transition(ctx, RuntimeGatewayReachable, "1", store.LevelInfo, "captive",
			"The campus gateway is reachable again")

		tried++
		s.store.RecordAttempt(ctx, candidate.ID)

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
			return loginPass{ok: true}
		}

		status := outcomeToStatus(result.Outcome)
		s.store.RecordFailure(ctx, candidate.ID, status, result.Message)
		if store.Retryable(status) {
			transientFailures++
		}

		level := store.LevelWarning
		if !result.Outcome.Terminal() {
			level = store.LevelError
		}
		s.store.AddEvent(ctx, level, "credentials",
			candidate.Username+": "+result.Message, candidate.ID, "")
	}

	if skipped == len(candidates) {
		// Everything is waiting — cooling down, or out of allowance until
		// midnight. That is the policy working, not a new failure, so it does
		// not deserve an error event of its own.
		s.log.Info("every credential is waiting", "count", skipped)
		return loginPass{}
	}
	s.store.AddEvent(ctx, store.LevelError, "captive",
		"Captive login failed for all enabled credentials", 0, "")

	// Every account we actually reached failed for something that can end on
	// its own. Worth coming straight back rather than backing off.
	return loginPass{retryable: tried > 0 && transientFailures == tried}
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
	err := s.signOut(ctx, id)
	// straight to the next login: the session is known gone, so the probe
	// that used to come first only added its own delay
	s.request(reasonSwitch)
	return err
}

func (s *Supervisor) signOut(ctx context.Context, id int64) error {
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
	s.recordLinkNote(ctx, "logout", cred.Username)
	return logoutErr
}

// releaseUnavailableSession hands the session on when the account holding it
// may no longer be used — its allowance is spent, or its low-usage window has
// opened around it.
//
// Checked on every cycle rather than only at login, because neither rule would
// otherwise bind: a session opened at breakfast keeps answering the probe all
// day, so nothing ever goes looking for a different account. The window case is
// the one that has to be right. The gateway grants one session per account and
// only the device that opened it can end it, so an account this router stays
// signed in with is one its owner cannot sign in with at all — leaving it held
// through their lab is precisely the harm the window exists to prevent.
//
// The lag is at most one cycle, the probe interval.
func (s *Supervisor) releaseUnavailableSession(ctx context.Context) {
	active, err := s.store.Runtime(ctx, store.RuntimeActiveCredential, "")
	if err != nil || active == "" {
		return
	}
	id, err := strconv.ParseInt(active, 10, 64)
	if err != nil || id <= 0 {
		return
	}
	cred, err := s.store.Credential(ctx, id)
	if err != nil {
		return
	}

	limit, state := s.store.CredentialLimit(cred, time.Now())

	var reason string
	switch {
	case state == store.LowUsageBlackout:
		reason = "is in its low-usage hours and must not be signed in"
	case limit > 0:
		spent, err := s.store.CredentialSpentToday(ctx, id)
		if err != nil || spent < limit {
			return
		}
		reason = "has spent its daily allowance"
		s.log.Info("the active credential has spent its allowance; handing the session on",
			"credential", cred.Username, "spent", spent, "allowance", limit)
	default:
		return
	}

	if state == store.LowUsageBlackout {
		s.log.Info("the active credential is inside its low-usage window; signing it out",
			"credential", cred.Username)
	}
	s.store.AddEvent(ctx, store.LevelInfo, "captive",
		cred.Username+" "+reason+"; handing the session to the next account", id, "")
	if err := s.signOut(ctx, id); err != nil {
		s.log.Warn("releasing an unavailable session",
			"credential", cred.Username, "error", err)
	}
	// sign the next one in within the same cycle; the gap clients see is
	// one login, not a probe interval plus a login
	if s.attemptLogin(ctx).ok {
		s.setCaptive(ctx, true, "")
	} else {
		s.setCaptive(ctx, false, "Captive session handed on, and no account could take it")
		s.request(reasonRetry)
	}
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

// ensureTunnel keeps new flows on the tunnel, or steers them direct when the
// tunnel stops carrying traffic.
func (s *Supervisor) ensureTunnel(ctx context.Context) {
	// with no table yet, nothing is installed until the probe has spoken: a
	// guess either way is wrong for someone, and guessing direct after an
	// upgrade sends every flow the old table was tunnelling out raw
	steering, installed := s.egress.Steering(ctx)
	if installed {
		var err error
		if steering, err = s.ensureRuleset(ctx, steering); err != nil {
			return
		}
	}

	// the check endpoint rate-limits a datacentre address asked too often,
	// so a healthy steering tunnel is only re-checked on its own interval
	interval := s.cfg.Egress.Xray.CheckInterval.Or(30 * time.Second)
	s.mu.RLock()
	healthy := s.state.TunnelHealthy
	s.mu.RUnlock()
	if installed && steering && healthy && time.Since(s.lastTunnelProbe) < interval {
		s.setEffectiveMode(ctx, string(egress.ModeTunnelled), true)
		return
	}

	// Before probing, make sure there is something to probe. The check dials
	// the tunnel's own inbound, so a stopped tunnel fails it every time.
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
	s.lastTunnelProbe = now
	s.recordTunnelProbe(ctx, probe)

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

		if !installed {
			if _, err := s.ensureRuleset(ctx, true); err != nil {
				return
			}
			s.recordSteer(ctx, true, "")
		} else if !steering {
			if err := s.egress.Steer(ctx, true); err != nil {
				s.log.Error("steering new flows into the tunnel", "error", err)
				s.store.AddEvent(ctx, store.LevelError, "egress",
					"Could not steer new connections into the tunnel: "+err.Error(), 0, "")
				return
			}
			s.store.AddEvent(ctx, store.LevelInfo, "egress",
				"New connections go through the tunnel again", 0, "")
			s.recordSteer(ctx, true, "")
		}
		s.setEffectiveMode(ctx, string(egress.ModeTunnelled), true)
		return
	}

	// A check that answered through the tunnel without naming an address
	// proves the tunnel is carrying traffic, see egress.Probe.Inconclusive.
	// It leaves the egress address unconfirmed, so it cannot count as health
	// either: the failure counter is left exactly where it was.
	if !installed {
		if _, err := s.ensureRuleset(ctx, false); err != nil {
			return
		}
	}

	if probe.Inconclusive {
		s.mu.Lock()
		s.state.LastError = probe.Err.Error()
		s.mu.Unlock()
		s.log.Warn("tunnel check did not report an address; tunnel carried the "+
			"request, so steering stays", "error", probe.Err)
		return
	}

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
		// look again soon rather than at the next interval: a minute of a
		// dead tunnel is a minute of dead new connections
		s.lastTunnelProbe = time.Time{}
		return
	}

	detail := "the tunnel stopped carrying traffic"
	if probe.Err != nil {
		detail = probe.Err.Error()
	}
	s.failOpen(ctx, detail)
}

// ensureRuleset installs the table when it is missing or stale, and reports
// whether it is steering into the tunnel.
//
// A reload keeps whatever steering the kernel already has, so re-rendering
// for a blocked device never flips the mode on the side. fresh says what to
// steer when there was no table at all.
func (s *Supervisor) ensureRuleset(ctx context.Context, fresh bool) (bool, error) {
	steering, installed := s.egress.Steering(ctx)
	desired := s.egress.Digest()
	if installed && s.appliedDigest() == desired {
		return steering, nil
	}
	if !installed {
		steering = fresh
	}
	if err := s.egress.Install(ctx, steering); err != nil {
		s.log.Error("installing the ruleset", "error", err)
		s.store.AddEvent(ctx, store.LevelError, "egress",
			"Could not install the packet filter: "+err.Error(), 0, "")
		return steering, err
	}
	// A reload zeroes the per-device counters. The meter has to be told, or
	// the next sample reads the reset as an enormous negative delta.
	s.meter.Reset()
	s.setAppliedDigest(desired)
	return steering, nil
}

// failOpen steers new flows straight out the uplink.
//
// This is the single most important behaviour in the package. Whatever has
// gone wrong with the tunnel, new connections must work. What it no longer
// does is stop the tunnel or reload the table: flows already on the tunnel
// stay there, and if the tunnel was fine after all (a check endpoint having a
// bad minute) they never notice anything happened.
func (s *Supervisor) failOpen(ctx context.Context, why string) {
	steering, installed := s.egress.Steering(ctx)
	if !installed || !steering {
		s.setEffectiveMode(ctx, string(egress.ModeNative), false)
		return
	}

	if err := s.egress.Steer(ctx, false); err != nil {
		// Even this failing is worth surfacing loudly: it means clients may
		// be stranded, which is the one outcome the design exists to prevent.
		s.log.Error("could not fail open", "error", err, "reason", why)
		s.store.AddEvent(ctx, store.LevelError, "egress",
			"Could not steer new connections direct: "+err.Error(), 0, "")
		return
	}
	s.recordSteer(ctx, false, why)

	message := "New connections go direct: " + why
	changed, _ := s.store.Transition(ctx, RuntimeTunnelHealthy, "0",
		store.LevelWarning, "egress", message)
	if !changed {
		s.store.AddEvent(ctx, store.LevelWarning, "egress", message, 0, "")
	}
	s.setEffectiveMode(ctx, string(egress.ModeNative), false)
}

// applyNative puts the router into operator-selected native mode.
func (s *Supervisor) applyNative(ctx context.Context, why string) {
	steering, err := s.ensureRuleset(ctx, false)
	if err != nil {
		return
	}
	s.mu.RLock()
	settled := s.state.EffectiveMode == string(egress.ModeNative)
	s.mu.RUnlock()
	if !steering && settled {
		return
	}

	if steering {
		if err := s.egress.Steer(ctx, false); err != nil {
			s.log.Error("applying native mode", "error", err)
			s.store.AddEvent(ctx, store.LevelError, "egress",
				"Could not apply native routing: "+err.Error(), 0, "")
			return
		}
	}
	// the operator asked for no tunnel, so it goes, and flows on it with it
	if err := s.egress.StopTunnel(ctx); err != nil {
		s.log.Warn("stopping the tunnel for native mode", "error", err)
	}
	s.setEffectiveMode(ctx, string(egress.ModeNative), false)
	s.store.Transition(ctx, RuntimeEffectiveMode, string(egress.ModeNative),
		store.LevelInfo, "egress", "Native routing active: "+why)
}

// syncDenied re-applies the ruleset when the set of devices denied forwarding
// has changed, and does nothing at all otherwise.
//
// The comparison is the whole point. This is called from the one-second
// sampling path, and ReapplyRuleset replaces the nftables table, which zeroes
// every per-device counter.
func (s *Supervisor) syncDenied(ctx context.Context) {
	applied := s.appliedDigest()
	// Empty means nothing has been applied yet, and the first health cycle
	// will do it. Applying from here instead would race that cycle for no gain.
	if applied == "" || s.egress.Digest() == applied {
		return
	}
	if err := s.ReapplyRuleset(ctx); err != nil {
		s.log.Error("applying the ruleset after an allowance change", "error", err)
	}
}

// ReapplyRuleset re-installs the packet filter, keeping whatever steering the
// kernel has.
func (s *Supervisor) ReapplyRuleset(ctx context.Context) error {
	steering, _ := s.egress.Steering(ctx)
	if err := s.egress.Install(ctx, steering); err != nil {
		return err
	}
	s.meter.Reset()
	s.setAppliedDigest(s.egress.Digest())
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

	s.request(reasonModeSet)
	return nil
}

// RestartTunnel restarts the tunnel process and re-evaluates.
func (s *Supervisor) RestartTunnel(ctx context.Context, actor string) error {
	requested := s.requestedMode(ctx)
	if requested == string(config.EgressNative) {
		return errors.New("the tunnel is disabled in native mode")
	}

	// new flows go direct while the process is down; the ones on it are
	// lost with it, which is what restarting means
	s.failOpen(ctx, "restarting the tunnel")
	if err := s.egress.RestartTunnel(ctx); err != nil {
		return err
	}
	s.store.AddEvent(ctx, store.LevelWarning, "admin", "Restarted the tunnel", 0, actor)

	s.mu.Lock()
	s.state.TunnelFailures = 0
	s.mu.Unlock()
	s.lastTunnelProbe = time.Time{}

	s.request(reasonManual)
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

func (s *Supervisor) setCaptive(ctx context.Context, online bool, message string) {
	s.mu.Lock()
	s.state.CaptiveOnline = online
	s.state.CaptiveChecked = time.Now()
	s.mu.Unlock()

	value, level := "0", store.LevelWarning
	if message == "" {
		message = "Captive session expired"
	}
	if online {
		value, level, message = "1", store.LevelInfo, "Captive session is online"
	}
	if changed, _ := s.store.Transition(ctx, RuntimeCaptiveOnline, value, level, "captive", message); changed {
		s.recordOutage(ctx, !online, "captive", message)
	}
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
	s.setCaptive(ctx, false, "The uplink lost its address or route")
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
