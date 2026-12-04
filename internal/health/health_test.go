package health

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/captive"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/egress"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

func TestRingWrapsAndPreservesOrder(t *testing.T) {
	ring := NewRing(3)
	if points := ring.Points(); len(points) != 0 {
		t.Errorf("a new ring should be empty, got %d points", len(points))
	}

	for i := int64(1); i <= 3; i++ {
		ring.Add(Point{At: i, RxBps: i * 100})
	}
	points := ring.Points()
	if len(points) != 3 || points[0].At != 1 || points[2].At != 3 {
		t.Fatalf("points = %+v", points)
	}

	// Overwriting the oldest is the point of a ring: memory stays constant
	// however long the daemon runs.
	ring.Add(Point{At: 4, RxBps: 400})
	points = ring.Points()
	if len(points) != 3 {
		t.Fatalf("ring grew beyond its size: %d", len(points))
	}
	if points[0].At != 2 || points[2].At != 4 {
		t.Errorf("after wrapping, points = %+v; want 2,3,4 in order", points)
	}
}

func TestRingSince(t *testing.T) {
	ring := NewRing(10)
	for i := int64(1); i <= 5; i++ {
		ring.Add(Point{At: i})
	}
	recent := ring.Since(3)
	if len(recent) != 2 || recent[0].At != 4 {
		t.Errorf("Since(3) = %+v, want points 4 and 5", recent)
	}
	if got := ring.Since(99); len(got) != 0 {
		t.Errorf("Since(future) = %+v, want nothing", got)
	}
}

func TestBackoffGrowsAndIsCapped(t *testing.T) {
	supervisor := &Supervisor{cfg: mustConfig(t)}

	// A single failure retries at the normal cadence; only sustained failure
	// should slow things down.
	supervisor.captiveFails = 1
	if got := supervisor.backoff(); got != 0 {
		t.Errorf("backoff after one failure = %v, want 0", got)
	}

	supervisor.captiveFails = 2
	first := supervisor.backoff()
	supervisor.captiveFails = 4
	later := supervisor.backoff()
	if later <= first {
		t.Errorf("backoff should grow: %v then %v", first, later)
	}

	// A portal outage lasting hours must not generate thousands of login
	// attempts, so the delay is capped.
	supervisor.captiveFails = 1000
	capped := supervisor.backoff()
	maximum := supervisor.cfg.Captive.MaxBackoff.Or(10 * time.Minute)
	if capped > maximum {
		t.Errorf("backoff = %v, want it capped at %v", capped, maximum)
	}
}

// stubDriver returns scripted outcomes per username.
type stubDriver struct {
	results  map[string]captive.Result
	attempts atomic.Int64
	order    []string

	loggedOut []string
	logoutErr error
}

func (d *stubDriver) Name() string { return "stub" }

func (d *stubDriver) Login(_ context.Context, _ *http.Client, username, _ string) captive.Result {
	d.attempts.Add(1)
	d.order = append(d.order, username)
	if result, ok := d.results[username]; ok {
		return result
	}
	return captive.Result{Outcome: captive.OutcomePortalError, Message: "unscripted"}
}

func (d *stubDriver) Logout(_ context.Context, _ *http.Client, username string) error {
	d.loggedOut = append(d.loggedOut, username)
	return d.logoutErr
}

type harness struct {
	supervisor *Supervisor
	store      *store.Store
	driver     *stubDriver
	online     *atomic.Bool
	ctx        context.Context
}

func newHarness(t *testing.T, results map[string]captive.Result) *harness {
	t.Helper()

	online := &atomic.Bool{}
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if online.Load() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// A captive portal intercepts by answering with its own page.
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html>sign in</html>"))
	}))
	t.Cleanup(probe.Close)

	cfg := mustConfig(t)
	cfg.Captive.ProbeURL = probe.URL
	cfg.Captive.ProbeAltURL = ""

	key := make([]byte, store.KeySize)
	rand.Read(key)
	database, err := store.Open(store.Options{
		Path: filepath.Join(t.TempDir(), "router.db"),
		Key:  key,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	driver := &stubDriver{results: results}
	supervisor := New(Options{
		Config:  cfg,
		Store:   database,
		Captive: driver,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	return &harness{
		supervisor: supervisor,
		store:      database,
		driver:     driver,
		online:     online,
		ctx:        t.Context(),
	}
}

func mustConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
version = 1
[downstream]
interface = "eth0"
cidr = "192.168.50.1/24"
[uplink]
interface = "wlan0"
[[uplink.profile]]
name = "ap"
ssid = "AP1207"
security = "none"
[captive]
driver = "sophos"
endpoint = "http://portal.invalid"
probe_interval = "30s"
retry_cooldown = "5m"
error_cooldown = "1m"
max_backoff = "10m"
[egress]
mode = "xray"
expected_ip = "203.0.113.10"
[egress.xray]
server = "tunnel.example.net"
secret_ref = "xray.uuid"
[web]
listen = "192.168.50.1:443"
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func (h *harness) addCredential(t *testing.T, username string) int64 {
	t.Helper()
	id, err := h.store.SaveCredential(h.ctx, store.SaveCredentialRequest{
		Username: username, Password: "password-" + username, Enabled: true,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func int64Ptr(value int64) *int64 { return &value }

// spendCredential charges bytes to one account, through the same path the
// router uses: the account takes the session, the uplink counters move, and
// the delta lands on whoever was holding it.
func (h *harness) spendCredential(id, bytes int64) error {
	if _, err := h.store.RecordSuccess(h.ctx, id); err != nil {
		return err
	}
	at := time.Now()
	// The first reading is only a baseline — a delta needs two of them from
	// the same boot, which is what stops a reboot being charged as traffic.
	if _, err := h.store.SampleWAN(h.ctx, store.Counters{BootID: "boot", At: at}); err != nil {
		return err
	}
	if _, err := h.store.SampleWAN(h.ctx, store.Counters{
		Rx: bytes, BootID: "boot", At: at.Add(time.Second),
	}); err != nil {
		return err
	}
	return h.store.ClearActiveCredential(h.ctx)
}

func TestLoginRotatesPastExhaustedAccounts(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"spent":   {Outcome: captive.OutcomeQuotaExceeded, Message: "data transfer limit exceeded"},
		"wrong":   {Outcome: captive.OutcomeRejected, Message: "invalid username or password"},
		"working": {Outcome: captive.OutcomeAccepted, Message: "logged in"},
	})
	h.addCredential(t, "spent")
	h.addCredential(t, "wrong")
	workingID := h.addCredential(t, "working")

	// The probe only starts succeeding once the driver reports acceptance,
	// mirroring a portal that binds the session on a successful login.
	h.driver.results["working"] = captive.Result{Outcome: captive.OutcomeAccepted}
	go func() {
		for range 100 {
			if h.driver.attempts.Load() >= 3 {
				h.online.Store(true)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	if !h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("login should have succeeded on the third credential")
	}
	if got := h.driver.order; len(got) != 3 {
		t.Errorf("tried %v, want all three in order", got)
	}

	active, _ := h.store.Runtime(h.ctx, store.RuntimeActiveCredential, "")
	if active != itoa(workingID) {
		t.Errorf("active credential = %q, want %d", active, workingID)
	}

	// Each failure must be recorded with the portal's own verdict, which is
	// usually the only clue about why an account stopped working.
	spent, _ := h.store.Credentials(h.ctx)
	if spent[0].LastStatus != store.StatusQuotaExceeded {
		t.Errorf("exhausted account status = %q", spent[0].LastStatus)
	}
	if spent[1].LastStatus != store.StatusRejected {
		t.Errorf("rejected account status = %q", spent[1].LastStatus)
	}
}

func TestLoginSkipsCredentialsInCooldown(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"fresh": {Outcome: captive.OutcomeAccepted},
	})
	cooling := h.addCredential(t, "cooling")
	h.addCredential(t, "fresh")

	// A definitive rejection puts an account in cooldown; retrying it
	// immediately just burns attempts and can trip lockout upstream.
	if err := h.store.RecordFailure(h.ctx, cooling,
		store.StatusRejected, "invalid credentials"); err != nil {
		t.Fatal(err)
	}

	h.online.Store(true)
	if !h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("login should have succeeded")
	}
	for _, tried := range h.driver.order {
		if tried == "cooling" {
			t.Error("a credential in cooldown should have been skipped")
		}
	}
}

func TestLoginSkipsAccountsThatHaveSpentTheirAllowance(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"fresh": {Outcome: captive.OutcomeAccepted},
	})
	h.store.SetLimits(store.Limits{Credential: 4e9})
	spent := h.addCredential(t, "spent")
	h.addCredential(t, "fresh")

	// This is the router's own allowance, not the portal's: nothing has failed
	// and nothing is in cooldown, so without the allowance check the rotation
	// would reach for this account first and keep spending it.
	if err := h.store.SetCredentialLimits(
		h.ctx, spent, int64Ptr(1e9), nil, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.spendCredential(spent, 2e9); err != nil {
		t.Fatal(err)
	}

	h.online.Store(true)
	if !h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("login should have succeeded on the account with allowance left")
	}
	for _, tried := range h.driver.order {
		if tried == "spent" {
			t.Error("an account that has spent its allowance should have been skipped")
		}
	}

	// Skipping is not failing. An account parked by the allowance must not
	// come back looking like one the gateway refused — nothing was recorded
	// against it, so nothing about it needs clearing at midnight either.
	credentials, _ := h.store.Credentials(h.ctx)
	if credentials[0].Username != "spent" {
		t.Fatalf("expected the spent account first, got %q", credentials[0].Username)
	}
	if credentials[0].LastFailureAt != 0 {
		t.Errorf("a skipped account should carry no failure, got one at %d",
			credentials[0].LastFailureAt)
	}
	if !credentials[0].AllowanceSpent {
		t.Error("the console needs the spent account flagged, or it cannot say why it is idle")
	}
}

func TestAnAccountEnteringItsWindowIsSignedOut(t *testing.T) {
	// The rule that matters most: the gateway grants one session per account
	// and only the device that opened it can end it, so an account the router
	// stays signed in with is one its owner cannot use. Spending nothing on it
	// is not enough — the session itself has to go.
	// The supervisor reads the real clock, so the window is pinned through its
	// bounds rather than through the hour: a window spanning the whole day is
	// open whenever the suite runs, and an account with no low-usage days has
	// no window at all.
	cases := []struct {
		name     string
		days     []string
		inWindow bool
	}{
		{"inside its window", []string{
			"sun", "mon", "tue", "wed", "thu", "fri", "sat"}, true},
		{"not a low-usage day", nil, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]captive.Result{
				"lab":  {Outcome: captive.OutcomeAccepted},
				"free": {Outcome: captive.OutcomeAccepted},
			})
			h.store.SetLimits(store.Limits{
				Credential: 4e9, LowUsage: 1e9, WindowStart: 0, WindowEnd: 24 * 60,
			})

			lab := h.addCredential(t, "lab")
			h.addCredential(t, "free")

			// It holds the session, as it would if the window had opened
			// around a login made at breakfast.
			if _, err := h.store.RecordSuccess(h.ctx, lab); err != nil {
				t.Fatal(err)
			}
			days, err := store.ParseDayNames(tc.days)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.store.SetCredentialLimits(h.ctx, lab, nil, days, "test"); err != nil {
				t.Fatal(err)
			}

			h.supervisor.releaseUnavailableSession(h.ctx)

			active, _ := h.store.Runtime(h.ctx, store.RuntimeActiveCredential, "")
			if tc.inWindow {
				if active != "" {
					t.Errorf("active credential = %q, want the session released", active)
				}
				if len(h.driver.loggedOut) != 1 || h.driver.loggedOut[0] != "lab" {
					t.Errorf("signed out %v, want the portal told about \"lab\"",
						h.driver.loggedOut)
				}
			} else {
				// An ordinary account must be left holding its session, which
				// is just as much a part of the rule.
				if active != itoa(lab) {
					t.Errorf("active credential = %q, want it left alone", active)
				}
				if len(h.driver.loggedOut) != 0 {
					t.Errorf("signed out %v with no window open", h.driver.loggedOut)
				}
			}

			// The login loop must agree with the sign-out, or the next cycle
			// would hand the account straight back.
			order, err := h.store.LoginOrder(h.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range order {
				if candidate.Username != "lab" {
					continue
				}
				if candidate.Available() == tc.inWindow {
					t.Errorf("lab available = %v while inside window = %v",
						candidate.Available(), tc.inWindow)
				}
			}
		})
	}
}

func TestARetryablePassAsksToComeStraightBack(t *testing.T) {
	// The login limit ends the moment the other device signs out, so a pass
	// that failed only on that is worth retrying in seconds. Under the old
	// policy it cost five minutes of no internet.
	h := newHarness(t, map[string]captive.Result{
		"one": {Outcome: captive.OutcomeSessionLimit, Message: "maximum login limit"},
		"two": {Outcome: captive.OutcomeSessionLimit, Message: "maximum login limit"},
	})
	h.addCredential(t, "one")
	h.addCredential(t, "two")

	pass := h.supervisor.attemptLogin(h.ctx)
	ok, retryable := pass.ok, pass.retryable
	if ok {
		t.Fatal("login cannot succeed when every account is in use elsewhere")
	}
	if !retryable {
		t.Error("a pass that failed only on login limits should ask to be retried")
	}

	// A wrong password is not retryable: hammering it is what trips lockout.
	h = newHarness(t, map[string]captive.Result{
		"one": {Outcome: captive.OutcomeSessionLimit, Message: "maximum login limit"},
		"two": {Outcome: captive.OutcomeRejected, Message: "invalid credentials"},
	})
	h.addCredential(t, "one")
	h.addCredential(t, "two")

	if h.supervisor.attemptLogin(h.ctx).retryable {
		t.Error("a rejected password in the pass should rule out the fast retry")
	}
}

func TestUnreachableGatewayStopsTheRotation(t *testing.T) {
	// A transport failure says nothing about the account: the gateway is
	// unreachable for all of them. Walking the list anyway marked every
	// credential failed and put every one into cooldown, leaving the next
	// cycle with nothing to try — which is the state the live router was
	// found in, ten healthy accounts deep.
	h := newHarness(t, map[string]captive.Result{
		"first": {Outcome: captive.OutcomeNetworkError, Message: "the campus network is unreachable from the uplink"},
	})
	h.addCredential(t, "first")
	h.addCredential(t, "second")
	h.addCredential(t, "third")

	pass := h.supervisor.attemptLogin(h.ctx)
	if pass.ok || !pass.unreachable {
		t.Fatalf("pass = %+v, want unreachable", pass)
	}
	if got := h.driver.order; len(got) != 1 {
		t.Fatalf("tried %v, want to stop after the first", got)
	}

	// not even the one that was tried: nothing is known about it
	credentials, _ := h.store.Credentials(h.ctx)
	for _, credential := range credentials {
		if credential.LastStatus != store.StatusUnknown {
			t.Errorf("%s status = %q, want it left untouched",
				credential.Username, credential.LastStatus)
		}
	}
}

func TestReleaseSessionSignsOutAndHandsOver(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"holder": {Outcome: captive.OutcomeAccepted},
	})
	id := h.addCredential(t, "holder")

	h.online.Store(true)
	if !h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("the first login should have succeeded")
	}

	if err := h.supervisor.ReleaseSession(h.ctx, id); err != nil {
		t.Fatalf("release: %v", err)
	}

	// The point of the whole feature: the account is actually signed out
	// upstream, so it can be used somewhere else.
	if got := h.driver.loggedOut; len(got) != 1 || got[0] != "holder" {
		t.Errorf("logged out %v, want [holder]", got)
	}
	if active, _ := h.store.Runtime(h.ctx, store.RuntimeActiveCredential, ""); active != "" {
		t.Errorf("active credential = %q, want it cleared", active)
	}
	if started, _ := h.store.Runtime(h.ctx, store.RuntimeSessionStartedAt, ""); started != "" {
		t.Errorf("session start = %q, want it cleared", started)
	}
}

func TestReleaseSessionClearsStateEvenWhenThePortalRefuses(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"holder": {Outcome: captive.OutcomeAccepted},
	})
	id := h.addCredential(t, "holder")
	h.online.Store(true)
	h.supervisor.attemptLogin(h.ctx)

	h.driver.logoutErr = errors.New("Session still active")

	err := h.supervisor.ReleaseSession(h.ctx, id)
	if err == nil {
		t.Fatal("a refused sign-out should be reported")
	}
	// The operator has disowned this session. Believing we still hold one is
	// worse than a stale session upstream, which the portal times out anyway.
	if active, _ := h.store.Runtime(h.ctx, store.RuntimeActiveCredential, ""); active != "" {
		t.Errorf("active credential = %q, want it cleared regardless", active)
	}
}

func TestReportedSuccessMustBeConfirmed(t *testing.T) {
	h := newHarness(t, map[string]captive.Result{
		"optimistic": {Outcome: captive.OutcomeAccepted, Message: "logged in"},
	})
	id := h.addCredential(t, "optimistic")

	// Some gateways answer optimistically and only then bind the session —
	// or fail to. Believing the response without confirming would leave the
	// router convinced it is online while every client sees the portal.
	h.online.Store(false)

	if h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("an unconfirmed login should not be treated as success")
	}
	credential, err := h.store.Credential(h.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if credential.LastStatus != store.StatusPortalError {
		t.Errorf("status = %q, want %q", credential.LastStatus, store.StatusPortalError)
	}
	if active, _ := h.store.Runtime(h.ctx, store.RuntimeActiveCredential, ""); active != "" {
		t.Errorf("no credential should be marked active, got %q", active)
	}
}

func TestLoginWithNoCredentialsIsLogged(t *testing.T) {
	h := newHarness(t, nil)

	if h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("login cannot succeed with no credentials")
	}
	events, err := h.store.Events(h.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].Level != store.LevelError {
		t.Errorf("expected an error event, got %+v", events)
	}
}

func TestAllCredentialsCoolingIsNotAnError(t *testing.T) {
	h := newHarness(t, nil)
	id := h.addCredential(t, "only")
	h.store.RecordFailure(h.ctx, id, store.StatusRejected, "invalid")

	before, _ := h.store.Events(h.ctx, 100)
	if h.supervisor.attemptLogin(h.ctx).ok {
		t.Fatal("login should not succeed while everything is cooling")
	}
	after, _ := h.store.Events(h.ctx, 100)

	// Everything being in cooldown is the retry policy working as designed,
	// not a new fault, so it must not spam the event log every cycle.
	if len(after) != len(before) {
		t.Errorf("cooldown produced %d new events, want none", len(after)-len(before))
	}
	if h.driver.attempts.Load() != 0 {
		t.Errorf("the portal was contacted %d times during cooldown", h.driver.attempts.Load())
	}
}

func TestSubscribeReceivesNotifications(t *testing.T) {
	h := newHarness(t, nil)

	updates, unsubscribe := h.supervisor.Subscribe()
	defer unsubscribe()

	h.supervisor.notify()
	select {
	case <-updates:
	case <-time.After(time.Second):
		t.Fatal("subscriber was not notified")
	}

	// Notifications are edge signals, not a queue: a slow subscriber must not
	// block the supervisor.
	for range 100 {
		h.supervisor.notify()
	}
}

func TestRequestedModeDefaultsToConfiguration(t *testing.T) {
	h := newHarness(t, nil)
	h.supervisor.cfg.Egress.Mode = "native"

	// Until an operator chooses, the configured mode governs. A seeded
	// database row here would mean a site configured for direct routing came
	// up tunnelled on its first boot, ignoring its own configuration.
	if got := h.supervisor.requestedMode(h.ctx); got != "native" {
		t.Errorf("requested mode = %q, want the configured %q", got, "native")
	}

	// Once chosen, the operator's selection persists over the configured
	// default — that is the whole point of storing it.
	if err := h.supervisor.SetMode(h.ctx, "xray", "test"); err != nil {
		t.Fatal(err)
	}
	if got := h.supervisor.requestedMode(h.ctx); got != "xray" {
		t.Errorf("requested mode after SetMode = %q, want xray", got)
	}
}

func TestOutcomeToStatusMapping(t *testing.T) {
	for outcome, want := range map[captive.Outcome]string{
		captive.OutcomeQuotaExceeded: store.StatusQuotaExceeded,
		captive.OutcomeRejected:      store.StatusRejected,
		captive.OutcomeNetworkError:  store.StatusNetworkError,
		captive.OutcomePortalError:   store.StatusPortalError,
	} {
		if got := outcomeToStatus(outcome); got != want {
			t.Errorf("outcomeToStatus(%s) = %q, want %q", outcome, got, want)
		}
	}
}

func itoa(value int64) string {
	if value == 0 {
		return "0"
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

// nftRecorder stands in for nft and ip, answering the steering query.
type nftRecorder struct {
	steering bool
	stdin    []string
	commands []string
}

func (r *nftRecorder) Run(_ context.Context, name, stdin string, args ...string) ([]byte, error) {
	command := name + " " + strings.Join(args, " ")
	r.commands = append(r.commands, command)
	if stdin != "" {
		r.stdin = append(r.stdin, stdin)
	}
	if command == "nft list set ip pi_router tunnel_on" && r.steering {
		return []byte(`elements = { "eth0" }`), nil
	}
	return nil, nil
}

func TestLosingTheSessionNeverTouchesSteering(t *testing.T) {
	// without a session the campus lets nothing out, so going direct buys
	// nothing and cuts every flow on the LAN. this was the every-few-minutes
	// hiccup.
	h := newHarness(t, map[string]captive.Result{
		"first": {Outcome: captive.OutcomeNetworkError, Message: "no route to host"},
	})
	h.addCredential(t, "first")
	runner := &nftRecorder{steering: true}
	h.supervisor.egress = egress.New(h.supervisor.cfg, nil, runner)

	h.online.Store(false)
	h.supervisor.runCycle(h.ctx, reasonTick)

	for _, stdin := range runner.stdin {
		if strings.Contains(stdin, "tunnel_on") || strings.Contains(stdin, "table") {
			t.Errorf("steering was touched over a lost session: %q", stdin)
		}
	}
	if h.supervisor.unreachableFails != 1 {
		t.Errorf("unreachable fails = %d, want the short ladder engaged", h.supervisor.unreachableFails)
	}
}

func TestFailingOpenIsOneElementFlip(t *testing.T) {
	h := newHarness(t, nil)
	runner := &nftRecorder{steering: true}
	h.supervisor.egress = egress.New(h.supervisor.cfg, nil, runner)

	h.supervisor.failOpen(h.ctx, "the tunnel stopped carrying traffic")

	if len(runner.stdin) != 1 || runner.stdin[0] != "flush set ip pi_router tunnel_on\n" {
		t.Errorf("fail-open wrote %q, want one set flush", runner.stdin)
	}
	if state := h.supervisor.State(); state.EffectiveMode != "native" || state.Intercepting {
		t.Errorf("state after failing open = %+v", state)
	}
}

func TestMinuteRollsOverRepeatedly(t *testing.T) {
	var m minute
	m.radio(telemetry.Wireless{Connected: true, SignalDBm: -70, TransmitRetry: 10}, true)
	m.ping(2*time.Millisecond, false)
	first := m.take(60)
	if first.GwSent != 1 || first.SignalAvg != -70 {
		t.Fatalf("first minute = %+v", first)
	}
	m.radio(telemetry.Wireless{Connected: true, SignalDBm: -72, TransmitRetry: 15}, true)
	second := m.take(120)
	if second.GwSent != 0 || second.TxRetries != 5 {
		t.Fatalf("second minute = %+v", second)
	}
	m.take(180)
}
