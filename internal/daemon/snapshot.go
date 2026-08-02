// Package daemon assembles the privileged router service: state, health
// supervision, and the control socket the console talks to.
package daemon

import (
	"context"
	"time"

	"github.com/codelif/pi-router/internal/auth"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// Snapshot is everything the console needs to render, in one message.
//
// Assembling it server-side rather than exposing a dozen endpoints means the
// dashboard makes one call per refresh, and the values it shows are all from
// the same instant — a page where the throughput and the client list disagree
// about what moment they describe is worse than a slightly staler one.
type Snapshot struct {
	GeneratedAt int64 `json:"generated_at"`

	Health health.State       `json:"health"`
	System telemetry.System   `json:"system"`
	Uplink telemetry.Wireless `json:"uplink"`

	Links map[string]telemetry.LinkCounters `json:"links"`

	Credentials []store.Credential `json:"credentials"`
	Clients     []store.Client     `json:"clients"`
	Events      []store.Event      `json:"events"`

	Services map[string]ServiceState `json:"services"`
	Runtime  map[string]string       `json:"runtime"`

	// History is the recent per-second series, for the live chart.
	History []health.Point `json:"history"`

	Router RouterInfo `json:"router"`
}

// RouterInfo is static identity, sent so the console does not have to be
// configured separately from the router.
type RouterInfo struct {
	Hostname      string `json:"hostname"`
	Site          string `json:"site"`
	Version       string `json:"version"`
	Downstream    string `json:"downstream"`
	UplinkIface   string `json:"uplink_interface"`
	CaptiveDriver string `json:"captive_driver"`
	RemoteMode    string `json:"remote_mode"`
	RemoteHost    string `json:"remote_host,omitempty"`
	// UplinkProfiles names the configured networks, so the console can offer
	// to switch to one it can see in a scan. Names and SSIDs only — the
	// secrets these profiles reference stay with the daemon.
	UplinkProfiles []UplinkProfileInfo `json:"uplink_profiles,omitempty"`
	// TOTPEnrolled says whether a second factor is configured, so the console
	// can offer to enrol or remove one. The secret itself never leaves the
	// daemon.
	TOTPEnrolled bool `json:"totp_enrolled"`
}

// UplinkProfileInfo is one configured uplink, as the console needs it.
type UplinkProfileInfo struct {
	Name string `json:"name"`
	SSID string `json:"ssid"`
}

// ServiceState is one systemd unit as the console displays it.
type ServiceState struct {
	Active bool   `json:"active"`
	Loaded bool   `json:"loaded"`
	Failed bool   `json:"failed"`
	State  string `json:"state"`
}

// snapshot builds the current view.
func (d *Daemon) snapshot(ctx context.Context) (*Snapshot, error) {
	now := time.Now()

	snapshot := &Snapshot{
		GeneratedAt: now.Unix(),
		Health:      d.supervisor.State(),
		System:      telemetry.ReadSystem(""),
		History:     d.supervisor.History(),
		Router: RouterInfo{
			Hostname:       d.cfg.Router.Hostname,
			Site:           d.cfg.Router.Site,
			Version:        d.version,
			Downstream:     d.cfg.Downstream.CIDR,
			UplinkIface:    d.cfg.Uplink.Interface,
			CaptiveDriver:  d.cfg.Captive.Driver,
			RemoteMode:     string(d.cfg.Remote.Mode),
			RemoteHost:     d.cfg.Remote.Hostname,
			UplinkProfiles: uplinkProfiles(d.cfg),
			TOTPEnrolled:   d.totpEnrolled(),
		},
	}

	if d.wireless != nil {
		if wireless, err := d.wireless.Read(d.cfg.Uplink.Interface); err == nil {
			snapshot.Uplink = wireless
		}
	}
	if d.links != nil {
		if links, err := d.links.All(); err == nil {
			// Only the two interfaces that matter; a router has a dozen and
			// the console has no use for lo or p2p devices.
			snapshot.Links = map[string]telemetry.LinkCounters{}
			for _, name := range []string{d.cfg.Uplink.Interface, d.cfg.Downstream.Interface} {
				if link, ok := links[name]; ok {
					snapshot.Links[name] = link
				}
			}
		}
	}

	credentials, err := d.store.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	snapshot.Credentials = credentials

	clients, err := d.store.Clients(ctx, 24*time.Hour)
	if err != nil {
		return nil, err
	}
	d.enrichClients(clients, now)
	snapshot.Clients = clients

	events, err := d.store.Events(ctx, 50)
	if err != nil {
		return nil, err
	}
	snapshot.Events = events

	runtime, err := d.store.RuntimeAll(ctx)
	if err != nil {
		return nil, err
	}
	snapshot.Runtime = runtime

	snapshot.Services = d.serviceStates(ctx)
	return snapshot, nil
}

// serviceStates reports the units the console displays.
func (d *Daemon) serviceStates(ctx context.Context) map[string]ServiceState {
	states := map[string]ServiceState{}
	if d.systemd == nil {
		return states
	}

	names := []string{"routerd.service", "routerweb.service"}
	if unit := d.cfg.Egress.Xray.Unit; unit != "" {
		names = append(names, unit)
	}
	if unit := d.cfg.Remote.Relay.Unit; unit != "" && d.cfg.Remote.Mode != "none" {
		names = append(names, unit)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	units, err := d.systemd.States(ctx, names...)
	if err != nil {
		return states
	}
	for name, unit := range units {
		states[name] = ServiceState{
			Active: unit.Active,
			Loaded: unit.Loaded,
			Failed: unit.Failed,
			State:  unit.State,
		}
	}
	return states
}

// uplinkProfiles lists the configured networks for the console.
func uplinkProfiles(cfg *config.Config) []UplinkProfileInfo {
	profiles := make([]UplinkProfileInfo, 0, len(cfg.Uplink.Profiles))
	for _, profile := range cfg.Uplink.Profiles {
		profiles = append(profiles, UplinkProfileInfo{Name: profile.Name, SSID: profile.SSID})
	}
	return profiles
}

// totpEnrolled reports whether a second factor is configured.
//
// Read per snapshot rather than cached: enrolment happens out of band from the
// snapshot loop, and a stale answer would leave the console offering to enrol
// a factor that already exists. The file is small and always in page cache.
func (d *Daemon) totpEnrolled() bool {
	config, err := auth.Load(d.authPath())
	return err == nil && config.TOTPSecret != ""
}
