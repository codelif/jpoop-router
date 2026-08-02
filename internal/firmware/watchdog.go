package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/codelif/pi-router/internal/telemetry"
)

// Pending records a firmware change awaiting confirmation.
type Pending struct {
	AppliedAt int64  `json:"applied_at"`
	Deadline  int64  `json:"deadline"`
	Actor     string `json:"actor"`
	Uplink    string `json:"uplink"`
}

// markerPath is where the pending record lives.
//
// It sits in the state directory, not the runtime directory: the whole point
// is that it survives the reboot the firmware change requires.
func (m *Manager) markerPath() string {
	return filepath.Join(m.cfg.Paths.StateDir, PendingMarker)
}

// Arm records that a firmware change is provisional and starts the rollback
// timer that will undo it unless confirmed.
//
// This is a confirmed-commit, the same pattern a careful operator uses for a
// remote firewall change: make the change, and have the system undo it on its
// own if you do not come back and say it worked. Without it, firmware the
// radio cannot load means a router that needs physical access to recover — and
// on a headless machine reached over that very radio, that can mean a trip
// across campus.
func (m *Manager) Arm(ctx context.Context, actor string) error {
	window := m.cfg.Firmware.ConfirmWindow.Or(5 * time.Minute)

	pending := Pending{
		AppliedAt: time.Now().Unix(),
		Deadline:  time.Now().Add(window).Unix(),
		Actor:     actor,
		Uplink:    m.cfg.Uplink.Interface,
	}
	encoded, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.cfg.Paths.StateDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(m.markerPath(), append(encoded, '\n'), 0o600); err != nil {
		return fmt.Errorf("firmware: recording the pending change: %w", err)
	}

	// The timer is enabled but not started: it fires OnBootSec after the
	// reboot, which is exactly when we need to judge whether the new firmware
	// works. Arming it before the reboot means a crash between here and the
	// reboot still leaves the safety net in place.
	if _, err := m.runner.Run(ctx, "systemctl", "enable", RollbackUnit); err != nil {
		os.Remove(m.markerPath())
		return fmt.Errorf("firmware: arming the rollback timer: %w", err)
	}
	return nil
}

// PendingChange returns the awaiting confirmation, if any.
func (m *Manager) PendingChange() (*Pending, error) {
	data, err := os.ReadFile(m.markerPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending Pending
	if err := json.Unmarshal(data, &pending); err != nil {
		// An unreadable marker still means a change is pending; treating it as
		// absent would silently disarm the safety net.
		return &Pending{}, nil
	}
	return &pending, nil
}

// Confirm accepts a pending firmware change and disarms the rollback.
func (m *Manager) Confirm(ctx context.Context) error {
	pending, err := m.PendingChange()
	if err != nil {
		return err
	}
	if pending == nil {
		return nil
	}

	if _, err := m.runner.Run(ctx, "systemctl", "disable", RollbackUnit); err != nil {
		return fmt.Errorf("firmware: disarming the rollback timer: %w", err)
	}
	if err := os.Remove(m.markerPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// CheckResult is the verdict of a post-boot firmware check.
type CheckResult struct {
	Pending   bool   `json:"pending"`
	Healthy   bool   `json:"healthy"`
	Reason    string `json:"reason"`
	Reverted  bool   `json:"reverted"`
	Confirmed bool   `json:"confirmed"`
}

// UplinkProbe reports whether the wireless uplink is usable.
type UplinkProbe func(ctx context.Context, iface string) (ok bool, detail string)

// DefaultUplinkProbe judges the uplink by whether it is associated to an
// access point and has an address.
//
// Association is the right test for a firmware change specifically: firmware
// that fails to load, or that has lost the channels the configured access
// point uses, cannot associate at all. Reachability of the wider internet is a
// separate concern with many other causes, and using it here would revert
// perfectly good firmware because a campus portal was down.
func DefaultUplinkProbe(ctx context.Context, iface string) (bool, string) {
	reader, err := telemetry.NewWirelessReader()
	if err != nil {
		return false, "the wireless subsystem is unavailable: " + err.Error()
	}
	defer reader.Close()

	// Firmware loads and the supplicant associates over several seconds;
	// judging immediately would revert firmware that was about to work.
	deadline := time.Now().Add(90 * time.Second)
	var lastDetail string

	for time.Now().Before(deadline) {
		state, err := reader.Read(iface)
		switch {
		case err != nil:
			lastDetail = "the uplink interface is not present: " + err.Error()
		case !state.Connected:
			lastDetail = "the radio is not associated with any access point"
		case state.Address == "":
			lastDetail = "associated to " + state.SSID + " but no address was assigned"
		default:
			return true, fmt.Sprintf("associated to %s on channel %d at %d dBm",
				state.SSID, state.Channel, state.SignalDBm)
		}

		select {
		case <-ctx.Done():
			return false, lastDetail
		case <-time.After(3 * time.Second):
		}
	}
	return false, lastDetail
}

// Check runs the post-boot verdict: confirm the change if the uplink came
// back, revert and reboot if it did not.
func (m *Manager) Check(ctx context.Context, probe UplinkProbe) (CheckResult, error) {
	pending, err := m.PendingChange()
	if err != nil {
		return CheckResult{}, err
	}
	if pending == nil {
		return CheckResult{Pending: false, Healthy: true, Reason: "no firmware change is pending"}, nil
	}

	if probe == nil {
		probe = DefaultUplinkProbe
	}
	iface := pending.Uplink
	if iface == "" {
		iface = m.cfg.Uplink.Interface
	}

	healthy, detail := probe(ctx, iface)
	if healthy {
		if err := m.Confirm(ctx); err != nil {
			return CheckResult{Pending: true, Healthy: true, Reason: detail}, err
		}
		return CheckResult{
			Pending:   true,
			Healthy:   true,
			Confirmed: true,
			Reason:    detail,
		}, nil
	}

	// The uplink did not come back. Undo the change and reboot into the
	// firmware that was working before.
	result := CheckResult{Pending: true, Healthy: false, Reason: detail}

	if err := m.Revert(ctx); err != nil {
		return result, fmt.Errorf("firmware: the uplink failed and the revert also failed: %w", err)
	}
	result.Reverted = true

	// Remove the marker before rebooting, so a firmware that is broken for a
	// different reason cannot put the router into a reboot loop.
	os.Remove(m.markerPath())
	m.runner.Run(ctx, "systemctl", "disable", RollbackUnit)

	if _, err := m.runner.Run(ctx, "systemctl", "reboot"); err != nil {
		return result, fmt.Errorf(
			"firmware: reverted, but the reboot failed; reboot manually to load it: %w", err)
	}
	return result, nil
}
