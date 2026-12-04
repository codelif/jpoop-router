package health

import (
	"context"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"

	"github.com/codelif/pi-router/internal/captive"
	"github.com/codelif/pi-router/internal/egress"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// Everything in here exists so the next "it feels flaky" can be answered
// with numbers: what dropped, for how long, and what the radio looked like
// in the minute it happened. None of it changes what the router does.

// minute accumulates one minute of link quality between rollups.
type minute struct {
	mu sync.Mutex
	tally
}

// tally is kept apart from the lock so a reset can never wipe a held mutex.
type tally struct {
	sigSum, sigN, sigMin int64
	gwSent, gwLost       int64
	rttSum, rttN, rttMax int64
	rxBitSum, txBitSum   int64
	bitN                 int64
	notReady             int64

	// cumulative counters from the station, first and last seen this minute
	retriesFirst, retriesLast int64
	beaconFirst, beaconLast   int64
	countersSeen              bool
}

func (m *minute) radio(w telemetry.Wireless, ready bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ready {
		m.notReady++
	}
	if !w.Connected {
		return
	}
	if w.SignalDBm != 0 {
		signal := int64(w.SignalDBm)
		m.sigSum += signal
		m.sigN++
		if m.sigMin == 0 || signal < m.sigMin {
			m.sigMin = signal
		}
	}
	if w.RxBitrateBps > 0 || w.TxBitrateBps > 0 {
		m.rxBitSum += int64(w.RxBitrateBps)
		m.txBitSum += int64(w.TxBitrateBps)
		m.bitN++
	}
	if !m.countersSeen {
		m.retriesFirst, m.beaconFirst = int64(w.TransmitRetry), int64(w.BeaconLoss)
		m.countersSeen = true
	}
	m.retriesLast, m.beaconLast = int64(w.TransmitRetry), int64(w.BeaconLoss)
}

func (m *minute) ping(rtt time.Duration, lost bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gwSent++
	if lost {
		m.gwLost++
		return
	}
	us := rtt.Microseconds()
	m.rttSum += us
	m.rttN++
	m.rttMax = max(m.rttMax, us)
}

// take returns the minute so far and starts the next one.
func (m *minute) take(at int64) store.LinkMinute {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := store.LinkMinute{
		At: at, SignalMin: m.sigMin, GwSent: m.gwSent, GwLost: m.gwLost,
		GwRTTMaxUs: m.rttMax, NotReadyS: m.notReady,
	}
	if m.sigN > 0 {
		out.SignalAvg = m.sigSum / m.sigN
	}
	if m.rttN > 0 {
		out.GwRTTAvgUs = m.rttSum / m.rttN
	}
	if m.bitN > 0 {
		out.RxBitrate, out.TxBitrate = m.rxBitSum/m.bitN, m.txBitSum/m.bitN
	}
	if m.countersSeen {
		// a reassociation resets the station's counters; the last reading
		// is then the best this minute can say
		out.TxRetries = m.retriesLast - m.retriesFirst
		if out.TxRetries < 0 {
			out.TxRetries = m.retriesLast
		}
		out.BeaconLoss = m.beaconLast - m.beaconFirst
		if out.BeaconLoss < 0 {
			out.BeaconLoss = m.beaconLast
		}
	}
	retriesLast, beaconLast, seen := m.retriesLast, m.beaconLast, m.countersSeen
	m.tally = tally{}
	if seen {
		m.retriesFirst, m.beaconFirst = retriesLast, beaconLast
		m.retriesLast, m.beaconLast = retriesLast, beaconLast
		m.countersSeen = true
	}
	return out
}

// radioState is what sample compares against to notice roams and drops.
type radioState struct {
	bssid     string
	connected bool
	known     bool
}

// observeRadio folds one second of radio state into the minute and records
// associations, disassociations and roams as they happen.
func (s *Supervisor) observeRadio(ctx context.Context, w telemetry.Wireless) {
	s.minute.radio(w, s.uplinkIsReady())

	previous := s.radio
	s.radio = radioState{bssid: w.BSSID, connected: w.Connected, known: true}
	if !previous.known {
		return
	}
	switch {
	case previous.connected && !w.Connected:
		s.recordLinkNote(ctx, "disassociated", previous.bssid)
	case !previous.connected && w.Connected:
		s.recordLinkNote(ctx, "associated", w.BSSID)
	case w.Connected && previous.bssid != "" && w.BSSID != "" && previous.bssid != w.BSSID:
		s.recordLinkNote(ctx, "roamed", previous.bssid+" -> "+w.BSSID)
	}
}

// flushMinute writes the minute that just ended.
func (s *Supervisor) flushMinute(ctx context.Context) {
	at := time.Now().Truncate(time.Minute).Add(-time.Minute).Unix()
	if err := s.store.AddLinkMinute(ctx, s.minute.take(at)); err != nil {
		s.log.Debug("recording link quality", "error", err)
	}
}

// pingGateway sends one echo a second to the uplink's gateway. loss and jitter
// to the first hop separate a bad radio from a bad campus: if the gateway
// answers and the internet does not, the radio is not the problem.
func (s *Supervisor) pingGateway(ctx context.Context) {
	conn, err := icmp.ListenPacket("ip4:icmp", "0.0.0.0")
	if err != nil {
		s.log.Warn("gateway ping is unavailable", "error", err)
		return
	}
	defer conn.Close()
	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	id := os.Getpid() & 0xffff
	buffer := make([]byte, 1500)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for seq := 0; ; seq = (seq + 1) & 0xffff {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		s.mu.RLock()
		gateway, ready := s.uplink.Gateway, s.uplinkReady
		s.mu.RUnlock()
		target := net.ParseIP(gateway)
		if !ready || target == nil {
			continue
		}

		message := icmp.Message{
			Type: ipv4.ICMPTypeEcho,
			Body: &icmp.Echo{ID: id, Seq: seq, Data: []byte("pi-router")},
		}
		packet, err := message.Marshal(nil)
		if err != nil {
			continue
		}
		sent := time.Now()
		if _, err := conn.WriteTo(packet, &net.IPAddr{IP: target}); err != nil {
			s.minute.ping(0, true)
			continue
		}

		deadline := sent.Add(900 * time.Millisecond)
		conn.SetReadDeadline(deadline)
		answered := false
		for !answered {
			n, peer, err := conn.ReadFrom(buffer)
			if err != nil {
				break
			}
			if addr, ok := peer.(*net.IPAddr); !ok || !addr.IP.Equal(target) {
				continue
			}
			reply, err := icmp.ParseMessage(1, buffer[:n])
			if err != nil || reply.Type != ipv4.ICMPTypeEchoReply {
				continue
			}
			if echo, ok := reply.Body.(*icmp.Echo); ok && echo.ID == id && echo.Seq == seq {
				answered = true
			}
		}
		s.minute.ping(time.Since(sent), !answered)
	}
}

// keepalive asks the portal about our session on the portal's own cadence.
func (s *Supervisor) keepalive(ctx context.Context) {
	driver, ok := s.captive.(captive.Keepaliver)
	interval := s.cfg.Captive.KeepaliveInterval
	if !ok || interval == nil || interval.Duration <= 0 {
		return
	}
	client := captive.Client(s.cfg.Captive.LoginTimeout.Or(15 * time.Second))
	ticker := time.NewTicker(interval.Duration)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		username := s.activeUsername(ctx)
		if username == "" || !s.uplinkIsReady() {
			continue
		}

		started := time.Now()
		live, err := driver.Keepalive(ctx, client, username)
		probe := store.Probe{
			At: started.UnixMilli(), Kind: "keepalive", Verdict: string(live),
			LatencyUs: time.Since(started).Microseconds(), Target: username,
		}
		if err != nil {
			probe.Verdict, probe.Detail = "error", err.Error()
		}
		s.store.AddProbe(ctx, probe)

		switch {
		case err != nil:
			s.log.Debug("portal keepalive", "error", err)
		case live == captive.LiveOff:
			// the portal's own page stops asking on this answer too
			s.log.Info("the portal has keepalive switched off; relying on probes alone")
			return
		case live == captive.LiveLost:
			s.log.Warn("the portal says our session is gone", "credential", username)
			s.request(reasonSessionLost)
		}
	}
}

func (s *Supervisor) activeUsername(ctx context.Context) string {
	active, err := s.store.Runtime(ctx, store.RuntimeActiveCredential, "")
	if err != nil || active == "" {
		return ""
	}
	id, err := strconv.ParseInt(active, 10, 64)
	if err != nil || id <= 0 {
		return ""
	}
	cred, err := s.store.Credential(ctx, id)
	if err != nil {
		return ""
	}
	return cred.Username
}

func (s *Supervisor) recordProbe(ctx context.Context, kind string, check captive.Check) {
	s.store.AddProbe(ctx, store.Probe{
		At: time.Now().UnixMilli(), Kind: kind, Verdict: string(check.Verdict),
		LatencyUs: check.Latency.Microseconds(), Rounds: check.Rounds,
		Target: check.Endpoint, Detail: check.Detail,
	})
}

func (s *Supervisor) recordTunnelProbe(ctx context.Context, probe egress.Probe) {
	verdict := "failed"
	switch {
	case probe.Healthy:
		verdict = "healthy"
	case probe.Inconclusive:
		verdict = "inconclusive"
	}
	row := store.Probe{
		At: time.Now().UnixMilli(), Kind: "tunnel", Verdict: verdict,
		LatencyUs: probe.Latency.Microseconds(), Target: probe.EgressIP,
	}
	if probe.Err != nil {
		row.Detail = probe.Err.Error()
	}
	s.store.AddProbe(ctx, row)
}

func (s *Supervisor) recordLogin(ctx context.Context, username string, result captive.Result, took time.Duration) {
	s.store.AddProbe(ctx, store.Probe{
		At: time.Now().UnixMilli(), Kind: "login", Verdict: string(result.Outcome),
		LatencyUs: took.Microseconds(), Target: username, Detail: result.Message,
	})
}

func (s *Supervisor) recordLinkEvent(ctx context.Context, event linkEvent) {
	kind, detail := "lost", "no address or route"
	if event.ready {
		kind, detail = "ready", event.state.Address+" via "+event.state.Gateway
	}
	s.store.AddLinkEvent(ctx, store.LinkEvent{At: event.at.UnixMilli(), Kind: kind, Detail: detail})
	s.recordOutage(ctx, !event.ready, "uplink", detail)
}

func (s *Supervisor) recordLinkNote(ctx context.Context, kind, detail string) {
	s.store.AddLinkEvent(ctx, store.LinkEvent{At: time.Now().UnixMilli(), Kind: kind, Detail: detail})
}

// recordSteer notes a steering flip, which is an outage of the tunnel for new
// flows while it lasts.
func (s *Supervisor) recordSteer(ctx context.Context, tunnel bool, why string) {
	if tunnel {
		s.recordLinkNote(ctx, "steer", "tunnel")
	} else {
		s.recordLinkNote(ctx, "steer", "direct: "+why)
	}
	s.recordOutage(ctx, !tunnel, "tunnel", why)
}

func (s *Supervisor) recordOutage(ctx context.Context, open bool, kind, cause string) {
	now := time.Now().UnixMilli()
	if open {
		s.store.OpenOutage(ctx, kind, cause, now)
	} else {
		s.store.CloseOutage(ctx, kind, now)
	}
}
