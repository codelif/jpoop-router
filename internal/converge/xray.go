package converge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/codelif/pi-router/internal/config"
)

// xrayConfig mirrors the tunnel client's configuration document.
//
// Rendering it from the site configuration rather than keeping a hand-edited
// file means the transparent-proxy ports here and the nftables rules that feed
// them cannot drift apart — a mismatch that presents as "the internet is
// broken" with nothing obviously wrong in either file.
type xrayConfig struct {
	Log       xrayLog        `json:"log"`
	Inbounds  []xrayInbound  `json:"inbounds"`
	Outbounds []xrayOutbound `json:"outbounds"`
	Routing   xrayRouting    `json:"routing"`
}

type xrayLog struct {
	LogLevel string `json:"loglevel"`
}

type xrayInbound struct {
	Tag            string          `json:"tag"`
	Listen         string          `json:"listen"`
	Port           int             `json:"port"`
	Protocol       string          `json:"protocol"`
	Settings       any             `json:"settings"`
	StreamSettings *xrayStreamOpts `json:"streamSettings,omitempty"`
}

type xraySocksSettings struct {
	Auth string `json:"auth"`
	UDP  bool   `json:"udp"`
}

type xrayDokodemoSettings struct {
	Network        string `json:"network"`
	FollowRedirect bool   `json:"followRedirect,omitempty"`
	Address        string `json:"address,omitempty"`
	Port           int    `json:"port,omitempty"`
}

type xrayStreamOpts struct {
	Sockopt *xraySockopt `json:"sockopt,omitempty"`
}

type xraySockopt struct {
	TProxy string `json:"tproxy,omitempty"`
}

type xrayOutbound struct {
	Tag            string            `json:"tag"`
	Protocol       string            `json:"protocol"`
	Settings       any               `json:"settings,omitempty"`
	StreamSettings *xrayOutboundOpts `json:"streamSettings,omitempty"`
	Mux            *xrayMux          `json:"mux,omitempty"`
}

type xrayVLESSSettings struct {
	Vnext []xrayVnext `json:"vnext"`
}

type xrayVnext struct {
	Address string     `json:"address"`
	Port    int        `json:"port"`
	Users   []xrayUser `json:"users"`
}

type xrayUser struct {
	ID         string `json:"id"`
	Encryption string `json:"encryption"`
}

type xrayOutboundOpts struct {
	Network       string             `json:"network"`
	Security      string             `json:"security"`
	TLSSettings   *xrayTLSSettings   `json:"tlsSettings,omitempty"`
	XHTTPSettings *xrayXHTTPSettings `json:"xhttpSettings,omitempty"`
}

type xrayTLSSettings struct {
	ServerName    string   `json:"serverName"`
	AllowInsecure bool     `json:"allowInsecure"`
	ALPN          []string `json:"alpn,omitempty"`
}

type xrayXHTTPSettings struct {
	Path string `json:"path"`
	Host string `json:"host"`
	Mode string `json:"mode"`
}

type xrayMux struct {
	Enabled bool `json:"enabled"`
}

type xrayRouting struct {
	DomainStrategy string     `json:"domainStrategy"`
	Rules          []xrayRule `json:"rules"`
}

type xrayRule struct {
	Type        string   `json:"type"`
	InboundTag  []string `json:"inboundTag"`
	OutboundTag string   `json:"outboundTag"`
}

// renderXray builds the tunnel configuration document.
func (c *Converger) renderXray() ([]byte, error) {
	x := c.cfg.Egress.Xray

	uuid, err := c.secrets.Get(x.SecretRef)
	if err != nil {
		return nil, err
	}

	socksHost, socksPort, err := splitHostPort(x.SOCKSAddr)
	if err != nil {
		return nil, err
	}

	router := c.cfg.Downstream.Address().String()

	// The transparent inbound carries whatever the ruleset sends it, and the
	// ruleset only sends UDP when the site asked for it. Deriving both from
	// one setting is what stops the two from disagreeing — an inbound that
	// refuses UDP behind a chain that tproxies it is a black hole with no
	// error anywhere.
	tproxyNetwork := "tcp"
	if x.TunnelUDP {
		tproxyNetwork = "tcp,udp"
	}

	document := xrayConfig{
		Log: xrayLog{LogLevel: "warning"},
		Inbounds: []xrayInbound{
			{
				// Loopback only: this inbound exists for the health check to
				// test the tunnel end to end, and must not be reachable from
				// the LAN as an open proxy.
				Tag:      "socks-in",
				Listen:   socksHost,
				Port:     socksPort,
				Protocol: "socks",
				Settings: xraySocksSettings{Auth: "noauth", UDP: true},
			},
			{
				Tag: "tproxy-in",
				// The router's own address, not a wildcard — for UDP as much
				// as for TCP. nft looks the receiving socket up on the address
				// named in the `tproxy ip to` statement, which is this one, so
				// an address-bound socket is found for both protocols. Binding
				// wider would put the proxy port on the uplink, where the
				// campus segment could reach it, and buy nothing: UDP was
				// measured arriving on this bind.
				Listen:   router,
				Port:     x.TProxyPort,
				Protocol: "dokodemo-door",
				Settings: xrayDokodemoSettings{
					Network:        tproxyNetwork,
					FollowRedirect: true,
				},
				StreamSettings: &xrayStreamOpts{
					Sockopt: &xraySockopt{TProxy: "tproxy"},
				},
				// No sniffing. It was here to recover the destination name
				// for routing decisions, and this configuration makes none:
				// the single routing rule below matches on inboundTag alone
				// and sends everything to the tunnel, so a sniffed name has
				// nowhere to be consulted. What it did cost was reading the
				// first payload of every connection before dialling.
				//
				// A configuration that grows per-destination routing rules
				// will need it back, and will need `routeOnly` with it —
				// without that, the sniffed name replaces the original
				// destination address rather than merely informing the
				// choice.
			},
			{
				Tag:      "dns-in",
				Listen:   router,
				Port:     x.DNSPort,
				Protocol: "dokodemo-door",
				Settings: xrayDokodemoSettings{
					Network: "tcp,udp",
					Address: x.UpstreamDNS,
					Port:    53,
				},
			},
		},
		Outbounds: []xrayOutbound{
			{
				Tag:      "tunnel",
				Protocol: "vless",
				Settings: xrayVLESSSettings{
					Vnext: []xrayVnext{{
						Address: x.Server,
						Port:    x.ServerPort,
						Users:   []xrayUser{{ID: uuid, Encryption: "none"}},
					}},
				},
				StreamSettings: &xrayOutboundOpts{
					Network:  "xhttp",
					Security: "tls",
					TLSSettings: &xrayTLSSettings{
						ServerName: x.ServerName,
						// Never true. A tunnel that does not verify its
						// server's certificate provides no protection against
						// exactly the network it exists to defend against.
						AllowInsecure: false,
						ALPN:          []string{"h2"},
					},
					XHTTPSettings: &xrayXHTTPSettings{
						Path: orDefault(x.Path, "/"),
						Host: x.ServerName,
						Mode: "stream-one",
					},
				},
				Mux: &xrayMux{Enabled: false},
			},
			{Tag: "direct", Protocol: "freedom"},
			{Tag: "block", Protocol: "blackhole"},
		},
		Routing: xrayRouting{
			DomainStrategy: "AsIs",
			Rules: []xrayRule{{
				Type:        "field",
				InboundTag:  []string{"socks-in", "tproxy-in", "dns-in"},
				OutboundTag: "tunnel",
			}},
		},
	}

	// NTP, when the network blocks it and the tunnel is the way out.
	//
	// A dokodemo-door with a fixed destination rather than the transparent
	// inbound: the time client is on this machine, so its packets never reach
	// the prerouting hook where interception happens. Each server gets its own
	// loopback port because a fixed-destination inbound forwards to exactly
	// one address, and NTP is meaningfully better with more than one source.
	if c.cfg.Time.Mode == config.TimeTunnelled {
		for i, server := range c.cfg.Time.Servers {
			document.Inbounds = append(document.Inbounds, xrayInbound{
				Tag:      fmt.Sprintf("ntp-in-%d", i),
				Listen:   "127.0.0.1",
				Port:     c.cfg.Time.ListenBase + i,
				Protocol: "dokodemo-door",
				Settings: xrayDokodemoSettings{
					Network: "udp",
					Address: server,
					Port:    123,
				},
			})
			document.Routing.Rules[0].InboundTag = append(
				document.Routing.Rules[0].InboundTag,
				fmt.Sprintf("ntp-in-%d", i))
		}
	}

	return json.MarshalIndent(document, "", "  ")
}

// convergeXray writes the tunnel configuration when it differs.
func (c *Converger) convergeXray(ctx context.Context, plan *Plan) error {
	if c.cfg.Egress.Mode != config.EgressXray {
		plan.add(Change{Resource: "xray/config", Action: ActionNoop})
		return nil
	}

	rendered, err := c.renderXray()
	if err != nil {
		return err
	}
	rendered = append(rendered, '\n')

	path := c.cfg.Egress.Xray.ConfigPath
	existing, readErr := os.ReadFile(path)

	if readErr == nil && sha256.Sum256(existing) == sha256.Sum256(rendered) {
		plan.add(Change{Resource: "xray/config", Action: ActionNoop})
		return nil
	}

	action := ActionUpdate
	detail := "tunnel configuration differs from the rendered one"
	if readErr != nil {
		action = ActionCreate
		detail = "write the tunnel configuration"
	}

	change := plan.add(Change{
		Resource: "xray/config",
		Action:   action,
		// The digest, never the content: this document contains the tunnel's
		// identifier.
		Detail: fmt.Sprintf("%s (sha256 %s)", detail,
			hex.EncodeToString(sha256Sum(rendered))[:12]),
	})
	if c.DryRun {
		return nil
	}

	if err := writeFileAtomic(path, rendered, 0o640); err != nil {
		change.Err = err
		return nil
	}

	// A rendered configuration the tunnel has not read is not a converged
	// system, it is a system that will change behaviour at the next
	// unrelated restart. Restarting here costs a few seconds of client
	// connections; the health supervisor reinstalls interception on its next
	// cycle.
	if unit := c.cfg.Egress.Xray.Unit; unit != "" {
		if _, err := c.runner.Run(ctx, "systemctl", "", "restart", unit); err != nil {
			change.Err = err
			return nil
		}
	}
	change.Applied = true
	return nil
}

func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// writeFileAtomic replaces a file without ever leaving it partially written.
//
// Ownership of an existing file is carried over. Writing through a temporary
// file and renaming creates a new inode, which is owned by whoever wrote it —
// root — so replacing a file that a non-root service reads silently takes it
// away from that service. Here that meant the tunnel's own configuration
// became unreadable to the unprivileged account the tunnel runs as, and the
// tunnel then failed to start with a permission error on a file the operator
// can see is perfectly valid.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}

	// Read the current ownership before replacing it. A missing file simply
	// means there is nothing to preserve.
	uid, gid := -1, -1
	if info, err := os.Stat(path); err == nil {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(stat.Uid), int(stat.Gid)
		}
	}

	temp, err := os.CreateTemp(directory, ".converge-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)

	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	if uid >= 0 || gid >= 0 {
		if err := os.Chown(name, uid, gid); err != nil {
			return fmt.Errorf("converge: preserving ownership of %s: %w", path, err)
		}
	}
	return os.Rename(name, path)
}

func splitHostPort(address string) (string, int, error) {
	for i := len(address) - 1; i >= 0; i-- {
		if address[i] == ':' {
			port := 0
			if _, err := fmt.Sscanf(address[i+1:], "%d", &port); err != nil {
				return "", 0, fmt.Errorf("converge: %q has no port", address)
			}
			return address[:i], port, nil
		}
	}
	return "", 0, fmt.Errorf("converge: %q is not host:port", address)
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// readFileIfExists returns nil content and no error when the file is absent,
// so callers can tell "not there yet" from "could not be read".
func readFileIfExists(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
