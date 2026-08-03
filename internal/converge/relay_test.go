package converge

import (
	"context"
	"strings"
	"testing"

	"github.com/codelif/pi-router/internal/config"
)

// site is a configuration with remote access on. Tests narrow it rather than
// building a fresh document each time, so a failure points at one difference.
const site = `
version = 1

[downstream]
interface = "eth0"
cidr = "192.168.50.1/24"

[uplink]
interface = "wlan0"

[[uplink.profile]]
name = "ap-5g"
ssid = "AP1207"
priority = 100
security = "wpa-psk"
secret_ref = "uplink.ap-5g.key"

[captive]
driver = "none"

[egress]
mode = "native"

[remote]
mode = "ssh-relay"
hostname = "router.example.net"

[remote.relay]
host = "relay.example.net"
user = "pi-router-relay"

[web]
listen = "192.168.50.1:443"
`

func load(t *testing.T, document string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(document))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func TestRelayTargetFollowsTheConsoleListener(t *testing.T) {
	cfg := load(t, site)
	if got, want := cfg.RelayTarget(), "192.168.50.1:443"; got != want {
		t.Errorf("target = %q, want %q", got, want)
	}

	// An explicit target wins, for deployments terminating TLS elsewhere.
	cfg = load(t, strings.Replace(site,
		`user = "pi-router-relay"`,
		"user = \"pi-router-relay\"\ntarget = \"127.0.0.1:8443\"", 1))
	if got, want := cfg.RelayTarget(), "127.0.0.1:8443"; got != want {
		t.Errorf("target = %q, want %q", got, want)
	}
}

func TestRenderedUnitForwardsTheConsole(t *testing.T) {
	cfg := load(t, site)
	unit := renderRelayUnit(cfg, cfg.RelayTarget())

	for _, want := range []string{
		"-R 127.0.0.1:24443:192.168.50.1:443",
		"pi-router-relay@relay.example.net",
		"-o IdentityFile=/etc/pi-router/relay_ed25519",
		"-o UserKnownHostsFile=/etc/pi-router/relay_known_hosts",
		"-o ExitOnForwardFailure=yes",
		"-o StrictHostKeyChecking=yes",
		"User=pi-router-relay",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("rendered unit is missing %q:\n%s", want, unit)
		}
	}
}

// systemd splits ExecStart on spaces, and these options are joined with
// spaces to build it. An option value containing one is therefore torn in
// half: the tail becomes a separate argument, and ssh reads the first stray
// argument as the host to connect to.
//
// That is how "IPQoS=lowdelay throughput" — valid ssh, and what the manual
// page suggests — took remote access down with "Could not resolve hostname
// throughput", restarting every fifteen seconds against a configuration that
// reads perfectly.
func TestNoRelayOptionContainsASpace(t *testing.T) {
	unit := renderRelayUnit(load(t, site), "192.168.50.1:443")

	var exec string
	for line := range strings.SplitSeq(unit, "\n") {
		if after, ok := strings.CutPrefix(line, "ExecStart="); ok {
			exec = after
			break
		}
	}
	if exec == "" {
		t.Fatalf("no ExecStart in the rendered unit:\n%s", unit)
	}

	// Counting the bare arguments is what catches this, and checking that the
	// command still ends in user@host is not: a torn value lands in the
	// middle, leaving the real destination untouched at the end. ssh takes
	// the *first* bare argument as the host, so the fragment wins.
	fields := strings.Fields(exec)
	takesValue := map[string]bool{"-o": true, "-p": true, "-R": true, "-L": true, "-i": true}

	var bare []string
	for i := 1; i < len(fields); i++ {
		field := fields[i]
		if strings.HasPrefix(field, "-") {
			if takesValue[field] {
				i++
			}
			continue
		}
		bare = append(bare, field)
	}

	if len(bare) != 1 {
		t.Errorf("ExecStart has %d bare arguments %q, want exactly one "+
			"(the destination) — an option value was split on a space:\n%s",
			len(bare), bare, exec)
	} else if !strings.Contains(bare[0], "@") {
		t.Errorf("the only bare argument is %q, want user@host:\n%s", bare[0], exec)
	}
}

// A rate limit on restarts would let a long outage leave the console
// permanently unreachable, and systemd honours the key only in [Unit] — so
// where it lands is the whole difference between a guarantee and a comment.
func TestRestartLimitIsDisabledInTheUnitSection(t *testing.T) {
	unit := renderRelayUnit(load(t, site), "192.168.50.1:443")

	if got := sectionOf(unit, "StartLimitIntervalSec"); got != "[Unit]" {
		t.Errorf("StartLimitIntervalSec is in %q, want [Unit]:\n%s", got, unit)
	}
	// The counterpart: RestartSec is a [Service] key, and systemd ignores it
	// in [Unit] just as silently.
	if got := sectionOf(unit, "RestartSec"); got != "[Service]" {
		t.Errorf("RestartSec is in %q, want [Service]", got)
	}
}

// sectionOf reports which section a unit key is declared in, ignoring
// comments — the surrounding prose names sections too.
func sectionOf(unit, key string) string {
	section := ""
	for line := range strings.SplitSeq(unit, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "["):
			section = line
		case strings.HasPrefix(line, key+"="):
			return section
		}
	}
	return ""
}

// Convergence must not touch the unit when remote access is off, and must not
// delete it either: removing the unit takes away the way back.
func TestRelayIsANoopWhenRemoteAccessIsOff(t *testing.T) {
	cfg := load(t, strings.Replace(site, `mode = "ssh-relay"`, `mode = "none"`, 1))

	converger := New(cfg, nil, refusingRunner{t})
	plan := &Plan{}
	if err := converger.convergeRelay(context.Background(), plan); err != nil {
		t.Fatalf("convergeRelay: %v", err)
	}
	if len(plan.Pending()) != 0 {
		t.Errorf("planned %d changes with remote access off", len(plan.Pending()))
	}
}

// A dry run reports what it would do and runs nothing.
func TestRelayDryRunPlansWithoutRunningAnything(t *testing.T) {
	converger := New(load(t, site), nil, refusingRunner{t})
	converger.DryRun = true

	plan := &Plan{}
	if err := converger.convergeRelay(context.Background(), plan); err != nil {
		t.Fatalf("convergeRelay: %v", err)
	}
	pending := plan.Pending()
	if len(pending) != 1 {
		t.Fatalf("planned %d changes, want 1", len(pending))
	}
	if pending[0].Applied {
		t.Error("a dry run reported a change as applied")
	}
}

// refusingRunner fails the test if convergence shells out when it should not.
type refusingRunner struct{ t *testing.T }

func (r refusingRunner) Run(_ context.Context, name string, _ string, args ...string) ([]byte, error) {
	r.t.Helper()
	r.t.Errorf("unexpected command: %s %s", name, strings.Join(args, " "))
	return nil, nil
}

// nmcli terse output is `property:value`, and a value may legitimately contain
// colons that nmcli does not escape — a BSSID being the case that matters
// here. Splitting from the right turns 00:08:2F:F8:F8:C0 into "C0", which
// converge then reports as drift on every single run.
func TestConnectionFieldSplitsOnTheFirstColon(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{"802-11-wireless.bssid:00:08:2F:F8:F8:C0", "00:08:2F:F8:F8:C0"},
		{"ipv6.method:disabled", "disabled"},
		{"connection.autoconnect-priority:100", "100"},
		{"802-11-wireless.ssid:AP1207", "AP1207"},
		// An empty value is a real answer: the property is unset.
		{"802-11-wireless.bssid:", ""},
	}

	for _, tc := range cases {
		converger := New(load(t, site), nil, lineRunner{tc.line})
		got, err := converger.connectionField(context.Background(), "ap", "field")
		if err != nil {
			t.Fatalf("connectionField(%q): %v", tc.line, err)
		}
		if got != tc.want {
			t.Errorf("connectionField(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// lineRunner returns one fixed line of nmcli terse output.
type lineRunner struct{ line string }

func (r lineRunner) Run(context.Context, string, string, ...string) ([]byte, error) {
	return []byte(r.line + "\n"), nil
}
