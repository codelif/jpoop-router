package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/codelif/pi-router/internal/auth"
	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/converge"
	"github.com/codelif/pi-router/internal/firmware"
	"github.com/codelif/pi-router/internal/store"
)

// requireRoot guards operations that invoke privileged tooling.
//
// Only used where root is genuinely required regardless of configuration —
// nmcli, dpkg-divert, systemctl. Commands that merely read or write files
// under the configured paths are left to the filesystem to authorise, so they
// remain usable against a non-system configuration for testing and recovery.
func requireRoot(action string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("%s needs root; try: sudo routerctl %s", action, action)
	}
	return nil
}

// hintPermission turns a bare permission error into an actionable one.
func hintPermission(action string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		return fmt.Errorf("%w\n\nThis needs root; try: sudo routerctl %s", err, action)
	}
	return err
}

func cmdConverge(ctx context.Context, opts options) error {
	dryRun := slices.Contains(opts.args, "--dry-run") || slices.Contains(opts.args, "-n")

	if !dryRun {
		if err := requireRoot("converge"); err != nil {
			return err
		}
	}

	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}
	secretsPath := cfg.Paths.Secrets
	if opts.secretsPath != "" {
		secretsPath = opts.secretsPath
	}
	secrets, err := config.LoadSecrets(secretsPath)
	if err != nil {
		return fmt.Errorf("converge needs the secrets file: %w", err)
	}

	converger := converge.New(cfg, secrets, nil)
	converger.DryRun = dryRun

	plan, err := converger.Run(ctx)
	if err != nil {
		return err
	}

	if opts.jsonOut {
		return printJSON(plan.Changes)
	}

	pending := plan.Pending()
	if len(pending) == 0 {
		fmt.Println("already converged; nothing to change")
		return nil
	}

	verb := "would"
	if !dryRun {
		verb = "did"
	}
	for _, change := range pending {
		marker := "·"
		switch {
		case change.Err != nil:
			marker = "✗"
		case change.Applied:
			marker = "✓"
		}
		fmt.Printf("%s %-8s %-34s %s\n", marker, change.Action, change.Resource, change.Detail)
		if change.Err != nil {
			fmt.Printf("           %v\n", change.Err)
		}
	}

	if failed := plan.Failed(); len(failed) > 0 {
		return fmt.Errorf("%d of %d changes failed", len(failed), len(pending))
	}
	fmt.Printf("\n%d changes %s apply\n", len(pending), verb)

	if !dryRun {
		fmt.Println("run `routerctl health` to re-evaluate, or reboot to apply uplink changes")
	}
	return nil
}

func cmdBackup(ctx context.Context, opts options) error {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}

	database, err := openStore(cfg)
	if err != nil {
		return hintPermission("backup", err)
	}
	defer database.Close()

	path, err := backupDatabase(ctx, database, cfg)
	if err != nil {
		return hintPermission("backup", err)
	}
	fmt.Println(path)
	return nil
}

func cmdMigrate(ctx context.Context, opts options) error {
	var (
		source string
		dryRun bool
	)
	for _, arg := range opts.args {
		switch {
		case arg == "--dry-run" || arg == "-n":
			dryRun = true
		case !strings.HasPrefix(arg, "-"):
			source = arg
		}
	}
	if source == "" {
		return errors.New("migrate needs the path to the previous database, " +
			"typically /var/lib/pi-router/router.db")
	}
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}
	if source == cfg.Paths.Database {
		return fmt.Errorf(
			"the source and destination are the same file (%s); "+
				"move the previous database aside first", source)
	}

	database, err := openStore(cfg)
	if err != nil {
		return hintPermission("migrate", err)
	}
	defer database.Close()

	report, err := database.ImportLegacy(ctx, source, dryRun)
	if err != nil {
		return hintPermission("migrate", err)
	}

	if opts.jsonOut {
		return printJSON(report)
	}

	verb := "imported"
	if dryRun {
		verb = "would import"
	}
	fmt.Printf("%s %d credentials, %d usage rows, %d events, %d runtime values\n",
		verb, report.Credentials, report.UsageRows, report.Events, report.RuntimeKeys)
	for _, warning := range report.Warnings {
		fmt.Println("warning:", warning)
	}
	if dryRun {
		fmt.Println("\nnothing was written; re-run without --dry-run to apply")
	} else {
		fmt.Println("\ncredential IDs were preserved, so usage history stays attributed")
	}
	return nil
}

func cmdPasswd(ctx context.Context, opts options) error {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}

	password, err := readPassword("New administrator password: ")
	if err != nil {
		return err
	}
	confirm, err := readPassword("Confirm password: ")
	if err != nil {
		return err
	}
	if password != confirm {
		return errors.New("the passwords do not match")
	}
	if err := auth.ValidatePassword(password); err != nil {
		return err
	}

	// Preserve an enrolled second factor: changing a password is not a reason
	// to silently drop it.
	var existingTOTP string
	if existing, err := auth.Load(cfg.Paths.AuthFile); err == nil {
		existingTOTP = existing.TOTPSecret
	}

	updated, err := auth.Hash(password)
	if err != nil {
		return err
	}
	updated.TOTPSecret = existingTOTP
	if err := updated.Save(cfg.Paths.AuthFile, 0); err != nil {
		return hintPermission("passwd", err)
	}

	// Sessions were issued against the old password.
	database, err := openStore(cfg)
	if err == nil {
		defer database.Close()
		revoked, _ := database.RevokeAllSessions(ctx)
		database.AddEvent(ctx, store.LevelWarning, "auth",
			"Changed the administrator password", 0, "routerctl")
		fmt.Printf("password changed; %d sessions signed out\n", revoked)
		return nil
	}

	fmt.Println("password changed")
	return nil
}

func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)

	// Reading from a terminal disables echo. When stdin is a pipe there is no
	// terminal to control, which makes scripted use possible.
	if term.IsTerminal(int(os.Stdin.Fd())) {
		raw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}

	if !stdinLines.Scan() {
		return "", errors.New("no password was supplied on stdin")
	}
	return stdinLines.Text(), stdinLines.Err()
}

// one scanner for the whole run: a fresh one per prompt buffers past its own
// line, and the confirmation then finds stdin already drained
var stdinLines = bufio.NewScanner(os.Stdin)

func cmdFirmware(ctx context.Context, opts options) error {
	if len(opts.args) == 0 {
		return errors.New("firmware needs a subcommand: status, apply, confirm, revert, or check")
	}

	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}
	manager := firmware.New(cfg, os.Getenv("PI_ROUTER_FIRMWARE_DIR"), nil)

	switch opts.args[0] {
	case "status":
		statuses, err := manager.Status(ctx)
		if err != nil {
			return err
		}
		if opts.jsonOut {
			return printJSON(statuses)
		}
		if len(statuses) == 0 {
			fmt.Println("no firmware files are managed by this configuration")
			return nil
		}
		for _, status := range statuses {
			state := "distribution"
			switch {
			case status.Installed && status.Matches && status.Diverted:
				state = "replacement active"
			case status.Installed && !status.Matches:
				state = "UNEXPECTED CONTENT"
			case status.Diverted:
				state = "diverted, replacement missing"
			}
			fmt.Printf("%-64s %s\n", status.Target, state)
			if status.ActualSHA != "" {
				fmt.Printf("  installed sha256 %s\n", status.ActualSHA)
			}
			fmt.Printf("  expected  sha256 %s\n", status.ExpectedSHA)
			if status.Note != "" {
				fmt.Printf("  %s\n", status.Note)
			}
		}
		if pending, _ := manager.PendingChange(); pending != nil {
			fmt.Printf("\na firmware change is awaiting confirmation "+
				"(applied by %s); it reverts automatically if the uplink does not return\n",
				pending.Actor)
		}
		return nil

	case "apply":
		if err := requireRoot("firmware apply"); err != nil {
			return err
		}
		if !cfg.Firmware.Manage {
			return errors.New(
				"firmware management is disabled; set firmware.manage = true in the configuration")
		}

		fmt.Println("Replacing wireless firmware.")
		fmt.Println()
		fmt.Println("The router will reboot. If the uplink does not come back within")
		fmt.Printf("%s, the change reverts itself and the router reboots again into\n",
			cfg.Firmware.ConfirmWindow.Or(5*time.Minute))
		fmt.Println("the firmware that was working before. You do not need to be watching.")
		fmt.Println()
		if !confirmPrompt("Continue?") {
			return errors.New("cancelled")
		}

		if err := manager.Apply(ctx); err != nil {
			return err
		}
		actor := "routerctl"
		if who := os.Getenv("SUDO_USER"); who != "" {
			actor = who
		}
		if err := manager.Arm(ctx, actor); err != nil {
			// The rollback could not be armed, so the change is not safe to
			// leave in place unattended.
			fmt.Fprintln(os.Stderr, "could not arm the rollback; reverting")
			if revertErr := manager.Revert(ctx); revertErr != nil {
				return fmt.Errorf("%w (and the revert failed: %v)", err, revertErr)
			}
			return err
		}

		fmt.Println("\nfirmware installed and rollback armed")
		fmt.Println("reboot now to load it:  sudo systemctl reboot")
		return nil

	case "confirm":
		if err := requireRoot("firmware confirm"); err != nil {
			return err
		}
		if err := manager.Confirm(ctx); err != nil {
			return err
		}
		fmt.Println("firmware change confirmed; the rollback is disarmed")
		return nil

	case "revert":
		if err := requireRoot("firmware revert"); err != nil {
			return err
		}
		fmt.Println("Restoring the distribution's firmware. The router must reboot afterwards.")
		if !confirmPrompt("Continue?") {
			return errors.New("cancelled")
		}
		if err := manager.Revert(ctx); err != nil {
			return err
		}
		fmt.Println("reverted; reboot to load it:  sudo systemctl reboot")
		return nil

	case "check":
		// Run by the post-boot rollback service, not usually by hand.
		if err := requireRoot("firmware check"); err != nil {
			return err
		}
		result, err := manager.Check(ctx, nil)
		if err != nil {
			return err
		}
		if opts.jsonOut {
			return printJSON(result)
		}
		switch {
		case !result.Pending:
			fmt.Println("no firmware change is pending")
		case result.Confirmed:
			fmt.Printf("uplink recovered (%s); firmware confirmed\n", result.Reason)
		case result.Reverted:
			fmt.Printf("uplink did not recover (%s); firmware reverted, rebooting\n", result.Reason)
		}
		return nil

	default:
		return fmt.Errorf("unknown firmware subcommand %q", opts.args[0])
	}
}

func confirmPrompt(question string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "y" || answer == "yes"
}
