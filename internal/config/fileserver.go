package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// FileserverConfig configures the public SMB file browser.
//
// This is the one part of the console that is not for the operator. It is the
// front page of the router's hostname, it answers without a login, and most of
// the people reading it will never know the dashboard exists. That shapes
// every default here: conservative limits, an explicit host list, and read-only
// access, because the blast radius of a mistake is everyone rather than one
// administrator.
type FileserverConfig struct {
	// Enabled turns the browser on. Off, "/" is the console again and the
	// browse endpoints return 404.
	Enabled bool `toml:"enabled"`

	// Default is the id of the host opened when a visitor arrives with no
	// path. It must name a host below.
	Default string `toml:"default"`

	// Account names a credential in the store, by username, whose password the
	// daemon decrypts and hands to the console for router-authenticated hosts.
	//
	// It reuses the captive-portal pool rather than duplicating a password
	// into the secrets file, because on this campus the file server and the
	// portal take the same credentials. The cost is a coupling: the daemon
	// therefore refuses to archive or disable whichever credential this names,
	// so the file browser cannot be switched off by a routine change made in
	// the credentials view for an unrelated reason.
	Account string `toml:"account"`

	// Driver selects the backend. "smb" talks to real servers; "memory" serves
	// a fixed tree so the console can be developed with no file server on the
	// network, the same way captive.driver = "none" makes the daemon runnable
	// off-router.
	Driver string `toml:"driver"`

	// SigningKey is a dedicated Ed25519 PKCS#8 PEM key used only for chunk
	// capabilities. Empty uses the packaged key when present, otherwise it
	// generates a process-local key for development and tests.
	SigningKey string `toml:"signing_key"`

	Hosts  []FileserverHost `toml:"host"`
	Limits FileserverLimits `toml:"limits"`
}

// FileserverHost is one server offered in the browser's host list.
//
// The list is closed. A visitor can pick from it and nothing else: there is no
// parameter anywhere that names an address, because a file browser that
// accepts one is an open proxy into whatever the router can reach, which on
// this router is the campus network.
type FileserverHost struct {
	// ID appears in URLs and must be stable.
	ID string `toml:"id"`
	// Label is what the host dropdown shows. Defaults to ID.
	Label string `toml:"label"`
	// Address is the host or host:port to dial. Port 445 is assumed.
	//
	// A bare NetBIOS name will not do: the router resolves through the
	// tunnel's resolver, with campus DNS only as a fallback, and neither
	// speaks NetBIOS. Use an address or a name that campus DNS answers for.
	Address string `toml:"address"`
	// Auth is "router" (the account above, used for everyone) or "user" (each
	// visitor supplies their own, held in memory for their session only).
	Auth string `toml:"auth"`
	// Shares, when set, is the only set of shares this host offers. Empty asks
	// the server, which costs a round trip on the first page load.
	Shares []string `toml:"shares"`

	// FeaturedShares are the shares a host's root shows before anyone asks for
	// the rest. It hides nothing — the full list is one control away — and it
	// exists because most of a campus share list is doors that do not open.
	//
	// On fileserver2, five of 218 shares can be read by the account this
	// browser uses and three of those hold anything. Listing all 218 spends a
	// round trip and about twelve kilobytes to bury the three that work under
	// 215 that do not, which is a worse first screen than the short list and a
	// more expensive one.
	//
	// Unlike Shares this is a default rather than a boundary, so it is safe on
	// a host whose contents change: a share added next term is still reachable
	// through "show every share", it just is not featured.
	FeaturedShares []string `toml:"featured_shares"`

	// PersonalShares matches share names that are one person's own folder,
	// which are hidden from everyone but their owner.
	//
	// A campus file server publishes one share per account, so the share list
	// is thousands of enrolment numbers with the handful of shares anyone
	// actually wants buried among them. None of those names is a secret and
	// none of them is readable — the server refuses them — but a list of ten
	// thousand strangers' folders is not a file browser, it is a directory of
	// who attends, and it costs half a megabyte to send.
	//
	// Empty leaves every share visible.
	PersonalShares string `toml:"personal_shares"`

	// PersonalPrefixes are prefixes a visitor's own share may carry in
	// addition to their bare username.
	//
	// Sites number people in more than one way. Here most accounts own the
	// share named exactly for them, while a minority own one with a fixed
	// prefix in front — and the two never coexist for the same person, so
	// offering both costs nothing and misses nobody.
	PersonalPrefixes []string `toml:"personal_prefixes"`

	// personal is PersonalShares compiled, set during validation.
	personal *regexp.Regexp
}

// Personal returns the compiled personal-share pattern, or nil when the host
// hides nothing.
func (h FileserverHost) Personal() *regexp.Regexp { return h.personal }

// FileserverLimits bounds what the browser costs.
//
// The uplink is a metered campus link and the browser is open to the internet,
// so these are not theoretical. Their job is to make sure that a file server
// left open cannot quietly spend a month's quota in an afternoon.
type FileserverLimits struct {
	// DailyBudget caps bytes served per day over the relayed path — the one
	// that leaves the campus and costs quota. Requests from the LAN are not
	// counted against it, because a LAN client reading a campus file server
	// through this router never leaves the campus in either direction.
	//
	// Written as a size: "20GB", "500MB". Empty or "0" means no cap.
	DailyBudget Size `toml:"daily_budget"`

	// MaxConcurrent bounds downloads in flight across everyone.
	MaxConcurrent int `toml:"max_concurrent"`
	// PerSourceDownloads bounds downloads in flight from one address. Every
	// relayed request shares one source address, so this is deliberately not
	// the primary defence — it stops one LAN client, not the internet.
	PerSourceDownloads int `toml:"per_source_downloads"`
	// ChecksumConcurrent bounds full-file hashing and verified chunk encoding.
	ChecksumConcurrent int `toml:"checksum_concurrent"`
	// VersionRecords bounds signed file versions retained in memory.
	VersionRecords int `toml:"version_records"`

	// ListRequestsPerMinute bounds directory listings from one source. Over
	// budget the response is delayed rather than refused, for the reason the
	// login limiter documents: a shared source address makes refusal a denial
	// of service against everyone behind it.
	ListRequestsPerMinute int `toml:"list_requests_per_minute"`

	// ListCacheTTL is how long a directory listing is reused. Short, because
	// a file server changes; long enough that clicking into a folder and back
	// costs nothing.
	ListCacheTTL Duration `toml:"list_cache_ttl"`

	// SessionIdle is how long a visitor's own credentials are held after their
	// last request.
	SessionIdle Duration `toml:"session_idle"`
	// SessionMax is the hard ceiling on that, regardless of activity.
	SessionMax Duration `toml:"session_max"`

	// MaxSessions bounds pooled SMB connections. Each is a socket and a slice
	// of the console's MemoryMax.
	MaxSessions int `toml:"max_sessions"`
	// DialTimeout bounds connecting and authenticating to a host.
	DialTimeout Duration `toml:"dial_timeout"`
	// RequestTimeout bounds one directory read. Downloads are not bounded by
	// it: a large file over a slow link is slow on purpose.
	RequestTimeout Duration `toml:"request_timeout"`
}

// Fileserver driver names.
const (
	FileserverDriverSMB    = "smb"
	FileserverDriverMemory = "memory"
)

// Fileserver auth modes.
const (
	FileserverAuthRouter = "router"
	FileserverAuthUser   = "user"
)

var fileserverIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func (c *Config) applyFileserverDefaults() {
	f := &c.Fileserver
	setDefault(&f.Driver, FileserverDriverSMB)

	for i := range f.Hosts {
		host := &f.Hosts[i]
		setDefault(&host.Label, host.ID)
		setDefault(&host.Auth, FileserverAuthRouter)
	}

	if f.Default == "" && len(f.Hosts) > 0 {
		f.Default = f.Hosts[0].ID
	}

	limits := &f.Limits
	setDefaultInt(&limits.MaxConcurrent, 8)
	setDefaultInt(&limits.PerSourceDownloads, 3)
	if limits.ChecksumConcurrent == 0 {
		limits.ChecksumConcurrent = min(2, limits.MaxConcurrent)
	}
	setDefaultInt(&limits.VersionRecords, 512)
	setDefaultInt(&limits.ListRequestsPerMinute, 120)
	setDefaultInt(&limits.MaxSessions, 16)
	setDefaultDuration(&limits.ListCacheTTL, 10*time.Second)
	setDefaultDuration(&limits.SessionIdle, 30*time.Minute)
	setDefaultDuration(&limits.SessionMax, 8*time.Hour)
	setDefaultDuration(&limits.DialTimeout, 10*time.Second)
	setDefaultDuration(&limits.RequestTimeout, 30*time.Second)
}

// validateFileserver appends every problem it finds.
//
// It is strict about the things that fail confusingly at runtime rather than
// at load: a default naming no host produces a browser that opens on nothing,
// and a router-authenticated host with no account produces a "credentials
// rejected" message for a credential that was never configured.
func (c *Config) validateFileserver(add func(string, ...any)) {
	f := &c.Fileserver
	if !f.Enabled {
		return
	}

	switch f.Driver {
	case FileserverDriverSMB, FileserverDriverMemory:
	default:
		add("fileserver.driver %q is not supported (want %q or %q)",
			f.Driver, FileserverDriverSMB, FileserverDriverMemory)
	}

	if len(f.Hosts) == 0 {
		add("fileserver.enabled is set but no fileserver.host is configured")
	}

	seen := map[string]bool{}
	needsAccount := false
	for i, host := range f.Hosts {
		where := fmt.Sprintf("fileserver.host[%d]", i)
		switch {
		case host.ID == "":
			add("%s.id is required", where)
		case !fileserverIDPattern.MatchString(host.ID):
			add("%s.id %q must be lowercase alphanumeric with . _ -", where, host.ID)
		case seen[host.ID]:
			add("%s.id %q is duplicated", where, host.ID)
		default:
			seen[host.ID] = true
		}

		// The memory driver invents its own tree, so it needs no address; the
		// SMB one cannot do anything without.
		if host.Address == "" && f.Driver == FileserverDriverSMB {
			add("%s.address is required", where)
		}
		if strings.ContainsAny(host.Address, `/\ `) {
			add("%s.address %q must be a host or host:port", where, host.Address)
		}

		switch host.Auth {
		case FileserverAuthRouter:
			needsAccount = true
		case FileserverAuthUser:
		default:
			add("%s.auth %q must be %q or %q",
				where, host.Auth, FileserverAuthRouter, FileserverAuthUser)
		}

		for _, share := range host.Shares {
			if share == "" || strings.ContainsAny(share, `/\`) {
				add("%s.shares contains %q, which is not a share name", where, share)
			}
		}
		for _, share := range host.FeaturedShares {
			if share == "" || strings.ContainsAny(share, `/\`) {
				add("%s.featured_shares contains %q, which is not a share name", where, share)
			}
		}
		if len(host.Shares) > 0 && len(host.FeaturedShares) > 0 {
			// One is a boundary and the other is a default, and the boundary
			// wins outright: nothing outside shares is reachable, so featuring
			// a subset of it would be an expander that expands to the same
			// list. Refuse rather than quietly ignore one of the two, because
			// the ignored one reads like it is working.
			add("%s sets both shares and featured_shares; shares already hides "+
				"everything else, so featured_shares could never reveal anything", where)
		}

		// Compile once here rather than per request, and fail the load rather
		// than the first page view: a pattern that does not compile would
		// otherwise mean every visitor sees the unfiltered list.
		if host.PersonalShares != "" {
			pattern, err := regexp.Compile(host.PersonalShares)
			if err != nil {
				add("%s.personal_shares %q is not a valid expression: %v",
					where, host.PersonalShares, err)
			} else {
				f.Hosts[i].personal = pattern
			}
		}
		if len(host.PersonalPrefixes) > 0 && host.PersonalShares == "" {
			add("%s.personal_prefixes has no effect without personal_shares", where)
		}
		if host.PersonalShares != "" && host.Auth != FileserverAuthUser {
			// Hiding a share unless it belongs to the visitor needs a visitor
			// to compare against. On a host everyone browses as one account
			// the rule would hide every personal share from everybody, which
			// is a surprising way to write "shares = [...]".
			add("%s.personal_shares needs auth = %q, since there is otherwise "+
				"no signed-in user to own a share", where, FileserverAuthUser)
		}
	}

	if f.Default == "" {
		add("fileserver.default is required")
	} else if !seen[f.Default] {
		add("fileserver.default %q does not name a configured host", f.Default)
	}

	if needsAccount && f.Account == "" {
		add("fileserver.account is required because a host uses auth = %q",
			FileserverAuthRouter)
	}
	if f.SigningKey != "" && !filepath.IsAbs(f.SigningKey) {
		add("fileserver.signing_key must be an absolute path")
	}

	limits := f.Limits
	if limits.MaxConcurrent < 1 {
		add("fileserver.limits.max_concurrent must be at least 1")
	}
	if limits.PerSourceDownloads < 1 {
		add("fileserver.limits.per_source_downloads must be at least 1")
	}
	if limits.PerSourceDownloads > limits.MaxConcurrent {
		add("fileserver.limits.per_source_downloads (%d) exceeds max_concurrent (%d), "+
			"so it can never bind", limits.PerSourceDownloads, limits.MaxConcurrent)
	}
	if limits.ChecksumConcurrent < 1 {
		add("fileserver.limits.checksum_concurrent must be at least 1")
	}
	if limits.ChecksumConcurrent > limits.MaxConcurrent {
		add("fileserver.limits.checksum_concurrent (%d) exceeds max_concurrent (%d)",
			limits.ChecksumConcurrent, limits.MaxConcurrent)
	}
	if limits.VersionRecords < 1 {
		add("fileserver.limits.version_records must be at least 1")
	}
	if limits.MaxSessions < 1 {
		add("fileserver.limits.max_sessions must be at least 1")
	}
	if limits.ListRequestsPerMinute < 1 {
		add("fileserver.limits.list_requests_per_minute must be at least 1")
	}
	if limits.SessionMax.Duration > 0 && limits.SessionIdle.Duration > limits.SessionMax.Duration {
		add("fileserver.limits.session_idle (%s) exceeds session_max (%s), "+
			"so the idle timeout can never fire",
			limits.SessionIdle.Duration, limits.SessionMax.Duration)
	}
}

// Host returns the configured host with the given id.
func (f FileserverConfig) Host(id string) (FileserverHost, bool) {
	for _, host := range f.Hosts {
		if host.ID == id {
			return host, true
		}
	}
	return FileserverHost{}, false
}

// NeedsAccount reports whether any host browses with the router's own
// credential, which is what makes fileserver.account load-bearing.
func (f FileserverConfig) NeedsAccount() bool {
	for _, host := range f.Hosts {
		if host.Auth == FileserverAuthRouter {
			return true
		}
	}
	return false
}

// Size is a byte quantity written the way people write them.
//
// Both conventions are accepted and they mean different things: "20GB" is
// 20,000,000,000 bytes and "20GiB" is 21,474,836,480. A quota is quoted in
// decimal by every party that bills for one, so the decimal reading is the
// unsuffixed default.
type Size struct{ Bytes int64 }

var sizePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([a-zA-Z]*)$`)

var sizeUnits = map[string]int64{
	"":    1,
	"b":   1,
	"kb":  1e3,
	"mb":  1e6,
	"gb":  1e9,
	"tb":  1e12,
	"kib": 1 << 10,
	"mib": 1 << 20,
	"gib": 1 << 30,
	"tib": 1 << 40,
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Size) UnmarshalText(text []byte) error {
	raw := strings.TrimSpace(string(text))
	if raw == "" {
		s.Bytes = 0
		return nil
	}
	match := sizePattern.FindStringSubmatch(raw)
	if match == nil {
		return fmt.Errorf("%q is not a size like \"20GB\" or \"500MiB\"", raw)
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return fmt.Errorf("%q is not a size: %w", raw, err)
	}
	unit, ok := sizeUnits[strings.ToLower(match[2])]
	if !ok {
		return fmt.Errorf("%q has an unknown unit %q", raw, match[2])
	}
	s.Bytes = int64(value * float64(unit))
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (s Size) MarshalText() ([]byte, error) {
	return []byte(strconv.FormatInt(s.Bytes, 10)), nil
}

// Unlimited reports whether no cap was set.
func (s Size) Unlimited() bool { return s.Bytes <= 0 }

func setDefaultDuration(field *Duration, value time.Duration) {
	if field.Duration <= 0 {
		field.Duration = value
	}
}
