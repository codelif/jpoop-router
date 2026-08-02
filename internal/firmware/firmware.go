// Package firmware manages replacement wireless firmware.
//
// Some vendor firmware ships a regulatory table more restrictive than the
// regulator actually requires, disabling channels that are perfectly legal in
// the configured country. Replacing it can be the difference between a usable
// uplink and a crawling one — see docs/firmware-in-5ghz.md.
//
// It is also the single most dangerous thing this software does. Firmware the
// radio cannot load means no wireless at all, on a machine that is usually
// reached over that same wireless. Every operation here is therefore built
// around one idea: the change is provisional until the router proves it still
// works, and reverts itself if it cannot.
package firmware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

// PendingMarker is written before the reboot that activates new firmware. Its
// presence is what tells the post-boot check that a confirmation is owed.
const PendingMarker = "firmware-pending"

// RollbackUnit is the timer armed to revert unconfirmed firmware.
const RollbackUnit = "pi-router-firmware-rollback.timer"

// Manager applies and reverts firmware.
type Manager struct {
	cfg    *config.Config
	runner Runner
	// PayloadDir holds the replacement files, as shipped by the package.
	PayloadDir string
}

// Runner executes a command.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return output, fmt.Errorf("%s: %s", name, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return output, fmt.Errorf("%s: %w", name, err)
	}
	return output, nil
}

// New builds a firmware manager.
func New(cfg *config.Config, payloadDir string, runner Runner) *Manager {
	if runner == nil {
		runner = ExecRunner{}
	}
	if payloadDir == "" {
		payloadDir = "/usr/share/pi-router/firmware"
	}
	return &Manager{cfg: cfg, runner: runner, PayloadDir: payloadDir}
}

// FileStatus describes one managed firmware file.
type FileStatus struct {
	Target      string `json:"target"`
	Installed   bool   `json:"installed"`
	Diverted    bool   `json:"diverted"`
	ActualSHA   string `json:"actual_sha256,omitempty"`
	ExpectedSHA string `json:"expected_sha256"`
	Matches     bool   `json:"matches"`
	Note        string `json:"note,omitempty"`
}

// Status reports the state of every managed file.
func (m *Manager) Status(ctx context.Context) ([]FileStatus, error) {
	statuses := make([]FileStatus, 0, len(m.cfg.Firmware.Files))

	diversions, err := m.diversions(ctx)
	if err != nil {
		return nil, err
	}

	for _, file := range m.cfg.Firmware.Files {
		status := FileStatus{
			Target:      file.Target,
			ExpectedSHA: file.SHA256,
			Diverted:    diversions[file.Target],
		}

		sum, err := fileSHA256(file.Target)
		switch {
		case err == nil:
			status.Installed = true
			status.ActualSHA = sum
			status.Matches = strings.EqualFold(sum, file.SHA256)
			if !status.Matches {
				status.Note = "the installed file is not the expected replacement"
			}
		case errors.Is(err, os.ErrNotExist):
			status.Note = "not present"
		default:
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// Applied reports whether every managed file is in place and correct.
func (m *Manager) Applied(ctx context.Context) (bool, error) {
	statuses, err := m.Status(ctx)
	if err != nil {
		return false, err
	}
	if len(statuses) == 0 {
		return false, nil
	}
	for _, status := range statuses {
		if !status.Installed || !status.Matches || !status.Diverted {
			return false, nil
		}
	}
	return true, nil
}

// Apply installs the replacement firmware under dpkg diversions.
//
// Nothing is moved until every replacement has been verified against its
// recorded digest. Installing an unverified blob into the path the kernel
// loads at boot is precisely the mistake that requires physical access to undo.
func (m *Manager) Apply(ctx context.Context) error {
	if !m.cfg.Firmware.Manage {
		return errors.New("firmware: management is disabled in the configuration")
	}
	if len(m.cfg.Firmware.Files) == 0 {
		return errors.New("firmware: no files are configured")
	}

	// Verify everything first.
	payloads := make(map[string]string, len(m.cfg.Firmware.Files))
	for _, file := range m.cfg.Firmware.Files {
		source := filepath.Join(m.PayloadDir, file.Source)
		sum, err := fileSHA256(source)
		if err != nil {
			return fmt.Errorf("firmware: reading %s: %w", source, err)
		}
		if !strings.EqualFold(sum, file.SHA256) {
			return fmt.Errorf(
				"firmware: %s has digest %s but the configuration expects %s; refusing to install it",
				source, sum, file.SHA256)
		}
		payloads[file.Target] = source
	}

	diversions, err := m.diversions(ctx)
	if err != nil {
		return err
	}

	stamp := time.Now().Format("20060102-150405")

	for _, file := range m.cfg.Firmware.Files {
		// A timestamped copy of whatever is currently in place, independent of
		// the diversion, so recovery is possible even if dpkg state is lost.
		if _, err := os.Stat(file.Target); err == nil {
			backup := fmt.Sprintf("%s.pre-pi-router-%s", file.Target, stamp)
			if err := copyFile(file.Target, backup); err != nil {
				return fmt.Errorf("firmware: backing up %s: %w", file.Target, err)
			}
		}

		if !diversions[file.Target] {
			// --rename moves the distribution's file aside in the same step,
			// so the package manager stops owning the path and future package
			// upgrades cannot silently overwrite the replacement.
			_, err := m.runner.Run(ctx, "dpkg-divert", "--add", "--rename",
				"--divert", file.Target+file.DivertSuffix, file.Target)
			if err != nil {
				return fmt.Errorf("firmware: diverting %s: %w", file.Target, err)
			}
		}

		if err := copyFile(payloads[file.Target], file.Target); err != nil {
			return fmt.Errorf("firmware: installing %s: %w", file.Target, err)
		}
		if err := os.Chmod(file.Target, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Revert restores the distribution's firmware.
func (m *Manager) Revert(ctx context.Context) error {
	diversions, err := m.diversions(ctx)
	if err != nil {
		return err
	}

	var problems []string
	for _, file := range m.cfg.Firmware.Files {
		// Remove our replacement first: dpkg-divert --remove --rename will
		// refuse to move the original back over an existing file.
		if err := os.Remove(file.Target); err != nil && !errors.Is(err, os.ErrNotExist) {
			problems = append(problems, fmt.Sprintf("removing %s: %v", file.Target, err))
			continue
		}
		if !diversions[file.Target] {
			continue
		}
		_, err := m.runner.Run(ctx, "dpkg-divert", "--remove", "--rename", file.Target)
		if err != nil {
			problems = append(problems, fmt.Sprintf("undiverting %s: %v", file.Target, err))
		}
	}

	if len(problems) > 0 {
		return fmt.Errorf("firmware: revert was incomplete: %s", strings.Join(problems, "; "))
	}
	return nil
}

// diversions returns which managed targets currently have a dpkg diversion.
func (m *Manager) diversions(ctx context.Context) (map[string]bool, error) {
	output, err := m.runner.Run(ctx, "dpkg-divert", "--list")
	if err != nil {
		// A system without dpkg simply has no diversions; that is not an error
		// worth failing status reporting over.
		return map[string]bool{}, nil
	}

	present := map[string]bool{}
	for line := range strings.SplitSeq(string(output), "\n") {
		for _, file := range m.cfg.Firmware.Files {
			// The listing reads "diversion of <target> to <replacement> by <pkg>".
			if strings.Contains(line, " of "+file.Target+" to ") {
				present[file.Target] = true
			}
		}
	}
	return present, nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// copyFile writes source over destination atomically.
func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()

	temp, err := os.CreateTemp(filepath.Dir(destination), ".firmware-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)

	if _, err := io.Copy(temp, in); err != nil {
		temp.Close()
		return err
	}
	// Firmware is loaded by the kernel at boot; a copy still sitting in the
	// page cache when power is lost would be loaded as a truncated blob.
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return err
	}
	return os.Rename(name, destination)
}
