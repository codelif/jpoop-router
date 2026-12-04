// Package pingrelay carries client pings across the tunnel.
//
// The campus drops ICMP to the internet and xray carries only TCP and UDP, so
// without this every ping from the LAN times out even while everything else
// works, which makes a working router look broken. The router catches echo
// requests on a TUN device and hands each to a helper on the tunnel's far end,
// which pings for real and reports back; the router then answers the client
// with an echo reply carrying the client's own id, sequence and payload.
//
// The reply's round trip is honest: it is the router to helper to target and
// back, which is the path the client's other traffic takes too.
package pingrelay

import (
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"time"
)

// Magic opens every connection in both directions, so the router never
// mistakes some other service on the helper's port for the helper.
const Magic = "PRL1"

const frameSize = 10

// Status says how a relayed ping ended.
type Status byte

const (
	StatusReply   Status = 0
	StatusTimeout Status = 1
	// StatusRefused is a destination the helper will not ping: anything that
	// is not public unicast, so the relay is no window into the far network.
	StatusRefused Status = 2
)

// Request asks the helper to ping Dst with a payload of Size bytes.
type Request struct {
	ID   uint32
	Dst  netip.Addr
	Size uint16
}

// Response is the helper's answer to one Request.
type Response struct {
	ID     uint32
	Status Status
	RTT    time.Duration
	TTL    uint8
}

func writeRequest(w io.Writer, r Request) error {
	var b [frameSize]byte
	binary.BigEndian.PutUint32(b[0:], r.ID)
	dst := r.Dst.As4()
	copy(b[4:8], dst[:])
	binary.BigEndian.PutUint16(b[8:], r.Size)
	_, err := w.Write(b[:])
	return err
}

func readRequest(rd io.Reader) (Request, error) {
	var b [frameSize]byte
	if _, err := io.ReadFull(rd, b[:]); err != nil {
		return Request{}, err
	}
	return Request{
		ID:   binary.BigEndian.Uint32(b[0:]),
		Dst:  netip.AddrFrom4([4]byte(b[4:8])),
		Size: binary.BigEndian.Uint16(b[8:]),
	}, nil
}

func writeResponse(w io.Writer, r Response) error {
	var b [frameSize]byte
	binary.BigEndian.PutUint32(b[0:], r.ID)
	b[4] = byte(r.Status)
	binary.BigEndian.PutUint32(b[5:], uint32(min(r.RTT.Microseconds(), int64(^uint32(0)))))
	b[9] = r.TTL
	_, err := w.Write(b[:])
	return err
}

func readResponse(rd io.Reader) (Response, error) {
	var b [frameSize]byte
	if _, err := io.ReadFull(rd, b[:]); err != nil {
		return Response{}, err
	}
	return Response{
		ID:     binary.BigEndian.Uint32(b[0:]),
		Status: Status(b[4]),
		RTT:    time.Duration(binary.BigEndian.Uint32(b[5:])) * time.Microsecond,
		TTL:    b[9],
	}, nil
}

func handshake(rw io.ReadWriter) error {
	if _, err := rw.Write([]byte(Magic)); err != nil {
		return err
	}
	var got [len(Magic)]byte
	if _, err := io.ReadFull(rw, got[:]); err != nil {
		return err
	}
	if string(got[:]) != Magic {
		return errors.New("the far end is not a ping relay")
	}
	return nil
}

// Public reports whether a destination is fair game for the helper.
func Public(a netip.Addr) bool {
	if !a.Is4() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}
