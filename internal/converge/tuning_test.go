package converge

import (
	"strings"
	"testing"
)

const tuningSection = `
[tuning]
cpu_governor = "performance"
congestion = "bbr"
quiet_services = ["avahi-daemon.service"]
`

func TestSysctlCarriesTheLatencyDefaults(t *testing.T) {
	rendered := renderSysctl(load(t, site+tuningSection))

	for _, want := range []string{
		"net.ipv4.tcp_congestion_control = bbr",
		"net.core.default_qdisc = fq",
		// The tunnel's outer connection is long-lived and idle between
		// bursts; re-entering slow start each time re-learns the same link.
		"net.ipv4.tcp_slow_start_after_idle = 0",
		// A black hole inside a tunnel presents as a hang, not an error.
		"net.ipv4.tcp_mtu_probing = 1",
		"net.ipv4.tcp_notsent_lowat = 131072",
		// 3, not 1: on a router the incoming half is the larger one.
		"net.ipv4.tcp_fastopen = 3",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("sysctl drop-in is missing %q:\n%s", want, rendered)
		}
	}
}

// Leaving congestion unset must leave the line out entirely rather than
// writing an empty value, which sysctl reports as an error on every boot.
func TestSysctlOmitsCongestionWhenUnset(t *testing.T) {
	rendered := renderSysctl(load(t, site))

	if strings.Contains(rendered, "tcp_congestion_control") {
		t.Errorf("no congestion control was configured:\n%s", rendered)
	}
	// The rest are this program's own defaults and do not depend on it.
	if !strings.Contains(rendered, "net.ipv4.tcp_mtu_probing = 1") {
		t.Errorf("the remaining defaults should still be written:\n%s", rendered)
	}
}

// The governor does not survive a reboot, so it has to be a unit. A router
// that is fast until it restarts is worse than a consistently slow one: the
// change shows up long after anyone would connect it to a deploy.
func TestGovernorUnitSurvivesReboot(t *testing.T) {
	rendered := renderGovernorUnit(load(t, site+tuningSection))

	for _, want := range []string{
		"WantedBy=multi-user.target",
		"RemainAfterExit=yes",
		"echo performance",
		// Policies, not CPUs: cores share policies, and writing per-CPU sets
		// the same value repeatedly.
		"/sys/devices/system/cpu/cpufreq/policy*/scaling_governor",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("governor unit is missing %q:\n%s", want, rendered)
		}
	}

	// systemd eats a single $, so the shell variable has to survive escaping
	// or the loop writes to the literal string "$policy".
	if strings.Contains(rendered, "$policy") && !strings.Contains(rendered, "$$policy") {
		t.Errorf("systemd will expand $policy before sh sees it:\n%s", rendered)
	}
}

// the cap is written in journald's own base-1024 units, so "64MiB" lands as 64M
func TestJournalIsPersistentAndCapped(t *testing.T) {
	rendered := renderJournal(load(t, site+"\n[tuning]\njournal_max = \"64MiB\"\n"))

	for _, want := range []string{"Storage=persistent", "SystemMaxUse=64M"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("journal drop-in is missing %q:\n%s", want, rendered)
		}
	}
}

func TestPowersaveMapsToNetworkManagerEnum(t *testing.T) {
	profile := func(extra string) string {
		return strings.Replace(site, `security = "wpa-psk"
secret_ref = "uplink.ap-5g.key"`, `security = "none"`+extra, 1)
	}

	for _, tc := range []struct {
		extra string
		want  string
	}{
		{"\npowersave = false", "disable"},
		{"\npowersave = true", "enable"},
		{"", ""},
	} {
		cfg := load(t, profile(tc.extra))
		settings, err := (&Converger{cfg: cfg}).uplinkSettings(cfg.Uplink.Profiles[0])
		if err != nil {
			t.Fatalf("uplinkSettings: %v", err)
		}
		got := ""
		for _, s := range settings {
			if s.key == "802-11-wireless.powersave" {
				got = s.value
			}
		}
		if got != tc.want {
			t.Errorf("powersave %q rendered %q, want %q", tc.extra, got, tc.want)
		}
	}
}
