package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/user"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/auth"
	"github.com/codelif/pi-router/internal/captive"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/egress"
	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/pingrelay"
	"github.com/codelif/pi-router/internal/shaper"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/systemdx"
	"github.com/codelif/pi-router/internal/telemetry"
)

// ConsoleUser is the unprivileged account the console runs as. It is the only
// non-root identity permitted on the control socket.
const ConsoleUser = "pi-router-web"

// Daemon is the privileged router service.
type Daemon struct {
	cfg     *config.Config
	secrets *config.Secrets
	store   *store.Store
	log     *slog.Logger
	version string
	// consoleUser is the only non-root account allowed on the control socket.
	consoleUser string

	systemd    *systemdx.Manager
	egress     *egress.Controller
	supervisor *health.Supervisor
	limiter    *auth.Limiter

	links    *telemetry.LinkReader
	wireless *telemetry.WirelessReader
	meter    *telemetry.ClientMeter
	leases   *telemetry.LeaseWatcher

	server *ipc.Server

	pingRelay *pingrelay.Relay
	shaper    *shaper.Shaper
	autorate  *shaper.Autorate

	// sections caches the parts of a snapshot that are slower to build than
	// the dashboard's stream asks for them.
	sections sectionCache

	// totpPending holds an enrolment awaiting proof. In memory only: an
	// unproved secret must not survive a restart, or a half-finished
	// enrolment could be confirmed much later by someone else.
	totpPending *pendingTOTP
	totpMu      sync.Mutex

	closeOnce sync.Once
}

// Options configures a Daemon.
type Options struct {
	Config  *config.Config
	Secrets *config.Secrets
	Version string
	Logger  *slog.Logger

	// ConsoleUser is the account permitted on the control socket. Empty means
	// the packaged default. Overriding it exists for development, where the
	// console runs as the developer rather than as a system account.
	ConsoleUser string
}

// New builds and wires the daemon.
func New(ctx context.Context, opts Options) (*Daemon, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	key, err := store.LoadOrCreateKey(opts.Config.Paths.SecretKey)
	if err != nil {
		return nil, err
	}
	database, err := store.Open(store.Options{
		Path: opts.Config.Paths.Database,
		Key:  key,
	})
	if err != nil {
		return nil, err
	}

	// Tell the store which credential the public file browser reads with, so
	// it can refuse to disable or archive it. Without this the browser stops
	// working the first time somebody tidies the credentials view.
	if opts.Config.Fileserver.Enabled && opts.Config.Fileserver.NeedsAccount() {
		database.PinCredential(opts.Config.Fileserver.Account)
	}

	// Tell it the site's daily allowances, so per-row overrides have something
	// to be resolved against. Handed in rather than read there, which keeps the
	// store free of a configuration import.
	limits := opts.Config.Limits
	database.SetLimits(store.Limits{
		Credential:  limits.Credential(),
		Client:      limits.Client(),
		LowUsage:    limits.LowUsage(),
		WindowStart: limits.WindowStart(),
		WindowEnd:   limits.WindowEnd(),
	})

	d := &Daemon{
		cfg:         opts.Config,
		secrets:     opts.Secrets,
		store:       database,
		log:         logger,
		version:     opts.Version,
		limiter:     auth.NewLimiter(opts.Config.Web.RateLimit),
		consoleUser: cmp.Or(opts.ConsoleUser, ConsoleUser),
	}

	if d.systemd, err = systemdx.Connect(ctx); err != nil {
		// Without systemd the daemon can still account for traffic and serve
		// the console; it just cannot control units. Degrade rather than
		// refuse to start, since refusing would also take the console down.
		logger.Error("systemd is unavailable; unit control is disabled", "error", err)
	}

	if d.links, err = telemetry.NewLinkReader(); err != nil {
		database.Close()
		return nil, err
	}
	if d.wireless, err = telemetry.NewWirelessReader(); err != nil {
		// A wired uplink has no radio; this is not fatal.
		logger.Warn("wireless telemetry is unavailable", "error", err)
	}
	d.meter = telemetry.NewClientMeter(egress.TableName, nil)

	driver, err := captive.New(opts.Config.Captive)
	if err != nil {
		database.Close()
		return nil, err
	}

	d.egress = egress.New(opts.Config, d.systemd, nil)

	// The blocked list lives in the database, which the egress package does
	// not know about. Handing it a reader keeps the packet filter rendered
	// from one source of truth without inverting that dependency.
	//
	// Two lists go into one set: devices an operator has blocked, and devices
	// that have spent today's allowance. They stay separate everywhere else so
	// the console can say which is which, and so that a cap lifting at midnight
	// cannot quietly unblock a device somebody blocked on purpose.
	//
	// The last good answer is retained because the alternative is worse: a
	// transient database error would otherwise render an empty set, and the
	// next apply would silently restore access to every blocked device. A
	// stale list keeps them blocked, which is the safer way to be wrong.
	var lastDenied []string
	var deniedMu sync.Mutex
	d.egress.Blocked = func() []string {
		deniedMu.Lock()
		defer deniedMu.Unlock()

		ctx := context.Background()
		blocked, err := d.store.BlockedMACs(ctx)
		if err != nil {
			d.log.Error("reading the blocked device list; keeping the last known one",
				"error", err, "devices", len(lastDenied))
			return lastDenied
		}
		capped, err := d.store.CappedMACs(ctx)
		if err != nil {
			d.log.Error("reading the over-allowance device list; keeping the last known one",
				"error", err, "devices", len(lastDenied))
			return lastDenied
		}

		// Sorted and deduplicated: the ruleset digest is a hash of the
		// rendered text, so an unstable order would look like a changed
		// ruleset and re-apply — which resets every per-device counter.
		denied := slices.Concat(blocked, capped)
		slices.Sort(denied)
		lastDenied = slices.Compact(denied)
		return lastDenied
	}

	// The tunnel's own server and the relay host, joined to the bypass set so
	// client traffic aimed at them does not travel through the tunnel that
	// terminates there — a pointless extra encrypt and round trip to reach a
	// host this router can already see directly, and a loop if the tunnel ever
	// dials itself.
	exits := newExitResolver(logger,
		opts.Config.Egress.Xray.Server,
		opts.Config.Remote.Relay.Host,
	)
	d.egress.TunnelExits = exits.Addresses
	d.supervisor = health.New(health.Options{
		Config:   opts.Config,
		Store:    database,
		Egress:   d.egress,
		Captive:  driver,
		Links:    d.links,
		Wireless: d.wireless,
		Meter:    d.meter,
		Logger:   logger,
	})

	if err := d.startLeaseWatcher(ctx); err != nil {
		logger.Warn("lease watching is unavailable; client discovery will be limited",
			"error", err)
	}

	if err := d.startControlSocket(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// startLeaseWatcher begins watching the DHCP lease file.
func (d *Daemon) startLeaseWatcher(ctx context.Context) error {
	watcher, err := telemetry.NewLeaseWatcher(d.cfg.Downstream.LeaseFile)
	if err != nil {
		return err
	}
	d.leases = watcher

	go func() {
		for leases := range watcher.Changes {
			d.supervisor.SetLeases(ctx, leases)
		}
	}()
	return nil
}

// startControlSocket binds the socket and registers every handler.
func (d *Daemon) startControlSocket() error {
	allowed := map[uint32]string{}
	groupID := 0

	if account, err := user.Lookup(d.consoleUser); err == nil {
		if uid, err := strconv.ParseUint(account.Uid, 10, 32); err == nil {
			allowed[uint32(uid)] = d.consoleUser
		}
		if gid, err := strconv.Atoi(account.Gid); err == nil {
			groupID = gid
		}
	} else {
		// Before the package's postinst has created the account this is
		// expected; the daemon still runs, root-only.
		d.log.Warn("the console account does not exist; the socket will be root-only",
			"user", d.consoleUser)
	}

	server, err := ipc.NewServer(ipc.ServerOptions{
		Path:        d.cfg.Paths.Socket,
		GroupID:     groupID,
		AllowedUIDs: allowed,
		Logger:      d.log,
	})
	if err != nil {
		return err
	}
	d.server = server
	d.registerHandlers()
	return nil
}

// Run starts the supervisor and serves the control socket.
func (d *Daemon) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	if x := d.cfg.Egress.Xray; d.cfg.Egress.Mode == config.EgressXray && x.PingRelay != "" {
		d.pingRelay = &pingrelay.Relay{
			Iface: egress.PingRelayIface, Address: egress.PingRelayAddress,
			Mark: egress.PingRelayMark, Table: egress.PingRelayTable, Priority: egress.PingRelayPriority,
			SOCKS: x.SOCKSAddr, Remote: x.PingRelay, Log: d.log.With("component", "pingrelay"),
		}
		// pings are a nicety; losing them must never take the router down
		wg.Go(func() {
			if err := d.pingRelay.Run(ctx); err != nil {
				d.log.Error("ping relay stopped", "error", err)
			}
		})
	}

	lan := d.cfg.Downstream.Interface
	d.shaper = &shaper.Shaper{
		LAN: lan, IFB: "ifb-" + lan, Router: d.cfg.Downstream.Address().String(),
		Log: d.log.With("component", "shaper"),
	}
	// a router that can't shape still routes; caps just don't hold
	if err := d.applyShaping(ctx); err != nil {
		d.log.Error("shaping not installed", "error", err)
	}
	if s := d.cfg.Shaping; s.Autorate {
		d.autorate = &shaper.Autorate{
			Shaper: d.shaper, Reflector: s.Reflector,
			DownMin: s.DownloadMin.Bits, DownMax: s.Download.Bits,
			UpMin: s.UploadMin.Bits, UpMax: s.Upload.Bits,
			Log: d.log.With("component", "autorate"),
		}
		wg.Go(func() { d.autorate.Run(ctx) })
	}

	wg.Go(func() {
		if err := d.supervisor.Run(ctx); err != nil {
			errs <- fmt.Errorf("supervisor: %w", err)
		}
	})
	wg.Go(func() {
		if err := d.server.Serve(ctx); err != nil {
			errs <- fmt.Errorf("control socket: %w", err)
		}
	})

	wg.Wait()
	close(errs)
	return <-errs
}

// Close releases every resource the daemon holds.
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		if d.server != nil {
			d.server.Close()
		}
		if d.leases != nil {
			d.leases.Close()
		}
		if d.wireless != nil {
			d.wireless.Close()
		}
		if d.links != nil {
			d.links.Close()
		}
		if d.systemd != nil {
			d.systemd.Close()
		}
		if d.store != nil {
			d.store.Close()
		}
	})
}

// Bootstrap performs first-run setup: it ensures an administrator password
// exists, returning a generated one if it had to create it.
func (d *Daemon) Bootstrap(ctx context.Context) (generated string, err error) {
	path := d.authPath()
	_, err = auth.Load(path)
	if err == nil {
		return "", nil
	}
	if !errors.Is(err, auth.ErrNotInitialized) {
		return "", err
	}

	password, err := auth.GenerateInitialPassword()
	if err != nil {
		return "", err
	}
	cfg, err := auth.Hash(password)
	if err != nil {
		return "", err
	}
	if err := cfg.Save(path, 0); err != nil {
		return "", err
	}
	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Generated an initial administrator password", 0, "bootstrap")
	return password, nil
}

func (d *Daemon) authPath() string { return d.cfg.Paths.AuthFile }

// Store exposes the database for the CLI's maintenance commands.
func (d *Daemon) Store() *store.Store { return d.store }

// Supervisor exposes the health supervisor.
func (d *Daemon) Supervisor() *health.Supervisor { return d.supervisor }

// WaitHealthy blocks until the first health cycle has completed or the
// timeout elapses. Used by the deploy verification step.
func (d *Daemon) WaitHealthy(ctx context.Context, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		state := d.supervisor.State()
		if state.CaptiveOnline && !state.LastCycle.IsZero() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// applyShaping installs the site's totals and every device's speed cap.
func (d *Daemon) applyShaping(ctx context.Context) error {
	rated, err := d.store.RatedClients(ctx)
	if err != nil {
		return err
	}
	plan := shaper.Plan{Down: d.cfg.Shaping.Download.Bits, Up: d.cfg.Shaping.Upload.Bits}
	for _, c := range rated {
		plan.Devices = append(plan.Devices, shaper.Device{MAC: c.MAC, Down: c.Down, Up: c.Up})
	}
	return d.shaper.Apply(ctx, plan)
}
