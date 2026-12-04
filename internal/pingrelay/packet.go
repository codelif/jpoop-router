package pingrelay

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// echo is an ICMP echo request as it arrived from a client.
type echo struct {
	Src, Dst netip.Addr
	ID, Seq  uint16
	Payload  []byte
}

var errNotEcho = errors.New("not an icmp echo request")

func parseEcho(packet []byte) (echo, error) {
	if len(packet) < 20 || packet[0]>>4 != 4 {
		return echo{}, errNotEcho
	}
	ihl := int(packet[0]&0x0f) * 4
	total := int(binary.BigEndian.Uint16(packet[2:]))
	if ihl < 20 || total > len(packet) || total < ihl+8 || packet[9] != 1 {
		return echo{}, errNotEcho
	}
	// a fragment is not a whole echo, and reassembly is not worth it here
	if binary.BigEndian.Uint16(packet[6:])&0x3fff != 0 {
		return echo{}, errNotEcho
	}
	msg := packet[ihl:total]
	if msg[0] != 8 || msg[1] != 0 {
		return echo{}, errNotEcho
	}
	return echo{
		Src:     netip.AddrFrom4([4]byte(packet[12:16])),
		Dst:     netip.AddrFrom4([4]byte(packet[16:20])),
		ID:      binary.BigEndian.Uint16(msg[4:]),
		Seq:     binary.BigEndian.Uint16(msg[6:]),
		Payload: append([]byte(nil), msg[8:]...),
	}, nil
}

// reply builds the echo reply the target would have sent the client.
func (e echo) reply(ttl uint8, ipID uint16) []byte {
	total := 20 + 8 + len(e.Payload)
	p := make([]byte, total)
	p[0] = 0x45
	binary.BigEndian.PutUint16(p[2:], uint16(total))
	binary.BigEndian.PutUint16(p[4:], ipID)
	p[8] = ttl
	p[9] = 1
	src, dst := e.Dst.As4(), e.Src.As4()
	copy(p[12:16], src[:])
	copy(p[16:20], dst[:])
	binary.BigEndian.PutUint16(p[10:], checksum(p[:20]))

	m := p[20:]
	binary.BigEndian.PutUint16(m[4:], e.ID)
	binary.BigEndian.PutUint16(m[6:], e.Seq)
	copy(m[8:], e.Payload)
	binary.BigEndian.PutUint16(m[2:], checksum(m))
	return p
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
