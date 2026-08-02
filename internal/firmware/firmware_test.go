package firmware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

// fakeRunner records commands and can be told to fail specific ones.
type fakeRunner struct {
	mu       sync.Mutex
	calls    []string
	outputs  map[string]string
	failures map[string]error
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{outputs: map[string]string{}, failures: map[string]error{}}
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, key)
	if err, ok := r.failures[key]; ok {
		return nil, err
	}
	for prefix, err := range r.failures {
		if strings.HasPrefix(key, prefix) {
			return nil, err
		}
	}
	for prefix, output := range r.outputs {
		if strings.HasPrefix(key, prefix) {
			return []byte(output), nil
		}
	}
	return nil, nil
}

func (r *fakeRunner) ran(substring string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if strings.Contains(call, substring) {
			return true
		}
	}
	return false
}

// setup builds a manager over a temporary filesystem.
func setup(t *testing.T) (*Manager, *fakeRunner, string, string) {
	t.Helper()

	root := t.TempDir()
	payloadDir := filepath.Join(root, "payload")
	targetDir := filepath.Join(root, "lib", "firmware")
	stateDir := filepath.Join(root, "state")
	for _, dir := range []string{payloadDir, targetDir, stateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	replacement := []byte("replacement firmware blob")
	if err := os.WriteFile(filepath.Join(payloadDir, "radio.bin"), replacement, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(replacement)

	target := filepath.Join(targetDir, "radio.bin")
	if err := os.WriteFile(target, []byte("distribution firmware blob"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{}
	cfg.Uplink.Interface = "wlan0"
	cfg.Paths.StateDir = stateDir
	cfg.Firmware.Manage = true
	cfg.Firmware.Files = []config.FirmwareFile{{
		Target:       target,
		Source:       "radio.bin",
		SHA256:       hex.EncodeToString(digest[:]),
		DivertSuffix: ".distro-package",
	}}

	runner := newFakeRunner()
	return New(cfg, payloadDir, runner), runner, target, payloadDir
}

func TestApplyInstallsAndDiverts(t *testing.T) {
	manager, runner, target, _ := setup(t)

	if err := manager.Apply(t.Context()); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "replacement firmware blob" {
		t.Errorf("target content = %q", content)
	}

	// --rename is what makes the change survive a package upgrade: without it
	// the next firmware package update silently overwrites the replacement.
	if !runner.ran("dpkg-divert --add --rename") {
		t.Errorf("expected a renaming diversion, got %v", runner.calls)
	}

	// A timestamped copy independent of the diversion, so recovery is
	// possible even if dpkg state is lost.
	matches, _ := filepath.Glob(target + ".pre-pi-router-*")
	if len(matches) != 1 {
		t.Errorf("expected one timestamped backup, found %v", matches)
	}
	backup, _ := os.ReadFile(matches[0])
	if string(backup) != "distribution firmware blob" {
		t.Errorf("backup content = %q", backup)
	}
}

func TestApplyRefusesWrongDigest(t *testing.T) {
	manager, _, target, payloadDir := setup(t)

	// Corrupt the payload after the digest was recorded.
	if err := os.WriteFile(filepath.Join(payloadDir, "radio.bin"),
		[]byte("tampered blob"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := manager.Apply(t.Context())
	if err == nil {
		t.Fatal("expected Apply to refuse a payload that does not match its digest")
	}
	if !strings.Contains(err.Error(), "refusing to install") {
		t.Errorf("error = %v", err)
	}

	// Nothing may have been touched: installing an unverified blob into the
	// path the kernel loads at boot is the mistake that needs physical access
	// to undo.
	content, _ := os.ReadFile(target)
	if string(content) != "distribution firmware blob" {
		t.Errorf("the target was modified despite the digest mismatch: %q", content)
	}
}

func TestApplyVerifiesEveryFileBeforeTouchingAny(t *testing.T) {
	manager, _, target, payloadDir := setup(t)

	// A second file whose payload is missing entirely.
	manager.cfg.Firmware.Files = append(manager.cfg.Firmware.Files, config.FirmwareFile{
		Target:       filepath.Join(filepath.Dir(target), "other.bin"),
		Source:       "absent.bin",
		SHA256:       strings.Repeat("0", 64),
		DivertSuffix: ".distro-package",
	})

	if err := manager.Apply(t.Context()); err == nil {
		t.Fatal("expected Apply to fail")
	}

	// The first file must be untouched: a half-applied firmware set is worse
	// than none, because it is neither the old configuration nor the new one.
	content, _ := os.ReadFile(target)
	if string(content) != "distribution firmware blob" {
		t.Errorf("the first target was modified before validation completed: %q", content)
	}
	_ = payloadDir
}

func TestStatusReportsReplacementState(t *testing.T) {
	manager, runner, target, _ := setup(t)

	statuses, err := manager.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Matches {
		t.Error("the distribution file should not match the replacement digest")
	}

	runner.outputs["dpkg-divert --list"] =
		"local diversion of " + target + " to " + target + ".distro-package\n"
	if err := manager.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}

	statuses, err = manager.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !statuses[0].Installed || !statuses[0].Matches || !statuses[0].Diverted {
		t.Errorf("status = %+v, want installed, matching, and diverted", statuses[0])
	}

	applied, err := manager.Applied(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !applied {
		t.Error("Applied should be true once every file is in place")
	}
}

func TestArmWritesMarkerAndEnablesTimer(t *testing.T) {
	manager, runner, _, _ := setup(t)
	manager.cfg.Firmware.ConfirmWindow.Duration = 4 * time.Minute

	if err := manager.Arm(t.Context(), "harsh"); err != nil {
		t.Fatalf("Arm: %v", err)
	}

	pending, err := manager.PendingChange()
	if err != nil {
		t.Fatal(err)
	}
	if pending == nil {
		t.Fatal("no pending change was recorded")
	}
	if pending.Actor != "harsh" || pending.Uplink != "wlan0" {
		t.Errorf("pending = %+v", pending)
	}
	if pending.Deadline <= pending.AppliedAt {
		t.Error("the deadline should be after the applied time")
	}

	if !runner.ran("systemctl enable " + RollbackUnit) {
		t.Errorf("the rollback timer was not armed: %v", runner.calls)
	}
}

func TestArmFailureLeavesNoMarker(t *testing.T) {
	manager, runner, _, _ := setup(t)
	runner.failures["systemctl enable"] = os.ErrPermission

	if err := manager.Arm(t.Context(), "harsh"); err == nil {
		t.Fatal("expected Arm to fail")
	}

	// A marker without a timer is the worst of both worlds: the system thinks
	// a confirmation is owed but nothing will ever revert.
	pending, _ := manager.PendingChange()
	if pending != nil {
		t.Error("a failed Arm must not leave a pending marker behind")
	}
}

func TestCheckConfirmsWhenUplinkReturns(t *testing.T) {
	manager, runner, _, _ := setup(t)
	if err := manager.Arm(t.Context(), "harsh"); err != nil {
		t.Fatal(err)
	}

	result, err := manager.Check(t.Context(), func(context.Context, string) (bool, string) {
		return true, "associated to AP1207 on channel 165"
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Confirmed || result.Reverted {
		t.Errorf("result = %+v, want confirmed and not reverted", result)
	}
	if !runner.ran("systemctl disable " + RollbackUnit) {
		t.Error("the rollback timer should be disarmed on confirmation")
	}
	if pending, _ := manager.PendingChange(); pending != nil {
		t.Error("the marker should be cleared after confirmation")
	}
}

func TestCheckRevertsAndRebootsWhenUplinkStaysDown(t *testing.T) {
	manager, runner, target, _ := setup(t)
	runner.outputs["dpkg-divert --list"] =
		"local diversion of " + target + " to " + target + ".distro-package\n"

	if err := manager.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Arm(t.Context(), "harsh"); err != nil {
		t.Fatal(err)
	}

	result, err := manager.Check(t.Context(), func(context.Context, string) (bool, string) {
		return false, "the radio is not associated with any access point"
	})
	if err != nil {
		t.Fatal(err)
	}

	if !result.Reverted || result.Confirmed {
		t.Errorf("result = %+v, want reverted and not confirmed", result)
	}
	if !runner.ran("dpkg-divert --remove --rename") {
		t.Errorf("the diversion should be removed: %v", runner.calls)
	}
	if !runner.ran("systemctl reboot") {
		t.Error("the router should reboot into the restored firmware")
	}

	// The marker must be gone before the reboot, or firmware that is broken
	// for an unrelated reason puts the router into a reboot loop.
	if pending, _ := manager.PendingChange(); pending != nil {
		t.Error("the marker should be cleared before rebooting")
	}
}

func TestCheckWithoutPendingChangeDoesNothing(t *testing.T) {
	manager, runner, _, _ := setup(t)

	result, err := manager.Check(t.Context(), func(context.Context, string) (bool, string) {
		t.Error("the uplink must not be probed when nothing is pending")
		return false, ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Pending {
		t.Error("no change should be reported as pending")
	}
	if runner.ran("systemctl reboot") {
		t.Fatal("an unprompted reboot")
	}
}

func TestRevertRestoresDistributionFirmware(t *testing.T) {
	manager, runner, target, _ := setup(t)
	runner.outputs["dpkg-divert --list"] =
		"local diversion of " + target + " to " + target + ".distro-package\n"

	if err := manager.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Revert(t.Context()); err != nil {
		t.Fatalf("Revert: %v", err)
	}

	// The replacement must be removed before undiverting, since dpkg-divert
	// refuses to move the original back over an existing file.
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("the replacement should have been removed before undiverting")
	}
	if !runner.ran("dpkg-divert --remove --rename") {
		t.Errorf("calls = %v", runner.calls)
	}
}

func TestApplyRefusesWhenDisabled(t *testing.T) {
	manager, _, _, _ := setup(t)
	manager.cfg.Firmware.Manage = false

	if err := manager.Apply(t.Context()); err == nil {
		t.Fatal("expected Apply to refuse when management is disabled")
	}
}

func TestUnreadableMarkerStillCountsAsPending(t *testing.T) {
	manager, _, _, _ := setup(t)
	if err := os.WriteFile(manager.markerPath(), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Treating a corrupt marker as "nothing pending" would silently disarm the
	// safety net at the moment it matters most.
	pending, err := manager.PendingChange()
	if err != nil {
		t.Fatal(err)
	}
	if pending == nil {
		t.Error("a corrupt marker must still be treated as a pending change")
	}
}
