package egress

import (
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
func RenderRuleset(cfg *config.Config, tunnelling bool) string {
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
	fmt.Fprintf(&b, "  map %s {\n", telemetry.MapClientDownload)
	b.WriteString("    type ipv4_addr : counter\n")
	b.WriteString("    flags dynamic\n")
	b.WriteString("  }\n")
	fmt.Fprintf(&b, "  map %s {\n", telemetry.MapClientUpload)
	b.WriteString("    type ipv4_addr : counter\n")
	b.WriteString("    flags dynamic\n")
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

	// Accounting runs in the forward hook, where every routed packet passes
	// exactly once in each direction. Counting in prerouting would also catch
	// traffic addressed to the router itself.
	b.WriteString("  chain accounting {\n")
	b.WriteString("    type filter hook forward priority filter - 10; policy accept;\n")
	fmt.Fprintf(&b, "    iifname \"%s\" update @%s { ip saddr counter }\n",
		downstream, telemetry.MapClientUpload)
	fmt.Fprintf(&b, "    oifname \"%s\" update @%s { ip daddr counter }\n",
		downstream, telemetry.MapClientDownload)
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

		b.WriteString("  chain tproxy {\n")
		b.WriteString("    type filter hook prerouting priority mangle; policy accept;\n")
		fmt.Fprintf(&b, "    iifname != \"%s\" return\n", downstream)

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
		fmt.Fprintf(&b,
			"    meta l4proto udp counter tproxy ip to %s:%d meta mark set 0x%x accept\n",
			routerIP, xray.TProxyPort, xray.FWMark)
		b.WriteString("  }\n")
	}

	b.WriteString("}\n")
	return b.String()
}
