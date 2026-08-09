package converge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/codelif/pi-router/internal/config"
)

// The shared fixture routes natively; tunnelled time needs a tunnel to ride.
var tunnelSite = strings.Replace(site, `mode = "native"`, `mode = "xray"
expected_ip = "203.0.113.10"

[egress.xray]
server = "tunnel.example.net"
secret_ref = "xray.uuid"`, 1)

const timeSection = `
[time]
mode = "tunnelled"
servers = ["time.cloudflare.com", "time.google.com"]
listen_base = 11123
`

// The whole point of tunnelled mode: the time client must be pointed at the
// loopback ports the tunnel forwards, not at the servers directly, because
// this network drops outbound UDP/123.
func TestTunnelledTimePointsAtLoopbackPorts(t *testing.T) {
	cfg := load(t, tunnelSite+timeSection)

	// Addresses, not host:port — systemd-timesyncd reads a port suffix as
	// part of a host name and then syncs with nothing at all, silently.
	rendered := renderTimesyncd(cfg)
	if !strings.Contains(rendered, "NTP=127.0.0.2 127.0.0.3\n") {
		t.Errorf("expected loopback alias addresses:\n%s", rendered)
	}
	if strings.Contains(rendered, "NTP=127.0.0.1:") {
		t.Errorf("a port in NTP= is silently ignored by timesyncd:\n%s", rendered)
	}
	// A fallback pool that cannot be reached only spends timeouts before the
	// servers that can.
	if !strings.Contains(rendered, "FallbackNTP=\n") {
		t.Errorf("the fallback pool should be cleared:\n%s", rendered)
	}
	// Which port reaches which server is exactly what an operator needs when
	// this does not work.
	for _, want := range []string{
		"127.0.0.2:123 -> (nft) 127.0.0.1:11123 -> tunnel -> time.cloudflare.com:123",
		"127.0.0.3:123 -> (nft) 127.0.0.1:11124 -> tunnel -> time.google.com:123",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("missing mapping comment %q:\n%s", want, rendered)
		}
	}
}

// Direct mode is for a network that permits NTP, and must not invent ports.
func TestDirectTimeUsesTheServersThemselves(t *testing.T) {
	cfg := load(t, tunnelSite+strings.Replace(timeSection, `mode = "tunnelled"`, `mode = "direct"`, 1))

	rendered := renderTimesyncd(cfg)
	if !strings.Contains(rendered, "NTP=time.cloudflare.com time.google.com") {
		t.Errorf("direct mode should name the servers:\n%s", rendered)
	}
	if strings.Contains(rendered, "127.0.0.1") {
		t.Errorf("direct mode should not use loopback ports:\n%s", rendered)
	}
}

// Every server needs its own inbound: a fixed-destination dokodemo-door
// forwards to exactly one address, so one port cannot serve two servers.
func TestTunnelledTimeRendersOneInboundPerServer(t *testing.T) {
	cfg := load(t, tunnelSite+timeSection)

	secrets := config.NewSecrets(map[string]string{
		"xray.uuid":        "00000000-0000-4000-8000-000000000000",
		"uplink.ap-5g.key": "unused",
	})
	converger := New(cfg, secrets, nil)
	document, err := converger.renderXray()
	if err != nil {
		t.Fatalf("renderXray: %v", err)
	}
	rendered := string(document)

	for _, want := range []string{
		`"tag": "ntp-in-0"`,
		`"tag": "ntp-in-1"`,
		`"port": 11123`,
		`"port": 11124`,
		`"address": "time.cloudflare.com"`,
		`"address": "time.google.com"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered tunnel config is missing %q", want)
		}
	}
	// An inbound that is not routed to the tunnel outbound reaches nothing.
	if !strings.Contains(rendered, `"ntp-in-0"`) ||
		!strings.Contains(rendered, `"ntp-in-1"`) {
		t.Error("the NTP inbounds must be routed to the tunnel outbound")
	}
	// Loopback only. These forward to a fixed destination with no
	// authentication, so exposing them on the LAN would be an open relay.
	if strings.Count(rendered, `"listen": "127.0.0.1"`) < 3 {
		t.Error("the NTP inbounds must listen on loopback only")
	}
}

// With time management off, convergence must leave the host's own
// configuration alone rather than asserting an opinion about it.
func TestTimeIsANoopWhenUnmanaged(t *testing.T) {
	cfg := load(t, site)

	converger := New(cfg, nil, refusingRunner{t})
	plan := &Plan{}
	if err := converger.convergeTime(context.Background(), plan); err != nil {
		t.Fatalf("convergeTime: %v", err)
	}
	if len(plan.Pending()) != 0 {
		t.Errorf("planned %d changes with time management off", len(plan.Pending()))
	}
}

// The transparent inbound accepts whatever the ruleset sends it, and always
// binds the router's own address — for UDP as much as for TCP, because nft
// looks the receiving socket up on the address in the tproxy statement. A
// wider bind would put the proxy port on the uplink for nothing.
//
// The pairing is the point: an inbound that refuses UDP behind a chain that
// tproxies it black-holes every datagram, and neither side logs a thing.
func TestTproxyInboundFollowsTheTunnelUDPFlag(t *testing.T) {
	for _, tc := range []struct {
		name        string
		site        string
		wantNetwork string
	}{
		{"tcp only", tunnelSite + timeSection, "tcp"},
		{"tcp and udp", strings.Replace(tunnelSite,
			`secret_ref = "xray.uuid"`,
			`secret_ref = "xray.uuid"
tunnel_udp = true`, 1) + timeSection, "tcp,udp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := load(t, tc.site)
			secrets := config.NewSecrets(map[string]string{
				"xray.uuid":        "00000000-0000-4000-8000-000000000000",
				"uplink.ap-5g.key": "unused",
			})

			document, err := New(cfg, secrets, nil).renderXray()
			if err != nil {
				t.Fatalf("renderXray: %v", err)
			}

			var parsed struct {
				Inbounds []struct {
					Tag      string `json:"tag"`
					Listen   string `json:"listen"`
					Settings struct {
						Network        string `json:"network"`
						FollowRedirect bool   `json:"followRedirect"`
					} `json:"settings"`
					StreamSettings struct {
						Sockopt struct {
							TProxy string `json:"tproxy"`
						} `json:"sockopt"`
					} `json:"streamSettings"`
				} `json:"inbounds"`
			}
			if err := json.Unmarshal(document, &parsed); err != nil {
				t.Fatal(err)
			}

			found := false
			for _, inbound := range parsed.Inbounds {
				if inbound.Tag != "tproxy-in" {
					continue
				}
				found = true
				// The router address in both arms: UDP does not need a wider
				// bind, and a wider bind would expose the port to the uplink.
				if inbound.Listen != "192.168.50.1" {
					t.Errorf("tproxy-in listens on %q, want the router address",
						inbound.Listen)
				}
				if inbound.Settings.Network != tc.wantNetwork {
					t.Errorf("tproxy-in network = %q, want %q",
						inbound.Settings.Network, tc.wantNetwork)
				}
				// Both are what make the inbound transparent at all: without
				// followRedirect it forwards to a fixed address, and without
				// the sockopt the socket is not transparent to begin with.
				if !inbound.Settings.FollowRedirect {
					t.Error("tproxy-in must follow the original destination")
				}
				if inbound.StreamSettings.Sockopt.TProxy != "tproxy" {
					t.Errorf("tproxy-in sockopt.tproxy = %q, want tproxy",
						inbound.StreamSettings.Sockopt.TProxy)
				}
			}
			if !found {
				t.Fatal("no tproxy-in inbound was rendered")
			}
		})
	}
}
