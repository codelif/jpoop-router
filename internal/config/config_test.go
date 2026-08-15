package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// minimal is a configuration that must always validate. Tests mutate a copy of
// it to isolate one failure at a time.
const minimal = `
version = 1

[downstream]
interface = "eth0"
cidr = "192.168.50.1/24"

[uplink]
interface = "wlan0"

[[uplink.profile]]
name = "ap-5g"
ssid = "AP1207"
bssid = "00:08:2F:F8:F8:C0"
priority = 100
security = "wep"
secret_ref = "uplink.ap-5g.key"

[captive]
driver = "sophos"
endpoint = "http://172.16.68.6:8090"

[egress]
mode = "xray"
expected_ip = "203.0.113.10"

[egress.xray]
server = "tunnel.example.net"
secret_ref = "xray.uuid"

[web]
listen = "192.168.50.1:443"
`

func TestParseMinimalAppliesDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if got, want := cfg.Downstream.LeaseFile,
		"/var/lib/NetworkManager/dnsmasq-eth0.leases"; got != want {
		t.Errorf("lease file = %q, want %q", got, want)
	}
	if got, want := cfg.Paths.Database, "/var/lib/pi-router/router.db"; got != want {
		t.Errorf("database = %q, want %q", got, want)
	}
	if got, want := cfg.Paths.Socket, "/run/pi-router/control.sock"; got != want {
		t.Errorf("socket = %q, want %q", got, want)
	}
	if got, want := cfg.Egress.Xray.TProxyPort, 12345; got != want {
		t.Errorf("tproxy port = %d, want %d", got, want)
	}
	// server_name is what TLS is validated against; defaulting it to server
	// avoids a silent certificate mismatch when only one is set.
	if got, want := cfg.Egress.Xray.ServerName, "tunnel.example.net"; got != want {
		t.Errorf("server name = %q, want %q", got, want)
	}
	if len(cfg.Egress.Xray.Bypass) == 0 {
		t.Error("bypass list should default to the special-use prefixes")
	}
	if cfg.Remote.Mode != RemoteNone {
		t.Errorf("remote mode = %q, want %q", cfg.Remote.Mode, RemoteNone)
	}
	if got := cfg.Downstream.Prefix().String(); got != "192.168.50.1/24" {
		t.Errorf("prefix = %q, want 192.168.50.1/24", got)
	}
	if got := cfg.Downstream.Address().String(); got != "192.168.50.1" {
		t.Errorf("address = %q, want 192.168.50.1", got)
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	// A typo in a security-relevant key must fail loudly rather than being
	// silently ignored and leaving the setting at its default.
	// minimal ends inside [web], so this lands as an unknown key in that table.
	_, err := Load(writeTemp(t, minimal+"totp_enabled = true\n"))
	if err == nil {
		t.Fatal("expected an error for an unknown key")
	}
	if !strings.Contains(err.Error(), "unknown keys") {
		t.Errorf("error = %v, want it to mention unknown keys", err)
	}
}

func TestValidateRejectsBadConfigurations(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantSub string
	}{
		{
			name:    "network address instead of host address",
			config:  strings.Replace(minimal, "192.168.50.1/24", "192.168.50.0/24", 1),
			wantSub: "must be the router's own address",
		},
		{
			name:    "malformed cidr",
			config:  strings.Replace(minimal, "192.168.50.1/24", "192.168.50.1", 1),
			wantSub: "is not a CIDR",
		},
		{
			name:    "malformed bssid",
			config:  strings.Replace(minimal, "00:08:2F:F8:F8:C0", "not-a-mac", 1),
			wantSub: "is not a MAC address",
		},
		{
			name:    "secured profile without a secret",
			config:  strings.Replace(minimal, `secret_ref = "uplink.ap-5g.key"`, "", 1),
			wantSub: "secret_ref is required",
		},
		{
			name:    "unsupported captive driver",
			config:  strings.Replace(minimal, `driver = "sophos"`, `driver = "meraki"`, 1),
			wantSub: `captive.driver "meraki" is not supported`,
		},
		{
			name:    "unsupported security mode",
			config:  strings.Replace(minimal, `security = "wep"`, `security = "wpa3"`, 1),
			wantSub: "is not supported",
		},
		{
			name:    "no uplink profiles",
			config:  minimal[:strings.Index(minimal, "[[uplink.profile]]")] + minimal[strings.Index(minimal, "[captive]"):],
			wantSub: "at least one uplink.profile is required",
		},
		{
			name:    "tunnel without expected egress",
			config:  strings.Replace(minimal, `expected_ip = "203.0.113.10"`, "", 1),
			wantSub: "egress.expected_ip is required",
		},
		{
			name: "route table out of range",
			config: strings.Replace(minimal, `secret_ref = "xray.uuid"`,
				"secret_ref = \"xray.uuid\"\nroute_table = 300", 1),
			wantSub: "route_table 300 is out of range",
		},
		{
			name:    "unsupported schema version",
			config:  strings.Replace(minimal, "version = 1", "version = 99", 1),
			wantSub: "is not supported by this build",
		},
		{
			name:    "listen address without a port",
			config:  strings.Replace(minimal, `listen = "192.168.50.1:443"`, `listen = "192.168.50.1"`, 1),
			wantSub: "is not host:port",
		},
		{
			name:    "captive endpoint with a bad scheme",
			config:  strings.Replace(minimal, "http://172.16.68.6:8090", "ftp://172.16.68.6", 1),
			wantSub: "must be an http or https URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.config))
			if err == nil {
				t.Fatal("expected a validation error")
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error = %v\nwant it to contain %q", err, tt.wantSub)
			}
		})
	}
}

func TestValidateReportsEveryProblemAtOnce(t *testing.T) {
	// Reporting only the first problem turns fixing a config into a series of
	// round trips; this asserts we surface them together.
	broken := strings.NewReplacer(
		"192.168.50.1/24", "not-a-cidr",
		"00:08:2F:F8:F8:C0", "not-a-mac",
		`driver = "sophos"`, `driver = "meraki"`,
	).Replace(minimal)

	_, err := Parse([]byte(broken))
	if err == nil {
		t.Fatal("expected a validation error")
	}
	for _, want := range []string{"is not a CIDR", "is not a MAC address", "is not supported"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
}

func TestDuplicateProfileNamesRejected(t *testing.T) {
	dup := minimal + `
[[uplink.profile]]
name = "ap-5g"
ssid = "AP1207"
security = "none"
`
	_, err := Parse([]byte(dup))
	if err == nil || !strings.Contains(err.Error(), "is duplicated") {
		t.Fatalf("error = %v, want a duplicate-name complaint", err)
	}
}

func TestFirmwareRequiresDigests(t *testing.T) {
	// A wrong or missing digest means we could divert working firmware and
	// install something unverified in its place, so this must never validate.
	cfg := minimal + `
[firmware]
manage = true

[[firmware.file]]
target = "/usr/lib/firmware/cypress/cyfmac43455-sdio.clm_blob"
source = "cyfmac43455-sdio.clm_blob"
sha256 = "tooshort"
divert_suffix = ".distro-package"
`
	_, err := Parse([]byte(cfg))
	if err == nil || !strings.Contains(err.Error(), "64-character hex digest") {
		t.Fatalf("error = %v, want a digest-length complaint", err)
	}
}

func TestSortedProfilesOrdersByPriority(t *testing.T) {
	cfg, err := Parse([]byte(minimal + `
[[uplink.profile]]
name = "ap-2g"
ssid = "AP1207"
priority = 0
security = "none"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sorted := cfg.SortedProfiles()
	if sorted[0].Name != "ap-5g" || sorted[1].Name != "ap-2g" {
		t.Errorf("order = %q, %q; want ap-5g before ap-2g", sorted[0].Name, sorted[1].Name)
	}
	if _, ok := cfg.ProfileByName("ap-2g"); !ok {
		t.Error("ProfileByName should find ap-2g")
	}
	if _, ok := cfg.ProfileByName("absent"); ok {
		t.Error("ProfileByName should not invent profiles")
	}
}

func TestExampleSiteConfigIsValid(t *testing.T) {
	// The shipped example is the starting point for every deployment; if it
	// does not validate, the first thing a new operator sees is an error.
	path := filepath.Join("..", "..", "deploy", "site.example.toml")
	if _, err := Load(path); err != nil {
		t.Fatalf("deploy/site.example.toml is invalid: %v", err)
	}
}

func TestLoadSecretsRejectsLoosePermissions(t *testing.T) {
	path := writeTemp(t, "[uplink]\n\"ap-5g\" = { key = \"s3cret-value\" }\n")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadSecrets(path)
	if err == nil || !strings.Contains(err.Error(), "too permissive") {
		t.Fatalf("error = %v, want a permissions complaint", err)
	}
}

func TestSecretsFlattenAndRedact(t *testing.T) {
	path := writeTemp(t, `
[uplink."ap-5g"]
key = "wireless-key-value"

[xray]
uuid = "0000-tunnel-identifier"
`)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	secrets, err := LoadSecrets(path)
	if err != nil {
		t.Fatalf("LoadSecrets: %v", err)
	}

	got, err := secrets.Get("uplink.ap-5g.key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != "wireless-key-value" {
		t.Errorf("secret = %q", got)
	}
	if _, err := secrets.Get("uplink.absent.key"); err == nil {
		t.Error("expected an error for an undefined secret")
	}

	// Driver errors and command output reach the event log, which is readable
	// from the console and copied into backups.
	msg := "auth failed for key wireless-key-value using 0000-tunnel-identifier"
	redacted := secrets.Redact(msg)
	if strings.Contains(redacted, "wireless-key-value") ||
		strings.Contains(redacted, "0000-tunnel-identifier") {
		t.Errorf("Redact leaked a secret: %q", redacted)
	}
}

func TestMissingReportsUnresolvedReferences(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	secrets := NewSecrets(map[string]string{"xray.uuid": "present"})

	missing := cfg.Missing(secrets)
	if len(missing) != 1 || missing[0] != "uplink.ap-5g.key" {
		t.Errorf("missing = %v, want [uplink.ap-5g.key]", missing)
	}
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLimitsDistinguishAbsentFromZero(t *testing.T) {
	// This is the one group of settings where an absent key and a written
	// zero have to mean different things: the first inherits a default, the
	// second is a site asking for no cap at all. Everywhere else in this file
	// zero means "not set", which is why these are pointers.
	cfg, err := Parse([]byte(minimal + `
[limits]
credential_daily     = "8GB"
client_daily         = "0"
low_usage_window_end = "13:30"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if got := cfg.Limits.Credential(); got != 8e9 {
		t.Errorf("credential allowance = %d, want 8e9", got)
	}
	if got := cfg.Limits.Client(); got != 0 {
		t.Errorf("client allowance = %d, want 0 — the file explicitly uncapped it", got)
	}
	if got := cfg.Limits.LowUsage(); got != DefaultLowUsageDaily {
		t.Errorf("low-usage allowance = %d, want the default", got)
	}
	if got := cfg.Limits.WindowEnd(); got != 13*60+30 {
		t.Errorf("window end = %d, want 13:30", got)
	}

	// A configuration with no [limits] at all still enforces something. An
	// upgrade that silently stopped capping would spend a set of accounts flat
	// before anybody noticed the section was missing.
	bare, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if got := bare.Limits.Client(); got != DefaultClientDaily {
		t.Errorf("absent client allowance = %d, want %d", got, int64(DefaultClientDaily))
	}
}

func TestDayTimeRejectsWhatIsNotATimeOfDay(t *testing.T) {
	for _, bad := range []string{"17", "17h", "25:00", "17:60", "noon"} {
		var at DayTime
		if err := at.UnmarshalText([]byte(bad)); err == nil {
			t.Errorf("%q was accepted as a time of day", bad)
		}
	}
	var at DayTime
	if err := at.UnmarshalText([]byte("07:05")); err != nil || at.Minutes != 425 {
		t.Errorf("07:05 = %d (%v), want 425", at.Minutes, err)
	}
	if text, _ := at.MarshalText(); string(text) != "07:05" {
		t.Errorf("MarshalText = %q, want 07:05", text)
	}
}

func TestCooldownsCarryTheShippedDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	account, transient := cfg.Captive.Cooldowns()
	if account != 5*time.Minute {
		t.Errorf("account cooldown = %v, want 5m", account)
	}
	// The short one is what makes "retry the login limit" mean anything.
	if transient != 5*time.Second {
		t.Errorf("transient cooldown = %v, want 5s", transient)
	}
}

func TestLowUsageWindowMustNotBeInverted(t *testing.T) {
	// A window that ends before it starts would never open, and the accounts
	// it was meant to protect would be used all day with nothing in the log to
	// say why.
	_, err := Parse([]byte(minimal + `
[limits]
low_usage_window_start = "17:00"
low_usage_window_end   = "08:00"
`))
	if err == nil {
		t.Fatal("an inverted low-usage window was accepted")
	}
	if !strings.Contains(err.Error(), "low_usage_window_start") {
		t.Errorf("the error does not name the offending key: %v", err)
	}

	// The shipped hours, and the shape an operator is most likely to write.
	cfg, err := Parse([]byte(minimal + `
[limits]
low_usage_window_start = "09:30"
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Limits.WindowStart(); got != 9*60+30 {
		t.Errorf("window start = %d, want 09:30", got)
	}
	if got := cfg.Limits.WindowEnd(); got != DefaultLowUsageWindowEnd {
		t.Errorf("window end = %d, want the default", got)
	}
}
