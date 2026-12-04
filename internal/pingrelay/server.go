package pingrelay

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// Server is the helper on the tunnel's far end. It pings on the router's
// behalf from one raw socket, so it needs CAP_NET_RAW and nothing else.
type Server struct {
	Listen  string
	Timeout time.Duration
	// MaxInFlight bounds outstanding pings per connection; past it requests
	// are refused rather than queued, a flood ping must not become a flood.
	MaxInFlight int
	Log         *slog.Logger
}

type outstanding struct {
	session *session
	id      uint32
	dst     netip.Addr
	sent    time.Time
}

type session struct {
	mu       sync.Mutex
	w        *bufio.Writer
	inFlight int
}

func (s *session) send(r Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Status != StatusRefused {
		s.inFlight--
	}
	if writeResponse(s.w, r) == nil {
		s.w.Flush()
	}
}

// Run serves until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	limit := s.MaxInFlight
	if limit <= 0 {
		limit = 256
	}

	raw, err := icmp.ListenPacket("ip4:icmp", "0.0.0.0")
	if err != nil {
		return err
	}
	defer raw.Close()
	pc := raw.IPv4PacketConn()
	pc.SetControlMessage(ipv4.FlagTTL, true)

	listener, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		listener.Close()
		raw.Close()
	}()

	var (
		mu      sync.Mutex
		pending = map[uint16]*outstanding{}
		seq     uint16
	)
	echoID := os.Getpid() & 0xffff

	// replies, from anywhere on the host; matched on id, sequence and source
	go func() {
		buf := make([]byte, 2048)
		for {
			n, cm, peer, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := icmp.ParseMessage(1, buf[:n])
			if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
				continue
			}
			body, ok := msg.Body.(*icmp.Echo)
			if !ok || body.ID != echoID {
				continue
			}
			addr, _ := peer.(*net.IPAddr)
			mu.Lock()
			out := pending[uint16(body.Seq)]
			if out != nil && addr != nil && out.dst == netip.AddrFrom4([4]byte(addr.IP.To4())) {
				delete(pending, uint16(body.Seq))
			} else {
				out = nil
			}
			mu.Unlock()
			if out == nil {
				continue
			}
			ttl := uint8(64)
			if cm != nil && cm.TTL > 0 {
				ttl = uint8(cm.TTL)
			}
			out.session.send(Response{ID: out.id, Status: StatusReply, RTT: time.Since(out.sent), TTL: ttl})
		}
	}()

	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			var expired []*outstanding
			mu.Lock()
			for k, out := range pending {
				if time.Since(out.sent) > timeout {
					expired = append(expired, out)
					delete(pending, k)
				}
			}
			mu.Unlock()
			for _, out := range expired {
				out.session.send(Response{ID: out.id, Status: StatusTimeout})
			}
		}
	}()

	s.log().Info("ping relay listening", "addr", listener.Addr().String())
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go func() {
			defer conn.Close()
			if err := handshake(conn); err != nil {
				return
			}
			sess := &session{w: bufio.NewWriter(conn)}
			rd := bufio.NewReader(conn)
			for {
				req, err := readRequest(rd)
				if err != nil {
					return
				}
				sess.mu.Lock()
				full := sess.inFlight >= limit
				if !full && Public(req.Dst) {
					sess.inFlight++
				}
				sess.mu.Unlock()
				if full || !Public(req.Dst) {
					sess.send(Response{ID: req.ID, Status: StatusRefused})
					continue
				}

				mu.Lock()
				seq++
				// a wrapped sequence still in flight is about to time out anyway
				pending[seq] = &outstanding{session: sess, id: req.ID, dst: req.Dst, sent: time.Now()}
				mySeq := seq
				mu.Unlock()

				size := min(int(req.Size), 1472)
				packet, _ := (&icmp.Message{
					Type: ipv4.ICMPTypeEcho,
					Body: &icmp.Echo{ID: echoID, Seq: int(mySeq), Data: make([]byte, size)},
				}).Marshal(nil)
				if _, err := raw.WriteTo(packet, &net.IPAddr{IP: req.Dst.AsSlice()}); err != nil {
					mu.Lock()
					delete(pending, mySeq)
					mu.Unlock()
					sess.send(Response{ID: req.ID, Status: StatusTimeout})
				}
			}
		}()
	}
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
