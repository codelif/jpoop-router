// Package daemon assembles the privileged router service: state, health
// supervision, and the control socket the console talks to.
package daemon

import (
	"context"
	"sync"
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

// SnapshotParams narrows a snapshot to what the caller actually needs.
//
// Both fields exist for the dashboard's event stream, which asks once a second
// and already holds most of the answer. Callers that pass nothing — routerctl
// and GET /api/snapshot — get the whole thing read fresh, exactly as before.
type SnapshotParams struct {
	// HistorySince limits History to points newer than this unix second. The
	// stream keeps its own copy of the ring, so resending fifteen minutes of
	// it every second is fifteen minutes of bytes to communicate one point.
	HistorySince int64 `json:"history_since"`

	// Cached permits the slow sections to be served from the section cache.
	// Opt-in rather than automatic: a stale credential list is fine on a
	// stream that will correct itself within ten seconds, and not fine for an
	// operator who just ran a command and is reading the answer.
	Cached bool `json:"cached"`
}

// sectionCache holds the parts of a snapshot that are too expensive to rebuild
// at the stream's cadence.
//
// Rebuilding all of them every second cost four SQLite queries, a systemd
// D-Bus round trip and a re-read of the auth file, to produce an answer that
// changes on the order of minutes. Each entry refreshes on its own deadline
// instead, and any caller that needs the truth right now asks for it uncached.
type sectionCache struct {
	mu sync.Mutex

	credentials cacheEntry[[]store.Credential]
	clients     cacheEntry[[]store.Client]
	events      cacheEntry[[]store.Event]
	runtime     cacheEntry[map[string]string]
	services    cacheEntry[map[string]ServiceState]
	system      cacheEntry[telemetry.System]
	router      cacheEntry[RouterInfo]
}

// cacheEntry is one cached section and the moment it was built.
type cacheEntry[T any] struct {
	value T
	at    time.Time
	ok    bool
}

// get returns the cached value when it is younger than ttl and the caller is
// willing to accept one.
func (e *cacheEntry[T]) get(now time.Time, ttl time.Duration, cached bool) (T, bool) {
	if !cached || !e.ok || now.Sub(e.at) >= ttl {
		var zero T
		return zero, false
	}
	return e.value, true
}

// put stores a freshly built value.
func (e *cacheEntry[T]) put(value T, now time.Time) T {
	e.value, e.at, e.ok = value, now, true
	return value
}

// Section refresh deadlines, chosen from how fast each source actually
// changes rather than how fast the stream ticks.
const (
	ttlClients     = 5 * time.Second
	ttlEvents      = 5 * time.Second
	ttlCredentials = 10 * time.Second
	ttlRuntime     = 10 * time.Second
	ttlSystem      = 10 * time.Second
	ttlRouter      = 30 * time.Second
	ttlServices    = 30 * time.Second
)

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
	// Limits are the site's default daily allowances, so the console can show
	// what a row inherits when it has no override of its own. Without them an
	// empty allowance field would be a blank where a number belongs.
	Limits LimitsInfo `json:"limits"`
}

// LimitsInfo is the configured allowance policy, as the console needs it.
type LimitsInfo struct {
	CredentialDaily int64 `json:"credential_daily"`
	ClientDaily     int64 `json:"client_daily"`
	LowUsageDaily   int64 `json:"low_usage_daily"`
	// The window bounds are minutes since local midnight, so the console can
	// name the hours in the operator's own wording rather than repeating
	// figures from a configuration file they may not have open.
	LowUsageWindowStart int `json:"low_usage_window_start"`
	LowUsageWindowEnd   int `json:"low_usage_window_end"`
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
func (d *Daemon) snapshot(ctx context.Context, params SnapshotParams) (*Snapshot, error) {
	now := time.Now()

	// The cheap sections: all of these read memory or a netlink socket, so
	// they are rebuilt every time regardless of what the caller asked for.
	snapshot := &Snapshot{
		GeneratedAt: now.Unix(),
		Health:      d.supervisor.State(),
		History:     d.history(params.HistorySince),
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

	// The expensive ones, each behind its own deadline.
	cache := &d.sections
	cache.mu.Lock()
	defer cache.mu.Unlock()

	snapshot.System = cachedValue(&cache.system, now, ttlSystem, params.Cached,
		func() telemetry.System { return telemetry.ReadSystem("") })

	snapshot.Router = cachedValue(&cache.router, now, ttlRouter, params.Cached,
		func() RouterInfo {
			return RouterInfo{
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
				Limits: LimitsInfo{
					CredentialDaily:     d.cfg.Limits.Credential(),
					ClientDaily:         d.cfg.Limits.Client(),
					LowUsageDaily:       d.cfg.Limits.LowUsage(),
					LowUsageWindowStart: d.cfg.Limits.WindowStart(),
					LowUsageWindowEnd:   d.cfg.Limits.WindowEnd(),
				},
			}
		})

	snapshot.Services = cachedValue(&cache.services, now, ttlServices, params.Cached,
		func() map[string]ServiceState { return d.serviceStates(ctx) })

	credentials, err := cachedQuery(&cache.credentials, now, ttlCredentials, params.Cached,
		func() ([]store.Credential, error) {
			credentials, err := d.store.Credentials(ctx)
			d.markCooldowns(credentials)
			return credentials, err
		})
	if err != nil {
		return nil, err
	}
	snapshot.Credentials = credentials

	// Clients are cached as stored, then enriched every time: the rates and
	// liveness come from memory and are the whole point of a live view, so
	// they must not go stale behind the database read.
	clients, err := cachedQuery(&cache.clients, now, ttlClients, params.Cached,
		func() ([]store.Client, error) { return d.store.Clients(ctx, 24*time.Hour) })
	if err != nil {
		return nil, err
	}
	clients = append([]store.Client(nil), clients...)
	d.enrichClients(clients, now)
	snapshot.Clients = clients

	events, err := cachedQuery(&cache.events, now, ttlEvents, params.Cached,
		func() ([]store.Event, error) { return d.store.Events(ctx, 50) })
	if err != nil {
		return nil, err
	}
	snapshot.Events = events

	runtime, err := cachedQuery(&cache.runtime, now, ttlRuntime, params.Cached,
		func() (map[string]string, error) { return d.store.RuntimeAll(ctx) })
	if err != nil {
		return nil, err
	}
	snapshot.Runtime = runtime

	return snapshot, nil
}

// history returns the live series, or only its tail when the caller says it
// already holds everything up to since.
func (d *Daemon) history(since int64) []health.Point {
	if since <= 0 {
		return d.supervisor.History()
	}
	return d.supervisor.HistorySince(since)
}

// cachedValue serves an entry from the cache or rebuilds it.
func cachedValue[T any](entry *cacheEntry[T], now time.Time, ttl time.Duration, cached bool, build func() T) T {
	if value, ok := entry.get(now, ttl, cached); ok {
		return value
	}
	return entry.put(build(), now)
}

// cachedQuery is cachedValue for a build that can fail. A failed rebuild is
// not cached, so the next call retries rather than serving an error for a TTL.
func cachedQuery[T any](entry *cacheEntry[T], now time.Time, ttl time.Duration, cached bool, build func() (T, error)) (T, error) {
	if value, ok := entry.get(now, ttl, cached); ok {
		return value, nil
	}
	value, err := build()
	if err != nil {
		var zero T
		return zero, err
	}
	return entry.put(value, now), nil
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
