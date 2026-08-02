// Package systemdx controls systemd units over D-Bus.
//
// The previous implementation shelled out to systemctl, which meant forking a
// process per unit per health cycle just to learn whether five services were
// running. D-Bus answers the same question over an already-open connection,
// and — unlike parsing systemctl's output — distinguishes "inactive" from
// "this unit does not exist", which matters when deciding whether a missing
// tunnel is a misconfiguration or a stopped service.
package systemdx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
)

// Manager talks to the system instance of systemd.
type Manager struct {
	mu   sync.Mutex
	conn *dbus.Conn
}

// Connect opens a private connection to systemd.
func Connect(ctx context.Context) (*Manager, error) {
	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("systemdx: connecting to systemd: %w", err)
	}
	return &Manager{conn: conn}, nil
}

// Close releases the connection.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != nil {
		m.conn.Close()
		m.conn = nil
	}
}

// UnitState describes a unit at a moment in time.
type UnitState struct {
	Name string `json:"name"`
	// Loaded is false when the unit file does not exist. A unit that is not
	// loaded is a configuration problem; one that is loaded but inactive is
	// an operational one.
	Loaded    bool   `json:"loaded"`
	Active    bool   `json:"active"`
	ActiveSub string `json:"sub,omitempty"`
	State     string `json:"state"`
	Enabled   bool   `json:"enabled"`
	// Failed distinguishes a unit that stopped cleanly from one that crashed.
	Failed bool `json:"failed"`
}

// States reports the state of the named units in a single D-Bus round trip.
func (m *Manager) States(ctx context.Context, names ...string) (map[string]UnitState, error) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return nil, errors.New("systemdx: manager is closed")
	}
	if len(names) == 0 {
		return map[string]UnitState{}, nil
	}

	statuses, err := conn.ListUnitsByNamesContext(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("systemdx: listing units: %w", err)
	}

	states := make(map[string]UnitState, len(names))
	for _, status := range statuses {
		state := UnitState{
			Name:      status.Name,
			Loaded:    status.LoadState == "loaded",
			Active:    status.ActiveState == "active",
			ActiveSub: status.SubState,
			State:     status.ActiveState,
			Failed:    status.ActiveState == "failed",
		}
		// A oneshot unit with RemainAfterExit reports "active"; without it,
		// a successful run leaves the unit inactive. Treat a clean exit as
		// active so a completed oneshot is not shown as a fault.
		if !state.Active && status.SubState == "exited" {
			state.Active = true
		}
		states[status.Name] = state
	}

	// ListUnitsByNames omits nothing, but be defensive: a name systemd does
	// not recognise should still appear, marked as not loaded.
	for _, name := range names {
		if _, ok := states[name]; !ok {
			states[name] = UnitState{Name: name, State: "not-found"}
		}
	}
	return states, nil
}

// IsActive reports whether a single unit is active.
func (m *Manager) IsActive(ctx context.Context, name string) bool {
	states, err := m.States(ctx, name)
	if err != nil {
		return false
	}
	return states[name].Active
}

// Start starts a unit and waits for the job to finish.
func (m *Manager) Start(ctx context.Context, name string) error {
	return m.runJob(ctx, name, "start")
}

// Stop stops a unit and waits for the job to finish.
func (m *Manager) Stop(ctx context.Context, name string) error {
	return m.runJob(ctx, name, "stop")
}

// Restart restarts a unit and waits for the job to finish.
func (m *Manager) Restart(ctx context.Context, name string) error {
	return m.runJob(ctx, name, "restart")
}

// runJob issues a job and waits for systemd to report its result.
//
// Waiting is the point. Fire-and-forget control means the very next health
// check reads a state that is still in transition and draws the wrong
// conclusion — typically that the tunnel failed, when it is merely starting.
func (m *Manager) runJob(ctx context.Context, name, verb string) error {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return errors.New("systemdx: manager is closed")
	}

	results := make(chan string, 1)

	var (
		jobID int
		err   error
	)
	// "replace" cancels any conflicting queued job rather than failing, which
	// is what we want when a health cycle overlaps an operator action.
	switch verb {
	case "start":
		jobID, err = conn.StartUnitContext(ctx, name, "replace", results)
	case "stop":
		jobID, err = conn.StopUnitContext(ctx, name, "replace", results)
	case "restart":
		jobID, err = conn.RestartUnitContext(ctx, name, "replace", results)
	default:
		return fmt.Errorf("systemdx: unsupported verb %q", verb)
	}
	if err != nil {
		return fmt.Errorf("systemdx: %s %s: %w", verb, name, err)
	}
	_ = jobID

	select {
	case result := <-results:
		switch result {
		case "done":
			return nil
		case "skipped":
			// systemd skips a job whose condition is already satisfied.
			return nil
		default:
			return fmt.Errorf("systemdx: %s %s: job %s", verb, name, result)
		}
	case <-ctx.Done():
		return fmt.Errorf("systemdx: %s %s: %w", verb, name, ctx.Err())
	}
}

// Reload asks systemd to re-read unit files.
func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return errors.New("systemdx: manager is closed")
	}
	return conn.ReloadContext(ctx)
}

// Enable enables units at boot, returning whether anything changed.
func (m *Manager) Enable(ctx context.Context, names ...string) (bool, error) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return false, errors.New("systemdx: manager is closed")
	}
	install, changes, err := conn.EnableUnitFilesContext(ctx, names, false, true)
	if err != nil {
		return false, fmt.Errorf("systemdx: enabling %s: %w", strings.Join(names, ", "), err)
	}
	return install || len(changes) > 0, nil
}

// Disable removes units from boot, returning whether anything changed.
func (m *Manager) Disable(ctx context.Context, names ...string) (bool, error) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return false, errors.New("systemdx: manager is closed")
	}
	changes, err := conn.DisableUnitFilesContext(ctx, names, false)
	if err != nil {
		return false, fmt.Errorf("systemdx: disabling %s: %w", strings.Join(names, ", "), err)
	}
	return len(changes) > 0, nil
}

// UnitProperty reads one property of a unit.
func (m *Manager) UnitProperty(ctx context.Context, name, property string) (any, error) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return nil, errors.New("systemdx: manager is closed")
	}
	value, err := conn.GetUnitPropertyContext(ctx, name, property)
	if err != nil {
		return nil, err
	}
	return value.Value.Value(), nil
}

// StartedAt reports when a unit last entered the active state.
func (m *Manager) StartedAt(ctx context.Context, name string) (time.Time, error) {
	value, err := m.UnitProperty(ctx, name, "ActiveEnterTimestamp")
	if err != nil {
		return time.Time{}, err
	}
	micros, ok := value.(uint64)
	if !ok || micros == 0 {
		return time.Time{}, nil
	}
	return time.UnixMicro(int64(micros)), nil
}
