package pingrelay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
	"golang.org/x/sys/unix"
)

// Relay is the router's half: it owns the TUN device marked pings are routed
// into, and one connection to the helper through the tunnel's SOCKS inbound.
type Relay struct {
	Iface    string // "pirelay0"
	Address  string // the device's own address; masquerade needs one to rewrite to
	Mark     uint32
	Table    int
	Priority int
	SOCKS    string // the tunnel's socks inbound on this router
	Remote   string // the helper, as the far end of the tunnel sees it
	Log      *slog.Logger

	// MaxInFlight bounds pings awaiting an answer; beyond it they are dropped
	// and the client sees a timeout, as it would on a congested path.
	MaxInFlight int

	sent, answered, timedOut, refused, dropped atomic.Int64
}

// Stats is the relay's running tally since routerd started.
type Stats struct {
	Sent     int64 `json:"sent"`
	Answered int64 `json:"answered"`
	TimedOut int64 `json:"timed_out"`
	Refused  int64 `json:"refused"`
	Dropped  int64 `json:"dropped"`
}

func (r *Relay) Stats() Stats {
	return Stats{
		Sent: r.sent.Load(), Answered: r.answered.Load(), TimedOut: r.timedOut.Load(),
		Refused: r.refused.Load(), Dropped: r.dropped.Load(),
	}
}

type waiting struct {
	echo echo
	at   time.Time
}

// Run holds the device and the connection until ctx ends.
func (r *Relay) Run(ctx context.Context) error {
	tun, err := openTUN(r.Iface)
	if err != nil {
		return fmt.Errorf("opening %s: %w", r.Iface, err)
	}
	defer tun.Close()
	if err := r.route(ctx); err != nil {
		return err
	}
	// the rule outlives the device otherwise, and marked pings would then be
	// looked up in an empty table and fall through to the uplink, which drops
	// them; harmless, but no reason to leave it
	defer r.ip(context.Background(), "rule", "del", "priority", strconv.Itoa(r.Priority))
	go func() {
		<-ctx.Done()
		tun.Close()
	}()

	limit := r.MaxInFlight
	if limit <= 0 {
		limit = 256
	}

	var (
		mu      sync.Mutex
		pending = map[uint32]waiting{}
		nextID  = rand.Uint32()
		upMu    sync.Mutex
		up      *bufio.Writer
		writeMu sync.Mutex
		ipID    atomic.Uint32
	)

	answer := func(resp Response) {
		mu.Lock()
		w, ok := pending[resp.ID]
		delete(pending, resp.ID)
		mu.Unlock()
		if !ok {
			return
		}
		switch resp.Status {
		case StatusReply:
			r.answered.Add(1)
			ttl := resp.TTL
			if ttl == 0 {
				ttl = 64
			}
			packet := w.echo.reply(ttl, uint16(ipID.Add(1)))
			writeMu.Lock()
			tun.Write(packet)
			writeMu.Unlock()
		case StatusRefused:
			r.refused.Add(1)
		default:
			r.timedOut.Add(1)
		}
	}

	// the connection to the helper, redialled with backoff for as long as
	// the relay runs; while it is down, pings are dropped, not queued
	go func() {
		backoff := time.Second
		for ctx.Err() == nil {
			conn, err := r.dial(ctx)
			if err != nil {
				r.log().Debug("ping relay unreachable", "error", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, 30*time.Second)
				continue
			}
			backoff = time.Second
			r.log().Info("ping relay connected", "remote", r.Remote)
			upMu.Lock()
			up = bufio.NewWriter(conn)
			upMu.Unlock()

			rd := bufio.NewReader(conn)
			for {
				resp, err := readResponse(rd)
				if err != nil {
					break
				}
				answer(resp)
			}
			upMu.Lock()
			up = nil
			upMu.Unlock()
			conn.Close()
			if ctx.Err() == nil {
				r.log().Info("ping relay connection lost; redialling")
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			mu.Lock()
			for id, w := range pending {
				if time.Since(w.at) > 6*time.Second {
					delete(pending, id)
					r.timedOut.Add(1)
				}
			}
			mu.Unlock()
		}
	}()

	buf := make([]byte, 65536)
	for {
		n, err := tun.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("reading %s: %w", r.Iface, err)
		}
		e, err := parseEcho(buf[:n])
		if err != nil {
			continue
		}

		mu.Lock()
		if len(pending) >= limit {
			mu.Unlock()
			r.dropped.Add(1)
			continue
		}
		nextID++
		id := nextID
		pending[id] = waiting{echo: e, at: time.Now()}
		mu.Unlock()

		upMu.Lock()
		ok := up != nil && writeRequest(up, Request{ID: id, Dst: e.Dst, Size: uint16(len(e.Payload))}) == nil && up.Flush() == nil
		upMu.Unlock()
		if !ok {
			mu.Lock()
			delete(pending, id)
			mu.Unlock()
			r.dropped.Add(1)
			continue
		}
		r.sent.Add(1)
	}
}

func (r *Relay) dial(ctx context.Context) (net.Conn, error) {
	dialer, err := proxy.SOCKS5("tcp", r.SOCKS, nil, &net.Dialer{Timeout: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	conn, err := dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", r.Remote)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := handshake(conn); err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// route gives the device an address and steers marked packets into it.
func (r *Relay) route(ctx context.Context) error {
	table := strconv.Itoa(r.Table)
	mark := fmt.Sprintf("0x%x/0x%x", r.Mark, r.Mark)
	// v6 is off on this router; the device would otherwise grow a link-local
	// address and send router solicitations into a void
	os.WriteFile("/proc/sys/net/ipv6/conf/"+r.Iface+"/disable_ipv6", []byte("1"), 0)
	steps := [][]string{
		{"addr", "replace", r.Address + "/32", "dev", r.Iface},
		{"link", "set", r.Iface, "up", "mtu", "1500"},
		{"route", "replace", "default", "dev", r.Iface, "table", table},
	}
	for _, step := range steps {
		if err := r.ip(ctx, step...); err != nil {
			return err
		}
	}
	existing, _ := exec.CommandContext(ctx, "ip", "rule", "list", "priority", strconv.Itoa(r.Priority)).Output()
	if !strings.Contains(string(existing), "lookup "+table) {
		r.ip(ctx, "rule", "del", "priority", strconv.Itoa(r.Priority))
		if err := r.ip(ctx, "rule", "add", "priority", strconv.Itoa(r.Priority),
			"fwmark", mark, "lookup", table); err != nil {
			return err
		}
	}
	return nil
}

func (r *Relay) ip(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *Relay) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// openTUN creates (or attaches to) a layer 3 TUN device with no packet info
// header, so every read is one bare IPv4 packet.
func openTUN(name string) (io.ReadWriteCloser, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		unix.Close(fd)
		return nil, err
	}
	// nonblocking, so the runtime poller owns it and Close unblocks a Read
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "/dev/net/tun"), nil
}
