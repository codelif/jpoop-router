package pingrelay

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

func request(t *testing.T, payload []byte) []byte {
	t.Helper()
	body, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 0x1234, Seq: 7, Data: payload}}).Marshal(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &ipv4.Header{Version: 4, Len: 20, TotalLen: 20 + len(body), TTL: 63, Protocol: 1,
		Src: net.IPv4(192, 168, 50, 113), Dst: net.IPv4(1, 1, 1, 1)}
	head, err := h.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return append(head, body...)
}

func TestTheReplyIsWhatTheTargetWouldHaveSent(t *testing.T) {
	payload := []byte("abcdefghijklmnopqrstuvwxyz012345678")
	e, err := parseEcho(request(t, payload))
	if err != nil {
		t.Fatal(err)
	}
	reply := e.reply(57, 99)

	header, err := ipv4.ParseHeader(reply)
	if err != nil {
		t.Fatal(err)
	}
	if !header.Src.Equal(net.IPv4(1, 1, 1, 1)) || !header.Dst.Equal(net.IPv4(192, 168, 50, 113)) || header.TTL != 57 {
		t.Fatalf("header = %+v", header)
	}
	if checksum(reply[:20]) != 0 {
		t.Fatal("ip header checksum does not verify")
	}
	if checksum(reply[20:]) != 0 {
		t.Fatal("icmp checksum does not verify")
	}
	msg, err := icmp.ParseMessage(1, reply[20:])
	if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
		t.Fatalf("message = %+v, %v", msg, err)
	}
	body := msg.Body.(*icmp.Echo)
	if body.ID != 0x1234 || body.Seq != 7 || !bytes.Equal(body.Data, payload) {
		t.Fatalf("echo = %+v", body)
	}
}

func TestOnlyEchoRequestsAreTaken(t *testing.T) {
	packet := request(t, nil)
	packet[20] = 0 // an echo reply
	if _, err := parseEcho(packet); err == nil {
		t.Fatal("took an echo reply")
	}
	if _, err := parseEcho(packet[:15]); err == nil {
		t.Fatal("took a truncated packet")
	}
}

func TestFramesSurviveTheWire(t *testing.T) {
	var buf bytes.Buffer
	req := Request{ID: 42, Dst: netip.MustParseAddr("8.8.8.8"), Size: 56}
	writeRequest(&buf, req)
	got, err := readRequest(&buf)
	if err != nil || got != req {
		t.Fatalf("request = %+v, %v", got, err)
	}
	resp := Response{ID: 42, Status: StatusReply, RTT: 31500 * time.Microsecond, TTL: 117}
	writeResponse(&buf, resp)
	gotResp, err := readResponse(&buf)
	if err != nil || gotResp != resp {
		t.Fatalf("response = %+v, %v", gotResp, err)
	}
}

func TestTheHelperRefusesTheFarNetwork(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "140.245.4.242": true,
		"10.0.0.1": false, "127.0.0.1": false, "169.254.169.254": false,
		"100.100.1.1": false, "172.16.68.6": false, "224.0.0.1": false, "0.1.2.3": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestHandshakeRejectsAStranger(t *testing.T) {
	a, b := net.Pipe()
	go func() {
		buf := make([]byte, 4)
		b.Read(buf)
		b.Write([]byte("SSH-"))
	}()
	if err := handshake(a); err == nil {
		t.Fatal("accepted something that is not a relay")
	}
}
