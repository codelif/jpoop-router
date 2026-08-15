<div align="center">

<img src="web/ui/public/logo.svg" width="150" alt="A crying frog behind a router with no signal">

# JPoop Router

**A Raspberry Pi turned into a router for a network that does not want to be
routed through.**

A captive portal that expects a browser, credentials with quotas that run out,
WEP on the uplink, and a 5 GHz band the firmware refuses to use.

</div>

Three Go binaries, one declarative configuration file, one `.deb`.

```
routerd     root         netlink, nftables, systemd, state, captive login
routerweb   unprivileged TLS, HTTP, the dashboard — and nothing else
routerctl   operator     the CLI, and the operations the console cannot reach
```

The package, the repository, and everything on disk are named `pi-router`; the
name above is what the router calls itself to the people using it.

## What it does

- **Captive portal authentication** with credential rotation. Accounts are
  tried in order from the last one that worked; a verdict that clears by itself
  is retried in seconds while one that needs a human waits; the portal's own
  message is recorded so you can tell why an account stopped working.
- **Daily allowances, enforced.** A cap per account and a cap per device, both
  resetting at midnight, both adjustable per row. Accounts whose owner has a lab
  that day are marked, and the router signs out of them for the hours their
  owner needs them — a session it holds is one they cannot open.
- **Transparent egress** through a tunnel, with DNS redirected so lookups
  cannot leak — and **automatic fail-open** when the tunnel stops carrying
  traffic, so clients keep working.
- **Per-device and per-credential accounting**, measured in the kernel with
  nftables counters rather than sampled from userspace — and the number the
  allowances above are enforced against.
- **A public file browser** on the router's own hostname: a read-only view of a
  campus SMB share, with sizes and dates, downloads checked a megabyte at a
  time, and a daily budget on the only bytes that cost anything. The dashboard
  moved to `/admin`.
- **A live dashboard**: one-second throughput, per-device rates, uplink signal
  history, credential quotas, and an audit log.
- **Firmware management** with a confirmed-commit watchdog, for the case where
  a vendor's regulatory blob is more restrictive than the regulator.
- **Remote access without an inbound port**: a restricted reverse forward to a
  relay host, whose half of the setup is one idempotent installer in
  [`deploy/vps`](deploy/vps).

## Quick start

```bash
cp deploy/site.example.toml site.toml
$EDITOR site.toml
printf '[uplink]\n"ap".key = "…"\n\n[xray]\nuuid = "…"\n' > secrets.toml && chmod 600 secrets.toml

make deb
make deploy PI=pi
make converge PI=pi
```

The initial administrator password is written once to the journal:

```bash
ssh pi 'sudo journalctl -u routerd | grep "initial administrator password"'
```

Develop locally, with no router involved:

```bash
make dev      # https://127.0.0.1:8443 against a scratch database
```

## Configuration

Everything site-specific lives in one file. A different campus is a
configuration change, not a code change.

```toml
[[uplink.profile]]
name       = "ap-5g"
ssid       = "AP1207"
bssid      = "00:08:2F:F8:F8:C0"     # pin the radio, not just the name
priority   = 100
security   = "wep"
secret_ref = "uplink.ap-5g.key"      # resolved from secrets.toml

[captive]
driver   = "sophos"                  # or "none"
endpoint = "http://172.16.68.6:8090"

[egress]
mode        = "xray"                 # or "native"
expected_ip = "203.0.113.10"         # a healthy tunnel must present this
```

Secrets are referenced by name and resolved from a separate root-only file, so
the configuration itself stays safe to read, back up, and paste into a bug
report. See [`deploy/site.example.toml`](deploy/site.example.toml) for the
whole surface.

`routerctl converge` is diff-driven: it reads the running system, compares, and
applies only what differs. `--dry-run` shows you first.

## Design notes worth knowing

**No `sudo`.** The console reaches privileged operations through a Unix socket
where the daemon authorises the caller by its kernel-supplied uid. Firmware,
convergence, and restore are refused to anything but root, so a compromised
console cannot reach them at all.

**Fail-open, deliberately.** Every failure path ends with clients able to reach
the internet. A router that protects traffic it can no longer carry is worse
than one that carries it unprotected. The console always shows *requested* mode
next to *effective* mode, so the trade is never invisible.

**The tunnel check tests egress, not liveness.** A tunnel process can be
running and listening while no longer carrying traffic. The check asks a remote
service what address it sees and compares it to the configured one.

**A resident loop, not a timer.** The previous implementation cold-started a
Python interpreter every 30 seconds — about 2,900 process spawns a day.
Telemetry now comes from rtnetlink, nl80211, systemd D-Bus, and inotify, with
no forking on the hot path.

**Encrypted at rest.** Captive passwords must be replayable, so hashing is not
an option — but they are encrypted with a key that is deliberately not part of
any backup, which makes a leaked backup harmless.

**The file browser holds one secret and borrows the rest.** It reads
`\\fileserver2` for everyone with a single account the daemon hands it, and
takes each visitor's own credentials for `\\fileserver` — held in memory, never
written down, with swap forbidden to the process so that promise cannot break
by accident.

## Documentation

| | |
|---|---|
| [architecture.md](docs/architecture.md) | how it fits together and why |
| [security.md](docs/security.md) | threat model, fixes, and accepted weaknesses |
| [operations.md](docs/operations.md) | day-to-day commands and recovery |
| [remote-access.md](docs/remote-access.md) | reaching the console from outside the LAN |
| [fileserver.md](docs/fileserver.md) | the public file browser at "/" |
| [firmware-in-5ghz.md](docs/firmware-in-5ghz.md) | the BCM43455 firmware change and its evidence |
| [migration.md](docs/migration.md) | moving from the Python implementation |

## Development

```bash
make check      # vet, staticcheck, gofmt, tests
make test       # tests alone
make build      # cross-compile for arm64
make deb        # package it
```

Requires Go 1.25+ and Node 20+ (for the dashboard; the router never needs it).
`CGO_ENABLED=0` throughout — the SQLite driver is pure Go so the arm64
cross-build needs no toolchain.

## Licence

MIT.
