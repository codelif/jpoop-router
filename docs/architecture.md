# Architecture

## What this router does

A Raspberry Pi sits between a campus wireless network and a small LAN. It
authenticates against the campus captive portal, rotating through several
accounts as each runs out of quota; optionally sends client traffic through a
tunnel; accounts for traffic per credential and per device; and presents all of
it in a web console.

```
        ┌──────────────┐
        │ campus AP    │  WEP, 5 GHz ch 165
        └──────┬───────┘
               │ wlan0   (captive portal at 172.16.68.6:8090)
        ┌──────┴───────────────────────────────┐
        │  Raspberry Pi 4                      │
        │                                      │
        │   routerd (root)                     │
        │     ├─ captive login + rotation      │
        │     ├─ health supervision            │
        │     ├─ nftables / policy routing     │
        │     ├─ traffic accounting            │
        │     └─ SQLite state                  │
        │           ▲                          │
        │           │ control socket           │
        │           │ (SO_PEERCRED)            │
        │   routerweb (unprivileged)           │
        │     └─ TLS, HTTP, dashboard          │
        │                                      │
        └──────┬───────────────────────────────┘
               │ eth0    192.168.50.1/24
        ┌──────┴───────┐
        │ LAN clients  │
        └──────────────┘
```

## Three binaries

| Binary | Runs as | Holds |
|---|---|---|
| `routerd` | root | netlink, nftables, systemd, the database, the encryption key, the password verifier |
| `routerweb` | `pi-router-web` | the site configuration, a TLS certificate, and a socket path — nothing else |
| `routerctl` | invoking user | a socket client, plus the privileged operations the console cannot reach |

### Why the split

The previous implementation gave the web process a sudoers rule:

```
pi-router-admin ALL=(root) NOPASSWD: /usr/local/sbin/pi-routerctl admin
```

That is a reasonable design, and it was carefully written — the controller
accepted exactly one fixed subcommand. But the property it gives you is
"arbitrary code execution in the web process becomes a root command
invocation." The rewrite replaces it with a Unix socket:

- The console can only place a JSON object on a socket.
- The daemon reads the caller's uid from the kernel via `SO_PEERCRED` — not
  from anything the caller sends — and authorises against that.
- Methods have an access class. Read and mutate methods are available to the
  console's account; **privileged** methods (firmware, converge, restore) are
  refused to anything but uid 0, so a fully compromised console still cannot
  reach them.
- An unregistered method and a registered-but-unhandled one return
  byte-identical errors, so probing the socket does not enumerate what exists.

`sudo` is not installed, configured, or required by this software.

## The health supervisor

The old implementation ran a systemd timer every 30 seconds, cold-starting a
Python interpreter each time — roughly 2,900 process spawns a day to answer
questions the kernel answers in microseconds. `routerd` is a resident loop with
several cadences:

| Cadence | Work |
|---|---|
| 1 s | read interface counters, per-device counters, update the live series |
| 30 s (configurable) | probe connectivity, log in if needed, verify the tunnel |
| 60 s | write a one-minute rollup to the database |
| 6 h | prune events, samples, clients, expired sessions |

Plus one event-driven path: the uplink's carrier state is watched, and a link
coming back triggers an immediate health cycle rather than waiting up to
30 seconds. On a campus network that drops clients regularly, that is the
difference between a momentary blip and half a minute of dead network.

### Fail-open is the governing rule

Every failure path ends with clients able to reach the internet by the most
direct route available. A router that protects traffic it can no longer carry
is worse than one that carries it unprotected.

Concretely:

- No connectivity at all -> steering stops first, then a login is attempted.
  Leaving clients pointed at a proxy that cannot reach its server means they
  cannot even see the portal to authenticate against.
- Tunnel unhealthy for N consecutive checks -> steering switches off, new flows
  route directly, and the console reports the difference.
- Applying direct or tunnelled mode -> flips a single element in the `tunnel_on`
  nftables set instead of reloading the table. New flows are stamped in
  conntrack (`0x2` tunnel, `0x4` direct) on their first packet and keep that
  path for life, so failing open or recovering does not drop established TCP
  sessions. Direct UDP flows are re-stamped to tunnel when it recovers, since
  the campus drops direct UDP.
- Applying tunnelled mode -> starts the tunnel process, confirms health, and
  then adds the downstream interface to `tunnel_on`.

The console distinguishes **requested** mode from **effective** mode, which is
how an operator sees at a glance that something failed open.

### Why the tunnel check tests egress, not liveness

`ProbeTunnel` dials the tunnel's own SOCKS inbound and asks a remote service
what address it sees. A tunnel process can be running, listening, and accepting
connections while no longer carrying traffic to its server. Checking that the
observed public address matches the configured one catches that; checking
`systemctl is-active` does not.

### Retry policy

The portal's verdict decides what happens next, and it falls into three groups
that want opposite treatment. They used to get two, and the middle group was
the one that suffered.

| verdict | wait | why |
|---|---|---|
| in use elsewhere, gateway unreachable, portal error | `error_cooldown`, 5 s | these end without anybody doing anything |
| out of data, out of time | until local midnight | the gateway's own allowance; asking again today gets the same answer |
| wrong password, account locked | `retry_cooldown`, 5 m | a human has to fix these, and hammering trips lockout upstream |

The first row is the one worth explaining. "You have reached the maximum login
limit" means somebody else's device holds the session, and it stops being true
the instant they sign out. Under the old policy that cost five minutes of no
internet for a condition that clears in seconds.

Five seconds only means five seconds if something acts on it. The health tick
is thirty seconds and the backoff can only make it slower, so a pass that failed
*only* on this group arms a one-shot timer instead of growing the backoff. That
is capped at a dozen consecutive cycles, after which the ordinary exponential
backoff takes over — long enough to ride out a device signing out, short of
turning a stuck gateway into a permanent poll.

When every credential is waiting — cooling, or out of allowance — that is the
policy working, not a new fault, so it does not generate an event each cycle.

A portal reporting success is not the same as having internet: some gateways
answer optimistically and only then bind the session, or fail to. Success is
confirmed by re-probing before it is believed.

### Daily allowances

Two caps, both reset at local midnight, both overridable per row from the
console: what one captive account may carry in a day, and what one device may
move. Defaults live in `[limits]` in the site configuration; an override of `0`
means never capped, and an absent override inherits.

Neither cap is stored as a flag. Both are recomputed from the current local
day's usage rows on every reading, which is the whole reset mechanism — nothing
runs at midnight, the day simply stops matching. It also means raising an
allowance takes effect on the next reading rather than needing whatever set a
flag to come back and clear it.

**Accounts.** `LoginOrder` resolves each candidate's allowance against today's
spend and marks the spent ones rather than dropping them, so "everything is
spent" — a state that ends at midnight — stays distinguishable from "there are
no accounts", which is a configuration fault. Nothing is recorded against a
skipped account: it has not failed, and there is nothing to clear later.

A rule that only bound at login time would never bind at all, because a session
opened at breakfast keeps answering the probe all day and nothing goes looking
for another account. So each cycle also checks the account holding the session
and hands it on when it is spent or has entered a low-usage window, through the
same `ReleaseSession` an operator uses.

**Low-usage days.** Some accounts belong to people with a lab on particular
weekdays, who need the account themselves. Those days are marked per account,
and split into three periods:

| period | what the router does |
|---|---|
| midnight → `low_usage_window_start` | keeps to `low_usage_daily`, and tries every other account first |
| `start` → `low_usage_window_end` | **signs out, and does not use the account at all** |
| `end` → midnight | ordinary again, with what was spent earlier counted against the normal allowance |

The middle period is not a cap, and the difference matters. The gateway grants
one session per account and only the device that opened a session can end it,
so an account this router stays signed in with is one its owner *cannot sign in
with*. Spending nothing on it would still lock them out of their own account
for the whole lab. So `CredentialLimit` reports `LimitUnusable` — a sentinel
distinct from `0`, which already means "no cap" — `LoginOrder` puts those
accounts at the very back for `Available` to refuse, and the cycle check signs
one out if the window opens around a session it is already holding. Worst-case
lag is one probe interval, thirty seconds by default.

The partition happens before the preferred-credential rotation, so a preferred
account cannot drag itself back to the front on the one day it is meant to be
left alone.

**Devices.** These are enforced by the packet filter, through the same `blocked`
set an operator's own block uses — see below.

## Telemetry

Everything on the one-second path reads the kernel directly:

| Data | Mechanism |
|---|---|
| Interface counters | rtnetlink (`Stats64`, so no 4 GiB wrap) |
| Wireless signal, rate, BSSID | nl80211 |
| Per-device traffic | nftables dynamic sets with counters, read as JSON |
| DHCP leases | inotify on the lease directory |
| Unit states | systemd D-Bus |
| Temperature, load, memory | `/proc`, `/sys`, cached where it changes slowly |

The lease watch is on the *directory*, not the file: dnsmasq rewrites leases by
writing a temporary file and renaming over the original, which destroys any
inode-based watch on the first update.

### Diagnostics

To measure periodic drops and link quality over hours, the daemon records
probes, link events, one-minute link rollups (gateway ping RTT/loss, signal,
radio retries/beacon loss, no-route seconds), and open/closed outages in SQLite
(`probes`, `link_events`, `link_minute`, `outages`). `routerctl diag` and
`GET /api/diag` summarize these alongside live ping relay and shaping/autorate
counters, and the console's Uplink page renders them in the Link quality card.

### Ping relay

Because the campus blocks outbound ICMP and xray carries only TCP and UDP,
`internal/pingrelay` relays LAN ICMP echo requests through the tunnel:

1. `nftables` marks client echo requests with `0x8` in `tproxy_prerouting`.
2. `ip rule` priority 101 routes marked packets via table 102 into the TUN
   device `pirelay0` (with IPv6 disabled on the interface).
3. `routerd` reads echo requests from `pirelay0` and forwards them over xray's
   SOCKS inbound to `pi-router-pingrelay` listening on VPS loopback
   (`127.0.0.1:24445` by default).
4. The VPS helper (running with `CAP_NET_RAW` only) performs the real ping for
   public destinations and returns the reply, which `routerd` writes back to
   `pirelay0`. Non-public destinations are refused by the helper.

### Bandwidth shaping and autorate

`internal/shaper` manages queues on the LAN side (`eth0` egress for download,
and an IFB device `ifb-eth0` fed by an `eth0` ingress `matchall`/`mirred`
filter for upload). Shaping on the LAN side is required because uplink traffic
on `wlan0` is a single encrypted tunnel stream with no per-client visibility.

Each direction uses the same HTB hierarchy:

```
1: htb default fffe
├─ 1:fffd  router's own LAN traffic (flower src_ip/dst_ip), unshaped, fq_codel
└─ 1:1     total ceiling (configured rate, or link speed)
   ├─ 1:fffe  uncapped devices, CAKE unlimited besteffort dual-dsthost/srchost
   └─ 1:10+   one class per capped device (flower dst_mac/src_mac), fq_codel
```

Every class uses `quantum 1514` so spare bandwidth is shared evenly per class.
`Apply` rebuilds only when the rendered tc plan changes (cleaning up `ingress`
and `root` qdiscs first, and clearing everything on install failure so a broken
qdisc cannot blackhole the LAN). When `shaping.autorate` is enabled, a loop
times a TCP handshake to `shaping.reflector` every second, tracks a rolling
baseline RTT, cuts a busy direction's ceiling via `tc class change` (zero
queue drops) when 2 of 3 probes exceed baseline by over 20 ms, and grows back
toward the configured ceiling when latency stays clean.

### Name resolution

NetworkManager's `shared` mode already runs dnsmasq on the downstream address
for DHCP and DNS, and dnsmasq already caches. For a long time nothing used
that cache: the interception rules redirected client port 53 straight to the
tunnel's own resolver inbound, which is a `dokodemo-door` — it forwards and
forgets. The same name, asked five times in a row, measured 33, 43, 47, 34 and
44 ms. Every one of those was a round trip through the tunnel to answer a
question that had just been answered.

With `tuning.dns_cache` the redirect lands on dnsmasq instead, and dnsmasq is
given the tunnel's inbound as its upstream. A hit costs nothing; a miss still
leaves encrypted. Redirecting rather than relying on clients to use the
advertised resolver is what catches the ones that hardcode a public address —
`redirect` rewrites the destination to the local address on the inbound
interface, which is the address dnsmasq is bound to.

The second upstream is not an optimisation. Every fail-open path in this
router stops the tunnel, which closes that inbound; with only one upstream,
clients would be able to route and unable to resolve, which they experience as
no internet at all. `strict-order` makes the fallback reachable only after the
private path has failed, and a stopped tunnel fails it immediately with a
port-unreachable rather than a timeout.

### Never tunnelling to the tunnel's own exit

The addresses the tunnel terminates on — its server, and the relay host — are
joined to the bypass set. Traffic sent through a tunnel to reach the machine
that tunnel ends on pays an extra encrypt, an extra hop, and an extra round
trip to arrive somewhere the router could already see directly; and if the
tunnel ever dials itself, it loops.

They cannot be resolved where the ruleset is rendered, because that function
is pure and its output is hashed to decide whether to re-apply. So they arrive
through a hook, exactly as the blocked-device list does, and the digest covers
them — which means a server that resolves somewhere new is picked up on the
next cycle without anything else changing. A failed lookup keeps the previous
answer, because returning nothing would put the exit back inside the tunnel at
the moment the network is already unwell.

The bypass set carries `flags interval` and the kernel refuses overlapping
elements. Since the table is applied as one atomic `nft -f`, one bad element
means no ruleset applies at all while convergence reports success — so exits
that duplicate each other, that fall inside a configured prefix, or that are
not IPv4 are filtered out before rendering, and the result is sorted so a
resolver answering in a different order does not look like a changed ruleset.

### Per-device accounting

Two nftables dynamic sets, one keyed on source address in prerouting and one on
destination in postrouting, give per-device byte counts for both forwarded and
locally proxied traffic. Router-local and DHCP traffic is excluded. Sets carry
a counter statement rather than mapping to a counter datatype: the latter reads
more naturally and the kernel rejects it outright. Counters are keyed by
address; the database is keyed by MAC, because addresses churn while devices do
not.

A counter that moves backwards means the ruleset was reloaded (which happens on
every egress mode change), not that traffic was negative, so the sample is
discarded rather than recorded. The same reasoning applies to interface
counters across a reboot, which is why every reading records the boot ID it
came from.

### Enforcing a device's allowance

A device over its allowance joins the same nftables `blocked` set an operator's
own block uses — the union is assembled where the ruleset is rendered, and the
two lists stay separate everywhere else so the console can say "over its
allowance" rather than "blocked", and so a cap lifting at midnight cannot
quietly unblock a device somebody blocked on purpose.

The sampling loop re-applies the ruleset when that set changes, and **only**
when it changes. This guard is load-bearing rather than an optimisation:
applying replaces the table, which zeroes every per-device counter, so an
unconditional apply on a one-second path would destroy the accounting the
allowance is computed from. The ruleset digest already covers the set, so
comparing it is enough — the same comparison that stops native mode
re-applying itself every thirty seconds.

A capped device keeps its lease and can still reach the router, exactly like a
blocked one: it reports a working connection with no internet rather than
dropping off the network and starting a support call.

## State

SQLite in WAL mode, one writer, `_txlock=immediate` so contention between the
health loop and an operator action is a lock wait rather than a deadlock.

Captive passwords are **encrypted at rest** with XChaCha20-Poly1305, keyed from
`/etc/pi-router/secret.key`. Replaying a password to a portal needs the
plaintext, so hashing is not an option — but the nightly backups under
`/var/backups` get copied around far more casually than the live database, and
this makes those copies useless on their own. The ciphertext is bound to the
username, so relocating a sealed value between rows fails to decrypt rather
than silently authenticating as the wrong account.

The live per-second series lives in memory in a ring buffer. Persisting it
would be 86,400 rows a day for data whose only consumer is a chart covering the
last few minutes.

Usernames are immutable after creation. Usage history is attributed to them, so
renaming would silently relabel past traffic; replacing an account means
archiving the old entry and adding its successor, which keeps both histories.

## The console

`routerweb` serves a compiled Svelte application embedded in the binary, plus a
JSON API and a server-sent-events stream.

- **One snapshot, then deltas.** A connection starts with one coherent state,
  then receives only sections that changed and only those its current view
  renders. History is appended one point at a time rather than retransmitted in
  full; reconnects resume from the SSE event id and slow clients coalesce ticks
  instead of losing them.
- **SSE, not WebSockets.** The traffic is entirely one-way, it reconnects on
  its own without client code, and it is plain HTTP — so it passes through the
  reverse relay with no protocol upgrade handling.
- **One poller, many viewers.** A hub polls the daemon once, caches sections at
  their natural cadence, and signals viewers to pull from that shared state.
  Background tabs close their stream after one minute and resume on return.
- **Compressed on the wire.** The SSE stream is gzipped by default, with random
  per-frame padding to blunt compression length oracles. Set
  `web.compress_stream = false` to disable it.
- **Strict CSP with no exceptions.** `default-src 'none'`, no inline scripts,
  no inline styles, no external origins. The UI is compiled and embedded
  precisely so that no CDN is needed — a CDN would require loosening the policy
  that makes an XSS here unexploitable. The component library is vendored into
  the tree for the same reason, and the handful of its components that set a
  style attribute are patched to go through the CSSOM instead.

  The distinction that matters when writing a component: a `style="…"`
  attribute is blocked, whether it is written in the markup or set later with
  `setAttribute`. The `style:` directive compiles to `setProperty`, and CSSOM
  mutation is outside the policy's reach. Dynamic styling therefore uses the
  directive; anything static belongs in a class.

## The clock

A Raspberry Pi has no battery-backed clock, and this campus blocks outbound
UDP/123 — every NTP server, public or local, times out. The result is a router
that boots hours out of date and never corrects itself, quietly misfiling the
accounting and event history the rest of this system exists to keep honest.

The tunnel is the way out, because its exit can reach NTP even though this
network cannot. Each configured server is published on its own loopback
address, which a rule in the nat output hook redirects to a fixed-destination
inbound on the tunnel:

```
timesyncd → 127.0.0.2:123 → nft → 127.0.0.1:11123 → tunnel → time.cloudflare.com:123
```

The loopback aliases exist because systemd-timesyncd takes hostnames with no
port: give it `127.0.0.1:11123` and it treats the whole string as a name to
resolve, finds nothing, and reports no error. Addresses on the standard port
sidestep that, and cost two redirect rules rather than granting the tunnel
process CAP_NET_BIND_SERVICE.

This is the router's own traffic, so the redirect is in the output hook.
Client traffic is intercepted in prerouting, which locally generated packets
never traverse.

## Configuration

One TOML file describes the site; secrets live in a separate root-only file and
are referenced by name. Nothing site-specific is compiled in: a different
campus is a configuration change.

`routerctl converge` is diff-driven and idempotent — it reads what the system
currently does, compares, and applies only the difference. Running it twice
changes nothing the second time, which is what makes it safe on every deploy.
It checks every referenced secret up front, because a deploy that fails halfway
through rewriting the network leaves a state that is neither the old
configuration nor the new one.

Convergence order is deliberate: tunnel config, then LAN, then uplink. The
uplink is last because it is the only step that can disconnect the machine
running the deploy.

## Where forked processes remain

Telemetry never forks. Control operations do, deliberately:

- `nft -f -` for the whole ruleset, piped on stdin so the change is atomic
- `ip rule` / `ip route` for policy routing
- `tc -batch -` for LAN shaping and autorate ceiling updates
- `nmcli` for NetworkManager profiles
- `dpkg-divert` for firmware

These run on mode changes and deploys, not on a loop. The benefit is that the
resulting system is one an operator can inspect and repair with exactly the
commands the code used.


## The file browser

The router's hostname serves a read-only browser of a campus SMB share, and the
operator's console moved to `/admin`. Two things about it are structural rather
than cosmetic.

**It is a client, not a mount.** `internal/smb` speaks SMB2 in userspace.
Mounting would need privileges both units deliberately drop — `routerd` and
`routerweb` both filter out `@mount` — and shelling out to `smbclient` would
put a fork on the request path, which the rest of this program avoids on
principle. A userspace client needs neither, so the console can do this itself
while staying exactly as unprivileged as it was.

**It splits the bundle, not just the routes.** The public page and the
dashboard are two compiled entries, so a visitor reading a file list never
downloads the charting, the event-stream client, or the command palette. With
brotli written at build time, the front page is about 50 kB over the wire
against the dashboard's 140 kB. That ratio is the point: the dashboard is
loaded by one person who is already invested, and the file browser by anyone,
over a link that bills for it.

The one place the privilege boundary bends is `fileserver.account`. The console
cannot stream a file it cannot open, and proxying reads through the daemon
would put someone's gigabyte download through a JSON control channel built for
small objects. So the daemon hands the console one decrypted password — chosen
by the daemon's own configuration, not by anything the console asks for. It is
not the database key and not the administrator's verifier, and the method takes
no parameters, so a compromised console cannot walk the credential pool with
it. See [fileserver.md](fileserver.md).

## Reading order

- `internal/config` — what a site is
- `internal/health` — what keeps it working
- `internal/ipc` — the privilege boundary
- `internal/store` — what is remembered
- `docs/security.md` — the threat model and the known weaknesses
- `docs/firmware-in-5ghz.md` — the firmware change and its evidence
- `docs/remote-access.md` — how the console is reached from outside
- `docs/fileserver.md` — the public file browser and what it costs
