package converge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codelif/pi-router/internal/config"
)

// systemdUnitDir is where converge writes units it owns. /etc rather than
// /lib: this unit is generated from site configuration, not shipped by the
// package, and putting it in /lib would let a package upgrade quietly replace
// a working deployment's relay.
const systemdUnitDir = "/etc/systemd/system"

// convergeRelay renders the reverse-forward unit from [remote.relay].
//
// The forward is a single restricted SSH session that publishes the console's
// TLS port on the relay host's loopback. Everything about it that could drift
// — which host, which account, which port, which key — comes from the site
// configuration, so the router and the relay host are described in one place
// instead of two hand-edited unit files on two machines.
func (c *Converger) convergeRelay(ctx context.Context, plan *Plan) error {
	unit := c.cfg.Remote.Relay.Unit
	resource := "relay/" + unit

	if c.cfg.Remote.Mode != config.RemoteSSHRelay || unit == "" {
		// Deliberately not a delete. An operator who switches a router to
		// LAN-only access wants the forward stopped, which disabling the unit
		// achieves — but removing the unit file also removes the way back,
		// and convergence is not the right place to make a decision that
		// costs a trip to the router to undo.
		plan.add(Change{Resource: resource, Action: ActionNoop})
		return nil
	}

	target := c.cfg.RelayTarget()
	if target == "" {
		return fmt.Errorf("converge: cannot derive the relay target; set remote.relay.target")
	}

	rendered := []byte(renderRelayUnit(c.cfg, target))
	path := filepath.Join(systemdUnitDir, unit)
	existing, readErr := os.ReadFile(path)

	if readErr == nil && sha256.Sum256(existing) == sha256.Sum256(rendered) {
		plan.add(Change{Resource: resource, Action: ActionNoop})
		return nil
	}

	action, detail := ActionUpdate, "the unit differs from the rendered one"
	if readErr != nil {
		action = ActionCreate
		detail = fmt.Sprintf("forward %s to %s@%s:%d as %s",
			target, c.cfg.Remote.Relay.User, c.cfg.Remote.Relay.Host,
			c.cfg.Remote.Relay.RemotePort, c.cfg.Remote.Relay.RunAs)
	}

	change := plan.add(Change{Resource: resource, Action: action, Detail: detail})
	if c.DryRun {
		return nil
	}

	if err := writeFileAtomic(path, rendered, 0o644); err != nil {
		change.Err = err
		return nil
	}
	// A changed unit that systemd has not re-read is a change that did not
	// happen, so the reload and restart are part of applying it, not a
	// separate step an operator has to remember.
	if _, err := c.runner.Run(ctx, "systemctl", "", "daemon-reload"); err != nil {
		change.Err = err
		return nil
	}
	if _, err := c.runner.Run(ctx, "systemctl", "", "enable", unit); err != nil {
		change.Err = err
		return nil
	}
	if _, err := c.runner.Run(ctx, "systemctl", "", "restart", unit); err != nil {
		change.Err = err
		return nil
	}
	change.Applied = true
	return nil
}

// renderRelayUnit produces the systemd unit for the reverse forward.
func renderRelayUnit(cfg *config.Config, target string) string {
	relay := cfg.Remote.Relay

	// Order matters only for readability; ssh accepts these in any order.
	options := []string{
		"IdentitiesOnly=yes",
		"IdentityFile=" + relay.Identity,
		"BatchMode=yes",
		"StrictHostKeyChecking=yes",
		"UserKnownHostsFile=" + relay.KnownHosts,
		// Without this, a forward that the relay host refuses leaves an ssh
		// process that is connected, healthy, and carrying nothing.
		"ExitOnForwardFailure=yes",
		"ServerAliveInterval=30",
		"ServerAliveCountMax=3",
		"ConnectTimeout=15",
		// What this session carries is the console's TLS, which is already
		// compressed as well as it is going to be. Asking ssh to compress it
		// again spends the router's CPU on every byte to produce slightly
		// more bytes.
		"Compression=no",
		// The forward carries interactive traffic — a console someone is
		// clicking in — so the connection is marked for low delay rather than
		// throughput.
		//
		// One argument, not two. ssh takes "IPQoS=lowdelay throughput" as
		// interactive and bulk classes, but these options are joined with
		// spaces into a systemd ExecStart, and systemd splits that on spaces:
		// the second class became a separate argument, which ssh read as the
		// host to connect to. A single argument sets the class
		// unconditionally and contains no space to be split on.
		"IPQoS=lowdelay",
		// The forward is the entire point of the session; a shell, an agent,
		// or an X11 channel on it would only widen what a compromised relay
		// host could reach back into.
		"ClearAllForwardings=no",
		"ForwardAgent=no",
		"ForwardX11=no",
	}

	command := []string{"/usr/bin/ssh", "-NT"}
	for _, option := range options {
		command = append(command, "-o", option)
	}
	command = append(command,
		"-p", fmt.Sprint(relay.Port),
		"-R", fmt.Sprintf("127.0.0.1:%d:%s", relay.RemotePort, target),
		relay.User+"@"+relay.Host,
	)

	var builder strings.Builder
	fmt.Fprintf(&builder, `# Generated by routerctl converge. Local edits are overwritten.
#
# One restricted SSH session that publishes the console's TLS port on
# %s's loopback, where its tunnel connector picks it up. The
# router therefore needs no inbound port and no public address.

[Unit]
Description=Reverse SSH relay for the pi-router console
Documentation=file:///usr/share/doc/pi-router/remote-access.md
Wants=network-online.target
After=network-online.target routerweb.service

# Never stop trying, and note that this belongs in [Unit]: systemd accepts
# the key in [Service] and then ignores it, which reads as a guarantee that
# is not there. A rate limit means a long enough outage leaves the console
# permanently unreachable, which is the one thing remote access exists to
# prevent.
StartLimitIntervalSec=0

[Service]
Type=simple
User=%s
Group=%s
ExecStart=%s
Restart=always

# Fifteen seconds, not five. When the relay host still holds a listener from
# a session that died without closing its socket, every reconnection is
# refused until sshd reaps it, and a five-second retry turns a survivable
# few minutes into hundreds of failed starts in the journal. The actual fix
# is ClientAliveInterval on the relay host; this only keeps the wait quiet.
RestartSec=15s
TimeoutStartSec=30s

UMask=0077
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectHome=true
ProtectSystem=strict
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
ProtectProc=invisible
LockPersonality=true
MemoryDenyWriteExecute=true
RestrictRealtime=true
RestrictSUIDSGID=true
RestrictNamespaces=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
CapabilityBoundingSet=
IPAddressAllow=any
MemoryMax=64M
TasksMax=16

[Install]
WantedBy=multi-user.target
`,
		relay.Host,
		relay.RunAs, relay.RunAs,
		strings.Join(command, " "),
	)
	return builder.String()
}
