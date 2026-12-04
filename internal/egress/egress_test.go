package egress

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/codelif/pi-router/internal/config"
)

func testConfig(t *testing.T) *config.Config {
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
driver = "none"

[egress]
mode = "xray"
expected_ip = "203.0.113.10"

[egress.xray]
server = "tunnel.example.net"
secret_ref = "xray.uuid"
block_quic = true

[web]
listen = "192.168.50.1:443"
`))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func TestRenderRulesetTunnelled(t *testing.T) {
	ruleset := RenderRuleset(testConfig(t), true, nil, nil)

	// The table is replaced wholesale in one atomic apply. A partial ruleset
	// would send clients into a listener that may not exist.
	if !strings.HasPrefix(ruleset, "destroy table ip "+TableName) {
		t.Error("the ruleset must begin by destroying the previous table")
	}

	for _, want := range []string{
		"tproxy ip to 192.168.50.1:12345",
		"meta mark set 0x1",
		"redirect to :1053",
		"ip daddr @bypass counter return",
		"reject with icmp type port-unreachable",
	} {
		if !strings.Contains(ruleset, want) {
			t.Errorf("ruleset is missing %q:\n%s", want, ruleset)
		}
	}

	// DNS must return before the tproxy rules: it is already redirected in
	// the nat hook, and tproxying it as well would send it somewhere with no
	// resolver listening.
	dnsReturn := strings.Index(ruleset, "th dport 53 counter return")
	tproxy := strings.Index(ruleset, "meta l4proto tcp counter tproxy")
	if dnsReturn < 0 || tproxy < 0 || dnsReturn > tproxy {
		t.Error("the DNS return rule must precede the tproxy rules")
	}

	// Bypass must be evaluated before tproxy, or LAN and uplink-subnet
	// traffic gets tunnelled and the tunnel's own packets can loop.
	bypass := strings.Index(ruleset, "ip daddr @bypass")
	if bypass < 0 || bypass > tproxy {
		t.Error("the bypass rule must precede the tproxy rules")
	}

	// The uplink's own /12 must be bypassed, or the tunnel cannot reach its
	// server.
	if !strings.Contains(ruleset, "172.16.0.0/12") {
		t.Error("the bypass set should include the special-use ranges")
	}
}

// Where client DNS lands decides whether a cache exists at all. Pointed at the
// tunnel's dokodemo-door inbound, every lookup — including one just made —
// costs a round trip through the tunnel, because that inbound forwards and
// forgets. Pointed at :53 it reaches the resolver NetworkManager already runs
// on this address, which caches and forwards only its misses to that inbound.
func TestDNSRedirectFollowsTheCache(t *testing.T) {
	cfg := testConfig(t)

	// Off by default, so an upgrade cannot silently change how an existing
	// router resolves names.
	if !strings.Contains(RenderRuleset(cfg, true, nil, nil), "redirect to :1053") {
		t.Error("without tuning.dns_cache the redirect should still reach the tunnel inbound")
	}

	cfg.Tuning.DNSCache = true
	cached := RenderRuleset(cfg, true, nil, nil)
	if !strings.Contains(cached, "redirect to :53") {
		t.Errorf("with the cache on, DNS must land on the caching resolver:\n%s", cached)
	}
	if strings.Contains(cached, "redirect to :1053") {
		t.Errorf("redirecting past the cache defeats it entirely:\n%s", cached)
	}
}

// Traffic to the host the tunnel terminates on must not go through the tunnel:
// it is an extra encrypt and an extra round trip to reach a machine the router
// can already see directly, and a loop if the tunnel ever dials itself.
func TestTunnelExitsJoinTheBypassSet(t *testing.T) {
	ruleset := RenderRuleset(testConfig(t), true, nil, []string{"140.245.4.242"})

	if !strings.Contains(ruleset, "140.245.4.242") {
		t.Errorf("the tunnel's exit should be bypassed:\n%s", ruleset)
	}
	// Inside the set, not as a rule of its own: the bypass return already
	// precedes interception, and a second rule would be a second place to
	// keep in step with it.
	bypassSet := strings.Index(ruleset, "set bypass {")
	exit := strings.Index(ruleset, "140.245.4.242")
	if exit < bypassSet {
		t.Errorf("the exit belongs in the bypass set:\n%s", ruleset)
	}
}

// The set carries `flags interval` and the kernel refuses overlapping
// elements. Since the table is applied as one atomic `nft -f`, one bad element
// means no ruleset applies at all — the previous one silently stays while
// convergence reports success.
func TestBypassMergeCannotProduceOverlaps(t *testing.T) {
	prefixes := []string{"10.0.0.0/8", "192.168.0.0/16"}

	// The deployment this was written for has the tunnel server and the relay
	// host on one machine, so both names resolve to the same address.
	merged := mergeBypass(prefixes, []string{"140.245.4.242", "140.245.4.242"})
	if got := strings.Count(strings.Join(merged, " "), "140.245.4.242"); got != 1 {
		t.Errorf("duplicate exits must collapse to one element, got %d: %v", got, merged)
	}

	// A relay host on a private address is already inside a configured range.
	merged = mergeBypass(prefixes, []string{"10.0.0.5"})
	if len(merged) != len(prefixes) {
		t.Errorf("an exit already covered by a prefix must not be added again: %v", merged)
	}

	// The set is typed ipv4_addr, so an AAAA answer belongs nowhere in it.
	merged = mergeBypass(prefixes, []string{"2606:4700::1111", "not-an-address"})
	if len(merged) != len(prefixes) {
		t.Errorf("non-IPv4 exits must be dropped: %v", merged)
	}
}

// The exits come from a resolver, which is free to answer in a different order
// each time. Since the digest is a hash of the rendered ruleset, an unstable
// order would look like a changed ruleset and re-apply the whole table every
// cycle, for nothing.
func TestBypassMergeIsOrderStable(t *testing.T) {
	cfg := testConfig(t)
	forwards := RulesetDigest(cfg, nil, []string{"140.245.4.242", "93.184.216.34"})
	backwards := RulesetDigest(cfg, nil, []string{"93.184.216.34", "140.245.4.242"})

	if forwards != backwards {
		t.Errorf("digest depends on resolver ordering: %s vs %s", forwards, backwards)
	}

	// And it must still change when the addresses genuinely do, or a rebuilt
	// tunnel server would never be picked up.
	if moved := RulesetDigest(cfg, nil, []string{"140.245.4.243"}); moved == forwards {
		t.Error("digest should change when an exit resolves elsewhere")
	}
}

func TestSteeringIsTheOnlyDifferenceBetweenModes(t *testing.T) {
	cfg := testConfig(t)
	tunnelled := RenderRuleset(cfg, true, nil, nil)
	native := RenderRuleset(cfg, false, nil, nil)

	// a mode change is an element flip, never a reload: a reload used to be
	// what killed every open connection on the LAN
	element := "    elements = { \"eth0\" }\n"
	if !strings.Contains(tunnelled, element) {
		t.Fatalf("tunnelled ruleset does not steer eth0:\n%s", tunnelled)
	}
	if strings.Replace(tunnelled, element, "", 1) != native {
		t.Error("the two modes differ in more than the steering element")
	}
	if RulesetDigest(cfg, nil, nil) != RulesetDigest(cfg, nil, nil) {
		t.Error("digest is not stable")
	}

	// Accounting is the router's own bookkeeping and survives both modes.
	if !strings.Contains(native, "client_upload") || !strings.Contains(native, "client_download") {
		t.Error("per-client accounting should exist in native mode too")
	}
}

func TestFlowsArePinnedBeforeTheyAreProxied(t *testing.T) {
	ruleset := RenderRuleset(testConfig(t), true, nil, nil)
	stamp := strings.Index(ruleset, "ct state new ct mark & 0x6 == 0 iifname @tunnel_on ct mark set ct mark | 0x2")
	direct := strings.Index(ruleset, "ct mark & 0x6 == 0x4 return")
	tproxy := strings.Index(ruleset, "meta l4proto tcp counter tproxy")
	if stamp < 0 || direct < 0 || tproxy < 0 || !(stamp < direct && direct < tproxy) {
		t.Errorf("want stamp, then the direct return, then tproxy:\n%s", ruleset)
	}
}

func TestSteerFlipsOneElement(t *testing.T) {
	runner := &recordingRunner{}
	controller := New(testConfig(t), nil, runner)
	controller.Steer(t.Context(), true)
	controller.Steer(t.Context(), false)
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %v", runner.commandOrder())
	}
	if got := runner.calls[0].stdin; got != "add element ip pi_router tunnel_on { \"eth0\" }\n" {
		t.Errorf("steering on = %q", got)
	}
	if got := runner.calls[1].stdin; got != "flush set ip pi_router tunnel_on\n" {
		t.Errorf("steering off = %q", got)
	}
}

func TestClientPolicyCoversTransparentProxyTraffic(t *testing.T) {
	ruleset := RenderRuleset(testConfig(t), true, []string{"aa:bb:cc:dd:ee:ff"}, nil)

	for _, want := range []string{
		"type filter hook prerouting priority mangle - 10",
		"fib daddr type local return",
		"ip daddr 255.255.255.255 udp sport 68 udp dport 67 return",
		"ether saddr @blocked counter drop",
		"type filter hook prerouting priority filter - 10",
		"update @client_upload { ip saddr }",
		"type filter hook postrouting priority filter - 10",
		"fib saddr type local return",
		"update @client_download { ip daddr }",
	} {
		if !strings.Contains(ruleset, want) {
			t.Errorf("ruleset is missing %q:\n%s", want, ruleset)
		}
	}

	// TPROXY traffic is routed to a local socket and never reaches forward.
	// Blocking and accounting must therefore use hooks on both the forwarded
	// and locally delivered paths.
	if strings.Contains(ruleset, "hook forward") {
		t.Errorf("client policy still relies on the forward hook:\n%s", ruleset)
	}
	if strings.Contains(ruleset, "\n    udp sport 68 udp dport 67 return") {
		t.Errorf("DHCP exception is not restricted to broadcast:\n%s", ruleset)
	}
	if !strings.Contains(ruleset, "  chain tproxy_prerouting {\n"+
		"    type filter hook prerouting priority mangle; policy accept;\n"+
		"    iifname != \"eth0\" return\n"+
		"    fib daddr type local return\n") {
		t.Errorf("TPROXY does not exclude router-local destinations:\n%s", ruleset)
	}
}

func TestRenderRulesetRespectsBlockQUIC(t *testing.T) {
	cfg := testConfig(t)
	cfg.Egress.Xray.BlockQUIC = false

	ruleset := RenderRuleset(cfg, true, nil, nil)
	if strings.Contains(ruleset, "udp dport 443") {
		t.Error("QUIC should not be rejected when block_quic is disabled")
	}
}

// With UDP carried, blocking QUIC only means anything if the block is matched
// first. Ordered the other way the general rule swallows UDP/443 and tunnels
// it, and block_quic becomes a setting that reads as enabled and does nothing.
func TestBlockQUICStillWinsWhenUDPIsTunnelled(t *testing.T) {
	cfg := testConfig(t)
	cfg.Egress.Xray.BlockQUIC = true
	cfg.Egress.Xray.TunnelUDP = true

	ruleset := RenderRuleset(cfg, true, nil, nil)
	quic := strings.Index(ruleset, "udp dport 443 counter reject")
	udp := strings.Index(ruleset, "meta l4proto udp counter tproxy")
	if quic < 0 || udp < 0 {
		t.Fatalf("expected both rules in:\n%s", ruleset)
	}
	if quic > udp {
		t.Error("the QUIC rejection must precede the general UDP rule")
	}
}

// recordingRunner captures commands instead of running them.
type recordingRunner struct {
	calls  []call
	output map[string]string
	fail   map[string]error
}

type call struct {
	name  string
	args  []string
	stdin string
}

func (r *recordingRunner) Run(_ context.Context, name string, stdin string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, call{name: name, args: args, stdin: stdin})
	key := name + " " + strings.Join(args, " ")
	if err, ok := r.fail[key]; ok {
		return nil, err
	}
	return []byte(r.output[key]), nil
}

func (r *recordingRunner) commandOrder() []string {
	var order []string
	for _, c := range r.calls {
		order = append(order, c.name+" "+strings.Join(c.args, " "))
	}
	return order
}

func TestInstallPolicyRouteIsIdempotent(t *testing.T) {
	runner := &recordingRunner{}
	controller := New(testConfig(t), nil, runner)

	if err := controller.installPolicyRoute(t.Context()); err != nil {
		t.Fatal(err)
	}

	// `ip rule add` stacks duplicates rather than replacing, so repeated
	// converges would accumulate identical rules forever. The delete first is
	// what keeps it idempotent.
	order := runner.commandOrder()
	if len(order) < 4 {
		t.Fatalf("expected at least 4 commands, got %v", order)
	}
	if !strings.HasPrefix(order[1], "ip rule del") {
		t.Errorf("second command = %q, want a rule delete", order[1])
	}
	if !strings.Contains(order[2], "rule add priority 100 fwmark 0x1 lookup 100") {
		t.Errorf("third command = %q", order[2])
	}
	if !strings.Contains(order[3], "route replace local 0.0.0.0/0 dev lo table 100") {
		t.Errorf("fourth command = %q", order[3])
	}

	// a rule already in place is not touched: deleting it even briefly
	// sends tunnel-pinned packets out raw
	runner = &recordingRunner{output: map[string]string{
		"ip rule list priority 100": "100:\tfrom all fwmark 0x1 lookup 100\n",
	}}
	controller = New(testConfig(t), nil, runner)
	if err := controller.installPolicyRoute(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, command := range runner.commandOrder() {
		if strings.HasPrefix(command, "ip rule del") || strings.HasPrefix(command, "ip rule add") {
			t.Errorf("rewrote a correct rule: %q", command)
		}
	}
}

func TestSteeringReadsTheKernel(t *testing.T) {
	key := "nft list set ip " + TableName + " " + SetTunnelOn
	runner := &recordingRunner{output: map[string]string{
		key: "table ip pi_router { set tunnel_on { type ifname\n elements = { \"eth0\" } } }",
	}}
	if steering, installed := New(testConfig(t), nil, runner).Steering(t.Context()); !steering || !installed {
		t.Error("steering should be read from the set's element")
	}

	runner = &recordingRunner{output: map[string]string{
		key: "table ip pi_router { set tunnel_on { type ifname } }",
	}}
	if steering, installed := New(testConfig(t), nil, runner).Steering(t.Context()); steering || !installed {
		t.Error("an empty set is installed but not steering")
	}

	runner = &recordingRunner{fail: map[string]error{key: errors.New("no such table")}}
	if _, installed := New(testConfig(t), nil, runner).Steering(t.Context()); installed {
		t.Error("a missing table is not installed")
	}
}

func TestApplyRulesetIsPipedToNft(t *testing.T) {
	runner := &recordingRunner{}
	controller := New(testConfig(t), nil, runner)

	if err := controller.applyRuleset(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected one nft call, got %d", len(runner.calls))
	}
	got := runner.calls[0]
	if got.name != "nft" || strings.Join(got.args, " ") != "-f -" {
		t.Errorf("command = %s %v, want nft -f -", got.name, got.args)
	}
	// Passing the ruleset on stdin rather than via a temporary file keeps the
	// whole change atomic and leaves nothing on disk to go stale.
	if !strings.Contains(got.stdin, "tproxy") {
		t.Error("the ruleset should be delivered on stdin")
	}
}

// The ruleset is applied atomically, so a single syntax error anywhere in it
// means interception never comes up at all — and because the router fails
// open, the visible symptom is not an error but traffic quietly running in
// the clear. Checking the text for expected substrings cannot catch that; only
// nft can. This test caught `chain tproxy`, where the chain name collides with
// a reserved word and takes the whole ruleset down with it.
func TestRenderedRulesetIsAcceptedByNft(t *testing.T) {
	nft, err := exec.LookPath("nft")
	if err != nil {
		t.Skip("nft is not installed")
	}

	// Blocking is included because a MAC set is a different element type from
	// everything else in the table, and getting its syntax wrong would take
	// interception down with it rather than just failing to block.
	cases := []struct {
		name       string
		tunnelling bool
		blocked    []string
		tunnelUDP  bool
	}{
		{"tunnelled", true, nil, false},
		{"native", false, nil, false},
		{"tunnelled with blocked devices", true, []string{"aa:bb:cc:dd:ee:ff", "02:11:22:33:44:55"}, false},
		{"native with blocked devices", false, []string{"aa:bb:cc:dd:ee:ff"}, false},
		// The UDP arm emits two statements nothing else does — a tproxy on
		// meta l4proto udp, and a pkttype match — and a parse error in either
		// takes the whole table down rather than just that rule.
		{"tunnelled with udp", true, nil, true},
		{"tunnelled with udp and blocked devices", true, []string{"aa:bb:cc:dd:ee:ff"}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Egress.Xray.TunnelUDP = tc.tunnelUDP
			ruleset := RenderRuleset(cfg, tc.tunnelling, tc.blocked, nil)

			// --check parses and validates against the kernel's abilities
			// without committing anything, so this needs no privileges and
			// changes nothing on the machine running the tests.
			cmd := exec.Command(nft, "--check", "--file", "-")
			cmd.Stdin = strings.NewReader(ruleset)
			output, err := cmd.CombinedOutput()
			if err == nil {
				return
			}
			// --check still opens a netlink socket to learn what the kernel
			// supports, so an unprivileged run cannot get as far as parsing.
			// That is a missing capability, not a bad ruleset.
			if strings.Contains(string(output), "cache initialization failed") ||
				strings.Contains(string(output), "Operation not permitted") {
				t.Skip("nft --check needs CAP_NET_ADMIN; run this test as root")
			}
			t.Fatalf("nft rejected the ruleset: %v\n%s\n--- ruleset ---\n%s",
				err, output, ruleset)
		})
	}
}

// The nil paths matter more than they look: a router configured without a
// tunnel unit, or running where systemd is unavailable, must not have its
// health cycle turned into an error every thirty seconds by a recovery step
// that has nothing to recover.
func TestEnsureTunnelRunningIsQuietWithNothingToStart(t *testing.T) {
	cfg := testConfig(t)

	// No systemd connection at all — as when the daemon degrades rather than
	// refusing to start.
	controller := New(cfg, nil, &recordingRunner{})
	started, err := controller.EnsureTunnelRunning(context.Background())
	if err != nil {
		t.Fatalf("EnsureTunnelRunning without systemd: %v", err)
	}
	if started {
		t.Error("reported starting a tunnel with no systemd to start it")
	}

	// Configured with no unit to manage.
	cfg.Egress.Xray.Unit = ""
	controller = New(cfg, nil, &recordingRunner{})
	if started, err = controller.EnsureTunnelRunning(context.Background()); err != nil || started {
		t.Errorf("EnsureTunnelRunning with no unit = %v, %v; want false, nil", started, err)
	}
}

// The router's own NTP has to be redirected in the output hook: it is locally
// generated, so it never passes prerouting where client interception happens.
func TestNTPRedirectIsRenderedForTunnelledTime(t *testing.T) {
	cfg := testConfig(t)
	cfg.Time.Mode = config.TimeTunnelled
	cfg.Time.Servers = []string{"time.cloudflare.com", "time.google.com"}
	cfg.Time.ListenBase = 11123

	// Both modes: the clock must resume syncing the moment the tunnel is back,
	// without waiting for an egress mode change to rewrite the ruleset.
	for _, tunnelling := range []bool{true, false} {
		ruleset := RenderRuleset(cfg, tunnelling, nil, nil)
		for _, want := range []string{
			"type nat hook output priority dstnat",
			"ip daddr 127.0.0.2 udp dport 123 counter dnat to 127.0.0.1:11123",
			"ip daddr 127.0.0.3 udp dport 123 counter dnat to 127.0.0.1:11124",
		} {
			if !strings.Contains(ruleset, want) {
				t.Errorf("tunnelling=%v ruleset is missing %q:\n%s",
					tunnelling, want, ruleset)
			}
		}
	}

	// With the clock unmanaged, no opinion is asserted at all.
	cfg.Time.Mode = config.TimeNone
	if strings.Contains(RenderRuleset(cfg, true, nil, nil), "ntp_output") {
		t.Error("no NTP chain should appear when time management is off")
	}
}

// The transparent-proxy port has to be bound on every interface for the kernel
// to deliver tproxied UDP to it, which means it is also open on the uplink —
// an open proxy for anyone on a shared campus segment. The ruleset is what
// closes it.
func TestProxyPortsAreClosedToEverythingButTheLAN(t *testing.T) {
	cfg := testConfig(t)

	for _, tunnelling := range []bool{true, false} {
		ruleset := RenderRuleset(cfg, tunnelling, nil, nil)

		for _, want := range []string{
			"type filter hook input priority filter",
			`iifname "eth0" return`,
			"tcp dport 12345 counter drop",
			"udp dport 12345 counter drop",
			"tcp dport 1053 counter drop",
			"udp dport 1053 counter drop",
		} {
			if !strings.Contains(ruleset, want) {
				t.Errorf("tunnelling=%v ruleset is missing %q:\n%s",
					tunnelling, want, ruleset)
			}
		}

		// The LAN must be let through before anything is dropped, or the
		// interception the port exists for cannot be reached at all.
		lan := strings.Index(ruleset, `iifname "eth0" return`)
		drop := strings.Index(ruleset, "tcp dport 12345 counter drop")
		if lan < 0 || drop < 0 || lan > drop {
			t.Error("the LAN return must precede the drops")
		}
	}
}

// Client UDP follows one setting, and the two outcomes are opposites: carried
// through the tunnel, or refused outright. What must never appear is a third
// one — tproxied into an inbound that is not listening, or let past into the
// clear — so both arms are asserted against the same configuration.
func TestClientUDPFollowsTheTunnelUDPFlag(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tunnelUDP bool
	}{
		{"refused", false},
		{"carried", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Egress.Xray.TunnelUDP = tc.tunnelUDP
			ruleset := RenderRuleset(cfg, true, nil, nil)

			tproxyUDP := "meta l4proto udp counter tproxy ip to 192.168.50.1:12345 " +
				"meta mark set 0x1 accept"
			rejectUDP := "meta l4proto udp counter reject with icmp type port-unreachable"

			want, unwanted := rejectUDP, tproxyUDP
			if tc.tunnelUDP {
				want, unwanted = tproxyUDP, rejectUDP
			}
			if !strings.Contains(ruleset, want) {
				t.Errorf("expected %q in:\n%s", want, ruleset)
			}
			if strings.Contains(ruleset, unwanted) {
				t.Errorf("did not expect %q in:\n%s", unwanted, ruleset)
			}

			// TCP is unaffected either way, and must be matched before UDP:
			// a reordering that sent TCP down the UDP rule would be silent.
			tcpRule := strings.Index(ruleset, "meta l4proto tcp counter tproxy ip to")
			udpRule := strings.Index(ruleset, want)
			if tcpRule < 0 {
				t.Fatal("TCP interception must remain")
			}
			if tcpRule > udpRule {
				t.Error("the TCP rule must precede the UDP rule")
			}

			// DNS returns before either, and reaches the tunnel's resolver.
			dnsReturn := strings.Index(ruleset, "th dport 53 counter return")
			if dnsReturn < 0 || dnsReturn > udpRule {
				t.Error("DNS must return before UDP is handled, or resolution breaks")
			}
		})
	}
}

// Broadcast and multicast are local by definition. Handing them to a
// transparent proxy is pointless, and it publishes the shape of the LAN to
// whatever is on the far end of the tunnel. The guard only matters once UDP is
// intercepted, which is exactly when nobody would think to look for it.
func TestBroadcastAndMulticastAreNeverTunnelled(t *testing.T) {
	cfg := testConfig(t)
	cfg.Egress.Xray.TunnelUDP = true
	ruleset := RenderRuleset(cfg, true, nil, nil)

	guard := strings.Index(ruleset, "meta pkttype != unicast counter return")
	udpRule := strings.Index(ruleset, "meta l4proto udp counter tproxy")
	if guard < 0 {
		t.Fatalf("expected a non-unicast guard in:\n%s", ruleset)
	}
	if udpRule < 0 || guard > udpRule {
		t.Error("the guard must precede the UDP tproxy rule to have any effect")
	}
}

func TestPingsAreMarkedForTheRelayInBothModes(t *testing.T) {
	cfg := testConfig(t)
	if strings.Contains(RenderRuleset(cfg, true, nil, nil), "echo-request") {
		t.Fatal("pings are marked with no relay configured")
	}
	cfg.Egress.Xray.PingRelay = "127.0.0.1:24445"
	for _, steering := range []bool{true, false} {
		ruleset := RenderRuleset(cfg, steering, nil, nil)
		mark := strings.Index(ruleset, "icmp type echo-request counter meta mark set meta mark | 0x8 return")
		bypass := strings.Index(ruleset, "ip daddr @bypass counter return")
		pin := strings.Index(ruleset, "ct state new ct mark")
		if mark < 0 || !(bypass < mark && mark < pin) {
			t.Errorf("steering=%v: want the mark after the bypass and before pinning:\n%s", steering, ruleset)
		}
	}
}
