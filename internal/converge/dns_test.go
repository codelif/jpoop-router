package converge

import (
	"strings"
	"testing"
)

const cacheSection = `
[tuning]
dns_cache = true
dns_cache_size = 4096
dns_min_ttl = "90s"
dns_fallback = ["172.16.68.31"]
`

// A miss must leave through the tunnel's own resolver inbound, never through
// whatever /etc/resolv.conf happens to name — which on a captive network is
// the campus resolver this router exists to route around.
func TestCacheForwardsThroughTheTunnel(t *testing.T) {
	cfg := load(t, tunnelSite+cacheSection)
	rendered := renderDNSCache(cfg)

	if !strings.Contains(rendered, "no-resolv\n") {
		t.Errorf("without no-resolv dnsmasq adopts the campus resolver:\n%s", rendered)
	}
	if !strings.Contains(rendered, "server=192.168.50.1#1053\n") {
		t.Errorf("expected the tunnel's resolver inbound as first upstream:\n%s", rendered)
	}
	if !strings.Contains(rendered, "cache-size=4096\n") {
		t.Errorf("expected the configured cache size:\n%s", rendered)
	}
	// Seconds, because dnsmasq takes a bare number and would read "90s" as
	// zero — a cache that expires everything immediately is not a cache.
	if !strings.Contains(rendered, "min-cache-ttl=90\n") {
		t.Errorf("expected min-cache-ttl in seconds:\n%s", rendered)
	}
}

// The ordering is a fail-open guarantee. Every path that gives up on the
// tunnel stops it, which closes the resolver inbound; if the only upstream
// were that inbound, clients would be able to route and unable to resolve,
// which they experience as no internet at all.
func TestFallbackComesAfterTheTunnelAndOnlyOnFailure(t *testing.T) {
	cfg := load(t, tunnelSite+cacheSection)
	rendered := renderDNSCache(cfg)

	if !strings.Contains(rendered, "strict-order\n") {
		t.Errorf("without strict-order dnsmasq queries every server at once, "+
			"so the fallback leaks on every lookup:\n%s", rendered)
	}

	tunnel := strings.Index(rendered, "server=192.168.50.1#1053")
	fallback := strings.Index(rendered, "server=172.16.68.31")
	switch {
	case fallback < 0:
		t.Fatalf("the configured fallback is missing:\n%s", rendered)
	case fallback < tunnel:
		t.Errorf("the fallback precedes the tunnel, so every lookup leaks:\n%s", rendered)
	}
}

// A site that names no fallback gets none: the fail-open trade is one an
// operator opts into, not one this code makes on their behalf.
func TestNoFallbackIsRenderedWhenNoneIsConfigured(t *testing.T) {
	cfg := load(t, tunnelSite+`
[tuning]
dns_cache = true
`)
	rendered := renderDNSCache(cfg)

	if strings.Count(rendered, "server=") != 1 {
		t.Errorf("expected exactly one upstream:\n%s", rendered)
	}
	// The default has to be a real duration; zero would mean "honour every
	// TTL", including the two-second ones CDNs publish.
	if !strings.Contains(rendered, "min-cache-ttl=120\n") {
		t.Errorf("expected a defaulted floor:\n%s", rendered)
	}
}
