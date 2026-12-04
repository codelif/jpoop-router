package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/telemetry"
)

// TableName is the nftables table this package owns. Everything inside it is
// replaced atomically; nothing outside it is touched, so the DHCP/NAT rules
// NetworkManager installs are left strictly alone.
const TableName = "pi_router"

// SetTunnelOn is the steering switch, see RenderRuleset.
const SetTunnelOn = "tunnel_on"

// Conntrack mark bits that pin a flow to its path.
const (
	CtTunnel  = 0x2
	CtDirect  = 0x4
	CtPinMask = CtTunnel | CtDirect
)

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
//
// exits are the resolved addresses of the tunnel's own server and the relay
// host, joined to the bypass set. See Controller.TunnelExits for why they
// arrive from outside rather than being resolved here.
func RenderRuleset(cfg *config.Config, tunnelling bool, blocked, exits []string) string {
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

	elements := mergeBypass(xray.Bypass, exits)
	b.WriteString("  set bypass {\n")
	b.WriteString("    type ipv4_addr\n")
	b.WriteString("    flags interval\n")
	if len(elements) > 0 {
		b.WriteString("    elements = {\n")
		for i, element := range elements {
			separator := ","
			if i == len(elements)-1 {
				separator = ""
			}
			fmt.Fprintf(&b, "      %s%s\n", element, separator)
		}
		b.WriteString("    }\n")
	}
	b.WriteString("  }\n")

	// the steering switch. holding the downstream interface means new flows
	// go through the tunnel, empty means they go direct. flipping it is one
	// element, so a mode change never reloads the table and never touches a
	// flow that is already running
	fmt.Fprintf(&b, "  set %s {\n", SetTunnelOn)
	b.WriteString("    type ifname\n")
	if tunnelling {
		fmt.Fprintf(&b, "    elements = { \"%s\" }\n", downstream)
	}
	b.WriteString("  }\n")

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

	// The transparent-proxy port is bound on the router's own address, so it
	// is not reachable from the uplink to begin with. These drops are the
	// second line: they cost nothing, they survive somebody widening the bind
	// later, and an open proxy on a campus segment is not a mistake worth
	// leaving to a single line in another package.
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

	// Redirect client DNS. Without this, clients that name a public
	// resolver keep using it and every lookup leaks to the campus segment,
	// regardless of the tunnel carrying their traffic.
	//
	// Where it points is the difference between a cache and a toll. The
	// tunnel's own resolver inbound is a dokodemo-door: it forwards and
	// forgets, so the same name asked twice costs two round trips. When the
	// site has asked for a cache, the redirect lands on the resolver
	// NetworkManager already runs on this address instead, which caches and
	// forwards its own misses through that same inbound, falling back to
	// the campus resolvers, see internal/converge/dns.go. That works whether
	// or not the tunnel is steering, so the cache redirect is unconditional:
	// the campus drops port 53 to the internet, and a client insisting on
	// 8.8.8.8 would otherwise lose names the moment the router failed open.
	//
	// `redirect` rewrites the destination to the local address on the
	// inbound interface, which is the address that resolver is bound to.
	b.WriteString("  chain dns_redirect {\n")
	b.WriteString("    type nat hook prerouting priority dstnat; policy accept;\n")
	match := fmt.Sprintf("iifname @%s", SetTunnelOn)
	resolverPort := xray.DNSPort
	if cfg.Tuning.DNSCache {
		match = fmt.Sprintf("iifname \"%s\"", downstream)
		resolverPort = 53
	}
	fmt.Fprintf(&b, "    %s udp dport 53 counter redirect to :%d\n", match, resolverPort)
	fmt.Fprintf(&b, "    %s tcp dport 53 counter redirect to :%d\n", match, resolverPort)
	b.WriteString("  }\n")

	// Not "tproxy": nft reserves that word for the statement, and a chain
	// named with it fails to parse the whole ruleset, which, because the
	// ruleset is applied atomically, means interception silently never
	// comes up and the router quietly runs in the clear.
	b.WriteString("  chain tproxy_prerouting {\n")
	b.WriteString("    type filter hook prerouting priority mangle; policy accept;\n")
	fmt.Fprintf(&b, "    iifname != \"%s\" return\n", downstream)
	b.WriteString("    fib daddr type local return\n")

	// DNS is already redirected above; it must not also be tproxied.
	b.WriteString("    meta l4proto { tcp, udp } th dport 53 counter return\n")

	// Never tunnel traffic aimed at the LAN, the uplink's own subnet, or any
	// special-use range: doing so breaks local access and can loop the
	// tunnel's own packets back into itself.
	b.WriteString("    ip daddr @bypass counter return\n")

	// Broadcast and multicast must never reach a transparent proxy. mDNS,
	// SSDP and their neighbours are local by definition. The bypass set
	// covers 224/4 and 240/4, but a site that replaces the default set loses
	// that.
	b.WriteString("    meta pkttype != unicast counter return\n")

	if xray.PingRelay != "" {
		// the campus drops icmp to the internet, so echo requests are routed
		// into the relay's device instead; see internal/pingrelay
		fmt.Fprintf(&b, "    icmp type echo-request counter meta mark set meta mark | 0x%x return\n", PingRelayMark)
	}

	// Pinning. A flow is stamped tunnel or direct on its first packet and
	// keeps that for life, so failing open or coming back only steers new
	// flows. Before this, every flip replaced the table and stopped or
	// started the proxy, and every open connection on the LAN died with it.
	// The marks live in conntrack, not in this table, so reloading the table
	// does not forget them either.
	fmt.Fprintf(&b, "    ct state new ct mark & 0x%x == 0 iifname @%s ct mark set ct mark | 0x%x\n",
		CtPinMask, SetTunnelOn, CtTunnel)
	fmt.Fprintf(&b, "    ct state new ct mark & 0x%x == 0 ct mark set ct mark | 0x%x\n",
		CtPinMask, CtDirect)

	if xray.TunnelUDP {
		// UDP pinned direct is pinned to a black hole: the campus drops it.
		// So once the tunnel is back, direct UDP moves over. Safe because
		// UDP has no connection to break, the proxy takes it from the next
		// datagram on.
		fmt.Fprintf(&b, "    meta l4proto udp ct mark & 0x%x == 0x%x iifname @%s ct mark set ct mark & 0x%x | 0x%x\n",
			CtPinMask, CtDirect, SetTunnelOn, ^uint32(CtPinMask), CtTunnel)
	}

	fmt.Fprintf(&b, "    ct mark & 0x%x == 0x%x return\n", CtPinMask, CtDirect)
	// flows older than pinning carry no stamp; they follow the switch, which
	// is what they did before
	fmt.Fprintf(&b, "    ct mark & 0x%x == 0 iifname != @%s return\n", CtPinMask, SetTunnelOn)

	if xray.BlockQUIC {
		// Rejecting rather than dropping makes browsers fall back to TCP
		// immediately instead of stalling for a timeout on every connection.
		// Ahead of the UDP rule below deliberately: when both are set,
		// blocking wins, or the setting would be a lie.
		b.WriteString("    udp dport 443 counter reject with icmp type port-unreachable\n")
	}

	fmt.Fprintf(&b,
		"    meta l4proto tcp counter tproxy ip to %s:%d meta mark set 0x%x accept\n",
		routerIP, xray.TProxyPort, xray.FWMark)

	if xray.TunnelUDP {
		// A socket bound to the router's own address with IP_TRANSPARENT
		// receives tproxied UDP, and the destination the client aimed at
		// survives in IP_RECVORIGDSTADDR, so the proxy port stays off the
		// uplink.
		fmt.Fprintf(&b,
			"    meta l4proto udp counter tproxy ip to %s:%d meta mark set 0x%x accept\n",
			routerIP, xray.TProxyPort, xray.FWMark)
	} else {
		// Refused explicitly, as QUIC is, and for the same reason: a fast,
		// visible failure beats a silent black hole.
		b.WriteString("    meta l4proto udp counter reject with icmp type port-unreachable\n")
	}
	b.WriteString("  }\n")

	b.WriteString("}\n")
	return b.String()
}

// mergeBypass folds the resolved tunnel exits into the configured prefixes.
//
// The set carries `flags interval`, and the kernel refuses an interval set
// whose elements overlap. Because the whole table is applied as one atomic
// `nft -f`, a single overlapping element does not produce a partial ruleset —
// it produces none, leaving the previous one in place while convergence
// reports having applied something. So three things are filtered here, and
// each of them is a real case rather than a defensive one:
//
//   - Duplicates. On this deployment the tunnel server and the relay host are
//     the same machine, so both names resolve to one address.
//   - Addresses already covered by a configured prefix. A relay host on a
//     private address sits inside the 10/8 or 172.16/12 entry that
//     DefaultBypass already contains.
//   - Anything that is not an IPv4 address. The set is typed ipv4_addr, so an
//     AAAA answer belongs nowhere in it.
//
// The result is sorted. The exits arrive from a resolver, and a resolver is
// free to return the same addresses in a different order each time — which,
// since the ruleset digest is a hash of this output, would otherwise look like
// a changed ruleset and re-apply the whole table every cycle.
func mergeBypass(prefixes, exits []string) []string {
	merged := make([]string, 0, len(prefixes)+len(exits))
	parsed := make([]netip.Prefix, 0, len(prefixes))

	for _, entry := range prefixes {
		merged = append(merged, entry)
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			parsed = append(parsed, prefix)
		}
	}

	seen := map[netip.Addr]bool{}
	extra := make([]string, 0, len(exits))

	for _, exit := range exits {
		addr, err := netip.ParseAddr(exit)
		if err != nil || !addr.Is4() || seen[addr] {
			continue
		}
		covered := false
		for _, prefix := range parsed {
			if prefix.Contains(addr) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		seen[addr] = true
		extra = append(extra, addr.String())
	}

	sort.Strings(extra)
	return append(merged, extra...)
}

// RulesetDigest identifies the ruleset a configuration renders to.
//
// The supervisor re-applies whenever this changes. Without it, a ruleset that
// the configuration has changed — a new bypass prefix, a different tproxy
// port, the NTP redirects — is only installed the next time the egress mode
// happens to flip, so `routerctl converge` can report success while the kernel
// keeps running the old rules indefinitely.
// The blocked list is part of the digest, so blocking a device is enough to
// make the supervisor re-apply — no separate path is needed to push it. The
// tunnel exits are part of it for the same reason: the tunnel's server can
// resolve to a new address without the configuration changing at all.
//
// Steering is left out: flipping it is an element change, not a reload.
func RulesetDigest(cfg *config.Config, blocked, exits []string) string {
	sum := sha256.Sum256([]byte(RenderRuleset(cfg, false, blocked, exits)))
	return hex.EncodeToString(sum[:12])
}
