// Package egress controls how downstream traffic reaches the internet.
//
// Two modes exist. In tunnelled mode, client traffic is transparently proxied
// and DNS is redirected so lookups cannot leak. In native mode the router
// simply forwards. The controller's job is to move between them safely and,
// above all, to fail *open*: if the tunnel is unhealthy the clients must fall
// back to working native routing rather than lose connectivity entirely.
//
// Telemetry reads the kernel over netlink because it runs every second. Mode
// changes instead invoke `nft` and `ip`, which happen rarely, apply
// atomically, and leave a system an operator can inspect with the same
// commands the code used.
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/systemdx"
	"golang.org/x/net/proxy"
)

// Mode is an egress routing mode.
type Mode string

// Egress modes.
const (
	// ModeTunnelled sends client traffic through the proxy.
	ModeTunnelled Mode = "tunnelled"
	// ModeNative forwards client traffic directly out the uplink.
	ModeNative Mode = "native"
)

// Controller applies and inspects egress state.
type Controller struct {
	cfg     *config.Config
	systemd *systemdx.Manager
	runner  Runner
	client  *http.Client

	// Blocked reports the hardware addresses denied forwarding. It is a hook
	// rather than a field because the list lives in the database, which this
	// package does not and should not know about. Nil means none.
	Blocked func() []string

	// TunnelExits reports the addresses that must never be tunnelled because
	// the tunnel itself terminates on them — its own server, and the relay
	// host the console is reached through.
	//
	// A hook for the same reason Blocked is: the configuration names these by
	// hostname, so producing an address means resolving one, and a resolver is
	// not something a package that renders packet filters should own. It also
	// changes without the configuration changing, which is precisely what the
	// ruleset digest exists to notice.
	//
	// Sending client traffic to the tunnel's own exit through the tunnel is
	// pointless work at best — an extra encrypt, an extra hop, and an extra
	// round trip to reach a host the router can already see directly — and a
	// loop at worst.
	TunnelExits func() []string
}

// blockedMACs reads the hook, tolerating its absence.
func (c *Controller) blockedMACs() []string {
	if c.Blocked == nil {
		return nil
	}
	return c.Blocked()
}

// tunnelExits reads the hook, tolerating its absence.
func (c *Controller) tunnelExits() []string {
	if c.TunnelExits == nil {
		return nil
	}
	return c.TunnelExits()
}

// Digest identifies the ruleset this controller would apply right now.
//
// Callers use this rather than RulesetDigest directly so the hooks are read
// from one place: a digest computed without them would not change when a
// device is blocked or when the tunnel's server resolves to a new address, and
// the supervisor would never re-apply.
func (c *Controller) Digest() string {
	return RulesetDigest(c.cfg, c.blockedMACs(), c.tunnelExits())
}

// Runner executes a privileged command. Injected so tests can assert on the
// exact rules that would be applied without touching the kernel.
type Runner interface {
	Run(ctx context.Context, name string, stdin string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%s: %s", name, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return output, nil
}

// New builds an egress controller.
func New(cfg *config.Config, systemd *systemdx.Manager, runner Runner) *Controller {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Controller{cfg: cfg, systemd: systemd, runner: runner}
}

// Install loads the whole table and the policy route tproxy depends on.
//
// steering says what the switch should hold in the fresh table, so a reload
// never flips the mode as a side effect. a reload zeroes the counters but not
// the pins, which live in conntrack.
//
// the policy route stays installed in both modes: flows pinned to the tunnel
// keep using it after new flows have been steered direct.
func (c *Controller) Install(ctx context.Context, steering bool) error {
	if err := c.installPolicyRoute(ctx); err != nil {
		return err
	}
	return c.applyRuleset(ctx, steering)
}

// Steer sends new flows through the tunnel or straight out, leaving every
// existing flow on the path it started on.
func (c *Controller) Steer(ctx context.Context, tunnel bool) error {
	var command string
	if tunnel {
		command = fmt.Sprintf("add element ip %s %s { \"%s\" }",
			TableName, SetTunnelOn, c.cfg.Downstream.Interface)
	} else {
		command = fmt.Sprintf("flush set ip %s %s", TableName, SetTunnelOn)
	}
	if _, err := c.runner.Run(ctx, "nft", command+"\n", "-f", "-"); err != nil {
		return fmt.Errorf("egress: steering: %w", err)
	}
	return nil
}

// StopTunnel stops the proxy. only for an operator choosing native mode:
// fail-open leaves it running, so flows pinned to it carry on and the next
// probe has something to probe.
func (c *Controller) StopTunnel(ctx context.Context) error {
	if c.cfg.Egress.Xray.Unit == "" || c.systemd == nil {
		return nil
	}
	if err := c.systemd.Stop(ctx, c.cfg.Egress.Xray.Unit); err != nil {
		return fmt.Errorf("egress: stopping the tunnel: %w", err)
	}
	return nil
}

// RestartTunnel restarts the proxy process.
func (c *Controller) RestartTunnel(ctx context.Context) error {
	if c.cfg.Egress.Xray.Unit == "" || c.systemd == nil {
		return nil
	}
	if err := c.systemd.Restart(ctx, c.cfg.Egress.Xray.Unit); err != nil {
		return fmt.Errorf("egress: restarting the tunnel: %w", err)
	}
	return nil
}

// applyRuleset installs the nftables table atomically.
func (c *Controller) applyRuleset(ctx context.Context, tunnelling bool) error {
	ruleset := RenderRuleset(c.cfg, tunnelling, c.blockedMACs(), c.tunnelExits())
	if _, err := c.runner.Run(ctx, "nft", ruleset, "-f", "-"); err != nil {
		return fmt.Errorf("egress: applying nftables ruleset: %w", err)
	}
	return nil
}

// installPolicyRoute sets up the policy routing tproxy depends on.
//
// A tproxy'd packet keeps its original destination address, so the kernel
// would normally forward it onward. Marking it and routing marked traffic to
// a table whose default route is "local" is what makes the kernel deliver it
// to the local listener instead.
func (c *Controller) installPolicyRoute(ctx context.Context) error {
	xray := c.cfg.Egress.Xray
	table := strconv.Itoa(xray.RouteTable)
	mark := fmt.Sprintf("0x%x", xray.FWMark)

	// left alone when already right: between a delete and an add, a packet
	// of a tunnel-pinned flow is forwarded raw, and the server answers it
	// with a reset
	existing, _ := c.runner.Run(ctx, "ip", "", "rule", "list", "priority", "100")
	if !strings.Contains(string(existing), "fwmark "+mark+" lookup "+table) {
		// `ip rule add` is not idempotent, it happily stacks duplicates, so
		// delete any existing copy first and ignore the "not found" case.
		c.runner.Run(ctx, "ip", "", "rule", "del", "priority", "100")
		if _, err := c.runner.Run(ctx, "ip", "",
			"rule", "add", "priority", "100", "fwmark", mark, "lookup", table); err != nil {
			return fmt.Errorf("egress: adding the policy rule: %w", err)
		}
	}
	if _, err := c.runner.Run(ctx, "ip", "",
		"route", "replace", "local", "0.0.0.0/0", "dev", "lo", "table", table); err != nil {
		return fmt.Errorf("egress: adding the local route: %w", err)
	}
	return nil
}

// removePolicyRoute tears down the tproxy policy routing.
func (c *Controller) removePolicyRoute(ctx context.Context) error {
	table := strconv.Itoa(c.cfg.Egress.Xray.RouteTable)
	// Both may legitimately be absent; failure here is not actionable.
	c.runner.Run(ctx, "ip", "", "rule", "del", "priority", "100")
	c.runner.Run(ctx, "ip", "", "route", "flush", "table", table)
	return nil
}

// Probe is the result of testing the tunnel end to end.
type Probe struct {
	// EgressIP is the public address observed through the tunnel.
	EgressIP string
	// Latency is the round trip for the check.
	Latency time.Duration
	// Healthy is true only when the observed address matches the expected
	// one. A reachable check that reports the *campus* address means the
	// tunnel silently stopped carrying traffic — the failure this catches
	// that a simple "is the process running" check never would.
	Healthy bool
	// Inconclusive marks a check that answered through the tunnel but did not
	// answer with an address.
	//
	// This is not a tunnel failure, and treating it as one is how a healthy
	// router ends up failing open. The check is reached over the SOCKS
	// inbound, and the tunnel's routing sends that inbound to the `tunnel`
	// outbound unconditionally — there is no rule that could send it out
	// natively (see internal/converge/xray.go, the single routing rule). So a
	// complete HTTP response arriving at all is itself proof that the tunnel
	// carried it end to end; the only thing left unproven is which address
	// the far end saw, which is what the body was supposed to say.
	//
	// In practice this is the check endpoint rate-limiting a datacentre
	// address: a free service asked the same question every thirty seconds
	// from one IP eventually answers with an error page instead of an
	// address. That page travelled through the tunnel to get here.
	Inconclusive bool
	Err          error
}

// ProbeTunnel checks that traffic really leaves through the tunnel.
//
// A transport failure is retried once before it is reported. The supervisor's
// failure threshold already tolerates a blip, but it spans two probe intervals
// — a minute of a possibly-tunnelled network on the strength of one dropped
// packet on a wireless uplink. Retrying immediately separates "the link
// hiccuped" from "the tunnel is gone" in under a second, and only the second
// one should cost the network its interception.
func (c *Controller) ProbeTunnel(ctx context.Context) Probe {
	probe := c.probeOnce(ctx)
	if probe.Err != nil && !probe.Inconclusive && probe.EgressIP == "" {
		return c.probeOnce(ctx)
	}
	return probe
}

func (c *Controller) probeOnce(ctx context.Context) Probe {
	xray := c.cfg.Egress.Xray
	timeout := xray.CheckTimeout.Or(15 * time.Second)

	client, err := c.socksClient(timeout)
	if err != nil {
		return Probe{Err: err}
	}

	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, xray.CheckURL, nil)
	if err != nil {
		return Probe{Err: err}
	}
	response, err := client.Do(request)
	if err != nil {
		return Probe{Latency: time.Since(started), Err: err}
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, 256))
	if err != nil {
		return Probe{Latency: time.Since(started), Err: err}
	}

	probe := Probe{
		EgressIP: strings.TrimSpace(string(body)),
		Latency:  time.Since(started),
	}
	if net.ParseIP(probe.EgressIP) == nil {
		probe.Inconclusive = true
		probe.Err = fmt.Errorf("egress: check returned %q, which is not an address",
			truncate(probe.EgressIP, 60))
		probe.EgressIP = ""
		return probe
	}
	probe.Healthy = probe.EgressIP == c.cfg.Egress.ExpectedIP
	if !probe.Healthy {
		probe.Err = fmt.Errorf("egress: traffic is leaving via %s, expected %s",
			probe.EgressIP, c.cfg.Egress.ExpectedIP)
	}
	return probe
}

// socksClient builds an HTTP client that dials through the proxy's SOCKS port.
//
// Using the proxy's own inbound is what makes this a real end-to-end test: it
// exercises the same path client traffic takes, rather than merely checking
// that a process is alive.
func (c *Controller) socksClient(timeout time.Duration) (*http.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	dialer, err := proxy.SOCKS5("tcp", c.cfg.Egress.Xray.SOCKSAddr, nil, &net.Dialer{
		Timeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("egress: socks dialer: %w", err)
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil, errors.New("egress: socks dialer does not support contexts")
	}

	c.client = &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: contextDialer.DialContext,
			// Connection reuse would let a probe succeed over a connection
			// established before the tunnel broke.
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: timeout,
		},
	}
	return c.client, nil
}

// State reports the current egress configuration as the kernel has it.
type State struct {
	Mode        Mode   `json:"mode"`
	Intercept   bool   `json:"intercept"`
	TunnelUnit  string `json:"tunnel_unit,omitempty"`
	TunnelUp    bool   `json:"tunnel_up"`
	EgressIP    string `json:"egress_ip,omitempty"`
	LatencyUs   int64  `json:"latency_us,omitempty"`
	Healthy     bool   `json:"healthy"`
	LastChecked int64  `json:"last_checked,omitempty"`
}

// Steering reports whether new flows are being sent through the tunnel, and
// whether the table is installed at all.
//
// This reads the kernel rather than trusting recorded state: after a manual
// `nft flush ruleset`, or a crash between applying rules and recording it,
// what the daemon believes and what the kernel is doing can diverge, and the
// kernel is the one that decides whether packets reach the internet.
func (c *Controller) Steering(ctx context.Context) (steering, installed bool) {
	output, err := c.runner.Run(ctx, "nft", "", "list", "set", "ip", TableName, SetTunnelOn)
	if err != nil {
		return false, false
	}
	return strings.Contains(string(output), `"`+c.cfg.Downstream.Interface+`"`), true
}

// EnsureTunnelRunning starts the tunnel process if it is not already up, and
// reports whether it had to.
//
// the probe dials the tunnel's own inbound, so it can never succeed while the
// process is stopped: after a restart, a crash, or native mode, this is what
// brings it back.
func (c *Controller) EnsureTunnelRunning(ctx context.Context) (bool, error) {
	unit := c.cfg.Egress.Xray.Unit
	if unit == "" || c.systemd == nil {
		return false, nil
	}
	if c.systemd.IsActive(ctx, unit) {
		return false, nil
	}
	if err := c.systemd.Start(ctx, unit); err != nil {
		return false, fmt.Errorf("egress: starting the tunnel: %w", err)
	}
	return true, nil
}

func truncate(value string, limit int) string {
	if len(value) > limit {
		return value[:limit]
	}
	return value
}
