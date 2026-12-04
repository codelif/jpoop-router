package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// ShapingConfig shares the LAN's bandwidth out fairly and lets the console cap
// single devices.
//
// The router can only manage a queue it owns. With nothing set here the
// bottleneck sits somewhere on campus, the queue builds there, and one busy
// device's download sets everyone's latency. Download and Upload move that
// queue onto the router by shaping a little below what the uplink really
// carries; once it is here, CAKE shares it per device and keeps it short.
//
// Per-device caps work with or without totals: they are set in the console
// and stored with the device.
type ShapingConfig struct {
	// Download and Upload are the uplink's usable rate, "45mbit". Empty
	// leaves that direction at the LAN link's own speed, which caps devices
	// but shares nothing.
	Download Rate `toml:"download"`
	Upload   Rate `toml:"upload"`

	// Autorate moves the totals with the link: down when round trips to
	// Reflector grow under load, back up when they don't. The configured
	// totals are the ceiling and the minimums the floor.
	Autorate    bool   `toml:"autorate"`
	DownloadMin Rate   `toml:"download_min"`
	UploadMin   Rate   `toml:"upload_min"`
	Reflector   string `toml:"reflector"`

	// ModulesPath is where the kernel modules the shaper needs are listed for
	// boot; routerd itself is not allowed to load modules.
	ModulesPath string `toml:"modules_path"`
}

// Enabled reports whether a total is shaped; device caps need nothing here.
func (s ShapingConfig) Enabled() bool { return s.Download.Bits > 0 || s.Upload.Bits > 0 }

// Rate is a bit rate written the way tc writes one: "45mbit", "800kbit".
//
// Only the bit spellings are accepted. "Mbps" is megabits to an ISP and
// megabytes to tc, and a cap off by eight in either direction is a cap nobody
// set on purpose.
type Rate struct{ Bits int64 }

var rateUnits = map[string]int64{"bit": 1, "kbit": 1e3, "mbit": 1e6, "gbit": 1e9}

// UnmarshalText implements encoding.TextUnmarshaler.
func (r *Rate) UnmarshalText(text []byte) error {
	raw := strings.ToLower(strings.TrimSpace(string(text)))
	if raw == "" {
		r.Bits = 0
		return nil
	}
	for _, unit := range []string{"kbit", "mbit", "gbit", "bit"} {
		number, ok := strings.CutSuffix(raw, unit)
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
		if err != nil || value < 0 {
			return fmt.Errorf("%q is not a rate like \"45mbit\"", raw)
		}
		r.Bits = int64(value * float64(rateUnits[unit]))
		return nil
	}
	return fmt.Errorf("%q is not a rate like \"45mbit\"; write the unit as bit, kbit, mbit or gbit", raw)
}

// MarshalText implements encoding.TextMarshaler.
func (r Rate) MarshalText() ([]byte, error) {
	return []byte(strconv.FormatInt(r.Bits, 10) + "bit"), nil
}

func (c *Config) applyShapingDefaults() {
	s := &c.Shaping
	setDefault(&s.ModulesPath, "/etc/modules-load.d/pi-router.conf")
	// a floor at a third: a cut that deep is already a link in trouble, and
	// going lower only trades a slow link for an unusable one
	if s.DownloadMin.Bits == 0 {
		s.DownloadMin.Bits = s.Download.Bits / 3
	}
	if s.UploadMin.Bits == 0 {
		s.UploadMin.Bits = s.Upload.Bits / 3
	}
	if s.Reflector == "" && c.Egress.Xray.Server != "" {
		s.Reflector = net.JoinHostPort(c.Egress.Xray.Server, strconv.Itoa(c.Egress.Xray.ServerPort))
	}
}

func (c *Config) validateShaping(add func(string, ...any)) {
	s := &c.Shaping
	if s.DownloadMin.Bits > s.Download.Bits {
		add("shaping.download_min must not be above shaping.download")
	}
	if s.UploadMin.Bits > s.Upload.Bits {
		add("shaping.upload_min must not be above shaping.upload")
	}
	if !s.Autorate {
		return
	}
	if !s.Enabled() {
		add("shaping.autorate needs shaping.download or shaping.upload to move")
	}
	if _, _, err := net.SplitHostPort(s.Reflector); err != nil {
		add("shaping.reflector %q must be host:port", s.Reflector)
	}
}
