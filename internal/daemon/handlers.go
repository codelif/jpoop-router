package daemon

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/auth"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/firmware"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/store"
	"github.com/codelif/pi-router/internal/telemetry"
)

// registerHandlers wires every callable method.
//
// The set registered here must match the protocol registry exactly; ipc.Handle
// panics on an unregistered name, so a method cannot reach the socket without
// an access class having been chosen for it.
func (d *Daemon) registerHandlers() {
	s := d.server

	s.Handle(ipc.MethodStatus, d.handleStatus)
	s.Handle(ipc.MethodSnapshot, d.handleSnapshot)
	s.Handle(ipc.MethodEvents, d.handleEvents)
	s.Handle(ipc.MethodUsage, d.handleUsage)
	s.Handle(ipc.MethodSamples, d.handleSamples)
	s.Handle(ipc.MethodClients, d.handleClients)
	s.Handle(ipc.MethodSessions, d.handleSessions)
	s.Handle(ipc.MethodScan, d.handleScan)
	s.Handle(ipc.MethodDiag, d.handleDiag)

	s.Handle(ipc.MethodSaveCredential, d.handleSaveCredential)
	s.Handle(ipc.MethodToggleCredential, d.handleToggleCredential)
	s.Handle(ipc.MethodArchiveCredential, d.handleArchiveCredential)
	s.Handle(ipc.MethodMoveCredential, d.handleMoveCredential)
	s.Handle(ipc.MethodReorderCredentials, d.handleReorderCredentials)
	s.Handle(ipc.MethodPreferCredential, d.handlePreferCredential)
	s.Handle(ipc.MethodArchivedCredentials, d.handleArchivedCredentials)
	s.Handle(ipc.MethodRestoreCredential, d.handleRestoreCredential)
	s.Handle(ipc.MethodCredentialLimits, d.handleCredentialLimits)

	s.Handle(ipc.MethodSetEgressMode, d.handleSetEgressMode)
	s.Handle(ipc.MethodRestartTunnel, d.handleRestartTunnel)
	s.Handle(ipc.MethodRunHealth, d.handleRunHealth)
	s.Handle(ipc.MethodCaptiveLogin, d.handleCaptiveLogin)
	s.Handle(ipc.MethodSelectUplink, d.handleSelectUplink)

	s.Handle(ipc.MethodLabelClient, d.handleLabelClient)
	s.Handle(ipc.MethodBlockClient, d.handleBlockClient)
	s.Handle(ipc.MethodClientLimits, d.handleClientLimits)
	s.Handle(ipc.MethodClientRates, d.handleClientRates)

	s.Handle(ipc.MethodAuthVerify, d.handleAuthVerify)
	s.Handle(ipc.MethodAuthSetPass, d.handleSetPassword)
	s.Handle(ipc.MethodSessionNew, d.handleSessionNew)
	s.Handle(ipc.MethodSessionCheck, d.handleSessionCheck)
	s.Handle(ipc.MethodSessionEnd, d.handleSessionEnd)
	s.Handle(ipc.MethodSessionEndAll, d.handleSessionEndAll)
	s.Handle(ipc.MethodSessionRevoke, d.handleSessionRevoke)
	s.Handle(ipc.MethodTOTPBegin, d.handleTOTPBegin)
	s.Handle(ipc.MethodTOTPConfirm, d.handleTOTPConfirm)
	s.Handle(ipc.MethodTOTPDisable, d.handleTOTPDisable)

	s.Handle(ipc.MethodBackup, d.handleBackup)

	s.Handle(ipc.MethodFirmwareStatus, d.handleFirmwareStatus)
	s.Handle(ipc.MethodBackupList, d.handleBackupList)

	s.Handle(ipc.MethodFileserverAccount, d.handleFileserverAccount)
	s.Handle(ipc.MethodFileserverUsage, d.handleFileserverUsage)
	s.Handle(ipc.MethodFileserverStatus, d.handleFileserverStatus)
}

// handleFileserverStatus reports what the public file browser has served.
//
// Deliberately carries no credential and names no path: this is the number an
// operator looks at to decide whether the browser is worth what it costs, and
// nothing more.
func (d *Daemon) handleFileserverStatus(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Limit int `json:"limit"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	usage, err := d.store.FileserverUsageDays(ctx, params.Limit)
	if err != nil {
		return nil, err
	}
	relayed, err := d.store.FileserverRelayedToday(ctx)
	if err != nil {
		return nil, err
	}

	fileserver := d.cfg.Fileserver
	return map[string]any{
		"enabled":       fileserver.Enabled,
		"account":       fileserver.Account,
		"default":       fileserver.Default,
		"daily_budget":  fileserver.Limits.DailyBudget.Bytes,
		"relayed_today": relayed,
		"usage":         usage,
	}, nil
}

// handleFileserverAccount returns the credential the public file browser reads
// with, decrypted.
//
// The username comes from this daemon's configuration and nowhere else. The
// call takes no parameters at all, deliberately: a method that accepted a name
// would let a compromised console read the whole credential pool one request
// at a time, and there is no version of this feature that needs more than the
// one account an operator pinned.
func (d *Daemon) handleFileserverAccount(ctx context.Context, _ *ipc.Call) (any, error) {
	fileserver := d.cfg.Fileserver
	if !fileserver.Enabled {
		return nil, ipc.Errorf(ipc.CodeNotFound, "the file browser is not enabled")
	}
	if !fileserver.NeedsAccount() {
		return nil, ipc.Errorf(ipc.CodeNotFound,
			"no host browses with the router's own account")
	}
	if fileserver.Account == "" {
		return nil, ipc.Errorf(ipc.CodeInvalid, "fileserver.account is not configured")
	}

	// The development driver invents its own tree and checks nothing, and a
	// scratch database has no credentials in it at all. Returning a synthetic
	// account keeps `make dev` working while still exercising this call — the
	// same affordance captive.driver = "none" provides for the portal.
	if fileserver.Driver == config.FileserverDriverMemory {
		return map[string]string{
			"username": fileserver.Account,
			"password": "development",
		}, nil
	}

	candidate, err := d.store.NamedLogin(ctx, fileserver.Account)
	if errors.Is(err, store.ErrNotFound) {
		// Worth being specific: the operator's next question is always
		// whether the name is wrong or the credential was archived.
		return nil, ipc.Errorf(ipc.CodeNotFound,
			"fileserver.account names %q, which is not an active credential",
			fileserver.Account)
	}
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"username": candidate.Username,
		"password": candidate.Password,
	}, nil
}

// handleFileserverUsage records what the browser served.
func (d *Daemon) handleFileserverUsage(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Entries []struct {
			Day      string `json:"day"`
			Host     string `json:"host"`
			Relayed  bool   `json:"relayed"`
			Bytes    int64  `json:"bytes"`
			Requests int64  `json:"requests"`
		} `json:"entries"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	entries := make([]store.FileserverUsage, 0, len(params.Entries))
	for _, entry := range params.Entries {
		entries = append(entries, store.FileserverUsage{
			Day:      entry.Day,
			Host:     entry.Host,
			Relayed:  entry.Relayed,
			Bytes:    entry.Bytes,
			Requests: entry.Requests,
		})
	}
	if err := d.store.AddFileserverUsage(ctx, entries); err != nil {
		return nil, err
	}

	// Hand back the day's relayed total so the console can reconcile its
	// in-memory counter against the record after a restart, rather than
	// starting the budget over.
	relayed, err := d.store.FileserverRelayedToday(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"relayed_today": relayed}, nil
}

// handleFirmwareStatus reports what firmware is installed and whether a change
// is waiting to be confirmed.
//
// Reporting only. Applying, confirming and reverting stay on admin.firmware,
// which is privileged and refused to the console — but an operator having to
// SSH in to discover that a confirmation window is counting down is how a
// router ends up rolling back unattended.
func (d *Daemon) handleFirmwareStatus(ctx context.Context, _ *ipc.Call) (any, error) {
	if !d.cfg.Firmware.Manage {
		return map[string]any{"managed": false}, nil
	}

	manager := firmware.New(d.cfg, "", nil)

	pending, err := manager.PendingChange()
	if err != nil {
		return nil, err
	}

	// A failure here is usually dpkg-divert being unavailable, which says
	// nothing about whether a change is pending. Report what was learned
	// rather than failing the whole call.
	files, err := manager.Status(ctx)
	var note string
	if err != nil {
		note = err.Error()
	}

	return map[string]any{
		"managed": true,
		"files":   files,
		"pending": pending,
		"note":    note,
	}, nil
}

func (d *Daemon) handleBackupList(_ context.Context, _ *ipc.Call) (any, error) {
	backups, err := d.ListBackups()
	if err != nil {
		return nil, err
	}
	return map[string]any{"backups": backups}, nil
}

// --- read methods -----------------------------------------------------------

func (d *Daemon) handleStatus(ctx context.Context, _ *ipc.Call) (any, error) {
	state := d.supervisor.State()
	return map[string]any{
		"version":        d.version,
		"captive_online": state.CaptiveOnline,
		"tunnel_healthy": state.TunnelHealthy,
		"effective_mode": state.EffectiveMode,
		"requested_mode": state.RequestedMode,
		"rx_bps":         state.RxBps,
		"tx_bps":         state.TxBps,
		"last_cycle":     state.LastCycle.Unix(),
	}, nil
}

func (d *Daemon) handleSnapshot(ctx context.Context, call *ipc.Call) (any, error) {
	var params SnapshotParams
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	return d.snapshot(ctx, params)
}

func (d *Daemon) handleEvents(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Limit int   `json:"limit"`
		After int64 `json:"after"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if params.After > 0 {
		return d.store.EventsSince(ctx, params.After, params.Limit)
	}
	return d.store.Events(ctx, params.Limit)
}

func (d *Daemon) handleUsage(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Limit int `json:"limit"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	return d.store.Usage(ctx, params.Limit)
}

func (d *Daemon) handleSamples(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		SinceHours int `json:"since_hours"`
		Limit      int `json:"limit"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	hours := params.SinceHours
	if hours <= 0 || hours > 24*14 {
		hours = 24
	}
	return d.store.Samples(ctx, time.Now().Add(-time.Duration(hours)*time.Hour), params.Limit)
}

func (d *Daemon) handleClients(ctx context.Context, _ *ipc.Call) (any, error) {
	clients, err := d.store.Clients(ctx, 24*time.Hour)
	if err != nil {
		return nil, err
	}
	d.enrichClients(clients, time.Now())
	return clients, nil
}

// enrichClients overlays what the database does not hold: live throughput,
// which is in memory, and liveness, which comes from the DHCP leases.
//
// One function, called from both the snapshot and the clients method. They
// used to enrich separately and had drifted: the snapshot resolved liveness
// from leases while the method returned the stored rows untouched, so the
// dashboard showed devices online and `routerctl clients` showed every one of
// them offline at the same moment.
func (d *Daemon) enrichClients(clients []store.Client, now time.Time) {
	live := d.supervisor.LiveClientRates()

	leaseExpiry := map[string]int64{}
	for _, lease := range d.supervisor.Leases() {
		leaseExpiry[lease.MAC] = lease.ExpiresAt
	}

	for i := range clients {
		if rate, ok := live[clients[i].MAC]; ok {
			clients[i].RxBps = rate.RxBps
			clients[i].TxBps = rate.TxBps
		}
		// A device is "online" if it holds an unexpired lease, not merely if
		// we have ever seen it.
		if expiry, ok := leaseExpiry[clients[i].MAC]; ok {
			clients[i].Online = expiry > now.Unix()
		}

		// The allowance and whether it has been spent, so the console can say
		// "over its allowance" rather than leaving a device that has quietly
		// lost forwarding looking like any other.
		clients[i].LimitBytes = d.store.ClientLimit(clients[i])
		clients[i].OverAllowance = clients[i].LimitBytes > 0 &&
			clients[i].TodayRx+clients[i].TodayTx >= clients[i].LimitBytes
	}
}

func (d *Daemon) handleSessions(ctx context.Context, _ *ipc.Call) (any, error) {
	return d.store.Sessions(ctx)
}

func (d *Daemon) handleScan(ctx context.Context, _ *ipc.Call) (any, error) {
	if d.wireless == nil {
		return nil, ipc.Errorf(ipc.CodeUnavailable, "this router has no wireless uplink")
	}
	results, err := d.wireless.Scan(d.cfg.Uplink.Interface)
	if err != nil {
		if errors.Is(err, telemetry.ErrNoInterface) {
			return nil, ipc.Errorf(ipc.CodeUnavailable,
				"interface %s is not present", d.cfg.Uplink.Interface)
		}
		return nil, err
	}
	return results, nil
}

// --- credential methods -----------------------------------------------------

func (d *Daemon) handleSaveCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  bool   `json:"enabled"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	// Back up before any change that could lose a working credential.
	d.backupQuietly(ctx)

	id, err := d.store.SaveCredential(ctx, store.SaveCredentialRequest{
		ID:       params.ID,
		Username: params.Username,
		Password: params.Password,
		Enabled:  params.Enabled,
	}, call.Actor())
	if err != nil {
		return nil, asInvalid(err)
	}
	return map[string]int64{"id": id}, nil
}

func (d *Daemon) handleToggleCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	// Whether this credential holds the session has to be read before the
	// change, because releasing it afterwards is the point.
	holdsSession := !params.Enabled && d.holdsPortalSession(ctx, params.ID)

	if err := d.store.SetCredentialEnabled(ctx, params.ID, params.Enabled, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}

	if holdsSession {
		// Disabling used to flip a column and nothing else, which left the
		// account still signed in upstream — no way to free it in order to use
		// it somewhere else. Sign it out for real, then let the health loop
		// hand the session to the next credential.
		released := d.supervisor.ReleaseSession(ctx, params.ID)
		if released != nil {
			return map[string]string{"warning": released.Error()}, nil
		}
	}
	return nil, nil
}

// holdsPortalSession reports whether this credential is the one currently
// signed in to the captive portal.
func (d *Daemon) holdsPortalSession(ctx context.Context, id int64) bool {
	active, err := d.store.Runtime(ctx, store.RuntimeActiveCredential, "")
	if err != nil {
		return false
	}
	return active == strconv.FormatInt(id, 10)
}

func (d *Daemon) handleReorderCredentials(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		IDs []int64 `json:"ids"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if len(params.IDs) == 0 {
		return nil, ipc.Errorf(ipc.CodeInvalid, "an order needs at least one credential")
	}
	if err := d.store.ReorderCredentials(ctx, params.IDs, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

func (d *Daemon) handleArchivedCredentials(ctx context.Context, _ *ipc.Call) (any, error) {
	return d.store.ArchivedCredentials(ctx)
}

func (d *Daemon) handleRestoreCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID int64 `json:"id"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	d.backupQuietly(ctx)
	if err := d.store.RestoreCredential(ctx, params.ID, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

// markCooldowns fills in when each credential becomes eligible again.
//
// The retry policy lives in the configuration and the arithmetic lives in the
// store, but only this layer has both, so this is where the console's countdown
// comes from. Credentials are silently skipped without it, which reads from the
// outside as the router ignoring perfectly good accounts.
//
// The allowance fields beside it are already filled by the store, which has
// today's spend in the same query it read the row with.
func (d *Daemon) markCooldowns(credentials []store.Credential) {
	account, transient := d.cfg.Captive.Cooldowns()
	policy := store.RetryPolicy{Account: account, Transient: transient}
	now := time.Now()

	for i := range credentials {
		if remaining := store.Cooldown(credentials[i], now, policy); remaining > 0 {
			credentials[i].CooldownUntil = now.Add(remaining).Unix()
		}
	}
}

func (d *Daemon) handleArchiveCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID int64 `json:"id"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	d.backupQuietly(ctx)
	if err := d.store.ArchiveCredential(ctx, params.ID, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

func (d *Daemon) handleMoveCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID int64  `json:"id"`
		To string `json:"direction"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if params.To != "up" && params.To != "down" {
		return nil, ipc.Errorf(ipc.CodeInvalid, "direction must be up or down")
	}
	if err := d.store.MoveCredential(ctx, params.ID, params.To == "up"); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

func (d *Daemon) handlePreferCredential(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID int64 `json:"id"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if err := d.store.PreferCredential(ctx, params.ID, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

// --- control methods --------------------------------------------------------

func (d *Daemon) handleSetEgressMode(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Mode string `json:"mode"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if err := d.supervisor.SetMode(ctx, params.Mode, call.Actor()); err != nil {
		return nil, ipc.Errorf(ipc.CodeInvalid, "%s", err.Error())
	}
	return nil, nil
}

func (d *Daemon) handleRestartTunnel(ctx context.Context, call *ipc.Call) (any, error) {
	if err := d.supervisor.RestartTunnel(ctx, call.Actor()); err != nil {
		return nil, ipc.Errorf(ipc.CodeInvalid, "%s", err.Error())
	}
	return nil, nil
}

func (d *Daemon) handleRunHealth(ctx context.Context, call *ipc.Call) (any, error) {
	d.supervisor.Trigger()
	d.store.AddEvent(ctx, store.LevelInfo, "admin",
		"Requested an immediate health check", 0, call.Actor())
	return nil, nil
}

func (d *Daemon) handleCaptiveLogin(ctx context.Context, call *ipc.Call) (any, error) {
	d.store.AddEvent(ctx, store.LevelInfo, "admin",
		"Requested a captive portal login", 0, call.Actor())
	d.supervisor.Trigger()
	return nil, nil
}

func (d *Daemon) handleLabelClient(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		MAC   string `json:"mac"`
		Label string `json:"label"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if err := d.store.LabelClient(ctx, params.MAC, params.Label, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return nil, nil
}

// handleSelectUplink brings up one of the configured uplink profiles.
//
// The method has been in the registry since the beginning with no handler
// behind it, so the console could scan and see a better access point and then
// had to tell the operator to go and edit site.toml.
//
// Only names from the configuration are accepted. The profile name reaches
// nmcli as an argument, and taking an arbitrary one would let the console
// name any connection on the host — including ones this router did not create.
func (d *Daemon) handleSelectUplink(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Profile string `json:"profile"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	var known bool
	for _, profile := range d.cfg.Uplink.Profiles {
		if profile.Name == params.Profile {
			known = true
			break
		}
	}
	if !known {
		return nil, ipc.Errorf(ipc.CodeNotFound,
			"%q is not a configured uplink profile", params.Profile)
	}

	// Bounded because nmcli blocks until the association succeeds or times
	// out, and a failed association on this uplink can take a while.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	output, err := exec.CommandContext(ctx, "nmcli",
		"connection", "up", params.Profile).CombinedOutput()
	if err != nil {
		d.store.AddEvent(ctx, store.LevelWarning, "uplink",
			"Could not switch to "+params.Profile+": "+strings.TrimSpace(string(output)),
			0, call.Actor())
		return nil, ipc.Errorf(ipc.CodeUnavailable,
			"could not bring up %s: %s", params.Profile, strings.TrimSpace(string(output)))
	}

	d.store.AddEvent(ctx, store.LevelInfo, "uplink",
		"Switched the uplink to "+params.Profile, 0, call.Actor())
	return map[string]bool{"ok": true}, nil
}

// handleBlockClient denies or restores a device's access beyond the router.
//
// The packet filter reads the blocked list while rendering its ruleset and the
// ruleset digest covers it, so re-applying is what makes the change take
// effect — there is no separate path that pushes a single address, and so no
// way for the kernel and the database to drift apart.
func (d *Daemon) handleBlockClient(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		MAC     string `json:"mac"`
		Blocked bool   `json:"blocked"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if err := d.store.BlockClient(ctx, params.MAC, params.Blocked, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}

	// Apply now rather than waiting for the next health cycle: an operator
	// blocking a device expects it off the network, not off it within thirty
	// seconds.
	if err := d.supervisor.ReapplyRuleset(ctx); err != nil {
		d.log.Error("applying the ruleset after a block change", "error", err)
		return nil, ipc.Errorf(ipc.CodeUnavailable,
			"the device was recorded but the packet filter could not be updated")
	}
	return map[string]bool{"ok": true}, nil
}

// handleClientLimits sets a device's own daily allowance.
//
// A null limit restores the site default; zero, or the uncapped switch, takes
// the device out of the cap entirely.
func (d *Daemon) handleClientLimits(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		MAC      string `json:"mac"`
		Limit    *int64 `json:"limit"`
		Uncapped bool   `json:"uncapped"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if err := d.store.SetClientLimits(
		ctx, params.MAC, params.Limit, params.Uncapped, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}

	// Same reasoning as blocking: raising an allowance should let the device
	// back on now, and lowering one below what it has already spent should take
	// it off now. Both are the ruleset, so both need it re-applied.
	if err := d.supervisor.ReapplyRuleset(ctx); err != nil {
		d.log.Error("applying the ruleset after an allowance change", "error", err)
		return nil, ipc.Errorf(ipc.CodeUnavailable,
			"the allowance was recorded but the packet filter could not be updated")
	}
	return map[string]bool{"ok": true}, nil
}

// handleClientRates caps a device's speed. Null or zero lifts a direction's
// cap.
func (d *Daemon) handleClientRates(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		MAC  string `json:"mac"`
		Down *int64 `json:"down"`
		Up   *int64 `json:"up"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	for _, rate := range []*int64{params.Down, params.Up} {
		// tc can't shape below a few kbit, and a cap like that is a typo
		if rate != nil && *rate > 0 && *rate < 64_000 {
			return nil, ipc.Errorf(ipc.CodeInvalid, "a speed cap must be at least 64 kbit/s")
		}
	}
	if err := d.store.SetClientRates(ctx, params.MAC, params.Down, params.Up, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	if err := d.applyShaping(ctx); err != nil {
		d.log.Error("applying shaping after a speed cap change", "error", err)
		return nil, ipc.Errorf(ipc.CodeUnavailable,
			"the speed cap was recorded but the queues could not be updated")
	}
	return map[string]bool{"ok": true}, nil
}

// handleCredentialLimits sets an account's own daily allowance and the
// weekdays its owner needs it themselves.
//
// Nothing is applied here: unlike a device, an account is not enforced by the
// packet filter. The next login pass reads the allowance fresh, and a session
// already running is handed on by the health cycle once its account is spent.
func (d *Daemon) handleCredentialLimits(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID           int64    `json:"id"`
		Limit        *int64   `json:"limit"`
		LowUsageDays []string `json:"low_usage_days"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	days, err := store.ParseDayNames(params.LowUsageDays)
	if err != nil {
		return nil, asInvalid(err)
	}
	if err := d.store.SetCredentialLimits(
		ctx, params.ID, params.Limit, days, call.Actor()); err != nil {
		return nil, asInvalid(err)
	}
	return map[string]bool{"ok": true}, nil
}

// --- authentication methods -------------------------------------------------

// handleAuthVerify checks a password and, on success, issues a session.
//
// The console never sees the stored verifier: it forwards what the user typed
// and receives only a verdict and, if that verdict is favourable, a session
// token. A flaw in the process that terminates TLS therefore cannot leak the
// material an attacker would need offline.
func (d *Daemon) handleAuthVerify(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Password  string `json:"password"`
		TOTP      string `json:"totp"`
		Source    string `json:"source"`
		UserAgent string `json:"user_agent"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	source := store.Clean(params.Source, 64)
	if source == "" {
		source = "unknown"
	}

	// Delay rather than refuse. Refusing after N failures would let anyone
	// reaching the relay lock the operator out of their own router, since
	// every remote request shares one source address.
	if delay := d.limiter.Delay(source); delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	config, err := auth.Load(d.authPath())
	if err != nil {
		if errors.Is(err, auth.ErrNotInitialized) {
			return nil, ipc.Errorf(ipc.CodeUnavailable,
				"no administrator password has been configured")
		}
		return nil, err
	}

	if !config.Verify(params.Password) {
		d.limiter.RecordFailure(source)
		d.store.AddEvent(ctx, store.LevelWarning, "auth",
			"Failed sign-in attempt from "+source, 0, call.Actor())
		return nil, ipc.Errorf(ipc.CodeDenied, "incorrect password")
	}

	if config.TOTPSecret != "" {
		if !auth.VerifyTOTP(config.TOTPSecret, params.TOTP, time.Now()) {
			d.limiter.RecordFailure(source)
			d.store.AddEvent(ctx, store.LevelWarning, "auth",
				"Failed second factor from "+source, 0, call.Actor())
			return nil, ipc.Errorf(ipc.CodeDenied, "incorrect authentication code")
		}
	}

	d.limiter.RecordSuccess(source)

	// Upgrade a verifier written with older, cheaper parameters now that we
	// have the plaintext in hand.
	if config.NeedsRehash() {
		if upgraded, err := auth.Hash(params.Password); err == nil {
			upgraded.TOTPSecret = config.TOTPSecret
			if err := upgraded.Save(d.authPath(), 0); err == nil {
				d.log.Info("upgraded the stored password verifier")
			}
		}
	}

	token, session, err := d.store.CreateSession(ctx,
		d.cfg.Web.SessionTTL.Or(8*time.Hour), source, params.UserAgent)
	if err != nil {
		return nil, err
	}
	d.store.AddEvent(ctx, store.LevelInfo, "auth",
		"Signed in from "+source, 0, call.Actor())

	return map[string]any{
		"token":      token,
		"csrf":       session.CSRFToken,
		"expires_at": session.ExpiresAt,
	}, nil
}

func (d *Daemon) handleSessionNew(ctx context.Context, call *ipc.Call) (any, error) {
	return d.handleAuthVerify(ctx, call)
}

func (d *Daemon) handleSessionCheck(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Token string `json:"token"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	session, err := d.store.LookupSession(ctx, params.Token,
		d.cfg.Web.IdleTimeout.Or(time.Hour))
	if err != nil {
		return nil, ipc.Errorf(ipc.CodeDenied, "the session is not valid")
	}
	return map[string]any{
		"csrf":       session.CSRFToken,
		"expires_at": session.ExpiresAt,
		"created_at": session.CreatedAt,
	}, nil
}

func (d *Daemon) handleSessionEnd(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Token string `json:"token"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	return nil, d.store.RevokeSessionToken(ctx, params.Token)
}

// handleSessionRevoke ends one session, named by the id the sessions listing
// reports. That id is a hash of the token, never the token itself, so listing
// sessions does not hand out the means to impersonate one.
//
// The caller passes its own token so the reply can say whether it just signed
// itself out. Only this package knows how a token maps to an id, and it should
// stay that way — the console would otherwise have to reimplement the hash and
// silently break if it ever changed.
func (d *Daemon) handleSessionRevoke(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}
	if params.ID == "" {
		return nil, ipc.Errorf(ipc.CodeInvalid, "a session id is required")
	}
	if err := d.store.RevokeSession(ctx, params.ID); err != nil {
		return nil, err
	}
	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Signed out one session", 0, call.Actor())
	return map[string]bool{
		"ok":   true,
		"self": params.Token != "" && d.store.SessionID(params.Token) == params.ID,
	}, nil
}

func (d *Daemon) handleSessionEndAll(ctx context.Context, call *ipc.Call) (any, error) {
	count, err := d.store.RevokeAllSessions(ctx)
	if err != nil {
		return nil, err
	}
	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Signed out every session", 0, call.Actor())
	return map[string]int64{"revoked": count}, nil
}

// handleSetPassword changes the administrator password.
func (d *Daemon) handleSetPassword(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	existing, err := auth.Load(d.authPath())
	switch {
	case err == nil:
		// Requiring the current password means a hijacked session cannot
		// lock the real operator out by changing the password.
		if !existing.Verify(params.Current) {
			d.store.AddEvent(ctx, store.LevelWarning, "auth",
				"Password change rejected: the current password was wrong", 0, call.Actor())
			return nil, ipc.Errorf(ipc.CodeDenied, "the current password is incorrect")
		}
	case errors.Is(err, auth.ErrNotInitialized):
		// First-time setup: nothing to verify against.
	default:
		return nil, err
	}

	updated, err := auth.Hash(params.New)
	if err != nil {
		return nil, ipc.Errorf(ipc.CodeInvalid, "%s", err.Error())
	}
	if existing != nil {
		updated.TOTPSecret = existing.TOTPSecret
	}
	if err := updated.Save(d.authPath(), 0); err != nil {
		return nil, err
	}

	// Every existing session was issued against the old password. A stolen
	// session must not outlive the credential rotation meant to stop it.
	revoked, _ := d.store.RevokeAllSessions(ctx)
	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Changed the administrator password", 0, call.Actor())

	return map[string]int64{"sessions_revoked": revoked}, nil
}

// --- second factor ----------------------------------------------------------

// pendingTOTP is an enrolment that has been started but not yet proved.
//
// The secret is deliberately not written to disk until the operator has
// produced a code from it. Saving on begin would lock the account behind a
// factor that might have been mistyped into the authenticator, or scanned by
// nothing at all — and recovering from that means editing auth.json by hand on
// the router.
type pendingTOTP struct {
	secret  string
	expires time.Time
}

const totpEnrolmentWindow = 10 * time.Minute

// handleTOTPBegin starts enrolment and returns the secret to display.
//
// The current password is required. A session is not enough: adding a factor
// with only a stolen cookie would let an attacker lock the real operator out
// of their own console.
func (d *Daemon) handleTOTPBegin(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Password string `json:"password"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	config, err := auth.Load(d.authPath())
	if err != nil {
		return nil, err
	}
	if !config.Verify(params.Password) {
		d.store.AddEvent(ctx, store.LevelWarning, "auth",
			"Two-factor enrolment rejected: the password was wrong", 0, call.Actor())
		return nil, ipc.Errorf(ipc.CodeDenied, "the password is incorrect")
	}
	if config.TOTPSecret != "" {
		return nil, ipc.Errorf(ipc.CodeInvalid,
			"a second factor is already enrolled; remove it first")
	}

	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		return nil, err
	}

	d.totpMu.Lock()
	d.totpPending = &pendingTOTP{secret: secret, expires: time.Now().Add(totpEnrolmentWindow)}
	d.totpMu.Unlock()

	return map[string]string{
		"secret": secret,
		"uri":    auth.TOTPURI(secret, d.cfg.Router.Hostname, "pi-router"),
	}, nil
}

// handleTOTPConfirm proves the operator can generate codes, then stores the
// secret.
func (d *Daemon) handleTOTPConfirm(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Code string `json:"code"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	d.totpMu.Lock()
	pending := d.totpPending
	d.totpMu.Unlock()

	if pending == nil || time.Now().After(pending.expires) {
		return nil, ipc.Errorf(ipc.CodeInvalid,
			"enrolment has not been started, or it expired; start again")
	}
	if !auth.VerifyTOTP(pending.secret, params.Code, time.Now()) {
		return nil, ipc.Errorf(ipc.CodeDenied, "that code is not valid")
	}

	config, err := auth.Load(d.authPath())
	if err != nil {
		return nil, err
	}
	config.TOTPSecret = pending.secret
	if err := config.Save(d.authPath(), 0); err != nil {
		return nil, err
	}

	d.totpMu.Lock()
	d.totpPending = nil
	d.totpMu.Unlock()

	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Enrolled a second factor", 0, call.Actor())
	return map[string]bool{"ok": true}, nil
}

// handleTOTPDisable removes the second factor.
//
// Both the password and a current code are required: a stolen session must not
// be able to strip the factor that is protecting the account from it.
func (d *Daemon) handleTOTPDisable(ctx context.Context, call *ipc.Call) (any, error) {
	var params struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := call.Bind(&params); err != nil {
		return nil, err
	}

	config, err := auth.Load(d.authPath())
	if err != nil {
		return nil, err
	}
	if config.TOTPSecret == "" {
		return nil, ipc.Errorf(ipc.CodeInvalid, "no second factor is enrolled")
	}
	if !config.Verify(params.Password) ||
		!auth.VerifyTOTP(config.TOTPSecret, params.Code, time.Now()) {
		d.store.AddEvent(ctx, store.LevelWarning, "auth",
			"Two-factor removal rejected", 0, call.Actor())
		return nil, ipc.Errorf(ipc.CodeDenied, "the password or code is incorrect")
	}

	config.TOTPSecret = ""
	if err := config.Save(d.authPath(), 0); err != nil {
		return nil, err
	}

	d.store.AddEvent(ctx, store.LevelWarning, "auth",
		"Removed the second factor", 0, call.Actor())
	return map[string]bool{"ok": true}, nil
}

// --- privileged methods -----------------------------------------------------

func (d *Daemon) handleBackup(ctx context.Context, call *ipc.Call) (any, error) {
	path, err := d.Backup(ctx)
	if err != nil {
		return nil, err
	}
	d.store.AddEvent(ctx, store.LevelInfo, "admin",
		"Backed up the database", 0, call.Actor())
	return map[string]string{"path": path}, nil
}

// backupQuietly takes a backup without failing the caller if it cannot.
//
// A backup failure must not block an operator from fixing a credential: the
// change is the urgent thing, the backup is insurance.
func (d *Daemon) backupQuietly(ctx context.Context) {
	if _, err := d.Backup(ctx); err != nil {
		d.log.Warn("could not back up the database before a change", "error", err)
	}
}

// asInvalid maps store errors onto protocol codes so the console can respond
// with a meaningful status rather than a blanket failure.
func asInvalid(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return ipc.Errorf(ipc.CodeNotFound, "%s", err.Error())
	}
	var coded *ipc.Error
	if errors.As(err, &coded) {
		return err
	}
	// Everything the store rejects is a violated invariant with a message
	// written for a human — "at least one credential must remain enabled" —
	// so surfacing it verbatim is both safe and useful.
	return ipc.Errorf(ipc.CodeInvalid, "%s", err.Error())
}
