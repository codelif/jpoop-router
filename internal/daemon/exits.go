package daemon

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

// exitRefresh is how often the tunnel's endpoints are looked up again.
//
// Generous on purpose. These are a tunnel server and a relay host, not a
// content-delivery network: they move when someone rebuilds them, which is
// rare, and the cost of noticing late is a few connections taking the long way
// round rather than anything breaking.
const exitRefresh = 5 * time.Minute

// exitResolver reports the addresses that must never be tunnelled because the
// tunnel terminates on them.
//
// It exists because the packet filter needs addresses and the configuration
// holds names. Resolving on the caller's goroutine is not an option: the hook
// is read while rendering the ruleset, which happens on the health
// supervisor's cadence, and a resolver reaching a captive network's DNS server
// can take seconds. So lookups happen in the background and the hook returns
// whatever is currently known.
//
// Two properties matter more than freshness:
//
//   - A literal address is used immediately, with no lookup at all. The relay
//     host is usually written as one, and waiting on DNS to learn what was
//     already in the file would leave it tunnelled for no reason.
//   - A failed lookup keeps the previous answer. Returning nothing would put
//     the tunnel's own exit back inside the tunnel, which is the loop this
//     exists to prevent, and it would do so at exactly the moment the network
//     is already unwell.
type exitResolver struct {
	hosts  []string
	log    *slog.Logger
	lookup func(context.Context, string) ([]net.IPAddr, error)

	mu        sync.Mutex
	addresses []string
	refreshed time.Time
	inflight  bool
}

// newExitResolver builds a resolver for the given hostnames or addresses.
func newExitResolver(log *slog.Logger, hosts ...string) *exitResolver {
	r := &exitResolver{
		log:    log,
		lookup: net.DefaultResolver.LookupIPAddr,
	}
	for _, host := range hosts {
		if host != "" {
			r.hosts = append(r.hosts, host)
		}
	}
	// Literals are known now. Doing this up front rather than waiting for the
	// first background pass is what stops a router from tunnelling to its own
	// relay for the first few seconds after every start.
	r.addresses = r.literals()
	return r
}

// literals returns the hosts that are already addresses.
func (r *exitResolver) literals() []string {
	var found []string
	for _, host := range r.hosts {
		if addr, err := netip.ParseAddr(host); err == nil && addr.Is4() {
			found = append(found, addr.String())
		}
	}
	return found
}

// Addresses implements the egress controller's TunnelExits hook.
//
// It never blocks. When the cached answer is stale it starts one background
// refresh and returns the current one; the ruleset digest covers these
// addresses, so when the refresh lands the supervisor re-applies on its own.
func (r *exitResolver) Addresses() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if time.Since(r.refreshed) >= exitRefresh && !r.inflight {
		r.inflight = true
		go r.refresh()
	}
	return append([]string(nil), r.addresses...)
}

// refresh looks every host up and replaces the cached answer.
func (r *exitResolver) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resolved := r.literals()
	failures := 0

	for _, host := range r.hosts {
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		addrs, err := r.lookup(ctx, host)
		if err != nil {
			failures++
			r.log.Debug("resolving a tunnel endpoint; keeping the last known addresses",
				"host", host, "error", err)
			continue
		}
		for _, addr := range addrs {
			if v4 := addr.IP.To4(); v4 != nil {
				resolved = append(resolved, v4.String())
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.inflight = false

	// A pass that learned nothing new must not erase what is already known.
	// Only the literals would survive otherwise, and the tunnel server — the
	// one endpoint that is always a name — is exactly the one that would be
	// dropped back into the tunnel.
	if failures > 0 && len(resolved) <= len(r.literals()) && len(r.addresses) > 0 {
		return
	}

	r.addresses = resolved
	r.refreshed = time.Now()
}
