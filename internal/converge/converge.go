// Package converge brings the running system in line with the site
// configuration.
//
// Everything here is idempotent and diff-driven: it reads what the system
// currently does, compares it against what the configuration says, and applies
// only the difference. Running it twice changes nothing the second time, which
// is what makes it safe to run on every deploy rather than only on first
// install.
package converge

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/codelif/pi-router/internal/config"
)

// Change is one difference between desired and actual state.
type Change struct {
	// Resource names what is being changed, e.g. "networkmanager/ap-5g".
	Resource string
	// Action is what will happen: create, update, delete, or noop.
	Action string
	// Detail explains the difference in a line an operator can act on.
	Detail string
	// Applied is set once the change has been made.
	Applied bool
	// Err records a failure to apply.
	Err error
}

// Actions a change can take.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionDelete = "delete"
	ActionNoop   = "noop"
)

// Plan is the full set of changes convergence would make.
type Plan struct {
	Changes []Change
}

// Pending returns the changes that are not no-ops.
func (p *Plan) Pending() []Change {
	var pending []Change
	for _, change := range p.Changes {
		if change.Action != ActionNoop {
			pending = append(pending, change)
		}
	}
	return pending
}

// Failed returns the changes that could not be applied.
func (p *Plan) Failed() []Change {
	var failed []Change
	for _, change := range p.Changes {
		if change.Err != nil {
			failed = append(failed, change)
		}
	}
	return failed
}

func (p *Plan) add(change Change) *Change {
	p.Changes = append(p.Changes, change)
	return &p.Changes[len(p.Changes)-1]
}

// Runner executes a command, optionally with stdin.
type Runner interface {
	Run(ctx context.Context, name string, stdin string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, name string, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return output, fmt.Errorf("%s: %s", name, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return output, fmt.Errorf("%s: %w", name, err)
	}
	return output, nil
}

// Converger applies configuration to the system.
type Converger struct {
	cfg     *config.Config
	secrets *config.Secrets
	runner  Runner
	// DryRun plans without changing anything.
	DryRun bool
}

// New builds a converger.
func New(cfg *config.Config, secrets *config.Secrets, runner Runner) *Converger {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Converger{cfg: cfg, secrets: secrets, runner: runner}
}

// Run converges every subsystem and returns what changed.
//
// Secrets are checked up front rather than as each resource needs them: a
// deploy that fails halfway through rewriting the network leaves the router in
// a state that is neither the old configuration nor the new one, which is far
// worse than refusing to start.
func (c *Converger) Run(ctx context.Context) (*Plan, error) {
	if missing := c.cfg.Missing(c.secrets); len(missing) > 0 {
		return nil, fmt.Errorf(
			"converge: these secrets are referenced by the configuration but not defined: %s",
			strings.Join(missing, ", "))
	}

	plan := &Plan{}

	if err := c.convergeXray(ctx, plan); err != nil {
		return plan, err
	}
	if err := c.convergeDownstream(ctx, plan); err != nil {
		return plan, err
	}
	// After the LAN profile, because the resolver this configures is the one
	// NetworkManager runs for it, and before the relay, because restarting
	// that resolver briefly interrupts nothing the relay depends on.
	if err := c.convergeDNSCache(ctx, plan); err != nil {
		return plan, err
	}
	if err := c.convergeRelay(ctx, plan); err != nil {
		return plan, err
	}
	// After the tunnel, which carries NTP when the network blocks it.
	if err := c.convergeTime(ctx, plan); err != nil {
		return plan, err
	}
	// Nothing else depends on these, and nothing here can take the network
	// down, so they sit before the one step that can.
	if err := c.convergeTuning(ctx, plan); err != nil {
		return plan, err
	}
	// The uplink comes last of the things that change the system, and
	// deliberately so: it is the only step that can disconnect the machine
	// running the deploy.
	if err := c.convergeUplink(ctx, plan); err != nil {
		return plan, err
	}
	// After everything, because it exists to make the daemon read what
	// everything else just wrote.
	if err := c.convergeDaemon(ctx, plan); err != nil {
		return plan, err
	}
	return plan, nil
}

// nmcli runs an nmcli subcommand.
//
// nmcli rather than libnm over D-Bus: the resulting system is one an operator
// can inspect and repair with the same commands this code used, and the
// terse-mode output is a stable parsing contract.
func (c *Converger) nmcli(ctx context.Context, args ...string) ([]byte, error) {
	return c.runner.Run(ctx, "nmcli", "", args...)
}

// existingConnections returns the NetworkManager profile names present.
func (c *Converger) existingConnections(ctx context.Context) (map[string]string, error) {
	output, err := c.nmcli(ctx, "-t", "-f", "NAME,DEVICE", "connection", "show")
	if err != nil {
		return nil, err
	}
	connections := map[string]string{}
	for line := range strings.SplitSeq(string(output), "\n") {
		if line == "" {
			continue
		}
		// Terse output escapes colons inside fields as "\:", so split on the
		// last unescaped separator rather than the first.
		name, device, ok := splitTerse(line)
		if !ok {
			continue
		}
		connections[name] = device
	}
	return connections, nil
}

// splitTerse splits one nmcli terse line into its two fields.
func splitTerse(line string) (first, second string, ok bool) {
	for i := len(line) - 1; i >= 0; i-- {
		if line[i] != ':' {
			continue
		}
		if i > 0 && line[i-1] == '\\' {
			continue
		}
		return unescapeTerse(line[:i]), unescapeTerse(line[i+1:]), true
	}
	return "", "", false
}

func unescapeTerse(value string) string {
	return strings.ReplaceAll(value, `\:`, ":")
}

// connectionField reads one property of a profile.
//
// Split on the first colon, not the last. Terse output is `property:value`,
// and nmcli escapes colons inside a *name* but not inside a value — so a
// BSSID comes back as `802-11-wireless.bssid:00:08:2F:F8:F8:C0` and splitting
// from the right yields "C0". A property path never contains a colon, so the
// first one is unambiguously the separator.
//
// The symptom of getting this wrong is quiet: convergence reports the BSSID
// as drifted on every run and rewrites it to the value it already had, which
// costs nothing but destroys the property that makes converge safe to run on
// every deploy — that running it twice changes nothing the second time.
func (c *Converger) connectionField(ctx context.Context, name, field string) (string, error) {
	output, err := c.nmcli(ctx, "-t", "-f", field, "connection", "show", name)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(output))
	_, value, found := strings.Cut(line, ":")
	if !found {
		return "", nil
	}
	return unescapeTerse(value), nil
}
