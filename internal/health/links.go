package health

import (
	"context"
	"time"
)

// watchLinks reports uplink carrier transitions.
//
// The value sent is true when the uplink comes up and false when it goes down.
// Reacting to the transition is what turns a thirty-second worst-case recovery
// into a sub-second one: when a campus access point drops us and we
// re-associate, the captive session almost always needs re-establishing, and
// waiting for the next scheduled cycle means half a minute of dead network for
// every client.
//
// This polls rtnetlink rather than subscribing to its multicast group. A
// subscription would be marginally more elegant, but link flaps arrive in
// bursts and the poll already shares the connection the sampler uses every
// second, so the actual cost is one extra attribute read per second.
func (s *Supervisor) watchLinks(ctx context.Context) <-chan bool {
	events := make(chan bool, 4)

	go func() {
		defer close(events)

		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		// unknown until the first successful read, so startup does not
		// announce a transition that did not happen.
		var (
			known bool
			up    bool
		)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			counters, err := s.links.Counters(s.cfg.Uplink.Interface)
			if err != nil {
				// A missing interface is itself a down state, but only report
				// it as a transition if we previously saw it up.
				if known && up {
					known, up = true, false
					select {
					case events <- false:
					default:
					}
				}
				continue
			}

			if !known {
				known, up = true, counters.Up
				continue
			}
			if counters.Up == up {
				continue
			}
			up = counters.Up
			select {
			case events <- up:
			default:
			}
		}
	}()

	return events
}
