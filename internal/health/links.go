package health

import (
	"context"
	"time"

	"github.com/jsimonetti/rtnetlink/v2"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	"github.com/codelif/pi-router/internal/telemetry"
)

// linkEvent is a readiness transition on the uplink.
type linkEvent struct {
	ready bool
	state telemetry.Readiness
	at    time.Time
}

// watchLinks reports when the uplink becomes able to carry traffic, and when
// it stops being able to.
//
// carrier is not the signal. a re-association brings carrier back seconds
// before dhcp hands out an address and installs the route, and a login fired
// in that gap fails with "network is unreachable", which used to be charged
// to whichever account happened to be first in line.
func (s *Supervisor) watchLinks(ctx context.Context) <-chan linkEvent {
	events := make(chan linkEvent, 8)

	go func() {
		defer close(events)

		// a second socket subscribed to change notifications. the shared
		// reader's socket answers dumps, and mixing the two on one socket
		// means a dump reply can arrive interleaved with an event.
		groups := uint32(unix.RTMGRP_LINK | unix.RTMGRP_IPV4_IFADDR | unix.RTMGRP_IPV4_ROUTE)
		conn, err := rtnetlink.Dial(&netlink.Config{Groups: groups})
		if err != nil {
			s.log.Warn("could not subscribe to link changes; polling instead", "error", err)
		} else {
			defer conn.Close()
			go func() {
				<-ctx.Done()
				conn.Close()
			}()
		}

		var (
			known bool
			ready bool
		)
		evaluate := func() {
			state, err := s.links.Readiness(s.cfg.Uplink.Interface)
			now := state.Ready() && err == nil
			if known && now == ready {
				return
			}
			first := !known
			known, ready = true, now
			s.setUplinkReady(state, now)
			if first {
				// startup is not a transition, the first cycle covers it
				return
			}
			select {
			case events <- linkEvent{ready: now, state: state, at: time.Now()}:
			default:
			}
		}

		evaluate()
		for ctx.Err() == nil {
			if conn == nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				evaluate()
				continue
			}
			// the deadline doubles as a poll, in case a burst overflowed the
			// socket buffer and the event that mattered was dropped
			conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			conn.Receive()
			// let the burst that comes with a reassociation settle, so one
			// address change is one evaluation and not five
			time.Sleep(50 * time.Millisecond)
			evaluate()
		}
	}()

	return events
}

// setUplinkReady records the latest readiness for anything that has to decide
// whether a failure is the uplink's fault.
func (s *Supervisor) setUplinkReady(state telemetry.Readiness, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uplink = state
	s.uplinkReady = ready
	s.uplinkSeen = true
}

// uplinkIsReady reports the last readiness the watcher saw. before the watcher
// has run, or without a link reader at all (tests), it assumes ready, since
// refusing to log in on a guess is worse than trying.
func (s *Supervisor) uplinkIsReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.uplinkReady || !s.uplinkSeen
}
