// Package config loads and validates the router's site configuration.
//
// Everything site-specific — which access points to associate with, which
// captive portal dialect to speak, which subnet to serve — lives here rather
// than in code, so that deploying to a different campus is a configuration
// change. Secrets are referenced by name and resolved from a separate
// root-only file so the site configuration itself stays safe to read.
package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Version is the site configuration schema version understood by this build.
const Version = 1

// Config is the fully validated site configuration.
type Config struct {
	Version    int              `toml:"version"`
	Router     RouterConfig     `toml:"router"`
	Downstream DownstreamConfig `toml:"downstream"`
	Uplink     UplinkConfig     `toml:"uplink"`
	Captive    CaptiveConfig    `toml:"captive"`
	Limits     LimitsConfig     `toml:"limits"`
	Egress     EgressConfig     `toml:"egress"`
	Remote     RemoteConfig     `toml:"remote"`
	Web        WebConfig        `toml:"web"`
	Fileserver FileserverConfig `toml:"fileserver"`
	Firmware   FirmwareConfig   `toml:"firmware"`
	Time       TimeConfig       `toml:"time"`
	Tuning     TuningConfig     `toml:"tuning"`
	Shaping    ShapingConfig    `toml:"shaping"`
	Paths      PathConfig       `toml:"paths"`
}

// RouterConfig carries identity used for display and TLS naming.
type RouterConfig struct {
	Hostname string `toml:"hostname"`
	Site     string `toml:"site"`
}

// DownstreamConfig describes the LAN the router serves.
type DownstreamConfig struct {
	Interface string `toml:"interface"`
	CIDR      string `toml:"cidr"`
	LeaseFile string `toml:"lease_file"`

	// Profile is the NetworkManager connection name to converge.
	Profile string `toml:"profile"`

	prefix netip.Prefix
}

// Prefix is the parsed downstream network. Valid only after Load.
func (d DownstreamConfig) Prefix() netip.Prefix { return d.prefix }

// Address is the router's own downstream address.
func (d DownstreamConfig) Address() netip.Addr { return d.prefix.Addr() }

// RelayTarget is the address the reverse forward delivers to.
//
// It is derived rather than configured because the relay host's connector
// verifies the console's certificate, and that certificate is issued for the
// router's LAN address. Deriving both from one place is what stops the
// certificate and the forward from disagreeing — a mismatch that surfaces as
// a TLS error on the relay host with nothing wrong on the router at all.
//
// Valid only after Load.
func (c *Config) RelayTarget() string {
	if c.Remote.Relay.Target != "" {
		return c.Remote.Relay.Target
	}
	_, port, err := net.SplitHostPort(c.Web.Listen)
	if err != nil {
		return ""
	}
	if !c.Downstream.prefix.IsValid() {
		return ""
	}
	return net.JoinHostPort(c.Downstream.Address().String(), port)
}

// UplinkConfig describes the WAN side: a wireless interface and an ordered
// set of candidate access points.
type UplinkConfig struct {
	Interface string          `toml:"interface"`
	Profiles  []UplinkProfile `toml:"profile"`

	// ScanInterval bounds how often the UI may trigger a site survey.
	ScanInterval Duration `toml:"scan_interval"`
}

// Security enumerates the wireless authentication schemes we can converge.
type Security string

// Supported wireless security modes.
const (
	SecurityNone   Security = "none"
	SecurityWEP    Security = "wep"
	SecurityWPAPSK Security = "wpa-psk"
	SecurityWPAEAP Security = "wpa-eap"
)

// UplinkProfile is one candidate upstream access point.
type UplinkProfile struct {
	Name string `toml:"name"`
	SSID string `toml:"ssid"`
	// BSSID optionally pins the profile to a single radio. Campus
	// deployments frequently publish one SSID from many APs on different
	// bands, and only some of them are worth associating with.
	BSSID string `toml:"bssid"`
	// Band optionally restricts the profile to "a" (5 GHz) or "bg" (2.4 GHz).
	Band string `toml:"band"`
	// Priority maps to NetworkManager's autoconnect-priority; higher wins.
	Priority  int      `toml:"priority"`
	Security  Security `toml:"security"`
	SecretRef string   `toml:"secret_ref"`
	Hidden    bool     `toml:"hidden"`
	// nil leaves networkmanager's default, which on brcmfmac means power save
	// on and latency spikes every time the radio dozes
	Powersave *bool `toml:"powersave"`
}

// CaptiveConfig selects and tunes the captive portal driver.
type CaptiveConfig struct {
	Driver   string `toml:"driver"`
	Endpoint string `toml:"endpoint"`
	ProbeURL string `toml:"probe_url"`
	// ProbeAltURL is asked alongside ProbeURL, so one provider having a bad
	// moment is not read as the session being gone
	ProbeAltURL string `toml:"probe_alt_url"`

	ProbeInterval Duration `toml:"probe_interval"`
	ProbeTimeout  Duration `toml:"probe_timeout"`
	LoginTimeout  Duration `toml:"login_timeout"`

	// ProbeRounds and ProbeSpacing: how many failed rounds, how far apart,
	// before connectivity is declared lost. one dropped packet used to be
	// enough to tear down every client connection
	ProbeRounds  int      `toml:"probe_rounds"`
	ProbeSpacing Duration `toml:"probe_spacing"`

	// KeepaliveInterval is how often the portal is asked whether our session
	// is still live, the way its own login page does. 0 disables it
	KeepaliveInterval *Duration `toml:"keepalive_interval"`

	// RetryCooldown is how long a credential rejected for quota or bad
	// password is skipped before being tried again.
	RetryCooldown Duration `toml:"retry_cooldown"`
	// ErrorCooldown applies to transient network failures, which deserve a
	// much shorter penalty than a definitive rejection.
	ErrorCooldown Duration `toml:"error_cooldown"`

	// MaxBackoff caps the exponential backoff applied when every credential
	// fails, so a portal outage does not turn into a probe flood.
	MaxBackoff Duration `toml:"max_backoff"`
}

// Cooldowns resolves the retry policy from configuration.
//
// It exists because there are two callers — the loop that enforces the policy
// and the snapshot that displays it — and they used to carry a literal default
// each. A console counting down from one number while the router waited for
// another is the kind of disagreement nobody notices until it matters.
func (c CaptiveConfig) Cooldowns() (account, transient time.Duration) {
	return c.RetryCooldown.Or(5 * time.Minute), c.ErrorCooldown.Or(5 * time.Second)
}

// The allowances and hours a site gets without saying anything.
const (
	DefaultCredentialDaily     = 4e9
	DefaultClientDaily         = 15e9
	DefaultLowUsageDaily       = 1e9
	DefaultLowUsageWindowStart = 8 * 60
	DefaultLowUsageWindowEnd   = 17 * 60
)

// LimitsConfig caps what the router will spend in one local day.
//
// The two byte figures measure different things and are not meant to add up. A
// credential's spend is read off the uplink interface, so it includes the
// router's own traffic and any tunnel overhead; a device's spend comes from
// nftables counters keyed on its address. Presenting one as the sum of the
// others would be wrong in both directions.
type LimitsConfig struct {
	// CredentialDaily is what one captive account may carry before the router
	// stops using it. Per-account overrides live in the database.
	CredentialDaily *Size `toml:"credential_daily"`
	// ClientDaily is what one downstream device may move before it loses
	// forwarding for the rest of the day.
	ClientDaily *Size `toml:"client_daily"`

	// A low-usage day is one where the account's owner needs it themselves — a
	// lab, a class, an exam. Three periods, and they are not the same:
	//
	//   midnight .. start   LowUsageDaily, and tried last
	//   start .. end        not used at all, and signed out if it holds the
	//                       session — the gateway grants one session per
	//                       account, so a session this router is holding is a
	//                       session its owner cannot open
	//   end .. midnight     the ordinary allowance, ordinary position
	//
	// The middle period is the load-bearing one. Spending little is not the
	// same as staying out of the way: an account the router is signed in with
	// is one the person sitting in the lab cannot use at all.
	LowUsageDaily *Size `toml:"low_usage_daily"`
	// LowUsageWindowStart is when the router signs out and stops using the
	// account.
	LowUsageWindowStart DayTime `toml:"low_usage_window_start"`
	// LowUsageWindowEnd is when it becomes ordinary again for the rest of the
	// day. Whatever was spent before the window counts toward that allowance.
	LowUsageWindowEnd DayTime `toml:"low_usage_window_end"`
}

// The byte accessors below exist because these are the one group of settings
// where an absent key and a zero must mean different things. Everywhere else
// in this file zero means "not set, use the default"; here "0" is a site
// deliberately asking for no cap at all, and a pointer is the only honest way
// to tell the two apart. Reading through these keeps the nil out of every
// caller.

// Credential is the default per-account daily allowance, 0 when uncapped.
func (l LimitsConfig) Credential() int64 { return sizeOr(l.CredentialDaily, DefaultCredentialDaily) }

// Client is the default per-device daily allowance, 0 when uncapped.
func (l LimitsConfig) Client() int64 { return sizeOr(l.ClientDaily, DefaultClientDaily) }

// LowUsage is the allowance before a low-usage window opens, 0 when uncapped.
func (l LimitsConfig) LowUsage() int64 { return sizeOr(l.LowUsageDaily, DefaultLowUsageDaily) }

// WindowStart is when a low-usage window opens and the account is signed out,
// in minutes since local midnight.
func (l LimitsConfig) WindowStart() int {
	return l.LowUsageWindowStart.Or(DefaultLowUsageWindowStart)
}

// WindowEnd is when a low-usage window closes, in minutes since local midnight.
func (l LimitsConfig) WindowEnd() int { return l.LowUsageWindowEnd.Or(DefaultLowUsageWindowEnd) }

func sizeOr(size *Size, fallback int64) int64 {
	if size == nil {
		return fallback
	}
	return max(size.Bytes, 0)
}

// EgressMode selects how downstream traffic leaves the router.
type EgressMode string

// Supported egress modes.
const (
	// EgressXray transparently proxies downstream traffic through Xray,
	// failing open to native routing when the tunnel is unhealthy.
	EgressXray EgressMode = "xray"
	// EgressNative routes downstream traffic straight out the uplink.
	EgressNative EgressMode = "native"
)

// EgressConfig describes how traffic reaches the internet.
type EgressConfig struct {
	Mode EgressMode `toml:"mode"`
	// ExpectedIP is the public address the tunnel must present. A mismatch
	// means the tunnel is not carrying traffic, even if the process is up.
	ExpectedIP string     `toml:"expected_ip"`
	Xray       XrayConfig `toml:"xray"`
}

// XrayConfig parameterises the Xray client and the transparent-proxy rules.
type XrayConfig struct {
	Unit       string `toml:"unit"`
	ConfigPath string `toml:"config_path"`

	SOCKSAddr  string `toml:"socks_addr"`
	TProxyPort int    `toml:"tproxy_port"`
	DNSPort    int    `toml:"dns_port"`
	FWMark     int    `toml:"fwmark"`
	RouteTable int    `toml:"route_table"`

	Server     string `toml:"server"`
	ServerPort int    `toml:"server_port"`
	ServerName string `toml:"server_name"`
	Path       string `toml:"path"`
	SecretRef  string `toml:"secret_ref"`

	// UpstreamDNS is resolved through the tunnel for downstream clients, so
	// name resolution cannot leak to the campus resolver.
	UpstreamDNS string `toml:"upstream_dns"`

	// BlockQUIC rejects UDP/443 so browsers fall back to TCP.
	//
	// This was once a necessity: nothing carried client UDP, so QUIC had to be
	// refused or it would have gone nowhere. With TunnelUDP it is a choice.
	// Leaving it on costs every QUIC connection a fallback round trip; turning
	// it off means the tunnel carries QUIC too, and with multiplexing disabled
	// each connection is its own stream to the server — which a browser opens
	// many of.
	BlockQUIC bool `toml:"block_quic"`

	// TunnelUDP carries client UDP through the tunnel instead of refusing it.
	//
	// Refusing it was a workaround for a conclusion that turned out to be
	// wrong — that this kernel would not deliver tproxied UDP to a local
	// socket. It does, to a socket bound to the router's own address, with the
	// original destination intact. See internal/egress/nftables.go.
	//
	// The flag remains because nothing else can turn this off. The health
	// probe is TCP over the SOCKS inbound, so a UDP path that breaks is
	// invisible to it and will never fail the router open; clearing this is
	// the one rollback that does not need a new build.
	TunnelUDP bool `toml:"tunnel_udp"`

	// PingRelay is the ping helper as the tunnel's far end sees it, normally
	// its loopback. Empty leaves client pings to the campus, which drops them.
	// See internal/pingrelay.
	PingRelay string `toml:"ping_relay"`

	// FailureThreshold is how many consecutive failed egress checks are
	// tolerated before routing fails open to native.
	FailureThreshold int      `toml:"failure_threshold"`
	CheckInterval    Duration `toml:"check_interval"`
	CheckTimeout     Duration `toml:"check_timeout"`
	CheckURL         string   `toml:"check_url"`

	// Bypass lists destination prefixes that must never be tunnelled.
	Bypass []string `toml:"bypass"`
}

// TimeMode selects how the clock is disciplined.
type TimeMode string

// Supported time-synchronisation modes.
const (
	// TimeNone leaves the clock to whatever the distribution configured.
	TimeNone TimeMode = "none"
	// TimeDirect points the time client straight at the servers, for a
	// network that allows outbound NTP.
	TimeDirect TimeMode = "direct"
	// TimeTunnelled carries NTP through the egress tunnel, for a network that
	// blocks UDP/123 — which captive campus networks routinely do.
	TimeTunnelled TimeMode = "tunnelled"
)

// TimeConfig describes how the router keeps its clock.
//
// This matters more here than on an ordinary machine. A Raspberry Pi has no
// battery-backed clock, so every boot starts from whatever systemd last
// recorded and the time is wrong until something corrects it — and on this
// site nothing could, because the campus blocks NTP outright. A wrong clock
// silently misfiles traffic accounting, expires console sessions early or
// late, timestamps the event log wrongly, and eventually breaks TLS.
type TimeConfig struct {
	Mode TimeMode `toml:"mode"`

	// Servers are the upstream NTP servers. More than one is worth having:
	// NTP is designed to compare sources, and a single one cannot be checked
	// against anything.
	Servers []string `toml:"servers"`

	// ListenBase is the first loopback port offered to the time client in
	// tunnelled mode. Each server gets the next port up.
	ListenBase int `toml:"listen_base"`

	// Drop-in written for systemd-timesyncd.
	DropIn string `toml:"drop_in"`
	Unit   string `toml:"unit"`
}

// NTPAddress returns the loopback alias the time client aims at for server i.
//
// The indirection exists because systemd-timesyncd takes host names with no
// port — it treats "127.0.0.1:11123" as a name to resolve, and quietly syncs
// with nothing at all. Every server therefore gets its own address in 127/8 on
// the standard port, which a firewall rule redirects to the tunnel inbound
// that carries it. Binding those inbounds on port 123 directly would need
// CAP_NET_BIND_SERVICE for the tunnel process, which is a larger grant than a
// pair of redirect rules.
func (c *Config) NTPAddress(index int) string {
	// .1 is the loopback address itself, so aliases start at .2.
	return fmt.Sprintf("127.0.0.%d", 2+index)
}

// RemoteMode selects how the console is reached from outside the LAN.
type RemoteMode string

// Supported remote-access modes.
const (
	// RemoteNone exposes the console on the LAN only.
	RemoteNone RemoteMode = "none"
	// RemoteSSHRelay maintains a restricted reverse SSH forward to a relay
	// host, for networks that block the tunnel daemon's own port.
	RemoteSSHRelay RemoteMode = "ssh-relay"
	// RemoteCloudflared runs the tunnel connector directly on the router.
	RemoteCloudflared RemoteMode = "cloudflared"
)

// RemoteConfig describes off-LAN access to the console.
type RemoteConfig struct {
	Mode     RemoteMode  `toml:"mode"`
	Hostname string      `toml:"hostname"`
	Relay    RelayConfig `toml:"relay"`
}

// RelayConfig parameterises the reverse SSH relay.
type RelayConfig struct {
	Unit       string `toml:"unit"`
	Host       string `toml:"host"`
	User       string `toml:"user"`
	Port       int    `toml:"port"`
	RemotePort int    `toml:"remote_port"`
	Identity   string `toml:"identity"`
	KnownHosts string `toml:"known_hosts"`

	// Target is the address the relay forwards to, as host:port. It defaults
	// to the console's own listener on the LAN address, which is what the
	// relay host's connector expects to reach — and, more to the point, the
	// address the console's certificate is issued for. Overriding it is for
	// deployments that terminate TLS somewhere else.
	Target string `toml:"target"`

	// RunAs is the account the forward runs under. It holds the private key
	// and nothing else.
	RunAs string `toml:"run_as"`
}

// WebConfig configures the console listener.
type WebConfig struct {
	Listen      string   `toml:"listen"`
	Cert        string   `toml:"cert"`
	Key         string   `toml:"key"`
	SessionTTL  Duration `toml:"session_ttl"`
	IdleTimeout Duration `toml:"idle_timeout"`

	// TOTP requires a second factor at login. Worth enabling whenever the
	// console is reachable from the public internet.
	TOTP bool `toml:"totp"`

	// TrustedProxies lists addresses permitted to set forwarded-for headers.
	// Left empty, no forwarding header is honoured at all.
	TrustedProxies []string `toml:"trusted_proxies"`

	// CompressStream gzips the dashboard's event stream. On by default: the
	// stream is repetitive JSON and compresses several times over, which
	// matters on a metered uplink.
	//
	// A pointer so that "unset" is distinguishable from "off". The knob exists
	// because compressing a stream that carries DHCP-supplied hostnames beside
	// credential usernames is a BREACH-shaped risk; each frame is padded to a
	// random length to blunt the length oracle, but an operator who would
	// rather not reason about it at all can turn the whole thing off.
	CompressStream *bool `toml:"compress_stream"`

	// RateLimit bounds login attempts per source and globally.
	RateLimit RateLimitConfig `toml:"rate_limit"`
}

// RateLimitConfig bounds authentication attempts.
//
// Per-source limits alone are not enough when the console is reached through
// a relay: every remote request then shares one source address, so a per-IP
// lockout hands any attacker a denial of service against the operator. The
// global budget is therefore deliberately generous and degrades by delay
// rather than by refusal.
type RateLimitConfig struct {
	PerSourceBurst  int      `toml:"per_source_burst"`
	PerSourceWindow Duration `toml:"per_source_window"`
	GlobalBurst     int      `toml:"global_burst"`
	GlobalWindow    Duration `toml:"global_window"`
	MaxDelay        Duration `toml:"max_delay"`
}

// FirmwareConfig controls wireless firmware management.
type FirmwareConfig struct {
	// Manage enables the firmware override entirely. When false the router
	// uses whatever the distribution ships.
	Manage bool `toml:"manage"`
	// Dir is where the vendor firmware files are installed.
	Dir string `toml:"dir"`
	// ConfirmWindow is how long after a firmware reboot the uplink must come
	// back before the change is automatically reverted.
	ConfirmWindow Duration       `toml:"confirm_window"`
	Files         []FirmwareFile `toml:"file"`
}

// FirmwareFile is one firmware artefact placed under a dpkg diversion.
type FirmwareFile struct {
	// Target is the path the kernel loads.
	Target string `toml:"target"`
	// Source is the replacement, relative to the payload directory.
	Source string `toml:"source"`
	// SHA256 of the replacement, verified before anything is moved.
	SHA256 string `toml:"sha256"`
	// DivertSuffix names the distribution's displaced original.
	DivertSuffix string `toml:"divert_suffix"`
}

// TuningConfig holds the knobs that trade power and peak throughput for
// latency. They are configuration rather than compiled-in constants because
// the right answer depends on the site: a router on a battery, or one whose
// uplink is fast enough that queueing never happens, wants different values
// from one bridging a congested campus link.
//
// The defaults suit this program's reason for existing. A Raspberry Pi acting
// as a router is mains-powered and spends its cycles on tunnel crypto, so it
// should not be asked to guess whether it is busy; and its uplink loses frames
// for radio reasons, which loss-based congestion control reads as congestion
// and answers by halving a window that was never too large.
type TuningConfig struct {
	// CPUGovernor pins the scaling governor. Empty leaves whatever the
	// distribution chose.
	//
	// "ondemand" samples load on an interval and raises the clock only after
	// it has already seen demand, so the first packets of every burst are
	// processed slowly and the ramp itself costs milliseconds. On a router
	// that is idle between bursts by definition, that penalty applies to
	// almost every packet that matters.
	CPUGovernor string `toml:"cpu_governor"`

	// Congestion is the TCP congestion-control algorithm. Empty leaves the
	// distribution's choice.
	Congestion string `toml:"congestion"`

	// DNSCache turns the resolver NetworkManager already runs for the LAN
	// into a real cache, forwarding through the tunnel.
	DNSCache bool `toml:"dns_cache"`
	// DNSCacheSize is how many names it remembers. dnsmasq's own default is
	// 150, which on a LAN of browsers evicts faster than pages load.
	DNSCacheSize int `toml:"dns_cache_size"`
	// DNSMinTTL floors the lifetime of a cached answer. Content-delivery
	// networks publish TTLs of a few seconds to steer load; honouring those
	// literally, when every miss costs a round trip through a tunnel, buys
	// their load balancing at our latency's expense.
	DNSMinTTL Duration `toml:"dns_min_ttl"`

	// DNSFallback are resolvers tried only when the tunnel's resolver does
	// not answer, which is what fail-open means for name resolution.
	//
	// Without this the cache has exactly one upstream, and stopping the
	// tunnel — which every fail-open path does — leaves clients able to route
	// but unable to resolve, which is indistinguishable from no internet at
	// all. Lookups that reach these are in the clear; that is the same trade
	// native mode already makes for every other packet, and it is only made
	// once the private path has already failed.
	DNSFallback []string `toml:"dns_fallback"`

	// QuietServices are masked. Intended for daemons that cost airtime or
	// wake the radio without serving the router's purpose.
	QuietServices []string `toml:"quiet_services"`

	// JournalMax keeps the journal across reboots, capped at this size. nil
	// leaves the distribution's volatile journal, which forgets every boot.
	JournalMax  *Size  `toml:"journal_max"`
	JournalPath string `toml:"journal_path"`

	// SysctlPath and GovernorUnit are where the rendered artefacts go.
	SysctlPath   string `toml:"sysctl_path"`
	GovernorUnit string `toml:"governor_unit"`
	// DNSCachePath is the dnsmasq fragment NetworkManager's resolver reads.
	DNSCachePath string `toml:"dns_cache_path"`
}

// PathConfig locates mutable state. Defaults suit a package install.
type PathConfig struct {
	StateDir   string `toml:"state_dir"`
	BackupDir  string `toml:"backup_dir"`
	RuntimeDir string `toml:"runtime_dir"`
	Database   string `toml:"database"`
	Socket     string `toml:"socket"`
	SecretKey  string `toml:"secret_key"`
	Secrets    string `toml:"secrets"`
	// AuthFile holds the administrator password verifier. Root-only: the
	// console asks the daemon to verify a password rather than reading it.
	AuthFile string `toml:"auth_file"`
}

// Duration wraps time.Duration with TOML string decoding, so the file can say
// "30s" instead of a nanosecond count.
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.Duration.String()), nil
}

// Or returns the duration, or fallback when unset.
func (d Duration) Or(fallback time.Duration) time.Duration {
	if d.Duration <= 0 {
		return fallback
	}
	return d.Duration
}

// DayTime is a time of day, written "17:00", held as minutes since local
// midnight.
//
// A Duration would have read as "17h", which invites the question "seventeen
// hours after what" — and the answer, local midnight, is exactly the thing a
// daily allowance resets on.
type DayTime struct{ Minutes int }

var dayTimePattern = regexp.MustCompile(`^([0-9]{1,2}):([0-9]{2})$`)

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *DayTime) UnmarshalText(text []byte) error {
	raw := strings.TrimSpace(string(text))
	if raw == "" {
		d.Minutes = 0
		return nil
	}
	match := dayTimePattern.FindStringSubmatch(raw)
	if match == nil {
		return fmt.Errorf("%q is not a time of day like \"17:00\"", raw)
	}
	hours, _ := strconv.Atoi(match[1])
	minutes, _ := strconv.Atoi(match[2])
	if hours > 24 || minutes > 59 || (hours == 24 && minutes > 0) {
		return fmt.Errorf("%q is not a time of day like \"17:00\"", raw)
	}
	d.Minutes = hours*60 + minutes
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d DayTime) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%02d:%02d", d.Minutes/60, d.Minutes%60), nil
}

// Or returns the time of day, or fallback when unset.
func (d DayTime) Or(fallback int) int {
	if d.Minutes <= 0 {
		return fallback
	}
	return d.Minutes
}

// Load reads, defaults, and validates the configuration at path.
func Load(path string) (*Config, error) {
	var cfg Config
	meta, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, key := range undecoded {
			keys = append(keys, key.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &cfg, nil
}

// Parse loads configuration from raw TOML. Used by tests and by the
// converge dry-run, which validates a candidate before writing it.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Version == 0 {
		c.Version = Version
	}
	if c.Router.Hostname == "" {
		if name, err := os.Hostname(); err == nil {
			c.Router.Hostname = name
		}
	}

	setDefault(&c.Downstream.Interface, "eth0")
	setDefault(&c.Downstream.Profile, "downstream")
	if c.Downstream.LeaseFile == "" && c.Downstream.Interface != "" {
		c.Downstream.LeaseFile = filepath.Join(
			"/var/lib/NetworkManager",
			"dnsmasq-"+c.Downstream.Interface+".leases",
		)
	}

	setDefault(&c.Uplink.Interface, "wlan0")
	for i := range c.Uplink.Profiles {
		if c.Uplink.Profiles[i].Security == "" {
			c.Uplink.Profiles[i].Security = SecurityNone
		}
	}

	setDefault(&c.Captive.Driver, "none")
	setDefault(&c.Captive.ProbeURL, "http://connectivitycheck.gstatic.com/generate_204")
	setDefault(&c.Captive.ProbeAltURL, "http://cp.cloudflare.com/generate_204")
	if c.Captive.ProbeRounds <= 0 {
		c.Captive.ProbeRounds = 3
	}
	setDefaultDuration(&c.Captive.ProbeSpacing, 2*time.Second)
	if c.Captive.KeepaliveInterval == nil {
		c.Captive.KeepaliveInterval = &Duration{180 * time.Second}
	}

	setDefault((*string)(&c.Egress.Mode), string(EgressXray))
	x := &c.Egress.Xray
	setDefault(&x.Unit, "xray.service")
	setDefault(&x.ConfigPath, "/etc/xray/config.json")
	setDefault(&x.SOCKSAddr, "127.0.0.1:10808")
	setDefault(&x.CheckURL, "https://api.ipify.org")
	setDefault(&x.UpstreamDNS, "1.1.1.1")
	setDefaultInt(&x.TProxyPort, 12345)
	setDefaultInt(&x.DNSPort, 1053)
	setDefaultInt(&x.FWMark, 1)
	setDefaultInt(&x.RouteTable, 100)
	setDefaultInt(&x.ServerPort, 443)
	setDefaultInt(&x.FailureThreshold, 2)
	if x.ServerName == "" {
		x.ServerName = x.Server
	}
	if len(x.Bypass) == 0 {
		x.Bypass = DefaultBypass()
	}

	setDefault((*string)(&c.Remote.Mode), string(RemoteNone))
	setDefault(&c.Remote.Relay.Unit, "pi-router-relay.service")
	setDefaultInt(&c.Remote.Relay.Port, 22)
	setDefaultInt(&c.Remote.Relay.RemotePort, 24443)
	setDefault(&c.Remote.Relay.RunAs, "pi-router-relay")
	setDefault(&c.Remote.Relay.Identity, "/etc/pi-router/relay_ed25519")
	setDefault(&c.Remote.Relay.KnownHosts, "/etc/pi-router/relay_known_hosts")

	setDefault(&c.Web.Cert, "/etc/pi-router/tls.crt")
	setDefault(&c.Web.Key, "/etc/pi-router/tls.key")
	if c.Web.CompressStream == nil {
		on := true
		c.Web.CompressStream = &on
	}
	rl := &c.Web.RateLimit
	setDefaultInt(&rl.PerSourceBurst, 5)
	setDefaultInt(&rl.GlobalBurst, 60)

	c.applyFileserverDefaults()
	c.applyShapingDefaults()

	setDefault((*string)(&c.Time.Mode), string(TimeNone))
	setDefaultInt(&c.Time.ListenBase, 11123)
	setDefault(&c.Time.Unit, "systemd-timesyncd.service")
	setDefault(&c.Time.DropIn,
		"/etc/systemd/timesyncd.conf.d/10-pi-router.conf")
	if len(c.Time.Servers) == 0 && c.Time.Mode != TimeNone {
		c.Time.Servers = []string{"time.cloudflare.com", "time.google.com"}
	}

	// Every tuning knob is opt-in, like firmware.manage and web.totp: an
	// upgrade must not silently change how an existing router resolves names
	// or clocks its CPU. The paths below are only where the artefacts land
	// once a site has asked for them.
	setDefaultInt(&c.Tuning.DNSCacheSize, 10000)
	setDefault(&c.Tuning.SysctlPath, "/etc/sysctl.d/60-pi-router.conf")
	setDefault(&c.Tuning.GovernorUnit, "pi-router-tuning.service")
	setDefault(&c.Tuning.JournalPath, "/etc/systemd/journald.conf.d/60-pi-router.conf")
	setDefault(&c.Tuning.DNSCachePath,
		"/etc/NetworkManager/dnsmasq-shared.d/pi-router-cache.conf")

	setDefault(&c.Paths.StateDir, "/var/lib/pi-router")
	setDefault(&c.Paths.BackupDir, "/var/backups/pi-router")
	setDefault(&c.Paths.RuntimeDir, "/run/pi-router")
	setDefault(&c.Paths.SecretKey, "/etc/pi-router/secret.key")
	setDefault(&c.Paths.Secrets, "/etc/pi-router/secrets.toml")
	if c.Paths.AuthFile == "" {
		c.Paths.AuthFile = filepath.Join(
			filepath.Dir(c.Paths.SecretKey), "admin-auth.json")
	}
	if c.Paths.Database == "" {
		c.Paths.Database = filepath.Join(c.Paths.StateDir, "router.db")
	}
	if c.Paths.Socket == "" {
		c.Paths.Socket = filepath.Join(c.Paths.RuntimeDir, "control.sock")
	}

	setDefault(&c.Firmware.Dir, "/usr/lib/firmware")
}

// DefaultBypass returns the destination prefixes that must never be tunnelled:
// this host's own networks plus every special-use range. Sending these through
// a proxy breaks the LAN and, in the case of the uplink's own subnet, the
// tunnel's path to its server.
func DefaultBypass() []string {
	return []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	}
}

func setDefault(field *string, value string) {
	if *field == "" {
		*field = value
	}
}

func setDefaultInt(field *int, value int) {
	if *field == 0 {
		*field = value
	}
}

var (
	profileNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	secretRefPattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,126}$`)
)

// Validate reports every problem it can find rather than only the first, so a
// bad configuration takes one round trip to fix instead of five.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if c.Version != Version {
		add("version %d is not supported by this build (want %d)", c.Version, Version)
	}

	if c.Downstream.Interface == "" {
		add("downstream.interface is required")
	}
	prefix, err := netip.ParsePrefix(c.Downstream.CIDR)
	switch {
	case c.Downstream.CIDR == "":
		add("downstream.cidr is required")
	case err != nil:
		add("downstream.cidr %q is not a CIDR: %v", c.Downstream.CIDR, err)
	case !prefix.Addr().Is4():
		add("downstream.cidr must be IPv4")
	case prefix.Addr() == prefix.Masked().Addr():
		add("downstream.cidr %q must be the router's own address, not the network address", c.Downstream.CIDR)
	default:
		c.Downstream.prefix = prefix
	}

	if c.Uplink.Interface == "" {
		add("uplink.interface is required")
	}
	if len(c.Uplink.Profiles) == 0 {
		add("at least one uplink.profile is required")
	}
	seenNames := map[string]bool{}
	for i, profile := range c.Uplink.Profiles {
		where := fmt.Sprintf("uplink.profile[%d]", i)
		switch {
		case profile.Name == "":
			add("%s.name is required", where)
		case !profileNamePattern.MatchString(profile.Name):
			add("%s.name %q must be alphanumeric with . _ -", where, profile.Name)
		case seenNames[profile.Name]:
			add("%s.name %q is duplicated", where, profile.Name)
		default:
			seenNames[profile.Name] = true
		}
		if profile.SSID == "" {
			add("%s.ssid is required", where)
		} else if len(profile.SSID) > 32 {
			add("%s.ssid exceeds 32 bytes", where)
		}
		if profile.BSSID != "" {
			if _, err := net.ParseMAC(profile.BSSID); err != nil {
				add("%s.bssid %q is not a MAC address", where, profile.BSSID)
			}
		}
		switch profile.Band {
		case "", "a", "bg":
		default:
			add("%s.band %q must be empty, \"a\", or \"bg\"", where, profile.Band)
		}
		switch profile.Security {
		case SecurityNone:
		case SecurityWEP, SecurityWPAPSK, SecurityWPAEAP:
			if profile.SecretRef == "" {
				add("%s.secret_ref is required for security %q", where, profile.Security)
			}
		default:
			add("%s.security %q is not supported", where, profile.Security)
		}
		if profile.SecretRef != "" && !secretRefPattern.MatchString(profile.SecretRef) {
			add("%s.secret_ref %q is not a valid secret name", where, profile.SecretRef)
		}
	}

	switch c.Captive.Driver {
	case "none":
	case "sophos":
		if c.Captive.Endpoint == "" {
			add("captive.endpoint is required for driver %q", c.Captive.Driver)
		}
	default:
		add("captive.driver %q is not supported", c.Captive.Driver)
	}
	if c.Captive.Endpoint != "" {
		if err := validateHTTPURL(c.Captive.Endpoint); err != nil {
			add("captive.endpoint: %v", err)
		}
	}
	if c.Captive.ProbeURL != "" {
		if err := validateHTTPURL(c.Captive.ProbeURL); err != nil {
			add("captive.probe_url: %v", err)
		}
	}
	if c.Captive.ProbeAltURL != "" {
		if err := validateHTTPURL(c.Captive.ProbeAltURL); err != nil {
			add("captive.probe_alt_url: %v", err)
		}
	}

	switch c.Egress.Mode {
	case EgressNative:
	case EgressXray:
		x := c.Egress.Xray
		if x.Server == "" {
			add("egress.xray.server is required")
		}
		if x.SecretRef == "" {
			add("egress.xray.secret_ref is required")
		} else if !secretRefPattern.MatchString(x.SecretRef) {
			add("egress.xray.secret_ref %q is not a valid secret name", x.SecretRef)
		}
		for _, check := range []struct {
			name  string
			value int
		}{
			{"tproxy_port", x.TProxyPort},
			{"dns_port", x.DNSPort},
			{"server_port", x.ServerPort},
		} {
			if check.value < 1 || check.value > 65535 {
				add("egress.xray.%s %d is out of range", check.name, check.value)
			}
		}
		if x.RouteTable < 1 || x.RouteTable > 252 {
			add("egress.xray.route_table %d is out of range (1-252)", x.RouteTable)
		}
		if x.FWMark <= 0 {
			add("egress.xray.fwmark must be positive")
		}
		if _, _, err := net.SplitHostPort(x.SOCKSAddr); err != nil {
			add("egress.xray.socks_addr %q is not host:port", x.SOCKSAddr)
		}
		if x.PingRelay != "" {
			if _, _, err := net.SplitHostPort(x.PingRelay); err != nil {
				add("egress.xray.ping_relay %q is not host:port", x.PingRelay)
			}
		}
		if net.ParseIP(x.UpstreamDNS) == nil {
			add("egress.xray.upstream_dns %q is not an IP address", x.UpstreamDNS)
		}
		for i, entry := range x.Bypass {
			if _, err := netip.ParsePrefix(entry); err != nil {
				add("egress.xray.bypass[%d] %q is not a CIDR", i, entry)
			}
		}
	default:
		add("egress.mode %q is not supported", c.Egress.Mode)
	}
	if c.Egress.ExpectedIP != "" && net.ParseIP(c.Egress.ExpectedIP) == nil {
		add("egress.expected_ip %q is not an IP address", c.Egress.ExpectedIP)
	}
	if c.Egress.Mode == EgressXray && c.Egress.ExpectedIP == "" {
		// Without a known-good egress address the health check cannot tell a
		// working tunnel from one that silently fell back to direct routing.
		add("egress.expected_ip is required when egress.mode is %q", EgressXray)
	}

	switch c.Remote.Mode {
	case RemoteNone, RemoteCloudflared:
	case RemoteSSHRelay:
		relay := c.Remote.Relay
		if relay.Host == "" {
			add("remote.relay.host is required for mode %q", c.Remote.Mode)
		}
		if relay.User == "" {
			add("remote.relay.user is required for mode %q", c.Remote.Mode)
		}
		if relay.RemotePort < 1 || relay.RemotePort > 65535 {
			add("remote.relay.remote_port %d is out of range", relay.RemotePort)
		}
		if relay.RunAs == "" {
			add("remote.relay.run_as is required for mode %q", c.Remote.Mode)
		}
		if relay.Identity == "" {
			add("remote.relay.identity is required for mode %q", c.Remote.Mode)
		}
		if relay.KnownHosts == "" {
			// Without a known-hosts file the forward either trusts whatever
			// answers on that address or refuses to connect at all. Both are
			// worse than saying so here.
			add("remote.relay.known_hosts is required for mode %q", c.Remote.Mode)
		}
		if relay.Target != "" {
			if _, _, err := net.SplitHostPort(relay.Target); err != nil {
				add("remote.relay.target %q is not host:port", relay.Target)
			}
		}
	default:
		add("remote.mode %q is not supported", c.Remote.Mode)
	}

	switch c.Time.Mode {
	case TimeNone:
	case TimeDirect, TimeTunnelled:
		if len(c.Time.Servers) == 0 {
			add("time.servers is required for mode %q", c.Time.Mode)
		}
		if c.Time.Mode == TimeTunnelled {
			if c.Egress.Mode != EgressXray {
				// The inbounds that carry NTP live in the tunnel's own
				// configuration, so there is nowhere to put them otherwise.
				add("time.mode %q requires egress.mode = %q",
					c.Time.Mode, EgressXray)
			}
			last := c.Time.ListenBase + len(c.Time.Servers) - 1
			if c.Time.ListenBase < 1 || last > 65535 {
				add("time.listen_base %d does not leave room for %d servers",
					c.Time.ListenBase, len(c.Time.Servers))
			}
			// Each server needs its own address in 127/8, starting at .2.
			if len(c.Time.Servers) > 253 {
				add("time.servers has %d entries; at most 253 fit in 127.0.0.0/8",
					len(c.Time.Servers))
			}
		}
	default:
		add("time.mode %q is not supported", c.Time.Mode)
	}

	if c.Web.Listen == "" {
		add("web.listen is required")
	} else if _, _, err := net.SplitHostPort(c.Web.Listen); err != nil {
		add("web.listen %q is not host:port", c.Web.Listen)
	}
	for i, entry := range c.Web.TrustedProxies {
		if _, err := netip.ParsePrefix(entry); err != nil {
			if _, addrErr := netip.ParseAddr(entry); addrErr != nil {
				add("web.trusted_proxies[%d] %q is not an address or CIDR", i, entry)
			}
		}
	}

	if c.Firmware.Manage {
		if len(c.Firmware.Files) == 0 {
			add("firmware.manage is true but no firmware.file entries are defined")
		}
		for i, file := range c.Firmware.Files {
			where := fmt.Sprintf("firmware.file[%d]", i)
			if !filepath.IsAbs(file.Target) {
				add("%s.target %q must be absolute", where, file.Target)
			}
			if file.Source == "" {
				add("%s.source is required", where)
			}
			if len(file.SHA256) != 64 {
				add("%s.sha256 must be a 64-character hex digest", where)
			}
			if file.DivertSuffix == "" {
				add("%s.divert_suffix is required", where)
			}
		}
	}

	switch c.Tuning.CPUGovernor {
	case "", "performance", "powersave", "ondemand", "conservative",
		"schedutil", "userspace":
	default:
		add("tuning.cpu_governor %q is not a governor Linux offers",
			c.Tuning.CPUGovernor)
	}
	if c.Tuning.DNSCache {
		// The cache forwards to the tunnel's own resolver inbound, so without
		// the tunnel there is nowhere for a miss to go that would not leak
		// the lookup to the network this router exists to hide it from.
		if c.Egress.Mode != EgressXray {
			add("tuning.dns_cache requires egress.mode = %q", EgressXray)
		}
		if c.Tuning.DNSCacheSize < 1 {
			add("tuning.dns_cache_size must be positive")
		}
	}
	for i, server := range c.Tuning.DNSFallback {
		if _, err := netip.ParseAddr(server); err != nil {
			add("tuning.dns_fallback[%d] %q is not an address", i, server)
		}
	}
	for i, unit := range c.Tuning.QuietServices {
		if !strings.HasSuffix(unit, ".service") {
			add("tuning.quiet_services[%d] %q must name a .service unit", i, unit)
		}
	}

	for name, path := range map[string]string{
		"paths.state_dir":   c.Paths.StateDir,
		"paths.runtime_dir": c.Paths.RuntimeDir,
		"paths.database":    c.Paths.Database,
		"paths.socket":      c.Paths.Socket,
	} {
		if !filepath.IsAbs(path) {
			add("%s %q must be an absolute path", name, path)
		}
	}

	// A window that ends before it starts would silently never open, and the
	// accounts it was meant to protect would be used all day with nothing in
	// the log to say why.
	if start, end := c.Limits.WindowStart(), c.Limits.WindowEnd(); start >= end {
		add("limits.low_usage_window_start (%02d:%02d) must be before "+
			"limits.low_usage_window_end (%02d:%02d)",
			start/60, start%60, end/60, end%60)
	}

	c.validateFileserver(add)
	c.validateShaping(add)

	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%q must be an http or https URL", raw)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%q has no host", raw)
	}
	return nil
}

// ProfileByName returns the uplink profile with the given name.
func (c *Config) ProfileByName(name string) (UplinkProfile, bool) {
	for _, profile := range c.Uplink.Profiles {
		if profile.Name == name {
			return profile, true
		}
	}
	return UplinkProfile{}, false
}

// SortedProfiles returns uplink profiles from most to least preferred.
func (c *Config) SortedProfiles() []UplinkProfile {
	profiles := append([]UplinkProfile(nil), c.Uplink.Profiles...)
	sort.SliceStable(profiles, func(i, j int) bool {
		return profiles[i].Priority > profiles[j].Priority
	})
	return profiles
}
