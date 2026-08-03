package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/telemetry"
)

// TableName is the nftables table this package owns. Everything inside it is
// replaced atomically; nothing outside it is touched, so the DHCP/NAT rules
// NetworkManager installs are left strictly alone.
const TableName = "pi_router"

// RenderRuleset builds the complete nftables ruleset for transparent egress.
//
// The whole table is emitted as a single `nft -f` input including its own
// delete, which makes application atomic: the kernel either switches to the
// new ruleset or keeps the old one. A partially applied ruleset would route
// some traffic into a proxy that is not listening.
// blocked is the set of downstream hardware addresses denied forwarding.
//
// Keyed on MAC rather than IP because a lease expiring would otherwise hand a
// blocked device a working address, and because the client table is keyed that
// way too — the operator blocks a device, not an address it happens to hold.
func RenderRuleset(cfg *config.Config, tunnelling bool, blocked []string) string {
	xray := cfg.Egress.Xray
	downstream := cfg.Downstream.Interface
	routerIP := cfg.Downstream.Address().String()

	var b strings.Builder

	// `destroy` is idempotent where `delete` errors on a missing table, so
	// the same input applies cleanly whether or not we ran before.
	fmt.Fprintf(&b, "destroy table ip %s\n", TableName)
	fmt.Fprintf(&b, "table ip %s {\n", TableName)

	// Per-device counters. These are the router's accounting, independent of
	// whether traffic is tunnelled, so they exist in both modes.
	//
	// A dynamic set with a counter statement, not a map to a counter datatype:
	// the latter reads naturally and is rejected by the kernel with "Operation
	// not supported", because a counter is a stateful expression attached to
	// set elements rather than a value a map can hold.
	//
	// `size` is required for a dynamic set. It bounds how many addresses can be
	// tracked; beyond it the kernel stops adding elements rather than growing
	// without limit, which on a LAN this size means it never fills.
	for _, name := range []string{telemetry.SetClientDownload, telemetry.SetClientUpload} {
		fmt.Fprintf(&b, "  set %s {\n", name)
		b.WriteString("    type ipv4_addr\n")
		b.WriteString("    size 65535\n")
		b.WriteString("    flags dynamic\n")
		b.WriteString("    counter\n")
		b.WriteString("  }\n")
	}

	// Rendered whether or not anything is blocked, so the set exists for the
	// forward rule below to reference in either case.
	b.WriteString("  set blocked {\n")
	b.WriteString("    type ether_addr\n")
	if len(blocked) > 0 {
		b.WriteString("    elements = {\n")
		for i, mac := range blocked {
			separator := ","
			if i == len(blocked)-1 {
				separator = ""
			}
			fmt.Fprintf(&b, "      %s%s\n", mac, separator)
		}
		b.WriteString("    }\n")
	}
	b.WriteString("  }\n")

	if tunnelling {
		b.WriteString("  set bypass {\n")
		b.WriteString("    type ipv4_addr\n")
		b.WriteString("    flags interval\n")
		if len(xray.Bypass) > 0 {
			b.WriteString("    elements = {\n")
			for i, prefix := range xray.Bypass {
				separator := ","
				if i == len(xray.Bypass)-1 {
					separator = ""
				}
				fmt.Fprintf(&b, "      %s%s\n", prefix, separator)
			}
			b.WriteString("    }\n")
		}
		b.WriteString("  }\n")
	}

	// The router's own NTP, when the network blocks it.
	//
	// The time client cannot be given a port — systemd-timesyncd reads
	// "127.0.0.1:11123" as a host name and syncs with nothing — so each server
	// gets an address in 127/8 on the standard port and is redirected here to
	// the tunnel inbound that carries it. This is the router's own traffic, so
	// it belongs in the output hook: it never passes prerouting, where client
	// interception happens.
	//
	// Present in both modes. A redirect to a stopped tunnel fails fast with a
	// port-unreachable, which is a better failure than a timeout, and it means
	// the clock starts syncing the moment the tunnel returns.
	if cfg.Time.Mode == config.TimeTunnelled {
		b.WriteString("  chain ntp_output {\n")
		b.WriteString("    type nat hook output priority dstnat; policy accept;\n")
		for i := range cfg.Time.Servers {
			fmt.Fprintf(&b,
				"    ip daddr %s udp dport 123 counter dnat to 127.0.0.1:%d\n",
				cfg.NTPAddress(i), cfg.Time.ListenBase+i)
		}
		b.WriteString("  }\n")
	}

	// The transparent-proxy port is bound on every interface, because the
	// kernel will not deliver tproxied UDP to a socket bound to one address.
	// That includes the uplink, where it would be an open proxy for anyone on
	// the campus segment — so direct access to it is dropped from everywhere
	// except the LAN.
	//
	// This does not touch intercepted traffic. A tproxied packet keeps its
	// original destination — that is what makes it transparent — so it never
	// carries this port and never matches these rules. Only somebody dialling
	// the port itself does.
	b.WriteString("  chain input {\n")
	b.WriteString("    type filter hook input priority filter; policy accept;\n")
	fmt.Fprintf(&b, "    iifname \"%s\" return\n", downstream)
	b.WriteString("    iifname \"lo\" return\n")
	fmt.Fprintf(&b, "    tcp dport %d counter drop\n", xray.TProxyPort)
	fmt.Fprintf(&b, "    udp dport %d counter drop\n", xray.TProxyPort)
	fmt.Fprintf(&b, "    tcp dport %d counter drop\n", xray.DNSPort)
	fmt.Fprintf(&b, "    udp dport %d counter drop\n", xray.DNSPort)
	b.WriteString("  }\n")

	// Blocking runs immediately before interception. TPROXY routes packets to
	// a local socket, so a forward-hook rule would never see or block them.
	// Router-local traffic and DHCP remain available: a blocked device keeps
	// its lease and can reach the console, but cannot reach beyond the router.
	b.WriteString("  chain blocking {\n")
	b.WriteString("    type filter hook prerouting priority mangle - 10; policy accept;\n")
	fmt.Fprintf(&b, "    iifname != \"%s\" return\n", downstream)
	b.WriteString("    fib daddr type local return\n")
	b.WriteString("    ip daddr 255.255.255.255 udp sport 68 udp dport 67 return\n")
	b.WriteString("    ether saddr @blocked counter drop\n")
	b.WriteString("  }\n")

	// TPROXY traffic is locally delivered rather than forwarded. Count client
	// ingress after interception and egress just before it leaves for the LAN,
	// covering both native forwarding and the local proxy path exactly once.
	// Excluding the router address and DHCP preserves the metric's existing
	// meaning: traffic beyond the router, not console and lease traffic.
	b.WriteString("  chain accounting_upload {\n")
	b.WriteString("    type filter hook prerouting priority filter - 10; policy accept;\n")
	fmt.Fprintf(&b, "    iifname != \"%s\" return\n", downstream)
	b.WriteString("    fib daddr type local return\n")
	b.WriteString("    ip daddr 255.255.255.255 udp sport 68 udp dport 67 return\n")
	fmt.Fprintf(&b, "    update @%s { ip saddr }\n", telemetry.SetClientUpload)
	b.WriteString("  }\n")

	b.WriteString("  chain accounting_download {\n")
	b.WriteString("    type filter hook postrouting priority filter - 10; policy accept;\n")
	fmt.Fprintf(&b, "    oifname != \"%s\" return\n", downstream)
	b.WriteString("    fib saddr type local return\n")
	fmt.Fprintf(&b, "    update @%s { ip daddr }\n", telemetry.SetClientDownload)
	b.WriteString("  }\n")

	if tunnelling {
		// Redirect client DNS to the proxy's resolver. Without this, clients
		// keep using the campus resolver and every name they look up leaks,
		// regardless of the tunnel carrying their traffic.
		b.WriteString("  chain dns_redirect {\n")
		b.WriteString("    type nat hook prerouting priority dstnat; policy accept;\n")
		fmt.Fprintf(&b, "    iifname \"%s\" udp dport 53 counter redirect to :%d\n",
			downstream, xray.DNSPort)
		fmt.Fprintf(&b, "    iifname \"%s\" tcp dport 53 counter redirect to :%d\n",
			downstream, xray.DNSPort)
		b.WriteString("  }\n")

		// Not "tproxy": nft reserves that word for the statement, and a chain
		// named with it fails to parse the whole ruleset — which, because the
		// ruleset is applied atomically, means interception silently never
		// comes up and the router quietly runs in the clear.
		b.WriteString("  chain tproxy_prerouting {\n")
		b.WriteString("    type filter hook prerouting priority mangle; policy accept;\n")
		fmt.Fprintf(&b, "    iifname != \"%s\" return\n", downstream)
		b.WriteString("    fib daddr type local return\n")

		// DNS is already redirected above; it must not also be tproxied.
		b.WriteString("    meta l4proto { tcp, udp } th dport 53 counter return\n")

		// Never tunnel traffic aimed at the LAN, the uplink's own subnet, or
		// any special-use range: doing so breaks local access and can loop
		// the tunnel's own packets back into itself.
		b.WriteString("    ip daddr @bypass counter return\n")

		if xray.BlockQUIC {
			// The transparent proxy cannot carry QUIC. Rejecting it — rather
			// than dropping — makes browsers fall back to TCP immediately
			// instead of stalling for a timeout on every connection.
			b.WriteString("    udp dport 443 counter reject with icmp type port-unreachable\n")
		}

		fmt.Fprintf(&b,
			"    meta l4proto tcp counter tproxy ip to %s:%d meta mark set 0x%x accept\n",
			routerIP, xray.TProxyPort, xray.FWMark)

		// Client UDP is rejected, not tproxied, and not let out either.
		//
		// UDP tproxy does not deliver on this kernel. The rule matches, the
		// mark is set, the packet routes locally and reaches the input hook —
		// and then no socket ever receives it. That is not the proxy's doing:
		// a minimal listener with IP_TRANSPARENT bound to a wildcard address,
		// with reverse-path filtering disabled, gets nothing either, while
		// TCP through the identical statement works.
		//
		// Attempting it anyway is the worst option: the packets vanish, and
		// an application waits out its own timeout with no indication why.
		// Letting them past would be worse still — client UDP would leave in
		// the clear across a WEP segment, which is the exact thing the tunnel
		// exists to prevent.
		//
		// So it is refused explicitly, as QUIC already is, and for the same
		// reason: a fast, visible failure beats a silent black hole. DNS is
		// unaffected — it returned above, and is carried by the redirect to
		// the tunnel's own resolver.
		b.WriteString("    meta l4proto udp counter reject with icmp type port-unreachable\n")
		b.WriteString("  }\n")
	}

	b.WriteString("}\n")
	return b.String()
}

// RulesetDigest identifies the ruleset a configuration renders to.
//
// The supervisor re-applies whenever this changes. Without it, a ruleset that
// the configuration has changed — a new bypass prefix, a different tproxy
// port, the NTP redirects — is only installed the next time the egress mode
// happens to flip, so `routerctl converge` can report success while the kernel
// keeps running the old rules indefinitely.
// The blocked list is part of the digest, so blocking a device is enough to
// make the supervisor re-apply — no separate path is needed to push it.
func RulesetDigest(cfg *config.Config, tunnelling bool, blocked []string) string {
	sum := sha256.Sum256([]byte(RenderRuleset(cfg, tunnelling, blocked)))
	return hex.EncodeToString(sum[:12])
}
